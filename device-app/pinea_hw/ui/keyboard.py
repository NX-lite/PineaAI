"""Compact 640x480 touchscreen QWERTY/symbols keyboard and Chinese quick phrases."""

from __future__ import annotations

import json
import os
from typing import Callable, List, Optional, Tuple

from PIL import ImageDraw

from .theme import (
    ACCENT_BLUE,
    ACCENT_CYAN,
    ACCENT_GREEN,
    ACCENT_TEAL,
    ACCENT_TEAL_DARK,
    BG_ELEVATED,
    BG_INPUT,
    BG_SURFACE,
    BLACK,
    BORDER_SUBTLE,
    CONTENT_H,
    CONTENT_Y,
    DANGER_DARK,
    SCREEN_W,
    TEXT_MUTED,
    TEXT_PRIMARY,
    TEXT_SECONDARY,
    WHITE,
    FontCache,
)
from .widgets import HitRegion, Rect, draw_button, wrap_text

DEFAULT_QUICK_PHRASES: List[str] = [
    "截图分析当前界面",
    "总结最近修改",
    "停止当前操作",
    "查看系统状态",
    "检查最近报错日志",
    "帮我点击确认按钮",
    "打开终端执行检查",
    "保存当前工作进度",
]

ROWS_LOWER = (
    list("qwertyuiop"),
    list("asdfghjkl"),
    ["SHIFT", *list("zxcvbnm"), "DEL"],
    ["123", "SPACE", ".", "ENTER"],
)

ROWS_UPPER = (
    list("QWERTYUIOP"),
    list("ASDFGHJKL"),
    ["shift", *list("ZXCVBNM"), "DEL"],
    ["123", "SPACE", ",", "ENTER"],
)

ROWS_SYMBOLS = (
    list("1234567890"),
    list("-/:;()$&@\""),
    ["ABC", *list(".,?!'[]_"), "DEL"],
    ["SYM+", "SPACE", "=", "ENTER"],
)

ROWS_SYMBOLS_ALT = (
    list("[]{}#%^*+="),
    list("_\\|~<>`'\";"),
    ["ABC", *list("!@#$%^&*"), "DEL"],
    ["123", "SPACE", "/", "ENTER"],
)


class TouchKeyboard:
    """Self-contained 640x480 touchscreen keyboard + editable quick phrases page."""

    def __init__(
        self,
        phrases_path: Optional[str] = None,
        on_submit: Optional[Callable[[str, str], None]] = None,
    ) -> None:
        self.text: str = ""
        self.mode: str = "lower"  # lower | upper | num | sym | phrases
        self.target: str = "ai"  # ai | hid
        self.phrases_path = phrases_path or os.path.expanduser("~/.pinea/quick_phrases.json")
        self.phrases: List[str] = self._load_phrases()
        self.on_submit = on_submit
        self.status_hint: str = ""
        self.custom_active: bool = False
        self.custom_title: str = ""
        self.custom_placeholder: str = ""
        self.custom_masked: bool = False
        self._custom_on_submit: Optional[Callable[[str], None]] = None
        self._custom_on_cancel: Optional[Callable[[], None]] = None
        self._saved_state: Optional[Tuple[str, str, str]] = None

    def _load_phrases(self) -> List[str]:
        if self.phrases_path and os.path.isfile(self.phrases_path):
            try:
                with open(self.phrases_path, "r", encoding="utf-8") as f:
                    data = json.load(f)
                if isinstance(data, list) and all(isinstance(x, str) for x in data) and data:
                    return data[:12]
            except Exception:
                pass
        return list(DEFAULT_QUICK_PHRASES)

    def _save_phrases(self) -> None:
        if not self.phrases_path:
            return
        try:
            parent = os.path.dirname(self.phrases_path)
            if parent:
                os.makedirs(parent, exist_ok=True)
            with open(self.phrases_path, "w", encoding="utf-8") as f:
                json.dump(self.phrases, f, ensure_ascii=False, indent=2)
        except Exception:
            pass

    def add_phrase(self, phrase: str) -> bool:
        cleaned = phrase.strip()
        if not cleaned:
            return False
        if cleaned in self.phrases:
            self.phrases.remove(cleaned)
        self.phrases.insert(0, cleaned)
        self.phrases = self.phrases[:8]
        self._save_phrases()
        self.status_hint = "已添加短语"
        return True

    def delete_phrase(self, index: int) -> None:
        if 0 <= index < len(self.phrases) and len(self.phrases) > 1:
            self.phrases.pop(index)
            self._save_phrases()

    def append_char(self, ch: str) -> None:
        self.text += ch
        self.status_hint = ""

    def backspace(self) -> None:
        if self.text:
            self.text = self.text[:-1]
        self.status_hint = ""

    def clear(self) -> None:
        self.text = ""
        self.status_hint = ""

    def start_custom_input(
        self,
        title: str,
        placeholder: str = "",
        initial_text: str = "",
        on_submit: Optional[Callable[[str], None]] = None,
        on_cancel: Optional[Callable[[], None]] = None,
        masked: bool = False,
    ) -> None:
        """Enter modal-style custom text entry mode (e.g. auth codes, URLs, keys)."""
        if not self.custom_active:
            self._saved_state = (self.text, self.status_hint, self.mode)
        self.custom_active = True
        self.custom_title = title
        self.custom_placeholder = placeholder
        self.custom_masked = bool(masked)
        self._custom_on_submit = on_submit
        self._custom_on_cancel = on_cancel
        self.text = initial_text
        self.status_hint = ""
        if self.mode == "phrases":
            self.mode = "lower"

    def _exit_custom_mode(self) -> None:
        self.custom_active = False
        self.custom_title = ""
        self.custom_placeholder = ""
        self.custom_masked = False
        self._custom_on_submit = None
        self._custom_on_cancel = None
        if self._saved_state is not None:
            self.text, self.status_hint, self.mode = self._saved_state
            self._saved_state = None
        else:
            self.text = ""
            self.status_hint = ""

    def cancel_custom_input(self) -> None:
        """Cancel custom input mode and invoke optional on_cancel callback."""
        if not self.custom_active:
            return
        on_cancel = self._custom_on_cancel
        self._exit_custom_mode()
        if on_cancel is not None:
            on_cancel()

    def submit(self) -> None:
        if self.custom_active:
            value = self.text.strip()
            on_submit = self._custom_on_submit
            self._exit_custom_mode()
            if on_submit is not None:
                on_submit(value)
            return
        payload = self.text.strip()
        if not payload:
            self.status_hint = "输入为空"
            return
        target = self.target
        self.text = ""
        self.status_hint = f"已发送 ({'AI' if target == 'ai' else 'HID'})"
        if self.on_submit is not None:
            self.on_submit(payload, target)

    def render(self, draw: ImageDraw.ImageDraw, fonts: FontCache) -> List[HitRegion]:
        hits: List[HitRegion] = []
        if self.custom_active:
            self._render_custom(draw, fonts, hits)
            return hits
        top = CONTENT_Y + 8
        margin = 10

        # Input preview box + action buttons.
        input_w = SCREEN_W - margin * 2 - 144
        input_rect = Rect(margin, top, input_w, 60)
        draw.rounded_rectangle(
            input_rect.box,
            radius=8,
            fill=BG_INPUT,
            outline=ACCENT_TEAL if self.text else BORDER_SUBTLE,
            width=1,
        )
        display_text = self.text or (self.status_hint or "输入文本或选择中文短语...")
        text_color = TEXT_PRIMARY if self.text else (ACCENT_CYAN if self.status_hint else TEXT_MUTED)
        lines = wrap_text(draw, display_text, fonts.get(15), input_w - 16)[-2:]
        ty = top + 8
        for line in lines:
            draw.text((input_rect.x + 8, ty), line, font=fonts.get(15), fill=text_color)
            ty += 22

        clear_rect = Rect(input_rect.x + input_w + 6, top, 62, 60)
        send_rect = Rect(clear_rect.x + 68, top, 70, 60)
        draw_button(draw, clear_rect, "清空", fonts, font_size=15, bg=BG_ELEVATED)
        draw_button(draw, send_rect, "发送", fonts, font_size=16, bg=ACCENT_GREEN, fg=BLACK, outline=WHITE)
        hits.append(HitRegion(clear_rect, self.clear, "clear"))
        hits.append(HitRegion(send_rect, self.submit, "send"))

        # Mode strip (y = CONTENT_Y + 76, h = 34).
        bar_y = top + 68
        mode_defs = (
            ("lower", "abc"),
            ("upper", "ABC"),
            ("num", "123"),
            ("phrases", "中文短语"),
        )
        mx = margin
        for mode_id, label in mode_defs:
            bw = 86 if mode_id == "phrases" else 64
            r = Rect(mx, bar_y, bw, 32)
            active = self.mode == mode_id or (mode_id == "num" and self.mode == "sym")
            draw_button(
                draw,
                r,
                label,
                fonts,
                font_size=14,
                bg=ACCENT_TEAL_DARK if active else BG_SURFACE,
                fg=WHITE if active else TEXT_SECONDARY,
                outline=ACCENT_TEAL if active else BORDER_SUBTLE,
            )
            hits.append(HitRegion(r, lambda m=mode_id: self._set_mode(m), f"mode:{mode_id}"))
            mx += bw + 6

        # Target toggle (AI vs HID) on right side of strip.
        target_label = "目标: 发AI" if self.target == "ai" else "目标: 远控"
        target_rect = Rect(SCREEN_W - margin - 114, bar_y, 114, 32)
        draw_button(
            draw,
            target_rect,
            target_label,
            fonts,
            font_size=14,
            bg=(30, 64, 175) if self.target == "hid" else ACCENT_TEAL_DARK,
            fg=WHITE,
            outline=ACCENT_CYAN,
        )
        hits.append(HitRegion(target_rect, self._toggle_target, "toggle_target"))

        # Save-as-phrase button if text non-empty on phrases view or anytime.
        if self.text.strip():
            save_rect = Rect(target_rect.x - 84, bar_y, 78, 32)
            draw_button(draw, save_rect, "+存短语", fonts, font_size=13, bg=BG_ELEVATED)
            hits.append(HitRegion(save_rect, lambda: self.add_phrase(self.text), "save_phrase"))

        kb_top = bar_y + 40
        kb_h = CONTENT_Y + CONTENT_H - kb_top - 4

        if self.mode == "phrases":
            self._render_phrases(draw, fonts, margin, kb_top, SCREEN_W - margin * 2, kb_h, hits)
        else:
            self._render_keys(draw, fonts, margin, kb_top, SCREEN_W - margin * 2, kb_h, hits)

        return hits

    def _render_custom(self, draw: ImageDraw.ImageDraw, fonts: FontCache, hits: List[HitRegion]) -> None:
        margin = 10
        title_y = CONTENT_Y + 6
        draw.text((margin, title_y), self.custom_title or "输入内容", font=fonts.get(15), fill=ACCENT_CYAN)

        box_y = CONTENT_Y + 32
        input_w = 402
        input_rect = Rect(margin, box_y, input_w, 48)
        draw.rounded_rectangle(
            input_rect.box,
            radius=8,
            fill=BG_INPUT,
            outline=ACCENT_TEAL if self.text else BORDER_SUBTLE,
            width=1,
        )
        if self.text:
            shown = ("*" * len(self.text)) if self.custom_masked else self.text
            text_color = TEXT_PRIMARY
        else:
            shown = self.custom_placeholder or "请输入..."
            text_color = TEXT_MUTED
        lines = wrap_text(draw, shown, fonts.get(15), input_w - 16)[-2:]
        ty = box_y + 5
        for line in lines:
            draw.text((input_rect.x + 8, ty), line, font=fonts.get(15), fill=text_color)
            ty += 20

        clear_rect = Rect(input_rect.x + input_w + 6, box_y, 52, 48)
        cancel_rect = Rect(clear_rect.x + 58, box_y, 74, 48)
        submit_rect = Rect(cancel_rect.x + 80, box_y, 74, 48)
        draw_button(draw, clear_rect, "清空", fonts, font_size=14, bg=BG_ELEVATED)
        draw_button(draw, cancel_rect, "取消", fonts, font_size=15, bg=DANGER_DARK, fg=WHITE)
        draw_button(draw, submit_rect, "提交", fonts, font_size=15, bg=ACCENT_GREEN, fg=BLACK, outline=WHITE)
        hits.append(HitRegion(clear_rect, self.clear, "custom_clear"))
        hits.append(HitRegion(cancel_rect, self.cancel_custom_input, "custom_cancel"))
        hits.append(HitRegion(submit_rect, self.submit, "custom_submit"))

        bar_y = CONTENT_Y + 86
        mode_defs = (
            ("lower", "abc"),
            ("upper", "ABC"),
            ("num", "123"),
            ("sym", "SYM+"),
        )
        mx = margin
        for mode_id, label in mode_defs:
            r = Rect(mx, bar_y, 72, 30)
            active = self.mode == mode_id
            draw_button(
                draw,
                r,
                label,
                fonts,
                font_size=14,
                bg=ACCENT_TEAL_DARK if active else BG_SURFACE,
                fg=WHITE if active else TEXT_SECONDARY,
                outline=ACCENT_TEAL if active else BORDER_SUBTLE,
            )
            hits.append(HitRegion(r, lambda m=mode_id: self._set_mode(m), f"mode:{mode_id}"))
            mx += 78

        kb_top = CONTENT_Y + 122
        kb_h = CONTENT_Y + CONTENT_H - kb_top - 4
        self._render_keys(draw, fonts, margin, kb_top, SCREEN_W - margin * 2, kb_h, hits)

    def _set_mode(self, mode_id: str) -> None:
        self.mode = mode_id

    def _toggle_target(self) -> None:
        self.target = "hid" if self.target == "ai" else "ai"

    def _render_phrases(
        self,
        draw: ImageDraw.ImageDraw,
        fonts: FontCache,
        x: int,
        y: int,
        w: int,
        h: int,
        hits: List[HitRegion],
    ) -> None:
        cols = 2
        rows = 4
        gap = 8
        cell_w = (w - gap) // cols
        cell_h = (h - gap * (rows - 1)) // rows

        for idx, phrase in enumerate(self.phrases[:8]):
            r = idx // cols
            c = idx % cols
            px = x + c * (cell_w + gap)
            py = y + r * (cell_h + gap)
            btn_rect = Rect(px, py, cell_w - 38, cell_h)
            del_rect = Rect(px + cell_w - 34, py, 34, cell_h)

            draw_button(
                draw,
                btn_rect,
                phrase[:14],
                fonts,
                font_size=15,
                bg=BG_SURFACE,
                fg=TEXT_PRIMARY,
                outline=BORDER_SUBTLE,
            )
            draw_button(
                draw,
                del_rect,
                "删",
                fonts,
                font_size=13,
                bg=DANGER_DARK,
                fg=WHITE,
                outline=BORDER_SUBTLE,
            )
            hits.append(HitRegion(btn_rect, lambda p=phrase: self._pick_phrase(p), f"phrase:{idx}"))
            hits.append(HitRegion(del_rect, lambda i=idx: self.delete_phrase(i), f"del_phrase:{idx}"))

    def _pick_phrase(self, phrase: str) -> None:
        self.text = phrase
        self.status_hint = ""

    def _render_keys(
        self,
        draw: ImageDraw.ImageDraw,
        fonts: FontCache,
        x: int,
        y: int,
        w: int,
        h: int,
        hits: List[HitRegion],
    ) -> None:
        if self.mode == "upper":
            rows = ROWS_UPPER
        elif self.mode == "num":
            rows = ROWS_SYMBOLS
        elif self.mode == "sym":
            rows = ROWS_SYMBOLS_ALT
        else:
            rows = ROWS_LOWER

        row_gap = 6
        key_gap = 4
        row_h = (h - row_gap * 3) // 4

        for r_idx, row in enumerate(rows):
            ry = y + r_idx * (row_h + row_gap)
            weights = []
            for k in row:
                if k == "SPACE":
                    weights.append(4.5)
                elif k in ("SHIFT", "shift", "DEL", "ENTER", "123", "ABC", "SYM+"):
                    weights.append(1.5)
                else:
                    weights.append(1.0)

            total_weight = sum(weights)
            usable_w = w - key_gap * (len(row) - 1)
            kx = float(x)

            for k_idx, (key, wt) in enumerate(zip(row, weights)):
                kw = int(round(usable_w * (wt / total_weight)))
                if k_idx == len(row) - 1:
                    kw = x + w - int(kx)
                rect = Rect(int(kx), ry, kw, row_h)

                label = key
                bg = BG_SURFACE
                fg = TEXT_PRIMARY
                if key == "SPACE":
                    label = "空格"
                elif key == "DEL":
                    label = "退格"
                    bg = BG_ELEVATED
                elif key == "ENTER":
                    if self.custom_active:
                        label = "提交"
                        bg = ACCENT_GREEN
                        fg = BLACK
                    else:
                        label = "发送"
                        bg = ACCENT_BLUE
                        fg = WHITE
                elif key in ("SHIFT", "shift", "123", "ABC", "SYM+"):
                    bg = BG_ELEVATED
                    fg = ACCENT_CYAN

                draw_button(draw, rect, label, fonts, font_size=16, bg=bg, fg=fg, radius=6)
                hits.append(HitRegion(rect, lambda tok=key: self._press_key(tok), f"key:{key}"))
                kx += kw + key_gap

    def _press_key(self, token: str) -> None:
        if token in ("SHIFT", "shift"):
            self.mode = "upper" if self.mode == "lower" else "lower"
        elif token == "123":
            self.mode = "num"
        elif token == "SYM+":
            self.mode = "sym"
        elif token == "ABC":
            self.mode = "lower"
        elif token == "DEL":
            self.backspace()
        elif token == "SPACE":
            self.append_char(" ")
        elif token == "ENTER":
            self.submit()
        else:
            self.append_char(token)
