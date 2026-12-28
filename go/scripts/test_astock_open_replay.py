import unittest

import astock_open_news as news
import astock_open_replay as op
from astock_open_select import select
from test_astock_open_select import UP, stock


class ReplayTest(unittest.TestCase):
    def test_dividend_window_and_missing_check(self):
        self.assertTrue(op.dividend_blocked("2026-12-11", ["2026-12-08"]))
        self.assertTrue(op.dividend_blocked("2026-12-11", ["2026-12-14"]))
        self.assertFalse(op.dividend_blocked("2026-12-11", ["2026-12-07", ""]))
        self.assertEqual(select(UP, "afternoon", [stock(event_checked=False)],
                                "guarded", set()), ([], "unverified_event"))

    def test_cutoffs(self):
        self.assertEqual(op.gate("morning", "09:29:59", "live", 1), "")
        self.assertEqual(op.gate("morning", "09:29:59", "strict", 1), "late_pool")
        self.assertEqual(op.gate("morning", "09:30:00", "live", 1), "late_pool")
        self.assertEqual(op.gate("morning", "09:29:00", "live", 0), "no_auction")
        self.assertEqual(op.gate("morning", "09:32:00", "old", 0), "")
        self.assertEqual(op.gate("morning", "09:32:00", "matched", 1), "late_pool")
        self.assertEqual(op.gate("afternoon", "13:15:00", "live", 1), "late_pool")
        self.assertEqual(op.gate("afternoon", None, "live", 1), "missing_pool")

    def test_single_event_error_isolated_without_replacement(self):
        rows = [stock(event_checked=False), stock("600002"), stock("600003")]
        self.assertEqual(select(UP, "afternoon", rows, "guarded", set())[1], "unverified_event")
        picks, _ = select(UP, "afternoon", rows, "guarded", set(), "isolate")
        self.assertEqual([r["code"] for r in picks], ["600002"])
        self.assertTrue(rows[0]["news_ok"])
        rows[-1]["event_checked"] = False
        self.assertEqual(select(UP, "afternoon", rows, "guarded", set(), "isolate")[1], "unverified_event")

    def test_auction_does_not_accept_later_edits_or_another_slot(self):
        d = "2026-12-24"
        r = dict(trade_date=d, capture_slot="0925", auction_price=10., auction_volume=1,
                 auction_amount=0, fetched_at=d+"T01:25:00Z", updated_at=d+"T01:27:00Z",
                 created_at=d+"T01:25:10Z")
        self.assertTrue(op.auction_valid(d, r))
        for field, value in (("updated_at", d+"T01:27:00.001Z"), ("fetched_at", d+"T01:24:59Z"),
                             ("auction_volume", 0), ("capture_slot", "0929")):
            self.assertFalse(op.auction_valid(d, dict(r, **{field: value})))

    def test_daily_inputs_before_signal_only(self):
        days = [f"2026-08-{i:02}" for i in range(1, 23)]
        prices = {d: {c: {"open": 100, "close": i + 100} for c in op.bars.INDICES}
                  for i, d in enumerate(days)}
        del prices[days[-1]]
        x, previous, now, key = op.market(days, prices, days[-1], "09:27")
        self.assertEqual((key, x["up_votes"]), ("close", 3))
        self.assertAlmostEqual(x["market"], (120 / 119 - 1)*100)
        self.assertAlmostEqual(x["prior5"], (119 / 114 - 1)*100)

    def test_gap_still_needs_full_warmup(self):
        dates = list("abcdegijk")
        exits = {d: chr(ord(d)+1) for d in dates}
        self.assertEqual(list(op.folds(dates, exits, 4, 3)),
                         [(list("bcde"), list("gij")), (list("degi"), ["k"])])
        with self.assertRaises(ValueError):
            list(op.folds(dates, dict(exits, b="b"), 4, 3))

    def test_no_fill_does_not_inflate_winrate(self):
        pick = dict(stock(), prev=10, exitdate="b")
        marks = {("600001", "a"): {"09:30": 11, "09:45": 10, "close": 11},
                 ("600001", "b"): {"close": 11}}
        x = op.settle_pick(pick, "a", "morning", "09:27", marks)
        self.assertEqual(x["status"], "limit_up")
        self.assertIsNone(x["net"])
        self.assertEqual(x["stressed"], 9.6)
        summary = op.metric(["a", "b"], [], [x], "net")
        self.assertEqual((summary["active"], summary["freq"], summary["fills"]), (1, 50, 0))
        self.assertIsNone(summary["win_pct"])

    def test_late_fill_mapping(self):
        pick = dict(stock(), prev=10, exitdate="b")
        marks = {("600001", "a"): {"09:45": 9, "10:00": 10, "13:15": 9.5, "13:30": 10.5, "close": 10},
                 ("600001", "b"): {"close": 10}}
        x = op.settle_pick(pick, "a", "morning", "09:45", marks)
        y = op.settle_pick(pick, "a", "afternoon", "13:15", marks)
        self.assertEqual((x["price"], x["delayed"], y["price"], y["delayed"]), (9, 10, 9.5, 10.5))

    def test_topic_requires_unanimous_three_and_matching_original_counts(self):
        def item(label, count=2):
            return dict(hotspots=[label] if label else [], sources=["热点板块成分股"],
                        score_breakdown_json=[dict(Label=k, Score=1, Detail=str(count))
                                              for k in ("新闻热度", "热点关键词", "负面新闻")])
        rows = {"a": item("银行"), "b": item("银行"), "x": item("")}
        self.assertFalse(news.topic_groups(rows))
        rows["c"] = item("银行")
        self.assertEqual(news.topic_groups(rows), {"x": ("银行", 3)})
        rows["d"] = item("证券", 3)
        self.assertIn("x", news.topic_groups(rows))
        rows["e"] = item("证券")
        self.assertFalse(news.topic_groups(rows))

    def test_auction_extension_exclusive_and_withholds(self):
        signal = dict(UP, ma20=2)
        self.assertFalse(select(signal, "morning", [stock()], "guarded", set())[0])
        picks, reason = select(signal, "morning", [stock()], "guarded", set(), "auction")
        self.assertEqual((len(picks), reason, picks[0]["weight"]), (1, "selected", .025))
        picks, why = select(signal, "morning", [stock(news_ok=False), stock("600003")],
                            "guarded", set(), "auction")
        self.assertEqual((picks, why), ([], "withheld"))

    def test_training_and_execution_ledger_separate(self):
        m = op.robust.ANCHOR
        with self.assertRaises(ValueError):
            op.book_choice({m: [dict(date="a", exitdate="c", net=1, stressed=2)]}, ["a"], "c")

    def test_prior_window_includes_90th_trading_day(self):
        row = dict(stock(), prev=10, exitdate="b")
        feature = {"asof": "13:12:37", "valid": 0, "pool": 1}
        data = ({"a": 92}, {}, {}, {("a", "13:15"): (UP, [row], feature)}, {})
        history = {"600001": 2}
        fills, rec = op.window(data, "a", "live", "afternoon", history, "guarded")
        self.assertEqual((fills, rec["reason"]), ([], "cooldown"))
        history["600001"] = 1
        fills, rec = op.window(data, "a", "live", "afternoon", history, "guarded")
        self.assertEqual((len(fills), history["600001"]), (1, 92))
