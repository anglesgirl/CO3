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
                val url = req.url.toString()
                val isAo3 = url.startsWith("https://archiveofourown.org") ||
                    url.startsWith("https://www.archiveofourown.org")
                if (!isAo3) {
                    return@addInterceptor chain.proceed(req)
                }
                // 端口自愈：未启动或已失效（进程被杀后）→ 先拉起再改写；
                // 拉起失败直接抛错，这次请求失败，绝不直连。
                var port = EchProxyCore.port
                if (port == 0 || !EchProxyCore.isListening(port)) {
                    port = EchProxyCore.ensureStarted(0, "", "")
                }
                if (port == 0) {
                    throw IOException("ECH proxy unavailable; refusing direct AO3 request")
                }
                val base = "http://127.0.0.1:$port"
                val rewritten = url
                    .replaceFirst("https://www.archiveofourown.org", base)
                    .replaceFirst("https://archiveofourown.org", base)
                chain.proceed(req.newBuilder().url(rewritten).build())
            }
            .build()
}
