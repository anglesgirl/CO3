package com.co3.ech

import com.facebook.react.modules.network.CookieJarContainer
import com.facebook.react.modules.network.OkHttpClientFactory
import okhttp3.Cookie
import okhttp3.CookieJar
import okhttp3.HttpUrl
import okhttp3.OkHttpClient
import java.io.IOException

/**
 * RN 网络栈（fetch / 图片等所有走 RN OkHttp 的请求）：
 * AO3 域请求重写走本地 Go ECH 代理（http://127.0.0.1:<port>）。
 *
 * 【为什么这样】安卓回迁 Go 后，TLS/ECH 全部由 Go 代理负责（同进程内嵌）。
 * RN 侧不能再直连 https://archiveofourown.org（系统 OkHttp 无 ECH，SNI 会
 * 明文暴露并被 RST）。这里用拦截器把 AO3 请求重写到本地代理地址：
 *   - URL: https://archiveofourown.org 页面地址 → http://127.0.0.1:<port>（路径原样保留）
 *   - 传输/ECH/重定向/Cookie 由 Go 代理统一处理（jar 是权威，页面加载后
 *     EchProxyCore.syncCookiesToCookieManager() 同步进 CookieManager）
 *   - 非 AO3 请求原样放行
 * 拦截器只动 URL；Referer/Origin 保持原值（Go 侧只重写 127 来源，符合预期）。
 *
 * 【后台恢复】App 进后台被整进程杀掉后 Go 代理随进程死亡。切回前台时
 * 本拦截器发现端口不可用（EchProxyCore.port==0 或端口已无监听）会先用上次
 * 参数重新拉起代理再改写；实在拉不起来就抛错让这次请求失败，**绝不放行
 * 直连 AO3**（那会明文暴露 SNI）。下一次请求/前台恢复还会再试。
 * 不做 SNI 切片兜底：CO3 原生 ECH 即最稳主路径，失败就如实失败。
 *
 * 【必须挂 CookieJarContainer】RN 的 Fresco 图片模块初始化时会强转
 * `client.cookieJar() as CookieJarContainer`——默认 NoCookies 不是该接口，
 * 启动即崩 ClassCastException。这里挂一个空实现的 CookieJarContainer：
 * cookie 权威在 Go jar（不走 CookieManager），所以 save/load 都是空操作，
 * 只满足类型契约。
 */
class ReactNativeEchFactory : OkHttpClientFactory {
    override fun createNewNetworkModuleClient(): OkHttpClient =
        OkHttpClient.Builder()
            // 超时对齐（2027-01-01 稳定性审计）：此前全用 OkHttp 默认
            // （connect/read 各 10s、callTimeout=0）。移动宽带慢速大页面
            // 读 10s 会误杀，且 call 无上限时单请求可挂到 Go 侧 60s。
            // 改为 connect 15s（ECH 握手+DoH 拉取余量）、read 60s（慢页面
            // 传输不误杀）、call 75s（略大于 Go proxyClient 60s，让 Go 先
            // 返回明确错误而非 OkHttp 先取消报 context canceled）。
            .connectTimeout(15, java.util.concurrent.TimeUnit.SECONDS)
            .readTimeout(60, java.util.concurrent.TimeUnit.SECONDS)
            .writeTimeout(60, java.util.concurrent.TimeUnit.SECONDS)
            .callTimeout(75, java.util.concurrent.TimeUnit.SECONDS)
            .cookieJar(
                object : CookieJarContainer {
                    override fun setCookieJar(cookieJar: CookieJar) {}
                    override fun removeCookieJar() {}
                    override fun saveFromResponse(url: HttpUrl, cookies: List<Cookie>) {}
                    override fun loadForRequest(url: HttpUrl): List<Cookie> = emptyList()
                },
            )
            .addInterceptor { chain ->
                val req = chain.request()
                // 【我方 ECH 接入点】按 host 判定（与 EchHosts / Go isProtectedHost
                // 同口径：archiveofourown.org 及子域）。不再按 https 前缀字符串
                // 匹配——那会漏掉 http:// 明文地址与非 www 子域、原样放行直连。
                // host 命中即必须经本地代理（http/https 都改写到 127 回环，
                // 由 Go 代理按原 host 以 ECH 重新发起）；代理不可用抛错 fail-closed。
                if (!EchHosts.isProtected(req.url.host)) {
                    return@addInterceptor chain.proceed(req)
                }
                // 端口自愈：未启动或已失效（进程被杀后）→ 先拉起再改写；
                // 拉起失败直接抛错，这次请求失败，绝不直连。
                // 2027-01-01 晚间真机根因链：MainApplication 在后台线程异步
                // 启动 Go 代理，JS 首个请求到达时端口可能尚未就绪——旧逻辑
                // 只判 port==0 立即 ensureStarted 撞锁排队（等后台启动线程
                // 释放锁后实际已起来，靠的是运气）。改为先同步等正在进行的
                // 启动完成（awaitStarted 最多 3s），仍未就绪才主动拉起；
                // ensureStarted 内部对空参已兜底原生默认 DoH 端点（见
                // EchProxyCore.DEFAULT_DOH），不会再出现 activeDoH 为空。
                var port = EchProxyCore.port
                if (port == 0 || !EchProxyCore.isListening(port)) {
                    port = EchProxyCore.awaitStarted()
                    if (port == 0) {
                        port = EchProxyCore.ensureStarted(0, "", "")
                    }
                }
                if (port == 0) {
                    throw IOException("ECH proxy unavailable; refusing direct AO3 request")
                }
                val original = req.url
                val rewritten = original.newBuilder()
                    .scheme("http")
                    .host("127.0.0.1")
                    .port(port)
                    .build()
                chain.proceed(req.newBuilder().url(rewritten).build())
            }
            .build()
}
