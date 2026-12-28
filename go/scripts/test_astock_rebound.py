import unittest
from datetime import date, timedelta
from unittest.mock import patch

import astock_rebound as rb


class ReboundTests(unittest.TestCase):
    def setUp(self):
        first = date(2026, 8, 11)
        self.days = [(first + timedelta(days=i)).isoformat() for i in range(95)]
        self.key = self.days[0], "morning"
        self.signal = dict(market=-.4, intraday=.2, ma20=1, prior5=-1.,
                           up_votes=0, down_votes=2)
        self.r = dict(date=self.days[0], session="morning", day=0, prior=-200, name="甲公司",
                      code="000001", stage="ranking", market=-.4, intraday=.2, strength=-.6,
                      move=.2, bounce=.4, impulse=.4, breadth=30, sector=1, boards="A",
                      ret5=-3., flow5=10, flow10=1, emotion=10, evidence=0, auction=2, pool=1,
                      price=10., prev=10., delayed=10., close=10., exit=10.1,
                      exitdate=self.days[1], news=0)
        self.info = dict(risk="none", quality="exact", theme="sector", complete=True,
                         total=0, strong=0, expected=3)

    def run_down(self, rows, *, model=rb.GUARDED, change=None, history=None):
        evidence = {rb.news.key(r): dict(self.info) for r in rows}
        if change:
            evidence[rb.news.key(rows[0])].update(change)
        return rb.down_window(self.key, self.signal, rows, evidence, model,
                              {} if history is None else history, .2)

    def test_rotation_is_not_a_backfill(self):
        second = dict(self.r, code="000002", emotion=8)
        picks, log = self.run_down([self.r, second])
        self.assertEqual([r["code"] for r in picks], ["000001"])
        self.assertTrue(log[0]["extra"])
        normal = dict(self.r, strength=.1, breadth=70)
        for kwargs in (dict(change=dict(risk="material")), dict(history={"000001": -1})):
            picks, log = self.run_down([normal, second], **kwargs)
            self.assertFalse(picks)
            self.assertFalse(log[0]["extra"])
        picks, log = self.run_down([self.r, second], change=dict(risk="review"))
        self.assertFalse(picks)
        self.assertEqual(log[0]["withheld"], 1)

    def test_rotation_strict_boundaries(self):
        for change in (dict(strength=-2), dict(bounce=.2), dict(move=-.4),
                       dict(impulse=0), dict(impulse=None), dict(move=3.01),
                       dict(flow5=0), dict(ret5=1), dict(stage="market_risk")):
            with self.subTest(change=change):
                self.assertFalse(self.run_down([dict(self.r, **change)])[0])

    def test_topic_and_issuer_veto(self):
        r = dict(self.r, stage=rb.news.VETO)
        self.assertEqual(rb.veto(r, self.info), "pass")
        self.assertEqual(rb.veto(r, dict(self.info, theme="")), "unknown_topic")
        self.assertEqual(rb.veto(r, dict(self.info, risk="review")), "review")
        self.assertNotEqual(rb.veto(dict(r, news=1), self.info), "pass")

    def test_thin_sector_without_promotion(self):
        r = dict(self.r, strength=-.1, breadth=50)
        rows = [r, dict(r, code="000002", boards="B|A"), dict(r, code="000003", boards="C"),
                dict(r, code="000004", boards="D")]
        chosen, logs = self.run_down(rows)
        self.assertEqual([q["code"] for q in chosen], ["000001", "000003"])
        self.assertEqual(logs[0]["denied"], "000002/duplicate_board")
        self.assertEqual(rb.down_check(dict(r, bounce=0), "guarded", set()), "no_recovery")
        self.assertEqual(rb.down_check(dict(r, move=.91), "guarded", set()), "chase")
        self.assertEqual(rb.down_check(r, "broad", set()), "thin_board")
        self.assertEqual(rb.down_check(r, "standard", set()), "pass")

    def test_weak_market_stays_closed(self):
        for change in (dict(intraday=0), dict(market=-2)):
            tr, log = rb.simulate([self.key], {self.key: dict(self.signal, **change)},
                                  {self.key: [self.r]}, {}, rb.GUARDED, {}, .2)
            self.assertEqual(tr, [])
            self.assertEqual(log[0]["branch"], "pause")

    def test_training_gate(self):
        model = rb.MODELS[1]
        rows = [dict(date=d, exitdate=self.days[i + 1], net=2., stressed=1.)
                for i, d in enumerate(self.days[:10])]
        runs = {rb.GUARDED: [], model: rows}
        winner, _, fallback = rb.choose(runs, self.days[:10], self.days[11])
        self.assertEqual((winner, fallback), (model, False))
        self.assertTrue(rb.choose(runs, self.days[:7], self.days[11])[2])
        with self.assertRaises(ValueError):
            rb.choose(runs, self.days[:10], self.days[10])

    def test_exclusions_and_rolling_history(self):
        keys = [(d, "morning") for d in self.days[:-1]]
        rows = {k: [dict(self.r, date=k[0], day=i, exitdate=self.days[i+1],
                         strength=.2, breadth=75)] for i, k in enumerate(keys)}
        signals = dict.fromkeys(keys, self.signal)
        ev = {rb.news.key(v[0]): self.info for v in rows.values()}
        excluded = {self.days[0], self.days[44]}
        for drop_exit in (False, True):
            with patch.object(rb.wf, "robust_score", wraps=rb.wf.robust_score) as score:
                out = rb.replay(rows, (signals, rows), ev, excluded, exclude_exits=drop_exit)
                self.assertTrue(all(r["date"] not in excluded for call in score.call_args_list
                                    for r in call.args[0]))
            forbidden = excluded | ({self.days[43]} if drop_exit else set())
            self.assertTrue(all(r["date"] not in forbidden for r in out["windows"]))
            self.assertTrue(all(r["last_exit"] < r["test_start"] for r in out["folds"]))
            for rule in {"rolling", "previous", "guarded"}:
                # Day zero must not reserve the stock. The next fill is 91 actual sessions later.
                self.assertEqual([q["day"] for q in out["trades"] if q["rule"] == rule], [1, 92])


if __name__ == "__main__":
    unittest.main()
