#!/usr/bin/env python3

import datetime as dt
import gzip
import io
import json
import tempfile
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


class OpeningCollectionTest(unittest.TestCase):
    day = "2026-12-29"
    now = dt.datetime(2026, 12, 29, 9, 25, 10, tzinfo=service.SHANGHAI)
    names = [{"code": str(600000 + i), "name": f"测试{i}"} for i in range(6)]

    def reference(self, rows=None, prior="2026-12-28", total=6):
        return io.BytesIO(json.dumps({"data": {"date": self.day, "reference_date": prior, "total": total,
                                             "items": self.names if rows is None else rows}}).encode())

    def test_reference_retries_transient_errors_without_pagination(self):
        unavailable = service.urllib.error.HTTPError("", 503, "", {}, None)
        with tempfile.TemporaryDirectory() as tmp, patch.object(service, "OPENING_MIN_UNIVERSE", 6), \
                patch.object(service.time, "sleep") as sleep, patch.object(
                service.urllib.request, "urlopen", side_effect=[TimeoutError(), unavailable, self.reference()]) as pull:
            self.assertEqual(service.warm_opening_symbols(Path(tmp), self.day, time.monotonic()+70), "2026-12-28")
            self.assertEqual(sleep.call_count, 2)
            self.assertEqual(pull.call_count, 3)
            for call in pull.call_args_list:
                self.assertIn("/opening-reference?date="+self.day, call.args[0])
                self.assertLessEqual(call.kwargs["timeout"], 8)
            self.assertEqual(service.read_cache(Path(tmp)/"universe", self.day)["code_names"], self.names)

    def test_invalid_or_late_reference_never_overwrites_cache(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(service, "OPENING_MIN_UNIVERSE", 6), \
                patch.object(service.time, "sleep"), patch.dict(service._trading_day_cache, {"dates": ["2026-12-28", self.day]}):
            folder = Path(tmp)
            service.write_cache(folder/"universe", self.day, {"original": True})
            for invalid in [lambda: self.reference(self.names[:-1]), lambda: self.reference(prior=self.day),
                            lambda: self.reference(prior="2026-12-25"), lambda: self.reference(self.names[:3]*2),
                            lambda: self.reference(self.names[:1], total=1)]:
                with patch.object(service.urllib.request, "urlopen", side_effect=lambda *a, **kw: invalid()) as pull:
                    with self.assertRaises(RuntimeError):
                        service.warm_opening_symbols(folder, self.day, time.monotonic()+70)
                    self.assertEqual(pull.call_count, 10)
            with patch.object(service.time, "monotonic", side_effect=[0, 0, 2]), \
                    patch.object(service.urllib.request, "urlopen", return_value=self.reference()):
                with self.assertRaises(TimeoutError):
                    service.warm_opening_symbols(folder, self.day, 1)
            self.assertEqual(service.read_cache(folder/"universe", self.day), {"original": True})

    def test_symbol_refresh_pins_prior_day_and_retries_only_failed_page(self):
        prior = "2026-12-28"
        rows = [{"code": str(600000 + i), "name": f"股票{i}"} for i in range(501)]
        def reply(day, page, data):
            return io.BytesIO(json.dumps({"data": {"dates": [self.day, prior], "date": day,
                                "page": page, "total": len(rows), "items": data}}).encode())
        with tempfile.TemporaryDirectory() as tmp, patch.object(service.time, "sleep"):
            folder = Path(tmp)
            responses = [service.urllib.error.HTTPError("", 404, "", {}, None), reply(self.day, 1, []),
                         reply(prior, 1, rows[:500]), TimeoutError(), reply(prior, 2, rows[500:])]
            with patch.object(service.urllib.request, "urlopen", side_effect=responses) as pull:
                self.assertEqual(service.warm_opening_symbols(folder, self.day, time.monotonic()+70), prior)
                self.assertEqual(pull.call_count, 5)
                self.assertEqual(pull.call_args_list[-2], pull.call_args_list[-1])
                self.assertIn("date=" + prior, pull.call_args.args[0])
            self.assertEqual(len(service.opening_symbols(folder, self.day, 0)), 501)
            with patch.object(service.urllib.request, "urlopen", side_effect=[
                    reply(prior, 1, rows[:500]), reply(prior, 2, rows[:1])]):
                with self.assertRaises(ValueError):
                    service._legacy_opening_symbols(folder, self.day, time.monotonic()+70)
            self.assertEqual(len(service.opening_symbols(folder, "2026-12-30", 0)), 501)

    def test_no_match_before_0925_requires_successful_reference(self):
        now = self.now.replace(minute=20)
        with tempfile.TemporaryDirectory() as tmp, patch.object(service, "OPENING_MIN_UNIVERSE", 6), \
                patch.object(service, "opening_now", return_value=now), \
                patch.object(service, "collect_opening_quotes", return_value=(
                    [dict(self.row("600000"), auction_amount=0, auction_volume=0)], {"missing": 0})):
            folder = Path(tmp)
            app = service.AuctionService(folder, 2, 0)
            self.addCleanup(app._dividend_pool.shutdown)
            service.write_cache(folder, "2026-12-28", {"code_names": self.names})
            with patch.object(service, "warm_opening_symbols", side_effect=["2026-12-28", TimeoutError()]):
                self.assertTrue(app.fetch_opening(self.day, 0, now)["pre_match_ready"])
                self.assertFalse(app.fetch_opening(self.day, 0, now).get("pre_match_ready"))
            self.assertIsNone(service.read_cache(folder, self.day))

    def row(self, code, stamp="20261229092505", source="tencent_quote"):
        return dict(code=code, trade_date=self.day, name="正常名称", quote_time=stamp,
                    auction_price=10, auction_amount=20000, auction_volume=20, status="ok",
                    fetched_at="2026-12-29T01:25:09Z", source=source)

    def collect(self, fetch, kept=None, seconds=2):
        with patch.object(service, "opening_batch", side_effect=fetch), patch.object(service.time, "sleep"):
            return service.collect_opening_quotes(self.names, self.day, True,
                                                  time.monotonic() + seconds, kept if kept is not None else {})

    def test_provider_formats_verify_exchange_and_gzip(self):
        east = {"data": {"diff": [{"f12": "600000", "f14": "浦发银行", "f124": int(self.now.timestamp()),
                                   "f2": 10, "f5": 20, "f6": 20000}]}}
        sina = [""] * 33
        sina[0], sina[3], sina[8], sina[9] = "浦发银行", "10", "2000", "20000"
        sina[30:32] = ["2026-12-29", "09:25:10"]
        encoded = ('var hq_str_sh600000="' + ",".join(sina) + '";').encode("gb18030")
        for source, raw in zip(service.OPENING_SOURCES, (
                json.dumps(east).encode(), TencentAuctionTest.quote("600000", "20261229092510"), encoded)):
            stream = io.BytesIO(gzip.compress(raw))
            stream.headers = {"Content-Encoding": "gzip"}
            with patch.object(service.urllib.request, "urlopen", return_value=stream):
                row, = service.opening_batch(source, ["600000"], self.day, 2)
            self.assertEqual(row["quote_time"], "20261229092510")
            self.assertEqual(service.opening_quality(row, self.day, True), 3)
            self.assertEqual(row["auction_volume"], 20)
        wrong = TencentAuctionTest.quote("600000", "20261229092510").replace(b"v_sh", b"v_sz")
        self.assertEqual(service.parse_tencent_quote_response(wrong, self.day), [])

    def test_race_combines_valid_only_and_deduplicates(self):
        barrier = threading.Barrier(3)

        def fetch(source, codes, *_):
            barrier.wait(1)
            if source == "eastmoney_ulist":
                raise ConnectionResetError()
            selected = codes[:3] if source == "tencent_quote" else codes[3:]
            return ([self.row(c, source=source) for c in selected] +
                    [self.row(codes[0], "20261228092505"), self.row("600099"), self.row(selected[0])])
        rows, stats = self.collect(fetch)
        self.assertEqual([r["code"] for r in rows], [r["code"] for r in self.names])
        self.assertEqual((stats["valid"], stats["missing"]), (6, 0))
        self.assertEqual((stats["tencent_quote"], stats["sina_quote"]), (3, 3))

    def test_short_response_blocks_publish_and_retry_requests_gaps_only(self):
        kept = {}
        for stamp in ("20261229092459", "20261229092700", "20261228092530", "20261229092560"):
            def stale(source, codes, *_):
                return [self.row(c, stamp if c == "600005" else "20261229092505") for c in codes]
            rows, stats = self.collect(stale, kept)
            self.assertFalse(rows)
            self.assertEqual(stats["missing"], 1)
        asked = []
        def recover(source, codes, *_):
            asked.extend(codes)
            return [self.row(c) for c in codes]
        rows, stats = self.collect(recover, kept)
        self.assertEqual(set(asked), {"600005"})
        self.assertEqual((len(rows), stats["valid"]), (6, 6))

    def test_slow_provider_not_waited_and_deadline_is_hard(self):
        blocked, release = threading.Event(), threading.Event()
        def fetch(source, codes, *_):
            if source != "sina_quote":
                blocked.set()
                release.wait(3)
                raise TimeoutError()
            blocked.wait(1)
            return [self.row(c) for c in codes]
        try:
            start = time.monotonic()
            rows, stats = self.collect(fetch)
            self.assertEqual(len(rows), 6)
            empty, stats = self.collect(lambda *_: release.wait(3) and [], seconds=0.08)
            self.assertFalse(empty)
            self.assertEqual(stats["missing"], 6)
            self.assertLess(time.monotonic() - start, 1.5)
        finally:
            release.set()

    def test_inactive_never_supplies_prices_or_lowers_valid_ratio(self):
        placeholder = dict(self.row("600000", "20261229080000"), auction_price=0,
                           auction_volume=0, auction_amount=0)
        self.assertEqual(service.opening_quality(placeholder, self.day, False), 0)
        def flags(source, codes, *_):
            return [dict(self.row(c, "20261229090000"), market_status="D", auction_volume=0,
                         auction_amount=0) if c == "600000" else self.row(c) for c in codes]
        rows, stats = self.collect(flags)
        self.assertEqual((len(rows), stats["inactive"], stats["valid"]), (5, 1, 5))
        self.assertNotIn("600000", [r["code"] for r in rows])
        rows, _ = self.collect(lambda _, codes, *_a: [
            dict(self.row(c), auction_volume=0, auction_amount=0) for c in codes])
        self.assertFalse(rows)

    def test_late_retry_and_next_day_cannot_reuse_old_result(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(service, "OPENING_MIN_UNIVERSE", 6):
            folder = Path(tmp)
            app = service.AuctionService(folder, 2, 0)
            self.addCleanup(app._dividend_pool.shutdown)
            service.write_cache(folder, self.day, {"code_names": self.names})
            app._matched = {r["code"]: self.row(r["code"]) for r in self.names}
            app._match_day = self.day
            late = self.now.replace(minute=26, second=50)
            with patch.object(service, "opening_now", return_value=late), patch.object(service, "opening_batch") as pull:
                self.assertFalse(app.fetch_opening(self.day, 0, late)["items"])
                pull.assert_not_called()
            tomorrow = late + dt.timedelta(days=1)
            with patch.object(service, "opening_now", return_value=tomorrow):
                self.assertFalse(app.fetch_opening("2026-12-30", 0, tomorrow)["items"])
                self.assertFalse(app._matched)

    def test_full_fetch_keeps_cache_unchanged_on_failure_and_no_preopen_reuse(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(service, "OPENING_MIN_UNIVERSE", 6), \
                patch.object(service, "opening_now", return_value=self.now), \
                patch.object(service, "local_today", return_value=self.day), \
                patch.object(service, "load_akshare"), patch.object(service, "latest_trading_day", return_value=self.day), \
                patch.object(service.time, "sleep"):
            folder = Path(tmp)
            app = service.AuctionService(folder, 2, 0)
            self.addCleanup(app._dividend_pool.shutdown)
            before = {"items": [self.row("600000", "20261229092000")], "code_names": self.names}
            service.write_cache(folder, self.day, before)
            with patch.object(service, "opening_batch", side_effect=TimeoutError()):
                self.assertFalse(app.fetch({"force": ["1"]})["items"])
            self.assertEqual(service.read_cache(folder, self.day), before)
            with patch.object(service, "opening_batch", side_effect=lambda _, codes, *_a: [self.row(c) for c in codes]):
                payload = app.fetch({"force": ["1"]})
            self.assertEqual(payload["ok"], 6)
            self.assertEqual(service.read_cache(folder, self.day)["collection"]["valid"], 6)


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

    def test_native_dividend_calls_are_serial_and_in_input_order(self):
        active = peak = 0
        lock = threading.Lock()
        threads = set()

        class FakeAK:
            def stock_dividend_cninfo(self, symbol):
                nonlocal active, peak
                with lock:
                    active += 1
                    peak = max(peak, active)
                    threads.add(threading.get_ident())
                if symbol == "600001":
                    time.sleep(.03)
                with lock:
                    active -= 1
                return FakeFrame([{"派息日": "2026-12-28"}])

        codes = [f"60000{i}" for i in range(1, 9)]
        result = self.fetch(FakeAK(), codes)
        self.assertEqual(peak, 1)
        self.assertEqual(len(threads), 1)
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
