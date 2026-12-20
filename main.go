// pxvr-ech：一个不依赖 PXVR 服务器的 Pixiv 网页客户端。
//
// 连接方法（从 PXVR 的 RustEchTransport 与开源 Pix-EzViewer 提炼）：
//  1. 用 DoH 查询 cloudflare-ech.com 的 HTTPS(65) 记录，取得 Cloudflare 的
//     ECHConfigList（public_name = cloudflare-ech.com）和 ipv4hint；
//  2. 把 TLS 1.3 的 ClientHello 用 ECH 加密后发往 Cloudflare 边缘 IP，
//     外层 SNI 只是 cloudflare-ech.com，内层 SNI 才是 www.pixiv.net /
//     app-api.pixiv.net / i.pximg.net 等真实域名——GFW 看不到内层 SNI；
//  3. 证书仍按真实域名正常校验；
//  4. 图片必须带 Referer: https://www.pixiv.net/。
//
// 本程序只用 Go 标准库（需要 Go 1.26+ 的 crypto/tls ECH 支持）。
package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	userAgent   = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	pixivRef    = "https://www.pixiv.net/"
	fallbackECH = "AEX+DQBBNQAgACBzuIC0wBFcae2lN2GALjl8amGPFwyQ42+SlGTLI4mgEQAEAAEAAQASY2xvdWRmbGFyZS1lY2guY29tAAA="
)

// 候选 Cloudflare 边缘 IP。ECHConfig 的 ipv4hint 给出的 IP 在国内不一定可达，
// 这里内置一批 anycast 边缘 IP 一起做并发探测（类似 PXVR 的 ech-race）。
var builtinIPs = []string{
	"104.21.0.1", "162.159.135.42",
	"172.67.0.1", "104.16.0.1", "104.18.32.2", "104.18.100.1",
	"104.21.0.2", "104.21.0.3", "104.21.32.1", "104.21.64.1", "104.21.128.1", "104.21.192.1",
	"104.21.16.1", "104.21.48.1", "104.21.80.1", "104.21.96.1",
	"172.67.1.1", "172.67.16.1", "172.67.32.1", "172.67.64.1", "172.67.128.1", "172.67.160.1", "172.67.200.1",
	"162.159.135.43", "162.159.136.42", "162.159.137.42", "162.159.138.42", "162.159.140.42",
	"104.16.1.1", "104.16.2.1", "104.16.100.1", "104.16.128.1", "104.16.200.1",
	"104.17.0.1", "104.17.1.1", "104.17.100.1", "104.17.200.1",
	"104.18.0.1", "104.18.1.1", "104.18.2.1", "104.18.101.1", "104.18.102.1",
	"104.19.0.1", "104.19.1.1", "104.19.100.1", "104.19.200.1",
	"104.20.0.1", "104.20.1.1", "104.20.100.1", "104.20.200.1",
	"104.22.0.1", "104.22.100.1", "104.24.0.1", "104.24.100.1",
	"104.25.0.1", "104.25.100.1", "104.26.0.1", "104.26.100.1",
	"104.27.0.1", "104.27.100.1", "104.28.0.1", "104.28.100.1",
	"104.31.0.1", "104.31.16.1", "104.31.100.1",
}

type wire struct {
	mu        sync.RWMutex
	transport *http.Transport
	client    *http.Client
	imgClient *http.Client
	ip        string
	echLen    int
	cookie    string

	ech        []byte
	echB64     string
	hints      []string
	echFetched time.Time
	refreshMu  sync.Mutex
}

type dohAnswer struct {
	Status int `json:"Status"`
	Answer []struct {
		Name string `json:"name"`
		Type int    `json:"type"`
		Data string `json:"data"`
	} `json:"Answer"`
}

var (
	reECH = regexp.MustCompile(`ech="([^"]+)"`)
	reV4  = regexp.MustCompile(`ipv4hint="([^"]+)"`)
)

// fetchECH 通过 DoH 取 cloudflare-ech.com 的 HTTPS 记录（ECHConfigList + IP hints）。
func fetchECH() (string, []string, error) {
	endpoints := []string{
		"https://223.5.5.5/resolve?name=cloudflare-ech.com&type=HTTPS",
		"https://dns.alidns.com/resolve?name=cloudflare-ech.com&type=HTTPS",
		"https://doh.360.cn/resolve?name=cloudflare-ech.com&type=HTTPS",
	}
	cli := &http.Client{Timeout: 8 * time.Second}
	for _, ep := range endpoints {
		req, err := http.NewRequest("GET", ep, nil)
		if err != nil {
			continue
		}
		req.Header.Set("accept", "application/dns-json")
		req.Header.Set("user-agent", userAgent)
		resp, err := cli.Do(req)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode != 200 {
			continue
		}
		var d dohAnswer
		if json.Unmarshal(body, &d) != nil {
			continue
		}
		for _, a := range d.Answer {
			if a.Type != 65 {
				continue
			}
			m := reECH.FindStringSubmatch(a.Data)
			if m == nil {
				continue
			}
			if _, err := base64.StdEncoding.DecodeString(m[1]); err != nil {
				continue
			}
			var hints []string
			if mm := reV4.FindStringSubmatch(a.Data); mm != nil {
				for _, s := range strings.Split(mm[1], ",") {
					s = strings.TrimSpace(s)
					if net.ParseIP(s) != nil {
						hints = append(hints, s)
					}
				}
			}
			return m[1], hints, nil
		}
	}
	return "", nil, errors.New("DoH 查询 cloudflare-ech.com 的 HTTPS 记录失败")
}

func newTransport(ip string, ech []byte) *http.Transport {
	d := &net.Dialer{Timeout: 4 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy: nil, // ECH 必须直连边缘
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", net.JoinHostPort(ip, "443"))
		},
		TLSClientConfig: &tls.Config{
			MinVersion:                     tls.VersionTLS13,
			EncryptedClientHelloConfigList: ech,
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          24,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   6 * time.Second,
		ResponseHeaderTimeout: 12 * time.Second,
	}
}

// tryProbe 用某个 IP 做一次真实 ECH 请求，成功则返回可复用的 transport。
func tryProbe(ip string, ech []byte, timeout time.Duration) (*http.Transport, bool) {
	tr := newTransport(ip, ech)
	cl := &http.Client{Transport: tr, Timeout: timeout}
	req, _ := http.NewRequest("GET", "https://www.pixiv.net/robots.txt", nil)
	req.Header.Set("User-Agent", userAgent)
	resp, err := cl.Do(req)
	if err != nil {
		tr.CloseIdleConnections()
		return nil, false
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode != 200 {
		tr.CloseIdleConnections()
		return nil, false
	}
	return tr, true
}

type cacheState struct {
	IP string `json:"ip"`
}

func cachePath() string {
	d, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(d, "pxvr-ech-client.json")
}

func readCache() string {
	p := cachePath()
	if p == "" {
		return ""
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	var st cacheState
	if json.Unmarshal(b, &st) != nil {
		return ""
	}
	return st.IP
}

func writeCache(ip string) {
	p := cachePath()
	if p == "" || ip == "" {
		return
	}
	b, _ := json.Marshal(cacheState{IP: ip})
	_ = os.WriteFile(p, b, 0o600)
}

func dedup(ss []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		if s == "" || seen[s] {
			continue
		}
		if net.ParseIP(s) == nil || strings.Contains(s, ":") {
			continue // 只用 IPv4 直连
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func connect(ipOverride, echOverride string) (*wire, error) {
	echB64 := ""
	hints := []string{}
	fetched := false
	if echOverride != "" {
		echB64 = echOverride
	} else {
		b, h, err := fetchECH()
		if err == nil {
			echB64, hints = b, h
			fetched = true
		} else {
			fmt.Fprintln(os.Stderr, "[!] DoH 查询失败，使用内置 ECH 配置:", err)
			echB64 = fallbackECH
		}
	}
	ech, err := base64.StdEncoding.DecodeString(echB64)
	if err != nil {
		return nil, fmt.Errorf("ECHConfigList 无效: %w", err)
	}
	w := &wire{ech: ech, echB64: echB64, hints: hints, echLen: len(ech)}
	if fetched {
		w.echFetched = time.Now()
	}
	if ipOverride != "" {
		w.setActive(ipOverride, newTransport(ipOverride, ech))
		fmt.Fprintf(os.Stderr, "ECH 线路: %s (ECHConfigList %d 字节)\n", ipOverride, len(ech))
		return w, nil
	}
	// 先试缓存 IP；只有它足够快才直接使用，否则重新竞速挑选最快的。
	var fallbackTR *http.Transport
	var fallbackIP string
	if c := readCache(); c != "" {
		start := time.Now()
		if tr, ok := tryProbe(c, ech, 2500*time.Millisecond); ok {
			if time.Since(start) < 1500*time.Millisecond {
				w.setActive(c, tr)
				writeCache(c)
				fmt.Fprintf(os.Stderr, "ECH 线路: %s (ECHConfigList %d 字节，缓存命中)\n", c, len(ech))
				return w, nil
			}
			fallbackTR, fallbackIP = tr, c
		}
	}
	ips := dedup(append(append([]string{}, hints...), builtinIPs...))
	ip, tr, err := racePick(ips, ech)
	if err != nil {
		if fallbackTR != nil {
			w.setActive(fallbackIP, fallbackTR)
			fmt.Fprintf(os.Stderr, "ECH 线路: %s (ECHConfigList %d 字节，缓存降级)\n", fallbackIP, len(ech))
			return w, nil
		}
		return nil, err
	}
	w.setActive(ip, tr)
	writeCache(ip)
	fmt.Fprintf(os.Stderr, "ECH 线路: %s (ECHConfigList %d 字节，已选最快)\n", ip, len(ech))
	return w, nil
}

type raceHit struct {
	ip string
	tr *http.Transport
	d  time.Duration
}

// racePick 并发探测候选 IP：等第一个成功后，再等 250ms 收集其它成功结果，取延迟最低的。
func racePick(ips []string, ech []byte) (string, *http.Transport, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan raceHit, len(ips))
	sem := make(chan struct{}, 24)
	for _, cand := range ips {
		go func(cand string) {
			sem <- struct{}{}
			defer func() { <-sem }()
			t := newTransport(cand, ech)
			cl := &http.Client{Transport: t, Timeout: 5 * time.Second}
			req, _ := http.NewRequestWithContext(ctx, "GET", "https://www.pixiv.net/robots.txt", nil)
			req.Header.Set("User-Agent", userAgent)
			start := time.Now()
			resp, e := cl.Do(req)
			if e == nil {
				io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				if resp.StatusCode == 200 {
					ch <- raceHit{ip: cand, tr: t, d: time.Since(start)}
					return
				}
			}
			t.CloseIdleConnections()
			ch <- raceHit{}
		}(cand)
	}
	var best raceHit
	var timer *time.Timer
	var timerC <-chan time.Time
	for i := 0; i < len(ips); i++ {
		select {
		case h := <-ch:
			if h.tr != nil {
				if best.tr == nil {
					best = h
					timer = time.NewTimer(250 * time.Millisecond)
					timerC = timer.C
				} else if h.d < best.d {
					best.tr.CloseIdleConnections()
					best = h
				}
			}
		case <-timerC:
			if timer != nil {
				timer.Stop()
			}
			cancel()
			return best.ip, best.tr, nil
		}
	}
	if timer != nil {
		timer.Stop()
	}
	if best.tr != nil {
		return best.ip, best.tr, nil
	}
	return "", nil, errors.New("所有候选 Cloudflare 边缘 IP 都无法建立 ECH 连接")
}

func (w *wire) setActive(ip string, tr *http.Transport) {
	w.mu.Lock()
	old := w.transport
	w.transport = tr
	w.ip = ip
	w.client = &http.Client{Transport: tr, Timeout: 25 * time.Second}
	w.imgClient = &http.Client{Transport: tr}
	w.mu.Unlock()
	if old != nil {
		old.CloseIdleConnections()
	}
}

func (w *wire) getState() (string, int) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.ip, w.echLen
}

// reconnect 在旧 IP 失效后重新竞速换线。failedIP 是触发失败的 IP；
// 若期间已有别的请求换过线（当前 IP != failedIP）就直接返回。
func (w *wire) reconnect(failedIP string) error {
	w.refreshMu.Lock()
	defer w.refreshMu.Unlock()
	cur, _ := w.getState()
	if cur != failedIP {
		return nil
	}
	w.mu.RLock()
	ech := w.ech
	hints := append([]string{}, w.hints...)
	fetched := w.echFetched
	w.mu.RUnlock()
	if len(ech) == 0 || time.Since(fetched) > 8*time.Minute {
		if b, h, err := fetchECH(); err == nil {
			if e2, e := base64.StdEncoding.DecodeString(b); e == nil {
				ech = e2
				hints = h
				w.mu.Lock()
				w.ech, w.echB64, w.hints, w.echLen, w.echFetched = e2, b, h, len(e2), time.Now()
				w.mu.Unlock()
			}
		}
	}
	ips := dedup(append(append([]string{}, hints...), builtinIPs...))
	var cands []string
	for _, ip := range ips {
		if ip != failedIP {
			cands = append(cands, ip)
		}
	}
	if len(cands) == 0 {
		cands = ips
	}
	ip, tr, err := racePick(cands, ech)
	if err != nil {
		return err
	}
	w.setActive(ip, tr)
	writeCache(ip)
	fmt.Fprintf(os.Stderr, "[!] 线路 %s 不可用，已自动切换到 %s\n", failedIP, ip)
	return nil
}

func (w *wire) doWithTimeout(req *http.Request, long bool) (*http.Response, error) {
	try := func() (*http.Response, error) {
		w.mu.RLock()
		cl := w.client
		if long {
			cl = w.imgClient
		}
		w.mu.RUnlock()
		return cl.Do(req)
	}
	resp, err := try()
	if err == nil {
		return resp, nil
	}
	if req.Context().Err() != nil {
		return nil, err
	}
	ip, _ := w.getState()
	fmt.Fprintf(os.Stderr, "[!] 线路 %s 请求失败: %v — 正在重新选线…\n", ip, err)
	if rerr := w.reconnect(ip); rerr != nil {
		return nil, fmt.Errorf("%v（重新选线失败: %v）", err, rerr)
	}
	req2 := req.Clone(req.Context())
	return tryWithReq(w, req2, long)
}

func tryWithReq(w *wire, req *http.Request, long bool) (*http.Response, error) {
	w.mu.RLock()
	cl := w.client
	if long {
		cl = w.imgClient
	}
	w.mu.RUnlock()
	return cl.Do(req)
}

func (w *wire) do(req *http.Request) (*http.Response, error) {
	return w.doWithTimeout(req, false)
}

func (w *wire) doLong(req *http.Request) (*http.Response, error) {
	return w.doWithTimeout(req, true)
}

func (w *wire) newReq(method, target string) (*http.Request, error) {
	req, err := http.NewRequest(method, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	req.Header.Set("Referer", pixivRef)
	if c := w.getCookie(); c != "" {
		req.Header.Set("Cookie", c)
	}
	return req, nil
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	r := []rune(s)
	if len(r) > 300 {
		r = r[:300]
	}
	return string(r)
}

func (w *wire) getBody(target string) ([]byte, int, error) {
	req, err := w.newReq("GET", target)
	if err != nil {
		return nil, 0, err
	}
	resp, err := w.do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode != 200 {
		return body, resp.StatusCode, fmt.Errorf("HTTP %s: %s", resp.Status, snippet(body))
	}
	return body, resp.StatusCode, nil
}

func (w *wire) getJSON(target string, out any) error {
	body, _, err := w.getBody(target)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("JSON 解析失败: %w (body: %s)", err, snippet(body))
	}
	return nil
}

func cmdProbe(w *wire) {
	body, _, err := w.getBody("https://www.pixiv.net/robots.txt")
	if err != nil {
		fatal(err)
	}
	ip, el := w.getState()
	fmt.Printf("ECH 连通成功: 边缘 IP %s，ECHConfigList %d 字节\n", ip, el)
	fmt.Printf("GET https://www.pixiv.net/robots.txt → 200 OK\n%s\n", snippet(body))
	if trace, _, err := w.getBody("https://www.pixiv.net/cdn-cgi/trace"); err == nil {
		for _, line := range strings.Split(string(trace), "\n") {
			if strings.HasPrefix(line, "loc=") || strings.HasPrefix(line, "h=") || strings.HasPrefix(line, "ip=") {
				fmt.Println(strings.TrimSpace(line))
			}
		}
	}
}

func cmdRank(w *wire, mode string, page, n int) {
	u := fmt.Sprintf("https://www.pixiv.net/ranking.php?mode=%s&content=illust&format=json&p=%d", url.QueryEscape(mode), page)
	var r struct {
		Contents []struct {
			Title     string      `json:"title"`
			Tags      []string    `json:"tags"`
			UserName  string      `json:"user_name"`
			IllustID  json.Number `json:"illust_id"`
			PageCount json.Number `json:"illust_page_count"`
		} `json:"contents"`
	}
	if err := w.getJSON(u, &r); err != nil {
		fatal(err)
	}
	if len(r.Contents) == 0 {
		fmt.Println("没有结果，可能页码太大")
		return
	}
	for i, it := range r.Contents {
		if i >= n {
			break
		}
		fmt.Printf("%3d. [%s] %s — %s\n", i+1, it.IllustID, it.Title, it.UserName)
		if len(it.Tags) > 0 {
			fmt.Printf("      标签: %s\n", strings.Join(it.Tags, ", "))
		}
	}
}

func cmdSearch(w *wire, word string, page, n int) {
	u := "https://www.pixiv.net/ajax/search/artworks/" + url.PathEscape(word) +
		"?word=" + url.QueryEscape(word) +
		fmt.Sprintf("&order=date_d&mode=all&p=%d&s_mode=s_tag&type=all&lang=zh", page)
	var r struct {
		Error   bool   `json:"error"`
		Message string `json:"message"`
		Body    struct {
			IllustManga struct {
				Data []struct {
					ID       string   `json:"id"`
					Title    string   `json:"title"`
					UserName string   `json:"userName"`
					Tags     []string `json:"tags"`
				} `json:"data"`
				Total int `json:"total"`
			} `json:"illustManga"`
		} `json:"body"`
	}
	if err := w.getJSON(u, &r); err != nil {
		fatal(err)
	}
	if r.Error {
		fatal(errors.New("搜索失败: " + r.Message))
	}
	fmt.Printf("搜索「%s」第 %d 页，共 %d 条\n", word, page, r.Body.IllustManga.Total)
	data := r.Body.IllustManga.Data
	for i, it := range data {
		if i >= n {
			break
		}
		fmt.Printf("%3d. [%s] %s — %s\n", i+1, it.ID, it.Title, it.UserName)
	}
	if len(data) == 0 {
		fmt.Println("没有结果（这个搜索接口需要登录 Cookie，可加 -cookie 后重试；也可能是关键词没有结果）")
	}
}

type illustDetail struct {
	Error   bool   `json:"error"`
	Message string `json:"message"`
	Body    struct {
		IllustID    string `json:"illustId"`
		IllustTitle string `json:"illustTitle"`
		Description string `json:"description"`
		UserName    string `json:"userName"`
		UserID      string `json:"userId"`
		CreateDate  string `json:"createDate"`
		PageCount   int    `json:"pageCount"`
		Width       int    `json:"width"`
		Height      int    `json:"height"`
		Tags        struct {
			Tags []struct {
				Tag string `json:"tag"`
			} `json:"tags"`
		} `json:"tags"`
		Urls struct {
			Regular string `json:"regular"`
			Original string `json:"original"`
		} `json:"urls"`
	} `json:"body"`
}

func cmdIllust(w *wire, id string) {
	var r illustDetail
	if err := w.getJSON("https://www.pixiv.net/ajax/illust/"+url.PathEscape(id), &r); err != nil {
		fatal(err)
	}
	if r.Error {
		fatal(errors.New("获取作品失败: " + r.Message))
	}
	fmt.Printf("标题: %s\n画师: %s (ID %s)\nID: %s  尺寸: %dx%d  页数: %d\n发布于: %s\n",
		r.Body.IllustTitle, r.Body.UserName, r.Body.UserID, r.Body.IllustID, r.Body.Width, r.Body.Height, r.Body.PageCount, r.Body.CreateDate)
	var tags []string
	for _, t := range r.Body.Tags.Tags {
		tags = append(tags, t.Tag)
	}
	fmt.Printf("标签: %s\n描述: %s\n", strings.Join(tags, ", "), snippet([]byte(r.Body.Description)))
	fmt.Printf("原图: %s\n", r.Body.Urls.Original)
	fmt.Printf("网页: https://www.pixiv.net/artworks/%s\n", r.Body.IllustID)
}

type pagesResp struct {
	Error   bool   `json:"error"`
	Message string `json:"message"`
	Body    []struct {
		Urls struct {
			Original string `json:"original"`
			Regular  string `json:"regular"`
		} `json:"urls"`
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"body"`
}

func cmdDownload(w *wire, id, dir string) {
	var r pagesResp
	if err := w.getJSON("https://www.pixiv.net/ajax/illust/"+url.PathEscape(id)+"/pages", &r); err != nil {
		fatal(err)
	}
	if r.Error {
		fatal(errors.New("获取分页失败: " + r.Message))
	}
	if len(r.Body) == 0 {
		fatal(errors.New("没有可下载的图片"))
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fatal(err)
	}
	for i, p := range r.Body {
		src := p.Urls.Original
		if src == "" {
			src = p.Urls.Regular
		}
		if src == "" {
			continue
		}
		ext := ".jpg"
		if u, err := url.Parse(src); err == nil {
			if e := path.Ext(u.Path); e != "" && len(e) <= 6 {
				ext = e
			}
		}
		dst := filepath.Join(dir, fmt.Sprintf("%s_p%d%s", id, i+1, ext))
		if st, err := os.Stat(dst); err == nil && st.Size() > 0 {
			fmt.Printf("[%d/%d] 已存在，跳过 %s\n", i+1, len(r.Body), dst)
			continue
		}
		fmt.Printf("[%d/%d] %s\n", i+1, len(r.Body), src)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		req, _ := http.NewRequestWithContext(ctx, "GET", src, nil)
		req.Header.Set("User-Agent", userAgent)
		req.Header.Set("Referer", pixivRef)
		if c := w.getCookie(); c != "" {
			req.Header.Set("Cookie", c)
		}
		resp, err := w.doLong(req)
		if err != nil {
			cancel()
			fatal(fmt.Errorf("下载失败: %w", err))
		}
		if resp.StatusCode != 200 {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
			resp.Body.Close()
			cancel()
			fatal(fmt.Errorf("下载失败 HTTP %s: %s", resp.Status, snippet(b)))
		}
		// 根据 Content-Type 修正扩展名
		ct := resp.Header.Get("Content-Type")
		if strings.Contains(ct, "png") {
			dst = strings.TrimSuffix(dst, ext) + ".png"
		} else if strings.Contains(ct, "webp") {
			dst = strings.TrimSuffix(dst, ext) + ".webp"
		} else if strings.Contains(ct, "gif") {
			dst = strings.TrimSuffix(dst, ext) + ".gif"
		}
		f, err := os.Create(dst)
		if err != nil {
			resp.Body.Close()
			cancel()
			fatal(err)
		}
		n, err := io.Copy(f, resp.Body)
		resp.Body.Close()
		f.Close()
		cancel()
		if err != nil {
			fatal(fmt.Errorf("写入 %s 失败: %w", dst, err))
		}
		fmt.Printf("        → %s (%d 字节)\n", dst, n)
	}
	fmt.Println("下载完成，输出目录:", dir)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "错误:", err)
	os.Exit(1)
}

func usage() {
	fmt.Print(`Pixiv-ECH —— 把浏览器流量经 ECH 转发到 Pixiv 的本机加速器

用法:
  Pixiv-ECH                      启动自建浏览界面（默认动作；登录借官方窗口）
  Pixiv-ECH accelerate           官方站加速模式（后台代理 + 直接开官方 Pixiv）
  Pixiv-ECH stop                 停止正在后台运行的 Pixiv-ECH
  Pixiv-ECH open                 再用官方窗口打开一次 Pixiv
  Pixiv-ECH probe                连通性测试
  Pixiv-ECH get <URL>            用 ECH 通道 GET 任意 URL（调试用）

说明:
  默认启动后会在 127.0.0.1:8765 起本机 PAC + HTTPS 代理，只代理 *.pixiv.net /
  *.pximg.net，并用独立 Chrome 配置打开 https://www.pixiv.net/。
  关闭浏览器窗口后 Pixiv-ECH 仍在后台；用 "Pixiv-ECH stop" 停止。

可选参数:
  -addr <addr>    本地控制/ PAC 地址（默认 127.0.0.1:8765）
  -open <bool>    启动时是否自动打开官方 Pixiv（默认 true）
  -ip  <IP>       固定 Cloudflare 边缘 IP（默认自动测速选择最佳 IP）
  -ech <base64>   覆盖 ECHConfigList（默认经 DoH 查询 cloudflare-ech.com）
`)
}

func main() {
	if len(os.Args) < 2 {
		// 双击 exe：启动自建界面（登录借用官方 ECH 窗口）。
		os.Args = append(os.Args, "ui")
	}
	cmd := os.Args[1]
	if cmd == "help" || cmd == "-h" || cmd == "--help" {
		usage()
		return
	}
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	ip := fs.String("ip", "", "固定使用的 Cloudflare 边缘 IP")
	ech := fs.String("ech", "", "覆盖 ECHConfigList 的 base64")
	cookie := fs.String("cookie", "", "可选 Cookie")
	out := fs.String("out", "pxvr-out", "下载输出目录")
	page := fs.Int("page", 1, "页码")
	mode := fs.String("mode", "daily", "排行榜模式")
	n := fs.Int("n", 20, "显示条数")
	addr := fs.String("addr", "127.0.0.1:8765", "本地控制/PAC 服务监听地址")
	open := fs.Bool("open", true, "启动后自动用 ECH 浏览器打开官方 Pixiv")
	if err := fs.Parse(os.Args[2:]); err != nil {
		return
	}
	args := fs.Args()
	switch cmd {
	case "probe", "rank", "search", "illust", "art", "download", "dl", "get", "ui", "serve", "accelerate", "start", "open", "stop":
	default:
		usage()
		return
	}
	if cmd == "stop" {
		if signalAccelerator(*addr, "/api/quit") {
			fmt.Println("Pixiv-ECH 已停止")
		} else {
			fmt.Println("没有正在运行的 Pixiv-ECH")
		}
		return
	}
	if cmd == "open" {
		if signalAccelerator(*addr, "/api/open") {
			fmt.Println("已请 Pixiv-ECH 打开官方 Pixiv")
		} else {
			fmt.Println("Pixiv-ECH 没有在运行")
		}
		return
	}
	w, err := connect(*ip, *ech)
	if err != nil {
		fatal(err)
	}
	if *cookie != "" {
		c := normalizeCookie(*cookie)
		w.setCookie(c)
		_ = saveCookieSetting(c)
	} else if saved := loadSavedCookie(); saved != "" {
		w.setCookie(saved)
	}
	switch cmd {
	case "probe":
		cmdProbe(w)
	case "rank":
		cmdRank(w, *mode, *page, *n)
	case "search":
		if len(args) < 1 {
			fatal(errors.New("用法: pxvr-ech search <关键词>"))
		}
		cmdSearch(w, strings.Join(args, " "), *page, *n)
	case "illust", "art":
		if len(args) < 1 {
			fatal(errors.New("用法: pxvr-ech illust <作品ID>"))
		}
		cmdIllust(w, args[0])
	case "download", "dl":
		if len(args) < 1 {
			fatal(errors.New("用法: pxvr-ech download <作品ID> [-out 目录]"))
		}
		cmdDownload(w, args[0], *out)
	case "get":
		if len(args) < 1 {
			fatal(errors.New("用法: pxvr-ech get <URL>"))
		}
		b, _, err := w.getBody(args[0])
		if err != nil {
			fatal(err)
		}
		os.Stdout.Write(b)
	case "ui", "serve":
		cmdUI(w, *addr, *open)
	case "accelerate", "start":
		cmdAccelerate(w, *addr, *open)
	}
}
