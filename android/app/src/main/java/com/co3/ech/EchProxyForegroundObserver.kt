package com.co3.ech

import android.util.Log
import androidx.lifecycle.DefaultLifecycleObserver
import androidx.lifecycle.LifecycleOwner

/**
 * 前台恢复观察者（我方接入点，MainApplication 注册一行即可）。
 *
 * App 进后台被系统整进程杀掉后，Go 代理随进程死亡。再次回到前台时这里
 * 先把代理用上次参数（内存/落盘）重新拉起（优先复用同一端口），之后 RN
 * 拦截器与 WebView 的 127 地址继续可用。不做常驻前台服务保活：同进程
 * 内嵌的前提下保活收益低、耗电与审核成本高，恢复式自愈已足够覆盖
 * "切回前台连不上"的问题。
 */
object EchProxyForegroundObserver : DefaultLifecycleObserver {
    private const val TAG = "CO-ECHFOREGROUND"

    override fun onStart(owner: LifecycleOwner) {
        super.onStart(owner)
        try {
            if (!EchProxyCore.isRunning) {
                val p = EchProxyCore.ensureRunningOnForeground()
                if (p > 0) {
                    Log.i(TAG, "ECH proxy restored on foreground: port $p")
                } else {
                    Log.w(TAG, "ECH proxy restore on foreground failed; will retry on next request")
                }
            }
        } catch (t: Throwable) {
            Log.w(TAG, "foreground restore failed: ${t.message}")
        }
    }
}
