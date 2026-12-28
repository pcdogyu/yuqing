"""Replay recorded morning and afternoon candidate pools. See docs/astock-replay.md."""

import argparse
import csv
import math
from collections import defaultdict
from datetime import date
from pathlib import Path
from statistics import mean, median


SESSIONS = {"morning": 3, "afternoon": 2}
RULES = (
    "news", "sector_auction", "large_flow", "moderate_news", "moderate_sector",
    "pullback", "pullback_turn", "sector_recovery", "quiet_sector", "moderate_momentum",
)
PULLBACK_VARIANTS = (
    "pullback_uncapped", "positive_pullback", "pullback_no_range", "pullback_no_trend",
    "pullback_no_heat", "pullback_no_evidence", "pullback_no_depth", "pullback_no_auction",
)
EXPLORATORY = (
    "intraday", "restart", "dip", "softflow", "breadth", "breadth_dip",
    "breadth_restart", "prior_dip", "normal_auction", "neutral_flow",
    *PULLBACK_VARIANTS,
)
NUMBERS = (
    "day prior pool official news sector evidence negative emotion auction flow5 flow10 "
    "ret1 ret5 gap move impulse prev price delayed close exit"
).split()


def read_panel(path, through, preserve_vetoes=False):
    windows = defaultdict(list)
    seen = set()
    sessions = {}
    with path.open(encoding="utf-8-sig", newline="") as stream:
        for row in csv.DictReader(stream):
            key = row["date"], row["session"]
            if row["date"] > through:
                continue
            identity = (*key, row["code"])
            if identity in seen or key[1] not in SESSIONS or not row["code"].isdigit():
                raise ValueError(f"invalid or duplicate stock {identity}")
            seen.add(identity)
            if row["asof"] >= row["entry"] or row["exitdate"] <= row["date"]:
                raise ValueError(f"invalid timing {identity}")
            for field in NUMBERS:
                row[field] = float(row[field]) if row[field] else None
                if row[field] is not None and not math.isfinite(row[field]):
                    raise ValueError(f"invalid {field} for {identity}")
            timing = row["entry"], row["day"], row["exitdate"]
            if sessions.setdefault(key, timing) != timing:
                raise ValueError(f"inconsistent window {key}")
            if preserve_vetoes and row["stage"] not in ("selected", "ranking", "recent_recommendation"):
                row["pool"] = 0
            windows[key].append(row)
    for rows in windows.values():
        moves = [r["move"] for r in rows if eligible(r) and r["flow5"] is not None
                 and r["flow5"] < 100_000_000]
        breadth = median(moves) if len(moves) >= 10 else None
        for r in rows:
            r["pool_median"] = breadth
    return windows


def eligible(r):
    # Dynamic rejection stages and final scores depend on the historical choices.
    # Only the recorded corporate-action veto is carried over.
    if not r["pool"] or "ST" in r["name"].upper() or r["stage"] == "ex_dividend":
        return False
    if r["ret5"] is None or r["move"] is None or not -8 < r["move"] < 8:
        return False
    if r["flow5"] is not None and r["flow10"] is not None and r["flow5"] < 0 and r["flow10"] < 0:
        return False
    return True


def priority(rule, r):
    """Higher tuples win. Only use inputs known by the end of the signal bar."""
    if not eligible(r):
        return None
    heat, evidence, amount = r["emotion"], r["evidence"], r["auction"]
    flow, trend, move, impulse = r["flow5"], r["ret5"], r["move"], r["impulse"]
    sector = r["sector"]
    moderate = flow is not None and flow < 100_000_000
    if rule == "pullback" or rule in PULLBACK_VARIANTS:
        # Change one component of the original rule and rerun the entire history.
        if flow is None or (rule != "pullback_uncapped" and not moderate):
            return None
        if rule == "positive_pullback" and flow <= 0:
            return None
        if rule not in ("pullback_no_range", "pullback_no_trend") and not -10 <= trend < 0:
            return None
        return (
            0 if rule == "pullback_no_heat" else heat,
            0 if rule == "pullback_no_evidence" else evidence,
            0 if rule in ("pullback_no_depth", "pullback_no_trend") else -trend,
            0 if rule == "pullback_no_auction" else amount,
        )
    if rule in EXPLORATORY:
        return exploratory_priority(rule, r) if moderate else None
    if rule == "news" and r["news"] and evidence > 0:
        return heat, evidence, amount
    if rule == "sector_auction" and sector and amount > 0:
        return amount, heat
    if rule == "large_flow" and flow is not None and flow >= 100_000_000:
        return heat, evidence, flow
    if rule == "moderate_news" and moderate and r["news"] and evidence > 0:
        return heat, evidence, amount
    if rule == "moderate_sector" and moderate and sector:
        return heat, evidence, amount
    if (rule == "pullback_turn" and moderate and trend is not None and -10 <= trend < 0
            and 0 < move <= 3 and impulse is not None and impulse > 0):
        return heat, evidence, impulse, amount
    if (rule == "sector_recovery" and sector and r["gap"] is not None
            and -3 <= r["gap"] < 0 and 0 < move <= 3):
        return heat, amount, move
    if (rule == "quiet_sector" and sector and moderate and trend is not None
            and abs(trend) <= 5 and abs(move) <= 2 and r["ret1"] is not None):
        return heat, -abs(r["ret1"]), amount
    if (rule == "moderate_momentum" and moderate and trend is not None
            and 0 < trend <= 10 and 0 < move <= 3):
        return heat, evidence, amount
    return None


def exploratory_priority(rule, r):
    """Second pass. Do not pool these with the initial training competition."""
    heat, amount, flow = r["emotion"], r["auction"], r["flow5"]
    gap, impulse, prev, move = r["gap"], r["impulse"], r["ret1"], r["move"]
    if gap is None or impulse is None or prev is None or not -5 <= prev <= 2:
        return None
    morning = r["session"] == "morning"
    rebound = (1 < move <= 4 and impulse > 0) if morning else (-2 < move <= 0 and impulse >= 0)
    center = r["pool_median"]
    broad = center is not None and (center > .5 if morning else -.5 < center <= 0)
    if rule == "intraday" and rebound:
        return -abs(gap), heat
    if rule == "restart" and rebound and flow > 0:
        return -prev, heat
    if rule == "dip" and -10 <= r["ret5"] < 0 and flow > 0 and gap >= -2:
        return -prev, heat
    if rule == "softflow" and 0 < flow < 30_000_000 and 0 < move <= 3:
        return -abs(gap), heat
    if rule == "breadth" and broad:
        return -abs(gap), heat
    if rule == "breadth_dip" and broad and -10 <= r["ret5"] < 0:
        return heat, -prev
    if rule == "breadth_restart" and broad and impulse > 0:
        return heat, -prev
    if rule == "prior_dip" and prev <= -2 and move > 0:
        return heat, impulse
    if rule == "normal_auction" and 0 < amount < 10_000_000 and gap >= -1 and impulse > 0:
        return heat, -prev
    if (rule == "neutral_flow" and flow > 0 and r["flow10"] is not None
            and abs(r["flow10"]) < 100_000_000 and -5 <= r["ret5"] < 5):
        return -prev, heat
    return None


def select(windows, rule, cooldown=90):
    """Each scenario owns its history, including reservations that fail to fill."""
    last = {}
    for key in sorted(windows, key=lambda k: (k[0], k[1] != "morning")):
        rows = windows[key]
        if rule == "locked":
            yield from (r for r in rows if r["official"])
            continue
        ranked = []
        for r in rows:
            if r["day"] - last.get(r["code"], r["prior"]) <= cooldown:
                continue
            score = priority(rule, r)
            if score is not None:
                ranked.append((score, r))
        ranked.sort(key=lambda item: (item[0], -int(item[1]["code"])), reverse=True)
        for _, r in ranked[:SESSIONS[key[1]]]:
            last[r["code"]] = r["day"]
            yield r


def settle(r, cost, delayed=False):
    """The fill and the T+1 data are inspected only after reserving a slot."""
    price = r["delayed" if delayed else "price"]
    limit = 4.8 if "ST" in r["name"].upper() else (
        19.8 if r["code"].startswith(("300", "301", "688")) else 9.8)
    if not price or not r["prev"]:
        return "no_entry", None
    if 100 * (price / r["prev"] - 1) >= limit:
        return "limit_up", None
    if not r["exit"] or not r["close"]:
        return "no_exit", None
    blocked = 100 * (r["exit"] / r["close"] - 1) <= -limit
    return ("limit_down" if blocked else "ok"), round(100 * (r["exit"] / price - 1) - cost, 10)


def summarize(rows, costs, delayed=False):
    daily = defaultdict(list)
    returns = []
    blocked = 0
    for r in rows:
        status, value = settle(r, costs, delayed)
        if value is None:
            continue
        blocked += status == "limit_down"
        returns.append(value)
        daily[r["date"]].append(value)
    metrics = dict(signals=len(rows), trades=len(returns), days=len(daily), limit_down=blocked)
    if returns:
        metrics.update(
            win=100 * sum(v > 0 for v in returns) / len(returns),
            avg=mean(returns), median=median(returns),
            daily_avg=mean(mean(v) for v in daily.values()),
            worst_day=min(mean(v) for v in daily.values()),
        )
    return metrics


def replay(windows, train_end, test_start, cost, cooldown=90):
    if train_end >= test_start:
        raise ValueError("training and test dates overlap")
    if any(r["date"] <= train_end and r["exitdate"] >= test_start
           for rows in windows.values() for r in rows):
        raise ValueError("training returns overlap the test period")
    # Keep the history running during the gap. Never tune from the test leader.
    picks = {rule: list(select(windows, rule, cooldown))
             for rule in ("locked", *RULES, *EXPLORATORY)}
    train = {}
    for rule, rows in picks.items():
        train[rule] = summarize([r for r in rows if r["date"] <= train_end], cost)
    base = train["locked"]
    if not base["trades"]:
        raise ValueError("no settled locked trades in training")
    eligible_rules = [
        k for k in RULES if train[k]["trades"] >= 80 and train[k]["days"] >= 30
        and train[k]["win"] > base["win"] and train[k]["avg"] > max(0, base["avg"])
        and train[k]["daily_avg"] > 0
    ]
    winner = max(eligible_rules, key=lambda k: (train[k]["daily_avg"], train[k]["win"]), default=None)
    report = []
    for rule, rows in picks.items():
        test = [r for r in rows if r["date"] >= test_start]
        for period, metrics in (
            ("train", train[rule]), ("test", summarize(test, cost)),
            ("test_delay", summarize(test, cost, True)),
            ("test_double_cost", summarize(test, cost * 2)), ("all", summarize(rows, cost)),
        ):
            report.append(dict(rule=rule, period=period, exploratory=int(rule in EXPLORATORY),
                               train_winner=int(rule == winner), **metrics))
    return picks, report, winner


def write_csv(path, rows):
    columns = list(dict.fromkeys(key for row in rows for key in row))
    with path.open("w", encoding="utf-8-sig", newline="") as stream:
        writer = csv.DictWriter(stream, fieldnames=columns)
        writer.writeheader()
        writer.writerows(rows)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("panel", type=Path)
    parser.add_argument("destination", type=Path)
    parser.add_argument("--train-end", type=date.fromisoformat, required=True)
    parser.add_argument("--test-start", type=date.fromisoformat, required=True)
    parser.add_argument("--through", type=date.fromisoformat, required=True)
    parser.add_argument("--cost", type=float, default=0.20, help="Round-trip percentage points")
    parser.add_argument("--cooldown", type=int, default=90)
    parser.add_argument("--preserve-vetoes", action="store_true",
                        help="Retain recorded preopen vetoes, except ranking and cooldown.")
    args = parser.parse_args()
    if (not math.isfinite(args.cost) or args.cost < 0 or args.cooldown < 0
            or args.test_start > args.through):
        parser.error("check dates, cost and cooldown")
    windows = read_panel(args.panel, str(args.through), args.preserve_vetoes)
    picks, report, winner = replay(windows, str(args.train_end), str(args.test_start), args.cost, args.cooldown)
    args.destination.mkdir(parents=True, exist_ok=True)
    write_csv(args.destination / "metrics.csv", report)
    ledger = []
    for rule, rows in picks.items():
        for row in rows:
            status, net = settle(row, args.cost)
            ledger.append(dict(rule=rule, status=status, net=net, **row))
    write_csv(args.destination / "trades.csv", ledger)
    print(f"Training selection: {winner or 'none'}")


if __name__ == "__main__":
    main()
