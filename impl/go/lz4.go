package jed

// The pinned LZ4-block codec (spec/fileformat/lz4.md) — hand-rolled, deterministic, and
// byte-identical across every core (a library is inadmissible: encoders diverge — CLAUDE.md §14;
// spec/design/large-values.md §6). The encoder's free parameters are FIXED by lz4.md §2 (greedy
// match search, step 1, a 4096-entry single-candidate hash table, no backward extension); the
// output is pinned by spec/fileformat/lz4_vectors.toml and the compressed_table.jed golden. The
// decoder (lz4.md §3) is total and safe: every read is bounds-checked, the output never grows
// past the expected length, and malformed input is a structured data_corrupted (CLAUDE.md §13).

import (
	"encoding/binary"
	"slices"
	"sync"
)

const (
	lz4MinMatch = 4
	lz4MaxOff   = 65535
	// lz4MFLimit: no match may start after len-12 (the block format's end constraint).
	lz4MFLimit = 12
	// lz4LastLiterals: no match may extend past len-5.
	lz4LastLiterals = 5
	lz4HashLog      = 12
	lz4HashMul      = 2654435761
)

func lz4Hash(v uint32) int { return int((v * lz4HashMul) >> (32 - lz4HashLog)) }

// lz4EmitLength appends extension bytes for a token nibble that hit 15: 255* then the
// remainder (lz4.md §1).
func lz4EmitLength(out []byte, n int) []byte {
	for n >= 255 {
		out = append(out, 255)
		n -= 255
	}
	return append(out, byte(n))
}

func lz4EmitSequence[S ~string | ~[]byte](out []byte, literals S, offset, mlen int) []byte {
	lit := len(literals)
	ml := mlen - lz4MinMatch
	out = append(out, byte(min(lit, 15)<<4|min(ml, 15)))
	if lit >= 15 {
		out = lz4EmitLength(out, lit-15)
	}
	out = append(out, literals...)
	// The u16 offset is LITTLE-endian — the one deliberate exception to the big-endian house
	// rule, so the blob stays readable by any conformant LZ4 decoder (lz4.md §1).
	out = binary.LittleEndian.AppendUint16(out, uint16(offset))
	if ml >= 15 {
		out = lz4EmitLength(out, ml-15)
	}
	return out
}

func lz4EmitLastLiterals[S ~string | ~[]byte](out []byte, literals S) []byte {
	lit := len(literals)
	out = append(out, byte(min(lit, 15)<<4))
	if lit >= 15 {
		out = lz4EmitLength(out, lit-15)
	}
	return append(out, literals...)
}

// lz4Le32 reads the little-endian u32 at p (the encoder's 4-byte hash and match probe).
func lz4Le32[S ~string | ~[]byte](src S, p int) uint32 {
	return uint32(src[p]) | uint32(src[p+1])<<8 | uint32(src[p+2])<<16 | uint32(src[p+3])<<24
}

// lz4Compress is the pinned encoder (lz4.md §2): one input → one output, in every core. It reads a
// string as well as a byte slice, so a resident text value compresses without first being copied.
func lz4Compress[S ~string | ~[]byte](src S) []byte {
	return lz4CompressInto(make([]byte, 0, len(src)/2+16), new(lz4Table), src)
}

// lz4Table is the encoder's single-candidate hash table (lz4.md §2).
type lz4Table [1 << lz4HashLog]int

// lz4Scratch is a reusable encoder output buffer and hash table, for a caller that keeps only some
// of the blocks it computes.
type lz4Scratch struct {
	out   []byte
	table lz4Table
}

var lz4ScratchPool = sync.Pool{New: func() any { return new(lz4Scratch) }}

// lz4CompressInto is lz4Compress appending to out[:0] with a caller-supplied table.
func lz4CompressInto[S ~string | ~[]byte](out []byte, table *lz4Table, src S) []byte {
	out = out[:0]
	for i := range table {
		table[i] = -1
	}
	anchor := 0
	p := 0
	limit := len(src) - lz4MFLimit // last legal match start (may be negative)
	for p <= limit {
		h := lz4Hash(lz4Le32(src, p))
		cand := table[h]
		table[h] = p // store AFTER reading the candidate
		if cand >= 0 && p-cand <= lz4MaxOff && lz4Le32(src, cand) == lz4Le32(src, p) {
			maxend := len(src) - lz4LastLiterals
			mlen := lz4MinMatch
			for p+mlen < maxend && src[cand+mlen] == src[p+mlen] {
				mlen++
			}
			out = lz4EmitSequence(out, src[anchor:p], p-cand, mlen)
			p += mlen // positions inside the match are NOT hashed
			anchor = p
		} else {
			p++ // step is always 1 (no acceleration)
		}
	}
	return lz4EmitLastLiterals(out, src[anchor:])
}

// lz4Decompress decodes comp to exactly rawLen bytes or fails data_corrupted (lz4.md §3).
func lz4Decompress(comp []byte, rawLen int) ([]byte, error) {
	return lz4DecompressInto(nil, comp, rawLen)
}

// lz4ASCII proves that the entire block decodes to rawLen ASCII bytes
// (lz4.md §3). Matches only repeat bytes from the validated prefix, so
// even an overlapping match needs no copy. On false the caller runs
// the ordinary decoder, which handles both Unicode and corrupt data.
func lz4ASCII(comp []byte, rawLen int) bool {
	if rawLen < 0 || uint64(rawLen) > 255*uint64(len(comp))+16 {
		return false
	}
	produced := 0
	for len(comp) > 0 {
		// Runs of three-byte sequences with no literals or extensions.
		// Each offset is bounded by the prefix at that exact sequence.
		for len(comp) >= 4 && comp[0] < 15 {
			offset := int(binary.LittleEndian.Uint16(comp[1:]))
			length := lz4MinMatch + int(comp[0])
			if offset == 0 || offset > produced || length > rawLen-produced {
				return false
			}
			produced += length
			comp = comp[3:]
		}
		token := comp[0]
		comp = comp[1:]
		lit := int(token >> 4)
		if lit == 15 {
			comp, lit = lz4ExtendedLength(comp, rawLen-produced)
		}
		if lit < 0 || lit > len(comp) || lit > rawLen-produced || !allASCII(comp[:lit]) {
			return false
		}
		produced += lit
		comp = comp[lit:]
		if len(comp) == 0 {
			return produced == rawLen // final literals-only sequence
		}
		if len(comp) < 2 {
			return false
		}
		offset := int(binary.LittleEndian.Uint16(comp))
		if offset == 0 || offset > produced {
			return false
		}
		comp = comp[2:]
		match := int(token & 15)
		if match == 15 {
			comp, match = lz4ExtendedLength(comp, rawLen-produced-lz4MinMatch)
		}
		if match < 0 || match > rawLen-produced-lz4MinMatch {
			return false
		}
		produced += match + lz4MinMatch
	}
	return false // missing terminal token
}

func lz4ExtendedLength(comp []byte, limit int) ([]byte, int) {
	length := 15
	for i, b := range comp {
		if int(b) > limit-length {
			break
		}
		length += int(b)
		if b != 255 {
			return comp[i+1:], length
		}
	}
	return nil, -1
}

func allASCII(b []byte) bool {
	for len(b) >= 8 {
		if binary.LittleEndian.Uint64(b)&0x8080808080808080 != 0 {
			return false
		}
		b = b[8:]
	}
	for _, c := range b {
		if c >= 0x80 {
			return false
		}
	}
	return true
}

// The caller owns out and must not alias comp. Only bytes produced by
// this block may supply a match, even if the buffer has been used before.
func lz4DecompressInto(out, comp []byte, rawLen int) ([]byte, error) {
	return lz4DecodeBlock(out, comp, rawLen, nil)
}

// A match longer than its offset repeats the preceding period bytes.
// Only a character count needs this information (lz4.md §3).
type lz4Repetition struct {
	start, period, length int
}

func lz4DecodeBlock(out, comp []byte, rawLen int, longest *lz4Repetition) ([]byte, error) {
	if longest != nil {
		*longest = lz4Repetition{}
	}
	if rawLen < 0 || uint64(rawLen) > 255*uint64(len(comp))+16 {
		return nil, newError(DataCorrupted, "decompressed length mismatch")
	}
	// Grow large outputs only as the block actually produces their bytes.
	if initial := min(rawLen, decodePreallocCap); cap(out) < initial {
		out = make([]byte, 0, initial)
	}
	out = out[:0]
	i := 0
	n := len(comp)
	for {
		// Consecutive short matches without literals are three bytes
		// each. Copy a word from the decoded prefix, advancing only by
		// the encoded length. Leave a token for the literals-only tail.
		pos := len(out)
		limit := min(rawLen, cap(out))
		for n-i >= 4 && limit-pos >= 8 {
			token := comp[i]
			offset := int(binary.LittleEndian.Uint16(comp[i+1:]))
			if token > 8-lz4MinMatch || offset < 8 || offset > pos {
				break
			}
			from := pos - offset
			copy(out[pos:pos+8], out[from:from+8])
			pos += lz4MinMatch + int(token)
			i += 3
		}
		out = out[:pos]
		if i >= n {
			return nil, newError(DataCorrupted, "truncated compressed block")
		}
		token := comp[i]
		i++
		lit := int(token >> 4)
		ml := int(token & 0x0F)
		// Short tokens dominate mildly compressible input. Two fixed
		// copies cover up to 14 literals and a 16-byte match. Any extra
		// bytes are inside rawLen and never part of the decoded prefix.
		if lit < 15 && ml <= 16-lz4MinMatch && n-i >= 16 && limit-pos >= 30 {
			offset := int(binary.LittleEndian.Uint16(comp[i+lit:]))
			start := pos + lit
			if offset >= 16 && offset <= start {
				dst := out[:start+16]
				copy(dst[pos:pos+16], comp[i:i+16])
				from := start - offset
				copy(dst[start:start+16], dst[from:from+16])
				out = dst[:start+ml+lz4MinMatch]
				i += lit + 2
				continue
			}
		}
		if lit == 15 {
			for {
				if i >= n {
					return nil, newError(DataCorrupted, "truncated compressed block")
				}
				b := comp[i]
				i++
				if int(b) > rawLen-lit {
					return nil, newError(DataCorrupted, "decompressed length overflow")
				}
				lit += int(b)
				if b != 255 {
					break
				}
			}
		}
		if lit > n-i {
			return nil, newError(DataCorrupted, "truncated compressed block")
		}
		if lit > rawLen-len(out) {
			return nil, newError(DataCorrupted, "decompressed length overflow")
		}
		out = append(out, comp[i:i+lit]...)
		i += lit
		if i == n {
			break // a literals-only tail ends the block
		}
		if n-i < 2 {
			return nil, newError(DataCorrupted, "truncated compressed block")
		}
		offset := int(binary.LittleEndian.Uint16(comp[i:]))
		i += 2
		if offset == 0 || offset > len(out) {
			return nil, newError(DataCorrupted, "invalid match offset")
		}
		if ml == 15 {
			for {
				if i >= n {
					return nil, newError(DataCorrupted, "truncated compressed block")
				}
				b := comp[i]
				i++
				if int(b) > rawLen-ml {
					return nil, newError(DataCorrupted, "decompressed length overflow")
				}
				ml += int(b)
				if b != 255 {
					break
				}
			}
		}
		if ml > rawLen-len(out)-lz4MinMatch {
			return nil, newError(DataCorrupted, "decompressed length overflow")
		}
		ml += lz4MinMatch
		// The fixed-copy paths above never overlap. Keep a single long
		// match and use it only after the complete block validates.
		if longest != nil && ml >= 64 && ml > offset && ml > longest.length {
			*longest = lz4Repetition{start: len(out), period: offset, length: ml}
		}
		// Grow once for a validated long run. Include bounded space
		// for the next sequence so a short tail needn't copy the value.
		if ml > cap(out)-len(out) {
			tail := rawLen - len(out) - ml
			out = slices.Grow(out, ml+min(tail, decodePreallocCap))
		}
		// Each full copy doubles the initialized run, so the next copy
		// starts at the same phase even when the match overlaps itself.
		from := len(out) - offset
		for ml > 0 {
			count := min(ml, len(out)-from)
			out = append(out, out[from:from+count]...)
			ml -= count
		}
	}
	if len(out) != rawLen {
		return nil, newError(DataCorrupted, "decompressed length mismatch")
	}
	return out, nil
}
