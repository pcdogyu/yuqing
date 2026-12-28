package com.jiansutech.yuqing.data

import android.content.Context
import android.database.sqlite.SQLiteException
import android.util.Log
import androidx.room.withTransaction
import androidx.work.CoroutineWorker
import androidx.work.ExistingPeriodicWorkPolicy
import androidx.work.PeriodicWorkRequestBuilder
import androidx.work.WorkManager
import androidx.work.WorkerParameters
import com.jiansutech.yuqing.YuqingApplication
import kotlinx.serialization.SerializationException
import kotlinx.serialization.encodeToString
import java.util.concurrent.TimeUnit

class NewsCleanupWorker(context: Context, params: WorkerParameters) : CoroutineWorker(context, params) {
    override suspend fun doWork(): Result {
        val database = (applicationContext as YuqingApplication).database
        val now = System.currentTimeMillis()
        return try {
            database.withTransaction {
                database.articleUserActionDao().deleteBefore(newsCutoff(now))
                val dao = database.dashboardCacheDao()
                val cache = dao.get() ?: return@withTransaction
                val dashboard = try {
                    ApiFactory.json.decodeFromString<AndroidDashboard>(cache.payload)
                } catch (error: SerializationException) {
                    Log.w(TAG, "Skipping unreadable dashboard cache", error)
                    return@withTransaction
                }
                val recent = dashboard.retainRecentNews(cache.savedAt, now)
                if (recent !== dashboard) {
                    dao.upsert(cache.copy(payload = ApiFactory.json.encodeToString(recent)))
                }
            }
            Result.success()
        } catch (error: SQLiteException) {
            Log.w(TAG, "News cleanup failed", error)
            Result.retry()
        }
    }

    companion object {
        private const val TAG = "NewsCleanup"

        fun schedule(context: Context) {
            val work = PeriodicWorkRequestBuilder<NewsCleanupWorker>(NEWS_RETENTION_DAYS, TimeUnit.DAYS).build()
            WorkManager.getInstance(context).enqueueUniquePeriodicWork(TAG, ExistingPeriodicWorkPolicy.KEEP, work)
        }
    }
}
