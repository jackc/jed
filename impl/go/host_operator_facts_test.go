package jed

// The host operator registration API's planner facts (builtin-registration.md §3.3 items 5, 6;
// extensibility.md §4.2.2): defaults, the commutator / negator validation PostgreSQL's CREATE
// OPERATOR applies, the link recorded both ways, and a failed registration changing nothing. The
// planner's use of the facts — a commuted GiST bound, a declared selectivity in an estimate — is in
// the corpus (query/host_operator_facts_jed.test).

import (
	"errors"
	"testing"
)

func TestHostOperatorFactsRegistration(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	k := func(*HostContext, []Value) (Value, error) { return BoolValue(true), nil }
	for _, f := range []*HostFunction{
		NewHostFunction("f_ti", []string{"text", "i64"}, "bool", k),
		NewHostFunction("f_it", []string{"i64", "text"}, "bool", k),
		NewHostFunction("f_tt", []string{"text", "text"}, "bool", k),
		NewHostFunction("f_int", []string{"text", "i64"}, "i64", k),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	state := func(err error) string {
		var ee *EngineError
		if errors.As(err, &ee) {
			return ee.State.Code()
		}
		if err != nil {
			return "?" + err.Error()
		}
		return ""
	}
	entry := func(sym, l, r string) *hostOperatorEntry {
		lt, _ := b.sigType(l)
		rt, _ := b.sigType(r)
		if i := b.hostOperatorIndex(sym, lt, rt, false); i >= 0 {
			return &b.operators[i]
		}
		return nil
	}
	for _, c := range []struct {
		op   *HostOperator
		want string
	}{
		// The commutator over (i64, text) is not registered yet.
		{NewHostOperator("##", "f_ti", "text", "i64").WithCommutator("##"), "42883"},
		{NewHostOperator("##", "f_ti", "text", "i64"), ""},
		// The later of a pair names the earlier: both get the link.
		{NewHostOperator("##", "f_it", "i64", "text").WithCommutator("##"), ""},
		// An operator over one type may commute with itself.
		{NewHostOperator("##", "f_tt", "text", "text").WithCommutator("##"), ""},
		// Over two types, naming itself means a (right, left) operator, which must exist.
		{NewHostOperator("#@#", "f_ti", "text", "i64").WithCommutator("#@#"), "42883"},
		// ## over (text, i64) is already the commutator of ## over (i64, text).
		{NewHostOperator("#@#", "f_it", "i64", "text").WithCommutator("##"), "42P13"},
		{NewHostOperator("#@#", "f_ti", "text", "i64").WithSelectivity(SelectivityMatching), ""},
		{NewHostOperator("#!#", "f_ti", "text", "i64").WithNegator("#!#"), "42P13"},
		{NewHostOperator("#!#", "f_ti", "text", "i64").WithNegator("#?#"), "42883"},
		{NewHostOperator("#!#", "f_ti", "text", "i64").WithNegator("#@#"), ""},
		// #@# is already #!#'s negator.
		{NewHostOperator("#?#", "f_ti", "text", "i64").WithNegator("#@#"), "42P13"},
		// Only a boolean operator has a negator or a selectivity class.
		{NewHostOperator("#%#", "f_int", "text", "i64").WithNegator("##"), "42P13"},
		{NewHostOperator("#%#", "f_int", "text", "i64").WithSelectivity(SelectivityMatch), "42P13"},
		{NewHostOperator("#%#", "f_ti", "text", "i64").WithSelectivity(Selectivity(7)), "22023"},
		{NewHostOperator("#%#", "f_int", "text", "i64"), ""},
	} {
		before := len(b.operators)
		got := state(b.RegisterOperator(c.op))
		if got != c.want {
			t.Errorf("RegisterOperator(%s %s %s, commutator %q, negator %q): got %q, want %q",
				c.op.left, c.op.symbol, c.op.right, c.op.commutator, c.op.negator, got, c.want)
		}
		if got != "" && len(b.operators) != before {
			t.Errorf("failed RegisterOperator(%s) recorded an operator", c.op.symbol)
		}
	}
	for _, c := range []struct {
		sym, l, r, commutator, negator string
		selectivity                    Selectivity
	}{
		{"##", "text", "i64", "##", "", SelectivityOpaque},
		{"##", "i64", "text", "##", "", SelectivityOpaque},
		{"##", "text", "text", "##", "", SelectivityOpaque},
		{"#@#", "text", "i64", "", "#!#", SelectivityMatching},
		{"#!#", "text", "i64", "", "#@#", SelectivityOpaque},
		{"#%#", "text", "i64", "", "", SelectivityOpaque},
	} {
		e := entry(c.sym, c.l, c.r)
		if e == nil {
			t.Errorf("%s %s %s: not registered", c.l, c.sym, c.r)
			continue
		}
		if e.commutator != c.commutator || e.negator != c.negator || e.selectivity != c.selectivity {
			t.Errorf("%s %s %s: commutator %q negator %q selectivity %v, want %q %q %v",
				c.l, c.sym, c.r, e.commutator, e.negator, e.selectivity, c.commutator, c.negator, c.selectivity)
		}
	}
	for s, want := range map[Selectivity]string{SelectivityOpaque: "opaque", SelectivityMatch: "match", SelectivityMatching: "matching"} {
		if s.class() != want {
			t.Errorf("Selectivity(%d).class() = %q, want %q", int(s), s.class(), want)
		}
	}
	// The facts survive Build and are what the planner reads.
	env := b.Build()
	lt, _ := b.sigType("text")
	rt, _ := b.sigType("i64")
	fn := b.operators[b.hostOperatorIndex("#@#", lt, rt, false)].fn
	if o := env.hosts.operatorOf("#@#", fn); o == nil || o.negator != "#!#" || o.selectivity != SelectivityMatching {
		t.Errorf("built registry: operatorOf(#@#) = %+v", o)
	}
	if (*hostRegistry)(nil).operatorOf("##", 0) != nil {
		t.Error("nil registry operatorOf is not nil")
	}
}

// TestBuiltinOperatorFactsFromCatalog: the comparison flips and negations, and the array/range
// commutators, come from the catalog's commutator and negator fields (builtin-registration.md §3.3
// item 6), with PostgreSQL's pairs.
func TestBuiltinOperatorFactsFromCatalog(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ op, flip, neg binaryOp }{
		{opEq, opEq, opNe}, {opNe, opNe, opEq}, {opLt, opGt, opGe}, {opGt, opLt, opLe}, {opLe, opGe, opGt}, {opGe, opLe, opLt},
	} {
		if flipCompare(c.op) != c.flip || negateCompare(c.op) != c.neg {
			t.Errorf("op %v: flip %v negate %v, want %v %v", c.op, flipCompare(c.op), negateCompare(c.op), c.flip, c.neg)
		}
	}
	for _, c := range []struct{ op, com binaryOp }{
		{opContains, opContainedBy}, {opContainedBy, opContains}, {opOverlaps, opOverlaps},
	} {
		if got, ok := commutatorOf(c.op); !ok || got != c.com {
			t.Errorf("commutatorOf(%v) = %v, %v; want %v", c.op, got, ok, c.com)
		}
	}
	if operatorSelectivityClass("like") != "match" || operatorSelectivityClass("eq") != "opaque" {
		t.Error("catalog selectivity classes: like should be match, eq opaque")
	}
}
