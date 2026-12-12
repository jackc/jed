package jed

import (
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The FROM resolver hooks' cross-check (builtin-registration.md §7 step 6c item 4): before a FROM hook
// retires, every FROM-clause call of its names — the argument kinds of the expression cross-check at
// each position (crossCheckColumns as correlated references, crossCheckOthers, a few document and
// pattern literals), every one- and two-argument combination, each [[set_returning]] row's tuple
// varied position by position, and named notation — resolves through the hook and through its rows'
// set-returning registrations (the hook bypassed) to the same relation (column names, types and
// collations), row source (producer, argument nodes), parameter types, statement flags and
// error, with and without a table alias and a column-definition list. Each constant call is
// then also run, through two databases, comparing its EXPLAIN, rows, column types and cost. It flips
// hookCrossCheck, so it is not parallel. The coercion cost a coercion pass records is not compared:
// only an operator ranking reads it, and a FROM-clause call is in none.

// srfCrossCheckOthers are the argument kinds beyond crossCheckOthers a set-returning function reads.
var srfCrossCheckOthers = []string{"'[1, \"x\", null]'", "'{\"b\": [1, 2], \"a\": null}'", "'g'", "'i'", "'(.)'", "'$.b[*]'", "'{\"x\": 1}'"}

// srfCrossCheckResult is one path's resolution of a FROM-clause call.
type srfCrossCheckResult struct {
	table         *catTable
	plan          *srfPlan
	types         []*colType
	nonimmutable  bool
	attemptUnsafe bool
	uncacheable   bool
	err           string
}

// TestHookSetCrossCheck cross-checks the set-returning names JED_HOOK_CROSSCHECK lists (those with
// a FROM hook and [[set_returning]] rows registered for their core); without one the test is skipped.
func TestHookSetCrossCheck(t *testing.T) {
	var names []string
	tier := builtinTier()
	for _, n := range strings.Split(os.Getenv("JED_HOOK_CROSSCHECK"), ",") {
		if n != "" && tier.hasSetRegistrations(n) && tier.setHook(n) != hookNone {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		t.Skip("JED_HOOK_CROSSCHECK names no hooked set-returning function with registrations")
	}
	t.Run("default", func(t *testing.T) { crossCheckSetHookIn(t, names, NewEnvironment, nil) })
	t.Run("host types", func(t *testing.T) {
		crossCheckSetHookIn(t, names, func() *Environment { return operatorSlotEnv(t) }, [][2]string{{"c_amt", "amt"}, {"c_dual", "dual"}, {"c_twin", "twin"}})
	})
}

func crossCheckSetHookIn(t *testing.T, names []string, newEnv func() *Environment, hostCols [][2]string) {
	all := append(slices.Clone(crossCheckColumns), hostCols...)
	cols := make([]string, len(all))
	for i, col := range all {
		cols[i] = col[0] + " " + col[1]
	}
	setup := []string{
		"CREATE TYPE mood AS ENUM ('sad', 'ok')",
		"CREATE TABLE t (id i64 PRIMARY KEY, " + strings.Join(cols, ", ") + ")",
		`INSERT INTO t (id, c_i64, c_text, c_json, c_jsonb, c_jp, c_tarr, c_bool) VALUES (1, 2, 'a1b22c', '{"k": [1, 2], "k": "v"}', '{"b": [1, {"c": 2}], "a": "x"}', '$.b[*]', '{a,b}', true)`,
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
	sess, hookSess, regSess := open(), open(), open()
	tbl, ok := sess.engine.table("t")
	if !ok {
		t.Fatal("no table t")
	}
	kinds := make([]string, 0, len(all)+len(crossCheckOthers)+len(srfCrossCheckOthers))
	for _, col := range all {
		kinds = append(kinds, col[0])
	}
	kinds = append(append(kinds, crossCheckOthers...), srfCrossCheckOthers...)
	famArg := map[string]string{
		"text": "c_text", "json": "c_json", "jsonb": "c_jsonb", "jsonpath": "c_jp", "boolean": "c_bool",
	}
	tier := builtinTier()
	calls, ran, mismatches := 0, 0, 0
	classes := map[string]int{}
	taken := map[string]int{}
	seen := map[string]bool{}
	report := func(cls, call, diff string) {
		mismatches++
		classes[cls]++
		if classes[cls] <= 3 || os.Getenv("JED_HOOK_CROSSCHECK_ALL") != "" {
			t.Errorf("[%s] %s: %s", cls, call, diff)
		}
	}
	// takenCall is the taken class of a call's difference without an alias or column-definition list,
	// which its runs then show too.
	takenCall := map[string]string{}
	for _, name := range names {
		var calls0 []string
		rowsByArity := map[int][][]string{}
		var paramNames []string
		for _, id := range tier.setFns().named[name] {
			if pn := tier.setFns().entries[id].paramNames; pn != nil {
				paramNames = pn
			}
		}
		for _, o := range tier.setReturningRows(name) {
			row := make([]string, len(o.ArgFamilies))
			for i, f := range o.ArgFamilies {
				row[i] = famArg[f]
			}
			rowsByArity[len(row)] = append(rowsByArity[len(row)], row)
		}
		for n := 0; n <= 5; n++ {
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
						if p < 2 && n > 2 {
							// The call omitting the defaulted trailing arguments.
							combos = append(combos, cp[:2])
						}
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
				calls0 = append(calls0, name+"("+strings.Join(args, ", ")+")")
				if paramNames != nil && len(args) > 0 {
					// Named notation: every argument named, and the last one named after positional ones.
					named := make([]string, len(args))
					for i, a := range args {
						if i < len(paramNames) {
							named[i] = paramNames[i] + " => " + a
						} else {
							named[i] = "extra => " + a
						}
					}
					calls0 = append(calls0, name+"("+strings.Join(named, ", ")+")")
					mixed := slices.Clone(args)
					mixed[len(mixed)-1] = named[len(named)-1]
					calls0 = append(calls0, name+"("+strings.Join(mixed, ", ")+")")
				}
			}
		}
		calls0 = append(calls0, name+"(*)")
		for _, call := range calls0 {
			if seen[call] {
				continue
			}
			seen[call] = true
			expr, err := parseExpression(call)
			if err != nil || expr.Kind != exprFuncCall {
				continue
			}
			fc := expr.FuncCall
			alias := "a"
			for _, shape := range []struct {
				alias *string
				defs  []typeFieldDef
			}{{nil, nil}, {&alias, nil}, {&alias, []typeFieldDef{{Name: "x", TypeName: "text"}}}} {
				calls++
				hook, reg := crossCheckSetCall(sess, tbl, name, fc, shape.alias, shape.defs)
				diff := srfDiff(hook, reg)
				if diff == "" {
					continue
				}
				if cls := srfTaken(call, shape.defs != nil, hook, reg); cls != "" {
					taken[cls]++
					if shape.alias == nil {
						takenCall[call] = cls
					}
					continue
				}
				report(srfDiffClass(hook, reg), call, diff)
			}
			if strings.Contains(call, "$") || fc.Star {
				continue
			}
			// The call run: its EXPLAIN, rows, column types and cost, lateral to t's one row.
			ran++
			for _, sql := range []string{"SELECT * FROM t, " + call + " AS f", "EXPLAIN SELECT * FROM t, " + call + " AS f"} {
				a := runCrossCheckSQL(hookSess, name, false, sql)
				b := runCrossCheckSQL(regSess, name, true, sql)
				if a == b {
					continue
				}
				if cls := takenCall[call]; cls != "" {
					taken[cls+" (run)"]++
					continue
				}
				report("run", sql, fmt.Sprintf("hook %s\nmatcher %s", a, b))
			}
		}
	}
	if mismatches > 0 {
		t.Errorf("%d differences over %d resolutions and %d runs, by class %v", mismatches, calls, ran, classes)
	}
	t.Logf("%d resolutions and %d runs cross-checked; taken differences %v", calls, ran, taken)
}

// srfTaken classifies a difference the FROM hooks' retirement takes (each PostgreSQL's outcome, no
// corpus record pinning the hook's), or "" when it is not one. defs reports a column-definition list.
func srfTaken(call string, defs bool, hook, reg srfCrossCheckResult) string {
	code := func(r srfCrossCheckResult) string {
		if r.err == "" {
			return "ok"
		}
		return r.err[:5]
	}
	// A column-definition list on a function not returning record is 42601 with PostgreSQL's
	// message ("… only allowed for functions returning "record""), raised once the call resolves, so
	// an argument's error comes first (oracle: jsonb_array_elements(1) AS a(x text) is 42883).
	if defs && strings.Contains(hook.err, "only allowed for a record-returning function") {
		if strings.Contains(reg.err, `only allowed for functions returning "record"`) {
			return "coldef message"
		}
		return "coldef order " + code(reg)
	}
	// A non-text argument in a text slot is PostgreSQL's 42883 (oracle: regexp_matches(smallint,
	// smallint) does not exist), where the hook raised 42804 as the scalar regexp_* functions' did.
	if strings.HasPrefix(hook.err, "42804") && strings.Contains(hook.err, "requires text operands") && strings.HasPrefix(reg.err, "42883") {
		return "non-text argument 42883"
	}
	// A call with an argument no slot takes is 42883 before a literal elsewhere is read, and an
	// ARRAY of string literals is a text[] no slot takes (oracle: jsonb_path_query(unknown, smallint),
	// json_each(text[]) do not exist), where the hook read the literal as its slot's type and raised its
	// input error.
	if (strings.HasPrefix(hook.err, "22P02") || strings.HasPrefix(hook.err, "42601")) && strings.HasPrefix(reg.err, "42883") {
		return "unmatched argument 42883"
	}
	return ""
}

// crossCheckSetCall resolves a FROM-clause call of name, correlated to tbl's columns, through its hook
// and through its rows' registrations.
func crossCheckSetCall(sess *Session, tbl *catTable, name string, fc *funcCallExpr, alias *string, defs []typeFieldDef) (srfCrossCheckResult, srfCrossCheckResult) {
	run := func(bypass bool) srfCrossCheckResult {
		was, wasMap := hookCrossCheck, hookBypass
		hookCrossCheck, hookBypass = bypass, map[string]bool{name: true}
		defer func() { hookCrossCheck, hookBypass = was, wasMap }()
		params := sess.engine.newParamTypes()
		args := fc.Args
		if fc.Star {
			if err := sess.engine.starTableFunction(name, singleScope(sess.engine, tbl), nil, params); err != nil {
				return srfCrossCheckResult{err: errString(err)}
			}
			return srfCrossCheckResult{}
		}
		table, plan, err := sess.engine.resolveSRF(name, 0, args, fc.ArgNames, alias, defs, singleScope(sess.engine, tbl), nil, params)
		if err != nil {
			return srfCrossCheckResult{err: errString(err)}
		}
		return srfCrossCheckResult{
			table: table, plan: plan, types: params.types, nonimmutable: params.nonimmutable,
			attemptUnsafe: params.attemptUnsafe, uncacheable: params.uncacheable,
		}
	}
	return run(false), run(true)
}

// errString is an error's SQLSTATE and message.
func errString(err error) string {
	if ee, ok := err.(*EngineError); ok {
		return ee.Code() + " " + ee.Error()
	}
	return err.Error()
}

// runCrossCheckSQL runs sql on sess, name's hook bypassed when bypass, and renders its outcome.
func runCrossCheckSQL(sess *Session, name string, bypass bool, sql string) string {
	was, wasMap := hookCrossCheck, hookBypass
	hookCrossCheck, hookBypass = bypass, map[string]bool{name: true}
	defer func() { hookCrossCheck, hookBypass = was, wasMap }()
	out, err := queryOutcome(sess, sql, nil)
	if err != nil {
		return "error " + errString(err)
	}
	return fmt.Sprintf("%v %v %v cost=%d", out.ColumnNames, out.ColumnTypes, out.Rows, out.Cost)
}

// srfDiff describes how two resolutions of a call differ ("" when they agree).
func srfDiff(a, b srfCrossCheckResult) string {
	switch {
	case a.err != b.err:
		return fmt.Sprintf("error %q, matcher %q", a.err, b.err)
	case !reflect.DeepEqual(a.table, b.table):
		return fmt.Sprintf("relation %+v, matcher %+v", a.table, b.table)
	case !reflect.DeepEqual(a.types, b.types):
		return fmt.Sprintf("parameter types %s, matcher %s", colTypesString(a.types), colTypesString(b.types))
	case a.nonimmutable != b.nonimmutable || a.attemptUnsafe != b.attemptUnsafe || a.uncacheable != b.uncacheable:
		return fmt.Sprintf("flags %v/%v/%v, matcher %v/%v/%v", a.nonimmutable, a.attemptUnsafe, a.uncacheable, b.nonimmutable, b.attemptUnsafe, b.uncacheable)
	case !reflect.DeepEqual(a.plan, b.plan):
		return fmt.Sprintf("plan %s, matcher %s", srfPlanString(a.plan), srfPlanString(b.plan))
	}
	return ""
}

// srfDiffClass names the kind of a difference: the error codes, or the part that differs.
func srfDiffClass(a, b srfCrossCheckResult) string {
	code := func(r srfCrossCheckResult) string {
		if r.err == "" {
			return "ok"
		}
		return r.err[:5]
	}
	switch {
	case a.err != b.err:
		return code(a) + "->" + code(b)
	case !reflect.DeepEqual(a.table, b.table):
		return "relation"
	case !reflect.DeepEqual(a.types, b.types):
		return "params"
	case a.nonimmutable != b.nonimmutable || a.attemptUnsafe != b.attemptUnsafe || a.uncacheable != b.uncacheable:
		return "flags"
	}
	return "plan"
}

// srfPlanString is a compact rendering of a row source for a cross-check message.
func srfPlanString(p *srfPlan) string {
	if p == nil {
		return "<nil>"
	}
	s := fmt.Sprintf("{kind:%d", p.kind)
	for _, a := range p.args {
		s += " " + nodeString(a)
	}
	return s + "}"
}
