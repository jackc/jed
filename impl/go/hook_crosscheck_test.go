package jed

import (
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The resolver hook cross-check of builtin-registration.md §7 step 6c item 4: before a class A hook
// retires, every call of its names — over every argument kind at each position (a column of each
// type, a bare NULL, an untyped $N, bare string literals, numeric constants), every one- and
// two-argument combination and each row's argument tuple varied position by position — resolves to
// the same node, type, parameter types, statement flags and error through the hook as through the
// registrations of the names' rows (the hook bypassed). It flips hookCrossCheck, so it is not
// parallel.

// hookCrossCheckCase is one hook's names under cross-check, the arities to call them at, and the
// differences taken (each a PostgreSQL outcome no corpus record pins), keyed by a class name.
type hookCrossCheckCase struct {
	names   []string
	arities []int
	// taken classifies a difference as a decided one (its class), or "" when it is not.
	taken func(call string, hook, matcher crossCheckResult) string
}

// crossCheckHook resolves every call of c's names through the hook and through the bypass, in the
// default environment and with host types reaching the built-in types through implicit casts, and
// reports the differences no taken class covers.
func crossCheckHook(t *testing.T, c hookCrossCheckCase) {
	t.Run("default", func(t *testing.T) { crossCheckHookIn(t, c, NewEnvironment(), nil) })
	t.Run("host types", func(t *testing.T) {
		crossCheckHookIn(t, c, operatorSlotEnv(t), [][2]string{{"c_amt", "amt"}, {"c_dual", "dual"}, {"c_twin", "twin"}})
	})
}

// crossCheckColumns are the columns of the cross-check's table, by type.
var crossCheckColumns = [][2]string{
	{"c_i16", "i16"},
	{"c_i32", "i32"},
	{"c_i64", "i64"},
	{"c_dec", "decimal"},
	{"c_f32", "f32"},
	{"c_f64", "f64"},
	{"c_bool", "boolean"},
	{"c_text", "text"},
	{"c_bpchar", "char(3)"},
	{"c_bytea", "bytea"},
	{"c_uuid", "uuid"},
	{"c_ts", "timestamp"},
	{"c_tstz", "timestamptz"},
	{"c_date", "date"},
	{"c_time", "time"},
	{"c_iv", "interval"},
	{"c_json", "json"},
	{"c_jsonb", "jsonb"},
	{"c_iarr", "i64[]"},
	{"c_i16arr", "i16[]"},
	{"c_tarr", "text[]"},
	{"c_farr", "f64[]"},
	{"c_mood", "mood"},
	{"c_moodarr", "mood[]"},
	{"c_i4r", "int4range"},
	{"c_tsr", "tsrange"},
	{"c_jp", "jsonpath"},
}

// crossCheckOthers are the argument kinds that are not columns.
var crossCheckOthers = []string{
	"NULL", "$", "'1'", "'abc'", "'2024-01-02'", "'{1}'", "'[1,5)'", "'$.a'", "'{\"a\": 1}'", "2", "70000",
	"5000000000", "2.5", "CAST(NULL AS text)", "ARRAY[1, 2]", "ARRAY['a']", "CAST(NULL AS i64[])",
	"'sad'", "true",
}

func crossCheckHookIn(t *testing.T, c hookCrossCheckCase, env *Environment, hostCols [][2]string) {
	sess := mustSession(memDBIn(env), SessionOptions{})
	all := append(slices.Clone(crossCheckColumns), hostCols...)
	cols := make([]string, len(all))
	for i, col := range all {
		cols[i] = col[0] + " " + col[1]
	}
	for _, sql := range []string{
		"CREATE TYPE mood AS ENUM ('sad', 'ok')",
		"CREATE TABLE t (id i64 PRIMARY KEY, " + strings.Join(cols, ", ") + ")",
	} {
		if _, err := queryOutcome(sess, sql, nil); err != nil {
			t.Fatal(sql, err)
		}
	}
	tbl, ok := sess.engine.table("t")
	if !ok {
		t.Fatal("no table t")
	}
	kinds := make([]string, 0, len(all)+len(crossCheckOthers))
	for _, col := range all {
		kinds = append(kinds, col[0])
	}
	kinds = append(kinds, crossCheckOthers...)
	famArg := map[string]string{
		"integer": "c_i64", "decimal": "c_dec", "float": "c_f64", "boolean": "c_bool", "text": "c_text",
		"bpchar": "c_bpchar", "bytea": "c_bytea", "uuid": "c_uuid", "timestamp": "c_ts", "timestamptz": "c_tstz",
		"date": "c_date", "time": "c_time", "interval": "c_iv", "json": "c_json", "jsonb": "c_jsonb",
		"jsonpath": "c_jp", "anyarray": "c_iarr", "anycompatiblearray": "c_iarr", "anyelement": "c_i64",
		"anycompatible": "c_i64", "anyrange": "c_i4r", "anyenum": "c_mood", "any": "c_i64", "text[]": "c_tarr",
	}
	tier := builtinTier()
	calls, mismatches := 0, 0
	taken := map[string]int{}
	classes := map[string]int{}
	seen := map[string]bool{}
	for _, name := range c.names {
		rowsByArity := map[int][][]string{}
		for _, o := range tier.functionRows(name) {
			row := make([]string, len(o.ArgFamilies))
			for i, f := range o.ArgFamilies {
				row[i] = famArg[f]
			}
			rowsByArity[len(row)] = append(rowsByArity[len(row)], row)
		}
		for _, n := range c.arities {
			var combos [][]string
			if n <= 2 {
				combos = product(kinds, n)
			}
			for _, row := range rowsByArity[n] {
				combos = append(combos, row)
				for p := 0; p < n; p++ {
					for _, k := range kinds {
						cp := slices.Clone(row)
						cp[p] = k
						combos = append(combos, cp)
					}
				}
			}
			for _, combo := range combos {
				args := make([]string, len(combo))
				param := 0
				for i, a := range combo {
					if a == "$" {
						param++
						a = fmt.Sprintf("$%d", param)
					}
					args[i] = a
				}
				variants := []string{name + "(" + strings.Join(args, ", ") + ")"}
				if tier.isVariadicFunc(name) && len(args) > 0 {
					// The VARIADIC keyword on the last argument.
					kw := slices.Clone(args)
					kw[len(kw)-1] = "VARIADIC " + kw[len(kw)-1]
					variants = append(variants, name+"("+strings.Join(kw, ", ")+")")
				}
				for _, call := range variants {
					if seen[call] {
						continue
					}
					seen[call] = true
					calls++
					hook, matcher, diff := crossCheckHookCall(sess, tbl, name, call)
					if diff == "" {
						continue
					}
					if class := c.taken(call, hook, matcher); class != "" {
						taken[class]++
						continue
					}
					mismatches++
					cls := diffClass(hook, matcher)
					classes[cls]++
					if classes[cls] <= 3 || os.Getenv("JED_HOOK_CROSSCHECK_ALL") != "" {
						t.Errorf("[%s] %s: %s", cls, call, diff)
					}
				}
			}
		}
	}
	if mismatches > 0 {
		t.Errorf("%d of %d calls differ, by class %v", mismatches, calls, classes)
	}
	t.Logf("%d calls cross-checked; taken differences %v", calls, taken)
}

// product is every n-tuple of kinds.
func product(kinds []string, n int) [][]string {
	out := [][]string{nil}
	for i := 0; i < n; i++ {
		var next [][]string
		for _, p := range out {
			for _, k := range kinds {
				next = append(next, append(slices.Clone(p), k))
			}
		}
		out = next
	}
	return out
}

// crossCheckResult is one path's resolution of a call.
type crossCheckResult struct {
	node          *rExpr
	ty            resolvedType
	types         []*colType
	nonimmutable  bool
	attemptUnsafe bool
	uncacheable   bool
	err           string
}

// crossCheckHookCall resolves call over tbl's columns through name's hook and through its rows'
// registrations, and describes how they differ ("" when they agree).
func crossCheckHookCall(sess *Session, tbl *catTable, name, call string) (crossCheckResult, crossCheckResult, string) {
	expr, err := parseExpression(call)
	if err != nil {
		return crossCheckResult{}, crossCheckResult{}, ""
	}
	run := func(bypass bool) crossCheckResult {
		was, wasMap := hookCrossCheck, hookBypass
		hookCrossCheck, hookBypass = bypass, map[string]bool{name: true}
		defer func() { hookCrossCheck, hookBypass = was, wasMap }()
		params := sess.engine.newParamTypes()
		node, ty, err := resolve(singleScope(sess.engine, tbl), expr, nil, &aggCtx{}, params)
		r := crossCheckResult{node: node, ty: ty, types: params.types, nonimmutable: params.nonimmutable, attemptUnsafe: params.attemptUnsafe, uncacheable: params.uncacheable}
		if err != nil {
			r = crossCheckResult{err: err.Error()}
			if ee, ok := err.(*EngineError); ok {
				r.err = ee.Code() + " " + ee.Error()
			}
		}
		return r
	}
	a, b := run(false), run(true)
	switch {
	case a.err != b.err:
		return a, b, fmt.Sprintf("error %q, matcher %q", a.err, b.err)
	case !reflect.DeepEqual(a.ty, b.ty):
		return a, b, fmt.Sprintf("type %s, matcher %s", rtName(a.ty), rtName(b.ty))
	case !reflect.DeepEqual(a.types, b.types):
		return a, b, fmt.Sprintf("parameter types %s, matcher %s", colTypesString(a.types), colTypesString(b.types))
	case a.nonimmutable != b.nonimmutable || a.attemptUnsafe != b.attemptUnsafe || a.uncacheable != b.uncacheable:
		return a, b, fmt.Sprintf("flags %v/%v/%v, matcher %v/%v/%v", a.nonimmutable, a.attemptUnsafe, a.uncacheable, b.nonimmutable, b.attemptUnsafe, b.uncacheable)
	case !reflect.DeepEqual(a.node, b.node):
		return a, b, fmt.Sprintf("node %s, matcher %s", nodeString(a.node), nodeString(b.node))
	}
	return a, b, ""
}

// colTypesString spells a statement's parameter types for a difference's report.
func colTypesString(ts []*colType) string {
	parts := make([]string, len(ts))
	for i, t := range ts {
		if t == nil {
			parts[i] = "untyped"
		} else {
			parts[i] = fmt.Sprintf("%+v", *t)
		}
	}
	return "[" + strings.Join(parts, " ") + "]"
}

// noneTaken takes no difference.
func noneTaken(string, crossCheckResult, crossCheckResult) string { return "" }

// TestHookCrossCheck cross-checks the hooked names JED_HOOK_CROSSCHECK lists (comma-separated, each
// with rows registered for its core) at one to four arguments, reporting every difference by class;
// without it the test is skipped. It is the tool a hook's retirement is checked with, run before
// the hook is deleted.
func TestHookCrossCheck(t *testing.T) {
	names := os.Getenv("JED_HOOK_CROSSCHECK")
	if names == "" {
		t.Skip("JED_HOOK_CROSSCHECK names no hooked function")
	}
	crossCheckHook(t, hookCrossCheckCase{names: strings.Split(names, ","), arities: []int{1, 2, 3, 4, 5, 6, 7}, taken: noneTaken})
}

// diffClass names the kind of a difference between the hook's and the matcher's resolution: the
// error codes, the types, or the part that differs.
func diffClass(a, b crossCheckResult) string {
	code := func(r crossCheckResult) string {
		if r.err == "" {
			return rtName(r.ty)
		}
		return r.err[:5]
	}
	switch {
	case a.err != b.err || !reflect.DeepEqual(a.ty, b.ty):
		return code(a) + "->" + code(b)
	case !reflect.DeepEqual(a.types, b.types):
		return "params"
	case a.nonimmutable != b.nonimmutable || a.attemptUnsafe != b.attemptUnsafe || a.uncacheable != b.uncacheable:
		return "flags"
	}
	return "node"
}

// nodeString is a compact rendering of a resolved node for a cross-check message.
func nodeString(n *rExpr) string {
	if n == nil {
		return "<nil>"
	}
	s := fmt.Sprintf("{kind:%d sf:%d af:%d res:%v imm:%v ce:%v", n.kind, n.sfunc, n.afunc, n.result, n.immutableCall, n.castElem != nil)
	for _, a := range n.sargs {
		s += " " + nodeString(a)
	}
	if n.operand != nil {
		s += " op:" + nodeString(n.operand)
	}
	if n.lhs != nil {
		s += " l:" + nodeString(n.lhs) + " r:" + nodeString(n.rhs)
	}
	return s + "}"
}
