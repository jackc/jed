package layouts

import (
	"strconv"
	"strings"

	jed "github.com/jackc/jed/impl/go"
)

// counted streams the rows row(1) … row(n), one per Next.
func counted(n int64, row func(i int64) []jed.Value) jed.HostRows {
	i := int64(0)
	return jed.HostRowsFunc(func(*jed.HostContext) ([]jed.Value, bool, error) {
		if i >= n {
			return nil, false, nil
		}
		i++
		return row(i), true, nil
	})
}

// recordRow is row i of rows_of for the call's declared columns (ctx.ResultType()): column j is
// 10·i + j for an integer column, "r<i>c<j>" for text, whether i is even for boolean, NULL otherwise.
func recordRow(ctx *jed.HostContext, i int64) []jed.Value {
	rt := ctx.ResultType()
	out := make([]jed.Value, rt.NumFields())
	for j := range out {
		switch rt.FieldType(j).Name() {
		case "i16", "i32", "i64":
			out[j] = jed.IntValue(10*i + int64(j))
		case "text":
			out[j] = jed.TextValue("r" + strconv.FormatInt(i, 10) + "c" + strconv.Itoa(j))
		case "boolean":
			out[j] = jed.BoolValue(i%2 == 0)
		default:
			out[j] = jed.NullValue()
		}
	}
	return out
}

// setFunctions are the set-returning host functions (builtin-registration.md §3.4 item 1;
// extensibility.md §4.2.9), registered after kernels() in this order, all immutable with their
// component identities:
//
//   - series(i64, i64) → SETOF i64, cost 2: start … stop, ascending (none when start > stop), the
//     default row estimate (1000);
//   - pairs(i64) → TABLE(n i64, label text), ROWS 5: (i, '#i') for i in 1 … n;
//   - squares(i32) → TABLE(sq i64): i·i for i in 1 … n;
//   - rows_of(i64) → SETOF record: n rows of recordRow, so a call declares its columns;
//   - nullable_series(i64) → SETOF text, non-strict: 'v1' … 'vn', or one row 'null' for a NULL
//     argument;
//   - repeat_elem(anyelement, i64) → SETOF anyelement, non-strict: its first argument n times (no
//     rows for a NULL count);
//   - split_on(text, text) → SETOF text: the first argument's pieces between occurrences of the
//     separator. A prepare hook takes a constant separator once, charging 5 units; an empty separator
//     is 22023 (from the hook for a constant one, else at the call);
//   - bad_rows(i64) → SETOF i32: argument 1 gives a row of two values (22000), 2 the value 2^40
//     (22003), 3 a text value (22000), 4 the row 1 and then fails with 22012, anything else no rows.
func setFunctions() []*jed.HostFunction {
	text := func(v jed.Value) string {
		var s string
		_ = v.Scan(&s)
		return s
	}
	fn := func(name string, args []string, result string, k jed.HostSetKernel) *jed.HostFunction {
		return jed.NewHostSetFunction(name, args, result, k).
			WithVolatility(jed.VolatilityImmutable).
			WithComponentID(componentOf(name, args))
	}
	table := func(name string, args []string, cols []jed.HostColumn, k jed.HostSetKernel) *jed.HostFunction {
		return jed.NewHostTableFunction(name, args, cols, k).
			WithVolatility(jed.VolatilityImmutable).
			WithComponentID(componentOf(name, args))
	}
	splitSep := func(sep string) (string, error) {
		if sep == "" {
			return "", &jed.EngineError{State: jed.InvalidParameterValue, Message: "split_on: the separator is empty"}
		}
		return sep, nil
	}
	return []*jed.HostFunction{
		fn("series", []string{"i64", "i64"}, "i64", func(_ *jed.HostContext, a []jed.Value) (jed.HostRows, error) {
			start, stop := intArg(a[0]), intArg(a[1])
			return counted(stop-start+1, func(i int64) []jed.Value { return []jed.Value{jed.IntValue(start + i - 1)} }), nil
		}).WithCost(2),
		table("pairs", []string{"i64"}, []jed.HostColumn{{Name: "n", Type: "i64"}, {Name: "label", Type: "text"}},
			func(_ *jed.HostContext, a []jed.Value) (jed.HostRows, error) {
				return counted(intArg(a[0]), func(i int64) []jed.Value {
					return []jed.Value{jed.IntValue(i), jed.TextValue("#" + strconv.FormatInt(i, 10))}
				}), nil
			}).WithRows(5),
		table("squares", []string{"i32"}, []jed.HostColumn{{Name: "sq", Type: "i64"}},
			func(_ *jed.HostContext, a []jed.Value) (jed.HostRows, error) {
				return counted(intArg(a[0]), func(i int64) []jed.Value { return []jed.Value{jed.IntValue(i * i)} }), nil
			}),
		fn("rows_of", []string{"i64"}, "record", func(ctx *jed.HostContext, a []jed.Value) (jed.HostRows, error) {
			return counted(intArg(a[0]), func(i int64) []jed.Value { return recordRow(ctx, i) }), nil
		}),
		fn("nullable_series", []string{"i64"}, "text", func(_ *jed.HostContext, a []jed.Value) (jed.HostRows, error) {
			if a[0].IsNull() {
				return counted(1, func(int64) []jed.Value { return []jed.Value{jed.TextValue("null")} }), nil
			}
			return counted(intArg(a[0]), func(i int64) []jed.Value {
				return []jed.Value{jed.TextValue("v" + strconv.FormatInt(i, 10))}
			}), nil
		}).WithStrict(false),
		fn("repeat_elem", []string{"anyelement", "i64"}, "anyelement", func(_ *jed.HostContext, a []jed.Value) (jed.HostRows, error) {
			if a[1].IsNull() {
				return nil, nil
			}
			return counted(intArg(a[1]), func(int64) []jed.Value { return []jed.Value{a[0]} }), nil
		}).WithStrict(false),
		fn("split_on", []string{"text", "text"}, "text", func(ctx *jed.HostContext, a []jed.Value) (jed.HostRows, error) {
			sep, ok := ctx.Prepared().(string)
			if !ok {
				var err error
				if sep, err = splitSep(text(a[1])); err != nil {
					return nil, err
				}
			}
			parts := strings.Split(text(a[0]), sep)
			return counted(int64(len(parts)), func(i int64) []jed.Value { return []jed.Value{jed.TextValue(parts[i-1])} }), nil
		}).WithPrepare(func(ctx *jed.HostContext) (any, error) {
			sep, ok := ctx.ConstArg(1)
			if !ok || sep.IsNull() {
				return nil, nil
			}
			if err := ctx.Charge(5); err != nil {
				return nil, err
			}
			return splitSep(text(sep))
		}),
		fn("bad_rows", []string{"i64"}, "i32", func(_ *jed.HostContext, a []jed.Value) (jed.HostRows, error) {
			switch intArg(a[0]) {
			case 1:
				return counted(1, func(int64) []jed.Value { return []jed.Value{jed.IntValue(1), jed.IntValue(2)} }), nil
			case 2:
				return counted(1, func(int64) []jed.Value { return []jed.Value{jed.IntValue(1 << 40)} }), nil
			case 3:
				return counted(1, func(int64) []jed.Value { return []jed.Value{jed.TextValue("x")} }), nil
			case 4:
				i := 0
				return jed.HostRowsFunc(func(*jed.HostContext) ([]jed.Value, bool, error) {
					i++
					if i == 1 {
						return []jed.Value{jed.IntValue(1)}, true, nil
					}
					return nil, false, &jed.EngineError{State: jed.DivisionByZero, Message: "bad_rows: division by zero"}
				}), nil
			}
			return nil, nil
		}),
	}
}

// setKernels are the named set-returning kernels (builtin-registration.md §3.4 item 1, D12),
// registered after setFunctions() in this order, all immutable:
//
//   - series(i64, i64) → SETOF i64, cost 2, ROWS 10: series's rows;
//   - pairs(i64) → TABLE(n i64, label text): pairs's rows;
//   - rows_of(i64) → SETOF record: rows_of's rows.
func setKernels() []*jed.Kernel {
	t := jed.KernelType
	return []*jed.Kernel{
		jed.NewSetKernel(KernelPrefix+"series", []jed.KernelSlot{t("i64"), t("i64")}, t("i64"),
			func(_ *jed.HostContext, a []jed.Value) (jed.HostRows, error) {
				start, stop := intArg(a[0]), intArg(a[1])
				return counted(stop-start+1, func(i int64) []jed.Value { return []jed.Value{jed.IntValue(start + i - 1)} }), nil
			}).WithVolatility(jed.VolatilityImmutable).WithCost(2).WithRows(10),
		jed.NewSetKernel(KernelPrefix+"pairs", []jed.KernelSlot{t("i64")},
			jed.KernelComposite(jed.KernelField{Name: "n", Type: "i64"}, jed.KernelField{Name: "label", Type: "text"}),
			func(_ *jed.HostContext, a []jed.Value) (jed.HostRows, error) {
				return counted(intArg(a[0]), func(i int64) []jed.Value {
					return []jed.Value{jed.IntValue(i), jed.TextValue("#" + strconv.FormatInt(i, 10))}
				}), nil
			}).WithVolatility(jed.VolatilityImmutable),
		jed.NewSetKernel(KernelPrefix+"rows_of", []jed.KernelSlot{t("i64")}, t("record"),
			func(ctx *jed.HostContext, a []jed.Value) (jed.HostRows, error) {
				return counted(intArg(a[0]), func(i int64) []jed.Value { return recordRow(ctx, i) }), nil
			}).WithVolatility(jed.VolatilityImmutable),
	}
}
