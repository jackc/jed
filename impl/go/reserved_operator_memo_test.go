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
		scalarText, scalarBpchar, scalarTimestamp, scalarTimestamptz, scalarDate,
		scalarTime, scalarInterval,
	} {
		types = append(types, resolvedTypeOf(st))
	}
	types = append(types, uuidRT, byteaRT, jsonRT, jsonbRT, jsonpathRT)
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

// TestOperatorMemoKeysScalarless holds that an operator over a built-in type with no scalar member
// (uuid, bytea, json, jsonb, jsonpath) is memoized as a scalar one is, so a planned `uuid = uuid`
// does not re-run the matcher, its key naming the type; a host-registered type is not memoized.
func TestOperatorMemoKeysScalarless(t *testing.T) {
	for _, rt := range []resolvedType{uuidRT, byteaRT, jsonRT, jsonbRT, jsonpathRT} {
		if _, ok := operatorMemoKeyOf("=", rt, rt); !ok {
			t.Fatalf("%s = %s is not memoized", rtName(rt), rtName(rt))
		}
	}
	if k, _ := operatorMemoKeyOf("=", uuidRT, byteaRT); k.lb != "uuid" || k.rb != "bytea" {
		t.Fatalf("a scalarless operand's key does not name its type: %+v", k)
	}
	host := &hostTypeEntry{name: "uuid", scalar: scalarNone}
	if _, ok := operatorMemoKeyOf("=", resolvedType{kind: rtHost, host: host}, uuidRT); ok {
		t.Fatal("a host-registered operand is memoized")
	}
}
