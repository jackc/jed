package jed

import (
	"fmt"
	"strconv"
)

// Host type modifiers (spec/design/host-types.md §2.5, layout-classes.md §13.5). A type registered
// WithTypmod / WithIntTypmod takes PostgreSQL's typmod: `bounded(3)` runs typmod_in over the written
// modifiers to an int32, which a declared use records in its type (hostTypeRef.Typmod, persisted in
// the descriptor, §8) and an expression carries in its typmod (typmod.Host). typmod_apply coerces a
// value to it where PostgreSQL applies a length coercion: a store into a column, field, domain base
// or array element declared with it (explicit false), and an explicit cast or typed literal naming
// it (explicit true, the reHostTypmod node). Comparison, unification and matching ignore it.

// modifierText spells the parsed arguments for a host callback or for persisted SQL text.
func (tm *typeMod) modifierText(quoteNames bool) []string {
	out := make([]string, len(tm.Args))
	for i, arg := range tm.Args {
		switch {
		case arg.Identifier == "":
			out[i] = strconv.FormatInt(arg.Integer, 10)
		case quoteNames:
			out[i] = quoteIdentifier(arg.Identifier)
		default:
			out[i] = arg.Identifier
		}
	}
	return out
}

// integerArgs is the argument check shared by built-in and registered integer readers.
func (tm *typeMod) integerArgs() ([]int64, error) {
	mods := make([]int64, len(tm.Args))
	for i, arg := range tm.Args {
		if arg.Identifier != "" {
			return nil, newError(SyntaxError, "expected an integer type modifier")
		}
		mods[i] = arg.Integer
	}
	return mods, nil
}

func integerTypmodReader(in HostTypmodIn) func(*typeMod) (int32, error) {
	if in == nil {
		return nil
	}
	return func(tm *typeMod) (int32, error) {
		mods, err := tm.integerArgs()
		if err != nil {
			return 0, err
		}
		return in(mods)
	}
}

// hostTypmodOf is the host typmod a catalog type carries: a host type's, or an array's host
// element's; nil for none.
func hostTypmodOf(ty dataType) *int32 {
	if ty.Array != nil {
		ty = *ty.Array
	}
	if ty.Host != nil {
		return ty.Host.Typmod
	}
	return nil
}

// withHostTypmod is ty with its host type (or an array's host element) carrying typmod tm. The
// reference is copied, never changed in place: references are shared. A nil tm, or a type with no
// host leaf, returns ty unchanged.
func withHostTypmod(ty dataType, tm *int32) dataType {
	if tm == nil {
		return ty
	}
	if ty.Array != nil {
		elem := withHostTypmod(*ty.Array, tm)
		return arrayT(elem)
	}
	if ty.Host == nil || ty.Host.preloaded() {
		return ty
	}
	ref := *ty.Host
	v := *tm
	ref.Typmod = &v
	if ref.entry != nil && ref.entry.classRule != nil {
		// The use stores in its typmod's class (layout-classes.md §13.7 7i item 3): the descriptor
		// records it, and every byte rule reads it from the reference. hostTypmodIn checked the rule.
		if code, width, ok := ref.entry.useClass(&v); ok {
			ref.ClassCode, ref.Width = code, width
		}
	}
	ty.Host = &ref
	return ty
}

// hostTypmodIn reads the type modifier tm written after host type e's name (host-types.md §2.5):
// nil for none; 0A000 when e takes none (§2, as on a built-in type that takes none); else
// typmod_in over the modifiers, its *EngineError raised as is, any other error 22023, and a negative
// typmod 22023. A modifier already read (tm.HostTypmod, a resolved type spelled back) is taken as is.
func hostTypmodIn(e *hostTypeEntry, tm *typeMod) (*int32, error) {
	if tm == nil {
		return nil, nil
	}
	if !e.hasTypmod() {
		return nil, newError(FeatureNotSupported, "a type modifier is not supported for type "+e.name)
	}
	if tm.HostTypmod != nil {
		v := *tm.HostTypmod
		return &v, nil
	}
	v, err := e.typmodIn(tm)
	if err != nil {
		if ee, ok := err.(*EngineError); ok {
			return nil, ee
		}
		return nil, newError(InvalidParameterValue, "invalid type modifier for type "+e.name)
	}
	if v < 0 {
		return nil, newError(InvalidParameterValue, fmt.Sprintf("typmod_in for type %s returned a negative typmod", e.name))
	}
	if e.classRule != nil {
		// The class rule runs where typmod_in does, and its result is checked there (layout-classes.md
		// §13.7 7i item 2).
		if err := e.checkClassRule(v); err != nil {
			return nil, err
		}
	}
	return &v, nil
}

// hostDeclType is a declared host type ut (a userType result) written with modifier tm: ut carrying
// its typmod. ok is false when ut is no host type, leaving the caller its own rule for a modifier on
// a database type.
func hostDeclType(ut dataType, tm *typeMod) (dataType, bool, error) {
	if ut.Host == nil || ut.Host.entry == nil || ut.Host.preloaded() {
		return ut, false, nil
	}
	h, err := hostTypmodIn(ut.Host.entry, tm)
	if err != nil {
		return dataType{}, true, err
	}
	return withHostTypmod(ut, h), true, nil
}

// declArrayElem resolves the element of a declaration elem[] written with modifier tm (array.md
// §13): a host element that registers a typmod takes it into its type; any other element's typmod
// is arrayElementTypmod's.
func declArrayElem(elem dataType, tm *typeMod) (dataType, typmod, error) {
	if tm != nil && elem.Host != nil && elem.Host.entry != nil && elem.Host.entry.hasTypmod() {
		h, err := hostTypmodIn(elem.Host.entry, tm)
		if err != nil {
			return dataType{}, typmod{}, err
		}
		return withHostTypmod(elem, h), typmod{}, nil
	}
	etm, err := arrayElementTypmod(elem, tm)
	return elem, etm, err
}

// hostTypmodName is host type e named with typmod tm: its name followed by typmod_out (`bounded(3)`),
// as jed names a built-in type with its modifier.
func hostTypmodName(e *hostTypeEntry, tm *int32) string {
	if tm == nil || e.typmodOut == nil {
		return e.name
	}
	return e.name + e.typmodOut(*tm)
}

// hostRefName is a persisted host reference's name with its use's typmod.
func hostRefName(h *hostTypeRef) string {
	if h.Typmod != nil && h.entry != nil {
		return hostTypmodName(h.entry, h.Typmod)
	}
	return h.Name
}

// applyTypmod coerces v, a value of host type e (or NULL), to typmod tm by typmod_apply
// (host-types.md §2.5). Its error is raised as a host function's is; a result its class cannot hold
// is the class's error (22003 for an integer, 22000 for a bytes(n) of the wrong width).
func (e *hostTypeEntry) applyTypmod(v Value, tm int32, explicit bool) (Value, error) {
	if v.kind != ValHost {
		return v, nil
	}
	if e.unavailable != "" {
		return Value{}, e.unavailableErr()
	}
	if e.isIntClass() {
		n, err := e.intTypmodApply(v.num, tm, explicit)
		if err != nil {
			return Value{}, err
		}
		if err := e.checkInt(n); err != nil {
			return Value{}, err
		}
		return hostIntValueOf(e, n), nil
	}
	if c, ok := v.hostCarried(); ok {
		// A float, decimal, interval or jsonb class's typmod_apply, over its class's built-in value
		// (builtin-registration.md §7 step 6c item 6d); a decimal result is checked against its
		// class's limits.
		r, err := e.classTypmodApply(c, tm, explicit)
		if err != nil {
			return Value{}, err
		}
		return bindCarried(hostClassValueOf(e, r), e)
	}
	body, err := e.typmodApply([]byte(v.str()), tm, explicit)
	if err != nil {
		return Value{}, err
	}
	if err := e.checkBytes(len(body)); err != nil {
		return Value{}, err
	}
	return hostValueOf(e, string(body)), nil
}

// hostTypmodNode wraps node, a value of host type e (or an array of one when array), in the explicit
// coercion to typmod tm (a cast or typed literal naming `e(m)`, host-types.md §2.5) — unless the
// expression already has that typmod (have, its deriveTypmod), which PostgreSQL does not re-apply.
func hostTypmodNode(node *rExpr, e *hostTypeEntry, tm *int32, have typmod, array bool) *rExpr {
	if tm == nil || node.kind == reConstNull || (have.Host != nil && *have.Host == *tm) {
		return node
	}
	ct := hostColType(e)
	if array {
		elem := ct
		ct = colType{Elem: &elem}
	}
	return &rExpr{kind: reHostTypmod, operand: node, castElem: &ct, cInt: int64(*tm), negated: true}
}

// hostTypmodEntry is the host type a reHostTypmod node coerces to.
func (e *rExpr) hostTypmodEntry() *hostTypeEntry {
	if e.castElem.Elem != nil {
		return e.castElem.Elem.Host
	}
	return e.castElem.Host
}

// evalHostTypmod evaluates a reHostTypmod node's coercion of v: one operator_eval per typmod_apply
// call — per non-NULL element of an array (cost.md §3, host-types.md §2.5).
func (e *rExpr) evalHostTypmod(v Value, m *costMeter) (Value, error) {
	h := e.hostTypmodEntry()
	tm := int32(e.cInt)
	if v.kind != ValArray {
		if v.kind == ValNull {
			return v, nil
		}
		m.Charge(costs.OperatorEval)
		return h.applyTypmod(v, tm, e.negated)
	}
	a := v.arrayVal()
	out := make([]Value, len(a.Elements))
	for i, el := range a.Elements {
		if el.kind == ValNull {
			out[i] = el
			continue
		}
		m.Charge(costs.OperatorEval)
		cv, err := h.applyTypmod(el, tm, e.negated)
		if err != nil {
			return Value{}, err
		}
		out[i] = cv
	}
	return arrayValueOf(&ArrayVal{Dims: a.Dims, Lbounds: a.Lbounds, Elements: out}), nil
}

// evalHostTypmodInput evaluates a reHostTypmod node over text (hostTypmodInputNode): its type's
// typmod input reads the text under the node's typmod, in session env when the input reads one —
// one operator_eval for the I/O cast and one for the typmod call (host-types.md §2.5).
func (e *rExpr) evalHostTypmodInput(v Value, env *evalEnv, m *costMeter) (Value, error) {
	h := e.hostTypmodEntry()
	m.Charge(2 * costs.OperatorEval)
	var iz *inputZone
	if h.typmodReadsSession {
		iz = env.exec.meteredInputZone(m)
	}
	return h.readTypmodInput(v.str(), int32(e.cInt), iz)
}

// hostTypmodInputNode is the cast of text node to host type e written with typmod tm when e has a
// typmod input (host-types.md §2.5): one reHostTypmod node over the text, which its typmod input reads
// (evalHostTypmodInput), in place of the I/O cast and typmod_apply.
func hostTypmodInputNode(node *rExpr, e *hostTypeEntry, tm int32) *rExpr {
	ct := hostColType(e)
	return &rExpr{kind: reHostTypmod, operand: node, castElem: &ct, cInt: int64(tm), negated: true}
}

// storeHostTypmod applies a declared typmod to a value stored into a host column, field, domain base
// or array element (explicit false), charging the statement's meter when the store has one.
func storeHostTypmod(v Value, e *hostTypeEntry, tm *int32, iz *inputZone) (Value, error) {
	if tm == nil || v.kind != ValHost {
		return v, nil
	}
	if iz != nil && iz.meter != nil {
		iz.meter.Charge(costs.OperatorEval)
	}
	return e.applyTypmod(v, *tm, false)
}

// hostKeyUse is a key column's host use when a class rule makes the class it stores in differ from
// its type's registered class (layout-classes.md §13.7 7i item 6). A probe value of the type — a
// constant, a parameter, an outer or sibling row's column — is keyed into the use's class, and one
// the class cannot hold matches nothing or moves its bound (probe). nil for every other key column,
// whose probes key by the value's own class as before.
type hostKeyUse struct {
	// carrier is the use's class carrier: an integer, carrierBytes for bytes(width), or carrierVarbytes
	// for varbytes.
	carrier scalarType
	width   int
}

// hostKeyUse is the key use of a bare host column of type t (nil unless its use's recorded class
// differs from its bound type's registered class).
func (t dataType) hostKeyUse() *hostKeyUse {
	if !t.hostPath() || t.Comp != nil || t.Array != nil || t.Range != nil || t.Record != nil || t.Enum != nil {
		return nil
	}
	h := t.Host
	e := h.entry
	if e == nil || e.unavailable != "" || (h.ClassCode == e.classCode && h.Width == e.width) {
		return nil
	}
	return &hostKeyUse{carrier: hostClassCarrier(hostClassOfCode[h.ClassCode]), width: int(h.Width)}
}

// probe keys v, a non-NULL value of the column's type, as the source of a bound term `col op v`
// (layout-classes.md §13.7 7i item 6). key is v's key in the use's class and inc the term's
// inclusivity there; empty reports a term no value of the class satisfies, drop one every value of
// the class satisfies (so it bounds nothing). A value the class holds keeps op's own inclusivity. For
// an integer class, an equality outside the range, a lower bound above it and an upper bound below it
// are empty; a lower bound below it and an upper bound above it drop. For bytes(n), an equality of
// another length is empty, and a bound b of another length moves whatever its inclusivity: a lower
// bound shorter than n to b ‖ 0x00… inclusive, a longer one to b[:n] exclusive; an upper bound
// shorter than n to b ‖ 0x00… exclusive, a longer one to b[:n] inclusive. Each keeps exactly the rows
// the value comparison keeps.
func (h *hostKeyUse) probe(v Value, op binaryOp) (key []byte, inc, empty, drop bool) {
	inc = op == opEq || op == opGe || op == opLe
	lower := op == opGt || op == opGe
	switch {
	case h.carrier.IsInteger():
		n := v.num
		if h.carrier.InRange(n) {
			return encodeInt(h.carrier, n), inc, false, false
		}
		above := n > 0
		switch {
		case op == opEq:
			return nil, inc, true, false
		case lower:
			return nil, inc, above, !above
		default:
			return nil, inc, !above, above
		}
	case h.carrier == carrierBytes:
		b := v.str()
		switch m := len(b); {
		case m == h.width:
			return []byte(b), inc, false, false
		case op == opEq:
			return nil, inc, true, false
		case m < h.width:
			key = make([]byte, h.width)
			copy(key, b)
			return key, lower, false, false
		default:
			return []byte(b[:h.width]), !lower, false, false
		}
	}
	// varbytes: every value fits, keyed as a varbytes body.
	return encodeTerminated([]byte(v.str())), inc, false, false
}

// fits reports whether the use's class holds v, a non-NULL value of the column's type: the only
// probe values an equality-only key (a GIN element, the scalar `=` GiST opclass) can match.
func (h *hostKeyUse) fits(v Value) bool {
	switch {
	case h.carrier.IsInteger():
		return h.carrier.InRange(v.num)
	case h.carrier == carrierBytes:
		return len(v.str()) == h.width
	}
	return true
}
