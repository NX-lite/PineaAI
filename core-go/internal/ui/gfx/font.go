package gfx

import (
	"container/list"
	"image"
	"image/color"
	"os"
	"strings"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

var fontCandidates = []string{
	"/maixapp/share/font/SourceHanSansCN-Regular.otf",
	"/maixapp/share/font/sans.ttf",
	"/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc",
	"/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
	`C:\Windows\Fonts\msyh.ttc`,
	`C:\Windows\Fonts\simhei.ttf`,
	`C:\Windows\Fonts\arial.ttf`,
}

const maxCachedGlyphs = 768

type glyphKey struct {
	size int
	ch   rune
}

type cachedGlyph struct {
	key     glyphKey
	alpha   []byte
	w, h    int
	offX    int
	offY    int
	advance int
}

type sizeMetrics struct {
	ascent    int
	descent   int
	lineH     int
	inkTop    int
	inkBottom int
	inkHeight int
}

// FontCache rasterizes and caches font glyphs with bounded LRU memory and read-only mmap storage.
type FontCache struct {
	mu       sync.Mutex
	fontPath string
	sfntFont *opentype.Font
	unmap    func()
	faces    map[int]font.Face
	metrics  map[int]sizeMetrics
	lru      *list.List
	entries  map[glyphKey]*list.Element
	scratch  *image.Alpha
}

func NewFontCache(explicitPath string) *FontCache {
	fc := &FontCache{
		faces:   make(map[int]font.Face),
		metrics: make(map[int]sizeMetrics),
		lru:     list.New(),
		entries: make(map[glyphKey]*list.Element),
		scratch: image.NewAlpha(image.Rect(0, 0, 72, 72)),
	}
	path := detectFontPath(explicitPath)
	if path != "" {
		if data, unmap, err := mmapReadOnlyFile(path); err == nil {
			parsed, pErr := parseOTFOrCollection(data)
			if pErr == nil {
				fc.fontPath = path
				fc.sfntFont = parsed
				fc.unmap = unmap
			} else {
				unmap()
			}
		}
	}
	return fc
}

func parseOTFOrCollection(data []byte) (*opentype.Font, error) {
	if f, err := opentype.Parse(data); err == nil {
		return f, nil
	}
	col, err := opentype.ParseCollection(data)
	if err != nil {
		return nil, err
	}
	return col.Font(0)
}

func detectFontPath(explicit string) string {
	candidates := make([]string, 0, len(fontCandidates)+2)
	if s := strings.TrimSpace(explicit); s != "" {
		candidates = append(candidates, s)
	}
	if env := strings.TrimSpace(os.Getenv("PINEA_FONT_PATH")); env != "" {
		candidates = append(candidates, env)
	}
	candidates = append(candidates, fontCandidates...)
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

func (f *FontCache) FontPath() string { return f.fontPath }

func (f *FontCache) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, face := range f.faces {
		_ = face.Close()
	}
	f.faces = nil
	f.metrics = nil
	f.entries = nil
	if f.unmap != nil {
		f.unmap()
		f.unmap = nil
	}
}

func (f *FontCache) faceLocked(size int) font.Face {
	if size < 8 {
		size = 8
	}
	if fc, ok := f.faces[size]; ok {
		return fc
	}
	if f.sfntFont != nil {
		face, err := opentype.NewFace(f.sfntFont, &opentype.FaceOptions{
			Size:    float64(size),
			DPI:     72,
			Hinting: font.HintingFull,
		})
		if err == nil {
			f.faces[size] = face
			return face
		}
	}
	return basicfont.Face7x13
}

func (f *FontCache) glyphLocked(size int, ch rune) *cachedGlyph {
	if size < 8 {
		size = 8
	}
	key := glyphKey{size: size, ch: ch}
	if elem, ok := f.entries[key]; ok {
		f.lru.MoveToFront(elem)
		return elem.Value.(*cachedGlyph)
	}

	face := f.faceLocked(size)
	dr, mask, maskp, adv, ok := face.Glyph(fixed.P(0, 0), ch)
	g := &cachedGlyph{
		key:     key,
		advance: adv.Ceil(),
	}
	if g.advance <= 0 {
		g.advance = maxInt(4, size/2)
	}
	if ok && !dr.Empty() && mask != nil {
		w := dr.Dx()
		h := dr.Dy()
		alpha := make([]byte, w*h)
		for row := 0; row < h; row++ {
			for col := 0; col < w; col++ {
				_, _, _, a := mask.At(maskp.X+col, maskp.Y+row).RGBA()
				alpha[row*w+col] = byte(a >> 8)
			}
		}
		g.alpha = alpha
		g.w = w
		g.h = h
		g.offX = dr.Min.X
		g.offY = dr.Min.Y
	}

	elem := f.lru.PushFront(g)
	f.entries[key] = elem
	for f.lru.Len() > maxCachedGlyphs {
		tail := f.lru.Back()
		if tail == nil {
			break
		}
		f.lru.Remove(tail)
		old := tail.Value.(*cachedGlyph)
		delete(f.entries, old.key)
	}
	return g
}

type TextAlign int

const (
	AlignLeft TextAlign = iota
	AlignCenter
	AlignRight
)

func (f *FontCache) metricsLocked(size int) sizeMetrics {
	if size < 8 {
		size = 8
	}
	if m, ok := f.metrics[size]; ok {
		return m
	}
	face := f.faceLocked(size)
	fm := face.Metrics()
	ascent := fm.Ascent.Ceil()
	if ascent <= 0 {
		ascent = size * 4 / 5
	}
	descent := fm.Descent.Ceil()
	if descent < 0 {
		descent = size / 5
	}
	lineH := ascent + descent
	if lineH < size {
		lineH = size
	}

	inkTop := 0
	inkBottom := 0
	hasInk := false
	for _, sample := range []rune{'国', '中', 'A', 'M', 'g', 'y', '0'} {
		g := f.glyphLocked(size, sample)
		if g.h <= 0 {
			continue
		}
		top := g.offY
		bot := g.offY + g.h
		if !hasInk || top < inkTop {
			inkTop = top
		}
		if !hasInk || bot > inkBottom {
			inkBottom = bot
		}
		hasInk = true
	}
	if !hasInk || inkBottom <= inkTop {
		inkTop = -(size * 4 / 5)
		inkBottom = size / 5
	}
	sm := sizeMetrics{
		ascent:    ascent,
		descent:   descent,
		lineH:     lineH,
		inkTop:    inkTop,
		inkBottom: inkBottom,
		inkHeight: maxInt(8, inkBottom-inkTop),
	}
	if f.metrics == nil {
		f.metrics = make(map[int]sizeMetrics)
	}
	f.metrics[size] = sm
	return sm
}

func (f *FontCache) LineHeight(size int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.metricsLocked(size).inkHeight
}

func (f *FontCache) LineStep(size, extraGap int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.metricsLocked(size)
	if extraGap <= 0 {
		extraGap = maxInt(5, size/3)
	}
	return m.inkHeight + extraGap
}

func (f *FontCache) measureTextLocked(text string, size int) int {
	w := 0
	for _, r := range text {
		if r == '\n' {
			continue
		}
		w += f.glyphLocked(size, r).advance
	}
	return w
}

func (f *FontCache) MeasureText(text string, size int) (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.metricsLocked(size)
	if text == "" {
		return 0, m.inkHeight
	}
	return f.measureTextLocked(text, size), m.inkHeight
}

func (f *FontCache) DrawText(dst *image.RGBA, x, y int, text string, size int, col color.RGBA) int {
	if dst == nil || text == "" {
		return x
	}
	return f.DrawTextClipped(dst, dst.Bounds(), x, y, text, size, col)
}

// DrawTextClipped renders text with y as the visual top of ink, clipping every pixel strictly to clip.
func (f *FontCache) DrawTextClipped(dst *image.RGBA, clip image.Rectangle, x, y int, text string, size int, col color.RGBA) int {
	if dst == nil || text == "" {
		return x
	}
	bounds := clip.Intersect(dst.Bounds())
	if bounds.Empty() {
		return x
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.metricsLocked(size)
	baseline := y - m.inkTop
	penX := x
	for _, r := range text {
		if r == '\n' {
			continue
		}
		g := f.glyphLocked(size, r)
		if g.w > 0 && g.h > 0 && len(g.alpha) > 0 {
			gx0 := penX + g.offX
			gy0 := baseline + g.offY
			for row := 0; row < g.h; row++ {
				py := gy0 + row
				if py < bounds.Min.Y || py >= bounds.Max.Y {
					continue
				}
				dRow := (py - dst.Rect.Min.Y) * dst.Stride
				aRow := row * g.w
				for cx := 0; cx < g.w; cx++ {
					px := gx0 + cx
					if px < bounds.Min.X || px >= bounds.Max.X {
						continue
					}
					a := uint32(g.alpha[aRow+cx]) * uint32(col.A) / 255
					if a == 0 {
						continue
					}
					di := dRow + (px-dst.Rect.Min.X)*4
					if a == 255 {
						dst.Pix[di+0] = col.R
						dst.Pix[di+1] = col.G
						dst.Pix[di+2] = col.B
						dst.Pix[di+3] = 255
					} else {
						inv := 255 - a
						dst.Pix[di+0] = byte((uint32(col.R)*a + uint32(dst.Pix[di+0])*inv) / 255)
						dst.Pix[di+1] = byte((uint32(col.G)*a + uint32(dst.Pix[di+1])*inv) / 255)
						dst.Pix[di+2] = byte((uint32(col.B)*a + uint32(dst.Pix[di+2])*inv) / 255)
						dst.Pix[di+3] = 255
					}
				}
			}
		}
		penX += g.advance
	}
	return penX
}

// DrawSingleLineClipped truncates text to rect width with "…", optically centers vertically, and clips pixels to rect.
func (f *FontCache) DrawSingleLineClipped(dst *image.RGBA, rect image.Rectangle, text string, size int, col color.RGBA, align TextAlign) {
	if dst == nil || text == "" || rect.Empty() {
		return
	}
	clean := strings.ReplaceAll(strings.ReplaceAll(text, "\r", " "), "\n", " ")
	fitted := f.TruncateText(clean, size, rect.Dx())
	if fitted == "" {
		return
	}
	f.mu.Lock()
	m := f.metricsLocked(size)
	tw := f.measureTextLocked(fitted, size)
	f.mu.Unlock()

	ty := rect.Min.Y + (rect.Dy()-m.inkHeight)/2
	tx := rect.Min.X
	switch align {
	case AlignCenter:
		tx = rect.Min.X + (rect.Dx()-tw)/2
		if tx < rect.Min.X {
			tx = rect.Min.X
		}
	case AlignRight:
		tx = rect.Max.X - tw
		if tx < rect.Min.X {
			tx = rect.Min.X
		}
	}
	f.DrawTextClipped(dst, rect, tx, ty, fitted, size, col)
}

func (f *FontCache) DrawCenteredText(dst *image.RGBA, rect image.Rectangle, text string, size int, col color.RGBA) {
	f.DrawSingleLineClipped(dst, rect, text, size, col, AlignCenter)
}

func (f *FontCache) TruncateText(text string, size, maxWidth int) string {
	if maxWidth <= 0 || text == "" {
		return ""
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.measureTextLocked(text, size) <= maxWidth {
		return text
	}
	return f.fitWithEllipsisLocked(text, size, maxWidth)
}

// TruncateTailText trims from the left ("…" + tail) so trailing typed characters and cursors stay visible.
func (f *FontCache) TruncateTailText(text string, size, maxWidth int) string {
	if maxWidth <= 0 || text == "" {
		return ""
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.measureTextLocked(text, size) <= maxWidth {
		return text
	}
	ell := "…"
	ellW := f.measureTextLocked(ell, size)
	if ellW >= maxWidth {
		return ""
	}
	target := maxWidth - ellW
	runes := []rune(text)
	cur := 0
	start := len(runes)
	for i := len(runes) - 1; i >= 0; i-- {
		adv := f.glyphLocked(size, runes[i]).advance
		if cur+adv > target {
			break
		}
		cur += adv
		start = i
	}
	return ell + string(runes[start:])
}

func (f *FontCache) fitWithEllipsisLocked(text string, size, maxWidth int) string {
	ell := "…"
	ellW := f.measureTextLocked(ell, size)
	if ellW > maxWidth {
		return ""
	}
	target := maxWidth - ellW
	runes := []rune(text)
	cur := 0
	cut := 0
	for i, r := range runes {
		adv := f.glyphLocked(size, r).advance
		if cur+adv > target {
			break
		}
		cur += adv
		cut = i + 1
	}
	if cut == 0 {
		return ell
	}
	return string(runes[:cut]) + ell
}

// WrapText wraps text strictly within maxWidth and returns up to maxLines (0 = unlimited).
func (f *FontCache) WrapText(text string, size, maxWidth int, maxLines int) []string {
	lines, _ := f.WrapTextInfo(text, size, maxWidth, maxLines)
	return lines
}

// WrapTextInfo wraps text strictly within maxWidth and reports whether lines were truncated by maxLines.
func (f *FontCache) WrapTextInfo(text string, size, maxWidth int, maxLines int) ([]string, bool) {
	if strings.TrimSpace(text) == "" || maxWidth <= 0 {
		return nil, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	rawLines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var lines []string
	pushLine := func(s string, hasMoreAfter bool) bool {
		lines = append(lines, s)
		if maxLines > 0 && len(lines) >= maxLines && hasMoreAfter {
			lines[maxLines-1] = f.fitWithEllipsisLocked(lines[maxLines-1]+" ", size, maxWidth)
			return true
		}
		return false
	}

	for rIdx, rawLine := range rawLines {
		moreRawLines := rIdx < len(rawLines)-1
		if rawLine == "" {
			if pushLine("", moreRawLines) {
				return lines, true
			}
			continue
		}
		runes := []rune(rawLine)
		var buf []rune
		curW := 0
		for _, r := range runes {
			adv := f.glyphLocked(size, r).advance
			if len(buf) > 0 && curW+adv > maxWidth {
				if pushLine(string(buf), true) {
					return lines, true
				}
				buf = []rune{r}
				curW = adv
			} else {
				buf = append(buf, r)
				curW += adv
			}
		}
		if len(buf) > 0 {
			if pushLine(string(buf), moreRawLines) {
				return lines, true
			}
		}
	}
	return lines, false
}

// DrawWrappedText wraps and draws text strictly clipped inside rect, returning (drawn, totalLines, truncated).
func (f *FontCache) DrawWrappedText(dst *image.RGBA, rect image.Rectangle, text string, size int, col color.RGBA, lineGap, maxLines int) (int, int, bool) {
	if dst == nil || rect.Empty() || strings.TrimSpace(text) == "" {
		return 0, 0, false
	}
	step := f.LineStep(size, lineGap)
	lh := f.LineHeight(size)
	if maxLines <= 0 {
		if rect.Dy() < lh {
			maxLines = 1
		} else {
			maxLines = 1 + (rect.Dy()-lh)/maxInt(1, step)
		}
	}
	lines, truncated := f.WrapTextInfo(text, size, rect.Dx(), maxLines)
	drawn := 0
	for i, line := range lines {
		ty := rect.Min.Y + i*step
		if ty >= rect.Max.Y {
			break
		}
		f.DrawTextClipped(dst, rect, rect.Min.X, ty, line, size, col)
		drawn++
	}
	return drawn, len(lines), truncated
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
