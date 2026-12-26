package jed

import (
	"bytes"
	"testing"
)

// boolRegion is encodeRegion over a bool column's values (nil = NULL).
func boolRegion(vals []*bool) []byte {
	n := len(vals)
	vb := make([][]byte, n)
	nulls := make([]bool, n)
	for i, v := range vals {
		switch {
		case v == nil:
			nulls[i], vb[i] = true, []byte{0}
		case *v:
			vb[i] = []byte{1}
		default:
			vb[i] = []byte{0}
		}
	}
	return encodeRegion(colType{Scalar: scalarBool}, n, vb, nulls)
}

// The bit region's bytes (format.md "Leaf node" kind 7): one record stays plain (no saving), two or
// more take kind 7 — the null bitmap, then the value bitmap, MSB-first, a NULL's bit and the padding
// zero — and the size is the plain size less N − ⌈N/8⌉. The integrity fixtures and goldens pin the
// same bytes across cores; this pins the encoder's edge cases directly.
func TestBitRegionBytes(t *testing.T) {
	tr, fa := true, false
	if got, want := boolRegion([]*bool{&tr}), []byte{0, 0, 1}; !bytes.Equal(got, want) {
		t.Fatalf("one record: % x, want % x (plain)", got, want)
	}
	if got, want := boolRegion([]*bool{nil}), []byte{0, 0x80, 0}; !bytes.Equal(got, want) {
		t.Fatalf("one NULL: % x, want % x (plain)", got, want)
	}
	if got, want := boolRegion([]*bool{&tr, nil}), []byte{regionBits, 0x40, 0x80}; !bytes.Equal(got, want) {
		t.Fatalf("two records: % x, want % x", got, want)
	}
	vals := []*bool{&tr, &fa, &tr, nil, &fa, &tr, &tr, &tr, nil, &tr}
	got := boolRegion(vals)
	if want := []byte{regionBits, 0x10, 0x80, 0xA7, 0x40}; !bytes.Equal(got, want) {
		t.Fatalf("ten records: % x, want % x", got, want)
	}
	n := len(vals)
	if plain := 1 + (n+7)/8 + n; plain-len(got) != bitsSaving(n) {
		t.Fatalf("saving %d, want %d", plain-len(got), bitsSaving(n))
	}
	shape := leafShapeFor([]colType{{Scalar: scalarInt32, keyAt: 1}, {Scalar: scalarBool}, {Scalar: scalarBool}})
	if shape.bits != 2 {
		t.Fatalf("shape counts %d bit columns, want 2", shape.bits)
	}
	plainShape := shape
	plainShape.bits = 0
	if d := leafOverhead(10, plainShape) - leafOverhead(10, shape); d != 2*bitsSaving(10) {
		t.Fatalf("overhead difference %d, want %d", d, 2*bitsSaving(10))
	}
}

// parseBits reads the bits in place and refuses every other pattern (XX001): a set padding bit, a
// NULL's value bit, a wrong extent; kind 7 on a column that is not of class bool is a reserved kind.
func TestBitRegionParse(t *testing.T) {
	tr, fa := true, false
	vals := []*bool{&tr, &fa, &tr, nil, &fa, &tr, &tr, &tr, nil, &tr}
	region := boolRegion(vals)
	n := len(vals)
	r, err := parseBits(region, 1, len(region), n)
	if err != nil {
		t.Fatal(err)
	}
	r.stored = uint16(len(region))
	l := &paxLeaf{regions: []paxRegion{r}, n: n}
	ty := colType{Scalar: scalarBool}
	p := &packedLeaf{dirs: l, colTypes: []colType{ty}, n: n}
	for i, v := range vals {
		got, err := p.value(0, i)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case v == nil:
			if !got.IsNull() {
				t.Fatalf("row %d: %v, want NULL", i, got)
			}
		case got.kind != ValBool || (got.num == 1) != *v:
			t.Fatalf("row %d: %v, want %v", i, got, *v)
		}
		var buf [16]byte
		if !l.isNull(0, i) && int64(l.fixedSlot(&l.regions[0], i, &buf)[0]) != got.num {
			t.Fatalf("row %d: slot disagrees with value", i)
		}
	}
	if s := (&packedLeaf{dirs: l, n: n}).regionSaving(0); s != bitsSaving(n) {
		t.Fatalf("regionSaving %d, want %d", s, bitsSaving(n))
	}
	for name, mutate := range map[string]func(b []byte){
		"padding bit":    func(b []byte) { b[4] |= 0x20 },
		"NULL value bit": func(b []byte) { b[3] |= 0x10 },
	} {
		b := append([]byte(nil), region...)
		mutate(b)
		if _, err := parseBits(b, 1, len(b), n); err == nil {
			t.Fatalf("%s: parsed", name)
		}
	}
	if _, err := parseBits(region, 1, len(region)-1, n); err == nil {
		t.Fatal("short extent: parsed")
	}
	// A whole leaf (flags fixed_key, a 1-byte key length, the keys, the column directory, the region)
	// parses with a bool column; kind 7 on any other column is refused.
	payload := []byte{leafFlagFixedKey, 0, 1}
	for i := 0; i < n; i++ {
		payload = append(payload, byte(i))
	}
	start := len(payload) + 4
	end := start + len(region)
	payload = append(payload, byte(start>>8), byte(start), byte(end>>8), byte(end))
	payload = append(payload, region...)
	if _, err := parsePaxLeaf(payload, n, []colType{{Scalar: scalarBool}}); err != nil {
		t.Fatalf("a bool leaf: %v", err)
	}
	if _, err := parsePaxLeaf(payload, n, []colType{{Scalar: scalarInt16}}); err == nil {
		t.Fatal("kind 7 on an i16 column: parsed")
	}
	if bitEligible(colType{Scalar: scalarInt16}) || bitEligible(colType{Scalar: scalarBool, keyAt: 1}) ||
		bitEligible(colType{Scalar: scalarBool, Elem: &colType{Scalar: scalarBool}}) || !bitEligible(colType{Scalar: scalarBool}) {
		t.Fatal("bitEligible: wrong columns")
	}
}
