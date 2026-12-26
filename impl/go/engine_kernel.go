package jed

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Engine kernels (spec/design/builtin-registration.md §2, §3.2 item 5, D2, D3; extensibility.md
// §4.2.5): code compiled into the core that a host registration names as its kernel instead of
// supplying a callback. The catalog — each kernel's name, contract and facts — is shared data
// (spec/functions/kernels.toml → kernels_gen.go); binding a kernel to the built-in node kind and
// evaluation arm that runs it is this file's, by name.
//
// A registration naming a kernel resolves to the built-in's own node (reArith for int64_add,
// reCasing for text_lower, …), so it is evaluated, charged, folded, planned, estimated and run in
// the lanes exactly as the built-in call is: it pays no callback path. What the registration adds
// rides on the node's kreg: its identity (a persisted expression's dependency, EXPLAIN's label), a
// host result type (an integer kernel over a host type of its class). Its facts are the kernel's,
// so the built-in node's own facts are the registration's (builtin-registration.md D12).

// EngineKernelSlot is one slot of an engine kernel's contract: the types an argument or the result
// of a registration naming the kernel may have. A host type meets it when its layout class is one
// of Classes; a built-in type when it is one of Types.
type EngineKernelSlot struct {
	// Classes are the layout classes ("int64", "varbytes", …) whose host types the slot admits,
	// empty when the kernel relies on a value invariant no class guarantees.
	Classes []string
	// Types are the built-in types the slot admits, by canonical name ("i64", "text").
	Types []string
	// Polymorphic is the pseudo-type the slot names ("anyelement", "any"), "" for none: a
	// registration's slot meets it by naming the same pseudo-type, and the call binds it (an
	// aggregate kernel's, such as any_min's).
	Polymorphic string
}

// EngineKernelInfo describes one engine kernel, as [EngineKernels] lists it: the name a host
// function names it by ([NewEngineKernelFunction]), its contract and its facts, which a function
// naming it takes as its defaults.
type EngineKernelInfo struct {
	// Name is the kernel's public name, such as "int64_add" or "text_lower".
	Name string
	// Args holds one slot per argument; the kernel's arity is its length.
	Args []EngineKernelSlot
	// Result is the result's slot.
	Result EngineKernelSlot
	// Volatility is the kernel's own (every kernel listed today is VolatilityImmutable).
	Volatility Volatility
	// Strict reports that a NULL argument gives NULL without running the kernel.
	Strict bool
	// Traps reports that the kernel may raise an error; Errors lists the SQLSTATEs it may raise.
	Traps  bool
	Errors []string
	// PreservesEquality reports that equal arguments give equal results.
	PreservesEquality bool
	// KeepsInputs reports that, as an aggregate's transition function, the state the kernel returns
	// retains the row's arguments (charged to query memory per added row).
	KeepsInputs bool
	// Cost is the units the kernel charges to the statement's cost meter per call, before its
	// arguments; ResultByteCost the units per byte of a result it builds (0 when none). An aggregate
	// kernel's Cost is charged per row it folds.
	Cost           int64
	ResultByteCost int64
	// Aggregate reports an aggregate kernel: the whole aggregate, named by
	// [NewEngineKernelAggregate] rather than by a function.
	Aggregate bool
}

// EngineKernels returns every engine kernel a host function may name, in a fixed order. The names,
// contracts and facts are jed's public API: a name, once listed, is renamed or retired only as a
// compatibility change. The result is a fresh copy.
func EngineKernels() []EngineKernelInfo {
	var out []EngineKernelInfo
	for i := range engineKernelRows {
		k := &engineKernelRows[i]
		if !k.host {
			continue
		}
		args := make([]EngineKernelSlot, len(k.args))
		for j, s := range k.args {
			args[j] = s.info()
		}
		out = append(out, EngineKernelInfo{
			Name: k.name, Args: args, Result: k.result.info(), Volatility: k.volatility, Strict: k.strict,
			Traps: k.traps, Errors: append([]string(nil), k.errors...), PreservesEquality: k.preservesEquality, KeepsInputs: k.keepsInputs,
			Cost: k.cost, ResultByteCost: k.resultByteCost, Aggregate: k.aggregate,
		})
	}
	return out
}

func (s engineKernelSlot) info() EngineKernelSlot {
	classes := make([]string, len(s.classes))
	for i, c := range s.classes {
		classes[i] = layoutClasses[c].name
	}
	return EngineKernelSlot{Classes: classes, Types: append([]string(nil), s.builtins...), Polymorphic: s.polymorphic}
}

// describe is the slot's contract for a message: "a type of class int64", "text".
func (s engineKernelSlot) describe() string {
	var parts []string
	for _, c := range s.classes {
		parts = append(parts, "a type of class "+layoutClasses[c].name)
	}
	if len(s.classes) == 0 {
		parts = append(parts, s.builtins...)
	}
	if s.polymorphic != "" {
		parts = append(parts, s.polymorphic)
	}
	return strings.Join(parts, " or ")
}

// admits reports whether signature type t meets the slot: a host type of one of its classes, or one
// of its built-in types. A polymorphic slot admits no signature type (its kernel is not offered).
func (s engineKernelSlot) admits(t hostSigType) bool {
	if s.polymorphic != "" {
		return false
	}
	if t.isHost() {
		for _, c := range s.classes {
			if t.host.class() == c {
				return true
			}
		}
		return false
	}
	name := t.CanonicalName()
	for _, b := range s.builtins {
		if b == name {
			return true
		}
	}
	return false
}

// notOffered is the 0A000 for a registration naming engine kernel k, which kernels.toml does not yet
// offer to a registration (host = false: a catalog row's kernel, bound only by its rows until they
// register through the public path, builtin-registration.md §7 step 6c item 1).
func (k *engineKernelRow) notOffered(what string) error {
	return newError(FeatureNotSupported, fmt.Sprintf("%s: engine kernel %s is not offered to a registration", what, k.name))
}

// engineKernelNamed is the kernel catalog row named name, offered to a registration or not.
func engineKernelNamed(name string) (*engineKernelRow, bool) {
	for i := range engineKernelRows {
		if engineKernelRows[i].name == name {
			return &engineKernelRows[i], true
		}
	}
	return nil, false
}

// kernelCall is the call a kernel binder builds its node for.
type kernelCall struct {
	// k is the kernel bound.
	k *engineKernelRow
	// args are the resolved arguments, tys their types (nil for a registration's call, whose
	// arguments are already its slots' types).
	args []*rExpr
	tys  []resolvedType
	// result is the call's result type: the integer scalar an integer kernel computes and
	// range-checks at (its class's carrier), a catalog row's result type, or scalarNone for a
	// registration whose result is a built-in type the kernel fixes itself.
	result scalarType
	// s and params are the statement's resolution context, for a kernel whose node is built at
	// resolve (a regular expression compiled once); nil off a catalog row's call.
	s      *scope
	params *paramTypes
	// ops holds an operator row's operands when args is nil, so binding an operator allocates no
	// argument list (arg reads either).
	ops [2]*rExpr
	// elem is a range operator's element type, which its node carries (reRangeOp.relem).
	elem rangeElem
	// variadic reports a call passing its VARIADIC parameter's array with the VARIADIC keyword.
	variadic bool
}

// arg is the call's argument i: args[i], or an operator row's operand.
func (c *kernelCall) arg(i int) *rExpr {
	if c.args != nil {
		return c.args[i]
	}
	return c.ops[i]
}

// argList is the call's arguments as a list: args, or a fresh list of an operator row's operands.
func (c *kernelCall) argList() []*rExpr {
	if c.args != nil {
		return c.args
	}
	return append([]*rExpr(nil), c.ops[:len(c.k.args)]...)
}

// kernelBinder builds the built-in node that runs a kernel over a call's resolved arguments. Only a
// kernel no registration may name (kernels.toml host = false) may fail.
type kernelBinder func(c kernelCall) (*rExpr, error)

// sfKernel binds a kernel evaluated by a reScalarFunc arm: sf over the arguments, at result when
// the kernel fixes its result type, else at the call's. A kernel computing at f64 takes an f32
// argument through the implicit f32 → f64 cast (float.md §2, cost.md "Mixed-width floats"); abs
// keeps its operand's width.
func sfKernel(sf scalarFunc, result scalarType) kernelBinder {
	return func(c kernelCall) (*rExpr, error) {
		res := result
		if res == scalarNone {
			res = c.result
		}
		args := c.argList()
		if sf != sfFloatAbs && res == scalarFloat64 && c.tys != nil {
			for i := range args {
				args[i] = widenFloatToF64(args[i], c.tys[i])
			}
		}
		vol := c.k.volatility
		return &rExpr{
			kind: reScalarFunc, sfunc: sf, sargs: args, result: res,
			immutableCall: vol == VolatilityImmutable, volatileCall: vol == VolatilityVolatile,
		}, nil
	}
}

// rowScalarKernels are the kernels of the catalog's scalar function rows each evaluated by one
// reScalarFunc arm (kernels.toml's row kernels, builtin-registration.md §7 step 6c item 1 (a)), with
// the arm each runs.
var rowScalarKernels = map[string]scalarFunc{
	// decimal
	"decimal_abs": sfAbs, "decimal_round": sfRound, "decimal_round_to": sfRound, "decimal_ceil": sfCeil,
	"decimal_floor": sfFloor, "decimal_trunc": sfTrunc, "decimal_trunc_to": sfTrunc, "decimal_sqrt": sfSqrt,
	"decimal_exp": sfExp, "decimal_ln": sfLn, "decimal_log": sfLog, "decimal_log10": sfLog10,
	"decimal_log_base": sfLog, "decimal_power": sfPow, "decimal_sign": sfSign, "decimal_scale": sfScale,
	"decimal_min_scale": sfMinScale, "decimal_trim_scale": sfTrimScale, "integer_factorial": sfFactorial,
	// div (builtin-registration.md §7 step 6c item 4): an integer argument converts inside the arm.
	"decimal_div_trunc": sfDiv,
	// make_date / make_time / make_timestamp (§7 step 6c item 4).
	"make_date": sfMakeDate, "make_time": sfMakeTime, "make_timestamp": sfMakeTimestamp,
	// float
	"float_abs": sfFloatAbs, "float_ceil": sfCeil, "float_floor": sfFloor, "float_trunc": sfTrunc,
	"float_round": sfFloatRound, "float_round_to": sfFloatRound, "float_sqrt": sfSqrt, "float_exp": sfExp,
	"float_ln": sfLn, "float_log10": sfLog10, "float_sin": sfSin, "float_cos": sfCos, "float_tan": sfTan,
	"float_cbrt": sfCbrt, "float_radians": sfRadians, "float_degrees": sfDegrees, "float_asin": sfAsin,
	"float_acos": sfAcos, "float_atan": sfAtan, "float_cot": sfCot, "float_sinh": sfSinh, "float_cosh": sfCosh,
	"float_tanh": sfTanh, "float_asinh": sfAsinh, "float_acosh": sfAcosh, "float_atanh": sfAtanh,
	"float_sign": sfSign, "float_power": sfPow, "float_atan2": sfAtan2, "float_pi": sfPi,
	// datetime
	"interval_justify_hours": sfJustifyHours, "interval_justify_days": sfJustifyDays,
	"interval_justify": sfJustifyInterval, "timestamp_age": sfAge, "timestamptz_age": sfAge,
	"timestamp_age_today": sfAge, "timestamptz_age_today": sfAge, "date_current": sfCurrentDate,
	"time_local": sfLocalTime, "timestamp_local": sfLocalTimestamp, "timestamptz_now": sfNow,
	"timestamptz_clock": sfClockTimestamp, "date_part": sfDatePart, "timestamp_part": sfDatePart,
	"timestamptz_part": sfDatePart, "interval_part": sfDatePart, "time_part": sfDatePart,
	"timestamp_to_char": sfToCharTimestamp, "timestamptz_to_char": sfToCharTimestamptz,
	"interval_to_char": sfToCharInterval, "int32_to_char": sfToCharInt4, "int64_to_char": sfToCharInt8,
	"decimal_to_char": sfToCharDecimal, "float32_to_char": sfToCharFloat4, "float64_to_char": sfToCharFloat8,
	"text_to_timestamp": sfToTimestamp, "text_to_date": sfToDate, "text_to_number": sfToNumber,
	"float_to_timestamp": sfToTimestampEpoch,
	// uuid
	"uuid_extract_version": sfUuidExtractVersion, "uuid_extract_timestamp": sfUuidExtractTimestamp,
	"uuid_v4": sfUuidv4, "uuid_v7": sfUuidv7, "uuid_v7_shifted": sfUuidv7,
	// sequences
	"sequence_nextval": sfNextval, "sequence_currval": sfCurrval, "sequence_setval": sfSetval,
	"sequence_setval_called": sfSetval, "sequence_lastval": sfLastval,
	// text, bpchar and bytea
	"bytea_length": sfLength, "bpchar_length": sfLength, "text_octet_length": sfOctetLength,
	"bytea_octet_length": sfOctetLength, "bpchar_octet_length": sfOctetLength, "text_bit_length": sfBitLength,
	"bytea_bit_length": sfBitLength, "text_substr_from": sfSubstr, "bytea_substr_from": sfSubstr,
	"bytea_substr": sfSubstr, "text_overlay": sfOverlay, "text_overlay_for": sfOverlay,
	"bytea_overlay": sfOverlay, "bytea_overlay_for": sfOverlay, "text_left": sfLeft, "text_right": sfRight,
	"text_lpad": sfLpad, "text_lpad_fill": sfLpad, "text_rpad": sfRpad, "text_rpad_fill": sfRpad,
	"text_btrim_chars": sfBtrim, "text_ltrim_chars": sfLtrim, "text_rtrim_chars": sfRtrim,
	"bytea_btrim": sfBtrim, "bytea_ltrim": sfLtrim, "bytea_rtrim": sfRtrim, "text_replace": sfReplace,
	"text_translate": sfTranslate, "text_repeat": sfRepeat, "text_reverse": sfReverse,
	"text_strpos": sfStrpos, "bytea_position": sfStrpos, "text_split_part": sfSplitPart,
	"text_starts_with": sfStartsWith, "text_ascii": sfAscii, "integer_chr": sfChr, "text_initcap": sfInitcap,
	"integer_to_hex": sfToHex, "bytea_encode": sfEncode, "text_decode": sfDecode,
	"bytea_get_byte": sfGetByte, "bytea_set_byte": sfSetByte, "bytea_get_bit": sfGetBit,
	"bytea_set_bit": sfSetBit, "text_md5": sfMd5, "bytea_md5": sfMd5, "bytea_sha224": sfSha224,
	"bytea_sha256": sfSha256, "bytea_sha384": sfSha384, "bytea_sha512": sfSha512,
	"text_quote_literal": sfQuoteLiteral, "text_quote_ident": sfQuoteIdent,
	"text_quote_nullable": sfQuoteNullable, "text_like_escape": sfLikeEscape,
	"text_similar_escape": sfSimilarToEscape, "text_similar_escape_with": sfSimilarToEscape,
	// json
	"jsonb_typeof": sfJsonbTypeof, "json_typeof": sfJsonTypeof, "jsonb_array_length": sfJsonbArrayLength,
	"json_array_length": sfJsonArrayLength, "jsonb_strip_nulls": sfJsonbStripNulls,
	"json_strip_nulls": sfJsonStripNulls, "jsonb_pretty": sfJsonbPretty, "json_serialize": sfJsonSerialize,
	"jsonb_serialize": sfJsonSerialize,
}

// engineKernelBinders binds every kernel of kernels.toml by name. A test checks the two agree.
var engineKernelBinders = func() map[string]kernelBinder {
	arith := func(op binaryOp) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			return &rExpr{kind: reArith, op: op, lhs: c.arg(0), rhs: c.arg(1), result: c.result}, nil
		}
	}
	neg := func(c kernelCall) (*rExpr, error) {
		return &rExpr{kind: reNeg, operand: c.arg(0), result: c.result}, nil
	}
	casing := func(upper bool) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			return &rExpr{kind: reCasing, operand: c.args[0], casingUpper: upper}, nil
		}
	}
	// regex binds a regular-expression substring kernel to its reRegexFunc node, which owns the
	// pattern's precompilation and the regex cost units (regex.md §8e, §8f.3).
	regex := func(fn regexFunc) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			node, _, err := regexFuncNode(c.s, fn, -1, c.args, c.params)
			return node, err
		}
	}
	// regexFn binds a regexp_* function kernel to its reRegexFunc node, the flags at argument
	// flagsIdx (-1 for none): a constant pattern compiles once (regex.md §5).
	regexFn := func(fn regexFunc, flagsIdx int) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			node, _, err := regexFuncNode(c.s, fn, flagsIdx, c.args, c.params)
			return node, err
		}
	}
	// variadicFn binds a VARIADIC "any" function kernel to its reVariadic node: the fixed arguments
	// and then each spread argument, or the array the VARIADIC keyword passed (array-functions.md
	// §12; builtin-registration.md §7 step 6c item 4).
	variadicFn := func(fn variadicFunc) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			return &rExpr{kind: reVariadic, vfunc: fn, sargs: c.args, variadicArray: c.variadic, immutableCall: c.k.volatility == VolatilityImmutable}, nil
		}
	}
	// jsonSet binds jsonb_set / jsonb_set_lax / jsonb_insert to the reJsonSetInsert node over the
	// declared parameters, the defaults filled (json-sql-functions.md §2).
	jsonSet := func(mode pathSetMode, lax bool) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			return &rExpr{kind: reJsonSetInsert, psMode: mode, psLax: lax, sargs: c.args}, nil
		}
	}
	jsonObject := func(json bool) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			return &rExpr{kind: reJsonObject, jbJson: json, sargs: c.args}, nil
		}
	}
	// jsonpathFn binds a scalar jsonpath query function to its reJsonPathFn node (jsonpath.md §5):
	// target, path, vars and silent, a _tz form PostgreSQL's stable twin.
	jsonpathFn := func(kind jsonPathFnKind, tz bool) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			return &rExpr{kind: reJsonPathFn, jpFnKind: kind, jpTz: tz, sargs: c.args}, nil
		}
	}
	// rangeCtor binds a range constructor (range-functions.md §2) to the reRangeCtor node over its
	// range type's element: the kernel coerces each bound assignment-style and parses the flags.
	rangeCtor := func(id string) kernelBinder {
		desc, ok := rangeByName(id)
		if !ok {
			panic("BUG: range constructor kernel of no range type " + id)
		}
		elem := rangeElemOf(desc)
		return func(c kernelCall) (*rExpr, error) {
			return &rExpr{kind: reRangeCtor, relem: elem, sargs: c.args}, nil
		}
	}
	m := map[string]kernelBinder{
		"i32range_ctor":               rangeCtor("i32range"),
		"i32range_ctor_flags":         rangeCtor("i32range"),
		"i64range_ctor":               rangeCtor("i64range"),
		"i64range_ctor_flags":         rangeCtor("i64range"),
		"numrange_ctor":               rangeCtor("numrange"),
		"numrange_ctor_flags":         rangeCtor("numrange"),
		"tsrange_ctor":                rangeCtor("tsrange"),
		"tsrange_ctor_flags":          rangeCtor("tsrange"),
		"tstzrange_ctor":              rangeCtor("tstzrange"),
		"tstzrange_ctor_flags":        rangeCtor("tstzrange"),
		"daterange_ctor":              rangeCtor("daterange"),
		"daterange_ctor_flags":        rangeCtor("daterange"),
		"jsonb_set":                   jsonSet(psSet, false),
		"jsonb_set_lax":               jsonSet(psSet, true),
		"jsonb_insert":                jsonSet(psInsert, false),
		"json_object":                 jsonObject(true),
		"json_object_pairs":           jsonObject(true),
		"jsonb_object":                jsonObject(false),
		"jsonb_object_pairs":          jsonObject(false),
		"jsonb_path_exists":           jsonpathFn(jpfExists, false),
		"jsonb_path_exists_tz":        jsonpathFn(jpfExists, true),
		"jsonb_path_match":            jsonpathFn(jpfMatch, false),
		"jsonb_path_match_tz":         jsonpathFn(jpfMatch, true),
		"jsonb_path_query_array":      jsonpathFn(jpfQueryArray, false),
		"jsonb_path_query_array_tz":   jsonpathFn(jpfQueryArray, true),
		"jsonb_path_query_first":      jsonpathFn(jpfQueryFirst, false),
		"jsonb_path_query_first_tz":   jsonpathFn(jpfQueryFirst, true),
		"any_concat":                  variadicFn(vfConcat),
		"any_concat_ws":               variadicFn(vfConcatWs),
		"any_format":                  variadicFn(vfFormat),
		"text_format":                 variadicFn(vfFormat),
		"any_num_nulls":               variadicFn(vfNumNulls),
		"any_num_nonnulls":            variadicFn(vfNumNonnulls),
		"regexp_match":                regexFn(rxMatch, -1),
		"regexp_match_flags":          regexFn(rxMatch, 2),
		"regexp_split_to_array":       regexFn(rxSplitToArray, -1),
		"regexp_split_to_array_flags": regexFn(rxSplitToArray, 2),
		"regexp_replace":              regexFn(rxReplace, -1),
		"regexp_replace_flags":        regexFn(rxReplace, 3),
		"regexp_like":                 regexFn(rxLike, -1),
		"regexp_like_flags":           regexFn(rxLike, 2),
		"regexp_count":                regexFn(rxCount, -1),
		"regexp_count_start":          regexFn(rxCount, -1),
		"regexp_count_flags":          regexFn(rxCount, 3),
		"regexp_substr":               regexFn(rxSubstr, -1),
		"regexp_substr_start":         regexFn(rxSubstr, -1),
		"regexp_substr_n":             regexFn(rxSubstr, -1),
		"regexp_substr_flags":         regexFn(rxSubstr, 4),
		"regexp_substr_subexpr":       regexFn(rxSubstr, 4),
		"regexp_instr":                regexFn(rxInstr, -1),
		"regexp_instr_start":          regexFn(rxInstr, -1),
		"regexp_instr_n":              regexFn(rxInstr, -1),
		"regexp_instr_endoption":      regexFn(rxInstr, -1),
		"regexp_instr_flags":          regexFn(rxInstr, 5),
		"regexp_instr_subexpr":        regexFn(rxInstr, 5),
		"text_lower":                  casing(false),
		"text_upper":                  casing(true),
		"text_length":                 sfKernel(sfLength, scalarInt32),
		"text_concat":                 sfKernel(sfTextConcat, scalarText),
		"text_btrim":                  sfKernel(sfBtrim, scalarText),
		"text_ltrim":                  sfKernel(sfLtrim, scalarText),
		"text_rtrim":                  sfKernel(sfRtrim, scalarText),
		"text_substr":                 sfKernel(sfSubstr, scalarText),
		"text_substring_regex":        regex(rxSubstring),
		"text_substring_similar":      regex(rxSimilarSubstring),
	}
	for name, sf := range rowScalarKernels {
		m[name] = sfKernel(sf, scalarNone)
	}
	for _, class := range []string{"int16", "int32", "int64"} {
		m[class+"_add"] = arith(opAdd)
		m[class+"_sub"] = arith(opSub)
		m[class+"_mul"] = arith(opMul)
		m[class+"_div"] = arith(opDiv)
		m[class+"_mod"] = arith(opMod)
		m[class+"_neg"] = neg
		m[class+"_abs"] = sfKernel(sfAbs, scalarNone)
		m[class+"_and"] = sfKernel(sfBitAnd, scalarNone)
		m[class+"_or"] = sfKernel(sfBitOr, scalarNone)
		m[class+"_xor"] = sfKernel(sfBitXor, scalarNone)
		m[class+"_not"] = sfKernel(sfBitNot, scalarNone)
		m[class+"_shl"] = sfKernel(sfShl, scalarNone)
		m[class+"_shr"] = sfKernel(sfShr, scalarNone)
		for _, to := range []string{"int16", "int32", "int64"} {
			if to != class {
				// An integer conversion: a cast node at the target class's carrier, whose kernel
				// binding makes it a lane-value conversion (evalKernelIntConvert).
				m[class+"_to_"+to] = func(c kernelCall) (*rExpr, error) {
					return &rExpr{kind: reCast, operand: c.args[0], result: c.result}, nil
				}
			}
		}
	}
	for name, b := range operatorRowBinders(arith, neg) {
		m[name] = b
	}
	return m
}()

// operatorRowBinders binds the kernels of the catalog's operator rows (kernels.toml's row kernels,
// builtin-registration.md §7 step 6c item 1 (b)) to the node each operator has always built: the
// comparison, connective, null-test, arithmetic, concatenation and containment nodes. arith and neg
// are the integer kernels' arithmetic binders, which the other arithmetic families share. A
// comparison's collation and a negated form's flag (NOT LIKE, !~) are the call's, set by its
// resolver on the bound node.
func operatorRowBinders(arith func(binaryOp) kernelBinder, neg kernelBinder) map[string]kernelBinder {
	compare := func(op binaryOp) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			return &rExpr{kind: reCompare, op: op, lhs: c.arg(0), rhs: c.arg(1)}, nil
		}
	}
	distinct := func(negated bool) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			return &rExpr{kind: reDistinct, lhs: c.arg(0), rhs: c.arg(1), negated: negated}, nil
		}
	}
	connective := func(kind rExprKind) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			return &rExpr{kind: kind, lhs: c.arg(0), rhs: c.arg(1)}, nil
		}
	}
	isNull := func(negated bool) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			return &rExpr{kind: reIsNull, operand: c.arg(0), negated: negated}, nil
		}
	}
	like := func(insensitive bool) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			return &rExpr{kind: reLike, lhs: c.arg(0), rhs: c.arg(1), insensitive: insensitive}, nil
		}
	}
	// A regular-expression match precompiles a constant pattern at resolve (regex.md §5).
	regex := func(insensitive bool) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			return regexMatchNode(c.s, c.arg(0), c.arg(1), insensitive, false, c.params)
		}
	}
	arrayFn := func(fn arrayFunc) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			// A function's call (array_append(xs, x)) is an immutable call; the operator's (xs || x)
			// node is as it was.
			return &rExpr{kind: reArrayFunc, afunc: fn, sargs: []*rExpr{c.arg(0), c.arg(1)}, immutableCall: c.args != nil}, nil
		}
	}
	rangeOp := func(op rangeOp) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			return &rExpr{kind: reRangeOp, rop: op, relem: c.elem, sargs: []*rExpr{c.arg(0), c.arg(1)}}, nil
		}
	}
	rangeSetOp := func(op rangeSetOp) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			return &rExpr{kind: reRangeSetOp, rsop: op, sargs: []*rExpr{c.arg(0), c.arg(1)}}, nil
		}
	}
	rangeFn := func(f rangeFunc) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			return &rExpr{kind: reRangeFunc, rfunc: f, sargs: []*rExpr{c.arg(0)}}, nil
		}
	}
	// arrayCall is an array function's call (array_length(xs, 1)), every argument its operand, an
	// immutable call when the kernel is.
	arrayCall := func(fn arrayFunc) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			args := make([]*rExpr, len(c.tys))
			for i := range args {
				args[i] = c.arg(i)
			}
			return &rExpr{kind: reArrayFunc, afunc: fn, sargs: args, immutableCall: c.k.volatility == VolatilityImmutable}, nil
		}
	}
	enumFn := func(f enumFunc) kernelBinder {
		return func(c kernelCall) (*rExpr, error) {
			var et *enumType
			for _, t := range c.tys {
				if t.kind == rtEnum {
					et = t.enum
					break
				}
			}
			args := make([]*rExpr, len(c.tys))
			for i := range args {
				args[i] = c.arg(i)
			}
			return &rExpr{kind: reEnumFunc, efunc: f, enumTy: et, sargs: args}, nil
		}
	}
	m := map[string]kernelBinder{
		"boolean_and": connective(reAnd),
		"boolean_or":  connective(reOr),
		"boolean_not": func(c kernelCall) (*rExpr, error) {
			return &rExpr{kind: reNot, operand: c.arg(0)}, nil
		},
		"text_like":               like(false),
		"text_ilike":              like(true),
		"text_regex_match":        regex(false),
		"text_regex_imatch":       regex(true),
		"any_is_null":             isNull(false),
		"any_is_not_null":         isNull(true),
		"bytea_concat":            sfKernel(sfByteaConcat, scalarNone),
		"array_cat":               arrayFn(afCat),
		"array_append":            arrayFn(afAppend),
		"array_prepend":           arrayFn(afPrepend),
		"array_contains":          arrayFn(afContains),
		"array_contained_by":      arrayFn(afContainedBy),
		"array_overlaps":          arrayFn(afOverlaps),
		"range_contains":          rangeOp(roContains),
		"range_contains_elem":     rangeOp(roContainsElem),
		"range_contained_by":      rangeOp(roContainedBy),
		"range_elem_contained_by": rangeOp(roElemContainedBy),
		"range_overlaps":          rangeOp(roOverlaps),
		"range_strictly_left":     rangeOp(roBefore),
		"range_strictly_right":    rangeOp(roAfter),
		"range_not_extend_right":  rangeOp(roOverleft),
		"range_not_extend_left":   rangeOp(roOverright),
		"range_adjacent":          rangeOp(roAdjacent),
		"range_union":             rangeSetOp(rsoUnion),
		"range_difference":        rangeSetOp(rsoDifference),
		"range_intersect":         rangeSetOp(rsoIntersect),
		// The range accessors (builtin-registration.md §7 step 6c item 4).
		"range_lower":     rangeFn(rfLower),
		"range_upper":     rangeFn(rfUpper),
		"range_isempty":   rangeFn(rfIsEmpty),
		"range_lower_inc": rangeFn(rfLowerInc),
		"range_upper_inc": rangeFn(rfUpperInc),
		"range_lower_inf": rangeFn(rfLowerInf),
		"range_upper_inf": rangeFn(rfUpperInf),
		"range_merge":     rangeSetOp(rsoMerge),
		// The enum support functions (enum.md §6), at the call's bound enum.
		"enum_first_label":   enumFn(efFirst),
		"enum_last_label":    enumFn(efLast),
		"enum_range_all":     enumFn(efRange),
		"enum_range_between": enumFn(efRangeBetween),
		// The array functions (array-functions.md), each the node of its function.
		"array_ndims":          arrayCall(afNdims),
		"array_length":         arrayCall(afLength),
		"array_lower":          arrayCall(afLower),
		"array_upper":          arrayCall(afUpper),
		"array_cardinality":    arrayCall(afCardinality),
		"array_dims":           arrayCall(afDims),
		"array_remove":         arrayCall(afRemove),
		"array_replace":        arrayCall(afReplace),
		"array_position":       arrayCall(afPosition),
		"array_position_from":  arrayCall(afPosition),
		"array_to_string":      arrayCall(afToString),
		"array_positions":      arrayCall(afPositions),
		"string_to_array":      arrayCall(afStringToArray),
		"string_to_array_null": arrayCall(afStringToArray),
		"array_to_string_null": arrayCall(afToString),
	}
	// The comparisons, one kernel per family and operator.
	cmps := []struct {
		name string
		bind kernelBinder
	}{
		{"eq", compare(opEq)},
		{"ne", compare(opNe)},
		{"lt", compare(opLt)},
		{"gt", compare(opGt)},
		{"le", compare(opLe)},
		{"ge", compare(opGe)},
		{"is_distinct_from", distinct(false)},
		{"is_not_distinct_from", distinct(true)},
	}
	for _, fam := range []string{"integer", "text", "boolean", "decimal", "bytea", "uuid", "timestamp", "timestamptz", "interval", "float"} {
		for _, c := range cmps {
			m[fam+"_"+c.name] = c.bind
		}
	}
	// The arithmetic of the other families: each the integer kernels' node, at the call's result
	// type.
	for _, fam := range []string{"decimal", "float"} {
		m[fam+"_add"], m[fam+"_sub"], m[fam+"_mul"] = arith(opAdd), arith(opSub), arith(opMul)
		m[fam+"_div"], m[fam+"_mod"], m[fam+"_neg"] = arith(opDiv), arith(opMod), neg
	}
	m["interval_neg"] = neg
	for _, name := range []string{
		"interval_add", "timestamp_add_interval", "interval_add_timestamp", "timestamptz_add_interval",
		"interval_add_timestamptz", "date_add_integer", "integer_add_date", "date_add_interval",
		"interval_add_date", "time_add_interval", "interval_add_time", "date_add_time", "time_add_date",
	} {
		m[name] = arith(opAdd)
	}
	for _, name := range []string{
		"interval_sub", "timestamp_sub_interval", "timestamptz_sub_interval", "timestamp_sub",
		"timestamptz_sub", "date_sub_integer", "date_sub", "date_sub_interval", "time_sub", "time_sub_interval",
	} {
		m[name] = arith(opSub)
	}
	for _, name := range []string{"interval_mul", "mul_d_interval"} {
		m[name] = arith(opMul)
	}
	m["interval_div"] = arith(opDiv)
	return m
}

// windowKernelPlans binds each window kernel (kernels.toml window = true, the arms of the catalog's
// [[window]] rows, builtin-registration.md §7 step 6c item 1 (c)) to the window plan the window
// stage computes it by. A test checks that these and engineKernelBinders together bind exactly the
// catalog's kernels.
var windowKernelPlans = map[string]windowPlan{
	"window_row_number":                   planRowNumber,
	"window_rank":                         planRank,
	"window_dense_rank":                   planDenseRank,
	"window_percent_rank":                 planPercentRank,
	"window_cume_dist":                    planCumeDist,
	"window_ntile":                        planNtile,
	"window_lag":                          planLag,
	"window_lag_with_offset":              planLag,
	"window_lag_with_offset_and_default":  planLag,
	"window_lead":                         planLead,
	"window_lead_with_offset":             planLead,
	"window_lead_with_offset_and_default": planLead,
	"window_first_value":                  planFirstValue,
	"window_last_value":                   planLastValue,
	"window_nth_value":                    planNthValue,
}

// windowKernel is the window kernel implementing one call form of a [[window]] row, by its arity
// (kernels.toml builtin; builtin-registration.md §7 step 6c item 1 (c)): the plan the window stage
// runs it by and, unless the kernel's result is polymorphic (its value argument's type), the result
// type it fixes.
type windowKernel struct {
	kernel *engineKernelRow
	arity  int
	plan   windowPlan
	result resolvedType
	poly   bool
}

// bind is the window plan and result type of a call of the kernel whose value argument has type
// value (ignored unless the result is polymorphic), as a registration naming the kernel would bind
// it: the window stage's own plan, with no callback.
func (wk *windowKernel) bind(value resolvedType) (windowPlan, resolvedType) {
	if wk.poly {
		return wk.plan, value
	}
	return wk.plan, wk.result
}

// aggregateKernelPlans binds each aggregate kernel (kernels.toml aggregate = true, the arms of the
// catalog's [[aggregate]] rows, builtin-registration.md §7 step 6c item 1 (c), §8 item 12 (a)) to
// the accumulator plan the aggregation and window stages fold it by. A test checks that these, the
// window plans and engineKernelBinders together bind exactly the catalog's kernels.
var aggregateKernelPlans = map[string]aggPlan{
	"star_count":             planCountStar,
	"any_count":              planCount,
	"int16_sum":              planSumInt,
	"int32_sum":              planSumInt,
	"int64_sum":              planSumDecimal,
	"decimal_sum":            planSumDecimal,
	"float32_sum":            planSumFloat32,
	"float64_sum":            planSumFloat64,
	"integer_avg":            planAvg,
	"decimal_avg":            planAvg,
	"float32_avg":            planAvgFloat32,
	"float64_avg":            planAvgFloat64,
	"any_min":                planMin,
	"any_max":                planMax,
	"boolean_bool_and":       planBoolAnd,
	"boolean_bool_or":        planBoolOr,
	"int16_bit_and":          planBitAnd,
	"int32_bit_and":          planBitAnd,
	"int64_bit_and":          planBitAnd,
	"int16_bit_or":           planBitOr,
	"int32_bit_or":           planBitOr,
	"int64_bit_or":           planBitOr,
	"int16_bit_xor":          planBitXor,
	"int32_bit_xor":          planBitXor,
	"int64_bit_xor":          planBitXor,
	"text_string_agg":        planStringAgg,
	"bytea_string_agg":       planStringAgg,
	"integer_var_pop":        planVarPop,
	"decimal_var_pop":        planVarPop,
	"float_var_pop":          planVarPopFloat,
	"integer_var_samp":       planVarSamp,
	"decimal_var_samp":       planVarSamp,
	"float_var_samp":         planVarSampFloat,
	"integer_stddev_pop":     planStddevPop,
	"decimal_stddev_pop":     planStddevPop,
	"float_stddev_pop":       planStddevPopFloat,
	"integer_stddev_samp":    planStddevSamp,
	"decimal_stddev_samp":    planStddevSamp,
	"float_stddev_samp":      planStddevSampFloat,
	"numeric_covar_pop":      planCovarPop,
	"numeric_covar_samp":     planCovarSamp,
	"numeric_corr":           planCorr,
	"numeric_regr_count":     planRegrCount,
	"numeric_regr_avgx":      planRegrAvgx,
	"numeric_regr_avgy":      planRegrAvgy,
	"numeric_regr_sxx":       planRegrSxx,
	"numeric_regr_syy":       planRegrSyy,
	"numeric_regr_sxy":       planRegrSxy,
	"numeric_regr_slope":     planRegrSlope,
	"numeric_regr_intercept": planRegrIntercept,
	"numeric_regr_r2":        planRegrR2,
	"any_array_agg":          planArrayAgg,
	"any_jsonb_agg":          planJsonbAgg,
	"any_json_agg":           planJsonAgg,
	"any_jsonb_agg_strict":   planJsonbAggStrict,
	"any_json_agg_strict":    planJsonAggStrict,
	// The hand-resolved aggregates (no [[aggregate]] row).
	"any_mode":                       planMode,
	"any_percentile_disc":            planPercentileDisc,
	"any_percentile_disc_multi":      planPercentileDisc,
	"numeric_percentile_cont":        planPercentileCont,
	"numeric_percentile_cont_multi":  planPercentileCont,
	"interval_percentile_cont":       planPercentileContInterval,
	"interval_percentile_cont_multi": planPercentileContInterval,
	"any_hypothetical_rank":          planHypoRank,
	"any_hypothetical_dense_rank":    planHypoDenseRank,
	"any_hypothetical_percent_rank":  planHypoPercentRank,
	"any_hypothetical_cume_dist":     planHypoCumeDist,
	"any_json_object_agg":            planJsonObjectAgg,
	"any_jsonb_object_agg":           planJsonbObjectAgg,
	"any_json_object_agg_unique":     planJsonObjectAggUnique,
	"any_jsonb_object_agg_unique":    planJsonbObjectAggUnique,
}

// aggregateKernel is the aggregate kernel implementing an [[aggregate]] row, whole or at the exact
// argument types its builtin entry names (kernels.toml builtin; builtin-registration.md §7 step 6c
// item 1 (c)): the accumulator plan it is folded by and, unless the kernel's result is polymorphic
// (resultPoly, its pseudo-type), the result type it fixes. Its state is the engine's (§8 item 12 (a)).
type aggregateKernel struct {
	kernel     *engineKernelRow
	types      []hostSigType // nil for a whole-row kernel
	plan       aggPlan
	result     resolvedType
	resultPoly string
	// slots are a hand-resolved aggregate's kernel's argument slots, which a call is matched
	// against (admits); nil on a row's kernel.
	slots []kernelArgSlot
}

// kernelArgSlot is an aggregate kernel's argument slot as a hand-resolved aggregate's call is
// matched against it: a pseudo-type (poly), or the built-in types it lists, each an array of the
// type when array.
type kernelArgSlot struct {
	poly  string
	types []hostSigType
	array bool
}

// newKernelArgSlot is kernel's argument slot s (kernels.toml: a pseudo-type, or types each a scalar
// id or, all of them, an array of one, "f64[]").
func newKernelArgSlot(kernel string, s *engineKernelSlot) kernelArgSlot {
	slot := kernelArgSlot{poly: s.polymorphic}
	for _, b := range s.builtins {
		name, array := strings.CutSuffix(b, "[]")
		sig, ok := builtinSigNamed(name)
		if !ok {
			panic("BUG: kernels.toml " + kernel + " names unknown type " + b)
		}
		slot.types, slot.array = append(slot.types, sig), array
	}
	return slot
}

// admits reports whether an argument of type t meets the slot: any type an "any" or anyelement slot,
// an array an anyarray slot, and otherwise one of the listed types (or an array of one).
func (s *kernelArgSlot) admits(t resolvedType) bool {
	switch s.poly {
	case "any", "anyelement":
		return true
	case "anyarray":
		return t.kind == rtArray
	}
	if s.array {
		if t.kind != rtArray || t.elem == nil {
			return false
		}
		t = *t.elem
	} else if t.kind == rtArray {
		return false
	}
	var want hostSigType
	switch t.kind {
	case rtInt:
		want = scalarSig(t.intTy)
	case rtDecimal:
		want = scalarSig(scalarDecimal)
	case rtFloat32:
		want = scalarSig(scalarFloat32)
	case rtFloat64:
		want = scalarSig(scalarFloat64)
	case rtHost:
		// A built-in with no scalar member (interval): its entry (builtin-registration.md §3.6
		// item 5).
		if !t.host.preloaded() {
			return false
		}
		want = hostSig(t.host)
	default:
		return false
	}
	for _, sig := range s.types {
		if sig.equal(want) {
			return true
		}
	}
	return false
}

// admits reports whether a hand-resolved aggregate's kernel takes a call of argument types args
// (an ordered-set aggregate's direct arguments, then its aggregated ones): one per slot, or, for a
// VARIADIC "any" hypothetical-set kernel, as many direct arguments as aggregated, at least one each.
func (ak *aggregateKernel) admits(args []resolvedType) bool {
	if ak.kernel.variadic {
		if len(args) == 0 || len(args)%2 != 0 {
			return false
		}
		for i, t := range args {
			slot := &ak.slots[0]
			if i >= len(args)/2 {
				slot = &ak.slots[1]
			}
			if !slot.admits(t) {
				return false
			}
		}
		return true
	}
	if len(args) != len(ak.slots) {
		return false
	}
	for i, t := range args {
		if !ak.slots[i].admits(t) {
			return false
		}
	}
	return true
}

// bind is the accumulator plan and result type of a call of the kernel whose (first) argument has
// type t, as a registration naming the kernel would bind it: the engine's own accumulator, with no
// callback. An anyelement result is t; an anyarray one (array_agg's) is the array of t, or t itself
// over an array input, which the array form's accumulator stacks one dimension deeper (PostgreSQL's
// array_agg(anyarray), arrays being dimension-agnostic, array.md).
func (ak *aggregateKernel) bind(t resolvedType) (aggPlan, resolvedType) {
	switch ak.resultPoly {
	case "":
		return ak.plan, ak.result
	case "anyarray":
		if ak.plan == planArrayAgg && t.kind == rtArray {
			return planArrayAggArray, t
		}
		elem := t
		return ak.plan, resolvedType{kind: rtArray, elem: &elem}
	default:
		return ak.plan, t
	}
}

// kernelBinding is what a host registration naming an engine kernel adds to the built-in node it
// binds to (rExpr.kreg).
type kernelBinding struct {
	// fn is the host function's id in the frozen registry: a persisted expression records it as a
	// dependency, and the index, CHECK and generation-expression rules read its declarations.
	fn int
	// label is the call's spelling — the function name, or an operator's symbol when op — which
	// EXPLAIN renders as it renders a callback's call.
	label string
	op    bool
	// hostResult is the declared result type when it is a host type: the node computes at the
	// class's carrier and binds the value to it, with the type's own out-of-range error.
	hostResult *hostTypeEntry
	// def marks the call of a database's function definition (funcdef.go): its persisted uses name
	// the definition and record no host dependency.
	def bool
	// castKernel marks the node of a cast computed directly by a kernel (NewEngineKernelCast), which
	// records no dependency.
	castKernel bool
}

// engineKernelCallNode binds a call of host function id, which names an engine kernel, to the
// built-in node that runs the kernel (hostCallNode's form for such a function).
func engineKernelCallNode(reg *hostRegistry, id int, label string, rargs []*rExpr, op bool) (*rExpr, resolvedType) {
	fn := reg.function(id)
	tys := make([]resolvedType, len(fn.argTypes))
	for i, t := range fn.argTypes {
		tys[i] = t.resolved()
	}
	node := engineKernelNode(fn, id, label, rargs, tys, fn.result, op)
	// A GiST predicate needs the declared argument types even when its call
	// lowers to a built-in comparison or another specialized node.
	node.hostArgs = fn.argTypes
	return node, fn.result.resolved()
}

// engineKernelNode is the built-in node running function fn's engine kernel over rargs, of types tys,
// at result type result, bound as registration id (engineKernelCallNode; a generic function's call
// passes the types its binding decided, genericHostCallNode).
func engineKernelNode(fn *hostFuncEntry, id int, label string, rargs []*rExpr, tys []resolvedType, result hostSigType, op bool) *rExpr {
	// The kernel computes at its result type: a built-in one, or a host type's class carrier.
	carrier := result.nodeScalar()
	if result.isHost() {
		carrier = hostClassCarrier(result.host.class())
	}
	node, err := engineKernelBinders[fn.ekernel.name](kernelCall{k: fn.ekernel, args: rargs, tys: tys, result: carrier})
	if err != nil {
		// Only an unoffered kernel's binder may fail, and no registration names one.
		panic("BUG: engine kernel " + fn.ekernel.name + " failed to bind: " + err.Error())
	}
	k := &kernelBinding{fn: id, label: label, op: op, def: fn.def != nil, castKernel: fn.castKernel}
	if result.isHost() {
		k.hostResult = result.host
	}
	node.kreg = k
	return node
}

// callEngineKernel runs function fn's engine kernel on one row of argument values: the per-value
// call of a cast's function (an array's elements, a reconciled IN list or subquery, a set
// operation's column), whose loop has charged the kernel's cost, so the node runs on a scratch
// meter rather than charging it again.
func (fn *hostFuncEntry) callEngineKernel(ctx *HostContext, vals []Value) (Value, error) {
	cols := make([]*rExpr, len(fn.argTypes))
	tys := make([]resolvedType, len(fn.argTypes))
	for i, t := range fn.argTypes {
		cols[i] = &rExpr{kind: reColumn, index: i, result: t.nodeScalar()}
		tys[i] = t.resolved()
	}
	node := engineKernelNode(fn, -1, fn.ekernel.name, cols, tys, fn.result, false)
	db := ctx.db
	if db == nil {
		db = &engine{}
	}
	return node.eval(storedRow(vals), &evalEnv{exec: db, rng: ctx.rng}, db.session.scratchMeter())
}

// intResult is an integer kernel's result as the node's declared type: v itself for a built-in
// integer, else v's value bound to the host result type — whose own out-of-range error replaces
// the class carrier's (22003), as the type's class check reports it (host-types.md §2.1).
func (k *kernelBinding) intResult(v Value, err error) (Value, error) {
	if err != nil {
		var ee *EngineError
		if errors.As(err, &ee) && ee.State == NumericValueOutOfRange {
			return Value{}, k.hostResult.outOfRange()
		}
		return Value{}, err
	}
	return hostIntValueOf(k.hostResult, v.num), nil
}

// evalKernelIntConvert is an integer conversion kernel's evaluation (int16_to_int32 …, a reCast node
// bound from a registration): the source's lane value, checked against the target class's range
// (22003, the host result type's own error over one), bound to the declared result.
func (e *rExpr) evalKernelIntConvert(v Value) (Value, error) {
	n := v.num
	if !e.result.InRange(n) {
		if e.kreg.hostResult != nil {
			return e.kreg.intResult(Value{}, overflowErr(e.result))
		}
		return Value{}, overflowErr(e.result)
	}
	if e.kreg.hostResult != nil {
		return e.kreg.intResult(IntValue(n), nil)
	}
	return IntValue(n), nil
}

// kregEqual reports whether two nodes' kernel bindings are the same registration (or both absent),
// so an index expression over one host function's kernel call never matches another's.
func kregEqual(a, b *kernelBinding) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.fn == b.fn
}

// The fact bits a HostFunction records as declared (HostFunction.declared), so a registration
// naming an engine kernel takes the kernel's value for each fact it leaves undeclared.
const (
	declVolatility uint8 = 1 << iota
	declTraps
	declPreservesEquality
	declStrict
	declCost
	declSizeCost
	declKeepsInputs
)

// volatilityName is a volatility as kernels.toml spells it, for a message.
func volatilityName(v Volatility) string {
	switch v {
	case VolatilityImmutable:
		return "immutable"
	case VolatilityStable:
		return "stable"
	}
	return "volatile"
}

// resolveEngineKernel checks host function f, which names an engine kernel, against the kernel's
// contract and facts and fills entry's facts from them (builtin-registration.md D2, D3, D12): an
// unknown kernel is 42883; an arity, argument or result type the contract does not admit, a fact
// declared other than the kernel's (weaker or stronger), or a declared cost is 22023. A fact left
// undeclared is the kernel's, so the registration's facts are always exactly the kernel's.
// argTypes and result are f's resolved types; a generic entry's family slots meet a contract slot
// when every member does (builtin-registration.md §7 step 6c item 3). While seeding, jed's own
// registrations (registerReservedFunctions) may name a kernel not offered to a host.
func resolveEngineKernel(f *HostFunction, entry *hostFuncEntry, seeding bool) error {
	k, ok := engineKernelNamed(f.engineKernel)
	if !ok {
		return newError(UndefinedFunction, fmt.Sprintf("host function %s: engine kernel \"%s\" does not exist", f.name, f.engineKernel))
	}
	if !k.host && !seeding {
		return k.notOffered("host function " + f.name)
	}
	fail := func(format string, args ...any) error {
		return newError(InvalidParameterValue, fmt.Sprintf("host function %s: engine kernel %s ", f.name, k.name)+fmt.Sprintf(format, args...))
	}
	if k.aggregate {
		return fail("is an aggregate kernel; an aggregate names it (NewEngineKernelAggregate)")
	}
	// A set-returning kernel backs a set-returning registration, and only it (PostgreSQL's
	// proretset is the function's).
	if k.setReturning != f.engineSet {
		if k.setReturning {
			return fail("returns a set; a set-returning function names it")
		}
		return fail("does not return a set")
	}
	if len(entry.argTypes) != len(k.args) {
		return fail("takes %d arguments, not %d", len(k.args), len(entry.argTypes))
	}
	slots := entry.signatureSlots()
	for i, sl := range slots {
		if sl.polymorphic() {
			// A polymorphic slot (jed's own registrations only, engineKernelSignature) meets the
			// contract slot of the same pseudo-type.
			if k.args[i].polymorphic != polymorphicSlotName(sl.kind) {
				return fail("does not accept %s as argument %d (it takes %s)", polymorphicSlotName(sl.kind), i+1, k.args[i].describe())
			}
			continue
		}
		if sl.ctype != nil {
			// A fixed container slot (jed's own registrations only: jsonb_set's text[] path) meets
			// the contract slot naming that type.
			if name := sl.name(); !slices.Contains(k.args[i].builtins, name) {
				return fail("does not accept %s as argument %d (it takes %s)", name, i+1, k.args[i].describe())
			}
			continue
		}
		for _, t := range slotSigTypes(sl) {
			if !k.args[i].admits(t) {
				return fail("does not accept %s as argument %d (it takes %s)", t.CanonicalName(), i+1, k.args[i].describe())
			}
		}
	}
	if f.setColumns != nil || len(k.columns) > 0 {
		// A TABLE registration's columns are the kernel's output columns, name for name and each
		// type meeting its column's slot.
		if len(f.setColumns) != len(k.columns) {
			return fail("returns %d columns, not %d", len(k.columns), len(f.setColumns))
		}
		for i, c := range f.setColumns {
			kc := k.columns[i]
			if c.Name != kc.name || !slices.Contains(kc.slot.builtins, c.Type) {
				return fail("does not return column %s %s (column %d is %s %s)", c.Name, c.Type, i+1, kc.name, kc.slot.describe())
			}
		}
	} else if entry.generic() && entry.rule.kind == resultPoly {
		if k.result.polymorphic != polymorphicSlotName(entry.rule.poly) {
			return fail("does not return %s (it returns %s)", polymorphicSlotName(entry.rule.poly), k.result.describe())
		}
	} else if entry.generic() && entry.rule.kind == resultFixed && entry.rule.fixed.ctype != nil {
		// A fixed container result (jed's own registrations only, engineKernelSignature) meets the
		// contract result naming that type.
		if name := entry.rule.fixed.name(); !slices.Contains(k.result.builtins, name) {
			return fail("does not return %s (it returns %s)", name, k.result.describe())
		}
	} else {
		for _, t := range resultSigTypes(entry, slots) {
			if !k.result.admits(t) {
				return fail("does not return %s (it returns %s)", t.CanonicalName(), k.result.describe())
			}
		}
	}
	if f.declared&(declCost|declSizeCost) != 0 {
		return fail("charges its own cost; a function naming it declares none")
	}
	mismatch := func(fact, kernel, declared string) error {
		return fail("has %s = %s; the registration declares %s = %s", fact, kernel, fact, declared)
	}
	if f.declared&declVolatility != 0 && f.volatility != k.volatility {
		return mismatch("volatility", volatilityName(k.volatility), volatilityName(f.volatility))
	}
	if f.declared&declTraps != 0 && f.traps != k.traps {
		return mismatch("traps", strconv.FormatBool(k.traps), strconv.FormatBool(f.traps))
	}
	if f.declared&declPreservesEquality != 0 && f.preservesEquality != k.preservesEquality {
		return mismatch("preserves_equality", strconv.FormatBool(k.preservesEquality), strconv.FormatBool(f.preservesEquality))
	}
	if f.declared&declStrict != 0 && f.strict != k.strict {
		return mismatch("strict", strconv.FormatBool(k.strict), strconv.FormatBool(f.strict))
	}
	if f.declared&declKeepsInputs != 0 && f.keepsInputs != k.keepsInputs {
		return mismatch("keeps_inputs", strconv.FormatBool(k.keepsInputs), strconv.FormatBool(f.keepsInputs))
	}
	entry.volatility, entry.traps, entry.preservesEquality, entry.strict = k.volatility, k.traps, k.preservesEquality, k.strict
	entry.keepsInputs = k.keepsInputs
	entry.cost, entry.perByte = k.cost, 0
	entry.ekernel = k
	return nil
}

// slotSigTypes is the types a concrete scalar or family slot admits: its one type, or every member
// of its family.
func slotSigTypes(sl hostSlot) []hostSigType {
	if sl.kind != slotFamily {
		return []hostSigType{sl.sig}
	}
	return familyMembers(sl.family)
}

// resultSigTypes is the result types a function naming an engine kernel may have over its slots: its
// fixed type, an argument's types (same_as_input), or a promoted family slot's members.
func resultSigTypes(entry *hostFuncEntry, slots []hostSlot) []hostSigType {
	if !entry.generic() {
		return []hostSigType{entry.result}
	}
	switch entry.rule.kind {
	case resultSameAs:
		return slotSigTypes(slots[entry.rule.arg])
	case resultPromoted:
		for _, sl := range slots {
			if sl.kind == slotFamily {
				return slotSigTypes(sl)
			}
		}
	}
	return []hostSigType{entry.rule.fixed.sig}
}

// kernelArgs is a kernel-bound node's arguments in call order: an operator node's operands, a
// unary node's operand, a function node's arguments.
func kernelArgs(e *rExpr) []*rExpr {
	switch {
	case e.lhs != nil:
		return []*rExpr{e.lhs, e.rhs}
	case e.operand != nil:
		return []*rExpr{e.operand}
	}
	return e.sargs
}
