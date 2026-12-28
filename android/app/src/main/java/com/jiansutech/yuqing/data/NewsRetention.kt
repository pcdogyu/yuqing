package com.jiansutech.yuqing.data

import java.time.Instant
import java.time.LocalDateTime
import java.time.OffsetDateTime
import java.time.ZoneId
import java.time.format.DateTimeFormatter
import java.util.concurrent.TimeUnit

internal const val NEWS_RETENTION_DAYS = 7L

internal fun newsCutoff(now: Long): Long = now - TimeUnit.DAYS.toMillis(NEWS_RETENTION_DAYS)

internal fun AndroidDashboard.retainRecentNews(savedAt: Long, now: Long): AndroidDashboard {
    val cutoff = Instant.ofEpochMilli(newsCutoff(now))
    // Relative timestamps describe the snapshot, not the time of the cleanup.
    val snapshotTime = Instant.ofEpochMilli(savedAt)
    val recent = articles.items.filter { item ->
        val timestamp = articleSortTime(item, snapshotTime) ?: snapshotTime
        timestamp >= cutoff
    }
    if (recent.size == articles.items.size) return this
    return copy(articles = articles.copy(items = recent))
}

private val articleTimeFormats = listOf(
    DateTimeFormatter.ofPattern("yyyy-MM-dd HH:mm:ss"),
    DateTimeFormatter.ofPattern("yyyy-MM-dd HH:mm"),
    DateTimeFormatter.ofPattern("yyyy/MM/dd HH:mm:ss"),
    DateTimeFormatter.ofPattern("yyyy/MM/dd HH:mm"),
)

internal fun articleSortTime(item: ArticleItem, referenceNow: Instant): Instant? {
    return parseArticleInstant(item.publishTime, referenceNow)
        ?: parseArticleInstant(item.publishTimeText, referenceNow)
        ?: parseArticleInstant(item.capturedAt, referenceNow)
}

private fun parseArticleInstant(raw: String, referenceNow: Instant): Instant? {
    val value = raw.trim()
    if (value.isBlank()) {
        return null
    }
    if (value == "刚刚") {
        return referenceNow
    }
    Regex("""^(\d+)\s*分钟前$""").matchEntire(value)?.groupValues?.getOrNull(1)?.toLongOrNull()?.let {
        return referenceNow.minusSeconds(it * 60)
    }
    Regex("""^(\d+)\s*小时前$""").matchEntire(value)?.groupValues?.getOrNull(1)?.toLongOrNull()?.let {
        return referenceNow.minusSeconds(it * 3600)
    }
    runCatching { OffsetDateTime.parse(value).toInstant() }.getOrNull()?.let { return it }
    runCatching { Instant.parse(value) }.getOrNull()?.let { return it }
    val zone = ZoneId.of("Asia/Shanghai")
    for (formatter in articleTimeFormats) {
        runCatching { LocalDateTime.parse(value, formatter).atZone(zone).toInstant() }.getOrNull()?.let { return it }
    }
    return null
}
