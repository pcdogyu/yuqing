"""Event-excluded, paired walk-forward tests. See docs/astock-robustness.md."""

import argparse
import math
from collections import defaultdict
from datetime import date
from pathlib import Path

import astock_rebound as rb
from astock_rebound import base, news, regime, timing, wf


ANCHOR = rb.GUARDED
DEFENSES = (ANCHOR, rb.Model("relative", "relative"), rb.Model("broad", "broad"))


def extension(signal, session):
    """An extra slot cannot replace a previously vetoed or unfilled slot."""
    _, reason = regime.classify(signal, session, regime.SWITCH)
    if signal["up_votes"] != len(timing.INDICES):
        return None
    if reason == "wait_pm" and signal["ma20"] < 0:
        return "early"
    if reason == "above_ma20" and signal["prior5"] >= 0:
        return "trend"
    return None


def confirming(r):
    # wf.entry_ok also requires a stronger, majority-positive board and move <= strength.
    return (r["strength"] is not None and r["bounce"] > r["intraday"]
            and r["move"] > 0 and r["impulse"] is not None and r["impulse"] > 0)


def simulate(keys, inputs, model, history, cost, additions):
    signals, options, evidence = inputs
    trades, logs = [], []
    for k in keys:
        branch = extension(signals[k], k[1])
        if branch and branch in additions:
            pool = {k: [r for r in options[k] if confirming(r)]}
            selected, records = wf.simulate([k], signals, pool, evidence, wf.Profile("base", True),
                                            history, cost, require_topic=True)
            for row in selected + records:
                row.update(profile=model.name, branch=branch)
        else:
            selected, records = rb.simulate([k], *inputs, model, history, cost)
        trades.extend(selected)
        logs.extend(records)
    return trades, logs


def paired_scores(rows):
    """No weights from the later allocation experiment enter model selection."""
    scores = defaultdict(float)
    stress = defaultdict(float)
    for r in rows:
        if r["net"] is None:
            continue
        late = r["stressed"] or 0.
        scores[r["date"]] += (min(r["net"], 3.) + min(late, 3.)) / 2
        stress[r["date"]] += late
    return scores, stress


def stable_improvement(values):
    return sum(values) - max(0., max(values, default=0.))


def choose(shadows, training, start):
    """Require differences across days, not just a high absolute shadow score."""
    if not training or max(training) >= start:
        raise ValueError("invalid training calendar")
    dates = set(training)
    sample = {p: [r for r in rows if r["date"] in dates] for p, rows in shadows.items()}
    if any(r["exitdate"] >= start for rows in sample.values() for r in rows):
        raise ValueError("unsettled outcome in training")
    anchor, adverse = paired_scores(sample[ANCHOR])
    metrics = []
    for model, rows in sample.items():
        score, late = paired_scores(rows)
        diff = [score[d] - anchor[d] for d in training]
        stressed = [late[d] - adverse[d] for d in training]
        changed = sum(abs(x) > 1e-9 for x in diff)
        gain = round(stable_improvement(diff), 10)
        safety = round(stable_improvement(stressed), 10)
        absolute = wf.robust_score(rows)
        eligible = (model != ANCHOR and absolute["qualified"] and absolute["score"] > 0
                    and changed >= 3 and gain > 0 and safety > 0)
        metrics.append(dict(profile=model, changed_days=changed, robust_gain=gain,
                            stressed_gain=safety, eligible=eligible, **absolute))
    alternatives = [m for m in metrics if m["eligible"]]
    if alternatives:
        winner = max(alternatives, key=lambda m: (m["robust_gain"], m["stressed_gain"]))
        return winner["profile"], metrics
    return ANCHOR, metrics


def walk(keys, inputs, schedule, cost, additions):
    shadows = {p: simulate(keys, inputs, p, {}, cost, additions)[0] for p in DEFENSES}
    first = schedule[0][1][0]
    warm = [k for k in keys if k[0] < first]
    history = {}
    trades, logs = rb.simulate(warm, *inputs, rb.CONTROLS[0], history, cost)
    records = []
    for i, (prior, test) in enumerate(schedule, 1):
        chosen, checks = choose(shadows, prior, test[0])
        for m in checks:
            model = m["profile"]
            records.append(dict(fold=i, train_start=prior[0], train_end=prior[-1],
                                test_start=test[0], test_end=test[-1], test_days=len(test),
                                chosen=model == chosen, fallback=chosen == ANCHOR,
                                **dict(m, profile=model.name)))
        segment = [k for k in keys if test[0] <= k[0] <= test[-1]]
        fills, detail = simulate(segment, inputs, chosen, history, cost, additions)
        trades.extend(fills)
        logs.extend(detail)
    return trades, logs, records


def stake(row, overlay, *, relative=False):
    """Two independent risk limits, both observable when the slot is reserved."""
    size = .025 if row["market"] >= 2 else .05
    if not overlay:
        return size
    narrow = row["state"] == "down" and row["breadth"] <= 50
    if relative and narrow:
        narrow = row["bounce"] <= row["intraday"]
    if row["extra"] or narrow or (row["state"] == "up" and row["move"] > row["strength"]):
        size /= 2
    return size


def replay(windows, prepared, evidence, excluded, *, train=30, step=10, cost=.20,
           exclude_exits=False):
    signals, options = prepared
    if not all(i["complete"] for i in evidence.values()):
        raise ValueError("incomplete news archive")
    exits = {d: v[0]["exitdate"] for (d, _), v in windows.items()}
    if not excluded.issubset(exits) or not math.isfinite(cost) or cost < 0:
        raise ValueError("invalid exclusion or cost")
    days = sorted(d for d in exits if d not in excluded
                  and not (exclude_exits and exits[d] in excluded))
    schedule = list(wf.folds(days, exits, train, step))
    if not schedule:
        raise ValueError("not enough mature days")
    start = schedule[0][1][0]
    kept = set(days)
    keys = sorted((k for k in signals if k[0] in kept), key=lambda k: (k[0], k[1] != "morning"))
    inputs = signals, options, evidence
    old_shadows = {p: rb.simulate(keys, *inputs, p, {}, cost)[0] for p in rb.MODELS}
    old = rb.roll(keys, inputs, schedule, old_shadows, cost)
    defense = walk(keys, inputs, schedule, cost, set())
    candidate = walk(keys, inputs, schedule, cost, {"trend"})
    combined = walk(keys, inputs, schedule, cost, {"early", "trend"})
    runs = {
        "prior": (old, False),
        "prior_sized": (old, True),
        "defense": (defense, False),
        "defense_sized": (defense, True),
        "early": (walk(keys, inputs, schedule, cost, {"early"}), False),
        "trend": (candidate, False),
        "signal": (combined, False),
        "combined_sized": (combined, True),
        "sized": (candidate, True),
        "relative_sized": (candidate, True),
    }
    out = dict(metrics=[], equity=[], folds=[], windows=[], trades=[])
    for rule, ((trades, logs, decision), overlay) in runs.items():
        for row in decision:
            dates = schedule[row["fold"] - 1][0]
            out["folds"].append(dict(row, rule=rule, last_exit=max(exits[d] for d in dates),
                                     train_days=len(dates)))
        ledger = []
        for table, data in (("trades", trades), ("windows", logs)):
            for r in data:
                test = r["date"] >= start
                row = dict(r, rule=rule, sample="test" if test else "warmup")
                if table == "trades":
                    row["weight"] = stake(row, overlay and test, relative=rule == "relative_sized")
                    ledger.append(row)
                out[table].append(row)
        for sample, begin in (("full", days[0]), ("test", start)):
            cohort = [r for r in ledger if r["date"] >= begin]
            dates = [d for d in days if d >= begin]
            calendar = sorted({d for d in exits if d >= begin} | {exits[d] for d in dates})
            for late in (False, True):
                stats, equity = wf.measure(cohort, dates, calendar, cost, delayed=late)
                for table, data in (("metrics", stats), ("equity", equity)):
                    out[table].extend(dict(r, rule=rule, sample=sample, delayed=late) for r in data)
    return out


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("dataset", type=Path)
    parser.add_argument("news", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--through", required=True, type=date.fromisoformat)
    parser.add_argument("--exclude", nargs="+", type=date.fromisoformat, default=[])
    parser.add_argument("--exclude-exits", action="store_true")
    parser.add_argument("--train", type=int, default=30)
    parser.add_argument("--step", type=int, default=10)
    parser.add_argument("--cost", type=float, default=.20)
    args = parser.parse_args()
    windows = base.read_panel(args.dataset / "panel.csv", str(args.through))
    inputs = regime.prepare(windows, *timing.load_inputs(args.dataset))
    evidence = news.collect(windows, args.news)
    result = replay(windows, inputs, evidence, {str(d) for d in args.exclude},
                    train=args.train, step=args.step, cost=args.cost,
                    exclude_exits=args.exclude_exits)
    args.output.mkdir(parents=True, exist_ok=True)
    for table, rows in result.items():
        base.write_csv(args.output / (table + ".csv"), rows)


if __name__ == "__main__":
    main()
