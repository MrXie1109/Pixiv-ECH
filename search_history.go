package main

// 搜索记录：保存每一次搜索（普通区/R-18 区、关键词/画师/作品），
// 纯本地 JSON 存储，供各个搜索入口展示与一键重搜。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type SearchHistoryItem struct {
	Q     string    `json:"q"`
	Zone  string    `json:"zone"`           // normal | r18
	Mode  string    `json:"mode"`           // keyword | artist | work
	Type  string    `json:"type,omitempty"` // all/illust/manga/ugoira/novel（关键词搜索的筛选）
	Order string    `json:"order,omitempty"`
	Scope string    `json:"scope,omitempty"`
	Label string    `json:"label,omitempty"` // 展示名（如画师名）
	At    time.Time `json:"at"`
	Count int       `json:"count"`
}

type searchHistoryFile struct {
	Items []SearchHistoryItem `json:"items"`
}

var searchHistMu sync.Mutex

const searchHistoryMax = 100

func searchHistoryPath() string {
	d, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(d, "pxvr-ech-search-history.json")
}

func loadSearchHistoryLocked() []SearchHistoryItem {
	p := searchHistoryPath()
	if p == "" {
		return []SearchHistoryItem{}
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return []SearchHistoryItem{}
	}
	var f searchHistoryFile
	if json.Unmarshal(b, &f) != nil || f.Items == nil {
		return []SearchHistoryItem{}
	}
	return f.Items
}

func saveSearchHistoryLocked(items []SearchHistoryItem) {
	p := searchHistoryPath()
	if p == "" {
		return
	}
	b, _ := json.Marshal(searchHistoryFile{Items: items})
	_ = os.WriteFile(p, b, 0o600)
}

func normalizeSearchHistoryItem(it SearchHistoryItem) SearchHistoryItem {
	it.Q = strings.TrimSpace(it.Q)
	if len([]rune(it.Q)) > 200 {
		it.Q = string([]rune(it.Q)[:200])
	}
	if it.Zone != "r18" {
		it.Zone = "normal"
	}
	switch it.Mode {
	case "artist", "work", "keyword":
	default:
		it.Mode = "keyword"
	}
	if len([]rune(it.Label)) > 120 {
		it.Label = string([]rune(it.Label)[:120])
	}
	return it
}

func searchHistorySame(a, b SearchHistoryItem) bool {
	return a.Zone == b.Zone && a.Mode == b.Mode && a.Q == b.Q &&
		a.Type == b.Type && a.Order == b.Order && a.Scope == b.Scope
}

func loadSearchHistory() []SearchHistoryItem {
	searchHistMu.Lock()
	defer searchHistMu.Unlock()
	return loadSearchHistoryLocked()
}

// addSearchHistory 记录一次搜索：相同条件的记录合并计数并置顶，最多保留 100 条。
func addSearchHistory(item SearchHistoryItem) []SearchHistoryItem {
	item = normalizeSearchHistoryItem(item)
	searchHistMu.Lock()
	defer searchHistMu.Unlock()
	items := loadSearchHistoryLocked()
	if item.Q == "" {
		return items
	}
	var old *SearchHistoryItem
	out := make([]SearchHistoryItem, 0, len(items)+1)
	for i := range items {
		if searchHistorySame(items[i], item) {
			h := items[i]
			old = &h
			continue
		}
		out = append(out, items[i])
	}
	if old != nil {
		item.Count = old.Count + 1
		if item.Label == "" {
			item.Label = old.Label
		}
	} else {
		item.Count = 1
	}
	item.At = time.Now()
	out = append([]SearchHistoryItem{item}, out...)
	if len(out) > searchHistoryMax {
		out = out[:searchHistoryMax]
	}
	saveSearchHistoryLocked(out)
	return out
}

func deleteSearchHistory(item SearchHistoryItem) []SearchHistoryItem {
	item = normalizeSearchHistoryItem(item)
	searchHistMu.Lock()
	defer searchHistMu.Unlock()
	items := loadSearchHistoryLocked()
	out := make([]SearchHistoryItem, 0, len(items))
	for _, it := range items {
		if searchHistorySame(it, item) {
			continue
		}
		out = append(out, it)
	}
	saveSearchHistoryLocked(out)
	return out
}

func clearSearchHistory() []SearchHistoryItem {
	searchHistMu.Lock()
	defer searchHistMu.Unlock()
	out := []SearchHistoryItem{}
	saveSearchHistoryLocked(out)
	return out
}
