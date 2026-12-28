"""Replay three signal times from private, frozen archives. See docs/astock-open-replay.md."""

import argparse
import csv
import gzip
import json
import math
from collections import Counter, defaultdict
from datetime import datetime, timedelta, timezone
from pathlib import Path
from statistics import mean

import astock_open_bars as bars
import astock_robustness as robust
from astock_open_select import select
from astock_robustness import base, timing

CN = timezone(timedelta(hours=8))
SESSIONS = ("morning", "afternoon")
CLOCKS = {"09:27": ("09:30", "09:45"), "09:45": ("09:45", "10:00"),
          "13:15": ("13:15", "13:30")}
FOUR = frozenset(("2026-10-20", "2026-11-04", "2026-11-05", "2026-11-27"))
EIGHT = FOUR | {"2026-12-08", "2026-12-10", "2026-12-15", "2026-12-16"}
SCENARIOS = {"normal": frozenset(), "omit4": FOUR, "omit8": EIGHT}
PLANS = ("live", "strict", "strict_topic", "old", "matched", "late_pool", "early", "confirm", "no_chase", "pair",
         "topic", "topic_old", "auction", "combined", "isolate", "topic_isolate", "adaptive", "pm_roll")


def read_csv(path):
    with path.open("r", encoding="utf-8-sig", newline="") as f:
        yield from csv.DictReader(f)


def save(path, rows):
    with path.open("w", encoding="utf-8-sig", newline="") as f:
        writer = csv.DictWriter(f, fieldnames=list(dict.fromkeys(k for r in rows for k in r)))
        writer.writeheader()
        writer.writerows(rows)


def unpack(path):
    with gzip.open(path, "rt", encoding="utf-8") as f:
        return json.load(f)


def local(text):
    t = datetime.fromisoformat(text.replace("Z", "+00:00"))
    if t.tzinfo is None:
        raise ValueError("missing timezone")
    return t.astimezone(CN)


def auction_valid(day, r):
    cutoff = datetime.fromisoformat(day + "T09:27:00").replace(tzinfo=CN)
    return (r["trade_date"] == day and r["capture_slot"] == "0925"
            and math.isfinite(r["auction_price"]) and r["auction_price"] > 0
            and (r["auction_volume"] > 0 or r["auction_amount"] > 0)
            and cutoff - timedelta(minutes=2) <= local(r["fetched_at"]) <= cutoff
            and local(r["created_at"]) <= cutoff and local(r["updated_at"]) <= cutoff)


def export_inputs(candidate, capture, dest):
    """Reconcile every pool row to the audit before writing a compact research panel."""
    dest.mkdir(exist_ok=True, parents=True)
    keys = "date session day code name prior stage emotion evidence auction flow5 exitdate".split()
    panel = defaultdict(dict)
    for r in read_csv(candidate / "panel.csv"):
        if r["pool"] == "1":
            pool = panel[r["date"], r["session"]]
            if r["code"] in pool:
                raise ValueError("duplicate raw candidate")
            pool[r["code"]] = {k: r[k] for k in keys}
    candidates, auctions, meta = [], [], []
    for (day, session), pool in sorted(panel.items()):
        audit = unpack(candidate / "audit" / f"{day}_{session}_preopen.json.gz")
        seen = {x["code"] for x in audit["items"]}
        if (audit["strategy_date"] != day or audit["period"] != session or audit["phase"] != "preopen"
                or len(seen) != len(audit["items"]) or len(seen) != audit["valid_candidate_count"]
                or seen != pool.keys()):
            raise ValueError(f"invalid candidate set {day} {session}")
        created = local(audit["created_at"])
        if created.date().isoformat() != day:
            raise ValueError("audit creation date mismatch")
        valid = total = 0
        if session == "morning":
            a = unpack(capture / (day + ".gz"))
            total = a["total"]
            if a["date"] != day or len(a["items"]) > total:
                raise ValueError(f"bad auction manifest {day}")
            for item in a["items"]:
                if item["code"] not in pool:
                    raise ValueError("unexpected auction stock")
                valid += auction_valid(day, item)
                auctions.append({k: item[k] for k in ("code", "trade_date", "capture_slot",
                                 "auction_price", "auction_amount", "auction_volume",
                                 "fetched_at", "created_at", "updated_at")})
        meta.append(dict(date=day, session=session, asof=created.time().isoformat(),
                         pool=len(pool), snapshot=total, valid=valid))
        for it in audit["items"]:
            parts = json.loads(it.get("score_breakdown_json") or "[]")
            row = pool[it["code"]]
            if not parts:
                row["stage"] = "unscored"
            candidates.append(row)
    save(dest / "pool.csv", candidates)
    save(dest / "auction.csv", auctions)
    save(dest / "audit.csv", meta)


def market(calendar, quotes, day, signal):
    i = calendar.index(day) - int(signal == "09:27")
    stamp = "close" if signal == "09:27" else signal
    if i < 20:
        raise ValueError("insufficient index calendar")
    history = [quotes[d] for d in calendar[i-20:i]]
    now = quotes[calendar[i]]
    x = timing.index_signal(history, now, stamp)
    x["up_votes"] = sum(now[c][stamp] > max(now[c]["open"], history[-1][c]["close"])
                        for c in bars.INDICES)
    x["down_votes"] = sum(now[c]["open"] < now[c][stamp] < history[-1][c]["close"]
                          for c in bars.INDICES)
    return x, history[-1], now, stamp


def pct(num, den):
    return round(timing.change(num, den), 5) if num and den else None


def dividend_blocked(day, events):
    # The gateway's window is in calendar days, not exchange sessions.
    return any(abs((datetime.fromisoformat(day) - datetime.fromisoformat(d)).days) <= 3
               for d in events if d)


def gate(session, asof, plan, valid_auction):
    if not asof:
        return "missing_pool"
    if session == "afternoon":
        return "" if asof < "13:15:00" else "late_pool"
    if plan in ("strict", "strict_topic") and asof >= "09:27:00":
        return "late_pool"
    if asof >= ("09:45:00" if plan in ("old", "topic_old", "late_pool") else "09:30:00"):
        return "late_pool"
    if plan not in ("old", "topic_old") and not valid_auction:
        return "no_auction"
    return ""


def load_dataset(path):
    pool, prior, exits, days = defaultdict(list), {}, {}, {}
    for row in read_csv(path / "pool.csv"):
        d, s, code = row["date"], row["session"], row["code"]
        if s not in SESSIONS or days.setdefault(d, int(row["day"])) != int(row["day"]):
            raise ValueError("bad candidate day")
        if exits.setdefault(d, row["exitdate"]) != row["exitdate"]:
            raise ValueError("conflicting settlement calendar")
        if prior.setdefault(code, int(row["prior"])) != int(row["prior"]):
            raise ValueError("conflicting pre-sample cooldown")
        for k in ("flow5", "auction", "emotion", "evidence"):
            row[k] = float(row[k]) if row[k] else None
        pool[d, s].append(row)
    meta = {(r["date"], r["session"]): r for r in read_csv(path / "audit.csv")}
    if meta.keys() != pool.keys():
        raise ValueError("audit/market mismatch")
    auction, news = {}, {}
    for a in read_csv(path / "auction.csv"):
        for k in ("auction_price", "auction_volume", "auction_amount"):
            a[k] = float(a[k])
        key = (a["trade_date"], a["code"])
        if auction_valid(key[0], a):
            if key in auction:
                raise ValueError("duplicate quote")
            auction[key] = a
    for r in read_csv(path / "results.csv"):
        key = r["date"], r["signal"], r["code"]
        if key in news:
            raise ValueError("duplicate news review")
        if r["anchor_ok"] == "1" and r["news_ok"] != "1" and (
                r["reason"] != "unknown_topic" or int(r["support"]) < 3 or not r["anchor_theme"]):
            raise ValueError("topic inference bypasses a veto")
        news[key] = (r["news_ok"] == "1", r["anchor_ok"] == "1", r["anchor_theme"], int(r["support"]))
    members = defaultdict(list)
    events = {}
    for r in read_csv(path / "events.csv"):
        if r["code"] in events:
            raise ValueError("duplicate dividend history")
        if r["checked"] == "True":
            events[r["code"]] = r["dates"].split("|")
    for r in read_csv(path / "members.csv"):
        members[r["sector"]].append((r["known_date"], r["code"]))
    prices = bars.load_bars(path / "bars.csv.gz")
    quotes = bars.timing_quotes(prices, {code for v in members.values() for _, code in v})
    cal = sorted(d for d, q in quotes.items() if any(c in q for c in bars.INDICES))
    if sorted(days) != cal[cal.index(min(days)):cal.index(max(days))+1]:
        raise ValueError("a whole exchange day is absent from the panel")
    features = {}
    for d in sorted(days):
        i = cal.index(d)
        if exits[d] != cal[i+1] or days[d] != days[min(days)] + i - cal.index(min(days)):
            raise ValueError("T+1 or day number mismatch")
        groups = timing.active_peers(members, d)
        for signal in CLOCKS:
            am = signal != "13:15"
            s = "morning" if am else "afternoon"
            info = meta.get((d, s), {})
            rows = pool[d, s]
            if len(rows) != int(info.get("pool", 0)) or len({r["code"] for r in rows}) != len(rows):
                raise ValueError("pool count mismatch")
            if am and sum((d, r["code"]) in auction for r in rows) != int(info.get("valid", 0)):
                raise ValueError("auction panel mismatch")
            index, previous, current, stamp = market(cal, quotes, d, signal)
            options = []
            for r in rows:
                code = r["code"]
                if (d, signal, code) not in news:
                    raise ValueError(f"missing news verdict {d} {signal} {code}")
                if r["flow5"] is None or not 0 < r["flow5"] < 1e8:
                    continue
                if dividend_blocked(d, events.get(code, ())):
                    continue
                get = lambda t: prices.get((code, cal[i-t]), {})
                prev = get(1).get("close")
                ret5 = pct(prev, get(6).get("close"))
                if ret5 is None or not -10 <= ret5 < 0:
                    continue
                a = auction.get((d, code))
                if signal == "09:27":
                    if not a or not get(1).get("09:30") or not get(2).get("close"):
                        continue
                    move = impulse = pct(a["auction_price"], prev)
                    amount = a["auction_amount"]
                else:
                    p = get(0)
                    mark = p.get("signal_" + signal)
                    move = pct(mark, prev)
                    impulse = pct(mark, p.get("09:30" if am else "13:00"))
                    amount = r["auction"]
                if move is None or impulse is None or not -8 < move < 8:
                    continue
                peer = timing.sector_signal(code, groups, previous, current, stamp)
                ok, alternate, label, votes = news[d, signal, code]
                options.append(dict(r, **peer, ret5=ret5, prev=prev, auction=amount, has_auction=bool(a),
                                    event_checked=code in events,
                                    move=move, impulse=impulse, news_ok=ok, anchor_ok=alternate,
                                    anchor_theme=label, support=votes, inferred=False))
            features[d, signal] = index, options, info
    return days, prior, exits, features, prices


def settle_pick(pick, day, session, signal, prices):
    code = pick["code"]
    current = prices.get((code, day), {})
    entry, late = CLOCKS[signal]
    row = dict(pick, date=day, session=session, signal=signal, entry=entry,
               price=current.get(entry), delayed=current.get(late), close=current.get("close"),
               exit=prices.get((code, pick["exitdate"]), {}).get("close"))
    row["status"], row["net"] = base.settle(row, .20)
    row["late_status"], row["stressed"] = base.settle(row, .40, delayed=True)
    return row


def book_choice(shadows, training, start):
    """Use the deployed paired challenger hurdle, including zero-trade days."""
    winner, scores = robust.choose(shadows, training, start)
    return winner, [dict(m, profile=m["profile"].name) for m in scores]


def window(data, day, plan, session, history, defense):
    days, _, _, features, prices = data
    signal = "13:15" if session == "afternoon" else (
        "09:45" if plan in ("old", "matched", "topic_old") else "09:27")
    x, rows, info = features[day, signal]
    valid = int(info.get("valid", 0))
    reason = gate(session, info.get("asof"), plan, valid)
    picks = []
    if not reason:
        recent = {code for code, pos in history.items() if pos >= days[day]-90}
        mode = plan if plan in ("early", "confirm", "auction") else "live"
        if (session == "afternoon" and plan in ("topic", "strict_topic", "topic_isolate")) or plan in ("topic_old", "combined"):
            rows = [dict(r, news_ok=r["anchor_ok"], inferred=r["anchor_ok"] and not r["news_ok"]) for r in rows]
        if session == "afternoon" and plan in ("isolate", "topic_isolate"):
            mode = "isolate"
        if plan == "combined":
            mode = "auction"
        if plan == "matched" and session == "morning":
            rows = [r for r in rows if r["has_auction"]]
        picks, reason = select(x, session, rows, defense, recent, mode)
        if session == "afternoon" and plan in ("no_chase", "pair"):
            # No replacement after a veto. A looser market vote never unlocks a new slot.
            if plan == "no_chase":
                picks = [r for r in picks if r["move"] <= r["strength"]]
            else:
                picks = [r for r in picks if r["bounce"] > x["intraday"] and r["impulse"] > 0]
            if not picks and reason == "selected":
                reason = "confirmation"
    for r in picks:
        history[r["code"]] = days[day]
    fills = [settle_pick(r, day, session, signal, prices) for r in picks]
    record = dict(date=day, session=session, signal=signal, profile=defense, pool=int(info.get("pool", 0)),
                  asof=info.get("asof", ""), valid=valid, candidates=len(rows), market=x["market"],
                  reason=reason, picks=len(fills),
                  available=reason not in ("missing_pool", "late_pool", "no_auction", "unverified_event"))
    return fills, record


def simulate(data, days, plan, decisions):
    history = data[1].copy()
    trades, windows = [], []
    for d in days:
        model = decisions[d]
        rule = plan
        if plan in ("adaptive", "pm_roll"):
            rule = model.name if model.name not in ("guarded", "relative", "broad") else "live"
        for s in SESSIONS:
            filled, log = window(data, d, rule, s, history, model.defense)
            trades.extend(dict(t, chosen=model.name) for t in filled)
            windows.append(dict(log, chosen=model.name))
    return trades, windows


def folds(valid, exits, train, step):
    """Mirror ledger.window, including the 31st warm-up day even across missing dates."""
    if train < 1 or step < 1 or valid != sorted(set(valid)):
        raise ValueError("invalid fold dates")
    if any(exits[d] <= d for d in valid):
        raise ValueError("non-forward settlement")
    for i in range(train + 1, len(valid), step):
        training = [d for d in valid[:i] if exits[d] < valid[i]][-train:]
        if len(training) != train:
            raise ValueError("incomplete T+1 training history")
        yield training, valid[i:i+step]


def schedules(data, kept, plan, train, step):
    # A completely unrecorded date does not advance the online ledger.
    # All exchange days remain in the frequency denominator.
    valid = []
    for d in kept:
        for s in SESSIONS:
            # Availability is independent of fills and returns. An error in both
            # windows leaves the live rolling ledger without a record for the day.
            _, record = window(data, d, plan, s, {}, "guarded")
            if record["available"]:
                valid.append(d)
                break
    return list(folds(valid, data[2], train, step))


def rolling(data, kept, plan, train, step, cache):
    # In the PM challenger comparison, a day known to at least one method
    # enters the paired sample. The other arm receives zero for a withheld slot.
    schedule = schedules(data, kept, "isolate" if plan == "pm_roll" else plan, train, step)
    if not schedule:
        raise ValueError("no settled walk-forward period")
    pool = list(robust.DEFENSES)
    if plan == "adaptive":
        pool.extend(robust.rb.Model(name) for name in
                    ("confirm", "early", "no_chase", "pair", "topic", "auction", "combined"))
    if plan == "pm_roll":
        pool = [robust.ANCHOR, *(robust.rb.Model(name) for name in ("topic", "isolate", "topic_isolate"))]
    shadows = {}
    for model in pool:
        rule = plan
        if plan in ("adaptive", "pm_roll"):
            rule = "live" if model in robust.DEFENSES else model.name
        key = rule, model.defense
        if key not in cache:
            cache[key] = simulate(data, kept, rule, dict.fromkeys(kept, model))[0]
        shadows[model] = cache[key]
    decisions = dict.fromkeys(kept, robust.ANCHOR)
    logs = []
    for i, (training, tests) in enumerate(schedule, 1):
        choice, scores = book_choice(shadows, training, tests[0])
        for d in tests:
            decisions[d] = choice
        for x in scores:
            logs.append(dict(fold=i, train_start=training[0], train_end=training[-1],
                             settled=data[2][training[-1]], test_start=tests[0], test_end=tests[-1],
                             test_days=len(tests), chosen=choice.name, **x))
    trades, windows = simulate(data, kept, plan, decisions)
    return trades, windows, logs, schedule[0][1][0]


def metric(days, windows, trades, key):
    settled = [r for r in trades if r[key] is not None]
    wins = sum(r[key] > 0 for r in settled)
    per_day = defaultdict(list)
    for r in settled:
        per_day[r["date"]].append(r[key])
    best = max(per_day, key=lambda d: sum(per_day[d]), default=None)
    trimmed = [r[key] for r in settled if r["date"] != best]
    frequency = len({r["date"] for r in trades})
    return dict(days=len(days), available=len({r["date"] for r in windows if r["available"]}),
                active=frequency, freq=100*frequency/len(days), picks=len(trades),
                fills=len(settled), wins=wins, win_pct=100*wins/len(settled) if settled else None,
                avg=mean(r[key] for r in settled) if settled else None,
                worst=min((r[key] for r in settled), default=None),
                best_date=best, ex_best_avg=mean(trimmed) if trimmed else None,
                costed_pnl=sum(r[key]*r["weight"] for r in settled),
                down_locked=sum(r["status" if key == "net" else "late_status"] == "limit_down"
                                for r in settled))


def summarize(trades, windows, start, common):
    for sample, since in (("full", ""), ("test", start), ("common", common)):
        base_days = sorted({r["date"] for r in windows if r["date"] >= since})
        for month in ["all"] + sorted({d[:7] for d in base_days}):
            days = {d for d in base_days if month == "all" or d[:7] == month}
            for session in (*SESSIONS, "both"):
                def match(r):
                    return r["date"] in days and (session == "both" or session == r["session"])
                rows = list(filter(match, trades))
                logs = list(filter(match, windows))
                for price in ("net", "stressed"):
                    yield dict(sample=sample, month=month, session=session, price=price,
                               **metric(days, logs, rows, price))


def run(data, train=30, step=10):
    outputs = defaultdict(list)
    for scenario, omitted in SCENARIOS.items():
        days = sorted(set(data[0])-omitted)
        cache = {}
        runs = {plan: rolling(data, days, plan, train, step, cache) for plan in PLANS}
        common = max(r[3] for r in runs.values())
        for plan, (trades, windows, folds, start) in runs.items():
            for name, records in (("trades", trades), ("windows", windows), ("folds", folds),
                                  ("metrics", summarize(trades, windows, start, common))):
                for r in records:
                    if name in ("trades", "windows"):
                        r = dict(r, sample="test" if r["date"] >= start else "warmup", common=r["date"] >= common)
                    outputs[name].append(dict(scenario=scenario, plan=plan, **r))
    return outputs


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("inputs", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--train", type=int, default=30)
    parser.add_argument("--step", type=int, default=10)
    args = parser.parse_args()
    out = run(load_dataset(args.inputs), args.train, args.step)
    args.output.mkdir(parents=True, exist_ok=True)
    for name, records in out.items():
        save(args.output / (name + ".csv"), records)
        print(name, len(records))


if __name__ == "__main__":
    main()
