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
                    output_tokens INTEGER,
                    timestamp TEXT
                );
                CREATE TABLE tool_calls (
                    id INTEGER PRIMARY KEY,
                    message_id INTEGER,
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

                -- Active session with both recent (1h ago) and stale (30d ago) calls.
                INSERT INTO sessions VALUES (
                    's1', 'codex', 'demo', 'B', 42, 1, 150000,
                    datetime('now', '-30 days'), datetime('now', '-1 hour'), NULL
                );
                INSERT INTO messages VALUES (1, 's1', 25000, datetime('now', '-1 hour'));
                INSERT INTO messages VALUES (2, 's1', 10000, datetime('now', '-30 days'));
                INSERT INTO tool_calls VALUES (1, 1, 's1', 'exec', 204800);
                INSERT INTO tool_calls VALUES (2, 1, 's1', 'wait', 64);
                -- Historical calls older than 7d must NOT be counted in 7d risk metrics.
                INSERT INTO tool_calls VALUES (3, 2, 's1', 'exec', 512000);
                INSERT INTO tool_calls VALUES (4, 2, 's1', 'sleep', 64);

                -- Idle old session whose ended_at drifted today (e.g. metadata event)
                -- without any messages in the last 7d must NOT appear in 24h/48h/7d alerts.
                INSERT INTO sessions VALUES (
                    's-drifted', 'codex', 'legacy', 'F', 5000, 50, 480000,
                    datetime('now', '-60 days'), datetime('now', '-10 minutes'), NULL
                );
                INSERT INTO messages VALUES (3, 's-drifted', 5000, datetime('now', '-20 days'));
                INSERT INTO tool_calls VALUES (5, 3, 's-drifted', 'wait', 64);
                INSERT INTO tool_calls VALUES (6, 3, 's-drifted', 'exec', 307200);
                """
            )
            con.commit()
            con.close()

            wal_path = pathlib.Path(tmpdir) / "sessions.db-wal"
            wal_path.write_bytes(b"\x00" * (2 * 1024 * 1024))

            shadow_dir = pathlib.Path(tmpdir) / "default-home"
            shadow_dir.mkdir()
            (shadow_dir / "sessions.db").write_bytes(b"\x00" * (3 * 1024 * 1024))

            with mock.patch.object(
                agents_status,
                "http_get_json",
                side_effect=OSError("connection refused"),
            ):
                state = agents_status.collect_agentsview_state(
                    "http://127.0.0.1:1",
                    tmpdir,
                    "UTC",
                    default_home_data_dir=str(shadow_dir),
                )

            self.assertIn("ping_error", state)
            self.assertEqual(
                state["sessions_by_agent"],
                [{"agent": "codex", "total": 2, "active_24h": 1, "grade_df": 1}],
            )
            giant = state["polling_and_bloat_7d"]["giant_tool_outputs_100k"]
            self.assertEqual(giant["calls"], 1)
            self.assertEqual(giant["max_kb"], 200.0)
            self.assertEqual(state["polling_and_bloat_7d"]["codex_wait_sleep_calls"], 1)
            self.assertEqual(state["polling_and_bloat_7d"]["high_compaction_sessions"], 0)
            self.assertEqual(state["bloat_alerts_48h"], [])
            self.assertEqual(state["wal_size_mb"], 2.0)
            self.assertIn("used_pct", state["disk"])
            self.assertEqual(
                state["shadow_db"],
                {"path": str(shadow_dir / "sessions.db"), "size_mb": 3.0},
            )

    def test_sqlite_ro_uri_handles_special_path_characters(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            special_dir = pathlib.Path(tmpdir) / "dir#with?special%chars"
            special_dir.mkdir()
            db_path = special_dir / "conversation_summaries.db"
            con = sqlite3.connect(db_path)
            con.executescript(
                """
                CREATE TABLE conversation_summaries (
                    conversation_id TEXT PRIMARY KEY,
                    title TEXT,
                    status TEXT,
                    not_fully_idle INTEGER,
                    killed INTEGER,
                    step_count INTEGER,
                    last_modified_time TEXT
                );
                INSERT INTO conversation_summaries VALUES (
                    'conv-1', 'Test title', 'RUNNING', 1, 0, 7, datetime('now')
                );
                """
            )
            con.commit()
            con.close()

            state = agents_status.collect_agy_live_state(str(special_dir))
            self.assertTrue(state["available"])
            self.assertNotIn("error", state)
            self.assertEqual(state["not_fully_idle_count"], 1)
            self.assertEqual(state["recent_or_busy"][0]["id"], "conv-1")

    def test_collect_agy_live_state_closes_connection_on_query_error(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            db_path = pathlib.Path(tmpdir) / "conversation_summaries.db"
            con = sqlite3.connect(db_path)
            con.close()

            opened: list[sqlite3.Connection] = []
            real_connect = sqlite3.connect

            def tracking_connect(*args: object, **kwargs: object) -> sqlite3.Connection:
                conn = real_connect(*args, **kwargs)
                opened.append(conn)
                return conn

            with mock.patch.object(agents_status.sqlite3, "connect", side_effect=tracking_connect):
                state = agents_status.collect_agy_live_state(tmpdir)

            self.assertTrue(state["available"])
            self.assertIn("error", state)
            self.assertEqual(len(opened), 1)
            with self.assertRaises(sqlite3.ProgrammingError):
                opened[0].execute("SELECT 1")

    def test_collect_agentsview_state_closes_connection_on_query_error(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            db_path = pathlib.Path(tmpdir) / "sessions.db"
            con = sqlite3.connect(db_path)
            con.close()

            opened: list[sqlite3.Connection] = []
            real_connect = sqlite3.connect

            def tracking_connect(*args: object, **kwargs: object) -> sqlite3.Connection:
                conn = real_connect(*args, **kwargs)
                opened.append(conn)
                return conn

            with (
                mock.patch.object(
                    agents_status, "http_get_json", side_effect=OSError("connection refused")
                ),
                mock.patch.object(agents_status.sqlite3, "connect", side_effect=tracking_connect),
            ):
                state = agents_status.collect_agentsview_state(
                    "http://127.0.0.1:1", tmpdir, "UTC", default_home_data_dir=tmpdir
                )

            self.assertIn("db_error", state)
            self.assertEqual(len(opened), 1)
            with self.assertRaises(sqlite3.ProgrammingError):
                opened[0].execute("SELECT 1")


if __name__ == "__main__":
    unittest.main()
