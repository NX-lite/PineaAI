package gud

import (
	"encoding/binary"
	"errors"
)

var (
	ErrLZ4Corrupt   = errors.New("gud: corrupt lz4 block")
	ErrLZ4ShortDest = errors.New("gud: lz4 destination buffer too small")
)

// DecompressLZ4Block decompresses a raw LZ4 block from src into dst and returns
// the number of bytes written to dst.
func DecompressLZ4Block(src, dst []byte) (int, error) {
	if len(src) == 0 {
		return 0, nil
	}
	ip := 0
	op := 0
	nSrc := len(src)
	nDst := len(dst)

	for {
		if ip >= nSrc {
			return 0, ErrLZ4Corrupt
		}
		token := src[ip]
		ip++

		litLen := int(token >> 4)
		if litLen == 15 {
			for {
				if ip >= nSrc {
					return 0, ErrLZ4Corrupt
				}
				b := src[ip]
				ip++
				litLen += int(b)
				if litLen < 0 {
					return 0, ErrLZ4Corrupt
				}
				if b != 255 {
					break
				}
			}
		}

		if litLen > nSrc-ip {
			return 0, ErrLZ4Corrupt
		}
		if litLen > nDst-op {
			return 0, ErrLZ4ShortDest
		}
		copy(dst[op:op+litLen], src[ip:ip+litLen])
		ip += litLen
		op += litLen

		if ip == nSrc {
			return op, nil
		}

		if ip+2 > nSrc {
			return 0, ErrLZ4Corrupt
		}
		offset := int(src[ip]) | (int(src[ip+1]) << 8)
		ip += 2
		if offset == 0 || offset > op {
			return 0, ErrLZ4Corrupt
		}

		matchLen := int(token&0x0F) + 4
		if token&0x0F == 15 {
			for {
				if ip >= nSrc {
					return 0, ErrLZ4Corrupt
				}
				b := src[ip]
				ip++
				matchLen += int(b)
				if matchLen < 0 {
					return 0, ErrLZ4Corrupt
				}
				if b != 255 {
					break
				}
			}
		}

		if matchLen > nDst-op {
			return 0, ErrLZ4ShortDest
		}

		// Copy byte-by-byte to support overlapping matches (offset < matchLen).
		srcIdx := op - offset
		for i := 0; i < matchLen; i++ {
			dst[op+i] = dst[srcIdx+i]
		}
		op += matchLen
	}
}

// CompressLZ4Block compresses src into standard raw LZ4 block format.
func CompressLZ4Block(src []byte) []byte {
	n := len(src)
	if n == 0 {
		return nil
	}

	const (
		minMatch  = 4
		mfLimit   = 12
		lastLits  = 5
		hashBits  = 12
		hashSize  = 1 << hashBits
		hashMask  = hashSize - 1
		maxOffset = 65535
	)

	// Worst-case compressed output size is n + n/255 + 16.
	dst := make([]byte, 0, n+n/255+16)
	if n < mfLimit {
		return appendLZ4Literals(dst, src, true)
	}

	var table [hashSize]int32
	for i := range table {
		table[i] = -1
	}

	anchor := 0
	ip := 0
	limit := n - mfLimit
	matchLimit := n - lastLits

	hash4 := func(pos int) uint32 {
		v := binary.LittleEndian.Uint32(src[pos : pos+4])
		return ((v * 2654435761) >> (32 - hashBits)) & hashMask
	}

	for ip <= limit {
		h := hash4(ip)
		ref := int(table[h])
		table[h] = int32(ip)

		if ref < 0 || ip-ref > maxOffset || binary.LittleEndian.Uint32(src[ref:ref+4]) != binary.LittleEndian.Uint32(src[ip:ip+4]) {
			ip++
			continue
		}

		// Extend match forward while respecting the 5-byte end literal rule.
		matchLen := minMatch
		for ip+matchLen < matchLimit && src[ref+matchLen] == src[ip+matchLen] {
			matchLen++
		}

		litLen := ip - anchor
		offset := ip - ref
		extraMatch := matchLen - minMatch

		tokenPos := len(dst)
		var token byte
		if litLen >= 15 {
			token |= 0xF0
		} else {
			token |= byte(litLen << 4)
		}
		if extraMatch >= 15 {
			token |= 0x0F
		} else {
			token |= byte(extraMatch)
		}
		dst = append(dst, token)
		_ = tokenPos

		if litLen >= 15 {
			rem := litLen - 15
			for rem >= 255 {
				dst = append(dst, 255)
				rem -= 255
			}
			dst = append(dst, byte(rem))
		}
		dst = append(dst, src[anchor:ip]...)
		dst = append(dst, byte(offset), byte(offset>>8))

		if extraMatch >= 15 {
			rem := extraMatch - 15
			for rem >= 255 {
				dst = append(dst, 255)
				rem -= 255
			}
			dst = append(dst, byte(rem))
		}

		ip += matchLen
		anchor = ip
		if ip <= limit {
			table[hash4(ip-2)] = int32(ip - 2)
		}
	}

	return appendLZ4Literals(dst, src[anchor:], false)
}

func appendLZ4Literals(dst, lits []byte, allowEmpty bool) []byte {
	litLen := len(lits)
	if litLen == 0 && !allowEmpty {
		return dst
	}
	if litLen >= 15 {
		dst = append(dst, 0xF0)
		rem := litLen - 15
		for rem >= 255 {
			dst = append(dst, 255)
			rem -= 255
		}
		dst = append(dst, byte(rem))
	} else {
		dst = append(dst, byte(litLen<<4))
	}
	return append(dst, lits...)
}
