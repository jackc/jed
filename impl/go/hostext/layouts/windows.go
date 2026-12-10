package layouts

import (
	"math"
	"strconv"

	jed "github.com/jackc/jed/impl/go"
)

// windowFunctions are the host window functions (builtin-registration.md §3.4 item 5;
// extensibility.md §4.2.10), registered after setKernels() in this order, all immutable with their
// component identities, not frame-sensitive unless stated:
//
//   - win_row_number() → i64: the current position + 1 (row_number);
//   - win_rank() → i64, cost 3: the current row's peer group's first position + 1 (rank);
//   - win_dense_rank() → i64: the number of peer groups through the current row's, kept as partition
//     state (dense_rank);
//   - win_lag(value anyelement, offset i64 DEFAULT 1) → anyelement: value at the current position −
//     offset, NULL outside the partition or for a NULL offset (lag);
//   - win_pos() → text: '<position>/<partition row count>';
//   - win_tail(anyelement) → anyelement: the value at the partition's last row;
//   - frame_sum(i64) → i64, frame-sensitive, cost 2: the sum of the frame's non-NULL values read
//     from its head, NULL for none (22003 past i64);
//   - frame_last(anyelement) → anyelement, frame-sensitive: the value at the frame's tail (last_value);
//   - frame_bounds() → text, frame-sensitive: '<start>..<end>', the frame's bounds before EXCLUDE;
//   - frame_peek() → i64: reads its frame bounds without declaring frame sensitivity (0A000);
//   - bad_window(i64) → i32, frame-sensitive: by its argument at the current row — 1 the value 2^40
//     (22003), 2 a text value (22000), 3 a read of argument 5 (22023), 4 a frame read seeking the
//     current row (22023), 5 RowsArePeers(−1, 0) (22023), 6 its own 22012 at the partition's second
//     row (the first gives 1), 7 a read of argument 5 whose error it ignores, returning 1 (22023
//     still), anything else the argument.
func windowFunctions() []*jed.HostFunction {
	fn := func(name string, args []string, result string, k jed.HostWindowKernel) *jed.HostFunction {
		return jed.NewHostWindowFunction(name, args, result, k).
			WithVolatility(jed.VolatilityImmutable).
			WithComponentID(componentOf(name, args))
	}
	type denseState struct{ group, rank int64 }
	return []*jed.HostFunction{
		fn("win_row_number", nil, "i64", func(_ *jed.HostContext, w *jed.HostWindow) (jed.Value, error) {
			return jed.IntValue(w.CurrentPosition() + 1), nil
		}),
		fn("win_rank", nil, "i64", func(_ *jed.HostContext, w *jed.HostWindow) (jed.Value, error) {
			start, _ := w.PeerGroup()
			return jed.IntValue(start + 1), nil
		}).WithCost(3),
		fn("win_dense_rank", nil, "i64", func(_ *jed.HostContext, w *jed.HostWindow) (jed.Value, error) {
			start, _ := w.PeerGroup()
			st, _ := w.PartitionState().(*denseState)
			if st == nil {
				st = &denseState{group: -1}
				w.SetPartitionState(st)
			}
			if st.group != start {
				st.group, st.rank = start, st.rank+1
			}
			return jed.IntValue(st.rank), nil
		}),
		fn("win_lag", []string{"anyelement", "i64"}, "anyelement", func(_ *jed.HostContext, w *jed.HostWindow) (jed.Value, error) {
			off, err := w.ArgCurrent(1)
			if err != nil || off.IsNull() {
				return jed.NullValue(), err
			}
			v, _, err := w.ArgInPartition(0, -intArg(off), jed.WindowSeekCurrent)
			return v, err
		}).WithParamNames("value", "offset").WithDefaults(jed.IntValue(1)),
		fn("win_pos", nil, "text", func(_ *jed.HostContext, w *jed.HostWindow) (jed.Value, error) {
			return jed.TextValue(strconv.FormatInt(w.CurrentPosition(), 10) + "/" + strconv.FormatInt(w.PartitionRowCount(), 10)), nil
		}),
		fn("win_tail", []string{"anyelement"}, "anyelement", func(_ *jed.HostContext, w *jed.HostWindow) (jed.Value, error) {
			v, _, err := w.ArgInPartition(0, 0, jed.WindowSeekTail)
			return v, err
		}),
		fn("frame_sum", []string{"i64"}, "i64", frameSum).WithFrameSensitive(true).WithCost(2),
		fn("frame_last", []string{"anyelement"}, "anyelement", func(_ *jed.HostContext, w *jed.HostWindow) (jed.Value, error) {
			v, _, err := w.ArgInFrame(0, 0, jed.WindowSeekTail)
			return v, err
		}).WithFrameSensitive(true),
		fn("frame_bounds", nil, "text", func(_ *jed.HostContext, w *jed.HostWindow) (jed.Value, error) {
			start, end, err := w.FrameBounds()
			if err != nil {
				return jed.Value{}, err
			}
			return jed.TextValue(strconv.FormatInt(start, 10) + ".." + strconv.FormatInt(end, 10)), nil
		}).WithFrameSensitive(true),
		fn("frame_peek", nil, "i64", func(_ *jed.HostContext, w *jed.HostWindow) (jed.Value, error) {
			start, _, err := w.FrameBounds()
			return jed.IntValue(start), err
		}),
		fn("bad_window", []string{"i64"}, "i32", func(_ *jed.HostContext, w *jed.HostWindow) (jed.Value, error) {
			a, err := w.ArgCurrent(0)
			if err != nil {
				return jed.Value{}, err
			}
			switch intArg(a) {
			case 1:
				return jed.IntValue(1 << 40), nil
			case 2:
				return jed.TextValue("x"), nil
			case 3:
				_, err := w.ArgCurrent(5)
				return jed.NullValue(), err
			case 4:
				_, _, err := w.ArgInFrame(0, 0, jed.WindowSeekCurrent)
				return jed.NullValue(), err
			case 5:
				_, err := w.RowsArePeers(-1, 0)
				return jed.NullValue(), err
			case 6:
				if w.CurrentPosition() == 1 {
					return jed.Value{}, &jed.EngineError{State: jed.DivisionByZero, Message: "bad_window: division by zero"}
				}
				return jed.IntValue(1), nil
			case 7:
				_, _ = w.ArgCurrent(5)
				return jed.IntValue(1), nil
			}
			return a, nil
		}).WithFrameSensitive(true),
	}
}

// frameSum sums the frame's non-NULL i64 values, read from the frame's head; NULL when it has none.
func frameSum(_ *jed.HostContext, w *jed.HostWindow) (jed.Value, error) {
	var sum int64
	seen := false
	for i := int64(0); ; i++ {
		v, ok, err := w.ArgInFrame(0, i, jed.WindowSeekHead)
		if err != nil {
			return jed.Value{}, err
		}
		if !ok {
			break
		}
		if v.IsNull() {
			continue
		}
		n := intArg(v)
		if (n > 0 && sum > math.MaxInt64-n) || (n < 0 && sum < math.MinInt64-n) {
			return jed.Value{}, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "frame_sum: bigint out of range"}
		}
		sum, seen = sum+n, true
	}
	if !seen {
		return jed.NullValue(), nil
	}
	return jed.IntValue(sum), nil
}

// windowKernels are the named window kernels (builtin-registration.md §3.4 item 5, D12), registered
// after windowFunctions() in this order, all immutable:
//
//   - row_number() → i64: win_row_number's value;
//   - frame_sum(i64) → i64, frame-sensitive, cost 2: frame_sum's value;
//   - lag(anyelement, i64) → anyelement: win_lag's value.
func windowKernels() []*jed.Kernel {
	t := jed.KernelType
	return []*jed.Kernel{
		jed.NewWindowKernel(KernelPrefix+"row_number", nil, t("i64"), func(_ *jed.HostContext, w *jed.HostWindow) (jed.Value, error) {
			return jed.IntValue(w.CurrentPosition() + 1), nil
		}).WithVolatility(jed.VolatilityImmutable),
		jed.NewWindowKernel(KernelPrefix+"frame_sum", []jed.KernelSlot{t("i64")}, t("i64"), frameSum).
			WithVolatility(jed.VolatilityImmutable).WithFrameSensitive(true).WithCost(2),
		jed.NewWindowKernel(KernelPrefix+"lag", []jed.KernelSlot{t("anyelement"), t("i64")}, t("anyelement"),
			func(_ *jed.HostContext, w *jed.HostWindow) (jed.Value, error) {
				off, err := w.ArgCurrent(1)
				if err != nil || off.IsNull() {
					return jed.NullValue(), err
				}
				v, _, err := w.ArgInPartition(0, -intArg(off), jed.WindowSeekCurrent)
				return v, err
			}).WithVolatility(jed.VolatilityImmutable),
	}
}
