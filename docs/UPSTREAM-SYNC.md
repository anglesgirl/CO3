# CO3 上游同步与 ECH 代理重接指南

本 fork（anglesgirl/CO3）= 上游 tbvns/CO3 最新版 + 我方 Go ECH 代理。
当前基线：上游 `V0.1.0-RC2`（commit `6f1de33`），分支 `feat/go-ech-proxy-rc2`，
测试包版本 `V0.1.0-RC2-ech-test`。

设计原则：**我方改动全部隔离成独立模块或明确的接入点**，对上游文件的
侵入压到最小。每次上游更新后，只需按本文重新接一遍接入点即可恢复。

## 一、模块清单（新增文件，同步时整体保留）

| 路径 | 作用 |
|---|---|
| `ech/go.mod`、`ech/go.sum` | Go 模块（go 1.26.8，含 uTLS 依赖） |
| `ech/echproxy/echproxy.go` | Go ECH 代理核心：127.0.0.1 监听、DoH 解析、ECH 握手、CookieJar、CF IP 三阶段优选入口 |
| `ech/echproxy/browser.go` | **浏览器指纹统一画像**：uTLS Chrome ClientHello（HelloChrome_131）+ HTTP 头归一化 |
| `ech/echproxy/preferred.go` | Cloudflare IP 三阶段优选（采样→延迟→测速，缓存 12h） |
| `android/app/src/main/java/com/co3/ech/` | Kotlin 侧：`EchProxyCore`（Go 运行时门面+端口落盘+前台恢复）、`LocalEchProxy`（WebView 端口门面+URL 改写）、`ReactNativeEchFactory`（RN OkHttp 工厂，端口失效自愈、失败绝不直连）、`EchProxyForegroundObserver`（前台恢复）、`CoWebViewHelper`（WebView 子请求拦截）、`EchWebViewManager`（应用内浏览器+登录桥）、`EchProxyModule`（`NativeModules.EchProxy`）、`EchWebViewPackage`、`EchHosts`（受保护域名判定） |
| `android/app/src/main/java/com/co3/CoCookieModule.kt` | CookieManager RN 桥（模块名 `CoCookieModule`） |
| `android/app/src/main/java/com/co3/CoDiagModule.kt` | 诊断 RN 桥（模块名 `CoDiag`） |
| `android/app/src/main/java/com/co3/Diagnostics.kt` | 原生诊断（依赖 coroutines） |
| `android/app/src/main/res/xml/network_security_config.xml` | 明文仅放行 127.0.0.1/localhost |
| `android/app/src/main/res/xml/file_paths.xml` | FileProvider 路径（诊断导出） |
| `main/web/echKy.js` | JS 侧 ECH 入口：默认 Cloudflare Gateway DoH、内置 ECH 公钥快照、30s 冷却重试；iOS 链路用，Android 业务请求主要走 RN 工厂 |
| `main/web/ao3Transport.js` | AO3 唯一业务传输门面（Android 裸 ky 靠 RN 工厂拦截，iOS 走 echKy） |
| `main/components/EchBrowser/index.jsx` | 应用内 ECH 浏览器宿主 + `openEchBrowser`（AO3 域名唯一打开方式，fail-closed） |
| `main/utils/diag.js` | JS→原生诊断转发 |
| `main/utils/remoteLog.js` | 远程诊断上报 |
| `main/utils/analytics.js` | Firebase Analytics 惰性打点（缺失静默） |
| `main/utils/logExport.js` | 诊断日志导出 |
| `main/web/account/accountIdentity.js` | 登录后真实用户名/pseud 解析 |
| `android/app/src/main/res/drawable/splash_window_background.xml`、`drawable-night/` 同名、`drawable-nodpi/splash_frame_{light,dark}_0..7.png` | 冷启动窗口背景：图标+旋转弧线动画+“加载中”跳点（浅色底 `#f9fafb` / 深色底 `#1f2937` 与 JS 主题一致）；由 `values/styles.xml` 的 `AppTheme.android:windowBackground` 引用，JS 首帧渲染后自动覆盖。同步上游时整体保留这三组资源与 styles 里那一行，**不要加 SplashScreen 依赖**。 |

## 二、对上游文件的接入点（同步时逐项核对，改动都很小）

以下文件是上游原有文件，我方只做了带 `【我方 ECH 接入点】` 注释的最小改动。
同步上游新版时，以上游新版为准重做这些小改动，**不要整文件覆盖**。

1. **`android/app/src/main/java/com/co3/MainApplication.kt`**
   - `getPackages()` 增加 `EchWebViewPackage()` 与匿名 `ReactPackage`
     （注册 `CoCookieModule`、`CoDiagModule`）。
   - `onCreate()` 在 `loadReactNative` **之前**只注册 OkHttp 工厂
     （`OkHttpClientProvider.setOkHttpClientFactory(ReactNativeEchFactory())`，
     反射调用，不触发 native 初始化）；`Diagnostics.initialize(this)`；
     注册 `EchProxyForegroundObserver`。
   - `loadReactNative` **之后**：Fresco 兜底初始化（try 包裹）+ 后台线程
     `LocalEchProxy.start()`。⚠️ 绝不能在 `loadReactNative` 之前碰 Go aar，
     否则 Fresco 未初始化会启动即崩（旧版真机教训）。
2. **`android/app/build.gradle`**：加 `libs/echproxy.aar`、`androidx.core:core:1.13.1`、
   `kotlinx-coroutines-android:1.8.1` 依赖；`versionCode` 递增；
   `versionName` 改为 `<上游版本>-ech-test`；`packagingOptions.jniLibs.useLegacyPackaging=true`。
   `applicationId` 改为旧正式包名 `com.anglesgirl.co3`（与
   `google-services.json` 项目 ao3app-a00a3 的 client 匹配；只改
   applicationId、不改 `namespace com.co3`，源码包路径不变）。同步上游时
   勿改回 `com.co3`，否则 Firebase 插件构建直接失败。
3. **`android/app/src/main/AndroidManifest.xml`**：`application` 加
   `networkSecurityConfig` + `extractNativeLibs="true"`；加 FileProvider
   （authorities=`${applicationId}.fileprovider`）。
4. **`main/app.jsx`**：import `EchBrowserHost` 并在 `<WebviewFetcher />` 旁挂载一次。
5. **`main/web/WebviewFetcher.jsx`**：新增导出 `isEchProtectedUrl(url)` 与
   `EchFailClosedError`；`fetchViaWebView`/`postViaWebView` 对受保护域
   （`archiveofourown.org` 及子域）直接 reject（fail-closed）。注意：原生
   `EchWebView`（EchBrowser）不受此限制，走的是 Kotlin 拦截链。
6. **`main/web/requestManager.js`**：主路改走 `ao3Transport`（GET 用 `ao3Text`，
   POST 用 `ao3Request`）；`isCFMode`/`enableCFMode` 对受保护域 fail-closed；
   CF 挑战/超时时受保护域不回退 WebView、如实抛错，非保护域保留上游
   WebView 回退；保留上游 `checkSessionExpiry` 与 `postUrl` 返回形状
   `{ok,status,statusText,url,text}`。
7. **`main/screens/more/LoginScreen.jsx`**：找回密码/邀请链接改用
   `openEchBrowser(...)`，删除 `Linking` 导入。
8. **`main/web/account/login.js`**：整体采用我方登录实现（HAR 对齐的
   Origin/Referer/urlencoded 表单、真实用户名解析），但**保留上游
   `LoginError` 契约**（`code === 'BAD_CREDENTIALS'`），LoginScreen 依赖它。
   同步时若上游改了登录流程，需合并这两点。
9. **`main/web/account/fetchAuthenticityToken.js`**：我方实现（含
   `fetchLoginFormFields` 返回 `{token, commit}` 与页面语言配套的 commit）。
   注意保留上游导出的 `fetchLoginAuthenticityToken` 兼容名。
10. **`main/storage/Credentials.js`**：新增 `hasUserCredentials`、`getPseud`、
    `setPseudOnly`、`deletePseudOnly`、`setUsernameOnly` 等；`deleteCredsToken`
    走原生清 Cookie。同步时核对上游是否改了存储结构。
11. **`main/web/other/kudoRequest.js`**：一处适配——`postUrl` 返回 `text`
    字符串，旧代码按 `response.text()` 调用，改成双形状兼容。上游若修了
    自身不一致，此处可删除。
12. **`main/constant.js`**：`co3Version` 改为 `<上游版本>-ech-test`。
13. **`languages/en.json`、`zh-CN.json`、`fr.json`**：各补 4 个 key
    （`ech_browser_unsupported`、`ech_browser_fail_closed`、
    `ech_browser_hint_title`、`ech_browser_hint_ok`）。fr 无旧版译文，
    本轮为新译，同步时以英/中为准校对。
16. **ECH 未覆盖出口收口（2026-12-31 审计修复批）**：上游原有文件
    恢复我方接线，同步时逐项核对——
    - `main/web/download/NativeDownload.js`：经 `echFetch` 走本地代理下载
      （fail-closed + 3 次重试），禁止裸 `RNFS.downloadFile` 直连 AO3。
    - `main/screens/workScreen.jsx`：`handleNativeDownload` 改调
      `nativeDownload`（惰性 require）；作品页“在浏览器打开”走
      `openEchBrowser`。
    - `main/screens/chapterReader.jsx`：章节内链走 `openEchBrowser`；
      注入脚本含外链图片 wsrv.nl 失败兜底（仅失败时替换，AO3 自身域名不动）。
    - `main/screens/more/BookmarksScreen.jsx`、`ReadLaterScreen.jsx`、
      `UserWorkScreen.jsx`、`main/components/app/SideMenu.jsx`（donate）、
      `main/onboard/Screens/Step4Screen.jsx`：AO3 外跳统一 `openEchBrowser`
      （非保护域由组件内部回落 Linking，ko-fi 等不受影响）。
    - `main/web/account/fetchAuthenticityToken.js`：kudo 取 token 用 https。
    - `ReactNativeEchFactory`：按 `HttpUrl.host` + `EchHosts.isProtected`
      判定（含子域），http/https 均改写到 127 回环，失败抛 IOException。
    - `main/screens/advancedSearch.jsx`、`main/web/browse/autoComplete.js`：
      自动补全经 `ao3Request`，禁止裸 fetch 直连 AO3。
17. **部分恢复补齐（2026-12-31 第二批）**：同步时逐项核对——
    - `main/screens/more/LoginScreen.jsx`：登录态以
      `hasUserCredentials()`（Cookie user_credentials）为准；登录后
      `fetchAccountIdentity(true)` 解析真实用户名（邮箱登录不存邮箱）；
      登出 `deletePseudOnly()` + `clearIdentityCache()`。保留 RC2 的
      `LoginError/BAD_CREDENTIALS` 错误契约。
    - `main/screens/more/DebugScreen.jsx`：顶部诊断导出区（分享/复制
      两按钮调 `exportDiagnostics`），SQL 调试区保留上游原样。
    - `main/app.jsx`：import `rlog/remoteLogStats/logEnvOnce` 并在 App
      组件首个 useEffect 启动埋点（app_start_env/app_start/app_start_stats）。
    - `UpdateWorker.kt` + `LibraryHeadlessService.kt`：双层前台守卫
      （`AppForegroundTracker.isForeground` 时跳过 headless），防 RN 前台
      启动任务崩进程；同步时勿删，Tracker 已在 MainApplication 注册。
14. **`.github/workflows/android-build.yml`**：私有测试构建——Go 1.26.8 +
    gomobile bind 生成 `echproxy.aar` + 导出符号防回归检查 +
    `assembleRelease` + **只 upload-artifact**。禁止发布 Release、
    禁止推 Latest、禁止走更新通道。上游发版在 `create-release.yml`，
    不要混用。
15. **`.gitignore`**：排除 `android/app/libs/*.aar`。

18. **第三批整块移植（2026-12-31）**：同步时逐项核对——
    - `main/screens/more/AccountCenter.jsx` + `main/web/account/inviteFlow.js`、
      `inviteQueue.js`、`inviteRequest.js`、`passwordReset.js`：账号中心整页
      （登录/找回密码/邀请申请与排队查询/激活），底层走 RC2
      `ao3Request`/`requestManager`/`openEchBrowser`；路由
      `Account=AccountCenter`、`Login=LoginScreen`。
    - 本机 AI 翻译：`android/app/src/main/java/com/co3/hymt/HymtModule.kt`、
      `HymtPackage.kt`、`com/arm/aichat/internal/InferenceEngineImpl.kt`（JNI
      绑定官方 libai-chat.so，.so 由 CI 从官方 Hy-MT Demo APK 下载到
      `jniLibs/arm64-v8a`，见 android-build.yml）；`main/web/translate/*.js`
      六件套；`chapterReader.jsx` 翻译按钮/双语注入、
      `workScreen.jsx` 标题/简介/章节名翻译接线、`Preferences` 翻译区。
      翻译为插入式移植，保留 RC2 结构与第一批 ECH 内链/图片改动。
    - 翻译提速（2027-01-02，ff1029e 之后）：`main/web/translate/translateCache.js`
      新增结果缓存（AsyncStorage `co3_translate_cache_v1`，上限 500 条，
      命中仍过 `looksBrokenZh`）；`bilingual.js translateTextsSmart` 加
      `onItem(index, zh)` 逐段定稿回调 + 缓存分流/回填；
      `deviceTranslate.js translateDevice(texts, onProgress, onItem)`、
      `freeTranslation.js translateTexts(..., onItem)` 同步加逐段回调；
      `workScreen.jsx` 改逐项 `setMetaZh` 流式上屏（标题/简介先、章节名后）；
      `chapterReader.jsx` 在线分支去掉 6 段批等待改逐段写 DOM（device 串行
      分支与 `splitLongText` 整段一次、门禁重试次数不变）。同步上游时按
      插入式接入：新模块独立，回调为可选参数，不改函数返回契约。
    - Edge IP Restricted 逐 IP 冷却换 IP（2027-01-02，d5604aa 之后）：
      `ech/echproxy/echproxy.go` 新增 `isEdgeRestricted`（判响应体含
      "Edge IP Restricted"）、`hostConf.blockedIP/lastDial` 冷却表
      （`edgeBlockTTL`=30min）、`blockEdgeIP`/`filterBlocked`（全冷却
      放行最早到期一个，fail-open 防断网）、`lastDialedIP`/
      `setLastDialedIP`（三处握手成功点 + plainTLSHandshake 回写）；
      `hostDialContext` 候选经 `filterBlocked` 过滤；`ServeHTTP` 请求体
      整读（上限 1MB）+ `newReq` 工厂（头复制/Referer·Origin 改写/
      `normalizeBrowserHeaders` 收进工厂，重试与首发一致），403 命中
      EDGE_RESTRICTED 且可重放时拉黑最近对端 IP、关 h1/h2 空闲连接、
      换 IP 重试最多 2 次（总预算内），耗尽回 502
      `edge_restricted (all candidate IPs refused)`；初始 403 前 500
      字节拼回 body 透传。JS 侧：`ao3Transport.js` 捕获 502 时 clone
      读响应体打标 `ao3_transport_edge_restricted` 并抛
      `why=edge_restricted`（不再在 JS 层重试）；`requestManager.js`
      GET/POST 受保护域统一显示「该线路IP被拒（已自动切换线路仍
      失败），请点重试」，保持 fail-closed 不回退 WebView。同步上游
      时注意 `ServeHTTP` 的 403 段与 `newReq` 工厂不可被上游覆盖；
      DoH IP 优先、优选 fallback 殿后的候选顺序保持不变。
    - 优选种子改回 wto.org（2027-01-02 用户纠正，1188235 之后）：
      `ech/echproxy/preferred.go` 删除全 AS13335 随机采样
      （`sampleAcrossSubnets`/`randomIPInNet`）与官方段采样
      （`sampleFromOfficialSubnet`）；新增 `wtoSeedHost=wto.org`、
      `resolveWtoSeedIPs`（经现有 DoH 链路解析 A/AAAA，只采用
      AS13335 的 IPv4，AAAA 仅记录）、`sampleFromSeedSubnets`
      （只在种子自身 /24 内采样，禁止跨段）；`optimizeFastIPs`
      签名改 `(cachePath, doh)`，种子解析失败直接返回空（只用官方
      IP，绝不回退全段随机）。缓存改名 `ipscan-wto-v2.json` 且
      `ipCache` 新增 `Seed` 字段核对版本（`ipCacheSeedVersion=
      wto-v2`），旧 `ipscan.json`（含 108.162.192.92 那批）永不被读。
      调用点：`Start` 传入参 `doh`（activeDoH 尚未赋值）、拨号失败
      重扫传 `activeDoH`；候选顺序不变（官方解析 IP 优先、wto.org
      优选殿后）。日志统一带 `seed=wto.org` 与种子/优选 IP。
      2027-01-02 实测 wto.org = 172.64.146.66 / 104.18.41.190
      （AAAA 2a06:98c1:310b::ac40:9242 等）。
    - Firebase：`package.json` `@react-native-firebase/app|analytics`、
      `android/build.gradle` google-services classpath、
      `android/app/build.gradle` apply 插件、`google-services.json`
      （项目 ao3app-a00a3，client 包名 `com.anglesgirl.co3`，与
      applicationId 对齐）；`main/utils/analytics.js` 无配置时静默。
    - 品牌：`app.json`/`strings.xml`/i18n `general_app_name` 显示名
      「小雅co3」、mipmap 图标恢复旧版、AboutScreen 只留作者博客行
      （anglesya.win）、SideMenu 删 ko-fi（AO3 donate 保留走
      `openEchBrowser`）。
    - iOS 桥（第 14 项，未验证）：`ios/EchProxyBridge/`、`ios/HymtBridge/`
      本地 pod + `ios/Podfile` + `ios-build.yml` gomobile/llama 步骤，
      单独触发 iOS CI 验证，结论不与安卓混报。

## 三、登录 WebView 模式（必须原样保留，不要改直连）

1. 页面入口：`EchWebViewManager.setSourceUrl` 把
   `https://archiveofourown.org/...` 改写为 `http://127.0.0.1:<port>/...`；
   代理未就绪时 fail-closed 加载 `about:blank`，绝不直连。
2. 子请求：`CoWebViewHelper.intercept`——127/localhost 放行、登录 POST
   放行给 JS 桥、其余 GET 重写到本地 Go 代理、失败重试 1 次、受保护域
   失败回 502（fail-closed）、非保护域放行回 WebView。
3. 注入脚本：`injectLocalRewrite`（幂等 `window.__coLocalRewrite`）改写
   页内 fetch/XHR/location 到 127 地址。
4. 登录提交：`CoBridge.postLogin` 用不跟随重定向的 OkHttp POST 到本地
   代理（Referer/Origin 保持 `https://archiveofourown.org`、`return_to=%2F`），
   读 302 的 `user_credentials` 判成功，双写 CookieManager（原 URL +
   `https://archiveofourown.org/`），emit `LoginSuccess`。
5. Cookie 同步：页面加载完成后 `EchProxyCore.syncCookiesToCookieManager`
   把 Go jar 的 AO3 域 cookie 同步进 CookieManager（host-only 改写后的
   127 域 cookie 浏览器能收、AO3 域供登录态识别，两份并存）。

## 四、后台被杀恢复（不做前台服务保活、不做 SNI 切片）

- Go 代理同进程内嵌（gomobile aar），进程死则代理死，**不做常驻保活**。
- `EchProxyCore` 把端口/DoH/IP 参数落盘（SharedPreferences `co3_ech_proxy`）；
  进程重启后优先复用同一端口（被占才换新），已加载页面里的 127 地址尽量有效。
- 切回前台：`EchProxyForegroundObserver`（ProcessLifecycleOwner onStart）
  自动 `ensureRunningOnForeground()` 用上次参数重新拉起。
- 请求时兜底：`ReactNativeEchFactory` 拦截器发现端口失效时自愈拉起；
  拉起失败抛 `IOException` 报错，**绝不放行直连** AO3（避免明文 SNI）。
- 不实现 SNI 切片/分段发送兜底，只走 Go ECH 主路径（ECH 最稳）；
  非 AS13335 域名走普通 TLS over DoH 地址（仍绕开被污染的系统 DNS）。
- **ECH 受保护域 fail-closed（2026-12-31 修复，真机日志
  `plain TLS handshake failed`）**：主域名 `archiveofourown.org`
  （含 `www.` 子域，`isProtectedHost` 按 Start 传入的 `primaryTarget`
  判定）在 ECH 未就绪/握手失败时**绝不降级普通 TLS**。`hostDialContext`
  对受保护域逐个候选 IP 试 ECH（含 server `retry_configs` 兜底），
  全失败后 `refreshECHConfig` 强制绕缓存刷新（DoH 多端点 →
  operator fallback → 内置快照）再逐 IP 重试一轮，仍失败报错。
  AS13335 非受保护上游仍保留降级普通 TLS。同步上游时勿把受保护域
  重新并入通用降级路径。内置 ECH 快照当前值：
  `AEX+DQBBCAAgACDiab1ed9Ns7/Ip398Qkxt9GXL1/9Ow+AxZBD7EhDqLNwAEAAEAAQASY2xvdWRmbGFyZS1lY2guY29tAAA=`
  （2026-12-31 晚间经 cloudflare-dns.com 与目标自身 HTTPS ech= 核对；
  白天值当日已轮换失效，晚间另有一并行值 AEX+DQBBTQAgACARDE...，内置
  只放与目标自身一致的一份，过期以实时拉取与真机握手为准）。
- **启动时实时拉取最新 ECH 配置（2026-12-31 用户要求）**：每次打开
  App / Go 代理启动、首次为某 host 建 transport 时，
  `loadECHConfigWithFallbacks` 优先实时拉取：① cloudflare-ech.com
  HTTPS `ech=`（多 DoH 端点顺序试，总预算 `dohQueryBudget=12s`、
  单端点封顶 `dohTimeout=5s`，失败不无限阻塞首次打开）→ ② 目标自身 HTTPS `ech=` →
  ③ 落盘缓存（5h TTL）→ ④ operator fallback → ⑤ 内置快照。
  拉取成功立即落盘更新缓存并用于本次握手；握手被拒时 server
  `retry_configs` 仍兜底并回写缓存。内置快照只作最后兜底，
  公钥轮换后靠实时拉取/retry 自愈，不要指望长期靠更新快照维持。
- **DoH 端点 IP 直连兜底（2026-12-31 晚修复）**：无 customIPs 时
  `dohDialContext` 经 `resolveDoHHostIPs(activeDoH)` 解析网关端点 IP
  （系统 DNS 3s 超时 + 内置 162.159.36.5/20）直连 DoH（SNI 保持端点
  域名），不再裸走系统 DNS；Gateway 段 IP 只连 DoH 端点本身，禁止
  并入连 AO3 的 customIPs（CF 1034）。诊断导出走 `SnapshotLogs`
  （拷贝不清），`EchProxyCore` 启动成功与 echKy 预热结果写
  `Diagnostics.trace` 落盘（`boot.proxy_started`/`boot.warmup_*`），
  保证导出含本次会话 config/dns/handshake 链。
- **稳定性加固（2027-01-01）**：连接池 h1 设 MaxIdleConnsPerHost=4/
  MaxConnsPerHost=8、IdleConnTimeout=90s（http2.Transport 无上限字段，
  靠多路复用）；`hostConf.ech` 加 RWMutex（getECH/setECH），
  `refreshECHConfig` 单航班（echRefreshMu）防并发重复拉取；
  ServeHTTP 失败按 stage=timeout/canceled/ech_handshake/conn_reset/
  dial/transport 分类记 `req.fail`，上游 5xx 记 `req.upstream5xx`，
  导出可直接区分阶段；`ao3Transport` 仅 GET 对超时/502/503/525/
  重置类做 2 次退避重试（600ms/1500ms），POST 不重试、4xx 不重试；
  RN OkHttp 工厂超时对齐 connect 15s/read 60s/call 75s（略大于 Go 60s）。


## 五、浏览器指纹（TLS + HTTP 头）

- TLS：uTLS `HelloChrome_131`——cipher/扩展顺序、supported groups、
  key shares、ALPN(h2, http/1.1)、GREASE、ECH 扩展与真 Chrome 131 对齐
  （JA3/JA4 层面）。ECH 时 `MinVersion=TLS13`；`ECHAccepted` 与
  `retry_configs` 逻辑保留（主域名 ECH 失败不降级普通 TLS，避免挑战页死循环）。
- HTTP 头：Go 侧 `normalizeBrowserHeaders` 统一归一——UA 与 Sec-CH-UA*
  与 ClientHello 同为 131；Accept/Accept-Language/Sec-Fetch-* 缺失时按
  浏览器惯例补齐；删除 Go/OkHttp 特征头（Accept-Encoding 手写值、
  X-Forwarded-*）。WebView 已有 Sec-Fetch-* 时保留真实取值。
- 登录页显式写的 UA 同样用 Chrome 131 Android 画像，最终以 Go 归一为准，
  两条链路（WebView / RN）不互相矛盾。
- 已知残留（接受，不做绕过）：Go `net/http` 的 HTTP/2 SETTINGS 帧与
  HPACK 头顺序仍是 Go 栈特征；页内 JS 的 `navigator` 指纹仍是 Android
  WebView。AO3 对非浏览器流量敏感、真浏览器偶尔也会被判机器人，
  本实现不硬编码绕挑战逻辑，遇到挑战如实报错。

## 六、以后同步上游的步骤

1. `git fetch upstream`，确认上游最新 tag/commit，记录基线。
2. 从新上游切新分支（或 merge upstream），先解决上游自身变更。
3. 整体保留第一节的独立模块文件（`ech/`、Kotlin `ech/` 包、JS 新增文件）。
4. 按第二节清单逐项重做 15 处接入点小改动（都带 `【我方 ECH 接入点】` 注释，
   全仓搜索即可定位）。
5. 更新 `versionName`/`co3Version`/`versionCode`。
6. 本地只做语法检查：`go build ./... && go vet ./...`（在 `ech/` 下）、
   JS 用 `node --check`；**禁止本地编译 APK**（只走 GitHub Actions）。
7. 推送分支，用连接器 gh 触发 `android-build.yml`（workflow_dispatch，
   `release_tag` 填分支名），等 gomobile 符号门禁与构建通过。
8. 下载私有 artifact 校验文件名/大小/SHA256，确认未发布 Release。
9. 真机验证重点：冷启动登录（WebView 127 模式）、切后台被杀后切回前台
   恢复、点「找回密码」走应用内浏览器、kudos/bookmarks/markedLater POST。

## 七、常见坑

- `loadReactNative` 之前绝不碰 Go aar（Fresco 未初始化启动即崩）。
- gomobile bind 后不要在 `ech/` 跑 `go mod tidy`（会清掉 x/mobile require）。
- `npm ci` 依赖 lockfile；上游改了依赖需重新生成 lockfile 再提交。
- 远程 TXT 配置下发已永久移除，不要加回；配置走 app 内设置
  （echKy 的 `setDoh`/`setCustomIPs`）。
- Go 版本必须 ≥1.26.5（CVE-2026-42505 ECH 隐私泄漏修复），CI 用 1.26.8。
