package jed

// The bit region (format v72, spec/fileformat/format.md "Leaf node", spec/design/layout-classes.md
// §13.7 7e): a stored column of class bool — boolean, and every bool-class host type — takes region
// kind 7 when that is smaller than the plain region:
//
//	kind byte 7 | null bitmap ⌈N/8⌉ | value bitmap ⌈N/8⌉
//
// Both bitmaps are MSB-first: record i's bit is 0x80 >> (i mod 8) of byte i / 8. A set value bit is
// true; a NULL's value bit is zero, as are the last byte's padding bits (anything else is XX001). The
// plain region spends ⌈N/8⌉ + N bytes after the kind byte, this one 2·⌈N/8⌉, so
//
//	saving = N − ⌈N/8⌉        when positive, else 0
//
// which depends on N alone: every bool region of two or more records is kind 7, and the saving is
// part of leafOverhead (the shape counts the columns). A reader decodes a bit where it read the
// one-byte slot; nothing is rebuilt.

// regionBits is the region kind byte of a bool column stored as bits.
const regionBits byte = 7

// bitEligible reports a stored column of class bool: a boolean (a domain over one included) or a
// bool-class host column, whose colType carries the boolean carrier scalar. An elided key column is
// not stored and so not eligible.
func bitEligible(ty colType) bool {
	if ty.Composite || ty.Elem != nil || ty.RangeElem != nil || ty.keyAt != 0 || ty.DecSlot != 0 {
		return false
	}
	return ty.Scalar.isClass(layoutBool)
}

// bitsSaving is the bytes a bool column of n records saves as a bit region: n − ⌈n/8⌉, 0 below two
// records.
func bitsSaving(n int) int {
	if s := n - (n+7)/8; s > 0 {
		return s
	}
	return 0
}

// encodeBits writes a kind 7 region of n values: vb[i] is value i's one-byte body (0x00 or 0x01;
// zero for NULL).
func encodeBits(n int, vb [][]byte, nulls []bool) []byte {
	nb := (n + 7) / 8
	out := make([]byte, 1+2*nb)
	out[0] = regionBits
	bm, bits := out[1:1+nb], out[1+nb:]
	for i := 0; i < n; i++ {
		mask := byte(0x80) >> (i & 7)
		switch {
		case nulls[i]:
			bm[i>>3] |= mask
		case vb[i][0] != 0:
			bits[i>>3] |= mask
		}
	}
	return out
}

// parseBits validates a kind 7 region and returns it as views of the page: payload[p:end] follows the
// kind byte.
func parseBits(payload []byte, p, end, n int) (paxRegion, error) {
	nb := (n + 7) / 8
	if end-p != 2*nb {
		return paxRegion{}, newError(DataCorrupted, "PAX leaf bit region extent mismatch")
	}
	bitmap, bits := payload[p:p+nb], payload[p+nb:end]
	for j := range bits {
		if bits[j]&bitmap[j] != 0 {
			return paxRegion{}, newError(DataCorrupted, "PAX leaf bit region sets a NULL's value bit")
		}
	}
	if r := n & 7; r != 0 && bits[nb-1]&(0xFF>>r) != 0 {
		return paxRegion{}, newError(DataCorrupted, "PAX leaf bit region sets a padding bit")
	}
	return paxRegion{width: 1, bitmap: bitmap, isBits: true, packed: bits}, nil
}

func (r *paxRegion) boolRegion() bool {
	return r.width == 1 && (r.isBits || len(r.body) == 1 && r.body[0] <= 1)
}

// Normalized words for the existing group indexes. NULLs are tracked
// separately, so FALSE and NULL never share a group.
func (r *paxRegion) boolWords(first int, dst []uint64) {
	if !r.isBits {
		for i := range dst {
			dst[i] = uint64(r.body[first+i])
		}
		return
	}
	for i := range dst {
		dst[i] = uint64(r.bit(first + i))
	}
}

// bit is present value i of a bit region: 1 for true, 0 for false.
func (r *paxRegion) bit(i int) byte {
	return r.packed[i>>3] >> (7 - i&7) & 1
}

// bitValue is value i of a bit region of column ty, present: a boolean, or a bool-class host value
// (readHostInline's form).
func bitValue(ty *colType, r *paxRegion, i int) Value {
	if ty.Host != nil {
		return hostIntValueOf(ty.Host, int64(r.bit(i)))
	}
	return Value{kind: ValBool, num: int64(r.bit(i))}
}
