package jed

import "slices"

// Resolved-expression and plan-node type definitions (mirrors impl/rust executor.rs). This file is
// the type vocabulary the resolver produces and the executor consumes: the resolved-type lattice
// (rtKind/resolvedType/compositeRType and promote/assignableTo/rtName), the resolved-expression node
// rExpr with its operation enums (rExprKind, scalarFunc/arrayFunc/rangeFunc/regexFunc, the JSON op
// kinds), and the plan-node structs (queryPlan/selectPlan/setOpPlan/valuesPlan, cteBinding/planRel/
// planJoin/orderSlot, srfPlan/jtPlan, evalEnv). Behaviour lives in resolve*.go and eval.go. (Named
// rexpr.go, not types.go — the latter already holds the scalar type system.)

// ============================================================================
// Resolved expression layer (mirrors impl/rust executor.rs).
//
// Parse → Expr (names) → resolve → rExpr (column indices, known result types, folded
// constants) → eval per row → Value. The resolver is where all type-checking and the
// literal range-check live; the evaluator is a pure tree-walk.
// ============================================================================

// rtKind tags the static type of a resolved expression. bytea and uuid are preloaded host types
// (rtHost, host-types.md §2.2; isBytea).
type rtKind int

const (
	rtNull rtKind = iota // an untyped NULL literal
	rtInt                // integer; intTy carries the ScalarType
	rtBool
	rtText    // text (one family, collation C); does not promote
	rtDecimal // decimal (one family; the per-column typmod is carried separately)
	rtFloat32 // f32 / real (binary32); promotes to f64; a strict island vs int/decimal
	rtFloat64 // f64 / double precision (binary64)
	// rtComposite is a composite (row) type (spec/design/composite.md §5): comp carries the
	// (optional) name and resolved field list. A named catalog type's name drives the `# types:`
	// output; an anonymous ROW(...) result has a nil name (rendered "record").
	rtComposite
	// rtArray is an array type (spec/design/array.md §2): elem carries the resolved element type.
	// Two arrays are comparable iff their element types are comparable; assignable to an array
	// column of the same element type.
	rtArray
	// rtRange is a range type (spec/design/ranges.md §2): elem carries the resolved element
	// (subtype) type. Two ranges are comparable iff their elements are equal; the element is one of
	// the six scalar subtypes that have a range.
	rtRange
	// rtEnum is a user-defined enum type (spec/design/enum.md): enum carries its label table as of
	// the statement's catalog. Comparable only with the same enum type (42883 otherwise, §6).
	rtEnum
	// rtBpchar is the blank-padded bpchar family (spec/design/bpchar.md): compares with trailing
	// spaces stripped; meets rtText by the implicit bpchar → text cast (§5). The `char(n)` length is
	// a typmod carried beside the type, as `varchar(n)`'s is.
	rtBpchar
	// rtHost is a host type (spec/design/host-types.md): host carries its registered entry.
	// Comparable only with the same host type, by canonical body (§3).
	rtHost
)

// isFloatKind reports whether a resolvedType is one of the two float kinds.
func isFloatKind(k rtKind) bool { return k == rtFloat32 || k == rtFloat64 }

type resolvedType struct {
	kind  rtKind
	intTy scalarType      // valid when kind == rtInt
	comp  *compositeRType // valid when kind == rtComposite
	elem  *resolvedType   // valid when kind == rtArray (the element type)
	enum  *enumType       // valid when kind == rtEnum
	host  *hostTypeEntry  // valid when kind == rtHost
}

// compositeRType is the resolved shape of a composite type — its (optional) name and resolved field
// list (spec/design/composite.md §5). name is "" (named=false) for an anonymous ROW(...) result, set
// for a named catalog type. fields are the resolved (field-name, type) pairs in declaration order.
type compositeRType struct {
	named  bool
	name   string
	fields []compositeRField
}

// compositeRField is one resolved (name, type) field of a compositeRType.
type compositeRField struct {
	name string
	ty   resolvedType
}

// containsTimestamptz reports whether a timestamptz occurs anywhere in t — itself, an array
// element, a composite field, or a range subtype, at any depth. Rendering such a value to text reads
// the session zone (timezones.md §9.5).
func (t resolvedType) containsTimestamptz() bool {
	switch t.kind {
	case rtHost:
		return t.rendersInZone()
	case rtArray, rtRange:
		return t.elem != nil && t.elem.containsTimestamptz()
	case rtComposite:
		if t.comp == nil {
			return false
		}
		for _, f := range t.comp.fields {
			if f.ty.containsTimestamptz() {
				return true
			}
		}
	}
	return false
}

// collatable reports whether a resolved type carries a collation (spec/design/collation.md §1): text
// or bpchar, or an array of either.
func (t resolvedType) collatable() bool {
	return t.kind == rtText || t.kind == rtBpchar ||
		(t.kind == rtArray && t.elem != nil && (t.elem.kind == rtText || t.elem.kind == rtBpchar))
}

func intType(t resolvedType) (scalarType, bool) {
	if t.kind == rtInt {
		return t.intTy, true
	}
	return 0, false
}

// resolvedOfColumn is the resolved type of a stored column of ty — the output type of a bare
// column projection (SELECT * / SELECT col). A column always has a concrete type, never rtNull.
func resolvedOfColumn(ty scalarType) resolvedType {
	if ty.IsInteger() {
		return resolvedType{kind: rtInt, intTy: ty}
	}
	switch {
	case ty.IsBool():
		return resolvedType{kind: rtBool}
	case ty.IsText():
		return resolvedType{kind: rtText}
	case ty.IsBpchar():
		return resolvedType{kind: rtBpchar}
	case ty.IsDecimal():
		return resolvedType{kind: rtDecimal}
	case ty.IsInterval():
		// The interval class's carrier is its one type's (builtin-registration.md §3.6 item 5).
		return intervalRT
	case ty.IsFloat32():
		return resolvedType{kind: rtFloat32}
	case ty.IsFloat64():
		return resolvedType{kind: rtFloat64}
	default:
		// The scalar the uuid family names is the preloaded uuid type (host-types.md §2.2).
		return uuidRT
	}
}

// assignableTo reports whether a projected value of type t is assignable to a colTy column for
// storage — the FAMILY-level gate INSERT ... SELECT applies up front (spec/design/grammar.md
// §24), before any row is produced (so it fires even over an empty source). It is the
// authoritative family-level subset of storeValue and MUST agree with it: an integer assigns to
// an integer or decimal column (int→decimal widens), a decimal only to a decimal column (decimal→int is
// explicit-CAST only), text only to text (a text-typed expression never becomes a uuid/bytea/datetime
// value without a CAST, as in PostgreSQL; a bare string literal adapts before this gate — at resolve,
// or via stringLiteralAdaptsTo for an INSERT ... SELECT projection), boolean→boolean, uuid→uuid, bytea→bytea, JSON identities plus the assignment-only jsonb→json
// rendering cast, a timestamp only to a timestamp column and a
// timestamptz only to a timestamptz column (the two never cross — they do not even compare,
// timestamp.md), a float to either float column (f32 → f64 widens; f64 → f32 is the assignment
// cast), and a NULL-typed projection to any column (a NOT NULL target then traps 23502
// per row). A non-assignable pair is a 42804.
func assignableTo(t resolvedType, colTy scalarType) bool {
	switch t.kind {
	case rtNull:
		return true
	case rtInt:
		// An integer also assigns to a float column through its implicit cast (float.md §6).
		return colTy.IsInteger() || colTy.IsDecimal() || colTy.IsFloat()
	case rtDecimal:
		return colTy.IsDecimal() || colTy.IsFloat()
	case rtBool:
		return colTy.IsBool()
	case rtText, rtBpchar:
		// text and bpchar assign to each other (the implicit casts, bpchar.md §6).
		return colTy.IsTextLike()
	case rtFloat32:
		// f32 assigns to a f32 OR a f64 column (the implicit, lossless widen — §2).
		return colTy.IsFloat32() || colTy.IsFloat64()
	case rtFloat64:
		// f64 assigns to a f64 column, or to a f32 column through PostgreSQL's assignment cast
		// (nearest binary32, 22003 out of range — float.md §6).
		return colTy.IsFloat()
	default:
		return false
	}
}

// stringLiteralAdaptsTo reports whether a bare string literal projected by an INSERT ... SELECT
// source adapts to a colTy column: the string-native types, whose input converts when the statement
// is analyzed (22P02/22007/22008 on malformed input, before the source runs). PostgreSQL leaves such a literal `unknown` until it meets
// the target column (spec/design/grammar.md §24); a numeric or boolean target still rejects it (42804).
func stringLiteralAdaptsTo(colTy scalarType) bool {
	e := preloadedOfScalar(colTy)
	return e != nil && e.selectLiteral
}

// rtName is t's type name, for a 42804 assignability message (the integer width is exact).
// typeNames renders a projection's resolved types as their canonical names for the public
// outcome.ColumnTypes — the `# types:` directive's assertion surface (spec/design/conformance.md
// §7). Same names as the 42804 message (rtName): the exact integer width, the unconstrained
// "decimal".
func typeNames(ts []resolvedType) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = rtName(t)
	}
	return out
}

func rtName(t resolvedType) string {
	switch t.kind {
	case rtInt:
		return t.intTy.CanonicalName()
	case rtBool:
		return "boolean"
	case rtText:
		return "text"
	case rtBpchar:
		return "bpchar"
	case rtDecimal:
		return "decimal"
	case rtFloat32:
		return "f32"
	case rtFloat64:
		return "f64"
	case rtEnum:
		return t.enum.Name
	case rtHost:
		return t.host.name
	case rtComposite:
		// A named composite is its type name; an anonymous ROW(...) is "record" (PG).
		if t.comp != nil && t.comp.named {
			return t.comp.name
		}
		return "record"
	case rtArray:
		if t.elem != nil {
			return rtName(*t.elem) + "[]"
		}
		return "array"
	case rtRange:
		// A range names itself by its element subtype (i32 → i32range — spec/design/ranges.md).
		if t.elem != nil {
			if elem, ok := rangeElemOfResolved(t.elem); ok {
				return elem.rangeName()
			}
			return "range<" + rtName(*t.elem) + ">"
		}
		return "range"
	default:
		return "unknown"
	}
}

// ctxOf returns the type a sibling operand offers an adaptable operand. For an integer literal
// this is the integer width it adopts; for a string literal, bytea/uuid/text (so it can decode
// the hex/uuid input); a bind parameter additionally adopts a decimal/boolean sibling (a literal
// ignores those — its arm keeps i64/text — so widening the mapping is safe). Only a bare NULL
// offers no context (spec/design/api.md §5).
func ctxOf(t resolvedType) *scalarType {
	switch t.kind {
	case rtInt:
		ty := t.intTy
		return &ty
	case rtText:
		ty := scalarText
		return &ty
	case rtBpchar:
		// A bpchar sibling adapts a string literal (and a parameter) to bpchar (bpchar.md §5).
		ty := scalarBpchar
		return &ty
	case rtBool:
		ty := scalarBool
		return &ty
	case rtDecimal:
		ty := scalarDecimal
		return &ty
	case rtFloat32:
		ty := scalarFloat32
		return &ty
	case rtFloat64:
		ty := scalarFloat64
		return &ty
	case rtHost:
		// A preloaded type offers the scalar its family names (uuid, bytea), so a sibling literal or ARRAY[…]
		// adapts to it as to a built-in type (host-types.md §2.2); a registered host type offers none.
		if ty, ok := t.host.familyScalar(); ok {
			return &ty
		}
		return nil
	default:
		return nil
	}
}

// isBytea reports the preloaded bytea type (layout-classes.md §13.7).
func (t resolvedType) isBytea() bool { return t.kind == rtHost && t.host == byteaHostType }

// isJson reports the json type, its preloaded entry (builtin-registration.md §3.6 item 5).
func (t resolvedType) isJson() bool { return t.kind == rtHost && t.host == jsonHostType }

// jsonRT is json's resolved type.
var jsonRT = resolvedType{kind: rtHost, host: jsonHostType}

// isJsonb reports the jsonb type, its preloaded entry (builtin-registration.md §3.6 item 5).
func (t resolvedType) isJsonb() bool { return t.kind == rtHost && t.host == jsonbHostType }

// inClass reports a type on the host path whose entry's layout class is c (a property no type name
// states: no host type may claim the jsonb class, layout-classes.md §13.7 7j item 5).
func (t resolvedType) inClass(c layoutClass) bool {
	return t.kind == rtHost && t.host != nil && t.host.class() == c
}

// jsonbRT is jsonb's resolved type.
var jsonbRT = resolvedType{kind: rtHost, host: jsonbHostType}

// isJsonPath reports the jsonpath type, its preloaded entry (builtin-registration.md §3.6 item 5).
func (t resolvedType) isJsonPath() bool { return t.kind == rtHost && t.host == jsonpathHostType }

// isTime reports the time type, its preloaded entry (builtin-registration.md §3.6 item 5).
// dateConvertTo is a reDateConvert node's target value kind: its entry's (time, carried as
// castElem) or its scalar's.
func (e *rExpr) dateConvertTo() ValueKind {
	if e.castElem != nil && e.castElem.Host != nil {
		return e.castElem.Host.valueKind
	}
	switch e.result {
	case carrierInterval:
		return ValInterval
	}
	panic("BUG: a date conversion to a non-datetime type")
}

func (t resolvedType) isTime() bool { return t.kind == rtHost && t.host == timeHostType }

// isDate reports the date type, its preloaded entry (builtin-registration.md §3.6 item 5).
func (t resolvedType) isDate() bool { return t.kind == rtHost && t.host == dateHostType }

// ownCompareMessage reports a built-in with no scalar member whose cross-family comparison keeps
// its family's own 42804 text (interval's, date's: classifyComparable), as its scalar's did, rather
// than a host type's.
func (t resolvedType) ownCompareMessage() bool {
	return t.isInterval() || t.isDate() || t.isTimestamp() || t.isTimestamptz()
}

// isTimestamptz reports the timestamptz type, its preloaded entry (builtin-registration.md §3.6
// item 5).
func (t resolvedType) isTimestamptz() bool { return t.kind == rtHost && t.host == timestamptzHostType }

// rendersInZone reports a type whose text render reads the session zone: timestamptz, or a host type
// naming timestamptz_io (builtin-registration.md §7 step 6c item 6c), whose cast to text is then
// STABLE.
func (t resolvedType) rendersInZone() bool {
	return t.kind == rtHost && t.host != nil && (t.host == timestamptzHostType || t.host.zoneOutput)
}

// timestamptzRT is timestamptz's resolved type.
var timestamptzRT = resolvedType{kind: rtHost, host: timestamptzHostType}

// isTimestamp reports the timestamp type, its preloaded entry (builtin-registration.md §3.6 item 5).
func (t resolvedType) isTimestamp() bool { return t.kind == rtHost && t.host == timestampHostType }

// timestampRT is timestamp's resolved type.
var timestampRT = resolvedType{kind: rtHost, host: timestampHostType}

// dateRT is date's resolved type.
var dateRT = resolvedType{kind: rtHost, host: dateHostType}

// isInterval reports the interval type, its preloaded entry (builtin-registration.md §3.6 item 5).
func (t resolvedType) isInterval() bool { return t.kind == rtHost && t.host == intervalHostType }

// intervalRT is interval's resolved type.
var intervalRT = resolvedType{kind: rtHost, host: intervalHostType}

// timeRT is time's resolved type.
var timeRT = resolvedType{kind: rtHost, host: timeHostType}

// jsonpathRT is jsonpath's resolved type.
var jsonpathRT = resolvedType{kind: rtHost, host: jsonpathHostType}

// equatable reports a type that has an equality, and so an order (layout-classes.md §13.3): a
// scalar unless its scalars.toml row says `equality = "none"` (json, jsonpath), a host type unless
// registered not comparable (host-types.md §2.3). A container answers by classifyComparable's
// recursion over its elements or fields.
func (t resolvedType) equatable() bool {
	if t.kind == rtHost {
		return t.host == nil || t.host.comparable()
	}
	if c := ctxOf(t); c != nil {
		return c.hasEquality()
	}
	return true
}

// rExprKind tags a resolved expression node.
type rExprKind int

const (
	reColumn rExprKind = iota
	// reParam is a bind parameter, by 0-based index into the bound-values slice passed to eval.
	// Its static type was inferred from context at resolve (spec/design/api.md §5); the value is
	// supplied (and coerced) before evaluation.
	reParam
	reConstInt
	reConstBool
	reConstText
	reConstDecimal
	reConstTimestamp
	reConstTimestamptz
	reConstDate
	// reConstTime is a parsed time literal: µs since midnight in cInt (spec/design/time.md).
	reConstTime
	reConstInterval
	reConstFloat32
	reConstFloat64
	// reConstJson is a json constant — JSON text stored VERBATIM (spec/design/json.md §4), validated
	// well-formed at resolve. Held in cText (the verbatim text).
	reConstJson
	// reConstJsonb is a jsonb constant — the canonical tagged-node tree (spec/design/json.md §2),
	// parsed + canonicalized at resolve. Held in cJsonb.
	reConstJsonb
	// reConstJsonPath is a jsonpath constant — the canonical normalized source text
	// (spec/design/jsonpath.md, P1a), compiled + rendered at resolve. Held in cText.
	reConstJsonPath
	reConstNull
	reCast
	// reArrayCast is a cast that INVOLVES an array type (spec/design/array.md §7), none expressible
	// by the scalar reCast node (whose `result` is a ScalarType): runtime text → T[] (array_in per
	// row), array → text (array_out per row), and element-wise array → other-element-array (each
	// element through the scalar cast). `castElem` is the target element ColType for the two
	// array-producing casts and nil for array → text; the eval branches on the runtime value.
	reArrayCast
	// reCompositeCast is a runtime cast that INVOLVES a composite type (spec/design/composite.md §8):
	// text → composite (record_in per row; `castElem` is the target composite ColType) and composite →
	// text (record_out per row; `castElem` nil). The eval branches on the runtime value (Text vs
	// Composite). A ROW(…)::type cast needs no node — its fields are cast individually.
	reCompositeCast
	// reDomainCoerce is a value assigned to a domain-typed target by a cast (spec/design/domain.md
	// §4): operand is the conversion to the domain's erased base, then the check plan domPlan runs on
	// its value. domLabel (when domLabeled) is the domain's declared type text for a domain cast — one
	// operator_eval, rendered cast(operand as label) — else the plan a cast to a composite type with
	// domain-typed fields runs, which renders and charges as its operand alone.
	reDomainCoerce
	// reAssignCoerce is a virtual generated column's assignment coercion
	// (spec/design/generated-columns.md §5.2): operand's value converted to the column's type and
	// typmod exactly as a stored generated value is (coerceForStore — numeric(4,1) rounds,
	// varchar(2) raises 22001). A NULL passes through. One operator_eval per node. assignTy /
	// assignTm / assignCol are the column's type, typmod and name.
	reAssignCoerce
	// reHostTypmod is an explicit cast or typed literal naming a host type with a type modifier
	// (`x::bounded(3)`, spec/design/host-types.md §2.5): operand's value coerced to the typmod by the
	// type's typmod_apply — each element of an array when castElem is an array type. castElem is the
	// target host type (or array of it), cInt the typmod, negated the explicit flag (always true
	// here). One operator_eval per typmod_apply call; a NULL passes through.
	reHostTypmod
	reNeg
	reNot
	reArith
	reCompare
	reAnd
	reOr
	// reInList is a literal `x IN (v1, …, vn)` list with n ≥ 2 (grammar.md §20, cost.md §7f): its
	// operands, held in `sargs`, are the resolved `x = vi` in list order, and the node is exactly the
	// left-deep OR chain `((x = v1 OR x = v2) OR …) OR x = vn` — its value, charges, folding,
	// estimate, rendering and point extraction are the chain's — held flat, so no walk descends once
	// per element. A one-element list resolves to its single `=`. `NOT IN` wraps it in reNot.
	reInList
	reIsNull
	// reIsJson is `operand IS [NOT] JSON …` (json-sql-functions.md §5): well-formedness + optional
	// kind / unique-keys test over a string / json / jsonb operand. A NULL operand → NULL; else a
	// definite boolean (NOT-negated when `negated`). `jpKind` selects the kind word; `jpUnique`
	// selects WITH UNIQUE KEYS.
	reIsJson
	// reIsBool is `operand IS [NOT] {TRUE | FALSE | UNKNOWN}` (grammar.md §66): boolTest names the
	// truth value, negated the NOT. Never NULL. No access path, estimate, implication proof or
	// pushdown reads it.
	reIsBool
	// reJsonCtor is `JSON(text [(WITH|WITHOUT) UNIQUE [KEYS]])` (json-sql-functions.md §5): validate a
	// string as a `json` value (verbatim). The operand reuses `operand`; `jpUnique` carries WITH UNIQUE
	// KEYS. A NULL operand → NULL; a malformed string → 22P02; a duplicate key under jpUnique → 22030.
	reJsonCtor
	reDistinct
	reLike
	// reRegex is `lhs ~ rhs` / `~*` / `!~` / `!~*` — a regular-expression match (regex.md). Matched
	// by the hand-written Pike VM (regex.go); negated carries `!~`/`!~*`, insensitive carries
	// `~*`/`!~*` (both sides simple-lowercased like ILIKE). A constant pattern is precompiled once.
	reRegex
	// reCasing is upper(text)/lower(text) — Unicode case folding (collation.md §16). casingUpper
	// selects the direction; folds via the Environment's property table or the ASCII baseline.
	reCasing
	// reAtTimeZone is `value AT TIME ZONE zone` (grammar.md §49, timezones.md §6), desugared from the
	// operator and a bare timezone(zone, value) call. lhs is the zone (text), rhs the value;
	// atTzToTimestamptz selects the direction (false: timestamptz→timestamp; true: timestamp→
	// timestamptz). Reads the Environment's loaded zone set; unknown zone 22023, NULL propagates,
	// ±infinity passes through.
	reAtTimeZone
	// reDateTrunc is date_trunc(unit, value[, zone]) (timezones.md §9.1). sargs is [unit, value] or
	// [unit, value, zone]; for a timestamptz value the truncation is in zone (3-arg) or the session
	// zone (2-arg), charging the timezone unit. The result family is the value family.
	reDateTrunc
	// reExtract is EXTRACT(field FROM value) (timezones.md §9.2). cText is the lowercased field
	// (validated at resolve); operand is the value. For a timestamptz value every field but `epoch` is
	// computed in the session zone (charging timezone).
	reExtract
	// reDateConvert is a cross-family datetime cast (timezones.md §9.3): operand cast to `result`
	// (timestamp/timestamptz/date) from another datetime family — or the runtime text → date cast
	// (date.md §6). The casts crossing the timestamptz boundary consult the session zone (charging
	// timezone); ±infinity and NULL pass through.
	reDateConvert
	// reDateClock is a clock-relative date literal — 'today' / 'now' (0), 'tomorrow' (+1),
	// 'yesterday' (−1) — resolved to a STABLE node, never folded (date.md §6): at eval it reads the
	// STATEMENT clock (once per statement, like now()) and takes its day in the SESSION zone
	// (charging timezone), shifted by cInt days. Flagged non-immutable at birth (42P17 in an index
	// expression). 'epoch' is not this node — it folds to the constant 1970-01-01.
	reDateClock
	reCase
	// reCoalesce is COALESCE(a, b, …) (spec/design/grammar.md §51) — lazy like reCase: arguments
	// (in `sargs`) are evaluated left to right, each at most once, stopping at the first non-NULL
	// (the second sanctioned short-circuit, cost.md §3). Argument types unify exactly like CASE
	// result arms; `caseDecimal` is reused for the widen-to-decimal flag.
	reCoalesce
	// reGreatestLeast is GREATEST(a, b, …) / LEAST(a, b, …) (spec/design/grammar.md §52) — the
	// variadic max/min. EAGER (unlike reCoalesce): every argument (in `sargs`) is evaluated. NULL
	// arguments are ignored; the result is NULL only when every argument is NULL. `greatest`
	// selects max vs min; the winner is chosen by the unified type's total order (valueCmp).
	// `caseDecimal` is reused for the widen-to-decimal flag.
	reGreatestLeast
	// reNullIf is NULLIF(a, b) (spec/design/grammar.md §58): `sargs` is exactly [a, b], both
	// evaluated (EAGER). Equal non-NULL operands give NULL; otherwise the result is a. caseDecimal
	// widens an integer a to decimal (an integer a facing a decimal b); nullifWidenFloat compares a
	// mixed-width float pair at f64 while the result keeps a's width.
	reNullIf
	// reScalarFunc is a scalar-function call (abs/round, spec/design/functions.md §9),
	// evaluated per row in any context.
	reScalarFunc
	// reHostFunc is a HOST-defined scalar-function call (spec/design/extensibility.md §4.2 / §5.1) —
	// the injection seam that reaches a host-registered kernel, which the compiled scalarFunc switch
	// cannot. Reuses `index` for the frozen-registry id, `cText` for the (exact) name (so
	// EXPLAIN renders it without the registry), `sargs` for the argument nodes, and `result` for the
	// declared scalar result type. STRICT (a NULL arg → NULL, short-circuited in eval like
	// reScalarFunc). Kept a distinct kind so the built-in path stays monomorphized (§5).
	reHostFunc
	// reArrayFunc is a polymorphic array-function call (spec/design/array-functions.md §3),
	// evaluated per row. Distinct from reScalarFunc: it resolves over anyarray/anyelement (§2) and
	// its builders return an array; NULL handling is per-kernel (the introspectors propagate, the
	// builders are non-strict), so there is no blanket NULL short-circuit at eval.
	reArrayFunc
	// reRangeFunc is a polymorphic range accessor call (spec/design/range-functions.md §1 — lower/
	// upper/isempty/lower_inc/upper_inc/lower_inf/upper_inf), evaluated per row. Like reArrayFunc it
	// resolves over a pseudo-family (anyrange, binding ELEM := the element type) and reuses `sargs`
	// for its single range argument; `rfunc` selects the kernel. All are STRICT (a NULL range → NULL,
	// handled in the kernel). The result type lives in the surrounding resolvedType.
	reRangeFunc
	// reRegexFunc is a regex scalar function call (spec/design/regex.md §8 — regexp_replace → text,
	// regexp_match → text[]). Like reArrayFunc the result type lives in the surrounding resolvedType;
	// `rxFunc` selects the kernel and its arg nodes reuse `sargs`. STRICT (a NULL arg → NULL). A
	// constant pattern is precompiled into rxProgram (regex.md §5), charged once via rxCompileCharged.
	reRegexFunc
	// reRangeCtor is a range CONSTRUCTOR call (spec/design/range-functions.md §2 — i32range(lo, hi[,
	// bounds]) and the five siblings), evaluated per row. `relem` is the range's element scalar (the
	// result range type is recovered from it, a bijection); its 2 bound nodes plus an optional
	// bounds-flags TEXT node reuse `sargs`. Non-strict (null = "none"): a NULL bound is an infinite
	// bound, handled in the kernel — there is no blanket NULL short-circuit. The kernel coerces each
	// bound to relem (assignment-style), reads the bounds flags, and finalizes (canonicalize /
	// order-check / empty-normalize).
	reRangeCtor
	// reRangeOp is a range BOOLEAN operator (spec/design/range-functions.md §3 — @> <@ && << >> &< &>
	// -|-), evaluated per row. Its two operand nodes reuse `sargs`; `rop` selects the kernel. STRICT —
	// a NULL operand → NULL (handled in the eval arm). `relem` carries the range's element scalar, used
	// only by the roContainsElem/roElemContainedBy element overloads to coerce the bare-element operand
	// to the range's element type at eval; unused (but carried) for the range-against-range operators.
	reRangeOp
	// reRangeSetOp is a range SET operator (spec/design/range-functions.md §4 — `+` union, `-`
	// difference, `*` intersection, and range_merge), evaluated per row. Its two range operand nodes
	// reuse `sargs`; `rsop` selects the kernel. STRICT — a NULL operand → NULL (handled in the eval
	// arm). Unlike reRangeOp it carries no element scalar — the kernels work off the self-describing
	// operand values, and the result range type is fixed at resolve. The kernels (rangeUnion/
	// rangeIntersect/rangeMinus) live in range.go; `+`/`-` raise 22000 on a non-contiguous result.
	reRangeSetOp
	// reVariadic is a VARIADIC argument-counting call (spec/design/array-functions.md §12 —
	// num_nulls/num_nonnulls). Non-strict (null = "none"): no blanket NULL short-circuit. Its
	// argument nodes reuse `sargs`; `variadicArray` records the call shape (false = the spread form,
	// counting sargs' null-ness directly; true = the VARIADIC-array form, one sargs operand whose
	// flattened elements are counted, a NULL whole-array → NULL). Result is always i32.
	reVariadic
	// reJsonBuild is a VARIADIC json/jsonb builder (json-sql-functions.md §2 — json[b]_build_array /
	// _object). Non-strict: a NULL argument is included as JSON null (array) or a value (object).
	// `jbKind` selects array vs object; `jbJson` selects the json (compact / PG builder-spacing) vs
	// jsonb (canonical) render; `variadicArray` records the VARIADIC-array call shape (the lone array
	// operand is spread; a NULL whole-array → NULL). Argument nodes reuse `sargs`. The result type
	// (json/jsonb) is fixed at resolve from the catalog.
	reJsonBuild
	// reJsonSetInsert is `jsonb_set` / `jsonb_insert` (json-sql-functions.md §2): a jsonb path
	// mutation. `sargs` is `[target jsonb, path text[], value jsonb, flag boolean]` — STRICT (any
	// NULL → SQL NULL, including a NULL path element). `psMode` selects replace-or-create (Set) vs
	// insert (Insert); the boolean flag is create_if_missing (Set) / insert_after (Insert). `psLax`
	// is `jsonb_set_lax` (psSet): a fifth `null_value_treatment text` arg, and NOT strict in the
	// value — a SQL NULL value is handled by the treatment.
	reJsonSetInsert
	// reJsonObject is `json_object` / `jsonb_object` (json-sql-functions.md §2): build an object from
	// text array(s). `sargs` is one `text[]` of alternating keys/values, or two `text[]` (keys,
	// values). Every VALUE becomes a JSON string (a NULL value → JSON null); a NULL key → 22004; an
	// odd one-array / mismatched two-array length → 2202E. STRICT in the whole array argument(s) (a
	// NULL array → SQL NULL). `jbJson` true ⇒ the json result (insertion order + dups + " : "
	// spacing); false ⇒ the jsonb result (canonical: last-wins dedup + sorted keys).
	reJsonObject
	// reJsonImage is a JSON-image function — to_json / to_jsonb / array_to_json / row_to_json
	// (json-sql-functions.md §2.2), selected by `jiFunc`. `sargs` = [value] or, for the array/row
	// forms, [value, pretty boolean]; STRICT (any NULL → SQL NULL). `jiType` is the value's static type
	// (a composite's field names key its members), or rtNull for an untyped NULL argument.
	reJsonImage
	// reJsonPathFn is a scalar jsonpath query function (P2, jsonpath.md §5): jsonb_path_exists /
	// jsonb_path_query_first / jsonb_path_query_array / jsonb_path_match (`sargs` = [target jsonb, path
	// jsonpath, vars jsonb, silent boolean], `jpTz` for the _tz form) or the @? / @@ operator (`sargs`
	// = [target, path]); STRICT (any NULL → SQL NULL). `jpFnKind` selects which function. The path is
	// recompiled from its canonical text at eval.
	reJsonPathFn
	// reJsonSqlFn is a SQL/JSON query function JSON_EXISTS / JSON_VALUE / JSON_QUERY (json-sql-functions.md
	// §5, S2). `sargs` = [ctx, path, PASSING values…]: ctx produces the context jsonb (or json/text,
	// coerced), path the jsonpath, and each PASSING value a jsonpath variable named by
	// `jsPassingNames`; a NULL ctx/path → SQL NULL. `jsKind` selects which function; `result`/`typmod` the
	// RETURNING type; `jsWrapper`/`jsKeepQuotes`/`jsOnEmpty`/`jsOnError` drive the result. A SQL/JSON
	// (class-22) error honors ON ERROR; anything else propagates.
	reJsonSqlFn
	// reOuterColumn is a correlated column reference (spec/design/grammar.md §26): the column
	// `index` of the enclosing row `level` hops out (1 = immediate parent). A leaf.
	reOuterColumn
	// reSubquery is a CORRELATED subquery, re-executed per outer row at eval (the uncorrelated pass
	// turns an uncorrelated one into an reInitPlan before exec).
	reSubquery
	// reInValues is a folded uncorrelated `IN (subquery)`: the subquery ran once yielding `list`;
	// per row it tests `lhs` for three-valued membership.
	reInValues
	// reQuantified is a quantified array comparison `lhs op ANY/ALL(array)`
	// (spec/design/array-functions.md §11) — the array spelling of IN. `lhs` is the scalar, `rhs`
	// the array node, `op` the comparison, `quantAll` true for ALL. At eval the three-valued fold
	// over the array's flattened elements reuses the IN-list membership semantics, charging per
	// element like reInValues.
	reQuantified
	// reWidthBucketArray is width_bucket(operand, thresholds) — the array-threshold variant
	// (array-functions.md §14), PostgreSQL's width_bucket_array: a binary search over a thresholds
	// array ASSUMED sorted ascending (not checked), yielding the count of thresholds <= operand as
	// i32. `lhs` is the operand, `rhs` the thresholds array, `collation` the text comparison
	// collation (nil = C / non-text). STRICT like a scalar function: a NULL operand → NULL without
	// evaluating `rhs`. A multidimensional array is 2202E, a NULL element 22004. Charges one
	// operator_eval for the node plus one per search step (plus decimal_work / collate).
	reWidthBucketArray
	// reRow is a ROW(...) composite constructor (spec/design/composite.md §1): its field nodes are
	// held in sargs (so the existing fold / references-outer / touched-set walks recurse into them
	// for free). Evaluates to a ValComposite; one operator_eval per node (cost.md §9).
	reRow
	// reArray is an ARRAY[...] constructor (spec/design/array.md §1): its element nodes are held in
	// sargs (so the fold / references-outer / touched-set walks recurse for free). Evaluates to a
	// ValArray; one operator_eval per node. `nested` stacks sub-arrays into a higher dimension (§4).
	reArray
	// reConstArray is a folded array constant (the value_to_rexpr equivalent), preserving its shape;
	// it evaluates to its ValArray directly (cArray).
	reConstArray
	// reConstRange is a folded range constant ('[1,5)'::i32range, already canonicalized at resolve);
	// it evaluates to its ValRange directly (cRange).
	reConstRange
	// reField is field selection `(composite).field` (spec/design/composite.md §S4): evaluate
	// `operand` (the base) to a composite value and return its `index`-th field (the field ordinal,
	// fixed at resolve). A whole-value-NULL composite yields NULL for any field. One operator_eval
	// per node (cost.md §9).
	reField
	// reSubscript is array element subscript `operand[sub]` (spec/design/array.md §6): evaluate
	// `operand` (the base array) and `sub` (the index) and return the 1-based element. A NULL array,
	// a NULL index, or an out-of-bounds index yields NULL (PG — never an error). One operator_eval
	// per node.
	reSubscript
	// reJsonGet is a jsonb accessor operator (`-> ->> #> #>>`, spec/design/json-sql-functions.md §1, J4).
	// `jgop` selects field/index vs path and text-vs-jsonb; `lhs` evaluates to a jsonb document; `rhs` is
	// the key (text), array index (integer), or path (`text[]`). The result is jsonb (`-> #>`) or text
	// (`->> #>>`), and is SQL NULL when the access misses (or when base/arg is NULL — the operators are
	// strict).
	reJsonGet
	// reJsonContains is `a @> b` jsonb deep containment (spec/design/json-sql-functions.md §1, J5):
	// does `a` contain `b`. `<@` resolves to this with the operands swapped (`lhs`=a, `rhs`=b).
	// Boolean; strict (a NULL operand → NULL).
	reJsonContains
	// reJsonHasKey is `jsonb ? text` / `?| text[]` / `?& text[]` key-existence
	// (spec/design/json-sql-functions.md §1, J5). `hasKey` selects one-key / any-key / all-keys;
	// `lhs` is the jsonb base, `rhs` the text key or text[] of keys. Boolean; strict.
	reJsonHasKey
	// reJsonConcat is `a || b` jsonb concatenate / shallow-merge (spec/design/json-sql-functions.md
	// §1, J6). `lhs`/`rhs` are the two jsonb operands. Result jsonb; strict (a NULL operand → NULL).
	reJsonConcat
	// reJsonDelete is `jsonb - text|int|text[]` (delete key/index/keys) and `jsonb #- text[]` (delete
	// at path) — the J6 mutation deletes (spec/design/json-sql-functions.md §1). `delKind` selects the
	// form; `lhs` is the jsonb document, `rhs` the key/index/key-array/path. Result jsonb; strict; a
	// delete from a scalar (or an integer index into an object) is `22023`.
	reJsonDelete
	// reInitPlan is an UNCORRELATED subquery after the uncorrelated pass (spec/design/grammar.md
	// §26): it keeps the reSubquery's fields (subPlan, subKind, lhs, negated, rowValued, op,
	// quantAll, collation, elemExact, elemPromoted) and its shared `init` slot runs the body once, on
	// first use; every evaluation reads the slot's result. A scalar or EXISTS one is then a leaf (it
	// charges only its one execution); an IN / quantified one charges as the folded reInValues /
	// constant-array reQuantified it stands for.
	reInitPlan
	// reConstEnum is an enum constant (spec/design/enum.md): the shared label entry of its type, held
	// in cEnum. Outside the fold value domain (planner.md §3.7).
	reConstEnum
	// reConstHost is a host-type constant (spec/design/host-types.md §3): a literal read by the
	// type's input at resolve, held in cHost.
	reConstHost
	// reConstBpchar is a bpchar constant — the value with its padding, held in cText
	// (spec/design/bpchar.md §2): a string literal adapted to bpchar, or a folded `'x'::char(n)`.
	reConstBpchar
	// reEnumFunc is an enum support function — enum_first / enum_last / enum_range
	// (spec/design/enum.md §6) — over the label table enumTy captured at resolve. Its arguments (in
	// sargs) supply only their type (and, for the two-argument enum_range, the bounds). Stable,
	// non-strict, never folded.
	reEnumFunc
	// reRowFloat is a composite operand of a comparison with its integer and decimal fields converted
	// to f64 where the other side's field is a float (floatConv, rowFloatConvs; float.md §6): 22003 as
	// the cast node, charged nothing — a conversion inside the comparison.
	reRowFloat
)

// enumFunc selects the enum support function of a reEnumFunc node (spec/design/enum.md §6).
type enumFunc int

const (
	efFirst enumFunc = iota
	efLast
	// efRange is enum_range(anyenum) — every label.
	efRange
	// efRangeBetween is enum_range(anyenum, anyenum) — the labels between two bounds, inclusive.
	efRangeBetween
)

// name is the SQL name of the support function.
func (f enumFunc) name() string {
	switch f {
	case efFirst:
		return "enum_first"
	case efLast:
		return "enum_last"
	default:
		return "enum_range"
	}
}

// jsonGetOp selects which jsonb accessor operator an reJsonGet node applies
// (spec/design/json-sql-functions.md §1).
type jsonGetOp int

const (
	jgArrow         jsonGetOp = iota // `->` — field by key (text arg) or element by index (integer arg); result jsonb.
	jgArrowText                      // `->>` — same access, rendered as text.
	jgHashArrow                      // `#>` — get at a `text[]` path; result jsonb.
	jgHashArrowText                  // `#>>` — get at a `text[]` path, rendered as text.
)

// hasKeyKind selects which jsonb key-existence operator an reJsonHasKey node applies
// (spec/design/json-sql-functions.md §1, J5).
type hasKeyKind int

const (
	hkOne hasKeyKind = iota // `?` — a single key (text) exists.
	hkAny                   // `?|` — any key of a `text[]` exists.
	hkAll                   // `?&` — all keys of a `text[]` exist.
)

// deleteKind selects which jsonb delete form an reJsonDelete node applies
// (spec/design/json-sql-functions.md §1, J6).
type deleteKind int

const (
	dkKey   deleteKind = iota // `jsonb - text` — delete a key (object) or matching string elements (array).
	dkIndex                   // `jsonb - int` — delete the array element at an index.
	dkKeys                    // `jsonb - text[]` — delete each key.
	dkPath                    // `jsonb #- text[]` — delete the element at a path.
)

// subqueryKind selects which subquery form an reSubquery node is (spec/design/grammar.md §26).
type subqueryKind int

const (
	sqScalar subqueryKind = iota
	sqArray
	sqExists
	sqIn
	// sqQuantified is `lhs op ANY/ALL(SELECT …)` (array-functions.md §11.6): the node carries the
	// comparison `op` and `quantAll`, and the body's single column folds through quantifiedMembership
	// exactly like the array form. Survives as an reSubquery node only when CORRELATED; an
	// uncorrelated one becomes an reInitPlan.
	sqQuantified
)

// scalarFunc selects a scalar function (kind = "function"). The overload (integer vs decimal)
// is recovered at eval from the argument's runtime value.
type scalarFunc int

const (
	sfAbs scalarFunc = iota
	// The integer bitwise operators `&` `|` `#` `~` `<<` `>>` (spec/design/functions.md §2.1), at the
	// width of `result`.
	sfBitAnd
	sfBitOr
	sfBitXor
	sfBitNot
	sfShl
	sfShr
	sfRound
	// Float scalar functions (spec/design/float.md §8). The exact / correctly-rounded set
	// (in-contract): sfFloatAbs, sfCeil, sfFloor, sfTrunc, sfFloatRound (1- and 2-arg), sfSqrt.
	// The transcendental set (exempted, native libm): sfExp, sfLn, sfLog10, sfPow, sfSin, sfCos,
	// sfTan. The width of the call is recorded in `result` (Float32/Float64).
	sfFloatAbs
	sfCeil
	sfFloor
	sfTrunc
	sfFloatRound
	sfSqrt
	sfExp
	sfLn
	sfLog10
	sfPow
	// sfLog — base-10 (1-arg) / arbitrary-base (2-arg) logarithm over decimal (decimal.md §8).
	// Decimal-only (no float `log`); the EXACT-numeric kernel, IN-CONTRACT.
	sfLog
	sfSin
	sfCos
	sfTan
	// sfCbrt is the real cube root (float.md §8) — transcendental, exempted; no domain
	// restriction (cbrt of a negative is the negative real root).
	sfCbrt
	// sfPi is the constant π as f64 (float.md §8) — zero-arg, IN-CONTRACT (same f64 literal in
	// every core), not in the transcendental ledger.
	sfPi
	// sfRadians is degrees → radians (float.md §8): x · RADIANS_PER_DEGREE. A single
	// correctly-rounded IEEE multiply, IN-CONTRACT (not ledgered).
	sfRadians
	// sfDegrees is radians → degrees (float.md §8): x / RADIANS_PER_DEGREE. A single
	// correctly-rounded IEEE divide, IN-CONTRACT (not ledgered).
	sfDegrees
	// sfAsin is the inverse sine in radians (float.md §8) — transcendental, exempted; domain
	// [-1, 1], |x| > 1 (or ±Inf) → 22003, NaN propagates.
	sfAsin
	// sfAcos is the inverse cosine in radians (float.md §8) — transcendental, exempted; same
	// domain [-1, 1] as asin.
	sfAcos
	// sfAtan is the inverse tangent in radians (float.md §8) — transcendental, exempted; no
	// domain restriction (atan(±Inf) = ±π/2).
	sfAtan
	// sfAtan2 is the quadrant-aware inverse tangent of y/x (float.md §8) — transcendental,
	// exempted; two float operands (widened to f64), no domain trap.
	sfAtan2
	// sfCot is the cotangent, 1/tan(x) (float.md §8) — transcendental, exempted; cot(0) =
	// +Infinity (no trap).
	sfCot
	// Hyperbolic functions (float.md §8) — transcendental, exempted. sinh/cosh/tanh/asinh have no
	// domain trap (sinh/cosh overflow to ±Inf, PG-faithful); acosh traps below 1, atanh outside
	// [-1, 1] (atanh(±1) = ±Inf is admissible).
	sfSinh
	sfCosh
	sfTanh
	sfAsinh
	sfAcosh
	sfAtanh
	// sfSign is sign(x) → -1 / 0 / +1 (float.md §8). Decimal → numeric (scale 0), float → f64
	// (EXACT/in-contract; sign(NaN) = sign(±0) = 0, sign(±Inf) = ±1). Dispatches on the operand.
	sfSign
	// sfDiv is div(a, b) → numeric — the TRUNCATED (toward zero) integer quotient at scale 0
	// (PG div(numeric, numeric)). Computed exactly as (a − a%b)/b. Resolver-routed (the catalog
	// name "div" belongs to the `/` operator); integers promote; 22012 on a zero divisor.
	sfDiv
	// sfGcd is gcd(a, b) → the greatest common divisor (non-negative), EXACT/in-contract. Integer
	// operands → the promoted integer type (Euclid; an overflowing-magnitude result → 22003); a
	// decimal operand → numeric at scale max(sₐ, s_b). gcd(0, 0) = 0. Resolver-routed.
	sfGcd
	// sfLcm is lcm(a, b) → the least common multiple (non-negative), EXACT/in-contract, |a/gcd·b|.
	// lcm(_, 0) = 0. Integer → the promoted type (overflow → 22003); decimal → numeric. Resolver-routed.
	sfLcm
	// sfFactorial is factorial(n) → numeric — n! at scale 0 (PG factorial(bigint)). A negative
	// operand → 22003. The O(n) multiply loop is metered per step (decimal_work, guarded) so the
	// cost ceiling bounds a large factorial before its limb work runs (§13).
	sfFactorial
	// sfWidthBucket is width_bucket(op, low, high, count) → i32 — the equi-width histogram bucket.
	// Two overloads (numeric exact, float in f64); dispatches on the operand. 2201G on a bad count /
	// equal bounds (and, for float, a NaN operand / infinite bound); a result past int4 → 22003.
	sfWidthBucket
	// sfScale is scale(numeric) → i32 — the decimal's display (fractional-digit) scale (decimal.md).
	sfScale
	// sfMinScale is min_scale(numeric) → i32 — the smallest scale that represents the value exactly
	// (trailing fractional zeros dropped); zero has min_scale 0 (decimal.md).
	sfMinScale
	// sfTrimScale is trim_scale(numeric) → numeric — the value re-scaled down to its min_scale
	// (trailing zeros removed), value-identical (decimal.md).
	sfTrimScale
	// sfMakeInterval builds an interval from its (named/defaulted) integer components plus the
	// f64 secs (spec/design/functions.md §11). The one scalar function returning interval.
	sfMakeInterval
	// sfMakeTimestamp builds a zoneless timestamp from the named (un-defaulted) date/time fields
	// plus the f64 sec — the make_interval sibling (spec/design/functions.md §11).
	sfMakeTimestamp
	// sfMakeTimestamptz builds a timestamptz: as sfMakeTimestamp, then interprets the wall clock in
	// the session zone (6-arg) or the explicit timezone text (7-arg), charging one timezone unit (§11).
	sfMakeTimestamptz
	// sfMakeDate builds a date from (year, month, day) — the make_timestamp sibling
	// (spec/design/functions.md §11); a negative year is BC, year zero / bad fields trap 22008.
	sfMakeDate
	// sfMakeTime builds a time from (hour, min, sec) — PG's make_time with its float_time_overflows
	// checks, 22008 past them (spec/design/time.md §8).
	sfMakeTime
	// sfLocalTime / sfLocalTimestamp are localtime() → time / localtimestamp() → timestamp (the
	// LOCALTIME / LOCALTIMESTAMP desugar — functions.md §12, time.md §8): the transaction clock as a
	// session-zone wall clock. STABLE; one timezone unit beyond operator_eval.
	sfLocalTime
	sfLocalTimestamp
	// sfCurrentDate is the SQL-standard niladic CURRENT_DATE (parser-desugared, also callable):
	// the transaction clock's day in the session zone — the 'today' literal as a function
	// (spec/design/date.md §6). STABLE; charges one timezone unit beyond operator_eval.
	sfCurrentDate
	// sfDatePart is date_part(field, source) — the float8-returning EXTRACT twin
	// (spec/design/timezones.md §9.2): the shared extract kernel, then decimal → f64. The field is
	// a RUNTIME text value validated per row; a date source WIDENS TO MIDNIGHT (the timestamp
	// matrix applies — PG's own definition); a timestamptz source decomposes in the session zone.
	sfDatePart
	// interval normalizers (spec/design/interval.md §5.1): justify_hours / justify_days /
	// justify_interval(interval) → interval; a field beyond i32 traps 22008.
	sfJustifyHours
	sfJustifyDays
	sfJustifyInterval
	// age(timestamp[tz], timestamp[tz]) → interval, and the one-argument age(x) =
	// age(CURRENT_DATE at midnight, x) — PostgreSQL's symbolic field-wise difference with borrow
	// (spec/design/interval.md §5.2). A timestamptz decomposes in the session zone; the one-arg
	// form reads the transaction clock (STABLE). Any ±infinity operand traps 22008.
	sfAge
	// uuid extractors (spec/design/functions.md §12): pure inspectors of a uuid's bits.
	// sfUuidExtractVersion → i16 (NULL off-RFC-variant); sfUuidExtractTimestamp → timestamptz
	// (the embedded instant for v1/v7, else NULL).
	sfUuidExtractVersion
	sfUuidExtractTimestamp
	// uuid generators (spec/design/entropy.md §3): volatile. sfUuidv4 → random; sfUuidv7 → ms
	// timestamp + monotonic counter + random, with an optional interval shift.
	sfUuidv4
	sfUuidv7
	// current-time functions (spec/design/entropy.md §1): sfNow → timestamptz, the transaction clock
	// read ONCE and reused (STABLE; current_timestamp is parser sugar for it); sfClockTimestamp →
	// timestamptz, the clock seam read on EVERY call (VOLATILE).
	sfNow
	sfClockTimestamp
	// sequence value functions (spec/design/sequences.md §4/§6): sfNextval(text) → i64 advances
	// the named sequence and MUTATES the per-statement pending state (write path); sfCurrval(text)
	// → i64 is a pure session-state read. sfSetval(text, i64[, bool]) → i64 sets the counter
	// (also a write); sfLastval() → i64 reads the most-recent-nextval session value (pure read).
	sfNextval
	sfCurrval
	sfSetval
	sfLastval
	// json/jsonb processing functions (B1, spec/design/json-sql-functions.md §2). The json* and
	// jsonb* variants share a kernel; the only difference is the json overload parses the verbatim
	// text first. All propagate a SQL NULL input.
	// json[b]_typeof → the JSON type name (object/array/string/number/boolean/null).
	sfJsonbTypeof
	sfJsonTypeof
	// json[b]_array_length → the array element count; a non-array is 22023.
	sfJsonbArrayLength
	sfJsonArrayLength
	// json[b]_strip_nulls → recursively remove object members whose value is JSON null.
	sfJsonbStripNulls
	sfJsonStripNulls
	// jsonb_pretty → an indented multi-line render.
	sfJsonbPretty
	// json_serialize(json|jsonb) → the value's text serialization (json verbatim, jsonb canonical).
	sfJsonSerialize
	// --- string / text functions (spec/design/string-functions.md). All STRICT (NULL propagates via
	// the generic scalarFunc short-circuit). Character functions count Unicode code points (Go strings
	// are UTF-8, so `range`/utf8.RuneCountInString); octet/bit functions count UTF-8 bytes.
	// length(text) → i32 — the number of characters (code points). length('héllo') = 5. Over
	// bytea, the number of bytes (§4).
	sfLength
	// octet_length(text) → i32 — the number of UTF-8 bytes. octet_length('héllo') = 6. Over bytea,
	// the number of bytes (§4).
	sfOctetLength
	// bit_length(text) → i32 — the number of UTF-8 bits = octet_length × 8. bit_length('héllo') = 48.
	// Over bytea, bytes × 8 (§4).
	sfBitLength
	// substr / substring(text, start[, count]) → text — the function form of SUBSTRING (1-based,
	// code-point indexed); over bytea the same window over bytes. A negative count is 22011
	// (string-functions.md §3/§4).
	sfSubstr
	// left(text, n) → text — the first n characters; a negative n drops the last |n| (§3).
	sfLeft
	// right(text, n) → text — the last n characters; a negative n drops the first |n| (§3).
	sfRight
	// lpad(text, length[, fill]) → text — left-pad to `length` chars with `fill` (default space);
	// a longer string truncates; an over-large length traps 54000 (§3).
	sfLpad
	// rpad(text, length[, fill]) → text — the right-hand mirror of lpad (§3).
	sfRpad
	// btrim(text[, chars]) → text — trim characters in the `chars` set from both ends (§3).
	sfBtrim
	// ltrim(text[, chars]) → text — trim the `chars` set from the LEADING end only (§3).
	sfLtrim
	// rtrim(text[, chars]) → text — trim the `chars` set from the TRAILING end only (§3).
	sfRtrim
	// replace(text, from, to) → text — replace every occurrence of substring `from` with `to` (§3).
	sfReplace
	// translate(text, from, to) → text — per-character map/delete by position in `from`/`to` (§3).
	sfTranslate
	// repeat(text, n) → text — the string concatenated n times; over-large result traps 54000 (§3).
	sfRepeat
	// reverse(text) → text — the code points in reverse order (§3).
	sfReverse
	// strpos(text, substring) → i32 — 1-based code-point position of the first match, else 0 (§3).
	// position(string, substring) (the POSITION(sub IN s) special form's call) shares it, over text
	// and bytea (byte position, §4).
	sfStrpos
	// split_part(text, delimiter, n) → text — the n-th field of the split; n=0 traps 22023 (§3).
	sfSplitPart
	// starts_with(text, prefix) → boolean — true iff the string begins with `prefix` (§3).
	sfStartsWith
	// ascii(text) → i32 — the Unicode code point of the first character; empty → 0 (§3).
	sfAscii
	// chr(int) → text — the one-character string for a Unicode code point; bad point traps (§3).
	sfChr
	// initcap(text) → text — titlecase each word (ASCII word boundaries + ASCII case fold, §3).
	sfInitcap
	// to_hex(int) → text — lowercase hex of the value's 64-bit two's-complement pattern (§3).
	sfToHex
	// encode(bytea, format) → text — render bytes as hex / base64 / escape (§3).
	sfEncode
	// decode(text, format) → bytea — parse hex / base64 / escape back to binary (§3).
	sfDecode
	// get_byte(bytea, n) → i32 — the n-th byte (0-based); out of range traps 2202E (§4).
	sfGetByte
	// set_byte(bytea, n, v) → bytea — a copy with the n-th byte set to v's low 8 bits; 2202E (§4).
	sfSetByte
	// get_bit(bytea, n) → i32 — the n-th bit (0-based, LSB first in each byte); 2202E (§4).
	sfGetBit
	// set_bit(bytea, n, v) → bytea — a copy with the n-th bit set to v (0/1, else 22023); 2202E (§4).
	sfSetBit
	// md5(text | bytea) → text — the MD5 digest as 32 lowercase hex digits; text hashes its UTF-8
	// bytes (§4).
	sfMd5
	// to_char(x, template) → text — the data-type formatting renderers (formatting.md §3, §6): a
	// timestamp, a timestamptz (decomposed in the session zone), an interval, an int4-path integer
	// (i16/i32), an int8-path i64, a decimal, an f32, an f64.
	sfToCharTimestamp
	sfToCharTimestamptz
	sfToCharInterval
	sfToCharInt4
	sfToCharInt8
	sfToCharDecimal
	sfToCharFloat4
	sfToCharFloat8
	// to_timestamp(text, template) → timestamptz; to_date(text, template) → date; to_number(text,
	// template) → decimal (formatting.md §5, §7); to_timestamp(f64) → timestamptz (Unix seconds).
	sfToTimestamp
	sfToDate
	sfToNumber
	sfToTimestampEpoch
	// sha224(bytea) → bytea — the 28-byte SHA-224 digest (§4).
	sfSha224
	// sha256(bytea) → bytea — the 32-byte SHA-256 digest (§4).
	sfSha256
	// sha384(bytea) → bytea — the 48-byte SHA-384 digest (§4).
	sfSha384
	// sha512(bytea) → bytea — the 64-byte SHA-512 digest (§4).
	sfSha512
	// overlay(string, new, start[, count]) → text / bytea — the SQL OVERLAY splice: count units from
	// start replaced by new (count defaults to length(new)); start ≤ 0 is 22011, a start + count past
	// int4 is 22003. A growth kernel (cost.md §8.1; string-functions.md §3/§4).
	sfOverlay
	// bytea || bytea → bytea — the operands' bytes appended (§4). Reached only through the `||`
	// resolver (it has no function-call name); a growth kernel (cost.md §8.1).
	sfByteaConcat
	// text || text → text — the operands' characters appended (§5). Reached only through the `||`
	// resolver, which renders a non-text operand through its text cast; a growth kernel (cost.md §8.1).
	sfTextConcat
	// quote_literal(text) → text — wrap as a SQL string literal (§3).
	sfQuoteLiteral
	// quote_ident(text) → text — wrap as a SQL identifier (§3).
	sfQuoteIdent
	// quote_nullable(text) → text — like quote_literal but NON-STRICT (NULL → 'NULL', §3).
	sfQuoteNullable
	// like_escape(pattern, escape) → text — rewrite a LIKE pattern to the default \ escape; what
	// LIKE … ESCAPE desugars to (§3, grammar.md §22).
	sfLikeEscape
	// similar_to_escape(pattern [, escape]) → text — PostgreSQL's SIMILAR-to-regex translation; what
	// SIMILAR TO … [ESCAPE …] desugars to (regex.md §8f).
	sfSimilarToEscape
)

// arrayFunc selects a polymorphic array function (spec/design/array-functions.md §3). Each name is
// single-arity, so the name alone picks the kernel; the eval recovers everything else from the
// operand values (the array's own shape header).
type arrayFunc int

const (
	afNdims         arrayFunc = iota // array_ndims(anyarray) → i32; NULL for the empty array
	afLength                         // array_length(anyarray, integer) → i32; NULL if empty / out of range
	afLower                          // array_lower(anyarray, integer) → i32
	afUpper                          // array_upper(anyarray, integer) → i32
	afCardinality                    // cardinality(anyarray) → i32; 0 for the empty array
	afDims                           // array_dims(anyarray) → text; NULL for the empty array
	afAppend                         // array_append(anyarray, anyelement) → anyarray; non-strict; 22000 if multidim
	afPrepend                        // array_prepend(anyelement, anyarray) → anyarray
	afCat                            // array_cat(anyarray, anyarray) → anyarray; 2202E on incompatible dims
	afRemove                         // array_remove(anyarray, anyelement) → anyarray; 1-D/empty only (0A000); lb preserved
	afReplace                        // array_replace(anyarray, anyelement, anyelement) → anyarray; any dim, shape preserved
	afPosition                       // array_position(anyarray, anyelement[, integer]) → i32; 1-D/empty (0A000); NULL start 22004
	afPositions                      // array_positions(anyarray, anyelement) → i32[]; 1-D/empty only (0A000)
	afContains                       // a @> b (anyarray, anyarray) → boolean; does a contain b; strict eq; any dim (§10)
	afContainedBy                    // a <@ b (anyarray, anyarray) → boolean; is a contained by b (b @> a) (§10)
	afOverlaps                       // a && b (anyarray, anyarray) → boolean; do a and b share an element; strict eq (§10)
	afToString                       // array_to_string(anyarray, text[, text]) → text; an amplifier (§15)
	afStringToArray                  // string_to_array(text, text[, text]) → text[] (§15)
)

// rangeFunc selects a polymorphic range accessor (spec/design/range-functions.md §1, RF1). Like
// arrayFunc each is single-arity, so the name alone picks the kernel; the eval recovers everything
// else from the operand range value (self-describing). All are STRICT (a NULL range → NULL).
type rangeFunc int

const (
	rfLower    rangeFunc = iota // lower(anyrange) → anyelement; NULL if empty / unbounded below
	rfUpper                     // upper(anyrange) → anyelement; NULL if empty / unbounded above
	rfIsEmpty                   // isempty(anyrange) → boolean
	rfLowerInc                  // lower_inc(anyrange) → boolean (false for empty / an infinite lower bound)
	rfUpperInc                  // upper_inc(anyrange) → boolean (false for empty / an infinite upper bound)
	rfLowerInf                  // lower_inf(anyrange) → boolean (false for the empty range)
	rfUpperInf                  // upper_inf(anyrange) → boolean (false for the empty range)
)

// regexFunc selects a regex scalar function kernel (spec/design/regex.md §8). Kernels in regex.go.
type regexFunc int

const (
	rxReplace      regexFunc = iota // regexp_replace(source, pattern, replacement [, flags]) → text
	rxMatch                         // regexp_match(source, pattern [, flags]) → text[]
	rxLike                          // regexp_like(string, pattern [, flags]) → boolean (regex.md §8b)
	rxCount                         // regexp_count(string, pattern [, start [, flags]]) → integer
	rxSubstr                        // regexp_substr(string, pattern [, start [, N [, flags [, subexpr]]]]) → text
	rxInstr                         // regexp_instr(string, pattern [, start [, N [, endoption [, flags [, subexpr]]]]]) → integer
	rxSplitToArray                  // regexp_split_to_array(string, pattern [, flags]) → text[] (regex.md §8c)
	// rxMatches is regexp_matches (regex.md §8c), reached only as the single arg of an srfRegexpMatches
	// relation. Its eval yields an internal one-dimensional array whose elements are the per-match
	// text[] capture arrays (one per produced row; empty for no match) — a transport the SRF producer
	// unpacks, never a SQL value.
	rxMatches
	// rxSplitToTable is regexp_split_to_table (regex.md §8c), reached only as the single arg of an
	// srfRegexpSplitToTable relation. Its eval yields the regexp_split_to_array pieces, which the SRF
	// producer unpacks one row each.
	rxSplitToTable
	// rxSubstring is substring(string, pattern) / SUBSTRING(string FROM pattern) (regex.md §8e): the
	// first match's first capture group when the pattern has one, else the whole match.
	rxSubstring
	// rxSimilarSubstring is substring(string, pattern, escape) / SUBSTRING(string SIMILAR pattern
	// ESCAPE escape) (regex.md §8f.3): the text between the pattern's two separators, the pattern
	// matching the whole string. Its programs live in rxSimilarMatcher, not rxProgram.
	rxSimilarSubstring
)

// rangeOp selects a range BOOLEAN operator (spec/design/range-functions.md §3, RF3). Each is a binary
// infix operator returning a definite boolean (a NULL operand short-circuits to NULL at eval, like the
// array containment operators). roContainsElem/roElemContainedBy are the element overloads of @>/<@
// (the other operand is a bare element coerced to the range's element type); the rest are
// range-against-range. The kernels live in range.go.
type rangeOp int

const (
	roContains        rangeOp = iota // a @> b — range a contains range b
	roContainsElem                   // r @> e — range r contains element e (the element overload of @>)
	roContainedBy                    // a <@ b — range a is contained by range b
	roElemContainedBy                // e <@ r — element e is contained by range r (the element overload of <@)
	roOverlaps                       // a && b — ranges a and b overlap
	roBefore                         // a << b — a is strictly left of b
	roAfter                          // a >> b — a is strictly right of b
	roOverleft                       // a &< b — a does not extend to the right of b
	roOverright                      // a &> b — a does not extend to the left of b
	roAdjacent                       // a -|- b — a and b are adjacent
)

// rangeSetOp selects a range SET operator (spec/design/range-functions.md §4, RF4). Each combines two
// ranges over a common element type into a new range. rsoUnion/rsoDifference raise 22000 on a
// non-contiguous result; rsoIntersect/rsoMerge never error. The kernels live in range.go.
type rangeSetOp int

const (
	rsoUnion      rangeSetOp = iota // a + b — union: the smallest single range covering both (22000 on a gap)
	rsoIntersect                    // a * b — intersection: the overlap (empty when the ranges are disjoint)
	rsoDifference                   // a - b — difference: the part of `a` not in `b` (22000 if `b` splits `a`)
	rsoMerge                        // range_merge(a, b) — like union but spans any gap silently (never errors)
)

// variadicFunc selects a VARIADIC argument-counting function (spec/design/array-functions.md §12).
// Both return i32; the call form (spread vs VARIADIC-array) lives on the rExpr node.
type variadicFunc int

const (
	vfNumNulls    variadicFunc = iota // num_nulls(VARIADIC "any") → i32 — count of NULL args/elements
	vfNumNonnulls                     // num_nonnulls(VARIADIC "any") → i32 — count of non-NULL args/elements
	vfConcat                          // concat(VARIADIC "any") → text (string-functions.md §6)
	vfConcatWs                        // concat_ws(sep, VARIADIC "any") → text
	vfFormat                          // format(formatstr, VARIADIC "any") → text
)

// jsonBuildKind selects which VARIADIC json/jsonb builder an reJsonBuild node is
// (json-sql-functions.md §2). The `json` flag (on the node) selects the json vs jsonb render.
type jsonBuildKind int

const (
	jbArray  jsonBuildKind = iota // json[b]_build_array — every argument is one array element (NULL → JSON null)
	jbObject                      // json[b]_build_object — alternating key/value args (odd count / NULL key → 22023)
)

// jsonImageFunc selects which JSON-image function an reJsonImage node is (json-sql-functions.md §2.2).
type jsonImageFunc int

const (
	jiToJson      jsonImageFunc = iota // to_json(anyelement) → the value's json image
	jiToJsonb                          // to_jsonb(anyelement) → the value's jsonb image
	jiArrayToJson                      // array_to_json(anyarray [, pretty]) → the array's json image
	jiRowToJson                        // row_to_json(record [, pretty]) → the composite's json object
	jiJsonScalar                       // JSON_SCALAR(expr) → the value's json image, as to_json (a bare string literal is text)
)

// jsonSqlKind selects which SQL/JSON query function an reJsonSqlFn node is (json-sql-functions.md §5).
type jsonSqlKind int

const (
	// jsExists is JSON_EXISTS → boolean (non-empty sequence); errors honor ON ERROR (default FALSE).
	jsExists jsonSqlKind = iota
	// jsValue is JSON_VALUE → a single scalar coerced to the RETURNING type (default text).
	jsValue
	// jsQuery is JSON_QUERY → a json/jsonb value (wrapper / quotes controlled).
	jsQuery
)

// jsonPathFnKind selects which scalar jsonpath query function an reJsonPathFn node is (jsonpath.md §5).
type jsonPathFnKind int

const (
	// jpfExists is jsonb_path_exists → boolean (the sequence is non-empty).
	jpfExists jsonPathFnKind = iota
	// jpfQueryFirst is jsonb_path_query_first → the first sequence item, or NULL if empty.
	jpfQueryFirst
	// jpfQueryArray is jsonb_path_query_array → the sequence wrapped in a JSON array.
	jpfQueryArray
	// jpfMatch is jsonb_path_match → the single boolean the path/predicate produces (22038 if not
	// exactly one boolean item). jpfMatchSilent is the PostgreSQL @@ operator: the same match, but a
	// non-singleton/non-boolean result is suppressed to SQL NULL.
	jpfMatch
	jpfMatchSilent
	// jpfExistsSilent is the PostgreSQL @? operator: the same existence test in silent mode — a
	// SQL/JSON error yields SQL NULL.
	jpfExistsSilent
)

// rExpr is a resolved expression over fixed column indices, ready to evaluate against a
// row. Arithmetic/neg nodes carry their (promotion-tower) result type in `result` so the
// computed value can be range-checked against it.
type rExpr struct {
	kind  rExprKind
	index int // reColumn, reParam
	// plan is a reParam's planning frame (plan_params.go): what the estimator may know of its value.
	plan     *planFrame
	cInt     int64           // reConstInt
	cBool    bool            // reConstBool
	cText    string          // reConstText / reConstBpchar
	cDec     Decimal         // reConstDecimal
	cIv      Interval        // reConstInterval
	cFloat   float64         // reConstFloat32 / reConstFloat64 (a f32 const is held as the f64 of its value)
	op       binaryOp        // reArith, reCompare
	result   scalarType      // reCast target; reNeg / reArith result type; reConstInt type (scalarNone when unknown)
	typmod   *decimalTypmod  // reCast: a decimal target's numeric(p,s) typmod; reArrayCast: the target's element typmod (array.md §13)
	varchar  *uint32         // reCast: a varchar(n) text target's max length — truncate (types.md §15); reArrayCast: the element's
	temporal *temporalTypmod // reCast: a timestamp(p) / timestamptz(p) / qualified-interval target's typmod (timestamp.md §8, interval.md §6.1); reArrayCast: the element's
	castElem *colType        // reArrayCast: the target element ColType (nil ⇒ array → text); reCompositeCast: the target composite ColType (nil ⇒ composite → text)
	// trap is a reCast's trap classification (functions.md §15), recorded at resolve from the
	// cast's source and target types (casts.toml), or a reHostFunc's from its function's declared
	// traps / preserves_equality (hostTrapClass); the zero value may trap. Read only by the
	// planner's safe-conjunct gate and body pushdown (planner.md §3.2, §3.5).
	trap    trapClass
	lhs     *rExpr // reArith, reCompare, reAnd, reOr, reDistinct
	rhs     *rExpr // reArith, reCompare, reAnd, reOr, reDistinct
	operand *rExpr // reCast, reNeg, reNot, reIsNull, reCasing
	// domPlan / domLabel / domLabeled are a reDomainCoerce's check plan and label.
	domPlan    *domainPlan
	domLabel   string
	domLabeled bool
	// assignTy / assignTm / assignCol are a reAssignCoerce's target column type, typmod and name.
	assignTy  *colType
	assignTm  typmod
	assignCol string
	negated   bool     // reIsNull, reDistinct, reIsBool
	boolTest  boolTest // reIsBool
	// insensitive carries ILIKE (reLike) / ~* (reRegex); casingUpper selects upper vs lower
	// (reCasing) — both collation.md §16.
	insensitive bool
	casingUpper bool
	// atTzToTimestamptz selects the AT TIME ZONE direction (reAtTimeZone): false is timestamptz→
	// timestamp, true is timestamp→timestamptz (timezones.md §6).
	atTzToTimestamptz bool
	// reRegex / reRegexFunc: rxProgram is the precompiled NFA for a CONSTANT pattern (compiled once at
	// resolve, the `col ~ 'literal'` case — regex.md §5); nil means the pattern is non-constant
	// (compiled per row at eval). rxCompileCharged is the one-shot flag charging a precompiled
	// program's regex_compile cost once per statement execution (on first eval), not per row. rxFunc
	// selects the reRegexFunc kernel (regexp_replace / regexp_match); its arg nodes reuse `sargs`.
	rxProgram        *regexProgram
	rxCompileCharged bool
	rxFunc           regexFunc
	// rxSimilar marks a reRegex from SIMILAR TO, compiled in the dot-all mode (regex.md §8f.2);
	// rxSimilarMatcher is the precompiled matcher of an rxSimilarSubstring with a constant pattern
	// and escape (§8f.3).
	rxSimilar        bool
	rxSimilarMatcher *similarMatcher
	// collation is the derived collation of a reCompare (spec/design/collation.md §7). nil is the
	// C / default byte order (the unchanged fast path); non-nil is a loaded collation that orders the
	// ORDERING comparisons (< <= > >=) by its UCA sort key. =/<> stay byte-equality regardless
	// (deterministic-collation equality IS byte-identity), but it is derived + conflict-checked
	// (42P21) for every comparison op. A reQuantified / sqQuantified reSubquery carries its text
	// comparison collation here too (spec/design/collation.md §1 "IN / ANY / ALL"): the left
	// operand's derivation for the array form (an array carries none), combined with the body
	// column's implicit collation for the subquery form; an ordering quantifier sorts by it.
	collation *compiledCollation

	// reCase: (condition, result) arms, the ELSE result (constNull for an implicit ELSE), and
	// whether the unified result type is decimal (so integer results widen to decimal at eval).
	// reCoalesce and reGreatestLeast reuse caseDecimal (their arguments live in `sargs`), as does a
	// flat reArray whose element type is decimal (its integer elements widen at eval).
	caseArms    []rCaseArm
	caseEls     *rExpr
	caseDecimal bool
	// reGreatestLeast: true for GREATEST (max), false for LEAST (min).
	greatest bool
	// reNullIf: compare a mixed-width float pair at f64 (the implicit f32 -> f64 cast).
	nullifWidenFloat bool

	// reScalarFunc: the scalar function (abs/round) and its argument nodes. `result` holds the
	// static result type — for abs over an integer it is the operand's integer type, so the
	// magnitude is range-checked at that boundary; otherwise decimal.
	sfunc scalarFunc
	sargs []*rExpr // also reInList: its per-element `x = vi` operands, in list order
	// reArrayFunc: the polymorphic array function; its argument nodes reuse `sargs`. The result
	// type lives in the surrounding resolvedType (carried out of resolve), not on the node — the
	// kernel produces the result value from the operands (an array value is self-describing).
	afunc arrayFunc
	// reRangeFunc: the polymorphic range accessor; its single range argument reuses `sargs`. Like
	// reArrayFunc the result type lives in the surrounding resolvedType (carried out of resolve), not
	// on the node — the kernel produces the result value from the operand (a range is self-describing).
	rfunc rangeFunc
	// reRangeCtor: the element scalar of the range being built (i32range → i32). The result range type
	// is recovered from it (a bijection); the bound/flags argument nodes reuse `sargs`. reRangeOp also
	// uses `relem` — the range's element scalar, for the element-overload coercion at eval.
	relem rangeElem
	// reRangeOp: the range boolean operator kernel. Its two operand nodes reuse `sargs`.
	rop rangeOp
	// reRangeSetOp: the range set operator kernel (+ union, - difference, * intersection, range_merge).
	// Its two range operand nodes reuse `sargs`; no element scalar is carried (the kernels work off the
	// self-describing operand values).
	rsop rangeSetOp
	// reVariadic: the VARIADIC counting function and its call shape. Argument nodes reuse `sargs`;
	// `variadicArray` true ⇒ the VARIADIC-array form (one array operand), false ⇒ the spread form.
	vfunc         variadicFunc
	variadicArray bool
	// reJsonBuild: which json/jsonb builder + render. `jbKind` selects array vs object; `jbJson` true ⇒
	// the `json` (compact / builder-spacing) render, false ⇒ the `jsonb` (canonical) render. Argument
	// nodes reuse `sargs`; `variadicArray` (above) records the VARIADIC-array call shape.
	jbKind jsonBuildKind
	jbJson bool

	// reJsonPathFn: which scalar jsonpath query function (jsonb_path_exists / _query_first /
	// _query_array / _match, or the @? / @@ operator). Argument nodes are in `sargs` (jsonpath.md §5).
	// jpTz marks a _tz form (rendered with its name).
	jpFnKind jsonPathFnKind
	jpTz     bool

	// reJsonSqlFn: a SQL/JSON query function JSON_EXISTS / JSON_VALUE / JSON_QUERY (json-sql-functions.md
	// §5, S2). `sargs` = [ctx, path, PASSING values…]; `result`/`typmod` hold the RETURNING scalar type
	// + decimal typmod. jsKind selects the function; jsWrapper/jsKeepQuotes/jsOnEmpty/jsOnError drive
	// the result; jsPassingNames are the PASSING variable names, in clause order (parallel to
	// sargs[2:2+len(jsPassingNames)]). jsOnEmptyDefault / jsOnErrorDefault are the sargs index of a
	// `DEFAULT expr` behavior's expression (json-sql-functions.md §5.3), after the PASSING values;
	// -1 when that behavior is not DEFAULT.
	jsPassingNames   []string
	jsKind           jsonSqlKind
	jsWrapper        jsonWrapper
	jsKeepQuotes     bool
	jsOnEmpty        jsonOnBehavior
	jsOnError        jsonOnBehavior
	jsOnEmptyDefault int
	jsOnErrorDefault int

	// reJsonSetInsert: which path mutation (jsonb_set vs jsonb_insert), and whether it is
	// jsonb_set_lax. Argument nodes are in `sargs` = [target, path, value, flag (, treatment)]
	// (json-sql-functions.md §2).
	psMode pathSetMode
	psLax  bool

	// reJsonImage: which JSON-image function, and the value argument's static type (its field names
	// key a composite's members).
	jiFunc jsonImageFunc
	jiType *resolvedType
	// reJsonBuild: each argument's static type (the VARIADIC-array form: the lone array's type).
	jbTypes []resolvedType

	// reArray: `nested` marks a multidim-stacking constructor (its element nodes evaluate to
	// arrays, stacked into one higher dimension — spec/design/array.md §4).
	nested bool
	// reSubscript: the subscript specs applied to `operand`, and whether any is a slice (so the
	// whole access is a slice — spec/design/array.md §6).
	subs    []rSubscript
	isSlice bool
	// reConstArray: a folded array constant (its full shape preserved).
	cArray *ArrayVal
	// reConstRange: a folded range constant (already canonicalized).
	cRange *RangeVal
	// reConstJsonb: a folded jsonb constant — the canonical node tree (parsed + canonicalized at
	// resolve). A reConstJson holds its verbatim text in cText (no extra field).
	cJsonb *JSONNode

	// reIsJson: the optional kind word (json-sql-functions.md §5) and the WITH UNIQUE KEYS flag. The
	// operand reuses `operand`; `negated` carries IS NOT JSON.
	jpKind   jsonPredicateKind
	jpUnique bool

	// reJsonGet: the jsonb accessor operator (`-> ->> #> #>>`). `lhs` is the jsonb base, `rhs` the
	// key/index/path argument (spec/design/json-sql-functions.md §1).
	jgop jsonGetOp

	// reJsonHasKey: which key-existence operator (`?`/`?|`/`?&`) — one-key / any-key / all-keys.
	// `lhs` is the jsonb base, `rhs` the text key (`?`) or text[] of keys (`?|`/`?&`).
	hasKey hasKeyKind

	// reJsonDelete: which delete form (`-` key/index/keys, `#-` path). `lhs` is the jsonb base,
	// `rhs` the key (text) / index (int) / keys-or-path (text[]) argument.
	delKind deleteKind

	// reQuantified: `lhs` is the scalar, `rhs` the array node, `op` the comparison, `quantAll`
	// selects ALL (true) vs ANY/SOME (false) (spec/design/array-functions.md §11).
	quantAll bool
	// reQuantified: the array's element type is exactly the scalar type of `lhs` (no promotion), so
	// each element is a point in `lhs`'s key space — what lets `key = ANY(array)` bound a key scan
	// (cost.md §3 "OR / IN-list").
	elemExact bool
	// reQuantified: the element type is not the scalar type of `lhs` but every element value either
	// converts exactly to it or provably equals none of its values — an integer or float of another
	// width, or an integer against a decimal in either direction — so a value-readable array yields
	// points in `lhs`'s key space after conversion (pointValue; cost.md §3 "OR / IN-list").
	elemPromoted bool
	// reQuantified: the folded form of a ROW-VALUED quantified subquery (grammar.md §26) — each
	// element is compared by the row-constructor 3VL (Eq3/Lt3/Gt3, like reCompare), not the
	// composite total order the array form uses for composite elements (array-functions.md §13).
	rowWise bool

	// reOuterColumn: the number of frames out (`index` reuses the column index field).
	level int
	// reSubquery: the resolved inner plan, which form, and (for sqIn) the resolved lhs (`lhs`)
	// + the NOT flag (`negated`). reInValues: `lhs` + the constant `list` + `negated`.
	subPlan *queryPlan
	subKind subqueryKind
	// A directly tested correlated EXISTS selected by planner.md §3.3.2–3.3.3.
	existence *existenceJoin
	list      []Value
	// reSubquery: a ROW-VALUED subquery (grammar.md §26 "Row-valued subqueries") — the left operand
	// is a row constructor, so each body row packages its N columns as one anonymous composite value
	// instead of yielding its single column. Never set for sqExists.
	rowValued bool
	// reSubquery / reInitPlan: nothing in the body leaves an effect a discarded lane attempt cannot
	// take back — no volatile built-in, host function or precompiled regex (paramTypes.attemptUnsafe;
	// cost.md §6.1).
	attemptSafe bool
	// reInitPlan: the shared slot that runs the subquery on first use and keeps its result.
	init *initPlan
	// reConstEnum: the enum constant's shared label entry.
	cEnum *enumLabel
	// reConstHost: the host value.
	cHost Value
	// reHostFunc: the call is a host OPERATOR (cText its symbol), rendered infix (extensibility.md
	// §4.2.2).
	hostOp bool
	// immutableCall marks a built-in function call whose registration is immutable — its catalog
	// row's volatility, or PostgreSQL's for a hand-resolved name with no row (div, gcd, lcm,
	// width_bucket, date_trunc over a timestamp or interval) and the text and bytea || — on a
	// reScalarFunc, reArrayFunc (a function spelling: an array operator never sets it), reVariadic,
	// reWidthBucketArray or reDateTrunc. Such a call folds over constants (planner.md §3.7,
	// builtin-registration.md D7); the zero value never folds.
	immutableCall bool
	// volatileCall marks a built-in reScalarFunc call whose resolved overload the catalog marks
	// volatile (entropy, the per-call clock, the sequence functions). Such a call is never a
	// plan-time constant (rexprAvailable) and never safe to discard (discardSafe, cost.md §6.1).
	volatileCall bool
	// reHostFunc: the function is declared volatile, so the call is never a plan-time constant
	// (rexprAvailable) nor safe to discard (discardSafe), as a volatile built-in is not.
	hostVolatile bool
	// reHostFunc: the function's declared per-call cost (HostFunction.WithCost), which the
	// estimator counts in place of one operator_eval (estimator.md §8.2).
	hostCost int64
	// reHostFunc with hostOp: the registered operator, whose declared commutator, negator and
	// selectivity class the planner and estimator read (builtin-registration.md §3.3 items 5, 6).
	hostOperator *hostOperatorEntry
	// reHostFunc: the call's argument types — the function's declared ones (shared with the registry
	// entry), or for a generic function the per-call types its binding decided (noSig where a value is
	// not converted) — to which the arguments are converted before the kernel runs; a GiST match reads
	// an operator's operand types here without the registry.
	hostArgs []hostSigType
	// reHostFunc of a generic function (extensibility.md §4.2.6): the result type the call's binding
	// decided, against which the kernel's result is checked; nil for a concrete function.
	hostRes *resolvedType
	// reHostFunc: the call is a registered cast's, which is strict whatever its function declares
	// (a NULL casts to NULL without a call).
	hostCast bool
	// reHostFunc: the call's input collation (HostContext.Collation), derived at resolve from its
	// collatable arguments; nil when none is collatable or the call was not spelled as a call.
	hostColl *hostInputColl
	// reHostFunc: what the kernel's context reads beyond the registration (host_typeinfo.go) — the
	// call's argument and result types, its VARIADIC-keyword flag and its prepared state. The
	// function's shared static description for a concrete call with none of its own; nil for an
	// engine-kernel call, which has no context.
	hostInfo *hostCallInfo
	// hostFn is reHostFunc's function entry (index's in the registry the call was resolved against,
	// which for a database with function definitions is its own view, snapshot.funcRegistry).
	hostFn *hostFuncEntry
	// reHostFunc reached through named notation, a default or a variadic spread (extensibility.md
	// §4.2.7): the type of each argument as the call spells them, in the call's order, from which its
	// input collation is derived; nil when the call's arguments are the parameters as declared.
	hostCallSigs []hostSigType
	// reArray collecting a host call's spread variadic arguments (extensibility.md §4.2.7): the
	// element type each value converts to inside the constructor, as an argument converts inside a
	// call (an integer to decimal, an f32 to f64); nil for any other constructor.
	arrayElemSig *hostSigType
	// reArrayCast with a host element on either side (host-types.md §5): hostElemMode is
	// hostElemCall (each element through registered cast function hostElemFn), hostElemInput (text
	// elements through castElem.Host's input) or hostElemOutput (host elements to text by output).
	hostElemMode uint8
	hostElemFn   int
	// reSubquery IN / quantified membership: a float left operand beside an integer or decimal body
	// column (or a row's float field beside one), each value the body produces converted to f64 by
	// the implicit cast (floatMembershipOperands, rowFloatConvs) — inside the node, charged nothing.
	// reRowFloat: the operand's conversion.
	floatConv *floatConv
	// reArrayCast: an array converted to a common type (host-types.md §5.3 "Arrays of host types"),
	// charged only its non-NULL elements' calls — no operator_eval of its own, nothing for a NULL
	// array.
	unifyCast bool
	// reEnumFunc: the support function and the enum type's label table captured at resolve.
	efunc  enumFunc
	enumTy *enumType
	// kreg marks a built-in node kind (reArith, reNeg, reScalarFunc, reCasing) bound from a host
	// registration that names an engine kernel (engine_kernel.go; builtin-registration.md D3): the
	// node evaluates exactly as the built-in's, and kreg carries what the registration adds — its
	// identity (dependencies, EXPLAIN) and a host result type; its facts are the built-in's. nil on
	// every built-in call.
	kreg *kernelBinding
}

// children yields the direct subexpressions of e in evaluation-tree order, the Go counterpart of
// Rust's estimator_expression_children. A walker over every node kind ranges over it instead of
// naming the fields itself, so it cannot skip one (TestRExprChildrenVisitsEveryField). A subquery
// yields its left operand but not its body, whose columns belong to another scope: a walker that
// needs the body's outer references descends into subPlan itself, as collectTouched does.
func (e *rExpr) children(yield func(*rExpr) bool) {
	visit := func(c *rExpr) bool { return c == nil || yield(c) }
	if !visit(e.operand) || !visit(e.lhs) || !visit(e.rhs) {
		return
	}
	for _, arm := range e.caseArms {
		if !visit(arm.cond) || !visit(arm.result) {
			return
		}
	}
	if !visit(e.caseEls) {
		return
	}
	for _, a := range e.sargs {
		if !visit(a) {
			return
		}
	}
	for _, s := range e.subs {
		if !visit(s.index) || !visit(s.lower) || !visit(s.upper) {
			return
		}
	}
}

// rexprChildren collects children into a slice.
func rexprChildren(e *rExpr) []*rExpr { return slices.Collect(e.children) }

// initPlan is an uncorrelated subquery's once-per-statement state (grammar.md §26, cost.md §3
// "Subqueries"): it runs the first time an evaluation reaches its reInitPlan node, or when its query
// block is set up for a key-bound source, and keeps what it produced. A discarded lane attempt clears
// it again (engine.attemptInits).
type initPlan struct {
	ran bool
	// scalar is a scalar subquery's value as a constant node (a composite is a ROW node, which charges
	// its operator_eval per evaluation like any row constructor).
	scalar *rExpr
	// exists is an EXISTS result with its NOT applied.
	exists bool
	// members is shared by the probes and any key-bound consumer.
	members membershipList
}

// reset forgets what the slot produced, so its next use runs the subquery afresh.
func (p *initPlan) reset() {
	*p = initPlan{}
}

// initInList is the value list of an uncorrelated IN or `= ANY` subquery that has already run (the
// `= ANY` one's array elements), else false: an estimate reads it exactly as it read the folded
// reInValues list.
func (e *rExpr) initInList() (membershipList, bool) {
	if e.kind != reInitPlan || e.init == nil || !e.init.ran {
		return membershipList{}, false
	}
	anyEq := e.subKind == sqQuantified && e.op == opEq && !e.quantAll
	if e.subKind != sqIn && !anyEq {
		return membershipList{}, false
	}
	return e.init.members, true
}

// rSubscript is one resolved subscript spec in a reSubscript (spec/design/array.md §6): an index
// `a[i]` (isSlice false), or a slice `a[m:n]` whose bounds may be nil (omitted: `a[:n]`/`a[m:]`/`a[:]`).
type rSubscript struct {
	isSlice bool
	index   *rExpr
	lower   *rExpr
	upper   *rExpr
}

// ============================================================================
// Query plans — the resolved, owned form of a query, executable repeatedly (a correlated
// subquery is re-run once per outer row). planQuery (the resolve half of the old runSelect)
// produces a queryPlan; execQueryPlan (the execute half) consumes it against an outer-row
// environment. The split lets a subquery be resolved ONCE — so its structural/type errors fire
// even over an empty outer — yet executed many times (spec/design/grammar.md §26).
// ============================================================================

// queryPlan is a resolved query expression: a SELECT plan or a set-op plan (mirrors QueryExpr).
// Exactly one of sel / setop is non-nil.
type queryPlan struct {
	sel    *selectPlan
	setop  *setOpPlan
	values *valuesPlan
	with   *withPlan
	// On a subquery operand, a reference to a local CTE of an enclosing nested WITH.
	readsNestedCTE bool
}

// withPlan is a planned nested `WITH … query_expr` (spec/design/cte.md §7): the nested CTE bindings
// + their inline/materialize modes, and the inner query plan that references them. inheritedLen pins
// the enclosing binding prefix visible at this exact plan position; execution layers the local
// bindings over that prefix.
type withPlan struct {
	bindings     []*cteBinding
	modes        []cteMode
	body         queryPlan
	inheritedLen int
}

// bindingPlans returns every planned query of this node's own CTE bindings — each body and, for a
// recursive CTE, its recursive term. They are planned against the same scope as the body
// (spec/design/cte.md §7), so an outer reference in one sits in the node's own correlation frame.
func (wp *withPlan) bindingPlans() []*queryPlan {
	var plans []*queryPlan
	for _, b := range wp.bindings {
		if !b.isDml() {
			plans = append(plans, &b.plan)
		}
		if b.recursive != nil {
			plans = append(plans, &b.recursive.plan)
		}
	}
	return plans
}

// columnTypes returns the plan's output column types (for a subquery's plan-time column-count
// check + element type).
func (p *queryPlan) columnTypes() []resolvedType {
	if p.sel != nil {
		return p.sel.columnTypes
	}
	if p.values != nil {
		return p.values.columnTypes
	}
	if p.with != nil {
		return p.with.body.columnTypes()
	}
	return p.setop.columnTypes
}

// columnNames returns the plan's output column names — the basis for a CTE's synthetic relation
// when there is no column-rename list (spec/design/cte.md §1).
func (p *queryPlan) columnNames() []string {
	if p.sel != nil {
		return p.sel.columnNames
	}
	if p.values != nil {
		return p.values.columnNames
	}
	if p.with != nil {
		return p.with.body.columnNames()
	}
	return p.setop.columnNames
}

// columnDerivs returns the plan's per-output-column collation derivations (spec/design/collation.md
// §1 "Derived relations" / "Set operations") — the basis for a derived table / CTE synthetic
// column's collation and a set operation's common collation.
func (p *queryPlan) columnDerivs() []deriv {
	if p.sel != nil {
		return p.sel.columnDerivs
	}
	if p.values != nil {
		return p.values.columnDerivs
	}
	if p.with != nil {
		return p.with.body.columnDerivs()
	}
	return p.setop.columnDerivs
}

// columnDecls returns the plan's per-output-column declarations (spec/design/create-table-as.md §2) —
// what a derived table / CTE synthetic column records and a `CREATE TABLE … AS` column keeps.
func (p *queryPlan) columnDecls() []outputDecl {
	if p.sel != nil {
		return p.sel.columnDecls
	}
	if p.values != nil {
		return p.values.columnDecls
	}
	if p.with != nil {
		return p.with.body.columnDecls()
	}
	return p.setop.columnDecls
}

// valuesPlan is a resolved VALUES-body relation (spec/design/grammar.md §42), executable to its
// literal rows — the FROM-position sibling of INSERT … VALUES. rows[r][c] is row r, column c, each
// resolved against no FROM row (a non-LATERAL body sees no sibling; it may correlate to an enclosing
// query level, §42).
// columnTypes is the per-column type unified across the rows like a set operation (§25), and
// columnNames is column1, column2, … (PostgreSQL; the derived table's optional column-rename list
// overrides them at the synthetic relation). All rows have len(columnTypes) values.
type valuesPlan struct {
	rows        [][]*rExpr
	columnTypes []resolvedType
	columnNames []string
	// columnDerivs is each column's common collation across the rows (spec/design/collation.md §1),
	// as for a UNION ALL column — a VALUES list never errors on an implicit conflict.
	columnDerivs []deriv
	// columnDecls is each column's common declaration across the rows (create-table-as.md §2).
	columnDecls []outputDecl
}

// cteMode is how a referenced CTE is evaluated (spec/design/cte.md §3, cost.md §3). Decided per CTE
// from its reference count and [NOT] MATERIALIZED hint: a single-reference CTE is cteInline, a
// multi-reference (or MATERIALIZED) one is cteMaterialize.
type cteMode int

const (
	// cteInline runs the body in place at each reference (re-evaluates per outer row under
	// correlation, matching PostgreSQL); charges the body's intrinsic cost, no cte_scan_row.
	cteInline cteMode = iota
	// cteMaterialize runs the body once, buffers the rows; each reference scans the buffer,
	// charging cte_scan_row per buffered row.
	cteMaterialize
)

// cteBinding is a planned common table expression, owned by runWith for the whole statement
// (spec/design/cte.md). name is the exact name for byte-exact FROM matching; table is the
// synthetic relation exposing the body's output columns; source is the planned body (a query plan,
// or — spec/design/writable-cte.md — a data-modifying statement); hint is the [NOT] MATERIALIZED
// override (nil = default); refs counts the FROM references resolved to it during planning (the
// inline-vs-materialize decision — cost.md §3).
//
// For a RECURSIVE CTE (spec/design/recursive-cte.md) source holds the non-recursive (anchor) term
// (its column types fix the synthetic relation's) and recursive carries the recursive term + the
// UNION ALL flag; the binding is in scope inside its own recursive term, so the self-reference
// resolves to it (refs then counts the self-reference too).
//
// A CTE inlined at its reference (atReference, spec/design/planner.md §3.4) — a non-recursive,
// uncorrelated query CTE, not MATERIALIZED, whose statement names it exactly once — keeps its body
// syntax (bodyAst): its one FROM reference plans the body again, there, like a derived table, so
// stage 2 can push conjuncts into it. plan is then the body planned without any such expansion (its
// own references to other such CTEs stay unexpanded), which runs only if the reference was never
// expanded. expanded records that the reference was: a binding is expanded at most once per
// statement, and an expanded binding is always inlined.
type cteBinding struct {
	// Compute the population at most once while selecting plans for references.
	selectionRows *int64
	name          string
	table         *catTable
	// source is what this binding evaluates to (cte.md, writable-cte.md): a planned query body, or
	// a data-modifying statement (dm non-nil). Exactly one of plan/dm is meaningful (selected by dm).
	// A data-modifying CTE is always materialized (writable-cte.md §3), so the inline-execution path
	// never touches a dm binding.
	plan      queryPlan // valid when dm == nil
	dm        *dmCte    // non-nil for a data-modifying CTE binding
	recursive *recursiveTerm
	hint      *bool
	refs      int
	nested    bool // declared by a nested WITH, whose rows can change on each execution
	// atReference, bodyAst, and expanded are the inlined-at-reference state described above.
	atReference bool
	bodyAst     *queryExpr
	expanded    bool
	// starHidden is how many trailing columns `*` and `rel.*` skip: a recursive CTE's SEARCH / CYCLE
	// columns while its own recursive term is planned, so `SELECT * FROM self` keeps the anchor's
	// arity (recursive-cte.md §9). Zero otherwise.
	starHidden int
}

// isDml reports whether this binding is a data-modifying CTE (its source is a statement, not a query
// plan) — writable-cte.md.
func (b *cteBinding) isDml() bool { return b.dm != nil }

// dmCte is a data-modifying CTE's body (spec/design/writable-cte.md): the INSERT/UPDATE/DELETE to run
// (cloned from the AST, executed with the statement's CTE context threaded in) and whether it has no
// RETURNING clause — in which case a FROM reference to it is 0A000 (§5). Exactly one of
// insert/update/delete is non-nil.
type dmCte struct {
	insert      *insert
	update      *update
	delete      *deleteStmt
	merge       *mergeStmt
	noReturning bool
}

// recursiveTerm is the recursive half of a WITH RECURSIVE CTE (spec/design/recursive-cte.md §4):
// the planned recursive term (the UNION's right operand, which references the CTE once) and whether
// the body is UNION ALL (keep every row) versus UNION (drop rows duplicating any already emitted).
type recursiveTerm struct {
	plan     queryPlan
	unionAll bool
	// searchCycle is the SEARCH / CYCLE columns the executor adds to each row (recursive-cte.md §9).
	searchCycle *searchCyclePlan
	// convert is the recursive term's per-column conversion to the anchor's type, as a set-operation
	// arm's to its common type (a bare string literal read as the type, a host implicit cast —
	// recursive-cte.md §2, host-types.md §5.3), applied to each iteration's rows; nil when no column
	// converts.
	convert []setopConvert
}

// cteCtx is the per-statement CTE execution context, threaded through exec* and evalEnv so a FROM
// reference (any nesting depth) can deliver a CTE's rows (spec/design/cte.md §5). modes and bindings
// are fixed after planning; buffers is filled before the main query runs — one slot per CTE in list
// order, holding the materialized rows of a cteMaterialize CTE (an empty placeholder for a cteInline
// one, whose body is run in place from bindings[ci].plan instead). bindings also serves a
// data-modifying CTE's own inner queries, which resolve against the earlier bindings when the
// writable-CTE orchestrator executes them (writable-cte.md §2). outers holds, per binding, the
// outer-row environment of the WITH node that declared it: a nested WITH's CTE bodies are planned
// against the scope enclosing that node (cte.md §7), so an inlined body run at a deeper reference
// site still reads that node's frames. Top-level bindings have a nil environment. The zero value (all
// nil) is the empty context — no CTEs in scope (every non-WITH execution path).
type cteCtx struct {
	modes    []cteMode
	bindings []*cteBinding
	buffers  []relationBuffer
	outers   [][]storedRow
}

// topLevelCteCtx builds the context of a statement-top-level WITH: its bindings, no enclosing
// outer-row environment (a nil one per binding).
func topLevelCteCtx(modes []cteMode, bindings []*cteBinding, buffers []relationBuffer) cteCtx {
	return cteCtx{modes: modes, bindings: bindings, buffers: buffers, outers: make([][]storedRow, len(bindings))}
}

// prefix returns the exact enclosing CTE prefix visible when a nested WITH was planned. A CTE body
// may execute later against its statement's full context, so blindly inheriting the full slices
// would expose later bindings that were not yet in scope at the nested plan position.
func (c cteCtx) prefix(n int) cteCtx {
	if n < 0 || n > len(c.bindings) {
		panic("invalid inherited CTE prefix")
	}
	return cteCtx{modes: c.modes[:n], bindings: c.bindings[:n], buffers: c.buffers[:n], outers: c.outers[:n]}
}

// extend layers a WITH node's local CTE bindings over an inherited context while preserving the flat
// indices stored in planned FROM relations, recording outer — the node's outer-row environment (nil
// at top level) — as each new binding's body frame (cte.md §7). The returned slices are independent
// headers/backing arrays.
func (c cteCtx) extend(outer []storedRow, modes []cteMode, bindings []*cteBinding, buffers []relationBuffer) cteCtx {
	out := cteCtx{
		modes:    make([]cteMode, 0, len(c.modes)+len(modes)),
		bindings: make([]*cteBinding, 0, len(c.bindings)+len(bindings)),
		buffers:  make([]relationBuffer, 0, len(c.buffers)+len(buffers)),
		outers:   make([][]storedRow, 0, len(c.outers)+len(bindings)),
	}
	out.modes = append(out.modes, c.modes...)
	out.modes = append(out.modes, modes...)
	out.bindings = append(out.bindings, c.bindings...)
	out.bindings = append(out.bindings, bindings...)
	out.buffers = append(out.buffers, c.buffers...)
	out.buffers = append(out.buffers, buffers...)
	out.outers = append(out.outers, c.outers...)
	for range bindings {
		out.outers = append(out.outers, outer)
	}
	return out
}

// planRel is one relation in a SELECT plan: the table name (looked up in the store at exec), the
// flat offset of its first column, and its column count (for NULL-padding).
type planRel struct {
	tableName string
	// db is the relation's explicit database qualifier (attached-databases.md §3), passed to the
	// scope-aware store funnels at exec (lkpStoreScoped etc.). nil for a bare implicit-scope name → the
	// funnels fall through to the temp-first walk (behavior-neutral for every unqualified query).
	db       *string
	offset   int
	colCount int
	// srf is non-nil when this relation is a COMPUTED set-returning function (generate_series)
	// rather than a base table: tableName is then the function name (never looked up in the
	// store) and the executor generates the rows instead of scanning (functions.md §10).
	srf *srfPlan
	// cte is non-nil (pointing to the index into the statement's CTE list — spec/design/cte.md)
	// when this relation is a reference to a common-table expression rather than a base table:
	// tableName is then the CTE name (never looked up in the store) and the executor delivers its
	// rows from the per-statement cteCtx (a materialized buffer, or the inlined body run in place).
	cte *int
	// Estimated rows for physical selection before the enclosing WITH fixes its modes.
	cteRows int64
	// derived is non-nil when this relation is a DERIVED TABLE — `FROM (SELECT …) [AS] t`
	// (spec/design/grammar.md §42): a parenthesized subquery used as a relation, mechanically an
	// anonymous always-inlined single-reference CTE. tableName is the alias (never looked up in the
	// store); the executor runs this plan in place, charging its intrinsic cost — no cte_scan_row.
	// Non-lateral it reads no outer row; a lateral one reads the left-hand row.
	derived *queryPlan
	// lateral is true when this relation is a CORRELATED LATERAL item (spec/design/grammar.md §44):
	// its derived body / SRF args reference an earlier sibling (or an enclosing query), so the
	// executor re-materializes it ONCE PER combined left-hand row (with that row pushed as its
	// immediate outer — the correlated-subquery mechanism), rather than materializing it once. Always
	// false for the first relation. Only a srf or derived relation is ever lateral.
	lateral bool
}

// srfKind selects which set-returning function a srfPlan is, picking the row generator at exec
// (spec/design/functions.md §10, array-functions.md §9). The dispatch is hand-written per core.
type srfKind int

const (
	// srfGenerateSeries is generate_series(start, stop[, step[, zone]]) — an integer, decimal or
	// timestamp series (functions.md §10).
	srfGenerateSeries srfKind = iota
	// A scalar call in FROM produces one row even for NULL (functions.md §10).
	srfScalar
	// srfUnnest is unnest(anyarray) — one row per array element, flattened row-major (array-functions.md §9).
	srfUnnest
	// srfUnnestRecord is unnest(record[]) AS u(c type, …) — one row per anonymous-record element, its
	// fields spread over the column-definition list's columns (recordCols; composite.md §13).
	srfUnnestRecord
	// srfJsonbArrayElements is jsonb_array_elements(jsonb) — one `jsonb` row per array element
	// (json-sql-functions.md §3).
	srfJsonbArrayElements
	// srfJsonbArrayElementsText is jsonb_array_elements_text(jsonb) — one `text` row per array element
	// (the `->>`-style render).
	srfJsonbArrayElementsText
	// srfJsonbObjectKeys is jsonb_object_keys(jsonb) — one `text` row per object key, in canonical key order.
	srfJsonbObjectKeys
	// srfJsonObjectKeys is json_object_keys(json) — one `text` row per object key, in INPUT order
	// (duplicates kept).
	srfJsonObjectKeys
	// srfJsonbEach is jsonb_each(jsonb) — one `(key text, value jsonb)` row per top-level object
	// member, canonical key order (json-sql-functions.md §3). A two-column SRF (the C0 multi-column
	// synthetic table).
	srfJsonbEach
	// srfJsonbEachText is jsonb_each_text(jsonb) — one `(key text, value text)` row per member (the
	// `->>`-style value).
	srfJsonbEachText
	// srfJsonArrayElements is json_array_elements(json) — one `json` row per array element, its
	// VERBATIM sub-text (json.md §4: whitespace, key order, duplicate keys kept).
	srfJsonArrayElements
	// srfJsonArrayElementsText is json_array_elements_text(json) — one `text` row per element (the
	// `->>`-style render).
	srfJsonArrayElementsText
	// srfJsonEach is json_each(json) — one `(key text, value json)` row per top-level member in INPUT
	// order (duplicate keys kept), the value its verbatim sub-text.
	srfJsonEach
	// srfJsonEachText is json_each_text(json) — one `(key text, value text)` row per member (the
	// `->>`-style value).
	srfJsonEachText
	// srfJSONRecord is json[b]_to_record(doc) (R1, json-table.md §2) — ONE record row: map the JSON
	// object's members to the C0 col-def-list columns by name, coercing each to its declared type.
	srfJSONRecord
	// srfJSONRecordset is json[b]_to_recordset(doc) (R1) — setof record: one record row per element
	// of a top-level JSON array (a non-array → 22023).
	srfJSONRecordset
	// srfJsonbPathQuery is jsonb_path_query(jsonb, jsonpath) (P2, jsonpath.md §5.2) — one `jsonb` row
	// per item of the path's evaluation sequence over the context document. `args` is `[ctx, path]`.
	srfJsonbPathQuery
	// srfRegexpMatches is regexp_matches(string, pattern [, flags]) (regex.md §8c) — one `text[]` row
	// per match (at most one without the `g` flag). `args` is the single reRegexFunc call node.
	srfRegexpMatches
	// srfRegexpSplitToTable is regexp_split_to_table(string, pattern [, flags]) (regex.md §8c) — one
	// `text` row per split piece. `args` is the single reRegexFunc call node.
	srfRegexpSplitToTable
	// srfJsonTable is JSON_TABLE(ctx, path COLUMNS (…)) (T1, json-table.md §3) — a multi-column
	// relation produced by the recursive default-plan expansion. `args` is `[ctx]`; the resolved column
	// tree is the srfPlan's `jsonTable` field.
	srfJsonTable
	// srfHost is a set-returning host function or function definition (host_srf.go,
	// extensibility.md §4.2.9) — its kernel's rows, pulled one at a time. `args` is the single
	// reHostFunc call node (never evaluated as a value); hostCols are its columns' types and hostRows
	// its declared row estimate.
	srfHost
	// srfJedTables is the jed_tables catalog relation (spec/design/introspection.md §5): a read-only
	// COMPUTED relation — one row per user table of the qualified database, derived at execution from
	// its pinned catalog snapshot. Not a function (it is resolved as a table name), but it rides the
	// srf plan shape so every "computed, not scanned" gate handles it: no store, no index pushdown, no
	// PK order, excluded from the streaming/vectorized fast paths. `args` is empty; the scope is the
	// srfPlan's introspectScope.
	srfJedTables
	// srfJedColumns is the jed_columns catalog relation (introspection.md §5) — one row per column of
	// every user table of the qualified database, in (table, ordinal) order.
	srfJedColumns
	// srfJedIndexes is the jed_indexes catalog relation (introspection.md §5.1, slice I2) — one row
	// per secondary index of every user table (name, table, columns, is_unique, method).
	srfJedIndexes
	// srfJedConstraints is the jed_constraints catalog relation (introspection.md §5.1, slice I2) —
	// one row per CHECK / UNIQUE / FK / EXCLUDE constraint of every user table.
	srfJedConstraints
	// srfJedStatistics is the P9 one-row-per-analyzed-column summary relation.
	srfJedStatistics
	// srfJedSequences is the jed_sequences catalog relation (introspection.md §5.3, slice I3) — one
	// row per sequence of the qualified database.
	srfJedSequences
	// srfJedTypes is the jed_types catalog relation (introspection.md §5.3, slice I3) — one row per
	// user-defined type of the qualified database.
	srfJedTypes
	// srfJedTypeFields is the jed_type_fields catalog relation (introspection.md §5.3, slice I3) —
	// one row per field of every user-defined type, in (type, ordinal) order.
	srfJedTypeFields
	// srfJedViews is the jed_views catalog relation (introspection.md §5.4, views V1) — one row per
	// view of the qualified database, in ascending name byte order.
	srfJedViews
	// srfJedMatviews is the jed_matviews catalog relation (introspection.md §5.5) — one row per
	// materialized view of the qualified database, in ascending name byte order.
	srfJedMatviews
	// srfJedFunctions is the jed_functions catalog relation (introspection.md §5.6) — one row per
	// function definition of the qualified database, in catalog key order.
	srfJedFunctions
	// srfJedOperators, srfJedAggregates and srfJedCasts are the jed_operators, jed_aggregates and
	// jed_casts catalog relations (introspection.md §5.7–§5.9) — one row per operator, aggregate or
	// cast definition of the qualified database, in catalog key order.
	srfJedOperators
	srfJedAggregates
	srfJedCasts
)

// isCatalog reports whether the kind is a built-in catalog relation (introspection.md §5) rather
// than a set-returning function: EXPLAIN renders it as a Catalog Scan of its database scope.
func (k srfKind) isCatalog() bool {
	switch k {
	case srfJedTables, srfJedColumns, srfJedIndexes, srfJedConstraints, srfJedStatistics,
		srfJedSequences, srfJedTypes, srfJedTypeFields, srfJedViews, srfJedMatviews, srfJedFunctions,
		srfJedOperators, srfJedAggregates, srfJedCasts:
		return true
	}
	return false
}

// srfPlan is a resolved set-returning-function row source (spec/design/functions.md §10,
// array-functions.md §9). kind selects the generator: generate_series(start, stop[, step]) (args =
// 2 or 3 integers) or unnest(anyarray) (args = the single array expression). Non-LATERAL, so each
// arg evaluates against the params/outer environment with no local row. The produced column's type
// lives on the synthetic relation (built in resolveSRF).
type srfPlan struct {
	kind srfKind
	args []*rExpr
	// recordCols is the declared output columns for a record-returning SRF (srfJSONRecord[set]) — the
	// C0 col-def list, used to map JSON members to columns by name + coerce. nil for every other kind.
	recordCols []catColumn
	// jsonTable is the resolved column tree for a JSON_TABLE SRF (srfJsonTable), else nil.
	jsonTable *jtPlan
	// introspectScope is the validated database scope of a catalog relation (srfJedTables /
	// srfJedColumns — introspection.md §5): "main" (also the unqualified default), "temp", or a
	// exact attachment name. "" for every other kind.
	introspectScope string
	// hostCols are a srfHost relation's column types (each row is checked against them), hostRows its
	// declared row estimate (HostFunction.WithRows, ROWS n).
	hostCols []resolvedType
	hostRows int64
}

// jtPlan is a resolved JSON_TABLE plan (T1, json-table.md §3) — the compiled root path + the column
// tree + the total flattened width.
type jtPlan struct {
	// rootPath is the compiled root jsonpath (its evaluation over `ctx` yields the row items).
	rootPath string
	// passingNames are the PASSING variable names; their values are the SRF's args after the context.
	passingNames []string
	// width is the total number of flattened output columns.
	width int
	// columns is the top-level column tree.
	columns []jtCol
}

// jtCol is one resolved JSON_TABLE column (json-table.md §3.3). Leaf columns carry their flat output
// index; a nested column carries its child subtree. Modeled as a tagged union (one struct per kind).
type jtCol interface{ isJtCol() }

// jtColOrdinality is `FOR ORDINALITY` — the level's 1-based row counter, written to flat index `idx`.
type jtColOrdinality struct {
	idx int
}

// jtColRegular is a regular column: evaluate `path` over the row item, apply JSON_VALUE (scalar) or
// JSON_QUERY (json/jsonb) semantics, coerce to `returning`, and write it to flat index `idx`.
type jtColRegular struct {
	idx       int
	returning dataType
	column    catColumn
	path      string
	// query selects JSON_QUERY semantics (json/jsonb returning) vs JSON_VALUE (scalar).
	query   bool
	wrapper jsonWrapper
	onEmpty jsonOnBehavior
	onError jsonOnBehavior
	// onEmptyDefault / onErrorDefault are the `DEFAULT expr` expressions of onEmpty / onError
	// (json-sql-functions.md §5.3); nil when that behavior is not DEFAULT.
	onEmptyDefault *rExpr
	onErrorDefault *rExpr
}

// jtColExists is an EXISTS column: JSON_EXISTS of `path`, coerced to `returning` (bool/int), written
// to flat index `idx`.
type jtColExists struct {
	column    catColumn
	idx       int
	returning dataType
	path      string
	onError   jsonOnBehavior
}

// jtColNested is a NESTED PATH subtree: expanded over the row item (the default-plan LEFT OUTER /
// sibling UNION).
type jtColNested struct {
	path    string
	columns []jtCol
}

func (*jtColOrdinality) isJtCol() {}
func (*jtColRegular) isJtCol()    {}
func (*jtColExists) isJtCol()     {}
func (*jtColNested) isJtCol()     {}

// planJoin is one join in a SELECT plan: its kind and resolved ON predicate (nil for CROSS). The
// right relation is rels[k+1].
type planJoin struct {
	kind joinKind
	on   *rExpr
}

// orderSlot is a resolved ORDER BY key: a flat/synthetic slot + the per-key direction flags + an
// optional collation. A nil collation is the C/value order; a non-nil collation orders this key by
// its UCA sort key (spec/design/collation.md §8) via the decorate sorter — it never reaches the
// spill Sorter (collation is in-memory only this slice), which ignores the field.
type orderSlot struct {
	idx        int
	descending bool
	nullsFirst bool
	exprScalar scalarType // computed GROUP BY result key, scalarNone for an unsupported result
	collation  *compiledCollation
}

// selectPlan is a resolved SELECT, executable against an outer-row environment (the execute half
// of the old runSelect, lifted to a value so a correlated subquery can re-run it per outer row).
type selectPlan struct {
	specializationPlan
	rels      []planRel
	joins     []planJoin
	filter    *rExpr
	isAgg     bool
	groupKeys []int
	// groupExprs is the materialized general-expression GROUP BY keys (`GROUP BY a + b`,
	// aggregates.md §15), in synthetic-slot order. Before bucketing, each post-WHERE row evaluates
	// these and appends the values at flat slots inputWidth+k, so a master grouping key index in
	// groupKeys / groupSets may point at one — the whole-row bucket machinery stays slot-based. Empty
	// when every grouping key is a plain column (the common case, byte-identical to before).
	groupExprs []*rExpr
	// groupExprTypes is each groupExprs key's resolved type, in the same order (the columnar
	// aggregate lane checks each result layout — memory.md §5.4).
	groupExprTypes []resolvedType
	// groupSets are the grouping sets to compute (spec/design/aggregates.md §12). A plain GROUP BY
	// (and the whole-table aggregate) is a single set; ROLLUP/CUBE/GROUPING SETS produce several.
	groupSets []groupSetPlan
	// groupingSpecs has one entry per GROUPING() call in the projection / HAVING, in synthetic-slot
	// order: the master-grouping-column positions of its arguments. Each call's value per group row is
	// computed from the row's grouping-set mask and appended after the aggregate results.
	groupingSpecs [][]int
	aggSpecs      []aggSpec
	// hasWindow is true when the select list has a window function — the query runs the blocking
	// WINDOW stage (after WHERE, before ORDER BY/LIMIT) and takes the eager path (never streaming).
	// Mutually exclusive with isAgg in S0 (spec/design/window.md §5.2).
	hasWindow bool
	// windowSpecs is one resolved window function per select-list OVER call (empty unless hasWindow).
	// The window stage appends each spec's per-row result after the input columns and the materialized
	// window keys, so the projection references result i as flat slot input_width+len(windowKeys)+i
	// (spec/design/window.md §5.1).
	windowSpecs []windowSpec
	// windowKeys is the materialized window-key expressions (a non-column PARTITION BY / ORDER BY key
	// — `PARTITION BY a + b`, `ORDER BY a % 2`), in synthetic-slot order. Before the window stage each
	// row evaluates these and appends the values at flat slots input_width+k, so the slot-based
	// partition / sort / frame machinery is unchanged. Empty when every window key is a bare column.
	windowKeys []*rExpr
	having     *rExpr
	order      []orderSlot
	// orderExprs is the materialized ORDER BY expression-key expressions (`ORDER BY a + 1`,
	// `ORDER BY abs(b)`), in the order their sort slots reference them. Just before the sort each row
	// evaluates these and appends the values at final_row_width+k (after any window / grouped columns),
	// so the slot-based sort stays unchanged — the window-key precedent (window.md §5.1). Empty when
	// every ORDER BY key is a bare column or ordinal (the common case, byte-identical to before).
	orderExprs  []*rExpr
	projections []*rExpr
	columnNames []string
	columnTypes []resolvedType
	// columnDerivs is each output column's collation derivation (collation.md §1 "Derived relations"),
	// carried into a derived table / CTE over this SELECT.
	columnDerivs []deriv
	// columnDecls is each output column's declaration (create-table-as.md §2), carried the same way.
	columnDecls []outputDecl
	// outputItems maps each output column to its written select item, -1 for a column of a star; nil
	// when the two lists are the same or the list is a sole `*` (withOutputItems).
	outputItems []int
	distinct    bool
	// distinctOn is the number of leading order keys that form a DISTINCT ON dedup key (0 = none).
	// The sorted rows keep the first of each run of equal keys, before LIMIT/OFFSET and projection
	// (spec/design/grammar.md §11.1). distinct is false when this is set.
	distinctOn int
	limit      *int64
	offset     *int64
	// relMasks is the TOUCHED SET per relation (cost.md §3 "The touched set"; large-values.md
	// §14): which of its columns this query statically references. Drives the chain-page_read /
	// value_decompress portion of the scan's up-front cost block — an untouched spilled or
	// compressed column charges nothing, however many records the bound admits. An ANNOTATION of
	// the logical plan, not an optimization: a wrong mask is a disk-mode NULL-folding correctness
	// bug, not a slow plan — so it is computed by the resolve half (computeRelMasks), never by a
	// physical rule (spec/design/planner.md §2).
	relMasks [][]bool
	// pushdown is the stage-2 WHERE rewrite (rewrite.go; spec/design/planner.md §3): a proven
	// contradiction, or the per-relation pushed filters plus the post-join residual. nil when no
	// rewrite fired. filter above stays the COMPLETE WHERE — the input every access-path detector
	// and estimator rule reads; execution evaluates postJoinFilter() over joined rows.
	pushdown *wherePushdown
	// group is the output layout of an unaliased parenthesized join's body (planner.go
	// joinGroupOutputs; spec/design/grammar.md §15); nil for every written SELECT.
	group *joinGroupLayout
	// joinInner is a parenthesized join body's inner relations (aliased or not), recursively through
	// nested parenthesized joins, for the hint walk (spec/design/error-fields.md §11.8); nil for
	// every written SELECT.
	joinInner []unseenRel
	// phys is the plan's physical / access-path decisions — set ONLY by the optimizeSelect pass
	// (optimize.go); zero-valued when resolve hands the plan over (spec/design/planner.md §4).
	phys physicalPlan
	// deferredBoundInits is set by the uncorrelated pass when this SELECT is a derived-table, view,
	// or CTE body whose ON / WHERE holds a key-bound uncorrelated subquery (cost.md §3
	// "Subqueries"): the body runs it when its block is set up (runBlockBoundInits), not at the
	// statement's fold, since the body's CTE context exists only when it runs.
	deferredBoundInits bool
}

// physicalPlan is the physical/access-path half of a selectPlan: every field is the output of one
// discrete rule of the optimizeSelect pass (spec/design/planner.md §4), applied in a fixed order
// after the resolve half has built the logical plan. A zero-valued physicalPlan is always correct —
// the executor then full-scans and eager-sorts.
type physicalPlan struct {
	// The WHERE's chosen existence joins, in evaluation order.
	existence []*existenceJoin
	// relationOrder maps physical join positions to logical FROM ordinals. P7 sets [0,1] or [1,0]
	// for eligible two-base INNER/CROSS joins; nil retains source order at every barrier. Resolved
	// expression slots never change.
	relationOrder []int
	// joinSteps is P8's per-append physical N-way plan. Each step owns the authored ON trees that
	// become dependency-complete there and an optional hash operator; a non-nil relINLBounds entry
	// on the appended relation denotes INL, otherwise nil hash denotes nested loop.
	joinSteps []physicalJoinStep
	// hashJoin is the deterministic two-input hash operator. It builds the right input and probes
	// the left using same-type bare-column equality keys in source order. nil keeps nested loop.
	hashJoin *hashJoinPlan
	// pkOrdered reports that ORDER BY is satisfied by the single base relation's PRIMARY-KEY scan
	// order — the table tree already yields rows in this order, so the sort is elided (and with a
	// LIMIT the scan short-circuits a top-N). True iff the query is a single-table, non-aggregate,
	// non-DISTINCT SELECT whose ORDER BY keys are a prefix of the PK columns, all one direction with
	// the column's stored key collation (spec/design/cost.md §3 "ORDER BY satisfied by primary-key
	// order"). Secondary-index order is a follow-on.
	pkOrdered bool
	// pkReverse is the PK scan direction when pkOrdered: true ⇒ the order is all-DESC over the full
	// PK, served by a REVERSE scan; false ⇒ all-ASC (forward). Always false when !pkOrdered.
	pkReverse bool
	// indexOrder reports that ORDER BY is satisfied by walking a B-tree SECONDARY index in key order
	// (with a LIMIT top-N) — non-nil when the PK scan does not satisfy the order but the index does
	// (cost.md §3 "secondary-index order"). Mutually exclusive with pkOrdered (the PK scan is
	// cheaper). nil keeps the eager/streaming sort.
	indexOrder *indexOrderPlan
	// A distance order with a LIMIT can use best-first GiST traversal instead of topK.
	nearest *gistNearestPlan
	// joinPkOrdered reports that ORDER BY is satisfied by the OUTER relation's PK scan order in a
	// two-table INNER/CROSS join (cost.md §3 "JOIN"): the join drives/probes the outer in PK order, so
	// its output is already in order — the sort is elided and a LIMIT short-circuits the loop. Set only
	// for exactly two non-lateral base relations, a LIMIT, and a forward outer-PK ORDER BY.
	joinPkOrdered bool
	// topK is K = OFFSET + LIMIT for a blocking plain SELECT sort. The executor retains only the
	// best K rows with the exact stable ORDER BY comparator. nil means the rule did not fire (or K
	// overflowed), so the ordinary full sort remains authoritative.
	topK *int64
	// relBounds is the scan-bound pushdown, ONE entry per relation in rels: the WHERE
	// conjuncts that bound that relation's storage key, so its scan seeks/ranges instead of walking
	// the whole B-tree (spec/design/cost.md §3 "bounded scan"). nil ⇒ a full scan of that relation.
	// In a JOIN each base table is bounded independently by the WHERE predicates on its OWN primary
	// key against a CONSTANT (literal/param/outer) — a cross-relation `b.pk = a.x` is the
	// index-nested-loop case (a follow-on). The residual filter stays the WHOLE `filter`, re-applied
	// after the join — the bound only narrows which rows are scanned.
	relBounds []*scanBound
	// relEstimates is the deterministic base estimate inventory. P6b composes it into complete
	// one-base-relation access/ordering pipelines; joins retain their staged legacy policies.
	// Execution never reads this field.
	relEstimates [][]candidateEstimate
	// relINLBounds is the INDEX-NESTED-LOOP scan bounds, one per relation (cost.md §3 "JOIN").
	// Non-nil for a join inner relation whose primary key / indexed column is compared to a SIBLING
	// column of an earlier relation (`a JOIN b ON b.pk = a.x`) — a per-outer-row bound resolved from
	// the combined left-hand row. When set, that relation is NOT materialized once up front; the join
	// loop re-materializes it per left row (like a correlated LATERAL), seeking instead of
	// full-scanning — O(N·M) → O(N·log M). nil ⇒ the ordinary once-materialized relBounds path. A
	// non-nil entry takes precedence over relBounds for that relation.
	relINLBounds []*scanBound
}

type hashJoinPlan struct {
	keys []hashJoinKey
}

type physicalJoinStep struct {
	probeOn   int // N-way INL inventory for plan capture (-1 for WHERE)
	onIndices []int
	hashJoin  *hashJoinPlan
}

type hashJoinKey struct {
	left  int
	right int
	ty    dataType
}

// setOpPlan is a resolved set operation: both operands planned with the same parent scope, the
// unified output types, and the trailing ORDER BY / LIMIT / OFFSET resolved by output column.
type setOpPlan struct {
	op          setOpKind
	all         bool
	lhs         queryPlan
	rhs         queryPlan
	columnNames []string
	columnTypes []resolvedType
	// columnDerivs is each output column's collation derivation (spec/design/collation.md §1 "Set
	// operations"): the inputs' common collation, implicit (an explicit input is demoted),
	// derivConflicted for a UNION ALL column over conflicting implicit collations, derivNone for a
	// non-text column.
	columnDerivs []deriv
	// columnDecls is each output column's declaration: the inputs' common typmod (create-table-as.md §2).
	columnDecls []outputDecl
	order       []orderSlot
	limit       *int64
	offset      *int64
	// lhsConvert and rhsConvert are each arm's per-column conversion to a host common type
	// (host-types.md §5.3), applied as the arm's rows arrive; nil when no column converts.
	lhsConvert []setopConvert
	rhsConvert []setopConvert
}

// evalEnv is the environment threaded into the per-row evaluator (spec/design/grammar.md §26):
// the engine (to run a correlated subquery's plan), the bound parameters, and the stack of
// enclosing rows (innermost LAST) a correlated reference reads. outer is empty at the top level;
// a correlated subquery pushes the current row before running its inner plan, so an reOuterColumn
// at frame `level` reads outer[len(outer)-level][index].
type evalEnv struct {
	exec   *engine
	params []Value
	outer  []storedRow
	// The per-statement entropy+clock state (spec/design/entropy.md §5): the uuidv7 monotonic counter
	// + the once-resolved statement clock + its transaction's clock cell. The random/clock sources
	// live on exec.session.env (handle-scoped); only the uuid generators and clock readers touch it.
	rng *stmtRng
	// ctes is the statement's CTE execution context (spec/design/cte.md §5), so a FROM reference at
	// any nesting depth delivers a CTE's rows. The zero cteCtx for every non-WITH statement.
	ctes cteCtx
	// hostBatch is the evaluating site's prefetched host-function outcomes (extensibility.md §4.2.1),
	// or nil — a host call then invokes its kernel for the current row alone.
	hostBatch *hostBatch
	// hostScratch is the reusable storage of the batch-of-one host calls evaluated under this
	// environment (extensibility.md §4.2.1 "The call path's floor"), made on first use (callScratch).
	// A copied environment shares it, which is safe: a call holds it only while its kernel runs.
	hostScratch *hostCallScratch
}

// rCaseArm is one resolved (condition, result) branch of a reCase node (spec/design/grammar.md
// §23). The condition is the searched boolean predicate, or the simple form's resolved
// `operand = value` equality.
type rCaseArm struct {
	cond   *rExpr
	result *rExpr
}
