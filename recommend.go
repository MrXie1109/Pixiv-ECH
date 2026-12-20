package main

import (
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"sort"
	"strings"
	"time"
)

// recommendFromHistory 根据本地浏览记录（标签 + 画师 + 时间衰减 + 浏览次数）做纯本地口味建模，
// 再用这些标签/画师名经 ECH 去 Pixiv 搜索拿候选作品，本地重排后返回（与搜索接口同一 shape）。
func (w *wire) recommendFromHistory(acc LocalAccount) ([]byte, error) {
	empty := func(reason string) ([]byte, error) {
		out := map[string]any{
			"error": false,
			"body": map[string]any{
				"illustManga": map[string]any{"data": []map[string]any{}, "total": 0, "lastPage": 1},
				"basedOn":     map[string]any{"tags": []any{}, "artists": []any{}},
				"historyCount": len(acc.History),
				"needHistory": len(acc.History) == 0,
				"reason":      reason,
			},
		}
		return json.Marshal(out)
	}
	if len(acc.History) == 0 {
		return empty("还没有浏览记录，先看几部作品吧")
	}

	type kv struct {
		k string
		v float64
	}
	now := time.Now()
	tagWeights := map[string]float64{}
	artistWeights := map[string]float64{}
	artistNames := map[string]string{}
	seen := map[string]bool{}
	for _, h := range acc.History {
		if h.ID == "" {
			continue
		}
		seen[h.ID] = true
		ageDays := now.Sub(h.ViewedAt).Hours() / 24
		if ageDays < 0 {
			ageDays = 0
		}
		recency := math.Exp(-ageDays / 14.0) // 半月左右的时间衰减
		c := float64(h.Count)
		if c < 1 {
			c = 1
		}
		wt := (0.35 + 0.65*recency) * (1 + math.Log(c))
		for _, t := range h.Tags {
			t = strings.TrimSpace(t)
			if t == "" || strings.EqualFold(t, "R-18") || strings.EqualFold(t, "R-18G") {
				continue
			}
			tagWeights[t] += wt
		}
		if h.UserID != "" {
			key := "id:" + h.UserID
			artistWeights[key] += wt * 0.9
			if artistNames[key] == "" {
				artistNames[key] = h.UserName
			}
		} else if h.UserName != "" {
			key := "name:" + h.UserName
			artistWeights[key] += wt * 0.9
			artistNames[key] = h.UserName
		}
	}
	if len(tagWeights) == 0 && len(artistWeights) == 0 {
		return empty("浏览记录里还没有可用的标签")
	}

	ts := make([]kv, 0, len(tagWeights))
	for k, v := range tagWeights {
		ts = append(ts, kv{k, v})
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i].v > ts[j].v })
	as := make([]kv, 0, len(artistWeights))
	for k, v := range artistWeights {
		as = append(as, kv{k, v})
	}
	sort.Slice(as, func(i, j int) bool { return as[i].v > as[j].v })

	type query struct {
		kind string
		text string
	}
	var queries []query
	for i := 0; i < len(ts) && i < 4; i++ {
		queries = append(queries, query{"tag", ts[i].k})
	}
	for i := 0; i < len(as) && i < 2; i++ {
		name := artistNames[as[i].k]
		if name != "" && len([]rune(name)) >= 2 {
			queries = append(queries, query{"artist", name})
		}
	}
	if len(queries) == 0 {
		return empty("浏览记录里还没有可用的标签")
	}

	type qres struct {
		js  upstreamSearch
		err error
	}
	ch := make(chan qres, len(queries))
	for _, q := range queries {
		go func(q query) {
			u := "https://www.pixiv.net/ajax/search/artworks/" + url.PathEscape(q.text) +
				"?word=" + url.QueryEscape(q.text) +
				"&order=date_d&mode=all&p=1&s_mode=s_tag&type=all&lang=zh"
			body, _, err := w.getBody(u)
			var js upstreamSearch
			if err == nil {
				err = json.Unmarshal(body, &js)
				if err == nil && js.Error {
					err = errors.New(js.Message)
				}
			}
			ch <- qres{js: js, err: err}
		}(q)
	}

	type cand struct {
		it    map[string]any
		score float64
		order int
	}
	cands := map[string]*cand{}
	for i := 0; i < len(queries); i++ {
		r := <-ch
		if r.err != nil {
			continue
		}
		for idx, it := range r.js.Body.IllustManga.Data {
			id := asString(it["id"])
			if id == "" || seen[id] {
				continue
			}
			// 正常推荐流绝对不碰 R-18
			if xr, ok := it["xRestrict"].(float64); ok && xr != 0 {
				continue
			}
			c := cands[id]
			if c == nil {
				c = &cand{it: it, order: idx}
				cands[id] = c
			} else if idx < c.order {
				c.order = idx
			}
		}
	}
	if len(cands) == 0 {
		return empty("暂时没有新的推荐作品（过会儿再来看看）")
	}
	for _, c := range cands {
		sc := 0.0
		if arr, ok := c.it["tags"].([]any); ok {
			for _, tv := range arr {
				t := asString(tv)
				sc += tagWeights[t]
			}
		}
		if uid := asString(c.it["userId"]); uid != "" {
			sc += artistWeights["id:"+uid] * 1.2
		}
		if uname := asString(c.it["userName"]); uname != "" {
			sc += artistWeights["name:"+uname] * 1.0
		}
		// 原搜索位置越靠前略微加分，保证有稳定排序
		sc += math.Max(0, 0.25-float64(c.order)*0.004)
		c.score = sc
	}
	list := make([]*cand, 0, len(cands))
	for _, c := range cands {
		list = append(list, c)
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].score != list[j].score {
			return list[i].score > list[j].score
		}
		if list[i].order != list[j].order {
			return list[i].order < list[j].order
		}
		return asString(list[i].it["id"]) > asString(list[j].it["id"])
	})
	if len(list) > 60 {
		list = list[:60]
	}
	data := make([]map[string]any, 0, len(list))
	for _, c := range list {
		data = append(data, c.it)
	}
	tagOut := make([]map[string]any, 0, 8)
	for i := 0; i < len(ts) && i < 8; i++ {
		tagOut = append(tagOut, map[string]any{"tag": ts[i].k, "weight": math.Round(ts[i].v*100) / 100})
	}
	artistOut := make([]map[string]any, 0, 4)
	for i := 0; i < len(as) && i < 4; i++ {
		name := artistNames[as[i].k]
		if name == "" {
			continue
		}
		artistOut = append(artistOut, map[string]any{"userName": name, "weight": math.Round(as[i].v*100) / 100})
	}
	out := map[string]any{
		"error": false,
		"body": map[string]any{
			"illustManga": map[string]any{"data": data, "total": len(cands), "lastPage": 1},
			"basedOn":     map[string]any{"tags": tagOut, "artists": artistOut},
			"historyCount": len(acc.History),
			"needHistory": false,
			"reason":      "",
		},
	}
	return json.Marshal(out)
}

