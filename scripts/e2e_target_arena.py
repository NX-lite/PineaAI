#!/usr/bin/env python3
"""Self-contained reversible target arena HTTP server for virtual secondary display E2E tests."""

from __future__ import annotations

import argparse
import json
import secrets
import threading
import time
from dataclasses import dataclass, field
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any


def _new_nonce() -> str:
    return secrets.token_hex(3).upper()


@dataclass
class ArenaState:
    nonce: str = field(default_factory=_new_nonce)
    counts: dict[str, int] = field(default_factory=lambda: {"alpha": 0, "beta": 0, "reject": 0})
    input_text: str = ""
    input_submit_count: int = 0
    slider_pct: float = 0.0
    drag_start_pct: float | None = None
    drag_move_pct: float | None = None
    drag_end_pct: float | None = None
    buttons_down: list[str] = field(default_factory=list)
    mouse_up_confirmed: bool = True
    last_flash: str = ""
    layout_rects: dict[str, dict[str, float]] = field(default_factory=dict)
    events: list[dict[str, Any]] = field(default_factory=list)
    lock: threading.Lock = field(default_factory=threading.Lock, repr=False)

    def snapshot(self) -> dict[str, Any]:
        with self.lock:
            return {
                "ok": True,
                "nonce": self.nonce,
                "badge": f"PINEA-VIRTUAL-AUX #{self.nonce}",
                "counts": dict(self.counts),
                "input_text": self.input_text,
                "input_submit_count": self.input_submit_count,
                "slider_pct": self.slider_pct,
                "drag_start_pct": self.drag_start_pct,
                "drag_move_pct": self.drag_move_pct,
                "drag_end_pct": self.drag_end_pct,
                "buttons_down": list(self.buttons_down),
                "stuck_buttons": len(self.buttons_down) > 0,
                "mouse_up_confirmed": self.mouse_up_confirmed,
                "last_flash": self.last_flash,
                "layout_rects": dict(self.layout_rects),
                "events": list(self.events),
            }

    def reset(self) -> dict[str, Any]:
        with self.lock:
            self.nonce = _new_nonce()
            self.counts = {"alpha": 0, "beta": 0, "reject": 0}
            self.input_text = ""
            self.input_submit_count = 0
            self.slider_pct = 0.0
            self.drag_start_pct = None
            self.drag_move_pct = None
            self.drag_end_pct = None
            self.buttons_down = []
            self.mouse_up_confirmed = True
            self.last_flash = ""
            self.events = []
        return self.snapshot()

    def apply_event(self, payload: dict[str, Any]) -> dict[str, Any]:
        kind = str(payload.get("type", "")).strip().lower()
        ts = round(time.time(), 3)
        with self.lock:
            if kind == "button_click":
                btn = str(payload.get("button", "")).strip().lower()
                if btn in self.counts:
                    self.counts[btn] += 1
                    self.last_flash = f"BTN-{btn.upper()} ({self.counts[btn]})"
            elif kind == "input_change":
                self.input_text = str(payload.get("text", ""))
            elif kind == "input_submit":
                if "text" in payload:
                    self.input_text = str(payload.get("text", ""))
                self.input_submit_count += 1
                self.last_flash = f"SUBMIT #{self.input_submit_count}"
            elif kind == "drag_start":
                pct = _clamp_pct(payload.get("pct", self.slider_pct))
                self.drag_start_pct = pct
                self.drag_move_pct = pct
                self.slider_pct = pct
                self.mouse_up_confirmed = False
                if "left" not in self.buttons_down:
                    self.buttons_down.append("left")
            elif kind == "drag_move":
                pct = _clamp_pct(payload.get("pct", self.slider_pct))
                self.drag_move_pct = pct
                self.slider_pct = pct
            elif kind == "drag_end":
                pct = _clamp_pct(payload.get("pct", self.slider_pct))
                self.drag_end_pct = pct
                self.slider_pct = pct
                self.mouse_up_confirmed = True
                self.buttons_down = [b for b in self.buttons_down if b != "left"]
                self.last_flash = f"SLIDER {pct:.0f}%"
            elif kind == "mouse_button":
                btn_name = str(payload.get("button", "left")).strip().lower() or "left"
                down = payload.get("down")
                if not isinstance(down, bool):
                    raise ValueError("mouse_button event requires boolean 'down'")
                if down:
                    if btn_name not in self.buttons_down:
                        self.buttons_down.append(btn_name)
                    self.mouse_up_confirmed = False
                else:
                    self.buttons_down = [b for b in self.buttons_down if b != btn_name]
                    self.mouse_up_confirmed = len(self.buttons_down) == 0
            elif kind == "release_all":
                self.buttons_down.clear()
                self.mouse_up_confirmed = True
            elif kind == "layout_report":
                rects = payload.get("rects")
                if isinstance(rects, dict):
                    self.layout_rects = {str(k): dict(v) for k, v in rects.items() if isinstance(v, dict)}
                return {
                    "ok": True,
                    "nonce": self.nonce,
                    "badge": f"PINEA-VIRTUAL-AUX #{self.nonce}",
                    "counts": dict(self.counts),
                    "input_text": self.input_text,
                    "input_submit_count": self.input_submit_count,
                    "slider_pct": self.slider_pct,
                    "drag_start_pct": self.drag_start_pct,
                    "drag_move_pct": self.drag_move_pct,
                    "drag_end_pct": self.drag_end_pct,
                    "buttons_down": list(self.buttons_down),
                    "stuck_buttons": len(self.buttons_down) > 0,
                    "mouse_up_confirmed": self.mouse_up_confirmed,
                    "last_flash": self.last_flash,
                    "layout_rects": dict(self.layout_rects),
                    "events": list(self.events),
                }
            else:
                raise ValueError(f"Unsupported arena event type: {kind!r}")

            rec = dict(payload)
            rec["ts"] = ts
            self.events.append(rec)
            if len(self.events) > 200:
                self.events = self.events[-200:]
        return self.snapshot()


def _clamp_pct(value: Any) -> float:
    return max(0.0, min(100.0, float(value)))


def render_arena_html(state_dict: dict[str, Any]) -> str:
    nonce = state_dict["nonce"]
    return f"""<!DOCTYPE html>
<html lang="zh-CN" translate="no">
<head>
<meta charset="utf-8" />
<meta name="google" content="notranslate" />
<meta name="viewport" content="width=device-width, initial-scale=1" />
<title>PineaCAM Reversible Target Arena</title>
<style>
  * {{ box-sizing: border-box; }}
  html, body {{
    margin: 0;
    padding: 0;
    width: 100%;
    height: 100%;
    overflow: hidden;
    background: #0b1220;
    color: #f8fafc;
    font-family: system-ui, -apple-system, Segoe UI, Roboto, sans-serif;
  }}
  .wrap {{
    max-width: 1220px;
    margin: 0 auto;
    padding: 8px 20px;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }}
  .header {{
    display: flex;
    justify-content: space-between;
    align-items: center;
    padding: 10px 18px;
    border-radius: 12px;
    background: #162238;
    border: 2px solid #38bdf8;
  }}
  .badge {{
    font-size: 24px;
    font-weight: 800;
    letter-spacing: 0.04em;
    color: #38bdf8;
  }}
  .status-pill {{
    font-size: 15px;
    font-weight: 700;
    padding: 6px 12px;
    border-radius: 999px;
    background: #0f172a;
    border: 1px solid #475569;
  }}
  .btn-row {{
    display: grid;
    grid-template-columns: repeat(3, 1fr);
    gap: 14px;
  }}
  .arena-btn {{
    min-width: 220px;
    min-height: 62px;
    font-size: 21px;
    font-weight: 800;
    border-radius: 12px;
    border: 3px solid #94a3b8;
    background: #1e293b;
    color: #ffffff;
    cursor: pointer;
    transition: transform 0.08s ease, background 0.15s ease;
  }}
  .arena-btn.flash {{
    background: #0284c7;
    border-color: #fde047;
    transform: scale(0.98);
  }}
  .arena-btn.reject {{
    border-color: #ef4444;
    background: #3b1219;
  }}
  .panel {{
    padding: 10px 16px;
    border-radius: 12px;
    background: #131d31;
    border: 2px solid #334155;
  }}
  .input-row {{
    display: flex;
    gap: 12px;
    align-items: center;
  }}
  #arena-input {{
    flex: 1;
    height: 44px;
    font-size: 20px;
    padding: 6px 12px;
    border-radius: 8px;
    border: 2px solid #64748b;
    background: #0b1220;
    color: #f8fafc;
  }}
  #arena-submit {{
    min-width: 140px;
    min-height: 44px;
    font-size: 18px;
    font-weight: 700;
    border-radius: 8px;
    border: 2px solid #22c55e;
    background: #14532d;
    color: #ffffff;
    cursor: pointer;
  }}
  .slider-track {{
    position: relative;
    height: 48px;
    border-radius: 10px;
    background: #0b1220;
    border: 2px solid #38bdf8;
    margin-top: 6px;
    user-select: none;
    touch-action: none;
  }}
  .slider-fill {{
    position: absolute;
    left: 0;
    top: 0;
    bottom: 0;
    width: 0%;
    background: rgba(56, 189, 248, 0.32);
    border-radius: 8px;
  }}
  .slider-knob {{
    position: absolute;
    top: 4px;
    width: 40px;
    height: 36px;
    margin-left: -20px;
    left: 0%;
    border-radius: 8px;
    background: #38bdf8;
    border: 2px solid #ffffff;
  }}
  .summary {{
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 14px;
    line-height: 1.35;
    color: #cbd5e1;
  }}
</style>
</head>
<body>
<div class="wrap">
  <div class="header">
    <div id="arena-badge" class="badge">PINEA-VIRTUAL-AUX #{nonce}</div>
    <div id="arena-flash" class="status-pill">READY</div>
  </div>

  <div class="btn-row">
    <button id="btn-alpha" class="arena-btn" data-btn="alpha">1. BTN-ALPHA [<span id="cnt-alpha">0</span>]</button>
    <button id="btn-beta" class="arena-btn" data-btn="beta">2. BTN-BETA [<span id="cnt-beta">0</span>]</button>
    <button id="btn-reject" class="arena-btn reject" data-btn="reject">3. BTN-REJECT [<span id="cnt-reject">0</span>]</button>
  </div>

  <div class="panel">
    <div class="input-row">
      <input id="arena-input" type="text" placeholder="Type verification string..." autocomplete="off" />
      <button id="arena-submit" type="button">SUBMIT</button>
    </div>
    <div style="margin-top: 8px; font-size: 18px; white-space: nowrap; overflow: hidden; text-overflow: ellipsis;">
      Typed Echo: <strong id="arena-input-echo">""</strong> | Submits: <strong id="arena-submit-count">0</strong>
    </div>
  </div>

  <div class="panel">
    <div style="font-size: 18px; font-weight: 700;">
      Drag Track (#arena-slider): <span id="slider-pct">0%</span> | MouseUp Confirmed: <span id="mouseup-ok">true</span>
    </div>
    <div id="arena-slider" class="slider-track">
      <div id="slider-fill" class="slider-fill"></div>
      <div id="slider-knob" class="slider-knob"></div>
    </div>
  </div>

  <div class="panel summary" id="arena-summary">
    Loading arena state...
  </div>
</div>

<script>
(function () {{
  const badgeEl = document.getElementById("arena-badge");
  const flashEl = document.getElementById("arena-flash");
  const cntAlpha = document.getElementById("cnt-alpha");
  const cntBeta = document.getElementById("cnt-beta");
  const cntReject = document.getElementById("cnt-reject");
  const inputEl = document.getElementById("arena-input");
  const echoEl = document.getElementById("arena-input-echo");
  const submitCntEl = document.getElementById("arena-submit-count");
  const sliderEl = document.getElementById("arena-slider");
  const sliderFill = document.getElementById("slider-fill");
  const sliderKnob = document.getElementById("slider-knob");
  const sliderPctEl = document.getElementById("slider-pct");
  const mouseupEl = document.getElementById("mouseup-ok");
  const summaryEl = document.getElementById("arena-summary");

  let dragging = false;
  let lastNonce = null;

  function renderState(st) {{
    if (lastNonce !== st.nonce) {{
      lastNonce = st.nonce;
      inputEl.value = st.input_text || "";
    }}
    badgeEl.textContent = st.badge;
    cntAlpha.textContent = String(st.counts.alpha);
    cntBeta.textContent = String(st.counts.beta);
    cntReject.textContent = String(st.counts.reject);
    echoEl.textContent = JSON.stringify(st.input_text || "");
    submitCntEl.textContent = String(st.input_submit_count || 0);
    const pct = Math.max(0, Math.min(100, Number(st.slider_pct || 0)));
    sliderFill.style.width = pct + "%";
    sliderKnob.style.left = pct + "%";
    sliderPctEl.textContent = pct.toFixed(0) + "%";
    mouseupEl.textContent = String(Boolean(st.mouse_up_confirmed));
    flashEl.textContent = st.last_flash || "READY";
    summaryEl.textContent = JSON.stringify({{
      nonce: st.nonce,
      counts: st.counts,
      input_text: st.input_text,
      slider_pct: pct,
      buttons_down: st.buttons_down,
      mouse_up_confirmed: st.mouse_up_confirmed,
    }});
  }}

  async function postEvent(payload) {{
    const res = await fetch("/api/event", {{
      method: "POST",
      headers: {{ "Content-Type": "application/json" }},
      body: JSON.stringify(payload),
    }});
    if (res.ok) {{
      renderState(await res.json());
    }}
  }}

  function pctFromPointer(clientX) {{
    const rect = sliderEl.getBoundingClientRect();
    if (!rect.width) return 0;
    return Math.max(0, Math.min(100, ((clientX - rect.left) / rect.width) * 100));
  }}

  for (const btn of document.querySelectorAll(".arena-btn")) {{
    btn.addEventListener("click", () => {{
      btn.classList.add("flash");
      setTimeout(() => btn.classList.remove("flash"), 250);
      postEvent({{ type: "button_click", button: btn.dataset.btn }});
    }});
  }}

  inputEl.addEventListener("input", () => {{
    postEvent({{ type: "input_change", text: inputEl.value }});
  }});
  inputEl.addEventListener("keydown", (ev) => {{
    if (ev.key === "Enter") {{
      postEvent({{ type: "input_submit", text: inputEl.value }});
    }}
  }});
  document.getElementById("arena-submit").addEventListener("click", () => {{
    postEvent({{ type: "input_submit", text: inputEl.value }});
  }});

  sliderEl.addEventListener("pointerdown", (ev) => {{
    dragging = true;
    try {{ sliderEl.setPointerCapture(ev.pointerId); }} catch (_e) {{}}
    postEvent({{ type: "drag_start", pct: pctFromPointer(ev.clientX) }});
  }});
  window.addEventListener("pointermove", (ev) => {{
    if (!dragging) return;
    postEvent({{ type: "drag_move", pct: pctFromPointer(ev.clientX) }});
  }});
  window.addEventListener("pointerup", (ev) => {{
    if (!dragging) return;
    dragging = false;
    try {{ sliderEl.releasePointerCapture(ev.pointerId); }} catch (_e) {{}}
    postEvent({{ type: "drag_end", pct: pctFromPointer(ev.clientX) }});
  }});

  function reportLayout() {{
    const sw = window.screen ? (window.screen.width || 1280) : 1280;
    const sh = window.screen ? (window.screen.height || 720) : 720;
    const availLeft = (window.screen && typeof window.screen.availLeft === "number") ? window.screen.availLeft : 1920;
    const availTop = (window.screen && typeof window.screen.availTop === "number") ? window.screen.availTop : 0;
    const winLeft = (typeof window.screenX === "number" ? window.screenX : availLeft) - availLeft;
    const winTop = (typeof window.screenY === "number" ? window.screenY : availTop) - availTop;
    const chromeX = Math.max(0, Math.round((window.outerWidth - window.innerWidth) / 2));
    const chromeTop = Math.max(0, Math.round((window.outerHeight - window.innerHeight) - chromeX));
    const norm = (el) => {{
      const r = el.getBoundingClientRect();
      return {{
        cx: Math.round(((winLeft + chromeX + r.left + r.width / 2) / sw) * 1000),
        cy: Math.round(((winTop + chromeTop + r.top + r.height / 2) / sh) * 1000),
        x1: Math.round(((winLeft + chromeX + r.left + r.width * 0.1) / sw) * 1000),
        x2: Math.round(((winLeft + chromeX + r.left + r.width * 0.75) / sw) * 1000),
      }};
    }};
    postEvent({{
      type: "layout_report",
      rects: {{
        btn_alpha: norm(document.getElementById("btn-alpha")),
        btn_beta: norm(document.getElementById("btn-beta")),
        btn_reject: norm(document.getElementById("btn-reject")),
        input_box: norm(inputEl),
        input_submit: norm(document.getElementById("arena-submit")),
        slider: norm(sliderEl),
      }},
    }}).catch(() => {{}});
  }}

  fetch("/events").then((r) => r.json()).then((st) => {{
    renderState(st);
    reportLayout();
  }}).catch(() => {{}});
  setInterval(() => {{
    if (dragging) return;
    fetch("/events").then((r) => r.json()).then(renderState).catch(() => {{}});
  }}, 800);
  window.addEventListener("resize", reportLayout);
}})();
</script>
</body>
</html>
"""


def _make_handler(state: ArenaState) -> type[BaseHTTPRequestHandler]:
    class ArenaHandler(BaseHTTPRequestHandler):
        def log_message(self, format: str, *args: Any) -> None:
            return

        def _send_json(self, code: int, payload: dict[str, Any]) -> None:
            body = json.dumps(payload).encode("utf-8")
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.send_header("Cache-Control", "no-store")
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self) -> None:
            path = self.path.split("?", 1)[0]
            if path == "/":
                html = render_arena_html(state.snapshot()).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "text/html; charset=utf-8")
                self.send_header("Content-Length", str(len(html)))
                self.send_header("Cache-Control", "no-store")
                self.end_headers()
                self.wfile.write(html)
                return
            if path == "/health":
                snap = state.snapshot()
                self._send_json(200, {"ok": True, "nonce": snap["nonce"]})
                return
            if path == "/events":
                self._send_json(200, state.snapshot())
                return
            self._send_json(404, {"ok": False, "error": "not_found"})

        def do_POST(self) -> None:
            path = self.path.split("?", 1)[0]
            length = int(self.headers.get("Content-Length", "0") or 0)
            raw = self.rfile.read(length) if length > 0 else b""
            try:
                payload = json.loads(raw.decode("utf-8")) if raw else {}
            except Exception as exc:
                self._send_json(400, {"ok": False, "error": f"invalid_json: {exc}"})
                return
            if not isinstance(payload, dict):
                self._send_json(400, {"ok": False, "error": "payload_must_be_object"})
                return

            if path == "/reset":
                self._send_json(200, state.reset())
                return
            if path == "/api/event":
                try:
                    self._send_json(200, state.apply_event(payload))
                except ValueError as exc:
                    self._send_json(400, {"ok": False, "error": str(exc)})
                return
            self._send_json(404, {"ok": False, "error": "not_found"})

    return ArenaHandler


class ArenaServer:
    """Thread-backed HTTP server hosting the reversible target arena."""

    def __init__(self, host: str = "127.0.0.1", port: int = 18920) -> None:
        self.state = ArenaState()
        self._server = ThreadingHTTPServer((host, port), _make_handler(self.state))
        self.host, self.port = self._server.server_address[:2]
        self._thread: threading.Thread | None = None

    @property
    def url(self) -> str:
        return f"http://{self.host}:{self.port}"

    def start(self) -> None:
        if self._thread is not None and self._thread.is_alive():
            return
        self._thread = threading.Thread(target=self._server.serve_forever, name="e2e-arena", daemon=True)
        self._thread.start()

    def stop(self) -> None:
        self._server.shutdown()
        self._server.server_close()
        if self._thread is not None and self._thread.is_alive():
            self._thread.join(timeout=2.0)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="PineaCAM Reversible Target Arena server")
    parser.add_argument("--host", default="127.0.0.1", help="Bind host (default: 127.0.0.1)")
    parser.add_argument("--port", type=int, default=18920, help="Bind port (default: 18920)")
    args = parser.parse_args(argv)

    arena = ArenaServer(host=args.host, port=args.port)
    arena.start()
    print(f"PineaCAM Reversible Arena listening on {arena.url} (nonce={arena.state.nonce})", flush=True)
    try:
        while True:
            time.sleep(0.5)
    except KeyboardInterrupt:
        pass
    finally:
        arena.stop()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
