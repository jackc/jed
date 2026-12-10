package jed

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// TestReservedFunctionCrossCheck is the every-row cross-check of builtin-registration.md §7 step 6c
// item 3: a scalar call of every reserved function's name, over every argument type tuple of its
// rows and, position by position, every kind of argument (a column of each type, a bare NULL, an
// untyped $N, bare string literals, numeric constants), resolves to the same node, type, parameter
// types, statement flags and error through the host signature matcher over the reserved
// registrations as through the catalog path. It flips the package's catalogFunctionPath, so it is not
// parallel (a parallel test runs only after the sequential ones finish).
func TestReservedFunctionCrossCheck(t *testing.T) {
	t.Run("default", func(t *testing.T) { crossCheckReserved(t, NewEnvironment(), nil) })
	// Host types reaching the built-in slots through implicit casts (operatorSlotEnv): amt with one to
	// i64, dual with ones to i64 and text, twin with ones to i32 and i64.
	t.Run("host types", func(t *testing.T) {
		crossCheckReserved(t, operatorSlotEnv(t), [][2]string{{"c_amt", "amt"}, {"c_dual", "dual"}, {"c_twin", "twin"}})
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
	{"c_tarr", "text[]"},
	{"c_mood", "mood"},
}

// crossCheckOthers are the argument kinds that are not columns.
var crossCheckOthers = []string{"NULL", "$", "'1'", "'abc'", "'2024-01-02'", "'{1}'", "2", "70000", "5000000000", "2.5", "CAST(NULL AS text)"}

func crossCheckReserved(t *testing.T, env *Environment, hostCols [][2]string) {
	sess := mustSession(memDBIn(env), SessionOptions{})
	all := append(slices.Clone(crossCheckColumns), hostCols...)
	cols := make([]string, len(all))
	for i, c := range all {
		cols[i] = c[0] + " " + c[1]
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
	for _, c := range all {
		kinds = append(kinds, c[0])
	}
	kinds = append(kinds, crossCheckOthers...)
	// A column of each family's first member, standing for a row's argument at that position.
	famArg := map[string]string{
		"integer": "c_i64", "decimal": "c_dec", "float": "c_f64", "boolean": "c_bool", "text": "c_text",
		"bpchar": "c_bpchar", "bytea": "c_bytea", "uuid": "c_uuid", "timestamp": "c_ts", "timestamptz": "c_tstz",
		"date": "c_date", "time": "c_time", "interval": "c_iv", "json": "c_json", "jsonb": "c_jsonb",
	}
	tier := builtinTier()
	var names []string
	_, named := tier.scalarRegistrations()
	for name := range named {
		if tier.scalarHook(name) == hookNone {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	calls := 0
	mismatches := 0
	for _, name := range names {
		arities := map[int][][]string{}
		for _, o := range tier.functionRows(name) {
			row := make([]string, len(o.ArgFamilies))
			for i, f := range o.ArgFamilies {
				row[i] = famArg[f]
			}
			arities[len(row)] = append(arities[len(row)], row)
		}
		seen := map[string]bool{}
		for n, rows := range arities {
			var combos [][]string
			if n <= 2 {
				combos = product(kinds, n)
			}
			for _, row := range rows {
				combos = append(combos, row)
				for p := 0; p < n; p++ {
					for _, k := range kinds {
						c := slices.Clone(row)
						c[p] = k
						combos = append(combos, c)
					}
				}
			}
			for _, c := range combos {
				args := make([]string, len(c))
				param := 0
				for i, a := range c {
					if a == "$" {
						param++
						a = fmt.Sprintf("$%d", param)
					}
					args[i] = a
				}
				call := name + "(" + strings.Join(args, ", ") + ")"
				if seen[call] {
					continue
				}
				seen[call] = true
				calls++
				if diff := crossCheckCall(sess, tbl, call); diff != "" {
					mismatches++
					if mismatches <= 40 {
						t.Errorf("%s: %s", call, diff)
					}
				}
			}
		}
	}
	if mismatches > 0 {
		t.Errorf("%d of %d calls differ", mismatches, calls)
	}
	t.Logf("%d calls cross-checked", calls)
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

// crossCheckCall resolves call over t's columns by the catalog path and by the matcher, and describes
// how they differ ("" when they agree).
func crossCheckCall(sess *Session, tbl *catTable, call string) string {
	expr, err := parseExpression(call)
	if err != nil {
		return "" // a name with its own call syntax (position, substring, …): not a plain call
	}
	run := func(catalog bool) crossCheckResult {
		was := catalogFunctionPath
		catalogFunctionPath = catalog
		defer func() { catalogFunctionPath = was }()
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
	a, b := run(true), run(false)
	switch {
	case strings.HasPrefix(a.err, "42883 ") && strings.HasPrefix(b.err, "42725 ") && strings.Contains(call, "c_twin"):
		// The one deliberate difference: a row whose kernels name exact types (abs, to_char over
		// the integers) is one registration per type, as PostgreSQL has abs(int2), abs(int4) and
		// abs(int8); an argument with implicit casts to two of those types is then ambiguous (42725,
		// PostgreSQL's outcome) where the one catalog row found no conversion (42883).
		return ""
	case a.err != b.err:
		return fmt.Sprintf("error %q, matcher %q", a.err, b.err)
	case !reflect.DeepEqual(a.ty, b.ty):
		return fmt.Sprintf("type %s, matcher %s", rtName(a.ty), rtName(b.ty))
	case !reflect.DeepEqual(a.types, b.types):
		return fmt.Sprintf("parameter types %v, matcher %v", a.types, b.types)
	case a.nonimmutable != b.nonimmutable || a.attemptUnsafe != b.attemptUnsafe || a.uncacheable != b.uncacheable:
		return fmt.Sprintf("flags %v/%v/%v, matcher %v/%v/%v", a.nonimmutable, a.attemptUnsafe, a.uncacheable, b.nonimmutable, b.attemptUnsafe, b.uncacheable)
	case !reflect.DeepEqual(a.node, b.node):
		return fmt.Sprintf("node %#v, matcher %#v", *a.node, *b.node)
	}
	return ""
}
