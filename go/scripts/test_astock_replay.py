import tempfile
import unittest
from pathlib import Path

import astock_replay as replay


def candidate(code, **overrides):
    row = dict.fromkeys(replay.NUMBERS, 0)
    row.update(code=code, name="样本", date="2026-10-09", session="morning",
               entry="09:45", asof="09:30:16", exitdate="2026-10-12",
               day=100, prior=-200, pool=1, stage="ranking", sector=1,
               evidence=1, news=1, emotion=180, auction=5000, flow5=500_000,
               prev=10, price=10, delayed=10.1, close=10, exit=10.2, pool_median=None)
    row.update(overrides)
    return row


class ReplayTests(unittest.TestCase):
    def test_entry_and_exit_have_no_effect_on_selection(self):
        window = ("2026-10-09", "morning")
        rows = [candidate(f"60000{i}", emotion=200-i) for i in range(4)]
        rows[0]["price"] = None
        rows[1]["exit"] = None
        rows[2]["price"] = 11
        rows[3]["exit"] = 12
        picks = list(replay.select({window: rows}, "news"))
        self.assertEqual(picks, rows[:3])
        self.assertEqual([replay.settle(r, .2)[0] for r in picks],
                         ["no_entry", "no_exit", "limit_up"])

    def test_history_runs_across_sessions_and_cutoffs(self):
        windows = {}
        for day, session in [(100, "afternoon"), (100, "morning"), (190, "morning"), (191, "morning")]:
            windows[day, session] = [candidate("600001", day=day, session=session)]
        self.assertEqual([(r["day"], r["session"]) for r in replay.select(windows, "news")],
                         [(100, "morning"), (191, "morning")])
        self.assertEqual(list(replay.select({(100, "morning"): [candidate("600001", prior=10)]}, "news")), [])

    def test_missing_funds_are_not_moderate(self):
        for changes in [dict(flow5=None), dict(flow5=100_000_000),
                        dict(flow5=-1, flow10=-1), dict(pool=0), dict(ret5=None)]:
            self.assertIsNone(replay.priority("moderate_news", candidate("600001", **changes)))
        self.assertIsNotNone(replay.priority("moderate_news", candidate("600001", flow5=-1)))

    def test_net_returns_and_limit_down(self):
        row = candidate("600001")
        self.assertAlmostEqual(replay.settle(row, .2)[1], 1.8)
        self.assertAlmostEqual(replay.settle(row, .2, True)[1], 100*(10.2/10.1-1)-.2)
        row["exit"] = 9
        self.assertEqual(replay.settle(row, .2)[0], "limit_down")
        self.assertAlmostEqual(replay.settle(row, .2)[1], -10.2)
        row["exit"] = 10.02
        self.assertEqual(replay.summarize([row], .2)["win"], 0)

    def test_guarded_variant_preserves_real_list_and_vetoes(self):
        rows = [candidate("600001", official=1, stage="negative_no_evidence", ret5=-4),
                candidate("600002", stage="recent_recommendation", ret5=-6)]
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder) / "stocks.csv"
            replay.write_csv(path, rows)
            normal = replay.read_panel(path, "2026-10-31")
            guarded = replay.read_panel(path, "2026-10-31", preserve_vetoes=True)
            self.assertEqual(len(list(replay.select(normal, "pullback"))), 2)
            self.assertEqual([r["code"] for r in replay.select(guarded, "pullback")], ["600002"])
            self.assertEqual([r["code"] for r in replay.select(guarded, "locked")], ["600001"])

    def test_pullback_limits_and_priority(self):
        rows = [candidate("600001", ret5=-10), candidate("600002", ret5=0),
                candidate("600003", ret5=-4, emotion=280), candidate("600004", ret5=-10.01),
                candidate("600005", ret5=-3, flow5=100_000_000)]
        picks = list(replay.select({(100, "morning"): rows}, "pullback"))
        self.assertEqual([r["code"] for r in picks], ["600003", "600001"])

    def test_pullback_variants_are_exploratory_and_isolate_inputs(self):
        for rule in replay.PULLBACK_VARIANTS:
            self.assertIn(rule, replay.EXPLORATORY)
            self.assertNotIn(rule, replay.RULES)
        row = candidate("600003", ret5=-4)
        self.assertEqual(replay.priority("positive_pullback", row), replay.priority("pullback", row))
        for flow in [None, -1, 0, 100_000_000]:
            self.assertIsNone(replay.priority("positive_pullback", dict(row, flow5=flow)))
        self.assertIsNotNone(replay.priority("pullback_uncapped", dict(row, flow5=100_000_000)))
        self.assertIsNone(replay.priority("pullback_uncapped", dict(row, flow5=None)))
        self.assertEqual(replay.priority("pullback_no_range", dict(row, ret5=1)), (180, 1, -1, 5000))
        self.assertEqual(replay.priority("pullback_no_trend", dict(row, ret5=1)), (180, 1, 0, 5000))
        for i, factor in enumerate(("heat", "evidence", "depth", "auction")):
            expected = list(replay.priority("pullback", row))
            expected[i] = 0
            self.assertEqual(replay.priority("pullback_no_" + factor, row), tuple(expected))

    def test_invalid_panel(self):
        row = candidate("600001")
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder) / "test.csv"
            for inputs in [[row, row], [dict(row, asof="09:45:01")],
                           [dict(row, exitdate=row["date"])]]:
                replay.write_csv(path, inputs)
                with self.assertRaises(ValueError):
                    replay.read_panel(path, "2026-10-31")

    def test_no_training_winner_does_not_promote_test_winner(self):
        windows = {(1, "morning"): [candidate("600001", official=1, exit=9)],
                   (2, "morning"): [candidate("600002", date="2026-11-03", exit=12)]}
        _, _, winner = replay.replay(windows, "2026-10-23", "2026-11-01", .2)
        self.assertIsNone(winner)

    def test_training_exits_must_precede_test(self):
        windows = {(1, "morning"): [candidate("600001", official=1)]}
        with self.assertRaisesRegex(ValueError, "training returns overlap"):
            replay.replay(windows, "2026-10-09", "2026-10-12", .2)


if __name__ == "__main__":
    unittest.main()
