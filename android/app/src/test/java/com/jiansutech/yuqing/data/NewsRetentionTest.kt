package com.jiansutech.yuqing.data

import org.junit.Assert.assertEquals
import org.junit.Assert.assertSame
import org.junit.Test
import java.time.Instant

class NewsRetentionTest {
    private val now = Instant.parse("2026-12-28T08:00:00Z").toEpochMilli()

    @Test
    fun keepsExactSevenDayBoundaryAndPreservesOtherDashboardData() {
        val old = ArticleItem(id = 1, publishTime = "2026-12-21T07:59:59.999Z")
        val boundary = ArticleItem(id = 2, publishTime = "2026-12-21 16:00:00")
        val recent = ArticleItem(id = 3, capturedAt = "2026-12-23T08:30:00+08:00")
        val dashboard = AndroidDashboard(
            overview = Overview(articleCount = 99),
            articles = ItemListResult(items = listOf(old, boundary, recent), total = 99),
            reports = listOf(Report(id = 42, title = "研报")),
        )

        val cleaned = dashboard.retainRecentNews(now, now)

        assertEquals(Instant.parse("2026-12-21T08:00:00Z").toEpochMilli(), newsCutoff(now))
        assertEquals(dashboard.copy(articles = dashboard.articles.copy(items = listOf(boundary, recent))), cleaned)
        assertSame(cleaned, cleaned.retainRecentNews(now, now))
    }

    @Test
    fun relativeAndUnknownTimesAgeWithTheOriginalSnapshot() {
        val dashboard = AndroidDashboard(
            articles = ItemListResult(
                items = listOf(
                    ArticleItem(id = 1, publishTimeText = "2小时前"),
                    ArticleItem(id = 2, publishTime = "刚刚"),
                    ArticleItem(id = 3, publishTime = "未知"),
                ),
            ),
        )
        val almostSevenDaysAgo = Instant.parse("2026-12-21T09:00:00Z").toEpochMilli()
        val older = Instant.parse("2026-12-21T07:00:00Z").toEpochMilli()

        assertEquals(listOf(2L, 3L), dashboard.retainRecentNews(almostSevenDaysAgo, now).articles.items.map { it.id })
        assertEquals(emptyList<ArticleItem>(), dashboard.retainRecentNews(older, now).articles.items)
    }
}
