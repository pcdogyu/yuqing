"""Offline regime-switching research for A shares. See docs/astock-regime.md."""

import argparse
import math
from collections import Counter, defaultdict
from dataclasses import dataclass
from datetime import date
from itertools import product
from pathlib import Path

import astock_replay as base
import astock_timing as timing


@dataclass(frozen=True)
class Policy:
    name: str
    style: str = "pullback"
    board: str = "repair_broad"
    confirmation: str = "pm"
    same_indices: bool = False
    reject_risk: bool = True
    sector_limit: int = 3
    round_id: int = 3


SWITCH = Policy("switch")
LAG = Policy("switch_lag", style="pull_lag")


def policies():
    """Include comparison rules, even if they produced few or no trades."""
    styles = ("pullback", "pull_lag", "pull_turn", "pull_lead",
              "trend", "trend_lag", "trend_lead", "firm")
    boards = ("strong", "broad", "repair_strong", "repair_broad")
    for style, board, cap in product(styles, boards, (1, 3)):
        yield Policy(f"{style}_{board}_{cap}", style, board, "any", True, False, cap, 1)
    for cap in (1, 3):
        yield Policy(f"down_{cap}", "down", "strong", "any", True, False, cap, 1)
    for gate, style, board in product(("ma5", "pm", "pm_ma5"), styles[:3], boards[2:]):
        yield Policy(f"{gate}_{style}_{board}", style, board, gate, True, False, 3, 2)
    for style in styles[:2]:
        yield Policy(f"same_{style}", style, same_indices=True)
        yield Policy(f"unrestricted_{style}", style, reject_risk=False)
    yield SWITCH
    yield LAG


def universe(r):
    return (base.eligible(r) and r["flow5"] is not None and 0 < r["flow5"] < 100_000_000
            and -10 <= r["ret5"] <= 10)


def prepare(windows, members, quotes):
    signals, options = timing.features(windows, members, quotes, universe=universe)
    dates = sorted(d for d, q in quotes.items() if any(c in q for c in timing.INDICES))
    for key, x in signals.items():
        day = key[0]
        today = quotes[day]
        prev = quotes[dates[dates.index(day) - 1]]
        stamp = windows[key][0]["entry"]
        up = down = 0
        for code in timing.INDICES:
            opened, now, close = today[code]["open"], today[code][stamp], prev[code]["close"]
            up += now > max(opened, close)
            down += opened < now < close
        x.update(up_votes=up, down_votes=down, entry=stamp)
    return signals, options


def classify(x, session, policy):
    """The state depends on currently observable quotes, never the trade outcome."""
    if x["market"] <= -2 or x["intraday"] <= 0:
        return "pause", "weak"
    if x["up_votes"] >= 2:
        if policy.style == "down":
            return "pause", "up_disabled"
        if policy.confirmation in ("pm", "pm_ma5") and session != "afternoon":
            return "pause", "wait_pm"
        if policy.board.startswith("repair_") and x["ma20"] >= 0:
            return "pause", "above_ma20"
        if policy.confirmation in ("ma5", "pm_ma5") and x["ma5"] <= 0:
            return "pause", "below_ma5"
        return "up", ""
    repairing = x["down_votes"] >= 2 if policy.same_indices else x["market"] < 0
    if repairing and x["intraday"] > .10:
        return "down", ""
    return "pause", "unconfirmed"


def rank(r, state, policy):
    if state == "pause" or not universe(r) or r["strength"] is None:
        return None
    if policy.reject_risk and r["stage"] == "market_risk":
        return None
    if state == "down":
        if policy.board == "rotation":
            if not (-2 < r["strength"] <= r["market"] and r["bounce"] > r["intraday"]
                    and r["market"] < r["move"] <= 3 and r["impulse"] is not None
                    and r["impulse"] > 0):
                return None
        elif r["strength"] <= r["market"]:
            return None
        return base.priority(timing.RULE, r)
    if policy.board.endswith("strong"):
        if r["strength"] <= r["market"]:
            return None
    elif r["breadth"] <= 50:
        return None
    move, trend, peer = r["move"], r["ret5"], r["strength"]
    filters = {
        "pullback": trend < 0,
        "pull_lag": trend < 0 and move <= peer,
        "pull_turn": trend < 0 and 0 < move <= 3,
        "pull_lead": trend < 0 and move > peer,
        "trend": trend > 0 and 0 < move <= 3,
        "trend_lag": trend > 0 and move <= peer,
        "trend_lead": trend > 0 and move > peer,
        "firm": move > 0 and r["impulse"] is not None and r["impulse"] > 0,
    }
    if not filters[policy.style]:
        return None
    if policy.style.startswith("pull"):
        return base.priority(timing.RULE, r)
    return r["emotion"], r["evidence"], trend, r["auction"]


def select(signals, options, policy, cooldown=90, *, history=None, approve=None, slot_cap=None):
    """Reserve in time order. Pass a shared history for consecutive walk-forward slices."""
    # One reservation history across both states, sessions and calendar months.
    last = {} if history is None else history
    picks, log = [], []
    for key in sorted(signals, key=lambda k: (k[0], k[1] != "morning")):
        day, session = key
        signal = signals[key]
        state, reason = classify(signal, session, policy)
        ranked = []
        if state != "pause":
            for r in options[key]:
                score = rank(r, state, policy)
                if score is not None:
                    ranked.append((score, r))
        ranked.sort(key=lambda item: (item[0], -int(item[1]["code"])), reverse=True)
        capacity = base.SESSIONS[session]
        if slot_cap is not None:
            if type(slot_cap) is not int or slot_cap < 1:
                raise ValueError("slot cap must be a positive integer")
            capacity = min(capacity, slot_cap)
        count, withheld, used = 0, 0, Counter()
        for _, r in ranked:
            code = r["code"]
            if r["day"] - last.get(code, r["prior"]) <= cooldown:
                continue
            labels = r["boards"].split("|")
            if any(used[label] >= policy.sector_limit for label in labels):
                continue
            if approve is not None and not approve(policy, r):
                # A final risk check can cancel the slot without starting cooldown.
                withheld += 1
            else:
                used.update(labels)
                last[code] = r["day"]
                picks.append(dict(r, state=state))
                count += 1
            if count + withheld == capacity:
                break
        if not reason:
            reason = "selected" if count else ("cooldown" if ranked else "no_match")
            if withheld and not count:
                reason = "withheld"
        log.append(dict(rule=policy.name, date=day, session=session, state=state, reason=reason,
                        passed=len(ranked), selected=count, **signal))
        if approve is not None:
            log[-1]["withheld"] = withheld
    return picks, log


def account(rows, calendar, weight=.05):
    """Stake as a fraction of initial capital or a per-signal function. Costs on exit."""
    pnl = defaultdict(float)
    for r in rows:
        if r["net"] is None:
            continue
        day_leg = 100 * (r["close"] / r["price"] - 1)
        stake = weight(r) if callable(weight) else weight
        pnl[r["date"]] += stake * day_leg
        pnl[r["exitdate"]] += stake * (r["net"] - day_leg)
    nav = peak = 100.
    for day in calendar:
        nav += pnl[day]
        peak = max(peak, nav)
        yield dict(date=day, nav=nav, change=pnl[day], drawdown=100 * (nav / peak - 1))


def replay(windows, members, quotes, configs, cost=.20, cooldown=90, *, allow=None, approve=None):
    signals, options = prepare(windows, members, quotes)
    dates = {day for day, _ in windows}
    calendar = sorted(dates | {rows[0]["exitdate"] for rows in windows.values()})
    metrics, trades, decisions, curve = [], [], [], []
    for policy in configs:
        universe_by_window = options
        if allow is not None:
            # Veto before ranking. Each policy still makes its own reservations.
            universe_by_window = {
                key: [r for r in rows if allow(policy, r)] for key, rows in options.items()
            }
        picks, log = select(signals, universe_by_window, policy, cooldown, approve=approve)
        decisions.extend(log)
        ledger = []
        for r in picks:
            status, net = base.settle(r, cost)
            ledger.append(dict(rule=policy.name, status=status, net=net, **r))
        trades.extend(ledger)
        path = list(account(ledger, calendar))
        curve.extend(dict(rule=policy.name, **r) for r in path)
        for period in ["all", *sorted({d[:7] for d in calendar})]:
            month = "" if period == "all" else period
            group = [r for r in picks if r["date"].startswith(month)]
            nav = [r for r in path if r["date"].startswith(month)]
            opening = nav[0]["nav"] - nav[0]["change"]
            booked = len({r["date"] for r in group})
            metrics.append(dict(
                rule=policy.name, round_id=policy.round_id, period=period,
                trading_days=sum(d.startswith(month) for d in dates), active_days=booked,
                nav_return=100 * (nav[-1]["nav"] / opening - 1),
                min_drawdown=min(r["drawdown"] for r in nav),
                stressed_avg=base.summarize(group, 2 * cost, True).get("avg"),
                **base.summarize(group, cost)))
    return dict(metrics=metrics, trades=trades, windows=decisions, equity=curve)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("dataset", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--through", type=date.fromisoformat, required=True)
    parser.add_argument("--cost", type=float, default=.20)
    parser.add_argument("--cooldown", type=int, default=90)
    parser.add_argument("--preserve-vetoes", action="store_true")
    parser.add_argument("--compare", action="store_true", help="Include all research configurations")
    args = parser.parse_args()
    if not math.isfinite(args.cost) or args.cost < 0 or args.cooldown < 0:
        parser.error("invalid cost or cooldown")
    windows = base.read_panel(args.dataset / "panel.csv", str(args.through), args.preserve_vetoes)
    if not windows:
        parser.error("empty panel")
    inputs = timing.load_inputs(args.dataset)
    configs = list(policies()) if args.compare else [SWITCH, LAG]
    results = replay(windows, *inputs, configs, args.cost, args.cooldown)
    args.output.mkdir(parents=True, exist_ok=True)
    for name, rows in results.items():
        base.write_csv(args.output / (name + ".csv"), rows)


if __name__ == "__main__":
    main()
