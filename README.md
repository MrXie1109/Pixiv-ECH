# Pixiv-ECH

用 **ECH（Encrypted Client Hello）** 直连 Pixiv 的自建轻量客户端 + Android App。普通访问走自己的界面（比官方 SPA 轻很多），**只有登录借用官方网页**：桌面端打开独立的官方登录窗口，Android 端用 App 内 WebView 加载官方登录页。

> 仅供学习与技术研究，非 Pixiv 官方产品。请遵守 Pixiv 的服务条款与当地法律。

## 下载

- **Windows 桌面版**：[Pixiv-ECH.exe](https://github.com/MrXie1109/Pixiv-ECH/releases/latest/download/Pixiv-ECH.exe)（[SHA-256](https://github.com/MrXie1109/Pixiv-ECH/releases/latest/download/Pixiv-ECH.exe.sha256)）
- **Android 版**：[Pixiv-ECH.apk](https://github.com/MrXie1109/Pixiv-ECH/releases/latest/download/Pixiv-ECH.apk)（arm64-v8a，Android 7+；[SHA-256](https://github.com/MrXie1109/Pixiv-ECH/releases/latest/download/Pixiv-ECH.apk.sha256)）

## 功能

- **排行榜**：日榜 / 周榜 / 月榜 / 新人
- **搜索**：标签 / 标题 / 简介合并的模糊搜索，支持
  - 类型：全部 / 插画 / 漫画 / 动图 / 小说
  - 排序：最新 / 热度（按收藏+点赞本地统计）/ 男性热度 / 女性热度 / 最早
  - 范围：模糊 / 仅标签 / 标题+简介
  - 作品 ID 直接打开、画师 ID 看作品；点卡片作者也能看该画师的作品
- **作品详情**：简介 HTML 换行渲染、全部页面、**下载原图压缩包**（高优先级 + 真流式：响应头立即 flush、第 1 页按 64KiB/1MiB 分块边下边写、其余页面完成一页写一页（不按顺序等待）；预探测每页大小精确设置 Content-Length，浏览器显示总大小和进度条；同一作品并发下载去重；整体 8 分钟超时、首块 15s、分块 25s 超时重试）、全屏大图（先小图占位再后台载入原图，滚轮缩放/拖动/翻页）
- **小说**：小说搜索与阅读页（标题/作者/标签/简介/正文/字数/浏览/收藏）
- **推荐**：根据本机浏览记录的标签、画师、时间衰减做个性化推荐
- **本地浏览记录**：纯本地存储（不是登录账号），可单条删除/清空
- **R-18 独立分区**：独立入口 + 18+ 确认 + 密码门；普通搜索/排行/推荐均过滤 R-18
- **R-18 分区内搜索与普通搜索同款筛选**：排序 / 类型（插画/漫画/动图/小说）/ 范围 / 作品ID / 画师ID；界面重新打磨（卡片圆角、筛选条、R-18 成人门）
- **登录**：桌面端通过经 ECH 转发的官方登录窗口；Android 端用 WebView 内官方登录页。登录 Cookie 自动回写，持久登录
- **搜索记录**：每一次搜索都会被记录（普通搜索、R-18 搜索、画师 ID、作品 ID、推荐标签点击），在搜索页、R-18 页和「记录」页都有搜索记录标签条，点击即可重新搜索，支持单条删除与清空；纯本地保存
- 全站接口与图片走 ECH 出站；启动时并行查询多个 DoH 源取 ECH 配置、并发竞速选最快边缘 IP 并收集多条备用线路；请求失败自动换线
- **多线路并行拉图（调优版）**：首块只取 64KiB 快速拿到总大小，之后按 1MiB 分块、16 个并发 worker 把剩余块轮流分给主线路 + 5 条备用 Cloudflare 边缘并行拉取（HTTP Range），分块失败自动重试其它边缘、整体失败降级单连接；多页 ZIP 同时并行下载多张图。实测 8.46MB 原图：单连接 33.3s（248 KB/s）→ 8.6s（966 KB/s，约 3.9 倍）；19.8MB 原图约 26s
- **图片优先级调度**：缩略图/小预览/详情首图 = 高优先级（16 并发）；原图/大图/大图预览/下载 = 低优先级（4 并发）。用户请求小图时，正在进行的低优先级分块会被立刻打断把带宽让出来，等前台空闲后低优先级自动从断点续传（不报错、不丢进度）；浏览器取消请求（切页/关弹窗）时也会立刻停止对应分块

## 桌面版用法

双击 `Pixiv-ECH.exe` 启动本地 WebUI（默认 `http://127.0.0.1:8765`，端口占用自动 +1）并打开浏览器。首次使用点右上角「登录」→「用官方窗口登录 Pixiv」，登录页面里的回跳、验证码都通过 ECH 代理加载。登录后状态保留，右上角显示「已登录」。

> 首次在 Pixiv 设置里需要手动开启 R-18 作品显示，R-18 分区才能加载内容。

常用命令：

```
Pixiv-ECH.exe                 # 启动自建界面的本地 WebUI
Pixiv-ECH.exe stop            # 停止本地 WebUI/登录代理
Pixiv-ECH.exe probe           # ECH 连通性测试
Pixiv-ECH.exe get <URL>       # 用 ECH 通道 GET 任意 URL（调试）
```

## Android 版

`Pixiv-ECH.apk`（arm64-v8a，Android 7+）：内置同一个 Go ECH 后端作为 native 进程，App 内用 WebView 加载本地自建界面。点「登录」时同一个 WebView 打开官方 Pixiv 登录页，WebView 流量通过 AndroidX `ProxyController` 导到本地 `127.0.0.1:17897`：`*.pixiv.net` / `*.pximg.net` 走 ECH，验证码等第三方域名由代理直接转发。登录成功后自动回到自建界面。

> 源码在 `android/`，编译步骤见 [android/README.md](android/README.md)。APK 使用自签名证书，仓库不包含签名私钥。

## 原理

1. 经 DoH（AliDNS / 360 DoH）查询 `cloudflare-ech.com` 的 HTTPS(65) 记录，得到 `ECHConfigList` 和边缘 IP 提示
2. 用 Go `crypto/tls` 的 TLS 1.3 + ECH 连 Cloudflare 边缘 IP：外层 SNI 是 `cloudflare-ech.com`，真实的 `www.pixiv.net` / `i.pximg.net` 在加密的内层
3. 启动时对多个边缘 IP 并发竞速取延迟最低；请求失败自动重新选线重试
4. 本地起一个只监听 `127.0.0.1` 的临时 HTTPS 代理（自动生成临时 CA 证书 + PAC），把浏览器的 Pixiv 流量转成 ECH 出站；Chrome 用独立 `--ignore-certificate-errors` 配置
5. 图片请求带 `Referer: https://www.pixiv.net/`；所有 Cookie 只保存在本机

## 项目结构

```
main.go         CLI 入口、ECH 传输、边缘 IP 竞速/自动换线
server.go       自建 WebUI 的本地 HTTP 服务（排行/搜索/详情/小说/画师/图片/R18/历史/推荐）
web/index.html  自建前端（原生 JS/CSS，无外部依赖）
echlogin.go     登录用本地 HTTPS 代理 + PAC + 桌面浏览器启动
accelerator.go  可选的官方站全站加速模式
account.go      本地浏览记录/本地身份
recommend.go    本地推荐算法
search_history.go 本地搜索记录（普通/R-18、关键词/画师/作品）
cookie.go       Cookie 读写与登录状态验证
android/        Android WebView 壳源码与编译说明
```

## 编译桌面版

需要 Go 1.27+（用到 `crypto/tls` 的 ECH 支持）：

```
go build -ldflags="-H=windowsgui" -o Pixiv-ECH.exe .
```

## 已知限制

- 仅支持 Chromium 内核浏览器（Chrome / Edge / Brave / Vivaldi / Opera 等）；桌面登录窗口不支持 Firefox
- Android 目前只构建了 arm64-v8a；没有设备/模拟器做真机测试
- 小说内容按纯文本渲染，不解析插图、ruby 等复杂排版
- 热度排序是对当前结果前排 24 条按收藏+点赞做本地统计（Pixiv 官方热门排序对普通账号经常不生效）
- R-18 分区需登录且账号已开启 R-18 显示

## License

[MIT](LICENSE)
