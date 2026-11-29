// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package qr 实现纯 Go 零依赖 QR 码编码器（SVG 矢量输出）与夸克扫码登录全链路
// （对照 QrEncoder.cs / PanAccountBridge.cs / LoginQrService.cs）。
package qr

import (
	"errors"
	"fmt"
	"strings"
)

// 版本 1..20 在纠错等级 M 下的标准参数表（ISO/IEC 18004）。
var (
	dataCodewordsM = []int{
		0,
		16, 28, 44, 64, 86, 108, 124, 154, 182, 216,
		254, 290, 334, 365, 415, 453, 507, 563, 627, 669,
	}
	ecCodewordsPerBlockM = []int{
		0,
		10, 16, 26, 18, 24, 16, 18, 22, 22, 26,
		30, 22, 22, 24, 24, 28, 28, 26, 26, 26,
	}
	blockCountM = []int{
		0,
		1, 1, 1, 2, 2, 4, 4, 4, 5, 5,
		5, 8, 9, 9, 10, 10, 11, 13, 14, 16,
	}
	alignmentTable = [][]int{
		{},                   // 1
		{6, 18},              // 2
		{6, 22},              // 3
		{6, 26},              // 4
		{6, 30},              // 5
		{6, 34},              // 6
		{6, 22, 38},          // 7
		{6, 24, 42},          // 8
		{6, 26, 46},          // 9
		{6, 28, 50},          // 10
		{6, 30, 54},          // 11
		{6, 32, 58},          // 12
		{6, 34, 62},          // 13
		{6, 26, 46, 66},      // 14
		{6, 26, 48, 70},      // 15
		{6, 26, 50, 74},      // 16
		{6, 30, 54, 78},      // 17
		{6, 30, 56, 82},      // 18
		{6, 30, 58, 86},      // 19
		{6, 34, 62, 90},      // 20
	}

	gfExp [512]byte
	gfLog [256]byte
)

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		gfExp[i] = byte(x)
		gfLog[x] = byte(i)
		x <<= 1
		if x >= 256 {
			x ^= 0x11D
		}
	}
	for i := 255; i < 512; i++ {
		gfExp[i] = gfExp[i-255]
	}
}

// Encode 将任意 UTF-8 文本编码为 QR 码布尔矩阵（byte 模式、纠错等级 M、自动选版与最优掩码）。
// matrix[row][col] == true 表示深色模块。
func Encode(text string) ([][]bool, error) {
	if text == "" {
		return nil, errors.New("qr: content must not be empty")
	}
	data := []byte(text)
	version, err := chooseVersion(len(data))
	if err != nil {
		return nil, err
	}
	codewords := buildCodewords(data, version)
	return buildMatrix(codewords, version), nil
}

// EncodeSVG 将文本编码为紧凑的矢量 SVG 字符串（单条 path 绘制全部深色模块，适合 WebUI 直接内联）。
// quietZone 为四周留白模块数，传入 <0 时默认采用标准 4 模块静默区。
func EncodeSVG(text string, quietZone int) (string, error) {
	if quietZone < 0 {
		quietZone = 4
	}
	m, err := Encode(text)
	if err != nil {
		return "", err
	}
	modules := len(m)
	side := modules + quietZone*2

	var d strings.Builder
	d.Grow(modules * modules * 4)
	for r := 0; r < modules; r++ {
		c := 0
		for c < modules {
			if !m[r][c] {
				c++
				continue
			}
			// 合并同行连续深色模块为一条横向子路径，大幅缩小 SVG 体积
			start := c
			for c < modules && m[r][c] {
				c++
			}
			runLen := c - start
			fmt.Fprintf(&d, "M%d %dh%dv1h-%dz", start+quietZone, r+quietZone, runLen, runLen)
		}
	}

	var svg strings.Builder
	fmt.Fprintf(&svg,
		`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" shape-rendering="crispEdges" role="img" aria-label="QR Code">`+
			`<rect width="%d" height="%d" fill="#ffffff"/>`+
			`<path fill="#000000" d="%s"/>`+
			`</svg>`,
		side, side, side, side, d.String(),
	)
	return svg.String(), nil
}

func chooseVersion(byteLen int) (int, error) {
	for v := 1; v < len(dataCodewordsM); v++ {
		capBits := dataCodewordsM[v] * 8
		countBits := 8
		if v > 9 {
			countBits = 16
		}
		needBits := 4 + countBits + byteLen*8
		if needBits <= capBits {
			return v, nil
		}
	}
	return 0, fmt.Errorf("qr: content length %d exceeds supported version 20 capacity", byteLen)
}

type blockGroup struct {
	blockCount   int
	dataPerBlock int
	ecPerBlock   int
}

func buildCodewords(data []byte, version int) []byte {
	totalData := dataCodewordsM[version]
	blocks := blockCountM[version]
	ecPerBlock := ecCodewordsPerBlockM[version]

	bits := make([]bool, 0, totalData*8)
	addBits := func(val, length int) {
		for i := length - 1; i >= 0; i-- {
			bits = append(bits, ((val>>i)&1) != 0)
		}
	}

	addBits(0b0100, 4) // byte mode
	if version <= 9 {
		addBits(len(data), 8)
	} else {
		addBits(len(data), 16)
	}
	for _, b := range data {
		addBits(int(b), 8)
	}

	capacity := totalData * 8
	term := capacity - len(bits)
	if term > 4 {
		term = 4
	}
	for i := 0; i < term; i++ {
		bits = append(bits, false)
	}
	for len(bits)%8 != 0 {
		bits = append(bits, false)
	}

	dataCW := make([]byte, 0, totalData)
	for i := 0; i < len(bits); i += 8 {
		var b byte
		for j := 0; j < 8; j++ {
			if bits[i+j] {
				b |= 1 << (7 - j)
			}
		}
		dataCW = append(dataCW, b)
	}
	pad := true
	for len(dataCW) < totalData {
		if pad {
			dataCW = append(dataCW, 0xEC)
		} else {
			dataCW = append(dataCW, 0x11)
		}
		pad = !pad
	}

	var groups []blockGroup
	shortLen := totalData / blocks
	numLong := totalData % blocks
	numShort := blocks - numLong
	if numShort > 0 {
		groups = append(groups, blockGroup{blockCount: numShort, dataPerBlock: shortLen, ecPerBlock: ecPerBlock})
	}
	if numLong > 0 {
		groups = append(groups, blockGroup{blockCount: numLong, dataPerBlock: shortLen + 1, ecPerBlock: ecPerBlock})
	}

	dataBlocks := make([][]byte, 0, blocks)
	ecBlocks := make([][]byte, 0, blocks)
	pos := 0
	for _, g := range groups {
		for i := 0; i < g.blockCount; i++ {
			db := make([]byte, g.dataPerBlock)
			copy(db, dataCW[pos:pos+g.dataPerBlock])
			pos += g.dataPerBlock
			dataBlocks = append(dataBlocks, db)
			ecBlocks = append(ecBlocks, calcReedSolomon(db, g.ecPerBlock))
		}
	}

	result := make([]byte, 0, totalData+blocks*ecPerBlock)
	maxData := 0
	for _, b := range dataBlocks {
		if len(b) > maxData {
			maxData = len(b)
		}
	}
	for i := 0; i < maxData; i++ {
		for _, b := range dataBlocks {
			if i < len(b) {
				result = append(result, b[i])
			}
		}
	}

	maxEC := 0
	for _, b := range ecBlocks {
		if len(b) > maxEC {
			maxEC = len(b)
		}
	}
	for i := 0; i < maxEC; i++ {
		for _, b := range ecBlocks {
			if i < len(b) {
				result = append(result, b[i])
			}
		}
	}
	return result
}

func gfMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[int(gfLog[a])+int(gfLog[b])]
}

func generatorPoly(degree int) []byte {
	poly := []byte{1}
	for i := 0; i < degree; i++ {
		next := make([]byte, len(poly)+1)
		for j := 0; j < len(poly); j++ {
			next[j] ^= poly[j]
			next[j+1] ^= gfMul(poly[j], gfExp[i])
		}
		poly = next
	}
	return poly
}

func calcReedSolomon(data []byte, ecCount int) []byte {
	gen := generatorPoly(ecCount)
	res := make([]byte, len(data)+ecCount)
	copy(res, data)
	for i := 0; i < len(data); i++ {
		coef := res[i]
		if coef == 0 {
			continue
		}
		for j := 1; j < len(gen); j++ {
			res[i+j] ^= gfMul(gen[j], coef)
		}
	}
	ec := make([]byte, ecCount)
	copy(ec, res[len(data):])
	return ec
}

func newGrid(size int) [][]bool {
	g := make([][]bool, size)
	for i := range g {
		g[i] = make([]bool, size)
	}
	return g
}

func cloneGrid(src [][]bool) [][]bool {
	dst := make([][]bool, len(src))
	for i := range src {
		dst[i] = make([]bool, len(src[i]))
		copy(dst[i], src[i])
	}
	return dst
}

func buildMatrix(codewords []byte, version int) [][]bool {
	size := version*4 + 17
	matrix := newGrid(size)
	reserved := newGrid(size)

	placeFinders(matrix, reserved, size)
	placeTiming(matrix, reserved, size)
	placeAlignment(matrix, reserved, version, size)
	placeFormatReserve(reserved, size)
	if version >= 7 {
		placeVersionReserve(reserved, size)
	}

	bitIdx := 0
	totalBits := len(codewords) * 8
	upward := true
	for col := size - 1; col > 0; col -= 2 {
		if col == 6 {
			col = 5
		}
		right, left := col, col-1
		for i := 0; i < size; i++ {
			row := i
			if upward {
				row = size - 1 - i
			}
			for _, c := range [2]int{right, left} {
				if c < 0 || c >= size || reserved[row][c] {
					continue
				}
				dark := false
				if bitIdx < totalBits {
					bytePos := bitIdx >> 3
					bitInByte := 7 - (bitIdx & 7)
					dark = ((codewords[bytePos] >> bitInByte) & 1) != 0
				}
				matrix[row][c] = dark
				bitIdx++
			}
		}
		upward = !upward
	}

	bestScore := int(^uint(0) >> 1)
	var best [][]bool
	for mask := 0; mask < 8; mask++ {
		cand := cloneGrid(matrix)
		applyMask(cand, reserved, size, mask)
		placeFormat(cand, size, mask)
		if version >= 7 {
			placeVersion(cand, version, size)
		}
		s := scoreMatrix(cand, size)
		if s < bestScore {
			bestScore = s
			best = cand
		}
	}
	return best
}

func placeFinders(m, r [][]bool, size int) {
	corners := [3][2]int{
		{0, 0},
		{0, size - 7},
		{size - 7, 0},
	}
	for _, corner := range corners {
		pr, pc := corner[0], corner[1]
		for i := -1; i <= 7; i++ {
			for j := -1; j <= 7; j++ {
				rr, cc := pr+i, pc+j
				if rr < 0 || rr >= size || cc < 0 || cc >= size {
					continue
				}
				dark := (i >= 0 && i <= 6 && (j == 0 || j == 6)) ||
					(j >= 0 && j <= 6 && (i == 0 || i == 6)) ||
					(i >= 2 && i <= 4 && j >= 2 && j <= 4)
				if i < 0 || i > 6 || j < 0 || j > 6 {
					dark = false
				}
				m[rr][cc] = dark
				r[rr][cc] = true
			}
		}
	}
}

func placeTiming(m, r [][]bool, size int) {
	for i := 8; i <= size-9; i++ {
		dark := (i % 2) == 0
		if !r[6][i] {
			m[6][i] = dark
			r[6][i] = true
		}
		if !r[i][6] {
			m[i][6] = dark
			r[i][6] = true
		}
	}
	m[6][8] = true
	r[6][8] = true
	m[8][6] = true
	r[8][6] = true
}

func placeAlignment(m, r [][]bool, version, size int) {
	if version <= 1 || version > len(alignmentTable) {
		return
	}
	coords := alignmentTable[version-1]
	for _, gr := range coords {
		for _, gc := range coords {
			if overlapsFinder(gr, gc, size) {
				continue
			}
			for i := -2; i <= 2; i++ {
				for j := -2; j <= 2; j++ {
					rr, cc := gr+i, gc+j
					if rr < 0 || rr >= size || cc < 0 || cc >= size {
						continue
					}
					ai, aj := i, j
					if ai < 0 {
						ai = -ai
					}
					if aj < 0 {
						aj = -aj
					}
					dist := ai
					if aj > dist {
						dist = aj
					}
					m[rr][cc] = dist != 1
					r[rr][cc] = true
				}
			}
		}
	}
}

func overlapsFinder(gr, gc, size int) bool {
	r0, r1 := gr-2, gr+2
	c0, c1 := gc-2, gc+2
	rowTop := r0 <= 7
	rowBottom := r1 >= size-8
	colLeft := c0 <= 7
	colRight := c1 >= size-8
	return (rowTop && colLeft) || (rowTop && colRight) || (rowBottom && colLeft)
}

func placeFormatReserve(r [][]bool, size int) {
	for c := 0; c <= 5; c++ {
		r[8][c] = true
	}
	r[8][7] = true
	r[8][8] = true
	r[7][8] = true
	for row := 0; row <= 5; row++ {
		r[row][8] = true
	}
	for c := size - 8; c <= size-1; c++ {
		r[8][c] = true
	}
	for row := size - 7; row <= size-1; row++ {
		r[row][8] = true
	}
	r[size-8][8] = true
}

func placeVersionReserve(r [][]bool, size int) {
	for i := 0; i < 6; i++ {
		for j := size - 11; j < size-8; j++ {
			r[i][j] = true
			r[j][i] = true
		}
	}
}

func applyMask(m, r [][]bool, size, mask int) {
	for i := 0; i < size; i++ {
		for j := 0; j < size; j++ {
			if r[i][j] {
				continue
			}
			var inv bool
			switch mask {
			case 0:
				inv = (i+j)%2 == 0
			case 1:
				inv = i%2 == 0
			case 2:
				inv = j%3 == 0
			case 3:
				inv = (i+j)%3 == 0
			case 4:
				inv = (i/2+j/3)%2 == 0
			case 5:
				inv = (i*j)%2+(i*j)%3 == 0
			case 6:
				inv = ((i*j)%2+(i*j)%3)%2 == 0
			case 7:
				inv = ((i+j)%2+(i*j)%3)%2 == 0
			}
			if inv {
				m[i][j] = !m[i][j]
			}
		}
	}
}

func placeFormat(m [][]bool, size, mask int) {
	data := (0b00 << 3) | mask // 纠错等级 M = 00
	bch := data << 10
	const gen = 0x537
	for i := 4; i >= 0; i-- {
		if ((bch >> (i + 10)) & 1) != 0 {
			bch ^= gen << i
		}
	}
	fmtBits := ((data << 10) | bch) ^ 0x5412

	for i := 0; i < 15; i++ {
		bit := ((fmtBits >> (14 - i)) & 1) != 0
		switch {
		case i <= 5:
			m[8][i] = bit
		case i == 6:
			m[8][7] = bit
		case i == 7:
			m[8][8] = bit
		case i == 8:
			m[7][8] = bit
		default:
			m[14-i][8] = bit
		}

		if i <= 6 {
			m[size-1-i][8] = bit
		} else {
			m[8][size-15+i] = bit
		}
	}
	m[size-8][8] = true
}

func placeVersion(m [][]bool, version, size int) {
	bch := version << 12
	const gen = 0x1F25
	for i := 5; i >= 0; i-- {
		if ((bch >> (i + 12)) & 1) != 0 {
			bch ^= gen << i
		}
	}
	ver := (version << 12) | bch
	for i := 0; i < 18; i++ {
		bit := ((ver >> i) & 1) != 0
		row, col := i/3, i%3
		m[row][size-11+col] = bit
		m[size-11+col][row] = bit
	}
}

func scoreMatrix(m [][]bool, size int) int {
	score := 0

	// 规则 1：同色连续 >= 5
	for i := 0; i < size; i++ {
		runH, runV := 1, 1
		for j := 1; j < size; j++ {
			if m[i][j] == m[i][j-1] {
				runH++
				if runH == 5 {
					score += 3
				} else if runH > 5 {
					score++
				}
			} else {
				runH = 1
			}
			if m[j][i] == m[j-1][i] {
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

	// 规则 2：2x2 同色块
	for i := 0; i < size-1; i++ {
		for j := 0; j < size-1; j++ {
			c := m[i][j]
			if c == m[i][j+1] && c == m[i+1][j] && c == m[i+1][j+1] {
				score += 3
			}
		}
	}

	// 规则 3：1:1:3:1:1 定位图形相似图案
	for i := 0; i < size; i++ {
		for j := 0; j < size; j++ {
			if j+6 < size && isFinderLike(m, i, j, 0, 1) {
				score += 40
			}
			if i+6 < size && isFinderLike(m, i, j, 1, 0) {
				score += 40
			}
		}
	}

	// 规则 4：深色模块占比偏离 50%
	dark := 0
	for i := 0; i < size; i++ {
		for j := 0; j < size; j++ {
			if m[i][j] {
				dark++
			}
		}
	}
	percent := dark * 100 / (size * size)
	diff := percent - 50
	if diff < 0 {
		diff = -diff
	}
	score += (diff / 5) * 10
	return score
}

func isFinderLike(m [][]bool, r, c, dr, dc int) bool {
	pat := [7]bool{true, false, true, true, true, false, true}
	for k := 0; k < 7; k++ {
		if m[r+dr*k][c+dc*k] != pat[k] {
			return false
		}
	}
	n := len(m)
	beforeLight := true
	for k := 1; k <= 4; k++ {
		rr, cc := r-dr*k, c-dc*k
		if rr < 0 || cc < 0 || rr >= n || cc >= n {
			continue
		}
		if m[rr][cc] {
			beforeLight = false
			break
		}
	}
	afterLight := true
	for k := 7; k <= 10; k++ {
		rr, cc := r+dr*k, c+dc*k
		if rr < 0 || cc < 0 || rr >= n || cc >= n {
			afterLight = false
			break
		}
		if m[rr][cc] {
			afterLight = false
			break
		}
	}
	return beforeLight || afterLight
}
