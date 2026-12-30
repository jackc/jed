package jed

import (
	"fmt"
	"math"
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
	call := &rExpr{kind: reHostFunc, hostFn: hf, signature: &callSignature{args: types}, sargs: args}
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
			slot.prefetch(1, rows, leaf, n, env, &costMeter{}, &costMeter{}, 100, true, hostInputMask{})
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

	t.Run("shared inputs", func(t *testing.T) {
		// Different functions, an intervening strict call, two aliased
		// input columns, a parameter and separate size prices. Only this
		// test can see the prepared inputs before the first invocation.
		first, other, last := *hf, *hf, *hf
		first.perByte, other.strict, last.perByte, last.cost = 0, true, 7, 10
		operand := func(f *hostFuncEntry) *rExpr {
			inputs := make([]*rExpr, len(args))
			for i, a := range args {
				inputs[i] = &rExpr{kind: a.kind, index: a.index}
			}
			return &rExpr{kind: reHostFunc, hostFn: f, signature: &callSignature{args: types}, sargs: inputs, result: scalarInt32}
		}
		specs := []aggSpec{
			{plan: planSumInt, operand: operand(&first)},
			{plan: planCount, operand: operand(&other)},
			{plan: planMax, operand: operand(&last)},
		}
		var batch *hostBatch
		var pristine string
		var calls [3]int
		first.laneKernel = func(_ *HostContext, in []Lane, out *LaneOut) error {
			calls[0]++
			if !batch.slots[2].staged || batch.slots[1].staged {
				t.Fatal("expected only the non-strict sibling to have a staged gather")
			}
			pristine = fmt.Sprint(in)
			in[1].Nulls[1] = false
			in[2].Int64[0] = -1
			in[3].Float32[0] = 17
			in[6].Bytes[0] ^= 127
			in[7].Bytes[0] ^= 127
			in[7].Ends[0]++
			in[9].Bytes[0] ^= 127
			return &LaneError{Row: 1, Err: newError(DataException, "first prefix")}
		}
		other.laneKernel = func(_ *HostContext, in []Lane, out *LaneOut) error {
			calls[1]++
			if in[1].Nulls != nil || len(in[1].Int32) >= n/2 {
				t.Fatal("strict call received non-strict input positions")
			}
			return nil
		}
		last.laneKernel = func(_ *HostContext, in []Lane, out *LaneOut) error {
			calls[2]++
			if len(in[1].Int32) == n/2 && fmt.Sprint(in) != pristine {
				t.Fatal("a sibling mutated the compact arguments")
			}
			copy(out.Int32, in[1].Int32)
			return nil
		}
		batch = newFoldBatch(nil, specs, nil, cols, env)
		batch.filter = &typedScan{bound: true, first: 1, left: n - 1}
		batch.filter.batch.selected[0] = 0xaaaaaaaaaaaaaaaa
		// The middle window has less headroom for the expensive call.
		// A copied input must not authorize extra invocations.
		for round, limit := range []int64{10000, 90, 10000} {
			var lifetime int64
			m := &costMeter{Limit: 10000, lifetimeTotal: &lifetime, lifetimeLimit: limit}
			batch.reset()
			batch.setInput(1, nil, node, n, env, m)
			a, z := &batch.slots[0], &batch.slots[2]
			want := min(n-1, int(limit/last.cost)+1)
			if a.valid != 3 || a.err == nil || z.valid != want || z.answered != (want+1)/2 || z.err != nil || z.staged {
				t.Fatalf("first valid=%d, last valid=%d answers=%d, want %d input rows", a.valid, z.valid, z.answered, want)
			}
			if len(a.sizes) != 0 || z.sizes[0] != last.perByte*int64(len("row1parameter")) || calls != [3]int{round + 1, round + 1, round + 1} {
				t.Fatalf("incorrect prices or calls: %v, %v, %v", a.sizes, z.sizes, calls)
			}
			batch.take(a.node)
			if v, ok, _, err := batch.take(z.node); !ok || err != nil || v.num != rows[1][1].num {
				t.Fatal("the two calls did not retain independent row maps and results")
			}
		}
	})

	t.Run("overlapping nullable inputs", func(t *testing.T) {
		// The floating source is shared. Column 0 omits row 24 and
		// column 1 omits row 3, so equal lengths conceal different maps.
		sig := []hostSigType{types[3], types[1]}
		var plans []aggSpec
		var start, end int
		var limit int64
		var calls [2]int
		for col, cost := range []int64{2, 10} {
			f := &hostFuncEntry{strict: true, cost: cost, result: types[3]}
			f.laneArgs, f.laneResult, _ = resolveLaneForms("overlap", sig, f.result)
			f.laneKernel = func(_ *HostContext, in []Lane, out *LaneOut) error {
				calls[col]++
				var want []float32
				for i := start; i < min(end, start+int(limit/cost)+1); i++ {
					if !rows[i][3].IsNull() && !rows[i][col].IsNull() {
						want = append(want, rows[i][3].f32())
					}
				}
				if !slices.Equal(in[0].Float32, want) {
					t.Fatalf("column %d received %v instead of %v", col, in[0].Float32, want)
				}
				copy(out.Float32, in[0].Float32)
				clear(in[0].Float32)
				if col == 0 && calls[col] == 2 {
					return &LaneError{Row: 2, Err: newError(DataException, "first prefix")}
				}
				return nil
			}
			e := &rExpr{kind: reHostFunc, hostFn: f, signature: &callSignature{args: sig}, result: scalarFloat32, sargs: []*rExpr{args[3], args[col]}}
			plans = append(plans, aggSpec{plan: planCount, operand: e})
		}
		b := newFoldBatch(nil, plans, nil, cols, env)
		if len(b.shared) != 1 || b.slots[0].shared[0] != b.slots[1].shared[0] {
			t.Fatal("expected a single shared source")
		}
		for round, budget := range []int64{10000, 80, 10000} {
			start, limit = 1+round%2, budget
			end = start + 25
			var lifetime int64
			m := &costMeter{Limit: 10000, lifetimeTotal: &lifetime, lifetimeLimit: limit}
			b.reset()
			b.setInput(start, nil, node, end, env, m)
			c := b.shared[0]
			if !c.decoded || c.rows != min(25, int(limit/10)+1) || c.values.f32[0] != rows[start][3].f32() ||
				calls != [2]int{round + 1, round + 1} || b.slots[1].err != nil {
				t.Fatalf("round %d: shared rows=%d calls=%v", round, c.rows, calls)
			}
		}
	})

	t.Run("repeated float result", func(t *testing.T) {
		// Alternate two different sources. Even if the host mutates an
		// input and returns the same output storage, each answered prefix
		// must survive the next invocation, including ordinary replay.
		var calls int
		var foreign [n]float64
		f := &hostFuncEntry{volatility: VolatilityImmutable, strict: true, cost: 3, result: types[4]}
		f.laneArgs, f.laneResult, _ = resolveLaneForms("copy", types[4:5], f.result)
		f.laneKernel = func(_ *HostContext, in []Lane, out *LaneOut) error {
			calls++
			copy(foreign[:], in[0].Float64)
			clear(in[0].Float64)
			out.Float64 = foreign[:]
			return nil
		}
		operand := func(c int) *rExpr {
			return &rExpr{kind: reHostFunc, hostFn: f, signature: &callSignature{args: types[4:5]}, result: scalarFloat64, sargs: args[c : c+1]}
		}
		specs := []aggSpec{
			{plan: planCount, operand: operand(3)},
			{plan: planCount, operand: operand(4)},
			{plan: planMax, operand: operand(3)},
			{plan: planMax, operand: operand(4)},
		}
		var lifetime int64
		m := &costMeter{Limit: 10000, lifetimeTotal: &lifetime, lifetimeLimit: 20000}
		b := newFoldBatch(nil, specs, nil, cols, env)
		for start := range 2 {
			b.reset()
			b.setInput(start, nil, node, n, env, m)
			clear(foreign[:])
			if calls != 2*(start+1) {
				t.Fatalf("got %d physical invocations", calls)
			}
			for i, spec := range specs {
				v, ok, _, err := b.take(spec.operand)
				if err != nil || !ok || v.asF64() != rows[start][3+i%2].asF64() {
					t.Fatalf("result %d: got %v, used %t, err %v", i, v, ok, err)
				}
				if i >= 2 && len(b.slots[i].lanes.args) != 0 {
					t.Fatal("a repeated result should not need its own input buffers")
				}
			}
		}

		t.Run("compact groups", func(t *testing.T) {
			// Each input key has a distinct ordinal. A strict NULL in one
			// of the two lanes must not move the other lane's results.
			plans := []aggSpec{
				{plan: planCount, operand: operand(3)},
				{plan: planCount, operand: operand(4)},
				{plan: planSumFloat64, operand: operand(3)},
				{plan: planAvgFloat64, operand: operand(3)},
				{plan: planMin, operand: operand(3)},
				{plan: planMax, operand: operand(3)},
			}
			keys := []int{0}
			for _, limit := range []int{n, 14} {
				calls = 0
				b := newFoldBatch(nil, plans, nil, cols, env)
				w := b.bindWindow(keys, cols, plans, env)
				if w == nil || len(w.calls) != 0 || len(w.batch.columns) != 1 || len(w.group.lanes) != 2 {
					t.Fatal("direct operands should need only the key column and two compact lanes")
				}
				g := w.group
				admitted := 0
				g.lookup = func(int) (int, bool, error) {
					id := admitted
					admitted++
					g.add(id)
					if id == 0 {
						a := g.restore(id)
						a[2].floatSum.addNumber(7)
						a[3].floatSum.addNumber(11)
					}
					return id, admitted < limit, nil
				}
				run := &hostFoldRun{bound: b.foldBound(plans, cols, keys, false)}
				read, kept, err := w.fold(b, node, 0, n, nil, env, m, run)
				if err != nil || read != limit || kept != limit || calls != 2 || run.fold != int64(limit*len(plans))*f.cost {
					t.Fatalf("read=%d kept=%d calls=%d cost=%d err=%v", read, kept, calls, run.fold, err)
				}
				a := g.restore(0)
				if a[2].floatSum.total != 7.25 || a[3].floatSum.total != 11.25 ||
					a[4].cur.asF64() != 0.25 || a[5].cur.asF64() != 0.25 {
					t.Fatal("independent transition histories were lost")
				}
				if g.restore(9)[0].count != 0 || g.restore(9)[1].count != 1 ||
					g.restore(12)[0].count != 1 || g.restore(12)[1].count != 0 {
					t.Fatal("group at a strict NULL position lost the wrong operand")
				}
				if limit == n {
					if b.slots[2].member != nil || b.slots[2].lanes.out.Float64 != nil {
						t.Fatal("a complete window copied a borrowed result")
					}
					continue
				}
				// All maps must be independent before the visitor starts.
				b.row = read
				for i, spec := range plans {
					col := spec.operand.sargs[0].index
					if v, ok, _, err := b.take(spec.operand); !ok || err != nil || v.asF64() != rows[read][col].asF64() {
						t.Fatalf("spill result %d: got %v, used %t, err %v", i, v, ok, err)
					}
				}
			}
		})

		// One comparison pass may feed two independent histories. Keep
		// the prior zero's sign on a tie and let NaN beat the prior max.
		calls = 0
		f.laneKernel = func(_ *HostContext, _ []Lane, out *LaneOut) error {
			calls++
			clear(out.Float64)
			out.Float64[1] = math.NaN()
			return nil
		}
		extrema := []aggSpec{{plan: planMin, operand: operand(4)}, {plan: planMax, operand: operand(4)}}
		b = newFoldBatch(nil, extrema, nil, cols, env)
		accs := []*acc{
			{plan: planMin, cur: Float64Value(math.Copysign(0, -1)), hasCur: true},
			{plan: planMax, cur: Float64Value(2), hasCur: true},
		}
		var live int64
		if _, ok, err := b.reduceWindow(node, 0, n, accs, env, m, b.foldBound(extrema, cols, nil, false), &live); !ok || err != nil ||
			calls != 1 || live != n*2*f.cost || lifetime != live ||
			!math.Signbit(accs[0].cur.asF64()) || !math.IsNaN(accs[1].cur.asF64()) {
			t.Fatalf("extrema: used=%t err=%v calls=%d cost=%d results=%v %v", ok, err, calls, live, accs[0].cur, accs[1].cur)
		}

		// Different bindings and incomplete speculative attempts must
		// retain their own calls. The second call needs pristine inputs.
		pair := []aggSpec{specs[1], specs[3]}
		for _, reason := range []string{"stable", "size", "prepared", "collation", "partial", "abandoned"} {
			calls = 0
			f.volatility, f.perByte = VolatilityImmutable, 0
			pair[1].operand.hostInfo, pair[1].operand.hostColl = nil, nil
			switch reason {
			case "stable":
				f.volatility = VolatilityStable
			case "size":
				f.perByte = 1
			case "prepared":
				pair[1].operand.hostInfo = &hostCallInfo{prep: &hostPrepared{}}
			case "collation":
				pair[1].operand.hostColl = &hostInputColl{name: "C"}
			}
			f.laneKernel = func(ctx *HostContext, in []Lane, out *LaneOut) error {
				calls++
				if in[0].Float64[0] != rows[0][4].asF64() {
					t.Fatalf("%s: mutated input", reason)
				}
				copy(out.Float64, in[0].Float64)
				clear(in[0].Float64)
				if calls == 1 {
					switch reason {
					case "partial":
						return &LaneError{Row: 1, Err: newError(DataException, "first prefix")}
					case "abandoned":
						return ctx.Charge(1)
					}
				}
				return nil
			}
			b := newFoldBatch(nil, pair, nil, cols, env)
			b.setInput(0, nil, node, n, env, m)
			if calls != 2 || b.slots[1].valid != n || b.slots[1].err != nil || b.slots[1].disabled {
				t.Fatalf("%s: calls=%d valid=%d", reason, calls, b.slots[1].valid)
			}
		}
	})

	// Bind a non-strict direct SUM. The kernel must get compact null
	// masks, and replacing its output must leave an owned prefix in
	// the slot, with no boxed result array. A spill can take a scalar
	// from that same prefix without calling the kernel again.
	call.result = scalarInt32
	shared := make([]int32, n)
	hf.laneKernel = func(_ *HostContext, args []Lane, out *LaneOut) error {
		for j, x := range args[1].Int32 {
			row := 2*j + 1
			if args[1].Nulls[j] != rows[row][1].IsNull() || int64(x) != rows[row][1].num {
				t.Fatalf("selected lane differs at row %d", row)
			}
			shared[j] = int32(row)
		}
		out.Int32 = shared
		return &LaneError{Row: 3, Err: newError(DataException, "selected prefix")}
	}
	b := newFoldBatch(nil, []aggSpec{{plan: planSumInt, operand: call}}, nil, cols, env)
	b.filter = &typedScan{bound: true, first: 1, left: n - 1}
	b.filter.batch.selected[0] = 0xaaaaaaaaaaaaaaaa
	var lifetime int64
	m := &costMeter{Limit: 10000, lifetimeLimit: 20000, lifetimeTotal: &lifetime}
	b.setInput(1, nil, node, n, env, m)
	clear(shared)
	if len(b.outputs) != 1 || b.outputs[0].direct == nil {
		t.Fatal("expected typed SUM")
	}
	slot := b.outputs[0].direct
	if slot.valid != 7 || slot.answered != 3 || slot.results != nil || slot.out != nil {
		t.Fatalf("unexpected prefix: valid=%d answered=%d boxed=%t", slot.valid, slot.answered, slot.results != nil)
	}
	a := &acc{plan: planSumInt}
	for _, row := range []int{1, 3} {
		if ok, err := b.outputs[0].fold(a, node, row, m, nil); !ok || err != nil {
			t.Fatalf("row %d: used %t, err %v", row, ok, err)
		}
	}
	if a.sumInt != 4 || m.Accrued != 2*(hf.cost+hf.perByte*int64(len("row1parameter"))) || lifetime != m.Accrued {
		t.Fatalf("sum %d, cost %d, lifetime %d", a.sumInt, m.Accrued, lifetime)
	}
	b.row = 5
	if v, ok, _, err := b.take(call); !ok || err != nil || v.num != 5 {
		t.Fatalf("spill result %v, used %t, err %v", v, ok, err)
	}
	if ok, err := b.outputs[0].fold(a, node, 7, m, nil); !ok || err == nil || err != slot.err {
		t.Fatalf("expected selected prefix error: used %t, err %v", ok, err)
	}

	t.Run("direct window", func(t *testing.T) {
		// The reduction must consume the two independent compact lanes
		// in place. A failed sibling must leave both intact for the visitor.
		const n = 25 // first NULLs in columns 1 and 0 at positions 3 and 24
		calls := 0
		fail := false
		identity := &hostFuncEntry{result: types[1], cost: 3, strict: true, laneKernel: func(_ *HostContext, args []Lane, out *LaneOut) error {
			calls++
			copy(out.Int32, args[0].Int32)
			if fail && calls == 2 {
				return &LaneError{Row: 2, Err: newError(DataException, "second lane")}
			}
			return nil
		}}
		identity.laneArgs, identity.laneResult, _ = resolveLaneForms("identity", types[1:2], identity.result)
		operand := func(c int) *rExpr {
			return &rExpr{kind: reHostFunc, hostFn: identity, result: scalarInt32, signature: &callSignature{args: types[1:2]}, sargs: args[c : c+1]}
		}
		specs := []aggSpec{{plan: planSumInt, operand: operand(1)}, {plan: planCount, operand: operand(0)}}
		b := newFoldBatch(nil, specs, nil, cols, env)
		accs := []*acc{{plan: planSumInt}, {plan: planCount}}
		bound := b.foldBound(specs, cols, nil, false)
		var lifetime, foldLive int64
		m := &costMeter{Limit: 2000, lifetimeTotal: &lifetime, lifetimeLimit: n * bound}
		reduce := func() (int, bool, error) {
			return b.reduceWindow(node, 0, n, accs, env, m, bound, &foldLive)
		}
		if _, ok, err := reduce(); err != nil || ok || calls != 0 {
			t.Fatal("a tight lifetime limit must decline before prefetch")
		}
		m.lifetimeLimit++
		if kept, ok, err := reduce(); err != nil || !ok || kept != n || calls != 2 {
			t.Fatalf("kept %d, used %t, calls %d, error %v", kept, ok, calls, err)
		}
		// Each column has one strict NULL, at a different position.
		const sum = n*16 - n*(n-1)/2 - (16 - 3)
		if accs[0].sumInt != sum || accs[1].count != n-1 || foldLive != n*bound || lifetime != foldLive || m.Accrued != foldLive {
			t.Fatalf("sum %d, count %d, cost %d, lifetime %d", accs[0].sumInt, accs[1].count, m.Accrued, lifetime)
		}
		m.lifetimeLimit = 2000
		// Dirty values can also have holes. A skipped deferred input
		// needs the ordinary evaluator even after a strict packed run.
		dirty := &pnode{vals: []storedRow{{IntValue(2), {kind: valUnfetched}}}}
		if _, ok, err := b.reduceWindow(dirty, 0, 1, accs, env, m, bound, &foldLive); ok || err != nil || m.Accrued != n*bound {
			t.Fatal("an unavailable argument was treated as a known NULL")
		}
		b.reset()
		fail, calls = true, 0
		if _, ok, err := reduce(); err != nil || ok || m.Accrued != n*bound || calls != 2 {
			t.Fatal("a failed sibling consumed part of the window")
		}
		b.setInput(0, nil, node, n, env, m)
		if calls != 2 || b.ready(specs[0].operand) == nil || b.slots[1].err == nil {
			t.Fatal("visitor lost the prepared prefix or repeated a call")
		}
	})
}

// The corpus cannot distinguish direct consumption from a checked,
// materialized result. Verify the two independent compact positions,
// including a miss on the right that must leave the left slot untouched.
func TestHostFoldComposedInteger(t *testing.T) {
	t.Parallel()
	sig := scalarSig(scalarInt32)
	typed := &hostFuncEntry{result: sig, cost: 5, strict: true, laneKernel: func(_ *HostContext, args []Lane, out *LaneOut) error {
		copy(out.Int32, args[0].Int32)
		return nil
	}}
	typed.laneArgs, typed.laneResult, _ = resolveLaneForms("identity", []hostSigType{sig}, sig)
	boxed := &hostFuncEntry{result: sig, cost: 7, strict: true, batchKernel: func(_ *HostContext, args [][]Value, out []Value) ([]Value, error) {
		return append(out, args[0]...), nil
	}}
	call := func(f *hostFuncEntry, col int) *rExpr {
		return &rExpr{kind: reHostFunc, hostFn: f, result: scalarInt32, signature: &callSignature{args: []hostSigType{sig}}, sargs: []*rExpr{{kind: reColumn, index: col}}}
	}
	l, r := call(typed, 0), call(boxed, 1)
	sum := &rExpr{kind: reArith, op: opAdd, result: scalarInt32, lhs: l, rhs: r}
	op := &rExpr{kind: reArith, op: opMul, result: scalarInt32, lhs: sum, rhs: &rExpr{kind: reParam}}
	env := &evalEnv{exec: &engine{session: sessionState{env: &Environment{}}}, params: []Value{IntValue(3)}}
	b := newFoldBatch(nil, []aggSpec{{plan: planSumInt, operand: op}}, nil, []colType{sig.colType(), sig.colType()}, env)
	node := &pnode{vals: []storedRow{{IntValue(7), NullValue()}, {IntValue(4), IntValue(6)}}}
	var lifetime int64
	m := &costMeter{Limit: 100, lifetimeLimit: 200, lifetimeTotal: &lifetime}
	b.setInput(0, nil, node, 2, env, m)
	if len(b.outputs) != 1 || b.outputs[0].root == nil || b.slots[0].out != nil || len(b.slots[1].results) != 1 {
		t.Fatal("expected a typed prefix and a boxed prefix in one expression")
	}
	a := &acc{plan: planSumInt}
	if ok, err := b.outputs[0].fold(a, node, 0, m, nil); ok || err != nil || m.Accrued != 0 || b.ready(l) == nil {
		t.Fatal("strict miss consumed its sibling or charged the expression")
	}
	if ok, err := b.outputs[0].fold(a, node, 1, m, nil); !ok || err != nil || a.sumInt != 30 {
		t.Fatalf("composed SUM: used %t, err %v, result %d", ok, err, a.sumInt)
	}
	if want := typed.cost + boxed.cost + operatorCost(opAdd.catalogName()) + operatorCost(opMul.catalogName()); m.Accrued != want || lifetime != want {
		t.Fatalf("cost %d, lifetime %d, want %d", m.Accrued, lifetime, want)
	}

	// A fault in the left branch leaves the prefetched right result
	// untouched. Only reached work belongs to the combined debit.
	divide := &rExpr{kind: reArith, op: opDiv, result: scalarInt32, lhs: l, rhs: &rExpr{kind: reConstInt}}
	sum.lhs = divide
	b = newFoldBatch(nil, []aggSpec{{plan: planSumInt, operand: sum}}, nil, []colType{sig.colType(), sig.colType()}, env)
	want := operatorCost(opAdd.catalogName()) + operatorCost(opDiv.catalogName()) + typed.cost
	if !b.outputs[0].fixed || b.outputs[0].units != want+boxed.cost {
		t.Fatal("expected one fixed debit")
	}
	b.setInput(1, nil, node, 2, env, m)
	before := m.Accrued
	if ok, err := b.outputs[0].fold(a, node, 1, m, nil); !ok || err == nil || err.(*EngineError).Code() != "22012" {
		t.Fatalf("expected a division error, got %v", err)
	}
	if m.Accrued != before+want || lifetime != m.Accrued || b.ready(r) == nil {
		t.Fatal("an arithmetic failure consumed or charged its right sibling")
	}
}

// Refilling a partial prefix can shift a selection by an arbitrary
// number of bits relative to both the leaf and the new member map.
func TestHostPackedPositions(t *testing.T) {
	t.Parallel()
	const first = 9
	filter := hostInputMask{first: first, words: new([4]uint64)}
	p := &paxLeaf{regions: []paxRegion{{width: 4, elided: true}, {width: 8, bitmap: make([]byte, 34)}}}
	for i := range typedBatchRows {
		if i%5 != 2 {
			filter.words[i/64] |= 1 << (63 - i%64)
		}
		if i%7 == 4 {
			p.regions[1].bitmap[(first+i)/8] |= 0x80 >> ((first + i) % 8)
		}
	}
	for _, offset := range []int{0, 1, 31, 63, 64, 65, 129, 200, 254} {
		s := hostBatchSlot{
			base: first + offset, member: make([]int32, typedBatchRows-offset),
			node: &rExpr{sargs: []*rExpr{{kind: reColumn}, {kind: reColumn, index: 1}}},
		}
		var positions [typedBatchRows]uint8
		rows, ok := s.packedPositions(p, true, filter, &positions)
		next := 0
		for i, m := range s.member {
			want := int32(-1)
			if filter.selectedAt(s.base+i) && !p.isNull(1, s.base+i) {
				want = int32(next)
				if rows != len(s.member) && int(positions[next]) != i {
					t.Fatalf("offset %d: position %d maps to %d instead of %d", offset, next, positions[next], i)
				}
				next++
			}
			if m != want {
				t.Fatalf("offset %d: member %d maps to %d instead of %d", offset, i, m, want)
			}
		}
		if !ok || rows != next {
			t.Fatalf("offset %d: got %d positions, want %d", offset, rows, next)
		}
	}
}

// Only the internal meters distinguish one debit per run from per-row
// charges. An error settles the reached prefix, including the failed call.
func TestHostFoldRun(t *testing.T) {
	t.Parallel()
	sig := scalarSig(scalarInt64)
	hf := &hostFuncEntry{result: sig, cost: 3, strict: true, laneKernel: func(_ *HostContext, args []Lane, out *LaneOut) error {
		copy(out.Int64, args[0].Int64)
		return &LaneError{Row: 2, Err: newError(DataException, "prefix")}
	}}
	hf.laneArgs, hf.laneResult, _ = resolveLaneForms("identity", []hostSigType{sig}, sig)
	call := &rExpr{kind: reHostFunc, hostFn: hf, result: scalarInt64, signature: &callSignature{args: []hostSigType{sig}}, sargs: []*rExpr{{kind: reColumn}}}
	specs := []aggSpec{{plan: planSumDecimal, operand: call}}
	cols := []colType{sig.colType()}
	env := &evalEnv{exec: &engine{session: sessionState{env: &Environment{}}}}
	b := newFoldBatch(nil, specs, nil, cols, env)
	node := &pnode{vals: []storedRow{{IntValue(12345)}, {IntValue(2)}, {IntValue(3)}, {IntValue(4)}}}
	var lifetime, foldLive int64
	m := &costMeter{Limit: 10000, lifetimeTotal: &lifetime, lifetimeLimit: 20000}
	b.setInput(0, nil, node, 4, env, m)
	run := hostFoldRun{bound: b.foldBound(specs, cols, nil, false)}
	m.lifetimeLimit = run.bound * 3
	run.start(b, 0, 1, m)
	if run.bound == 0 || run.end != 0 {
		t.Fatal("a tight shared limit must keep the normal checks")
	}
	m.lifetimeLimit++
	run.start(b, 0, 255, m)
	if run.end != 2 {
		t.Fatal("a new leaf must still respect the global scan checkpoint")
	}
	run.settle(m, &foldLive)
	run.start(b, 0, 1, m)
	if run.end != 3 {
		t.Fatal("a run must stop at the prefetched failure")
	}
	a := &acc{plan: planSumDecimal}
	for i := range run.end {
		if !b.foldReady(i) {
			t.Fatal("missing prefetched result")
		}
		used, err := b.outputs[0].fold(a, node, i, m, &run.fold)
		if !used || (err != nil) != (i == 2) || m.Accrued != 0 || lifetime != 0 {
			t.Fatalf("row %d: used %t, err %v, cost %d, lifetime %d", i, used, err, m.Accrued, lifetime)
		}
	}
	run.settle(m, &foldLive)
	if want := 3*hf.cost + 2*costs.DecimalWork; foldLive != want || m.Accrued != want || lifetime != want || run.end != 0 {
		t.Fatalf("fold %d, statement %d, lifetime %d, want %d", foldLive, m.Accrued, lifetime, want)
	}
}

// Pin the cache collision and the precise handoff between packed and
// ordinary transitions. Equal inputs in a later window must not merge
// previously different SUM and AVG histories.
func TestHostFoldGroupState(t *testing.T) {
	t.Parallel()
	w := &hostFoldWindow{typedExpressions: &typedExpressions{}}
	key := w.add(layoutInt64)
	w.roots = []*typedExpr{w.add(layoutFloat64), w.add(layoutFloat64), w.add(layoutInt32), w.add(layoutInt64)}
	g := &hostWindowGroups{key: &w.batch.columns[key.slot]}
	specs := []aggSpec{{plan: planSumFloat64}, {plan: planAvgFloat64}, {plan: planSumInt}, {plan: planCount}}
	g.bind(w, []hostFoldOutput{{units: 2}, {units: 3}, {units: 5}, {units: 7}}, specs, zoneRef{})
	var collision int64
	for i := int64(1); i <= 1024; i++ {
		if g.bucket(0) == g.bucket(i<<16) {
			collision = i << 16
			break
		}
	}
	if collision == 0 {
		t.Fatal("expected a collision with zero")
	}
	index := newLaneGroupIndex()
	groups := 0
	g.lookup = func(i int) (int, bool, error) {
		v := g.key.value(i)
		k := []Value{v}
		if id, ok := index.lookup(k); ok {
			return id, true, nil
		}
		id := groups
		groups++
		g.add(id)
		index.insert(k, id)
		return id, !v.IsNull(), nil // hand over right after admitting NULL
	}
	copy(g.key.i64, []int64{0, collision, 0, 0, 0})
	g.key.put(3, NullValue())
	copy(g.ops[0].input.f64, []float64{1, 2, 3, 4, 5})
	copy(g.ops[1].input.f64, []float64{7, 8, 3, 4, 5})
	selectionWords(&w.batch.selected, nil, 5, false)
	run := &hostFoldRun{}
	read, kept, err := g.fold(&w.batch, 5, 5, nil, 0, run)
	if err != nil || read != 4 || kept != 4 || run.fold != 4*17 || groups != 3 {
		t.Fatalf("handoff read=%d kept=%d units=%d groups=%d error=%v", read, kept, run.fold, groups, err)
	}
	if g.restore(1)[0].floatSum.total != 2 || g.restore(2)[3].count != 1 {
		t.Fatal("a collision or NULL reached the wrong group")
	}
	a := g.restore(0)
	a[0].floatSum.addNumber(2)
	a[1].floatSum.addNumber(1)
	a[2].sumInt = 1<<63 - 1
	g.save(0)
	g.restore(1)
	a = g.restore(0)
	if a[0].floatSum.total != 6 || a[1].floatSum.total != 11 || a[3].count != 2 {
		t.Fatal("independent group histories were lost")
	}
	g.ops[2].input.i32[0] = 1
	run.fold = 0
	read, kept, err = g.fold(&w.batch, 5, 5, nil, 0, run)
	if err == nil || read != 1 || kept != 1 || run.fold != 2+3+5 {
		t.Fatalf("overflow read=%d kept=%d units=%d error=%v", read, kept, run.fold, err)
	}
}
