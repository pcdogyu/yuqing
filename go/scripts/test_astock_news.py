import unittest
from copy import deepcopy
from dataclasses import replace

import astock_news as news


class NewsTests(unittest.TestCase):
    def setUp(self):
        self.row = dict(date="2026-08-11", session="morning", asof="09:29:20",
                        entry="09:45", code="600001", name="甲公司", stage=news.VETO,
                        pool=1, bounce=1, news=0)
        self.info = dict(complete=True, risk="none", total=0, strong=0, expected=2,
                         actual=2, articles=6, matched=6, keywords=3, found_kw=3,
                         theme="金融", anchors=1)
        self.packet = dict(date="2026-08-11", session="morning", asof="2026-08-11 09:29:20",
                           entry="2026-08-11 09:45:00", start="2026-08-10 15:00:00",
                           end="2026-08-11 13:15:00", loaded=100, total=100, articles=[
                               dict(id=1, stocks=["600001"], title="甲公司由盈转亏", summary="",
                                    published="2026-08-10 20:00:00", captured="2026-08-10 20:03:00",
                                    known="2026-08-10 20:04:00")])

    def classify(self, title, summary=""):
        return news.classify_article("甲公司", "600001", dict(title=title, summary=summary))

    def test_material(self):
        for title in ("甲公司业绩预亏", "甲公司被立案调查", "600001：前三季净利同比减少56.88%",
                      "甲公司净利润-329万元", "甲公司控股股东拟减持", "甲公司净利润下降30%"):
            with self.subTest(title=title):
                self.assertEqual(self.classify(title), "material")

    def test_ambiguous_is_not_clearance(self):
        for title in ("甲公司否认被立案", "甲公司分行受到行政处罚", "甲公司上半年亏损收窄",
                      "乙公司转亏，甲公司业绩增长", "甲公司评级被调低", "甲公司跌停",
                      "大宗交易：甲公司折价0.73%", "甲公司净利润减少29%"):
            with self.subTest(title=title):
                self.assertEqual(self.classify(title), "review")
        self.assertEqual(self.classify("乙公司被立案", "甲公司参与调研"), "review")
        self.assertEqual(self.classify("甲公司上半年收入增长", "公布中报。净利润为501万元，"
                                       "同比下降94.78%。"), "review")
        self.assertEqual(self.classify("甲公司净利润增长20% 营业收入同比下降40%"), "none")

    def test_theme_is_not_an_issuer_event(self):
        self.assertEqual(self.classify("银行板块走弱", "甲公司完成回购"), "none")
        self.assertEqual(self.classify("季报公告", "16000012：净利润下降60%"), "none")
        self.assertEqual(self.classify("季报公告", "600001：净利润下降60%"), "material")

    def test_time_integrity(self):
        for field in ("known", "published", "captured"):
            packet = deepcopy(self.packet)
            packet["articles"][0][field] = packet["entry"]
            with self.subTest(field=field), self.assertRaises(ValueError):
                list(news.screen_window([self.row], packet))
        packet = deepcopy(self.packet)
        packet["articles"] *= 2
        with self.assertRaises(ValueError):
            list(news.screen_window([self.row], packet))

    def test_missing_or_partial_archive(self):
        packet = dict(self.packet, loaded=99)
        record, = news.screen_window([self.row], packet)
        self.assertFalse(record["complete"])
        self.assertEqual(record["risk"], "material")
        self.assertEqual(news.decide("count", self.row, record), "incomplete")
        with self.assertRaises(ValueError):
            list(news.screen_window([self.row], dict(packet, session="afternoon")))

    def test_all_stages_get_issuer_veto(self):
        for stage in [news.VETO, *news.ALLOWED]:
            for risk in ("material", "review"):
                for rule in ("issuer_only", "exact", "count", "confirmed"):
                    self.assertEqual(news.decide(rule, dict(self.row, stage=stage),
                                                 dict(self.info, risk=risk)), risk)

    def test_counterfactuals_and_data_gaps(self):
        self.assertEqual(news.decide("guard", self.row, self.info), "original")
        self.assertEqual(news.decide("confirmed", self.row, self.info), "pass")
        self.assertEqual(news.decide("confirmed", dict(self.row, bounce=0), self.info), "weak_peers")
        self.assertEqual(news.decide("issuer_only", dict(self.row, news=1), self.info),
                         "unresolved_evidence")
        for change in (dict(theme=""), dict(actual=1), dict(anchors=0, matched=2)):
            self.assertEqual(news.decide("count", self.row, dict(self.info, **change)),
                             "unverified_topic")
        self.assertEqual(news.decide("exact", self.row, dict(self.info, matched=4)), "partial_topic")
        self.assertEqual(news.decide("count", self.row, dict(self.info, matched=4)), "pass")
        for stage in ("fund_flow", "market_risk", "today_high_pct", "ex_dividend"):
            self.assertEqual(news.decide("issuer_only", dict(self.row, stage=stage), self.info),
                             "original")
        for total in (-1, 1):
            self.assertEqual(news.decide("issuer_only", self.row, dict(self.info, total=total)),
                             "unresolved_evidence")

    def test_rank_after_veto_and_independent_reservations(self):
        # An issuer rejection frees a place before the three morning slots are filled.
        key = "2026-08-11", "morning"
        signals = {key: dict(market=-.6, intraday=.5, up_votes=0, down_votes=2)}
        rows = [dict(self.row, code=f"{i:06d}", flow5=1000, ret5=-1, move=1,
                     flow10=0, boards="sector", strength=1, market=-.6, emotion=10-i, evidence=0,
                     impulse=0, sector=1, auction=1, day=100, prior=-100,
                     stage="ranking") for i in range(4)]
        def picks(rule):
            policy = replace(news.regime.SWITCH, name=rule)
            options = {key: [r for i, r in enumerate(rows) if news.decide(
                policy.name, r, dict(self.info, risk="material" if not i else "none")) == "pass"]}
            selected, _ = news.regime.select(signals, options, policy)
            return [r["code"] for r in selected]
        self.assertEqual(picks("guard"), ["000000", "000001", "000002"])
        self.assertEqual(picks("count"), ["000001", "000002", "000003"])
        history = {}
        selected, log = news.regime.select(
            signals, {key: rows}, news.regime.SWITCH, history=history,
            approve=lambda policy, row: row["code"] != "000000")
        self.assertEqual(log[0]["withheld"], 1)
        self.assertEqual([r["code"] for r in selected], ["000001", "000002"])
        self.assertEqual(set(history), {"000001", "000002"})


if __name__ == "__main__":
    unittest.main()
