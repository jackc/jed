package jed

// The host prefix operator registration API (builtin-registration.md §3.4 item 2, extensibility.md
// §4.2.2): which symbols take a prefix form, the facts a prefix operator may declare, the negator
// link recorded both ways, and the built-in negation keeping its operand types. Resolution and
// EXPLAIN are in the corpus (types/host_prefix_operator_jed.test).

import (
	"errors"
	"testing"
)

func TestHostPrefixOperatorRegistration(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	kb := func(*HostContext, []Value) (Value, error) { return BoolValue(true), nil }
	kt := func(_ *HostContext, a []Value) (Value, error) { return a[0], nil }
	for _, f := range []*HostFunction{
		NewHostFunction("p_t", []string{"text"}, "bool", kb),
		NewHostFunction("q_t", []string{"text"}, "bool", kb),
		NewHostFunction("id_t", []string{"text"}, "text", kt),
		NewHostFunction("id_i", []string{"i64"}, "i64", kt),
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
	for _, c := range []struct {
		op   *HostOperator
		want string
	}{
		// A closed infix symbol's prefix form, a generic symbol, and unary minus over a type the
		// built-in negation does not take.
		{NewHostPrefixOperator("~", "p_t", "text"), ""},
		{NewHostPrefixOperator("!!", "q_t", "text").WithNegator("~").WithSelectivity(SelectivityMatching), ""},
		{NewHostPrefixOperator("-", "id_t", "text"), ""},
		// Unary minus over an integer is the built-in's; a second `~ text` is a duplicate.
		{NewHostPrefixOperator("-", "id_i", "i64"), "42723"},
		{NewHostPrefixOperator("~", "q_t", "text"), "42723"},
		// The grammar parses `+`, `*` and `<` only as infix.
		{NewHostPrefixOperator("+", "id_t", "text"), "0A000"},
		{NewHostPrefixOperator("<", "p_t", "text"), "0A000"},
		{NewHostPrefixOperator("=>", "p_t", "text"), "42601"},
		// No commutator; a negator and a selectivity class need a boolean result.
		{NewHostPrefixOperator("@@", "p_t", "text").WithCommutator("@@"), "42P13"},
		{NewHostPrefixOperator("@@", "id_t", "text").WithNegator("~"), "42P13"},
		{NewHostPrefixOperator("@@", "id_t", "text").WithSelectivity(SelectivityMatch), "42P13"},
		{NewHostPrefixOperator("@@", "p_t", "text").WithNegator("@@"), "42P13"},
		// The negator must be registered, and not already linked to another operator.
		{NewHostPrefixOperator("@@", "p_t", "text").WithNegator("@!"), "42883"},
		{NewHostPrefixOperator("@@", "p_t", "text").WithNegator("~"), "42P13"},
		// The function takes exactly the operand type.
		{NewHostPrefixOperator("@@", "p_t", "i64"), "42883"},
		{NewHostPrefixOperator("@@", "p_t", "nosuch"), "42704"},
	} {
		if got := state(b.RegisterOperator(c.op)); got != c.want {
			t.Errorf("%s %s(%s): got %q, want %q", c.op.symbol, c.op.function, c.op.right, got, c.want)
		}
	}
	text, _ := b.sigType("text")
	tilde := b.operators[b.hostOperatorIndex("~", hostSigType{}, text, true)]
	bang := b.operators[b.hostOperatorIndex("!!", hostSigType{}, text, true)]
	if tilde.negator != "!!" || bang.negator != "~" || !tilde.prefix || bang.selectivity != SelectivityMatching {
		t.Errorf("negator link: ~ %+v, !! %+v", tilde, bang)
	}
	if b.hostOperatorIndex("~", text, text, false) >= 0 {
		t.Error("a prefix operator was found as a binary one")
	}
}

func TestHostPrefixOperatorResolves(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	up := func(_ *HostContext, a []Value) (Value, error) {
		var s string
		_ = a[0].Scan(&s)
		return TextValue("<" + s + ">"), nil
	}
	if err := b.RegisterFunction(NewHostFunction("wrap", []string{"text"}, "text", up).WithVolatility(VolatilityImmutable)); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterOperator(NewHostPrefixOperator("-", "wrap", "text")); err != nil {
		t.Fatal(err)
	}
	s := dbExt(t, b.Build())
	for _, c := range []struct{ sql, want string }{
		{"SELECT - 'a'::text", "<a>"},
		{"SELECT - 5::i64", "-5"},
		{"SELECT - - 'a'::text", "<<a>>"},
	} {
		if v := oneVal(t, s, c.sql); v.String() != c.want {
			t.Errorf("%s: %v, want %s", c.sql, v, c.want)
		}
	}
}
