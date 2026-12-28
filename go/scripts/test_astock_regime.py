import unittest

import astock_regime as regime
from test_astock_replay import candidate
from test_astock_timing import fixture


def signal(**changes):
    fields = dict(market=-.5, intraday=.2, ma5=1, ma20=-1, up_votes=1, down_votes=1)
    return dict(fields, **changes)


def stock(code, **changes):
    fields = dict(ret5=-2, market=-.5, strength=0, breadth=60, boards="A|B")
    return candidate(code, **dict(fields, **changes))


class RegimeTests(unittest.TestCase):
    def test_exact_market_boundaries_and_unconfirmed_recovery(self):
        for changes in [dict(market=-2), dict(market=0), dict(intraday=.10),
                        dict(intraday=0), dict(market=.5, up_votes=1)]:
            self.assertEqual(regime.classify(signal(**changes), "morning", regime.SWITCH)[0], "pause")
        self.assertEqual(regime.classify(signal(), "morning", regime.SWITCH)[0], "down")
        x = signal(market=.8, up_votes=2)
        self.assertEqual(regime.classify(x, "morning", regime.SWITCH)[1], "wait_pm")
        self.assertEqual(regime.classify(x, "afternoon", regime.SWITCH)[0], "up")
        self.assertEqual(regime.classify(dict(x, ma20=0), "afternoon", regime.SWITCH)[0], "pause")

    def test_up_votes_require_same_index_above_both_marks(self):
        windows, members, prices = fixture()
        now = prices["2026-10-09"]
        a, b, c = regime.timing.INDICES
        now[a].update({"09:45": 102, "open": 103})
        now[b].update({"09:45": 101, "open": 100})
        now[c].update({"09:45": 99, "open": 98})
        signals, _ = regime.prepare(windows, members, prices)
        x = next(iter(signals.values()))
        self.assertGreater(min(x["market"], x["intraday"]), 0)
        self.assertEqual(x["up_votes"], 1)

    def test_different_sector_controls_and_market_veto(self):
        r = stock("600001", strength=-.3, breadth=45)
        self.assertIsNotNone(regime.rank(r, "down", regime.SWITCH))
        self.assertIsNone(regime.rank(dict(r, strength=-.5), "down", regime.SWITCH))
        self.assertIsNone(regime.rank(dict(r, breadth=50), "up", regime.SWITCH))
        self.assertIsNotNone(regime.rank(dict(r, strength=.2, market=1, breadth=55), "up", regime.SWITCH))
        for changes in (dict(strength=None), dict(stage="market_risk"), dict(ret5=0),
                        dict(flow5=0), dict(flow5=100_000_000)):
            for state in ("up", "down"):
                self.assertIsNone(regime.rank(dict(r, **changes), state, regime.SWITCH))

    def test_cooldown_shared_across_states_and_unfilled_orders(self):
        first, second = ("2026-10-09", "morning"), ("2026-10-09", "afternoon")
        signals = {second: signal(market=.5, up_votes=2), first: signal()}
        rows = [stock("600001", price=None, exit=None)]
        pm = [stock("600001", session="afternoon"), stock("600002", session="afternoon")]
        result, _ = regime.select(signals, {first: rows, second: pm}, regime.SWITCH)
        self.assertEqual([(r["code"], r["state"]) for r in result], [("600001", "down"), ("600002", "up")])
        history = {}
        regime.select({first: signals[first]}, {first: rows}, regime.SWITCH, history=history)
        next_batch, _ = regime.select({second: signals[second]}, {second: pm}, regime.LAG, history=history)
        self.assertEqual([r["code"] for r in next_batch], ["600002"])
        signals[first] = signal(market=-3)
        result, _ = regime.select(signals, {first: rows, second: pm}, regime.SWITCH)
        self.assertEqual([r["code"] for r in result], ["600001", "600002"])

    def test_actual_exit_and_current_close_never_rank(self):
        w, m, q = fixture()
        original = regime.prepare(w, m, q)
        r = w["2026-10-09", "morning"][0]
        r.update(price=None, close=None, exit=None, delayed=None)
        for values in q["2026-10-09"].values():
            values.update({"close": .01, "13:15": 500})
        after = regime.prepare(w, m, q)
        self.assertEqual(original[0], after[0])
        for data in (original, after):
            picks, _ = regime.select(*data, regime.SWITCH)
            self.assertEqual([r["code"] for r in picks], ["600000"])

    def test_calendar_month_uses_mark_to_market_not_entry_bucket(self):
        days = ["2026-10-30", "2026-11-02"]
        rows = [dict(date=days[0], exitdate=days[1], net=9.8, price=10, close=9),
                dict(net=None)]
        a, b = regime.account(rows, days)
        self.assertAlmostEqual(a["nav"], 99.50)
        self.assertAlmostEqual(b["nav"], 100.49)
        self.assertAlmostEqual(a["drawdown"], -.5)
        self.assertEqual(b["drawdown"], 0)

    def test_all_named_scenarios_and_cash_only_month(self):
        configs = list(regime.policies())
        self.assertEqual(len(set(p.name for p in configs)), 90)
        self.assertIn(regime.SWITCH, configs)
        w, m, q = fixture()
        for c in regime.timing.INDICES:
            q["2026-10-09"][c]["09:45"] = 95
        report = regime.replay(w, m, q, [regime.SWITCH])
        self.assertFalse(report["trades"])
        month = report["metrics"][1]
        self.assertNotIn("win", month)
        self.assertEqual((month["nav_return"], month["active_days"]), (0, 0))


if __name__ == "__main__":
    unittest.main()
