#!/usr/bin/env python3
"""Read-only local AI agent status inspector combining agentsview API/DB,
Antigravity CLI real-time summary state, and Linux /proc snapshots."""

from __future__ import annotations

import argparse
import contextlib
import datetime as dt
import glob
import http.client
import json
import os
import pathlib
import shutil
import sqlite3
import subprocess
import sys
import urllib.parse
import urllib.request
from collections import defaultdict
from typing import Any

_HTTP_ERRORS = (OSError, http.client.HTTPException, ValueError)
_DB_ERRORS = (sqlite3.Error, OSError)


def _sqlite_ro_uri(path: str) -> str:
    """Build a percent-encoded SQLite read-only file URI safe for `#`/`?` paths."""
    return f"{pathlib.Path(os.path.abspath(path)).as_uri()}?mode=ro"

DEFAULT_API_BASE = os.environ.get("AGENTSVIEW_API_URL", "http://127.0.0.1:8080")
DEFAULT_DATA_DIR = os.environ.get("AGENTSVIEW_DATA_DIR", os.path.expanduser("~/.agentsview"))
DEFAULT_AGY_DIR = os.environ.get("ANTIGRAVITY_CLI_DIR", os.path.expanduser("~/.gemini/antigravity-cli"))


def http_get_json(url: str, timeout: float = 15.0) -> Any:
    req = urllib.request.Request(url, headers={"Accept": "application/json"})
    if url.startswith(("http://127.0.0.1", "http://localhost", "http://[::1]")):
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        with opener.open(req, timeout=timeout) as resp:
            return json.load(resp)
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.load(resp)


def safe_read_text(path: str) -> str:
    try:
        with open(path, "r", encoding="utf-8", errors="replace") as fh:
            return fh.read().strip()
    except OSError:
        return ""


def extract_usage_pricing_summary(usage_summary: dict[str, Any] | None) -> dict[str, Any]:
    """Extract real catalog-resolved 30d costs and genuinely unmatched models
    from `/api/v1/usage/summary`.

    Raw `usage_events.cost_microdollars` only carries provider-reported cost;
    models priced via the catalog/aliases have NULL there, so unpriced
    detection must inspect `pricing.models[*].resolutions[*].matched_pattern`.
    """
    if not isinstance(usage_summary, dict):
        return {}

    totals = usage_summary.get("totals") or {}
    total_micro = (totals.get("totalCost") or {}).get("microdollars")
    total_cost_usd = round(total_micro / 1_000_000.0, 2) if isinstance(total_micro, (int, float)) else None

    cost_by_agent = []
    for row in usage_summary.get("agentTotals") or []:
        micro = (row.get("cost") or {}).get("microdollars") or 0
        cost_by_agent.append(
            {
                "agent": row.get("agent") or "unknown",
                "cost_usd": round(micro / 1_000_000.0, 2),
                "input_m": round((row.get("inputTokens") or 0) / 1e6, 1),
                "cache_read_m": round((row.get("cacheReadTokens") or 0) / 1e6, 1),
                "output_m": round((row.get("outputTokens") or 0) / 1e6, 1),
            }
        )
    cost_by_agent.sort(key=lambda item: -item["cost_usd"])

    model_totals_by_name: dict[str, dict[str, Any]] = {}
    for row in usage_summary.get("modelTotals") or []:
        name = row.get("model")
        if name:
            model_totals_by_name[name] = row

    unpriced_models = []
    pricing_models = (usage_summary.get("pricing") or {}).get("models") or {}
    if isinstance(pricing_models, dict):
        for model_name, info in sorted(pricing_models.items()):
            resolutions = (info or {}).get("resolutions") or []
            if any(res.get("matched_pattern") is None for res in resolutions):
                mt = model_totals_by_name.get(model_name, {})
                unpriced_models.append(
                    {
                        "model": model_name,
                        "input_m": round((mt.get("inputTokens") or 0) / 1e6, 2),
                        "cache_read_m": round((mt.get("cacheReadTokens") or 0) / 1e6, 2),
                        "output_m": round((mt.get("outputTokens") or 0) / 1e6, 2),
                    }
                )
    unpriced_models.sort(
        key=lambda item: -(item["input_m"] + item["cache_read_m"] + item["output_m"])
    )

    return {
        "total_cost_usd": total_cost_usd,
        "cost_by_agent": cost_by_agent,
        "unpriced_models": unpriced_models,
    }


_DAEMON_SUBCOMMANDS = frozenset({"app-server", "mcp-server", "serve", "proxy"})


def is_daemon_args(args: str) -> bool:
    tokens = args.split()
    return any(tok in _DAEMON_SUBCOMMANDS for tok in tokens[1:])


def detect_home_dir_agents(
    categories: dict[str, dict[str, Any]],
    home_dir: str | None = None,
) -> list[dict[str, Any]]:
    """Return interactive coding-agent processes launched directly in `$HOME`."""
    resolved_home = os.path.normpath(home_dir or os.path.expanduser("~"))
    flagged: list[dict[str, Any]] = []
    for cat in ("codex", "claude", "antigravity-cli"):
        entry = categories.get(cat) or {}
        for proc in entry.get("pids") or []:
            if proc.get("is_daemon"):
                continue
            cwd = proc.get("cwd") or ""
            if cwd and os.path.normpath(cwd) == resolved_home:
                flagged.append(
                    {
                        "pid": proc["pid"],
                        "agent": cat,
                        "etime": proc.get("etime", ""),
                        "cwd": cwd,
                    }
                )
    flagged.sort(key=lambda item: item["pid"])
    return flagged


def collect_agentsview_state(
    api_base: str,
    data_dir: str,
    tz: str,
    focus_project: str = "",
    default_home_data_dir: str | None = None,
) -> dict[str, Any]:
    out: dict[str, Any] = {"api_base": api_base, "data_dir": data_dir}
    daemon_up = False
    try:
        out["ping"] = http_get_json(f"{api_base}/api/ping", timeout=5.0)
        daemon_up = True
    except _HTTP_ERRORS as exc:
        out["ping_error"] = str(exc)

    if daemon_up:
        try:
            out["sync_status"] = http_get_json(f"{api_base}/api/v1/sync/status", timeout=5.0)
        except _HTTP_ERRORS as exc:
            out["sync_status_error"] = str(exc)

        today = dt.datetime.now().strftime("%Y-%m-%d")
        week_ago = (dt.datetime.now() - dt.timedelta(days=7)).strftime("%Y-%m-%d")
        month_ago = (dt.datetime.now() - dt.timedelta(days=30)).strftime("%Y-%m-%d")
        tz_q = urllib.parse.quote(tz, safe="")
        qs_common = f"timezone={tz_q}&include_one_shot=true&include_automated=true&automated_scope=all"

        try:
            out["activity_today"] = http_get_json(
                f"{api_base}/api/v1/activity/report?date={today}&timezone={tz_q}",
                timeout=20.0,
            )
        except _HTTP_ERRORS as exc:
            out["activity_today_error"] = str(exc)

        try:
            out["signals_7d"] = http_get_json(
                f"{api_base}/api/v1/analytics/signals?from={week_ago}&to={today}&{qs_common}",
                timeout=15.0,
            )
        except _HTTP_ERRORS as exc:
            out["signals_7d_error"] = str(exc)

        try:
            usage_30d = http_get_json(
                f"{api_base}/api/v1/usage/summary?from={month_ago}&to={today}&timezone={tz_q}",
                timeout=25.0,
            )
            out["usage_30d"] = extract_usage_pricing_summary(usage_30d)
        except _HTTP_ERRORS as exc:
            out["usage_30d_error"] = str(exc)

        if focus_project:
            proj_q = urllib.parse.quote(focus_project, safe="")
            try:
                out["focus_project"] = focus_project
                out["focus_project_signals_7d"] = http_get_json(
                    f"{api_base}/api/v1/analytics/signals?project={proj_q}&from={week_ago}&to={today}&{qs_common}",
                    timeout=15.0,
                )
            except _HTTP_ERRORS as exc:
                out["focus_project_signals_7d_error"] = str(exc)

    db_path = os.path.join(data_dir, "sessions.db")
    if os.path.exists(data_dir):
        try:
            usage = shutil.disk_usage(data_dir)
            if usage.total > 0:
                # Match `df` non-root capacity (used / (used + available)) so
                # ext4 root-reserved blocks do not under-report pressure.
                avail = usage.free
                if hasattr(os, "statvfs"):
                    vfs = os.statvfs(data_dir)
                    avail = vfs.f_bavail * vfs.f_frsize
                denom = usage.used + avail
                used_pct = round(100.0 * usage.used / denom, 1) if denom > 0 else 0.0
                out["disk"] = {
                    "used_pct": used_pct,
                    "free_gb": round(avail / (1024**3), 1),
                    "total_gb": round(usage.total / (1024**3), 1),
                }
        except OSError:
            pass
    home_default = (
        default_home_data_dir
        if default_home_data_dir is not None
        else os.path.expanduser("~/.agentsview")
    )
    shadow_db_path = os.path.join(home_default, "sessions.db")
    if (
        home_default
        and os.path.realpath(data_dir) != os.path.realpath(home_default)
        and os.path.exists(shadow_db_path)
    ):
        try:
            out["shadow_db"] = {
                "path": shadow_db_path,
                "size_mb": round(os.path.getsize(shadow_db_path) / (1024 * 1024), 1),
            }
        except OSError:
            pass
    if os.path.exists(db_path):
        try:
            with contextlib.closing(
                sqlite3.connect(_sqlite_ro_uri(db_path), uri=True, timeout=5.0)
            ) as conn:
                cur = conn.cursor()
                out["db_size_mb"] = round(os.path.getsize(db_path) / (1024 * 1024), 1)
                wal_path = db_path + "-wal"
                if os.path.exists(wal_path):
                    out["wal_size_mb"] = round(os.path.getsize(wal_path) / (1024 * 1024), 1)
                else:
                    out["wal_size_mb"] = 0.0
                out["ghost_implicit_agy"] = cur.execute(
                    """
                    SELECT COUNT(*) FROM sessions
                    WHERE deleted_at IS NULL AND agent = 'antigravity-cli'
                      AND id LIKE 'antigravity-cli:implicit-%' AND message_count = 0
                    """
                ).fetchone()[0]
                out["sessions_by_agent"] = [
                    {"agent": r[0], "total": r[1], "active_24h": r[2], "grade_df": r[3]}
                    for r in cur.execute(
                        """
                        WITH recent_24h AS (
                            SELECT DISTINCT session_id FROM messages
                            WHERE timestamp >= datetime('now', '-1 day')
                        )
                        SELECT s.agent,
                               COUNT(*),
                               SUM(CASE WHEN r.session_id IS NOT NULL THEN 1 ELSE 0 END),
                               SUM(CASE WHEN s.health_grade IN ('D','F') THEN 1 ELSE 0 END)
                        FROM sessions s
                        LEFT JOIN recent_24h r ON r.session_id = s.id
                        WHERE s.deleted_at IS NULL
                          AND NOT (s.agent = 'antigravity-cli' AND s.id LIKE 'antigravity-cli:implicit-%' AND s.message_count = 0)
                        GROUP BY s.agent
                        ORDER BY COUNT(*) DESC
                        """
                    )
                ]
                out["friction_summary"] = {
                    "findings": cur.execute("SELECT COUNT(*) FROM friction_findings").fetchone()[0],
                    "patterns": cur.execute("SELECT COUNT(*) FROM friction_patterns").fetchone()[0],
                    "frustration_sessions_30d": cur.execute(
                        """
                        SELECT COUNT(*) FROM session_frustration_markers f
                        JOIN sessions s ON s.id = f.session_id
                        WHERE s.deleted_at IS NULL AND f.count > 0
                          AND s.ended_at >= datetime('now', '-30 days')
                        """
                    ).fetchone()[0],
                    "skipped_files": cur.execute("SELECT COUNT(*) FROM skipped_files").fetchone()[0],
                }
                giant_row = cur.execute(
                    """
                    SELECT COUNT(*),
                           ROUND(COALESCE(SUM(tc.result_content_length), 0) / 1048576.0, 2),
                           ROUND(COALESCE(MAX(tc.result_content_length), 0) / 1024.0, 1)
                    FROM messages m
                    JOIN tool_calls tc ON tc.message_id = m.id
                    JOIN sessions s ON s.id = m.session_id
                    WHERE m.timestamp >= datetime('now', '-7 days')
                      AND s.deleted_at IS NULL
                      AND COALESCE(tc.result_content_length, 0) >= 102400
                    """
                ).fetchone()
                out["polling_and_bloat_7d"] = {
                    "codex_wait_sleep_calls": cur.execute(
                        """
                        SELECT COUNT(*)
                        FROM messages m
                        JOIN tool_calls tc ON tc.message_id = m.id
                        JOIN sessions s ON s.id = m.session_id
                        WHERE m.timestamp >= datetime('now', '-7 days')
                          AND s.deleted_at IS NULL AND s.agent = 'codex'
                          AND tc.tool_name IN ('wait', 'sleep', 'write_stdin')
                        """
                    ).fetchone()[0],
                    "high_compaction_sessions": cur.execute(
                        """
                        SELECT COUNT(*) FROM sessions s
                        WHERE s.deleted_at IS NULL
                          AND COALESCE(s.compaction_count, 0) >= 10
                          AND EXISTS (
                              SELECT 1 FROM messages m
                              WHERE m.session_id = s.id AND m.timestamp >= datetime('now', '-7 days')
                          )
                        """
                    ).fetchone()[0],
                    "giant_tool_outputs_100k": {
                        "calls": giant_row[0] if giant_row else 0,
                        "total_mb": giant_row[1] if giant_row else 0.0,
                        "max_kb": giant_row[2] if giant_row else 0.0,
                    },
                }
                out["bloat_alerts_48h"] = [
                    {
                        "id": r[0],
                        "agent": r[1],
                        "project": r[2] or "",
                        "grade": r[3] or "-",
                        "messages": r[4],
                        "compactions": r[5],
                        "peak_ctx_k": round((r[6] or 0) / 1000.0, 1),
                        "ended_at": r[7],
                    }
                    for r in cur.execute(
                        """
                        SELECT s.id, s.agent, s.project, s.health_grade, s.message_count,
                               COALESCE(s.compaction_count, 0), COALESCE(s.peak_context_tokens, 0),
                               s.ended_at
                        FROM sessions s
                        WHERE s.deleted_at IS NULL
                          AND (COALESCE(s.compaction_count, 0) >= 3 OR COALESCE(s.peak_context_tokens, 0) >= 400000)
                          AND EXISTS (
                              SELECT 1 FROM messages m
                              WHERE m.session_id = s.id AND m.timestamp >= datetime('now', '-48 hours')
                          )
                        ORDER BY COALESCE(s.peak_context_tokens, 0) DESC, COALESCE(s.compaction_count, 0) DESC
                        LIMIT 8
                        """
                    )
                ]
                out["friction_24h_by_kind"] = dict(
                    cur.execute(
                        """
                        SELECT kind, COUNT(*) FROM friction_findings
                        WHERE occurred_at >= datetime('now', '-24 hours')
                        GROUP BY kind
                        ORDER BY COUNT(*) DESC
                        """
                    ).fetchall()
                )
                out["top_friction_patterns_7d"] = [
                    {
                        "kind": r[0],
                        "occurrences": r[1],
                        "sessions": r[2],
                        "last_seen": r[3],
                        "title": (r[4] or "").replace("\n", " ")[:100],
                    }
                    for r in cur.execute(
                        """
                        SELECT kind, occurrence_count, session_count, last_seen_date, title
                        FROM friction_patterns
                        WHERE last_seen_date >= date('now', '-7 days')
                        ORDER BY session_count DESC, occurrence_count DESC
                        LIMIT 5
                        """
                    )
                ]
                out["output_tokens_30d_by_agent"] = [
                    {"agent": r[0], "messages": r[1], "output_m": r[2]}
                    for r in cur.execute(
                        """
                        SELECT s.agent, COUNT(*), ROUND(SUM(COALESCE(m.output_tokens, 0))/1e6, 2)
                        FROM messages m JOIN sessions s ON s.id = m.session_id
                        WHERE s.deleted_at IS NULL AND s.started_at >= datetime('now', '-30 days')
                          AND COALESCE(m.output_tokens, 0) > 0
                        GROUP BY s.agent
                        ORDER BY SUM(COALESCE(m.output_tokens, 0)) DESC
                        """
                    )
                ]
        except _DB_ERRORS as exc:
            out["db_error"] = str(exc)
    return out


def collect_agy_live_state(agy_dir: str) -> dict[str, Any]:
    sum_db = os.path.join(agy_dir, "conversation_summaries.db")
    if not os.path.exists(sum_db):
        return {"available": False}
    try:
        with contextlib.closing(
            sqlite3.connect(_sqlite_ro_uri(sum_db), uri=True, timeout=3.0)
        ) as conn:
            cur = conn.cursor()
            rows = cur.execute(
                """
                SELECT conversation_id, title, status, not_fully_idle, killed,
                       step_count, last_modified_time
                FROM conversation_summaries
                WHERE not_fully_idle != 0
                   OR last_modified_time >= datetime('now', '-30 minutes')
                ORDER BY last_modified_time DESC
                LIMIT 20
                """
            ).fetchall()
        return {
            "available": True,
            "not_fully_idle_count": sum(1 for r in rows if r[3]),
            "recent_or_busy": [
                {
                    "id": r[0],
                    "title": (r[1] or "")[:60],
                    "status": r[2],
                    "not_fully_idle": bool(r[3]),
                    "killed": bool(r[4]),
                    "steps": r[5],
                    "last_modified_time": r[6],
                }
                for r in rows
            ],
        }
    except _DB_ERRORS as exc:
        return {"available": True, "error": str(exc)}


def classify_proc(comm: str, args: str) -> str | None:
    if "agentsview" in args and "serve" in args:
        return "agentsview"
    if "/agy.orig" in args:
        return "antigravity-cli"
    if "/claude " in args or comm == "claude":
        return "claude"
    if "/codex-code-mode-host" in args:
        return "codex-code-mode-host"
    if "@openai/codex" in args or args.endswith("/codex") or comm == "codex":
        return "codex"
    if "/opencode " in args or comm == "opencode":
        return "opencode"
    if "/.qoder-server/" in args or "Qoder" in args:
        return "qoder"
    if "hermes-agent" in args and "hermes" in args:
        return "hermes"
    if "opencodereview" in args or "/ocr viewer" in args:
        return "opencodereview"
    if ".cache/bazel" in args or comm.startswith("bazel("):
        return "bazel-jvm-pool"
    return None


def collect_os_state() -> dict[str, Any]:
    ps_out = subprocess.check_output(
        ["ps", "-eo", "pid,ppid,pcpu,rss,etime,stat,comm,args"],
        text=True,
    ).splitlines()[1:]

    uid = os.getuid()
    max_watches = int(safe_read_text("/proc/sys/fs/inotify/max_user_watches") or "0")
    watch_by_pid: dict[int, int] = {}
    total_watches = 0
    for proc_path in glob.glob("/proc/[0-9]*"):
        try:
            if os.stat(proc_path).st_uid != uid:
                continue
            pid = int(proc_path.rsplit("/", 1)[-1])
            count = 0
            for fd in os.listdir(f"{proc_path}/fdinfo"):
                try:
                    with open(f"{proc_path}/fdinfo/{fd}", "r", errors="replace") as fh:
                        for line in fh:
                            if line.startswith("inotify "):
                                count += 1
                except OSError:
                    pass
            if count > 0:
                watch_by_pid[pid] = count
                total_watches += count
        except OSError:
            continue

    by_cat: dict[str, dict[str, Any]] = defaultdict(
        lambda: {"count": 0, "cpu_pct": 0.0, "rss_mb": 0.0, "watches": 0, "pids": []}
    )
    orphans: list[dict[str, Any]] = []
    inotify_hogs: list[dict[str, Any]] = []

    for line in ps_out:
        parts = line.split(None, 7)
        if len(parts) < 8 or not parts[0].isdigit():
            continue
        pid, ppid = int(parts[0]), int(parts[1])
        pcpu, rss_kb = float(parts[2]), int(parts[3])
        etime, _stat, comm, args = parts[4], parts[5], parts[6], parts[7]
        cwd = ""
        try:
            cwd = os.readlink(f"/proc/{pid}/cwd")
        except OSError:
            pass

        watches = watch_by_pid.get(pid, 0)
        if watches >= 10000:
            inotify_hogs.append({"pid": pid, "comm": comm, "watches": watches, "cwd": cwd})

        if ppid == 1 and (
            "(deleted)" in cwd
            or ("http.server" in args and "0.0.0.0" in args)
            or ".claude/shell-snapshots/" in args
        ):
            orphans.append({"pid": pid, "etime": etime, "comm": comm, "cwd": cwd, "cmd": args[:100]})

        cat = classify_proc(comm, args)
        if not cat:
            continue
        entry = by_cat[cat]
        entry["count"] += 1
        entry["cpu_pct"] = round(entry["cpu_pct"] + pcpu, 1)
        entry["rss_mb"] = round(entry["rss_mb"] + rss_kb / 1024.0, 1)
        entry["watches"] += watches
        if len(entry["pids"]) < 20:
            entry["pids"].append(
                {
                    "pid": pid,
                    "cpu_pct": pcpu,
                    "rss_mb": round(rss_kb / 1024.0, 1),
                    "etime": etime,
                    "cwd": cwd,
                    "is_daemon": is_daemon_args(args),
                }
            )

    load_parts = safe_read_text("/proc/loadavg").split()[:3]
    categories = dict(sorted(by_cat.items(), key=lambda kv: -kv[1]["rss_mb"]))
    return {
        "loadavg": load_parts,
        "inotify": {
            "user_watches": total_watches,
            "max_user_watches": max_watches,
            "utilization_pct": round(100.0 * total_watches / max_watches, 1) if max_watches else 0.0,
            "hogs": sorted(inotify_hogs, key=lambda item: -item["watches"]),
        },
        "categories": categories,
        "home_dir_agents": detect_home_dir_agents(categories),
        "orphan_warnings": orphans,
    }


def render_text(report: dict[str, Any]) -> None:
    av = report["agentsview"]
    os_st = report["os"]
    agy = report["agy_live"]

    ping = av.get("ping", {})
    print(f"=== AgentsView Status ({report['generated_at']}) ===")
    wal_mb = av.get("wal_size_mb")
    wal_str = f" wal={wal_mb}MB" if isinstance(wal_mb, (int, float)) and wal_mb > 0 else ""
    disk = av.get("disk") or {}
    disk_str = (
        f" disk={disk['used_pct']}%({disk['free_gb']}GB free)"
        if isinstance(disk.get("used_pct"), (int, float))
        else ""
    )
    if ping:
        print(
            f"  Daemon: pid={ping.get('pid')} version={ping.get('version')} "
            f"healthy={ping.get('healthy')} db={av.get('db_size_mb', '?')}MB{wal_str}{disk_str}"
        )
    else:
        print(f"  Daemon: UNREACHABLE ({av.get('ping_error', 'unknown')}) db={av.get('db_size_mb', '?')}MB{wal_str}{disk_str}")

    storage_warnings: list[str] = []
    if isinstance(disk.get("used_pct"), (int, float)) and disk["used_pct"] >= 80.0:
        storage_warnings.append(
            f"data_dir filesystem {disk['used_pct']}% full ({disk['free_gb']}GB free of {disk['total_gb']}GB)"
        )
    if isinstance(wal_mb, (int, float)) and wal_mb >= 128.0:
        storage_warnings.append(f"large WAL file ({wal_mb}MB); check for sync churn or pinned readers")
    shadow = av.get("shadow_db")
    if isinstance(shadow, dict):
        storage_warnings.append(
            f"duplicate default-dir archive at {shadow['path']} ({shadow['size_mb']}MB)"
        )
    for warn in storage_warnings:
        print(f"  WARNING: {warn}")

    act = av.get("activity_today")
    if isinstance(act, dict):
        totals = act.get("totals") or {}
        sessions = totals.get("sessions")
        agent_min = totals.get("agent_minutes")
        active_min = totals.get("active_minutes")
        micro = (totals.get("cost") or {}).get("microdollars")
        cost_str = f"${micro / 1_000_000:.2f}" if isinstance(micro, (int, float)) else "-"
        peak_agents = (act.get("peak") or {}).get("agents")
        agent_min_str = f"{agent_min:.1f}" if isinstance(agent_min, (int, float)) else "-"
        active_min_str = f"{active_min:.1f}" if isinstance(active_min, (int, float)) else "-"
        print(
            f"  Today: sessions={sessions} agent_min={agent_min_str} "
            f"active_min={active_min_str} peak_concurrency={peak_agents} cost={cost_str}"
        )

    sig = av.get("signals_7d")
    if isinstance(sig, dict):
        th = sig.get("tool_health", {})
        ch = sig.get("context_health", {})
        qh = (sig.get("quality_health") or {}).get("totals", {})
        print(
            f"  7d Health: avg_score={sig.get('avg_health_score')} "
            f"grades={sig.get('grade_distribution')} "
            f"tool_fail_rate={th.get('failure_rate')}% "
            f"avg_compactions={ch.get('avg_compaction_count')} "
            f"loops={qh.get('runaway_tool_loop_count')}"
        )

    fsig = av.get("focus_project_signals_7d")
    if isinstance(fsig, dict):
        pname = av.get("focus_project", "project")
        print(
            f"  7d {pname}: avg_score={fsig.get('avg_health_score')} "
            f"grades={fsig.get('grade_distribution')} "
            f"dup_prompts={((fsig.get('quality_health') or {}).get('totals') or {}).get('duplicate_prompt_count')}"
        )

    print("\n=== Archived Sessions by Agent (excluding 0-msg implicit ghosts) ===")
    for row in av.get("sessions_by_agent", []):
        print(
            f"  {row['agent']:18s} total={row['total']:5d}  "
            f"active_24h={row['active_24h']:3d}  grade_D/F={row['grade_df']:3d}"
        )
    if av.get("ghost_implicit_agy"):
        print(f"  (filtered 0-msg antigravity-cli:implicit-* ghosts: {av['ghost_implicit_agy']})")

    fr = av.get("friction_summary")
    pb = av.get("polling_and_bloat_7d")
    if isinstance(fr, dict) or isinstance(pb, dict):
        print("\n=== Quality & Efficiency Watch ===")
        if isinstance(fr, dict):
            print(
                f"  Friction: findings={fr.get('findings')} patterns={fr.get('patterns')}  "
                f"frustration_30d={fr.get('frustration_sessions_30d')}  skipped_files={fr.get('skipped_files')}"
            )
        if isinstance(pb, dict):
            giant = pb.get("giant_tool_outputs_100k") or {}
            giant_str = ""
            if giant.get("calls"):
                giant_str = (
                    f"  giant_outputs>=100KB={giant['calls']} "
                    f"({giant['total_mb']}MB, max={giant['max_kb']}KB)"
                )
            print(
                f"  7d Risk:  codex_wait/sleep/write_stdin={pb.get('codex_wait_sleep_calls')}  "
                f"sessions_compactions>=10={pb.get('high_compaction_sessions')}{giant_str}"
            )
        u30 = av.get("usage_30d") or {}
        if u30:
            tot_cost = u30.get("total_cost_usd")
            by_agent = u30.get("cost_by_agent") or []
            if by_agent:
                cost_parts = ", ".join(
                    f"{r['agent']}=${r['cost_usd']:.2f}" for r in by_agent[:6]
                )
                tot_prefix = f"${tot_cost:.2f}" if isinstance(tot_cost, (int, float)) else "-"
                print(f"  30d Cost ({tot_prefix}): {cost_parts}")
            unpriced = u30.get("unpriced_models") or []
            if unpriced:
                for u in unpriced[:6]:
                    print(
                        f"  Unpriced(30d): {u['model']:26s} "
                        f"in={u['input_m']:6.2f}M  cache_read={u['cache_read_m']:7.2f}M  out={u['output_m']:5.2f}M"
                    )
            else:
                print("  Pricing(30d): 100% matched (0 unpriced models)")
        out_by_ag = av.get("output_tokens_30d_by_agent") or []
        if out_by_ag:
            parts = ", ".join(f"{r['agent']}={r['output_m']}M" for r in out_by_ag)
            print(f"  30d Output Tokens (all agents): {parts}")
        f24 = av.get("friction_24h_by_kind") or {}
        if f24:
            parts = ", ".join(f"{k}={v}" for k, v in f24.items())
            print(f"  24h Friction: {parts}")
        for pat in av.get("top_friction_patterns_7d", [])[:4]:
            print(
                f"  7d Pattern [{pat['kind']}]: occ={pat['occurrences']} sess={pat['sessions']} | {pat['title']}"
            )
        bloat = av.get("bloat_alerts_48h") or []
        if bloat:
            print("\n=== Full-Context / High-Compaction Session Alerts (48h, >=3 compactions or >=400k ctx) ===")
            for b in bloat:
                print(
                    f"  [{b['grade']}] {b['agent']:15s} {b['project']:22s} "
                    f"msgs={b['messages']:4d} cmp={b['compactions']:2d} peak={b['peak_ctx_k']:5.1f}k "
                    f"id={b['id'][:18]}"
                )

    print("\n=== Live OS Processes & Resources ===")
    ino = os_st["inotify"]
    print(
        f"  LoadAvg: {' '.join(os_st['loadavg'])}  |  "
        f"inotify: {ino['user_watches']}/{ino['max_user_watches']} ({ino['utilization_pct']}%)"
    )
    for cat, st in os_st["categories"].items():
        print(
            f"  {cat:22s} procs={st['count']:3d}  cpu={st['cpu_pct']:6.1f}%  "
            f"rss={st['rss_mb']:8.1f}MB  watches={st['watches']}"
        )

    if ino["hogs"]:
        print("\n=== inotify Watch Warnings (>=10k watches) ===")
        for hog in ino["hogs"]:
            print(f"  PID {hog['pid']} ({hog['comm']}): {hog['watches']} watches  cwd={hog['cwd']}")

    if os_st.get("home_dir_agents"):
        print("\n=== Home-Directory Launch Warnings (cwd=$HOME) ===")
        for item in os_st["home_dir_agents"]:
            print(
                f"  PID {item['pid']} ({item['agent']}) elapsed={item['etime']} cwd={item['cwd']} "
                "(cd into a repo or worktree before launching)"
            )

    if agy.get("available") and not agy.get("error"):
        print(f"\n=== Antigravity CLI Live State (not_fully_idle={agy['not_fully_idle_count']}) ===")
        for item in agy.get("recent_or_busy", [])[:8]:
            flag = "BUSY" if item["not_fully_idle"] else "IDLE"
            print(
                f"  [{flag:4s}] {item['id'][:12]} steps={item['steps']:4d} "
                f"status={item['status']:18s} {item['title']}"
            )

    if os_st["orphan_warnings"]:
        print("\n=== Orphan / Stale Process Warnings ===")
        for orphan in os_st["orphan_warnings"]:
            print(
                f"  PID {orphan['pid']} elapsed={orphan['etime']} comm={orphan['comm']} "
                f"cwd={orphan['cwd']} cmd={orphan['cmd']}"
            )


def main() -> int:
    parser = argparse.ArgumentParser(description="Inspect local AI agent status via agentsview + /proc")
    parser.add_argument("--json", action="store_true", help="Emit structured JSON report")
    parser.add_argument("--api", default=DEFAULT_API_BASE, help="AgentsView API base URL")
    parser.add_argument("--data-dir", default=DEFAULT_DATA_DIR, help="AgentsView data directory")
    parser.add_argument("--project", default="", help="Optional project name for 7d signal highlight")
    parser.add_argument("--timezone", default="Asia/Shanghai", help="IANA timezone")
    args = parser.parse_args()

    report = {
        "generated_at": dt.datetime.now().astimezone().isoformat(timespec="seconds"),
        "agentsview": collect_agentsview_state(
            args.api.rstrip("/"), args.data_dir, args.timezone, focus_project=args.project
        ),
        "agy_live": collect_agy_live_state(DEFAULT_AGY_DIR),
        "os": collect_os_state(),
    }
    if args.json:
        print(json.dumps(report, ensure_ascii=False, indent=2))
    else:
        render_text(report)
    return 0


if __name__ == "__main__":
    sys.exit(main())
