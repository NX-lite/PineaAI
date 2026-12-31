package gfx

import (
	"image"
	"image/color"
)

type qrVersionSpec struct {
	version    int
	size       int
	dataCW     int
	ecPerBlock int
	g1Blocks   int
	g1DataCW   int
	g2Blocks   int
	g2DataCW   int
	remBits    int
	align      []int
}

var qrVersions = []qrVersionSpec{
	{1, 21, 19, 7, 1, 19, 0, 0, 0, nil},
	{2, 25, 34, 10, 1, 34, 0, 0, 7, []int{6, 18}},
	{3, 29, 55, 15, 1, 55, 0, 0, 7, []int{6, 22}},
	{4, 33, 80, 20, 1, 80, 0, 0, 7, []int{6, 26}},
	{5, 37, 108, 26, 1, 108, 0, 0, 7, []int{6, 30}},
	{6, 41, 136, 18, 2, 68, 0, 0, 7, []int{6, 34}},
	{7, 45, 156, 20, 2, 78, 0, 0, 0, []int{6, 22, 38}},
	{8, 49, 194, 24, 2, 97, 0, 0, 0, []int{6, 24, 42}},
	{9, 53, 232, 30, 2, 116, 0, 0, 0, []int{6, 26, 46}},
	{10, 57, 274, 18, 2, 68, 2, 69, 0, []int{6, 28, 50}},
}

var (
	gfExp [512]int
	gfLog [256]int
)

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		gfExp[i] = x
		gfLog[x] = i
		x <<= 1
		if x&0x100 != 0 {
			x ^= 0x11d
		}
	}
	for i := 255; i < 512; i++ {
		gfExp[i] = gfExp[i-255]
	}
}

func gfMul(a, b int) int {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[gfLog[a]+gfLog[b]]
}

func rsEncode(data []byte, ecLen int) []byte {
	gen := []int{1}
	for i := 0; i < ecLen; i++ {
		root := gfExp[i]
		nxt := make([]int, len(gen)+1)
		for j, c := range gen {
			nxt[j] ^= c
			nxt[j+1] ^= gfMul(c, root)
		}
		gen = nxt
	}
	buf := make([]int, len(data)+ecLen)
	for i, b := range data {
		buf[i] = int(b)
	}
	for i := 0; i < len(data); i++ {
		coef := buf[i]
		if coef != 0 {
			for j := 1; j < len(gen); j++ {
				buf[i+j] ^= gfMul(gen[j], coef)
			}
		}
	}
	out := make([]byte, ecLen)
	for i := 0; i < ecLen; i++ {
		out[i] = byte(buf[len(data)+i])
	}
	return out
}

// EncodeQR encodes a string into a QR Model 2 boolean matrix (EC Level L, Versions 1..10).
func EncodeQR(text string) ([][]bool, bool) {
	payload := []byte(text)
	var chosen *qrVersionSpec
	for i := range qrVersions {
		spec := &qrVersions[i]
		countBits := 8
		if spec.version >= 10 {
			countBits = 16
		}
		if 4+countBits+len(payload)*8 <= spec.dataCW*8 {
			chosen = spec
			break
		}
	}
	if chosen == nil {
		return nil, false
	}

	var bits []int
	appendBits := func(val, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, (val>>i)&1)
		}
	}
	countBits := 8
	if chosen.version >= 10 {
		countBits = 16
	}
	appendBits(0b0100, 4) // Byte mode
	appendBits(len(payload), countBits)
	for _, b := range payload {
		appendBits(int(b), 8)
	}
	maxBits := chosen.dataCW * 8
	term := minInt(4, maxBits-len(bits))
	appendBits(0, term)
	for len(bits)%8 != 0 {
		bits = append(bits, 0)
	}
	codewords := make([]byte, 0, chosen.dataCW)
	for i := 0; i < len(bits); i += 8 {
		v := 0
		for j := 0; j < 8; j++ {
			v = (v << 1) | bits[i+j]
		}
		codewords = append(codewords, byte(v))
	}
	padToggle := false
	for len(codewords) < chosen.dataCW {
		if !padToggle {
			codewords = append(codewords, 0xEC)
		} else {
			codewords = append(codewords, 0x11)
		}
		padToggle = !padToggle
	}

	// Split blocks and compute RS
	var dataBlocks [][]byte
	var ecBlocks [][]byte
	pos := 0
	for i := 0; i < chosen.g1Blocks; i++ {
		blk := codewords[pos : pos+chosen.g1DataCW]
		pos += chosen.g1DataCW
		dataBlocks = append(dataBlocks, blk)
		ecBlocks = append(ecBlocks, rsEncode(blk, chosen.ecPerBlock))
	}
	for i := 0; i < chosen.g2Blocks; i++ {
		blk := codewords[pos : pos+chosen.g2DataCW]
		pos += chosen.g2DataCW
		dataBlocks = append(dataBlocks, blk)
		ecBlocks = append(ecBlocks, rsEncode(blk, chosen.ecPerBlock))
	}

	var stream []int
	maxD := maxInt(chosen.g1DataCW, chosen.g2DataCW)
	for col := 0; col < maxD; col++ {
		for _, blk := range dataBlocks {
			if col < len(blk) {
				for b := 7; b >= 0; b-- {
					stream = append(stream, (int(blk[col])>>b)&1)
				}
			}
		}
	}
	for col := 0; col < chosen.ecPerBlock; col++ {
		for _, ec := range ecBlocks {
			for b := 7; b >= 0; b-- {
				stream = append(stream, (int(ec[col])>>b)&1)
			}
		}
	}
	for i := 0; i < chosen.remBits; i++ {
		stream = append(stream, 0)
	}

	sz := chosen.size
	grid := make([][]bool, sz)
	reserved := make([][]bool, sz)
	for y := 0; y < sz; y++ {
		grid[y] = make([]bool, sz)
		reserved[y] = make([]bool, sz)
	}

	placeFinder := func(ox, oy int) {
		for dy := -1; dy <= 7; dy++ {
			for dx := -1; dx <= 7; dx++ {
				x, y := ox+dx, oy+dy
				if x < 0 || x >= sz || y < 0 || y >= sz {
					continue
				}
				reserved[y][x] = true
				if dx == -1 || dx == 7 || dy == -1 || dy == 7 {
					grid[y][x] = false
				} else if dx == 0 || dx == 6 || dy == 0 || dy == 6 || (dx >= 2 && dx <= 4 && dy >= 2 && dy <= 4) {
					grid[y][x] = true
				}
			}
		}
	}
	placeFinder(0, 0)
	placeFinder(sz-7, 0)
	placeFinder(0, sz-7)

	for i := 8; i < sz-8; i++ {
		v := (i % 2) == 0
		grid[6][i] = v
		reserved[6][i] = true
		grid[i][6] = v
		reserved[i][6] = true
	}
	grid[sz-8][8] = true
	reserved[sz-8][8] = true

	// Reserve format info
	for i := 0; i < 9; i++ {
		if i != 6 {
			reserved[8][i] = true
			reserved[i][8] = true
		}
	}
	for i := 0; i < 8; i++ {
		reserved[8][sz-1-i] = true
	}
	for i := 0; i < 7; i++ {
		reserved[sz-1-i][8] = true
	}

	// Alignment patterns
	for _, ay := range chosen.align {
		for _, ax := range chosen.align {
			if (ax == 6 && ay == 6) || (ax == 6 && ay == sz-7) || (ax == sz-7 && ay == 6) {
				continue
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					reserved[ay+dy][ax+dx] = true
					adx, ady := dx, dy
					if adx < 0 {
						adx = -adx
					}
					adyAbs := ady
					if adyAbs < 0 {
						adyAbs = -adyAbs
					}
					d := adx
					if adyAbs > d {
						d = adyAbs
					}
					grid[ay+dy][ax+dx] = (d == 0 || d == 2)
				}
			}
		}
	}

	// Version info (>= 7)
	if chosen.version >= 7 {
		vbits := qrVersionBits(chosen.version)
		for i := 0; i < 18; i++ {
			b := ((vbits >> i) & 1) != 0
			r := i / 3
			c := sz - 11 + (i % 3)
			grid[r][c] = b
			reserved[r][c] = true
			grid[c][r] = b
			reserved[c][r] = true
		}
	}

	// Place data bits in zig-zag
	bitIdx := 0
	upward := true
	for right := sz - 1; right > 0; right -= 2 {
		if right == 6 {
			right--
		}
		for step := 0; step < sz; step++ {
			y := step
			if upward {
				y = sz - 1 - step
			}
			for dx := 0; dx < 2; dx++ {
				x := right - dx
				if reserved[y][x] {
					continue
				}
				if bitIdx < len(stream) {
					grid[y][x] = stream[bitIdx] == 1
					bitIdx++
				}
			}
		}
		upward = !upward
	}

	// Pick best mask (0..7)
	bestMask := 0
	bestPen := 1 << 30
	for m := 0; m < 8; m++ {
		cand := applyQRMask(grid, reserved, m)
		writeQRFormat(cand, m)
		p := scoreQRPenalty(cand)
		if p < bestPen {
			bestPen = p
			bestMask = m
		}
	}
	final := applyQRMask(grid, reserved, bestMask)
	writeQRFormat(final, bestMask)
	return final, true
}

func qrVersionBits(ver int) int {
	rem := ver << 12
	poly := 0x1F25
	for bit := 17; bit >= 12; bit-- {
		if rem&(1<<bit) != 0 {
			rem ^= poly << (bit - 12)
		}
	}
	return (ver << 12) | rem
}

func qrFormatBits(mask int) int {
	data := (0b01 << 3) | mask
	rem := data << 10
	poly := 0x537
	for bit := 14; bit >= 10; bit-- {
		if rem&(1<<bit) != 0 {
			rem ^= poly << (bit - 10)
		}
	}
	return ((data << 10) | rem) ^ 0x5412
}

func applyQRMask(grid, reserved [][]bool, mask int) [][]bool {
	sz := len(grid)
	out := make([][]bool, sz)
	for y := 0; y < sz; y++ {
		out[y] = make([]bool, sz)
		for x := 0; x < sz; x++ {
			v := grid[y][x]
			if !reserved[y][x] {
				inv := false
				switch mask {
				case 0:
					inv = (x+y)%2 == 0
				case 1:
					inv = y%2 == 0
				case 2:
					inv = x%3 == 0
				case 3:
					inv = (x+y)%3 == 0
				case 4:
					inv = ((y/2)+(x/3))%2 == 0
				case 5:
					inv = ((x*y)%2+(x*y)%3) == 0
				case 6:
					inv = (((x*y)%2)+(x*y)%3)%2 == 0
				case 7:
					inv = (((x+y)%2)+(x*y)%3)%2 == 0
				}
				if inv {
					v = !v
				}
			}
			out[y][x] = v
		}
	}
	return out
}

func writeQRFormat(grid [][]bool, mask int) {
	sz := len(grid)
	fb := qrFormatBits(mask)
	for i := 0; i < 6; i++ {
		v := ((fb >> i) & 1) != 0
		grid[8][i] = v
		grid[sz-1-i][8] = v
	}
	grid[8][7] = ((fb >> 6) & 1) != 0
	grid[sz-7][8] = ((fb >> 6) & 1) != 0
	grid[8][8] = ((fb >> 7) & 1) != 0
	grid[8][sz-8] = ((fb >> 7) & 1) != 0
	grid[7][8] = ((fb >> 8) & 1) != 0
	grid[8][sz-7] = ((fb >> 8) & 1) != 0
	for i := 9; i < 15; i++ {
		v := ((fb >> i) & 1) != 0
		grid[14-i][8] = v
		grid[8][sz-15+i] = v
	}
}

func scoreQRPenalty(g [][]bool) int {
	sz := len(g)
	pen := 0
	for y := 0; y < sz; y++ {
		run := 1
		for x := 1; x < sz; x++ {
			if g[y][x] == g[y][x-1] {
				run++
				if run == 5 {
					pen += 3
				} else if run > 5 {
					pen++
				}
			} else {
				run = 1
			}
		}
	}
	for x := 0; x < sz; x++ {
		run := 1
		for y := 1; y < sz; y++ {
			if g[y][x] == g[y-1][x] {
				run++
				if run == 5 {
					pen += 3
				} else if run > 5 {
					pen++
				}
			} else {
				run = 1
			}
		}
	}
	return pen
}

// DrawQRCode draws a quiet-zone padded QR code centered inside rect.
func DrawQRCode(dst *image.RGBA, rect image.Rectangle, data string) bool {
	matrix, ok := EncodeQR(data)
	if !ok || dst == nil {
		return false
	}
	n := len(matrix)
	quiet := 2
	total := n + quiet*2
	side := minInt(rect.Dx(), rect.Dy())
	cell := side / total
	if cell < 2 {
		return false
	}
	qrSize := cell * total
	ox := rect.Min.X + (rect.Dx()-qrSize)/2
	oy := rect.Min.Y + (rect.Dy()-qrSize)/2

	FillRect(dst, image.Rect(ox, oy, ox+qrSize, oy+qrSize), color.RGBA{255, 255, 255, 255})
	black := color.RGBA{0, 0, 0, 255}
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			if matrix[y][x] {
				cx := ox + (x+quiet)*cell
				cy := oy + (y+quiet)*cell
				FillRect(dst, image.Rect(cx, cy, cx+cell, cy+cell), black)
			}
		}
	}
	return true
}
