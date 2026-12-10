package layouts

import (
	"math"
	"strconv"
	"strings"

	jed "github.com/jackc/jed/impl/go"
)

// registerOrderedSet registers the ordered-set aggregates (builtin-registration.md §3.4 item 4;
// extensibility.md §4.2.11), after windowKernels(), in this order, all immutable with their component
// identities:
//
//   - sorted_first(ORDER BY anyelement) → anyelement, strict, no initial state: the first non-NULL
//     value in the WITHIN GROUP order (its step keeps the state);
//   - pct_disc(f64 ORDER BY i64) → i64, state i64[] (initial {}), strict, KeepsInputs: the step
//     appends each value; the final is percentile_disc over the collected values — NULL for none,
//     22003 "percentile value p is not between 0 and 1" outside [0, 1], else the value at
//     max(ceil(p·N), 1) − 1;
//   - ordered_join(text ORDER BY text) → text, state text[] (initial {}), strict, KeepsInputs: the values
//     joined by the direct argument, NULL for none;
//   - key_pairs(ORDER BY i64, text) → text, state text (initial the empty string), non-strict:
//     "x:s" per row, joined by ",", a NULL written NULL;
//   - hypo_rank(i64 ORDER BY i64) → i64, hypothetical, state i64[] (initial {}), strict, KeepsInputs:
//     1 + the number of collected values less than the direct argument (rank's hypothetical row
//     under an ascending order);
//
// then the kernel sum_mark3(i64, i64, i64) → i64, immutable, non-strict: $1 + $2 + coalesce($3,
// 1000) (NULL when $1 or $2 is NULL; 22003 past i64), a FINALFUNC_EXTRA final for CREATE AGGREGATE.
func registerOrderedSet(b *jed.EnvironmentBuilder) error {
	osa := func(name string, direct, aggregated []string, state, result string, step jed.HostAggregateStep) *jed.HostAggregate {
		return jed.NewHostOrderedSetAggregate(name, direct, aggregated, state, result, step).
			WithVolatility(jed.VolatilityImmutable).
			WithComponentID(componentOf(name, append(append([]string(nil), direct...), aggregated...)))
	}
	ints := func(v jed.Value) ([]int64, error) {
		var a jed.ArrayVal
		if err := v.Scan(&a); err != nil {
			return nil, err
		}
		out := make([]int64, len(a.Elements))
		for i, e := range a.Elements {
			out[i] = intArg(e)
		}
		return out, nil
	}
	appendTo := func(_ *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
		var a jed.ArrayVal
		if err := state.Scan(&a); err != nil {
			return jed.Value{}, err
		}
		return jed.ArrayValue(append(append([]jed.Value(nil), a.Elements...), args[0])), nil
	}
	empty := jed.ArrayValue(nil)
	for _, a := range []*jed.HostAggregate{
		osa("sorted_first", nil, []string{"anyelement"}, "anyelement", "anyelement",
			func(_ *jed.HostContext, state jed.Value, _ []jed.Value) (jed.Value, error) { return state, nil }),
		osa("pct_disc", []string{"f64"}, []string{"i64"}, "i64[]", "i64", appendTo).
			WithInitial(empty).KeepsInputs().
			WithOrderedSetFinal(func(_ *jed.HostContext, state jed.Value, direct []jed.Value) (jed.Value, error) {
				var p float64
				if err := direct[0].Scan(&p); err != nil {
					return jed.Value{}, err
				}
				if p < 0 || p > 1 || math.IsNaN(p) {
					return jed.Value{}, &jed.EngineError{
						State:   jed.NumericValueOutOfRange,
						Message: "percentile value " + strconv.FormatFloat(p, 'g', -1, 64) + " is not between 0 and 1",
					}
				}
				vals, err := ints(state)
				if err != nil || len(vals) == 0 {
					return jed.NullValue(), err
				}
				i := max(int(math.Ceil(p*float64(len(vals)))), 1) - 1
				return jed.IntValue(vals[i]), nil
			}),
		osa("ordered_join", []string{"text"}, []string{"text"}, "text[]", "text", appendTo).
			WithInitial(empty).KeepsInputs().
			WithOrderedSetFinal(func(_ *jed.HostContext, state jed.Value, direct []jed.Value) (jed.Value, error) {
				var a jed.ArrayVal
				var sep string
				if err := state.Scan(&a); err != nil {
					return jed.Value{}, err
				}
				if err := direct[0].Scan(&sep); err != nil {
					return jed.Value{}, err
				}
				if len(a.Elements) == 0 {
					return jed.NullValue(), nil
				}
				parts := make([]string, len(a.Elements))
				for i, e := range a.Elements {
					if err := e.Scan(&parts[i]); err != nil {
						return jed.Value{}, err
					}
				}
				return jed.TextValue(strings.Join(parts, sep)), nil
			}),
		osa("key_pairs", nil, []string{"i64", "text"}, "text", "text",
			func(_ *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
				var s string
				if err := state.Scan(&s); err != nil {
					return jed.Value{}, err
				}
				x, t := "NULL", "NULL"
				if !args[0].IsNull() {
					x = strconv.FormatInt(intArg(args[0]), 10)
				}
				if !args[1].IsNull() {
					if err := args[1].Scan(&t); err != nil {
						return jed.Value{}, err
					}
				}
				if s != "" {
					s += ","
				}
				return jed.TextValue(s + x + ":" + t), nil
			}).WithInitial(jed.TextValue("")).WithStrict(false),
		osa("hypo_rank", []string{"i64"}, []string{"i64"}, "i64[]", "i64", appendTo).
			WithInitial(empty).KeepsInputs().Hypothetical().
			WithOrderedSetFinal(func(_ *jed.HostContext, state jed.Value, direct []jed.Value) (jed.Value, error) {
				vals, err := ints(state)
				if err != nil {
					return jed.Value{}, err
				}
				h, rank := intArg(direct[0]), int64(1)
				for _, v := range vals {
					if v < h {
						rank++
					}
				}
				return jed.IntValue(rank), nil
			}),
	} {
		if err := b.RegisterAggregate(a); err != nil {
			return err
		}
	}
	t := jed.KernelType
	return b.RegisterKernel(jed.NewKernel(KernelPrefix+"sum_mark3", []jed.KernelSlot{t("i64"), t("i64"), t("i64")}, t("i64"),
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			if args[0].IsNull() || args[1].IsNull() {
				return jed.NullValue(), nil
			}
			c := int64(1000)
			if !args[2].IsNull() {
				c = intArg(args[2])
			}
			s, err := ordSum(intArg(args[0]), intArg(args[1]))
			if err == nil {
				s, err = ordSum(s, c)
			}
			if err != nil {
				return jed.Value{}, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "bigint out of range"}
			}
			return jed.IntValue(s), nil
		}).WithVolatility(jed.VolatilityImmutable).WithStrict(false))
}
