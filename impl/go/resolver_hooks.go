package jed

import (
	"fmt"
	"strings"
)

// Resolver hooks (builtin-registration.md §3.1 item 7, §7 step 6b): the engine kernels that type a
// built-in call the signature language does not yet state. kernels.toml's [[resolver_hook]] table
// (resolverHookRows, generated) names each hook and the reserved component's function names it is
// registered with; registerResolverHooks registers them into the reserved tier, which every
// statement's registry reads, so the registry alone answers what owns a call. The binding of a hook
// name to the resolver it runs is hand-written below (resolverHookIDs, runScalarHook, runSetHook), as
// an engine kernel's binding to its evaluation arm is; registering the tier checks the two agree.
// Every hook is provisional: it retires once its names register as plain signatures (the retires
// field of its row). A hook is run by a switch on its id, a direct call, so a hook's arguments escape
// no further than its resolver's own.

// resolverHookID identifies a resolver hook's hand-written resolver; 0 is none.
type resolverHookID uint8

const (
	hookNone resolverHookID = iota
	hookIDVariadicAny
	hookIDMakeInterval
	hookIDMakeDatetime
	hookIDLowerUpper
	hookIDTimezone
	hookIDDateTrunc
	hookIDJSONbSet
	hookIDJSONImage
	hookIDJSONObject
	hookIDJsonpath
	hookIDEnumSupport
	hookIDArrayText
	hookIDArray
	hookIDRange
	hookIDRangeConstructor
	hookIDRegexp
	hookIDDiv
	hookIDGcdLcm
	hookIDWidthBucket
	hookIDMod
	// The FROM hooks follow; firstSetHook marks them.
	hookIDJSONToRecord
	hookIDJSONPopulate
	hookIDUnnest
	hookIDGenerateSeries
	hookIDRegexpSet
	hookIDJSONEach
	hookIDJSONElements
	hookIDJsonpathSet
	hookIDCount
)

// firstSetHook is the first FROM hook's id: an id below it types a call in an expression.
const firstSetHook = hookIDJSONToRecord

// kernels.toml has one row per id (a compile-time check).
var _ = [len(resolverHookRows)]struct{}([int(hookIDCount) - 1]struct{}{})

// resolverHookIDs binds every resolver hook of kernels.toml by name to its resolver's id.
var resolverHookIDs = map[string]resolverHookID{
	"resolve_variadic_any":      hookIDVariadicAny,
	"resolve_make_interval":     hookIDMakeInterval,
	"resolve_make_datetime":     hookIDMakeDatetime,
	"resolve_lower_upper":       hookIDLowerUpper,
	"resolve_timezone":          hookIDTimezone,
	"resolve_date_trunc":        hookIDDateTrunc,
	"resolve_jsonb_set":         hookIDJSONbSet,
	"resolve_json_image":        hookIDJSONImage,
	"resolve_json_object":       hookIDJSONObject,
	"resolve_jsonpath":          hookIDJsonpath,
	"resolve_enum_support":      hookIDEnumSupport,
	"resolve_array_text":        hookIDArrayText,
	"resolve_array":             hookIDArray,
	"resolve_range":             hookIDRange,
	"resolve_range_constructor": hookIDRangeConstructor,
	"resolve_regexp":            hookIDRegexp,
	"resolve_div":               hookIDDiv,
	"resolve_gcd_lcm":           hookIDGcdLcm,
	"resolve_width_bucket":      hookIDWidthBucket,
	"resolve_mod":               hookIDMod,
	"resolve_json_to_record":    hookIDJSONToRecord,
	"resolve_json_populate":     hookIDJSONPopulate,
	"resolve_unnest":            hookIDUnnest,
	"resolve_generate_series":   hookIDGenerateSeries,
	"resolve_regexp_set":        hookIDRegexpSet,
	"resolve_json_each":         hookIDJSONEach,
	"resolve_json_elements":     hookIDJSONElements,
	"resolve_jsonpath_set":      hookIDJsonpathSet,
}

// registerResolverHooks registers every resolver hook of kernels.toml under the reserved component:
// each function name the hook's row lists, and for the range-constructor hook every range type's name
// and alias, mapped to the hook's id. A name has at most one hook of each call position (verify.rb).
// A row with no binder, a binder with no row, or a row whose call position is not its binder's is a
// bug.
func registerResolverHooks(t *reservedTier) {
	t.scalarHooks = map[string]resolverHookID{}
	t.setHooks = map[string]resolverHookID{}
	if len(resolverHookIDs) != len(resolverHookRows) {
		panic("BUG: the resolver hooks of kernels.toml and their binders differ")
	}
	for i := range resolverHookRows {
		row := &resolverHookRows[i]
		id := resolverHookIDs[row.name]
		if id == hookNone || row.from != (id >= firstSetHook) {
			panic("BUG: resolver hook " + row.name + " has no binder of its call position")
		}
		into := t.scalarHooks
		if row.from {
			into = t.setHooks
		}
		names := row.functions
		if row.rangeConstructors {
			for _, r := range ranges {
				names = append(append(names[:len(names):len(names)], r.ID), r.Aliases...)
			}
		}
		for _, n := range names {
			if _, dup := into[n]; dup {
				panic("BUG: function " + n + " has two resolver hooks")
			}
			into[n] = id
		}
	}
}

// scalarHook is the resolver hook registered for name in an expression, or hookNone.
func (t *reservedTier) scalarHook(name string) resolverHookID { return t.scalarHooks[name] }

// setHook is the resolver hook registered for name in FROM, or hookNone.
func (t *reservedTier) setHook(name string) resolverHookID { return t.setHooks[name] }

// runScalarHook runs scalar hook id over a call in an expression: its node and result type, or
// errGenericFuncCall to decline the call (an arity the hook does not take), which leaves it to the
// catalog's generic rows and the host functions.
func runScalarHook(id resolverHookID, s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	switch id {
	case hookIDVariadicAny:
		return hookVariadicAny(s, fc, ag, params)
	case hookIDMakeInterval:
		return resolveMakeInterval(s, fc, ag, params)
	case hookIDMakeDatetime:
		return resolveMakeTimestamp(s, fc.Name, fc, ag, params)
	case hookIDLowerUpper:
		return hookLowerUpper(s, fc, ag, params)
	case hookIDTimezone:
		return hookTimezone(s, fc, ag, params)
	case hookIDDateTrunc:
		return hookDateTrunc(s, fc, ag, params)
	case hookIDJSONbSet:
		return hookJSONbSet(s, fc, ag, params)
	case hookIDJSONImage:
		return hookJSONImage(s, fc, ag, params)
	case hookIDJSONObject:
		return hookJSONObject(s, fc, ag, params)
	case hookIDJsonpath:
		return hookJsonpath(s, fc, ag, params)
	case hookIDEnumSupport:
		return hookEnumSupport(s, fc, ag, params)
	case hookIDArrayText:
		return hookArrayText(s, fc, ag, params)
	case hookIDArray:
		return hookArray(s, fc, ag, params)
	case hookIDRange:
		return hookRange(s, fc, ag, params)
	case hookIDRangeConstructor:
		return hookRangeConstructor(s, fc, ag, params)
	case hookIDRegexp:
		return hookRegexp(s, fc, ag, params)
	case hookIDDiv:
		return hookDiv(s, fc, ag, params)
	case hookIDGcdLcm:
		return hookGcdLcm(s, fc, ag, params)
	case hookIDWidthBucket:
		return hookWidthBucket(s, fc, ag, params)
	case hookIDMod:
		return hookMod(s, fc, ag, params)
	}
	panic(fmt.Sprintf("BUG: no scalar resolver hook %d", id))
}

// runSetHook runs FROM hook id over a set-returning call: its synthetic relation and plan. name is
// the call's name (several functions share a hook); argScope is the arguments' scope.
func runSetHook(id resolverHookID, db *engine, name string, args []*exprNode, argNames []*string, alias *string, columnDefs []typeFieldDef, argScope *scope, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	switch id {
	case hookIDJSONToRecord:
		return hookJSONToRecord(db, name, args, argNames, alias, columnDefs, argScope, ptypes)
	case hookIDJSONPopulate:
		return hookJSONPopulate(db, name, args, argNames, alias, columnDefs, argScope, ptypes)
	case hookIDUnnest:
		return hookUnnest(db, name, args, argNames, alias, columnDefs, argScope, ptypes)
	case hookIDGenerateSeries:
		return hookGenerateSeries(db, name, args, argNames, alias, columnDefs, argScope, ptypes)
	case hookIDRegexpSet:
		return hookRegexpSet(db, name, args, argNames, alias, columnDefs, argScope, ptypes)
	case hookIDJSONEach:
		return hookJSONEach(db, name, args, argNames, alias, columnDefs, argScope, ptypes)
	case hookIDJSONElements:
		return hookJSONElements(db, name, args, argNames, alias, columnDefs, argScope, ptypes)
	case hookIDJsonpathSet:
		return hookJsonpathSet(db, name, args, argNames, alias, columnDefs, argScope, ptypes)
	}
	panic(fmt.Sprintf("BUG: no FROM resolver hook %d", id))
}

// --- the scalar hooks -------------------------------------------------------------------------

// starArgument is the 42601 for `name(*)` on a function other than count.
func starArgument() error {
	return newError(SyntaxError, "* is only valid as the argument of COUNT")
}

// noNamedNoStar is the hooks' common prologue: named notation is 42883 (the name declares no
// parameter names) and `*` is 42601.
func noNamedNoStar(fc *funcCallExpr) error {
	if err := rejectNamed(fc.Name, fc.ArgNames); err != nil {
		return err
	}
	if fc.Star {
		return starArgument()
	}
	return nil
}

// hookVariadicAny types the VARIADIC "any" functions (concat, format, num_nulls, the json builders;
// array-functions.md §12).
func hookVariadicAny(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if err := rejectNamed(fc.Name, fc.ArgNames); err != nil {
		return nil, resolvedType{}, err
	}
	return resolveVariadicFunc(s, fc, ag, params)
}

// hookLowerUpper types lower / upper, overloaded across the range accessors (range → element) and
// the text casing functions (text → text, collation.md §16): the one argument resolves once and its
// type picks the overload (functions.md §9).
func hookLowerUpper(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if err := noNamedNoStar(fc); err != nil {
		return nil, resolvedType{}, err
	}
	return resolveLowerUpper(s, fc.Name, fc, ag, params)
}

// hookTimezone types timezone(zone, value), the desugar of `value AT TIME ZONE zone` (grammar.md
// §49, timezones.md §6) and a callable function, overloaded on the value's family.
func hookTimezone(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if err := noNamedNoStar(fc); err != nil {
		return nil, resolvedType{}, err
	}
	return resolveTimezone(s, fc, ag, params)
}

// hookDateTrunc types date_trunc(unit, value[, zone]) (timezones.md §9.1): the result type is the
// value's, and the zone argument is taken only over a timestamptz.
func hookDateTrunc(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if err := noNamedNoStar(fc); err != nil {
		return nil, resolvedType{}, err
	}
	return resolveDateTrunc(s, fc, ag, params)
}

// hookJSONbSet types jsonb_set / jsonb_set_lax / jsonb_insert (json-sql-functions.md §2): a jsonb
// target, a text[] path (a bare `'{a,b}'` literal adapts, like `#>`), a jsonb new value, an optional
// boolean flag and (jsonb_set_lax) an optional null_value_treatment text, with PostgreSQL's parameter
// names, so named notation works.
func hookJSONbSet(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if fc.Star {
		return nil, resolvedType{}, starArgument()
	}
	mode := psSet
	if fc.Name == "jsonb_insert" {
		mode = psInsert
	}
	return resolveJSONSetInsert(s, fc.Name, mode, fc, ag, params)
}

// hookJSONImage types the JSON-image functions (json-sql-functions.md §2.2), which carry their
// argument's static type to evaluation (a composite's field names key its members): row_to_json
// takes any composite; JSON_SCALAR(expr) is PostgreSQL's JSCTOR_JSON_SCALAR, the same conversion as
// to_json.
func hookJSONImage(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if err := noNamedNoStar(fc); err != nil {
		return nil, resolvedType{}, err
	}
	fn, _ := jsonImageClassify(fc.Name)
	return resolveJSONImage(s, fn, fc.Name, fc, ag, params)
}

// hookJSONObject types json_object / jsonb_object (json-sql-functions.md §2): an object from one
// text[] of alternating keys and values, or two text[] (keys, values).
func hookJSONObject(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if err := noNamedNoStar(fc); err != nil {
		return nil, resolvedType{}, err
	}
	return resolveJSONObject(s, fc.Name, fc.Name == "json_object", fc, ag, params)
}

// hookJsonpath types the scalar jsonpath query functions (jsonpath.md §5): `(target jsonb, path
// jsonpath [, vars jsonb [, silent boolean]])` and their _tz forms.
func hookJsonpath(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if fc.Star {
		return nil, resolvedType{}, starArgument()
	}
	base := strings.TrimSuffix(fc.Name, "_tz")
	var kind jsonPathFnKind
	switch base {
	case "jsonb_path_exists":
		kind = jpfExists
	case "jsonb_path_query_first":
		kind = jpfQueryFirst
	case "jsonb_path_match":
		kind = jpfMatch
	default: // jsonb_path_query_array
		kind = jpfQueryArray
	}
	return resolveJsonpathFn(s, fc.Name, kind, base != fc.Name, fc, ag, params)
}

// hookEnumSupport types the enum support functions (enum.md §6): anyenum slots, the argument
// supplying only its enum type.
func hookEnumSupport(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if err := noNamedNoStar(fc); err != nil {
		return nil, resolvedType{}, err
	}
	return resolveEnumFunc(s, fc.Name, fc.Args, ag, params)
}

// hookArrayText types the array <-> text conversions (array-functions.md §15): array_to_string's
// anyarray slot binds no result type and string_to_array's text[] result is not scalar.
func hookArrayText(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if err := rejectNamed(fc.Name, fc.ArgNames); err != nil {
		return nil, resolvedType{}, err
	}
	return resolveArrayTextFunc(s, fc, ag, params)
}

// hookArray types the polymorphic array functions (array-functions.md §2), whose anyarray /
// anyelement slots need §2's unification.
func hookArray(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if err := rejectNamed(fc.Name, fc.ArgNames); err != nil {
		return nil, resolvedType{}, err
	}
	return resolveArrayFunc(s, fc, ag, params)
}

// hookRange types the polymorphic range functions (range-functions.md §1, §4).
func hookRange(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if err := rejectNamed(fc.Name, fc.ArgNames); err != nil {
		return nil, resolvedType{}, err
	}
	return resolveRangeFunc(s, fc, ag, params)
}

// hookRangeConstructor types a range constructor (range-functions.md §2): a call whose name is a
// range type's name or alias, with a concrete range result and its bounds coerced to the element.
func hookRangeConstructor(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if err := rejectNamed(fc.Name, fc.ArgNames); err != nil {
		return nil, resolvedType{}, err
	}
	return resolveRangeCtor(s, fc, ag, params)
}

// hookRegexp types the regex scalar functions (regex.md §8, §8b), which run on the reRegexFunc node.
func hookRegexp(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if err := rejectNamed(fc.Name, fc.ArgNames); err != nil {
		return nil, resolvedType{}, err
	}
	return resolveRegexFunc(s, fc, ag, params)
}

// hookDiv types `div(a, b)`, the truncated (toward zero) integer quotient of two numerics at scale 0
// (PostgreSQL's div(numeric, numeric)). Integer and decimal operands are accepted (integers promote,
// as PostgreSQL's implicit casts do); a float or other operand is 42883. It takes two arguments
// only, declining any other arity (42883).
func hookDiv(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if len(fc.Args) != 2 {
		return nil, resolvedType{}, errGenericFuncCall
	}
	if err := noNamedNoStar(fc); err != nil {
		return nil, resolvedType{}, err
	}
	rl, lt, rr, rt, err := resolveOperandPair(s, *fc.Args[0], *fc.Args[1], ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	if !decimalArgument(lt) || !decimalArgument(rt) {
		return nil, resolvedType{}, noFuncOverload("div")
	}
	dec := scalarResultType("decimal", nil)
	return &rExpr{kind: reScalarFunc, sfunc: sfDiv, sargs: []*rExpr{rl, rr}, result: dec, immutableCall: true}, resolvedTypeOf(dec), nil
}

// hookGcdLcm types `gcd(a, b)` / `lcm(a, b)` with the integer promotion the arithmetic operators do
// (an integer pair → the promoted integer, a decimal operand → numeric). Two arguments only.
func hookGcdLcm(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if len(fc.Args) != 2 {
		return nil, resolvedType{}, errGenericFuncCall
	}
	if err := noNamedNoStar(fc); err != nil {
		return nil, resolvedType{}, err
	}
	rl, rr, result, err := resolveIntOrDecimalPair(s, fc.Name, *fc.Args[0], *fc.Args[1], ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	sf := sfGcd
	if fc.Name == "lcm" {
		sf = sfLcm
	}
	return &rExpr{kind: reScalarFunc, sfunc: sf, sargs: []*rExpr{rl, rr}, result: result, immutableCall: true}, resolvedTypeOf(result), nil
}

// hookWidthBucket types both width_bucket forms: `width_bucket(op, low, high, count)`, whose three
// value operands reconcile across the integer / decimal families PostgreSQL's implicit casts span
// (all-integer or mixed integer / decimal → numeric; any float → float, a numeric literal adapting
// to the float and an integer or decimal value taking its implicit cast) with an integer count and
// an i32 result; and `width_bucket(operand,
// thresholds)`, the array-threshold form (array-functions.md §14). Any other arity is declined.
func hookWidthBucket(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	switch len(fc.Args) {
	case 2:
		if err := noNamedNoStar(fc); err != nil {
			return nil, resolvedType{}, err
		}
		return resolveWidthBucketArray(s, *fc.Args[0], *fc.Args[1], ag, params)
	case 4:
	default:
		return nil, resolvedType{}, errGenericFuncCall
	}
	if err := noNamedNoStar(fc); err != nil {
		return nil, resolvedType{}, err
	}
	rargs := make([]*rExpr, 4)
	tys := make([]resolvedType, 4)
	for i, a := range fc.Args {
		r, t, err := resolve(s, *a, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		rargs[i] = r
		tys[i] = t
	}
	if tys[3].kind != rtInt && tys[3].kind != rtNull {
		return nil, resolvedType{}, noFuncOverload("width_bucket")
	}
	anyFloat := isFloatKind(tys[0].kind) || isFloatKind(tys[1].kind) || isFloatKind(tys[2].kind)
	for i := 0; i < 3; i++ {
		if anyFloat {
			if isFloatKind(tys[i].kind) || tys[i].kind == rtNull {
				continue
			}
			src := argSourceOf(fc.Args[i], tys[i])
			_, target, ok := cheapestCoercion(src, func(to scalarType) bool { return to.IsFloat() })
			if !ok {
				continue
			}
			if src.kind == argTyped {
				// An integer or decimal value takes its implicit cast (float.md §6).
				rargs[i], tys[i] = castToFloat(rargs[i], tys[i], target), resolvedTypeOf(target)
				continue
			}
			r, t, err := resolve(s, *fc.Args[i], &target, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			rargs[i], tys[i] = r, t
		} else if !decimalArgument(tys[i]) {
			return nil, resolvedType{}, noFuncOverload("width_bucket")
		}
	}
	if anyFloat {
		for _, t := range tys[:3] {
			if !isFloatKind(t.kind) && t.kind != rtNull {
				return nil, resolvedType{}, noFuncOverload("width_bucket")
			}
		}
	}
	return &rExpr{kind: reScalarFunc, sfunc: sfWidthBucket, sargs: rargs, result: scalarInt32, immutableCall: true}, resolvedTypeOf(scalarInt32), nil
}

// hookMod types `mod(a, b)`, the function spelling of the `%` operator, through the same arithmetic
// machinery so mod() and % are observably identical (promotion, the integer / decimal / float
// kernels, 22012 / 22003). PostgreSQL's mod() is integer and numeric only; jed also takes the float
// operands `%` takes. Two arguments only.
func hookMod(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if len(fc.Args) != 2 {
		return nil, resolvedType{}, errGenericFuncCall
	}
	if err := noNamedNoStar(fc); err != nil {
		return nil, resolvedType{}, err
	}
	return resolveBinary(s, &binaryExpr{Op: opMod, Lhs: *fc.Args[0], Rhs: *fc.Args[1]}, ag, params)
}

// --- the set-returning hooks ------------------------------------------------------------------

// noColumnDefinitions is the 42601 for a column-definition list on a function that does not return
// record (PostgreSQL's rule).
func noColumnDefinitions(name string, columnDefs []typeFieldDef) error {
	if columnDefs != nil {
		return newError(SyntaxError,
			"a column definition list is only allowed for a record-returning function, not "+name)
	}
	return nil
}

// noNamedNoColumnDefinitions is the set hooks' common prologue: named notation is 42883, then a
// column-definition list 42601.
func noNamedNoColumnDefinitions(name string, argNames []*string, columnDefs []typeFieldDef) error {
	if err := rejectNamed(name, argNames); err != nil {
		return err
	}
	return noColumnDefinitions(name, columnDefs)
}

// hookJSONToRecord types the record-returning json[b]_to_record → one record row and
// json[b]_to_recordset → SETOF record (json-table.md §2), whose column shape is the column-definition
// list `AS t(col type, …)`.
func hookJSONToRecord(db *engine, name string, args []*exprNode, argNames []*string, alias *string, columnDefs []typeFieldDef, argScope *scope, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	if err := rejectNamed(name, argNames); err != nil {
		return nil, nil, err
	}
	return db.resolveJSONRecord(name, strings.HasPrefix(name, "jsonb"), strings.HasSuffix(name, "set"), args, alias, columnDefs, argScope, ptypes)
}

// hookJSONPopulate types json[b]_populate_record(set) (json-table.md §2): like json[b]_to_record(set)
// but the column shape is the composite type of the (typically NULL) first argument, so a
// column-definition list is 42601.
func hookJSONPopulate(db *engine, name string, args []*exprNode, argNames []*string, alias *string, columnDefs []typeFieldDef, argScope *scope, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	if err := noNamedNoColumnDefinitions(name, argNames, columnDefs); err != nil {
		return nil, nil, err
	}
	return db.resolveJSONPopulate(name, strings.HasPrefix(name, "jsonb"), strings.HasSuffix(name, "set"), args, alias, argScope, ptypes)
}

// hookUnnest types unnest, which takes a column-definition list exactly when its array's element is
// an anonymous record (composite.md §13), so it resolves its argument before that check.
func hookUnnest(db *engine, name string, args []*exprNode, argNames []*string, alias *string, columnDefs []typeFieldDef, argScope *scope, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	if err := rejectNamed(name, argNames); err != nil {
		return nil, nil, err
	}
	return db.resolveUnnest(args, alias, columnDefs, argScope, ptypes)
}

// hookGenerateSeries types generate_series (functions.md §10).
func hookGenerateSeries(db *engine, name string, args []*exprNode, argNames []*string, alias *string, columnDefs []typeFieldDef, argScope *scope, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	if err := noNamedNoColumnDefinitions(name, argNames, columnDefs); err != nil {
		return nil, nil, err
	}
	return db.resolveGenerateSeries(args, alias, argScope, ptypes)
}

// hookRegexpSet types regexp_matches and regexp_split_to_table (regex.md §8c).
func hookRegexpSet(db *engine, name string, args []*exprNode, argNames []*string, alias *string, columnDefs []typeFieldDef, argScope *scope, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	if err := noNamedNoColumnDefinitions(name, argNames, columnDefs); err != nil {
		return nil, nil, err
	}
	return db.resolveRegexSRF(name, args, alias, argScope, ptypes)
}

// hookJSONEach types the json / jsonb two-column set-returning functions (json-sql-functions.md §3):
// json[b]_each → (key text, value json[b]), json[b]_each_text → (key text, value text). The json
// variants return each member's verbatim sub-text (json.md §4).
func hookJSONEach(db *engine, name string, args []*exprNode, argNames []*string, alias *string, columnDefs []typeFieldDef, argScope *scope, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	if err := noNamedNoColumnDefinitions(name, argNames, columnDefs); err != nil {
		return nil, nil, err
	}
	switch name {
	case "jsonb_each":
		return db.resolveJSONEach(name, srfJsonbEach, scalarT(scalarJsonb), true, args, alias, argScope, ptypes)
	case "jsonb_each_text":
		return db.resolveJSONEach(name, srfJsonbEachText, scalarT(scalarText), true, args, alias, argScope, ptypes)
	case "json_each":
		return db.resolveJSONEach(name, srfJsonEach, scalarT(scalarJson), false, args, alias, argScope, ptypes)
	case "json_each_text":
		return db.resolveJSONEach(name, srfJsonEachText, scalarT(scalarText), false, args, alias, argScope, ptypes)
	}
	panic(fmt.Sprintf("BUG: resolve_json_each registered for %s", name))
}

// hookJSONElements types the json / jsonb single-column set-returning functions
// (json-sql-functions.md §3). The json array_elements variants return each element's verbatim
// sub-text (json.md §4).
func hookJSONElements(db *engine, name string, args []*exprNode, argNames []*string, alias *string, columnDefs []typeFieldDef, argScope *scope, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	if err := noNamedNoColumnDefinitions(name, argNames, columnDefs); err != nil {
		return nil, nil, err
	}
	switch name {
	case "jsonb_array_elements":
		return db.resolveJSONSrf(name, srfJsonbArrayElements, scalarT(scalarJsonb), true, args, alias, argScope, ptypes)
	case "jsonb_array_elements_text":
		return db.resolveJSONSrf(name, srfJsonbArrayElementsText, scalarT(scalarText), true, args, alias, argScope, ptypes)
	case "jsonb_object_keys":
		return db.resolveJSONSrf(name, srfJsonbObjectKeys, scalarT(scalarText), true, args, alias, argScope, ptypes)
	case "json_object_keys":
		return db.resolveJSONSrf(name, srfJsonObjectKeys, scalarT(scalarText), false, args, alias, argScope, ptypes)
	case "json_array_elements":
		return db.resolveJSONSrf(name, srfJsonArrayElements, scalarT(scalarJson), false, args, alias, argScope, ptypes)
	case "json_array_elements_text":
		return db.resolveJSONSrf(name, srfJsonArrayElementsText, scalarT(scalarText), false, args, alias, argScope, ptypes)
	}
	panic(fmt.Sprintf("BUG: resolve_json_elements registered for %s", name))
}

// hookJsonpathSet types jsonb_path_query(target jsonb, path jsonpath [, vars jsonb [, silent
// boolean]]) (jsonpath.md §5.2): one jsonb row per item of the path's evaluation sequence over the
// context document, a bare string literal adapting (the context to jsonb, the path to a compiled
// jsonpath). Its parameters are PostgreSQL's names, so named notation works. Strict in its
// arguments: a NULL argument gives no rows. jsonb_path_query_tz is PostgreSQL's stable twin
// (jsonpath.md §5.1); it reads no time zone, since jed has no datetime items (§3.1).
func hookJsonpathSet(db *engine, name string, args []*exprNode, argNames []*string, alias *string, columnDefs []typeFieldDef, argScope *scope, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	if err := noColumnDefinitions(name, columnDefs); err != nil {
		return nil, nil, err
	}
	forbidden := &aggCtx{}
	rargs, err := resolveJsonpathArgs(argScope, name, args, argNames, forbidden, ptypes)
	if err != nil {
		return nil, nil, err
	}
	if name == "jsonb_path_query_tz" {
		ptypes.nonimmutable = true
	}
	return db.srfTable(name, alias, scalarT(scalarJsonb)), &srfPlan{kind: srfJsonbPathQuery, args: rargs}, nil
}
