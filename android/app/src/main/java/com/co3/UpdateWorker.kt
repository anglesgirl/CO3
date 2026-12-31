package com.co3

import android.content.Context
import android.content.Intent
import androidx.work.Worker
import androidx.work.WorkerParameters

class UpdateWorker(context: Context, params: WorkerParameters) : Worker(context, params) {

    override fun doWork(): Result {
        // 【我方 ECH 接入点】前台时不起 headless 任务：RN 前台启动 headless 会抛
        // IllegalStateException 并崩进程（2026-09-19 旧版真机实测连崩两次）。
        // 返回 success 而非 retry——retry 会立刻重新排队反复触发；App 开着时
        // 等下一次周期触发即可。双层守卫见 LibraryHeadlessService.onStartCommand。
        if (AppForegroundTracker.isForeground) return Result.success()
        // Start your custom HeadlessJsTaskService
        val intent = Intent(applicationContext, LibraryHeadlessService::class.java)
        applicationContext.startService(intent)
        return Result.success()
    }
}
