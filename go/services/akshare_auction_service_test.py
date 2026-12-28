#!/usr/bin/env python3

import threading
import time
import unittest
from pathlib import Path
from unittest.mock import patch

import akshare_auction_service as service


class FakeFrame:
    def __init__(self, rows):
        self._rows = rows
        self.empty = len(rows) == 0

    def iterrows(self):
        for index, row in enumerate(self._rows):
            yield index, row


class SelectAuctionRowTest(unittest.TestCase):
    def test_prefers_0926_history_row_for_0925_snapshot(self):
        frame = FakeFrame(
            [
                {"时间": "2026-07-14 09:24:00", "成交额": 100},
                {"时间": "2026-07-14 09:25:00", "成交额": 200},
                {"时间": "2026-07-14 09:26:00", "成交额": 300},
            ]
        )

        row = service.select_auction_row(frame)

        self.assertEqual(row["成交额"], 300)

    def test_falls_back_to_0925_row_without_0926_history(self):
        frame = FakeFrame(
            [
                {"时间": "09:24:00", "成交额": 100},
                {"时间": "09:25:00", "成交额": 200},
            ]
        )

        row = service.select_auction_row(frame)

        self.assertEqual(row["成交额"], 200)


class TencentAuctionTest(unittest.TestCase):
    @staticmethod
    def quote(code, stamp):
        fields = [""] * 36
        fields[1:4] = ["浦发银行", code, "12.03"]
        fields[30], fields[35] = stamp, "12.03/20/24060"
        return ('v_sh' + code + '="' + '~'.join(fields) + '";').encode("gb18030")

    def test_confirm_auction_rejects_stale_or_late_print(self):
        stamps = [
            "20261228150000", "20261229092459", "20261229092500",
            "20261229092659", "20261229092701", "", "20261229092599",
        ]
        payload = b"".join(self.quote(str(600000 + i), stamp) for i, stamp in enumerate(stamps))
        items = service.parse_tencent_quote_response(payload, "2026-12-29", confirm_auction=True)
        self.assertEqual([item["code"] for item in items], ["600002", "600003"])

    def test_snapshot_parallel_batches_keep_order_and_require_coverage(self):
        import io
        codes = [{"code": str(600000 + i)} for i in range(8)]
        barrier = threading.Barrier(2)

        def fetch(req, timeout):
            barrier.wait(timeout=3)
            symbols = req.full_url.split("=")[1].split(",")
            return io.BytesIO(b"".join(self.quote(symbol[2:], "20261229092508") for symbol in symbols))

        with patch.object(service, "TENCENT_QUOTE_BATCH_SIZE", 2), patch.object(
            service, "TENCENT_QUOTE_WORKERS", 2
        ), patch.object(service.urllib.request, "urlopen", side_effect=fetch):
            rows = service.fetch_tencent_snapshot(codes, "2026-12-29", 0)
            self.assertEqual([row["code"] for row in rows], [c["code"] for c in codes])
        with patch.object(service.urllib.request, "urlopen", side_effect=TimeoutError()):
            with self.assertRaisesRegex(RuntimeError, "incomplete"):
                service.fetch_tencent_snapshot(codes, "2026-12-29", 0)


class DividendEventTest(unittest.TestCase):
    def setUp(self):
        self.service = service.AuctionService(Path("."), workers=12, default_limit=0)
        self.addCleanup(self.service._dividend_pool.shutdown)

    def fetch(self, ak, codes):
        query = {"date": ["2026-12-28"], "codes": [",".join(codes)], "window_days": ["3"]}
        with patch.object(service, "load_akshare", return_value=ak):
            return self.service.fetch_dividend_events(query)

    def test_one_failure_keeps_other_results_and_inclusive_three_day_window(self):
        class FakeAK:
            def stock_dividend_cninfo(self, symbol):
                if symbol == "600001":
                    raise TimeoutError("private URL; stock_dividend_cninfo 600003: misleading warning")
                if symbol == "600002":
                    return FakeFrame([])
                return FakeFrame([
                    {"除权日": "2026-12-24"},
                    {"除权除息日": "20261225"},
                    {"派息日期": "2026/12/31"},
                    {"派息日": "2027-01-01"},
                ])

        result = self.fetch(FakeAK(), ["600001", "600002", "600003", "600001"])
        self.assertEqual(result["checked_codes"], ["600002", "600003"])
        self.assertEqual(result["failed_codes"], ["600001"])
        self.assertEqual(result["warning"], "stock_dividend_cninfo 600001: TimeoutError")
        self.assertEqual(result["count"], 2)
        self.assertEqual(result["items"][0]["ex_date"], "2026-12-25")
        self.assertEqual(result["items"][1]["dividend_date"], "2026-12-31")
        self.assertEqual([r["code"] for r in result["items"]], ["600003", "600003"])

    def test_bad_rows_and_missing_frame_do_not_appear_successful(self):
        class FakeAK:
            def stock_dividend_cninfo(self, symbol):
                if symbol == "000001":
                    return None
                if symbol == "000002":
                    return FakeFrame([{"派息日": "2026-12-28"}, {"new_column": "2026-12-29"}])
                return FakeFrame([])

        result = self.fetch(FakeAK(), ["000002", "000001", "600001"])
        self.assertEqual(result["checked_codes"], ["600001"])
        self.assertEqual(result["failed_codes"], ["000002", "000001"])
        self.assertEqual(result["items"], [])
        self.assertEqual(result["warning"], "stock_dividend_cninfo 000002: ValueError; stock_dividend_cninfo 000001: ValueError")

    def test_window_requests_are_bounded_and_in_input_order(self):
        active = peak = 0
        lock = threading.Lock()
        ready = threading.Event()

        class FakeAK:
            def stock_dividend_cninfo(self, symbol):
                nonlocal active, peak
                with lock:
                    active += 1
                    peak = max(peak, active)
                    if active >= 4:
                        ready.set()
                ready.wait(2)
                if symbol == "600001":
                    time.sleep(.03)
                with lock:
                    active -= 1
                return FakeFrame([{"派息日": "2026-12-28"}])

        codes = [f"60000{i}" for i in range(1, 9)]
        result = self.fetch(FakeAK(), codes)
        self.assertEqual(peak, 4)
        self.assertEqual(result["checked_codes"], codes)
        self.assertEqual([r["code"] for r in result["items"]], codes)
        self.assertEqual(result["failed_codes"], [])
        self.assertNotIn("warning", result)


class HoldingBackfillConcurrencyTest(unittest.TestCase):
    def test_market_holdings_detail_requests_are_concurrent(self):
        active = 0
        max_active = 0
        call_count = 0
        lock = threading.Lock()

        class FakeAK:
            def stock_gdfx_free_holding_detail_em(self, date):
                return FakeFrame([{"股票代码": "002230", "报告期": date, "股东名称": "全国社保基金一一八组合"}])

            def stock_gdfx_holding_detail_em(self, date, indicator, symbol):
                nonlocal active, max_active, call_count
                with lock:
                    call_count += 1
                    active += 1
                    max_active = max(max_active, active)
                time.sleep(0.03)
                with lock:
                    active -= 1
                if indicator == "基金" and symbol == "新进":
                    return FakeFrame([{"股票代码": "300059", "报告期": date, "股东名称": "易方达基金"}])
                return FakeFrame([])

        items, warnings = service.fetch_market_holdings_for_period(FakeAK(), "20260331", workers=4)

        self.assertEqual(warnings, [])
        self.assertEqual(call_count, len(service.HOLDING_DETAIL_TYPES) * len(service.HOLDING_DETAIL_CHANGES))
        self.assertGreaterEqual(max_active, 2)
        self.assertEqual(sorted(item["stock_code"] for item in items), ["002230", "300059"])


if __name__ == "__main__":
    unittest.main()
