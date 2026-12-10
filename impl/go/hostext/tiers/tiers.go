// Package tiers is jed's test extension for component order (spec/design/builtin-registration.md
// D1, §8 item 10; host-types.md §11.2): two components, Early then Late, that overload the same
// names, so the corpus can show how resolution ranks candidates across components — the cheapest
// candidate of all wins, a cost tie goes to the earlier component, and a call with unknown-typed
// arguments is decided by the earliest component that has a candidate. It has no PostgreSQL
// counterpart.
package tiers

import (
	jed "github.com/jackc/jed/impl/go"
)

// Early and Late are the two components, registered in this order.
const (
	Early = "jed.example/tiers-early"
	Late  = "jed.example/tiers-late"
)

// tagged is a function returning tag whatever its arguments, NULL ones included (non-strict), so a
// call shows which overload it resolved to.
func tagged(name string, args []string, tag string) *jed.HostFunction {
	return jed.NewHostFunction(name, args, "text", func(_ *jed.HostContext, _ []jed.Value) (jed.Value, error) {
		return jed.TextValue(tag), nil
	}).WithVolatility(jed.VolatilityImmutable).WithStrict(false)
}

// Register adds, in the component Early:
//
//   - tier_pick(i64), tier_exact(i64), tier_amb(i32), tier_amb(i64), tier_tie(i32, i64) and
//     tier_lr(i32, i64), each → text returning "early <its argument types>" (comma-separated), and
//   - the operator `<~>` (i32, i64) via tier_lr;
//
// then, in the component Late:
//
//   - tier_pick(text), tier_exact(i32), tier_amb(text), tier_tie(i64, i32) and tier_rl(i64, i32),
//     each → text returning "late <its argument types>", and
//   - the operator `<~>` (i64, i32) via tier_rl.
//
// Every function is immutable and non-strict, with cost 1.
func Register(b *jed.EnvironmentBuilder) error {
	if err := b.Component(Early, func(b *jed.EnvironmentBuilder) error {
		for _, f := range []*jed.HostFunction{
			tagged("tier_pick", []string{"i64"}, "early i64"),
			tagged("tier_exact", []string{"i64"}, "early i64"),
			tagged("tier_amb", []string{"i32"}, "early i32"),
			tagged("tier_amb", []string{"i64"}, "early i64"),
			tagged("tier_tie", []string{"i32", "i64"}, "early i32,i64"),
			tagged("tier_lr", []string{"i32", "i64"}, "early i32,i64"),
		} {
			if err := b.RegisterFunction(f); err != nil {
				return err
			}
		}
		return b.RegisterOperator(jed.NewHostOperator("<~>", "tier_lr", "i32", "i64"))
	}); err != nil {
		return err
	}
	return b.Component(Late, func(b *jed.EnvironmentBuilder) error {
		for _, f := range []*jed.HostFunction{
			tagged("tier_pick", []string{"text"}, "late text"),
			tagged("tier_exact", []string{"i32"}, "late i32"),
			tagged("tier_amb", []string{"text"}, "late text"),
			tagged("tier_tie", []string{"i64", "i32"}, "late i64,i32"),
			tagged("tier_rl", []string{"i64", "i32"}, "late i64,i32"),
		} {
			if err := b.RegisterFunction(f); err != nil {
				return err
			}
		}
		return b.RegisterOperator(jed.NewHostOperator("<~>", "tier_rl", "i64", "i32"))
	})
}
