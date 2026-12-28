"""Re-screen cached A-share news without network access or forward prices.

Use --candidate <private candidate directory> --out <private report directory>.
An optional --supplement directory accepts YYYY-MM-DD.gz (history) and
YYYY-MM-DD_session.gz (snapshots). History is a name/code-filtered cache of
lite pages with retained unique/declared totals, not a raw page archive.
"""

import argparse
import csv
import gzip
import json
import re
from collections import Counter, defaultdict
from datetime import datetime, timedelta, timezone
from pathlib import Path

import astock_news as news

ZONE = timezone(timedelta(hours=8))
SIGNALS = {"morning": ("09:27", "09:45"), "afternoon": ("13:15",)}
CODE = re.compile(r"(?<!\d)\d{6}(?!\d)")
TAG_TOKEN = re.compile(r"[0-9]{6,}")
FIELDS = ("publish_time", "captured_at", "created_at", "updated_at")
RESULT_FIELDS = ("date", "session", "signal", "code", "news_ok", "reason", "audit_ready",
                 "anchor_ok", "anchor_theme", "support")


def stamp(value):
    """Local exchange time. Do not substitute capture time for unknown publication."""
    raw = (value or "").strip()
    if len(raw) < 16:
        return ""
    try:
        d = datetime.fromisoformat(raw.replace("Z", "+00:00"))
    except ValueError:
        return ""
    if d.year == 1:
        return ""
    if d.tzinfo:
        d = d.astimezone(ZONE)
    return d.replace(tzinfo=None).isoformat(" ", timespec="seconds")


def known_at(article, start):
    times = tuple(stamp(article.get(field)) for field in FIELDS)
    if not start or not all(times) or times[1] < start:
        return ""
    return max(times)


def complete_history(history, day, cutoff):
    if not history:
        return False
    start, end = stamp(history.get("start")), stamp(history.get("end"))
    return (history.get("n") == history.get("total", 0) > 0
            and bool(start) and start[:10] < day and start[11:] == "15:00:00"
            and start < cutoff <= end and isinstance(history.get("matches"), list))


def issuer_index(rows):
    index = defaultdict(list)
    for code, row in rows.items():
        name = row["name"].strip().lower()
        if not re.fullmatch(r"[0-9]{6}", code) or len(name) < 2:
            raise ValueError("invalid issuer identity")
        index[name[:2]].append((name, code))
    return index


def associations(article, index, rows):
    """Go news risk uses bounded codes. The topic evidence index also uses tag suffixes."""
    text = (article.get("title") or "").lower() + "。" + (article.get("summary") or "").lower()
    tags = article.get("tag_flags") or ""
    names = set()
    for i in range(len(text) - 1):
        for name, code in index.get(text[i:i + 2], ()):
            if text.startswith(name, i):
                names.add(code)
    risk = names | {c for c in CODE.findall(text + " " + tags) if c in rows}
    direct = names | {t[-6:] for t in TAG_TOKEN.findall(tags) if t[-6:] in rows}
    return risk, direct


def classify(rows, history, snapshot, start, signals):
    """Share matching work across signals. Never move a later version backwards."""
    index = issuer_index(rows)
    raw = (history or {}).get("matches", [])
    articles = {a["id"]: a for a in raw}
    if len(articles) != len(raw) or any(not i for i in articles):
        raise ValueError("invalid or duplicate retained history ID")
    topic_ids = defaultdict(set)
    topic_count = Counter()
    summary = (snapshot or {}).get("summary") or {}
    for topic in summary.get("hotspots") or []:
        ids = topic_ids[topic["Name"]]
        topic_count[topic["Name"]] += 1
        for a in topic.get("MatchedItems") or []:
            ids.add(a["id"])
            articles.setdefault(a["id"], a)
    # Snapshot-only reports fill retained topic/issuer details. If both
    # versions exist, the capture history is authoritative for known_at.
    for field in ("articles", "news_articles"):
        for a in summary.get(field) or []:
            articles.setdefault(a["id"], a)
    linked = defaultdict(list)
    direct = {}
    visible = {}
    counts = Counter()
    for ident, a in articles.items():
        known = known_at(a, start)
        if not known or known >= max(signals):
            continue
        visible[ident] = known
        risk_codes, direct[ident] = associations(a, index, rows)
        for cutoff in signals:
            if known < cutoff:
                counts[cutoff] += 1
        for code in risk_codes:
            article = {"title": a.get("title") or "", "summary": a.get("summary") or ""}
            risk = news.classify_article(rows[code]["name"], code, article)
            linked[code].append((risk, known, ident))
    for cutoff in signals:
        topics = {}
        for name, ids in topic_ids.items():
            seen = [i for i in ids if i in visible and visible[i] < cutoff]
            if seen and topic_count[name] == 1:
                topics[name] = set().union(*(direct[i] for i in seen))
        by_code = {}
        for code, hits in linked.items():
            now = [hit for hit in hits if hit[1] < cutoff]
            if now:
                risk, known, ident = max(now, key=lambda v: news.LEVEL[v[0]])
                by_code[code] = (risk, known, ident, len(now))
        yield cutoff, counts[cutoff], topics, by_code


def audit_parts(item):
    raw = item.get("score_breakdown_json") or "[]"
    parts = json.loads(raw) if isinstance(raw, str) else raw
    return parts or []


def original_topic(item):
    names = item.get("hotspots") or []
    return (item.get("matched_hotspot") or (names[0] if len(names) == 1 else "")).strip()


def topic_groups(items):
    """Use only one audit, without returns, names of selected stocks or later matches."""
    labels = ("新闻热度", "热点关键词", "负面新闻")
    keys = {}
    votes = defaultdict(Counter)
    for code, item in items.items():
        parts = [p for p in audit_parts(item) if p["Label"] in labels]
        if len(parts) != 3 or {p["Label"] for p in parts} != set(labels):
            continue
        key = tuple(sorted((p["Label"], p["Score"], p["Detail"]) for p in parts))
        keys[code] = key
        name = original_topic(item)
        if name:
            votes[key][name] += 1
    result = {}
    for code, key in keys.items():
        item = items[code]
        if (not original_topic(item) and not item.get("hotspots") and len(votes[key]) == 1
                and "热点板块成分股" in (item.get("sources") or [])):
            theme, support = next(iter(votes[key].items()))
            if support >= 3:
                result[code] = theme, support
    return result


def decision(row, item, risk, complete, topics, theme):
    stage = row["stage"]
    if stage not in news.ALLOWED and stage != news.VETO:
        return "original"
    if not complete:
        return "incomplete"
    if risk != "none":
        return risk
    if (not item or item.get("code") != row["code"]
            or (item.get("name") or "").strip().lower() != row["name"].strip().lower()):
        return "unknown_issuer"
    parts = audit_parts(item)
    if not parts:
        return "unscored"
    negative = [p for p in parts if p.get("Label") == "负面新闻"]
    evidence = [p for p in parts if p.get("Label") == "个股证据"]
    old_veto = (any(p.get("Score", 0) < 0 or "负面新闻" in p.get("Detail", "") for p in negative)
                and bool(evidence) and not any(p.get("Score", 0) > 0 for p in evidence))
    if stage != news.VETO and not old_veto:
        return "pass"
    if ("新闻点名" in (item.get("sources") or [])
            or any(p.get("Label") == "候选来源" and "新闻点名" in p.get("Detail", "") for p in parts)
            or len(evidence) != 1 or evidence[0].get("Detail") != "有效证据 0 条 / 总证据 0 条"
            or len(negative) != 1 or not re.match(r"负面新闻\s+[1-9]\d*\s+条", negative[0].get("Detail", ""))):
        return "unresolved_evidence"
    if not theme:
        return "unknown_topic"
    if theme not in topics:
        return "unverified_topic"
    if row["code"] in topics[theme]:
        return "direct_evidence"
    return "pass"


def records(path):
    with path.open(encoding="utf-8-sig", newline="") as handle:
        yield from csv.DictReader(handle)


def read_gzip(*paths):
    for path in paths:
        if path.is_file():
            with gzip.open(path, "rb") as f:
                return json.load(f)
    return None


def write_csv(path, rows, fields=None):
    with path.open("w", encoding="utf-8-sig", newline="") as f:
        writer = csv.DictWriter(f, fieldnames=fields or list(rows[0]), extrasaction="ignore")
        writer.writeheader()
        writer.writerows(rows)


def legacy_reason(row, old):
    if not old:
        return ""
    info = dict(old, complete=old["complete"] == "True")
    for field in ("total", "strong", "expected"):
        info[field] = int(old[field])
    result = news.decide("issuer_only", dict(row, news=int(row["news"])), info)
    if result == "pass" and row["stage"] == news.VETO and not info["theme"]:
        return "unknown_topic"
    return result


def replay(candidate, output, supplement):
    output.mkdir(exist_ok=True, parents=True)
    root = candidate / "news"
    old = {news.key(r): r for r in records(root / "results" / "evidence.csv")}
    panel = defaultdict(dict)
    for row in records(candidate / "timing" / "panel.csv"):
        if row["pool"] != "1" or row["session"] not in SIGNALS:
            continue
        rows = panel[row["date"], row["session"]]
        if row["code"] in rows:
            raise ValueError(f"duplicate panel key {news.key(row)}")
        rows[row["code"]] = row
    details, windows = [], []
    last_day, history = None, None
    for (day, session), rows in sorted(panel.items()):
        if day != last_day:
            history = read_gzip(root / "history" / f"{day}.gz", supplement / "history" / f"{day}.gz",
                                supplement / f"{day}.gz")
            last_day = day
        stem = day + "_" + session
        snapshot = read_gzip(root / "snap" / f"{stem}.gz", supplement / f"{stem}.gz")
        audit = read_gzip(candidate / "audit" / f"{stem}_preopen.json.gz") or {}
        audit_time = stamp(audit.get("created_at"))
        items = {i["code"]: i for i in audit.get("items") or []}
        if len(items) != len(audit.get("items") or []):
            raise ValueError(f"duplicate audit code {stem}")
        groups = topic_groups(items)
        signals = [f"{day} {signal}:00" for signal in SIGNALS[session]]
        start = stamp((history or {}).get("start"))
        for cutoff, n, topics, by_code in classify(rows, history, snapshot, start, signals):
            complete = complete_history(history, day, cutoff) and n > 0
            ready = bool(audit_time and audit_time[:10] == day and audit_time < cutoff)
            signal = cutoff[11:16]
            windows.append(dict(date=day, session=session, signal=signal, candidates=len(rows),
                                start=start, end=stamp((history or {}).get("end")),
                                loaded=(history or {}).get("n", 0), total=(history or {}).get("total", 0),
                                complete=int(complete), visible_cached=n, linked_stocks=len(by_code),
                                visible_topics=len(topics), audit_time=audit_time, audit_ready=int(ready)))
            for code, row in rows.items():
                item = items.get(code, {})
                theme = original_topic(item)
                legacy = old.get((day, session, code))
                inferred = theme or (legacy or {}).get("theme", "")
                risk, known, ident, mentions = by_code.get(code, ("none", "", "", 0))
                reason = decision(row, item, risk, complete, topics, theme)
                anchor, support = groups.get(code, ("", 0))
                alternate = (decision(row, item, risk, complete, topics, anchor)
                             if reason == "unknown_topic" and anchor else reason)
                recovered = (decision(row, item, risk, complete, topics, inferred)
                             if inferred != theme and reason == "unknown_topic" else reason)
                details.append(dict(date=day, session=session, signal=signal, code=code,
                                    anchor_ok=int(alternate == "pass"), anchor_theme=anchor, support=support,
                                    news_ok=int(reason == "pass"), reason=reason, audit_ready=int(ready),
                                    audit_time=audit_time, stage=row["stage"], theme=theme, inferred=inferred,
                                    risk=risk, known=known, example_id=ident, mentions=mentions,
                                    recovered=recovered, old_risk=(legacy or {}).get("risk", ""),
                                    old_reason=legacy_reason(row, legacy), old_entry=row["entry"]))
    write_csv(output / "results.csv", details, RESULT_FIELDS)
    write_csv(output / "windows.csv", windows)
    write_csv(output / "details.csv", details)
    write_csv(output / "recovered.csv",
              (dict(r, news_ok=int(r["recovered"] == "pass"), reason=r["recovered"]) for r in details),
              RESULT_FIELDS)
    for signal in sorted({r["signal"] for r in windows}):
        group = [r for r in details if r["signal"] == signal]
        w = [r for r in windows if r["signal"] == signal]
        print(signal, "windows", len(w), "complete", sum(r["complete"] for r in w),
              "audited", sum(r["audit_ready"] for r in w), "rows", len(group),
              "old risk differences", sum(bool(r["old_risk"]) and r["risk"] != r["old_risk"] for r in group),
              "recovered passes", sum(r["recovered"] == "pass" for r in group),
              dict(Counter(r["reason"] for r in group)))


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--candidate", type=Path, required=True)
    p.add_argument("--out", type=Path, required=True)
    p.add_argument("--supplement", type=Path)
    args = p.parse_args()
    replay(args.candidate, args.out, args.supplement or args.out.parent / "supplement")


if __name__ == "__main__":
    main()
