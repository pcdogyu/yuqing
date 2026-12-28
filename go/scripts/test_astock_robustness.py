import unittest
from datetime import date, timedelta
from unittest.mock import patch

import astock_robustness as v


class RobustnessTests(unittest.TestCase):
    def setUp(self):
        self.days = [(date(2026, 8, 11) + timedelta(days=i)).isoformat() for i in range(96)]
        self.key = self.days[0], "afternoon"
        self.signal = dict(market=.3, intraday=.2, ma20=0, prior5=0, up_votes=3, down_votes=0)
        self.r = dict(date=self.key[0], session=self.key[1], day=0, prior=-200, name="甲公司",
                      code="000001", stage="ranking", market=.3, intraday=.2, strength=.6,
                      move=.2, bounce=.4, impulse=.4, breadth=70, sector=1, boards="A",
                      ret5=-3., flow5=10, flow10=1, emotion=10, evidence=0, auction=2, pool=1,
                      price=10., prev=10., delayed=10., close=10., exit=10.1,
                      exitdate=self.days[1], news=0)
        self.info = dict(risk="none", quality="exact", theme="sector", complete=True,
                         total=0, strong=0, expected=3)
        self.training = self.days[:10]
        self.shadow = [dict(date=d, exitdate=self.days[i + 1], net=1., stressed=.5)
                       for i, d in enumerate(self.training)]

    def trial(self, rows, info=None, signal=None):
        evidence = {v.news.key(r): self.info for r in rows}
        if info is not None:
            evidence[v.news.key(rows[0])] = info
        inputs = {self.key: signal or self.signal}, {self.key: rows}, evidence
        return v.simulate([self.key], inputs, v.ANCHOR, {}, .2, {"trend"})

    def test_routes_are_disjoint_and_keep_weak_market_pause(self):
        self.assertEqual(v.extension(self.signal, "afternoon"), "trend")
        self.assertIsNone(v.extension(self.signal, "morning"))
        self.assertEqual(v.extension(dict(self.signal, ma20=-1), "morning"), "early")
        for change in (dict(intraday=0), dict(market=-2), dict(up_votes=2), dict(prior5=-1)):
            self.assertIsNone(v.extension(dict(self.signal, **change), "afternoon"))
        self.assertFalse(self.trial([self.r], signal=dict(self.signal, intraday=0))[0])
        recovery = self.trial([self.r], signal=dict(self.signal, prior5=-1))[0]
        self.assertEqual(recovery[0]["branch"], "recovery")

    def test_breakout_requires_breadth_and_relative_rebound(self):
        for change in (dict(stage="market_risk"), dict(impulse=None), dict(impulse=0),
                       dict(move=0), dict(move=.61), dict(bounce=.2), dict(strength=None),
                       dict(strength=.3), dict(breadth=50), dict(ret5=0), dict(flow5=0)):
            with self.subTest(change=change):
                self.assertEqual(self.trial([dict(self.r, **change)])[0], [])

    def test_one_slot_veto_and_no_price_peeking(self):
        first = dict(self.r, stage=v.news.VETO)
        second = dict(self.r, code="000002", emotion=8)
        for change in (dict(theme=""), dict(risk="review"), dict(risk="material"), dict(total=1)):
            selected, log = self.trial([first, second], dict(self.info, **change))
            self.assertEqual(selected, [])
            self.assertEqual(log[0]["withheld"], 1)
        for price in (9., 12., None):
            rows, _ = self.trial([dict(first, price=price, exit=None), second])
            self.assertEqual([(q["code"], q["branch"]) for q in rows], [("000001", "trend")])

    def test_relative_defense_retains_other_vetoes(self):
        r = dict(self.r, breadth=50)
        check = v.rb.down_check
        self.assertEqual(check(dict(r, bounce=.2), "relative", set()), "lagging_recovery")
        self.assertEqual(check(r, "relative", {"A"}), "duplicate_board")
        self.assertEqual(check(dict(r, move=1.61), "relative", set()), "chase")
        self.assertEqual(check(r, "relative", set()), "pass")

    def compare(self, rows):
        p = v.DEFENSES[1]
        return v.choose({v.ANCHOR: self.shadow, p: rows}, self.training, self.days[11])

    def test_pairing_refuses_one_day_and_single_winner(self):
        for n in (1, 2):
            altered = [dict(r, net=2., stressed=1.) if i < n else r
                       for i, r in enumerate(self.shadow)]
            self.assertEqual(self.compare(altered)[0], v.ANCHOR)
        gains = [dict(r, net=2., stressed=1.) if i < 3 else r
                 for i, r in enumerate(self.shadow)]
        self.assertEqual(self.compare(gains)[0], v.DEFENSES[1])
        gains[1].update(net=.9, stressed=.4)
        gains[2].update(net=.9, stressed=.4)
        self.assertEqual(self.compare(gains)[0], v.ANCHOR)

    def test_stress_must_improve_separately(self):
        rows = [dict(r, net=2., stressed=.4) for r in self.shadow]
        chosen, detail = self.compare(rows)
        self.assertGreater(detail[1]["robust_gain"], 0)
        self.assertLess(detail[1]["stressed_gain"], 0)
        self.assertEqual(chosen, v.ANCHOR)

    def test_asof_and_training_coverage(self):
        with self.assertRaises(ValueError):
            self.compare([dict(self.shadow[0], exitdate=self.days[11])])
        outside = dict(date=self.days[11], exitdate=self.days[12], net=50., stressed=50.)
        self.assertEqual(self.compare(self.shadow + [outside]), self.compare(self.shadow))
        self.assertEqual(self.compare([dict(r, net=2., stressed=2.) for r in self.shadow[:7]])[0],
                         v.ANCHOR)

    def test_independent_size_caps(self):
        row = dict(self.r, state="up", extra=False)
        self.assertEqual(v.stake(row, True), .05)
        self.assertEqual(v.stake(dict(row, extra=True), True), .025)
        self.assertEqual(v.stake(dict(row, move=.7, market=2), True), .0125)
        self.assertEqual(v.stake(dict(row, move=.7, market=2), False), .025)
        self.assertEqual(v.stake(dict(row, state="down", breadth=50, extra=True), True), .025)
        fast = dict(row, state="down", breadth=50)
        self.assertEqual(v.stake(fast, True), .025)
        self.assertEqual(v.stake(fast, True, relative=True), .05)
        self.assertEqual(v.stake(dict(fast, bounce=.2), True, relative=True), .025)
        self.assertEqual(v.stake(dict(fast, extra=True), True, relative=True), .025)

    def test_exclusion_before_training_and_no_fold_reset(self):
        keys = [(d, "afternoon") for d in self.days[:-1]]
        rows = {k: [dict(self.r, date=k[0], day=i, exitdate=self.days[i+1])]
                for i, k in enumerate(keys)}
        signals = dict.fromkeys(keys, dict(self.signal, ma20=-1))
        evidence = {v.news.key(rr[0]): self.info for rr in rows.values()}
        excluded = {self.days[0], self.days[45]}
        with patch.object(v, "paired_scores", wraps=v.paired_scores) as scoring:
            out = v.replay(rows, (signals, rows), evidence, excluded, exclude_exits=True)
        omitted = excluded | {self.days[44]}
        self.assertFalse(any(r["date"] in omitted for c in scoring.call_args_list for r in c.args[0]))
        self.assertTrue(all(r["date"] not in omitted for r in out["windows"]))
        self.assertTrue(all(r["last_exit"] < r["test_start"] for r in out["folds"]))
        for name in ("prior", "trend", "sized"):
            self.assertEqual([r["day"] for r in out["trades"] if r["rule"] == name], [1, 92])
        with self.assertRaises(ValueError):
            v.replay(rows, (signals, rows), evidence, {"2099-01-01"})
        evidence[v.news.key(self.r)] = dict(self.info, complete=False)
        with self.assertRaises(ValueError):
            v.replay(rows, (signals, rows), evidence, set())


if __name__ == "__main__":
    unittest.main()
