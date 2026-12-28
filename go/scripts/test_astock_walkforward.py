import unittest
from datetime import date, timedelta

import astock_walkforward as wf


class RollingTests(unittest.TestCase):
    def setUp(self):
        first = date(2026, 1, 1)
        dates = [(first + timedelta(days=i)).isoformat() for i in range(93)]
        self.days = dates[:-1]
        self.exits = dict(zip(self.days, dates[1:]))
        self.signal = dict(market=.4, intraday=.2, ma20=-1., prior5=-2., up_votes=3)
        self.row = dict(stage="ranking", name="甲公司", code="600001", move=.5, strength=1.,
                        market=.4, breadth=65., bounce=.5, prior=-200, day=1, pool=1, flow5=10,
                        flow10=10, ret5=-2, sector=1, impulse=.2, auction=1, emotion=10, evidence=0,
                        boards="board", price=10, prev=10, delayed=10, close=10, exit=11,
                        date=dates[0], session="afternoon", exitdate=dates[1])

    def test_maturity_and_gap(self):
        schedule = list(wf.folds(self.days, self.exits, 30, 10))
        self.assertEqual(len(schedule), 7)
        self.assertEqual(schedule[0][0], self.days[:30])
        self.assertEqual(schedule[-1][1], self.days[-1:])
        self.assertEqual([d for _, t in schedule for d in t], self.days[31:])
        for hist, test in schedule:
            self.assertEqual(len(hist), 30)
            self.assertLess(max(self.exits[d] for d in hist), test[0])
        changed = dict(self.exits)
        changed[self.days[29]] = self.days[31]
        self.assertEqual(next(wf.folds(self.days, changed, 30, 10))[1][0], self.days[32])
        with self.assertRaises(ValueError):
            list(wf.folds(self.days[::-1], changed, 30, 10))

    def test_caps_best_day_not_losses(self):
        sample = [dict(date=d, net=v, stressed=v) for d, v in
                  [("a", 80), ("a", 4), ("b", -7), ("c", 2)]]
        result = wf.robust_score(sample)
        self.assertEqual(result["best_removed"], 6)
        self.assertEqual(result["score"], -5)
        self.assertFalse(result["qualified"])

    def test_isolate_test_labels_and_training_omissions(self):
        alt = wf.Profile("lag")
        def sample(value):
            return [dict(date=d, exitdate=self.exits[d], net=value, stressed=value)
                    for d in self.days[:12]]
        runs = {wf.BASE: sample(1), alt: sample(2)}
        train = self.days[:10]
        self.assertEqual(wf.choose(runs, train, self.days[11])[0], alt)
        runs[alt][-1]["net"] = -99999
        self.assertEqual(wf.choose(runs, train, self.days[11])[0], alt)
        self.assertTrue(wf.choose(runs, train, self.days[11], set(train[:3]))[2])
        with self.assertRaises(ValueError):
            wf.choose(runs, train, self.days[10])

    def test_no_positive_score_falls_back_to_original(self):
        poor = [dict(date=d, exitdate=self.exits[d], net=-1., stressed=-1.) for d in self.days[:10]]
        winner, _, fallback = wf.choose({wf.BASE: poor}, self.days[:10], self.days[11])
        self.assertTrue(fallback)
        self.assertEqual(winner, wf.BASE)

    def test_no_weak_market_exception(self):
        for p in wf.PROFILES + wf.RECOVERY:
            for change in (dict(intraday=0), dict(market=-2)):
                state, extra = wf.route(dict(self.signal, **change), "afternoon", p)
                self.assertEqual((state, extra), ("pause", False))
        signal = dict(self.signal, ma20=.1, up_votes=2)
        p = wf.Profile("base", recovery=True)
        self.assertEqual(wf.route(signal, "afternoon", p), ("up", True))
        self.assertEqual(wf.route(signal, "morning", p), ("pause", False))
        self.assertEqual(wf.route(dict(signal, prior5=0), "afternoon", p), ("pause", False))
        self.assertTrue(wf.entry_ok(self.row, "up", p, True))
        for change in (dict(stage="market_risk"), dict(move=0), dict(strength=.4), dict(move=2),
                       dict(bounce=0), dict(breadth=50), dict(strength=None)):
            self.assertFalse(wf.entry_ok(dict(self.row, **change), "up", p, True))

    def test_news_withholds_only_slot_and_does_not_start_cooldown(self):
        key = self.days[0], "afternoon"
        signals = {key: dict(self.signal, ma20=1)}
        second = dict(self.row, code="600002", emotion=5)
        options = {key: [self.row, second]}
        archive = {wf.news.key(r): dict(complete=True, risk="none") for r in options[key]}
        archive[wf.news.key(self.row)]["risk"] = "review"
        history = {}
        chosen, logs = wf.simulate([key], signals, options, archive, wf.RECOVERY[2], history, .20)
        self.assertEqual((chosen, history, logs[0]["withheld"]), ([], {}, 1))
        for cap in (0, -1, True, 1.5, float("nan")):
            with self.assertRaises(ValueError):
                wf.regime.select(signals, options, wf.EXTRA, slot_cap=cap)

    def test_cross_fold_reservations(self):
        keys = [(d, "afternoon") for d in self.days]
        signals = {k: self.signal for k in keys}
        options = {k: [dict(self.row, date=k[0], day=i, exitdate=self.exits[k[0]])]
                   for i, k in enumerate(keys)}
        archive = {wf.news.key(rows[0]): dict(complete=True, risk="none", quality="exact")
                   for rows in options.values()}
        picks, logs, _, _ = wf.walk(self.days, self.exits, keys, (signals, options, archive),
                                    {wf.BASE: []}, .20, 30, 10)
        self.assertEqual([r["day"] for r in picks], [0, 91])
        self.assertEqual([r["sample"] for r in picks], ["warmup", "test"])
        self.assertEqual(len(logs), 92)

    def test_changing_stake_affects_both_legs_not_win_rate(self):
        r = dict(self.row, close=10.5, net=9.8, stressed=9.6, weight=.025)
        metrics, curve = wf.measure([r], self.days[:1], self.days[:2], .2)
        self.assertAlmostEqual(curve[0]["nav"], 100.125)
        self.assertAlmostEqual(curve[1]["nav"], 100.245)
        self.assertEqual(metrics[0]["win"], 100.)
        _, late = wf.measure([r], self.days[:1], self.days[:2], .2, delayed=True)
        self.assertAlmostEqual(late[1]["nav"], 100.24)


if __name__ == "__main__":
    unittest.main()
