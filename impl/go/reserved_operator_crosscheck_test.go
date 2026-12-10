package jed

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// TestReservedOperatorCrossCheck is the every-row operator cross-check of builtin-registration.md §7
// step 6c item 3: every operator symbol the reserved operators register, over every pair of operand
// kinds (a column of each type, a bare NULL, an untyped $N, bare string literals, numeric constants,
// a typed NULL), resolves to the same node, type, parameter types, statement flags and error through
// the operator matcher over the reserved registrations as through the hand-written dispatch. It flips
// the package's operatorMatcherPath, so it is not parallel.
//
// The two paths differ only where an operand is unknown-typed (a bare NULL, an untyped $N) and the
// symbol has several operators: crossCheckOperatorDifferences pins each such call, with both outcomes
// (stopped for a decision, builtin-registration.md §8 item 18); any other difference, or a pinned one
// that no longer differs, fails.
func TestReservedOperatorCrossCheck(t *testing.T) {
	t.Run("default", func(t *testing.T) { crossCheckOperators(t, NewEnvironment(), nil) })
	t.Run("host types", func(t *testing.T) {
		crossCheckOperators(t, operatorSlotEnv(t), [][2]string{{"c_amt", "amt"}, {"c_dual", "dual"}, {"c_twin", "twin"}})
	})
}

// crossCheckOperatorDifferences are the calls whose hand-written outcome (first) and matcher outcome
// (second; "" for success) differ, each an unknown-typed operand beside an operator symbol with
// several operators — the hand-written dispatch assumes the sibling's type or a default, the matcher
// is PostgreSQL's oper_select_candidate (builtin-registration.md §8 item 18).
var crossCheckOperatorDifferences = map[string][2]string{
	// timestamp[tz] + unknown: PostgreSQL's unknown takes interval (the one + over a timestamp).
	"c_ts + NULL":   {"42883 42883: operator does not exist: timestamp + unknown", ""},
	"NULL + c_ts":   {"42883 42883: operator does not exist: unknown + timestamp", ""},
	"c_tstz + NULL": {"42883 42883: operator does not exist: timestamptz + unknown", ""},
	"NULL + c_tstz": {"42883 42883: operator does not exist: unknown + timestamptz", ""},
	// date - unknown: PostgreSQL's binary_oper_exact takes date - date.
	"c_date - NULL": {"42883 42883: operator does not exist: date - unknown", ""},
	"NULL - c_date": {"42883 42883: operator does not exist: unknown - date", ""},
	// date + unknown, time + unknown: several categories (integer, interval, time / date), 42725.
	"c_date + NULL": {"42883 42883: operator does not exist: date + unknown", "42725 42725: operator is not unique: date + unknown"},
	"NULL + c_date": {"42883 42883: operator does not exist: unknown + date", "42725 42725: operator is not unique: unknown + date"},
	"c_time + NULL": {"", "42725 42725: operator is not unique: time + unknown"},
	"NULL + c_time": {"", "42725 42725: operator is not unique: unknown + time"},
	// interval * / unknown: an integer of each width and decimal, none preferred, 42725 (PostgreSQL has
	// only interval * float8 and answers NULL: expr/interval_scale.test).
	"c_iv * NULL": {"", "42725 42725: operator is not unique: interval * unknown"},
	"NULL * c_iv": {"", "42725 42725: operator is not unique: unknown * interval"},
	"c_iv / NULL": {"", "42725 42725: operator is not unique: interval / unknown"},
	// Every operand unknown, one a parameter: the hand-written i64 default, the matcher's 42725.
	"NULL + $1": {"", "42725 42725: operator is not unique: unknown + unknown"},
	"$1 + NULL": {"", "42725 42725: operator is not unique: unknown + unknown"},
	"NULL - $1": {"", "42725 42725: operator is not unique: unknown - unknown"},
	"$1 - NULL": {"", "42725 42725: operator is not unique: unknown - unknown"},
	"NULL * $1": {"", "42725 42725: operator is not unique: unknown * unknown"},
	"$1 * NULL": {"", "42725 42725: operator is not unique: unknown * unknown"},
	"NULL / $1": {"", "42725 42725: operator is not unique: unknown / unknown"},
	"$1 / NULL": {"", "42725 42725: operator is not unique: unknown / unknown"},
	"NULL % $1": {"", "42725 42725: operator is not unique: unknown % unknown"},
	"$1 % NULL": {"", "42725 42725: operator is not unique: unknown % unknown"},
	"- $1":      {"", "42725 42725: operator is not unique: - unknown"},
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

// crossCheckOperatorColumns are the operator cross-check's further columns: a range of each kind and
// an integer array of another width.
var crossCheckOperatorColumns = [][2]string{
	{"c_r32", "i32range"},
	{"c_r64", "i64range"},
	{"c_rnum", "numrange"},
	{"c_rts", "tsrange"},
	{"c_rdate", "daterange"},
	{"c_i32arr", "i32[]"},
}

// crossCheckOperatorOthers are the operand kinds that are not columns.
var crossCheckOperatorOthers = []string{
	"NULL", "$", "'1'", "'abc'", "'2024-01-02'", "'1 day'", "'{1}'", "'[1,3)'", "2", "70000", "5000000000",
	"2.5", "1e300", "CAST(NULL AS text)", "CAST(NULL AS i16)", "ARRAY[1]", "ARRAY['a']", "-2",
}

func crossCheckOperators(t *testing.T, env *Environment, hostCols [][2]string) {
	sess := mustSession(memDBIn(env), SessionOptions{})
	all := append(append(slices.Clone(crossCheckColumns), crossCheckOperatorColumns...), hostCols...)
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
	kinds := make([]string, 0, len(all)+len(crossCheckOperatorOthers))
	for _, c := range all {
		kinds = append(kinds, c[0])
	}
	kinds = append(kinds, crossCheckOperatorOthers...)
	// Every symbol the reserved operators register, infix; and unary minus.
	var symbols []string
	for i := range reservedOperatorRows {
		if o := &reservedOperatorRows[i]; o.left != "" && !slices.Contains(symbols, o.symbol) {
			symbols = append(symbols, o.symbol)
		}
	}
	calls, mismatches, pinned := 0, 0, 0
	check := func(expr string) {
		calls++
		diff := crossCheckOperatorCall(sess, tbl, expr)
		if want, ok := crossCheckOperatorDifferences[expr]; ok {
			pinned++
			if got := fmt.Sprintf("error %q, matcher %q", want[0], want[1]); diff != got {
				t.Errorf("%s: pinned difference %s, got %q", expr, got, diff)
			}
			return
		}
		if diff != "" {
			mismatches++
			if mismatches <= 60 {
				t.Errorf("%s: %s", expr, diff)
			}
		}
	}
	operand := func(k string, param *int) string {
		if k == "$" {
			*param++
			return fmt.Sprintf("$%d", *param)
		}
		return k
	}
	for _, sym := range symbols {
		for _, l := range kinds {
			for _, r := range kinds {
				param := 0
				check(operand(l, &param) + " " + sym + " " + operand(r, &param))
			}
		}
	}
	for _, k := range kinds {
		param := 0
		check("- " + operand(k, &param))
	}
	if mismatches > 0 {
		t.Errorf("%d of %d operator calls differ", mismatches, calls)
	}
	if pinned != len(crossCheckOperatorDifferences) {
		t.Errorf("%d pinned differences reached, %d listed", pinned, len(crossCheckOperatorDifferences))
	}
	t.Logf("%d operator calls cross-checked, %d pinned differences", calls, pinned)
}

// crossCheckOperatorCall resolves expr over t's columns by the hand-written dispatch and by the
// operator matcher, and describes how they differ ("" when they agree).
func crossCheckOperatorCall(sess *Session, tbl *catTable, expr string) string {
	parsed, err := parseExpression(expr)
	if err != nil {
		return "parse: " + err.Error()
	}
	run := func(matcher bool) crossCheckResult {
		was := operatorMatcherPath
		operatorMatcherPath = matcher
		defer func() { operatorMatcherPath = was }()
		params := sess.engine.newParamTypes()
		node, ty, err := resolve(singleScope(sess.engine, tbl), parsed, nil, &aggCtx{}, params)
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
