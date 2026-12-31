"""Unit tests for gateway auth/account/proxy routes, /auth/go redirect safety, and #auth UI."""

from __future__ import annotations

import json
import sys
import unittest
from pathlib import Path
from typing import Any

import httpx
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "device-app"))

from pinea_hw.config import load_config  # noqa: E402
from pinea_hw.gateway import create_app  # noqa: E402
from pinea_hw.hid import HIDManager, MockHIDBackend  # noqa: E402
from pinea_hw.safety import EStopController  # noqa: E402
from pinea_hw.video import MockVideoSource, VideoManager  # noqa: E402
from pinea_hw.voice import MockAudioIO, MockASR, MockTTS, VoicePipeline  # noqa: E402


class TestGatewayAuthAndAccounts(unittest.TestCase):
    def setUp(self) -> None:
        self.core_requests: list[tuple[str, str, bytes]] = []
        self.auth_status_payload: dict[str, Any] = {
            "session": {
                "id": "sess-auth-1",
                "brand": "github_copilot",
                "state": "pending",
                "user_code": "ABCD-1234",
                "verification_url": "https://github.com/login/device",
                "expires_at": 1999999999,
            }
        }
        self.accounts_list: list[dict[str, Any]] = [
            {
                "id": "acc-1",
                "brand": "codex",
                "label": "Codex Main",
                "protocol": "openai_responses",
                "model": "gpt-5.3-codex",
                "auth_mode": "bearer",
                "secret_hint": "****abcd",
                "active": True,
            }
        ]
        self.proxy_cfg: dict[str, Any] = {
            "enabled": False,
            "url": "",
            "no_proxy": "localhost,127.0.0.1",
        }

        def core_handler(request: httpx.Request) -> httpx.Response:
            self.core_requests.append((request.method, request.url.path, request.content))
            path = request.url.path
            method = request.method

            if path == "/health":
                return httpx.Response(200, json={"status": "ok", "provider": "openai", "model": "gpt-4o-mini", "llm_ready": True})

            if path == "/accounts" and method == "GET":
                return httpx.Response(200, json={"accounts": self.accounts_list})

            if path == "/accounts" and method == "POST":
                body = json.loads(request.content.decode("utf-8"))
                created = {
                    "id": "acc-2",
                    "brand": body.get("brand", "zcode"),
                    "label": body.get("label", "ZCode CN"),
                    "protocol": body.get("protocol", "openai_chat"),
                    "model": body.get("model", "glm-4.5"),
                    "auth_mode": body.get("auth_mode", "api_key"),
                    "secret_hint": "****9999",
                    "active": False,
                }
                self.accounts_list.append(created)
                return httpx.Response(201, json={"ok": True, "account": created})

            if path == "/accounts/import" and method == "POST":
                return httpx.Response(200, json={"ok": True, "imported": 2})

            if path == "/accounts/acc-1/activate" and method == "POST":
                for acct in self.accounts_list:
                    acct["active"] = acct["id"] == "acc-1"
                return httpx.Response(200, json={"ok": True, "active_id": "acc-1"})

            if path == "/accounts/acc-1" and method == "DELETE":
                self.accounts_list = [a for a in self.accounts_list if a["id"] != "acc-1"]
                return httpx.Response(200, json={"ok": True, "deleted": "acc-1"})

            if path == "/auth/start" and method == "POST":
                body = json.loads(request.content.decode("utf-8"))
                self.auth_status_payload = {
                    "session": {
                        "id": "sess-auth-2",
                        "brand": body.get("brand", "github_copilot"),
                        "state": "waiting_code",
                        "user_code": "EFGH-5678",
                        "verification_url": "https://github.com/login/device",
                        "expires_at": 1999999999,
                    }
                }
                return httpx.Response(200, json=self.auth_status_payload)

            if path == "/auth/status" and method == "GET":
                return httpx.Response(200, json=self.auth_status_payload)

            if path == "/auth/code" and method == "POST":
                body = json.loads(request.content.decode("utf-8"))
                return httpx.Response(
                    200,
                    json={"ok": True, "session": {"id": body.get("session_id", "sess-auth-1"), "state": "authorized"}},
                )

            if path == "/auth/cancel" and method == "POST":
                return httpx.Response(200, json={"ok": True, "session": {"id": "sess-auth-1", "state": "cancelled"}})

            if path == "/auth/logout" and method == "POST":
                body = json.loads(request.content.decode("utf-8"))
                return httpx.Response(200, json={"ok": True, "logged_out": body.get("account_id", "")})

            if path == "/config/proxy" and method == "GET":
                return httpx.Response(200, json=self.proxy_cfg)

            if path == "/config/proxy" and method == "POST":
                body = json.loads(request.content.decode("utf-8"))
                self.proxy_cfg.update(body)
                return httpx.Response(200, json={"ok": True, **self.proxy_cfg})

            if path == "/auth/network-check" and method == "GET":
                return httpx.Response(
                    200,
                    json={
                        "ok": True,
                        "targets": [
                            {"name": "github.com", "ok": True, "latency_ms": 42, "status_code": 200},
                            {"name": "api.openai.com", "ok": True, "latency_ms": 65, "status_code": 200},
                        ],
                    },
                )

            return httpx.Response(404, json={"error": f"not_found: {method} {path}"})

        self.cfg = load_config(mock=True)
        self.estop = EStopController(initial_active=False, core_url=self.cfg.core_url)
        self.hid_mgr = HIDManager(self.cfg.hid, estop=self.estop, backends={"mock": MockHIDBackend()})
        self.video_mgr = VideoManager(self.cfg.video, sources={"mock": MockVideoSource(width=640, height=480)})
        self.voice = VoicePipeline(
            self.cfg.voice,
            estop=self.estop,
            audio_io=MockAudioIO(),
            asr=MockASR(),
            tts=MockTTS(),
        )
        self.app = create_app(
            config=self.cfg,
            estop=self.estop,
            video_manager=self.video_mgr,
            hid_manager=self.hid_mgr,
            voice_pipeline=self.voice,
            core_transport=httpx.MockTransport(core_handler),
        )
        self.client = TestClient(self.app)

    def tearDown(self) -> None:
        self.voice.stop()
        self.hid_mgr.close()
        self.video_mgr.stop()

    def test_accounts_proxy_routes(self) -> None:
        res_get = self.client.get("/api/v1/accounts")
        self.assertEqual(res_get.status_code, 200)
        self.assertEqual(len(res_get.json()["accounts"]), 1)

        res_post = self.client.post(
            "/api/v1/accounts",
            json={
                "brand": "zcode",
                "label": "ZCode CN",
                "protocol": "openai_chat",
                "base_url": "https://open.bigmodel.cn/api/paas/v4",
                "model": "glm-4.5",
                "auth_mode": "api_key",
                "api_key": "sk-test-9999",
            },
        )
        self.assertEqual(res_post.status_code, 201)
        self.assertEqual(res_post.json()["account"]["id"], "acc-2")

        res_import = self.client.post("/api/v1/accounts/import")
        self.assertEqual(res_import.status_code, 200)
        self.assertEqual(res_import.json()["imported"], 2)

        res_act = self.client.post("/api/v1/accounts/acc-1/activate")
        self.assertEqual(res_act.status_code, 200)
        self.assertEqual(res_act.json()["active_id"], "acc-1")

        res_del = self.client.delete("/api/v1/accounts/acc-1")
        self.assertEqual(res_del.status_code, 200)
        self.assertEqual(res_del.json()["deleted"], "acc-1")

        proxied = [(m, p) for m, p, _ in self.core_requests]
        self.assertIn(("GET", "/accounts"), proxied)
        self.assertIn(("POST", "/accounts"), proxied)
        self.assertIn(("POST", "/accounts/import"), proxied)
        self.assertIn(("POST", "/accounts/acc-1/activate"), proxied)
        self.assertIn(("DELETE", "/accounts/acc-1"), proxied)

    def test_auth_and_proxy_config_routes(self) -> None:
        r_start = self.client.post("/api/v1/auth/start", json={"brand": "github_copilot"})
        self.assertEqual(r_start.status_code, 200)
        self.assertEqual(r_start.json()["session"]["user_code"], "EFGH-5678")

        r_status = self.client.get("/api/v1/auth/status")
        self.assertEqual(r_status.status_code, 200)
        self.assertEqual(r_status.json()["session"]["id"], "sess-auth-2")

        r_code = self.client.post("/api/v1/auth/code", json={"session_id": "sess-auth-2", "code": "PAT-123"})
        self.assertEqual(r_code.status_code, 200)
        self.assertEqual(r_code.json()["session"]["state"], "authorized")

        r_cancel = self.client.post("/api/v1/auth/cancel", json={"session_id": "sess-auth-2"})
        self.assertEqual(r_cancel.status_code, 200)
        self.assertEqual(r_cancel.json()["session"]["state"], "cancelled")

        r_logout = self.client.post("/api/v1/auth/logout", json={"account_id": "acc-1"})
        self.assertEqual(r_logout.status_code, 200)
        self.assertEqual(r_logout.json()["logged_out"], "acc-1")

        r_proxy_get = self.client.get("/api/v1/config/proxy")
        self.assertEqual(r_proxy_get.status_code, 200)
        self.assertFalse(r_proxy_get.json()["enabled"])

        r_proxy_post = self.client.post(
            "/api/v1/config/proxy",
            json={"enabled": True, "url": "http://127.0.0.1:7890", "no_proxy": "localhost"},
        )
        self.assertEqual(r_proxy_post.status_code, 200)
        self.assertTrue(r_proxy_post.json()["enabled"])
        self.assertEqual(r_proxy_post.json()["url"], "http://127.0.0.1:7890")

        r_net = self.client.get("/api/v1/auth/network-check")
        self.assertEqual(r_net.status_code, 200)
        self.assertEqual(len(r_net.json()["targets"]), 2)

    def test_path_segment_validation_blocks_traversal_with_400(self) -> None:
        bad_ids = [
            "%2e%2e",
            "%2e",
            "bad!id",
            "bad$id",
            "bad@id",
            "foo:bar",
            "foo%5Cbar",
            "a" * 65,
            "bad%20id",
        ]
        for bad_id in bad_ids:
            self.core_requests.clear()
            r_act = self.client.post(f"/api/v1/accounts/{bad_id}/activate", json={})
            self.assertEqual(r_act.status_code, 400, msg=f"activate {bad_id}")
            self.assertEqual(r_act.json()["error"], "invalid_account_id")

            r_del = self.client.delete(f"/api/v1/accounts/{bad_id}")
            self.assertEqual(r_del.status_code, 400, msg=f"delete {bad_id}")
            self.assertEqual(r_del.json()["error"], "invalid_account_id")

            r_go = self.client.get(f"/auth/go/{bad_id}", follow_redirects=False)
            self.assertEqual(r_go.status_code, 400, msg=f"auth go {bad_id}")
            self.assertEqual(r_go.json()["error"], "invalid_session_id")

            self.assertEqual(self.core_requests, [], msg=f"core should not be called for {bad_id}")

        # Unencoded .. and %2F are rejected at URL normalization / router level without reaching core.
        for path in ("/api/v1/accounts/../activate", "/api/v1/accounts/foo%2Fbar/activate", "/auth/go/foo%2Fbar"):
            self.core_requests.clear()
            self.assertIn(self.client.request("POST" if "activate" in path else "GET", path, follow_redirects=False).status_code, (400, 404))
            self.assertEqual(self.core_requests, [])

    def test_proxy_validation_and_offline_503(self) -> None:
        bad_json = self.client.post(
            "/api/v1/accounts",
            content="{not-json",
            headers={"Content-Type": "application/json"},
        )
        self.assertEqual(bad_json.status_code, 400)

        non_obj = self.client.post("/api/v1/auth/start", json=["invalid"])
        self.assertEqual(non_obj.status_code, 400)
        self.assertEqual(non_obj.json()["error"], "payload_must_be_object")

        oversized = b'{"brand":"codex","api_key":"' + (b"x" * (4 * 1024 * 1024 + 64)) + b'"}'
        res_413 = self.client.post(
            "/api/v1/accounts",
            content=oversized,
            headers={"Content-Type": "application/json"},
        )
        self.assertEqual(res_413.status_code, 413)

        def offline_handler(request: httpx.Request) -> httpx.Response:
            raise httpx.ConnectError("core offline", request=request)

        offline_app = create_app(
            config=self.cfg,
            estop=self.estop,
            video_manager=self.video_mgr,
            hid_manager=self.hid_mgr,
            voice_pipeline=self.voice,
            core_transport=httpx.MockTransport(offline_handler),
        )
        offline_client = TestClient(offline_app)
        self.assertEqual(offline_client.get("/api/v1/accounts").status_code, 503)
        self.assertEqual(offline_client.post("/api/v1/auth/start", json={"brand": "codex"}).status_code, 503)
        self.assertEqual(offline_client.get("/api/v1/config/proxy").status_code, 503)
        self.assertEqual(offline_client.get("/auth/go/sess-auth-1", follow_redirects=False).status_code, 503)

    def test_auth_go_redirect_safety(self) -> None:
        # 1. Valid https verification_url and matching session.id -> 302 Location match
        ok_resp = self.client.get("/auth/go/sess-auth-1", follow_redirects=False)
        self.assertEqual(ok_resp.status_code, 302)
        self.assertEqual(ok_resp.headers["location"], "https://github.com/login/device")

        # 2. Mismatched session_id -> 404
        mismatch_resp = self.client.get("/auth/go/other-session", follow_redirects=False)
        self.assertEqual(mismatch_resp.status_code, 404)

        # 3. Missing session object -> 404
        self.auth_status_payload = {"session": None}
        no_sess_resp = self.client.get("/auth/go/sess-auth-1", follow_redirects=False)
        self.assertEqual(no_sess_resp.status_code, 404)

        # 4. Unsafe schemes / malformed URLs -> 400
        unsafe_urls = [
            "http://github.com/login/device",
            "javascript:alert(1)",
            "data:text/html,<script>alert(1)</script>",
            "//evil.example.com/phish",
            "https:///missing-host",
            "https://github.com/login\r\nX-Injected: 1",
        ]
        for bad_url in unsafe_urls:
            self.auth_status_payload = {
                "session": {
                    "id": "sess-auth-1",
                    "verification_url": bad_url,
                }
            }
            resp = self.client.get("/auth/go/sess-auth-1", follow_redirects=False)
            self.assertEqual(resp.status_code, 400, msg=f"Expected 400 for {bad_url!r}, got {resp.status_code}")

    def test_web_companion_auth_hub_content(self) -> None:
        home = self.client.get("/")
        self.assertEqual(home.status_code, 200)
        html = home.text
        self.assertIn('id="auth"', html)
        self.assertIn("松果本机多账号与订阅路由中心", html)
        self.assertNotIn("plan-bridge", html)
        self.assertNotIn(":4099", html)

        for token in (
            "Codex",
            "OpenCode",
            "OpenCode Go",
            "OpenCode Zen",
            "Antigravity",
            "Claude Code",
            "x-api-key",
            "GitHub Copilot CLI",
            "WorkBuddy",
            "CodeBuddy CLI",
            "ZCode",
            "国内站 CN",
            "国际站 Intl",
            "Qoder CLI",
            "Hermes Agent",
            "google-ai-ultra",
            "打开官方验证/授权页",
            "提交验证",
            "切换启用",
            "扫描导入本机配置",
            "检测连通性",
            "openai_responses",
            "openai_chat",
            "anthropic",
            "gemini_native",
            "auth.updated",
            "accounts.updated",
            "/api/v1/accounts",
            "/api/v1/auth/start",
            "/api/v1/config/proxy",
            "/api/v1/auth/network-check",
        ):
            self.assertIn(token, html)


if __name__ == "__main__":
    unittest.main()
