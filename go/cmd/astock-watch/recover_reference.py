"""Restore only the validated pre-match supplement. No price or selection requests."""
import re
import sys
import time
from pathlib import Path

sys.path.insert(0, "services")
import akshare_auction_service as adapter


def repair(day, prior, scratch):
    def in_window():
        now = adapter.opening_now()
        return now.date().isoformat() == day and "09:22:00" <= now.strftime("%H:%M:%S") < "09:24:25"

    if not in_window() or not prior or prior >= day:
        raise ValueError("outside recovery window or invalid trading day")
    scratch = Path(scratch)
    if adapter.warm_opening_symbols(scratch, day, time.monotonic() + 30) != prior:
        raise ValueError("wrong reference date")
    data = adapter.read_cache(scratch / "universe", day)
    rows = data["code_names"]
    if data["reference_date"] != prior or not 5000 <= len(rows) <= 7000:
        raise ValueError("reference incomplete")
    if len({r["code"] for r in rows}) != len(rows) or not all(
        re.fullmatch("[0-9]{6}", r["code"]) and adapter.has_resolved_stock_name(r["code"], r["name"])
        for r in rows
    ):
        raise ValueError("invalid reference rows")
    dest = adapter.DEFAULT_CACHE_DIR / "universe"
    path = adapter.cache_path(dest, day)
    cutoff = adapter.opening_now().replace(hour=9, minute=20, second=0, microsecond=0)
    if not in_window() or (path.exists() and path.stat().st_mtime >= cutoff.timestamp()):
        raise ValueError("late or fresh reference already present")
    adapter.write_cache(dest, day, data)
    if adapter.read_cache(dest, day) != data:
        raise ValueError("failed to verify repaired file")


if __name__ == "__main__":
    repair(*sys.argv[1:])
