package jed

import (
	"fmt"
	"slices"
	"testing"
)

// Only the prefetch slot can distinguish direct decoding from a batch
// that built a temporary Value column for each input.
func TestHostPackedLaneGather(t *testing.T) {
	t.Parallel()
	types := []hostSigType{
		scalarSig(scalarInt16), scalarSig(scalarInt32), scalarSig(scalarInt64),
		scalarSig(scalarFloat32), scalarSig(scalarFloat64), scalarSig(scalarBool),
		hostSig(uuidHostType), scalarSig(scalarText),
	}
	var cols []colType
	var args []*rExpr
	for i, sig := range types {
		cols = append(cols, sig.colType())
		args = append(args, &rExpr{kind: reColumn, index: i})
	}
	// Also read a narrower column into a wider lane and repeat a parameter.
	types = append(types, scalarSig(scalarInt64), scalarSig(scalarText))
	args = append(args, &rExpr{kind: reColumn, index: 0}, &rExpr{kind: reParam})
	const n = 32
	rows, keys := make([]storedRow, n), make([][]byte, n)
	for i := range rows {
		keys[i] = []byte{byte(i)}
		u := make([]byte, 16)
		u[0] = byte(i)
		rows[i] = storedRow{
			IntValue(int64(i - 16)), IntValue(int64(16 - i)), IntValue(1<<62 + int64(i)),
			Float32Value(float32(i) + 0.25), Float64Value(-float64(i) - 0.25), BoolValue(i%2 != 0),
			UUIDValue(u), TextValue(fmt.Sprintf("row%d", i)),
		}
		if i > 2 && i%3 == 0 {
			rows[i][i/3%len(cols)] = NullValue()
		}
	}
	const ps = 8192
	var ovf []dirtyPage
	payload, err := encodeLeafPAX(cols, 0, keys, rows, plainSealer(ps), func() uint32 { panic("overflow") }, &ovf, &chainSource{}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	page := makePage(ps, pageLeaf, n, 0, payload)
	original := slices.Clone(page)
	node, err := decodeLeafNode(page, plainRef(2), cols, nil, sharedLeafBlock)
	if err != nil {
		t.Fatal(err)
	}
	hf := &hostFuncEntry{name: "packed", argTypes: types, result: scalarSig(scalarInt32), cost: 2, perByte: 3}
	hf.laneArgs, hf.laneResult, err = resolveLaneForms(hf.name, types, hf.result)
	if err != nil {
		t.Fatal(err)
	}
	db := &engine{session: sessionState{env: &Environment{}}}
	env := &evalEnv{exec: db, params: []Value{TextValue("parameter")}}
	call := &rExpr{kind: reHostFunc, hostFn: hf, hostArgs: types, sargs: args}
	probe := func(leaf *pnode) string {
		slot := hostBatchSlot{node: call}
		var observed string
		replacement := make([]byte, 512)
		foreignOut := make([]int32, n)
		foreignOut[0] = 42
		hf.laneKernel = func(_ *HostContext, args []Lane, out *LaneOut) error {
			observed = fmt.Sprint(args)
			if foreignOut[0] == 0 {
				t.Fatal("engine overwrote a host-supplied output buffer")
			}
			out.Int32 = foreignOut
			copy(out.Int32, args[1].Int32)
			args[6].Bytes[0] ^= 127
			args[7].Bytes[0] ^= 127
			args[7].Bytes = replacement
			args[9].Bytes[0] ^= 127
			return &LaneError{Row: 17, Err: newError(DataException, "prefix")}
		}
		for range 2 {
			slot.prefetch(1, rows, leaf, n, env, &costMeter{}, &costMeter{}, 100, true)
			if slot.err == nil || len(slot.results) != 17 || leaf != nil && slot.cols != nil {
				t.Fatalf("unexpected prefetch: results=%d err=%v boxed=%t", len(slot.results), slot.err, slot.cols != nil)
			}
			if !slices.Equal(page, original) || replacement[0] != 0 {
				t.Fatal("callback and decoder must have private writable buffers")
			}
		}
		return fmt.Sprint(observed, slot.member, slot.sizes, slot.valid, slot.results)
	}
	for _, strict := range []bool{true, false} {
		hf.strict = strict
		if want, got := probe(nil), probe(node); got != want {
			t.Fatalf("strict=%t, packed result differs from boxed\n%s\n%s", hf.strict, got, want)
		}
	}
}
