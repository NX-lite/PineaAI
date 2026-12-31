"""Tests for the reversible target arena server and full agent E2E harness."""

from __future__ import annotations

import json
import sys
import unittest
import urllib.request
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(REPO_ROOT / "scripts"))
sys.path.insert(0, str(REPO_ROOT / "host-bridge" / "src"))

from e2e_full_agent_test import E2EConfig, main as harness_main, run_harness  # noqa: E402
from e2e_target_arena import ArenaServer  # noqa: E402


class TestReversibleTargetArena(unittest.TestCase):
    def test_arena_serves_html_events_and_reset_rotates_nonce(self) -> None:
        arena = ArenaServer(host="127.0.0.1", port=0)
        arena.start()
        try:
            with urllib.request.urlopen(f"{arena.url}/", timeout=2.0) as resp:
                self.assertEqual(resp.status, 200)
                html = resp.read().decode("utf-8")
            self.assertIn(f"PINEA-VIRTUAL-AUX #{arena.state.nonce}", html)
            self.assertIn("BTN-ALPHA", html)
            self.assertIn("BTN-BETA", html)
            self.assertIn("BTN-REJECT", html)
            self.assertIn("arena-input", html)
            self.assertIn("arena-slider", html)

            old_nonce = arena.state.nonce
            req_ev = urllib.request.Request(
                f"{arena.url}/api/event",
                data=json.dumps({"type": "button_click", "button": "alpha"}).encode("utf-8"),
                headers={"Content-Type": "application/json"},
                method="POST",
            )
            with urllib.request.urlopen(req_ev, timeout=2.0) as ev_resp:
                ev_data = json.loads(ev_resp.read().decode("utf-8"))
            self.assertEqual(ev_data["counts"]["alpha"], 1)

            req_drag_start = urllib.request.Request(
                f"{arena.url}/api/event",
                data=json.dumps({"type": "drag_start", "pct": 10}).encode("utf-8"),
                headers={"Content-Type": "application/json"},
                method="POST",
            )
            with urllib.request.urlopen(req_drag_start, timeout=2.0) as ds_resp:
                ds_data = json.loads(ds_resp.read().decode("utf-8"))
            self.assertTrue(ds_data["stuck_buttons"])
            self.assertFalse(ds_data["mouse_up_confirmed"])

            req_drag_end = urllib.request.Request(
                f"{arena.url}/api/event",
                data=json.dumps({"type": "drag_end", "pct": 75}).encode("utf-8"),
                headers={"Content-Type": "application/json"},
                method="POST",
            )
            with urllib.request.urlopen(req_drag_end, timeout=2.0) as de_resp:
                de_data = json.loads(de_resp.read().decode("utf-8"))
            self.assertFalse(de_data["stuck_buttons"])
            self.assertTrue(de_data["mouse_up_confirmed"])
            self.assertAlmostEqual(de_data["slider_pct"], 75.0)

            req_reset = urllib.request.Request(
                f"{arena.url}/reset",
                data=b"{}",
                headers={"Content-Type": "application/json"},
                method="POST",
            )
            with urllib.request.urlopen(req_reset, timeout=2.0) as reset_resp:
                reset_data = json.loads(reset_resp.read().decode("utf-8"))
            self.assertEqual(reset_data["counts"], {"alpha": 0, "beta": 0, "reject": 0})
            self.assertNotEqual(reset_data["nonce"], old_nonce)
        finally:
            arena.stop()


class TestE2EFullAgentHarness(unittest.TestCase):
    def test_mock_smoke_all_suites_pass(self) -> None:
        summary = run_harness(E2EConfig(board_url="", arena_url="", suite="all", mock_smoke=True))
        self.assertTrue(summary["ok"])
        self.assertTrue(summary["mock_smoke"])
        suites = summary["suites"]
        self.assertEqual(set(suites.keys()), {"preflight", "a", "b1", "b2", "safety"})
        self.assertTrue(suites["preflight"]["ok"])
        self.assertEqual(suites["a"]["alpha_count"], 1)
        self.assertEqual(suites["a"]["reject_count"], 0)
        self.assertEqual(suites["b1"]["beta_count"], 1)
        self.assertFalse(suites["b1"]["probe_snapshot_fetched"])
        self.assertEqual(suites["b2"]["alpha_count"], 1)
        self.assertTrue(suites["safety"]["estop_locked_on_omitted_active"])
        self.assertTrue(suites["safety"]["blocked_423"])
        self.assertFalse(suites["safety"]["stuck_buttons"])
        self.assertTrue(suites["safety"]["revoked_checked"])

    def test_cli_mock_smoke_entrypoint(self) -> None:
        rc = harness_main(["--mock-smoke", "--suite", "all"])
        self.assertEqual(rc, 0)


if __name__ == "__main__":
    unittest.main()
