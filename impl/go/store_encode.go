package jed

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

// Value storage coercion, key encoding, and foreign-key probing — the seam between the
// resolved/evaluated Value world and the on-disk byte world (CLAUDE.md §5, §8). This file holds:
// assignPlan (a resolved UPDATE assignment re-check); storeValue and its container helpers
// (storeRange/storeArray/storeComposite) that coerce a Value to a column's declared type before it
// is written; the order-preserving key encoders (encodeKeyValue/encodeTypedKey/encodeArrayKey,
// spec/design/encoding.md); and foreign-key existence probing (fkProbe/fkProbeHits/
// fkChildReferences/fkReferencers, spec/design/constraints.md §6). Extracted verbatim from
// executor.go (no behavior change) as the first step of splitting the monolithic executor into
// focused modules.

// assignPlan is a resolved UPDATE assignment: the target column index, its type and
// nullability for re-checking, and the resolved RHS expression (evaluated against the
// old row).
type assignPlan struct {
	idx    int
	name   string
	target scalarType
	// typmod is the column's typmod — UPDATE re-coerces the new value exactly like INSERT (a varchar(n)
	// over-length 22001 / trailing-space truncate, a numeric(p,s) rescale, a timestamp(p) rounding, an
	// interval qualifier cut).
	typmod  typmod
	notNull bool
	source  *rExpr
	// colType is the resolved ColType for a NON-scalar column — when set, check stores through
	// coerceForStore; nil for a scalar column, which stays on the storeValue fast path. Composite
	// columns reach this only through SET col = DEFAULT; ordinary composite assignment is deferred.
	colType *colType
	// domain is the column's domain check plan (spec/design/domain.md §4), applied after check.
	domain *domainPlan
}

// applyAssignDomain applies an assignment's domain plan, if any, to its checked value.
func (db *engine) applyAssignDomain(p assignPlan, v Value, rng *stmtRng, meter *costMeter) error {
	if p.domain == nil {
		return nil
	}
	return db.applyDomainPlan(p.domain, v, rng, meter)
}

// check type-checks + coerces a candidate value against this column — the same store path INSERT
// uses (NULL into NOT NULL → 23502; an integer out of range → 22003; an integer into a decimal
// column widens to the typmod; a decimal rounds to scale; a boolean into a boolean column is
// accepted as-is; a range/array re-coerces its elements). The resolver proved the value's family
// is assignable.
func (p assignPlan) check(v Value, iz *inputZone) (Value, error) {
	if p.colType != nil {
		return coerceForStore(v, *p.colType, p.typmod, p.notNull, p.name, iz)
	}
	return storeValue(v, p.target, p.typmod, p.notNull, p.name, iz)
}

// storeValue coerces a value into a column for storage (shared by INSERT and UPDATE). NULL
// honours NOT NULL (23502); an integer into an integer column is range-checked (22003); an
// integer into a decimal column widens (int→decimal) then coerces to the typmod; a decimal into
// a decimal column coerces to the typmod (rounds to scale, precision-checks → 22003); a
// cross-family value (decimal→int, text→int, etc.) is a 42804 (decimal→int is explicit-CAST only).
func storeValue(v Value, colTy scalarType, tm typmod, notNull bool, colName string, iz *inputZone) (Value, error) {
	decTypmod := tm.Decimal
	varcharLen := tm.VarcharLen
	switch v.kind {
	case ValNull:
		if notNull {
			return Value{}, newNotNullViolation(colName)
		}
		return NullValue(), nil
	case ValInt:
		if colTy.IsInteger() {
			if !colTy.InRange(v.num) {
				return Value{}, overflowErr(colTy)
			}
			return IntValue(v.num), nil
		}
		if colTy.IsDecimal() {
			d, err := coerceDecimal(decimalFromInt64(v.num), decTypmod)
			if err != nil {
				return Value{}, err
			}
			return DecimalValue(d), nil
		}
		if colTy.IsFloat() {
			// An integer stores into a float column by its implicit cast (spec/design/float.md §6):
			// the nearest binary32 / binary64.
			if colTy.IsFloat32() {
				return Float32Value(intToFloat32(v.num)), nil
			}
			return Float64Value(intToFloat64(v.num)), nil
		}
		return Value{}, typeError("cannot store an integer value in " + colTy.CanonicalName() + " column " + colName)
	case ValDecimal:
		if colTy.IsDecimal() {
			d, err := coerceDecimal(*v.decimal(), decTypmod)
			if err != nil {
				return Value{}, err
			}
			return DecimalValue(d), nil
		}
		if colTy.IsFloat() {
			// A decimal stores into a float column by its implicit cast (decimal→float at the width,
			// ties-to-even — float.md §6); a value beyond the width's range, or a non-zero one that
			// rounds to zero, traps 22003.
			if colTy.IsFloat32() {
				f, err := decimalToFloat32(*v.decimal())
				if err != nil {
					return Value{}, err
				}
				return Float32Value(f), nil
			}
			f, err := decimalToFloat64(*v.decimal())
			if err != nil {
				return Value{}, err
			}
			return Float64Value(f), nil
		}
		return Value{}, typeError("cannot store a decimal value in " + colTy.CanonicalName() + " column " + colName)
	case ValBpchar:
		// A bpchar value (spec/design/bpchar.md §3/§6): into a bpchar column it takes the char(n)
		// assignment rule; into a text / varchar column it is stripped (the implicit bpchar → text
		// cast), then the varchar rule applies. Any other column is 42804.
		if colTy.IsBpchar() {
			s, err := coerceBpcharStore(v.str(), varcharLen, colName)
			if err != nil {
				return Value{}, err
			}
			return bpcharValue(s), nil
		}
		if colTy.IsText() {
			s, err := coerceVarcharStore(bpcharTrim(v.str()), varcharLen, colName)
			if err != nil {
				return Value{}, err
			}
			return TextValue(s), nil
		}
		return Value{}, typeError("cannot store a bpchar value in " + colTy.CanonicalName() + " column " + colName)
	case ValText:
		if colTy.IsText() {
			// A varchar(n) column enforces its length on store (assignment semantics): over-length
			// traps 22001, unless the excess is all spaces (truncate) — spec/design/types.md §15.
			s, err := coerceVarcharStore(v.str(), varcharLen, colName)
			if err != nil {
				return Value{}, err
			}
			return TextValue(s), nil
		}
		if colTy.IsBpchar() {
			// text → bpchar keeps the value; a char(n) column pads it (bpchar.md §3).
			s, err := coerceBpcharStore(v.str(), varcharLen, colName)
			if err != nil {
				return Value{}, err
			}
			return bpcharValue(s), nil
		}
		if colTy.IsFloat() {
			// A string literal adapts to a float column via float's input parse (the float8in
			// spellings — sign/digits/e-notation/Infinity/NaN; spec/design/float.md §4). Malformed
			// input traps 22P02, out of range 22003. So `INSERT ... VALUES ('NaN')` works (a bare
			// decimal literal cannot spell NaN/Infinity).
			f, err := parseFloatLiteral(v.str(), colTy)
			if err != nil {
				return Value{}, err
			}
			if colTy.IsFloat32() {
				return Float32Value(float32(f)), nil
			}
			return Float64Value(f), nil
		}
		if colTy.IsInterval() {
			// A string literal adapts to an interval column (spec/design/interval.md);
			// malformed input traps 22007, an out-of-range field 22008. A qualified column reads it
			// under its qualifier and cuts it (§6.1).
			iv, err := parseIntervalTypmod(v.str(), tm.Temporal)
			if err != nil {
				return Value{}, err
			}
			return IntervalValue(iv), nil
		}
		return Value{}, typeError("cannot store a text value in " + colTy.CanonicalName() + " column " + colName)
	case ValTimestamp:
		return Value{}, typeError("cannot store a timestamp value in " + colTy.CanonicalName() + " column " + colName)
	case ValTimestamptz:
		return Value{}, typeError("cannot store a timestamptz value in " + colTy.CanonicalName() + " column " + colName)
	case ValDate:
		return Value{}, typeError("cannot store a date value in " + colTy.CanonicalName() + " column " + colName)
	case ValTime:
		return Value{}, typeError("cannot store a time value in " + colTy.CanonicalName() + " column " + colName)
	case ValInterval:
		if colTy.IsInterval() {
			if tm.Temporal == nil {
				return v, nil
			}
			iv, err := adjustIntervalForTypmod(v.interval(), *tm.Temporal)
			if err != nil {
				return Value{}, err
			}
			return IntervalValue(iv), nil
		}
		return Value{}, typeError("cannot store an interval value in " + colTy.CanonicalName() + " column " + colName)
	case ValFloat32:
		if colTy.IsFloat32() {
			return v, nil
		}
		if colTy.IsFloat64() {
			// f32 → f64 column is the implicit, lossless widen (§2).
			return Float64Value(float64(v.f32())), nil
		}
		return Value{}, typeError("cannot store a f32 value in " + colTy.CanonicalName() + " column " + colName)
	case ValFloat64:
		if colTy.IsFloat64() {
			return v, nil
		}
		if colTy.IsFloat32() {
			// f64 → f32 column is PostgreSQL's assignment cast: nearest binary32, 22003 beyond the
			// binary32 range or on underflow (float.md §6).
			r, err := float64ToFloat32(v.f64())
			if err != nil {
				return Value{}, err
			}
			return Float32Value(r), nil
		}
		return Value{}, typeError("cannot store a f64 value in " + colTy.CanonicalName() + " column " + colName)
	case ValJSON:
		// A json value stores into a json column (storeInline); json → jsonb remains explicit-only.
		return Value{}, typeError("cannot store a json value in " + colTy.CanonicalName() + " column " + colName)
	case ValJSONPath:
		// A jsonpath value stores into a jsonpath column (storeInline).
		return Value{}, typeError("cannot store a jsonpath value in " + colTy.CanonicalName() + " column " + colName)
	case ValJSONB:
		// A jsonb value stores into a jsonb column (storeInline).
		return Value{}, typeError("cannot store a jsonb value in " + colTy.CanonicalName() + " column " + colName)
	case ValEnum:
		// An enum never assigns to a scalar column: enum → text is an explicit cast (enum.md §2).
		return Value{}, typeError("cannot store an enum value in " + colTy.CanonicalName() + " column " + colName)
	case ValHost:
		// A host value assigns only through a registered assignment cast, applied at resolve.
		return Value{}, typeError("cannot store a " + v.hostType().name + " value in " + colTy.CanonicalName() + " column " + colName)
	default: // ValBool
		if colTy.IsBool() {
			return BoolValue(v.boolVal()), nil
		}
		return Value{}, typeError("cannot store a boolean value in " + colTy.CanonicalName() + " column " + colName)
	}
}

// coerceForStore coerces a value into a column of resolved type ty for storage
// (spec/design/composite.md §4): a scalar dispatches to storeValue; a composite to storeComposite.
func coerceForStore(v Value, ty colType, tm typmod, notNull bool, colName string, iz *inputZone) (Value, error) {
	if ty.Elem != nil {
		if e := ty.Elem.Host; v.kind == ValText && e != nil && e.hasTypmodInput() {
			// An array literal of a host element with a typmod input (materializeInsertValue): each
			// element read under the declared typmod, in place of its input and typmod_apply
			// (host-types.md §2.5); with no typmod declared, read and stored as any array literal.
			if tm.Host == nil {
				a, err := coerceStringToArray(v.str(), *ty.Elem, iz)
				if err != nil {
					return Value{}, err
				}
				return storeArray(a, *ty.Elem, tm, notNull, colName, iz)
			}
			return coerceStringToArrayUnder(v.str(), *ty.Elem, tm.Host, iz)
		}
		return storeArray(v, *ty.Elem, tm, notNull, colName, iz)
	}
	if ty.RangeElem != nil {
		return storeRange(v, *ty.RangeElem, notNull, colName, iz)
	}
	if ty.Composite {
		return storeComposite(v, ty.Name, ty.Fields, notNull, colName, iz)
	}
	if ty.Enum != nil {
		return storeEnum(v, ty.Enum, notNull, colName)
	}
	if ty.Host != nil {
		if v.kind == ValText && ty.Host.typmodInput != nil && tm != (typmod{}) && ty.Host.unavailable == "" {
			// A string read under the declared typmod (an interval under its qualifier,
			// interval.md §6.1), not read and then cut.
			return ty.Host.typmodInput(v.str(), tm)
		}
		if v.kind == ValText && tm.Host != nil && ty.Host.hasTypmodInput() {
			// A host type's typmod input reads the string under the declared typmod, in place of its
			// input and the store's typmod_apply (host-types.md §2.5), charged as that call.
			if iz != nil && iz.meter != nil {
				iz.meter.Charge(costs.OperatorEval)
			}
			return ty.Host.readTypmodInput(v.str(), *tm.Host, iz)
		}
		v, err := storeHost(v, ty.Host, notNull, colName, iz)
		if err == nil && ty.Host.inlineTypmod != nil && v.kind != ValNull {
			// A built-in's own typmod (time(p)), its codec's rule.
			return ty.Host.applyInlineTypmod(v, tm)
		}
		if err != nil || tm.Host == nil {
			return v, err
		}
		// A declared typmod (host-types.md §2.5): the store's typmod_apply, explicit false.
		v, err = storeHostTypmod(v, ty.Host, tm.Host, iz)
		if err != nil || ty.Host.classRule == nil {
			return v, err
		}
		// Its result must fit the class the use stores in (layout-classes.md §13.7 7i item 5).
		return v, ty.checkHostUse(v)
	}
	return storeValue(v, ty.Scalar, tm, notNull, colName, iz)
}

// storeHost coerces a value into a host-type column (spec/design/host-types.md §3): NULL honours
// NOT NULL (23502); a host value of the column's type is taken; a text value — a bound parameter —
// is read by the type's input (22P02); any other value, another host type's included, is the
// built-in store mismatch 42804 (layout-classes.md §13.1).
// An unavailable type is XX002 (§9). iz is the session a text value is read in (nil: none).
func storeHost(v Value, e *hostTypeEntry, notNull bool, colName string, iz *inputZone) (Value, error) {
	if e.unavailable != "" {
		return Value{}, e.unavailableErr()
	}
	if e.inline {
		return storeInline(v, e, notNull, colName, iz)
	}
	switch v.kind {
	case ValNull:
		if notNull {
			return Value{}, newNotNullViolation(colName)
		}
		return NullValue(), nil
	case ValHost:
		if v.num == byteaHostID && e == byteaHostType && v.isBytea() {
			return v, nil
		}
		t := v.hostType()
		if t == e {
			return v, nil
		}
		if t.name != e.name {
			return Value{}, typeError("cannot store " + storedValueNoun(v) + " value in " + e.name + " column " + colName)
		}
		return bindHost(v, e)
	case ValText:
		// A STABLE input reads the store's session (host-types.md §5.1).
		return parseHostIn(e, v.str(), iz)
	default:
		return Value{}, typeError("cannot store " + storedValueNoun(v) + " value in " + e.name + " column " + colName)
	}
}

// storeInline is storeHost for a built-in type with no scalar member whose values are inline (json,
// builtin-registration.md §3.6 item 5): NULL honours NOT NULL (23502); a value of its inline kind is
// taken; a text value (a bound parameter, an adapted literal) is read by its input (22P02); a value
// of a type with a casts.toml assignment cast into it (jsonb → json, json.md §6.1, admitted at
// resolve by inlineAssignable) is converted by that I/O cast, its text read by the input; any other
// value is the store mismatch 42804. A text value is read in session iz (parseHostIn: jsonpath's
// compile reads its casing table, jsonpath.md §1).
func storeInline(v Value, e *hostTypeEntry, notNull bool, colName string, iz *inputZone) (Value, error) {
	switch v.kind {
	case ValNull:
		if notNull {
			return Value{}, newNotNullViolation(colName)
		}
		return NullValue(), nil
	case e.valueKind:
		return v, nil
	case ValText:
		return parseHostIn(e, v.str(), iz)
	}
	if src := inlineEntryOf(v); src != nil {
		if c, ok := preloadedCasts[castKeyOf(hostSig(src), hostSig(e))]; ok && c.appliesIn(CastAssignment) {
			return parseHost(e, v.String())
		}
	}
	return Value{}, typeError("cannot store " + storedValueNoun(v) + " value in " + e.name + " column " + colName)
}

// storedValueNoun names a scalar value's type in a store mismatch, as storeValue's arms do ("an
// integer", "a uuid"), so a host column reports a mismatch as a built-in column does
// (layout-classes.md §13.1).
func storedValueNoun(v Value) string {
	switch v.kind {
	case ValInt:
		return "an integer"
	case ValDecimal:
		return "a decimal"
	case ValBpchar:
		return "a bpchar"
	case ValText:
		return "a text"
	case ValTimestamp:
		return "a timestamp"
	case ValTimestamptz:
		return "a timestamptz"
	case ValDate:
		return "a date"
	case ValTime:
		return "a time"
	case ValInterval:
		return "an interval"
	case ValFloat32:
		return "a f32"
	case ValFloat64:
		return "a f64"
	case ValJSON:
		return "a json"
	case ValJSONB:
		return "a jsonb"
	case ValJSONPath:
		return "a jsonpath"
	case ValEnum:
		return "an enum"
	case ValHost:
		return "a " + v.hostType().name
	case ValBool:
		return "a boolean"
	}
	return "a non-scalar"
}

// storeEnum coerces a value into an enum column (spec/design/enum.md §2): NULL honours NOT NULL
// (23502); an enum value of the column's type is mapped to the type's shared label entry (a value the
// resolver typed for this enum always names one); a text value — a bound parameter, PostgreSQL's
// text-format parameter — is read by enum_in (22P02 for no such label); any other value is a 42804.
func storeEnum(v Value, t *enumType, notNull bool, colName string) (Value, error) {
	switch v.kind {
	case ValNull:
		if notNull {
			return Value{}, newNotNullViolation(colName)
		}
		return NullValue(), nil
	case ValEnum:
		e := v.enumLabel()
		if entry := t.byKey(e.SortKey); entry != nil && entry.Label == e.Label {
			return enumValue(entry), nil
		}
		return Value{}, typeError("cannot store a value of another enum type in enum column " + colName + " (type " + t.Name + ")")
	case ValText:
		l, err := t.parse(v.str())
		if err != nil {
			return Value{}, err
		}
		return enumValue(l), nil
	default:
		return Value{}, typeError("cannot store a non-enum value in enum column " + colName + " (type " + t.Name + ")")
	}
}

// storeRange coerces a value into a RANGE column (spec/design/ranges.md §4): NULL honours NOT NULL
// (23502); a ValRange is already canonical + element-typed by the resolver (the literal/cast path
// canonicalized it), so each present bound is re-coerced to the element type as a belt-and-suspenders
// identity (an unconstrained scalar coercion — no typmod, NULL-tolerant) and the value passes through;
// any other value is a 42804.
func storeRange(v Value, elem colType, notNull bool, colName string, iz *inputZone) (Value, error) {
	switch v.kind {
	case ValNull:
		if notNull {
			return Value{}, newNotNullViolation(colName)
		}
		return NullValue(), nil
	case ValRange:
		rv := v.rangeVal()
		if rv.Empty {
			return RangeValue(rv), nil
		}
		// Coerce each finite bound to the element type (identity for an already-typed bound; an
		// infinite bound is nil and skipped). Bounds are never NULL here — a nil bound is infinite,
		// not NULL — so the element store is never NOT NULL.
		coerce := func(b *Value) (*Value, error) {
			if b == nil {
				return nil, nil
			}
			cv, err := coerceForStore(*b, elem, typmod{}, false, colName, iz)
			if err != nil {
				return nil, err
			}
			return &cv, nil
		}
		lower, err := coerce(rv.Lower)
		if err != nil {
			return Value{}, err
		}
		upper, err := coerce(rv.Upper)
		if err != nil {
			return Value{}, err
		}
		return RangeValue(&RangeVal{
			Empty:    false,
			Lower:    lower,
			Upper:    upper,
			LowerInc: rv.LowerInc,
			UpperInc: rv.UpperInc,
		}), nil
	default:
		return Value{}, typeError("cannot store a non-range value in range column " + colName)
	}
}

// storeArray coerces a value into an ARRAY column (spec/design/array.md §4): NULL honours NOT NULL
// (23502); a ValArray coerces each element to the declared element type and the array's element
// typmod tm (array.md §13 — the assignment rule) via coerceForStore (a NULL element is allowed —
// array elements are nullable). Any other value is a 42804.
func storeArray(v Value, elem colType, tm typmod, notNull bool, colName string, iz *inputZone) (Value, error) {
	switch v.kind {
	case ValNull:
		if notNull {
			return Value{}, newNotNullViolation(colName)
		}
		return NullValue(), nil
	case ValArray:
		a := v.arrayVal()
		out := make([]Value, len(a.Elements))
		for i, el := range a.Elements {
			// Elements are nullable (notNull = false) and take the array's element typmod.
			cv, err := coerceForStore(el, elem, tm, false, colName, iz)
			if err != nil {
				return Value{}, err
			}
			out[i] = cv
		}
		return arrayValueOf(&ArrayVal{Dims: a.Dims, Lbounds: a.Lbounds, Elements: out}), nil
	default:
		return Value{}, typeError("cannot store a non-array value in array column " + colName)
	}
}

// storeComposite coerces a value into a COMPOSITE column (spec/design/composite.md §4): NULL honours
// NOT NULL (23502); a composite must have exactly the declared field count (42804) and each field is
// coerced to its declared field type via coerceForStore (recursing); any other value is a 42804. A
// NULL field of a NOT NULL composite field traps 23502.
func storeComposite(v Value, typeName string, fields []colField, notNull bool, colName string, iz *inputZone) (Value, error) {
	switch v.kind {
	case ValNull:
		if notNull {
			return Value{}, newNotNullViolation(colName)
		}
		return NullValue(), nil
	case ValComposite:
		vals := *v.composite()
		if len(vals) != len(fields) {
			return Value{}, newError(DatatypeMismatch, fmt.Sprintf(
				"row has %d fields but composite type %s has %d", len(vals), typeName, len(fields),
			)).noHint()
		}
		out := make([]Value, len(vals))
		for i, f := range fields {
			cv, err := coerceForStore(vals[i], f.Type, colFieldTypmod(&f), f.NotNull, f.Name, iz)
			if err != nil {
				return Value{}, err
			}
			out[i] = cv
		}
		return CompositeValue(out), nil
	default:
		return Value{}, typeError(fmt.Sprintf(
			"cannot store a non-record value in composite column %s (type %s)", colName, typeName,
		))
	}
}

// coerceDecimal coerces a decimal into a column's typmod: round to the declared scale and
// precision-check (22003) for numeric(p,s); for an unconstrained numeric column just cap-check.
func coerceDecimal(d Decimal, typmod *decimalTypmod) (Decimal, error) {
	if typmod != nil {
		return d.coerceToTypmod(uint32(typmod.Precision), int32(typmod.Scale))
	}
	return d.checkCap()
}

// castArrayTypmod applies an array's element typmod to every non-NULL element under the
// EXPLICIT-CAST rule (spec/design/array.md §13): a decimal rounds to numeric(p,s) (22003 past p), a
// text cuts to varchar(n) code points (never 22001), a timestamp rounds and an interval is cut and
// rounded. The shape and NULL elements are kept; a non-array value (NULL) passes through.
func castArrayTypmod(v Value, tm typmod) (Value, error) {
	if tm == (typmod{}) || v.kind != ValArray {
		return v, nil
	}
	a := v.arrayVal()
	out := make([]Value, len(a.Elements))
	for i, el := range a.Elements {
		switch {
		case el.kind == ValDecimal && tm.Decimal != nil:
			d, err := coerceDecimal(*el.decimal(), tm.Decimal)
			if err != nil {
				return Value{}, err
			}
			out[i] = DecimalValue(d)
		case el.kind == ValText && tm.VarcharLen != nil:
			out[i] = TextValue(truncateToChars(el.str(), int(*tm.VarcharLen)))
		case el.kind == ValBpchar && tm.VarcharLen != nil:
			// A char(n) element pads or cuts to n (bpchar.md §3, explicit rule).
			out[i] = bpcharValue(bpcharCastToLen(el.str(), int(*tm.VarcharLen)))
		case el.kind == ValTimestamp || el.kind == ValTimestamptz:
			m, err := adjustTimestampTypmod(el.num, tm.Temporal)
			if err != nil {
				return Value{}, err
			}
			if el.kind == ValTimestamp {
				out[i] = TimestampValue(m)
			} else {
				out[i] = TimestamptzValue(m)
			}
		case el.kind == ValInterval:
			iv, err := adjustIntervalTypmod(el.interval(), tm.Temporal)
			if err != nil {
				return Value{}, err
			}
			out[i] = IntervalValue(iv)
		case el.kind == ValTime:
			out[i] = TimeValue(adjustTimeTypmod(el.num, tm.Temporal))
		default:
			out[i] = el
		}
	}
	return arrayValueOf(&ArrayVal{Dims: a.Dims, Lbounds: a.Lbounds, Elements: out}), nil
}

// truncateToChars truncates a text value to at most n code points (the explicit varchar(n) cast
// rule — spec/design/types.md §15). Cuts on a code-point boundary, never mid-byte; a string already
// within n is returned unchanged.
func truncateToChars(s string, n int) string {
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

// bpcharCastToLen pads or cuts a bpchar value to exactly n code points — the explicit `::char(n)`
// cast rule (spec/design/bpchar.md §3): a shorter value gains trailing spaces, a longer one is cut.
func bpcharCastToLen(s string, n int) string {
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return padToChars(s, n)
}

// padToChars is s followed by spaces up to n code points (unchanged when it already has n or more).
func padToChars(s string, n int) string {
	l := utf8.RuneCountInString(s)
	if l >= n {
		return s
	}
	return s + strings.Repeat(" ", n-l)
}

// coerceBpcharStore coerces a value into a char(n) column/field for STORAGE — the assignment rule
// (spec/design/bpchar.md §3): shorter than n pads with spaces; longer traps 22001 unless every excess
// code point is a space, then it is cut to n. A nil length (an unbounded bpchar) stores the value
// unchanged.
func coerceBpcharStore(s string, length *uint32, colName string) (string, error) {
	if length == nil {
		return s, nil
	}
	n := int(*length)
	count := 0
	cut := -1
	for i := range s {
		if count == n {
			cut = i
			break
		}
		count++
	}
	if cut < 0 {
		return padToChars(s, n), nil
	}
	for _, c := range s[cut:] {
		if c != ' ' {
			return "", newError(StringDataRightTruncation, fmt.Sprintf("value too long for type character(%d) in column %s", n, colName)).withDataType(fmt.Sprintf("bpchar(%d)", n)).withColumn(colName)
		}
	}
	return s[:cut], nil
}

// coerceVarcharStore coerces a text value into a varchar(n) column/field for STORAGE (the
// assignment rule — spec/design/types.md §15): a value longer than n code points traps 22001,
// UNLESS every excess code point is a space (U+0020), in which case it is silently truncated to n
// (the SQL-standard trailing-space exception PostgreSQL implements). A nil varcharLen (an unbounded
// text column) passes the value through unchanged.
func coerceVarcharStore(s string, varcharLen *uint32, colName string) (string, error) {
	if varcharLen == nil {
		return s, nil
	}
	n := int(*varcharLen)
	// Find the byte offset of the (n+1)-th code point, if any; if there is none the value fits.
	count := 0
	cut := -1
	for i := range s {
		if count == n {
			cut = i
			break
		}
		count++
	}
	if cut < 0 {
		return s, nil // within n code points
	}
	for _, c := range s[cut:] {
		if c != ' ' {
			return "", newError(StringDataRightTruncation, fmt.Sprintf("value too long for type varchar(%d) in column %s", n, colName)).withDataType(fmt.Sprintf("varchar(%d)", n)).withColumn(colName)
		}
	}
	return s[:cut], nil
}

// literalToValue wraps a parsed literal as a runtime value (type-check/coercion is storeValue).
func literalToValue(lit literal) Value {
	switch lit.Kind {
	case literalNull:
		return NullValue()
	case literalInt:
		return IntValue(lit.Int)
	case literalBool:
		return BoolValue(lit.Bool)
	case literalText:
		return TextValue(lit.Str)
	default: // LiteralDecimal
		return DecimalValue(lit.Dec)
	}
}

// materializeInsertValue materializes one INSERT VALUES slot into a Value against the column's
// resolved ColType (spec/design/composite.md §1/§4): a scalar slot is a literal or a bound $N; a
// composite slot is a ROW(...) whose fields recurse against the composite's field types, or a bound
// $N. The result is then fully coerced/range-checked by coerceForStore. DEFAULT is handled by the
// caller at the top level (it is not a valid field inside a ROW(...)).
func materializeInsertValue(iv insertValue, ty colType, bound []Value, iz *inputZone) (Value, error) {
	if ty.Elem != nil {
		switch {
		case iv.IsExpr:
			// Only a top-level slot is a general expression; the caller evaluates it.
			panic("a VALUES expression slot is evaluated by the caller")
		case iv.IsArray:
			if err := checkArraySize(len(iv.Array)); err != nil {
				return Value{}, err
			}
			// ARRAY[e, …]: a nested constructor (an element is itself ARRAY[…]) stacks the sub-arrays
			// into a higher dimension (mirrors the evaluator's buildNestedArray, spec/design/array.md
			// §4); otherwise each element materializes against the element type into a flat 1-D array.
			// A scalar mixed with an array sub-element errors 42804 (materialized against the array
			// type), matching PG.
			nested := false
			for i := range iv.Array {
				if iv.Array[i].IsArray {
					nested = true
					break
				}
			}
			if nested {
				subs := make([]Value, len(iv.Array))
				for i := range iv.Array {
					sv, err := materializeInsertValue(iv.Array[i], ty, bound, iz)
					if err != nil {
						return Value{}, err
					}
					subs[i] = sv
				}
				return buildNestedArray(subs)
			}
			vals := make([]Value, len(iv.Array))
			for i := range iv.Array {
				ev, err := materializeInsertValue(iv.Array[i], *ty.Elem, bound, iz)
				if err != nil {
					return Value{}, err
				}
				vals[i] = ev
			}
			return ArrayValue(vals), nil
		case iv.IsParam:
			return bound[int(iv.Param)-1], nil
		case iv.IsRow:
			return Value{}, typeError("cannot assign a record value to an array column")
		case iv.IsDefault:
			return Value{}, newError(SyntaxError, "DEFAULT is not allowed inside ARRAY[...]")
		case iv.Lit.Kind == literalText:
			// A bare string literal adapts to the array context via array_in (the same
			// string-adapts-to-context rule bytea/uuid use — spec/design/array.md §7). A host element
			// with a typmod input is read under the column's typmod, by coerceForStore, which has it.
			if e := ty.Elem.Host; e != nil && e.hasTypmodInput() {
				return TextValue(iv.Lit.Str), nil
			}
			return coerceStringToArray(iv.Lit.Str, *ty.Elem, iz)
		case iv.Lit.Kind == literalNull:
			return NullValue(), nil
		default:
			return Value{}, typeError("cannot assign a scalar value to an array column")
		}
	}
	if ty.RangeElem != nil {
		// A range column's element is always a scalar; the descriptor (for canonicalization) is
		// re-derived from it (spec/design/ranges.md §3/§4).
		elem, ok := rangeElemOfCol(*ty.RangeElem)
		if !ok {
			panic("a range column's element always has a range type")
		}
		desc := elem.desc()
		switch {
		case iv.IsExpr:
			// Only a top-level slot is a general expression; the caller evaluates it.
			panic("a VALUES expression slot is evaluated by the caller")
		case iv.IsParam:
			return bound[int(iv.Param)-1], nil
		case iv.IsRow:
			return Value{}, typeError("cannot assign a record value to a range column")
		case iv.IsArray:
			return Value{}, typeError("cannot assign an array value to a range column")
		case iv.IsDefault:
			return Value{}, newError(SyntaxError, "DEFAULT is not allowed inside ROW(...)")
		case iv.Lit.Kind == literalText:
			// A bare string literal adapts to the range context via range_in (the same
			// string-adapts-to-context rule array/bytea/uuid use — spec/design/ranges.md §5).
			rv, err := coerceStringToRange(iv.Lit.Str, desc, iz)
			if err != nil {
				return Value{}, err
			}
			return RangeValue(rv), nil
		case iv.Lit.Kind == literalNull:
			return NullValue(), nil
		default:
			return Value{}, typeError("cannot assign a scalar value to a range column")
		}
	}
	if ty.Enum != nil {
		// An enum slot (spec/design/enum.md §2): a string literal adapts through enum_in, a bare NULL
		// is the enum's NULL, a bound $N passes to the column coercion.
		switch {
		case iv.IsExpr:
			panic("a VALUES expression slot is evaluated by the caller")
		case iv.IsParam:
			return bound[int(iv.Param)-1], nil
		case iv.IsDefault:
			return Value{}, newError(SyntaxError, "DEFAULT is not allowed inside ROW(...)")
		case iv.IsArray:
			return Value{}, typeError("cannot assign an array value to enum column (type " + ty.Enum.Name + ")")
		case iv.IsRow:
			return Value{}, typeError("cannot assign a non-enum value to enum column (type " + ty.Enum.Name + ")")
		case iv.Lit.Kind == literalNull:
			return NullValue(), nil
		case iv.Lit.Kind == literalText:
			l, err := ty.Enum.parse(iv.Lit.Str)
			if err != nil {
				return Value{}, err
			}
			return enumValue(l), nil
		default:
			return Value{}, typeError("cannot assign a non-enum value to enum column (type " + ty.Enum.Name + ")")
		}
	}
	if !ty.Composite {
		switch {
		case iv.IsExpr:
			// Only a top-level slot is a general expression; the caller evaluates it.
			panic("a VALUES expression slot is evaluated by the caller")
		case iv.IsDefault:
			return Value{}, newError(SyntaxError, "DEFAULT is not allowed inside ROW(...)")
		case iv.IsRow:
			return Value{}, typeError("cannot assign a record value to a " + ty.Scalar.CanonicalName() + " field")
		case iv.IsArray:
			return Value{}, typeError("cannot assign an array value to a " + ty.Scalar.CanonicalName() + " field")
		case iv.IsParam:
			return bound[int(iv.Param)-1], nil
		default:
			return literalToValue(iv.Lit), nil
		}
	}
	switch {
	case iv.IsExpr:
		// Only a top-level slot is a general expression; the caller evaluates it.
		panic("a VALUES expression slot is evaluated by the caller")
	case iv.IsRow:
		if len(iv.Row) != len(ty.Fields) {
			// PostgreSQL's 42846 "cannot cast type record to T" (composite.md §12).
			return Value{}, newError(CannotCoerce, fmt.Sprintf(
				"ROW has %d fields but composite type %s has %d", len(iv.Row), ty.Name, len(ty.Fields),
			)).noHint()
		}
		vals := make([]Value, len(ty.Fields))
		for i, f := range ty.Fields {
			fv, err := materializeInsertValue(iv.Row[i], f.Type, bound, iz)
			if err != nil {
				return Value{}, err
			}
			vals[i] = fv
		}
		return CompositeValue(vals), nil
	case iv.IsParam:
		return bound[int(iv.Param)-1], nil
	case iv.IsArray:
		return Value{}, typeError("cannot assign an array value to composite column (type " + ty.Name + ")")
	case iv.IsDefault:
		return Value{}, newError(SyntaxError, "DEFAULT is not allowed inside ROW(...)")
	case iv.Lit.Kind == literalNull:
		// A bare NULL adapts to the composite as its whole-value NULL, and a bare string literal
		// adapts via record_in — the same unknown-literal-adapts-to-context rule the array/range
		// arms and the scalar slots follow (spec/design/composite.md §8).
		return NullValue(), nil
	case iv.Lit.Kind == literalText:
		return coerceRecordTextToValue(iv.Lit.Str, ty, iz)
	default:
		return Value{}, typeError("cannot assign a scalar value to composite column (type " + ty.Name + ")")
	}
}

// coerceStringToArray parses a text array literal into a ValArray against the element ColType via
// array_in (spec/design/array.md §7): each token is coerced to the element type (an unquoted NULL
// token → NULL element). A malformed literal is 22P02.
func coerceStringToArray(s string, elem colType, iz *inputZone) (Value, error) {
	return coerceStringToArrayUnder(s, elem, nil, iz)
}

// coerceStringToArrayUnder is coerceStringToArray with a host element read under the host typmod tm
// (nil: none) by its type's typmod input, when it has one (host-types.md §2.5), in place of its input
// and typmod_apply.
func coerceStringToArrayUnder(s string, elem colType, tm *int32, iz *inputZone) (Value, error) {
	return readArrayValues(s, func(tok string) (Value, error) {
		if tm != nil && elem.Host != nil && elem.Host.hasTypmodInput() {
			return elem.Host.readTypmodInput(tok, *tm, iz)
		}
		return coerceArrayElementText(tok, elem, iz)
	})
}

func readArrayValues(s string, convert func(string) (Value, error)) (Value, error) {
	var vals []Value
	parsed, err := parseArrayLiteral(s, func(tok *string) error {
		if tok == nil {
			vals = append(vals, NullValue())
			return nil
		}
		ev, err := convert(*tok)
		if err != nil {
			return err
		}
		vals = append(vals, ev)
		return nil
	})
	if err != nil {
		return Value{}, err
	}
	if vals == nil {
		vals = []Value{}
	}
	return arrayValueOf(&ArrayVal{Dims: parsed.Dims, Lbounds: parsed.Lbounds, Elements: vals}), nil
}

// A character field read by record_in takes its declared length at input (composite.md §8).
// Check each array element as it is read, before a later malformed token can mask its error.
func readRecordCharacter(text string, ty colType, tm typmod, name string, iz *inputZone) (Value, error) {
	if ty.Elem != nil {
		return readArrayValues(text, func(tok string) (Value, error) {
			return coerceForStore(TextValue(tok), *ty.Elem, tm, false, name, iz)
		})
	}
	return coerceForStore(TextValue(text), ty, tm, false, name, iz)
}

// coerceArrayElementText coerces one array-element token to a Value against the element ColType (the
// array_in per-element step, spec/design/array.md §7): a scalar via the string-literal coercion, a
// composite via record_in (recursive — the array-of-composite quoting nests, §12 AC1 / §7).
// Self-contained over the resolved ColType, so no catalog re-walk. A nested-array element token
// would recurse, but array-of-array is not a jed type, so it is unreachable in v1.
func coerceArrayElementText(tok string, elem colType, iz *inputZone) (Value, error) {
	switch {
	case elem.Enum != nil:
		l, err := elem.Enum.parse(tok)
		if err != nil {
			return Value{}, err
		}
		return enumValue(l), nil
	case elem.Host != nil:
		return parseHostIn(elem.Host, tok, iz)
	case elem.Composite:
		return coerceRecordTextToValue(tok, elem, iz)
	case elem.Elem != nil:
		return coerceStringToArray(tok, *elem.Elem, iz)
	case elem.RangeElem != nil:
		// A range element token is unreachable: array-of-range is not a storable jed type (R2), so an
		// array element ColType is never a range.
		panic("array-of-range is not a storable type (ranges.md §2)")
	default:
		return coerceStringLiteralToValue(tok, elem.Scalar, iz)
	}
}

// coerceRecordTextToValue is record_in over a self-contained composite ColType (the inverse of
// record_out): the token is the composite's own (f1,f2,…) text, tokenized by the shared
// parseRecordTokens and recursively coerced per field (a scalar field respects its decimal typmod).
// Mirrors coerceStringToComposite but produces a Value directly and walks ColType (no Engine). A
// bad shape / field count is 22P02.
func coerceRecordTextToValue(text string, ct colType, iz *inputZone) (Value, error) {
	malformed := func() error {
		return newError(InvalidTextRepresentation,
			fmt.Sprintf("malformed record literal: %q for type %s", text, ct.Name))
	}
	tokens, ok := parseRecordTokens(text)
	if !ok || len(tokens) != len(ct.Fields) {
		return Value{}, malformed()
	}
	vals := make([]Value, len(tokens))
	for i := range tokens {
		f := ct.Fields[i]
		if tokens[i] == nil {
			vals[i] = NullValue()
			continue
		}
		var v Value
		var err error
		switch {
		case f.VarcharLen != nil:
			v, err = readRecordCharacter(*tokens[i], f.Type, colFieldTypmod(&f), f.Name, iz)
		case f.Type.Enum != nil:
			var l *enumLabel
			l, err = f.Type.Enum.parse(*tokens[i])
			if err == nil {
				v = enumValue(l)
			}
		case f.Type.Host != nil:
			// A built-in's token is read under the field's typmod (an interval's qualifier,
			// interval.md §6.1), as its scalar's was.
			v, err = f.Type.Host.readUnderTypmod(*tokens[i], colFieldTypmod(&f), iz)
		case f.Type.Composite:
			v, err = coerceRecordTextToValue(*tokens[i], f.Type, iz)
		case f.Type.Elem != nil:
			// Character lengths were checked on input above. Apply the remaining element modifiers.
			v, err = coerceStringToArray(*tokens[i], *f.Type.Elem, iz)
			if err == nil {
				v, err = castArrayTypmod(v, colFieldTypmod(&f))
			}
		case f.Type.RangeElem != nil:
			// A range-typed field: the token is a range text literal (range_in).
			elem, ok := rangeElemOfCol(*f.Type.RangeElem)
			if !ok {
				panic("a range field's element always has a range type")
			}
			desc := elem.desc()
			var rv *RangeVal
			rv, err = coerceStringToRange(*tokens[i], desc, iz)
			if err == nil {
				v = RangeValue(rv)
			}
		default:
			var node *rExpr
			node, _, err = coerceStringLiteral(*tokens[i], f.Type.Scalar, colFieldTypmod(&f), iz)
			if err == nil {
				v, err = rExprConstToValue(node)
			}
		}
		if err != nil {
			return Value{}, err
		}
		vals[i] = v
	}
	return CompositeValue(vals), nil
}

// coerceStringLiteralToValue coerces an array-element token string to a runtime Value of the
// element scalar type, via the same string-literal coercion the typed-literal path uses (22P02 /
// 22003 on bad input).
func coerceStringLiteralToValue(s string, target scalarType, iz *inputZone) (Value, error) {
	node, _, err := coerceStringLiteral(s, target, typmod{}, iz)
	if err != nil {
		return Value{}, err
	}
	return rExprConstToValue(node)
}

// rExprConstToValue extracts the Value from a constant rExpr (the const nodes coerceStringLiteral
// produces).
func rExprConstToValue(e *rExpr) (Value, error) {
	switch e.kind {
	case reConstNull:
		return NullValue(), nil
	case reConstInt:
		return IntValue(e.cInt), nil
	case reConstBool:
		return BoolValue(e.cBool), nil
	case reConstText:
		return TextValue(e.cText), nil
	case reConstBpchar:
		return bpcharValue(e.cText), nil
	case reConstDecimal:
		return DecimalValue(e.cDec), nil
	case reConstTimestamp:
		return TimestampValue(e.cInt), nil
	case reConstTimestamptz:
		return TimestamptzValue(e.cInt), nil
	case reConstDate:
		return DateValue(int32(e.cInt)), nil
	case reConstTime:
		return TimeValue(e.cInt), nil
	case reConstInterval:
		return IntervalValue(e.cIv), nil
	case reConstFloat32:
		return Float32Value(float32(e.cFloat)), nil
	case reConstFloat64:
		return Float64Value(e.cFloat), nil
	case reConstRange:
		return RangeValue(e.cRange), nil
	case reConstJson:
		return JSONValue(e.cText), nil
	case reConstJsonPath:
		return JSONPathValue(e.cText), nil
	case reConstJsonb:
		return JSONBValue(*e.cJsonb), nil
	case reConstHost:
		return e.cHost, nil
	case reConstEnum:
		return enumValue(e.cEnum), nil
	default:
		return Value{}, typeError("non-constant array element literal")
	}
}

// newFkAction maps a parsed referential action to its persisted form.
func newFkAction(a refAction, clause string) (fkAction, error) {
	switch a {
	case refNoAction:
		return fkNoAction, nil
	case refRestrict:
		return fkRestrict, nil
	case refCascade:
		return fkCascade, nil
	case refSetNull:
		return fkSetNull, nil
	case refSetDefault:
		return fkSetDefault, nil
	default:
		return 0, newError(FeatureNotSupported, "ON "+clause+" action is not supported")
	}
}

// sortedUnique returns a column-ordinal list as a sorted, deduplicated set (for the
// order-independent FK referenced-columns ⇄ PK/unique-key set comparison —
// spec/design/constraints.md §6.2).
func sortedUnique(v []int) []int {
	s := append([]int(nil), v...)
	sort.Ints(s)
	return slices.Compact(s)
}

// typesEqual reports whether two column types are equal — the FK same-type pairing test
// (spec/design/constraints.md §6.2), mirroring Rust's Type PartialEq. Two scalars are equal when
// their scalar types match; a composite, array, or range is equal only to the same kind with the
// same composite name or an equal element type (so int8range never pairs with int4range), and any
// of them differs from a scalar, so a mismatched local column correctly fails 42804.
func typesEqual(a, b dataType) bool {
	if (a.Comp != nil) != (b.Comp != nil) || (a.Array != nil) != (b.Array != nil) ||
		(a.Range != nil) != (b.Range != nil) || (a.Record != nil) != (b.Record != nil) ||
		(a.Enum != nil) != (b.Enum != nil) || a.hostPath() != b.hostPath() {
		return false
	}
	switch {
	case a.hostPath():
		return a.Host.Name == b.Host.Name
	case a.Comp != nil:
		return a.Comp.Name == b.Comp.Name
	case a.Enum != nil:
		return a.Enum.Name == b.Enum.Name
	case a.Array != nil:
		return typesEqual(*a.Array, *b.Array)
	case a.Range != nil:
		return typesEqual(*a.Range, *b.Range)
	case a.Record != nil:
		// An anonymous record is never a stored column, so never an FK column.
		return false
	}
	return a.Scalar == b.Scalar
}

// fkTypesComparable reports whether a foreign key may pair a local (referencing) column of type
// local with a referenced column of type referenced (constraints.md §6.2 step 5): the same type
// (typmods are not part of it), two integer types in either direction, an integer referencing a
// decimal, or f32 with f64 in either direction. These are the pairs PostgreSQL accepts whose
// equality jed's comparison matrix also defines (spec/types/compare.toml); every other pair is 42804.
func fkTypesComparable(local, referenced dataType) bool {
	if typesEqual(local, referenced) {
		return true
	}
	l, lok := local.AsScalar()
	r, rok := referenced.AsScalar()
	if !lok || !rok {
		return false
	}
	return (l.IsInteger() && (r.IsInteger() || r.IsDecimal())) || (l.IsFloat() && r.IsFloat())
}

// fkCascadeValue prepares an ON UPDATE CASCADE value — of the referenced column's type — for a
// referencing column of another comparable type (constraints.md §6.6): PostgreSQL's assignment
// cast. A decimal rounds half away from zero into an integer column and a f64 rounds to nearest
// into a f32 column, each 22003 out of range; integers and f32 values pass to the store coercion,
// which range-checks or widens them. A same-type value passes unchanged.
func fkCascadeValue(v Value, target scalarType) (Value, error) {
	switch {
	case v.kind == ValDecimal && target.IsInteger():
		n, ok := v.decimal().toInt64Round()
		if !ok || !target.InRange(n) {
			return Value{}, overflowErr(target)
		}
		return IntValue(n), nil
	case v.kind == ValFloat64 && target.IsFloat32():
		r, err := float64ToFloat32(v.f64())
		if err != nil {
			return Value{}, err
		}
		return Float32Value(r), nil
	}
	return v, nil
}

// fkValueAs returns v — a value of one foreign-key column — as the EQUAL value of its paired
// column's type target (constraints.md §6.2 step 5), or ok=false when that type holds no equal
// value: an integer outside a narrower integer type's range, a non-integral (or out-of-range)
// decimal against an integer type, a f64 that no f32 represents exactly. Equality is exact, so a
// converted value encodes to exactly the key bytes of every equal stored value. Same-type values
// pass unchanged.
func fkValueAs(target dataType, v Value) (Value, bool, error) {
	if target.Host != nil && (v.kind == ValHost || v.kind == valUnfetched) {
		// A host column whose class follows its typmod holds only the values its use's class holds
		// (layout-classes.md §13.7 7i item 6): one it cannot hold has no equal there.
		if hu := target.hostKeyUse(); hu != nil {
			v, err := residentValue(v)
			if err != nil {
				return Value{}, false, err
			}
			return v, v.kind != ValHost || hu.fits(v), nil
		}
	}
	t, ok := target.AsScalar()
	if !ok {
		return v, true, nil
	}
	if v.kind == valUnfetched {
		resolved, err := resolveUnfetchedSelf(v.unfetched())
		if err != nil {
			return Value{}, false, err
		}
		v = resolved
	}
	switch {
	case v.kind == ValInt && t.IsInteger():
		return v, t.InRange(v.num), nil
	case v.kind == ValInt && t.IsDecimal():
		return DecimalValue(decimalFromInt64(v.num)), true, nil
	case v.kind == ValDecimal && t.IsInteger():
		d := *v.decimal()
		n, fits := d.toInt64Round()
		if !fits || !t.InRange(n) || decimalFromInt64(n).Cmp(d) != 0 {
			return Value{}, false, nil
		}
		return IntValue(n), true, nil
	case v.kind == ValFloat32 && t.IsFloat64():
		return Float64Value(float64(v.f32())), true, nil
	case v.kind == ValFloat64 && t.IsFloat32():
		f := v.f64()
		n := float32(f)
		if !math.IsNaN(f) && float64(n) != f {
			return Value{}, false, nil
		}
		return Float32Value(n), true, nil
	}
	return v, true, nil
}

// encodeKeyValue is the order-preserving key bytes for one keyable value (encoding.md §2),
// matching the PK / index encoders. value is non-NULL and of a keyable scalar type — every key
// site's column/expression type passes a keyability gate (PRIMARY KEY / CREATE INDEX / UNIQUE, and a
// foreign-key column's type equals its PK/UNIQUE parent column's, CREATE TABLE §6.2). A DEFERRED
// value (a spilled large value of a lazily-decoded row) is resolved first (residentValue).
func encodeKeyValue(ty scalarType, value Value, coll *compiledCollation) ([]byte, error) {
	switch value.kind {
	case valUnfetched:
		v, err := resolveUnfetchedSelf(value.unfetched())
		if err != nil {
			return nil, err
		}
		return encodeKeyValue(ty, v, coll)
	case ValInt:
		return encodeInt(ty, value.num), nil
	case ValBool:
		return encodeBool(value.boolVal()), nil
	case ValTimestamp, ValTimestamptz, ValDate, ValTime:
		return encodeInt(ty, value.num), nil
	case ValText:
		return collatedTextKey(coll, value.str())
	case ValBpchar:
		// A bpchar keys its value with the trailing spaces stripped (encoding.md §2.18).
		return collatedTextKey(coll, bpcharTrim(value.str()))
	case ValHost:
		// A host value keys by the class of the slot it keys into (host-types.md §8): an integer as
		// the integer of its width, a boolean as a boolean, bytes(n) as its n raw bytes (uuid-raw16
		// for bytes(16)), varbytes as a bytea. ty is that slot's carrier scalar (a column's use, whose
		// class a class rule may make differ from the value's type's, layout-classes.md §13.7 7i, and
		// the caller has checked the value fits it), or scalarNone to key by the value's own class. A
		// float, decimal, interval or jsonb class's value keys as the built-in value of its class.
		if c, ok := value.hostCarried(); ok {
			return encodeKeyValue(hostClassCarrier(value.hostType().class()), c, coll)
		}
		if value.isBytea() {
			return encodeTerminated([]byte(value.str())), nil
		}
		if value.hostIsBool() {
			return encodeBool(value.num != 0), nil
		}
		if value.hostInline() {
			if ty.IsInteger() {
				return encodeInt(ty, value.num), nil
			}
			return encodeInt(value.hostType().carrier(), value.num), nil
		}
		if ty == carrierBytes || (ty != carrierVarbytes && value.hostType().class() == layoutBytes) {
			return []byte(value.str()), nil
		}
		// A custom-key type keys by its key, under the same framing (host-types.md §2.3); without
		// its host code (an unavailable type, §9) it has no key.
		if e := value.hostType(); e.customKey() && e.key == nil {
			return nil, e.unavailableErr()
		}
		if k, ok := hostKeyBytes(value); ok {
			return encodeTerminated(k), nil
		}
		return encodeTerminated([]byte(value.str())), nil
	case ValDecimal:
		return value.decimal().encodeKey(), nil
	case ValInterval:
		return value.interval().encodeKey(), nil
	case ValFloat64:
		return encodeFloat64Key(uint64(value.num)), nil
	case ValFloat32:
		return encodeFloat32Key(uint32(value.num)), nil
	case ValEnum:
		// enum-sortkey-terminated (encoding.md §2.17).
		return enumKeyBody(value.enumLabel()), nil
	default:
		// Every key site's type passes a keyability gate, so a value of another kind came from a page
		// that disagrees with its column type.
		return nil, newError(DataCorrupted, "a key value does not match its column type")
	}
}

// residentValue returns value with a lazily-DEFERRED large value (ValUnfetched — a spilled/compressed
// column of a faulted packed leaf, spec/design/lazy-record.md) resolved from its own carried handles,
// or value unchanged. Every key encoder and index-entry builder routes a column value through this:
// a stored row's variable-width key column (text/bytea/decimal/a container) spills once its record
// exceeds RECORD_MAX, and an UPDATE's new row carries its unassigned columns over from the old row
// still deferred — so index maintenance, uniqueness/FK probes, and EXCLUDE checks fault the value in
// to compute the same key bytes the INSERT wrote (never a panic, never a skipped entry). The fetch is
// unmetered, like the evaluator's backstop it shares.
func residentValue(value Value) (Value, error) {
	if value.kind == valUnfetched {
		return resolveUnfetchedSelf(value.unfetched())
	}
	return value, nil
}

// encodeTypedKey is the order-preserving key bytes for one keyable value given its column Type — the
// range-aware encoder threaded through every key path (PK, index entry/prefix, FK probe). A range
// recurses into the range-bounds container codec (encoding.md §2.11), pulling its element scalar from
// the column type; every other keyable value ignores the wrapper and dispatches on its scalar via
// encodeKeyValue. value is non-NULL (callers handle the NULL slot tag), and a range column always
// holds a ValRange, so the scalar arm never sees a range type.
func encodeTypedKey(ty dataType, value Value, coll *compiledCollation) ([]byte, error) {
	value, err := residentValue(value)
	if err != nil {
		return nil, err
	}
	if value.kind == ValRange {
		et, ok := ty.RangeElement()
		if !ok {
			return nil, newError(DataCorrupted, "a key value does not match its column type")
		}
		elem, ok := rangeElemOfType(et)
		if !ok {
			return nil, newError(DataCorrupted, "a key value does not match its column type")
		}
		return encodeRangeKey(elem, value.rangeVal()), nil
	}
	if value.kind == ValArray {
		if ty.Array == nil {
			return nil, newError(DataCorrupted, "a key value does not match its column type")
		}
		if ty.Array.Enum != nil {
			// An enum-element array: each present element keys by its enum-sortkey-terminated body.
			return encodeArrayKey(scalarNone, value.arrayVal(), coll)
		}
		if ty.Array.hostPath() {
			// Each host element keys by the class its use stores in (encodeKeyValue's host arm; the
			// element reference records it, layout-classes.md §13.7 7i).
			return encodeArrayKey(ty.Array.ScalarTy(), value.arrayVal(), coll)
		}
		return encodeArrayKey(ty.Array.ScalarTy(), value.arrayVal(), coll)
	}
	if value.kind == ValEnum {
		if ty.Enum == nil {
			return nil, newError(DataCorrupted, "a key value does not match its column type")
		}
		return enumKeyBody(value.enumLabel()), nil
	}
	return encodeKeyValue(ty.ScalarTy(), value, coll)
}

// encodeArrayKey is the order-preserving array-elements-terminated key for an array value
// (encoding.md §2.14) — the engine's second container key, recursing into each element's own key.
// Reproduces the in-memory arrayTotalCmp order (array.md §5) under memcmp: per flattened (row-major)
// element a marker (0x01 present ‖ the element key, 0x02 NULL) so present sorts before NULL and a
// shorter list reaches the 0x00 terminator first; then the shape suffix (ndim, then per dimension a
// u32 BE length and the i32 int-be-signflip lower bound). The element is a key-encodable scalar (float
// elements included since the §2.8 lift; the DDL gate rejects only a composite element 0A000), so the
// per-element key is encodeKeyValue — under coll, a collated text[] column's collation, each text
// element's §2.12 sort key (nil is the C byte order).
func encodeArrayKey(elem scalarType, a *ArrayVal, coll *compiledCollation) ([]byte, error) {
	var out []byte
	for _, e := range a.Elements {
		if e.kind == ValNull {
			out = append(out, 0x02) // NULL element — sorts after every present element
			continue
		}
		out = append(out, 0x01) // present element marker
		eb, err := encodeKeyValue(elem, e, coll)
		if err != nil {
			return nil, err
		}
		out = append(out, eb...)
	}
	out = append(out, 0x00) // terminator — a shorter element list sorts before a longer one
	out = append(out, byte(a.Ndim()))
	for d := 0; d < a.Ndim(); d++ {
		n := uint32(a.Dims[d])
		out = append(out, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
		out = append(out, encodeInt(scalarInt32, int64(a.Lbounds[d]))...)
	}
	return out, nil
}

// encodeColTypeKey is the order-preserving key bytes for a value given its RESOLVED colType — the
// composite-aware sibling of encodeTypedKey (which works off the by-name dataType and so cannot see a
// composite's fields). Used at the column-key sites (PK member, index entry/prefix slot) where the
// store's resolved colTypes are on hand; expression keys (never composite) stay on encodeTypedKey.
// Scalar/array/range produce byte-identical output to encodeTypedKey; the extra arm is composite
// (encoding.md §2.15). value is non-NULL (callers tag the §2.2 slot). coll selects a text / text[]
// column's collated key form (§2.12/§2.14); it never applies to a composite field.
func encodeColTypeKey(ct colType, value Value, coll *compiledCollation) ([]byte, error) {
	value, err := residentValue(value)
	if err != nil {
		return nil, err
	}
	// Writes reject a NULL key member (23502) before encoding, so a NULL here was read from a page
	// whose null bitmap lies.
	if value.IsNull() {
		return nil, newError(DataCorrupted, "a stored key column holds NULL")
	}
	switch {
	case ct.Composite:
		return encodeCompositeKey(ct.Fields, *value.composite())
	case ct.RangeElem != nil:
		elem, ok := rangeElemOfCol(*ct.RangeElem)
		if !ok {
			return nil, newError(DataCorrupted, "a key value does not match its column type")
		}
		return encodeRangeKey(elem, value.rangeVal()), nil
	case ct.Elem != nil:
		return encodeArrayKey(ct.Elem.Scalar, value.arrayVal(), coll)
	default:
		return encodeKeyValue(ct.Scalar, value, coll)
	}
}

// encodeCompositeKey is the composite-field-slots key for a composite value (encoding.md §2.15) — the
// engine's THIRD container key, recursing into each field's own key. Reproduces the in-memory
// composite sort key (composite.md §5 — lexicographic, NULLs-last per field) under memcmp: each field
// rides the §2.2 nullable slot (0x00 present ‖ the field key, or 0x01 NULL). Fixed arity ⇒ no
// terminator (unlike the variable-arity array §2.14), so the ordinary §2.2 slot is used. Every field
// key is self-delimiting, so the concatenation composes (nested field, index column + suffix).
// Recurses via encodeColTypeKey for a nested composite / array / range field; a composite field
// carries no COLLATE, so field keys use the C byte order (coll nil).
func encodeCompositeKey(fields []colField, vals []Value) ([]byte, error) {
	var out []byte
	for i, f := range fields {
		if vals[i].kind == ValNull {
			out = append(out, 0x01) // NULL slot — sorts after every present field
			continue
		}
		out = append(out, 0x00) // present slot
		fb, err := encodeColTypeKey(f.Type, vals[i], nil)
		if err != nil {
			return nil, err
		}
		out = append(out, fb...)
	}
	return out, nil
}

// isKeyableScalarType reports whether a scalar is key-encodable — the element-type gate for
// isArrayKeyable: IsKeyable (every scalar with an equality but jsonb; float keys exercised, §2.8).
// The recursive composite container is excluded (it is not a ScalarType).
func isKeyableScalarType(s scalarType) bool {
	return s.IsKeyable()
}

// isArrayKeyable reports whether ty is an array whose element is a key-encodable scalar — so the array
// is a valid PRIMARY KEY / index / UNIQUE / FK key (encoding.md §2.14, array-elements-terminated). A
// float-element array (f64[]/f32[]) IS keyable (the §2.8 lift); only a composite-element array is NOT
// keyable — the array key admits only scalar elements, so array-of-composite stays 0A000 even though
// the bare composite container is now itself keyable (§2.15).
func isArrayKeyable(ty dataType) bool {
	return ty.Array != nil && (ty.Array.Enum != nil || ty.Array.hostPath() && hostRefKeyable(ty.Array.Host) || (ty.Array.isScalar() && isKeyableScalarType(ty.Array.Scalar)))
}

// fkProbeKind tags which physical tree a built foreign-key probe addresses.
type fkProbeKind int

const (
	// fkProbePk is the parent's PK storage key (bare member encodings concatenated, PK key order).
	fkProbePk fkProbeKind = iota
	// fkProbeUnique is a parent unique index's prefix (0x00-tagged slots, index-key order).
	fkProbeUnique
	// fkProbeAbsent is a complete tuple with no equal in the parent's key types — an integer outside
	// a narrower referenced integer column's range, a non-integral decimal or an inexact f64 against
	// an integer or f32 column (constraints.md §6.2 step 5). It matches no parent key; its bytes are
	// empty, and every PK key and unique-index prefix is non-empty.
	fkProbeAbsent
)

// fkProbe is a built foreign-key probe (spec/design/constraints.md §6.4/§6.8): the bytes to look
// up in the parent, tagged with which physical tree to probe. For fkProbeUnique, index holds the
// exact index name.
type fkProbe struct {
	kind  fkProbeKind
	bytes []byte
	index string
}

// fkMatchFullViolated reports whether row's referencing tuple for fk violates MATCH FULL
// (constraints.md §6.3): the FK is MATCH FULL and its local columns mix NULL and non-NULL values.
// MATCH SIMPLE exempts any tuple with a NULL; MATCH FULL exempts only the all-NULL one.
func fkMatchFullViolated(fk *foreignKey, row storedRow) bool {
	if !fk.MatchFull {
		return false
	}
	nulls := 0
	for _, c := range fk.Columns {
		if row[c].kind == ValNull {
			nulls++
		}
	}
	return nulls > 0 && nulls < len(fk.Columns)
}

// buildFkProbe builds the parent-key probe for fk from row, taking each referenced parent
// column's value from row[ordinals[i]] where ordinals[i] supplies fk.RefColumns[i]. So the child
// side passes ordinals = fk.Columns (local columns), and a self-reference batch entry passes
// ordinals = fk.RefColumns (the row viewed as a parent). Returns ok=false when any supplied value
// is NULL (MATCH SIMPLE exempt — §6.3). The probe uses the parent's PK when the referenced set is
// the PK, else the matching unique index (re-derived deterministically — §6.8).
func buildFkProbe(fk *foreignKey, parent *catTable, parentColls []*compiledCollation, row storedRow, ordinals []int) (fkProbe, bool, error) {
	// MATCH SIMPLE: a NULL in any supplied (local/parent) column exempts the whole tuple.
	for _, o := range ordinals {
		if row[o].kind == ValNull {
			return fkProbe{}, false, nil
		}
	}
	// valueFor returns the value supplying parent column pcol (the fk pairing: RefColumns[i] ⇄
	// ordinals[i]).
	// Each value as its equal of the parent column's type (§6.2 step 5); a value with none matches
	// no parent key.
	parentValues := make([]Value, len(parent.Columns))
	for i, pcol := range fk.RefColumns {
		v, ok, err := fkValueAs(parent.Columns[pcol].Type, row[ordinals[i]])
		if err != nil {
			return fkProbe{}, false, err
		}
		if !ok {
			return fkProbe{kind: fkProbeAbsent}, true, nil
		}
		parentValues[pcol] = v
	}
	valueFor := func(pcol int) Value { return parentValues[pcol] }
	// The probe must match the PARENT's stored key, so a collated parent key column is encoded with
	// the PARENT's collation (encoding.md §2.12), independent of the child column's own collation.
	refSet := sortedUnique(fk.RefColumns)
	if len(parent.PK) > 0 && slices.Equal(sortedUnique(parent.PK), refSet) {
		var k []byte
		for _, pcol := range parent.PK {
			b, err := encodeTypedKey(parent.Columns[pcol].Type, valueFor(pcol), parentColls[pcol])
			if err != nil {
				return fkProbe{}, false, err
			}
			k = append(k, b...)
		}
		return fkProbe{kind: fkProbePk, bytes: k}, true, nil
	}
	var idx *indexDef
	var idxCols []int
	for i := range parent.Indexes {
		ix := &parent.Indexes[i]
		if cols := ix.columnOrdinals(); ix.Unique && cols != nil && slices.Equal(sortedUnique(cols), refSet) {
			idx = ix
			idxCols = cols
			break
		}
	}
	if idx == nil {
		// Unreachable through the catalog: CREATE TABLE / ALTER TABLE ADD resolved the referenced set
		// to a unique key (§6.2 step 4) and DROP INDEX / DROP CONSTRAINT / DROP COLUMN refuse to remove
		// the last one (2BP01, §5.5). A file whose catalog breaks that invariant is malformed data,
		// not a crash: XX001, failing closed like any other self-disagreeing persisted state.
		return fkProbe{}, false, newError(DataCorrupted,
			"foreign key "+fk.Name+" references no unique key of table "+parent.Name)
	}
	var prefix []byte
	for i, pcol := range idxCols {
		b, err := encodeTypedKey(parent.Columns[pcol].Type, valueFor(pcol), parentColls[pcol])
		if err != nil {
			return fkProbe{}, false, err
		}
		// The parent index's §2.16 ordered present slot (a DESC key inverts its body).
		prefix = idx.keyOrder(i).pushPresent(prefix, b)
	}
	return fkProbe{kind: fkProbeUnique, bytes: prefix, index: idx.Name}, true, nil
}

// fkSnap is the snapshot a foreign key's tables live in (spec/design/temp-tables.md §8): an FK never
// crosses databases, so its child and parent are both in the session-local temp domain (temp) or both
// in the main database. Explicit, so a same-named table of the other domain can never capture an FK
// lookup. It ignores a writable-CTE read pin: a foreign key is checked against the statement's end
// state, which includes an earlier sub-statement's writes (spec/design/writable-cte.md §2,
// PostgreSQL's end-of-statement RI triggers).
func (db *engine) fkSnap(temp bool) *snapshot {
	if temp {
		return db.tempUnpinnedSnap()
	}
	return db.mainUnpinnedSnap()
}

// fkDomain is a DML target's FK domain (temp-tables.md §8): temp reports a session-local temp table,
// and ok is false for an attached database, whose tables have no foreign keys. An explicit main/temp
// qualifier survives a same-named table in the other domain; a bare name takes the temp-first walk.
func (db *engine) fkDomain(scope *string, table string) (temp, ok bool) {
	if scope == nil {
		return db.isTempTable(table), true
	}
	switch *scope {
	case "temp":
		return true, true
	case "main":
		return false, true
	default:
		return false, false
	}
}

// fkProbeHits reports whether the parent currently holds the key/prefix probe (committed +
// working state) — the child-side foreign-key existence test (spec/design/constraints.md §6.4).
// parentTable is the referenced table's name, in the FK's domain (temp). Unmetered, like the
// PK/UNIQUE probes (cost.md §3).
func (db *engine) fkProbeHits(probe fkProbe, parentTable string, temp bool) (bool, error) {
	switch probe.kind {
	case fkProbePk:
		_, ok, err := db.fkSnap(temp).store(parentTable).Get(probe.bytes)
		return ok, err
	case fkProbeAbsent:
		return false, nil
	default: // fkProbeUnique
		entries, err := db.fkSnap(temp).indexStore(probe.index).RangeEntries(uniqueProbeBound(probe.bytes))
		if err != nil {
			return false, err
		}
		return len(entries) > 0, nil
	}
}

// fkReversePath is the access path a parent-side reverse match uses on the child table
// (spec/design/constraints.md §6.5): the child's PK (index == ""), a plain-column ordered B-tree
// secondary index (index = its exact name), or — cols == nil — the full-scan fallback. cols
// are the leading child key columns, in key order, whose set is exactly the FK's local columns.
type fkReversePath struct {
	index string
	cols  []int
	// orders is the index's sort order of each leading column (indexes.md §11; nil for the PK path).
	orders []keyOrder
}

// fkReverseKeyUsable reports whether leading — the first len(fk.Columns) key columns of a child
// tree — can serve fk's reverse match: the same column set as the FK's local columns, and every
// text column collated exactly like its referenced parent column under a collation whose stored
// keys are not version-skewed (constraints.md §6.5 step 1).
func fkReverseKeyUsable(snap *snapshot, fk *foreignKey, child, parent *catTable, leading []int) bool {
	if len(leading) != len(fk.Columns) || !slices.Equal(sortedUnique(leading), sortedUnique(fk.Columns)) {
		return false
	}
	for slot, local := range fk.Columns {
		coll := child.Columns[local].Collation
		if coll != parent.Columns[fk.RefColumns[slot]].Collation {
			return false
		}
		if coll != "" {
			if _, _, _, _, skewed := snap.collationSkew(coll); skewed {
				return false
			}
		}
	}
	return true
}

// fkReverseTailFixed reports whether every index key after the FK's leading columns is a plain
// fixed-width scalar column, so an entry's storage-key suffix can be located by skipping fixed-width
// slots (constraints.md §6.5 step 1, indexes.md §5.1).
func fkReverseTailFixed(child *catTable, tail []indexKey) bool {
	for _, key := range tail {
		c, ok := key.asColumn()
		if !ok {
			return false
		}
		if child.Columns[c].Type.peelWidth() == 0 {
			return false
		}
	}
	return true
}

// fkReversePrefix encodes a parent tuple (FK slot order) as the chosen child key's probe prefix:
// bare member encodings for the PK, the index columns' §2.16 present slots for an index (a DESC key
// inverts its body — constraints.md §6.5 step 3).
// Each value is first taken as its equal of the child column's type (§6.2 step 5); ok is false when
// one has no equal there, so no child row can reference the tuple.
func (db *engine) fkReversePrefix(path fkReversePath, fk *foreignKey, child *catTable, values []Value) ([]byte, bool, error) {
	childColls := db.columnCollations(child.Columns)
	var prefix []byte
	for i, c := range path.cols {
		v, ok, err := fkValueAs(child.Columns[c].Type, values[slices.Index(fk.Columns, c)])
		if err != nil || !ok {
			return nil, false, err
		}
		b, err := encodeTypedKey(child.Columns[c].Type, v, childColls[c])
		if err != nil {
			return nil, false, err
		}
		if path.index != "" {
			// the index column's §2.16 present slot (a DESC key inverts its body)
			prefix = path.orders[i].pushPresent(prefix, b)
		} else {
			prefix = append(prefix, b...)
		}
	}
	return prefix, true, nil
}

// fkChooseReversePath picks the child reverse-match path deterministically: the child PK, then
// usable non-partial plain-column B-tree indexes in ascending name byte order (the planner's
// canonical tie order), else the full scan (constraints.md §6.5 steps 1–2).
func fkChooseReversePath(snap *snapshot, fk *foreignKey, child, parent *catTable) fkReversePath {
	k := len(fk.Columns)
	if len(child.PK) >= k && fkReverseKeyUsable(snap, fk, child, parent, child.PK[:k]) {
		return fkReversePath{cols: child.PK[:k]}
	}
	best := ""
	var bestCols []int
	var bestOrders []keyOrder
	for i := range child.Indexes {
		ix := &child.Indexes[i]
		if ix.Kind != indexBtree || ix.Predicate != nil || len(ix.Keys) < k {
			continue
		}
		leading := make([]int, 0, k)
		for _, key := range ix.Keys[:k] {
			c, ok := key.asColumn()
			if !ok {
				break
			}
			leading = append(leading, c)
		}
		if len(leading) != k || !fkReverseTailFixed(child, ix.Keys[k:]) || !fkReverseKeyUsable(snap, fk, child, parent, leading) {
			continue
		}
		name := ix.Name
		if bestCols == nil || name < best {
			best, bestCols = name, leading
			bestOrders = make([]keyOrder, k)
			for j := range bestOrders {
				bestOrders[j] = ix.keyOrder(j)
			}
		}
	}
	if bestCols != nil {
		return fkReversePath{index: best, cols: bestCols, orders: bestOrders}
	}
	return fkReversePath{}
}

// fkChildReferences reports whether any row of childTable references the parent tuple via fk —
// the reverse of the child-side probe (spec/design/constraints.md §6.5). values is the parent
// tuple in FK slot order (values[i] pairs fk.Columns[i] ⇄ fk.RefColumns[i]), every member
// non-NULL; target is the same tuple in the parent's stored-key byte space (buildFkProbe). A
// usable child PK/index is probed for the prefix; otherwise the child is scanned in storage-key
// order (MATCH SIMPLE: a child row with any NULL FK column references nothing). Metered and guarded
// before the work it pays for (constraints.md §6.11, cost.md §3 "Foreign-key reverse match").
// temp is the FK's domain (fkSnap).
func (db *engine) fkChildReferences(childTable string, fk *foreignKey, parent *catTable, values []Value, target []byte, temp bool, meter *costMeter) (bool, error) {
	snap := db.fkSnap(temp)
	child, ok := snap.table(childTable)
	if !ok {
		return false, newError(DataCorrupted, "foreign-key child exists")
	}
	store := snap.store(childTable)
	if path := fkChooseReversePath(snap, fk, child, parent); path.cols != nil {
		prefix, ok, err := db.fkReversePrefix(path, fk, child, values)
		if err != nil || !ok {
			return false, err
		}
		bound := uniqueProbeBound(prefix)
		tree := store
		if path.index != "" {
			tree = snap.indexStore(path.index)
		}
		meter.Charge(costs.PageRead * int64(tree.OverlapNodeCount(bound)))
		if err := meter.Guard(); err != nil {
			return false, err
		}
		found := false
		err = tree.ScanRange(bound, func([]byte, storedRow) (bool, error) {
			found = true
			return false, nil
		})
		return found, err
	}
	mask := make([]bool, len(store.colTypes))
	for _, column := range fk.Columns {
		mask[column] = true
	}
	pages, slabs, err := store.ScanUnits(mask)
	if err != nil {
		return false, err
	}
	meter.Charge(costs.PageRead*int64(pages) + costs.ValueDecompress*int64(slabs))
	if err := meter.Guard(); err != nil {
		return false, err
	}
	// target is in the parent's stored-key byte space, so the child probe encodes a collated
	// parent key column with the PARENT's collation (§2.12).
	parentColls := db.columnCollations(parent.Columns)
	found := false
	err = store.ScanRange(unboundedBound(), func(_ []byte, row storedRow) (bool, error) {
		meter.Charge(costs.StorageRowRead)
		if err := meter.Guard(); err != nil {
			return false, err
		}
		// Persisted child rows can hold deferred values, including inline text.
		// Resolve only the FK columns; unrelated payloads must stay deferred.
		row, err := store.resolveColumns(row, mask)
		if err != nil {
			return false, err
		}
		probe, ok, err := buildFkProbe(fk, parent, parentColls, row, fk.Columns)
		if err != nil {
			return false, err
		}
		if ok && bytes.Equal(probe.bytes, target) {
			found = true
			return false, nil
		}
		return true, nil
	})
	return found, err
}

// fkKeyedTarget is a generated referential action's target (constraints.md §6.6): the batch's
// distinct, complete old parent tuples (FK slot order), keyed by their parent-space probe bytes.
// For ON UPDATE CASCADE, next[i] is tuples[i]'s new tuple; nil for DELETE / SET NULL / SET DEFAULT.
type fkKeyedTarget struct {
	temp        bool // the FK's domain: the child (and parent) are session-local temp tables (temp-tables.md §8)
	parent      *catTable
	parentColls []*compiledCollation
	fk          *foreignKey
	tuples      [][]Value
	next        [][]Value
	keys        map[string]int
}

// newFkKeyedTarget de-duplicates old (and pairs each with its new tuple when next is non-nil).
// Every tuple is complete (non-NULL) — the callers drop MATCH SIMPLE-exempt parent rows. temp is the
// FK's domain, where the action's child lives.
func (db *engine) newFkKeyedTarget(parent *catTable, fk *foreignKey, old, next [][]Value, temp bool) (*fkKeyedTarget, error) {
	t := &fkKeyedTarget{
		temp:   temp,
		parent: parent, parentColls: db.columnCollations(parent.Columns), fk: fk,
		keys: make(map[string]int, len(old)),
	}
	for i, tuple := range old {
		probe, ok, err := buildFkProbe(fk, parent, t.parentColls, storedRow(tuple), fkSlotOrdinals(len(tuple)))
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if _, dup := t.keys[string(probe.bytes)]; dup {
			continue
		}
		t.keys[string(probe.bytes)] = len(t.tuples)
		t.tuples = append(t.tuples, tuple)
		if next != nil {
			t.next = append(t.next, next[i])
		}
	}
	return t, nil
}

// fkSlotOrdinals is 0..n-1: a tuple in FK slot order viewed as a row whose ordinal i supplies
// fk.RefColumns[i].
func fkSlotOrdinals(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// match reports which batch tuple a child row's FK tuple equals, in the parent's key space. A row
// with any NULL FK column references nothing (MATCH SIMPLE). Unmetered set membership (§6.11).
func (t *fkKeyedTarget) match(row storedRow) (int, bool, error) {
	probe, ok, err := buildFkProbe(t.fk, t.parent, t.parentColls, row, t.fk.Columns)
	if err != nil || !ok {
		return 0, false, err
	}
	i, found := t.keys[string(probe.bytes)]
	return i, found, nil
}

// fkKeyedScan gathers a keyed target's candidate child rows (constraints.md §6.6): one prefix
// probe per tuple through the §6.5 reverse path, de-duplicated and in storage-key order, or else
// the child's full scan. The batch's page/slab block is the sum of the probes' bounded-scan blocks
// (or the full-scan block); the caller charges it, then storage_row_read per entry, then applies
// match as the row filter.
func (db *engine) fkKeyedScan(t *fkKeyedTarget, childTable string, mask []bool) (mutationScanBatch, error) {
	snap := db.fkSnap(t.temp)
	child, ok := snap.table(childTable)
	if !ok {
		return mutationScanBatch{}, newError(DataCorrupted, "foreign-key child exists")
	}
	store := snap.store(childTable)
	path := fkChooseReversePath(snap, t.fk, child, t.parent)
	if path.cols == nil {
		entries, pages, slabs, err := store.ScanWithUnits(mask)
		return mutationScanBatch{entries: entries, pages: pages, slabs: slabs}, err
	}
	var suffix []keySlot
	if path.index != "" {
		for i := range child.Indexes {
			if child.Indexes[i].Name == path.index {
				for j := len(path.cols); j < len(child.Indexes[i].Keys); j++ {
					c, _ := child.Indexes[i].Keys[j].asColumn()
					slot, _ := keySlotForScalar(child.Columns[c].Type.ScalarTy(), child.Columns[c].Collation != "")
					suffix = append(suffix, slot.withOrder(child.Indexes[i].keyOrder(j)))
				}
				break
			}
		}
	}
	var out mutationScanBatch
	seen := make(map[string]struct{})
	for _, tuple := range t.tuples {
		prefix, ok, err := db.fkReversePrefix(path, t.fk, child, tuple)
		if err != nil {
			return mutationScanBatch{}, err
		}
		if !ok {
			continue
		}
		bound := uniqueProbeBound(prefix)
		var entries []entry
		var pages, slabs, fetches int
		if path.index == "" {
			entries, pages, slabs, err = store.RangeScanWithUnits(bound, mask)
		} else {
			// Resolve the child's stores in the FK's own domain snapshot, never through the temp-first
			// name walk a same-named table of the other domain would capture.
			entries, pages, slabs, fetches, err = indexStoreBoundEntries(snap.indexStore(path.index), store, suffix, bound, len(prefix), mask, nil)
		}
		if err != nil {
			return mutationScanBatch{}, err
		}
		out.pages += pages
		out.slabs += slabs
		out.fetches += fetches
		for _, e := range entries {
			if _, dup := seen[string(e.Key)]; dup {
				continue
			}
			seen[string(e.Key)] = struct{}{}
			out.entries = append(out.entries, e)
		}
	}
	sort.Slice(out.entries, func(i, j int) bool { return bytes.Compare(out.entries[i].Key, out.entries[j].Key) < 0 })
	return out, nil
}

// fkReferencer is one (child table name, FK) inbound-reference pair.
type fkReferencer struct {
	childTable string
	fk         foreignKey
}

// fkReferencers returns every (child table name, FK) pair in the parent's domain snapshot (temp)
// whose FK references parentName (exact name), including a self-reference — the inbound FKs a parent
// DELETE/UPDATE must not strand (spec/design/constraints.md §6.5). Sorted by (child
// table, FK name) for a deterministic report order; the FK is copied so the caller can probe
// stores without a snapshot borrow.
func (db *engine) fkReferencers(parentName string, temp bool) []fkReferencer {
	snap := db.fkSnap(temp)
	key := parentName
	tableKeys := make([]string, 0, len(snap.tables))
	for k := range snap.tables {
		tableKeys = append(tableKeys, k)
	}
	sort.Strings(tableKeys)
	var out []fkReferencer
	for _, tk := range tableKeys {
		t := snap.tables[tk]
		for _, fk := range t.ForeignKeys {
			if fk.RefTable == key {
				out = append(out, fkReferencer{childTable: t.Name, fk: fk})
			}
		}
	}
	return out
}
