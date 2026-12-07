#!/usr/bin/env python3
"""Unit tests for scripts/agents-status.py."""

from __future__ import annotations

import importlib.util
import pathlib
import sqlite3
import tempfile
import unittest
from unittest import mock

SCRIPT_PATH = pathlib.Path(__file__).resolve().parent / "agents-status.py"
SPEC = importlib.util.spec_from_file_location("agents_status", SCRIPT_PATH)
assert SPEC is not None and SPEC.loader is not None
agents_status = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(agents_status)


class TestAgentsStatus(unittest.TestCase):
    def test_extract_usage_pricing_summary_separates_matched_and_unmatched(self) -> None:
        payload = {
            "totals": {"totalCost": {"microdollars": 12_345_678}},
            "agentTotals": [
                {
                    "agent": "codex",
                    "cost": {"microdollars": 2_000_000},
                    "inputTokens": 1_000_000,
                    "cacheReadTokens": 5_000_000,
                    "outputTokens": 200_000,
                },
                {
                    "agent": "antigravity-cli",
                    "cost": {"microdollars": 10_345_678},
                    "inputTokens": 2_000_000,
                    "cacheReadTokens": 10_000_000,
                    "outputTokens": 500_000,
                },
            ],
            "modelTotals": [
                {
                    "model": "model-priced-alias",
                    "inputTokens": 2_000_000,
                    "cacheReadTokens": 10_000_000,
                    "outputTokens": 500_000,
                },
                {
                    "model": "model-missing-catalog",
                    "inputTokens": 500_000,
                    "cacheReadTokens": 4_000_000,
                    "outputTokens": 100_000,
                },
            ],
            "pricing": {
                "models": {
                    "model-priced-alias": {
                        "resolutions": [{"matched_pattern": "provider/model-priced-alias"}]
                    },
                    "model-missing-catalog": {
                        "resolutions": [{"matched_pattern": None}]
                    },
                }
            },
        }

        summary = agents_status.extract_usage_pricing_summary(payload)
        self.assertEqual(summary["total_cost_usd"], 12.35)
        self.assertEqual(
            [row["agent"] for row in summary["cost_by_agent"]],
            ["antigravity-cli", "codex"],
        )
        self.assertEqual(
            summary["unpriced_models"],
            [
                {
                    "model": "model-missing-catalog",
                    "input_m": 0.5,
                    "cache_read_m": 4.0,
                    "output_m": 0.1,
                }
            ],
        )

    def test_detect_home_dir_agents_flags_only_interactive_home_cwds(self) -> None:
        categories = {
            "codex": {
                "pids": [
                    {"pid": 200, "etime": "02:00", "cwd": "/home/tester", "is_daemon": False},
                    {"pid": 201, "etime": "01:00", "cwd": "/home/tester/work/repo", "is_daemon": False},
                    {"pid": 202, "etime": "10:00", "cwd": "/home/tester", "is_daemon": True},
                ]
            },
            "claude": {
                "pids": [{"pid": 150, "etime": "05:00", "cwd": "/home/tester/", "is_daemon": False}]
            },
            "agentsview": {
                "pids": [{"pid": 100, "etime": "10:00", "cwd": "/home/tester", "is_daemon": True}]
            },
        }

        self.assertTrue(agents_status.is_daemon_args("codex app-server --listen unix://"))
        self.assertFalse(agents_status.is_daemon_args("codex --model gpt-6"))

        flagged = agents_status.detect_home_dir_agents(categories, home_dir="/home/tester")
        self.assertEqual(
            flagged,
            [
                {"pid": 150, "agent": "claude", "etime": "05:00", "cwd": "/home/tester/"},
                {"pid": 200, "agent": "codex", "etime": "02:00", "cwd": "/home/tester"},
            ],
        )

    def test_collect_agentsview_state_reads_sqlite_when_daemon_unreachable(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            db_path = pathlib.Path(tmpdir) / "sessions.db"
            con = sqlite3.connect(db_path)
            con.executescript(
                """
                CREATE TABLE sessions (
                    id TEXT PRIMARY KEY,
                    agent TEXT,
                    project TEXT,
                    health_grade TEXT,
                    message_count INTEGER,
                    compaction_count INTEGER,
                    peak_context_tokens INTEGER,
                    started_at TEXT,
                    ended_at TEXT,
                    deleted_at TEXT
                );
                CREATE TABLE messages (
                    id INTEGER PRIMARY KEY,
                    session_id TEXT,
                    output_tokens INTEGER
                );
                CREATE TABLE tool_calls (
                    id INTEGER PRIMARY KEY,
                    session_id TEXT,
                    tool_name TEXT,
                    result_content_length INTEGER
                );
                CREATE TABLE friction_findings (
                    id INTEGER PRIMARY KEY,
                    kind TEXT,
                    occurred_at TEXT
                );
                CREATE TABLE friction_patterns (
                    fingerprint TEXT PRIMARY KEY,
                    kind TEXT,
                    occurrence_count INTEGER,
                    session_count INTEGER,
                    last_seen_date TEXT,
                    title TEXT
                );
                CREATE TABLE session_frustration_markers (
                    session_id TEXT PRIMARY KEY,
                    count INTEGER
                );
                CREATE TABLE skipped_files (path TEXT PRIMARY KEY);

                INSERT INTO sessions VALUES (
                    's1', 'codex', 'demo', 'B', 42, 1, 150000,
                    datetime('now', '-2 hours'), datetime('now', '-1 hour'), NULL
                );
                INSERT INTO messages VALUES (1, 's1', 25000);
                INSERT INTO tool_calls VALUES (1, 's1', 'exec', 204800);
                INSERT INTO tool_calls VALUES (2, 's1', 'wait', 64);
                """
            )
            con.commit()
            con.close()

            with mock.patch.object(
                agents_status,
                "http_get_json",
                side_effect=OSError("connection refused"),
            ):
                state = agents_status.collect_agentsview_state(
                    "http://127.0.0.1:1", tmpdir, "UTC"
                )

            self.assertIn("ping_error", state)
            self.assertEqual(
                state["sessions_by_agent"],
                [{"agent": "codex", "total": 1, "active_24h": 1, "grade_df": 0}],
            )
            giant = state["polling_and_bloat_7d"]["giant_tool_outputs_100k"]
            self.assertEqual(giant["calls"], 1)
            self.assertEqual(giant["max_kb"], 200.0)
            self.assertEqual(state["polling_and_bloat_7d"]["codex_wait_sleep_calls"], 1)


if __name__ == "__main__":
    unittest.main()
