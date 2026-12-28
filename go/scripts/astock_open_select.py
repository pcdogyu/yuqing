"""Offline selection for the live A-share rules, on already point-in-time inputs.

The caller prepares the pool, valid auction quotes, ex-dividend exclusions and
news_ok. At 09:27 use the preceding session's market and peer signals, today's
auction amount, and the auction gap for both move and impulse. The same scorer
can consume the older 09:45 features for a controlled comparison. No fill or
exit field is read here. All returns are percentage points, flow5 is in yuan.
"""

import math
from collections import Counter

import astock_robustness as robust
from astock_rebound import base, down_check, news, regime


_PREFIXES = ("000", "001", "002", "003", "300", "301", "600", "601", "603", "605", "688", "689")
_PLACEHOLDERS = {"金十数据", "金十快讯", "金十资讯", "金十全站", "金十期货", "资金流向", "市场要闻", "早间公告", "经济日报"}
_INVALID = ("?", "\ufffd", "数据整理", "资金监控", "融资融券", "盘前市场要闻", "快速", "盘中", "异动", "涨停",
            "跌停", "涨超", "跌超", "大涨", "大跌", "大幅", "高开", "低开", "拉升", "回调", "走强", "走弱",
            "封板", "冲高", "跳水", "活跃", "领涨", "领跌", "反弹", "回落")


def _finite(row, keys):
    return all(isinstance(row.get(k), (int, float)) and math.isfinite(row[k]) for k in keys)


def _candidate(row, signal):
    code = row.get("code")
    if (not isinstance(code, str) or len(code) != 6 or not code.isascii() or not code.isdigit()
            or not code.startswith(_PREFIXES) or code == "300059"):
        return None
    name = (row.get("name") or "").strip().removeprefix(code).strip()
    if (not name or name.isdigit() or name in _PLACEHOLDERS or "ST" in name.upper()
            or name.upper().startswith(("XD", "XR", "DR")) or any(s in name for s in _INVALID)):
        return None
    if row.get("stage") not in news.ALLOWED and row.get("stage") != news.VETO:
        return None
    if not _finite(row, ("flow5", "ret5", "move", "emotion", "evidence", "auction",
                         "peers", "strength", "breadth", "bounce")):
        return None
    if not (row.get("pool", True) and 0 < row["flow5"] < 1e8 and -10 <= row["ret5"] < 0
            and -8 < row["move"] < 8 and row["auction"] >= 0 and row["peers"] >= 10
            and 0 <= row["breadth"] <= 100):
        return None
    boards = row.get("boards")
    if isinstance(boards, str):
        boards = boards.split("|")
    if not boards or not all(isinstance(b, str) and b.strip() for b in boards):
        return None
    return dict(row, boards="|".join(boards), emotion=min(300, row["emotion"]),
                market=signal["market"], intraday=signal["intraday"])


def _matches(row, branch):
    if branch == "down":
        return row["strength"] > row["market"]
    if branch == "rotation":
        return (-2 < row["strength"] <= row["market"] and row["bounce"] > row["intraday"]
                and row["market"] < row["move"] <= 3 and _finite(row, ("impulse",))
                and row["impulse"] > 0)
    if row["breadth"] <= 50:
        return False
    if branch == "up":
        return True
    if not (row["strength"] > row["market"] and row["bounce"] > 0
            and 0 < row["move"] <= row["strength"]):
        return False
    return branch == "recovery" or (_finite(row, ("impulse",)) and robust.confirming(row))


def select(signal, session, rows, defense, recent, mode="live"):
    """Return independent selected rows and the live window reason.

    recent contains codes blocked by the calling strategy's own 90-session
    ledger. Only selected rows should be added to it. A missing news verdict
    consumes a slot, like an explicit veto. Modes early and confirm are
    separate morning-only experiments.
    """
    if mode not in ("live", "early", "confirm", "auction", "isolate"):
        raise ValueError("unknown selection mode")
    if session not in base.SESSIONS:
        return [], "invalid_period"
    defense = defense or "guarded"
    if defense not in ("guarded", "relative", "broad"):
        return [], "invalid_defense"
    if (not _finite(signal, ("market", "intraday", "ma20", "prior5", "up_votes"))
            or signal["up_votes"] not in range(4)):
        return [], "invalid_market"
    state, reason = regime.classify(signal, session, regime.SWITCH)
    branch = robust.extension(signal, session)
    if mode == "auction" and reason == "wait_pm" and signal["up_votes"] == 3:
        state, branch = "up", "auction"
    elif branch == "trend" or (branch == "early" and mode == "early"):
        state = "up"
    elif reason == "above_ma20" and signal["prior5"] < 0:
        state, branch = "up", "recovery"
    elif state == "pause":
        return [], reason
    else:
        branch = state

    rows = list(rows)
    counts = Counter(r.get("code") for r in rows)
    pool = [x for r in rows if counts[r.get("code")] == 1 and (x := _candidate(r, signal))]
    # The service checks the whole quote-qualified set before ranking and cooldown.
    missing = [r for r in pool if not r.get("event_checked", True)]
    if missing:
        if mode != "isolate" or len(missing) != 1 or len(pool) < 2:
            return [], "unverified_event"
        # Preserve the unknown stock's place in the queue and withhold it
        # even if all of its unrelated risk checks have succeeded.
        missing[0]["news_ok"] = False
    # This decision precedes confirmation, cooldown, risk checks and capacity.
    if state == "down" and not any(_matches(r, "down") for r in pool):
        branch = "rotation"
    confirm = mode == "confirm" and session == "morning" and state == "down"
    ranked = [r for r in pool if _matches(r, branch) and (not confirm or 0 <= r["move"] <= 2)]
    if branch == "auction":
        ranked = [r for r in ranked if r["move"] <= 3]
    ranked.sort(key=lambda r: (-r["emotion"], -r["evidence"], r["ret5"], -r["auction"], r["code"]))
    extra = branch != state
    capacity = 1 if extra else base.SESSIONS[session]
    picks, used, withheld = [], set(), 0
    for row in ranked:
        if row["code"] in recent:
            continue
        if (row.get("news_ok") is not True
                or (branch == "down" and down_check(row, defense, used) != "pass")):
            withheld += 1
        else:
            used.update(row["boards"].split("|"))
            pick = dict(row, state=state, branch=branch, extra=extra, profile=defense)
            pick["weight"] = robust.stake(pick, True)
            picks.append(pick)
        if len(picks) + withheld == capacity:
            break
    if picks:
        return picks, "selected"
    if withheld:
        return [], "withheld"
    return [], "cooldown" if ranked else "no_match"
