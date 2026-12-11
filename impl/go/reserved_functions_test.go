package jed

import (
	"testing"
)

// TestReservedFunctionEntries checks the reserved component's scalar function registrations
// (registerReservedFunctions, builtin-registration.md §7 step 6c item 3): every argument type tuple
// of every function row an engine kernel implements is admitted by exactly one registration of the
// row's name and arity, which names the row's kernel at that tuple and has the row's facts; and every
// registration is in the reserved component.
func TestReservedFunctionEntries(t *testing.T) {
	tier := builtinTier()
	entries, _ := tier.scalarRegistrations()
	if len(entries) == 0 {
		t.Fatal("no reserved function registrations")
	}
	for i := range entries {
		e := &entries[i]
		if e.component != "" || e.ekernel == nil {
			t.Errorf("reserved function %s: component %q, kernel %v", e.name, e.component, e.ekernel)
		}
	}
	tuples := 0
	for _, o := range tier.operators {
		if o.Kind != "function" || len(o.kernels) == 0 {
			continue
		}
		for _, tys := range rowTuples(o) {
			tuples++
			rk := o.kernelAt(tys)
			var found []*hostFuncEntry
			for _, id := range tier.functionEntries(o.Name) {
				e := &entries[id]
				if entryAdmitsExactly(e, tys) {
					found = append(found, e)
				}
			}
			if len(found) != 1 {
				t.Errorf("%s at %v: %d reserved registrations admit it", o.Name, tys, len(found))
				continue
			}
			e := found[0]
			if e.ekernel != rk.kernel {
				t.Errorf("%s at %v: registration names %s, the row binds %s", o.Name, tys, e.ekernel.name, rk.kernel.name)
			}
			if volatilityName(e.volatility) != o.Volatility || e.strict != (o.Null == "propagates") {
				t.Errorf("%s at %v: registration facts (%s, strict %v) differ from the row's (%s, %s)", o.Name, tys,
					volatilityName(e.volatility), e.strict, o.Volatility, o.Null)
			}
			if e.generic() && e.rule.kind == resultFixed && e.rule.fixed.ctype != nil {
				// A fixed container result (string_to_array → text[]) is the row's.
				if got := e.rule.fixed.name(); got != o.Result {
					t.Errorf("%s at %v: registration returns %s, the row %s", o.Name, tys, got, o.Result)
				}
				continue
			}
			var want resolvedType
			if be := scalarlessBuiltinNamed(o.Result); be != nil {
				// A scalarless built-in result (uuid) is its entry.
				want = resolvedType{kind: rtHost, host: be}
			} else {
				want = resolvedTypeOf(scalarResultType(o.Result, tys))
			}
			if got := reservedResult(e, tys); !resolvedTypeEqual(got, want) {
				t.Errorf("%s at %v: registration returns %s, the row %s", o.Name, tys, rtName(got), rtName(want))
			}
		}
	}
	if tuples == 0 {
		t.Fatal("no function row tuples checked")
	}
}

// slotMembers is the types a catalog slot admits as written: a role group's members, or the one
// non-role type the slot names (builtin-registration.md §7 step 6c item 6b).
func slotMembers(slot string) []hostSigType {
	if e := typeSlotEntries[slot]; e != nil {
		return []hostSigType{hostSig(e)}
	}
	return familyMembers(slot)
}

// rowTuples is every argument type tuple of function row o: the cross product of its slots'
// member types.
func rowTuples(o *operatorDesc) [][]resolvedType {
	out := [][]resolvedType{nil}
	for _, fam := range o.ArgFamilies {
		var next [][]resolvedType
		for _, prefix := range out {
			for _, st := range slotMembers(fam) {
				next = append(next, append(append([]resolvedType(nil), prefix...), st.resolved()))
			}
		}
		out = next
	}
	return out
}
