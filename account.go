package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 本地伪账号：没有密码、没有服务器，只在本地存一个身份和浏览记录。
// 浏览器里用一个本地 Cookie（pxvr_local_uid）标识这个账号。

type HistoryItem struct {
	ID       string    `json:"id"`
	Title    string    `json:"title"`
	UserName string    `json:"userName"`
	UserID   string    `json:"userId"`
	Tags     []string  `json:"tags"`
	Thumb    string    `json:"thumb"`
	ViewedAt time.Time `json:"viewedAt"`
	Count    int       `json:"count"`
	R18      bool      `json:"r18,omitempty"`
}

type LocalAccount struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	CreatedAt time.Time     `json:"createdAt"`
	History   []HistoryItem `json:"history"`
}

var accountMu sync.Mutex

func accountFilePath() string {
	d, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(d, "pxvr-ech-account.json")
}

func newAccountID() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "u" + hex.EncodeToString([]byte(time.Now().Format("150405")))[:8]
	}
	return "u" + hex.EncodeToString(b)
}

func loadOrCreateAccountLocked() LocalAccount {
	p := accountFilePath()
	if p != "" {
		if b, err := os.ReadFile(p); err == nil {
			var a LocalAccount
			if json.Unmarshal(b, &a) == nil && a.ID != "" {
				if a.History == nil {
					a.History = []HistoryItem{}
				}
				return a
			}
		}
	}
	id := newAccountID()
	a := LocalAccount{
		ID:        id,
		Name:      "本地游客 " + strings.TrimPrefix(id, "u"),
		CreatedAt: time.Now(),
		History:   []HistoryItem{},
	}
	saveAccountLocked(a)
	return a
}

func saveAccountLocked(a LocalAccount) {
	p := accountFilePath()
	if p == "" {
		return
	}
	b, _ := json.MarshalIndent(a, "", "  ")
	_ = os.WriteFile(p, b, 0o600)
}

func loadOrCreateAccount() LocalAccount {
	accountMu.Lock()
	defer accountMu.Unlock()
	return loadOrCreateAccountLocked()
}

func ensureLocalAccountCookie(wr http.ResponseWriter, r *http.Request, acc LocalAccount) {
	c, err := r.Cookie("pxvr_local_uid")
	if err == nil && c.Value == acc.ID {
		return
	}
	http.SetCookie(wr, &http.Cookie{
		Name:     "pxvr_local_uid",
		Value:    acc.ID,
		Path:     "/",
		MaxAge:   365 * 24 * 3600,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// addHistory 把一次浏览写入本地账号的浏览记录（同一作品累加次数、刷新时间、置顶）。
func addHistory(item HistoryItem) LocalAccount {
	accountMu.Lock()
	defer accountMu.Unlock()
	acc := loadOrCreateAccountLocked()
	item.ID = strings.TrimSpace(item.ID)
	if item.ID == "" || item.R18 {
		return acc
	}
	var old *HistoryItem
	rest := make([]HistoryItem, 0, len(acc.History))
	for i := range acc.History {
		if acc.History[i].ID == item.ID {
			h := acc.History[i]
			old = &h
			continue
		}
		rest = append(rest, acc.History[i])
	}
	if old != nil {
		item.Count = old.Count + 1
		if item.Title == "" {
			item.Title = old.Title
		}
		if item.UserName == "" {
			item.UserName = old.UserName
		}
		if item.UserID == "" {
			item.UserID = old.UserID
		}
		if len(item.Tags) == 0 {
			item.Tags = old.Tags
		}
		if item.Thumb == "" {
			item.Thumb = old.Thumb
		}
	} else {
		item.Count = 1
	}
	item.ViewedAt = time.Now()
	if item.Tags == nil {
		item.Tags = []string{}
	}
	acc.History = append([]HistoryItem{item}, rest...)
	if len(acc.History) > 300 {
		acc.History = acc.History[:300]
	}
	saveAccountLocked(acc)
	return acc
}

func deleteHistoryItem(id string) LocalAccount {
	accountMu.Lock()
	defer accountMu.Unlock()
	acc := loadOrCreateAccountLocked()
	out := acc.History[:0]
	for _, h := range acc.History {
		if h.ID != id {
			out = append(out, h)
		}
	}
	acc.History = out
	saveAccountLocked(acc)
	return acc
}

func clearHistoryItems() LocalAccount {
	accountMu.Lock()
	defer accountMu.Unlock()
	acc := loadOrCreateAccountLocked()
	acc.History = []HistoryItem{}
	saveAccountLocked(acc)
	return acc
}
