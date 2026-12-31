"""PineaCAM device-app launcher orchestrating core-go, gateway, hardware, voice, and UI."""

from __future__ import annotations

import argparse
import logging
import os
import shutil
import signal
import subprocess
import sys
import threading
import time
from pathlib import Path
from typing import Any, Optional


def _bootstrap_ld_library_path() -> None:
    if not sys.platform.startswith("linux"):
        return
    if os.environ.get("PINEA_LD_BOOTSTRAPPED") == "1":
        return
    if not sys.argv or not os.path.isfile(sys.argv[0]):
        return
    candidates = ("/usr/local/lib", "/maixapp/lib", "/opt/lib", "/opt/usr/lib", "/soc/lib", "/usr/lib")
    extra_dirs = [p for p in candidates if os.path.isdir(p)]
    if not extra_dirs:
        return
    cur = os.environ.get("LD_LIBRARY_PATH", "")
    parts = [p for p in cur.split(":") if p]
    if all(d in parts for d in extra_dirs):
        return
    merged: list[str] = []
    for d in extra_dirs + parts:
        if d not in merged:
            merged.append(d)
    os.environ["LD_LIBRARY_PATH"] = ":".join(merged)
    os.environ["PINEA_LD_BOOTSTRAPPED"] = "1"
    os.execv(sys.executable, [sys.executable] + sys.argv)


_bootstrap_ld_library_path()

_APP_DIR = Path(__file__).resolve().parent
if str(_APP_DIR) not in sys.path:
    sys.path.insert(0, str(_APP_DIR))

from pinea_hw.config import Config, auto_configure_production_voice, load_config
from pinea_hw.gateway import GatewayServer, create_app
from pinea_hw.hid import HIDManager
from pinea_hw.safety import CoreEStopSubscriber, EStopController
from pinea_hw.ui import PineaUI
from pinea_hw.video import VideoManager
from pinea_hw.voice import VoicePipeline

logger = logging.getLogger("pinea_app")


def ensure_home_env() -> str:
    """Ensure HOME is populated when launched by minimal service/launcher environments."""
    home = os.environ.get("HOME", "").strip()
    if not home:
        if hasattr(os, "geteuid") and os.geteuid() == 0:
            home = "/root"
        else:
            try:
                import pwd

                home = pwd.getpwuid(os.getuid()).pw_dir
            except Exception:
                home = "/tmp"
        os.environ["HOME"] = home
    return home


def resolve_data_dir(
    data_dir: str,
    *,
    home: Optional[str] = None,
    app_dir: Optional[Path] = None,
) -> str:
    """Resolve relative core data_dir against ~/.pinea (when HOME=/root or ~/.pinea exists) or app_dir."""
    raw = (data_dir or "").strip() or "./data"
    expanded = os.path.expanduser(raw)
    p = Path(expanded)
    if p.is_absolute():
        return os.path.abspath(str(p))

    eff_home = (home if home is not None else os.environ.get("HOME", "")).strip()
    if eff_home:
        pinea_dir = Path(eff_home) / ".pinea"
        if eff_home == "/root" or pinea_dir.is_dir():
            return os.path.abspath(str(pinea_dir / p))

    base_dir = app_dir if app_dir is not None else _APP_DIR
    return os.path.abspath(str(base_dir / p))


def parse_args(argv: Optional[list[str]] = None) -> argparse.Namespace:
    raw_argv = list(sys.argv[1:] if argv is None else argv)
    cleaned = [a for a in raw_argv if a and a.strip()]
    parser = argparse.ArgumentParser(
        prog="pinea-device-app",
        description="PineaCAM dual-mode AI voice assistant & remote KVM device runtime",
    )
    parser.add_argument(
        "--config",
        default=None,
        help="Path to pinea-agent.yaml configuration file",
    )
    parser.add_argument(
        "--mock",
        action="store_true",
        help="Run with mock video, HID, voice, and display drivers",
    )
    parser.add_argument(
        "--headless",
        action="store_true",
        help="Run without initializing Maix Display/TouchScreen UI loop",
    )
    parser.add_argument(
        "--core-bin",
        default=None,
        help="Path to pinea-core binary (optional in --mock mode)",
    )
    args, _unknown = parser.parse_known_args(cleaned)
    return args


def resolve_core_binary(explicit: Optional[str]) -> Optional[Path]:
    if explicit:
        p = Path(explicit).expanduser()
        return p if p.is_file() else None

    app_dir = Path(__file__).resolve().parent
    repo_root = app_dir.parent
    candidates = [
        app_dir / "pinea-core",
        app_dir / "bin" / "pinea-core-arm64",
        repo_root / "dist" / "pinea-core",
    ]
    if sys.platform.startswith("linux"):
        candidates.append(repo_root / "dist" / "pinea-core-arm64")
    for cand in candidates:
        if cand.is_file() and os.access(cand, os.X_OK):
            return cand

    which_bin = shutil.which("pinea-core")
    if which_bin:
        return Path(which_bin)
    return None


def start_core_process(
    core_bin: Path,
    cfg: Config,
    config_path: Optional[str],
) -> subprocess.Popen[bytes]:
    cmd = [str(core_bin)]
    resolved_cfg = config_path or cfg.loaded_path
    if resolved_cfg and Path(resolved_cfg).is_file():
        cmd.extend(["--config", str(Path(resolved_cfg).resolve())])
    cmd.extend(["--listen", cfg.core.listen])
    cmd.extend(["--data-dir", resolve_data_dir(cfg.core.data_dir)])
    cmd.extend(["--hw-url", cfg.core.hw_url])
    logger.info("Starting pinea-core: %s", " ".join(cmd))
    return subprocess.Popen(cmd)


def stop_core_process(proc: Optional[subprocess.Popen[bytes]]) -> None:
    if proc is None or proc.poll() is not None:
        return
    proc.terminate()
    try:
        proc.wait(timeout=4.0)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait(timeout=2.0)


class CoreProcessSupervisor:
    """Supervises pinea-core with exponential backoff restart across headless and UI modes."""

    def __init__(
        self,
        core_bin: Path,
        cfg: Config,
        config_path: Optional[str],
        stop_event: threading.Event,
        *,
        start_fn: Any = start_core_process,
        stop_fn: Any = stop_core_process,
        min_backoff: float = 1.0,
        max_backoff: float = 15.0,
        stable_reset_sec: float = 10.0,
        poll_interval: float = 0.25,
    ) -> None:
        self._core_bin = core_bin
        self._cfg = cfg
        self._config_path = config_path
        self._stop_event = stop_event
        self._start_fn = start_fn
        self._stop_fn = stop_fn
        self._min_backoff = max(0.01, float(min_backoff))
        self._max_backoff = max(self._min_backoff, float(max_backoff))
        self._stable_reset_sec = max(0.1, float(stable_reset_sec))
        self._poll_interval = max(0.01, float(poll_interval))
        self._lock = threading.Lock()
        self._proc: Optional[Any] = None
        self._thread: Optional[threading.Thread] = None

    @property
    def proc(self) -> Optional[Any]:
        with self._lock:
            return self._proc

    def start(self) -> None:
        with self._lock:
            if self._proc is None:
                self._proc = self._start_fn(self._core_bin, self._cfg, self._config_path)
            if self._thread is None or not self._thread.is_alive():
                self._thread = threading.Thread(target=self._run, name="pinea-core-supervisor", daemon=True)
                self._thread.start()

    def stop(self) -> None:
        self._stop_event.set()
        if self._thread is not None and self._thread.is_alive():
            self._thread.join(timeout=3.0)
        with self._lock:
            proc = self._proc
            self._proc = None
        self._stop_fn(proc)

    def _run(self) -> None:
        backoff = self._min_backoff
        started_at = time.monotonic()
        while not self._stop_event.is_set():
            with self._lock:
                proc = self._proc
            if proc is not None:
                rc = proc.poll()
                if rc is None:
                    if (time.monotonic() - started_at) >= self._stable_reset_sec:
                        backoff = self._min_backoff
                    self._stop_event.wait(self._poll_interval)
                    continue
                logger.warning("pinea-core exited with code %s; restarting in %.1fs", rc, backoff)
            if self._stop_event.wait(backoff):
                break
            try:
                new_proc = self._start_fn(self._core_bin, self._cfg, self._config_path)
                with self._lock:
                    self._proc = new_proc
                started_at = time.monotonic()
            except Exception as exc:
                logger.warning("Failed to restart pinea-core: %s", exc)
            backoff = min(self._max_backoff, backoff * 2.0)


def _run_main(argv: Optional[list[str]] = None) -> int:
    ensure_home_env()
    args = parse_args(argv)
    cfg = load_config(args.config, mock=args.mock)
    cfg.core.data_dir = resolve_data_dir(cfg.core.data_dir)
    effective_config_path = args.config or cfg.loaded_path

    stop_event = threading.Event()

    def _on_signal(signum: int, _frame: object) -> None:
        logger.info("Received signal %d, shutting down...", signum)
        stop_event.set()

    signal.signal(signal.SIGINT, _on_signal)
    signal.signal(signal.SIGTERM, _on_signal)

    core_supervisor: Optional[CoreProcessSupervisor] = None
    core_bin = resolve_core_binary(args.core_bin)
    if core_bin is not None:
        core_supervisor = CoreProcessSupervisor(core_bin, cfg, effective_config_path, stop_event)
        try:
            core_supervisor.start()
        except Exception as exc:
            if args.mock:
                logger.warning("Failed to start pinea-core in mock mode: %s", exc)
                core_supervisor = None
            else:
                logger.error("Failed to start pinea-core: %s", exc)
                return 1
    else:
        logger.warning("pinea-core binary not found; running gateway/UI without managed core process")

    estop = EStopController(
        initial_active=cfg.safety.estop_default,
        core_url=cfg.core_url,
    )
    if hasattr(cfg, "sync_adb_target"):
        cfg.sync_adb_target()
    video = VideoManager(cfg.video, allow_mock=bool(cfg.mock))
    hid = HIDManager(cfg.hid, estop=estop, core_url=cfg.core_url, allow_mock=bool(cfg.mock))
    if hasattr(video, "set_on_usb_disconnect_callback"):
        def _on_usb_disconnect() -> None:
            if hasattr(hid, "reset_viewport"):
                hid.reset_viewport()
            if hasattr(hid, "release_all"):
                try:
                    hid.release_all(non_blocking=True)
                except Exception:
                    pass

        video.set_on_usb_disconnect_callback(_on_usb_disconnect)
    voice_info = auto_configure_production_voice(cfg, cfg.core.data_dir)
    logger.info(
        "Resolved voice config: asr=%s tts=%s override=%s",
        voice_info.get("asr_provider", cfg.voice.asr_provider),
        voice_info.get("tts_provider", cfg.voice.tts_provider),
        voice_info.get("override_loaded", False),
    )
    voice = VoicePipeline(cfg.voice, llm_config=cfg.llm, estop=estop, mock=cfg.mock)

    app = create_app(
        config=cfg,
        estop=estop,
        video_manager=video,
        hid_manager=hid,
        voice_pipeline=voice,
    )
    gateway = GatewayServer(
        app,
        host=cfg.core.gateway_host,
        port=cfg.core.gateway_port,
    )

    ui: Optional[PineaUI] = None
    estop_sse: Optional[CoreEStopSubscriber] = None
    try:
        if not args.headless:
            ui = PineaUI(
                config=cfg,
                estop=estop,
                video=video,
                hid=hid,
                voice=voice,
                gateway_state=app.state.pinea,
                mock=args.mock,
                headless=False,
            )
        video.start()
        voice.start()
        gateway.start()
        logger.info(
            "Gateway listening on http://%s:%d (core=%s, video=%s, hid=%s)",
            cfg.core.gateway_host,
            cfg.core.gateway_port,
            cfg.core_url,
            video.current_source(),
            hid.current_backend(),
        )

        if args.headless:
            estop_sse = CoreEStopSubscriber(cfg.core_url, estop, stop_event=stop_event)
            estop_sse.start()
            while not stop_event.is_set():
                stop_event.wait(0.5)
        else:
            assert ui is not None
            ui.run_forever(stop_event=stop_event)
    finally:
        stop_event.set()
        if estop_sse is not None:
            estop_sse.stop()
        if ui is not None:
            ui.stop()
        gateway.stop()
        voice.stop()
        hid.close()
        video.stop()
        if core_supervisor is not None:
            core_supervisor.stop()

    return 0


def main(argv: Optional[list[str]] = None) -> int:
    logging.basicConfig(
        level=os.environ.get("PINEA_LOG_LEVEL", "INFO"),
        format="%(asctime)s [%(levelname)s] %(name)s: %(message)s",
    )
    logging.getLogger("httpx").setLevel(logging.WARNING)
    logging.getLogger("httpcore").setLevel(logging.WARNING)
    try:
        return _run_main(argv)
    except KeyboardInterrupt:
        return 130
    except Exception as exc:
        logger.exception("Fatal error in pinea-device-app: %s", exc)
        sys.stderr.flush()
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
