"""Walk-forward replay of news-screened pullbacks. See docs/astock-walkforward.md."""

import argparse
import math
from collections import defaultdict
from dataclasses import dataclass
from datetime import date
from pathlib import Path

import astock_news as news
import astock_regime as regime
import astock_replay as base
import astock_timing as timing


@dataclass(frozen=True)
class Profile:
    entry_filter: str
    expand: bool = False
    recovery: bool = False

    @property
    def name(self):
        prefix = "recovery_" if self.recovery else "extra_" if self.expand else ""
        return prefix + self.entry_filter


# In a tie, prefer the earlier, less complex specification.
PROFILES = tuple(Profile(f, extra) for extra in (False, True)
                 for f in ("base", "lag", "relative", "cap"))
EXTRA = regime.Policy("extra", board="broad", confirmation="any")
BASE = PROFILES[0]
# Second-round hypotheses, kept separate from the original competition.
RECOVERY = (BASE, Profile("leader"), Profile("base", recovery=True),
            Profile("leader", recovery=True))


def entry_ok(row, state, profile, extra):
    """The original risk and flow/sector checks still run inside regime.select."""
    if row["stage"] not in news.ALLOWED and row["stage"] != news.VETO:
        return False
    strength = row["strength"]
    if strength is None:
        return False
    if extra and not (row["breadth"] > 50 and strength > row["market"]
                      and row["bounce"] > 0 and row["move"] <= strength):
        return False
    if extra and profile.recovery and row["move"] <= 0:
        return False
    if profile.entry_filter == "leader":
        return state != "up" or strength > row["market"]
    if profile.entry_filter == "lag":
        return state != "up" or row["move"] <= strength
    if profile.entry_filter == "relative":
        return row["move"] <= strength + 1
    if profile.entry_filter == "cap":
        return row["move"] <= 3
    if profile.entry_filter != "base":
        raise ValueError(profile.entry_filter)
    return True


def route(signal, session, profile):
    state, reason = regime.classify(signal, session, regime.SWITCH)
    if profile.recovery and reason == "above_ma20" and signal["prior5"] < 0:
        return "up", True
    if (profile.expand and reason in ("wait_pm", "above_ma20")
            and signal["up_votes"] == len(timing.INDICES)):
        return "up", True
    return state, False


def simulate(keys, signals, options, evidence, profile, history, cost, *, require_topic=False):
    """One consecutive segment. Approved signals reserve across segment boundaries."""
    trades, logs = [], []
    for key in keys:
        signal = signals[key]
        state, extra = route(signal, key[1], profile)
        passed = [r for r in options[key] if entry_ok(r, state, profile, extra)]
        denied = []

        def approve(_, row):
            info = evidence[news.key(row)]
            reason = news.decide("issuer_only", row, info)
            if require_topic and row["stage"] == news.VETO and not info["theme"]:
                reason = "unknown_topic"
            if reason != "pass":
                denied.append(row["code"] + "/" + reason)
            return reason == "pass"

        chosen, log = regime.select(
            {key: signal}, {key: passed}, EXTRA if extra else regime.SWITCH,
            history=history, approve=approve, slot_cap=1 if extra else None)
        rec = log[0]
        rec.update(profile=profile.name, extra=extra, denied="|".join(denied))
        logs.append(rec)
        for r in chosen:
            # Outcomes are attached only after ranking, risk checks and reservation.
            status, net = base.settle(r, cost)
            late_status, stressed = base.settle(r, 2 * cost, True)
            info = evidence[news.key(r)]
            trades.append(dict(r, profile=profile.name, extra=extra, risk=info["risk"],
                               quality=info["quality"], status=status, net=net,
                               late_status=late_status, stressed=stressed))
    return trades, logs


def folds(days, exits, train, step):
    """Use only dates with a fully observed T+1 outcome before the test starts."""
    if train < 1 or step < 1 or days != sorted(set(days)):
        raise ValueError("invalid calendar or window lengths")
    if any(exits[d] <= d for d in days):
        raise ValueError("non-forward exit")
    start = 0
    while start < len(days):
        available = [d for d in days[:start] if exits[d] < days[start]]
        if len(available) < train:
            start += 1
            continue
        yield available[-train:], days[start:start + step]
        start += step


def robust_score(trades):
    """Cap individual upside, charge all losses, drop the strongest positive day."""
    daily = defaultdict(float)
    wins = fills = 0
    for r in trades:
        regular, late = r["net"], r["stressed"]
        if regular is None:
            continue
        fills += 1
        wins += regular > 0
        # An unavailable delayed fill contributes zero on the stress leg.
        daily[r["date"]] += (min(regular, 3.) + min(late or 0., 3.)) / 2
    best = max(0., max(daily.values(), default=0.))
    return dict(fills=fills, days=len(daily), wins=wins, best_removed=best,
                score=round(sum(daily.values()) - best, 10),
                qualified=fills >= 8 and len(daily) >= 4)


def choose(shadows, train, start, omitted=frozenset()):
    """Score continuous, independent shadow ledgers. Never use unclosed trades."""
    dates = set(train) - omitted
    metrics = []
    for profile, trades in shadows.items():
        sample = [r for r in trades if r["date"] in dates]
        if any(r["exitdate"] >= start for r in sample):
            raise ValueError("training includes an unsettled trade")
        metrics.append(dict(profile=profile, **robust_score(sample)))
    eligible = [m for m in metrics if m["qualified"] and m["score"] > 0]
    winner = BASE
    if eligible:
        winner = max(eligible, key=lambda m: (m["score"], m["days"], m["wins"] / m["fills"]))["profile"]
    return winner, metrics, not eligible


def walk(days, exits, keys, inputs, shadows, cost, train, step, *, omitted=frozenset(),
         require_topic=False):
    schedule = list(folds(days, exits, train, step))
    if not schedule:
        raise ValueError("not enough settled history")
    start = schedule[0][1][0]
    history, choices = {}, []
    warmup = [k for k in keys if k[0] < start]
    trades, logs = simulate(warmup, *inputs, BASE, history, cost, require_topic=require_topic)
    for i, (prior, test) in enumerate(schedule, 1):
        profile, metrics, fallback = choose(shadows, prior, test[0], omitted)
        for m in metrics:
            choices.append(dict(fold=i, train_start=prior[0], train_end=prior[-1],
                                last_exit=max(exits[d] for d in prior), test_start=test[0],
                                test_end=test[-1], test_days=len(test), fallback=fallback,
                                chosen=m["profile"] == profile, **dict(m, profile=m["profile"].name)))
        segment = [k for k in keys if test[0] <= k[0] <= test[-1]]
        selected, records = simulate(segment, *inputs, profile, history, cost,
                                     require_topic=require_topic)
        trades.extend(selected)
        logs.extend(records)
    for row in trades + logs:
        row["sample"] = "test" if row["date"] >= start else "warmup"
    return trades, logs, choices, start


def measure(rows, dates, calendar, cost, *, delayed=False):
    """Returns by entry cohort, NAV by mark date. Start each comparison at 100."""
    ledger = []
    for r in rows:
        if delayed:
            ledger.append(dict(r, price=r["delayed"], net=r["stressed"]))
        else:
            ledger.append(r)
    path = list(regime.account(ledger, calendar, lambda r: r["weight"]))
    metrics = []
    for month in ["", *sorted({d[:7] for d in calendar})]:
        part = [r for r in rows if r["date"].startswith(month)]
        curve = [r for r in path if r["date"].startswith(month)]
        opening = curve[0]["nav"] - curve[0]["change"]
        stats = base.summarize(part, 2 * cost if delayed else cost, delayed)
        metrics.append(dict(period=month or "all", trading_days=sum(d.startswith(month) for d in dates),
                            active_days=len({r["date"] for r in part}),
                            nav_return=100 * (curve[-1]["nav"] / opening - 1),
                            min_drawdown=min(r["drawdown"] for r in curve), **stats))
    return metrics, path


def evaluate(windows, members, quotes, evidence, train=30, step=10, cost=.20, *,
             omitted=frozenset(), require_topic=False, profiles=PROFILES, halve_at=None):
    if halve_at is not None and (not math.isfinite(halve_at) or halve_at <= 0):
        raise ValueError("invalid rally threshold")
    if not all(info["complete"] for info in evidence.values()):
        raise ValueError("incomplete news archive, cannot compare like-for-like")
    signals, options = regime.prepare(windows, members, quotes)
    keys = sorted(signals, key=lambda k: (k[0], k[1] != "morning"))
    inputs = signals, options, evidence
    exits = {k[0]: windows[k][0]["exitdate"] for k in keys}
    days = sorted(exits)
    runs, shadows = {}, {}
    for p in profiles:
        t, log = simulate(keys, *inputs, p, {}, cost, require_topic=require_topic)
        runs[p.name] = t, log
        shadows[p] = t
    trades, logs, decisions, start = walk(days, exits, keys, inputs, shadows, cost, train, step,
                                          omitted=omitted, require_topic=require_topic)
    runs["rolling"] = trades, logs
    if omitted:
        # Attribution with fixed orders vs. feedback from excluding event profits
        # in subsequent training are different experiments.
        neutral, neutral_log, schedule, _ = walk(days, exits, keys, inputs, shadows, cost, train,
                                                 step, require_topic=require_topic)
        runs["rolling_full_training"] = neutral, neutral_log
        decisions = [dict(r, rule="rolling") for r in decisions] + [
            dict(r, rule="rolling_full_training") for r in schedule]
    out = dict(metrics=[], trades=[], windows=[], equity=[], folds=decisions)
    for rule, (rows, records) in runs.items():
        # An exposure comparison only. Never change the training objective or fill count.
        rows = [dict(r, weight=.025 if halve_at is not None and r["market"] >= halve_at else .05)
                for r in rows]
        for name, data in [("trades", rows), ("windows", records)]:
            out[name].extend(dict(r, rule=rule, omitted=r["date"] in omitted,
                                  sample="test" if r["date"] >= start else "warmup")
                             for r in data)
        for sample, first in [("full", days[0]), ("test", start)]:
            dates = [d for d in days if d >= first]
            calendar = sorted(set(dates) | {exits[d] for d in dates})
            subset = [r for r in rows if r["date"] >= first and r["date"] not in omitted]
            for delayed in (False, True):
                stats, curve = measure(subset, dates, calendar, cost, delayed=delayed)
                for name, data in [("metrics", stats), ("equity", curve)]:
                    out[name].extend(dict(rule=rule, sample=sample, delayed=delayed, **r) for r in data)
    return out


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("dataset", type=Path)
    parser.add_argument("news", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--through", type=date.fromisoformat, required=True)
    parser.add_argument("--train", type=int, default=30)
    parser.add_argument("--step", type=int, default=10)
    parser.add_argument("--cost", type=float, default=.20)
    parser.add_argument("--omit", type=date.fromisoformat, nargs="+", default=[])
    parser.add_argument("--require-topic", action="store_true")
    parser.add_argument("--recovery", action="store_true", help="Separate second-round study")
    parser.add_argument("--halve-at", type=float, help="Half stake at this market gain (percentage points)")
    args = parser.parse_args()
    if args.train < 1 or args.step < 1 or not math.isfinite(args.cost) or args.cost < 0:
        parser.error("invalid train, step or transaction cost")
    windows = base.read_panel(args.dataset / "panel.csv", str(args.through))
    omitted = {str(d) for d in args.omit}
    if not windows or not omitted.issubset({d for d, _ in windows}):
        parser.error("empty panel or invalid omission dates")
    evidence = news.collect(windows, args.news)
    results = evaluate(windows, *timing.load_inputs(args.dataset), evidence,
                       args.train, args.step, args.cost, omitted=omitted,
                       require_topic=args.require_topic, profiles=RECOVERY if args.recovery else PROFILES,
                       halve_at=args.halve_at)
    args.output.mkdir(parents=True, exist_ok=True)
    for name, rows in results.items():
        base.write_csv(args.output / (name + ".csv"), rows)


if __name__ == "__main__":
    main()
