package main

// 自建轻量浏览界面（只用官方页面做登录）：本地服务代理 Pixiv AJAX / 图片，
// 并提供排行榜、搜索、详情、浏览记录、推荐、独立的 R-18 分区。

import (
	"archive/zip"
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html
var uiFS embed.FS

type upstreamSearch struct {
	Error   bool   `json:"error"`
	Message string `json:"message"`
	Body    struct {
		IllustManga struct {
			Data     []map[string]any `json:"data"`
			Total    int              `json:"total"`
			LastPage int              `json:"lastPage"`
		} `json:"illustManga"`
		TagTranslation map[string]map[string]string `json:"tagTranslation"`
	} `json:"body"`
}

func asString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case json.Number:
		return t.String()
	case nil:
		return ""
	default:
		return fmt.Sprint(t)
	}
}

type uiCache struct {
	mu sync.Mutex
	m  map[string]uiCacheEntry
}
type uiCacheEntry struct {
	b   []byte
	exp time.Time
}

func newUICache() *uiCache { return &uiCache{m: map[string]uiCacheEntry{}} }
func (c *uiCache) get(k string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[k]
	if !ok || time.Now().After(e.exp) {
		return nil, false
	}
	return e.b, true
}
func (c *uiCache) set(k string, b []byte, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) > 200 {
		c.m = map[string]uiCacheEntry{}
	}
	c.m[k] = uiCacheEntry{b: b, exp: time.Now().Add(ttl)}
}

func openBrowser(u string) {
	if runtime.GOOS == "windows" {
		_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
		return
	}
	for _, name := range []string{"xdg-open", "open"} {
		if err := exec.Command(name, u).Start(); err == nil {
			return
		}
	}
}

// 简化版模糊搜索：三种模式合并去重 + 标签/标题/简介相关度重排。
func (w *wire) searchAggregate(q string, page int, r18 bool, order, artType, scope string) ([]byte, error) {
	modes := []string{"s_tag", "s_tag_full", "s_tc"}
	if scope == "tag" {
		modes = []string{"s_tag"}
	} else if scope == "tc" {
		modes = []string{"s_tc"}
	}
	switch order {
	case "date_d", "date", "popular_d", "popular_male_d", "popular_female_d":
	default:
		order = "date_d"
	}
	modeParam := "all"
	if r18 {
		modeParam = "r18"
	}
	type res struct {
		mode string
		js   upstreamSearch
		err  error
	}
	ch := make(chan res, len(modes))
	for _, mode := range modes {
		go func(mode string) {
			u := "https://www.pixiv.net/ajax/search/artworks/" + url.PathEscape(q) +
				"?word=" + url.QueryEscape(q) + "&order=" + order + "&mode=" + modeParam +
				"&p=" + strconv.Itoa(page) + "&s_mode=" + mode + "&type=all&lang=zh"
			body, _, err := w.getBody(u)
			var sj upstreamSearch
			if err == nil {
				err = json.Unmarshal(body, &sj)
				if err == nil && sj.Error {
					err = errors.New(sj.Message)
				}
			}
			ch <- res{mode, sj, err}
		}(mode)
	}
	var oks []res
	for i := 0; i < len(modes); i++ {
		r := <-ch
		if r.err == nil {
			oks = append(oks, r)
		}
	}
	if len(oks) == 0 {
		return nil, errors.New("搜索请求全部失败")
	}
	base := &oks[0]
	var tt map[string]map[string]string
	for i := range oks {
		if oks[i].mode == "s_tag" {
			base = &oks[i]
		}
		if len(tt) == 0 && len(oks[i].js.Body.TagTranslation) > 0 {
			tt = oks[i].js.Body.TagTranslation
		}
	}
	ql := strings.ToLower(q)
	score := map[string]float64{}
	items := map[string]map[string]any{}
	weight := map[string]float64{"s_tag": 12, "s_tag_full": 18, "s_tc": 10}
	for _, r := range oks {
		for i, it := range r.js.Body.IllustManga.Data {
			id := asString(it["id"])
			if id == "" {
				continue
			}
			xr := 0
			if v, ok := it["xRestrict"].(float64); ok {
				xr = int(v)
			}
			if (r18 && xr == 0) || (!r18 && xr != 0) {
				continue
			}
			if artType != "" && artType != "all" {
				want := map[string]string{"illust": "0", "manga": "1", "ugoira": "2"}[artType]
				if asString(it["illustType"]) != want {
					continue
				}
			}
			if _, ok := items[id]; !ok {
				items[id] = it
			}
			sc := weight[r.mode] + float64(maxInt(0, 20-i/3))
			if tags, ok := it["tags"].([]any); ok {
				for _, tv := range tags {
					t := strings.ToLower(asString(tv))
					if t == ql {
						sc += 40
					} else if strings.Contains(t, ql) || strings.Contains(ql, t) {
						sc += 12
					}
				}
			}
			if title := strings.ToLower(asString(it["title"])); strings.Contains(title, ql) {
				sc += 16
			}
			if desc := strings.ToLower(asString(it["description"])); strings.Contains(desc, ql) {
				sc += 5
			}
			score[id] += sc
		}
	}
	ids := make([]string, 0, len(items))
	for id := range items {
		ids = append(ids, id)
	}
	sort.SliceStable(ids, func(i, j int) bool {
		if score[ids[i]] != score[ids[j]] {
			return score[ids[i]] > score[ids[j]]
		}
		return ids[i] > ids[j]
	})
	// 官方 popular 排序对匿名/普通账号经常返回默认排序；这里对前排候选按收藏+点赞做本地热度重排（仅 top 24，带短缓存）。
	if strings.HasPrefix(order, "popular") && len(ids) > 0 {
		n := len(ids)
		if n > 24 {
			n = 24
		}
		hot := map[string]float64{}
		var mu sync.Mutex
		var wg sync.WaitGroup
		sem := make(chan struct{}, 8)
		for _, id := range ids[:n] {
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				body, _, err := w.getBody("https://www.pixiv.net/ajax/illust/" + id)
				if err != nil {
					return
				}
				var h struct {
					Body struct {
						BookmarkCount float64 `json:"bookmarkCount"`
						LikeCount     float64 `json:"likeCount"`
						ViewCount     float64 `json:"viewCount"`
					} `json:"body"`
				}
				if json.Unmarshal(body, &h) == nil {
					mu.Lock()
					hot[id] = h.Body.BookmarkCount*3 + h.Body.LikeCount + h.Body.ViewCount*0.01
					mu.Unlock()
				}
			}(id)
		}
		wg.Wait()
		sort.SliceStable(ids[:n], func(i, j int) bool {
			a, b := hot[ids[i]], hot[ids[j]]
			if a != b {
				return a > b
			}
			return score[ids[i]] > score[ids[j]]
		})
	}
	if len(ids) > 60 {
		ids = ids[:60]
	}
	data := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		data = append(data, items[id])
	}
	total, last := base.js.Body.IllustManga.Total, base.js.Body.IllustManga.LastPage
	if len(data) == 0 {
		total, last = 0, 0
	}
	out := map[string]any{"error": false, "body": map[string]any{
		"illustManga":    map[string]any{"data": data, "total": total, "lastPage": last},
		"tagTranslation": tt, "merged": true, "modes": modes, "r18": r18,
	}}
	return json.Marshal(out)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func cleanErr(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	low := strings.ToLower(msg)
	if strings.Contains(low, "<!doctype") || strings.Contains(low, "<html") || strings.Contains(low, "<title>") {
		code := ""
		if i := strings.Index(msg, "HTTP "); i >= 0 {
			if j := strings.Index(msg[i:], " "); j > 0 {
				code = strings.TrimSpace(strings.SplitN(msg[i+len("HTTP "):], " ", 2)[0])
			}
		}
		if strings.Contains(msg, "403") {
			return "HTTP 403：登录 Cookie 可能已失效或 Cloudflare 限制；请重新登录，并确认 Pixiv 设置已开启 R-18 显示"
		}
		if strings.Contains(msg, "404") {
			return "HTTP 404：需要有效登录，并确认 Pixiv 设置已开启 R-18 显示"
		}
		if code != "" {
			return "HTTP " + code + "：上游返回了 HTML 错误页"
		}
		return "上游返回了 HTML 错误页"
	}
	r := []rune(strings.TrimSpace(msg))
	if len(r) > 220 {
		msg = string(r[:220]) + "…"
	}
	return msg
}

func writeJSONError(wr http.ResponseWriter, code int, msg string) {
	wr.Header().Set("Content-Type", "application/json; charset=utf-8")
	wr.WriteHeader(code)
	_ = json.NewEncoder(wr).Encode(map[string]any{"error": msg})
}

// zipCapWriter 把流式写出的 ZIP 同时收集到内存，成功后可缓存供重复下载秒下。
type zipCapWriter struct {
	w   http.ResponseWriter
	buf bytes.Buffer
}

func (c *zipCapWriter) Header() http.Header         { return c.w.Header() }
func (c *zipCapWriter) WriteHeader(code int)        { c.w.WriteHeader(code) }
func (c *zipCapWriter) Flush()                      { if f, ok := c.w.(http.Flusher); ok { f.Flush() } }
func (c *zipCapWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 {
		c.buf.Write(p[:n])
	}
	return n, err
}

func cmdUI(w *wire, addr string, open bool) {
	cache := newUICache()
	loginProxy, perr := newECHLoginProxy(w)
	if perr != nil {
		fmt.Fprintln(os.Stderr, "登录代理初始化失败:", perr)
	}
	var pacURL string
	var loginMu sync.Mutex
	var loginCache struct {
		cookie, uid string
		ok, premium bool
		at          time.Time
	}
	getLogin := func(force bool) (bool, string, bool) {
		c := w.getCookie()
		if c == "" {
			return false, "", false
		}
		loginMu.Lock()
		if !force && loginCache.cookie == c && time.Since(loginCache.at) < 45*time.Second {
			ok, uid, prem := loginCache.ok, loginCache.uid, loginCache.premium
			loginMu.Unlock()
			return ok, uid, prem
		}
		loginMu.Unlock()
		ok, uid, prem := w.cookieStatus()
		loginMu.Lock()
		loginCache.cookie, loginCache.ok, loginCache.uid, loginCache.premium, loginCache.at = c, ok, uid, prem, time.Now()
		loginMu.Unlock()
		return ok, uid, prem
	}
	serveCached := func(wr http.ResponseWriter, r *http.Request, key, upstream string, ttl time.Duration) {
		if b, ok := cache.get(key); ok {
			wr.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = wr.Write(b)
			return
		}
		b, _, err := w.getBody(upstream)
		if err != nil {
			writeJSONError(wr, http.StatusBadGateway, cleanErr(err))
			return
		}
		cache.set(key, b, ttl)
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = wr.Write(b)
	}
	checkDigits := func(s string) string {
		for _, c := range s {
			if c < '0' || c > '9' {
				return ""
			}
		}
		return s
	}

	var zipMu sync.Mutex
	zipBusy := map[string]chan struct{}{}
	zipCache := map[string][]byte{}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(wr http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(wr, r)
			return
		}
		b, err := uiFS.ReadFile("web/index.html")
		if err != nil {
			http.Error(wr, "ui missing", 500)
			return
		}
		wr.Header().Set("Content-Type", "text/html; charset=utf-8")
		wr.Header().Set("Cache-Control", "no-store")
		_, _ = wr.Write(b)
	})
	mux.HandleFunc("/api/state", func(wr http.ResponseWriter, r *http.Request) {
		ip, el := w.getState()
		w.mu.RLock()
		edges := len(w.edges)
		w.mu.RUnlock()
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(wr).Encode(map[string]any{"ip": ip, "echLen": el, "edges": edges})
	})
	mux.HandleFunc("/api/cookie", func(wr http.ResponseWriter, r *http.Request) {
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		if r.Method == http.MethodPost {
			var req struct {
				Cookie string `json:"cookie"`
			}
			body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
			_ = json.Unmarshal(body, &req)
			c := normalizeCookie(req.Cookie)
			w.setCookie(c)
			_ = saveCookieSetting(c)
			ok, uid, prem := getLogin(true)
			_ = json.NewEncoder(wr).Encode(map[string]any{"ok": true, "set": c != "", "preview": maskCookie(c), "loggedIn": ok, "userId": uid, "premium": prem})
			return
		}
		c := w.getCookie()
		ok, uid, prem := false, "", false
		if c != "" {
			ok, uid, prem = getLogin(r.URL.Query().Get("refresh") == "1")
		}
		_ = json.NewEncoder(wr).Encode(map[string]any{"set": c != "", "preview": maskCookie(c), "loggedIn": ok, "userId": uid, "premium": prem})
	})
	mux.HandleFunc("/proxy.pac", func(wr http.ResponseWriter, r *http.Request) {
		if loginProxy == nil {
			http.Error(wr, "unavailable", 503)
			return
		}
		wr.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		_, _ = io.WriteString(wr, loginProxy.pacScript())
	})
	mux.HandleFunc("/api/ech-login/start", func(wr http.ResponseWriter, r *http.Request) {
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		if r.Method != http.MethodPost {
			writeJSONError(wr, 405, "POST only")
			return
		}
		if loginProxy == nil || pacURL == "" {
			writeJSONError(wr, 503, "登录代理不可用")
			return
		}
		loginProxy.resetCookies()
		cmd, err := startECHLoginBrowser(loginProxy, pacURL, "login")
		if err != nil {
			writeJSONError(wr, 500, err.Error())
			return
		}
		if cmd != nil {
			go func() { _ = cmd.Wait() }()
		}
		_, _ = wr.Write([]byte(`{"ok":true}` + "\n"))
	})
	mux.HandleFunc("/api/rank", func(wr http.ResponseWriter, r *http.Request) {
		mode := r.URL.Query().Get("mode")
		if mode == "" || mode == "original" {
			// Pixiv 已经没有 illust 的原创排行榜（original 返回 404），旧的 original 链接回退到日榜。
			mode = "daily"
		}
		page := r.URL.Query().Get("page")
		if page == "" {
			page = "1"
		}
		up := "https://www.pixiv.net/ranking.php?mode=" + url.QueryEscape(mode) + "&content=illust&format=json&p=" + url.QueryEscape(page)
		serveCached(wr, r, "rank|"+mode+"|"+page, up, 3*time.Minute)
	})
	mux.HandleFunc("/api/search", func(wr http.ResponseWriter, r *http.Request) {
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if q == "" {
			writeJSONError(wr, 400, "缺少搜索关键词")
			return
		}
		page := r.URL.Query().Get("page")
		if page == "" {
			page = "1"
		}
		order, artType, scope := r.URL.Query().Get("order"), r.URL.Query().Get("type"), r.URL.Query().Get("scope")
		if order == "" {
			order = "date_d"
		}
		if artType == "" {
			artType = "all"
		}
		key := "search|" + strings.ToLower(q) + "|" + page + "|" + order + "|" + artType + "|" + scope
		if b, ok := cache.get(key); ok {
			wr.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = wr.Write(b)
			return
		}
		b, err := w.searchAggregate(q, atoiDefault(page, 1), false, order, artType, scope)
		if err != nil {
			writeJSONError(wr, 502, cleanErr(err))
			return
		}
		cache.set(key, b, 5*time.Minute)
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = wr.Write(b)
	})
	mux.HandleFunc("/api/illust", func(wr http.ResponseWriter, r *http.Request) {
		id := checkDigits(r.URL.Query().Get("id"))
		if id == "" {
			writeJSONError(wr, 400, "作品 ID 必须是数字")
			return
		}
		serveCached(wr, r, "illust|"+id, "https://www.pixiv.net/ajax/illust/"+id, 10*time.Minute)
	})
	mux.HandleFunc("/api/pages", func(wr http.ResponseWriter, r *http.Request) {
		id := checkDigits(r.URL.Query().Get("id"))
		if id == "" {
			writeJSONError(wr, 400, "作品 ID 必须是数字")
			return
		}
		serveCached(wr, r, "pages|"+id, "https://www.pixiv.net/ajax/illust/"+id+"/pages", 10*time.Minute)
	})
	mux.HandleFunc("/api/zip", func(wr http.ResponseWriter, r *http.Request) {
		id := checkDigits(r.URL.Query().Get("id"))
		if id == "" {
			http.Error(wr, "bad id", 400)
			return
		}
		serveZipBytes := func(data []byte) {
			wr.Header().Set("Content-Type", "application/zip")
			wr.Header().Set("Content-Disposition", `attachment; filename="pixiv_`+id+`.zip"`)
			wr.Header().Set("Content-Length", strconv.Itoa(len(data)))
			_, _ = wr.Write(data)
		}
		// 同一作品打包好的 ZIP 缓存：再次点击直接秒下，不报错也不重复抢带宽。
		// 如果同一作品正在打包：等它完成然后从缓存返回（不返回错误页）。
		var myCh chan struct{}
		for {
			zipMu.Lock()
			if data, ok := zipCache[id]; ok {
				zipMu.Unlock()
				serveZipBytes(data)
				return
			}
			if ch := zipBusy[id]; ch != nil {
				zipMu.Unlock()
				select {
				case <-ch:
					continue
				case <-r.Context().Done():
					return
				}
			}
			myCh = make(chan struct{})
			zipBusy[id] = myCh
			zipMu.Unlock()
			break
		}
		defer func() {
			zipMu.Lock()
			if zipBusy[id] == myCh {
				delete(zipBusy, id)
			}
			close(myCh)
			zipMu.Unlock()
		}()
		capw := &zipCapWriter{w: wr}
		wr = capw
		var zipFailMu sync.Mutex
		zipFailed := false
		markFail := func() {
			zipFailMu.Lock()
			zipFailed = true
			zipFailMu.Unlock()
		}
		// 用户主动点的「下载原图压缩包」属于前台任务：按高优先级拉取，不被其它图片请求饿死。
		imgHighEnter()
		defer imgHighLeave()
		zipStart := time.Now()
		accelLog("zip start id=%s", id)

		b, _, err := w.getBody("https://www.pixiv.net/ajax/illust/" + id)
		if err != nil {
			writeJSONError(wr, 502, cleanErr(err))
			return
		}
		var info struct {
			Body struct {
				IllustType int `json:"illustType"`
			} `json:"body"`
		}
		_ = json.Unmarshal(b, &info)
		if info.Body.IllustType == 2 {
			mb, _, err := w.getBody("https://www.pixiv.net/ajax/illust/" + id + "/ugoira_meta")
			if err != nil {
				writeJSONError(wr, 502, cleanErr(err))
				return
			}
			var meta struct {
				Body struct {
					Src         string `json:"src"`
					OriginalSrc string `json:"originalSrc"`
				} `json:"body"`
			}
			_ = json.Unmarshal(mb, &meta)
			su := meta.Body.OriginalSrc
			if su == "" {
				su = meta.Body.Src
			}
			zb, _, err := w.fetchImagePrio(r.Context(), su, false)
			if err != nil {
				writeJSONError(wr, 502, cleanErr(err))
				return
			}
			wr.Header().Set("Content-Type", "application/zip")
			wr.Header().Set("Content-Disposition", `attachment; filename="pixiv_`+id+`.zip"`)
			wr.Header().Set("Content-Length", strconv.Itoa(len(zb)))
			_, _ = wr.Write(zb)
			return
		}
		pb, _, err := w.getBody("https://www.pixiv.net/ajax/illust/" + id + "/pages")
		if err != nil {
			writeJSONError(wr, 502, cleanErr(err))
			return
		}
		var pages struct {
			Body []struct {
				Urls struct {
					Original string `json:"original"`
				} `json:"urls"`
			} `json:"body"`
		}
		_ = json.Unmarshal(pb, &pages)
		if len(pages.Body) == 0 {
			http.Error(wr, "no pages", 404)
			return
		}
		// 先并行探测每页原图大小（Range: bytes=0-0），用来计算 ZIP 总大小 → 设置 Content-Length，
		// 浏览器才能显示总大小和进度条。
		extOf := func(u string) string {
			low := strings.ToLower(u)
			if strings.HasSuffix(low, ".png") {
				return ".png"
			}
			if strings.HasSuffix(low, ".gif") {
				return ".gif"
			}
			return ".jpg"
		}
		names := make([]string, len(pages.Body))
		sizes := make([]int64, len(pages.Body))
		for i, pg := range pages.Body {
			names[i] = fmt.Sprintf("%s_p%d%s", id, i+1, extOf(pg.Urls.Original))
		}
		{
			sem := make(chan struct{}, 8)
			var wg sync.WaitGroup
			for i := range pages.Body {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					sz, err := w.imageSize(r.Context(), pages.Body[i].Urls.Original)
					if err == nil && sz > 0 {
						sizes[i] = sz
					}
				}(i)
			}
			wg.Wait()
		}
		// Go archive/zip 用 Store + data descriptor 时每个文件的精确开销：
		// local header 30 + 文件名 + 数据 + data descriptor 16；central directory 46 + 文件名；EOCD 22。
		zipTotal := int64(22)
		sizeKnown := true
		for i := range pages.Body {
			if sizes[i] <= 0 {
				sizeKnown = false
				break
			}
			zipTotal += int64(30+len(names[i])+int(sizes[i])+16) + int64(46+len(names[i]))
		}
		if sizeKnown {
			wr.Header().Set("Content-Length", strconv.FormatInt(zipTotal, 10))
		}
		// 流式 ZIP：立刻 flush 响应头，浏览器马上开始下载并显示总大小/进度条。
		// 第 1 页边下边写（拿到第一块就出字节）；其余页面并行下载，完成一页就立刻写入 ZIP
		// （ZIP 条目顺序不影响解压），让进度条持续前进而不是等最慢的页。
		wr.Header().Set("Content-Type", "application/zip")
		wr.Header().Set("Content-Disposition", `attachment; filename="pixiv_`+id+`.zip"`)
		wr.WriteHeader(http.StatusOK)
		flusher, _ := wr.(http.Flusher)
		flushAll := func() {
			if flusher != nil {
				flusher.Flush()
			}
		}
		flushAll()
		zw := zip.NewWriter(wr)
		ctxZip, cancelZip := context.WithTimeout(r.Context(), 8*time.Minute)
		defer cancelZip()
		var zipWriteMu sync.Mutex
		// 第 1 页：流式写入
		if fw0, e0 := zw.CreateHeader(&zip.FileHeader{Name: names[0], Method: zip.Store}); e0 == nil {
			t0 := time.Now()
			n0, err0 := w.fetchImageStream(ctxZip, pages.Body[0].Urls.Original, fw0, flushAll)
			accelLog("zip page 1 streamed bytes=%d err=%v dur=%s", n0, err0, time.Since(t0).Round(time.Millisecond))
			if err0 != nil {
				markFail()
			}
		} else {
			markFail()
		}
		// 其余页面并行下载，完成即写入
		sem := make(chan struct{}, 4)
		var wg sync.WaitGroup
		for i := 1; i < len(pages.Body); i++ {
			wg.Add(1)
			go func(i int, u string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				t0 := time.Now()
				data, _, err := w.fetchImagePrio(ctxZip, u, false)
				accelLog("zip page %d done bytes=%d err=%v dur=%s", i+1, len(data), err, time.Since(t0).Round(time.Millisecond))
				if err != nil || len(data) == 0 {
					markFail()
					return
				}
				zipWriteMu.Lock()
				fw, e := zw.CreateHeader(&zip.FileHeader{Name: names[i], Method: zip.Store})
				if e == nil {
					_, _ = fw.Write(data)
				}
				zipWriteMu.Unlock()
				flushAll()
			}(i, pages.Body[i].Urls.Original)
		}
		wg.Wait()
		_ = zw.Close()
		flushAll()
		accelLog("zip done id=%s pages=%d dur=%s", id, len(pages.Body), time.Since(zipStart).Round(time.Millisecond))
		zipFailMu.Lock()
		okAll := !zipFailed
		zipFailMu.Unlock()
		if okAll && capw.buf.Len() > 0 {
			zipMu.Lock()
			if len(zipCache) >= 3 {
				zipCache = map[string][]byte{}
			}
			zipCache[id] = capw.buf.Bytes()
			zipMu.Unlock()
		}
	})
	mux.HandleFunc("/api/artist", func(wr http.ResponseWriter, r *http.Request) {
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		id := checkDigits(r.URL.Query().Get("id"))
		if id == "" {
			writeJSONError(wr, 400, "画师 ID 必须是数字")
			return
		}
		key := "artist|" + id
		if b, ok := cache.get(key); ok {
			_, _ = wr.Write(b)
			return
		}
		body, _, err := w.getBody("https://www.pixiv.net/ajax/user/" + id + "/profile/top?lang=zh")
		if err != nil {
			writeJSONError(wr, 502, cleanErr(err))
			return
		}
		var src struct {
			Error   bool           `json:"error"`
			Message string         `json:"message"`
			Body    map[string]any `json:"body"`
		}
		if err := json.Unmarshal(body, &src); err != nil {
			writeJSONError(wr, 502, "解析画师作品失败")
			return
		}
		if src.Error {
			writeJSONError(wr, 502, src.Message)
			return
		}
		items := make([]map[string]any, 0)
		// Pixiv 的 illusts/manga 在有作品时是对象，没作品时有时返回 []。两种都兼容。
		for _, key := range []string{"illusts", "manga"} {
			switch t := src.Body[key].(type) {
			case map[string]any:
				for _, v := range t {
					if m, ok := v.(map[string]any); ok {
						items = append(items, m)
					}
				}
			case []any:
				for _, v := range t {
					if m, ok := v.(map[string]any); ok {
						items = append(items, m)
					}
				}
			}
		}
		sort.SliceStable(items, func(i, j int) bool { return asString(items[i]["createDate"]) > asString(items[j]["createDate"]) })
		userName, avatar := "", ""
		if len(items) > 0 {
			userName, avatar = asString(items[0]["userName"]), asString(items[0]["profileImageUrl"])
		}
		out, _ := json.Marshal(map[string]any{"error": false, "body": map[string]any{"data": items, "userId": id, "userName": userName, "avatar": avatar}})
		cache.set(key, out, 5*time.Minute)
		_, _ = wr.Write(out)
	})
	type ugoiraSet struct {
		frames [][]byte
		delays []int
		width  int
		height int
	}
	ugoMu := sync.Mutex{}
	ugoCache := map[string]*ugoiraSet{}
	mux.HandleFunc("/api/ugoira", func(wr http.ResponseWriter, r *http.Request) {
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		id := checkDigits(r.URL.Query().Get("id"))
		if id == "" {
			writeJSONError(wr, 400, "ID 必须是数字")
			return
		}
		ugoMu.Lock()
		us := ugoCache[id]
		ugoMu.Unlock()
		if us == nil {
			body, _, err := w.getBody("https://www.pixiv.net/ajax/illust/" + id + "/ugoira_meta")
			if err != nil {
				writeJSONError(wr, 502, cleanErr(err))
				return
			}
			var meta struct {
				Error   bool   `json:"error"`
				Message string `json:"message"`
				Body    struct {
					Src         string `json:"src"`
					OriginalSrc string `json:"originalSrc"`
					MimeType    string `json:"mime_type"`
					Frames      []struct {
						File  string `json:"file"`
						Delay int    `json:"delay"`
					} `json:"frames"`
				} `json:"body"`
			}
			if err := json.Unmarshal(body, &meta); err != nil || meta.Error {
				writeJSONError(wr, 502, cleanErr(err))
				return
			}
			zipURL := meta.Body.OriginalSrc
			if zipURL == "" {
				zipURL = meta.Body.Src
			}
			zb, _, err := w.getBody(zipURL)
			if err != nil {
				writeJSONError(wr, 502, cleanErr(err))
				return
			}
			zr, err := zip.NewReader(bytes.NewReader(zb), int64(len(zb)))
			if err != nil {
				writeJSONError(wr, 502, "动图 zip 解析失败")
				return
			}
			files := map[string]*zip.File{}
			for _, f := range zr.File {
				files[f.Name] = f
			}
			us = &ugoiraSet{}
			for _, fr := range meta.Body.Frames {
				zf := files[fr.File]
				if zf == nil {
					continue
				}
				rc, err := zf.Open()
				if err != nil {
					continue
				}
				b, _ := io.ReadAll(rc)
				_ = rc.Close()
				us.frames = append(us.frames, b)
				us.delays = append(us.delays, fr.Delay)
			}
			if len(us.frames) == 0 {
				writeJSONError(wr, 502, "动图帧为空")
				return
			}
			ugoMu.Lock()
			ugoCache[id] = us
			ugoMu.Unlock()
		}
		frames := make([]map[string]any, len(us.frames))
		for i, d := range us.delays {
			frames[i] = map[string]any{"url": "/api/ugoira/frame?id=" + id + "&i=" + strconv.Itoa(i), "delay": d}
		}
		out, _ := json.Marshal(map[string]any{"error": false, "body": map[string]any{"frames": frames, "width": us.width, "height": us.height}})
		_, _ = wr.Write(out)
	})
	mux.HandleFunc("/api/ugoira/frame", func(wr http.ResponseWriter, r *http.Request) {
		id := checkDigits(r.URL.Query().Get("id"))
		i := atoiDefault(r.URL.Query().Get("i"), -1)
		ugoMu.Lock()
		us := ugoCache[id]
		ugoMu.Unlock()
		if us == nil || i < 0 || i >= len(us.frames) {
			http.Error(wr, "no frame", 404)
			return
		}
		wr.Header().Set("Content-Type", "image/jpeg")
		wr.Header().Set("Cache-Control", "public, max-age=604800")
		_, _ = wr.Write(us.frames[i])
	})
	mux.HandleFunc("/api/novel/search", func(wr http.ResponseWriter, r *http.Request) {
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if q == "" {
			writeJSONError(wr, 400, "缺少关键词")
			return
		}
		page := r.URL.Query().Get("page")
		if page == "" {
			page = "1"
		}
		order := r.URL.Query().Get("order")
		switch order {
		case "date_d", "date", "popular_d", "popular_male_d", "popular_female_d":
		default:
			order = "date_d"
		}
		smode := "s_tag"
		if r.URL.Query().Get("scope") == "tc" {
			smode = "s_tc"
		}
		modeParam := "all"
		if r.URL.Query().Get("r18") == "1" {
			modeParam = "r18"
		}
		key := "novelsearch|" + strings.ToLower(q) + "|" + page + "|" + order + "|" + smode + "|" + modeParam
		if b, ok := cache.get(key); ok {
			wr.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = wr.Write(b)
			return
		}
		up := "https://www.pixiv.net/ajax/search/novels/" + url.PathEscape(q) + "?word=" + url.QueryEscape(q) +
			"&order=" + order + "&mode=" + modeParam + "&p=" + url.QueryEscape(page) + "&s_mode=" + smode + "&type=all&lang=zh"
		b, _, err := w.getBody(up)
		if err != nil {
			writeJSONError(wr, 502, cleanErr(err))
			return
		}
		cache.set(key, b, 5*time.Minute)
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = wr.Write(b)
	})
	mux.HandleFunc("/api/novel", func(wr http.ResponseWriter, r *http.Request) {
		id := checkDigits(r.URL.Query().Get("id"))
		if id == "" {
			writeJSONError(wr, 400, "小说 ID 必须是数字")
			return
		}
		serveCached(wr, r, "novel|"+id, "https://www.pixiv.net/ajax/novel/"+id, 10*time.Minute)
	})
	mux.HandleFunc("/api/image", func(wr http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("url")
		pu, err := url.Parse(target)
		if err != nil || pu.Scheme != "https" || pu.Host != "i.pximg.net" {
			http.Error(wr, "bad image url", 400)
			return
		}
		// 优先级：prio=low 为原图/大图；其它（缩略图/小预览/未指定）为高优先级。
		// 高优先级请求在跑时，低优先级分块会暂停；高优先级结束后自动续传。
		low := r.URL.Query().Get("prio") == "low"
		ctx := r.Context()
		if !low {
			imgHighEnter()
			defer imgHighLeave()
		}
		data, ct, err := w.fetchImagePrio(ctx, target, low)
		if err != nil {
			http.Error(wr, err.Error(), 502)
			return
		}
		if ct != "" {
			wr.Header().Set("Content-Type", ct)
		}
		wr.Header().Set("Content-Length", strconv.Itoa(len(data)))
		wr.Header().Set("Cache-Control", "public, max-age=604800")
		if r.URL.Query().Get("dl") == "1" {
			wr.Header().Set("Content-Disposition", "attachment")
		}
		_, _ = wr.Write(data)
	})
	mux.HandleFunc("/api/search-history", func(wr http.ResponseWriter, r *http.Request) {
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		wr.Header().Set("Cache-Control", "no-store")
		if r.Method == http.MethodPost {
			var item SearchHistoryItem
			body, _ := io.ReadAll(io.LimitReader(r.Body, 32<<10))
			if err := json.Unmarshal(body, &item); err != nil {
				writeJSONError(wr, 400, err.Error())
				return
			}
			_ = json.NewEncoder(wr).Encode(map[string]any{"items": addSearchHistory(item)})
			return
		}
		_ = json.NewEncoder(wr).Encode(map[string]any{"items": loadSearchHistory()})
	})
	mux.HandleFunc("/api/search-history/delete", func(wr http.ResponseWriter, r *http.Request) {
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		if r.Method != http.MethodPost {
			writeJSONError(wr, 405, "POST only")
			return
		}
		var item SearchHistoryItem
		body, _ := io.ReadAll(io.LimitReader(r.Body, 16<<10))
		_ = json.Unmarshal(body, &item)
		_ = json.NewEncoder(wr).Encode(map[string]any{"items": deleteSearchHistory(item)})
	})
	mux.HandleFunc("/api/search-history/clear", func(wr http.ResponseWriter, r *http.Request) {
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		if r.Method != http.MethodPost {
			writeJSONError(wr, 405, "POST only")
			return
		}
		_ = json.NewEncoder(wr).Encode(map[string]any{"items": clearSearchHistory()})
	})
	mux.HandleFunc("/api/account", func(wr http.ResponseWriter, r *http.Request) {
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		acc := loadOrCreateAccount()
		ensureLocalAccountCookie(wr, r, acc)
		_ = json.NewEncoder(wr).Encode(acc)
	})
	mux.HandleFunc("/api/history", func(wr http.ResponseWriter, r *http.Request) {
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		if r.Method != http.MethodPost {
			writeJSONError(wr, 405, "POST only")
			return
		}
		var item HistoryItem
		body, _ := io.ReadAll(io.LimitReader(r.Body, 256<<10))
		if err := json.Unmarshal(body, &item); err != nil {
			writeJSONError(wr, 400, err.Error())
			return
		}
		acc := addHistory(item)
		ensureLocalAccountCookie(wr, r, acc)
		_ = json.NewEncoder(wr).Encode(acc)
	})
	mux.HandleFunc("/api/history/delete", func(wr http.ResponseWriter, r *http.Request) {
		var req struct{ ID string `json:"id"` }
		body, _ := io.ReadAll(io.LimitReader(r.Body, 16<<10))
		_ = json.Unmarshal(body, &req)
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(wr).Encode(deleteHistoryItem(req.ID))
	})
	mux.HandleFunc("/api/history/clear", func(wr http.ResponseWriter, r *http.Request) {
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(wr).Encode(clearHistoryItems())
	})
	mux.HandleFunc("/api/recommend", func(wr http.ResponseWriter, r *http.Request) {
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		acc := loadOrCreateAccount()
		ensureLocalAccountCookie(wr, r, acc)
		b, err := w.recommendFromHistory(acc)
		if err != nil {
			writeJSONError(wr, 502, cleanErr(err))
			return
		}
		_, _ = wr.Write(b)
	})
	mux.HandleFunc("/api/r18/rank", func(wr http.ResponseWriter, r *http.Request) {
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		if ok, _, _ := getLogin(false); !ok {
			wr.WriteHeader(401)
			_ = json.NewEncoder(wr).Encode(map[string]any{"error": "R-18 需要已登录的 Pixiv Cookie；点右上角登录（登录后还需在 Pixiv 设置里开启 R-18 显示）", "needLogin": true})
			return
		}
		mode := r.URL.Query().Get("mode")
		if mode == "" {
			mode = "daily"
		}
		if !strings.HasSuffix(mode, "_r18") {
			mode += "_r18"
		}
		page := r.URL.Query().Get("page")
		if page == "" {
			page = "1"
		}
		up := "https://www.pixiv.net/ranking.php?mode=" + url.QueryEscape(mode) + "&content=illust&format=json&p=" + url.QueryEscape(page)
		serveCached(wr, r, "r18rank|"+mode+"|"+page, up, 2*time.Minute)
	})
	mux.HandleFunc("/api/r18/search", func(wr http.ResponseWriter, r *http.Request) {
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		if ok, _, _ := getLogin(false); !ok {
			wr.WriteHeader(401)
			_ = json.NewEncoder(wr).Encode(map[string]any{"error": "R-18 需要已登录的 Pixiv Cookie；点右上角登录（登录后还需在 Pixiv 设置里开启 R-18 显示）", "needLogin": true})
			return
		}
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if q == "" {
			writeJSONError(wr, 400, "缺少关键词")
			return
		}
		page := r.URL.Query().Get("page")
		if page == "" {
			page = "1"
		}
		order, artType, scope := r.URL.Query().Get("order"), r.URL.Query().Get("type"), r.URL.Query().Get("scope")
		if order == "" {
			order = "date_d"
		}
		if artType == "" {
			artType = "all"
		}
		key := "r18search|" + strings.ToLower(q) + "|" + page + "|" + order + "|" + artType + "|" + scope
		if b, ok := cache.get(key); ok {
			_, _ = wr.Write(b)
			return
		}
		b, err := w.searchAggregate(q, atoiDefault(page, 1), true, order, artType, scope)
		if err != nil {
			writeJSONError(wr, 502, cleanErr(err))
			return
		}
		cache.set(key, b, 3*time.Minute)
		_, _ = wr.Write(b)
	})
	mux.HandleFunc("/api/quit", func(wr http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			wr.WriteHeader(405)
			return
		}
		_, _ = wr.Write([]byte(`{"ok":true}` + "\n"))
		go func() { time.Sleep(150 * time.Millisecond); os.Exit(0) }()
	})

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		host, portStr, e := net.SplitHostPort(addr)
		if e == nil {
			if p0, e2 := strconv.Atoi(portStr); e2 == nil {
				for p := p0 + 1; p <= p0+20; p++ {
					if l2, e3 := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(p))); e3 == nil {
						ln, err = l2, nil
						break
					}
				}
			}
		}
		if err != nil {
			fatal(fmt.Errorf("监听 %s 失败: %w", addr, err))
		}
	}
	shown := normalizeShownAddr(ln.Addr().String())
	u := "http://" + shown
	pacURL = u + "/proxy.pac"
	fmt.Println("Pixiv-ECH 自建界面已启动 →", u)
	ip, _ := w.getState()
	fmt.Println("ECH 线路:", ip)
	if open {
		openBrowser(u)
	}
	if err := http.Serve(ln, mux); err != nil {
		fatal(err)
	}
}

func atoiDefault(s string, def int) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}
