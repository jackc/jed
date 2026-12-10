package jed

import (
	"fmt"
	"testing"
)

// The cast registry (spec/design/layout-classes.md §13.9).

// builtinCastTypes is every built-in scalar type: the preloaded types the registry's preloaded
// entries name.
var builtinCastTypes = []string{
	"i16", "i32", "i64", "decimal", "f32", "f64", "boolean", "text", "bpchar", "bytea", "uuid",
	"timestamp", "timestamptz", "date", "time", "interval", "json", "jsonb", "jsonpath",
}

// TestCastRegistryMatchesTheEngine pins §13.9 item 3: over every ordered pair of built-in scalar
// types, the cast the engine admits in each context is exactly the registry's preloaded entry.
// Explicit is CAST of a non-literal operand; assignment is a store, by INSERT … SELECT and by UPDATE
// (both must agree); implicit is unification, a CASE in either arm order whose result is the target
// (the conversion the implicit sites make without a written cast). A jsonpath target has no column,
// so it has no store to probe; casts.toml lists no assignment cast to it.
func TestCastRegistryMatchesTheEngine(t *testing.T) {
	t.Parallel()
	cols := ""
	for _, n := range builtinCastTypes {
		if n != "jsonpath" {
			cols += fmt.Sprintf(", c_%s %s", n, n)
		}
	}
	s := dbExt(t, NewEnvironment(), "CREATE TABLE t (id i32 PRIMARY KEY"+cols+")")
	operand := func(n string) string {
		if n == "jsonpath" {
			return "(c_text::jsonpath)"
		}
		return "c_" + n
	}
	admits := func(sql string) bool {
		_, err := queryOutcome(s, sql, nil)
		return err == nil
	}
	reg := s.engine.hostRegistry()
	for _, a := range builtinCastTypes {
		for _, b := range builtinCastTypes {
			if a == b {
				continue
			}
			from, _ := scalarTypeFromName(a)
			to, _ := scalarTypeFromName(b)
			entry, ok := reg.lookupCast(scalarSig(from), scalarSig(to))
			if ok && !entry.preloaded() {
				t.Fatalf("%s -> %s: a registered entry in an environment that registers none", a, b)
			}
			if nilEntry, nilOK := (*hostRegistry)(nil).lookupCast(scalarSig(from), scalarSig(to)); nilOK != ok || nilEntry != entry {
				t.Errorf("%s -> %s: the environment's registry and the preloaded entries disagree", a, b)
			}
			want := func(ctx CastContext) bool { return ok && entry.appliesIn(ctx) }

			if got := admits(fmt.Sprintf("SELECT CAST(%s AS %s) FROM t", operand(a), b)); got != want(CastExplicit) {
				t.Errorf("%s -> %s explicit: engine admits %v, registry %v", a, b, got, want(CastExplicit))
			}
			if b != "jsonpath" {
				ins := admits(fmt.Sprintf("INSERT INTO t (id, c_%s) SELECT 1, %s FROM t", b, operand(a)))
				upd := admits(fmt.Sprintf("UPDATE t SET c_%s = %s", b, operand(a)))
				if ins != want(CastAssignment) || upd != want(CastAssignment) {
					t.Errorf("%s -> %s assignment: INSERT … SELECT %v, UPDATE %v, registry %v", a, b, ins, upd, want(CastAssignment))
				}
			} else if want(CastAssignment) {
				t.Errorf("%s -> jsonpath: an assignment entry to a type with no store", a)
			}
			implicit := false
			for _, q := range []string{
				fmt.Sprintf("SELECT CASE WHEN id = 1 THEN %s ELSE %s END FROM t", operand(a), operand(b)),
				fmt.Sprintf("SELECT CASE WHEN id = 1 THEN %s ELSE %s END FROM t", operand(b), operand(a)),
			} {
				if out, err := queryOutcome(s, q, nil); err == nil && out.ColumnTypes[0] == to.CanonicalName() {
					implicit = true
				}
			}
			if implicit != want(CastImplicit) {
				t.Errorf("%s -> %s implicit: engine unifies %v, registry %v", a, b, implicit, want(CastImplicit))
			}
		}
	}
}

// TestCastRegistryHoldsRegisteredCasts: a registered cast is an entry of the same registry, beside
// the preloaded ones, with its declared coercion cost.
func TestCastRegistryHoldsRegisteredCasts(t *testing.T) {
	t.Parallel()
	b := kernelTypesBuilder(t)
	if err := b.RegisterFunction(NewHostFunction("m2d", []string{"money"}, "decimal", func(_ *HostContext, a []Value) (Value, error) { return DecimalValue(Decimal{}), nil })); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterCast(NewHostCast("money", "numeric", "m2d", CastImplicit).WithCost(4)); err != nil {
		t.Fatal(err)
	}
	reg := b.Build().hosts
	e, ok := reg.lookupCast(hostSig(reg.typesByName["money"]), scalarSig(scalarDecimal))
	if !ok || e.preloaded() || e.context != CastImplicit || reg.function(e.host.fn).name != "m2d" || e.host.cost != 4 {
		t.Fatalf("money -> decimal = %+v, %v; want the registered implicit cast m2d at cost 4", e, ok)
	}
	if p, ok := reg.lookupCast(scalarSig(scalarInt16), scalarSig(scalarInt32)); !ok || !p.preloaded() || p.context != CastImplicit {
		t.Fatalf("i16 -> i32 = %+v, %v; want the preloaded implicit entry", p, ok)
	}
}
