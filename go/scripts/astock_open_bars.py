"""Convert private 15-minute OHLCV caches to a portable, offline price panel.

The provider labels bars by end time. Plain clock fields are first trades in
the interval starting at that time. signal_HH:MM is the close of the completed
interval ending then. The 09:30 open is an execution proxy, never an auction
quote or a feature available before the market opens.
"""

import argparse
import csv
import gzip
import io
import json
import math
import re
from datetime import date
from pathlib import Path


INDICES = ("sh000300", "sh000905", "sh000852")
ENTRY_BARS = {
    "09:30": "09:45", "09:45": "10:00", "10:00": "10:15", "10:15": "10:30",
    "13:00": "13:15", "13:15": "13:30", "13:30": "13:45", "13:45": "14:00",
}
SIGNALS = ("09:45", "13:15", "13:30")
FIELDS = ("prev", *ENTRY_BARS, "close", *("signal_" + t for t in SIGNALS))


def _price(bars, stamp, pos):
    row = bars.get(stamp)
    if not row or len(row) < 5 or row[4] is None or row[pos] is None:
        return None
    volume, value = float(row[4]), float(row[pos])
    if math.isfinite(volume) and volume > 0 and math.isfinite(value) and value > 0:
        return value
    return None


def day_prices(bars, previous):
    """Use the preceding exchange session, even when the stock did not trade."""
    return {
        "prev": _price(previous, "15:00", 3),
        **{key: _price(bars, stamp, 0) for key, stamp in ENTRY_BARS.items()},
        "close": _price(bars, "15:00", 3),
        **{"signal_" + stamp: _price(bars, stamp, 3) for stamp in SIGNALS},
    }


def _unique(items):
    result = dict(items)
    if len(result) != len(items):
        raise ValueError("duplicate date or timestamp in quote cache")
    return result


def _series(paths):
    series = {}
    for path in paths:
        if not path.is_file():
            continue
        with gzip.open(path, "rt", encoding="utf-8") as stream:
            history = json.load(stream, object_pairs_hook=_unique)
        for day, bars in history.items():
            if date.fromisoformat(day).isoformat() != day:
                raise ValueError(f"invalid trading date {day}")
            if day not in series:
                series[day] = bars
                continue
            for stamp, row in bars.items():
                if series[day].setdefault(stamp, row) != row:
                    raise ValueError(f"conflicting bars for {path.stem} {day} {stamp}")
    return series


def cache_rows(candidate, recent=None):
    """Yield (code, date, prices). The three index series define exchange dates."""
    root = Path(candidate)
    timing = root / "timing"
    folders = [root / "bars", timing / "peers"]
    extra = [Path(recent)] if recent is not None else []
    indices = {code: _series(d / (code + ".gz") for d in [timing, *extra]) for code in INDICES}
    if not all(indices.values()):
        raise ValueError("missing index history")
    calendar = sorted(set().union(*indices.values()))
    prior = dict(zip(calendar[1:], calendar))
    stocks = sorted({p.stem for d in folders + extra for p in d.glob("*.gz")
                     if re.fullmatch(r"[0-9]{6}", p.stem)})
    if not stocks:
        raise ValueError("no stock caches")
    for code in (*INDICES, *stocks):
        series = indices[code] if code in indices else _series(
            d / (code + ".gz") for d in folders + extra)
        for day in sorted(series):
            if day < calendar[0] or day > calendar[-1]:
                continue
            if day != calendar[0] and day not in prior:
                raise ValueError(f"missing exchange date {day} for {code}")
            yield code, day, day_prices(series[day], series.get(prior.get(day), {}))


def write_bars(path, rows):
    """Write a deterministic gzip archive without embedding source paths."""
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    count = 0
    with path.open("wb") as raw, gzip.GzipFile(
            filename="", fileobj=raw, mode="wb", compresslevel=5, mtime=0) as archive:
        with io.TextIOWrapper(archive, encoding="utf-8", newline="") as stream:
            writer = csv.writer(stream)
            writer.writerow(("code", "date", *FIELDS))
            for code, day, prices in rows:
                writer.writerow((code, day, *(prices[field] for field in FIELDS)))
                count += 1
    return count


def load_bars(path, codes=None):
    """Load {(code, ISO date): {field: float or None}}, preserving leading zeros."""
    result = {}
    with gzip.open(path, "rt", encoding="utf-8-sig", newline="") as stream:
        reader = csv.reader(stream)
        if next(reader, None) != ["code", "date", *FIELDS]:
            raise ValueError("invalid price panel header")
        for code, day, *row in reader:
            if codes is not None and code not in codes and code not in INDICES:
                continue
            if code not in INDICES and not re.fullmatch(r"[0-9]{6}", code):
                raise ValueError(f"invalid stock code {code}")
            if len(row) != len(FIELDS) or date.fromisoformat(day).isoformat() != day or (code, day) in result:
                raise ValueError(f"invalid or duplicate quote {code} {day}")
            prices = {k: float(v) if v else None for k, v in zip(FIELDS, row)}
            if any(v is not None and (not math.isfinite(v) or v <= 0) for v in prices.values()):
                raise ValueError(f"invalid price {code} {day}")
            result[code, day] = prices
    return result


def timing_quotes(bars, codes=None):
    """Map to astock_timing signal fields, retaining the three indices."""
    quotes = {}
    fields = {"open": "09:30", "close": "close", **{t: "signal_" + t for t in SIGNALS}}
    for (code, day), prices in bars.items():
        if codes is not None and code not in codes and code not in INDICES:
            continue
        quotes.setdefault(day, {})[code] = {
            key: prices[field] for key, field in fields.items() if prices[field] is not None
        }
    return quotes


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("candidate", type=Path, help="root with bars/, timing/ and timing/peers/")
    parser.add_argument("output", type=Path, help="destination bars.csv.gz")
    parser.add_argument("--recent", type=Path, help="optional additional OHLCV caches")
    args = parser.parse_args()
    count = write_bars(args.output, cache_rows(args.candidate, args.recent))
    print(f"{count} code/date rows written to {args.output}")


if __name__ == "__main__":
    main()
