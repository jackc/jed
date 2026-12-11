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
	scalarLayoutOf  [lastCarrier + 1]scalarLayoutRow
	scalarBodyWidth [lastCarrier + 1]uint8
	scalarKeyWidth  [lastCarrier + 1]uint8
	// hostClassOfCode maps a class byte to its class (every class: a preloaded type's entry records
	// its class's code even where no host may claim it, the floats', layout-classes.md §13.7 7f), and
	// hostClassCodeOK says whether a host may claim it (layout_classes.toml `code`, `host`;
	// host-types.md §8): a descriptor is read only after hostClassCodeOK admits its byte. Built by
	// initializer, not in init, so the preloaded types' package-level entries (and the column types
	// built from them) read it filled: the zero class is bool, which is not varbytes's carrier.
	hostClassOfCode, hostClassCodeOK = hostClassCodes()
)

// hostClassCodes builds hostClassOfCode and hostClassCodeOK from layoutClasses.
func hostClassCodes() (classOf [256]layoutClass, ok [256]bool) {
	for _, c := range layoutClasses {
		classOf[c.code] = c.class
		ok[c.code] = c.host
	}
	return classOf, ok
}

func init() {
	set := func(st scalarType, row scalarLayoutRow) {
		scalarLayoutOf[st] = row
		scalarBodyWidth[st] = uint8(layoutWidth(layoutClasses[row.class].bodyWidth, row.param))
		scalarKeyWidth[st] = uint8(layoutWidth(layoutClasses[row.class].keyWidth, row.param))
	}
	for _, row := range scalarLayouts {
		st, ok := scalarTypeFromName(row.id)
		if !ok {
			// A built-in type with no scalar member (uuid, bytea, json, jsonb, interval, …): its registered entry is the type
			// (builtin-registration.md §3.6 item 5), and its uses store through its class's carrier.
			continue
		}
		if st.CanonicalName() != row.id {
			panic("layout_gen.go names an unknown scalar " + row.id)
		}
		set(st, row)
	}
	// The class carriers' rows are their classes' own, with the class's rules and no type.
	set(carrierBytes, scalarLayoutRow{class: layoutBytes, param: carrierBytesWidth, category: 'U'})
	set(carrierVarbytes, scalarLayoutRow{class: layoutVarbytes, category: 'U'})
	set(carrierJsonb, scalarLayoutRow{class: layoutJsonb, category: 'U'})
	set(carrierInterval, scalarLayoutRow{class: layoutInterval, category: 'T'})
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

// equalityNone reports a built-in scalar whose equality rule is `none` (json, jsonpath): no `=`,
// no hash and no key (layout-classes.md §13.3 item 4). False for scalarNone (a container or a host
// type, which answers by its own rule), unlike !hasEquality.
func (t scalarType) equalityNone() bool {
	row, ok := t.layout()
	return ok && row.equality == ruleNone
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

// A column type's layout. A host column's colType carries the carrier scalar of the class its use
// stores in (hostUseColType), which answers every layout question of an integer class exactly and
// of bytes(16) exactly; a bytes(n) column of another width takes n from the colType (hostWidth).
// These are the questions a stored column's bytes depend on, asked of a colType: they read the use's
// class, never the entry's, which a class rule may make differ (layout-classes.md §13.7 7i).

// hostBytesWidth is a bytes(n) host column's n; ok is false for every other column type.
func (ct *colType) hostBytesWidth() (int, bool) {
	if ct.Host != nil && ct.Scalar == carrierBytes {
		return int(ct.hostWidth), true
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
// admission): a scalar's WidthBytes, a host type's class key width (host-types.md §8). 0 for every
// other type. Every consumer only skips, compares or counts key bytes — none decodes a value from
// them, so interval's lossy span key (1 month and 30 days share it) is admitted.
func (t dataType) peelWidth() int {
	if h := t.Host; t.hostPath() && t.Comp == nil && t.Array == nil && t.Range == nil && t.Record == nil && t.Enum == nil {
		return h.keyWidth()
	}
	if s, ok := t.AsScalar(); ok {
		return s.WidthBytes()
	}
	return 0
}

// keyWidth is a recorded host type's class key width: 2/4/8 for an integer class, 1 for bool, n for
// bytes(n), 0 for varbytes.
func (h *hostTypeRef) keyWidth() int {
	if hostClassOfCode[h.ClassCode] == layoutBytes {
		return int(h.Width)
	}
	return layoutWidth(layoutClasses[hostClassOfCode[h.ClassCode]].keyWidth, 0)
}

// keyScalar is the built-in scalar a recorded host type's key bounds seek by: its class's carrier
// for an integer class, bool and bytes(16), bytea (the terminated key form, which no fixed-width rule
// reads) otherwise. The bound encoders key a host value by its class whatever this is.
func (h *hostTypeRef) keyScalar() scalarType {
	switch c := hostClassOfCode[h.ClassCode]; {
	case c == layoutInt16:
		return scalarInt16
	case c == layoutInt32:
		return scalarInt32
	case c == layoutInt64:
		return scalarInt64
	case c == layoutBool:
		return scalarBool
	case c == layoutBytes && h.Width == carrierBytesWidth:
		return carrierBytes
	case carriedClass(c):
		// A float, decimal, interval or jsonb class's carrier: the key of the built-in type of the
		// class (builtin-registration.md §7 step 6c item 6d).
		return hostClassCarrier(c)
	}
	return carrierVarbytes
}

// typeCategory is a type's PostgreSQL category and preferred flag (spec/design/host-types.md §2.4):
// a host type's registration, a built-in scalar's scalars.toml pair, 'A' for an array, 'C' for a
// composite or record, 'E' for an enum, 'R' for a range, and 'X' (unknown) for a bare NULL. A
// domain is erased to its base by resolution, so it answers as its base, as PostgreSQL's
// select_common_type reads a domain. Read only where a host type takes part (§5.3, §6.2).
func typeCategory(t resolvedType) (byte, bool) {
	switch t.kind {
	case rtNull:
		return 'X', false
	case rtHost:
		return t.host.categoryPair()
	case rtArray:
		return 'A', false
	case rtComposite:
		return 'C', false
	case rtEnum:
		return 'E', false
	case rtRange:
		return 'R', false
	}
	if st, ok := resolvedToScalar(t); ok {
		return scalarCategory(st)
	}
	return 'U', false
}

// scalarCategory is a built-in scalar's (category, preferred) pair from its layout row.
func scalarCategory(st scalarType) (byte, bool) {
	if row, ok := st.layout(); ok {
		return row.category, row.preferred
	}
	return 'U', false
}

// sigCategory is a host signature type's (category, preferred) pair.
func sigCategory(t hostSigType) (byte, bool) {
	if t.host != nil {
		return t.host.categoryPair()
	}
	return scalarCategory(t.scalar)
}
