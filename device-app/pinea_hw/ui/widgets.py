"""Reusable 640x480 UI widgets and pure-Python QR Code encoder."""

from __future__ import annotations

import functools
import threading
import weakref
from dataclasses import dataclass
from typing import Any, Callable, List, Optional, Sequence, Tuple

from PIL import Image, ImageDraw, ImageFont

from .theme import (
    ACCENT_AMBER,
    ACCENT_BLUE,
    ACCENT_CYAN,
    ACCENT_GREEN,
    ACCENT_TEAL,
    ACCENT_TEAL_DARK,
    BG_ELEVATED,
    BG_HEADER,
    BG_PRIMARY,
    BG_SURFACE,
    BLACK,
    BORDER_SUBTLE,
    BOTTOM_BAR_H,
    DANGER_DARK,
    DANGER_RED,
    SCREEN_H,
    SCREEN_W,
    TEXT_MUTED,
    TEXT_PRIMARY,
    TEXT_SECONDARY,
    TOP_BAR_H,
    WHITE,
    FontCache,
)

# ---------------------------------------------------------------------------
# Pure-Python QR Code Model 2 Encoder (Versions 1..10, EC Level L, Byte Mode)
# ---------------------------------------------------------------------------

# (version, size, data_cw, ec_per_block, g1_blocks, g1_data_cw, g2_blocks, g2_data_cw, rem_bits, align_centers)
_QR_VERSIONS = (
    (1, 21, 19, 7, 1, 19, 0, 0, 0, ()),
    (2, 25, 34, 10, 1, 34, 0, 0, 7, (6, 18)),
    (3, 29, 55, 15, 1, 55, 0, 0, 7, (6, 22)),
    (4, 33, 80, 20, 1, 80, 0, 0, 7, (6, 26)),
    (5, 37, 108, 26, 1, 108, 0, 0, 7, (6, 30)),
    (6, 41, 136, 18, 2, 68, 0, 0, 7, (6, 34)),
    (7, 45, 156, 20, 2, 78, 0, 0, 0, (6, 22, 38)),
    (8, 49, 194, 24, 2, 97, 0, 0, 0, (6, 24, 42)),
    (9, 53, 232, 30, 2, 116, 0, 0, 0, (6, 26, 46)),
    (10, 57, 274, 18, 2, 68, 2, 69, 0, (6, 28, 50)),
)


def _gf_tables() -> Tuple[List[int], List[int]]:
    exp = [0] * 512
    log = [0] * 256
    x = 1
    for i in range(255):
        exp[i] = x
        log[x] = i
        x <<= 1
        if x & 0x100:
            x ^= 0x11D
    for i in range(255, 512):
        exp[i] = exp[i - 255]
    return exp, log


_GF_EXP, _GF_LOG = _gf_tables()


def _gf_mul(a: int, b: int) -> int:
    if a == 0 or b == 0:
        return 0
    return _GF_EXP[_GF_LOG[a] + _GF_LOG[b]]


def _rs_generator(ec_len: int) -> List[int]:
    poly = [1]
    for i in range(ec_len):
        root = _GF_EXP[i]
        nxt = [0] * (len(poly) + 1)
        for j, c in enumerate(poly):
            nxt[j] ^= c
            nxt[j + 1] ^= _gf_mul(c, root)
        poly = nxt
    return poly


def _rs_encode(data: Sequence[int], ec_len: int) -> List[int]:
    gen = _rs_generator(ec_len)
    buf = list(data) + [0] * ec_len
    for i in range(len(data)):
        coef = buf[i]
        if coef != 0:
            for j in range(1, len(gen)):
                buf[i + j] ^= _gf_mul(gen[j], coef)
    return buf[len(data) :]


def _format_bits(mask: int) -> int:
    # EC Level L indicator = 0b01
    data = (0b01 << 3) | mask
    rem = data << 10
    poly = 0x537
    for bit in range(14, 9, -1):
        if rem & (1 << bit):
            rem ^= poly << (bit - 10)
    return ((data << 10) | rem) ^ 0x5412


def _version_bits(version: int) -> int:
    # (18, 6) BCH code with generator G(x) = 0x1F25 for Versions 7..40.
    rem = version << 12
    poly = 0x1F25
    for bit in range(17, 11, -1):
        if rem & (1 << bit):
            rem ^= poly << (bit - 12)
    return (version << 12) | rem


def _mask_condition(mask: int, r: int, c: int) -> bool:
    if mask == 0:
        return (r + c) % 2 == 0
    if mask == 1:
        return r % 2 == 0
    if mask == 2:
        return c % 3 == 0
    if mask == 3:
        return (r + c) % 3 == 0
    if mask == 4:
        return (r // 2 + c // 3) % 2 == 0
    if mask == 5:
        return (r * c) % 2 + (r * c) % 3 == 0
    if mask == 6:
        return ((r * c) % 2 + (r * c) % 3) % 2 == 0
    return ((r + c) % 2 + (r * c) % 3) % 2 == 0


def _penalty_score(grid: List[List[int]]) -> int:
    n = len(grid)
    score = 0

    # Rule 1: 5+ consecutive same-color modules in row/col.
    for r in range(n):
        run_color = grid[r][0]
        run_len = 1
        for c in range(1, n):
            if grid[r][c] == run_color:
                run_len += 1
            else:
                if run_len >= 5:
                    score += 3 + (run_len - 5)
                run_color = grid[r][c]
                run_len = 1
        if run_len >= 5:
            score += 3 + (run_len - 5)

    for c in range(n):
        run_color = grid[0][c]
        run_len = 1
        for r in range(1, n):
            if grid[r][c] == run_color:
                run_len += 1
            else:
                if run_len >= 5:
                    score += 3 + (run_len - 5)
                run_color = grid[r][c]
                run_len = 1
        if run_len >= 5:
            score += 3 + (run_len - 5)

    # Rule 2: 2x2 same-color blocks.
    for r in range(n - 1):
        for c in range(n - 1):
            v = grid[r][c]
            if grid[r][c + 1] == v and grid[r + 1][c] == v and grid[r + 1][c + 1] == v:
                score += 3

    # Rule 3: Finder-like 1:1:3:1:1 patterns.
    p1 = [1, 0, 1, 1, 1, 0, 1, 0, 0, 0, 0]
    p2 = [0, 0, 0, 0, 1, 0, 1, 1, 1, 0, 1]
    for r in range(n):
        row = grid[r]
        for c in range(n - 10):
            seg = row[c : c + 11]
            if seg == p1 or seg == p2:
                score += 40
    for c in range(n):
        col = [grid[r][c] for r in range(n)]
        for r in range(n - 10):
            seg = col[r : r + 11]
            if seg == p1 or seg == p2:
                score += 40

    # Rule 4: Dark module balance.
    dark = sum(sum(row) for row in grid)
    percent = (dark * 100) // (n * n)
    prev_mult = (percent // 5) * 5
    next_mult = prev_mult + 5
    score += min(abs(prev_mult - 50) // 5, abs(next_mult - 50) // 5) * 10
    return score


@functools.lru_cache(maxsize=64)
def encode_qr_matrix(text: str) -> Tuple[Tuple[int, ...], ...]:
    """Encode UTF-8 text into a cached immutable QR Model 2 matrix (1=dark, 0=light)."""
    payload = text.encode("utf-8")
    selected = None
    for spec in _QR_VERSIONS:
        ver, _, data_cw = spec[0], spec[1], spec[2]
        # Byte mode header takes 4-bit mode + 8-bit count (V1..V9) or 16-bit count (V10+).
        overhead_bytes = 2 if ver <= 9 else 3
        if len(payload) <= data_cw - overhead_bytes:
            selected = spec
            break
    if selected is None:
        # Truncate cleanly to V10-L max payload rather than crashing UI.
        selected = _QR_VERSIONS[-1]
        overhead_bytes = 2 if selected[0] <= 9 else 3
        payload = payload[: selected[2] - overhead_bytes]

    (
        version,
        size,
        data_cw,
        ec_per_block,
        g1_blocks,
        g1_data_cw,
        g2_blocks,
        g2_data_cw,
        rem_bits,
        align_centers,
    ) = selected
    count_bits = 8 if version <= 9 else 16

    # Build bit stream: Byte mode (0100), 8/16-bit length, payload, terminator, pad bytes.
    bits: List[int] = []

    def push_bits(val: int, width: int) -> None:
        for b in range(width - 1, -1, -1):
            bits.append((val >> b) & 1)

    push_bits(0b0100, 4)
    push_bits(len(payload), count_bits)
    for byte in payload:
        push_bits(byte, 8)

    max_data_bits = data_cw * 8
    term_len = min(4, max_data_bits - len(bits))
    push_bits(0, term_len)
    while len(bits) % 8 != 0:
        bits.append(0)

    pad_bytes = (0xEC, 0x11)
    pad_idx = 0
    while len(bits) < max_data_bits:
        push_bits(pad_bytes[pad_idx % 2], 8)
        pad_idx += 1

    data_bytes = [
        sum(bits[i + b] << (7 - b) for b in range(8))
        for i in range(0, max_data_bits, 8)
    ]

    # Split into RS blocks and interleave data + EC codewords per ISO/IEC 18004-2015.
    blocks: List[List[int]] = []
    ec_blocks: List[List[int]] = []
    offset = 0
    for _ in range(g1_blocks):
        blk = data_bytes[offset : offset + g1_data_cw]
        offset += g1_data_cw
        blocks.append(blk)
        ec_blocks.append(_rs_encode(blk, ec_per_block))
    for _ in range(g2_blocks):
        blk = data_bytes[offset : offset + g2_data_cw]
        offset += g2_data_cw
        blocks.append(blk)
        ec_blocks.append(_rs_encode(blk, ec_per_block))

    interleaved: List[int] = []
    max_blk_len = max((len(blk) for blk in blocks), default=0)
    for i in range(max_blk_len):
        for blk in blocks:
            if i < len(blk):
                interleaved.append(blk[i])
    for i in range(ec_per_block):
        for ec_blk in ec_blocks:
            interleaved.append(ec_blk[i])

    all_bits: List[int] = []
    for cw in interleaved:
        for b in range(7, -1, -1):
            all_bits.append((cw >> b) & 1)
    all_bits.extend([0] * rem_bits)

    # Initialize base matrix (-1 = unassigned) and function mask.
    base = [[-1] * size for _ in range(size)]
    is_func = [[False] * size for _ in range(size)]

    def set_func(r: int, c: int, val: int) -> None:
        if 0 <= r < size and 0 <= c < size:
            base[r][c] = val
            is_func[r][c] = True

    def place_finder(top: int, left: int) -> None:
        for dr in range(-1, 8):
            for dc in range(-1, 8):
                r, c = top + dr, left + dc
                if not (0 <= r < size and 0 <= c < size):
                    continue
                if dr in (-1, 7) or dc in (-1, 7):
                    set_func(r, c, 0)
                elif dr in (0, 6) or dc in (0, 6) or (2 <= dr <= 4 and 2 <= dc <= 4):
                    set_func(r, c, 1)
                else:
                    set_func(r, c, 0)

    place_finder(0, 0)
    place_finder(0, size - 7)
    place_finder(size - 7, 0)

    # Alignment patterns.
    for ar in align_centers:
        for ac in align_centers:
            if is_func[ar][ac]:
                continue
            for dr in range(-2, 3):
                for dc in range(-2, 3):
                    val = 1 if (abs(dr) == 2 or abs(dc) == 2 or (dr == 0 and dc == 0)) else 0
                    set_func(ar + dr, ac + dc, val)

    # Timing patterns.
    for i in range(8, size - 8):
        val = 1 if i % 2 == 0 else 0
        if not is_func[6][i]:
            set_func(6, i, val)
        if not is_func[i][6]:
            set_func(i, 6, val)

    # Dark module + reserve format info cells.
    set_func(size - 8, 8, 1)
    for i in range(9):
        if not is_func[8][i]:
            set_func(8, i, 0)
        if not is_func[i][8]:
            set_func(i, 8, 0)
    for i in range(8):
        set_func(8, size - 1 - i, 0)
    for i in range(7):
        set_func(size - 1 - i, 8, 0)

    # Version information blocks (6x3 top-right and 3x6 bottom-left) for Versions 7+.
    if version >= 7:
        ver_bits = _version_bits(version)
        for i in range(18):
            bit = (ver_bits >> i) & 1
            a = i // 3
            b = size - 11 + (i % 3)
            set_func(a, b, bit)
            set_func(b, a, bit)

    # Place data bits in upward/downward zigzag columns skipping column 6.
    bit_idx = 0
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
                    b = all_bits[bit_idx] if bit_idx < len(all_bits) else 0
                    base[r][c] = b
                    bit_idx += 1
        upward = not upward
        col -= 2

    best_grid: Optional[List[List[int]]] = None
    best_penalty = 1 << 30

    for mask in range(8):
        grid = [row[:] for row in base]
        for r in range(size):
            for c in range(size):
                if not is_func[r][c] and _mask_condition(mask, r, c):
                    grid[r][c] ^= 1

        fmt = _format_bits(mask)
        # Write 15 format bits (MSB at bit 14 -> around top-left finder & split copies).
        for i in range(6):
            bit = (fmt >> (14 - i)) & 1
            grid[8][i] = bit
            grid[size - 1 - i][8] = bit
        grid[8][7] = (fmt >> 8) & 1
        grid[size - 7][8] = (fmt >> 8) & 1
        grid[8][8] = (fmt >> 7) & 1
        grid[8][size - 8] = (fmt >> 7) & 1
        grid[7][8] = (fmt >> 6) & 1
        grid[8][size - 7] = (fmt >> 6) & 1
        for i in range(6):
            bit = (fmt >> (5 - i)) & 1
            grid[5 - i][8] = bit
            grid[8][size - 6 + i] = bit

        p = _penalty_score(grid)
        if p < best_penalty:
            best_penalty = p
            best_grid = grid

    assert best_grid is not None
    return tuple(tuple(row) for row in best_grid)


@functools.lru_cache(maxsize=32)
def _render_qr_image(text: str, size_px: int, quiet_modules: int = 2) -> Image.Image:
    matrix = encode_qr_matrix(text)
    modules = len(matrix)
    total_modules = modules + quiet_modules * 2
    cell = max(1, size_px // total_modules)
    actual_size = cell * total_modules
    ox = (size_px - actual_size) // 2
    oy = (size_px - actual_size) // 2

    qr_img = Image.new("RGB", (size_px, size_px), WHITE)
    qr_draw = ImageDraw.Draw(qr_img)
    for r, row in enumerate(matrix):
        for c, val in enumerate(row):
            if val:
                mx = ox + (c + quiet_modules) * cell
                my = oy + (r + quiet_modules) * cell
                qr_draw.rectangle((mx, my, mx + cell - 1, my + cell - 1), fill=BLACK)
    return qr_img


def draw_qr_code(
    draw: ImageDraw.ImageDraw,
    text: str,
    x: int,
    y: int,
    size_px: int,
    quiet_modules: int = 2,
) -> None:
    """Render a crisp QR code inside a white quiet-zone square."""
    target_img = getattr(draw, "_image", None)
    if isinstance(target_img, Image.Image):
        qr_img = _render_qr_image(text, size_px, quiet_modules)
        target_img.paste(qr_img, (x, y))
        return

    matrix = encode_qr_matrix(text)
    modules = len(matrix)
    total_modules = modules + quiet_modules * 2
    cell = max(1, size_px // total_modules)
    actual_size = cell * total_modules
    ox = x + (size_px - actual_size) // 2
    oy = y + (size_px - actual_size) // 2

    draw.rectangle((x, y, x + size_px, y + size_px), fill=WHITE)
    for r, row in enumerate(matrix):
        for c, val in enumerate(row):
            if val:
                mx = ox + (c + quiet_modules) * cell
                my = oy + (r + quiet_modules) * cell
                draw.rectangle((mx, my, mx + cell - 1, my + cell - 1), fill=BLACK)


# ---------------------------------------------------------------------------
# UI Primitives
# ---------------------------------------------------------------------------


@dataclass(frozen=True)
class Rect:
    x: int
    y: int
    w: int
    h: int

    def contains(self, px: int, py: int) -> bool:
        return self.x <= px < self.x + self.w and self.y <= py < self.y + self.h

    @property
    def box(self) -> Tuple[int, int, int, int]:
        return (self.x, self.y, self.x + self.w, self.y + self.h)

    @property
    def center(self) -> Tuple[int, int]:
        return (self.x + self.w // 2, self.y + self.h // 2)


@dataclass
class HitRegion:
    rect: Rect
    action: Callable[[], None]
    label: str = ""


def measure_text(draw: ImageDraw.ImageDraw, text: str, font) -> Tuple[int, int]:
    bbox = draw.textbbox((0, 0), text, font=font)
    return int(bbox[2] - bbox[0]), int(bbox[3] - bbox[1])


def draw_centered_text(
    draw: ImageDraw.ImageDraw,
    rect: Rect,
    text: str,
    font,
    color: Tuple[int, int, int] = TEXT_PRIMARY,
) -> None:
    tw, th = measure_text(draw, text, font)
    tx = rect.x + (rect.w - tw) // 2
    ty = rect.y + (rect.h - th) // 2 - 1
    draw.text((tx, ty), text, font=font, fill=color)


def draw_button(
    draw: ImageDraw.ImageDraw,
    rect: Rect,
    label: str,
    fonts: FontCache,
    font_size: int = 16,
    bg: Tuple[int, int, int] = BG_ELEVATED,
    fg: Tuple[int, int, int] = TEXT_PRIMARY,
    outline: Optional[Tuple[int, int, int]] = BORDER_SUBTLE,
    radius: int = 8,
) -> None:
    draw.rounded_rectangle(rect.box, radius=radius, fill=bg, outline=outline, width=1)
    draw_centered_text(draw, rect, label, fonts.get(font_size), color=fg)


def draw_badge(
    draw: ImageDraw.ImageDraw,
    x: int,
    y: int,
    text: str,
    fonts: FontCache,
    bg: Tuple[int, int, int] = BG_SURFACE,
    fg: Tuple[int, int, int] = ACCENT_CYAN,
    outline: Optional[Tuple[int, int, int]] = BORDER_SUBTLE,
    font_size: int = 13,
    pad_x: int = 8,
    height: int = 26,
) -> int:
    font = fonts.get(font_size)
    tw, _ = measure_text(draw, text, font)
    w = tw + pad_x * 2
    rect = Rect(x, y, w, height)
    draw.rounded_rectangle(rect.box, radius=6, fill=bg, outline=outline, width=1)
    draw_centered_text(draw, rect, text, font, color=fg)
    return w


_ORIG_TEXTBBOX = ImageDraw.ImageDraw.textbbox
_WRAP_SCRATCH_IMG = Image.new("RGB", (1, 1))
_WRAP_SCRATCH_DRAW = ImageDraw.Draw(_WRAP_SCRATCH_IMG)
_WRAP_SCRATCH_LOCK = threading.Lock()
_WRAP_FONTS: weakref.WeakValueDictionary[int, Any] = weakref.WeakValueDictionary()


def _wrap_text_binary(draw: ImageDraw.ImageDraw, text: str, font: Any, max_width: int) -> List[str]:
    """Wrap text per paragraph using binary search on line-break indices."""
    lines: List[str] = []
    for raw_line in text.splitlines() or [""]:
        if not raw_line:
            lines.append("")
            continue
        pos = 0
        n = len(raw_line)
        while pos < n:
            full_w, _ = measure_text(draw, raw_line[pos:], font)
            if full_w <= max_width or pos + 1 >= n:
                lines.append(raw_line[pos:])
                break
            lo = pos + 1
            hi = n - 1
            best = pos + 1
            while lo <= hi:
                mid = (lo + hi) // 2
                w, _ = measure_text(draw, raw_line[pos:mid], font)
                if w <= max_width:
                    best = mid
                    lo = mid + 1
                else:
                    hi = mid - 1
            lines.append(raw_line[pos:best])
            pos = best
    return lines


@functools.lru_cache(maxsize=256)
def _wrap_text_cached(text: str, font_id: int, max_width: int) -> Tuple[str, ...]:
    font = _WRAP_FONTS[font_id]
    with _WRAP_SCRATCH_LOCK:
        return tuple(_wrap_text_binary(_WRAP_SCRATCH_DRAW, text, font, max_width))


def _can_use_cached_wrap(draw: ImageDraw.ImageDraw, font: Any) -> bool:
    if not isinstance(font, (ImageFont.ImageFont, ImageFont.FreeTypeFont, ImageFont.TransposedFont)):
        return False
    if not isinstance(draw, ImageDraw.ImageDraw):
        return False
    # Bypass cache when tests patch textbbox on the class or instance.
    if getattr(type(draw), "textbbox", None) is not _ORIG_TEXTBBOX:
        return False
    if "textbbox" in getattr(draw, "__dict__", {}):
        return False
    return True


def wrap_text(draw: ImageDraw.ImageDraw, text: str, font, max_width: int) -> List[str]:
    """Wrap mixed Chinese/ASCII text to fit pixel width."""
    if _can_use_cached_wrap(draw, font):
        fid = id(font)
        if _WRAP_FONTS.get(fid) is not font:
            try:
                _WRAP_FONTS[fid] = font
                weakref.finalize(font, _wrap_text_cached.cache_clear)
            except TypeError:
                return _wrap_text_binary(draw, text, font, max_width)
        return list(_wrap_text_cached(text, fid, max_width))
    return _wrap_text_binary(draw, text, font, max_width)


def draw_top_bar(
    draw: ImageDraw.ImageDraw,
    fonts: FontCache,
    ip_text: str,
    mode: str,
    hid_backend: str,
    estop_active: bool,
    core_online: bool,
) -> Rect:
    """Render the persistent 48px top status bar and return the E-STOP button Rect."""
    draw.rectangle((0, 0, SCREEN_W, TOP_BAR_H), fill=BG_HEADER)
    draw.line((0, TOP_BAR_H - 1, SCREEN_W, TOP_BAR_H - 1), fill=BORDER_SUBTLE, width=1)

    x = 10
    dot_color = ACCENT_GREEN if core_online else ACCENT_AMBER
    draw.ellipse((x, 19, x + 10, 29), fill=dot_color)
    x += 16

    ip_w = draw_badge(
        draw,
        x,
        11,
        ip_text,
        fonts,
        bg=BG_SURFACE,
        fg=TEXT_PRIMARY,
        font_size=13,
    )
    x += ip_w + 6

    mode_label = "对话" if mode == "chat" else "远控"
    mode_bg = ACCENT_TEAL_DARK if mode == "chat" else (30, 64, 175)
    mode_fg = TEXT_PRIMARY
    mode_w = draw_badge(draw, x, 11, mode_label, fonts, bg=mode_bg, fg=mode_fg, font_size=13)
    x += mode_w + 6

    hid_label = f"HID:{hid_backend[:10]}"
    draw_badge(
        draw,
        x,
        11,
        hid_label,
        fonts,
        bg=BG_SURFACE,
        fg=ACCENT_CYAN,
        font_size=13,
    )

    estop_rect = Rect(SCREEN_W - 114, 7, 104, 34)
    estop_bg = DANGER_RED if not estop_active else DANGER_DARK
    estop_outline = WHITE if estop_active else (252, 165, 165)
    estop_text = "恢复运行" if estop_active else "急停 STOP"
    draw_button(
        draw,
        estop_rect,
        estop_text,
        fonts,
        font_size=14,
        bg=estop_bg,
        fg=WHITE,
        outline=estop_outline,
        radius=8,
    )
    return estop_rect


def draw_bottom_tabs(
    draw: ImageDraw.ImageDraw,
    fonts: FontCache,
    active_tab: int,
    tabs: Sequence[str],
) -> List[Rect]:
    """Render the 52px bottom tab navigation bar and return tab Rects."""
    y = SCREEN_H - BOTTOM_BAR_H
    draw.rectangle((0, y, SCREEN_W, SCREEN_H), fill=BG_HEADER)
    draw.line((0, y, SCREEN_W, y), fill=BORDER_SUBTLE, width=1)

    rects: List[Rect] = []
    tab_w = SCREEN_W // len(tabs)
    for idx, label in enumerate(tabs):
        rx = idx * tab_w
        rw = tab_w if idx < len(tabs) - 1 else SCREEN_W - rx
        rect = Rect(rx + 4, y + 6, rw - 8, BOTTOM_BAR_H - 12)
        is_active = idx == active_tab
        draw_button(
            draw,
            rect,
            label,
            fonts,
            font_size=15,
            bg=ACCENT_TEAL_DARK if is_active else BG_SURFACE,
            fg=WHITE if is_active else TEXT_SECONDARY,
            outline=ACCENT_TEAL if is_active else BORDER_SUBTLE,
            radius=8,
        )
        rects.append(rect)
    return rects


def draw_permission_modal(
    draw: ImageDraw.ImageDraw,
    fonts: FontCache,
    tool_name: str,
    summary: str,
) -> Tuple[Rect, Rect]:
    """Render global permission approval overlay and return (allow_rect, deny_rect)."""
    # Dim outer border area visually via crisp elevated card.
    card = Rect(56, 86, SCREEN_W - 112, 308)
    draw.rounded_rectangle(
        (card.x - 4, card.y - 4, card.x + card.w + 4, card.y + card.h + 4),
        radius=16,
        fill=BG_PRIMARY,
        outline=ACCENT_AMBER,
        width=2,
    )
    draw.rounded_rectangle(card.box, radius=14, fill=BG_SURFACE, outline=ACCENT_AMBER, width=2)

    header = Rect(card.x, card.y, card.w, 46)
    draw.rounded_rectangle(header.box, radius=12, fill=(120, 53, 15))
    draw.text((card.x + 18, card.y + 12), "安全确认请求", font=fonts.get(18), fill=WHITE)

    draw.text(
        (card.x + 18, card.y + 60),
        f"工具: {tool_name}",
        font=fonts.get(16),
        fill=ACCENT_CYAN,
    )

    body_font = fonts.get(15)
    lines = wrap_text(draw, summary or "请求执行高风险操作", body_font, card.w - 36)[:5]
    ty = card.y + 92
    for line in lines:
        draw.text((card.x + 18, ty), line, font=body_font, fill=TEXT_PRIMARY)
        ty += 24

    btn_y = card.y + card.h - 68
    btn_w = (card.w - 54) // 2
    deny_rect = Rect(card.x + 18, btn_y, btn_w, 48)
    allow_rect = Rect(card.x + 36 + btn_w, btn_y, btn_w, 48)

    draw_button(draw, deny_rect, "拒绝", fonts, font_size=18, bg=DANGER_RED, fg=WHITE, outline=WHITE)
    draw_button(draw, allow_rect, "允许", fonts, font_size=18, bg=ACCENT_GREEN, fg=BLACK, outline=WHITE)
    return allow_rect, deny_rect
