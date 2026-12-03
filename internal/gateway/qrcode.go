package gateway

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"strings"
	"sync"
)

// ISO/IEC 18004 Byte-mode QR Code encoder (Versions 1..10, EC Level L, up to 271 bytes).
// Zero external dependencies; outputs crisp vector SVG safe for strict CSP.

type qrSpec struct {
	ver        int
	totalData  int
	ecPerBlock int
	blocks1    int
	data1      int
	blocks2    int
	data2      int
	align      []int
}

var qrSpecsL = []qrSpec{
	{},
	{1, 19, 7, 1, 19, 0, 0, nil},
	{2, 34, 10, 1, 34, 0, 0, []int{6, 18}},
	{3, 55, 15, 1, 55, 0, 0, []int{6, 22}},
	{4, 80, 20, 1, 80, 0, 0, []int{6, 26}},
	{5, 108, 26, 1, 108, 0, 0, []int{6, 30}},
	{6, 136, 18, 2, 68, 0, 0, []int{6, 34}},
	{7, 156, 20, 2, 78, 0, 0, []int{6, 22, 38}},
	{8, 194, 24, 2, 97, 0, 0, []int{6, 24, 42}},
	{9, 232, 30, 2, 116, 0, 0, []int{6, 26, 46}},
	{10, 274, 18, 2, 68, 2, 69, []int{6, 28, 50}},
}

var (
	gfExp  [512]byte
	gfLog  [256]byte
	gfOnce sync.Once
)

func initGF() {
	gfOnce.Do(func() {
		x := 1
		for i := 0; i < 255; i++ {
			gfExp[i] = byte(x)
			gfLog[x] = byte(i)
			x <<= 1
			if x&0x100 != 0 {
				x ^= 0x11d
			}
		}
		for i := 255; i < 512; i++ {
			gfExp[i] = gfExp[i-255]
		}
	})
}

func gfMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[int(gfLog[a])+int(gfLog[b])]
}

func rsEncode(data []byte, ecLen int) []byte {
	initGF()
	gen := []byte{1}
	for i := 0; i < ecLen; i++ {
		next := make([]byte, len(gen)+1)
		factor := gfExp[i]
		for j, v := range gen {
			next[j] ^= v
			next[j+1] ^= gfMul(v, factor)
		}
		gen = next
	}
	rem := make([]byte, ecLen)
	for _, b := range data {
		lead := b ^ rem[0]
		copy(rem, rem[1:])
		rem[ecLen-1] = 0
		if lead != 0 {
			for j := 0; j < ecLen; j++ {
				rem[j] ^= gfMul(gen[j+1], lead)
			}
		}
	}
	return rem
}

// EncodeQRMatrix encodes raw UTF-8/ASCII text into a boolean QR matrix (true = dark module).
func EncodeQRMatrix(text string) ([][]bool, error) {
	payload := []byte(text)
	if len(payload) == 0 {
		return nil, errors.New("empty QR payload")
	}
	var sp qrSpec
	for v := 1; v <= 10; v++ {
		countBits := 8
		if v >= 10 {
			countBits = 16
		}
		neededBits := 4 + countBits + len(payload)*8
		if (neededBits+7)/8 <= qrSpecsL[v].totalData {
			sp = qrSpecsL[v]
			break
		}
	}
	if sp.ver == 0 {
		return nil, errors.New("QR payload exceeds version 10 capacity")
	}

	var bits []byte
	appendBits := func(val, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, byte((val>>i)&1))
		}
	}
	appendBits(0b0100, 4) // Byte mode
	if sp.ver >= 10 {
		appendBits(len(payload), 16)
	} else {
		appendBits(len(payload), 8)
	}
	for _, b := range payload {
		appendBits(int(b), 8)
	}
	maxBits := sp.totalData * 8
	for i := 0; i < 4 && len(bits) < maxBits; i++ {
		bits = append(bits, 0)
	}
	for len(bits)%8 != 0 {
		bits = append(bits, 0)
	}
	dataWords := make([]byte, len(bits)/8)
	for i := range dataWords {
		var w byte
		for j := 0; j < 8; j++ {
			w = (w << 1) | bits[i*8+j]
		}
		dataWords[i] = w
	}
	padBytes := [2]byte{0xEC, 0x11}
	for pIdx := 0; len(dataWords) < sp.totalData; pIdx++ {
		dataWords = append(dataWords, padBytes[pIdx&1])
	}

	var dataBlocks, ecBlocks [][]byte
	off := 0
	for i := 0; i < sp.blocks1; i++ {
		blk := dataWords[off : off+sp.data1]
		off += sp.data1
		dataBlocks = append(dataBlocks, blk)
		ecBlocks = append(ecBlocks, rsEncode(blk, sp.ecPerBlock))
	}
	for i := 0; i < sp.blocks2; i++ {
		blk := dataWords[off : off+sp.data2]
		off += sp.data2
		dataBlocks = append(dataBlocks, blk)
		ecBlocks = append(ecBlocks, rsEncode(blk, sp.ecPerBlock))
	}

	var finalWords []byte
	maxD := sp.data1
	if sp.data2 > maxD {
		maxD = sp.data2
	}
	for col := 0; col < maxD; col++ {
		for _, blk := range dataBlocks {
			if col < len(blk) {
				finalWords = append(finalWords, blk[col])
			}
		}
	}
	for col := 0; col < sp.ecPerBlock; col++ {
		for _, blk := range ecBlocks {
			finalWords = append(finalWords, blk[col])
		}
	}

	size := 17 + sp.ver*4
	mat := make([][]bool, size)
	reserved := make([][]bool, size)
	for r := 0; r < size; r++ {
		mat[r] = make([]bool, size)
		reserved[r] = make([]bool, size)
	}
	setFn := func(r, c int, dark bool) {
		if r >= 0 && r < size && c >= 0 && c < size {
			mat[r][c] = dark
			reserved[r][c] = true
		}
	}
	drawFinder := func(top, left int) {
		for dy := -1; dy <= 7; dy++ {
			for dx := -1; dx <= 7; dx++ {
				inOuter := dy >= 0 && dy <= 6 && dx >= 0 && dx <= 6
				onRing := dy == 0 || dy == 6 || dx == 0 || dx == 6
				inCore := dy >= 2 && dy <= 4 && dx >= 2 && dx <= 4
				setFn(top+dy, left+dx, inOuter && (onRing || inCore))
			}
		}
	}
	drawFinder(0, 0)
	drawFinder(0, size-7)
	drawFinder(size-7, 0)

	for _, ry := range sp.align {
		for _, cx := range sp.align {
			if reserved[ry][cx] {
				continue
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					dark := dy == -2 || dy == 2 || dx == -2 || dx == 2 || (dy == 0 && dx == 0)
					setFn(ry+dy, cx+dx, dark)
				}
			}
		}
	}

	for i := 8; i < size-8; i++ {
		if !reserved[6][i] {
			setFn(6, i, i%2 == 0)
		}
		if !reserved[i][6] {
			setFn(i, 6, i%2 == 0)
		}
	}
	setFn(size-8, 8, true) // dark module

	// Reserve format information slots
	for i := 0; i < 9; i++ {
		if !reserved[8][i] {
			reserved[8][i] = true
		}
		if !reserved[i][8] {
			reserved[i][8] = true
		}
	}
	for i := 0; i < 8; i++ {
		reserved[8][size-1-i] = true
		reserved[size-1-i][8] = true
	}

	// Place data + EC bits in upward/downward 2-column zig-zag
	var streamBits []bool
	for _, w := range finalWords {
		for b := 7; b >= 0; b-- {
			streamBits = append(streamBits, ((w>>b)&1) == 1)
		}
	}
	bitIdx := 0
	upward := true
	for right := size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := 0; vert < size; vert++ {
			r := vert
			if upward {
				r = size - 1 - vert
			}
			for j := 0; j < 2; j++ {
				c := right - j
				if !reserved[r][c] {
					dark := false
					if bitIdx < len(streamBits) {
						dark = streamBits[bitIdx]
						bitIdx++
					}
					mat[r][c] = dark
				}
			}
		}
		upward = !upward
	}

	// Choose best mask (0..7) minimizing ISO penalty
	bestMask := 0
	bestScore := math.MaxInt32
	var bestGrid [][]bool
	for mask := 0; mask < 8; mask++ {
		cand := make([][]bool, size)
		for r := 0; r < size; r++ {
			cand[r] = make([]bool, size)
			copy(cand[r], mat[r])
			for c := 0; c < size; c++ {
				if !reserved[r][c] && qrMaskBit(mask, r, c) {
					cand[r][c] = !cand[r][c]
				}
			}
		}
		writeQRFormatBits(cand, mask)
		sc := qrPenalty(cand)
		if sc < bestScore {
			bestScore = sc
			bestMask = mask
			bestGrid = cand
		}
	}
	_ = bestMask
	return bestGrid, nil
}

func qrMaskBit(mask, r, c int) bool {
	switch mask {
	case 0:
		return (r+c)%2 == 0
	case 1:
		return r%2 == 0
	case 2:
		return c%3 == 0
	case 3:
		return (r+c)%3 == 0
	case 4:
		return (r/2+c/3)%2 == 0
	case 5:
		return (r*c)%2+(r*c)%3 == 0
	case 6:
		return ((r*c)%2+(r*c)%3)%2 == 0
	default:
		return ((r+c)%2+(r*c)%3)%2 == 0
	}
}

func writeQRFormatBits(mat [][]bool, mask int) {
	// EC Level L = 01
	data := (0b01 << 3) | mask
	rem := data << 10
	for i := 14; i >= 10; i-- {
		if (rem>>i)&1 != 0 {
			rem ^= 0x537 << (i - 10)
		}
	}
	bits := ((data << 10) | rem) ^ 0x5412
	size := len(mat)
	bit := func(i int) bool { return ((bits >> i) & 1) == 1 }

	// Top-left copy (bit 0 at top, bit 14 at left per ISO/IEC 18004 Fig 25)
	tlCoords := [15][2]int{
		{0, 8}, {1, 8}, {2, 8}, {3, 8}, {4, 8}, {5, 8}, {7, 8}, {8, 8},
		{8, 7}, {8, 5}, {8, 4}, {8, 3}, {8, 2}, {8, 1}, {8, 0},
	}
	for i, rc := range tlCoords {
		mat[rc[0]][rc[1]] = bit(i)
	}
	// Split copy (bits 0..7 along top-right, bits 8..14 along bottom-left)
	for i := 0; i < 8; i++ {
		mat[8][size-1-i] = bit(i)
	}
	for i := 8; i < 15; i++ {
		mat[size-15+i][8] = bit(i)
	}
}

func qrPenalty(mat [][]bool) int {
	n := len(mat)
	score := 0
	// Rule 1: runs of >= 5
	for r := 0; r < n; r++ {
		runH, runV := 1, 1
		for c := 1; c < n; c++ {
			if mat[r][c] == mat[r][c-1] {
				runH++
				if runH == 5 {
					score += 3
				} else if runH > 5 {
					score++
				}
			} else {
				runH = 1
			}
			if mat[c][r] == mat[c-1][r] {
				runV++
				if runV == 5 {
					score += 3
				} else if runV > 5 {
					score++
				}
			} else {
				runV = 1
			}
		}
	}
	// Rule 2: 2x2 blocks
	for r := 0; r < n-1; r++ {
		for c := 0; c < n-1; c++ {
			v := mat[r][c]
			if mat[r][c+1] == v && mat[r+1][c] == v && mat[r+1][c+1] == v {
				score += 3
			}
		}
	}
	return score
}

// EncodeQRSVG returns a self-contained crisp vector SVG with a 4-module white quiet zone.
func EncodeQRSVG(text string) (string, error) {
	mat, err := EncodeQRMatrix(text)
	if err != nil {
		return "", err
	}
	n := len(mat)
	quiet := 4
	dim := n + quiet*2
	var sb strings.Builder
	fmt.Fprintf(&sb, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" shape-rendering="crispEdges" role="img" aria-label="手机扫码绑定二维码"><rect width="%d" height="%d" rx="2" fill="#ffffff"/><path fill="#0b0d12" d="`, dim, dim, dim, dim)
	for r := 0; r < n; r++ {
		for c := 0; c < n; c++ {
			if mat[r][c] {
				fmt.Fprintf(&sb, "M%d,%dh1v1h-1z", c+quiet, r+quiet)
			}
		}
	}
	sb.WriteString(`"/></svg>`)
	return sb.String(), nil
}

var (
	touchIconOnce  sync.Once
	touchIconBytes []byte
)

// MobileTouchIconPNG generates a 192x192 dark-rounded Magterm icon for iOS Home Screen.
func MobileTouchIconPNG() []byte {
	touchIconOnce.Do(func() {
		const sz = 192
		img := image.NewNRGBA(image.Rect(0, 0, sz, sz))
		bg := color.NRGBA{R: 11, G: 13, B: 18, A: 255}
		fg := color.NRGBA{R: 248, G: 250, B: 252, A: 255}
		accent := color.NRGBA{R: 56, G: 189, B: 248, A: 255}
		for y := 0; y < sz; y++ {
			for x := 0; x < sz; x++ {
				img.SetNRGBA(x, y, bg)
			}
		}
		// Crisp minimal geometric tern / prompt emblem centered in 192x192
		fillThickSeg := func(x0, y0, x1, y1, radius float64, col color.NRGBA) {
			vx, vy := x1-x0, y1-y0
			l2 := vx*vx + vy*vy
			minX, maxX := int(math.Min(x0, x1)-radius-1), int(math.Max(x0, x1)+radius+1)
			minY, maxY := int(math.Min(y0, y1)-radius-1), int(math.Max(y0, y1)+radius+1)
			for y := max(0, minY); y <= min(sz-1, maxY); y++ {
				for x := max(0, minX); x <= min(sz-1, maxX); x++ {
					t := ((float64(x)-x0)*vx + (float64(y)-y0)*vy) / l2
					if t < 0 {
						t = 0
					} else if t > 1 {
						t = 1
					}
					dx := float64(x) - (x0 + t*vx)
					dy := float64(y) - (y0 + t*vy)
					d := math.Sqrt(dx*dx + dy*dy)
					if d <= radius {
						img.SetNRGBA(x, y, col)
					}
				}
			}
		}
		fillThickSeg(48, 66, 86, 98, 8.5, fg)
		fillThickSeg(86, 98, 48, 130, 8.5, fg)
		fillThickSeg(102, 128, 146, 128, 8.5, accent)
		var buf bytes.Buffer
		_ = png.Encode(&buf, img)
		touchIconBytes = buf.Bytes()
	})
	return touchIconBytes
}
