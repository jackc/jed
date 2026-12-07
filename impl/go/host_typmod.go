package jed

import "fmt"

// Host type modifiers (spec/design/host-types.md §2.5, layout-classes.md §13.5). A type registered
// WithTypmod / WithIntTypmod takes PostgreSQL's typmod: `bounded(3)` runs typmod_in over the written
// modifiers to an int32, which a declared use records in its type (hostTypeRef.Typmod, persisted in
// the descriptor, §8) and an expression carries in its typmod (typmod.Host). typmod_apply coerces a
// value to it where PostgreSQL applies a length coercion: a store into a column, field, domain base
// or array element declared with it (explicit false), and an explicit cast or typed literal naming
// it (explicit true, the reHostTypmod node). Comparison, unification and matching ignore it.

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
	var mods []int64
	if tm.Precision != nil {
		mods = append(mods, *tm.Precision)
	}
	if tm.Scale != nil {
		mods = append(mods, *tm.Scale)
	}
	v, err := e.typmodIn(mods)
	if err != nil {
		if ee, ok := err.(*EngineError); ok {
			return nil, ee
		}
		return nil, newError(InvalidParameterValue, "invalid type modifier for type "+e.name)
	}
	if v < 0 {
		return nil, newError(InvalidParameterValue, fmt.Sprintf("typmod_in for type %s returned a negative typmod", e.name))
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
