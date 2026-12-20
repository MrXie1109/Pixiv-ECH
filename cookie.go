package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type cookieStore struct {
	Cookie string `json:"cookie"`
}

func cookieFilePath() string {
	d, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(d, "pxvr-ech-cookie.json")
}

func loadSavedCookie() string {
	p := cookieFilePath()
	if p == "" {
		return ""
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	var st cookieStore
	if json.Unmarshal(b, &st) != nil {
		return ""
	}
	return normalizeCookie(st.Cookie)
}

func saveCookieSetting(c string) error {
	p := cookieFilePath()
	if p == "" {
		return nil
	}
	b, _ := json.Marshal(cookieStore{Cookie: c})
	return os.WriteFile(p, b, 0o600)
}

// normalizeCookie 清理从浏览器复制来的 Cookie 文本（去掉 "Cookie:" 前缀、换行等）。
func normalizeCookie(s string) string {
	s = strings.TrimSpace(s)
	for _, prefix := range []string{"Cookie:", "cookie:"} {
		if strings.HasPrefix(s, prefix) {
			s = strings.TrimSpace(strings.TrimPrefix(s, prefix))
		}
	}
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	// 去掉多余空格（Cookie 的各段用 "; " 连接即可）
	parts := strings.Split(s, ";")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "; ")
}

func maskCookie(s string) string {
	if s == "" {
		return ""
	}
	// 只露出前 16 个字符，避免在 UI / 日志里回显完整会话
	if len(s) > 16 {
		return s[:16] + "…（长度 " + itoa(len(s)) + " 字符）"
	}
	return s[:minInt(len(s), 6)] + "…"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (w *wire) getCookie() string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.cookie
}

func (w *wire) setCookie(s string) {
	w.mu.Lock()
	w.cookie = s
	w.mu.Unlock()
}

var reHomeUserID = regexp.MustCompile(`"userId":"([0-9]+)"`)

// cookieStatus 通过抓取 Pixiv 首页 HTML 里的 isLoggedIn / gaUserData.userId 判断 Cookie 是否有效。
func (w *wire) cookieStatus() (loggedIn bool, uid string, premium bool) {
	body, _, err := w.getBody("https://www.pixiv.net/")
	if err != nil {
		return false, "", false
	}
	s := string(body)
	if !strings.Contains(s, `"isLoggedIn":true`) {
		return false, "", false
	}
	if m := reHomeUserID.FindStringSubmatch(s); m != nil {
		uid = m[1]
	}
	if strings.Contains(s, `"premium":true`) {
		premium = true
	}
	return true, uid, premium
}
