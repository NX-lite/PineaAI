"""Unit tests for pinea_host.vlm_agent and CLI run."""

from __future__ import annotations

import base64
import unittest
from typing import Any

from pinea_host.client import DeviceStatus, HIDResult, PineaEStopError, Snapshot
from pinea_host.vlm_agent import VLMAgent, parse_vlm_response


class _MockDevice:
    def __init__(self, estop: bool = False) -> None:
        self.estop_active = estop
        self.estop_on_step: int | None = None
        self.actions: list[tuple[str, Any]] = []
        self.spoken: list[str] = []
        self._snapshots = 0

    def status(self) -> DeviceStatus:
        return DeviceStatus(
            ok=True,
            mode="remote",
            estop=self.estop_active,
            video_source="mock",
            video_sources=["mock"],
            hid_backend="usb_gadget",
            hid_backends=["usb_gadget"],
            core_online=True,
            memory_mb={"total": 447.0, "available": 200.0, "rss": 32.0},
            width=1280,
            height=720,
        )

    def snapshot(self, format: str = "raw") -> Snapshot:
        self._snapshots += 1
        if self.estop_on_step is not None and self._snapshots >= self.estop_on_step:
            self.estop_active = True
        raw = b"\xff\xd8\xff\xd9"
        return Snapshot(
            image_bytes=raw,
            image_b64=base64.b64encode(raw).decode("ascii"),
            width=1280,
            height=720,
            timestamp=1734770000.0,
            source="mock",
        )

    def _exec(self, kind: str, data: Any) -> HIDResult:
        if self.estop_active:
            raise PineaEStopError("HTTP 423: estop_active", status_code=423, error="estop_active")
        self.actions.append((kind, data))
        return HIDResult(ok=True, backend="usb_gadget")

    def click(self, x: int, y: int, button: str = "left") -> HIDResult:
        return self._exec("click", (x, y, button))

    def double_click(self, x: int, y: int, button: str = "left") -> HIDResult:
        return self._exec("double_click", (x, y, button))

    def move_abs(self, x: int, y: int) -> HIDResult:
        return self._exec("move_abs", (x, y))

    def move_rel(self, dx: int, dy: int) -> HIDResult:
        return self._exec("move_rel", (dx, dy))

    def drag(
        self, x1: int, y1: int, x2: int, y2: int, button: str = "left", steps: int = 12
    ) -> HIDResult:
        return self._exec("drag", (x1, y1, x2, y2, button, steps))

    def scroll(self, dx: int = 0, dy: int = 0, x: int = 500, y: int = 500) -> HIDResult:
        return self._exec("scroll", (dx, dy, x, y))

    def type_text(self, text: str) -> HIDResult:
        return self._exec("type", text)

    def hotkey(self, keys: list[str]) -> HIDResult:
        return self._exec("hotkey", keys)

    def speak(self, text: str, interrupt: bool = True) -> dict[str, Any]:
        self.spoken.append(text)
        return {"ok": True}


class TestVLMAgent(unittest.TestCase):
    def test_parse_variants(self) -> None:
        tool_msg = {
            "tool_calls": [
                {
                    "function": {
                        "name": "computer_action",
                        "arguments": '{"action": "click", "x": 420, "y": 310}',
                    }
                }
            ]
        }
        self.assertEqual(parse_vlm_response(tool_msg)["action"], "click")

        fenced_msg = {"content": 'Thought: open menu\n```json\n{"action": "type", "text": "ls"}\n```'}
        self.assertEqual(parse_vlm_response(fenced_msg), {"action": "type", "text": "ls"})

        uitars_msg = {"content": "Thought: click ok\nAction: click(start_box='<|box_start|>(500,250)<|box_end|>')"}
        self.assertEqual(
            parse_vlm_response(uitars_msg),
            {"action": "click", "x": 500, "y": 250, "button": "left"},
        )

        qwen_msg = {
            "content": '<tool_call>\n{"name": "computer_action", "arguments": {"action": "hotkey", "keys": ["ctrl", "l"]}}\n</tool_call>'
        }
        self.assertEqual(
            parse_vlm_response(qwen_msg),
            {"action": "hotkey", "keys": ["ctrl", "l"]},
        )

    def test_loop_completes_and_speaks(self) -> None:
        dev = _MockDevice()
        turns = iter(
            [
                {"content": '{"action": "click", "x": 500, "y": 400, "button": "left"}'},
                {"content": '{"action": "type", "text": "uname -a"}'},
                {"content": '{"action": "done", "summary": "Opened terminal and checked OS."}'},
            ]
        )
        agent = VLMAgent(
            client=dev,  # type: ignore[arg-type]
            completion_fn=lambda msgs, tools: next(turns),
            max_steps=5,
            step_delay=0.0,
        )
        result = agent.run("Check OS version")
        self.assertEqual(result.status, "done")
        self.assertEqual(result.steps_taken, 3)
        self.assertEqual(dev.actions, [("click", (500, 400, "left")), ("type", "uname -a")])
        self.assertEqual(dev.spoken, ["Opened terminal and checked OS."])

    def test_dry_run_skips_hid_and_speak(self) -> None:
        dev = _MockDevice()
        turns = iter(
            [
                {"content": '{"action": "click", "x": 100, "y": 100}'},
                {"content": '{"action": "done", "summary": "Simulated click."}'},
            ]
        )
        agent = VLMAgent(
            client=dev,  # type: ignore[arg-type]
            completion_fn=lambda msgs, tools: next(turns),
            max_steps=5,
            dry_run=True,
            step_delay=0.0,
        )
        result = agent.run("Dry run test")
        self.assertEqual(result.status, "done")
        self.assertEqual(dev.actions, [])
        self.assertEqual(dev.spoken, [])
        self.assertFalse(result.history[0].executed)

    def test_confirm_decline_cancels(self) -> None:
        dev = _MockDevice()
        agent = VLMAgent(
            client=dev,  # type: ignore[arg-type]
            completion_fn=lambda msgs, tools: {"content": '{"action": "click", "x": 50, "y": 50}'},
            confirm=True,
            confirm_fn=lambda action: False,
            step_delay=0.0,
        )
        result = agent.run("Confirm test")
        self.assertEqual(result.status, "cancelled")
        self.assertEqual(dev.actions, [])

    def test_estop_halts_immediately(self) -> None:
        dev = _MockDevice(estop=True)
        agent = VLMAgent(
            client=dev,  # type: ignore[arg-type]
            completion_fn=lambda msgs, tools: {"content": '{"action": "click", "x": 50, "y": 50}'},
            step_delay=0.0,
        )
        result = agent.run("Blocked by estop")
        self.assertEqual(result.status, "estop_halted")
        self.assertEqual(result.steps_taken, 0)

        dev2 = _MockDevice(estop=False)
        dev2.estop_on_step = 1
        agent2 = VLMAgent(
            client=dev2,  # type: ignore[arg-type]
            completion_fn=lambda msgs, tools: {"content": '{"action": "click", "x": 50, "y": 50}'},
            step_delay=0.0,
        )
        result2 = agent2.run("Tripped mid-step")
        self.assertEqual(result2.status, "estop_halted")
        self.assertEqual(dev2.actions, [])

    def test_max_steps_limit(self) -> None:
        dev = _MockDevice()
        agent = VLMAgent(
            client=dev,  # type: ignore[arg-type]
            completion_fn=lambda msgs, tools: {"content": '{"action": "scroll", "dy": -2}'},
            max_steps=2,
            step_delay=0.0,
        )
        result = agent.run("Scroll forever")
        self.assertEqual(result.status, "max_steps")
        self.assertEqual(result.steps_taken, 2)
        self.assertEqual(len(dev.actions), 2)


if __name__ == "__main__":
    unittest.main()
