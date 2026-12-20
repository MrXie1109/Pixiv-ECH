package net.pixivech.app;

import android.app.Activity;
import android.net.http.SslError;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.webkit.JavascriptInterface;
import android.webkit.SslErrorHandler;
import android.webkit.WebSettings;
import android.webkit.WebView;
import android.webkit.WebViewClient;
import androidx.webkit.ProxyConfig;
import androidx.webkit.ProxyController;
import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.InputStream;
import java.net.HttpURLConnection;
import java.net.URL;
import java.util.concurrent.Executor;

public class MainActivity extends Activity {
    WebView webView;
    Process proc;
    volatile boolean loggingIn = false;
    Handler handler;
    final String BASE = "http://127.0.0.1:8765/";

    @Override
    protected void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);
        handler = new Handler(Looper.getMainLooper());
        webView = new WebView(this);
        setContentView(webView);
        WebSettings s = webView.getSettings();
        s.setJavaScriptEnabled(true);
        s.setDomStorageEnabled(true);
        s.setDatabaseEnabled(true);
        s.setUserAgentString("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36");
        webView.setWebViewClient(new WebViewClient() {
            @Override
            public void onReceivedSslError(WebView view, SslErrorHandler h, SslError error) {
                h.proceed();
            }
        });
        webView.addJavascriptInterface(new Object() {
            @JavascriptInterface
            public void openLogin() {
                runOnUiThread(new Runnable() { public void run() { beginLogin(); } });
            }
        }, "PixivECH");
        startServer();
    }

    void startServer() {
        new Thread(new Runnable() {
            public void run() {
                try {
                    File so = new File(getApplicationInfo().nativeLibraryDir, "libpixivech.so");
                    ProcessBuilder pb = new ProcessBuilder(so.getAbsolutePath(), "ui", "-open=false", "-addr", "127.0.0.1:8765");
                    pb.environment().put("HOME", getFilesDir().getAbsolutePath());
                    pb.environment().put("XDG_CACHE_HOME", getCacheDir().getAbsolutePath());
                    pb.redirectErrorStream(true);
                    proc = pb.start();
                    new Thread(new Runnable() {
                        public void run() {
                            try {
                                InputStream in = proc.getInputStream();
                                byte[] b = new byte[4096];
                                while (in.read(b) >= 0) { }
                            } catch (Exception e) { }
                        }
                    }).start();
                    boolean up = false;
                    for (int i = 0; i < 120 && !up; i++) {
                        HttpURLConnection c = null;
                        try {
                            c = (HttpURLConnection) new URL(BASE + "api/state").openConnection();
                            c.setConnectTimeout(1000);
                            c.setReadTimeout(1000);
                            if (c.getResponseCode() == 200) up = true;
                        } catch (Exception e) {
                        } finally {
                            if (c != null) c.disconnect();
                        }
                        if (!up) {
                            try { Thread.sleep(500); } catch (Exception e) { }
                        }
                    }
                    if (up) {
                        runOnUiThread(new Runnable() { public void run() { installProxy(); } });
                    }
                } catch (final Exception e) {
                    runOnUiThread(new Runnable() {
                        public void run() {
                            webView.loadData("<html><body><h3>Pixiv-ECH 启动失败</h3><p>" + e + "</p></body></html>", "text/html; charset=utf-8", "utf-8");
                        }
                    });
                }
            }
        }).start();
    }

    void installProxy() {
        try {
            ProxyConfig config = new ProxyConfig.Builder()
                .addProxyRule("127.0.0.1:17897")
                .addBypassRule("<local>")
                .build();
            ProxyController.getInstance().setProxyOverride(config, new Executor() {
                public void execute(Runnable command) { command.run(); }
            }, new Runnable() {
                public void run() {
                    runOnUiThread(new Runnable() { public void run() { loadUi(); } });
                }
            });
        } catch (Throwable t) {
            loadUi();
        }
    }

    void loadUi() {
        loggingIn = false;
        webView.loadUrl(BASE);
    }

    void beginLogin() {
        loggingIn = true;
        webView.loadUrl("https://www.pixiv.net/login.php?source=pc&view_type=page");
        handler.postDelayed(new Runnable() { public void run() { pollLogin(); } }, 1500);
    }

    void pollLogin() {
        if (!loggingIn) return;
        new Thread(new Runnable() {
            public void run() {
                boolean ok = false;
                HttpURLConnection c = null;
                try {
                    c = (HttpURLConnection) new URL(BASE + "api/cookie?refresh=1").openConnection();
                    c.setConnectTimeout(2000);
                    c.setReadTimeout(20000);
                    InputStream in = c.getInputStream();
                    ByteArrayOutputStream bo = new ByteArrayOutputStream();
                    byte[] buf = new byte[4096];
                    int n;
                    while ((n = in.read(buf)) > 0) bo.write(buf, 0, n);
                    in.close();
                    ok = new String(bo.toByteArray(), "UTF-8").contains("\"loggedIn\":true");
                } catch (Exception e) {
                } finally {
                    if (c != null) c.disconnect();
                }
                if (ok) {
                    loggingIn = false;
                    runOnUiThread(new Runnable() { public void run() { loadUi(); } });
                } else if (loggingIn) {
                    handler.postDelayed(new Runnable() { public void run() { pollLogin(); } }, 2500);
                }
            }
        }).start();
    }

    @Override
    public void onBackPressed() {
        if (loggingIn) { loadUi(); return; }
        if (webView.canGoBack()) webView.goBack(); else super.onBackPressed();
    }

    @Override
    protected void onDestroy() {
        try { if (proc != null) proc.destroy(); } catch (Exception e) { }
        if (webView != null) webView.destroy();
        super.onDestroy();
    }
}
