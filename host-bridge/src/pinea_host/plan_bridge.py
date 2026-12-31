"""Local Plan Bridge: OpenAI-compatible HTTP + SSE bridge for official CLI plans."""

from __future__ import annotations

import base64
import concurrent.futures
import http.server
import json
import os
import re
import selectors
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from dataclasses import asdict, dataclass
from typing import Any, Callable, Sequence

DEFAULT_PLAN_BRIDGE_LISTEN = "0.0.0.0"
DEFAULT_PLAN_BRIDGE_PORT = 4099
DEFAULT_OPENCODE_URL = "http://127.0.0.1:4098"
DEFAULT_DEVICE_HTTP_PORT = 8080
CLI_DETECT_TIMEOUT_S = 2.5

PLAN_NAMES = ("chatgpt_plan", "gemini_plan", "claude_plan", "opencode")

PLAN_MODEL_IDS = {
    "chatgpt_plan": "chatgpt-plan",
    "gemini_plan": "gemini-plan",
    "claude_plan": "claude-plan",
    "opencode": "opencode-plan",
}

MODEL_PREFIX_TO_PLAN = {
    "chatgpt-plan": "chatgpt_plan",
    "chatgpt_plan": "chatgpt_plan",
    "gemini-plan": "gemini_plan",
    "gemini_plan": "gemini_plan",
    "claude-plan": "claude_plan",
    "claude_plan": "claude_plan",
    "opencode-plan": "opencode",
    "opencode_plan": "opencode",
    "opencode": "opencode",
}

_TOOL_CALL_RE = re.compile(
    r"<pinea_tool_call>\s*(.*?)\s*</pinea_tool_call>",
    re.DOTALL,
)
_DATA_URL_RE = re.compile(
    r"^data:(image/[A-Za-z0-9.+-]+);base64,(.+)$",
    re.DOTALL,
)
_IMAGE_MIME_TO_EXT = {
    "image/jpeg": ".jpg",
    "image/jpg": ".jpg",
    "image/png": ".png",
    "image/webp": ".webp",
    "image/gif": ".gif",
}


class PlanBridgeError(Exception):
    """Raised when Plan Bridge detection, execution, or registration fails."""


@dataclass
class PlanStatus:
    """Availability status for one local subscription plan or CLI backend."""

    plan: str
    cli: str
    installed: bool
    authenticated: bool
    ready: bool
    version: str = ""
    path: str = ""
    detail: str = ""

    def to_dict(self) -> dict[str, Any]:
        return asdict(self)


def _run_short_cli(args: Sequence[str], timeout: float = CLI_DETECT_TIMEOUT_S) -> tuple[int, str, str]:
    """Run a quick CLI probe command with bounded timeout without reading secret files."""
    bounded = min(3.0, max(0.2, float(timeout)))
    try:
        proc = subprocess.run(
            list(args),
            capture_output=True,
            text=True,
            timeout=bounded,
            check=False,
        )
        return proc.returncode, (proc.stdout or "").strip(), (proc.stderr or "").strip()
    except subprocess.TimeoutExpired:
        return -1, "", f"timed out after {bounded:.1f}s"
    except OSError as exc:
        return -1, "", str(exc)


def _probe_http_ok(url: str, timeout: float = 1.0) -> tuple[bool, str]:
    """Probe an HTTP endpoint without failing on non-2xx unless unreachable."""
    req = urllib.request.Request(url, method="GET")
    try:
        with urllib.request.urlopen(req, timeout=min(3.0, max(0.2, timeout))) as resp:
            body = resp.read(256).decode("utf-8", errors="replace").strip()
            return 200 <= resp.status < 400, body
    except urllib.error.HTTPError as exc:
        return 200 <= exc.code < 500, f"HTTP {exc.code}"
    except (urllib.error.URLError, OSError, TimeoutError) as exc:
        return False, str(exc)


def _detect_codex(timeout: float = CLI_DETECT_TIMEOUT_S) -> PlanStatus:
    path = shutil.which("codex") or ""
    if not path:
        return PlanStatus(
            plan="chatgpt_plan",
            cli="codex",
            installed=False,
            authenticated=False,
            ready=False,
            detail="codex CLI not found in PATH",
        )
    rc_ver, out_ver, err_ver = _run_short_cli([path, "--version"], timeout=timeout)
    version = out_ver.splitlines()[0].strip() if out_ver else ""
    if rc_ver != 0 and not version:
        version = err_ver.splitlines()[0].strip() if err_ver else ""

    rc_auth, out_auth, err_auth = _run_short_cli([path, "login", "status"], timeout=timeout)
    auth_text = (out_auth or err_auth).strip()
    lowered = auth_text.lower()
    authenticated = rc_auth == 0 and "not logged in" not in lowered and "logged out" not in lowered
    detail = auth_text or ("authenticated" if authenticated else "login required")
    return PlanStatus(
        plan="chatgpt_plan",
        cli="codex",
        installed=True,
        authenticated=authenticated,
        ready=authenticated,
        version=version,
        path=path,
        detail=detail,
    )


def _detect_simple_cli(plan: str, cli_name: str, timeout: float = CLI_DETECT_TIMEOUT_S) -> PlanStatus:
    path = shutil.which(cli_name) or ""
    if not path:
        return PlanStatus(
            plan=plan,
            cli=cli_name,
            installed=False,
            authenticated=False,
            ready=False,
            detail=f"{cli_name} CLI not found in PATH",
        )
    rc, out, err = _run_short_cli([path, "--version"], timeout=timeout)
    first_line = (out or err).splitlines()[0].strip() if (out or err) else ""
    ready = rc == 0
    detail = "CLI available" if ready else (first_line or f"exit {rc}")
    return PlanStatus(
        plan=plan,
        cli=cli_name,
        installed=True,
        authenticated=ready,
        ready=ready,
        version=first_line,
        path=path,
        detail=detail,
    )


def _detect_opencode(
    opencode_url: str = DEFAULT_OPENCODE_URL,
    timeout: float = CLI_DETECT_TIMEOUT_S,
) -> PlanStatus:
    path = shutil.which("opencode") or ""
    version = ""
    if path:
        _, out, err = _run_short_cli([path, "--version"], timeout=timeout)
        first = (out or err).splitlines()
        version = first[0].strip() if first else ""

    base = opencode_url.rstrip("/")
    server_ok, server_detail = _probe_http_ok(f"{base}/global/health", timeout=min(1.0, timeout))
    if not server_ok:
        server_ok, server_detail = _probe_http_ok(f"{base}/session", timeout=min(1.0, timeout))

    installed = bool(path) or server_ok
    if server_ok:
        detail = f"opencode serve reachable at {base}"
    elif path:
        detail = f"CLI installed; opencode serve not reachable at {base}"
    else:
        detail = "opencode CLI not found in PATH"

    return PlanStatus(
        plan="opencode",
        cli="opencode",
        installed=installed,
        authenticated=server_ok,
        ready=server_ok,
        version=version,
        path=path,
        detail=detail,
    )


def detect_plans(
    opencode_url: str = DEFAULT_OPENCODE_URL,
    timeout: float = CLI_DETECT_TIMEOUT_S,
) -> dict[str, PlanStatus]:
    """Detect local subscription CLI tools and OpenCode server status."""
    bounded = min(3.0, max(0.2, float(timeout)))
    tasks: dict[str, Callable[[], PlanStatus]] = {
        "chatgpt_plan": lambda: _detect_codex(timeout=bounded),
        "gemini_plan": lambda: _detect_simple_cli("gemini_plan", "gemini", timeout=bounded),
        "claude_plan": lambda: _detect_simple_cli("claude_plan", "claude", timeout=bounded),
        "opencode": lambda: _detect_opencode(opencode_url=opencode_url, timeout=bounded),
    }
    results: dict[str, PlanStatus] = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
        future_map = {pool.submit(fn): name for name, fn in tasks.items()}
        for fut, name in future_map.items():
            results[name] = fut.result()
    return {name: results[name] for name in PLAN_NAMES}


def resolve_default_plan(
    requested: str = "auto",
    plans: dict[str, PlanStatus] | None = None,
    opencode_url: str = DEFAULT_OPENCODE_URL,
) -> str:
    """Resolve 'auto' to the highest-priority ready local plan."""
    normalized = (requested or "auto").strip().lower()
    if normalized in PLAN_NAMES:
        return normalized
    if normalized != "auto":
        raise PlanBridgeError(f"Unsupported plan {requested!r}")

    detected = plans if plans is not None else detect_plans(opencode_url=opencode_url)
    for candidate in PLAN_NAMES:
        st = detected.get(candidate)
        if st and st.ready:
            return candidate
    for candidate in PLAN_NAMES:
        st = detected.get(candidate)
        if st and st.installed:
            return candidate
    return "chatgpt_plan"


def resolve_plan_and_model(
    requested_model: str | None,
    default_plan: str,
    default_model: str | None = None,
) -> tuple[str, str | None, str]:
    """Resolve (plan_name, cli_model_override, public_model_id) from OpenAI model field."""
    raw = (requested_model or "").strip()
    if raw:
        for sep in ("/", ":"):
            if sep in raw:
                prefix, rest = raw.split(sep, 1)
                mapped = MODEL_PREFIX_TO_PLAN.get(prefix.strip().lower())
                if mapped:
                    submodel = rest.strip() or default_model
                    return mapped, submodel, raw
        mapped = MODEL_PREFIX_TO_PLAN.get(raw.lower())
        if mapped:
            return mapped, default_model, raw
        return default_plan, raw, raw

    public_id = PLAN_MODEL_IDS.get(default_plan, "chatgpt-plan")
    return default_plan, default_model, public_id


def _save_base64_image(data_url: str, temp_files: list[str]) -> str | None:
    """Decode a data:image/...;base64,... URL into a temporary file."""
    match = _DATA_URL_RE.match(data_url.strip())
    if not match:
        return None
    mime = match.group(1).lower()
    b64_data = re.sub(r"\s+", "", match.group(2))
    try:
        raw_bytes = base64.b64decode(b64_data, validate=True)
    except Exception:
        return None
    suffix = _IMAGE_MIME_TO_EXT.get(mime, ".jpg")
    fd, path = tempfile.mkstemp(prefix="pinea_plan_img_", suffix=suffix)
    try:
        os.write(fd, raw_bytes)
    finally:
        os.close(fd)
    temp_files.append(path)
    return path


def _format_tools_instruction(tools: Sequence[dict[str, Any]]) -> str:
    """Format OpenAI tools[] schema into prompt instructions requesting <pinea_tool_call>."""
    lines = [
        "[AVAILABLE TOOLS]",
        "You may invoke tools by emitting one or more XML tags with JSON body:",
        '<pinea_tool_call>{"name": "<tool_name>", "arguments": {<arguments_object>}}</pinea_tool_call>',
        "Available tool definitions:",
    ]
    for tool in tools:
        if not isinstance(tool, dict):
            continue
        fn = tool.get("function") if tool.get("type") == "function" else tool
        if not isinstance(fn, dict):
            continue
        name = str(fn.get("name", "")).strip()
        if not name:
            continue
        desc = str(fn.get("description", "")).strip()
        params = fn.get("parameters")
        lines.append(f"- name: {name}")
        if desc:
            lines.append(f"  description: {desc}")
        if params is not None:
            lines.append(f"  parameters: {json.dumps(params, ensure_ascii=False)}")
    lines.append(
        "Only emit <pinea_tool_call> tags when calling a tool; otherwise reply normally."
    )
    return "\n".join(lines)


def build_prompt_and_images(
    messages: Sequence[dict[str, Any]],
    tools: Sequence[dict[str, Any]] | None = None,
) -> tuple[str, list[str]]:
    """Build a single prompt string and extract temp JPEG/PNG files from messages."""
    sections: list[str] = []
    temp_files: list[str] = []

    try:
        for msg in messages:
            if not isinstance(msg, dict):
                continue
            role = str(msg.get("role", "user")).strip().lower()
            content = msg.get("content")
            text_parts: list[str] = []

            if isinstance(content, str):
                if content:
                    text_parts.append(content)
            elif isinstance(content, list):
                for item in content:
                    if isinstance(item, str):
                        text_parts.append(item)
                        continue
                    if not isinstance(item, dict):
                        continue
                    itype = str(item.get("type", "")).strip().lower()
                    if itype in ("text", "input_text"):
                        txt = str(item.get("text", ""))
                        if txt:
                            text_parts.append(txt)
                    elif itype in ("image_url", "input_image"):
                        img_val = item.get("image_url")
                        if isinstance(img_val, dict):
                            url = str(img_val.get("url", ""))
                        else:
                            url = str(img_val or item.get("url", ""))
                        saved = _save_base64_image(url, temp_files)
                        if saved:
                            text_parts.append(f"[Attached image: {saved}]")
                        elif url:
                            text_parts.append(f"[Attached image URL: {url}]")

            tool_calls = msg.get("tool_calls")
            if isinstance(tool_calls, list) and tool_calls:
                for tc in tool_calls:
                    if not isinstance(tc, dict):
                        continue
                    fn = tc.get("function") or {}
                    tc_name = str(fn.get("name", ""))
                    tc_args = fn.get("arguments", "{}")
                    text_parts.append(
                        f'<pinea_tool_call>{{"name": {json.dumps(tc_name)}, "arguments": {tc_args}}}</pinea_tool_call>'
                    )

            if role == "tool":
                tool_name = str(msg.get("name") or msg.get("tool_call_id") or "tool")
                header = f"[TOOL RESULT ({tool_name})]"
            else:
                header = f"[{role.upper()}]"

            body = "\n".join(part for part in text_parts if part)
            if body:
                sections.append(f"{header}\n{body}")

        if tools:
            sections.append(_format_tools_instruction(tools))

        sections.append("[ASSISTANT]")
        return "\n\n".join(sections), temp_files
    except Exception:
        cleanup_temp_files(temp_files)
        raise


def cleanup_temp_files(paths: Sequence[str]) -> None:
    """Remove temporary image files without raising on missing paths."""
    for path in paths:
        try:
            if path and os.path.exists(path):
                os.unlink(path)
        except OSError:
            pass


def _parse_single_tool_call(raw_json: str) -> dict[str, Any] | None:
    """Parse inner JSON of a <pinea_tool_call> tag into an OpenAI tool_call dict."""
    try:
        obj = json.loads(raw_json)
    except json.JSONDecodeError:
        return None
    if not isinstance(obj, dict):
        return None
    name = str(obj.get("name", "")).strip()
    if not name:
        return None
    raw_args = obj.get("arguments", {})
    if isinstance(raw_args, str):
        args_str = raw_args
    else:
        args_str = json.dumps(raw_args, ensure_ascii=False)
    return {
        "id": f"call_{uuid.uuid4().hex[:16]}",
        "type": "function",
        "function": {
            "name": name,
            "arguments": args_str,
        },
    }


def extract_tool_calls(text: str) -> tuple[str, list[dict[str, Any]]]:
    """Extract <pinea_tool_call>...</pinea_tool_call> tags from text into OpenAI tool_calls."""
    tool_calls: list[dict[str, Any]] = []
    pieces: list[str] = []
    last_end = 0

    for match in _TOOL_CALL_RE.finditer(text):
        pieces.append(text[last_end : match.start()])
        parsed = _parse_single_tool_call(match.group(1))
        if parsed is not None:
            tool_calls.append(parsed)
        else:
            pieces.append(match.group(0))
        last_end = match.end()

    pieces.append(text[last_end:])
    cleaned = "".join(pieces).strip()
    return cleaned, tool_calls


class _ToolCallStreamFilter:
    """Incrementally emit text deltas while extracting <pinea_tool_call> blocks."""

    _OPEN_TAG = "<pinea_tool_call>"
    _CLOSE_TAG = "</pinea_tool_call>"

    def __init__(self, enabled: bool) -> None:
        self.enabled = enabled
        self._buf = ""

    def feed(self, chunk: str) -> list[tuple[str, Any]]:
        if not chunk:
            return []
        if not self.enabled:
            return [("text", chunk)]

        self._buf += chunk
        events: list[tuple[str, Any]] = []
        while self._buf:
            idx = self._buf.find(self._OPEN_TAG)
            if idx != -1:
                if idx > 0:
                    events.append(("text", self._buf[:idx]))
                end_idx = self._buf.find(self._CLOSE_TAG, idx + len(self._OPEN_TAG))
                if end_idx == -1:
                    self._buf = self._buf[idx:]
                    break
                inner = self._buf[idx + len(self._OPEN_TAG) : end_idx].strip()
                parsed = _parse_single_tool_call(inner)
                if parsed is not None:
                    events.append(("tool_call", parsed))
                else:
                    events.append(("text", self._buf[idx : end_idx + len(self._CLOSE_TAG)]))
                self._buf = self._buf[end_idx + len(self._CLOSE_TAG) :]
                continue

            last_lt = self._buf.rfind("<")
            if last_lt != -1 and self._OPEN_TAG.startswith(self._buf[last_lt:]):
                if last_lt > 0:
                    events.append(("text", self._buf[:last_lt]))
                    self._buf = self._buf[last_lt:]
                break

            events.append(("text", self._buf))
            self._buf = ""
            break
        return events

    def flush(self) -> list[tuple[str, Any]]:
        if not self._buf:
            return []
        events = self.feed("")
        if self._buf:
            events.append(("text", self._buf))
            self._buf = ""
        return events


def _extract_text_value(value: Any) -> str:
    """Extract concatenated text from string or content block list."""
    if isinstance(value, str):
        return value
    if isinstance(value, list):
        parts: list[str] = []
        for item in value:
            if isinstance(item, str):
                parts.append(item)
            elif isinstance(item, dict):
                txt = item.get("text")
                if isinstance(txt, str):
                    parts.append(txt)
                elif isinstance(txt, dict) and isinstance(txt.get("value"), str):
                    parts.append(txt["value"])
        return "".join(parts)
    if isinstance(value, dict):
        if isinstance(value.get("text"), str):
            return value["text"]
        if isinstance(value.get("value"), str):
            return value["value"]
    return ""


def _parse_codex_jsonl(line: str, state: dict[str, Any]) -> str:
    try:
        obj = json.loads(line)
    except json.JSONDecodeError:
        return ""
    if not isinstance(obj, dict):
        return ""

    etype = str(obj.get("type", "")).strip()
    if etype in ("agent_message_delta", "response.output_text.delta", "output_text.delta"):
        delta = obj.get("delta") or obj.get("text") or ""
        if isinstance(delta, str) and delta:
            state["emitted_any"] = True
            return delta
        return ""

    if etype in ("item.updated", "item.completed"):
        item = obj.get("item")
        if isinstance(item, dict) and item.get("type") in (
            "agent_message",
            "assistant_message",
            "message",
        ):
            item_id = str(item.get("id") or "default")
            full_text = _extract_text_value(item.get("text") or item.get("content"))
            seen_map = state.setdefault("item_len", {})
            prev = seen_map.get(item_id, 0)
            if len(full_text) > prev:
                delta = full_text[prev:]
                seen_map[item_id] = len(full_text)
                state["emitted_any"] = True
                return delta
        return ""

    if etype == "message" and obj.get("role") == "assistant":
        full_text = _extract_text_value(obj.get("content") or obj.get("text"))
        prev = state.get("msg_len", 0)
        if len(full_text) > prev:
            delta = full_text[prev:]
            state["msg_len"] = len(full_text)
            state["emitted_any"] = True
            return delta
        return ""

    if etype in ("error", "turn.failed"):
        err = obj.get("error")
        if isinstance(err, dict):
            state["error"] = str(err.get("message") or err)
        elif obj.get("message"):
            state["error"] = str(obj.get("message"))
    return ""


def _parse_gemini_jsonl(line: str, state: dict[str, Any]) -> str:
    try:
        obj = json.loads(line)
    except json.JSONDecodeError:
        return ""
    if not isinstance(obj, dict):
        return ""

    etype = str(obj.get("type", "")).strip()
    if etype == "message":
        role = str(obj.get("role", "assistant")).lower()
        if role not in ("assistant", "model", ""):
            return ""
        text = _extract_text_value(obj.get("content") or obj.get("text"))
        if obj.get("delta"):
            if text:
                state["saw_delta"] = True
                state["emitted_any"] = True
            return text
        if not state.get("saw_delta") and text:
            prev = state.get("msg_len", 0)
            if len(text) > prev:
                delta = text[prev:]
                state["msg_len"] = len(text)
                state["emitted_any"] = True
                return delta
        return ""

    if etype in ("content", "chunk", "text_delta"):
        text = _extract_text_value(obj.get("text") or obj.get("content") or obj.get("delta"))
        if text:
            state["saw_delta"] = True
            state["emitted_any"] = True
        return text

    if etype == "result":
        if not state.get("emitted_any"):
            text = _extract_text_value(obj.get("response") or obj.get("result") or obj.get("text"))
            if text:
                state["emitted_any"] = True
                return text
        return ""

    if etype == "error":
        err = obj.get("error")
        if isinstance(err, dict):
            state["error"] = str(err.get("message") or err)
        else:
            state["error"] = str(obj.get("message") or err or "Gemini CLI error")
    return ""


def _parse_claude_jsonl(line: str, state: dict[str, Any]) -> str:
    try:
        obj = json.loads(line)
    except json.JSONDecodeError:
        return ""
    if not isinstance(obj, dict):
        return ""

    etype = str(obj.get("type", "")).strip()
    if etype == "stream_event":
        ev = obj.get("event")
        if isinstance(ev, dict) and ev.get("type") == "content_block_delta":
            delta = ev.get("delta") or {}
            if isinstance(delta, dict) and delta.get("type") == "text_delta":
                text = str(delta.get("text", ""))
                if text:
                    state["saw_delta"] = True
                    state["emitted_any"] = True
                return text
        return ""

    if etype == "content_block_delta":
        delta = obj.get("delta") or {}
        if isinstance(delta, dict):
            text = str(delta.get("text", ""))
            if text:
                state["saw_delta"] = True
                state["emitted_any"] = True
            return text
        return ""

    if etype == "assistant":
        if not state.get("saw_delta"):
            msg = obj.get("message") if isinstance(obj.get("message"), dict) else obj
            text = _extract_text_value(msg.get("content") or msg.get("text"))
            prev = state.get("msg_len", 0)
            if len(text) > prev:
                delta = text[prev:]
                state["msg_len"] = len(text)
                state["emitted_any"] = True
                return delta
        return ""

    if etype == "result":
        if obj.get("is_error"):
            state["error"] = str(obj.get("result") or "Claude CLI error")
            return ""
        if not state.get("emitted_any"):
            text = _extract_text_value(obj.get("result") or obj.get("text"))
            if text:
                state["emitted_any"] = True
                return text
        return ""

    if etype == "error":
        err = obj.get("error")
        if isinstance(err, dict):
            state["error"] = str(err.get("message") or err)
        else:
            state["error"] = str(obj.get("message") or err or "Claude CLI error")
    return ""


def _build_cli_command(
    plan: str,
    prompt: str,
    model: str | None,
    image_paths: Sequence[str],
) -> tuple[list[str], str | None]:
    """Build CLI argv and optional stdin payload for the selected plan."""
    if plan == "chatgpt_plan":
        exe = shutil.which("codex") or "codex"
        cmd = [
            exe,
            "exec",
            "--json",
            "--sandbox",
            "read-only",
            "--ephemeral",
            "--skip-git-repo-check",
        ]
        if model:
            cmd.extend(["-m", model])
        for img in image_paths:
            cmd.extend(["-i", img])
        cmd.append("-")
        return cmd, prompt

    if plan == "gemini_plan":
        exe = shutil.which("gemini") or "gemini"
        cmd = [
            exe,
            "-p",
            prompt,
            "-o",
            "stream-json",
            "--approval-mode",
            "plan",
        ]
        if model:
            cmd.extend(["-m", model])
        return cmd, None

    if plan == "claude_plan":
        exe = shutil.which("claude") or "claude"
        cmd = [
            exe,
            "-p",
            prompt,
            "--output-format",
            "stream-json",
            "--verbose",
            "--include-partial-messages",
            "--tools",
            "",
        ]
        if model:
            cmd.extend(["--model", model])
        return cmd, None

    raise PlanBridgeError(f"CLI command requested for non-CLI plan {plan!r}")


def _kill_process_group(proc: subprocess.Popen[Any] | None) -> None:
    """Terminate and kill an entire subprocess group safely."""
    if proc is None:
        return
    if proc.poll() is not None:
        return
    try:
        pgid = os.getpgid(proc.pid)
    except OSError:
        pgid = None

    if pgid is not None:
        try:
            os.killpg(pgid, signal.SIGTERM)
        except OSError:
            pass
    else:
        try:
            proc.terminate()
        except OSError:
            pass

    deadline = time.monotonic() + 0.3
    while time.monotonic() < deadline:
        if proc.poll() is not None:
            return
        time.sleep(0.02)

    if pgid is not None:
        try:
            os.killpg(pgid, signal.SIGKILL)
        except OSError:
            pass
    else:
        try:
            proc.kill()
        except OSError:
            pass

    try:
        proc.wait(timeout=1.0)
    except Exception:
        pass


def _is_client_disconnected(sock: socket.socket | None) -> bool:
    """Non-blocking check for remote socket EOF without consuming unread data."""
    if sock is None:
        return False
    flags = socket.MSG_PEEK
    if hasattr(socket, "MSG_DONTWAIT"):
        flags |= socket.MSG_DONTWAIT
    else:
        return False
    try:
        data = sock.recv(1, flags)
        return data == b""
    except BlockingIOError:
        return False
    except OSError:
        return True


def _run_opencode_completion(
    opencode_url: str,
    prompt: str,
    model: str | None = None,
    timeout: float = 120.0,
) -> str:
    """Delegate prompt completion to a running `opencode serve` instance."""
    base = opencode_url.rstrip("/")

    def _http_json(method: str, path: str, payload: dict[str, Any] | None = None) -> dict[str, Any]:
        data = json.dumps(payload).encode("utf-8") if payload is not None else None
        headers = {"Accept": "application/json"}
        if data is not None:
            headers["Content-Type"] = "application/json"
        req = urllib.request.Request(f"{base}{path}", data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                raw = resp.read().decode("utf-8", errors="replace")
        except urllib.error.HTTPError as exc:
            err_body = exc.read().decode("utf-8", errors="replace")
            raise PlanBridgeError(
                f"OpenCode server HTTP {exc.code} on {path}: {err_body or exc.reason}"
            ) from exc
        except (urllib.error.URLError, OSError, TimeoutError) as exc:
            raise PlanBridgeError(f"OpenCode server unreachable at {base}: {exc}") from exc

        try:
            parsed = json.loads(raw) if raw else {}
        except json.JSONDecodeError:
            return {"text": raw}
        return parsed if isinstance(parsed, dict) else {"text": raw}

    session_resp = _http_json("POST", "/session", {"title": "pinea-plan-bridge"})
    session_id = str(session_resp.get("id") or session_resp.get("sessionID") or "").strip()
    if not session_id:
        raise PlanBridgeError(f"OpenCode /session did not return session id: {session_resp}")

    msg_payload: dict[str, Any] = {
        "parts": [{"type": "text", "text": prompt}],
    }
    if model and "/" in model:
        provider_id, model_id = model.split("/", 1)
        msg_payload["model"] = {"providerID": provider_id, "modelID": model_id}

    msg_resp = _http_json("POST", f"/session/{session_id}/message", msg_payload)
    parts = msg_resp.get("parts")
    if isinstance(parts, list):
        texts = [
            str(p.get("text", ""))
            for p in parts
            if isinstance(p, dict) and p.get("type") in ("text", None) and p.get("text")
        ]
        if texts:
            return "".join(texts)

    for key in ("text", "content", "output"):
        if isinstance(msg_resp.get(key), str) and msg_resp[key]:
            return str(msg_resp[key])

    info = msg_resp.get("info")
    if isinstance(info, dict) and isinstance(info.get("content"), str):
        return str(info["content"])
    return ""


def probe_local_ip(device_url: str) -> str:
    """Probe the local interface IP that routes to device_url using a UDP connect socket."""
    normalized = device_url.strip()
    if "://" not in normalized:
        normalized = f"http://{normalized}"
    parsed = urllib.parse.urlparse(normalized)
    host = parsed.hostname
    if not host:
        raise PlanBridgeError(f"Invalid device URL: {device_url!r}")
    port = parsed.port or (443 if parsed.scheme == "https" else 80)

    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    try:
        sock.connect((host, int(port)))
        local_ip = str(sock.getsockname()[0])
    except OSError as exc:
        raise PlanBridgeError(
            f"Failed to probe local routing IP for {host}:{port}: {exc}"
        ) from exc
    finally:
        sock.close()
    return local_ip


def register_with_pinea(
    device_url: str,
    port: int,
    plan: str,
    model: str | None = None,
    timeout: float = 5.0,
) -> dict[str, Any]:
    """Register the reachable Plan Bridge URL with PineaCAM's /api/v1/config/provider."""
    base_device = device_url.strip().rstrip("/")
    if "://" not in base_device:
        base_device = f"http://{base_device}"

    local_ip = probe_local_ip(base_device)
    bridge_base_url = f"http://{local_ip}:{int(port)}/v1"
    resolved_model = model if model is not None else PLAN_MODEL_IDS.get(plan, "chatgpt-plan")
    payload = {
        "provider": plan,
        "base_url": bridge_base_url,
        "model": resolved_model,
    }
    body = json.dumps(payload).encode("utf-8")
    target = f"{base_device}/api/v1/config/provider"
    req = urllib.request.Request(
        target,
        data=body,
        headers={
            "Content-Type": "application/json",
            "Accept": "application/json",
        },
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            resp_json = json.loads(raw) if raw else {"ok": True}
    except urllib.error.HTTPError as exc:
        err_raw = exc.read().decode("utf-8", errors="replace")
        raise PlanBridgeError(
            f"PineaCAM registration failed (HTTP {exc.code}) at {target}: {err_raw or exc.reason}"
        ) from exc
    except (urllib.error.URLError, OSError, TimeoutError) as exc:
        raise PlanBridgeError(f"PineaCAM unreachable at {target}: {exc}") from exc

    return {
        "ok": True,
        "device_url": base_device,
        "local_ip": local_ip,
        "provider": plan,
        "base_url": bridge_base_url,
        "model": resolved_model,
        "response": resp_json,
    }


def auto_register_with_pinea(
    port: int,
    plan: str,
    model: str | None = None,
    http_port: int = DEFAULT_DEVICE_HTTP_PORT,
    timeout: float = 5.0,
) -> dict[str, Any]:
    """Discover PineaCAM via USB-C/mDNS/localhost and register the Plan Bridge URL."""
    from pinea_host.display_sender import discover_host

    host = discover_host(port=http_port, timeout=min(1.0, timeout))
    if not host:
        raise PlanBridgeError(
            f"No PineaCAM gateway found on USB-C, mDNS, or localhost:{http_port}"
        )
    device_url = f"http://{host}:{int(http_port)}"
    return register_with_pinea(
        device_url=device_url,
        port=port,
        plan=plan,
        model=model,
        timeout=timeout,
    )


class _BridgeHTTPServer(http.server.ThreadingHTTPServer):
    """Threaded HTTP server carrying shared Plan Bridge configuration."""

    daemon_threads = True
    allow_reuse_address = True

    def __init__(
        self,
        server_address: tuple[str, int],
        handler_cls: type[http.server.BaseHTTPRequestHandler],
        *,
        default_plan: str,
        default_model: str | None,
        opencode_url: str,
        detect_timeout: float,
    ) -> None:
        self.default_plan = default_plan
        self.default_model = default_model
        self.opencode_url = opencode_url
        self.detect_timeout = detect_timeout
        super().__init__(server_address, handler_cls)


class _PlanBridgeHandler(http.server.BaseHTTPRequestHandler):
    """OpenAI-compatible HTTP + SSE request handler."""

    protocol_version = "HTTP/1.1"

    def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
        return

    def _send_json(self, status_code: int, payload: dict[str, Any]) -> None:
        raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        self.send_response(status_code)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(raw)))
        self.send_header("Connection", "close")
        self.end_headers()
        self.wfile.write(raw)
        self.wfile.flush()

    def _send_sse_headers(self) -> None:
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream; charset=utf-8")
        self.send_header("Cache-Control", "no-cache")
        self.send_header("Connection", "close")
        self.end_headers()
        self.wfile.flush()

    def _write_sse_json(self, payload: dict[str, Any]) -> None:
        line = f"data: {json.dumps(payload, ensure_ascii=False)}\n\n".encode("utf-8")
        self.wfile.write(line)
        self.wfile.flush()

    def _write_sse_done(self) -> None:
        self.wfile.write(b"data: [DONE]\n\n")
        self.wfile.flush()

    def do_GET(self) -> None:  # noqa: N802
        srv: _BridgeHTTPServer = self.server  # type: ignore[assignment]
        parsed = urllib.parse.urlparse(self.path)
        if parsed.path == "/health":
            plans = detect_plans(
                opencode_url=srv.opencode_url,
                timeout=srv.detect_timeout,
            )
            resolved_default = resolve_default_plan(
                srv.default_plan,
                plans=plans,
                opencode_url=srv.opencode_url,
            )
            self._send_json(
                200,
                {
                    "ok": True,
                    "default_plan": resolved_default,
                    "plans": {name: st.to_dict() for name, st in plans.items()},
                },
            )
            return

        if parsed.path in ("/v1/models", "/models"):
            created = int(time.time())
            models = [
                {
                    "id": "chatgpt-plan",
                    "object": "model",
                    "created": created,
                    "owned_by": "openai-codex",
                },
                {
                    "id": "gemini-plan",
                    "object": "model",
                    "created": created,
                    "owned_by": "google-gemini",
                },
                {
                    "id": "claude-plan",
                    "object": "model",
                    "created": created,
                    "owned_by": "anthropic-claude",
                },
                {
                    "id": "opencode-plan",
                    "object": "model",
                    "created": created,
                    "owned_by": "opencode",
                },
            ]
            self._send_json(200, {"object": "list", "data": models})
            return

        self._send_json(404, {"error": {"message": f"Not found: {parsed.path}", "type": "not_found"}})

    def do_POST(self) -> None:  # noqa: N802
        srv: _BridgeHTTPServer = self.server  # type: ignore[assignment]
        parsed = urllib.parse.urlparse(self.path)
        if parsed.path not in ("/v1/chat/completions", "/chat/completions"):
            self._send_json(
                404,
                {"error": {"message": f"Not found: {parsed.path}", "type": "not_found"}},
            )
            return

        try:
            length = int(self.headers.get("Content-Length", "0") or 0)
        except ValueError:
            self._send_json(400, {"error": {"message": "Invalid Content-Length", "type": "invalid_request"}})
            return

        raw_body = self.rfile.read(length) if length > 0 else b"{}"
        try:
            req_json = json.loads(raw_body.decode("utf-8"))
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            self._send_json(400, {"error": {"message": f"Invalid JSON body: {exc}", "type": "invalid_request"}})
            return

        if not isinstance(req_json, dict) or not isinstance(req_json.get("messages"), list):
            self._send_json(
                400,
                {"error": {"message": "Field 'messages' must be a list", "type": "invalid_request"}},
            )
            return

        tools = req_json.get("tools")
        if tools is not None and not isinstance(tools, list):
            self._send_json(
                400,
                {"error": {"message": "Field 'tools' must be a list", "type": "invalid_request"}},
            )
            return

        default_plan = resolve_default_plan(
            srv.default_plan,
            opencode_url=srv.opencode_url,
        )
        plan, cli_model, public_model = resolve_plan_and_model(
            req_json.get("model"),
            default_plan=default_plan,
            default_model=srv.default_model,
        )
        stream = bool(req_json.get("stream", False))
        temp_files: list[str] = []

        try:
            prompt, temp_files = build_prompt_and_images(req_json["messages"], tools=tools)
            if plan == "opencode":
                self._handle_opencode_request(
                    opencode_url=srv.opencode_url,
                    prompt=prompt,
                    cli_model=cli_model,
                    public_model=public_model,
                    has_tools=bool(tools),
                    stream=stream,
                )
            else:
                self._handle_cli_request(
                    plan=plan,
                    prompt=prompt,
                    cli_model=cli_model,
                    public_model=public_model,
                    image_paths=temp_files,
                    has_tools=bool(tools),
                    stream=stream,
                )
        except PlanBridgeError as exc:
            self._send_json(502, {"error": {"message": str(exc), "type": "bridge_error"}})
        finally:
            cleanup_temp_files(temp_files)

    def _handle_opencode_request(
        self,
        *,
        opencode_url: str,
        prompt: str,
        cli_model: str | None,
        public_model: str,
        has_tools: bool,
        stream: bool,
    ) -> None:
        raw_text = _run_opencode_completion(
            opencode_url=opencode_url,
            prompt=prompt,
            model=cli_model,
        )
        self._emit_completed_response(
            raw_text=raw_text,
            public_model=public_model,
            has_tools=has_tools,
            stream=stream,
        )

    def _emit_completed_response(
        self,
        *,
        raw_text: str,
        public_model: str,
        has_tools: bool,
        stream: bool,
    ) -> None:
        chat_id = f"chatcmpl-{uuid.uuid4().hex[:20]}"
        created = int(time.time())
        if has_tools:
            cleaned, tool_calls = extract_tool_calls(raw_text)
        else:
            cleaned, tool_calls = raw_text, []

        finish_reason = "tool_calls" if tool_calls else "stop"

        if not stream:
            message: dict[str, Any] = {
                "role": "assistant",
                "content": None if (tool_calls and not cleaned) else cleaned,
            }
            if tool_calls:
                message["tool_calls"] = tool_calls
            self._send_json(
                200,
                {
                    "id": chat_id,
                    "object": "chat.completion",
                    "created": created,
                    "model": public_model,
                    "choices": [
                        {
                            "index": 0,
                            "message": message,
                            "finish_reason": finish_reason,
                        }
                    ],
                    "usage": {
                        "prompt_tokens": 0,
                        "completion_tokens": 0,
                        "total_tokens": 0,
                    },
                },
            )
            return

        self._send_sse_headers()
        self._write_sse_json(
            {
                "id": chat_id,
                "object": "chat.completion.chunk",
                "created": created,
                "model": public_model,
                "choices": [{"index": 0, "delta": {"role": "assistant"}, "finish_reason": None}],
            }
        )
        if cleaned:
            self._write_sse_json(
                {
                    "id": chat_id,
                    "object": "chat.completion.chunk",
                    "created": created,
                    "model": public_model,
                    "choices": [{"index": 0, "delta": {"content": cleaned}, "finish_reason": None}],
                }
            )
        for idx, tc in enumerate(tool_calls):
            tc_delta = dict(tc)
            tc_delta["index"] = idx
            self._write_sse_json(
                {
                    "id": chat_id,
                    "object": "chat.completion.chunk",
                    "created": created,
                    "model": public_model,
                    "choices": [
                        {
                            "index": 0,
                            "delta": {"tool_calls": [tc_delta]},
                            "finish_reason": None,
                        }
                    ],
                }
            )
        self._write_sse_json(
            {
                "id": chat_id,
                "object": "chat.completion.chunk",
                "created": created,
                "model": public_model,
                "choices": [{"index": 0, "delta": {}, "finish_reason": finish_reason}],
            }
        )
        self._write_sse_done()

    def _handle_cli_request(
        self,
        *,
        plan: str,
        prompt: str,
        cli_model: str | None,
        public_model: str,
        image_paths: Sequence[str],
        has_tools: bool,
        stream: bool,
    ) -> None:
        cmd, stdin_text = _build_cli_command(plan, prompt, cli_model, image_paths)
        parser = {
            "chatgpt_plan": _parse_codex_jsonl,
            "gemini_plan": _parse_gemini_jsonl,
            "claude_plan": _parse_claude_jsonl,
        }[plan]

        try:
            proc = subprocess.Popen(
                cmd,
                stdin=subprocess.PIPE if stdin_text is not None else subprocess.DEVNULL,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                encoding="utf-8",
                errors="replace",
                bufsize=1,
                start_new_session=True,
            )
        except OSError as exc:
            raise PlanBridgeError(f"Failed to start {cmd[0]}: {exc}") from exc

        if stdin_text is not None and proc.stdin is not None:
            try:
                proc.stdin.write(stdin_text)
                proc.stdin.close()
            except OSError:
                pass

        stderr_chunks: list[str] = []

        def _drain_stderr() -> None:
            if proc.stderr is None:
                return
            try:
                for line in proc.stderr:
                    if len(stderr_chunks) < 64:
                        stderr_chunks.append(line)
            except OSError:
                pass

        stderr_thread = threading.Thread(target=_drain_stderr, daemon=True)
        stderr_thread.start()

        chat_id = f"chatcmpl-{uuid.uuid4().hex[:20]}"
        created = int(time.time())
        state: dict[str, Any] = {}
        collected_parts: list[str] = []
        stream_filter = _ToolCallStreamFilter(enabled=has_tools)
        tool_call_count = 0
        sse_started = False
        client_closed = False

        stop_monitor = threading.Event()

        def _watch_disconnect() -> None:
            while not stop_monitor.is_set():
                if _is_client_disconnected(self.connection):
                    _kill_process_group(proc)
                    return
                stop_monitor.wait(0.15)

        monitor_thread: threading.Thread | None = None
        if stream:
            monitor_thread = threading.Thread(target=_watch_disconnect, daemon=True)
            monitor_thread.start()

        def _ensure_sse_started() -> None:
            nonlocal sse_started
            if sse_started:
                return
            self._send_sse_headers()
            self._write_sse_json(
                {
                    "id": chat_id,
                    "object": "chat.completion.chunk",
                    "created": created,
                    "model": public_model,
                    "choices": [
                        {"index": 0, "delta": {"role": "assistant"}, "finish_reason": None}
                    ],
                }
            )
            sse_started = True

        def _emit_stream_events(events: list[tuple[str, Any]]) -> None:
            nonlocal tool_call_count
            for kind, value in events:
                if kind == "text" and value:
                    _ensure_sse_started()
                    self._write_sse_json(
                        {
                            "id": chat_id,
                            "object": "chat.completion.chunk",
                            "created": created,
                            "model": public_model,
                            "choices": [
                                {"index": 0, "delta": {"content": value}, "finish_reason": None}
                            ],
                        }
                    )
                elif kind == "tool_call":
                    _ensure_sse_started()
                    tc_delta = dict(value)
                    tc_delta["index"] = tool_call_count
                    tool_call_count += 1
                    self._write_sse_json(
                        {
                            "id": chat_id,
                            "object": "chat.completion.chunk",
                            "created": created,
                            "model": public_model,
                            "choices": [
                                {
                                    "index": 0,
                                    "delta": {"tool_calls": [tc_delta]},
                                    "finish_reason": None,
                                }
                            ],
                        }
                    )

        try:
            if stream:
                _ensure_sse_started()
            assert proc.stdout is not None
            sel = selectors.DefaultSelector()
            sel.register(proc.stdout, selectors.EVENT_READ)
            try:
                while True:
                    if _is_client_disconnected(self.connection):
                        client_closed = True
                        _kill_process_group(proc)
                        break
                    ready = sel.select(timeout=0.2)
                    if not ready:
                        if proc.poll() is not None:
                            # Drain any remaining buffered lines
                            while True:
                                rem = proc.stdout.readline()
                                if not rem:
                                    break
                                delta = parser(rem.strip(), state)
                                if delta:
                                    if stream:
                                        _emit_stream_events(stream_filter.feed(delta))
                                    else:
                                        collected_parts.append(delta)
                            break
                        continue
                    line = proc.stdout.readline()
                    if not line:
                        break
                    stripped = line.strip()
                    if not stripped:
                        continue
                    delta = parser(stripped, state)
                    if delta:
                        if stream:
                            _emit_stream_events(stream_filter.feed(delta))
                        else:
                            collected_parts.append(delta)
            finally:
                sel.close()

            if client_closed:
                return

            rc = proc.wait()
            cleanup_temp_files(image_paths)
            stderr_thread.join(timeout=0.5)
            stderr_text = "".join(stderr_chunks).strip()

            if stream:
                _emit_stream_events(stream_filter.flush())
                if rc != 0 and not state.get("emitted_any"):
                    err_msg = state.get("error") or stderr_text or f"{cmd[0]} exited with {rc}"
                    _emit_stream_events([("text", f"[Plan Bridge Error] {err_msg}")])
                finish_reason = "tool_calls" if tool_call_count > 0 else "stop"
                self._write_sse_json(
                    {
                        "id": chat_id,
                        "object": "chat.completion.chunk",
                        "created": created,
                        "model": public_model,
                        "choices": [{"index": 0, "delta": {}, "finish_reason": finish_reason}],
                    }
                )
                self._write_sse_done()
                return

            full_raw = "".join(collected_parts)
            if rc != 0 and not full_raw:
                err_msg = state.get("error") or stderr_text or f"{cmd[0]} exited with {rc}"
                raise PlanBridgeError(err_msg)

            self._emit_completed_response(
                raw_text=full_raw,
                public_model=public_model,
                has_tools=has_tools,
                stream=False,
            )
        except (BrokenPipeError, ConnectionResetError, OSError):
            _kill_process_group(proc)
        finally:
            stop_monitor.set()
            if monitor_thread is not None:
                monitor_thread.join(timeout=0.3)
            _kill_process_group(proc)
            stderr_thread.join(timeout=0.3)
            for pipe in (proc.stdout, proc.stderr, proc.stdin):
                if pipe is not None:
                    try:
                        pipe.close()
                    except OSError:
                        pass


class PlanBridgeServer:
    """Lifecycle wrapper around the OpenAI-compatible Plan Bridge HTTP server."""

    def __init__(
        self,
        *,
        listen: str = DEFAULT_PLAN_BRIDGE_LISTEN,
        port: int = DEFAULT_PLAN_BRIDGE_PORT,
        default_plan: str = "auto",
        default_model: str | None = None,
        opencode_url: str = DEFAULT_OPENCODE_URL,
        detect_timeout: float = CLI_DETECT_TIMEOUT_S,
    ) -> None:
        self.listen = listen
        self.port = int(port)
        self.default_plan = default_plan
        self.default_model = default_model
        self.opencode_url = opencode_url
        self.detect_timeout = detect_timeout
        self._httpd: _BridgeHTTPServer | None = None
        self._thread: threading.Thread | None = None

    @property
    def server_port(self) -> int:
        if self._httpd is not None:
            return int(self._httpd.server_address[1])
        return self.port

    def start(self) -> int:
        """Bind and start the background HTTP server, returning the bound port."""
        if self._httpd is not None:
            return self.server_port
        self._httpd = _BridgeHTTPServer(
            (self.listen, self.port),
            _PlanBridgeHandler,
            default_plan=self.default_plan,
            default_model=self.default_model,
            opencode_url=self.opencode_url,
            detect_timeout=self.detect_timeout,
        )
        self._thread = threading.Thread(target=self._httpd.serve_forever, daemon=True)
        self._thread.start()
        return self.server_port

    def serve_forever(self) -> None:
        """Bind if needed and serve blocking until stopped."""
        if self._httpd is None:
            self._httpd = _BridgeHTTPServer(
                (self.listen, self.port),
                _PlanBridgeHandler,
                default_plan=self.default_plan,
                default_model=self.default_model,
                opencode_url=self.opencode_url,
                detect_timeout=self.detect_timeout,
            )
        self._httpd.serve_forever()

    def stop(self) -> None:
        """Shut down the HTTP server and wait for its thread if started."""
        httpd = self._httpd
        if httpd is None:
            return
        self._httpd = None
        try:
            httpd.shutdown()
        finally:
            httpd.server_close()
        if self._thread is not None:
            self._thread.join(timeout=2.0)
            self._thread = None


__all__ = [
    "CLI_DETECT_TIMEOUT_S",
    "DEFAULT_DEVICE_HTTP_PORT",
    "DEFAULT_OPENCODE_URL",
    "DEFAULT_PLAN_BRIDGE_LISTEN",
    "DEFAULT_PLAN_BRIDGE_PORT",
    "PLAN_MODEL_IDS",
    "PLAN_NAMES",
    "PlanBridgeError",
    "PlanBridgeServer",
    "PlanStatus",
    "auto_register_with_pinea",
    "build_prompt_and_images",
    "cleanup_temp_files",
    "detect_plans",
    "extract_tool_calls",
    "probe_local_ip",
    "register_with_pinea",
    "resolve_default_plan",
    "resolve_plan_and_model",
]
