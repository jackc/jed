package jed

// Cross-check: the Go LZ4-block encoder must reproduce the byte-exact vectors in
// spec/fileformat/lz4_vectors.toml (CLAUDE.md §8; spec/fileformat/lz4.md §4). The encoder is
// pinned — a library would diverge (large-values.md §6) — so these vectors are what guarantee
// the Rust, Go, TS, and Ruby codecs emit identical compressed bytes (which the goldens and the
// deterministic cost both depend on). The decoder is checked by round-tripping each vector.
// Mirrors impl/rust/tests/lz4_vectors.rs and impl/ts/tests/lz4_vectors.test.ts.

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

func TestLZ4EncoderMatchesThePinnedVectors(t *testing.T) {
	t.Parallel()
	rows := readTomlTables(t, specPath(t, "fileformat/lz4_vectors.toml"), "vector")
	if len(rows) < 10 {
		t.Fatalf("vector corpus unexpectedly small: %d", len(rows))
	}
	for _, row := range rows {
		name := row.str("name")
		input, err := hex.DecodeString(row.str("input_hex"))
		if err != nil {
			t.Fatalf("%s: bad input_hex: %v", name, err)
		}
		comp := lz4Compress(input)
		if got, want := hex.EncodeToString(comp), row.str("compressed_hex"); got != want {
			t.Errorf("%s: compressed bytes\n got %s\nwant %s", name, got, want)
		}
		round, err := lz4Decompress(comp, len(input))
		if err != nil {
			t.Fatalf("%s: decompress: %v", name, err)
		}
		if !bytes.Equal(round, input) {
			t.Errorf("%s: round-trip mismatch", name)
		}
		if lz4ASCII(comp, len(input)) != (bytes.IndexFunc(input, func(r rune) bool { return r >= 128 }) < 0) {
			t.Errorf("%s: wrong ASCII proof", name)
		}
	}
}

func TestLZ4MalformedBlocksAreDataCorrupted(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		comp   []byte
		rawLen int
	}{
		{"empty block", nil, 0},
		{"truncated literals", []byte{0x50}, 5},
		{"truncated literal extension", []byte{0xf0, 255}, 270},
		{"truncated match extension", []byte{0x1f, 'a', 1, 0, 255}, 275},
		{"zero offset", []byte{0x14, 'a', 0x00, 0x00, 0x00}, 10},
		{"offset beyond prefix", []byte{0x14, 'a', 0x05, 0x00, 0x00}, 10},
		{"output overflow", []byte{0x1F, 'a', 0x01, 0x00, 0xFF, 0xFF, 0x00}, 4},
		{"length mismatch", []byte{0x10, 'a'}, 2},
	}
	for _, c := range cases {
		if lz4ASCII(c.comp, c.rawLen) {
			t.Errorf("%s: accepted corrupt block as ASCII", c.name)
		}
		if _, err := lz4Decompress(c.comp, c.rawLen); err == nil {
			t.Errorf("%s: expected data_corrupted", c.name)
		} else if !strings.Contains(err.Error(), "XX001") {
			t.Errorf("%s: expected XX001, got %v", c.name, err)
		}
	}
}

// Exercise both sides of the fixed-copy bounds with a nonempty reusable
// destination. The encoder need not produce every legal match alignment.
func TestLZ4ReusableShortSequences(t *testing.T) {
	t.Parallel()
	const prefix = "abcdefghijklmnop"
	const tail = "0123456789abcdefghijklmn"
	scratch := bytes.Repeat([]byte{0xff}, 96)
	for lit := 0; lit <= 15; lit++ {
		for offset := 1; offset <= 20; offset++ {
			for match := 4; match <= 19; match++ {
				block := lz4EmitSequence(nil, prefix, 16, 4)
				block = lz4EmitSequence(block, tail[:lit], offset, match)
				block = lz4EmitLastLiterals(block, tail)
				want := []byte(prefix + prefix[:4] + tail[:lit])
				for range match {
					want = append(want, want[len(want)-offset])
				}
				want = append(want, tail...)
				got, err := lz4DecompressInto(scratch, block, len(want))
				if err != nil || !bytes.Equal(got, want) || !lz4ASCII(block, len(want)) {
					t.Fatalf("literal=%d offset=%d match=%d: %q, %v", lit, offset, match, got, err)
				}
			}
		}
	}
	// A legal-looking offset into a previous block cannot supply a match.
	bad := lz4EmitLastLiterals(lz4EmitSequence(nil, "", 16, 4), tail+tail)
	if _, err := lz4DecompressInto(scratch, bad, 4+2*len(tail)); err == nil || !strings.Contains(err.Error(), "XX001") {
		t.Fatalf("expected an invalid match offset, got %v", err)
	}
}

func TestLZ4ConsecutiveShortMatches(t *testing.T) {
	t.Parallel()
	const seed = "abcdefghijklm"
	// Each new offset may reach the end of the previous match. Exercise
	// both the final word at rawLen and a run that outgrows preallocation.
	for _, size := range []int{48, decodePreallocCap + 32} {
		block := lz4EmitSequence(nil, seed, len(seed), 4)
		want := []byte(seed + seed[:4])
		for i := 0; len(want) < size; i++ {
			length := 4 + i%5
			offset := 8 + i%4
			block = lz4EmitSequence(block, "", offset, length)
			start := len(want) - offset
			want = append(want, want[start:start+length]...)
		}
		block = lz4EmitSequence(block, "", 8, 8)
		want = append(want, want[len(want)-8:]...)
		block = lz4EmitLastLiterals(block, "")
		scratch := bytes.Repeat([]byte{0xff}, min(len(want)+8, decodePreallocCap))
		got, err := lz4DecompressInto(scratch, block, len(want))
		if err != nil || !bytes.Equal(got, want) || !lz4ASCII(block, len(want)) {
			t.Fatalf("size=%d: wrong match sequence, err=%v", size, err)
		}
		for _, bad := range [][]byte{
			block[:len(block)-1], // missing terminal token
			block[:len(block)-2], // missing high offset byte
		} {
			if lz4ASCII(bad, len(want)) {
				t.Fatalf("size=%d: accepted a corrupt tail as ASCII", size)
			}
			if _, err := lz4DecompressInto(scratch, bad, len(want)); err == nil || !strings.Contains(err.Error(), "XX001") {
				t.Fatalf("size=%d: expected corrupt tail, got %v", size, err)
			}
		}
	}
	// The first short copy may write eight bytes but only four count
	// toward the prefix used to validate the next offset.
	block := lz4EmitSequence(nil, seed, len(seed), 4)
	block = lz4EmitSequence(block, "", 8, 4)
	block = lz4EmitSequence(block, "", len(seed)+9, 8)
	block = lz4EmitLastLiterals(block, "")
	if lz4ASCII(block, len(seed)+16) {
		t.Fatal("accepted an offset beyond the decoded prefix")
	}
	if _, err := lz4Decompress(block, len(seed)+16); err == nil || !strings.Contains(err.Error(), "XX001") {
		t.Fatalf("expected an invalid match offset, got %v", err)
	}
}
