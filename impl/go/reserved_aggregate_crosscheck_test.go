package jed

import (
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
)

// TestReservedAggregateCrossCheck is the every-row aggregate cross-check of builtin-registration.md
// §7 step 6c item 3: every built-in aggregate name, over no argument (name(*), name()), one argument
// of every kind and two arguments of every pair of kinds, plain and DISTINCT, resolves to the same
// aggregate spec, type, parameter types, statement flags and error through the aggregate matcher over
// the reserved registrations as through the catalog rows; and each one-argument call run as a window
// aggregate over a row of NULLs has the same outcome. It flips the package's aggregateMatcherPath,
// so it is not parallel. crossCheckAggregateDifference classifies each difference: a decided move,
// or one stopped for a decision (§8 item 20).
func TestReservedAggregateCrossCheck(t *testing.T) {
	t.Run("default", func(t *testing.T) { crossCheckAggregates(t, NewEnvironment(), nil) })
	t.Run("host types", func(t *testing.T) {
		crossCheckAggregates(t, operatorSlotEnv(t), [][2]string{{"c_amt", "amt"}, {"c_dual", "dual"}, {"c_twin", "twin"}})
	})
}

// crossCheckStatistics are the two-argument statistics aggregates, registered (f64, f64) (§8 item 15).
var crossCheckStatistics = []string{"corr", "covar_pop", "covar_samp", "regr_avgx", "regr_avgy", "regr_count", "regr_intercept", "regr_r2", "regr_slope", "regr_sxx", "regr_sxy", "regr_syy"}

// crossCheckAggregateDifference classifies how call expr of aggregate name differs between the
// catalog rows and the aggregate matcher (diff, as crossCheckAggregateCall describes it): the
// difference's class, or "" for one no class admits.
//
// Decided (they move when the matcher is switched on):
//   - unknown-ambiguous: an unknown argument (a bare NULL, an untyped $N) of an aggregate registered
//     per type (sum, avg, bit_and, …) is 42725, as abs($1) is (§8 item 19; PostgreSQL's), not 42883.
//   - unknown-boolean: bool_and, bool_or and every have one registration, which an unknown argument
//     takes (PostgreSQL's), not 42883.
//   - float-literal: a numeric constant into a statistics aggregate's (f64, f64) slot is resolved
//     again as an f64 constant (a function's literal adaptation), not cast per row (§8 item 15).
//
// Stopped for a decision (§8 item 20):
//   - count-empty: count() is PostgreSQL's 42809 (a parameterless aggregate is called name(*)), not
//     42883.
//   - host-two-step: a statistics aggregate over a host type whose implicit cast reaches an integer
//     or decimal is 42883 (one implicit cast to (f64, f64), as sin(host) is), not cast twice; and
//     string_agg over a bpchar and a host type casting to text resolves (each argument one cast),
//     not 42883.
//   - host-ambiguous: an aggregate registered per type over a host type with implicit casts to two
//     of its types (twin: i32 and i64) is 42725, as abs(twin) is, not 42883.
func crossCheckAggregateDifference(name, expr, diff string) string {
	unknown := strings.Contains(expr, "NULL") || strings.Contains(expr, "$")
	host := strings.Contains(expr, "c_amt") || strings.Contains(expr, "c_dual") || strings.Contains(expr, "c_twin")
	statistics := slices.Contains(crossCheckStatistics, name)
	catalogNone := strings.HasPrefix(diff, `error "42883 42883: no `+name+` aggregate for that argument type"`)
	switch {
	case catalogNone && strings.HasSuffix(diff, `matcher "42725 42725: function `+name+` is not unique for those argument types"`) && unknown && !host:
		return "unknown-ambiguous"
	case catalogNone && strings.HasSuffix(diff, `matcher ""`) && unknown && (name == "bool_and" || name == "bool_or" || name == "every"):
		return "unknown-boolean"
	case statistics && strings.HasPrefix(diff, "spec ") && !host:
		return "float-literal"
	case expr == "count()":
		return "count-empty"
	case statistics && host && diff == `error "", matcher "42883 42883: no `+name+` aggregate for that argument type"`:
		return "host-two-step"
	case name == "string_agg" && host && strings.Contains(expr, "c_bpchar") && strings.HasSuffix(diff, `matcher ""`):
		return "host-two-step"
	case catalogNone && strings.HasSuffix(diff, `matcher "42725 42725: function `+name+` is not unique for those argument types"`) && host:
		return "host-ambiguous"
	}
	return ""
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
	{"c_r32", "i32range"},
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

// crossCheckAggregateOthers are the argument kinds that are not columns.
var crossCheckAggregateOthers = []string{
	"NULL", "$", "'1'", "'abc'", "2", "70000", "5000000000", "2.5", "1e300", "true",
	"CAST(NULL AS text)", "CAST(NULL AS i16)", "ARRAY[1]", "ARRAY['a']",
}

func crossCheckAggregates(t *testing.T, env *Environment, hostCols [][2]string) {
	sess := mustSession(memDBIn(env), SessionOptions{})
	all := append(slices.Clone(crossCheckColumns), hostCols...)
	cols := make([]string, len(all))
	for i, c := range all {
		cols[i] = c[0] + " " + c[1]
	}
	for _, sql := range []string{
		"CREATE TYPE mood AS ENUM ('sad', 'ok')",
		"CREATE TABLE t (id i64 PRIMARY KEY, " + strings.Join(cols, ", ") + ")",
		"INSERT INTO t (id) VALUES (1)",
	} {
		if _, err := queryOutcome(sess, sql, nil); err != nil {
			t.Fatal(sql, err)
		}
	}
	tbl, ok := sess.engine.table("t")
	if !ok {
		t.Fatal("no table t")
	}
	kinds := make([]string, 0, len(all)+len(crossCheckAggregateOthers))
	for _, c := range all {
		kinds = append(kinds, c[0])
	}
	kinds = append(kinds, crossCheckAggregateOthers...)
	tier := builtinTier()
	var names []string
	for n := range tier.aggregatesNamed {
		if !tier.isPlainHandAggregate(n) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	calls, mismatches := 0, 0
	classes := map[string]int{}
	check := func(name, expr, diff string) {
		calls++
		if diff == "" {
			return
		}
		if c := crossCheckAggregateDifference(name, expr, diff); c != "" {
			classes[c]++
			return
		}
		mismatches++
		if mismatches <= 60 {
			t.Errorf("%s: %s", expr, diff)
		}
	}
	operand := func(k string, param *int) string {
		if k == "$" {
			*param++
			return fmt.Sprintf("$%d", *param)
		}
		return k
	}
	for _, n := range names {
		call := func(expr string) { check(n, expr, crossCheckAggregateCall(sess, tbl, expr)) }
		call(n + "(*)")
		call(n + "()")
		two := false
		for _, a := range tier.aggregateRows(n) {
			two = two || len(a.ArgFamilies) == 2
		}
		for _, l := range kinds {
			param := 0
			x := operand(l, &param)
			call(n + "(" + x + ")")
			call(n + "(DISTINCT " + x + ")")
			if l != "$" {
				check(n, n+"("+x+") OVER ()", crossCheckAggregateQuery(sess, "SELECT "+n+"("+x+") OVER () FROM t"))
			}
			if !two {
				continue
			}
			for _, r := range kinds {
				param := 0
				call(n + "(" + operand(l, &param) + ", " + operand(r, &param) + ")")
			}
		}
	}
	if mismatches > 0 {
		t.Errorf("%d of %d aggregate calls differ", mismatches, calls)
	}
	var keys []string
	for c := range classes {
		keys = append(keys, c)
	}
	sort.Strings(keys)
	for _, c := range keys {
		t.Logf("%s: %d calls", c, classes[c])
	}
	t.Logf("%d aggregate calls cross-checked", calls)
}

// crossCheckAggregateCall resolves the aggregate call expr over t's columns by the catalog rows and
// by the aggregate matcher, and describes how they differ ("" when they agree).
func crossCheckAggregateCall(sess *Session, tbl *catTable, expr string) string {
	parsed, err := parseExpression(expr)
	if err != nil {
		return "parse: " + err.Error()
	}
	type result struct {
		crossCheckResult
		specs []aggSpec
	}
	run := func(matcher bool) result {
		was := aggregateMatcherPath
		aggregateMatcherPath = matcher
		defer func() { aggregateMatcherPath = was }()
		params := sess.engine.newParamTypes()
		ag := &aggCtx{collecting: true}
		node, ty, err := resolve(singleScope(sess.engine, tbl), parsed, nil, ag, params)
		r := result{crossCheckResult{node: node, ty: ty, types: params.types, nonimmutable: params.nonimmutable, attemptUnsafe: params.attemptUnsafe, uncacheable: params.uncacheable}, ag.specs}
		if err != nil {
			r = result{crossCheckResult: crossCheckResult{err: err.Error()}}
			if ee, ok := err.(*EngineError); ok {
				r.err = ee.Code() + " " + ee.Error()
			}
		}
		return r
	}
	a, b := run(false), run(true)
	switch {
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
	case !reflect.DeepEqual(a.specs, b.specs):
		return fmt.Sprintf("spec %s, matcher %s", specTree(a.specs), specTree(b.specs))
	}
	return ""
}

// crossCheckAggregateQuery runs query by the catalog rows and by the aggregate matcher, and
// describes how the outcomes differ ("" when they agree), as crossCheckAggregateCall does.
func crossCheckAggregateQuery(sess *Session, query string) string {
	run := func(matcher bool) (string, string) {
		was := aggregateMatcherPath
		aggregateMatcherPath = matcher
		defer func() { aggregateMatcherPath = was }()
		out, err := queryOutcome(sess, query, nil)
		if err != nil {
			if ee, ok := err.(*EngineError); ok {
				return "", ee.Code() + " " + ee.Error()
			}
			return "", err.Error()
		}
		return fmt.Sprintf("%+v", out), ""
	}
	a, aerr := run(false)
	b, berr := run(true)
	switch {
	case aerr != berr:
		return fmt.Sprintf("error %q, matcher %q", aerr, berr)
	case a != b:
		return fmt.Sprintf("outcome %s, matcher %s", a, b)
	}
	return ""
}

// specTree renders specs' operands as node kind trees, for a difference's message.
func specTree(specs []aggSpec) string {
	var tree func(e *rExpr) string
	tree = func(e *rExpr) string {
		if e == nil {
			return "nil"
		}
		out := fmt.Sprintf("%d", e.kind)
		var kids []string
		for _, c := range rexprChildren(e) {
			kids = append(kids, tree(c))
		}
		if len(kids) > 0 {
			out += "(" + strings.Join(kids, ",") + ")"
		}
		return out
	}
	var parts []string
	for _, sp := range specs {
		parts = append(parts, fmt.Sprintf("plan %d %s", sp.plan, tree(sp.operand)))
	}
	return strings.Join(parts, "; ")
}
