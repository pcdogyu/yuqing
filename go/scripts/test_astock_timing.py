import tempfile
import unittest
from pathlib import Path

import astock_replay as base
import astock_timing as timing
from test_astock_replay import candidate


def quotes(level=100):
    return {c: {"open": 98, "09:45": 99, "13:15": 101, "close": level}
            for c in timing.INDICES}


def fixture():
    days = [f"2026-09-{i:02}" for i in range(1, 21)]
    prices = {d: quotes() for d in days + ["2026-10-09"]}
    for i in range(12):
        prices[days[-1]][f"6000{i:02}"] = {"close": 100}
        prices["2026-10-09"][f"6000{i:02}"] = {"open": 99, "09:45": 100}
    members = {"theme": [("2026-09-01", f"6000{i:02}") for i in range(12)]}
    windows = {("2026-10-09", "morning"): [candidate("600000", ret5=-4)]}
    return windows, members, prices


class TimingTests(unittest.TestCase):
    def test_repair_requires_both_strict_conditions(self):
        x = timing.index_signal([quotes()] * 20, quotes(), "09:45")
        self.assertTrue(timing.market_ok("repair", x))
        for bad in (dict(market=0), dict(intraday=0), dict(intraday=-1), dict(market=1)):
            self.assertFalse(timing.market_ok("repair", dict(x, **bad)))
        self.assertFalse(timing.sector_ok("relative", dict(x, strength=x["market"], breadth=0, bounce=0)))
        self.assertTrue(timing.sector_ok("relative", dict(x, strength=-.5, breadth=0, bounce=-1)))

    def test_median_of_returns_and_no_future_quote(self):
        windows, members, prices = fixture()
        now = prices["2026-10-09"]
        now[timing.INDICES[0]]["09:45"] = 120
        signals, options = timing.features(windows, members, prices)
        item = next(iter(options.values()))[0]
        self.assertAlmostEqual(item["market"], -1)
        self.assertEqual(item["peers"], 11)
        self.assertAlmostEqual(item["strength"], 0)
        for stock in now.values():
            stock["close"], stock["13:15"] = 0.1, 999
        now["600000"]["09:45"] = 1
        self.assertEqual(timing.features(windows, members, prices), (signals, options))

    def test_only_previously_known_unique_other_peers_vote(self):
        windows, members, prices = fixture()
        members["copy"] = members["theme"][:]
        members["new"] = [("2026-10-09", "600000"), ("2026-10-09", "600012")]
        prices["2026-10-09"].pop("600001")
        signals, options = timing.features(windows, members, prices)
        item = next(iter(options.values()))[0]
        self.assertEqual((item["peers"], item["boards"]), (10, "copy|theme"))
        prices["2026-10-09"].pop("600002")
        signals, options = timing.features(windows, members, prices)
        self.assertEqual(timing.scenario(signals, options, "repair", "relative")[0], [])
        self.assertEqual(len(timing.scenario(signals, options, "repair", "off")[0]), 1)

    def test_paused_slots_never_reserve_a_stock(self):
        windows, members, prices = fixture()
        signals, options = timing.features(windows, members, prices)
        first = next(iter(signals))
        second = (first[0], "afternoon")
        signals[second] = signals[first].copy()
        signals[first]["intraday"] = -1
        options[second] = [dict(r, session="afternoon") for r in options[first]]
        rows, log = timing.scenario(signals, options, "repair", "relative")
        self.assertEqual([r["session"] for r in rows], ["afternoon"])
        self.assertEqual([entry["reason"] for entry in log], ["market", "selected"])

    def test_original_scenario_matches_replay_and_no_trade_has_no_return(self):
        windows, members, prices = fixture()
        metrics, ledger, audit = timing.run(windows, members, prices, .2)
        original = list(base.select(windows, timing.RULE))
        self.assertEqual([r["code"] for r in ledger if r["rule"] == "off+off"],
                         [r["code"] for r in original])
        empty = next(m for m in metrics if m["rule"] == "up+off" and m["period"] == "all")
        self.assertEqual((empty["idle_days"], empty["trades"]), (1, 0))
        self.assertNotIn("avg", empty)
        self.assertEqual(len(audit), len({m["rule"] for m in metrics}))

    def test_missing_history_and_duplicate_quote_rejected(self):
        windows, members, prices = fixture()
        prices.pop("2026-09-01")
        with self.assertRaisesRegex(ValueError, "history"):
            timing.features(windows, members, prices)
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder)
            base.write_csv(path / "members.csv", [dict(code="600000", sector="a", known_date="2026-08-01")])
            base.write_csv(path / "quotes.csv", [dict(code="600000", date="2026-10-09", close=1)] * 2)
            with self.assertRaisesRegex(ValueError, "duplicate quote"):
                timing.load_inputs(path)

    def test_never_substitute_later_market_data_for_missing_signal(self):
        windows, members, prices = fixture()
        prices["2026-10-09"][timing.INDICES[0]].pop("09:45")
        with self.assertRaisesRegex(ValueError, "missing index data"):
            timing.features(windows, members, prices)
        windows["2026-10-09", "morning"][0]["entry"] = "close"
        with self.assertRaisesRegex(ValueError, "invalid signal time"):
            timing.features(windows, members, prices)


if __name__ == "__main__":
    unittest.main()
