package jed

import (
	"reflect"
	"testing"
)

// TestOperatorMemoAgrees holds that matchBinaryOperator's memo restates the matcher's own answer:
// every reserved binary symbol over every pair of built-in scalar operand types, asked twice (the
// second answer read from the memo), answers as the uncached matcher does.
func TestOperatorMemoAgrees(t *testing.T) {
	tier := builtinTier()
	var types []resolvedType
	for _, st := range []scalarType{
		scalarInt16, scalarInt32, scalarInt64, scalarDecimal, scalarFloat32, scalarFloat64, scalarBool,
		scalarText, scalarBpchar, scalarBytea, scalarTimestamp, scalarTimestamptz, scalarDate,
		scalarTime, scalarInterval, scalarJson, scalarJsonb, scalarJsonPath,
	} {
		types = append(types, resolvedTypeOf(st))
	}
	types = append(types, uuidRT)
	ops, _ := tier.operatorRegistrations()
	seen := map[string]bool{}
	asked := 0
	for i := range ops {
		if ops[i].prefix || seen[ops[i].symbol] {
			continue
		}
		seen[ops[i].symbol] = true
		for _, lt := range types {
			for _, rt := range types {
				want, wm := tier.matchBinaryOperatorUncached(ops[i].symbol, lt, rt)
				for pass := 0; pass < 2; pass++ {
					got, gm := tier.matchBinaryOperator(ops[i].symbol, lt, rt)
					if gm != wm || !reflect.DeepEqual(got, want) {
						t.Fatalf("%s %s %s (pass %d): memo %v %+v, matcher %v %+v", rtName(lt), ops[i].symbol, rtName(rt), pass, gm, got, wm, want)
					}
				}
				asked++
			}
		}
	}
	t.Logf("%d operator questions agree", asked)
}
