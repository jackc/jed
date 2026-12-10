package jed

// Go-only tests for operator, aggregate and cast definitions (builtin-registration.md D12 item 7,
// step D12b) that the corpus cannot express: the entries' bytes and their corruption at load, and a
// file opening in an environment that lacks a definition's function. Behavior is the corpus's
// (ddl/create_operator_jed.test, create_aggregate_jed.test, create_cast_jed.test and their siblings).

import (
	"bytes"
	"reflect"
	"sync"
	"testing"
)

var (
	operatorEnvOnce sync.Once
	operatorEnv     *Environment
)

// operatorGoldenEnv is goldenEnv's bundles plus the host function json_len(json) → i64 (its text's
// byte length) that backs operator_table.jed's cast.
func operatorGoldenEnv() *Environment {
	operatorEnvOnce.Do(func() {
		b := NewEnvironmentBuilder()
		if err := b.LoadUnicodeData(readSpecFixture("collation/fixtures/unicode.jucd")); err != nil {
			panic(err)
		}
		if err := b.LoadTimeZoneData(readSpecFixture("tz/fixtures/tzdata.jtz")); err != nil {
			panic(err)
		}
		f := NewHostFunction("json_len", []string{"json"}, "i64", func(_ *HostContext, a []Value) (Value, error) {
			return IntValue(int64(len(a[0].String()))), nil
		}).WithVolatility(VolatilityImmutable).WithComponentID("jed.test/json_len")
		if err := b.RegisterFunction(f); err != nil {
			panic(err)
		}
		operatorEnv = b.Build()
	})
	return operatorEnv
}

// operatorTableDB exercises operator, aggregate and cast definitions (format v77–v78, v81, catalog
// groups 12–14, spec/fileformat/format.md *Operator entry*, *Aggregate entry*, *Cast entry*): a binary
// operator with a commutator, a prefix operator, an aggregate without and one with a final function
// and an initial condition, one over * and one with a moving implementation, a moving initial
// condition and a combine function, a hypothetical-set ordered-set aggregate, and an assignment cast
// over a host function.
func operatorTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, operatorGoldenEnv()), SessionOptions{})
	run(t, db, "CREATE FUNCTION add8(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_add'")
	run(t, db, "CREATE FUNCTION neg8(i64) RETURNS i64 LANGUAGE internal AS 'int64_neg'")
	run(t, db, "CREATE FUNCTION sub8(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_sub'")
	run(t, db, "CREATE OPERATOR ### (FUNCTION = add8, LEFTARG = i64, RIGHTARG = i64, COMMUTATOR = ###)")
	run(t, db, "CREATE OPERATOR !! (FUNCTION = neg8, RIGHTARG = i64)")
	run(t, db, "CREATE AGGREGATE s1(i64) (SFUNC = add8, STYPE = i64)")
	run(t, db, "CREATE AGGREGATE s2(i64) (SFUNC = add8, STYPE = i64, FINALFUNC = neg8, INITCOND = '10')")
	run(t, db, "CREATE AGGREGATE s0(*) (SFUNC = neg8, STYPE = i64, INITCOND = '1')")
	run(t, db, "CREATE AGGREGATE s3(i64) (SFUNC = add8, STYPE = i64, COMBINEFUNC = add8, MSFUNC = add8, MINVFUNC = sub8, MSTYPE = i64, MFINALFUNC = neg8, MINITCOND = '0')")
	run(t, db, "CREATE AGGREGATE s4(i64 ORDER BY i64) (SFUNC = add8, STYPE = i64, FINALFUNC = add8, INITCOND = '0', HYPOTHETICAL)")
	// The cast entry between two built-in types that cast ownership now refuses (CREATE CAST is 42501,
	// builtin-registration.md D1): written directly, so the fixture keeps its bytes. A loaded one is
	// kept and never applied (bindCasts).
	run(t, db, "BEGIN")
	db.engine.working().putCast(&castDef{Source: "json", Target: "i64", Function: "json_len", Context: CastAssignment})
	run(t, db, "COMMIT")
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, n i64)")
	run(t, db, "INSERT INTO t VALUES (1, 2)")
	return db
}

// The entries' bodies in operator_table.jed (format.md *Operator entry*, *Aggregate entry*, *Cast
// entry*).
var (
	// ###(i64,i64): symbol, left, right, function add8, commutator ###, no negator, restrict opaque.
	hashOperEntry = []byte("\x00\x03###\x00\x03i64\x00\x03i64\x00\x04add8\x00\x03###\x00\x00\x00")
	// s2(i64): name, one argument i64, sfunc add8, stype i64, finalfunc neg8, flags 1, initcond "10".
	s2AggEntry = []byte("\x00\x02s2\x00\x01\x00\x03i64\x00\x04add8\x00\x03i64\x00\x04neg8\x01\x00\x00\x00\x0210")
	// s0(): name, no arguments, sfunc neg8, stype i64, no finalfunc, flags 1, initcond "1".
	s0AggEntry = []byte("\x00\x02s0\x00\x00\x00\x04neg8\x00\x03i64\x00\x00\x01\x00\x00\x00\x011")
	// s3(i64): name, one argument i64, sfunc add8, stype i64, no finalfunc, flags 2|4|8, the moving
	// add8, sub8, i64, neg8, minitcond "0", combinefunc add8.
	s3AggEntry = []byte("\x00\x02s3\x00\x01\x00\x03i64\x00\x04add8\x00\x03i64\x00\x00\x0e" +
		"\x00\x04add8\x00\x04sub8\x00\x03i64\x00\x04neg8\x00\x00\x00\x010\x00\x04add8")
	// s4(i64 ORDER BY i64): name, two arguments i64 i64, sfunc add8, stype i64, finalfunc add8, flags
	// 1|16|32 (initcond, ordered-set, hypothetical), initcond "0", one direct argument.
	s4AggEntry = []byte("\x00\x02s4\x00\x02\x00\x03i64\x00\x03i64\x00\x04add8\x00\x03i64\x00\x04add8\x31\x00\x00\x00\x010\x00\x01")
	// x(i64 ORDER BY i64) (… FINALFUNC = fin, FINALFUNC_EXTRA): flags 16|64 (ordered-set,
	// finalfunc_extra), one direct argument.
	xAggEntry = []byte("\x00\x01x\x00\x02\x00\x03i64\x00\x03i64\x00\x04add8\x00\x03i64\x00\x03fin\x50\x00\x01")
	// json,i64: source, target, function json_len, context assignment.
	jsonCastEntry = []byte("\x00\x04json\x00\x03i64\x00\x08json_len\x01")
)

func TestDefinitionEntryBodies(t *testing.T) {
	ten := "10"
	if got := operEntryBody(&operDef{Name: "###", Left: "i64", Right: "i64", Function: "add8", Commutator: "###"}); !bytes.Equal(got, hashOperEntry) {
		t.Fatalf("operator entry: % x", got)
	}
	if got := aggEntryBody(&aggDef{Name: "s2", Args: []string{"i64"}, SFunc: "add8", SType: "i64", FinalFunc: "neg8", InitCond: &ten}); !bytes.Equal(got, s2AggEntry) {
		t.Fatalf("aggregate entry: % x", got)
	}
	zero, one := "0", "1"
	if got := aggEntryBody(&aggDef{Name: "s0", SFunc: "neg8", SType: "i64", InitCond: &one}); !bytes.Equal(got, s0AggEntry) {
		t.Fatalf("star aggregate entry: % x", got)
	}
	if got := aggEntryBody(&aggDef{Name: "s3", Args: []string{"i64"}, SFunc: "add8", SType: "i64", MSFunc: "add8", MInvFunc: "sub8", MSType: "i64", MFinalFunc: "neg8", MInitCond: &zero, CombineFunc: "add8"}); !bytes.Equal(got, s3AggEntry) {
		t.Fatalf("moving aggregate entry: % x", got)
	}
	if got := aggEntryBody(&aggDef{Name: "s4", Args: []string{"i64", "i64"}, SFunc: "add8", SType: "i64", FinalFunc: "add8", InitCond: &zero, OrderedSet: true, NumDirect: 1, Hypothetical: true}); !bytes.Equal(got, s4AggEntry) {
		t.Fatalf("hypothetical-set aggregate entry: % x", got)
	}
	x := &aggDef{Name: "x", Args: []string{"i64", "i64"}, SFunc: "add8", SType: "i64", FinalFunc: "fin", OrderedSet: true, NumDirect: 1, FinalExtra: true}
	if got := aggEntryBody(x); !bytes.Equal(got, xAggEntry) {
		t.Fatalf("FINALFUNC_EXTRA aggregate entry: % x", got)
	}
	if back, err := decodeAggEntry("x(i64,i64)", xAggEntry); err != nil || !reflect.DeepEqual(back, x) {
		t.Fatalf("FINALFUNC_EXTRA aggregate entry decodes to %+v, %v", back, err)
	}
	if got := castEntryBody(&castDef{Source: "json", Target: "i64", Function: "json_len", Context: CastAssignment}); !bytes.Equal(got, jsonCastEntry) {
		t.Fatalf("cast entry: % x", got)
	}
	image := fixture(t, "operator_table.jed")
	for _, e := range [][]byte{hashOperEntry, s2AggEntry, s0AggEntry, s3AggEntry, s4AggEntry, jsonCastEntry} {
		if !bytes.Contains(image, e) {
			t.Fatalf("operator_table.jed holds no entry % x", e)
		}
	}
}

// A corrupt operator, aggregate or cast entry is XX001 at load: an unknown selectivity class, flag
// bit or context, a body that ends early or runs past its fields, or a key that is not the
// definition's.
func TestDefinitionEntryCorruptionIsRejected(t *testing.T) {
	patched := func(entry []byte, patch map[int]byte) []byte {
		image := fixture(t, "operator_table.jed")
		at := bytes.Index(image, entry)
		if at < 0 {
			t.Fatalf("locate the entry % x", entry)
		}
		for offset, b := range patch {
			image[at+offset] = b
		}
		refreshGoldenPageCRC(image, at)
		return image
	}
	for _, c := range []struct {
		what  string
		entry []byte
		patch map[int]byte
	}{
		{"an unknown selectivity class", hashOperEntry, map[int]byte{28: 3}},
		{"an operator key that is not the definition's", hashOperEntry, map[int]byte{2: '@'}},
		{"an operator field past the body", hashOperEntry, map[int]byte{27: 9}},
		{"an unknown aggregate flag bit", s2AggEntry, map[int]byte{28: 3}},
		{"an aggregate body past its fields", s2AggEntry, map[int]byte{28: 0}},
		{"an aggregate key that is not the definition's", s2AggEntry, map[int]byte{3: '3'}},
		{"an unknown aggregate flag bit (v78)", s3AggEntry, map[int]byte{24: 0x1e}},
		{"a moving initial condition without a moving implementation", s3AggEntry, map[int]byte{24: 0x0c}},
		{"a moving field past the body", s3AggEntry, map[int]byte{26: 0x40}},
		{"a combine function past the body", s3AggEntry, map[int]byte{54: 9}},
		{"a star aggregate's key given an argument", s0AggEntry, map[int]byte{5: 1}},
		{"an unknown aggregate flag bit (v81)", s4AggEntry, map[int]byte{33: 0xb1}},
		{"a hypothetical aggregate that is not ordered-set", s4AggEntry, map[int]byte{33: 0x21, 39: 0, 40: 0}},
		{"an ordered-set aggregate without an aggregated argument", s4AggEntry, map[int]byte{40: 2}},
		{"an ordered-set aggregate's fields past the body", s4AggEntry, map[int]byte{33: 0x10}},
		{"an unknown cast context", jsonCastEntry, map[int]byte{21: 3}},
		{"a cast key that is not the definition's", jsonCastEntry, map[int]byte{8: 'u'}},
	} {
		_, err := loadEngine(patched(c.entry, c.patch), operatorGoldenEnv())
		var ee *EngineError
		if err == nil || !asEngineError(err, &ee) || ee.Code() != "XX001" {
			t.Fatalf("%s: want XX001, got %v", c.what, err)
		}
	}
	e, err := loadEngine(patched(hashOperEntry, nil), operatorGoldenEnv())
	if err != nil {
		t.Fatalf("unpatched operator_table.jed: %v", err)
	}
	if got := queryJoinedInternal(t, e, "SELECT 1 ### 2, !! 3, (SELECT s1(n) FROM t), (SELECT s2(n) FROM t), (SELECT s0(*) FROM t), (SELECT s3(n) FROM t), (SELECT s3(n) OVER (ROWS BETWEEN CURRENT ROW AND CURRENT ROW) FROM t), (SELECT s4(5) WITHIN GROUP (ORDER BY n) FROM t)"); got != "3|-3|2|-12|-1|2|-2|7" {
		t.Fatalf("golden uses: got %s", got)
	}
}

// A file opens in an environment without a definition's function: the definition stays in the
// catalog (jed_casts lists it) and SQL finds no such cast; the operators and aggregates over its
// definitions still work.
func TestDefinitionWithoutItsFunction(t *testing.T) {
	e, err := loadEngine(fixture(t, "operator_table.jed"), goldenEnv())
	if err != nil {
		t.Fatal(err)
	}
	if got := queryJoinedInternal(t, e, "SELECT 1 ### 2, (SELECT s2(n) FROM t), (SELECT count(*) FROM jed_casts)"); got != "3|-12|1" {
		t.Fatalf("got %s", got)
	}
	if code := paramErrCode(t, e, "SELECT CAST('[1]'::json AS i64)"); code != "0A000" {
		t.Fatalf("a cast whose function is missing: got %s, want 0A000", code)
	}
}
