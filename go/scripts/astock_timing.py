"""Replay market and peer filters on the positive-flow pullback universe."""

import argparse
import csv
import math
from collections import defaultdict
from datetime import date
from itertools import product
from pathlib import Path
from statistics import mean, median

import astock_replay as base


INDICES = ("sh000300", "sh000905", "sh000852")
ENTRY_TIMES = {"morning": {"09:45"}, "afternoon": {"13:15", "13:30"}}
MARKET = ("off", "up", "rebound", "ma5", "ma20", "calm", "recovery", "confirmed")
SECTOR = ("off", "known", "positive", "relative", "leader", "turn")
# Keep all post-hoc comparisons separate from the first 48 configurations.
EXTRA = {
    "move_lt_intraday": lambda r: r["market"] < r["intraday"],
    "weak_board": lambda r: r["strength"] <= 0,
    "market_under1": lambda r: r["market"] < 1,
    "board_under2": lambda r: r["strength"] < 2,
    "no_chase": lambda r: r["move"] <= 3,
    "lag_board": lambda r: r["move"] <= r["strength"],
    "lag_index": lambda r: r["move"] <= r["market"],
    "gap_nonpositive": lambda r: r["gap"] is not None and r["gap"] <= 0,
    "no_spike": lambda r: r["move"] <= r["strength"] + 1,
}
MIN_PEERS = 10
RULE = "positive_pullback"


def load_inputs(directory):
    members = defaultdict(list)
    seen = set()
    with (directory / "members.csv").open(encoding="utf-8-sig", newline="") as f:
        for row in csv.DictReader(f):
            code, sector = row["code"], row["sector"]
            when = date.fromisoformat(row["known_date"]).isoformat()
            if not sector or len(code) != 6 or not code.isdigit() or (code, sector) in seen:
                raise ValueError(f"invalid or duplicate membership {code} {sector}")
            seen.add((code, sector))
            members[sector].append((when, code))
    quotes = defaultdict(dict)
    with (directory / "quotes.csv").open(encoding="utf-8-sig", newline="") as f:
        for row in csv.DictReader(f):
            day = date.fromisoformat(row.pop("date")).isoformat()
            code = row.pop("code")
            values = {k: float(v) for k, v in row.items() if v}
            if code in quotes[day] or any(not math.isfinite(v) or v <= 0 for v in values.values()):
                raise ValueError(f"invalid or duplicate quote {day} {code}")
            quotes[day][code] = values
    return members, quotes


def change(now, before):
    return 100 * (now / before - 1)


def index_signal(history, current, time):
    """history contains trading dates strictly before the signal, latest last."""
    if len(history) < 20:
        raise ValueError("need 20 prior trading days")
    by_index = []
    for code in INDICES:
        if (not all(q.get(code, {}).get("close") for q in history[-20:])
                or not current.get(code, {}).get(time) or not current[code].get("open")):
            raise ValueError(f"missing index data for {code} at {time}")
        prices = [q[code]["close"] for q in history[-20:]]
        value = current[code][time]
        by_index.append((change(value, prices[-1]), change(value, current[code]["open"]),
                         change(value, mean(prices[-5:])), change(value, mean(prices)),
                         change(prices[-1], prices[-6])))
    return dict(zip(("market", "intraday", "ma5", "ma20", "prior5"), map(median, zip(*by_index))))


def market_ok(mode, x):
    if mode == "off":
        return True
    up, rebound = x["market"] > 0, x["intraday"] > 0
    calm = x["market"] > -0.5 and x["prior5"] > -3
    return {"up": up, "rebound": rebound, "ma5": x["ma5"] > 0, "ma20": x["ma20"] > 0,
            "calm": calm, "recovery": calm and rebound, "confirmed": up and rebound,
            "repair": x["market"] < 0 and rebound}[mode]


def active_peers(members, day):
    # Union overlapping boards, so a peer contributes at most one vote.
    sectors = defaultdict(list)
    for name, items in members.items():
        codes = frozenset(code for when, code in items if when < day)
        for code in codes:
            sectors[code].append((name, codes))
    return sectors


def sector_signal(code, groups, previous, current, time):
    related = groups.get(code, [])
    peers = set().union(*(s for _, s in related)) - {code}
    moves, rebounds = [], []
    for peer in peers:
        today = current.get(peer, {})
        close = previous.get(peer, {}).get("close")
        if close and time in today and "open" in today:
            moves.append(change(today[time], close))
            rebounds.append(change(today[time], today["open"]))
    result = dict(boards="|".join(sorted(name for name, _ in related)), peers=len(moves),
                  strength=None, breadth=None, bounce=None)
    if len(moves) >= MIN_PEERS:
        result.update(strength=median(moves), breadth=100 * sum(m > 0 for m in moves) / len(moves),
                      bounce=median(rebounds))
    return result


def sector_ok(mode, x):
    if mode == "off":
        return True
    if x["strength"] is None:
        return False
    positive = x["breadth"] > 50
    relative = x["strength"] > x["market"]
    return {"known": True, "positive": positive, "relative": relative,
            "leader": positive and relative, "turn": x["bounce"] > 0 and relative}[mode]


def original_candidate(row):
    return base.priority(RULE, row) is not None


def features(windows, members, quotes, *, universe=original_candidate):
    """Compute point-in-time signals for the original pool or a supplied prefilter."""
    calendar = sorted(d for d, q in quotes.items() if any(c in q for c in INDICES))
    signals, options = {}, {}
    last_day, last_exit = None, None
    for key in sorted(windows, key=lambda k: (k[0], k[1] != "morning")):
        day, session = key
        rows = windows[key]
        time = rows[0]["entry"]
        if time not in ENTRY_TIMES[session]:
            raise ValueError(f"invalid signal time {key} {time}")
        if day != last_day:
            pos = calendar.index(day)
            if pos < 20 or (last_exit and last_exit != day):
                raise ValueError(f"missing trading history before {day}")
            if last_day and calendar[pos - 1] != last_day:
                raise ValueError(f"index calendar mismatch before {day}")
            history = [quotes[d] for d in calendar[pos-20:pos]]
            groups = active_peers(members, day)
            last_day, last_exit = day, rows[0]["exitdate"]
        if any(r["exitdate"] != last_exit or not r["asof"] or r["asof"] >= time for r in rows):
            raise ValueError(f"inconsistent point in time {key}")
        market = index_signal(history, quotes[day], time)
        signals[key] = market
        options[key] = []
        for r in rows:
            if not universe(r):
                continue
            sector = sector_signal(r["code"], groups, history[-1], quotes[day], time)
            options[key].append(dict(r, **market, **sector))
    return signals, options


def scenario(signals, options, market, sector, cooldown=90, extra=None):
    # Filter before ranking and reserving slots. Paused windows consume no cooldown.
    pool = {key: [r for r in rows if sector_ok(sector, r) and (not extra or EXTRA[extra](r))]
            if market_ok(market, signals[key]) else []
            for key, rows in options.items()}
    picks = list(base.select(pool, RULE, cooldown))
    counts = defaultdict(int)
    for row in picks:
        counts[row["date"], row["session"]] += 1
    log = []
    for key, rows in pool.items():
        n = counts[key]
        if n:
            reason = "selected"
        elif not market_ok(market, signals[key]):
            reason = "market"
        elif not options[key]:
            reason = "no_candidate"
        else:
            reason = "cooldown" if rows else "filter"
        log.append(dict(date=key[0], session=key[1], reason=reason, candidates=len(options[key]),
                        passed=len(rows), selected=n, **signals[key]))
    return picks, log


def run(windows, members, quotes, cost, cooldown=90):
    signals, options = features(windows, members, quotes)
    months = sorted({d[:7] for d, _ in windows})
    metrics, ledger, audit = [], [], []
    configs = [(m, s, None) for m, s in product((*MARKET, "repair"), SECTOR)]
    configs.extend(("rebound", "relative", extra) for extra in EXTRA)
    for market, sector, extra in configs:
        rule = f"{market}+{sector}" + (f"+{extra}" if extra else "")
        picks, log = scenario(signals, options, market, sector, cooldown, extra)
        audit.extend(dict(rule=rule, **r) for r in log)
        for r in picks:
            status, net = base.settle(r, cost)
            ledger.append(dict(rule=rule, status=status, net=net, **r))
        for period in ["all", "delay", "double_cost", *months]:
            month = period if period in months else ""
            rows = [r for r in picks if r["date"].startswith(month)]
            dates = {d for d, _ in windows if d.startswith(month)}
            summary = base.summarize(rows, cost * (2 if period == "double_cost" else 1), period == "delay")
            idle = len(dates) - len({r["date"] for r in rows})
            metrics.append(dict(rule=rule, period=period, exploratory=int(bool(extra) or market == "repair"),
                                trading_days=len(dates), idle_days=idle, **summary))
    return metrics, ledger, audit


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("dataset", type=Path, help="Directory with panel.csv, members.csv and quotes.csv")
    parser.add_argument("output", type=Path)
    parser.add_argument("--through", type=date.fromisoformat, required=True)
    parser.add_argument("--cost", type=float, default=.20)
    parser.add_argument("--cooldown", type=int, default=90)
    parser.add_argument("--preserve-vetoes", action="store_true")
    args = parser.parse_args()
    if not math.isfinite(args.cost) or args.cost < 0 or args.cooldown < 0:
        parser.error("invalid cost or cooldown")
    windows = base.read_panel(args.dataset / "panel.csv", str(args.through), args.preserve_vetoes)
    if not windows:
        parser.error("no candidate records")
    members, quotes = load_inputs(args.dataset)
    metrics, ledger, audit = run(windows, members, quotes, args.cost, args.cooldown)
    args.output.mkdir(parents=True, exist_ok=True)
    base.write_csv(args.output / "metrics.csv", metrics)
    base.write_csv(args.output / "trades.csv", ledger)
    base.write_csv(args.output / "windows.csv", audit)


if __name__ == "__main__":
    main()
