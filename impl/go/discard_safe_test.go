package jed

import (
	"slices"
	"testing"
)

// The lane's safe-to-discard check reads the catalog volatility of the resolved overload
// (builtin-registration.md §3.3 item 4): every built-in function the catalog marks volatile resolves
// to a call that is neither safe to discard nor a plan-time constant, and a stable or immutable one
// is both. gen_random_uuid is uuidv4's other name.
func TestDiscardSafeReadsCatalogVolatility(t *testing.T) {
	t.Parallel()
	db := newEngine()
	for _, sql := range []string{
		"CREATE TABLE t (id i32 PRIMARY KEY, s text)",
		"CREATE SEQUENCE seq",
	} {
		if _, err := execute(db, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	calls := map[string]string{
		"uuidv4":          "uuidv4()",
		"gen_random_uuid": "gen_random_uuid()",
		"uuidv7":          "uuidv7()",
		"clock_timestamp": "clock_timestamp()",
		"nextval":         "nextval('seq')",
		"currval":         "currval('seq')",
		"setval":          "setval('seq', 5)",
		"lastval":         "lastval()",
	}
	var volatile []string
	for _, d := range builtinTier().operators {
		if d.Volatility == "volatile" && !slices.Contains(volatile, d.Name) {
			volatile = append(volatile, d.Name)
		}
	}
	slices.Sort(volatile)
	for _, name := range volatile {
		call, ok := calls[name]
		if !ok {
			t.Fatalf("catalog-volatile %s has no call in this test", name)
		}
		e := plannedInventoryFilter(t, db, "SELECT id FROM t WHERE "+call+" IS NOT NULL").operand
		if e.kind != reScalarFunc || !e.volatileCall || discardSafe(e) || rexprIsConstant(e) {
			t.Errorf("%s: kind %v volatileCall %v: want a volatile call, unsafe to discard, not constant", name, e.kind, e.volatileCall)
		}
	}
	for _, call := range []string{"now()", "abs(id)", "length(s)"} {
		e := plannedInventoryFilter(t, db, "SELECT id FROM t WHERE "+call+" IS NOT NULL").operand
		if e.volatileCall || !discardSafe(e) {
			t.Errorf("%s: volatileCall %v discardSafe %v: want safe", call, e.volatileCall, discardSafe(e))
		}
	}
}
