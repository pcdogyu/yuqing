import gzip
import json
import tempfile
import unittest
from pathlib import Path

import astock_open_bars as prices


def candle(start, finish, volume=1):
    return [start, max(start, finish), min(start, finish), finish, volume]


def cache(folder, code, data):
    folder.mkdir(exist_ok=True, parents=True)
    (folder / (code + ".gz")).write_bytes(gzip.compress(json.dumps(data).encode()))


class OpenBarsTests(unittest.TestCase):
    def test_entry_price_and_signal_are_different_bars(self):
        bars = {
            "09:45": candle(10, 11), "10:00": candle(12, 13),
            "10:15": candle(14, 15), "10:30": candle(16, 17),
            "13:15": candle(18, 19), "13:30": candle(20, 21),
            "13:45": candle(22, 23), "14:00": candle(24, 25),
            "15:00": candle(26, 27),
        }
        row = prices.day_prices(bars, {"15:00": candle(8, 9)})
        self.assertEqual(row, {
            "prev": 9, "09:30": 10, "09:45": 12, "10:00": 14, "10:15": 16,
            "13:00": 18, "13:15": 20, "13:30": 22, "13:45": 24, "close": 27,
            "signal_09:45": 11, "signal_13:15": 19, "signal_13:30": 21,
        })
        rows = {("000001", "2026-12-25"): row, ("sh000300", "2026-12-25"): row}
        quotes = prices.timing_quotes(rows, {"000001"})["2026-12-25"]
        self.assertEqual(quotes["000001"], {
            "open": 10, "09:45": 11, "13:15": 19, "13:30": 21, "close": 27,
        })
        self.assertEqual(quotes["000001"], quotes["sh000300"])

    def test_no_substitution_for_untraded_or_missing_intervals(self):
        row = prices.day_prices({
            "09:45": candle(100, 110, 0), "10:00": candle(102, 103),
            "13:15": candle(99, 100), "13:30": candle(0, 103),
            "15:00": candle(99, float("nan")),
        }, {})
        for field in ("prev", "09:30", "signal_09:45", "13:15", "13:30", "close"):
            self.assertIsNone(row[field])
        self.assertEqual(row["signal_13:15"], 100)
        self.assertEqual(row["09:45"], 102)
        quote = prices.timing_quotes({("000001", "2026-12-25"): row})["2026-12-25"]["000001"]
        self.assertNotIn("open", quote)
        self.assertNotIn("close", quote)

    def test_calendar_merge_and_portable_roundtrip(self):
        thu, fri, mon = "2026-12-24", "2026-12-25", "2026-12-28"
        recent = {mon: {"15:00": candle(14, 15)}}
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for code in prices.INDICES:
                cache(root / "timing", code, {thu: {"15:00": candle(9, 10)}, fri: {"15:00": candle(10, 11)}})
                cache(root / "new", code, recent)
            cache(root / "bars", "000001", {fri: {"15:00": candle(11, 12)}})
            cache(root / "timing/peers", "000001", {fri: {"09:45": candle(10, 11)}})
            cache(root / "timing/peers", "000002", {thu: {"15:00": candle(8, 9)}})
            for code in ("000001", "000002"):
                cache(root / "new", code, recent)
            path = root / "bars.csv.gz"
            self.assertEqual(prices.write_bars(path, prices.cache_rows(root, root / "new")), 13)
            bars = prices.load_bars(path)
            self.assertEqual(bars["000001", fri]["09:30"], 10)
            self.assertEqual(bars["000001", mon]["prev"], 12)
            self.assertIsNone(bars["000002", mon]["prev"])  # Friday suspension
            filtered = prices.load_bars(path, {"000002"})
            self.assertIn(("sh000300", mon), filtered)
            self.assertNotIn(("000001", mon), filtered)
            cache(root / "new", "000001", {fri: {"15:00": candle(11, 20)}})
            with self.assertRaisesRegex(ValueError, "conflicting"):
                list(prices.cache_rows(root, root / "new"))

    def test_reject_duplicates_and_invalid_prices(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "bars.csv.gz"
            row = ("000001", "2026-12-25", prices.day_prices({}, {}))
            prices.write_bars(path, [row, row])
            with self.assertRaisesRegex(ValueError, "duplicate"):
                prices.load_bars(path)
            row[2]["close"] = float("inf")
            prices.write_bars(path, [row])
            with self.assertRaisesRegex(ValueError, "invalid price"):
                prices.load_bars(path)


if __name__ == "__main__":
    unittest.main()
