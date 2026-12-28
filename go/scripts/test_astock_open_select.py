"""Boundary and control tests for the offline live-stock selector."""

import copy
import math
import unittest

from astock_open_select import select


DOWN = dict(market=-.5, intraday=.3, ma20=1, prior5=-1, up_votes=0)
UP = dict(market=1, intraday=.5, ma20=-1, prior5=0, up_votes=3)


def stock(code="600001", **changes):
    row = dict(code=code, name="示例股份", stage="ranking", flow5=100_000, ret5=-2, move=.6,
               impulse=.6, emotion=150, evidence=1, auction=5000, boards="甲", peers=10,
               strength=1.3, breadth=60, bounce=.8, news_ok=True)
    return dict(row, **changes)


class OpenSelectTest(unittest.TestCase):
    def test_routing(self):
        for market, session, reason in [
            (dict(DOWN, market=-2), "morning", "weak"),
            (dict(DOWN, intraday=0), "morning", "weak"),
            (dict(DOWN, intraday=.1), "morning", "unconfirmed"),
            (dict(DOWN, intraday=math.nan), "morning", "invalid_market"),
            (UP, "morning", "wait_pm"),
            (dict(UP, ma20=0, up_votes=2), "afternoon", "above_ma20"),
            (UP, "evening", "invalid_period"),
        ]:
            with self.subTest(market=market, session=session):
                self.assertEqual(select(market, session, [stock()], "", set()), ([], reason))

    def test_live_limits_and_identity(self):
        for invalid in (dict(code="300059"), dict(name="XD示例"), dict(name="*st示例"),
                        dict(name="金十数据整理"), dict(stage="market_risk"), dict(stage="ex_dividend"),
                        dict(flow5=0), dict(flow5=1e8), dict(ret5=0), dict(ret5=-10.01),
                        dict(move=-8), dict(move=8), dict(peers=9), dict(boards=[]),
                        dict(bounce=math.inf), dict(auction=-1), dict(strength=None)):
            with self.subTest(invalid=invalid):
                self.assertEqual(select(DOWN, "morning", [stock(**invalid)], "guarded", set()),
                                 ([], "no_match"))
        self.assertEqual(select(DOWN, "morning", [stock(ret5=-10)], "", set())[1], "selected")
        self.assertEqual(select(DOWN, "morning", [stock(), stock(news_ok=False)], "", set())[1],
                         "no_match")

    def test_priority_then_ledger_then_veto(self):
        rows = [stock("600006", emotion=200, stage="recent_recommendation"),
                stock("600005", evidence=2, news_ok=False),
                stock("600004", ret5=-3), stock("600003", auction=5001),
                stock("600002"), stock("600001")]
        before = copy.deepcopy(rows)
        recent = {"600006"}
        picks, reason = select(DOWN, "morning", rows, "", recent)
        self.assertEqual((reason, [r["code"] for r in picks]), ("selected", ["600004", "600003"]))
        self.assertEqual(rows, before)
        self.assertEqual(recent, {"600006"})
        # Lower code wins a tie, even with radically different future outcomes.
        tied = [dict(rows[-2], exit=10_000, ret=99), dict(rows[-1], exit=.01, ret=-99)]
        picks, _ = select(UP, "afternoon", tied, "broad", set())
        self.assertEqual([t["code"] for t in picks], ["600001", "600002"])

    def test_no_substitution_and_fail_closed_news(self):
        for verdict in (False, None, "False", "True"):
            first = stock(stage="negative_no_evidence", news_ok=verdict)
            if verdict is None:
                del first["news_ok"]
            result = select(dict(UP, ma20=0), "afternoon", [first, stock("600002")], "", set())
            self.assertEqual(result, ([], "withheld"))

    def test_rotation_only_when_original_pool_is_empty(self):
        lag = stock("600002", strength=-.5, breadth=15, move=3, impulse=3)
        picks, _ = select(DOWN, "morning", [lag], "broad", set())
        self.assertEqual([(p["branch"], p["weight"]) for p in picks], [("rotation", .025)])
        self.assertEqual(select(DOWN, "morning", [stock(), lag], "guarded", {"600001"}),
                         ([], "cooldown"))
        self.assertEqual(select(DOWN, "morning", [stock(news_ok=False), lag], "guarded", set()),
                         ([], "withheld"))
        for invalid in (dict(strength=-2), dict(move=3.001), dict(impulse=0), dict(bounce=.3)):
            self.assertEqual(select(DOWN, "morning", [dict(lag, **invalid)], "", set())[1], "no_match")

    def test_narrow_constraints_after_reserving(self):
        narrow = stock(breadth=50, bounce=.3, move=2.3)
        for defense in ("relative", "broad"):
            self.assertEqual(select(DOWN, "morning", [narrow], defense, set()), ([], "withheld"))
        self.assertEqual(select(DOWN, "morning", [dict(narrow, move=2.31)], "", set()),
                         ([], "withheld"))
        rows = [narrow, dict(narrow, code="600002", boards=["甲", "乙"]),
                dict(narrow, code="600003", boards="乙"), stock("600004")]
        picks, _ = select(DOWN, "morning", rows, "guarded", set())
        self.assertEqual([(p["code"], p["weight"]) for p in picks],
                         [("600001", .025), ("600003", .025)])

    def test_afternoon_branches_and_two_sizing_layers(self):
        market = dict(UP, market=2, ma20=0)
        rows = [stock(strength=3, impulse=-.1), stock("600002", strength=3)]
        for signal, want, branch in [(market, "600002", "trend"),
                                     (dict(market, prior5=-.1), "600001", "recovery")]:
            picks, reason = select(signal, "afternoon", rows, "relative", set())
            self.assertEqual(reason, "selected")
            self.assertEqual([(p["code"], p["branch"], p["weight"]) for p in picks],
                             [(want, branch, .0125)])
        picks, _ = select(dict(market, ma20=-1), "afternoon",
                          [stock(move=1.4), stock("600002")], "", set())
        self.assertEqual([p["weight"] for p in picks], [.0125, .025])

    def test_early_requires_all_votes_positive_gap_and_stronger_board(self):
        picks, _ = select(UP, "morning", [stock(), stock("600002")], "broad", set(), "early")
        self.assertEqual([(p["branch"], p["weight"]) for p in picks], [("early", .025)])
        for change in (dict(up_votes=2), dict(ma20=0)):
            self.assertEqual(select(dict(UP, **change), "morning", [stock()], "", set(), "early"),
                             ([], "wait_pm"))
        for change in (dict(move=0), dict(move=1.4), dict(strength=1), dict(bounce=.5),
                       dict(breadth=50), dict(impulse=0)):
            self.assertEqual(select(UP, "morning", [stock(**change)], "", set(), "early"),
                             ([], "no_match"))

    def test_confirmation_boundaries_and_no_rerouting(self):
        for gap in (-.01, 0, 2, 2.01):
            r = stock(move=gap, impulse=gap)
            confirmed = select(DOWN, "morning", [r], "", set(), "confirm")
            self.assertEqual(bool(confirmed[0]), 0 <= gap <= 2)
            self.assertEqual(select(DOWN, "afternoon", [r], "", set(), "confirm"),
                             select(DOWN, "afternoon", [r], "", set()))
        lag = stock("600002", strength=-1)
        self.assertEqual(select(DOWN, "morning", [stock(move=-1), lag], "", set(), "confirm"),
                         ([], "no_match"))
        self.assertEqual(select(DOWN, "morning", [dict(lag, move=2.1)], "", set(), "confirm"),
                         ([], "no_match"))


if __name__ == "__main__":
    unittest.main()
