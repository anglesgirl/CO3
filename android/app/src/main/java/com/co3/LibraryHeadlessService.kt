package com.co3

import android.content.Intent
import com.facebook.react.HeadlessJsTaskService
import com.facebook.react.bridge.Arguments
import com.facebook.react.jstasks.HeadlessJsTaskConfig

class LibraryHeadlessService : HeadlessJsTaskService() {

    /**
     * 【我方 ECH 接入点】App 处于前台时绝不能启动 headless 任务。
     *
     * RN 的 HeadlessJsTaskContext.startTask 会检查：前台 + 本配置
     * allowedInForeground=false → 直接抛 IllegalStateException，
     * 异常抛在主线程 → 整个进程崩溃（2026-09-19 旧版实测）。
     * 前台时 App 内有自己的更新逻辑可用，本次跳过，下一次周期触发补上。
     * 与 UpdateWorker 的守卫构成双层拦截（直接 startService 绕过 Worker 时兜底）。
     */
    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (AppForegroundTracker.isForeground) {
            stopSelf()
            return START_NOT_STICKY
        }
        return super.onStartCommand(intent, flags, startId)
    }

    override fun getTaskConfig(intent: Intent?): HeadlessJsTaskConfig? {
        return HeadlessJsTaskConfig(
            "LibraryUpdate",
            Arguments.createMap(),
            120000,
            false
        )
    }
}
