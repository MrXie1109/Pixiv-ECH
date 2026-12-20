package main

// 内置“ECH 登录窗口”。
//
// 思路：本机开一个小型 HTTPS 代理（仅对 *.pixiv.net / *.pximg.net 生效），
// 再用一个独立的 Chrome 窗口 + 临时证书 + PAC 把 Pixiv 流量交给这个代理。
// 代理在浏览器和后端之间终止 TLS，再用我们已经验证可用的 ECH 传输请求 Pixiv。
// 浏览器里看到的是真正的 pixiv.net 登录页（reCAPTCHA 也能正常在浏览器里跑），
// 登录成功后 Set-Cookie 会被代理收集并合并写回客户端的 Cookie 文件。

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

type echLoginProxy struct {
	w    *wire
	port int

	mu     sync.Mutex
	caCert *x509.Certificate
	caKey  *ecdsa.PrivateKey
	leafs  map[string]*tls.Certificate
	direct *http.Transport

	cookieMu sync.Mutex
	cookies  map[string]string
}

func newECHLoginProxy(w *wire) (*echLoginProxy, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "Pixiv-ECH Local CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(72 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	p := &echLoginProxy{
		w: w, caCert: ca, caKey: key,
		leafs: map[string]*tls.Certificate{}, cookies: map[string]string{},
		direct: &http.Transport{
			TLSHandshakeTimeout:   8 * time.Second,
			ResponseHeaderTimeout: 25 * time.Second,
			IdleConnTimeout:       30 * time.Second,
			MaxIdleConns:          24,
			MaxIdleConnsPerHost:   8,
			ForceAttemptHTTP2:     true,
		},
	}
	// 固定监听端口：这样重启客户端后，仍开着的登录浏览器窗口（它缓存了 PAC 脚本）
	// 还能继续用同一个本地代理端口，不会“已经登录但状态丢失/还要重新登录”。
	ln, err := net.Listen("tcp", "127.0.0.1:17897")
	if err != nil {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
	}
	if a, ok := ln.Addr().(*net.TCPAddr); ok {
		p.port = a.Port
	}
	go func() {
		_ = http.Serve(ln, p)
	}()
	return p, nil
}

func isPixivLoginHost(host string) bool {
	h := strings.ToLower(host)
	return h == "pixiv.net" || strings.HasSuffix(h, ".pixiv.net") ||
		h == "pximg.net" || strings.HasSuffix(h, ".pximg.net")
}

func (p *echLoginProxy) pacScript() string {
	return fmt.Sprintf(`function FindProxyForURL(url, host) {
  host = host.toLowerCase();
  if (host === "pixiv.net" || dnsDomainIs(host, ".pixiv.net") || host === "pximg.net" || dnsDomainIs(host, ".pximg.net")) {
    return "PROXY 127.0.0.1:%d";
  }
  return "DIRECT";
}`, p.port)
}

func (p *echLoginProxy) resetCookies() {
	p.cookieMu.Lock()
	p.cookies = map[string]string{}
	p.cookieMu.Unlock()
}

// captureCookies 把 Pixiv 响应里的 Set-Cookie 收集起来，合并回客户端正在用的 Cookie。
func (p *echLoginProxy) captureCookies(resp *http.Response) {
	cs := resp.Cookies()
	if len(cs) == 0 {
		return
	}
	p.cookieMu.Lock()
	defer p.cookieMu.Unlock()
	changed := false
	for _, c := range cs {
		if c.Name == "" {
			continue
		}
		expired := c.MaxAge < 0 || (!c.Expires.IsZero() && c.Expires.Before(time.Now()))
		if expired {
			if _, ok := p.cookies[c.Name]; ok {
				delete(p.cookies, c.Name)
				changed = true
			}
			continue
		}
		if p.cookies[c.Name] != c.Value {
			p.cookies[c.Name] = c.Value
			changed = true
		}
	}
	if !changed {
		return
	}
	keys := make([]string, 0, len(p.cookies))
	for k := range p.cookies {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+p.cookies[k])
	}
	all := strings.Join(parts, "; ")
	p.w.setCookie(all)
	_ = saveCookieSetting(all)
}

// captureRequestCookies 把浏览器请求头里已有的 Cookie（比如之前登录后一直保存在独立浏览器 profile 里的）同步回客户端。
// 这解决了“浏览器里已经登录，但重开时因为没重新发 Set-Cookie 而显示未登录/反复要登录”的问题。
func (p *echLoginProxy) captureRequestCookies(req *http.Request) {
	raw := req.Header.Get("Cookie")
	if raw == "" {
		return
	}
	p.cookieMu.Lock()
	changed := false
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		i := strings.Index(part, "=")
		if i <= 0 {
			continue
		}
		name, val := strings.TrimSpace(part[:i]), part[i+1:]
		if p.cookies[name] != val {
			p.cookies[name] = val
			changed = true
		}
	}
	if !changed {
		p.cookieMu.Unlock()
		return
	}
	keys := make([]string, 0, len(p.cookies))
	for k := range p.cookies {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+p.cookies[k])
	}
	all := strings.Join(parts, "; ")
	p.cookieMu.Unlock()
	p.w.setCookie(all)
	_ = saveCookieSetting(all)
}

func (p *echLoginProxy) certificateFor(host string) (*tls.Certificate, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.leafs[host]; ok {
		return c, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: host},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(72 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{host},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.caCert, &key.PublicKey, p.caKey)
	if err != nil {
		return nil, err
	}
	leaf := &tls.Certificate{Certificate: [][]byte{der, p.caCert.Raw}, PrivateKey: key}
	p.leafs[host] = leaf
	return leaf, nil
}

func (p *echLoginProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
		return
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	host = strings.ToLower(host)
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
	_ = rw.Flush()

	cert, err := p.certificateFor(host)
	if err != nil {
		_ = conn.Close()
		return
	}
	tlsConn := tls.Server(conn, &tls.Config{
		Certificates: []tls.Certificate{*cert},
		NextProtos:   []string{"http/1.1"},
	})
	if err := tlsConn.Handshake(); err != nil {
		_ = conn.Close()
		return
	}
	defer tlsConn.Close()

	br := bufio.NewReader(tlsConn)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		req.RequestURI = ""
		req.URL.Scheme = "https"
		req.URL.Host = host
		if req.Host == "" {
			req.Host = host
		}
		req.Header.Del("Proxy-Connection")
		if isPixivLoginHost(host) {
			p.captureRequestCookies(req)
		}
		fmt.Fprintf(os.Stderr, "[ech-login] %s %s\n", host, req.URL.RequestURI())
		// 把请求体缓存在内存里，这样线路失败重新选线后还能重发（登录 POST 也能重试）。
		if req.Body != nil {
			bodyBytes, _ := io.ReadAll(io.LimitReader(req.Body, 32<<20))
			_ = req.Body.Close()
			req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			req.ContentLength = int64(len(bodyBytes))
			req.TransferEncoding = nil
			req.GetBody = func(b []byte) func() (io.ReadCloser, error) {
				return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
			}(bodyBytes)
		}

		reqStart := time.Now()
		resp, err := p.proxyRoundTrip(req)
		if err != nil {
			msg := "经 ECH 转发失败: " + err.Error()
			_, _ = fmt.Fprintf(tlsConn, "HTTP/1.1 502 Bad Gateway\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(msg), msg)
			return
		}
		if isPixivLoginHost(host) {
			p.captureCookies(resp)
		}
		// 上游是 HTTP/2，若响应没有 Content-Length 也没有 chunked（Pixiv 的动态 HTML 就是这种），
		// 转成 HTTP/1.1 后只能以“关闭连接”作为结束标志；否则 Chrome 会一直等正文结束。
		needClose := req.Close || resp.Close || (resp.ContentLength < 0 && len(resp.TransferEncoding) == 0)
		if needClose {
			resp.Close = true
		}
		resp.Proto = "HTTP/1.1"
		resp.ProtoMajor = 1
		resp.ProtoMinor = 1
		err = resp.Write(tlsConn)
		_ = resp.Body.Close()
		fmt.Fprintf(os.Stderr, "[ech-login] done %s %s status=%d contentLength=%d enc=%v %.1fs err=%v\n", host, req.URL.Path, resp.StatusCode, resp.ContentLength, resp.TransferEncoding, time.Since(reqStart).Seconds(), err)
		if err != nil {
			return
		}
		if needClose {
			return
		}
	}
}

// proxyRoundTrip 不用客户端自己的 Cookie 头，原样转发浏览器请求（浏览器自己维护 Cookie），
// 只是把出口从直连换成 ECH 线路。
func (p *echLoginProxy) proxyRoundTrip(req *http.Request) (*http.Response, error) {
	reqHost := strings.ToLower(req.Host)
	if i := strings.LastIndex(reqHost, ":"); i >= 0 {
		reqHost = reqHost[:i]
	}
	if !isPixivLoginHost(reqHost) {
		// Android WebView 的 ProxyController 没有 PAC 的按域名分流：验证码等第三方资源也走这里，直接连上游。
		cl := &http.Client{Transport: p.direct, CheckRedirect: func(r *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }}
		return cl.Do(req)
	}
	p.w.mu.RLock()
	tr := p.w.transport
	ip := p.w.ip
	p.w.mu.RUnlock()
	if tr == nil {
		return nil, errors.New("ECH 传输尚未就绪")
	}
	cl := &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := cl.Do(req)
	if err == nil {
		return resp, nil
	}
	// 线路失效：立即重新选线并重发一次（请求体已在 handleConnect 里缓存）。
	if rerr := p.w.reconnect(ip); rerr == nil {
		p.w.mu.RLock()
		tr2 := p.w.transport
		p.w.mu.RUnlock()
		rr := req
		if req.GetBody != nil {
			body, berr := req.GetBody()
			if berr == nil {
				rr = req.Clone(req.Context())
				rr.Body = body
			}
		}
		cl2 := &http.Client{
			Transport: tr2,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		if resp2, err2 := cl2.Do(rr); err2 == nil {
			return resp2, nil
		} else {
			err = err2
		}
	}
	return nil, err
}

func isChromiumLikeExe(path string) bool {
	switch strings.ToLower(filepath.Base(path)) {
	case "chrome.exe", "msedge.exe", "brave.exe", "vivaldi.exe", "opera.exe", "chromium.exe", "browser.exe", "yandex.exe":
		return true
	}
	return false
}

// defaultBrowserExe 从 Windows 的 https 默认程序关联里找默认浏览器；只接受 Chromium 内核的。
func defaultBrowserExe() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	out, err := exec.Command("reg", "query", `HKCU\Software\Microsoft\Windows\Shell\Associations\UrlAssociations\https\UserChoice`, "/v", "ProgId").Output()
	if err != nil {
		return ""
	}
	i := strings.Index(string(out), "REG_SZ")
	if i < 0 {
		return ""
	}
	fields := strings.Fields(string(out)[i+len("REG_SZ"):])
	if len(fields) == 0 {
		return ""
	}
	prog := fields[0]
	out2, err := exec.Command("reg", "query", `HKCR\`+prog+`\shell\open\command`, "/ve").Output()
	if err != nil {
		return ""
	}
	s2 := string(out2)
	if j := strings.Index(s2, "\""); j >= 0 {
		rest := s2[j+1:]
		if k := strings.Index(rest, "\""); k >= 0 {
			cand := rest[:k]
			if isChromiumLikeExe(cand) {
				if st, e := os.Stat(cand); e == nil && !st.IsDir() {
					return cand
				}
			}
		}
	}
	for _, f := range strings.Fields(s2) {
		f = strings.Trim(f, "\"")
		if isChromiumLikeExe(f) {
			if st, e := os.Stat(f); e == nil && !st.IsDir() {
				return f
			}
		}
	}
	return ""
}

func findChromiumExe() string {
	var cands []string
	// 用户平时用的默认浏览器（如果是 Chromium 系）优先。
	if p := defaultBrowserExe(); p != "" {
		cands = append(cands, p)
	}
	if runtime.GOOS == "windows" {
		rels := [][]string{
			{"Google", "Chrome", "Application", "chrome.exe"},
			{"Google", "Chrome Beta", "Application", "chrome.exe"},
			{"Google", "Chrome SxS", "Application", "chrome.exe"},
			{"Microsoft", "Edge", "Application", "msedge.exe"},
			{"BraveSoftware", "Brave-Browser", "Application", "brave.exe"},
			{"Vivaldi", "Application", "vivaldi.exe"},
			{"Chromium", "Application", "chrome.exe"},
			{"Yandex", "YandexBrowser", "Application", "browser.exe"},
		}
		for _, env := range []string{"PROGRAMFILES", "PROGRAMFILES(X86)", "LOCALAPPDATA"} {
			root := os.Getenv(env)
			if root == "" {
				continue
			}
			for _, rel := range rels {
				parts := append([]string{root}, rel...)
				cands = append(cands, filepath.Join(parts...))
			}
		}
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			cands = append(cands,
				filepath.Join(local, "Programs", "Opera", "opera.exe"),
				filepath.Join(local, "Programs", "Opera GX", "opera.exe"),
				filepath.Join(local, "Programs", "Opera Next", "opera.exe"),
				filepath.Join(local, "Programs", "Opera Beta", "opera.exe"),
			)
		}
	}
	seen := map[string]bool{}
	for _, c := range cands {
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	for _, name := range []string{"chrome", "google-chrome", "chromium", "chromium-browser", "msedge", "microsoft-edge", "brave-browser", "vivaldi", "opera"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

func loginBrowserProfile() string {
	legacy := filepath.Join(os.TempDir(), "pxvr-ech-login-profile")
	if d, err := os.UserCacheDir(); err == nil {
		newDir := filepath.Join(d, "Pixiv-ECH", "browser-profile")
		if _, err := os.Stat(newDir); os.IsNotExist(err) {
			if _, e := os.Stat(legacy); e == nil {
				_ = os.MkdirAll(filepath.Dir(newDir), 0o700)
				if rerr := os.Rename(legacy, newDir); rerr != nil {
					// 旧 profile 被占用时先用旧的，保留登录状态。
					return legacy
				}
			}
		}
		_ = os.MkdirAll(newDir, 0o700)
		return newDir
	}
	_ = os.MkdirAll(legacy, 0o700)
	return legacy
}

// startECHLoginBrowser 用独立配置启动 Chromium 系浏览器。返回的 cmd 可用于检测窗口是否被关闭。
func startECHLoginBrowser(p *echLoginProxy, pacURL string, target string) (*exec.Cmd, error) {
	exe := findChromiumExe()
	if exe == "" {
		return nil, errors.New("没找到可用的 Chromium 内核浏览器（Chrome / Edge / Brave / Vivaldi / Opera 等）")
	}
	profile := loginBrowserProfile()
	startURL := "https://www.pixiv.net/login.php?source=pc&view_type=page"
	if target == "home" {
		startURL = "https://www.pixiv.net/"
	}
	args := []string{
		"--user-data-dir=" + profile,
		"--proxy-pac-url=" + pacURL,
		"--ignore-certificate-errors",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-mode",
		"--disable-quic",
		"--new-window",
		startURL,
	}
	cmd := exec.Command(exe, args...)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}
