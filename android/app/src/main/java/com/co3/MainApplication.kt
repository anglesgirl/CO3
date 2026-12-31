package com.co3

import android.app.Application
import androidx.lifecycle.ProcessLifecycleOwner
import com.facebook.react.PackageList
import com.facebook.react.ReactApplication
import com.facebook.react.ReactHost
import com.facebook.react.ReactNativeApplicationEntryPoint.loadReactNative
import com.facebook.react.ReactNativeHost
import com.facebook.react.ReactPackage
import com.facebook.react.defaults.DefaultReactHost.getDefaultReactHost
import com.facebook.react.defaults.DefaultReactNativeHost
import com.swmansion.rnscreens.RNScreensPackage;

class MainApplication : Application(), ReactApplication {

  override val reactNativeHost: ReactNativeHost =
      object : DefaultReactNativeHost(this) {
        override fun getPackages(): List<ReactPackage> =
            PackageList(this).packages.apply {
                add(LibrarySchedulerPackage())
                // 【我方 ECH 接入点】应用内 ECH 浏览器原生视图（EchWebView）：
                // 页面地址改写到 127.0.0.1 本地 Go 代理、子请求拦截、登录桥。
                // 同步上游时保留这一行即可（见 docs/UPSTREAM-SYNC.md）。
                add(com.co3.ech.EchWebViewPackage())
                add(com.co3.hymt.HymtPackage())
                // 【我方 ECH 接入点】CookieManager 桥 + 诊断桥（匿名包，不侵入上游模块注册方式）。
                add(object : ReactPackage {
                    override fun createNativeModules(reactContext: com.facebook.react.bridge.ReactApplicationContext) = listOf<com.facebook.react.bridge.NativeModule>(
                        CoCookieModule(reactContext),
                        CoDiagModule(reactContext),
                    )
                    override fun createViewManagers(reactContext: com.facebook.react.bridge.ReactApplicationContext) = emptyList<com.facebook.react.uimanager.ViewManager<*,*>>()
                })
            }

        override fun getJSMainModuleName(): String = "index"

        override fun getUseDeveloperSupport(): Boolean = BuildConfig.DEBUG

        override val isNewArchEnabled: Boolean = BuildConfig.IS_NEW_ARCHITECTURE_ENABLED
        override val isHermesEnabled: Boolean = BuildConfig.IS_HERMES_ENABLED
      }

  override val reactHost: ReactHost
    get() = getDefaultReactHost(applicationContext, reactNativeHost)

  override fun onCreate() {
    super.onCreate()
    // 【我方 ECH 接入点】Hook React Native OkHttp：这里只注册工厂类，**不触发任何 native 初始化**
    // （Go aar 由 MainApplication 后台线程启动，工厂只在真正发请求时读端口）。
    // RN 业务请求（经 ReactNativeEchFactory 拦截改写到 127.0.0.1 本地 Go 代理）走 ECH；
    // 端口失效时工厂自愈拉起、拉起失败抛 IOException，绝不直连 AO3（避免明文 SNI）。
    try {
        val provider = Class.forName("com.facebook.react.modules.network.OkHttpClientProvider")
        val method = provider.getMethod("setOkHttpClientFactory", Class.forName("com.facebook.react.modules.network.OkHttpClientFactory"))
        val factory = com.co3.ech.ReactNativeEchFactory()
        method.invoke(null, factory)
        android.util.Log.i("CO-ECH", "OkHttpClientProvider patched")
    } catch (t: Throwable) {
        // 必须捕 Throwable：native 库未就绪时抛的是 Error，catch(Exception) 捕不到
        android.util.Log.w("CO-ECH", "OkHttp hook failed: " + t.message)
    }
    Diagnostics.initialize(this)
    ProcessLifecycleOwner.get().lifecycle.addObserver(AppForegroundTracker)
    // 【我方 ECH 接入点】前台恢复观察者：App 进后台被整进程杀掉后 Go 代理随之死亡，
    // 切回前台时这里用上次参数（内存/落盘，优先复用同一端口）重新拉起。
    ProcessLifecycleOwner.get().lifecycle.addObserver(com.co3.ech.EchProxyForegroundObserver)
    // ⚠️ 【绝不可在此行之前加载任何 native 库】
    // loadReactNative 里才初始化 SoLoader 与 Fresco。若在它之前调用 native 库（例如 Go aar），
    // 会因 SoLoader 未就绪抛 Error；一旦冒泡出去，本行不执行 → Fresco 未初始化 →
    // 渲染第一个 <Image> 时 Fresco.newDraweeControllerBuilder() 为 null → 启动即崩
    // （旧版真机实测教训，保留此顺序）。
    loadReactNative(this)
    // Fresco 兜底初始化：已初始化则空操作，未初始化才补（整段 try 兜底，不影响启动）。
    try {
      val frescoClass = Class.forName("com.facebook.drawee.backends.pipeline.Fresco")
      val hasInit = frescoClass.getMethod("hasBeenInitialized").invoke(null) as? Boolean ?: false
      if (!hasInit) {
        frescoClass.getMethod("initialize", android.content.Context::class.java).invoke(null, this)
        android.util.Log.i("CO-ECH", "Fresco was not initialized; initialized in Application")
      }
    } catch (t: Throwable) {
      android.util.Log.w("CO-ECH", "Fresco ensure failed: " + t.message)
    }
    // 进程内 Go ECH 本地转发服务：WebView 浏览/登录统一走 http://127.0.0.1:<port>
    // （明文仅本机回环），转发服务还原 Host/SNI/Origin 后经 Go ECH 发往 AO3。
    // 后台线程启动（幂等）；Go 库跑在 App 自身进程内（同进程内嵌）。
    runCatching {
      com.co3.ech.EchProxyCore.appContext = this
      Thread {
        runCatching { com.co3.ech.LocalEchProxy.start() }
          .onFailure { android.util.Log.w("CO-ECH", "local ECH proxy start failed: " + it.message) }
      }.apply {
        isDaemon = true
        name = "co-local-proxy-boot"
      }.start()
    }
  }
}
