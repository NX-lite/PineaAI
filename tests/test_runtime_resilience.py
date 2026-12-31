"""Regression tests for core-go supervision, headless SSE E-Stop sync, PineaUI resilience, and scripts."""

from __future__ import annotations

import os
import pwd
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

import httpx

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "device-app"))

import main as device_main  # noqa: E402
from main import CoreProcessSupervisor, ensure_home_env, parse_args, resolve_data_dir  # noqa: E402
from pinea_hw.config import load_config  # noqa: E402
from pinea_hw.hid import HIDManager, MockHIDBackend  # noqa: E402
from pinea_hw.safety import CoreEStopSubscriber, EStopController  # noqa: E402
from pinea_hw.ui import PineaUI  # noqa: E402
from pinea_hw.video import MockVideoSource, VideoManager  # noqa: E402
from pinea_hw.voice import MockASR, MockAudioIO, MockTTS, VoicePipeline  # noqa: E402


class TestRuntimeResilience(unittest.TestCase):
    def test_core_process_supervisor_restarts_with_backoff(self) -> None:
        cfg = load_config(mock=True)
        stop_event = threading.Event()
        starts: list[float] = []

        class FakeProc:
            def __init__(self, alive_checks: int) -> None:
                self._checks = alive_checks
                self.returncode = None
                self.terminated = False

            def poll(self):
                if self.terminated:
                    return 0
                if self._checks > 0:
                    self._checks -= 1
                    return None
                self.returncode = -9
                return -9

            def terminate(self) -> None:
                self.terminated = True

            def wait(self, timeout: float = 1.0) -> int:
                return 0

        procs = [FakeProc(0), FakeProc(0), FakeProc(100)]

        def fake_start(_bin, _cfg, _cfg_path):
            starts.append(time.monotonic())
            return procs[min(len(starts) - 1, len(procs) - 1)]

        sup = CoreProcessSupervisor(
            Path("/tmp/fake-core"),
            cfg,
            None,
            stop_event,
            start_fn=fake_start,
            min_backoff=0.05,
            max_backoff=0.2,
            poll_interval=0.02,
        )
        sup.start()
        deadline = time.monotonic() + 2.0
        while len(starts) < 3 and time.monotonic() < deadline:
            time.sleep(0.02)
        sup.stop()
        self.assertGreaterEqual(len(starts), 3)

    def test_headless_core_estop_sse_subscriber(self) -> None:
        estop = EStopController(initial_active=False)
        stop_event = threading.Event()
        served = threading.Event()

        def sse_handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/events":
                served.set()
                payload = (
                    "event: estop.triggered\n"
                    'data: {"active":true,"reason":"core_http"}\n\n'
                ).encode("utf-8")
                return httpx.Response(200, content=payload, headers={"Content-Type": "text/event-stream"})
            return httpx.Response(404)

        sub = CoreEStopSubscriber(
            "http://127.0.0.1:4096",
            estop,
            stop_event=stop_event,
            transport=httpx.MockTransport(sse_handler),
            reconnect_delay=0.05,
        )
        sub.start()
        self.assertTrue(served.wait(timeout=1.5))
        deadline = time.monotonic() + 1.5
        while not estop.is_active() and time.monotonic() < deadline:
            time.sleep(0.02)
        sub.stop()
        self.assertTrue(estop.is_active())
        self.assertEqual(estop.reason, "core_http")

    def test_pinea_ui_step_exception_boundary(self) -> None:
        cfg = load_config(mock=True)
        estop = EStopController(initial_active=False)
        video = VideoManager(cfg.video, sources={"mock": MockVideoSource(width=320, height=240)})
        hid = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})
        voice = VoicePipeline(
            cfg.voice,
            estop=estop,
            audio_io=MockAudioIO(),
            asr=MockASR(),
            tts=MockTTS(),
        )
        ui = PineaUI(config=cfg, estop=estop, video=video, hid=hid, voice=voice, mock=True, headless=True)
        try:
            orig_render = ui.render
            call_count = {"n": 0}
            stop_ev = threading.Event()

            def flaky_render():
                call_count["n"] += 1
                if call_count["n"] == 1:
                    raise RuntimeError("transient render fault")
                if call_count["n"] >= 3:
                    stop_ev.set()
                return orig_render()

            ui.render = flaky_render  # type: ignore[method-assign]
            ui.run_forever(stop_event=stop_ev)
            self.assertGreaterEqual(call_count["n"], 3)
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_pinea_ui_async_ptt_does_not_block_step(self) -> None:
        cfg = load_config(mock=True)
        estop = EStopController(initial_active=False)
        video = VideoManager(cfg.video, sources={"mock": MockVideoSource(width=320, height=240)})
        hid = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})

        class SlowASR(MockASR):
            def transcribe(self, pcm16_bytes: bytes, sample_rate: int = 16000) -> str:
                time.sleep(0.08)
                return "异步语音指令"

        voice = VoicePipeline(
            cfg.voice,
            estop=estop,
            audio_io=MockAudioIO(),
            asr=SlowASR(),
            tts=MockTTS(),
        )
        ui = PineaUI(config=cfg, estop=estop, video=video, hid=hid, voice=voice, mock=True, headless=True)
        posted: list[tuple[str, str]] = []
        ui._post_chat_async = lambda text, source, _img: posted.append((text, source))  # type: ignore[method-assign]
        try:
            ui.step()
            assert ui._ptt_rect is not None
            cx = ui._ptt_rect.x + ui._ptt_rect.w // 2
            cy = ui._ptt_rect.y + ui._ptt_rect.h // 2
            ui.display.inject_touch(cx, cy, True)
            ui.step()
            voice.process_audio_chunk(b"\x10\x00" * 400)
            ui.display.inject_touch(cx, cy, False)
            t0 = time.monotonic()
            ui.step()
            self.assertLess(time.monotonic() - t0, 0.05)
            deadline = time.monotonic() + 1.5
            while not posted and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertEqual(posted, [("异步语音指令", "voice")])
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_pinea_ui_ensure_session_locked(self) -> None:
        cfg = load_config(mock=True)
        estop = EStopController(initial_active=False)
        video = VideoManager(cfg.video, sources={"mock": MockVideoSource(width=320, height=240)})
        hid = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})
        voice = VoicePipeline(cfg.voice, estop=estop, audio_io=MockAudioIO(), asr=MockASR(), tts=MockTTS())
        ui = PineaUI(config=cfg, estop=estop, video=video, hid=hid, voice=voice, mock=True, headless=True)
        session_posts = {"n": 0}

        def handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/sessions":
                session_posts["n"] += 1
                time.sleep(0.02)
                return httpx.Response(200, json={"id": "ui-sess-1"})
            return httpx.Response(404)

        client = httpx.Client(transport=httpx.MockTransport(handler))
        try:
            barrier = threading.Barrier(4)
            sids: list[str] = []
            lock = threading.Lock()

            def worker() -> None:
                barrier.wait()
                sid = ui._ensure_session(client)
                with lock:
                    sids.append(sid)

            threads = [threading.Thread(target=worker) for _ in range(4)]
            for th in threads:
                th.start()
            for th in threads:
                th.join(timeout=2.0)
            self.assertEqual(sids, ["ui-sess-1"] * 4)
            self.assertEqual(session_posts["n"], 1)
        finally:
            client.close()
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_usb_profile_and_deploy_scripts(self) -> None:
        repo_root = Path(__file__).resolve().parents[1]
        usb_script = repo_root / "device-app" / "scripts" / "switch_usb_profile.sh"
        deploy_script = repo_root / "device-app" / "scripts" / "deploy.sh"

        for script in (usb_script, deploy_script):
            syn = subprocess.run(["bash", "-n", str(script)], capture_output=True, text=True)
            self.assertEqual(syn.returncode, 0, msg=syn.stderr)

        with tempfile.NamedTemporaryFile("w", delete=False, encoding="utf-8") as tf:
            tf.write(
                "maix_usb_mode=device\n"
                "maix_usb_ncm=1\n"
                "maix_usb_rndis=1\n"
                "maix_usb_uvc=1\n"
                "maix_usb_hid_keyboard=0\n"
                "maix_usb_hid_mouse=0\n"
                "maix_usb_hid_touchpad=0\n"
                "maix_usb_hid_adb=1\n"
                "other_setting=keep_me\n"
            )
            cfg_path = tf.name

        try:
            env = dict(os.environ, BOOT_CONFIGS=cfg_path)
            res_hid = subprocess.run(
                ["bash", str(usb_script), "--dry-run", "device-hid"],
                capture_output=True,
                text=True,
                env=env,
            )
            self.assertEqual(res_hid.returncode, 0, msg=res_hid.stderr)
            self.assertIn("other_setting=keep_me", res_hid.stdout)
            self.assertIn("maix_usb_mode=device", res_hid.stdout)
            self.assertIn("maix_usb_ncm=0", res_hid.stdout)
            self.assertIn("maix_usb_rndis=0", res_hid.stdout)
            self.assertIn("pinea_usb_gud=1", res_hid.stdout)
            self.assertIn("maix_usb_hid_keyboard=1", res_hid.stdout)
            self.assertIn("maix_usb_hid_mouse=1", res_hid.stdout)
            self.assertIn("maix_usb_hid_touchpad=1", res_hid.stdout)
            self.assertIn("maix_usb_hid_adb=0", res_hid.stdout)
            self.assertIn("maix_usb_uvc=0", res_hid.stdout)

            res_cap = subprocess.run(
                ["bash", str(usb_script), "host-capture", "--dry-run"],
                capture_output=True,
                text=True,
                env=env,
            )
            self.assertEqual(res_cap.returncode, 0, msg=res_cap.stderr)
            self.assertIn("maix_usb_uvc=1", res_cap.stdout)
            self.assertIn("maix_usb_hid_keyboard=0", res_cap.stdout)
            self.assertIn("maix_usb_hid_adb=1", res_cap.stdout)
        finally:
            os.unlink(cfg_path)

        deploy_text = deploy_script.read_text(encoding="utf-8")
        self.assertIn("COPYFILE_DISABLE=1", deploy_text)
        self.assertIn("chown -R root:root", deploy_text)
        self.assertIn("chmod -R a+rX", deploy_text)
        self.assertIn("--no-restart-launcher", deploy_text)
        self.assertIn("gen_app_info.py /maixapp/apps", deploy_text)
        self.assertIn("systemctl restart launcher", deploy_text)

    def test_pinea_ui_exits_cleanly_on_maix_need_exit(self) -> None:
        cfg = load_config(mock=True)
        estop = EStopController(initial_active=False)
        video = VideoManager(cfg.video, sources={"mock": MockVideoSource(width=320, height=240)})
        hid = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})
        voice = VoicePipeline(
            cfg.voice,
            estop=estop,
            audio_io=MockAudioIO(),
            asr=MockASR(),
            tts=MockTTS(),
        )
        ui = PineaUI(config=cfg, estop=estop, video=video, hid=hid, voice=voice, mock=True, headless=True)
        try:
            # Mock/headless guard must always report False.
            self.assertFalse(ui.display.need_exit())
            self.assertFalse(ui._need_exit())

            # Simulate Maix hardware mode where maix.app.need_exit() flips True on the 2nd check.
            checks = {"n": 0}

            class FakeMaixApp:
                @staticmethod
                def need_exit() -> bool:
                    checks["n"] += 1
                    return checks["n"] >= 2

            ui.display.mock = False
            ui.display.headless = False
            ui.display._maix_app = FakeMaixApp()

            orig_step = ui.step
            steps = {"n": 0}

            def counting_step(*args, **kwargs):
                steps["n"] += 1
                return orig_step(*args, **kwargs)

            ui.step = counting_step  # type: ignore[method-assign]
            ui.run_forever()
            self.assertGreaterEqual(checks["n"], 2)
            self.assertEqual(steps["n"], 1)
            self.assertFalse(ui._running)
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_parse_args_ignores_empty_and_unknown_launcher_args(self) -> None:
        ns_empty = parse_args([""])
        self.assertFalse(ns_empty.headless)
        self.assertFalse(ns_empty.mock)
        self.assertIsNone(ns_empty.config)

        ns_headless = parse_args(["", "   ", "--headless"])
        self.assertTrue(ns_headless.headless)

        ns_extra = parse_args(["some_start_param", "--mock", "--extra-flag=1"])
        self.assertTrue(ns_extra.mock)

    def test_load_config_discovers_user_pinea_yaml_and_sets_loaded_path(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            fake_home = Path(td)
            pinea_dir = fake_home / ".pinea"
            pinea_dir.mkdir(parents=True, exist_ok=True)
            cfg_file = pinea_dir / "pinea-agent.yaml"
            cfg_file.write_text(
                "llm:\n"
                "  model: \"test-user-model\"\n"
                "core:\n"
                "  data_dir: \"./data\"\n",
                encoding="utf-8",
            )

            with mock.patch.dict(os.environ, {"HOME": str(fake_home)}, clear=False):
                os.environ.pop("PINEA_CONFIG", None)
                with mock.patch("pinea_hw.config.Path") as mock_path_cls:
                    # Use real Path for everything except /maixapp and /root system paths so host files never shadow.
                    real_path = Path

                    def path_side_effect(*args):
                        p = real_path(*args)
                        if str(p) in ("/maixapp/apps/pinea_agent/pinea-agent.yaml", "/root/.pinea/pinea-agent.yaml"):
                            return real_path(fake_home / "__nonexistent_sys__" / p.name)
                        return p

                    mock_path_cls.side_effect = path_side_effect
                    cfg = load_config()

            self.assertEqual(cfg.llm.model, "test-user-model")
            self.assertEqual(cfg.loaded_path, str(cfg_file.resolve()))

    def test_pinea_ui_exit_button_in_settings_tab_stops_loop(self) -> None:
        cfg = load_config(mock=True)
        estop = EStopController(initial_active=False)
        video = VideoManager(cfg.video, sources={"mock": MockVideoSource(width=320, height=240)})
        hid = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})
        voice = VoicePipeline(
            cfg.voice,
            estop=estop,
            audio_io=MockAudioIO(),
            asr=MockASR(),
            tts=MockTTS(),
        )
        ui = PineaUI(config=cfg, estop=estop, video=video, hid=hid, voice=voice, mock=True, headless=True)
        try:
            ui.active_tab = 3
            ui.step()
            self.assertIsNotNone(ui._exit_rect)
            exit_rect = ui._exit_rect
            assert exit_rect is not None
            cx, cy = exit_rect.center

            steps = {"n": 0}
            orig_step = ui.step

            def scripted_step(*args, **kwargs):
                steps["n"] += 1
                if steps["n"] == 1:
                    ui.display.inject_touch(cx, cy, True)
                elif steps["n"] == 2:
                    ui.display.inject_touch(cx, cy, False)
                return orig_step(*args, **kwargs)

            ui.step = scripted_step  # type: ignore[method-assign]
            ui.run_forever()
            self.assertEqual(steps["n"], 2)
            self.assertFalse(ui._running)
            self.assertTrue(ui._stop_event.is_set())
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_display_backend_letterboxes_custom_dimensions(self) -> None:
        from PIL import Image
        from pinea_hw.ui.theme import DisplayBackend

        disp = DisplayBackend(mock=True, headless=True)
        disp.width = 480
        disp.height = 640
        src = Image.new("RGB", (640, 480), (20, 40, 60))
        try:
            disp.show(src)
            out = disp.latest_frame()
            self.assertIsNotNone(out)
            assert out is not None
            self.assertEqual(out.size, (480, 640))
            out.close()
        finally:
            src.close()
            disp.close()

    def test_main_passes_config_and_absolute_data_dir_when_home_unset(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            fake_home = Path(td)
            pinea_dir = fake_home / ".pinea"
            pinea_dir.mkdir(parents=True, exist_ok=True)
            cfg_file = pinea_dir / "pinea-agent.yaml"
            cfg_file.write_text(
                "core:\n"
                "  listen: \"127.0.0.1:0\"\n"
                "  data_dir: \"./data\"\n"
                "  gateway_host: \"127.0.0.1\"\n"
                "  gateway_port: 0\n",
                encoding="utf-8",
            )
            fake_core = fake_home / "pinea-core"
            fake_core.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            fake_core.chmod(0o755)

            captured_cmds: list[list[str]] = []

            class DummyProc:
                def poll(self):
                    return None

                def terminate(self) -> None:
                    pass

                def wait(self, timeout: float = 1.0) -> int:
                    return 0

            def fake_popen(cmd, *args, **kwargs):
                captured_cmds.append(list(cmd))
                return DummyProc()

            class DummyGateway:
                def __init__(self, *args, **kwargs) -> None:
                    pass

                def start(self) -> None:
                    pass

                def stop(self) -> None:
                    pass

            class DummyEStopSub:
                def __init__(self, _url, _estop, stop_event=None, **_kwargs) -> None:
                    self._stop_event = stop_event

                def start(self) -> None:
                    if self._stop_event is not None:
                        self._stop_event.set()

                def stop(self) -> None:
                    pass

            env_patch = dict(os.environ)
            env_patch.pop("HOME", None)
            env_patch.pop("PINEA_CONFIG", None)

            with mock.patch.dict(os.environ, env_patch, clear=True):
                with mock.patch("os.geteuid", return_value=1000, create=True):
                    with mock.patch("pwd.getpwuid", return_value=SimpleNamespace(pw_dir=str(fake_home))):
                        with mock.patch.object(device_main.subprocess, "Popen", side_effect=fake_popen):
                            with mock.patch.object(device_main, "GatewayServer", DummyGateway):
                                with mock.patch.object(device_main, "CoreEStopSubscriber", DummyEStopSub):
                                    rc = device_main.main(
                                        ["", "--headless", "--mock", "--core-bin", str(fake_core)]
                                    )
                self.assertEqual(rc, 0)
                self.assertEqual(os.environ.get("HOME"), str(fake_home))

            self.assertEqual(len(captured_cmds), 1)
            cmd = captured_cmds[0]
            self.assertIn("--config", cmd)
            cfg_idx = cmd.index("--config")
            self.assertEqual(Path(cmd[cfg_idx + 1]).resolve(), cfg_file.resolve())

            self.assertIn("--data-dir", cmd)
            dd_idx = cmd.index("--data-dir")
            data_dir_val = cmd[dd_idx + 1]
            self.assertTrue(os.path.isabs(data_dir_val))
            self.assertEqual(data_dir_val, os.path.abspath(str(pinea_dir / "data")))

        # Also verify root euid fallback sets HOME=/root and resolves ./data under /root/.pinea.
        with mock.patch.dict(os.environ, {}, clear=True):
            with mock.patch("os.geteuid", return_value=0, create=True):
                self.assertEqual(ensure_home_env(), "/root")
                self.assertEqual(resolve_data_dir("./data"), "/root/.pinea/data")


if __name__ == "__main__":
    unittest.main()
