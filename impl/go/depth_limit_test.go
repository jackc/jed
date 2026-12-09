package jed

// Expression / query nesting-depth limit (CLAUDE.md §13; spec/design/cost.md §7). The §13
// native-stack-safety gate: the recursive-descent parser and the resolve/eval walks recurse to a
// statement's nesting depth, so deeply-nested untrusted input would overflow the call stack BEFORE
// the cost meter runs — 54P01 cannot catch it. A fixed maxExprDepth checked in the parser aborts
// such input with 54001 (statement_too_complex) instead. The conformance corpus
// (spec/conformance/suites/resource/depth_limit.test) pins the cross-core boundary; this exercises
// the per-vector boundary and that the abort is independent of max_cost.

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

func depthDB(t *testing.T) *Session {
	t.Helper()
	return dbWith(t, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)", "INSERT INTO t VALUES (1, 1)")
}

// codeOf returns the SQLSTATE of running sql, or "ok" if it succeeded.
func codeOf(db dbHandle, sql string) string {
	_, err := queryOutcome(db, sql, nil)
	if err == nil {
		return "ok"
	}
	if ee, ok := err.(*EngineError); ok {
		return ee.Code()
	}
	return "non-engine-error"
}

// depthChain builds `1 + 1 + … + 1` with n `+` operators over one row (the canonical `1+1+…`
// vector); its parsed depth is n+1.
func depthChain(n int) string {
	return "SELECT " + strings.Repeat("1 + ", n) + "1 FROM t"
}

func TestDepthLimitIsGenerous(t *testing.T) {
	t.Parallel()
	// Far above any realistic query, so ordinary SQL is never rejected (spec/design/cost.md §7).
	if maxExprDepth != 256 {
		t.Fatalf("maxExprDepth = %d, want 256", maxExprDepth)
	}
}

func TestDepthDeepOperatorChainAborts(t *testing.T) {
	t.Parallel()
	db := depthDB(t)
	// One level past the limit aborts at parse time (the additive loop's counter, O(1) stack).
	if c := codeOf(db, depthChain(maxExprDepth)); c != "54001" {
		t.Fatalf("chain(maxExprDepth) = %s, want 54001", c)
	}
	if c := codeOf(db, depthChain(maxExprDepth*4)); c != "54001" {
		t.Fatalf("chain(4×) = %s, want 54001", c)
	}
	// A moderately-nested expression still evaluates end to end.
	if c := codeOf(db, depthChain(64)); c != "ok" {
		t.Fatalf("chain(64) = %s, want ok", c)
	}
}

func TestDepthExactBoundary(t *testing.T) {
	t.Parallel()
	// Pin the precise accept/reject boundary at the parser (where the 54001 is raised): a `1+1+…`
	// chain parses with O(1) parser stack, so maxExprDepth-1 levels parse fine and maxExprDepth is
	// the first rejected depth. This is the cross-core contract the corpus mirrors.
	if _, err := parseSQL(depthChain(maxExprDepth - 1)); err != nil {
		t.Fatalf("chain(maxExprDepth-1) should parse, got %v", err)
	}
	_, err := parseSQL(depthChain(maxExprDepth))
	if ee, ok := err.(*EngineError); !ok || ee.Code() != "54001" {
		t.Fatalf("chain(maxExprDepth) = %v, want 54001", err)
	}
}

func TestDepthAbortIndependentOfMaxCost(t *testing.T) {
	t.Parallel()
	// The overflow this guards strikes during PARSE, before the meter runs — so even an unlimited
	// (or tiny) ceiling cannot let a stack-busting statement through (CLAUDE.md §13).
	db := depthDB(t)
	db.setMaxCostRaw(0) // unlimited
	if c := codeOf(db, depthChain(maxExprDepth*8)); c != "54001" {
		t.Fatalf("unlimited: %s, want 54001", c)
	}
	db.setMaxCostRaw(1) // tightest possible ceiling
	if c := codeOf(db, depthChain(maxExprDepth*8)); c != "54001" {
		t.Fatalf("max_cost=1: %s, want 54001", c)
	}
}

func TestDepthEveryVectorAbortsNotCrashes(t *testing.T) {
	t.Parallel()
	// Each recursion vector — nested parens, ARRAY, NOT, unary minus, scalar subqueries, postfix
	// casts, and UNION chains — is bounded by the same counter and returns 54001 deterministically
	// rather than overflowing the native stack. n well past the limit for each.
	db := depthDB(t)
	n := maxExprDepth * 2
	vectors := []string{
		fmt.Sprintf("SELECT %s1%s FROM t", strings.Repeat("(", n), strings.Repeat(")", n)),
		fmt.Sprintf("SELECT %s1%s FROM t", strings.Repeat("ARRAY[", n), strings.Repeat("]", n)),
		fmt.Sprintf("SELECT %strue FROM t", strings.Repeat("NOT ", n)),
		fmt.Sprintf("SELECT %s1 FROM t", strings.Repeat("- ", n)),
		fmt.Sprintf("SELECT %s1 FROM t", strings.Repeat("@ ", n)),
		fmt.Sprintf("SELECT %s1 FROM t", strings.Repeat("1 <-> ", n)),
		fmt.Sprintf("SELECT %s1 FROM t", strings.Repeat("1 ^ ", n)),
		fmt.Sprintf("SELECT %s1%s FROM t", strings.Repeat("(SELECT ", n), strings.Repeat(")", n)),
		fmt.Sprintf("SELECT 1%s FROM t", strings.Repeat("::int4", n)),
		fmt.Sprintf("SELECT 1%s", strings.Repeat(" UNION ALL SELECT 1", n)),
	}
	for _, sql := range vectors {
		if c := codeOf(db, sql); c != "54001" {
			t.Errorf("a %d-deep vector = %s, want 54001 (%.40q)", n, c, sql)
		}
	}
}

func TestDepthGenericOperatorsAreBounded(t *testing.T) {
	t.Parallel()
	// A prefix operator and a right-nested generic infix operator (grammar.md §4) recurse through the
	// parser and the resolver like unary minus and parentheses do. With no operator registered the
	// statement fails 42883 at its deepest accepted depth — at the innermost level, after the whole
	// recursion — and past the depth limit it is 54001.
	db := depthDB(t)
	shapes := []struct {
		name  string
		shape func(n int) string
	}{
		{"prefix operator", func(n int) string { return fmt.Sprintf("SELECT %s1 FROM t", strings.Repeat("@ ", n)) }},
		{"generic operator operand", func(n int) string {
			return fmt.Sprintf("SELECT %s1%s FROM t", strings.Repeat("(1 <-> ", n), strings.Repeat(")", n))
		}},
	}
	for _, sh := range shapes {
		n := maxExprDepth
		for n > 0 && codeOf(db, sh.shape(n)) == "54001" {
			n--
		}
		if c := codeOf(db, sh.shape(n)); c != "42883" {
			t.Errorf("%s at depth %d = %s, want 42883", sh.name, n, c)
		}
		if c := codeOf(db, sh.shape(maxExprDepth*2)); c != "54001" {
			t.Errorf("%s past the limit = %s, want 54001", sh.name, c)
		}
	}
}

func TestDepthNestingInWhereAndCheckIsBounded(t *testing.T) {
	t.Parallel()
	// The guard sits in the parser, so it protects every clause holding an expression — WHERE and a
	// CHECK constraint included (these reach the pre-resolve structural walks, which the parser
	// bound keeps shallow).
	db := depthDB(t)
	pred := strings.Repeat("1 + ", maxExprDepth+2) + "1"
	if c := codeOf(db, fmt.Sprintf("SELECT v FROM t WHERE %s = 0", pred)); c != "54001" {
		t.Fatalf("deep WHERE = %s, want 54001", c)
	}
	if c := codeOf(db, fmt.Sprintf("CREATE TABLE u (a i32 CHECK (%s > 0))", pred)); c != "54001" {
		t.Fatalf("deep CHECK = %s, want 54001", c)
	}
}

func TestLongInListPlansInLinearTime(t *testing.T) {
	t.Parallel()
	// An IN list has no element cap (spec/design/cost.md §7f): it resolves to one flat node, so no walk
	// descends once per element. A list far longer than any nesting limit — on a bound column, so it
	// neither folds nor lowers to a point set, and on the primary key, so it does — plans, estimates,
	// renders and evaluates; a walk quadratic in the list (the estimator's duplicate-equality test,
	// EXPLAIN's rendering) would take many minutes here rather than seconds. The bound is loose, so a
	// loaded machine never trips it.
	db := depthDB(t)
	db.setMaxSQLLengthRaw(0)
	if c := codeOf(db, "INSERT INTO t VALUES (199999, 2)"); c != "ok" {
		t.Fatalf("insert = %s", c)
	}
	elems := make([]string, 200_000)
	for i := range elems {
		elems[i] = strconv.Itoa(i + 1)
	}
	list := strings.Join(elems, ", ")
	for _, sql := range []string{
		fmt.Sprintf("SELECT count(*) FROM t WHERE v + 0 IN (%s)", list),
		fmt.Sprintf("SELECT count(*) FROM t WHERE v NOT IN (%s)", list),
		fmt.Sprintf("SELECT count(*) FROM t WHERE id IN (%s)", list),
		fmt.Sprintf("EXPLAIN (VERBOSE) SELECT id FROM t WHERE v IN (%s) OR id IN (%s)", list, list),
	} {
		start := time.Now()
		if c := codeOf(db, sql); c != "ok" {
			t.Fatalf("%.60s = %s, want ok", sql, c)
		}
		if elapsed := time.Since(start); elapsed > time.Minute {
			t.Errorf("%.60s took %v", sql, elapsed)
		}
	}
}
