"""Replay sector recoveries with strict issuer vetoes. See docs/astock-rebound.md."""

import argparse
import math
from dataclasses import dataclass
from datetime import date
from pathlib import Path

import astock_news as news
import astock_regime as regime
import astock_replay as base
import astock_timing as timing
import astock_walkforward as wf


@dataclass(frozen=True)
class Model:
    name: str
    defense: str = "guarded"
    recovery: bool = True
    rotation: bool = True


GUARDED = Model("guarded")
MODELS = (GUARDED, Model("original_down", "standard"), Model("broad", "broad"))
CONTROLS = (Model("unchanged", "standard", False, False),
            Model("defense_only", recovery=False, rotation=False),
            Model("without_rotation", rotation=False), Model("without_recovery", recovery=False))
ROTATION = regime.Policy("rotation", board="rotation")


def veto(row, info):
    reason = news.decide("issuer_only", row, info)
    if reason == "pass" and row["stage"] == news.VETO and not info["theme"]:
        return "unknown_topic"
    return reason


def down_check(row, defense, used):
    """A narrow board must not be used to chase a leader or fill duplicate positions."""
    if defense == "standard" or row["breadth"] > 50:
        return "pass"
    if defense == "broad":
        return "thin_board"
    if defense not in ("guarded", "relative"):
        raise ValueError(defense)
    if row["bounce"] <= 0:
        return "no_recovery"
    if defense == "relative" and row["bounce"] <= row["intraday"]:
        return "lagging_recovery"
    if row["move"] > row["strength"] + 1:
        return "chase"
    if used.intersection(row["boards"].split("|")):
        return "duplicate_board"
    return "pass"


def down_window(key, signal, options, evidence, model, history, cost):
    pool = [r for r in options if r["stage"] in news.ALLOWED or r["stage"] == news.VETO]
    # The decision precedes cooldown, sizing and final vetoes. Never turn a blocked
    # position into an opportunity to promote another name.
    rotation = model.rotation and not any(
        regime.rank(r, "down", regime.SWITCH) is not None for r in pool)
    denied, used = [], set()

    def approve(_, row):
        reason = veto(row, evidence[news.key(row)])
        if reason == "pass" and not rotation:
            reason = down_check(row, model.defense, used)
        if reason != "pass":
            denied.append(row["code"] + "/" + reason)
            return False
        used.update(row["boards"].split("|"))
        return True

    selected, logs = regime.select({key: signal}, {key: pool},
                                   ROTATION if rotation else regime.SWITCH,
                                   history=history, approve=approve, slot_cap=1 if rotation else None)
    logs[0].update(denied="|".join(denied), extra=rotation)
    trades = []
    for row in selected:
        info = evidence[news.key(row)]
        status, net = base.settle(row, cost)
        late_status, stress = base.settle(row, 2 * cost, True)
        trades.append(dict(row, extra=rotation, risk=info["risk"], quality=info["quality"],
                           status=status, net=net, late_status=late_status, stressed=stress))
    return trades, logs


def simulate(keys, signals, options, evidence, model, history, cost):
    trades, logs = [], []
    for key in keys:
        state, _ = regime.classify(signals[key], key[1], regime.SWITCH)
        if state == "down":
            group, record = down_window(key, signals[key], options[key], evidence, model,
                                        history, cost)
        else:
            profile = wf.Profile("base", recovery=model.recovery)
            group, record = wf.simulate([key], signals, options, evidence, profile, history,
                                        cost, require_topic=True)
        for row in group + record:
            row["profile"] = model.name
            row["branch"] = ("rotation" if state == "down" else "recovery") if row["extra"] else state
        trades.extend(group)
        logs.extend(record)
    return trades, logs


def choose(shadows, training, start):
    dates = set(training)
    metrics = []
    for model, rows in shadows.items():
        subset = [r for r in rows if r["date"] in dates]
        if any(r["exitdate"] >= start for r in subset):
            raise ValueError("training outcome not available")
        metrics.append(dict(profile=model, **wf.robust_score(subset)))
    eligible = [x for x in metrics if x["qualified"] and x["score"] > 0]
    if not eligible:
        return GUARDED, metrics, True
    choice = max(eligible, key=lambda x: (x["score"], x["days"], x["wins"] / x["fills"]))
    return choice["profile"], metrics, False


def roll(keys, inputs, schedule, shadows, cost):
    first = schedule[0][1][0]
    history, records = {}, []
    warm = [k for k in keys if k[0] < first]
    # Both real paths start with exactly the same positions and cooldown.
    trades, logs = simulate(warm, *inputs, CONTROLS[0], history, cost)
    for i, (train, test) in enumerate(schedule, 1):
        model, comp, fallback = choose(shadows, train, test[0])
        for item in comp:
            p = item["profile"]
            records.append(dict(fold=i, train_start=train[0], train_end=train[-1],
                                test_start=test[0], test_end=test[-1], test_days=len(test),
                                fallback=fallback, chosen=p == model, **dict(item, profile=p.name)))
        segment = [k for k in keys if test[0] <= k[0] <= test[-1]]
        selected, decisions = simulate(segment, *inputs, model, history, cost)
        trades.extend(selected)
        logs.extend(decisions)
    return trades, logs, records


def replay(windows, prepared, evidence, excluded, *, train=30, step=10, cost=.20,
           exclude_exits=False, half_extra=False):
    signals, options = prepared
    if not all(info["complete"] for info in evidence.values()):
        raise ValueError("incomplete news archive")
    exits = {k[0]: rows[0]["exitdate"] for k, rows in windows.items()}
    if not excluded.issubset(exits):
        raise ValueError("excluded date missing from signal calendar")
    # Preserve the exchange calendar for trailing indicators, T+1 and the age
    # of a reservation. Remove these sessions from *all* policy ledgers.
    days = sorted(d for d in exits if d not in excluded and
                  not (exclude_exits and exits[d] in excluded))
    kept = set(days)
    keys = sorted((k for k in signals if k[0] in kept), key=lambda k: (k[0], k[1] != "morning"))
    schedule = list(wf.folds(days, exits, train, step))
    if not schedule:
        raise ValueError("insufficient settled history")
    start = schedule[0][1][0]
    inputs = signals, options, evidence
    old_shadows = {p: wf.simulate(keys, *inputs, p, {}, cost, require_topic=True)[0]
                   for p in wf.RECOVERY}
    old, old_log, prior, _ = wf.walk(days, exits, keys, inputs, old_shadows, cost,
                                      train, step, require_topic=True)
    runs = {"previous": (old, old_log)}
    shadows = {}
    for model in MODELS + CONTROLS:
        trades, logs = simulate(keys, *inputs, model, {}, cost)
        runs[model.name] = trades, logs
        if model in MODELS:
            shadows[model] = trades
    actual, log, training = roll(keys, inputs, schedule, shadows, cost)
    runs["rolling"] = actual, log
    result = dict(metrics=[], trades=[], windows=[], equity=[], folds=[])
    for rule, decisions in (("previous", prior), ("rolling", training)):
        for row in decisions:
            dates = schedule[row["fold"] - 1][0]
            result["folds"].append(dict(row, rule=rule, last_exit=max(exits[d] for d in dates),
                                        train_days=len(dates)))
    for rule, (rows, records) in runs.items():
        for name, data in (("trades", rows), ("windows", records)):
            for row in data:
                row.setdefault("branch", "recovery" if row["extra"] else row["state"])
                row["sample"] = "test" if row["date"] >= start else "warmup"
                if name == "trades":
                    row["weight"] = .025 if row["market"] >= 2 or (half_extra and row["extra"]) else .05
                result[name].append(dict(row, rule=rule))
        for label, first in (("full", days[0]), ("test", start)):
            dates = [d for d in days if d >= first]
            calendar = sorted({d for d in exits if d >= first} | {exits[d] for d in dates})
            cohort = [r for r in rows if r["date"] >= first]
            for delayed in (False, True):
                stats, curve = wf.measure(cohort, dates, calendar, cost, delayed=delayed)
                for name, data in (("metrics", stats), ("equity", curve)):
                    result[name].extend(dict(rule=rule, sample=label, delayed=delayed, **r)
                                        for r in data)
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("dataset", type=Path)
    parser.add_argument("news", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--through", type=date.fromisoformat, required=True)
    parser.add_argument("--exclude", type=date.fromisoformat, nargs="+", required=True)
    parser.add_argument("--exclude-exits", action="store_true")
    parser.add_argument("--train", type=int, default=30)
    parser.add_argument("--step", type=int, default=10)
    parser.add_argument("--cost", type=float, default=.20)
    parser.add_argument("--half-extra", action="store_true")
    args = parser.parse_args()
    if not math.isfinite(args.cost) or args.cost < 0 or args.train <= 0 or args.step <= 0:
        parser.error("invalid costs or window lengths")
    windows = base.read_panel(args.dataset / "panel.csv", str(args.through))
    inputs = regime.prepare(windows, *timing.load_inputs(args.dataset))
    evidence = news.collect(windows, args.news)
    outputs = replay(windows, inputs, evidence, {str(d) for d in args.exclude},
                     train=args.train, step=args.step, cost=args.cost,
                     exclude_exits=args.exclude_exits, half_extra=args.half_extra)
    args.output.mkdir(exist_ok=True, parents=True)
    for name, rows in outputs.items():
        base.write_csv(args.output / (name + ".csv"), rows)


if __name__ == "__main__":
    main()
