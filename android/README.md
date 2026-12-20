# Pixiv-ECH Android

`MainActivity.java` 是 WebView 壳 + native 进程启动器 + WebView 登录代理协调。

## 架构

- App 通过 `ProcessBuilder` 启动 `libpixivech.so`（由 `GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build` 得到的 Go 服务），参数 `ui -open=false -addr 127.0.0.1:8765`
- WebView 加载 `http://127.0.0.1:8765/`
- `ProxyController.setProxyOverride` 将 WebView 流量指到 `127.0.0.1:17897`（`<local>` 绕过）；Go 侧的本地代理对 `*.pixiv.net`/`*.pximg.net` 走 ECH，其它域名直连
- 点击登录时 JS 调用 `PixivECH.openLogin()`，WebView 打开官方登录页；Java 轮询本地 `/api/cookie`，检测到 `loggedIn:true` 后切回自建界面
- WebView 接受本地代理生成的临时证书（`onReceivedSslError` → `proceed()`）
- 为保持桌面风格/登录页兼容，WebView 使用桌面 Chrome UA

## 粗略编译步骤

需要：Go 1.27+、Android SDK Platform 35 的 `android.jar`、`androidx.webkit:webkit`（版本 1.12.1）的 `classes.jar`、`androidx.annotation`、Eclipse ECJ 编译器、Android build-tools（`aapt2`、`d8`、`zipalign`、`apksigner`）和一个 Java 17 运行时。

```
# 1. Go 服务端（Android arm64）
set GOOS=android
set GOARCH=arm64
set CGO_ENABLED=0
go build -o libpixivech.so .

# 2. Java -> class
java -jar ecj.jar -source 1.8 -target 1.8 -nowarn -encoding UTF-8 ^
  -cp "android.jar;webkit-classes.jar;annotation.jar" ^
  -d classes android/src/net/pixivech/app/MainActivity.java

# 3. class + androidx.webkit -> classes.dex
java -cp d8.jar com.android.tools.r8.D8 --release --min-api 24 ^
  --lib android.jar --output dex ^
  classes\**\*.class webkit-classes.jar annotation.jar

# 4. manifest -> base.apk
aapt2 link -o base.apk --manifest AndroidManifest.xml -I android.jar ^
  --min-sdk-version 24 --target-sdk-version 35 --version-code 1 --version-name 1.0

# 5. 把 classes.dex 和 lib/arm64-v8a/libpixivech.so 打进 base.apk，zipalign，再用自己的 keystore 签名
```

`AndroidManifest.xml` 已声明 `INTERNET`、`usesCleartextTraffic=true`、`extractNativeLibs=true`。

> 注意：Go 服务通过 nativeLibraryDir 直接执行，因此必须保持 `extractNativeLibs=true`。
