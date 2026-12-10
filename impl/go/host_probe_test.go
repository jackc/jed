package jed

import (
	"fmt"
	"reflect"
	"testing"
)

// TestProbeRewindRestoresResolutionState pins the probe invariant (probeMark): a probe that does not
// apply leaves the parameter state exactly as it found it — every field resolution writes, including
// the slices it writes in place — and a mark rewound twice restores the same state both times.
func TestProbeRewindRestoresResolutionState(t *testing.T) {
	t.Parallel()
	i32 := scalarColType(scalarInt32)
	frame := &planFrame{}
	p := &paramTypes{frame: frame}
	if err := p.noteCol(0, &i32); err != nil {
		t.Fatal(err)
	}
	p.castOperands = []castOperandSlot{{depth: 2}}
	p.timezoneDeps = timeZoneDeps{Zones: []timeZoneDep{{Name: "b"}}}
	type snapshot struct {
		Types      []colType
		Cast       []castOperandSlot
		Flags      [4]bool
		Zones      timeZoneDeps
		FrameTypes []colType
		FrameFlags [2]bool
	}
	deref := func(ts []*colType) []colType {
		var out []colType
		for _, t := range ts {
			if t == nil {
				out = append(out, colType{Name: "<nil>"})
				continue
			}
			out = append(out, *t)
		}
		return out
	}
	snap := func() snapshot {
		return snapshot{
			Types: deref(p.types), Cast: append([]castOperandSlot(nil), p.castOperands...),
			Flags:      [4]bool{p.uncacheable, p.nonimmutable, p.attemptUnsafe, p.lastSubqueryAttemptSafe},
			Zones:      timeZoneDeps{Dynamic: p.timezoneDeps.Dynamic, Zones: append([]timeZoneDep(nil), p.timezoneDeps.Zones...)},
			FrameTypes: deref(frame.types), FrameFlags: [2]bool{frame.sensitive, frame.nullRead},
		}
	}
	before := snap()
	m := markProbe(nil, p)
	for round := 0; round < 2; round++ {
		// What a probe's resolution may write: a widened and a new parameter type (in place), the
		// enclosing CAST's operand slot (in place), the plan flags, a zone dependency (sorted in place)
		// and the frame's observations.
		i64 := scalarColType(scalarInt64)
		if err := p.noteCol(0, &i64); err != nil {
			t.Fatal(err)
		}
		if err := p.noteCol(2, &i64); err != nil {
			t.Fatal(err)
		}
		p.castOperands[0].ty, p.castOperands[0].seen = resolvedTypeOf(scalarInt64), true
		p.uncacheable, p.nonimmutable, p.attemptUnsafe, p.lastSubqueryAttemptSafe = true, true, true, true
		p.timezoneDeps.merge(timeZoneDeps{Dynamic: true, Zones: []timeZoneDep{{Name: "a"}}})
		frame.value(0)
		frame.isNull(0)
		rewindProbe(nil, p, m)
		if got := snap(); !reflect.DeepEqual(got, before) {
			t.Fatalf("rewind %d:\n got %+v\nwant %+v", round+1, got, before)
		}
	}
}

// TestHostJSONFamilySignatures: json, jsonb and jsonpath are preloaded types, so a host function may
// return one and a host operator or aggregate may take one (host-types.md §2.2): the corpus's
// layouts functions (types/host_json_args_jed.test) take them as arguments; here the other sites.
func TestHostJSONFamilySignatures(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	for _, f := range []*HostFunction{
		NewHostFunction("mk_jsonb", []string{"i64"}, "jsonb", func(_ *HostContext, a []Value) (Value, error) {
			n, err := jsonbIn(`{"a": 1, "b": [1, 2]}`)
			return JSONBValue(n), err
		}),
		NewHostFunction("mk_json", []string{"i64"}, "json", func(_ *HostContext, a []Value) (Value, error) {
			return JSONValue(`{"a":  1}`), nil
		}),
		NewHostFunction("mk_path", []string{"i64"}, "jsonpath", func(_ *HostContext, a []Value) (Value, error) {
			return JSONPathValue(`$."a"`), nil
		}),
		NewHostFunction("jb_plus", []string{"jsonb", "i64"}, "i64", func(_ *HostContext, a []Value) (Value, error) {
			var n JSONNode
			if err := a[0].Scan(&n); err != nil {
				return Value{}, err
			}
			return IntValue(int64(len(n.Arr)) + a[1].num), nil
		}),
	} {
		if err := b.RegisterFunction(f.WithVolatility(VolatilityImmutable)); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.RegisterOperator(NewHostOperator("+", "jb_plus", "jsonb", "i64")); err != nil {
		t.Fatal(err)
	}
	agg := NewHostAggregate("jb_count", []string{"jsonb"}, "i64", "i64", func(_ *HostContext, st Value, _ []Value) (Value, error) {
		return IntValue(st.num + 1), nil
	}).WithInitial(IntValue(0))
	if err := b.RegisterAggregate(agg); err != nil {
		t.Fatal(err)
	}
	s := dbExt(t, b.Build(), "CREATE TABLE j (id i64 PRIMARY KEY, b jsonb, a json)",
		"INSERT INTO j VALUES (1, '[1, 2]', '[3]'), (2, '{}', NULL)")
	for _, c := range []struct{ sql, want string }{
		{"SELECT mk_jsonb(1) -> 'b', jsonb_typeof(mk_jsonb(1))", "[[[1, 2] object]]"},
		{"SELECT mk_json(1), mk_json(1) -> 'a'", `[[{"a":  1} 1]]`},
		{`SELECT jsonb_path_query_first('{"a": 2}', mk_path(1))`, "[[2]]"},
		{"SELECT b + 1 FROM j ORDER BY id", "[[3] [1]]"},
		{"SELECT '[7]' + 1, '[7]'::jsonb + 2", "[[2 3]]"},
		{"SELECT jb_count(b), jb_count(a::jsonb), jb_count('[1]') FROM j", "[[2 1 2]]"},
	} {
		o, err := queryOutcome(s, c.sql, nil)
		if err != nil {
			t.Errorf("%s: %v", c.sql, err)
			continue
		}
		if got := fmt.Sprint(o.Rows); got != c.want {
			t.Errorf("%s = %s, want %s", c.sql, got, c.want)
		}
	}
	run(t, s, "INSERT INTO j SELECT 3, mk_jsonb(1), mk_json(1)")
	if o, err := queryOutcome(s, "SELECT b, a FROM j WHERE id = 3", nil); err != nil || fmt.Sprint(o.Rows) != `[[{"a": 1, "b": [1, 2]} {"a":  1}]]` {
		t.Errorf("stored host results = %v, %v", o.Rows, err)
	}
}
