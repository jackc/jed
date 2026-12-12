package jed

import (
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// TestMatcherShortcutsAgree holds that the host signature matcher's shortcuts (matcherShortcutsOff;
// resolveMatchedArgs holding a bare string literal unresolved until a candidate takes it) change no
// outcome: every call of a reserved scalar or set-returning function with a bare string or integer
// literal argument — each one- and two-argument combination of the expression cross-check's argument kinds
// with a literal among them, and each registration's argument tuple with one or two positions
// replaced by literals, positionally and in named notation — resolves to the same node, type,
// parameter types, statement flags, coercion cost and error with the shortcuts as without, in the
// default environment and with host types reaching the built-in types through implicit casts. Each
// constant FROM-clause call is also run through two databases, comparing its EXPLAIN, rows, column
// types and cost. It flips matcherShortcutsOff, so it is not parallel.
func TestMatcherShortcutsAgree(t *testing.T) {
	t.Run("default", func(t *testing.T) { matcherShortcutsAgreeIn(t, NewEnvironment, nil) })
	t.Run("host types", func(t *testing.T) {
		matcherShortcutsAgreeIn(t, func() *Environment { return operatorSlotEnv(t) }, [][2]string{{"c_amt", "amt"}, {"c_dual", "dual"}, {"c_twin", "twin"}})
	})
}

// shortcutLiterals are the bare literal argument kinds a matcher shortcut reads.
var shortcutLiterals = []string{
	"'1'", "'abc'", "'2024-01-02'", "'{1}'", "'{a,b}'", "'[1,5)'", "'$.a'", "'{\"a\": 1}'", "'[1, \"x\", null]'",
	"'sad'", "'g'", "'(.)'", "'epoch'", "''", "2", "0", "70000", "5000000000",
}

// shortcutPairLiterals are the literals placed two at a time into a registration's argument tuple.
var shortcutPairLiterals = []string{"'1'", "'abc'", "'{a}'", "'{\"a\": 1}'", "'$.a'", "2", "5000000000"}

func matcherShortcutsAgreeIn(t *testing.T, newEnv func() *Environment, hostCols [][2]string) {
	all := append(slices.Clone(crossCheckColumns), hostCols...)
	cols := make([]string, len(all))
	for i, col := range all {
		cols[i] = col[0] + " " + col[1]
	}
	setup := []string{
		"CREATE TYPE mood AS ENUM ('sad', 'ok')",
		"CREATE TABLE t (id i64 PRIMARY KEY, " + strings.Join(cols, ", ") + ")",
		`INSERT INTO t (id, c_i64, c_text, c_json, c_jsonb, c_jp, c_tarr, c_bool) VALUES (1, 2, 'a1b22c', '{"k": [1, 2]}', '{"b": [1, {"c": 2}], "a": "x"}', '$.b[*]', '{a,b}', true)`,
	}
	open := func() *Session {
		sess := mustSession(memDBIn(newEnv()), SessionOptions{})
		for _, sql := range setup {
			if _, err := queryOutcome(sess, sql, nil); err != nil {
				t.Fatal(sql, err)
			}
		}
		return sess
	}
	sess, offSess, onSess := open(), open(), open()
	tbl, ok := sess.engine.table("t")
	if !ok {
		t.Fatal("no table t")
	}
	kinds := make([]string, 0, len(all)+len(crossCheckOthers)+len(srfCrossCheckOthers))
	for _, col := range all {
		kinds = append(kinds, col[0])
	}
	kinds = append(append(kinds, crossCheckOthers...), srfCrossCheckOthers...)
	slices.Sort(kinds)
	kinds = slices.Compact(kinds)
	famArg := map[string]string{
		"integer": "c_i64", "decimal": "c_dec", "float": "c_f64", "boolean": "c_bool", "text": "c_text",
		"bpchar": "c_bpchar", "bytea": "c_bytea", "uuid": "c_uuid", "timestamp": "c_ts", "timestamptz": "c_tstz",
		"date": "c_date", "time": "c_time", "interval": "c_iv", "json": "c_json", "jsonb": "c_jsonb",
		"jsonpath": "c_jp", "anyarray": "c_iarr", "anycompatiblearray": "c_iarr", "anyelement": "c_i64",
		"anycompatible": "c_i64", "anyrange": "c_i4r", "anyenum": "c_mood", "any": "c_i64", "text[]": "c_tarr",
	}
	tier := builtinTier()
	calls, ran, mismatches := 0, 0, 0
	report := func(call, diff string) {
		mismatches++
		if mismatches <= 10 || os.Getenv("JED_HOOK_CROSSCHECK_ALL") != "" {
			t.Errorf("%s: %s", call, diff)
		}
	}
	for _, set := range []bool{false, true} {
		fns := tier.scalarFns()
		if set {
			fns = tier.setFns()
		}
		for _, name := range slices.Sorted(maps.Keys(fns.named)) {
			for _, call := range shortcutCalls(name, fns, kinds, famArg) {
				expr, err := parseExpression(call)
				if err != nil || expr.Kind != exprFuncCall {
					continue
				}
				calls++
				if !set {
					if diff := shortcutScalarDiff(sess, tbl, expr); diff != "" {
						report(call, diff)
					}
					continue
				}
				fc := expr.FuncCall
				if diff := shortcutSetDiff(sess, tbl, name, fc); diff != "" {
					report(call, diff)
				}
				if strings.Contains(call, "$") {
					continue
				}
				// The call run: its EXPLAIN, rows, column types and cost, lateral to t's one row.
				ran++
				for _, sql := range []string{"SELECT * FROM t, " + call + " AS f", "EXPLAIN SELECT * FROM t, " + call + " AS f"} {
					a, b := runShortcutSQL(offSess, true, sql), runShortcutSQL(onSess, false, sql)
					if a != b {
						report(sql, fmt.Sprintf("without %s\nwith %s", a, b))
					}
				}
			}
		}
	}
	if mismatches > 0 {
		t.Errorf("%d differences over %d resolutions and %d runs", mismatches, calls, ran)
	}
	t.Logf("%d resolutions and %d runs cross-checked", calls, ran)
}

// shortcutCalls are the calls of name (registrations fns) the shortcut cross-check resolves: those
// with a bare string or integer literal argument.
func shortcutCalls(name string, fns *reservedFuncs, kinds []string, famArg map[string]string) []string {
	literal := func(k string) bool { return strings.HasPrefix(k, "'") || strings.Trim(k, "0123456789") == "" }
	var combos [][]string
	for n := 1; n <= 2; n++ {
		for _, c := range product(kinds, n) {
			if slices.ContainsFunc(c, literal) {
				combos = append(combos, c)
			}
		}
	}
	var paramNames []string
	for _, id := range fns.named[name] {
		e := &fns.entries[id]
		if e.paramNames != nil {
			paramNames = e.paramNames
		}
		row := make([]string, len(e.argTypes))
		for i, f := range entryFamilies(e) {
			row[i] = famArg[f]
			if row[i] == "" {
				row[i] = "c_text"
			}
		}
		for p := range row {
			for _, k := range shortcutLiterals {
				cp := slices.Clone(row)
				cp[p] = k
				combos = append(combos, cp)
				if len(e.defaults) > 0 && p < len(row)-len(e.defaults) {
					// The call omitting the defaulted trailing arguments.
					combos = append(combos, cp[:len(row)-len(e.defaults)])
				}
			}
			for q := p + 1; q < len(row); q++ {
				for _, k := range shortcutPairLiterals {
					for _, l := range shortcutPairLiterals {
						cp := slices.Clone(row)
						cp[p], cp[q] = k, l
						combos = append(combos, cp)
					}
				}
			}
		}
		for _, k := range shortcutPairLiterals {
			cp := slices.Clone(row)
			for p := range cp {
				cp[p] = k
			}
			combos = append(combos, cp)
		}
	}
	seen := map[string]bool{}
	var out []string
	add := func(call string) {
		if !seen[call] {
			seen[call] = true
			out = append(out, call)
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
		add(name + "(" + strings.Join(args, ", ") + ")")
		if len(args) == 0 {
			continue
		}
		kw := slices.Clone(args)
		kw[len(kw)-1] = "VARIADIC " + kw[len(kw)-1]
		add(name + "(" + strings.Join(kw, ", ") + ")")
		if paramNames != nil {
			// Named notation: every argument named, and the last one named after positional ones.
			named := make([]string, len(args))
			for i, a := range args {
				if i < len(paramNames) && paramNames[i] != "" {
					named[i] = paramNames[i] + " => " + a
				} else {
					named[i] = "extra => " + a
				}
			}
			add(name + "(" + strings.Join(named, ", ") + ")")
			mixed := slices.Clone(args)
			mixed[len(mixed)-1] = named[len(named)-1]
			add(name + "(" + strings.Join(mixed, ", ") + ")")
		}
	}
	return out
}

// shortcutResult is one resolution of a call, with or without the matcher's shortcuts.
type shortcutResult struct {
	node          *rExpr
	ty            resolvedType
	table         *catTable
	plan          *srfPlan
	types         []*colType
	nonimmutable  bool
	attemptUnsafe bool
	uncacheable   bool
	operatorCost  int
	err           string
}

// withShortcuts runs f with the matcher's shortcuts on (off false) or off.
func withShortcuts(off bool, f func()) {
	was := matcherShortcutsOff
	matcherShortcutsOff = off
	defer func() { matcherShortcutsOff = was }()
	f()
}

// shortcutScalarDiff resolves the expression call over tbl's columns with and without the matcher's
// shortcuts and describes how they differ ("" when they agree).
func shortcutScalarDiff(sess *Session, tbl *catTable, expr exprNode) string {
	run := func(off bool) (r shortcutResult) {
		withShortcuts(off, func() {
			params := sess.engine.newParamTypes()
			node, ty, err := resolve(singleScope(sess.engine, tbl), expr, nil, &aggCtx{}, params)
			r = shortcutResult{
				node: node, ty: ty, types: params.types, nonimmutable: params.nonimmutable,
				attemptUnsafe: params.attemptUnsafe, uncacheable: params.uncacheable, operatorCost: params.operatorCost,
			}
			if err != nil {
				r = shortcutResult{err: errString(err)}
			}
		})
		return r
	}
	return shortcutDiff(run(true), run(false))
}

// shortcutSetDiff resolves the FROM-clause call fc of name, correlated to tbl's columns, with and
// without the matcher's shortcuts and describes how they differ ("" when they agree).
func shortcutSetDiff(sess *Session, tbl *catTable, name string, fc *funcCallExpr) string {
	run := func(off bool) (r shortcutResult) {
		withShortcuts(off, func() {
			params := sess.engine.newParamTypes()
			table, plan, err := sess.engine.resolveSRF(name, 0, fc.Args, fc.ArgNames, nil, nil, singleScope(sess.engine, tbl), nil, params)
			r = shortcutResult{
				table: table, plan: plan, types: params.types, nonimmutable: params.nonimmutable,
				attemptUnsafe: params.attemptUnsafe, uncacheable: params.uncacheable, operatorCost: params.operatorCost,
			}
			if err != nil {
				r = shortcutResult{err: errString(err)}
			}
		})
		return r
	}
	return shortcutDiff(run(true), run(false))
}

// shortcutDiff describes how a resolution without the shortcuts (a) and with them (b) differ.
func shortcutDiff(a, b shortcutResult) string {
	switch {
	case a.err != b.err:
		return fmt.Sprintf("error %q, with shortcuts %q", a.err, b.err)
	case !reflect.DeepEqual(a.ty, b.ty):
		return fmt.Sprintf("type %s, with shortcuts %s", rtName(a.ty), rtName(b.ty))
	case !reflect.DeepEqual(a.types, b.types):
		return fmt.Sprintf("parameter types %s, with shortcuts %s", colTypesString(a.types), colTypesString(b.types))
	case a.nonimmutable != b.nonimmutable || a.attemptUnsafe != b.attemptUnsafe || a.uncacheable != b.uncacheable:
		return fmt.Sprintf("flags %v/%v/%v, with shortcuts %v/%v/%v", a.nonimmutable, a.attemptUnsafe, a.uncacheable, b.nonimmutable, b.attemptUnsafe, b.uncacheable)
	case a.operatorCost != b.operatorCost:
		return fmt.Sprintf("coercion cost %d, with shortcuts %d", a.operatorCost, b.operatorCost)
	case !reflect.DeepEqual(a.node, b.node):
		return fmt.Sprintf("node %s, with shortcuts %s", nodeString(a.node), nodeString(b.node))
	case !reflect.DeepEqual(a.table, b.table):
		return fmt.Sprintf("relation %+v, with shortcuts %+v", a.table, b.table)
	case !reflect.DeepEqual(a.plan, b.plan):
		return fmt.Sprintf("plan %s, with shortcuts %s", srfPlanString(a.plan), srfPlanString(b.plan))
	}
	return ""
}

// runShortcutSQL runs sql on sess with the matcher's shortcuts off (or on) and renders its outcome.
func runShortcutSQL(sess *Session, off bool, sql string) (out string) {
	withShortcuts(off, func() {
		o, err := queryOutcome(sess, sql, nil)
		if err != nil {
			out = "error " + errString(err)
			return
		}
		out = fmt.Sprintf("%v %v %v cost=%d", o.ColumnNames, o.ColumnTypes, o.Rows, o.Cost)
	})
	return out
}
