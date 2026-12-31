"""Unit tests for QR V1..V10 encoding, TouchKeyboard custom mode, and Tab 4 auth/account UI."""

from __future__ import annotations

import sys
import threading
import time
import unittest
from pathlib import Path
from unittest import mock

import httpx
from PIL import Image, ImageDraw

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "device-app"))

from pinea_hw.config import load_config  # noqa: E402
from pinea_hw.hid import HIDManager, MockHIDBackend  # noqa: E402
from pinea_hw.safety import EStopController  # noqa: E402
from pinea_hw.ui import PineaUI  # noqa: E402
from pinea_hw.ui.keyboard import TouchKeyboard  # noqa: E402
from pinea_hw.ui.theme import BG_PRIMARY, FontCache  # noqa: E402
from pinea_hw.ui.widgets import (  # noqa: E402
    _QR_VERSIONS,
    _gf_mul,
    _mask_condition,
    _render_qr_image,
    _rs_generator,
    draw_qr_code,
    encode_qr_matrix,
)
from pinea_hw.video import MockVideoSource, VideoManager  # noqa: E402
from pinea_hw.voice import MockASR, MockAudioIO, MockTTS, VoicePipeline  # noqa: E402


def _bch15_syndrome(val: int) -> int:
    rem = val
    poly = 0x537
    for bit in range(14, 9, -1):
        if rem & (1 << bit):
            rem ^= poly << (bit - 10)
    return rem


def _bch18_syndrome(val: int) -> int:
    rem = val
    poly = 0x1F25
    for bit in range(17, 11, -1):
        if rem & (1 << bit):
            rem ^= poly << (bit - 12)
    return rem


def _rs_syndrome(codeword: list[int], ec_len: int) -> list[int]:
    gen = _rs_generator(ec_len)
    buf = list(codeword)
    for i in range(len(codeword) - ec_len):
        coef = buf[i]
        if coef != 0:
            for j in range(1, len(gen)):
                buf[i + j] ^= _gf_mul(gen[j], coef)
    return buf[-ec_len:]


def _decode_qr_matrix_strict(matrix: list[list[int]]) -> tuple[int, str]:
    """Decode and structurally verify an ISO/IEC 18004 EC-L Byte-Mode matrix."""
    size = len(matrix)
    spec = next((s for s in _QR_VERSIONS if s[1] == size), None)
    if spec is None:
        raise AssertionError(f"unexpected QR matrix size: {size}")
    (
        version,
        _,
        data_cw,
        ec_per_block,
        g1_blocks,
        g1_data_cw,
        g2_blocks,
        g2_data_cw,
        rem_bits,
        align_centers,
    ) = spec

    # Verify finder patterns (7x7) and 1-module separators.
    for top, left in ((0, 0), (0, size - 7), (size - 7, 0)):
        for dr in range(-1, 8):
            for dc in range(-1, 8):
                r, c = top + dr, left + dc
                if not (0 <= r < size and 0 <= c < size):
                    continue
                if dr in (-1, 7) or dc in (-1, 7):
                    expected = 0
                elif dr in (0, 6) or dc in (0, 6) or (2 <= dr <= 4 and 2 <= dc <= 4):
                    expected = 1
                else:
                    expected = 0
                if matrix[r][c] != expected:
                    raise AssertionError(f"finder mismatch at ({r},{c}) for V{version}")

    # Verify dark module and timing patterns.
    if matrix[size - 8][8] != 1:
        raise AssertionError(f"missing dark module at V{version}")
    for i in range(8, size - 8):
        expected = 1 if i % 2 == 0 else 0
        if matrix[6][i] != expected or matrix[i][6] != expected:
            raise AssertionError(f"timing pattern mismatch at index {i} for V{version}")

    # Mark function modules to mirror encoder placement.
    is_func = [[False] * size for _ in range(size)]
    for top, left in ((0, 0), (0, size - 7), (size - 7, 0)):
        for dr in range(-1, 8):
            for dc in range(-1, 8):
                r, c = top + dr, left + dc
                if 0 <= r < size and 0 <= c < size:
                    is_func[r][c] = True

    for ar in align_centers:
        for ac in align_centers:
            if is_func[ar][ac]:
                continue
            for dr in range(-2, 3):
                for dc in range(-2, 3):
                    expected = 1 if (abs(dr) == 2 or abs(dc) == 2 or (dr == 0 and dc == 0)) else 0
                    if matrix[ar + dr][ac + dc] != expected:
                        raise AssertionError(f"alignment mismatch at ({ar + dr},{ac + dc}) for V{version}")
                    is_func[ar + dr][ac + dc] = True

    for i in range(8, size - 8):
        is_func[6][i] = True
        is_func[i][6] = True
    is_func[size - 8][8] = True
    for i in range(9):
        is_func[8][i] = True
        is_func[i][8] = True
    for i in range(8):
        is_func[8][size - 1 - i] = True
        is_func[size - 1 - i][8] = True

    if version >= 7:
        tr_ver = 0
        bl_ver = 0
        for i in range(18):
            a = i // 3
            b = size - 11 + (i % 3)
            tr_ver |= matrix[a][b] << i
            bl_ver |= matrix[b][a] << i
            is_func[a][b] = True
            is_func[b][a] = True
        if tr_ver != bl_ver:
            raise AssertionError(f"version info copy mismatch for V{version}: {tr_ver:#x} != {bl_ver:#x}")
        if _bch18_syndrome(tr_ver) != 0:
            raise AssertionError(f"invalid BCH(18,6) version syndrome for V{version}: {tr_ver:#x}")
        if (tr_ver >> 12) != version:
            raise AssertionError(f"decoded version {tr_ver >> 12} != {version}")

    # Extract & verify both 15-bit format info copies.
    fmt1 = 0
    fmt2 = 0
    for i in range(6):
        fmt1 = (fmt1 << 1) | matrix[8][i]
        fmt2 = (fmt2 << 1) | matrix[size - 1 - i][8]
    fmt1 = (fmt1 << 1) | matrix[8][7]
    fmt2 = (fmt2 << 1) | matrix[size - 7][8]
    fmt1 = (fmt1 << 1) | matrix[8][8]
    fmt2 = (fmt2 << 1) | matrix[8][size - 8]
    fmt1 = (fmt1 << 1) | matrix[7][8]
    fmt2 = (fmt2 << 1) | matrix[8][size - 7]
    for i in range(6):
        fmt1 = (fmt1 << 1) | matrix[5 - i][8]
        fmt2 = (fmt2 << 1) | matrix[8][size - 6 + i]
    if fmt1 != fmt2:
        raise AssertionError(f"format info mismatch: {fmt1:#x} != {fmt2:#x}")
    unmasked_fmt = fmt1 ^ 0x5412
    if _bch15_syndrome(unmasked_fmt) != 0:
        raise AssertionError(f"invalid format BCH syndrome: {unmasked_fmt:#x}")
    ec_level = (unmasked_fmt >> 13) & 0b11
    if ec_level != 0b01:
        raise AssertionError(f"expected EC level L (01), got {ec_level:#b}")
    mask = (unmasked_fmt >> 10) & 0b111

    # Read data + EC bits in zigzag order and unmask.
    raw_bits: list[int] = []
    col = size - 1
    upward = True
    while col > 0:
        if col == 6:
            col -= 1
        row_iter = range(size - 1, -1, -1) if upward else range(size)
        for r in row_iter:
            for dc in (0, -1):
                c = col + dc
                if not is_func[r][c]:
                    bit = matrix[r][c] ^ (1 if _mask_condition(mask, r, c) else 0)
                    raw_bits.append(bit)
        upward = not upward
        col -= 2

    total_cw = data_cw + (g1_blocks + g2_blocks) * ec_per_block
    expected_bits = total_cw * 8 + rem_bits
    if len(raw_bits) != expected_bits:
        raise AssertionError(f"V{version} bit count {len(raw_bits)} != {expected_bits}")

    codewords = [
        sum(raw_bits[i * 8 + b] << (7 - b) for b in range(8))
        for i in range(total_cw)
    ]

    # De-interleave blocks and verify RS syndromes are all zero.
    block_lens = [g1_data_cw] * g1_blocks + [g2_data_cw] * g2_blocks
    blocks: list[list[int]] = [[] for _ in block_lens]
    pos = 0
    max_len = max(block_lens)
    for i in range(max_len):
        for b_idx, blen in enumerate(block_lens):
            if i < blen:
                blocks[b_idx].append(codewords[pos])
                pos += 1
    ec_blocks: list[list[int]] = [[] for _ in block_lens]
    for _ in range(ec_per_block):
        for b_idx in range(len(block_lens)):
            ec_blocks[b_idx].append(codewords[pos])
            pos += 1

    for b_idx in range(len(block_lens)):
        syn = _rs_syndrome(blocks[b_idx] + ec_blocks[b_idx], ec_per_block)
        if any(syn):
            raise AssertionError(f"V{version} block {b_idx} RS syndrome non-zero: {syn}")

    data_bytes = [byte for blk in blocks for byte in blk]
    data_bits = [(byte >> b) & 1 for byte in data_bytes for b in range(7, -1, -1)]
    mode = sum(data_bits[i] << (3 - i) for i in range(4))
    if mode != 0b0100:
        raise AssertionError(f"expected Byte Mode 0100, got {mode:#b}")
    count_bits = 8 if version <= 9 else 16
    byte_len = sum(data_bits[4 + i] << (count_bits - 1 - i) for i in range(count_bits))
    start = 4 + count_bits
    decoded = bytes(
        sum(data_bits[start + k * 8 + b] << (7 - b) for b in range(8))
        for k in range(byte_len)
    )
    return version, decoded.decode("utf-8")


class TestQRCodeV1ToV10(unittest.TestCase):
    def test_roundtrip_and_structural_verification_v1_through_v10(self) -> None:
        samples = [
            (1, "http://10.0.0.1"),
            (2, "http://192.168.1.50:8080"),
            (3, "https://github.com/login/device?user_code=ABCD"),
            (4, "https://auth.example.com/oauth/authorize?client_id=pinea&scope=read+write"),
            (5, "https://accounts.example.org/device/verify?" + "x" * 58),
            (6, "https://example.com/auth/" + "a" * 105),
            (7, "https://example.com/auth/" + "b" * 125),
            (8, "https://example.com/auth/" + "c" * 160),
            (9, "https://example.com/auth/" + "d" * 195),
            (10, "https://example.com/auth/" + "e" * 240),
        ]
        for expected_ver, text in samples:
            matrix = encode_qr_matrix(text)
            decoded_ver, decoded_text = _decode_qr_matrix_strict(matrix)
            self.assertEqual(decoded_ver, expected_ver)
            self.assertEqual(decoded_text, text)

    def test_short_urls_stay_compact_and_overlong_truncates_cleanly(self) -> None:
        short_matrix = encode_qr_matrix("http://192.168.1.88:8080/#auth")
        ver, decoded = _decode_qr_matrix_strict(short_matrix)
        self.assertLessEqual(ver, 5)
        self.assertEqual(decoded, "http://192.168.1.88:8080/#auth")

        overlong = "https://example.com/" + "z" * 350
        v10_matrix = encode_qr_matrix(overlong)
        ver10, decoded10 = _decode_qr_matrix_strict(v10_matrix)
        self.assertEqual(ver10, 10)
        self.assertEqual(len(decoded10.encode("utf-8")), 271)

    def test_optional_cv2_detector_decodes_v1_v5_v7_v10(self) -> None:
        try:
            import cv2  # type: ignore
            import numpy as np  # type: ignore
        except ImportError:
            self.skipTest("cv2 not installed in test environment")

        detector = cv2.QRCodeDetector()
        for text in (
            "http://10.0.0.1",
            "https://example.com/" + "a" * 80,
            "https://example.com/" + "b" * 130,
            "https://example.com/" + "c" * 245,
        ):
            img = Image.new("RGB", (260, 260), (255, 255, 255))
            draw = ImageDraw.Draw(img)
            draw_qr_code(draw, text, 10, 10, 240, quiet_modules=4)
            arr = np.array(img)[:, :, ::-1]
            decoded, _, _ = detector.detectAndDecode(arr)
            img.close()
            self.assertEqual(decoded, text)


class TestTouchKeyboardCustomMode(unittest.TestCase):
    def _drawn_texts(self, kb: TouchKeyboard) -> tuple[list[str], list]:
        img = Image.new("RGB", (640, 480), BG_PRIMARY)
        draw = ImageDraw.Draw(img)
        fonts = FontCache()
        texts: list[str] = []
        orig_text = ImageDraw.ImageDraw.text

        def capture_text(self_draw, xy, text, *args, **kwargs):
            texts.append(str(text))
            return orig_text(self_draw, xy, text, *args, **kwargs)

        with mock.patch.object(ImageDraw.ImageDraw, "text", capture_text):
            hits = kb.render(draw, fonts)
        img.close()
        return texts, hits

    def test_custom_input_submit_cancel_and_masked_rendering(self) -> None:
        chat_submits: list[tuple[str, str]] = []
        kb = TouchKeyboard(phrases_path="", on_submit=lambda t, tgt: chat_submits.append((t, tgt)))
        kb.text = "draft"

        submitted: list[str] = []
        cancelled = {"n": 0}
        kb.start_custom_input(
            title="输入 API 密钥",
            placeholder="sk-...",
            initial_text="sk-",
            on_submit=submitted.append,
            on_cancel=lambda: cancelled.__setitem__("n", cancelled["n"] + 1),
            masked=True,
        )
        self.assertTrue(kb.custom_active)
        kb.append_char("1")
        kb.append_char("2")
        kb.append_char("3")

        texts, hits = self._drawn_texts(kb)
        joined = "\n".join(texts)
        self.assertIn("输入 API 密钥", joined)
        self.assertIn("******", joined)
        self.assertNotIn("sk-123", joined)
        self.assertIn("提交", joined)
        self.assertIn("取消", joined)
        self.assertNotIn("中文短语", joined)

        submit_hit = next(h for h in hits if h.label == "custom_submit")
        submit_hit.action()
        self.assertFalse(kb.custom_active)
        self.assertEqual(submitted, ["sk-123"])
        self.assertEqual(kb.text, "draft")

        # Test cancel path + ENTER key submission.
        kb.start_custom_input(
            title="设置代理",
            placeholder="http://...",
            initial_text="http://127.0.0.1:7890",
            on_submit=submitted.append,
            on_cancel=lambda: cancelled.__setitem__("n", cancelled["n"] + 1),
            masked=False,
        )
        texts2, hits2 = self._drawn_texts(kb)
        self.assertIn("http://127.0.0.1:7890", "\n".join(texts2))
        cancel_hit = next(h for h in hits2 if h.label == "custom_cancel")
        cancel_hit.action()
        self.assertFalse(kb.custom_active)
        self.assertEqual(cancelled["n"], 1)
        self.assertEqual(len(submitted), 1)

        # ENTER key in custom mode calls on_submit and exits cleanly.
        kb.start_custom_input("验证码", "XXXX", "", submitted.append)
        kb.append_char("A")
        kb.append_char("B")
        kb._press_key("ENTER")
        self.assertFalse(kb.custom_active)
        self.assertEqual(submitted[-1], "AB")
        self.assertEqual(chat_submits, [])


class TestTab4AuthAndAccountsUI(unittest.TestCase):
    def _make_ui(self, handler) -> tuple[PineaUI, VideoManager, HIDManager, VoicePipeline]:
        cfg = load_config(mock=True)
        estop = EStopController(initial_active=False)
        video = VideoManager(cfg.video, sources={"mock": MockVideoSource(width=320, height=240)})
        hid = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})
        voice = VoicePipeline(cfg.voice, estop=estop, audio_io=MockAudioIO(), asr=MockASR(), tts=MockTTS())
        ui = PineaUI(
            config=cfg,
            estop=estop,
            video=video,
            hid=hid,
            voice=voice,
            core_transport=httpx.MockTransport(handler),
            mock=True,
            headless=True,
        )
        return ui, video, hid, voice

    @staticmethod
    def _tap_region(ui: PineaUI, label: str) -> None:
        region = next(r for r in ui._hit_regions if r.label == label)
        x, y = region.rect.center
        ui.display.inject_touch(x, y, True)
        img1 = ui.step()
        if img1 is not None:
            img1.close()
        ui.display.inject_touch(0, 0, False)
        img2 = ui.step()
        if img2 is not None:
            img2.close()

    @staticmethod
    def _render_and_capture_texts(ui: PineaUI) -> list[str]:
        texts: list[str] = []
        orig_text = ImageDraw.ImageDraw.text

        def capture_text(self_draw, xy, text, *args, **kwargs):
            texts.append(str(text))
            return orig_text(self_draw, xy, text, *args, **kwargs)

        with mock.patch.object(ImageDraw.ImageDraw, "text", capture_text):
            img = ui.step()
            if img is not None:
                img.close()
        return texts

    def test_accounts_pagination_activate_logout_sse_and_nonblocking_render(self) -> None:
        calls: list[tuple[str, str]] = []
        state = {
            "active_id": "acc-1",
            "accounts": [
                {"id": f"acc-{i}", "provider": prov, "name": f"user-{i}", "model": f"m-{i}", "logged_in": True}
                for i, prov in enumerate(
                    ["codex", "opencode", "antigravity", "claude_code", "github_copilot", "hermes"],
                    start=1,
                )
            ],
            "proxy_url": "http://127.0.0.1:7890",
        }

        def handler(request: httpx.Request) -> httpx.Response:
            calls.append((request.method, request.url.path))
            if request.url.path == "/health":
                return httpx.Response(200, json={"status": "ok", "provider": "codex", "model": "gpt-5.2-codex", "llm_ready": True})
            if request.url.path == "/accounts" and request.method == "GET":
                time.sleep(0.6)
                return httpx.Response(200, json={"ok": True, "active_id": state["active_id"], "accounts": state["accounts"]})
            if request.url.path == "/auth/status":
                return httpx.Response(200, json={"ok": True, "session": None})
            if request.url.path == "/config/proxy" and request.method == "GET":
                return httpx.Response(200, json={"ok": True, "proxy_url": state["proxy_url"]})
            if request.url.path == "/accounts/acc-2/activate" and request.method == "POST":
                state["active_id"] = "acc-2"
                return httpx.Response(200, json={"ok": True})
            if request.url.path == "/auth/logout" and request.method == "POST":
                state["accounts"][0]["logged_in"] = False
                return httpx.Response(200, json={"ok": True})
            return httpx.Response(404)

        ui, video, hid, voice = self._make_ui(handler)
        try:
            # Switching to Tab 4 triggers background refresh without blocking step()/render().
            ui.step()
            t0 = time.monotonic()
            self._tap_region(ui, "tab:3")
            elapsed = time.monotonic() - t0
            self.assertEqual(ui.active_tab, 3)
            self.assertLess(elapsed, 0.45)

            deadline = time.monotonic() + 2.0
            while len(ui._accounts_list) < 6 and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertEqual(len(ui._accounts_list), 6)

            texts_p1 = "\n".join(self._render_and_capture_texts(ui))
            self.assertIn("账号切换", texts_p1)
            self.assertIn("扫码登录", texts_p1)
            self.assertIn("代理/系统", texts_p1)
            self.assertIn("1/2", texts_p1)
            self.assertIn("Codex", texts_p1)
            self.assertIn("Claude Code", texts_p1)
            self.assertNotIn("Hermes", texts_p1)

            # Tap next page -> shows page 2 with Copilot & Hermes.
            self._tap_region(ui, "accounts_next")
            texts_p2 = "\n".join(self._render_and_capture_texts(ui))
            self.assertIn("2/2", texts_p2)
            self.assertIn("Copilot", texts_p2)
            self.assertIn("Hermes", texts_p2)

            # Tap prev page -> activate acc-2 -> logout acc-1.
            self._tap_region(ui, "accounts_prev")
            self._render_and_capture_texts(ui)
            self._tap_region(ui, "activate:acc-2")
            deadline = time.monotonic() + 1.5
            while ui._accounts_active_id != "acc-2" and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertEqual(ui._accounts_active_id, "acc-2")

            self._render_and_capture_texts(ui)
            self._tap_region(ui, "logout:acc-1")
            deadline = time.monotonic() + 1.5
            while ("POST", "/auth/logout") not in calls and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertIn(("POST", "/auth/logout"), calls)

            # SSE events update accounts, auth session, and proxy cleanly.
            ui._dispatch_sse_event(
                "accounts.updated",
                '{"active_id":"acc-6","accounts":[{"id":"acc-6","provider":"hermes","sub_provider":"google-ai-ultra","logged_in":true}]}',
            )
            self.assertEqual(ui._accounts_active_id, "acc-6")
            ui._dispatch_sse_event("proxy.updated", '{"proxy_url":"socks5://127.0.0.1:1080"}')
            self.assertEqual(ui._proxy_url, "socks5://127.0.0.1:1080")
            ui._dispatch_sse_event(
                "auth.updated",
                '{"session":{"id":"s-sse","provider":"codex","flow":"device_code","state":"awaiting_user","verification_url":"https://auth.openai.com/device","user_code":"WXYZ-9876","remaining_sec":600}}',
            )
            self.assertIsNotNone(ui._auth_session)
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_scan_login_10_brands_qr_rules_keyboard_code_entry_and_proxy_system(self) -> None:
        posted_codes: list[bytes] = []
        posted_proxies: list[bytes] = []
        started_bodies: list[bytes] = []
        qr_texts: list[str] = []

        session_state: dict[str, object] = {}

        def handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/health":
                return httpx.Response(200, json={"status": "ok", "provider": "codex", "model": "gpt-5.2-codex", "llm_ready": True})
            if request.url.path == "/accounts":
                return httpx.Response(200, json={"ok": True, "active_id": "", "accounts": [], "detected_clis": {"codex": "/root/.pinea/bin/codex"}})
            if request.url.path == "/accounts/import" and request.method == "POST":
                return httpx.Response(200, json={"ok": True, "imported": 2, "accounts": []})
            if request.url.path == "/auth/status":
                return httpx.Response(200, json={"ok": True, "session": session_state or None})
            if request.url.path == "/auth/start" and request.method == "POST":
                started_bodies.append(request.content)
                session_state.clear()
                session_state.update(
                    {
                        "id": "sess-oauth-1",
                        "provider": "hermes",
                        "sub_provider": "google-ai-ultra",
                        "flow": "oauth_code",
                        "state": "awaiting_code",
                        "verification_url": "https://accounts.google.com/o/oauth2/v2/auth?client_id=test&long=" + "x" * 90,
                        "user_code": "1234-5678",
                        "prompt_hint": "输入回调验证码",
                        "remaining_sec": 300,
                        "needs_code_input": True,
                    }
                )
                return httpx.Response(200, json={"ok": True, "session": session_state})
            if request.url.path == "/auth/code" and request.method == "POST":
                posted_codes.append(request.content)
                session_state["state"] = "succeeded"
                return httpx.Response(200, json={"ok": True, "session": session_state})
            if request.url.path == "/auth/cancel" and request.method == "POST":
                session_state.clear()
                return httpx.Response(200, json={"ok": True})
            if request.url.path == "/config/proxy" and request.method == "GET":
                return httpx.Response(200, json={"ok": True, "proxy_url": ""})
            if request.url.path == "/config/proxy" and request.method == "POST":
                posted_proxies.append(request.content)
                return httpx.Response(200, json={"ok": True, "proxy_url": "http://127.0.0.1:7890"})
            if request.url.path == "/auth/network-check" and request.method == "GET":
                return httpx.Response(
                    200,
                    json={
                        "ok": True,
                        "results": [
                            {"name": "OpenAI", "ok": True},
                            {"name": "GitHub", "ok": True},
                            {"name": "Google", "ok": False},
                        ],
                    },
                )
            return httpx.Response(404)

        ui, video, hid, voice = self._make_ui(handler)
        try:
            ui.active_tab = 3
            ui.step()
            self._tap_region(ui, "subtab:login")
            login_texts = "\n".join(self._render_and_capture_texts(ui))
            for brand_label in (
                "OpenBMB MAP",
                "Codex [路由]",
                "OpenCode",
                "Antigravity",
                "Claude Code [路由]",
                "Copilot",
                "WorkBuddy",
                "CodeBuddy",
                "导入本机配置",
            ):
                self.assertIn(brand_label, login_texts)

            self._tap_region(ui, "brands_next")
            page2_texts = "\n".join(self._render_and_capture_texts(ui))
            for brand_label in (
                "ZCode",
                "Qoder",
                "Hermes [Ultra]",
            ):
                self.assertIn(brand_label, page2_texts)

            # Tap Hermes brand -> enters Active Auth Session view.
            self._tap_region(ui, "brand:hermes")
            deadline = time.monotonic() + 1.5
            while ui._auth_session is None and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertIsNotNone(ui._auth_session)

            # Verify oauth_code QR encodes /auth/go/<session_id>.
            with mock.patch("pinea_hw.ui.app_ui.draw_qr_code", side_effect=lambda _d, t, *_a, **_kw: qr_texts.append(t)):
                sess_texts = "\n".join(self._render_and_capture_texts(ui))
            self.assertEqual(qr_texts[-1], f"http://{ui._ip_addr}:8080/auth/go/sess-oauth-1")
            self.assertIn("Hermes / google-ai-ultra", sess_texts)
            self.assertIn("1234-5678", sess_texts)
            self.assertIn("剩余 05:00", sess_texts)

            # Verify device_code QR <= 80 chars encodes verification_url directly.
            ui._apply_auth_session(
                {
                    "id": "sess-dev-1",
                    "provider": "github_copilot",
                    "flow": "device_code",
                    "state": "awaiting_user",
                    "verification_url": "https://github.com/login/device",
                    "user_code": "ABCD-1234",
                    "remaining_sec": 600,
                }
            )
            qr_texts.clear()
            with mock.patch("pinea_hw.ui.app_ui.draw_qr_code", side_effect=lambda _d, t, *_a, **_kw: qr_texts.append(t)):
                self._render_and_capture_texts(ui)
            self.assertEqual(qr_texts[-1], "https://github.com/login/device")

            # Toggle 手机扫码回填 -> encodes http://<ip>:8080/#auth.
            self._tap_region(ui, "auth_phone_qr")
            qr_texts.clear()
            with mock.patch("pinea_hw.ui.app_ui.draw_qr_code", side_effect=lambda _d, t, *_a, **_kw: qr_texts.append(t)):
                self._render_and_capture_texts(ui)
            self.assertEqual(qr_texts[-1], f"http://{ui._ip_addr}:8080/#auth")

            # Tap 键盘输验证码 -> switches to Tab 2 custom input -> submit POSTs /auth/code and returns to Tab 4!
            self._tap_region(ui, "auth_kbd_code")
            self.assertEqual(ui.active_tab, 2)
            self.assertTrue(ui.touch_keyboard.custom_active)
            ui.touch_keyboard.append_char("9")
            ui.touch_keyboard.append_char("9")
            ui.touch_keyboard.append_char("0")
            ui.touch_keyboard.append_char("0")
            self._render_and_capture_texts(ui)
            self._tap_region(ui, "custom_submit")

            self.assertEqual(ui.active_tab, 3)
            self.assertEqual(ui._tab4_subtab, "login")
            self.assertFalse(ui.touch_keyboard.custom_active)
            deadline = time.monotonic() + 1.5
            while not posted_codes and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertEqual(len(posted_codes), 1)
            self.assertIn(b"9900", posted_codes[0])

            # Tap 取消 -> clears session and returns to brand grid.
            self._render_and_capture_texts(ui)
            self._tap_region(ui, "auth_cancel")
            self.assertIsNone(ui._auth_session)

            # Switch to 代理/系统 -> test proxy entry and network check + Exit button.
            self._tap_region(ui, "subtab:system")
            sys_texts = "\n".join(self._render_and_capture_texts(ui))
            self.assertIn("设置代理", sys_texts)
            self.assertIn("连通性检测", sys_texts)
            self.assertIn("退出", sys_texts)

            self._tap_region(ui, "network_check")
            deadline = time.monotonic() + 1.5
            while not ui._network_check_summary or "正在检测" in ui._network_check_summary:
                if time.monotonic() >= deadline:
                    break
                time.sleep(0.02)
            self.assertIn("2/3", ui._network_check_summary)

            self._tap_region(ui, "set_proxy")
            self.assertEqual(ui.active_tab, 2)
            ui.touch_keyboard.text = "http://127.0.0.1:7890"
            self._render_and_capture_texts(ui)
            self._tap_region(ui, "custom_submit")
            self.assertEqual(ui.active_tab, 3)
            self.assertEqual(ui._tab4_subtab, "system")
            deadline = time.monotonic() + 1.5
            while not posted_proxies and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertIn(b"http://127.0.0.1:7890", posted_proxies[0])

            # Verify render-key dirty skipping on Tab 4.
            ui.step()
            self.assertIsNone(ui.step(force_render=False))
            ui._tab4_subtab = "accounts"
            img_dirty = ui.step(force_render=False)
            self.assertIsNotNone(img_dirty)
            if img_dirty is not None:
                img_dirty.close()
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_goto_add_login_no_deadlock_and_back_to_brands_from_terminal_state(self) -> None:
        def handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/health":
                return httpx.Response(200, json={"status": "ok", "provider": "github_copilot", "llm_ready": True})
            if request.url.path == "/auth/status":
                return httpx.Response(
                    200,
                    json={
                        "ok": True,
                        "session": {
                            "id": "sess-gh-1",
                            "provider": "github_copilot",
                            "flow": "device_code",
                            "state": "awaiting_code",
                            "verification_url": "https://github.com/login/device",
                            "user_code": "GHCD-9988",
                            "remaining_sec": 450,
                        },
                    },
                )
            return httpx.Response(404)

        ui, video, hid, voice = self._make_ui(handler)
        try:
            ui._apply_auth_session(
                {
                    "id": "sess-gh-1",
                    "provider": "github_copilot",
                    "flow": "device_code",
                    "state": "awaiting_code",
                    "verification_url": "https://github.com/login/device",
                    "user_code": "GHCD-9988",
                    "remaining_sec": 450,
                }
            )
            t = threading.Thread(target=ui._goto_add_login, daemon=True)
            t.start()
            t.join(timeout=1.0)
            self.assertFalse(t.is_alive())
            self.assertEqual(ui._tab4_subtab, "login")
            self.assertIsNotNone(ui._auth_session)

            # Terminal state (succeeded) still shows 返回品牌列表 so user is never trapped.
            ui._apply_auth_session(
                {
                    "id": "sess-gh-done",
                    "provider": "github_copilot",
                    "flow": "device_code",
                    "state": "succeeded",
                    "remaining_sec": 0,
                }
            )
            ui.active_tab = 3
            ui._tab4_subtab = "login"
            texts = "\n".join(self._render_and_capture_texts(ui))
            self.assertIn("返回品牌列表", texts)
            self._tap_region(ui, "auth_back_brands")
            brand_texts = "\n".join(self._render_and_capture_texts(ui))
            self.assertIn("Codex [路由]", brand_texts)
            self.assertIn("导入本机配置", brand_texts)
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_qr_lru_cache_hits_and_nonblocking_screenshot_chat(self) -> None:
        encode_qr_matrix.cache_clear()
        _render_qr_image.cache_clear()
        img = Image.new("RGB", (220, 220), (0, 0, 0))
        draw = ImageDraw.Draw(img)
        url = "https://auth.openai.com/codex/device"
        draw_qr_code(draw, url, 10, 10, 180)
        m_info1 = encode_qr_matrix.cache_info()
        r_info1 = _render_qr_image.cache_info()
        self.assertEqual(m_info1.misses, 1)
        self.assertEqual(r_info1.misses, 1)

        t0 = time.monotonic()
        draw_qr_code(draw, url, 10, 10, 180)
        elapsed = time.monotonic() - t0
        img.close()
        self.assertEqual(_render_qr_image.cache_info().hits, 1)
        self.assertLess(elapsed, 0.02)

        # Verify send_chat_message(..., with_screenshot=True) offloads snapshot capture off UI thread.
        posted_bodies: list[bytes] = []

        def handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/sessions":
                return httpx.Response(200, json={"id": "sess-snap-1"})
            if request.url.path == "/sessions/sess-snap-1/messages":
                posted_bodies.append(request.content)
                return httpx.Response(202, json={"run_id": "run-1"})
            return httpx.Response(404)

        ui, video, hid, voice = self._make_ui(handler)
        try:
            orig_get_snapshot = video.get_snapshot

            def slow_snapshot():
                time.sleep(0.15)
                return orig_get_snapshot()

            with mock.patch.object(video, "get_snapshot", side_effect=slow_snapshot) as snap_spy:
                t_start = time.monotonic()
                ui.send_chat_message("分析画面", source="touch", with_screenshot=True)
                self.assertLess(time.monotonic() - t_start, 0.05)

                deadline = time.monotonic() + 2.0
                while not posted_bodies and time.monotonic() < deadline:
                    time.sleep(0.02)
            self.assertEqual(snap_spy.call_count, 1)
            self.assertEqual(len(posted_bodies), 1)
            self.assertIn(b"image_b64", posted_bodies[0])
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_late_cancelled_sse_after_auth_cancel_does_not_reopen_modal(self) -> None:
        def handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/health":
                return httpx.Response(200, json={"status": "ok", "provider": "github_copilot", "llm_ready": True})
            if request.url.path == "/auth/cancel" and request.method == "POST":
                return httpx.Response(200, json={"ok": True})
            return httpx.Response(404)

        ui, video, hid, voice = self._make_ui(handler)
        try:
            ui.active_tab = 3
            ui._tab4_subtab = "login"
            ui._apply_auth_session(
                {
                    "id": "sess-race-1",
                    "provider": "github_copilot",
                    "flow": "device_code",
                    "state": "awaiting_code",
                    "verification_url": "https://github.com/login/device",
                    "user_code": "RACE-1122",
                    "remaining_sec": 450,
                }
            )
            self._render_and_capture_texts(ui)
            self._tap_region(ui, "auth_cancel")
            self.assertIsNone(ui._auth_session)

            # Late SSE auth.updated with state=cancelled must NOT re-open the modal.
            ui._dispatch_sse_event(
                "auth.updated",
                '{"session":{"id":"sess-race-1","provider":"github_copilot","state":"cancelled","remaining_sec":0}}',
            )
            self.assertIsNone(ui._auth_session)
            brand_texts = "\n".join(self._render_and_capture_texts(ui))
            self.assertIn("导入本机配置", brand_texts)
            self.assertNotIn("RACE-1122", brand_texts)
            self.assertTrue(any(r.label == "import_local_configs" for r in ui._hit_regions))
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_start_auth_interrupted_by_cancel_or_back_does_not_reopen_modal(self) -> None:
        cancelled_ids: list[str] = []
        start_returned = threading.Event()

        def handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/health":
                return httpx.Response(200, json={"status": "ok", "provider": "codex", "llm_ready": True})
            if request.url.path == "/auth/start" and request.method == "POST":
                time.sleep(0.2)
                start_returned.set()
                return httpx.Response(
                    200,
                    json={
                        "ok": True,
                        "session": {
                            "id": "sess-stale-99",
                            "provider": "codex",
                            "flow": "device_code",
                            "state": "awaiting_user",
                            "verification_url": "https://auth.openai.com/codex/device",
                            "user_code": "STAL-9999",
                            "remaining_sec": 600,
                        },
                    },
                )
            if request.url.path == "/auth/cancel" and request.method == "POST":
                cancelled_ids.append(request.content.decode("utf-8"))
                return httpx.Response(200, json={"ok": True})
            return httpx.Response(404)

        ui, video, hid, voice = self._make_ui(handler)
        try:
            ui.active_tab = 3
            ui._tab4_subtab = "login"
            ui._apply_auth_session(
                {
                    "id": "sess-old-1",
                    "provider": "github_copilot",
                    "flow": "device_code",
                    "state": "awaiting_code",
                    "user_code": "OLD1-0000",
                    "remaining_sec": 300,
                }
            )
            ui._start_auth_async("codex")
            self.assertIsNone(ui._auth_session)
            time.sleep(0.03)
            ui._cancel_auth_async("")

            self.assertTrue(start_returned.wait(timeout=1.5))
            deadline = time.monotonic() + 1.5
            while not any("sess-stale-99" in item for item in cancelled_ids) and time.monotonic() < deadline:
                time.sleep(0.02)

            self.assertIsNone(ui._auth_session)
            self.assertTrue(any("sess-stale-99" in item for item in cancelled_ids))
            brand_texts = "\n".join(self._render_and_capture_texts(ui))
            self.assertIn("导入本机配置", brand_texts)
            self.assertNotIn("STAL-9999", brand_texts)
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()


if __name__ == "__main__":
    unittest.main()
