package com.co3.ech

import android.util.Log

/**
 * 本地 ECH 代理门面（Android）。
 *
 * 【架构】转发由 `ech/echproxy.go`（gomobile aar，同进程内嵌）负责——
 * Kotlin 侧只保留 WebView 需要的端口门面与 URL 改写。
 *
 * 职责（本文件）：
 *  - start()/stop()：委托 EchProxyCore（Go 运行时，幂等、自动选端口）
 *  - port/baseUrl：供 EchWebViewManager / injectLocalRewrite 拼本地代理地址
 *  - rewriteWebUrl()：把 https://archiveofourown.org 页面地址改写成 http://127.0.0.1:<port>（路径原样保留）
 *    （EchWebView 加载页面的唯一入口，改写的页面流量全走 Go 代理 + ECH）
 *
 * WebView 子请求（图片/脚本等）由 CoWebViewHelper.intercept 拦截后同样走
 * 本地 Go 代理（见该文件注释）。JS 侧（echKy.js）走 NativeModules.EchProxy
 * 拿端口后 fetch 本地代理 —— 双端同一套逻辑。
 *
 * 【端口一致性】port 始终跟随 EchProxyCore 的实际监听端口（不再自己另存一份
 * 可能过期的值）；进程被杀后 EchProxyCore 会优先复用落盘端口，保证已加载
 * 页面里的 127 地址在恢复后尽量仍然有效。调用 rewriteWebUrl 前应先确保
 * 代理已启动（EchWebViewManager.setSourceUrl 已做此检查）。
 */
object LocalEchProxy {
    private const val TAG = "CO-LOCALPROXY"

    private const val HOST = "archiveofourown.org"

    val isRunning: Boolean get() = EchProxyCore.isRunning

    /** 当前实际监听端口（0 表示未启动）。 */
    val port: Int get() = EchProxyCore.port

    val baseUrl: String get() = "http://127.0.0.1:$port"

    /**
     * 幂等启动 Go 代理（同进程 gomobile aar，非独立进程）。
     * port=0 自动选空闲端口（优先复用上次端口）；已在跑直接复用。成功返回 true。
     */
    fun start(doh: String = "", ipList: String = ""): Boolean {
        val p = EchProxyCore.ensureStarted(0, doh, ipList)
        if (p > 0) {
            Log.i(TAG, "Go ECH proxy running on 127.0.0.1:$p")
            return true
        }
        Log.w(TAG, "Go ECH proxy failed to start")
        return false
    }

    /** 前台恢复：进程被杀后回到前台时拉起代理（复用上次参数/端口）。 */
    fun ensureOnForeground(): Boolean {
        val p = EchProxyCore.ensureRunningOnForeground()
        if (p > 0) {
            Log.i(TAG, "Go ECH proxy restored on foreground, port $p")
            return true
        }
        Log.w(TAG, "Go ECH proxy restore on foreground failed")
        return false
    }

    fun stop() {
        EchProxyCore.stop()
    }

    /** https://archiveofourown.org 页面地址 → http://127.0.0.1:<port>（路径原样保留）（EchWebView 页面加载入口）。 */
    fun rewriteWebUrl(url: String): String {
        if (url.startsWith("https://$HOST")) return baseUrl + url.substringAfter(HOST)
        if (url.startsWith("https://www.$HOST")) return baseUrl + url.substringAfter(HOST)
        return url
    }
}
