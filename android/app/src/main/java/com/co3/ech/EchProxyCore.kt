package com.co3.ech

import android.content.Context
import android.util.Log
import android.webkit.CookieManager
import echproxy.Echproxy
import java.net.ServerSocket
import java.net.Socket

/**
 * Go ECH 代理运行时（Android，同进程内嵌）。
 *
 * 【来源】安卓回迁 Go：苹果端与安卓端统一用 `ech/echproxy.go`
 * （gomobile bind 出的 aar）。Go 库通过 JNI 跑在 App 自身进程内（非独立
 * 子进程）——不存在"单独 Go 进程被系统回收"的问题；App 存活即代理存活。
 *
 * 【职责】
 *  - 幂等启动 Go 代理（127.0.0.1:<port>，端口自动选择，撞 already running
 *    先 Stop 再 Start——镜像 iOS EchProxyModule.swift 的防竞态逻辑）
 *  - 状态/日志/cookie jar 的透传（status/drainLogs/jarInfo/clearSessionCookies/fetchTxt）
 *  - 把 Go jar 里的 AO3 域 cookie 同步进 CookieManager：WebView 收的是改写后
 *    的 127.0.0.1 域 cookie（页面 origin），但登录态判据
 *    （hasUserCredentials / 登录成功检测）读 CookieManager 的 AO3 域——
 *    页面加载后同步一次，登录态即可正常识别。
 *
 * 【后台恢复】进程被系统整杀后 runningPort 归零，前台恢复/下一次请求时
 * [ensureStarted] 会重新选端口拉起 Go 代理；上次启动参数（DoH/IP 列表）
 * 记在内存里，恢复时复用，不需要 JS 再传一遍。为避免每次冷启动都换端口
 * 导致 WebView 已加载页面里的 127 地址失效，端口尽量复用上次值（落盘
 * 保存，进程重启后仍优先试同一个端口，被占用才换新端口）。
 *
 * 不依赖 RN（MainApplication 启动时即可调用）；Go aar 由 CI 的 gomobile
 * 步骤生成（见 android-build.yml）。
 */
object EchProxyCore {
    private const val TAG = "CO-ECHPROXY"
    private const val PREF_NAME = "co3_ech_proxy"
    private const val KEY_PORT = "port"
    private const val KEY_DOH = "doh"
    private const val KEY_IPS = "ips"
    const val TARGET = "archiveofourown.org"

    /** Application 注入的 context（拿 cacheDir 存 ECH 配置缓存、SharedPreferences 存端口）。 */
    @Volatile var appContext: Context? = null

    @Volatile
    private var runningPort = 0
    private val lock = Any()

    // 上次成功启动的参数：进程被杀后恢复时复用，避免调用方传空串把 DoH 配置冲掉。
    @Volatile private var lastDoh: String = ""
    @Volatile private var lastIps: String = ""

    val isRunning: Boolean get() = runningPort != 0 && isListening(runningPort)
    val port: Int get() = runningPort
    val baseUrl: String get() = "http://127.0.0.1:$runningPort"

    /**
     * 原生内置默认 DoH 端点（与 JS 侧 echKy.js 的 DEFAULT_DOH_FALLBACKS 同值）。
     *
     * 【2027-01-01 晚间真机根因】安卓业务流量走 OkHttp 工厂直连本地 Go 代理，
     * echKy.js 只在打开调试/导出页时才被 import 加载（logExport.js），日常使用
     * 中 JS 带 DoH 参数的 EchProxyModule.start() 根本不发生；MainApplication
     * 空参抢启后 Go 侧 activeDoH 恒为空 → 实时拉取 ECH 配置永远失败
     * （"no DoH endpoint configured"），只能用已轮换失效的内置快照握手 →
     * 回落 cloudflare-ech.com 默认证书被拒 → fail-closed 502 →
     * 浏览页长时间转圈后 timeout。be60957 的"参数不一致重启"对此路径无效：
     * JS 带参启动压根没被调用，比较无从触发。
     *
     * 因此原生侧兜底：内存/落盘都没有历史参数时用这组默认端点启动 Go，
     * 与 Go 侧 defaultDoH 双层兜底；用户在设置页手配的值（JS 写入
     * AsyncStorage 后经桥传入）仍优先于默认值。
     */
    const val DEFAULT_DOH =
        "https://pieqllv9i7.cloudflare-gateway.com/dns-query," +
            "https://m2b4x7vw98.cloudflare-gateway.com/dns-query," +
            "https://dz1598pphb.cloudflare-gateway.com/dns-query"

    private fun prefs() = appContext?.getSharedPreferences(PREF_NAME, Context.MODE_PRIVATE)

    private fun savedPort(): Int = try {
        prefs()?.getInt(KEY_PORT, 0) ?: 0
    } catch (e: Exception) {
        0
    }

    private fun saveState(port: Int, doh: String, ips: String) {
        try {
            prefs()?.edit()
                ?.putInt(KEY_PORT, port)
                ?.putString(KEY_DOH, doh)
                ?.putString(KEY_IPS, ips)
                ?.apply()
        } catch (e: Exception) {
            Log.w(TAG, "saveState failed: ${e.message}")
        }
    }

    private fun savedState(): Triple<Int, String, String> {
        return try {
            val p = prefs() ?: return Triple(0, "", "")
            Triple(
                p.getInt(KEY_PORT, 0),
                p.getString(KEY_DOH, "") ?: "",
                p.getString(KEY_IPS, "") ?: "",
            )
        } catch (e: Exception) {
            Triple(0, "", "")
        }
    }

    /**
     * 幂等启动：已在跑且参数未变直接复用端口；已在跑但本次传入的
     * doh/ipList 与上次启动参数不同（非空且不一致）→ 先停掉 Go 代理、
     * 清掉可能被失效内置快照污染的落盘 ECH 缓存，再以新参数重启。
     * port=0 时优先复用上次落盘端口（被占用才换新）；
     * doh/ipList 为空时复用上次成功参数。返回实际端口，失败 0。
     *
     * 【2027-01-01 真机根因】MainApplication 在 JS 就绪前以空参
     * LocalEchProxy.start() 拉起 Go 代理，JS 随后带 DoH 端点调
     * EchProxyModule.start() 时，旧逻辑见"已在跑"直接返回端口，
     * 新 DoH 参数被丢弃 → Go 侧 activeDoH 为空 → 实时拉取 ECH 配置
     * 永远失败、只能用已轮换失效的内置快照 → 握手回落默认证书被拒。
     * trace 里 boot.proxy_started hasDoh=false 而 JS console 显示
     * starting proxy (doh=三个网关端点) 即此竞态的直接证据。
     */
    fun ensureStarted(port: Int, doh: String, ipList: String): Int {
        // Go Start() 同步执行三阶段优选（无缓存时 ≤10s）+ 监听绑定，调用方
        // 多在 OkHttp 拦截器/桥线程上，直接同步等待会把首个请求卡满优选时长
        // （2027-01-01 292 复盘：warmup 31213ms 的前段即含此同步等待）。
        // 改为：锁内先判“已在跑且参数未变”直接返回；需要真正 Start 时在
        // 后台线程异步执行，调用方通过 awaitStarted 等待就绪（拦截器已有
        // awaitStarted→ensureStarted 自愈路径；桥线程同样先 await）。
        // configChanged 判定与重启清缓存仍在锁内同步完成，保证参数语义不变。
        var startingWaitLocal = false
        synchronized(lock) {
            val effDoh0 = doh.ifEmpty { lastDoh.ifEmpty { savedState().second }.ifEmpty { DEFAULT_DOH } }
            val effIps0 = ipList.ifEmpty { lastIps.ifEmpty { savedState().third } }
            val changed0 = effDoh0 != lastDoh || effIps0 != lastIps
            if (runningPort != 0 && isListening(runningPort) && !changed0) {
                traceProxy("boot.proxy_reused", runningPort, effDoh0, effIps0)
                return runningPort
            }
            if (starting) {
                // 已有后台启动在进行：标记等待后释放锁，在锁外等它完成，
                // 避免并发 Start 撞 already running 后反复 stop/start。
                // 注意：绝不能持 lock 睡眠等待——后台线程 startLocked 需要
                // 同一把 lock 才能完成启动，持锁等待必然等满超时(292 复盘)。
                startingWaitLocal = true
            } else {
                starting = true
            }
        }
        if (startingWaitLocal) {
            val waited = awaitStarted()
            return waited
        }
        // 锁外在后台线程真正 Start；本调用方等待就绪后返回端口（与旧同步语义一致，
        // 只是不再占住调用线程执行优选扫描——等待本身可被 OkHttp callTimeout 截断）。
        Thread {
            try {
                startLocked(port, doh, ipList)
            } finally {
                synchronized(lock) { starting = false }
            }
        }.apply { isDaemon = true; name = "co-ech-start" }.start()
        return awaitStarted()
    }

    @Volatile private var starting = false

    private fun startLocked(port: Int, doh: String, ipList: String): Int {
        synchronized(lock) {
            // 恢复路径：本次没传参就用上次记下的（内存优先，其次落盘，
            // 最后原生内置默认端点——见 DEFAULT_DOH 注释，这是晚间真机
            // "activeDoH 恒为空"的根治点）。
            val effDoh = doh.ifEmpty { lastDoh.ifEmpty { savedState().second }.ifEmpty { DEFAULT_DOH } }
            val effIps = ipList.ifEmpty { lastIps.ifEmpty { savedState().third } }
            val configChanged = effDoh != lastDoh || effIps != lastIps
            if (runningPort != 0 && isListening(runningPort)) {
                if (!configChanged) {
                    traceProxy("boot.proxy_reused", runningPort, effDoh, effIps)
                    return runningPort
                }
                // 已在跑但参数变了（典型：MainApplication 空参抢先启动后
                // JS 带真实 DoH 端点到达）：停掉旧实例并清缓存后重新 Start，
                // 否则新参数永远进不了 Go，等于没传。
                Log.i(
                    TAG,
                    "ECH proxy config changed (doh: ${lastDoh.isNotEmpty()}->${effDoh.isNotEmpty()}, " +
                        "ips: ${lastIps.isNotEmpty()}->${effIps.isNotEmpty()}); restarting Go proxy",
                )
                runCatching { Echproxy.stop() }
                runningPort = 0
                clearEchCache()
            } else if (configChanged) {
                // 未在跑但参数与上次不同：上次会话落盘的 ECH 缓存可能已是
                // 失效内置快照（refresh 失败回写），清掉让实时拉取主导。
                clearEchCache()
            }
            var chosen = when {
                port != 0 -> port
                savedPort() != 0 && !isListening(savedPort()) -> savedPort()
                else -> freePort()
            }
            if (chosen == 0) return 0
            val cache = appContext?.cacheDir?.absolutePath?.let { "$it/ech-public-config.json" } ?: ""
            try {
                // gomobile: func Start(listen, target, echB64, doh, ipList, cpArg string, insecure bool) error
                Echproxy.start("127.0.0.1:$chosen", TARGET, "", effDoh, effIps, cache, false)
            } catch (e: Exception) {
                if (e.message?.contains("already running", ignoreCase = true) == true) {
                    // 旧实例端口未知（JS 重载/重启竞态）→ 停掉重启，比整个 App 断网好。
                    runCatching { Echproxy.stop() }
                    try {
                        Echproxy.start("127.0.0.1:$chosen", TARGET, "", effDoh, effIps, cache, false)
                    } catch (e2: Exception) {
                        Log.w(TAG, "restart failed: ${e2.message}")
                        return 0
                    }
                } else if (e.message?.contains("address already in use", ignoreCase = true) == true && port == 0) {
                    // 复用端口被别的进程占用 → 换一个空闲端口再试一次。
                    val retry = freePort()
                    if (retry == 0) return 0
                    chosen = retry
                    try {
                        Echproxy.start("127.0.0.1:$chosen", TARGET, "", effDoh, effIps, cache, false)
                    } catch (e2: Exception) {
                        Log.w(TAG, "start on fresh port failed: ${e2.message}")
                        return 0
                    }
                } else {
                    Log.w(TAG, "start failed: ${e.message}")
                    return 0
                }
            }
            runningPort = chosen
            lastDoh = effDoh
            lastIps = effIps
            saveState(chosen, effDoh, effIps)
            Log.i(TAG, "ECH proxy listening on http://127.0.0.1:$chosen")
            // 2026-12-31 补 trace：新版此前全仓无 Diagnostics.trace 调用点，
            // 导出只有旧落盘 trace、本会话段恒空。启动成功是还原
            // config/dns/handshake 链的第一环，先落盘再说。
            traceProxy("boot.proxy_started", chosen, effDoh, effIps)
            return chosen
        }
    }

    /** 删除落盘 ECH 配置缓存（参数变更重启时用，避免失效内置快照被当缓存复用）。 */
    private fun clearEchCache() {
        try {
            appContext?.cacheDir?.let { java.io.File(it, "ech-public-config.json").delete() }
        } catch (_: Exception) {
        }
    }

    private fun traceProxy(event: String, port: Int, doh: String, ips: String) {
        runCatching {
            com.co3.Diagnostics.trace(
                event,
                mapOf(
                    "port" to port,
                    "hasDoh" to doh.isNotEmpty(),
                    "doh" to doh.take(200),
                    "hasIp" to ips.isNotEmpty(),
                    "ips" to ips.take(200),
                ),
            )
        }
    }

    /**
     * 前台恢复入口：进程被杀后首次回到前台时调用。代理不在跑就用上次参数拉起，
     * 在跑则直接返回当前端口。幂等，可在每次 onStart 反复调用。
     */
    fun ensureRunningOnForeground(): Int {
        if (isRunning) return runningPort
        return ensureStarted(0, lastDoh, lastIps)
    }

    /**
     * 请求线程专用自愈：等一次正在进行的启动完成（最多 [START_WAIT_MS]），
     * 避免 OkHttp 拦截器在 MainApplication 后台线程尚未启动完 Go 代理时
     * 各自触发 ensureStarted 撞锁排队、或误判 port==0 抛 fail-closed。
     * 启动完成后端口必定就绪（或确认启动失败），再返回。
     */
    fun awaitStarted(timeoutMs: Long = START_WAIT_MS): Int {
        // 软超时 timeoutMs(3s)：覆盖“后台线程还没来得及置 starting”的竞态窗口；
        // 若确实已有后台启动在进行（starting=true），Go Start 无缓存优选最长
        // 约 10s，须等到启动真正结束或硬上限 START_HARD_WAIT_MS，避免 3s 处
        // 误判失败让桥/拦截器报 ECH_START_FAILED 后再从头重试（292 复盘）。
        // 硬上限 12s 仍在 OkHttp callTimeout(75s) 与 JS ky(25s) 预算内。
        val start = System.currentTimeMillis()
        val softDeadline = start + timeoutMs
        val hardDeadline = start + START_HARD_WAIT_MS
        while (true) {
            if (runningPort != 0 && isListening(runningPort)) return runningPort
            val now = System.currentTimeMillis()
            if (now >= hardDeadline) break
            if (now >= softDeadline && !starting) break
            try {
                Thread.sleep(50)
            } catch (_: InterruptedException) {
                Thread.currentThread().interrupt()
                break
            }
        }
        return if (runningPort != 0 && isListening(runningPort)) runningPort else 0
    }

    private const val START_WAIT_MS = 3000L
    private const val START_HARD_WAIT_MS = 12000L

    fun stop() {
        synchronized(lock) {
            runCatching { Echproxy.stop() }
            runningPort = 0
        }
    }

    fun lastStatus(): String = runCatching { Echproxy.lastStatus() }.getOrDefault("")
    fun drainLogs(): String = runCatching { Echproxy.drainLogs() }.getOrDefault("")
    /** 诊断导出专用：返回 Go 日志拷贝不清缓冲（echKy 每 5s drain 会清掉导出要读的那份）。 */
    fun snapshotLogs(): String = runCatching { Echproxy.snapshotLogs() }.getOrDefault("")
    fun jarInfo(): String = runCatching { Echproxy.jarInfo() }.getOrDefault("")
    fun clearSessionCookies() = runCatching { Echproxy.clearSessionCookies() }
    fun fetchTxt(doh: String, name: String): String =
        runCatching { Echproxy.fetchTxt(doh, name) }.getOrDefault("")

    fun isListening(port: Int): Boolean = try {
        Socket("127.0.0.1", port).use { true }
    } catch (e: Exception) {
        false
    }

    fun freePort(): Int = try {
        ServerSocket(0).use { it.localPort }
    } catch (e: Exception) {
        0
    }

    // 单行形如：
    //   user_credentials="xxx" domain="archiveofourown.org" path="/" secure=true maxAge=0
    private val COOKIE_LINE =
        Regex("""^\s*([^=\s"]+)="([^"]*)" domain="([^"]*)" path="([^"]*)" secure=(\w+) maxAge=(-?\d+)""")

    /**
     * 把 Go jar 里的 AO3 域 cookie 同步进 CookieManager（AO3 域）。
     * 页面加载后调用（EchWebViewManager.onPageFinished）；幂等，可反复调。
     */
    fun syncCookiesToCookieManager() {
        val info = jarInfo()
        if (info.isBlank() || info.startsWith("jar: nil") || info == "jar: empty") return
        val cm = CookieManager.getInstance()
        for (line in info.split('\n')) {
            val m = COOKIE_LINE.find(line) ?: continue
            val name = m.groupValues[1]
            val value = m.groupValues[2]
            val domain = m.groupValues[3]
            val path = m.groupValues[4]
            val secure = m.groupValues[5].equals("true", ignoreCase = true)
            if (name.isBlank() || !domain.contains(TARGET)) continue
            val sb = StringBuilder()
            sb.append(name).append('=').append(value)
            if (domain.isNotEmpty()) sb.append("; Domain=").append(domain)
            if (path.isNotEmpty()) sb.append("; Path=").append(path)
            if (secure) sb.append("; Secure")
            try {
                cm.setCookie("https://$domain/", sb.toString())
            } catch (_: Exception) {}
        }
        cm.flush()
    }
}
