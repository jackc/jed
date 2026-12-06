package jed

// Layout classes (spec/design/layout-classes.md §3): the hand-written questions the engine asks of a
// scalar type's class. The class set and each built-in type's class are shared data
// (spec/types/layout_classes.toml, scalars.toml → layout_gen.go); nothing here lists type names.
// Where a capability's consumer still admits fewer types than its class rule, the exception is
// written here by CLASS, with the §3 row that would lift it.

// scalarLayoutOf is each built-in scalar's layout row, indexed by scalarType, and the two widths
// resolved once (built from scalarLayouts by canonical name; spec_constants_test.go checks every
// scalar has a row). Flat arrays: the value codec reads these widths per value.
var (
	scalarLayoutOf  [scalarTime + 1]scalarLayoutRow
	scalarBodyWidth [scalarTime + 1]uint8
	scalarKeyWidth  [scalarTime + 1]uint8
	// scalarPeelWidth is scalarKeyWidth less the interval CLASS: the width the table-key peel, the
	// foreign-key reverse tail, the adjacency merge of key intervals and the estimator take
	// (scalarType.WidthBytes). layout-classes.md §3 lists admitting interval there as a pin change.
	scalarPeelWidth [scalarTime + 1]uint8
	// hostClassOfCode maps a host descriptor's class byte to its class, and hostClassCodeOK says
	// whether a host may claim it (layout_classes.toml `code`, `host`; host-types.md §8).
	hostClassOfCode [256]layoutClass
	hostClassCodeOK [256]bool
)

func init() {
	for _, c := range layoutClasses {
		if c.host {
			hostClassOfCode[c.code] = c.class
			hostClassCodeOK[c.code] = true
		}
	}
	for _, row := range scalarLayouts {
		st, ok := scalarTypeFromName(row.id)
		if !ok || st.CanonicalName() != row.id {
			panic("layout_gen.go names an unknown scalar " + row.id)
		}
		scalarLayoutOf[st] = row
		scalarBodyWidth[st] = uint8(layoutWidth(layoutClasses[row.class].bodyWidth, row.param))
		scalarKeyWidth[st] = uint8(layoutWidth(layoutClasses[row.class].keyWidth, row.param))
		if row.class != layoutInterval {
			scalarPeelWidth[st] = scalarKeyWidth[st]
		}
	}
}

// layout returns this scalar's layout row; ok is false for scalarNone (a composite, array, range,
// record, enum or host type's Scalar field), which has no class.
func (t scalarType) layout() (*scalarLayoutRow, bool) {
	if int(t) >= len(scalarLayoutOf) {
		return nil, false
	}
	return &scalarLayoutOf[t], true
}

// classInfo returns the properties of this scalar's layout class.
func (t scalarType) classInfo() (*layoutClassInfo, bool) {
	row, ok := t.layout()
	if !ok {
		return nil, false
	}
	return &layoutClasses[row.class], true
}

// layoutWidth resolves a class width sentinel against the type's class parameter: a positive
// constant, or 0 when variable (or set by the column's typmod).
func layoutWidth(w int, param uint8) int {
	switch {
	case w > 0:
		return w
	case w == widthParam:
		return int(param)
	default:
		return 0
	}
}

// classBodyWidth is the stored body's constant width in bytes, 0 when the class is variable-width
// (a decimal's fixed slot is the column's, not the type's — colType.DecSlot).
func (t scalarType) classBodyWidth() int {
	if int(t) >= len(scalarBodyWidth) {
		return 0
	}
	return int(scalarBodyWidth[t])
}

// classKeyWidth is the key image's constant width in bytes, 0 when variable.
func (t scalarType) classKeyWidth() int {
	if int(t) >= len(scalarKeyWidth) {
		return 0
	}
	return int(scalarKeyWidth[t])
}

// keyIsBodyFixed reports a class whose key bytes ARE the stored body at a constant width (bool,
// int*, bytes(n)): a key column is derivable from the key (the elided primary-key column), and the
// scalar `=` GiST opclass compares it bytewise (gist.md §6).
func (t scalarType) keyIsBodyFixed() bool {
	ci, ok := t.classInfo()
	return ok && ci.keyIsBody && t.classKeyWidth() > 0
}

// classInteger reports an integer class (int16/int32/int64): the base-plus-offset regions read the
// body as an integer.
func (t scalarType) classInteger() bool {
	ci, ok := t.classInfo()
	return ok && ci.integer
}

// classNumeric reports a class whose values histogram interpolation treats as points on a line
// (statistics.md §6.2): the integer classes and decimal.
func (t scalarType) classNumeric() bool {
	ci, ok := t.classInfo()
	return ok && ci.numeric
}

// classString reports a class whose values are byte strings (varbytes): the dictionary region and
// the variable-width span directory serve it.
func (t scalarType) classString() bool {
	ci, ok := t.classInfo()
	return ok && ci.stringClass
}

// classVariable reports a variable-width body (large values may overflow and compress). A decimal is
// variable here; its column's fixed slot, when it has one, is the caller's to check.
func (t scalarType) classVariable() bool {
	_, ok := t.layout()
	return ok && t.classBodyWidth() == 0
}

// hasEquality reports a type with an equality at all (json and jsonpath have none).
func (t scalarType) hasEquality() bool {
	row, ok := t.layout()
	return ok && row.equality != ruleNone
}

// usesClassEquality reports a type whose equality is its class's own: for a class with byte
// equality, byte identity of the stored body (the stored-bytes `=` predicate).
func (t scalarType) usesClassEquality() bool {
	row, ok := t.layout()
	return ok && row.equality == ruleClass
}

// isClass reports this scalar's class.
func (t scalarType) isClass(c layoutClass) bool {
	row, ok := t.layout()
	return ok && row.class == c
}

// A column type's layout. A host column's colType carries its class's carrier scalar
// (hostTypeEntry.carrier), which answers every layout question of an integer class exactly and of
// bytes(16) exactly; a bytes(n) column of another width takes n from its entry. These are the
// questions a stored column's bytes depend on, asked of a colType.

// hostBytesWidth is a bytes(n) host column's n; ok is false for every other column type.
func (ct *colType) hostBytesWidth() (int, bool) {
	if ct.Host != nil && ct.Host.class() == layoutBytes {
		return int(ct.Host.width), true
	}
	return 0, false
}

// colKeySlot is a scalar or host column's key slot form (keySlotForScalar, with a bytes(n) host
// column's width).
func colKeySlot(ct colType, collated bool) (keySlot, bool) {
	if w, ok := ct.hostBytesWidth(); ok {
		return keySlot{kind: keySlotFixed, width: w}, true
	}
	return keySlotForScalar(ct.Scalar, collated)
}

// peelWidth is a catalog type's constant key width for the planner's fixed-width key paths (the
// table-key peel, the foreign-key reverse tail, the adjacency merge, the estimator's key width, top-k
// admission): a scalar's WidthBytes (the interval class excepted), a host type's class key width
// (host-types.md §8). 0 for every other type.
func (t dataType) peelWidth() int {
	if h := t.Host; h != nil && t.Comp == nil && t.Array == nil && t.Range == nil && t.Record == nil && t.Enum == nil {
		return h.keyWidth()
	}
	if s, ok := t.AsScalar(); ok {
		return s.WidthBytes()
	}
	return 0
}

// keyWidth is a recorded host type's class key width: 2/4/8 for an integer class, n for bytes(n), 0
// for varbytes.
func (h *hostTypeRef) keyWidth() int {
	if hostClassOfCode[h.ClassCode] == layoutBytes {
		return int(h.Width)
	}
	return layoutWidth(layoutClasses[hostClassOfCode[h.ClassCode]].keyWidth, 0)
}

// keyScalar is the built-in scalar a recorded host type's key bounds seek by: its class's carrier
// for an integer class and bytes(16), bytea (the terminated key form, which no fixed-width rule
// reads) otherwise. The bound encoders key a host value by its class whatever this is.
func (h *hostTypeRef) keyScalar() scalarType {
	switch c := hostClassOfCode[h.ClassCode]; {
	case c == layoutInt16:
		return scalarInt16
	case c == layoutInt32:
		return scalarInt32
	case c == layoutInt64:
		return scalarInt64
	case c == layoutBytes && h.Width == 16:
		return scalarUuid
	}
	return scalarBytea
}
