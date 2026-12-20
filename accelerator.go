package main

// Pixiv-ECH 加速器模式：
// 启动一个只在本机监听的 PAC/控制服务 + 本地 HTTPS 代理（ECH 出站），
// 然后直接用独立的 Chrome 窗口打开官方 Pixiv 首页。没有自建浏览界面。

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func accelLog(format string, args ...any) {
	d, err := os.UserCacheDir()
	if err != nil {
		return
	}
	dir := filepath.Join(d, "Pixiv-ECH")
	_ = os.MkdirAll(dir, 0o700)
	p := filepath.Join(dir, "pixiv-ech.log")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintf(f, "%s %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
}

func signalAccelerator(addr, path string) bool {
	cl := &http.Client{Timeout: 3 * time.Second}
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+path, nil)
	if err != nil {
		return false
	}
	resp, err := cl.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func normalizeShownAddr(s string) string {
	if strings.HasPrefix(s, "[::]:") {
		return "127.0.0.1:" + strings.TrimPrefix(s, "[::]:")
	}
	if strings.HasPrefix(s, "0.0.0.0:") {
		return "127.0.0.1:" + strings.TrimPrefix(s, "0.0.0.0:")
	}
	if strings.HasPrefix(s, ":") {
		return "127.0.0.1" + s
	}
	return s
}

func cmdAccelerate(w *wire, addr string, open bool) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		// 已经有一个 Pixiv-ECH 在跑：请它再用官方窗口打开一次 Pixiv，然后本次退出。
		if signalAccelerator(addr, "/api/open") {
			return
		}
		accelLog("listen %s failed: %v", addr, err)
		fatal(fmt.Errorf("启动 Pixiv-ECH 失败: %w", err))
	}
	loginProxy, perr := newECHLoginProxy(w)
	if perr != nil {
		_ = ln.Close()
		accelLog("init proxy failed: %v", perr)
		fatal(perr)
	}

	var pacURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/proxy.pac", func(wr http.ResponseWriter, r *http.Request) {
		wr.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		wr.Header().Set("Cache-Control", "no-store")
		_, _ = fmt.Fprint(wr, loginProxy.pacScript())
	})
	mux.HandleFunc("/api/open", func(wr http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			wr.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		browserCmd, err := startECHLoginBrowser(loginProxy, pacURL, "home")
		if err != nil {
			accelLog("open official failed: %v", err)
			http.Error(wr, err.Error(), http.StatusInternalServerError)
			return
		}
		if browserCmd != nil {
			go func() { _ = browserCmd.Wait() }()
		}
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = wr.Write([]byte(`{"ok":true}` + "\n"))
	})
	mux.HandleFunc("/api/quit", func(wr http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			wr.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = wr.Write([]byte(`{"ok":true}` + "\n"))
		go func() {
			time.Sleep(150 * time.Millisecond)
			os.Exit(0)
		}()
	})
	mux.HandleFunc("/api/state", func(wr http.ResponseWriter, r *http.Request) {
		ip, _ := w.getState()
		wr.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = fmt.Fprintf(wr, `{"running":true,"ip":%q}`+"\n", ip)
	})
	mux.HandleFunc("/", func(wr http.ResponseWriter, r *http.Request) {
		wr.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = wr.Write([]byte("Pixiv-ECH is running in the background. Just use the official Pixiv window.\n"))
	})

	pacURL = "http://" + normalizeShownAddr(ln.Addr().String()) + "/proxy.pac"
	ip, _ := w.getState()
	accelLog("started: listen=%s proxyPort=%d echIP=%s", ln.Addr().String(), loginProxy.port, ip)
	if open {
		browserCmd, berr := startECHLoginBrowser(loginProxy, pacURL, "home")
		if berr != nil {
			accelLog("open official failed: %v", berr)
			fmt.Fprintln(os.Stderr, "打开官方 Pixiv 失败:", berr)
		} else if browserCmd != nil {
			startedAt := time.Now()
			go func() {
				werr := browserCmd.Wait()
				// 同一个 profile 已经有窗口时，新进程会把 URL 交过去然后立刻退出；这种情况不算窗口关闭。
				if time.Since(startedAt) < 2*time.Second {
					accelLog("browser launcher exited quickly (handoff?): %v", werr)
					return
				}
				accelLog("browser window closed (%v); exiting", werr)
				time.Sleep(300 * time.Millisecond)
				os.Exit(0)
			}()
		}
	}
	if err := http.Serve(ln, mux); err != nil {
		accelLog("http serve ended: %v", err)
		fatal(err)
	}
}
