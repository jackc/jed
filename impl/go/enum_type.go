package jed

import "bytes"

// Enum types (spec/design/enum.md): the label table of a `CREATE TYPE … AS ENUM` type and the
// immutable per-label sort key that orders it.
//
// An enum value in memory is a shared *enumLabel — the label and its sort key — taken from the
// type's enumType label table, so decoding a stored value allocates nothing. Equality, hashing and
// ordering use the sort key alone; rendering uses the label (enum.md §3).

// enumMaxLabelBytes is the longest label, in UTF-8 bytes (PostgreSQL's NAMEDATALEN − 1, enum.md §1).
const enumMaxLabelBytes = 63

// enumMaxSortKey is the longest sort key, in bytes (enum.md §3).
const enumMaxSortKey = 255

// enumLabel is one label of an enum type: its text and its immutable sort key.
type enumLabel struct {
	Label   string
	SortKey []byte
}

// enumType is an enum type's definition: its name and its labels in ascending sort-key order (=
// the declaration order). Immutable: ALTER TYPE … ADD VALUE builds a new one (withLabel).
type enumType struct {
	Name   string
	labels []*enumLabel
	// byLabel maps a label text to its index in labels (a lookup only; never iterated).
	byLabel map[string]int
}

// newEnumTypeSorted builds a type from labels already in ascending sort-key order. The caller has
// validated them (a fresh CREATE TYPE, an ADD VALUE, or a decoded catalog entry).
func newEnumTypeSorted(name string, labels []*enumLabel) *enumType {
	by := make(map[string]int, len(labels))
	for i, l := range labels {
		by[l.Label] = i
	}
	return &enumType{Name: name, labels: labels, byLabel: by}
}

// createEnumType is CREATE TYPE name AS ENUM (labels…): k₀ = [0x80], kᵢ₊₁ = after(kᵢ) (enum.md §3).
// The caller has checked each label's length and uniqueness.
func createEnumType(name string, labels []string) *enumType {
	out := make([]*enumLabel, 0, len(labels))
	var prev []byte
	for i, l := range labels {
		var key []byte
		if i == 0 {
			key = enumKeyBetween(nil, nil)
		} else {
			key = enumKeyBetween(prev, nil)
		}
		prev = key
		out = append(out, &enumLabel{Label: l, SortKey: key})
	}
	return newEnumTypeSorted(name, out)
}

// equal reports whether two enum types have the same name and the same labels with the same keys.
func (t *enumType) equal(o *enumType) bool {
	if t == o {
		return true
	}
	if t == nil || o == nil || t.Name != o.Name || len(t.labels) != len(o.labels) {
		return false
	}
	for i, l := range t.labels {
		m := o.labels[i]
		if l.Label != m.Label || !bytes.Equal(l.SortKey, m.SortKey) {
			return false
		}
	}
	return true
}

// Labels returns the labels in declaration (sort-key) order.
func (t *enumType) Labels() []*enumLabel { return t.labels }

// byLabelText returns the entry for a label text, or nil.
func (t *enumType) byLabelText(label string) *enumLabel {
	if i, ok := t.byLabel[label]; ok {
		return t.labels[i]
	}
	return nil
}

// position returns the position of a label text in declaration order, or -1.
func (t *enumType) position(label string) int {
	if i, ok := t.byLabel[label]; ok {
		return i
	}
	return -1
}

// indexOfKey returns the index of the label whose sort key is key, or -1 (a binary search: the
// labels are key-ordered).
func (t *enumType) indexOfKey(key []byte) int {
	lo, hi := 0, len(t.labels)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		c := bytes.Compare(t.labels[mid].SortKey, key)
		if c == 0 {
			return mid
		}
		if c < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return -1
}

// byKey returns the entry whose sort key is key, or nil.
func (t *enumType) byKey(key []byte) *enumLabel {
	if i := t.indexOfKey(key); i >= 0 {
		return t.labels[i]
	}
	return nil
}

// parse is enum_in: the entry for an exact label, else 22P02.
func (t *enumType) parse(text string) (*enumLabel, error) {
	if l := t.byLabelText(text); l != nil {
		return l, nil
	}
	return nil, newError(InvalidTextRepresentation,
		"invalid input value for enum "+t.Name+": \""+text+"\"")
}

// withLabel returns a copy of this type with label `label` inserted at index at (0 = first), its
// sort key enumKeyBetween(predecessor, successor) — 54000 when that key would exceed 255 bytes.
func (t *enumType) withLabel(label string, at int) (*enumType, error) {
	var lo, hi []byte
	if at > 0 {
		lo = t.labels[at-1].SortKey
	}
	if at < len(t.labels) {
		hi = t.labels[at].SortKey
	}
	key := enumKeyBetween(lo, hi)
	if len(key) > enumMaxSortKey {
		return nil, newError(ProgramLimitExceeded,
			"enum \""+t.Name+"\" has no room for a new label here")
	}
	// The existing entries keep their identities: the new table shares them.
	labels := make([]*enumLabel, 0, len(t.labels)+1)
	labels = append(labels, t.labels[:at]...)
	labels = append(labels, &enumLabel{Label: label, SortKey: key})
	labels = append(labels, t.labels[at:]...)
	return newEnumTypeSorted(t.Name, labels), nil
}

// enumValidSortKey reports whether key is a well-formed sort key (enum.md §3): 1 to 255 bytes, every
// byte 01 … FF, the last byte not 01.
func enumValidSortKey(key []byte) bool {
	if len(key) == 0 || len(key) > enumMaxSortKey || key[len(key)-1] == 0x01 {
		return false
	}
	for _, b := range key {
		if b == 0 {
			return false
		}
	}
	return true
}

// enumKeyBetween is the sort key of a label placed after lo and before hi, either absent (nil)
// (enum.md §3 — a compatibility pin: every core assigns these exact bytes). The result may exceed
// 255 bytes; the caller bounds it.
func enumKeyBetween(lo, hi []byte) []byte {
	switch {
	case lo == nil && hi == nil:
		return []byte{0x80}
	case hi == nil:
		return enumKeyAfter(lo)
	case lo == nil:
		return enumKeyBefore(hi)
	default:
		return enumKeyMidpoint(lo, hi)
	}
}

func enumKeyAfter(k []byte) []byte {
	out := make([]byte, 0, len(k)+1)
	i := 0
	for {
		if k[i] < 0xFF {
			return append(out, k[i]+1)
		}
		out = append(out, 0xFF)
		if i+1 < len(k) {
			i++
		} else {
			return append(out, 0x80)
		}
	}
}

func enumKeyBefore(k []byte) []byte {
	out := make([]byte, 0, len(k)+1)
	i := 0
	for {
		b := k[i]
		switch {
		case b >= 0x03:
			return append(out, b-1)
		case b == 0x02:
			return append(out, 0x01, 0x80)
		default:
			// 0x01: never a key's last byte, so k[i+1:] is a valid key.
			out = append(out, 0x01)
			i++
		}
	}
}

func enumKeyMidpoint(lo, hi []byte) []byte {
	pad := func(i int) byte {
		if i < len(lo) {
			return lo[i]
		}
		return 0x01
	}
	n := 0
	for pad(n) == hi[n] {
		n++
	}
	a, b := pad(n), hi[n]
	out := append([]byte(nil), hi[:n]...)
	switch {
	case b-a >= 2:
		out = append(out, byte((uint16(a)+uint16(b))/2))
	case len(hi) > n+1:
		out = append(out, hi[n])
	default:
		out = append(out, a)
		if n+1 < len(lo) {
			out = append(out, enumKeyAfter(lo[n+1:])...)
		} else {
			out = append(out, 0x80)
		}
	}
	return out
}

// enumKeyBody is the enum-sortkey-terminated key body of an enum value (encoding.md §2.17): its
// label's sort key, then 0x00. A sort key holds no 0x00, so the body needs no escape.
func enumKeyBody(e *enumLabel) []byte {
	out := make([]byte, 0, len(e.SortKey)+1)
	out = append(out, e.SortKey...)
	return append(out, 0x00)
}

// checkEnumLabel: an enum label is at most 63 bytes (42602 beyond, spec/design/enum.md §1).
func checkEnumLabel(label string) error {
	if len(label) > enumMaxLabelBytes {
		return newError(InvalidName, "invalid enum label \""+label+"\"").
			withDetail("Labels must be 63 bytes or less.")
	}
	return nil
}

// evalEnumFunc is an enum support function over the label table ty (spec/design/enum.md §6). vals
// are the evaluated arguments: one (whose value only names the type) or, for the two-argument
// enum_range, the bounds — a NULL bound leaves that end open.
func evalEnumFunc(fn enumFunc, ty *enumType, vals []Value) (Value, error) {
	labels := ty.labels
	empty := func() error {
		return newError(ObjectNotInPrerequisiteState, "enum "+ty.Name+" contains no values")
	}
	array := func(from, to int) Value {
		if from >= to {
			return arrayValueOf(emptyArray())
		}
		elems := make([]Value, 0, to-from)
		for _, l := range labels[from:to] {
			elems = append(elems, enumValue(l))
		}
		return arrayValueOf(oneDimArray(elems))
	}
	// The index of a bound value's label (by sort key, the type's own order).
	indexOf := func(v Value) (int, error) {
		if v.kind == ValEnum {
			if i := ty.indexOfKey(v.enumLabel().SortKey); i >= 0 {
				return i, nil
			}
		}
		return 0, newError(DataCorrupted, "an enum value names no label of its type")
	}
	switch fn {
	case efFirst:
		if len(labels) == 0 {
			return Value{}, empty()
		}
		return enumValue(labels[0]), nil
	case efLast:
		if len(labels) == 0 {
			return Value{}, empty()
		}
		return enumValue(labels[len(labels)-1]), nil
	case efRange:
		return array(0, len(labels)), nil
	default: // efRangeBetween
		from, to := 0, len(labels)
		if vals[0].kind != ValNull {
			i, err := indexOf(vals[0])
			if err != nil {
				return Value{}, err
			}
			from = i
		}
		if vals[1].kind != ValNull {
			i, err := indexOf(vals[1])
			if err != nil {
				return Value{}, err
			}
			to = i + 1
		}
		return array(from, to), nil
	}
}
