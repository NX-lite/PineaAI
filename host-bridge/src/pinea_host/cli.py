"""Command-line entry point for pinea-host."""

from __future__ import annotations

import argparse
import json
import os
import sys
from dataclasses import asdict
from typing import Sequence

from pinea_host.client import DEFAULT_GATEWAY_URL, PineaClient, PineaError
from pinea_host.display_sender import (
    DEFAULT_HTTP_PORT,
    DEFAULT_MAX_HEIGHT,
    DEFAULT_MAX_WIDTH,
    DEFAULT_TCP_PORT,
    DisplaySender,
    HTTPPushTransport,
    MacOSVirtualDisplay,
    PNVDTcpTransport,
    ScreenCapturer,
    list_monitors,
    resolve_display_target,
)
from pinea_host.mcp_server import PineaMCPServer
from pinea_host.plan_bridge import (
    DEFAULT_OPENCODE_URL,
    DEFAULT_PLAN_BRIDGE_LISTEN,
    DEFAULT_PLAN_BRIDGE_PORT,
    PLAN_NAMES,
    PlanBridgeError,
    PlanBridgeServer,
    auto_register_with_pinea,
    detect_plans,
    register_with_pinea,
    resolve_default_plan,
)
from pinea_host.vlm_agent import (
    DEFAULT_OPENAI_BASE_URL,
    DEFAULT_VLM_MODEL,
    OpenAICompatibleVLM,
    VLMAgent,
)


def _parse_monitor_arg(value: str) -> int | str:
    stripped = value.strip()
    if stripped.lower() == "auto-virtual":
        return "auto-virtual"
    try:
        return int(stripped)
    except ValueError as exc:
        raise argparse.ArgumentTypeError(
            f"invalid monitor selector {value!r} (expected integer index or 'auto-virtual')"
        ) from exc


def _build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="pinea-host",
        description="Second-PC Computer Use bridge for PineaCAM",
    )
    sub = parser.add_subparsers(dest="command", required=True)

    probe_p = sub.add_parser("probe", help="Check connectivity to PineaCAM gateway")
    probe_p.add_argument(
        "--url",
        default=os.environ.get("PINEA_GATEWAY_URL", DEFAULT_GATEWAY_URL),
        help="PineaCAM gateway base URL",
    )
    probe_p.add_argument("--timeout", type=float, default=5.0, help="HTTP timeout in seconds")
    probe_p.add_argument(
        "--snapshot",
        action="store_true",
        help="Also fetch a JPEG snapshot from /api/v1/video/snapshot (disabled by default)",
    )
    probe_p.add_argument("--json", action="store_true", help="Print probe result as JSON")

    mcp_p = sub.add_parser("mcp", help="Run stdio JSON-RPC 2.0 MCP server")
    mcp_p.add_argument(
        "--url",
        default=os.environ.get("PINEA_GATEWAY_URL", DEFAULT_GATEWAY_URL),
        help="PineaCAM gateway base URL",
    )
    mcp_p.add_argument("--timeout", type=float, default=10.0, help="HTTP timeout in seconds")
    mcp_p.add_argument(
        "--role",
        default=os.environ.get("PINEA_MCP_ROLE", "controller"),
        help="Caller role ('controller' for full tools, 'paired' for status-only)",
    )

    run_p = sub.add_parser("run", help="Run VLM Computer Use loop for a goal")
    run_p.add_argument("goal", help="Natural-language task goal")
    run_p.add_argument(
        "--url",
        default=os.environ.get("PINEA_GATEWAY_URL", DEFAULT_GATEWAY_URL),
        help="PineaCAM gateway base URL",
    )
    run_p.add_argument(
        "--base-url",
        default=os.environ.get("OPENAI_BASE_URL", DEFAULT_OPENAI_BASE_URL),
        help="OpenAI-compatible VLM base URL",
    )
    run_p.add_argument(
        "--api-key",
        default=None,
        help="OpenAI-compatible API key (defaults to OPENAI_API_KEY env var)",
    )
    run_p.add_argument(
        "--model",
        default=os.environ.get("PINEA_VLM_MODEL")
        or os.environ.get("OPENAI_MODEL")
        or DEFAULT_VLM_MODEL,
        help="Multimodal model name",
    )
    run_p.add_argument("--max-steps", type=int, default=15, help="Maximum VLM action steps")
    run_p.add_argument("--dry-run", action="store_true", help="Plan actions without HID execution")
    run_p.add_argument(
        "--confirm", action="store_true", help="Prompt before executing each HID action"
    )
    run_p.add_argument(
        "--no-speak", action="store_true", help="Disable spoken completion summary"
    )
    run_p.add_argument("--step-delay", type=float, default=0.3, help="Delay between steps in seconds")
    run_p.add_argument("--timeout", type=float, default=10.0, help="Gateway HTTP timeout")
    run_p.add_argument("--json", action="store_true", help="Print run result as JSON")

    disp_p = sub.add_parser(
        "display",
        help="Legacy network display push (use native USB Bulk/GUD drivers for zero-NIC KVM)",
    )
    disp_p.add_argument(
        "--host",
        default=None,
        help="PineaCAM host IP (auto-probes USB-C NCM/RNDIS and localhost when omitted)",
    )
    disp_p.add_argument(
        "--port",
        type=int,
        default=DEFAULT_TCP_PORT,
        help="PNVD TCP port (default: 8081)",
    )
    disp_p.add_argument(
        "--http-port",
        type=int,
        default=DEFAULT_HTTP_PORT,
        help="Gateway HTTP port for mode switching and HTTP push (default: 8080)",
    )
    disp_p.add_argument(
        "--http-url",
        default=None,
        help="Gateway HTTP base URL for --transport http",
    )
    disp_p.add_argument(
        "--transport",
        choices=("tcp", "http"),
        default="tcp",
        help="Frame push transport (default: tcp)",
    )
    disp_p.add_argument(
        "--monitor",
        type=_parse_monitor_arg,
        default=0,
        help="0-based monitor index or 'auto-virtual' (default: 0)",
    )
    disp_p.add_argument(
        "--auto-virtual",
        action="store_true",
        help="Automatically select virtual > secondary > primary monitor",
    )
    disp_p.add_argument(
        "--watch",
        action="store_true",
        help="Wait for PineaCAM USB-C connection and reconnect automatically across unplugs",
    )
    disp_p.add_argument(
        "--no-viewport",
        action="store_true",
        help="Do not sync normalized monitor viewport to POST /api/v1/hid/viewport",
    )
    disp_p.add_argument(
        "--list-monitors",
        action="store_true",
        help="List detected physical and virtual monitors and exit",
    )
    disp_p.add_argument("--fps", type=float, default=10.0, help="Capture frame rate (default: 10)")
    disp_p.add_argument("--quality", type=int, default=75, help="JPEG quality 10-95 (default: 75)")
    disp_p.add_argument(
        "--virtual",
        action="store_true",
        help="Create/mark a virtual display (macOS spawns CGVirtualDisplay)",
    )
    disp_p.add_argument("--width", type=int, default=1280, help="Virtual display width (default: 1280)")
    disp_p.add_argument("--height", type=int, default=720, help="Virtual display height (default: 720)")
    disp_p.add_argument(
        "--max-width",
        type=int,
        default=DEFAULT_MAX_WIDTH,
        help="Maximum transmitted width before downscaling, clamped <=4096 (default: 1920)",
    )
    disp_p.add_argument(
        "--max-height",
        type=int,
        default=DEFAULT_MAX_HEIGHT,
        help="Maximum transmitted height before downscaling, clamped <=4096 (default: 1080)",
    )
    disp_p.add_argument(
        "--no-auto-switch",
        action="store_true",
        help="Do not automatically switch PineaCAM video_source to usb_display on connect",
    )
    disp_p.add_argument(
        "--max-frames",
        type=int,
        default=0,
        help="Stop after capturing N frames (0 for unlimited)",
    )
    disp_p.add_argument("--json", action="store_true", help="Print output as JSON")

    plan_p = sub.add_parser(
        "plan-bridge",
        help="Run local OpenAI-compatible HTTP/SSE bridge for subscription CLIs",
    )
    plan_p.add_argument(
        "--listen",
        default=DEFAULT_PLAN_BRIDGE_LISTEN,
        help=f"Listen address (default: {DEFAULT_PLAN_BRIDGE_LISTEN})",
    )
    plan_p.add_argument(
        "--port",
        type=int,
        default=DEFAULT_PLAN_BRIDGE_PORT,
        help=f"Listen port (default: {DEFAULT_PLAN_BRIDGE_PORT})",
    )
    plan_p.add_argument(
        "--default-plan",
        choices=("auto",) + PLAN_NAMES,
        default="auto",
        help="Default plan backend when model does not specify a plan prefix (default: auto)",
    )
    plan_p.add_argument(
        "--model",
        default=None,
        help="Optional default CLI model override",
    )
    plan_p.add_argument(
        "--opencode-url",
        default=os.environ.get("PINEA_OPENCODE_URL", DEFAULT_OPENCODE_URL),
        help=f"OpenCode serve base URL (default: {DEFAULT_OPENCODE_URL})",
    )
    plan_p.add_argument(
        "--register",
        default=None,
        help="Register bridge URL with PineaCAM device gateway (e.g. http://192.0.2.10:8080)",
    )
    plan_p.add_argument(
        "--auto-register",
        action="store_true",
        help="Auto-discover PineaCAM via USB-C/mDNS/localhost and register bridge URL",
    )
    plan_p.add_argument(
        "--check",
        action="store_true",
        help="Detect local CLI availability and exit",
    )
    plan_p.add_argument("--json", action="store_true", help="Print output as JSON")

    return parser


def _cmd_probe(args: argparse.Namespace) -> int:
    client = PineaClient(base_url=args.url, timeout=args.timeout)
    try:
        status = client.status()
        snap = client.snapshot() if getattr(args, "snapshot", False) else None
    except PineaError as exc:
        if args.json:
            print(json.dumps({"ok": False, "url": client.base_url, "error": str(exc)}))
        else:
            print(f"Probe failed for {client.base_url}: {exc}", file=sys.stderr)
        return 1

    report: dict[str, object] = {
        "ok": status.ok,
        "url": client.base_url,
        "mode": status.mode,
        "estop": status.estop,
        "video_source": status.video_source,
        "gud_connected": status.gud_connected,
        "usb_display_connected": status.usb_display_connected,
        "connection_epoch": status.connection_epoch,
        "baseline_complete": status.baseline_complete,
        "hid_backend": status.hid_backend,
        "core_online": status.core_online,
        "frame_width": (snap.width if snap is not None else 0) or status.width,
        "frame_height": (snap.height if snap is not None else 0) or status.height,
        "snapshot_fetched": snap is not None,
    }
    if snap is not None:
        jpeg_magic = snap.image_bytes.startswith(b"\xff\xd8")
        report["snapshot_bytes"] = len(snap.image_bytes)
        report["jpeg_valid"] = jpeg_magic

    if args.json:
        print(json.dumps(report, indent=2))
    else:
        snap_info = (
            f" ({report['frame_width']}x{report['frame_height']}, "
            f"{report['snapshot_bytes']}B, jpeg={report['jpeg_valid']})"
            if snap is not None
            else f" ({report['frame_width']}x{report['frame_height']}, snapshot=skipped)"
        )
        print(
            f"PineaCAM OK ({client.base_url}) | mode={report['mode']} | "
            f"estop={report['estop']} | video={report['video_source']}{snap_info} | "
            f"gud={report['gud_connected']} epoch={report['connection_epoch']} "
            f"baseline={report['baseline_complete']} | hid={report['hid_backend']} | "
            f"core_online={report['core_online']}"
        )
    return 0 if status.ok else 1


def _cmd_mcp(args: argparse.Namespace) -> int:
    client = PineaClient(base_url=args.url, timeout=args.timeout)
    server = PineaMCPServer(client=client, role=getattr(args, "role", None))
    server.serve()
    return 0


def _cmd_run(args: argparse.Namespace) -> int:
    client = PineaClient(base_url=args.url, timeout=args.timeout)
    vlm = OpenAICompatibleVLM(
        base_url=args.base_url,
        api_key=args.api_key,
        model=args.model,
    )
    agent = VLMAgent(
        client=client,
        completion_fn=vlm.complete,
        max_steps=args.max_steps,
        dry_run=args.dry_run,
        confirm=args.confirm,
        speak_on_done=not args.no_speak,
        step_delay=args.step_delay,
    )
    try:
        result = agent.run(args.goal)
    except PineaError as exc:
        if args.json:
            print(json.dumps({"status": "error", "error": str(exc)}))
        else:
            print(f"Agent error: {exc}", file=sys.stderr)
        return 1

    if args.json:
        print(json.dumps(asdict(result), indent=2))
    else:
        print(f"[{result.status}] steps={result.steps_taken}: {result.summary}")

    if result.status == "done":
        return 0
    if result.status == "estop_halted":
        return 2
    return 1


def _cmd_display(args: argparse.Namespace) -> int:
    if args.list_monitors:
        monitors = list_monitors()
        if args.json:
            print(json.dumps([asdict(m) for m in monitors], indent=2))
        else:
            for m in monitors:
                flags = []
                if m.is_primary:
                    flags.append("primary")
                if m.is_virtual:
                    flags.append("virtual")
                suffix = f" [{' '.join(flags)}]" if flags else ""
                did = f" id={m.display_id}" if m.display_id is not None else ""
                print(f"[{m.index}] {m.name} {m.width}x{m.height}+{m.x}+{m.y}{did}{suffix}")
        return 0

    try:
        monitor_sel: int | str = "auto-virtual" if args.auto_virtual else args.monitor
        auto_switch = not args.no_auto_switch
        sync_viewport = not args.no_viewport

        def _resolve_target() -> tuple[str, int, str]:
            return resolve_display_target(
                host=args.host,
                port=args.port,
                http_port=args.http_port,
                http_url=args.http_url,
                transport=args.transport,
            )

        if args.watch:
            resolved_host = args.host or ""
            resolved_port = args.port
            resolved_http = args.http_url or ""
            target_resolver = _resolve_target
            start_waiting = True
        else:
            resolved_host, resolved_port, resolved_http = _resolve_target()
            target_resolver = None
            start_waiting = False

        transport = (
            PNVDTcpTransport(host=resolved_host, port=resolved_port)
            if args.transport == "tcp"
            else HTTPPushTransport(base_url=resolved_http)
        )
        use_macos_vdisp = bool(args.virtual and sys.platform == "darwin")
        vdisp_factory = (
            (lambda: MacOSVirtualDisplay(width=args.width, height=args.height))
            if use_macos_vdisp
            else None
        )
        capturer = ScreenCapturer(
            monitor_index=monitor_sel,
            quality=args.quality,
            target_width=args.width if args.virtual else None,
            target_height=args.height if args.virtual else None,
            max_width=args.max_width,
            max_height=args.max_height,
        )
        sender = DisplaySender(
            transport=transport,
            capturer=capturer,
            fps=args.fps,
            virtual=bool(args.virtual),
            max_frames=args.max_frames,
            auto_switch=auto_switch,
            sync_viewport=sync_viewport,
            watch=bool(args.watch),
            start_waiting=start_waiting,
            target_resolver=target_resolver,
            virtual_display_factory=vdisp_factory,
            http_base_url=resolved_http or None,
        )
        stats = sender.run()
    except PineaError as exc:
        if args.json:
            print(json.dumps({"ok": False, "error": str(exc)}))
        else:
            print(f"Display error: {exc}", file=sys.stderr)
        return 1

    if args.json:
        print(json.dumps({"ok": True, **asdict(stats)}, indent=2))
    else:
        print(
            f"Display stream finished | captured={stats.frames_captured} "
            f"sent={stats.frames_sent} skipped={stats.frames_skipped} "
            f"bytes={stats.bytes_sent} errors={stats.errors}"
        )
    return 0


def _cmd_plan_bridge(args: argparse.Namespace) -> int:
    plans = detect_plans(opencode_url=args.opencode_url)
    resolved_plan = resolve_default_plan(
        args.default_plan,
        plans=plans,
        opencode_url=args.opencode_url,
    )

    if args.check:
        report = {
            "ok": any(st.ready for st in plans.values()),
            "default_plan": resolved_plan,
            "opencode_url": args.opencode_url,
            "plans": {name: st.to_dict() for name, st in plans.items()},
        }
        if args.json:
            print(json.dumps(report, indent=2, ensure_ascii=False))
        else:
            print(f"Plan Bridge check | default={resolved_plan}")
            for name, st in plans.items():
                state = "ready" if st.ready else ("installed" if st.installed else "missing")
                ver = f" ({st.version})" if st.version else ""
                print(f"  - {name}: {state}{ver} - {st.detail}")
        return 0

    server = PlanBridgeServer(
        listen=args.listen,
        port=args.port,
        default_plan=resolved_plan,
        default_model=args.model,
        opencode_url=args.opencode_url,
    )
    bound_port = server.start()

    registration: dict[str, object] | None = None
    if args.register:
        try:
            registration = register_with_pinea(
                args.register,
                bound_port,
                resolved_plan,
                args.model,
            )
        except PlanBridgeError as exc:
            server.stop()
            if args.json:
                print(json.dumps({"ok": False, "error": str(exc)}))
            else:
                print(f"Plan Bridge registration failed: {exc}", file=sys.stderr)
            return 1
    elif args.auto_register:
        try:
            registration = auto_register_with_pinea(
                bound_port,
                resolved_plan,
                args.model,
            )
        except PlanBridgeError as exc:
            registration = {"ok": False, "error": str(exc)}
            if not args.json:
                print(f"Auto-register skipped: {exc}", file=sys.stderr)

    startup_info = {
        "ok": True,
        "listen": args.listen,
        "port": bound_port,
        "default_plan": resolved_plan,
        "model": args.model,
        "opencode_url": args.opencode_url,
        "registration": registration,
    }
    if args.json:
        print(json.dumps(startup_info, indent=2, ensure_ascii=False), flush=True)
    else:
        print(
            f"Plan Bridge listening on http://{args.listen}:{bound_port}/v1 "
            f"(default_plan={resolved_plan})",
            flush=True,
        )
        if registration and registration.get("ok"):
            print(
                f"Registered {registration['base_url']} with {registration['device_url']} "
                f"(provider={registration['provider']}, model={registration['model']})",
                flush=True,
            )

    try:
        while True:
            import time

            time.sleep(0.5)
    except KeyboardInterrupt:
        pass
    finally:
        server.stop()
    return 0


def main(argv: Sequence[str] | None = None) -> int:
    """CLI entry point."""
    parser = _build_parser()
    args = parser.parse_args(list(argv) if argv is not None else None)
    if args.command == "probe":
        return _cmd_probe(args)
    if args.command == "mcp":
        return _cmd_mcp(args)
    if args.command == "run":
        return _cmd_run(args)
    if args.command == "display":
        return _cmd_display(args)
    if args.command == "plan-bridge":
        return _cmd_plan_bridge(args)
    parser.error(f"Unknown command: {args.command}")
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
