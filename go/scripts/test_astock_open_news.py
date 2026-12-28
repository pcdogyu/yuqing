import unittest

import astock_open_news as opening


class OpenNewsTests(unittest.TestCase):
    start = "2026-08-10 15:00:00"
    first = "2026-08-11 09:27:00"
    later = "2026-08-11 09:45:00"

    def setUp(self):
        self.a = dict(id=71, title="甲公司预亏", summary="", tag_flags="",
                      publish_time="2026-08-10 14:55:00", captured_at="2026-08-10T07:00:00Z",
                      created_at="2026-08-11 09:26:50", updated_at="2026-08-11 09:26:59")
        self.row = dict(name="甲公司", code="600001", stage="negative_no_evidence")
        self.item = dict(self.row, hotspots=["银行"], sources=["板块"],
                         score_breakdown_json=[
                             dict(Label="负面新闻", Detail="负面新闻 2 条，情绪扣分 30", Score=-30),
                             dict(Label="个股证据", Detail="有效证据 0 条 / 总证据 0 条", Score=0)])
        self.history = dict(n=99, total=99, matches=[self.a], start=self.start, end=self.later)

    def screen(self, snapshot=None):
        return list(opening.classify({"600001": self.row}, self.history, snapshot,
                                    self.start, [self.first, self.later]))

    def test_cutoff_and_four_times(self):
        self.assertEqual(opening.known_at(self.a, self.start), self.a["updated_at"])
        self.assertEqual(self.screen()[0][3]["600001"][0], "material")
        for field in opening.FIELDS:
            with self.subTest(field=field):
                before = dict(self.a, **{field: ""})
                self.assertFalse(opening.known_at(before, self.start))
                self.history["matches"] = [dict(self.a, **{field: self.first})]
                early, late = self.screen()
                self.assertEqual(early[3], {})
                self.assertEqual(late[3]["600001"][0], "material")
        self.assertFalse(opening.known_at(dict(self.a, captured_at="2026-08-10T06:59:59Z"), self.start))
        self.assertFalse(opening.known_at(dict(self.a, publish_time="2026-08-10"), self.start))

    def test_complete_window(self):
        self.assertTrue(opening.complete_history(self.history, "2026-08-11", self.later))
        utc = dict(self.history, start="2026-08-10T07:00:00Z", end="2026-08-11T01:45:00Z")
        self.assertTrue(opening.complete_history(utc, "2026-08-11", self.later))
        self.assertEqual(opening.stamp(utc["start"]), self.start)
        for data in (None, dict(self.history, n=98), dict(self.history, total=0),
                     dict(self.history, end=self.first), dict(self.history, start="2026-08-10 15:01:00")):
            self.assertFalse(opening.complete_history(data, "2026-08-11", self.later))
        self.history["matches"].append(self.a)
        with self.assertRaises(ValueError):
            self.screen()

    def test_topic_and_version(self):
        topic = dict(Name="银行", MatchedItems=[self.a])
        self.history["matches"] = [dict(self.a, updated_at=self.first, title="甲公司被罚")]
        early, late = self.screen(dict(summary=dict(hotspots=[topic])))
        self.assertEqual(early[2], {})
        self.assertEqual(early[3], {})
        self.assertEqual(late[2], {"银行": {"600001"}})
        self.assertEqual(late[3]["600001"][0], "review")

    def test_issuer_boundaries(self):
        rows = {"600001": self.row}
        index = opening.issuer_index(rows)
        self.assertEqual(opening.associations(dict(title="1600001", tag_flags="1600001"), index, rows),
                         (set(), {"600001"}))
        self.assertEqual(opening.associations(dict(title="SH600001"), index, rows),
                         ({"600001"}, set()))
        self.history["matches"] = [dict(self.a, title="乙公司转亏，甲公司增长")]
        self.assertEqual(self.screen()[0][3]["600001"][0], "review")
        self.history["matches"] = [dict(self.a, title="银行板块走弱", summary="甲公司召开股东会")]
        self.assertEqual(self.screen()[0][3]["600001"][0], "none")

    def test_go_veto(self):
        def decide(row=None, item=None, risk="none", complete=True, topics=None):
            item = item or self.item
            return opening.decision(row or self.row, item, risk, complete,
                                    topics if topics is not None else {"银行": set()},
                                    opening.original_topic(item))
        self.assertEqual(decide(), "pass")
        self.assertEqual(decide(risk="material"), "material")
        self.assertEqual(decide(risk="review"), "review")
        self.assertEqual(decide(complete=False), "incomplete")
        self.assertEqual(decide(topics={}), "unverified_topic")
        self.assertEqual(decide(topics={"银行": {"600001"}}), "direct_evidence")
        self.assertEqual(decide(item=dict(self.item, hotspots=[])), "unknown_topic")
        self.assertEqual(decide(item=dict(self.item, hotspots=["银行", "证券"])), "unknown_topic")
        self.assertEqual(decide(item=dict(self.item, hotspots=[], matched_hotspot="银行")), "pass")
        self.assertEqual(decide(item=dict(self.item, sources=["新闻点名"])), "unresolved_evidence")
        self.assertEqual(decide(row=dict(self.row, stage="market_risk")), "original")
        self.item["score_breakdown_json"][1]["Detail"] = "有效证据 0 条 / 总证据 1 条"
        self.assertEqual(decide(), "unresolved_evidence")
        self.assertEqual(decide(row=dict(self.row, stage="ranking")), "unresolved_evidence")


if __name__ == "__main__":
    unittest.main()
