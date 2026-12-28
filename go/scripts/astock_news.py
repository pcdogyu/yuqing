"""Point-in-time news risk overlays for offline A-share research. See docs/astock-news.md."""

import argparse
import csv
import gzip
import json
import math
import re
from collections import defaultdict
from dataclasses import replace
from datetime import date, datetime
from pathlib import Path

import astock_regime as regime
import astock_replay as base
import astock_timing as timing


ALLOWED = {"selected", "ranking", "recent_recommendation"}
VETO = "negative_no_evidence"
RULES = ("guard", "previous", "reopen_all", "issuer_only", "exact", "count", "confirmed")
EXPLORATORY = ("guard_reserve", "issuer_only_reserve", "count_reserve",
               "issuer_only_cap", "count_cap")
MATERIAL = re.compile(
    r"立案(?:调查|告知|通知)|被立案|行政处罚|财务造假|重大违法|退市风险|终止上市|强制退市|"
    r"风险警示|债务违约|逾期未偿|破产(?:清算|重整)|重大诉讼|重大事故|停产整顿|"
    r"预亏|亏损|转亏|净利(?:润)?(?:为|约|达|[:：])?\s*[-负]\d|"
    r"计提.{0,10}减值准备|(?:拟|计划|将|预披露)减持|终止(?:重大资产重组|收购)"
)
PROFIT_DROP = re.compile(r"净利(?:润)?(?:(?!营收|收入|增长|增加|上涨).){0,24}?"
                         r"(?:下滑|下降|减少|下跌|降幅|大降|降)\s*"
                         r"(\d+(?:\.\d+)?)\s*[%％]")
CAUTION = re.compile(
    r"分行.{0,22}(?:罚|处罚)|被罚|遭罚|罚款|减值计提增加|评级.{0,6}(?:下调|调低)|"
    r"下调评级|折价成交|大宗交易.{0,40}折价|减持|诉讼|仲裁|终止.{0,12}(?:发行|项目)|"
    r"(?:项目|重组).{0,8}终止|监管函|警示函|跌停|跳水|暴跌|大跌|领跌|跌超"
)
AMBIGUOUS = re.compile(r"否认|未发现|未收到|澄清|不涉及|不存在|并无|未被|撤销|扭亏|"
    r"不再|终止减持|取消减持|传言|传闻|分行|支行|研报|分析师|亏损收窄|上年同期亏损")
SPLIT = re.compile(r"[。！？；;\n]")
LEVEL = {"none": 0, "review": 1, "material": 2}


def key(row):
    return row["date"], row["session"], row["code"]


def classify_article(name, code, article):
    """Conservative heuristics on title and summary. Tags alone cannot establish causation."""
    issuer = re.compile(rf"{re.escape(name)}|(?<!\d){re.escape(code)}(?!\d)", re.I)
    risk = "none"
    for text in (article["title"], article["summary"]):
        for sentence in SPLIT.split(text):
            if not issuer.search(sentence):
                continue
            # Require a close link within a clause, especially in multi-stock roundups.
            for clause in re.split(r"[，,]", sentence):
                if not issuer.search(clause):
                    continue
                hard = MATERIAL.search(clause) or any(
                    float(v) >= 30 for v in PROFIT_DROP.findall(clause))
                if hard and not AMBIGUOUS.search(sentence):
                    return "material"
                if hard or CAUTION.search(clause) or PROFIT_DROP.search(clause):
                    risk = "review"
            if MATERIAL.search(sentence) or PROFIT_DROP.search(sentence) or CAUTION.search(sentence):
                risk = "review"
    # An adverse headline with only a tag or a separate mention needs verification.
    title = article["title"]
    if MATERIAL.search(title) or PROFIT_DROP.search(title) or CAUTION.search(title):
        risk = "review"
    if issuer.search(title):
        # A report may identify the issuer in its headline only. Do not ascribe a
        # separate sentence to that company without a second check.
        for sentence in SPLIT.split(article["summary"]):
            if MATERIAL.search(sentence) or PROFIT_DROP.search(sentence) or CAUTION.search(sentence):
                return "review"
    return risk


def timestamp(value):
    return datetime.strptime(value, "%Y-%m-%d %H:%M:%S")


def screen_window(rows, packet):
    """All times are local exchange time. 'known' includes last update and capture."""
    first = rows[0]
    identity = first["date"], first["session"]
    entry = timestamp(first["date"] + " " + first["entry"] + ":00")
    start = timestamp(packet["start"])
    if (identity != (packet["date"], packet["session"])
            or packet["asof"] != first["date"] + " " + first["asof"]
            or timestamp(packet["entry"]) != entry or start >= entry):
        raise ValueError(f"misaligned news window {identity}")
    complete = (packet["loaded"] == packet["total"] > 0 and timestamp(packet["end"]) >= entry)
    universe = {r["code"]: r for r in rows if r["pool"]}
    mentions = defaultdict(list)
    seen = set()
    for a in packet["articles"]:
        if a["id"] in seen:
            raise ValueError(f"duplicate article {identity} {a['id']}")
        seen.add(a["id"])
        known = timestamp(a["known"])
        if not (start <= timestamp(a["captured"]) <= known < entry
                and timestamp(a["published"]) <= known):
            raise ValueError(f"invalid or future article {identity} {a['id']}")
        for code in set(a["stocks"]):
            row = universe[code]
            risk = classify_article(row["name"], code, a)
            mentions[code].append((risk, a))
    for code, row in universe.items():
        sources = mentions[code]
        risk, article = max(sources, key=lambda item: LEVEL[item[0]], default=("none", {}))
        yield dict(date=first["date"], session=first["session"], code=code, name=row["name"],
                   stage=row["stage"], complete=complete, mentions=len(sources), risk=risk,
                   example_id=article.get("id"), known=article.get("known"))


def collect(windows, directory):
    audit = {}
    with (directory / "audit.csv").open(encoding="utf-8-sig", newline="") as f:
        for row in csv.DictReader(f):
            if key(row) in audit:
                raise ValueError(f"duplicate audit {key(row)}")
            for field in ("strong", "total", "expected", "actual", "anchors",
                          "articles", "matched", "keywords", "found_kw"):
                row[field] = int(row[field])
            audit[key(row)] = row
    screened, seen = {}, set()
    with gzip.open(directory / "news.jsonl.gz", "rt", encoding="utf-8") as stream:
        for line in stream:
            packet = json.loads(line)
            window = packet["date"], packet["session"]
            if window not in windows:
                continue
            if window in seen:
                raise ValueError(f"duplicate news window {window}")
            seen.add(window)
            for row in screen_window(windows[window], packet):
                identity = key(row)
                if identity not in audit:
                    raise ValueError(f"missing audit {identity}")
                screened[identity] = dict(audit[identity], **row)
    if seen != set(windows):
        raise ValueError("missing news windows")
    return screened


def decide(rule, row, info):
    """Return the reason before ranking. No forward price fields are used."""
    stage = row["stage"]
    if rule not in RULES:
        raise ValueError(rule)
    if rule == "previous":
        return "pass"
    if rule == "guard":
        return "pass" if stage in ALLOWED else "original"
    if stage not in ALLOWED and stage != VETO:
        return "original"
    if rule == "reopen_all":
        return "pass"
    if not info["complete"]:
        return "incomplete"
    if info["risk"] != "none":
        return info["risk"]
    if stage in ALLOWED:
        return "pass"
    if row["news"] != 0 or info["strong"] != 0 or info["total"] != 0 or info["expected"] <= 0:
        return "unresolved_evidence"
    if rule == "issuer_only":
        return "pass"
    if not info["theme"] or info["actual"] != info["expected"]:
        return "unverified_topic"
    exact = (info["articles"] == info["matched"] > 0
             and info["keywords"] == info["found_kw"] > 0)
    if info["anchors"] <= 0 and not exact:
        return "unverified_topic"
    if rule == "exact" and not exact:
        return "partial_topic"
    if rule == "confirmed" and (row["bounce"] is None or row["bounce"] <= 0):
        return "weak_peers"
    return "pass"


def replay(windows, members, quotes, evidence, cost=.20):
    withheld = []

    def allow(policy, row):
        if policy.name == "guard_reserve":
            return row["stage"] in ALLOWED
        if policy.name.endswith("_reserve"):
            return row["stage"] in ALLOWED or row["stage"] == VETO
        if policy.name.endswith("_cap") and row["stage"] == VETO and row["move"] > 3:
            return False
        reason = decide(policy.name.removesuffix("_cap"), row, evidence[key(row)])
        return reason == "pass"

    def approve(policy, row):
        if not policy.name.endswith("_reserve"):
            return True
        info = evidence[key(row)]
        check = "issuer_only" if policy.name == "guard_reserve" else policy.name.removesuffix("_reserve")
        reason = decide(check, row, info)
        if reason != "pass":
            withheld.append(dict(rule=policy.name, reason=reason, **info))
        return reason == "pass"

    configs = [replace(regime.SWITCH, name=rule) for rule in RULES + EXPLORATORY]
    result = regime.replay(windows, members, quotes, configs, cost, allow=allow, approve=approve)
    for row in result["trades"]:
        row.update(evidence[key(row)])
    result["evidence"] = [evidence[k] for k in sorted(evidence)]
    result["withheld"] = withheld
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("dataset", type=Path)
    parser.add_argument("news", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--through", type=date.fromisoformat, required=True)
    parser.add_argument("--cost", type=float, default=.20)
    args = parser.parse_args()
    if not math.isfinite(args.cost) or args.cost < 0:
        parser.error("invalid cost")
    windows = base.read_panel(args.dataset / "panel.csv", str(args.through))
    if not windows:
        parser.error("empty panel")
    evidence = collect(windows, args.news)
    results = replay(windows, *timing.load_inputs(args.dataset), evidence, args.cost)
    args.output.mkdir(parents=True, exist_ok=True)
    for name, rows in results.items():
        base.write_csv(args.output / (name + ".csv"), rows)


if __name__ == "__main__":
    main()
