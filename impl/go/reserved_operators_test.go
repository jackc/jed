package jed

import "testing"

// TestReservedOperatorRegistrations checks the reserved operators (builtin-registration.md §7 step 6c
// item 3): every generated row is registered through RegisterOperator in order, naming a function of
// its kernel at its types; the comparison and pattern operators are closed (D8) and the rest open.
func TestReservedOperatorRegistrations(t *testing.T) {
	tier := builtinTier()
	ops, fns := tier.operatorRegistrations()
	if len(ops) != len(reservedOperatorRows) {
		t.Fatalf("%d operators registered, %d rows", len(ops), len(reservedOperatorRows))
	}
	closed := 0
	for i := range ops {
		o, row := &ops[i], &reservedOperatorRows[i]
		if !o.reserved || o.symbol != row.symbol || o.prefix != (row.left == "") {
			t.Fatalf("operator %d: %+v for row %+v", i, *o, *row)
		}
		f := &fns[o.fn]
		if f.name != row.kernel || f.ekernel == nil || f.ekernel.name != row.kernel {
			t.Errorf("operator %s(%s, %s) names %s, not its kernel %s", row.symbol, row.left, row.right, f.name, row.kernel)
		}
		// A closed symbol's prefix form is open: a prefix `~` is not the regular-expression match.
		if o.closed != (!o.prefix && !overloadableSymbol(row.symbol)) {
			t.Errorf("operator %s(%s, %s): closed = %v", row.symbol, row.left, row.right, o.closed)
		}
		if o.closed {
			closed++
		}
		if got := len(tier.operatorsSpelled(row.symbol)); got == 0 {
			t.Errorf("symbol %s not indexed", row.symbol)
		}
	}
	if closed == 0 || closed == len(ops) {
		t.Errorf("%d of %d operators closed", closed, len(ops))
	}
	t.Logf("%d reserved operators (%d closed) naming %d functions", len(ops), closed, len(fns))
}
