"""Lightweight OpenAI-compatible multimodal VLM Computer Use loop."""

from __future__ import annotations

import json
import os
import re
import time
import urllib.error
import urllib.request
from dataclasses import dataclass, field
from typing import Any, Callable

from pinea_host.client import PineaClient, PineaEStopError, PineaError, clamp_coord


DEFAULT_OPENAI_BASE_URL = "https://api.openai.com/v1"
DEFAULT_VLM_MODEL = "gpt-4o"

SYSTEM_PROMPT = """You are a Computer Use agent controlling a remote desktop through PineaCAM.
Each turn you receive a JPEG screenshot of the remote screen.
All coordinates MUST be normalized integers in [0, 1000], where (0, 0) is top-left and (1000, 1000) is bottom-right.

Reply with a single JSON object describing the next action:
- {"action": "click", "x": 500, "y": 500, "button": "left", "thought": "..."}
- {"action": "double_click", "x": 500, "y": 500, "button": "left", "thought": "..."}
- {"action": "move_abs", "x": 500, "y": 500, "thought": "..."}
- {"action": "drag", "x1": 100, "y1": 100, "x2": 400, "y2": 400, "button": "left", "steps": 12, "thought": "..."}
- {"action": "scroll", "dx": 0, "dy": -3, "x": 500, "y": 500, "thought": "..."}
- {"action": "type", "text": "hello", "thought": "..."}
- {"action": "hotkey", "keys": ["ctrl", "c"], "thought": "..."}
- {"action": "wait", "seconds": 1.0, "thought": "..."}
- {"action": "done", "summary": "Short spoken summary of what was accomplished."}
- {"action": "fail", "reason": "Why the goal cannot be completed."}
"""

VLM_TOOLS: list[dict[str, Any]] = [
    {
        "type": "function",
        "function": {
            "name": "computer_action",
            "description": "Execute a single Computer Use action or finish the task.",
            "parameters": {
                "type": "object",
                "properties": {
                    "action": {
                        "type": "string",
                        "enum": [
                            "click",
                            "double_click",
                            "move_abs",
                            "drag",
                            "scroll",
                            "type",
                            "hotkey",
                            "wait",
                            "done",
                            "fail",
                        ],
                    },
                    "x": {"type": "integer", "minimum": 0, "maximum": 1000},
                    "y": {"type": "integer", "minimum": 0, "maximum": 1000},
                    "x1": {"type": "integer", "minimum": 0, "maximum": 1000},
                    "y1": {"type": "integer", "minimum": 0, "maximum": 1000},
                    "x2": {"type": "integer", "minimum": 0, "maximum": 1000},
                    "y2": {"type": "integer", "minimum": 0, "maximum": 1000},
                    "dx": {"type": "integer"},
                    "dy": {"type": "integer"},
                    "button": {"type": "string", "enum": ["left", "right", "middle"]},
                    "steps": {"type": "integer", "minimum": 1},
                    "text": {"type": "string"},
                    "keys": {"type": "array", "items": {"type": "string"}},
                    "seconds": {"type": "number"},
                    "summary": {"type": "string"},
                    "reason": {"type": "string"},
                    "thought": {"type": "string"},
                },
                "required": ["action"],
            },
        },
    }
]


@dataclass
class StepRecord:
    """Record of one VLM observation and action cycle."""

    step: int
    action: dict[str, Any]
    executed: bool
    result: str = ""


@dataclass
class AgentRunResult:
    """Outcome of a VLM agent run."""

    status: str
    summary: str
    steps_taken: int
    history: list[StepRecord] = field(default_factory=list)


def _extract_box_coords(expr: str) -> tuple[int, int] | None:
    match = re.search(r"\((\d+(?:\.\d+)?)\s*,\s*(\d+(?:\.\d+)?)\)", expr)
    if not match:
        return None
    return clamp_coord(float(match.group(1))), clamp_coord(float(match.group(2)))


def parse_vlm_response(message: dict[str, Any]) -> dict[str, Any]:
    """Parse an OpenAI-compatible assistant message into a normalized action dict."""
    tool_calls = message.get("tool_calls") or []
    if tool_calls:
        first = tool_calls[0]
        func = first.get("function") or {}
        fn_name = str(func.get("name", ""))
        raw_args = func.get("arguments", "{}")
        args = json.loads(raw_args) if isinstance(raw_args, str) else dict(raw_args)
        if fn_name == "computer_action":
            return args
        if fn_name:
            args.setdefault("action", fn_name)
            return args

    content = str(message.get("content") or "").strip()
    if not content:
        raise ValueError("Empty assistant response from VLM")

    fenced = re.search(r"```(?:json)?\s*(\{.*?\})\s*```", content, re.DOTALL)
    if fenced:
        return json.loads(fenced.group(1))

    if content.startswith("{"):
        return json.loads(content)

    brace_match = re.search(r"\{.*\}", content, re.DOTALL)
    if brace_match:
        try:
            parsed = json.loads(brace_match.group(0))
            if isinstance(parsed, dict):
                if "action" not in parsed and isinstance(parsed.get("arguments"), dict):
                    return dict(parsed["arguments"])
                return parsed
        except json.JSONDecodeError:
            pass

    # Support UI-TARS style Action: click(start_box='(x,y)') syntax.
    action_match = re.search(r"Action:\s*([a-z_]+)\((.*)\)", content, re.DOTALL)
    if action_match:
        act = action_match.group(1).strip().lower()
        body = action_match.group(2)
        if act in {"click", "left_double", "double_click", "right_single"}:
            coords = _extract_box_coords(body)
            if coords:
                mapped = "double_click" if act in {"left_double", "double_click"} else "click"
                btn = "right" if act == "right_single" else "left"
                return {"action": mapped, "x": coords[0], "y": coords[1], "button": btn}
        if act == "type":
            m_txt = re.search(r"content=['\"](.*)['\"]", body, re.DOTALL)
            if m_txt:
                return {"action": "type", "text": m_txt.group(1)}
        if act == "hotkey":
            m_key = re.search(r"key=['\"]([^'\"]+)['\"]", body)
            if m_key:
                return {"action": "hotkey", "keys": m_key.group(1).split()}
        if act == "finished":
            m_done = re.search(r"content=['\"](.*)['\"]", body, re.DOTALL)
            return {
                "action": "done",
                "summary": m_done.group(1) if m_done else "Task finished.",
            }

    raise ValueError(f"Unable to parse VLM action from response: {content[:200]}")


class OpenAICompatibleVLM:
    """Pure-stdlib OpenAI-compatible multimodal chat completions client."""

    def __init__(
        self,
        base_url: str | None = None,
        api_key: str | None = None,
        model: str | None = None,
        timeout: float = 60.0,
    ) -> None:
        raw_base = base_url or os.environ.get("OPENAI_BASE_URL") or DEFAULT_OPENAI_BASE_URL
        self.base_url = raw_base.rstrip("/")
        self.api_key = api_key if api_key is not None else os.environ.get("OPENAI_API_KEY", "")
        self.model = (
            model
            or os.environ.get("PINEA_VLM_MODEL")
            or os.environ.get("OPENAI_MODEL")
            or DEFAULT_VLM_MODEL
        )
        self.timeout = timeout

    def complete(
        self,
        messages: list[dict[str, Any]],
        tools: list[dict[str, Any]] | None = None,
    ) -> dict[str, Any]:
        """Send chat/completions request and return the first choice message."""
        url = f"{self.base_url}/chat/completions"
        payload: dict[str, Any] = {
            "model": self.model,
            "messages": messages,
            "temperature": 0.1,
        }
        if tools:
            payload["tools"] = tools

        headers = {"Content-Type": "application/json"}
        if self.api_key:
            headers["Authorization"] = f"Bearer {self.api_key}"

        req = urllib.request.Request(
            url,
            data=json.dumps(payload).encode("utf-8"),
            headers=headers,
            method="POST",
        )
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                data = json.loads(resp.read().decode("utf-8"))
        except urllib.error.HTTPError as exc:
            err_body = exc.read().decode("utf-8", errors="replace")
            raise PineaError(f"VLM HTTP {exc.code}: {err_body}") from exc
        except urllib.error.URLError as exc:
            raise PineaError(f"VLM connection error: {exc.reason}") from exc

        choices = data.get("choices") or []
        if not choices:
            raise PineaError("VLM response contained no choices")
        return dict(choices[0].get("message") or {})


def _default_confirm(action: dict[str, Any]) -> bool:
    prompt = f"Execute HID action {json.dumps(action)}? [y/N]: "
    try:
        answer = input(prompt)
    except EOFError:
        return False
    return answer.strip().lower() in {"y", "yes"}


class VLMAgent:
    """Multimodal Computer Use execution loop over PineaClient."""

    def __init__(
        self,
        client: PineaClient,
        completion_fn: Callable[[list[dict[str, Any]], list[dict[str, Any]] | None], dict[str, Any]] | None = None,
        max_steps: int = 15,
        dry_run: bool = False,
        confirm: bool = False,
        speak_on_done: bool = True,
        step_delay: float = 0.3,
        confirm_fn: Callable[[dict[str, Any]], bool] | None = None,
        use_tools: bool = True,
    ) -> None:
        self.client = client
        self._complete = completion_fn or OpenAICompatibleVLM().complete
        self.max_steps = max(1, int(max_steps))
        self.dry_run = dry_run
        self.confirm = confirm
        self.speak_on_done = speak_on_done
        self.step_delay = max(0.0, float(step_delay))
        self._confirm = confirm_fn or _default_confirm
        self.use_tools = use_tools

    def _speak_summary(self, text: str) -> None:
        if not self.speak_on_done or self.dry_run or not text:
            return
        try:
            self.client.speak(text, interrupt=True)
        except PineaError:
            pass

    def _dispatch_hid(self, action: dict[str, Any]) -> str:
        kind = str(action.get("action", "")).lower()
        if kind == "click":
            res = self.client.click(
                action["x"], action["y"], button=action.get("button", "left")
            )
            return f"click ok ({res.backend})"
        if kind == "double_click":
            res = self.client.double_click(
                action["x"], action["y"], button=action.get("button", "left")
            )
            return f"double_click ok ({res.backend})"
        if kind in {"move", "move_abs"}:
            res = self.client.move_abs(action["x"], action["y"])
            return f"move_abs ok ({res.backend})"
        if kind == "move_rel":
            res = self.client.move_rel(action.get("dx", 0), action.get("dy", 0))
            return f"move_rel ok ({res.backend})"
        if kind == "drag":
            res = self.client.drag(
                action["x1"],
                action["y1"],
                action["x2"],
                action["y2"],
                button=action.get("button", "left"),
                steps=int(action.get("steps", 12)),
            )
            return f"drag ok ({res.backend})"
        if kind == "scroll":
            res = self.client.scroll(
                dx=int(action.get("dx", 0)),
                dy=int(action.get("dy", 0)),
                x=action.get("x", 500),
                y=action.get("y", 500),
            )
            return f"scroll ok ({res.backend})"
        if kind == "type":
            res = self.client.type_text(action["text"])
            return f"type ok ({res.backend})"
        if kind == "hotkey":
            res = self.client.hotkey(action["keys"])
            return f"hotkey ok ({res.backend})"
        if kind == "wait":
            secs = min(10.0, max(0.0, float(action.get("seconds", 1.0))))
            time.sleep(secs)
            return f"waited {secs:.2f}s"
        raise ValueError(f"Unsupported action type: {kind}")

    def run(self, goal: str) -> AgentRunResult:
        """Run the observation -> VLM -> HID action loop for the given goal."""
        history: list[StepRecord] = []
        action_log: list[str] = []

        for step_idx in range(1, self.max_steps + 1):
            status = self.client.status()
            if status.estop:
                reason = "Execution halted: device E-Stop is active."
                return AgentRunResult(
                    status="estop_halted",
                    summary=reason,
                    steps_taken=step_idx - 1,
                    history=history,
                )

            snap = self.client.snapshot()
            prior = "\n".join(action_log[-8:]) if action_log else "None yet."
            user_text = (
                f"Goal: {goal}\n"
                f"Step: {step_idx}/{self.max_steps}\n"
                f"Screen: {snap.width}x{snap.height} ({snap.source})\n"
                f"Previous actions:\n{prior}"
            )
            messages: list[dict[str, Any]] = [
                {"role": "system", "content": SYSTEM_PROMPT},
                {
                    "role": "user",
                    "content": [
                        {"type": "text", "text": user_text},
                        {
                            "type": "image_url",
                            "image_url": {
                                "url": f"data:image/jpeg;base64,{snap.image_b64}",
                            },
                        },
                    ],
                },
            ]

            assistant_msg = self._complete(messages, VLM_TOOLS if self.use_tools else None)
            action = parse_vlm_response(assistant_msg)
            kind = str(action.get("action", "")).lower()

            if kind == "done":
                summary = str(action.get("summary") or "Goal completed.")
                history.append(StepRecord(step=step_idx, action=action, executed=True, result=summary))
                self._speak_summary(summary)
                return AgentRunResult(
                    status="done",
                    summary=summary,
                    steps_taken=step_idx,
                    history=history,
                )

            if kind == "fail":
                reason = str(action.get("reason") or "Task failed.")
                history.append(StepRecord(step=step_idx, action=action, executed=True, result=reason))
                return AgentRunResult(
                    status="failed",
                    summary=reason,
                    steps_taken=step_idx,
                    history=history,
                )

            if self.dry_run:
                note = f"dry-run skipped: {kind}"
                history.append(StepRecord(step=step_idx, action=action, executed=False, result=note))
                action_log.append(f"Step {step_idx}: {json.dumps(action)} -> {note}")
                continue

            if self.confirm and not self._confirm(action):
                summary = f"Execution cancelled by user at step {step_idx}."
                history.append(
                    StepRecord(step=step_idx, action=action, executed=False, result="declined")
                )
                return AgentRunResult(
                    status="cancelled",
                    summary=summary,
                    steps_taken=step_idx,
                    history=history,
                )

            try:
                res_text = self._dispatch_hid(action)
            except PineaEStopError:
                history.append(
                    StepRecord(step=step_idx, action=action, executed=False, result="estop_active")
                )
                return AgentRunResult(
                    status="estop_halted",
                    summary="Execution halted: E-Stop activated during action.",
                    steps_taken=step_idx,
                    history=history,
                )

            history.append(StepRecord(step=step_idx, action=action, executed=True, result=res_text))
            action_log.append(f"Step {step_idx}: {json.dumps(action)} -> {res_text}")
            if self.step_delay > 0:
                time.sleep(self.step_delay)

        summary = f"Reached max steps ({self.max_steps}) without completion."
        return AgentRunResult(
            status="max_steps",
            summary=summary,
            steps_taken=self.max_steps,
            history=history,
        )
