// Package layouts is jed's test extension for host layout classes (spec/design/host-types.md §11.1):
// one host type of each class a host may claim besides varbytes — ord16, ord32 and ord64 (the
// integer classes) and hex3, hex8 and hex16 (bytes(n)) — two varbytes types of the other kinds
// (icase, a custom key; opaque, not comparable), label, a varbytes type of the string category with
// an implicit cast to text (§2.4, §5.2, §5.3), and types with modifiers (§2.5) — bounded and widths
// (varbytes, a length) and step64 (int64, a step), flag (the bool class), and tag and scaled, whose
// class follows their typmod (layout-classes.md §13.7 7i) — with a few functions,
// casts and an operator, so the corpus can exercise every class's bytes, keys and plans, a host
// type's unification with a built-in one, and typmods — three functions over the json types, so a
// preloaded type is a host function's parameter (host-types.md §2.2) — six functions with lane
// kernels (extensibility.md §4.2.1 "Lane kernels"), one or more per lane form — six aggregates
// (extensibility.md §4.2.3) covering the folding rules — and lower(icase), mod(ord64, ord64) and
// twice(text): overloads of names dedicated resolvers own and a collatable host result
// (builtin-registration.md §3.8, §3.3 item 8) — declared planner facts on ord_value and
// flag_value (builtin-registration.md §3.3 item 1) — and nine functions over the kernel context,
// non-strict registration and size-scaled cost (builtin-registration.md §3.2 items 1–2, §3.1 item 3;
// extensibility.md §4.2.4) — and twelve functions naming engine kernels instead of callbacks, four of
// them bound to operators (builtin-registration.md §3.2 item 5, D3; extensibility.md §4.2.5) — and
// generic signatures (§3.1 items 1–2, extensibility.md §4.2.6) and call notation: named parameters,
// defaults and VARIADIC (§3.1 item 4, extensibility.md §4.2.7) — and typed kernels, a prepare hook and
// VARIADIC "any" (§3.2 items 3–4, extensibility.md §4.2.8). It has no PostgreSQL counterpart.
package layouts

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	jed "github.com/jackc/jed/impl/go"
)

// ComponentID is the component identity recorded for every type and function.
const ComponentID = "jed.example/layouts"

var (
	ord16 = jed.NewHostIntType("ord16", ComponentID, jed.HostInt16, ordInput, ordOutput)
	ord32 = jed.NewHostIntType("ord32", ComponentID, jed.HostInt32, ordInput, ordOutput)
	ord64 = jed.NewHostIntType("ord64", ComponentID, jed.HostInt64, ordInput, ordOutput)
	// wide16, wide32 and wide64 are a widening chain of the integer classes, joined by implicit
	// kernel casts with graded coercion costs (Register).
	wide16 = jed.NewHostIntType("wide16", ComponentID, jed.HostInt16, ordInput, ordOutput)
	wide32 = jed.NewHostIntType("wide32", ComponentID, jed.HostInt32, ordInput, ordOutput)
	wide64 = jed.NewHostIntType("wide64", ComponentID, jed.HostInt64, ordInput, ordOutput)
	// twin16 casts implicitly to two built-in integer types, i32 and i64, at one cost (Register).
	twin16 = jed.NewHostIntType("twin16", ComponentID, jed.HostInt16, ordInput, ordOutput)
	hex3   = jed.NewHostBytesType("hex3", ComponentID, 3, hexInput(3), hexOutput)
	hex8   = jed.NewHostBytesType("hex8", ComponentID, 8, hexInput(8), hexOutput)
	hex16  = jed.NewHostBytesType("hex16", ComponentID, 16, hexInput(16), hexOutput)
	// icase and opaque are varbytes types of the two kinds of host-types.md §2.3: icase compares by
	// a custom key (its text with ASCII letters lowered), opaque is not comparable.
	icase  = jed.NewHostType("icase", ComponentID, textInput, textOutput).WithKey(icaseKey)
	opaque = jed.NewHostType("opaque", ComponentID, textInput, textOutput).NotComparable()
	// label is a varbytes type of PostgreSQL's string category S, not preferred, with an implicit
	// cast to text: it unifies with text and fills a built-in text slot as varchar does.
	label = jed.NewHostType("label", ComponentID, textInput, textOutput).WithCategory('S')
	// bounded is varchar(n) as a host type (host-types.md §2.5): any text, whose typmod n (1 … 1000)
	// bounds its length in characters — an explicit cast truncates, a store raises 22001.
	bounded = jed.NewHostType("bounded", ComponentID, textInput, textOutput).
		WithTypmod(boundedTypmodIn, parenTypmodOut, boundedApply)
	// widths folds a list of signed adjustments into one stored character limit.
	widths = jed.NewHostType("widths", ComponentID, textInput, textOutput).
		WithTypmod(widthsTypmodIn, parenTypmodOut, boundedApply)
	// step64 is an int64 whose typmod n (1 … 1000000) rounds a value toward zero to a multiple of n
	// in every context.
	step64 = jed.NewHostIntType("step64", ComponentID, jed.HostInt64, ordInput, ordOutput).
		WithIntTypmod(step64TypmodIn, parenTypmodOut, step64Apply)
	// flag is a host type of the bool class (layout-classes.md §13.7 7d): `yes` or `no`, stored,
	// keyed and indexed as a boolean is, but not boolean.
	flag = jed.NewHostBoolType("flag", ComponentID, flagInput, flagOutput)
	// tag and scaled are types whose class follows their typmod (layout-classes.md §13.7 7i): tag is
	// char(n) as a varbytes type whose use tag(n) stores in bytes(n), scaled an int64 whose use
	// scaled(p) stores in the narrowest integer class that holds p decimal digits.
	tag = jed.NewHostType("tag", ComponentID, tagInput, textOutput).
		WithTypmod(tagTypmodIn, parenTypmodOut, tagApply).
		WithClassRule(func(n int32) jed.HostClass { return jed.HostClassOfBytes(int(n)) })
	scaled = jed.NewHostIntType("scaled", ComponentID, jed.HostInt64, ordInput, ordOutput).
		WithIntTypmod(scaledTypmodIn, parenTypmodOut, scaledApply).
		WithClassRule(scaledClass)
	// isodate and rawbytes name engine type codecs (builtin-registration.md §3.6 item 1): isodate is
	// an int32 type whose input and output are date's (date_io), rawbytes a varbytes type whose input
	// and output are bytea's (bytea_io). Neither is date or bytea: each has its own name, no
	// function and no cast but the I/O casts to text. rawbytes adds its own byte-length modifier.
	isodate  = jed.NewHostCodecType("isodate", ComponentID, "date_io")
	rawbytes = jed.NewHostCodecType("rawbytes", ComponentID, "bytea_io").
			WithTypmod(rawbytesTypmodIn, parenTypmodOut, rawbytesApply)
	// shape reads a mixture of identifier and integer modifiers as text.
	shape = jed.NewHostCodecType("shape", ComponentID, "bytea_io").
		WithTextTypmod(shapeTypmodIn, func(int32) string { return "(point,-12)" }, rawbytesApply)
	// isots and isotstz name the codecs with a typmod and a session input (builtin-registration.md
	// §7 step 6c item 6c): isots is an int64 type whose input, output and precision typmod are
	// timestamp's (timestamp_io), isotstz one whose are timestamptz's (timestamptz_io): its input reads
	// an offset-less text in the session zone, and it renders in the session zone.
	isots   = jed.NewHostCodecType("isots", ComponentID, "timestamp_io")
	isotstz = jed.NewHostCodecType("isotstz", ComponentID, "timestamptz_io")
	// ticks is an int64 count of seconds whose typmod u (1 … 86400) is a unit (host-types.md §2.5):
	// typmod_apply cuts a value toward zero to a multiple of u, and its typmod input reads a count of
	// units, so '5'::ticks(60) is 300s where the input and typmod_apply would make it 0s — as
	// PostgreSQL's interval reads '5' under HOUR.
	ticks = jed.NewHostIntType("ticks", ComponentID, jed.HostInt64, ticksInput, ticksOutput).
		WithIntTypmod(ticksTypmodIn, parenTypmodOut, ticksApply).
		WithIntTypmodInput(ticksTypmodInput)
	// zstamp is an int64 count of seconds since 1970-01-01 00:00:00 UTC whose input reads the session
	// (host-types.md §5.1): `N` is that instant, `N local` a wall clock of N seconds in the session time
	// zone, `now` the transaction clock (to the second) and `N coll` N after reading the input
	// collation. Its output, `@N`, is pure.
	zstamp = jed.NewHostIntType("zstamp", ComponentID, jed.HostInt64, nil, zstampOutput).
		WithIntSessionInput(zstampInput)
	// Host types of the float, decimal, interval and jsonb classes (builtin-registration.md §7 step
	// 6c item 6d): celsius is a float64 type with its own input and output (a decimal number with an
	// optional C suffix, rendered with one), kelvin a float32 type naming float32_io, money2 a decimal
	// type naming decimal_io (and so its (p,s) typmod), lapse an interval type naming interval_io (and
	// so its precision typmod), doc a jsonb type naming jsonb_io, and tod an int64 type naming time_io,
	// whose stored range (0 … 24:00:00) a decoded value must meet (XX001). None is the built-in type of
	// its class: each has its own name, no function and no cast but the I/O casts to text.
	celsius = jed.NewHostFloatType("celsius", ComponentID, jed.HostFloat64, celsiusInput, celsiusOutput)
	kelvin  = jed.NewHostCodecType("kelvin", ComponentID, "float32_io")
	money2  = jed.NewHostCodecType("money2", ComponentID, "decimal_io")
	lapse   = jed.NewHostCodecType("lapse", ComponentID, "interval_io")
	doc     = jed.NewHostCodecType("doc", ComponentID, "jsonb_io")
	tod     = jed.NewHostCodecType("tod", ComponentID, "time_io")
)

// celsiusInput reads an optional `-`, one or more ASCII digits, an optional `.` and digits, and an
// optional `C`: a temperature in degrees Celsius. Any other text is 22P02.
func celsiusInput(text string) (float64, error) {
	num := strings.TrimSuffix(text, "C")
	ok := num != "" && num != "-"
	dot := false
	for i, r := range num {
		switch {
		case r >= '0' && r <= '9':
		case r == '-' && i == 0:
		case r == '.' && !dot && i > 0:
			dot = true
		default:
			ok = false
		}
	}
	if !ok || strings.HasSuffix(num, ".") {
		return 0, &jed.EngineError{State: jed.InvalidTextRepresentation, Message: fmt.Sprintf("invalid input syntax for type celsius: %q", text)}
	}
	f, err := strconv.ParseFloat(num, 64)
	if err != nil {
		return 0, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "value out of range for type celsius"}
	}
	return f, nil
}

// celsiusOutput renders the shortest decimal that reads back as v, in positional notation, then C.
func celsiusOutput(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) + "C" }

// ticksInput reads an optional `-` and one or more ASCII digits as a count of seconds.
func ticksInput(text string) (int64, error) {
	digits := strings.TrimPrefix(text, "-")
	if digits == "" {
		return 0, errInput
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, errInput
		}
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "value out of range for type ticks"}
	}
	return n, nil
}

func ticksOutput(v int64) string { return strconv.FormatInt(v, 10) + "s" }

func ticksTypmodIn(mods []int64) (int32, error) {
	return oneModifier(mods, 1, 86400, "unit for type ticks must be between 1 and 86400")
}

// ticksApply cuts v toward zero to a multiple of u, which cannot overflow.
func ticksApply(v int64, u int32, _ bool) (int64, error) { return v - v%int64(u), nil }

// ticksTypmodInput reads a count of units of u seconds.
func ticksTypmodInput(text string, u int32) (int64, error) {
	n, err := ticksInput(text)
	if err != nil {
		return 0, err
	}
	if n > math.MaxInt64/int64(u) || n < math.MinInt64/int64(u) {
		return 0, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "value out of range for type ticks"}
	}
	return n * int64(u), nil
}

// zstampInput reads `N`, `N local`, `N coll` or `now` (zstamp's comment).
func zstampInput(ctx *jed.HostContext, text string) (int64, error) {
	if text == "now" {
		us, err := ctx.TransactionTime()
		if err != nil {
			return 0, err
		}
		return floorDivInt(us, 1_000_000), nil
	}
	num, suffix, _ := strings.Cut(text, " ")
	n, err := ticksInput(num)
	if err != nil {
		return 0, errInput
	}
	switch suffix {
	case "":
		return n, nil
	case "coll":
		if _, err := ctx.Collation(); err != nil {
			return 0, err
		}
		return n, nil
	case "local":
		// The instant whose wall clock in the session zone is n: n less the zone's offset there,
		// read again at the shifted instant across an offset change.
		if n > math.MaxInt64/1_000_000-86400 || n < math.MinInt64/1_000_000+86400 {
			return 0, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "value out of range for type zstamp"}
		}
		off, err := ctx.TimeZoneOffset(n * 1_000_000)
		if err != nil {
			return 0, err
		}
		inst := n - int64(off)
		off2, err := ctx.TimeZoneOffset(inst * 1_000_000)
		if err != nil {
			return 0, err
		}
		return n - int64(off2), nil
	}
	return 0, errInput
}

func zstampOutput(v int64) string { return "@" + strconv.FormatInt(v, 10) }

// floorDivInt is a / b rounded toward negative infinity, b > 0.
func floorDivInt(a, b int64) int64 {
	q := a / b
	if a%b != 0 && a < 0 {
		q--
	}
	return q
}

// tagInput keeps printable ASCII text (0x20–0x7E) as written, so a byte is a character.
func tagInput(text string) ([]byte, error) {
	for i := 0; i < len(text); i++ {
		if text[i] < 0x20 || text[i] > 0x7E {
			return nil, errInput
		}
	}
	return []byte(text), nil
}

func tagTypmodIn(mods []int64) (int32, error) {
	return oneModifier(mods, 1, 255, "length for type tag must be between 1 and 255")
}

// tagApply makes a value exactly n bytes, as char(n) does: a shorter one is padded with spaces; a
// longer one is cut to n when explicit or when every byte past n is a space, else it raises 22001.
func tagApply(body []byte, n int32, explicit bool) ([]byte, error) {
	if len(body) <= int(n) {
		out := make([]byte, n)
		copy(out, body)
		for i := len(body); i < int(n); i++ {
			out[i] = ' '
		}
		return out, nil
	}
	if !explicit {
		for _, c := range body[n:] {
			if c != ' ' {
				return nil, &jed.EngineError{State: jed.StringDataRightTruncation, Message: fmt.Sprintf("value too long for type tag(%d)", n)}
			}
		}
	}
	return body[:n], nil
}

func scaledTypmodIn(mods []int64) (int32, error) {
	return oneModifier(mods, 1, 18, "precision for type scaled must be between 1 and 18")
}

// scaledApply raises 22003 for a value of more than p decimal digits (|v| ≥ 10^p) in every
// context, and leaves any other value as it is.
func scaledApply(v int64, p int32, _ bool) (int64, error) {
	lim := int64(1)
	for i := int32(0); i < p; i++ {
		lim *= 10
	}
	if v <= -lim || v >= lim {
		return 0, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: fmt.Sprintf("value out of range for type scaled(%d)", p)}
	}
	return v, nil
}

// scaledClass is scaled's class rule: int16 for p ≤ 4, int32 for p ≤ 9, int64 otherwise.
func scaledClass(p int32) jed.HostClass {
	switch {
	case p <= 4:
		return jed.HostClassOfInt(jed.HostInt16)
	case p <= 9:
		return jed.HostClassOfInt(jed.HostInt32)
	}
	return jed.HostClassOfInt(jed.HostInt64)
}

// flagInput reads exactly `yes` or `no`.
func flagInput(text string) (bool, error) {
	switch text {
	case "yes":
		return true, nil
	case "no":
		return false, nil
	}
	return false, errInput
}

func flagOutput(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

// oneModifier reads a typmod of exactly one modifier in lo … hi, else 22023 with msg.
func oneModifier(mods []int64, lo, hi int64, msg string) (int32, error) {
	if len(mods) != 1 || mods[0] < lo || mods[0] > hi {
		return 0, &jed.EngineError{State: jed.InvalidParameterValue, Message: msg}
	}
	return int32(mods[0]), nil
}

func boundedTypmodIn(mods []int64) (int32, error) {
	return oneModifier(mods, 1, 1000, "length for type bounded must be between 1 and 1000")
}

func widthsTypmodIn(mods []int64) (int32, error) {
	var total int64
	for _, n := range mods {
		if n < -1000 || n > 1000 {
			return 0, errors.New("invalid width")
		}
		total += n
	}
	if total < 1 || total > 1000 {
		return 0, errors.New("invalid total width")
	}
	return int32(total), nil
}

func rawbytesTypmodIn(mods []int64) (int32, error) {
	return oneModifier(mods, 1, 1000, "length for type rawbytes must be between 1 and 1000")
}

func shapeTypmodIn(mods []string) (int32, error) {
	if len(mods) != 1 && len(mods) != 2 && len(mods) != 4 {
		return 0, &jed.EngineError{State: jed.SyntaxError, Message: "invalid number of type modifiers for type shape"}
	}
	if slices.Equal(mods, []string{"point", "-12"}) || slices.Equal(mods, []string{"point", "-9223372036854775808"}) ||
		slices.Equal(mods, []string{"point", "-12", "Case", "axis"}) ||
		slices.Equal(mods, []string{"123"}) || slices.Equal(mods, []string{"1", "Case"}) {
		return 2, nil
	}
	return 0, errors.New("invalid shape modifiers")
}

func step64TypmodIn(mods []int64) (int32, error) {
	return oneModifier(mods, 1, 1000000, "step for type step64 must be between 1 and 1000000")
}

// parenTypmodOut renders a one-modifier typmod, `(n)`.
func parenTypmodOut(typmod int32) string { return "(" + strconv.FormatInt(int64(typmod), 10) + ")" }

// rawbytesApply limits the decoded body, including arbitrary non-UTF-8 bytes.
func rawbytesApply(body []byte, n int32, explicit bool) ([]byte, error) {
	if len(body) <= int(n) {
		return body, nil
	}
	if !explicit {
		return nil, &jed.EngineError{State: jed.StringDataRightTruncation, Message: fmt.Sprintf("value too long for type rawbytes(%d)", n)}
	}
	return body[:n], nil
}

// boundedApply cuts a value longer than n characters to n when explicit, else raises 22001.
func boundedApply(body []byte, n int32, explicit bool) ([]byte, error) {
	if utf8.RuneCount(body) <= int(n) {
		return body, nil
	}
	if !explicit {
		return nil, &jed.EngineError{State: jed.StringDataRightTruncation, Message: fmt.Sprintf("value too long for type bounded(%d)", n)}
	}
	cut, i := 0, 0
	for cut < int(n) {
		_, size := utf8.DecodeRune(body[i:])
		i += size
		cut++
	}
	return body[:i], nil
}

// step64Apply rounds v toward zero to a multiple of n (the remainder takes v's sign), which cannot
// overflow.
func step64Apply(v int64, n int32, _ bool) (int64, error) { return v - v%int64(n), nil }

// textInput keeps any text as written: the body is its UTF-8.
func textInput(text string) ([]byte, error) { return []byte(text), nil }

func textOutput(body []byte) string { return string(body) }

// icaseKey is the body with ASCII A–Z lowered.
func icaseKey(body []byte) []byte {
	k := make([]byte, len(body))
	for i, c := range body {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		k[i] = c
	}
	return k
}

// errInput makes the engine raise its 22P02 for the text.
var errInput = errors.New("invalid input")

// ordInput reads `#` then an optional `-` and one or more ASCII digits as an i64. The class's range
// is the engine's check.
func ordInput(text string) (int64, error) {
	rest, ok := strings.CutPrefix(text, "#")
	digits := strings.TrimPrefix(rest, "-")
	if !ok || digits == "" {
		return 0, errInput
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, errInput
		}
	}
	n, err := strconv.ParseInt(rest, 10, 64)
	if err != nil {
		return 0, errInput
	}
	return n, nil
}

func ordOutput(v int64) string { return "#" + strconv.FormatInt(v, 10) }

// hexInput reads exactly 2n hex digits, either case.
func hexInput(n int) jed.HostTypeInput {
	return func(text string) ([]byte, error) {
		if len(text) != 2*n {
			return nil, errInput
		}
		b, err := hex.DecodeString(text)
		if err != nil {
			return nil, errInput
		}
		return b, nil
	}
}

func hexOutput(body []byte) string { return hex.EncodeToString(body) }

// intArg reads an integer argument.
func intArg(v jed.Value) int64 {
	var n int64
	_ = v.Scan(&n)
	return n
}

type function struct {
	name   string
	args   []string
	result string
	kernel jed.HostKernel
}

func functions() []function {
	var fs []function
	add := func(name string, args []string, result string, k jed.HostKernel) {
		fs = append(fs, function{name, args, result, k})
	}
	for _, tn := range []struct {
		t    *jed.HostType
		name string
	}{{ord16, "ord16"}, {ord32, "ord32"}, {ord64, "ord64"}} {
		t, name := tn.t, tn.name
		add(name, []string{"i64"}, name, func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			n := intArg(args[0])
			return t.IntValue(n), nil
		})
		add("ord_value", []string{name}, "i64", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			n, _ := args[0].HostInt()
			return jed.IntValue(n), nil
		})
	}
	add("ord_add", []string{"ord64", "i64"}, "ord64", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		a, _ := args[0].HostInt()
		b := intArg(args[1])
		s := a + b
		if (b > 0 && s < a) || (b < 0 && s > a) || (a == math.MinInt64 && b == math.MinInt64) {
			return jed.Value{}, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "ord64 out of range"}
		}
		return ord64.IntValue(s), nil
	})
	add("ord_distance", []string{"ord64", "ord64"}, "i64", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		a, _ := args[0].HostInt()
		b, _ := args[1].HostInt()
		d := a - b
		if (b > 0 && d > a) || (b < 0 && d < a) || d == math.MinInt64 {
			return jed.Value{}, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "ord_distance out of range"}
		}
		if d < 0 {
			d = -d
		}
		return jed.IntValue(d), nil
	})
	// ord_near(a, b): whether two ords are at most 1 apart. Bound to the operator `##`, which declares
	// itself its commutator and PostgreSQL's match selectivity (builtin-registration.md §3.3 items 5, 6).
	add("ord_near", []string{"ord64", "ord64"}, "bool", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		a, _ := args[0].HostInt()
		b, _ := args[1].HostInt()
		if a > b {
			a, b = b, a
		}
		return jed.BoolValue(uint64(b)-uint64(a) <= 1), nil
	})
	// ord_heavy(a): ord_value with a declared cost of 25 per call, which the estimator and the
	// conjunct order count (builtin-registration.md §3.3 item 5).
	add("ord_heavy", []string{"ord64"}, "i64", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		n, _ := args[0].HostInt()
		return jed.IntValue(n), nil
	})
	for _, tn := range []struct {
		t    *jed.HostType
		name string
	}{{hex3, "hex3"}, {hex8, "hex8"}, {hex16, "hex16"}} {
		t, name := tn.t, tn.name
		add(name, []string{"bytea"}, name, func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			var b []byte
			_ = args[0].Scan(&b)
			return t.Value(b), nil
		})
		add("hex_bytes", []string{name}, "bytea", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			return jed.ByteaValue(args[0].HostBody()), nil
		})
	}
	add("label_text", []string{"label"}, "text", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		return jed.TextValue(string(args[0].HostBody())), nil
	})
	add("step64", []string{"i64"}, "step64", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		return step64.IntValue(intArg(args[0])), nil
	})
	add("step_value", []string{"step64"}, "i64", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		n, _ := args[0].HostInt()
		return jed.IntValue(n), nil
	})
	add("flag", []string{"bool"}, "flag", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		var b bool
		_ = args[0].Scan(&b)
		return flag.BoolValue(b), nil
	})
	add("flag_value", []string{"flag"}, "bool", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		b, _ := args[0].HostBool()
		return jed.BoolValue(b), nil
	})
	// flag_from_int and ord_from_bool build their result in another class's form, so the engine's
	// 22000 applies (host-types.md §2.1).
	add("flag_from_int", []string{"i64"}, "flag", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		return jed.HostIntValue("flag", intArg(args[0])), nil
	})
	add("ord_from_bool", []string{"bool"}, "ord64", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		var b bool
		_ = args[0].Scan(&b)
		return jed.HostBoolValue("ord64", b), nil
	})
	// widest and rung grade the wide16 → wide32 → wide64 chain's coercion costs (host-types.md §6.2,
	// builtin-registration.md D9): each names the overload it ran.
	for _, w := range []string{"wide32", "wide64"} {
		add("widest", []string{w}, "text", func(_ *jed.HostContext, _ []jed.Value) (jed.Value, error) {
			return jed.TextValue(w), nil
		})
	}
	for _, sig := range [][]string{{"wide32", "wide64"}, {"wide64", "wide32"}} {
		label := sig[0] + "," + sig[1]
		add("rung", sig, "text", func(_ *jed.HostContext, _ []jed.Value) (jed.Value, error) {
			return jed.TextValue(label), nil
		})
	}
	// json_size, jsonb_count and path_size take the json types (host-types.md §2.2, §11.1): any
	// preloaded type may be a host function's parameter.
	add("json_size", []string{"json"}, "i64", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		// A json value's text, as stored.
		return jed.IntValue(int64(len(args[0].String()))), nil
	})
	add("jsonb_count", []string{"jsonb"}, "i64", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		var n jed.JSONNode
		if err := args[0].Scan(&n); err != nil {
			return jed.Value{}, err
		}
		switch n.Kind {
		case jed.JObject:
			return jed.IntValue(int64(len(n.Obj))), nil
		case jed.JArray:
			return jed.IntValue(int64(len(n.Arr))), nil
		}
		return jed.IntValue(0), nil
	})
	add("path_size", []string{"jsonpath"}, "i64", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		// A jsonpath value's canonical text.
		return jed.IntValue(int64(len(args[0].String()))), nil
	})
	// lower(icase) → icase and mod(ord64, ord64) → ord64 overload names a dedicated resolver owns
	// (lower/upper's, and mod's among hand_resolved_functions): each is called once the resolver
	// declines the call (extensibility.md §4.2 "A name a dedicated resolver owns").
	add("lower", []string{"icase"}, "icase", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		return icase.Value(icaseKey(args[0].HostBody())), nil
	})
	add("mod", []string{"ord64", "ord64"}, "ord64", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		a, _ := args[0].HostInt()
		b, _ := args[1].HostInt()
		if b == 0 {
			return jed.Value{}, &jed.EngineError{State: jed.DivisionByZero, Message: "division by zero"}
		}
		if b == -1 {
			return ord64.IntValue(0), nil
		}
		return ord64.IntValue(a % b), nil
	})
	// twice(text) → text: the text written twice, a host function with a collatable result, so the
	// call carries its argument's collation (collation.md §1 "Function results").
	add("twice", []string{"text"}, "text", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		t := args[0].String()
		return jed.TextValue(t + t), nil
	})
	return fs
}

type laneFunction struct {
	name   string
	args   []string
	result string
	kernel jed.HostLaneKernel
}

// laneFail is a lane kernel's failure at row i with SQLSTATE state.
func laneFail(i int, state jed.SQLState, msg string) error {
	return &jed.LaneError{Row: i, Err: &jed.EngineError{State: state, Message: msg}}
}

// laneFunctions are the functions registered with lane kernels only (host-types.md §11.1), one or
// more per lane form, so the corpus drives every form through the prefetch sites.
func laneFunctions() []laneFunction {
	return []laneFunction{
		// lane_scale(i64, i32) → i64: the product; overflow fails at its row.
		{"lane_scale", []string{"i64", "i32"}, "i64", func(_ *jed.HostContext, args []jed.Lane, out *jed.LaneOut) error {
			for i, a := range args[0].Int64 {
				b := int64(args[1].Int32[i])
				p := a * b
				if a != 0 && p/a != b {
					return laneFail(i, jed.NumericValueOutOfRange, "lane_scale out of range")
				}
				out.Int64[i] = p
			}
			return nil
		}},
		// lane_ord(ord16) → i16: the value negated; -32768 has no negation in an i16.
		{"lane_ord", []string{"ord16"}, "i16", func(_ *jed.HostContext, args []jed.Lane, out *jed.LaneOut) error {
			for i, v := range args[0].Int16 {
				if v == math.MinInt16 {
					return laneFail(i, jed.NumericValueOutOfRange, "lane_ord out of range")
				}
				out.Int16[i] = -v
			}
			return nil
		}},
		// lane_flip(hex8) → hex8: the eight bytes in reverse order.
		{"lane_flip", []string{"hex8"}, "hex8", func(_ *jed.HostContext, args []jed.Lane, out *jed.LaneOut) error {
			in, s := args[0].Bytes, args[0].Stride
			for i := 0; i < len(in); i += s {
				for k := range s {
					out.Bytes[i+k] = in[i+s-1-k]
				}
			}
			return nil
		}},
		// lane_tag(label, bool) → label: ASCII letters raised when the flag is true, lowered when false.
		{"lane_tag", []string{"label", "bool"}, "label", func(_ *jed.HostContext, args []jed.Lane, out *jed.LaneOut) error {
			blob, ends := args[0].Bytes, args[0].Ends
			start := uint32(0)
			for i, end := range ends {
				upper := args[1].Bool[i]
				t := make([]byte, end-start)
				for k, c := range blob[start:end] {
					switch {
					case upper && c >= 'a' && c <= 'z':
						c -= 'a' - 'A'
					case !upper && c >= 'A' && c <= 'Z':
						c += 'a' - 'A'
					}
					t[k] = c
				}
				out.Var[i] = t
				start = end
			}
			return nil
		}},
		// lane_flag_not(flag) → flag: the flag negated, over a bool lane.
		{"lane_flag_not", []string{"flag"}, "flag", func(_ *jed.HostContext, args []jed.Lane, out *jed.LaneOut) error {
			for i, v := range args[0].Bool {
				out.Bool[i] = !v
			}
			return nil
		}},
		// lane_ratio(f32, f64) → f64: the first divided by the second, in f64; a zero divisor fails.
		{"lane_ratio", []string{"f32", "f64"}, "f64", func(_ *jed.HostContext, args []jed.Lane, out *jed.LaneOut) error {
			for i, a := range args[0].Float32 {
				b := args[1].Float64[i]
				if b == 0 {
					return laneFail(i, jed.DivisionByZero, "division by zero")
				}
				out.Float64[i] = float64(a) / b
			}
			return nil
		}},
	}
}

// ordSum is the sum of two ord64 values, 22003 on overflow.
func ordSum(a, b int64) (int64, error) {
	s := a + b
	if (b > 0 && s < a) || (b < 0 && s > a) {
		return 0, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "ord64 out of range"}
	}
	return s, nil
}

// aggregates are the extension's six aggregates (host-types.md §11.1), each with the default cost and
// a component identity in the functions' style.
func aggregates() []*jed.HostAggregate {
	row := func(name string, args []string, state, result string, step jed.HostAggregateStep) *jed.HostAggregate {
		return jed.NewHostAggregate(name, args, state, result, step).WithComponentID(componentOf(name, args))
	}
	lane := func(name string, args []string, state, result string, step jed.HostAggregateLaneStep) *jed.HostAggregate {
		return jed.NewHostLaneAggregate(name, args, state, result, step).WithComponentID(componentOf(name, args))
	}
	ordStep := func(_ *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
		a, _ := state.HostInt()
		b, _ := args[0].HostInt()
		s, err := ordSum(a, b)
		if err != nil {
			return jed.Value{}, err
		}
		return ord64.IntValue(s), nil
	}
	return []*jed.HostAggregate{
		// ord_sum(ord64) → ord64: no initial state, so the first value is the state.
		row("ord_sum", []string{"ord64"}, "ord64", "ord64", ordStep),
		// sum(ord32) → ord64: overloads the built-in sum; the state starts at #0.
		row("sum", []string{"ord32"}, "ord64", "ord64", ordStep).
			WithInitial(ord64.IntValue(0)),
		// lane_sumsq(i64) → i64: the sum of squares over an int64 lane.
		lane("lane_sumsq", []string{"i64"}, "i64", "i64", func(_ *jed.HostContext, state jed.Value, args []jed.Lane) (jed.Value, error) {
			acc := intArg(state)
			for i, v := range args[0].Int64 {
				sq := v * v
				if v != 0 && (sq/v != v || sq < 0) {
					return jed.Value{}, laneFail(i, jed.NumericValueOutOfRange, "lane_sumsq out of range")
				}
				s := acc + sq
				if s < acc {
					return jed.Value{}, laneFail(i, jed.NumericValueOutOfRange, "lane_sumsq out of range")
				}
				acc = s
			}
			return jed.IntValue(acc), nil
		}).WithInitial(jed.IntValue(0)),
		// hex_xor(hex8) → hex8: the bytewise XOR over a bytes(8) lane; the first value is the state.
		lane("hex_xor", []string{"hex8"}, "hex8", "hex8", func(_ *jed.HostContext, state jed.Value, args []jed.Lane) (jed.Value, error) {
			acc := state.HostBody()
			in, n := args[0].Bytes, args[0].Stride
			for i := 0; i < len(in); i += n {
				for k := range n {
					acc[k] ^= in[i+k]
				}
			}
			return hex8.Value(acc), nil
		}),
		// label_join(label) → text: the labels joined with ',' in fold order, bracketed by the final.
		row("label_join", []string{"label"}, "label", "text", func(_ *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
			acc := state.HostBody()
			if len(acc) > 0 {
				acc = append(acc, ',')
			}
			return label.Value(append(acc, args[0].HostBody()...)), nil
		}).WithInitial(label.Value(nil)).
			WithFinal(func(_ *jed.HostContext, state jed.Value) (jed.Value, error) {
				return jed.TextValue("[" + string(state.HostBody()) + "]"), nil
			}).
			OrderDependent(),
		// sum_until_neg(i64) → i64: the sum, until a negative value makes the state NULL for good.
		row("sum_until_neg", []string{"i64"}, "i64", "i64", func(_ *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
			v := intArg(args[0])
			if v < 0 {
				return jed.NullValue(), nil
			}
			acc := intArg(state)
			s := acc + v
			if s < acc {
				return jed.Value{}, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "sum_until_neg out of range"}
			}
			return jed.IntValue(s), nil
		}).WithInitial(jed.IntValue(0)),
	}
}

// contextFunction is one of the functions registered last, each with its own volatility,
// strictness and size-scaled cost (contextFunctions), and one kernel form: row, batch or lane.
type contextFunction struct {
	name       string
	args       []string
	result     string
	volatility jed.Volatility
	strict     bool
	perByte    int64
	row        jed.HostKernel
	batch      jed.HostBatchKernel
	lane       jed.HostLaneKernel
}

// contextFunctions exercise the kernel context, a non-strict registration and a size-scaled cost
// (host-types.md §11.1), registered in this order after the aggregates. ord_or_zero is a lane
// kernel and ctx_burn, zone_offset, zone_offset_immutable and sized_len are batch kernels, so the
// prefetch sites (extensibility.md §4.2.1) see a NULL lane row, a speculative charge, a speculative
// zone read, a speculative gating failure and a prefetched size charge.
func contextFunctions() []contextFunction {
	counter := jed.NewSessionKeyWithInitializer(func() *int64 { return new(int64) })
	return []contextFunction{
		// ord_or_zero(ord64) → ord64: its argument, or #0 for NULL — CALLED ON NULL INPUT, a lane
		// kernel reading the lane's Nulls.
		{
			name: "ord_or_zero", args: []string{"ord64"}, result: "ord64", volatility: jed.VolatilityImmutable,
			lane: func(_ *jed.HostContext, args []jed.Lane, out *jed.LaneOut) error {
				for i, v := range args[0].Int64 {
					if args[0].Nulls != nil && args[0].Nulls[i] {
						v = 0
					}
					out.Int64[i] = v
				}
				return nil
			},
		},
		// ctx_burn(i64) → i64: charges one unit per step for n steps, each charge guarded, and
		// returns n.
		{
			name: "ctx_burn", args: []string{"i64"}, result: "i64", volatility: jed.VolatilityImmutable, strict: true,
			batch: func(ctx *jed.HostContext, args [][]jed.Value, out []jed.Value) ([]jed.Value, error) {
				for _, v := range args[0] {
					n := intArg(v)
					for range n {
						if err := ctx.Charge(1); err != nil {
							return out, err
						}
					}
					out = append(out, jed.IntValue(n))
				}
				return out, nil
			},
		},
		// ctx_reserve(i64) → i64: reserves n scalar bytes and returns n.
		{
			name: "ctx_reserve", args: []string{"i64"}, result: "i64", volatility: jed.VolatilityImmutable, strict: true,
			row: func(ctx *jed.HostContext, args []jed.Value) (jed.Value, error) {
				n := intArg(args[0])
				if err := ctx.ReserveScalar(n); err != nil {
					return jed.Value{}, err
				}
				return jed.IntValue(n), nil
			},
		},
		// zone_offset(timestamptz) → i64: the session time zone's UTC offset, in seconds, at the
		// instant — STABLE, so it may read the zone.
		{
			name: "zone_offset", args: []string{"timestamptz"}, result: "i64", volatility: jed.VolatilityStable, strict: true,
			batch: zoneOffsets,
		},
		// random_i64() → i64: eight bytes of the random source, big-endian — VOLATILE.
		{
			name: "random_i64", result: "i64", volatility: jed.VolatilityVolatile, strict: true,
			row: func(ctx *jed.HostContext, _ []jed.Value) (jed.Value, error) {
				var b [8]byte
				if err := ctx.RandomFill(b[:]); err != nil {
					return jed.Value{}, err
				}
				var n int64
				for _, x := range b {
					n = n<<8 | int64(x)
				}
				return jed.IntValue(n), nil
			},
		},
		// zone_offset_immutable(timestamptz) → i64: zone_offset misdeclared IMMUTABLE, so its read
		// of the zone fails with 38004.
		{
			name: "zone_offset_immutable", args: []string{"timestamptz"}, result: "i64", volatility: jed.VolatilityImmutable,
			strict: true, batch: zoneOffsets,
		},
		// sized_len(text) → i64: the text's length in bytes, declaring a size-scaled cost of one
		// unit per argument byte.
		{
			name: "sized_len", args: []string{"text"}, result: "i64", volatility: jed.VolatilityImmutable, strict: true,
			perByte: 1,
			batch: func(_ *jed.HostContext, args [][]jed.Value, out []jed.Value) ([]jed.Value, error) {
				for _, v := range args[0] {
					out = append(out, jed.IntValue(int64(len(v.String()))))
				}
				return out, nil
			},
		},
		{
			name: "ctx_session_count", result: "i64", volatility: jed.VolatilityVolatile, strict: true,
			row: func(ctx *jed.HostContext, _ []jed.Value) (jed.Value, error) {
				n, _, err := counter.Get(ctx)
				if err != nil {
					return jed.Value{}, err
				}
				*n++
				return jed.IntValue(*n), nil
			},
		},
		{
			name: "ctx_session_immutable", result: "i64", volatility: jed.VolatilityImmutable, strict: true,
			row: func(ctx *jed.HostContext, _ []jed.Value) (jed.Value, error) {
				_, _, err := counter.Get(ctx)
				return jed.IntValue(0), err
			},
		},
	}
}

// zoneOffsets is zone_offset's kernel: the session zone's offset at each timestamptz argument.
func zoneOffsets(ctx *jed.HostContext, args [][]jed.Value, out []jed.Value) ([]jed.Value, error) {
	for _, v := range args[0] {
		var t time.Time
		if err := v.Scan(&t); err != nil {
			return out, err
		}
		off, err := ctx.TimeZoneOffset(t.UnixMicro())
		if err != nil {
			return out, err
		}
		out = append(out, jed.IntValue(int64(off)))
	}
	return out, nil
}

// kernelFunction is one of the functions registered after the context functions, each naming an
// engine kernel (engineKernelFunctions).
type kernelFunction struct {
	name   string
	args   []string
	result string
	kernel string
	// restated declares every one of the kernel's facts (IMMUTABLE, traps, strict, no equality
	// preservation), which a registration may restate but not change.
	restated bool
}

// engineKernelFunctions name engine kernels (extensibility.md §4.2.5), registered in this order
// after the context functions: the integer kernels over ord64, ord16 and i64, three text kernels
// over text, and ord_plus_restated, int64_add restating the kernel's facts. ord_plus, ord_minus, ord_quot and
// ord16_plus also back the operators `ord64 + ord64`, `ord64 - ord64`, `ord64 / ord64` and
// `ord16 + ord16` (Register).
func engineKernelFunctions() []kernelFunction {
	o64 := []string{"ord64", "ord64"}
	return []kernelFunction{
		{name: "ord_plus", args: o64, result: "ord64", kernel: "int64_add"},
		{name: "ord_minus", args: o64, result: "ord64", kernel: "int64_sub"},
		{name: "ord_quot", args: o64, result: "ord64", kernel: "int64_div"},
		{name: "ord_negate", args: []string{"ord64"}, result: "ord64", kernel: "int64_neg"},
		{name: "ord_magnitude", args: []string{"ord64"}, result: "ord64", kernel: "int64_abs"},
		{name: "ord16_plus", args: []string{"ord16", "ord16"}, result: "ord16", kernel: "int16_add"},
		{name: "i64_plus", args: []string{"i64", "i64"}, result: "i64", kernel: "int64_add"},
		{name: "ord_from_sum", args: []string{"i64", "i64"}, result: "ord64", kernel: "int64_add"},
		{name: "shout", args: []string{"text"}, result: "text", kernel: "text_upper"},
		{name: "glue", args: []string{"text", "text"}, result: "text", kernel: "text_concat"},
		{name: "clip", args: []string{"text"}, result: "text", kernel: "text_btrim"},
		{name: "ord_plus_restated", args: o64, result: "ord64", kernel: "int64_add", restated: true},
		// A family slot and a promoted result over a row kernel offered once its rows registered
		// through the public path (builtin-registration.md §7 step 6c item 3).
		{name: "magnitude", args: []string{"family:float"}, result: "promoted", kernel: "float_abs"},
		// The unary ord_sum is the aggregate. Its binary counterpart adds two values.
		{name: "ord_sum", args: o64, result: "ord64", kernel: "int64_add"},
	}
}

// engineKernelAggregates are the aggregates naming engine aggregate kernels
// (builtin-registration.md §8 item 12 (a); host-types.md §11.1): the built-in sum, var_pop,
// count(*), count, min, array_agg and string_agg's kernels over ord64 and the polymorphic
// pseudo-types.
func engineKernelAggregates() []kernelFunction {
	return []kernelFunction{
		{name: "ksum", args: []string{"ord64"}, result: "decimal", kernel: "int64_sum"},
		{name: "kspread", args: []string{"ord64"}, result: "decimal", kernel: "integer_var_pop"},
		{name: "kcount", args: nil, result: "i64", kernel: "star_count"},
		{name: "kcount", args: []string{"any"}, result: "i64", kernel: "any_count"},
		{name: "kmin", args: []string{"anyelement"}, result: "anyelement", kernel: "any_min"},
		{name: "kgather", args: []string{"anyelement"}, result: "anyarray", kernel: "any_array_agg"},
		{name: "kglue", args: []string{"text", "text"}, result: "text", kernel: "text_string_agg"},
	}
}

// componentOf is a function's component identity: the extension's, its name and its argument types.
func componentOf(name string, args []string) string {
	return ComponentID + "/" + name + "(" + strings.Join(args, ",") + ")"
}

// Register adds the twenty types (two naming engine type codecs), their functions, json_size, jsonb_count, path_size,
// lower(icase), mod(ord64, ord64), twice(text), widest and rung, the i64/ord64, i64/step64 and
// boolean/flag casts, the implicit label → text cast, the wide chain's and twin16's kernel casts, `ord64 + i64`,
// `ord64 <-> ord64`,
// `ord64 ^ ord64`, `ord64 ## ord64` (ord_near), ord_heavy (declared cost 25), the six
// lane-kernel functions, the six aggregates, the seven context functions, the fourteen
// engine-kernel functions, the seven engine-kernel aggregates, the four operators, the thirteen generic-signature functions
// (signatureFunctions), the nine call-notation functions (notationFunctions) and the five typed
// functions (typedFunctions) to b, then the kernels, prefix operators, aggregate extras, set
// functions and set kernels, the eleven window functions (windowFunctions) and three window kernels
// (windowKernels), and last the ordered-set aggregates and their kernel (registerOrderedSet), all
// under the one component ComponentID (EnvironmentBuilder.Component), so the overloads among them
// are ranked together, ambiguous on a tie (builtin-registration.md D1).
func Register(b *jed.EnvironmentBuilder) error { return b.Component(ComponentID, register) }

func register(b *jed.EnvironmentBuilder) error {
	for _, t := range []*jed.HostType{ord16, ord32, ord64, hex3, hex8, hex16, icase, opaque, label, bounded, step64, flag, tag, scaled, wide16, wide32, wide64, isodate, rawbytes, shape, widths, twin16, isots, isotstz, ticks, zstamp, celsius, kelvin, money2, lapse, doc, tod} {
		if err := b.RegisterType(t); err != nil {
			return err
		}
	}
	for _, f := range functions() {
		hf := jed.NewHostFunction(f.name, f.args, f.result, f.kernel).
			WithVolatility(jed.VolatilityImmutable).
			WithComponentID(componentOf(f.name, f.args))
		switch f.name {
		case "ord_value":
			// Reads the integer an ord value carries: it cannot fail, and equal ords give equal
			// integers. It backs the explicit ord64 → i64 cast, which takes the same facts.
			hf.WithTraps(false).WithPreservesEquality(true)
		case "flag_value":
			// Reads a flag's boolean: it cannot fail. It preserves equality too, but declares only
			// traps = false — an under-claim, still true — so the corpus shows a function that moves
			// into a plain body and not into a grouped or DISTINCT one (planner.md §3.2).
			hf.WithTraps(false)
		case "ord_heavy":
			hf.WithCost(25)
		}
		// step_value, as total as ord_value, declares neither: a call of it never moves.
		if err := b.RegisterFunction(hf); err != nil {
			return err
		}
	}
	if err := b.RegisterCast(jed.NewHostCast("i64", "ord64", "ord64", jed.CastAssignment)); err != nil {
		return err
	}
	if err := b.RegisterCast(jed.NewHostCast("ord64", "i64", "ord_value", jed.CastExplicit)); err != nil {
		return err
	}
	if err := b.RegisterCast(jed.NewHostCast("label", "text", "label_text", jed.CastImplicit)); err != nil {
		return err
	}
	for _, op := range []*jed.HostOperator{
		jed.NewHostOperator("+", "ord_add", "ord64", "i64"),
		// The distance commutes with itself.
		jed.NewHostOperator("<->", "ord_distance", "ord64", "ord64").WithCommutator("<->"),
		// `^` is ranked on its own rung (tighter than `* / %`) but has no built-in meaning; binding
		// it lets the corpus witness that rung.
		jed.NewHostOperator("^", "ord_distance", "ord64", "ord64"),
		// `##` (at most 1 apart) commutes with itself and estimates as PostgreSQL's match class.
		jed.NewHostOperator("##", "ord_near", "ord64", "ord64").WithCommutator("##").WithSelectivity(jed.SelectivityMatch),
	} {
		if err := b.RegisterOperator(op); err != nil {
			return err
		}
	}
	if err := b.RegisterCast(jed.NewHostCast("i64", "step64", "step64", jed.CastAssignment)); err != nil {
		return err
	}
	if err := b.RegisterCast(jed.NewHostCast("step64", "i64", "step_value", jed.CastExplicit)); err != nil {
		return err
	}
	if err := b.RegisterCast(jed.NewHostCast("bool", "flag", "flag", jed.CastAssignment)); err != nil {
		return err
	}
	if err := b.RegisterCast(jed.NewHostCast("flag", "bool", "flag_value", jed.CastExplicit)); err != nil {
		return err
	}
	// The wide chain: implicit casts computed directly by the integer conversion kernels, graded by
	// their coercion costs as jed's integer widenings are (1 a step, 2 two steps), and a narrowing
	// assignment cast back (builtin-registration.md §3.5 items 2–3).
	for _, c := range []*jed.HostCast{
		jed.NewEngineKernelCast("wide16", "wide32", "int16_to_int32", jed.CastImplicit).WithCost(1),
		jed.NewEngineKernelCast("wide32", "wide64", "int32_to_int64", jed.CastImplicit).WithCost(1),
		jed.NewEngineKernelCast("wide16", "wide64", "int16_to_int64", jed.CastImplicit).WithCost(2),
		jed.NewEngineKernelCast("wide64", "wide16", "int64_to_int16", jed.CastAssignment),
		// twin16 reaches i32 and i64 at the default cost each: a call with one overload per integer
		// type (abs) ties, as PostgreSQL's abs(int4) and abs(int8) would (host-types.md §11.1).
		jed.NewEngineKernelCast("twin16", "i32", "int16_to_int32", jed.CastImplicit),
		jed.NewEngineKernelCast("twin16", "i64", "int16_to_int64", jed.CastImplicit),
	} {
		if err := b.RegisterCast(c); err != nil {
			return err
		}
	}
	for _, f := range laneFunctions() {
		hf := jed.NewHostLaneFunction(f.name, f.args, f.result, f.kernel).
			WithVolatility(jed.VolatilityImmutable).
			WithComponentID(componentOf(f.name, f.args))
		if err := b.RegisterFunction(hf); err != nil {
			return err
		}
	}
	for _, a := range aggregates() {
		if err := b.RegisterAggregate(a); err != nil {
			return err
		}
	}
	for _, f := range contextFunctions() {
		var hf *jed.HostFunction
		switch {
		case f.batch != nil:
			hf = jed.NewHostBatchFunction(f.name, f.args, f.result, f.batch)
		case f.lane != nil:
			hf = jed.NewHostLaneFunction(f.name, f.args, f.result, f.lane)
		default:
			hf = jed.NewHostFunction(f.name, f.args, f.result, f.row)
		}
		hf.WithVolatility(f.volatility).
			WithStrict(f.strict).
			WithSizeCost(f.perByte).
			WithComponentID(componentOf(f.name, f.args))
		if err := b.RegisterFunction(hf); err != nil {
			return err
		}
	}
	for _, f := range engineKernelFunctions() {
		hf := jed.NewEngineKernelFunction(f.name, f.args, f.result, f.kernel).
			WithComponentID(componentOf(f.name, f.args))
		if f.restated {
			hf.WithVolatility(jed.VolatilityImmutable).WithTraps(true).WithStrict(true).WithPreservesEquality(false)
		}
		if err := b.RegisterFunction(hf); err != nil {
			return err
		}
	}
	for _, a := range engineKernelAggregates() {
		agg := jed.NewEngineKernelAggregate(a.name, a.args, a.result, a.kernel).WithComponentID(componentOf(a.name, a.args))
		if err := b.RegisterAggregate(agg); err != nil {
			return err
		}
	}
	for _, op := range []*jed.HostOperator{
		jed.NewHostOperator("+", "ord_plus", "ord64", "ord64").WithCommutator("+"),
		jed.NewHostOperator("-", "ord_minus", "ord64", "ord64"),
		jed.NewHostOperator("/", "ord_quot", "ord64", "ord64"),
		jed.NewHostOperator("+", "ord16_plus", "ord16", "ord16").WithCommutator("+"),
	} {
		if err := b.RegisterOperator(op); err != nil {
			return err
		}
	}
	for _, f := range signatureFunctions() {
		hf := jed.NewHostFunction(f.name, f.args, f.result, f.kernel).
			WithVolatility(jed.VolatilityImmutable).
			WithComponentID(componentOf(f.name, f.args))
		if err := b.RegisterFunction(hf); err != nil {
			return err
		}
	}
	for _, f := range notationFunctions() {
		if err := b.RegisterFunction(f); err != nil {
			return err
		}
	}
	for _, f := range typedFunctions() {
		if err := b.RegisterFunction(f); err != nil {
			return err
		}
	}
	for _, k := range kernels() {
		if err := b.RegisterKernel(k); err != nil {
			return err
		}
	}
	if err := registerPrefix(b); err != nil {
		return err
	}
	if err := registerAggregateExtras(b); err != nil {
		return err
	}
	for _, f := range setFunctions() {
		if err := b.RegisterFunction(f); err != nil {
			return err
		}
	}
	for _, k := range setKernels() {
		if err := b.RegisterKernel(k); err != nil {
			return err
		}
	}
	for _, f := range windowFunctions() {
		if err := b.RegisterFunction(f); err != nil {
			return err
		}
	}
	for _, k := range windowKernels() {
		if err := b.RegisterKernel(k); err != nil {
			return err
		}
	}
	if err := registerOrderedSet(b); err != nil {
		return err
	}
	if err := registerBand(b); err != nil {
		return err
	}
	return registerWordset(b)
}

// band64 is an int64-class type ("#n", as ord64) with a GiST operator class of its own
// (builtin-registration.md §7 step 7c): `v ~= q` holds when v lies in band q, floor(v / 10) = q, and
// band_ops bounds a subtree by the [min, max] of its values, whose routines read the class's key
// bytes (big-endian, sign bit flipped). band_ops also lists the type's `=` (§7 step 7d).
var band64 = jed.NewHostIntType("band64", ComponentID, jed.HostInt64, ordInput, ordOutput)

// bandOf is floor(v / 10): monotonic, so a [min, max] bound holds every band between its ends'.
func bandOf(v int64) int64 {
	q := v / 10
	if v%10 < 0 {
		q--
	}
	return q
}

// bandKey decodes an int64 key image (big-endian, sign bit flipped) back to its value.
func bandKey(k []byte) int64 {
	var u uint64
	for _, c := range k[:8] {
		u = u<<8 | uint64(c)
	}
	return int64(u ^ (1 << 63))
}

func registerBand(b *jed.EnvironmentBuilder) error {
	if err := b.RegisterType(band64); err != nil {
		return err
	}
	inBand := jed.NewHostFunction("band_has", []string{"band64", "i64"}, "boolean",
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			v, _ := args[0].HostInt()
			return jed.BoolValue(bandOf(v) == intArg(args[1])), nil
		}).WithVolatility(jed.VolatilityImmutable).WithComponentID(componentOf("band_has", []string{"band64", "i64"}))
	if err := b.RegisterFunction(inBand); err != nil {
		return err
	}
	toBand := jed.NewHostFunction("band64", []string{"i64"}, "band64",
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			return band64.IntValue(intArg(args[0])), nil
		}).
		WithVolatility(jed.VolatilityImmutable).WithComponentID(componentOf("band64", []string{"i64"}))
	if err := b.RegisterFunction(toBand); err != nil {
		return err
	}
	if err := b.RegisterCast(jed.NewHostCast("i64", "band64", "band64", jed.CastAssignment)); err != nil {
		return err
	}
	for _, symbol := range []string{"~=", "~", "~~"} {
		if err := b.RegisterOperator(jed.NewHostOperator(symbol, "band_has", "band64", "i64")); err != nil {
			return err
		}
	}
	// A scalar or array probe uses the same interval test at leaves and branches.
	hasBand := func(q jed.Value, lo, hi int64) bool {
		if q.Kind() != jed.ValArray {
			band := intArg(q)
			return lo <= band && band <= hi
		}
		var a jed.ArrayVal
		_ = q.Scan(&a)
		for _, v := range a.Elements {
			if !v.IsNull() {
				if band := intArg(v); lo <= band && band <= hi {
					return true
				}
			}
		}
		return false
	}
	sig := []string{"band64", "i64[]"}
	anyBand := jed.NewHostFunction("band_has", sig, "boolean", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		v, _ := args[0].HostInt()
		band := bandOf(v)
		return jed.BoolValue(hasBand(args[1], band, band)), nil
	}).WithVolatility(jed.VolatilityImmutable).WithComponentID(componentOf("band_has", sig))
	if err := b.RegisterFunction(anyBand); err != nil {
		return err
	}
	if err := b.RegisterOperator(jed.NewHostOperator("~=", "band_has", "band64", "i64[]")); err != nil {
		return err
	}
	// A NULL-accepting strategy and a volatile commuted call exercise probe eligibility.
	orNull := jed.NewHostFunction("band_or_null", []string{"band64", "i64"}, "boolean",
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			if args[0].IsNull() || args[1].IsNull() {
				return jed.BoolValue(true), nil
			}
			v, _ := args[0].HostInt()
			return jed.BoolValue(bandOf(v) == intArg(args[1])), nil
		}).WithStrict(false).WithVolatility(jed.VolatilityImmutable).
		WithComponentID(componentOf("band_or_null", []string{"band64", "i64"}))
	if err := b.RegisterFunction(orNull); err != nil {
		return err
	}
	if err := b.RegisterOperator(jed.NewHostOperator("~#", "band_or_null", "band64", "i64")); err != nil {
		return err
	}
	volatile := jed.NewHostFunction("band_volatile", []string{"i64", "band64"}, "boolean",
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			v, _ := args[1].HostInt()
			return jed.BoolValue(bandOf(v) == intArg(args[0])), nil
		}).WithVolatility(jed.VolatilityVolatile).
		WithComponentID(componentOf("band_volatile", []string{"i64", "band64"}))
	if err := b.RegisterFunction(volatile); err != nil {
		return err
	}
	if err := b.RegisterOperator(jed.NewHostOperator("~%", "band_volatile", "i64", "band64").WithCommutator("~=")); err != nil {
		return err
	}
	nearArgs := []string{"band64", "band64", "f64"}
	near := jed.NewHostFunction("band_near", nearArgs, "boolean",
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			a, _ := args[0].HostInt()
			c, _ := args[1].HostInt()
			var radius float64
			_ = args[2].Scan(&radius)
			return jed.BoolValue(math.Abs(float64(a)-float64(c)) <= radius), nil
		}).WithVolatility(jed.VolatilityImmutable).WithTraps(false).
		WithComponentID(componentOf("band_near", nearArgs))
	if err := b.RegisterFunction(near); err != nil {
		return err
	}
	ltArgs := []string{"band64", "band64"}
	lt := jed.NewEngineKernelFunction("band_lt", ltArgs, "boolean", "integer_lt").
		WithComponentID(componentOf("band_lt", ltArgs))
	if err := b.RegisterFunction(lt); err != nil {
		return err
	}
	for _, distance := range []struct{ symbol, name string }{
		{"<^>", "band_distance"}, {"<#>", "band_nullable_distance"},
	} {
		f := jed.NewHostFunction(distance.name, ltArgs, "f64",
			func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
				a, _ := args[0].HostInt()
				c, _ := args[1].HostInt()
				if distance.symbol == "<#>" && (a == 0 || c == 0) {
					return jed.NullValue(), nil
				}
				return jed.Float64Value(math.Abs(float64(a) - float64(c))), nil
			}).WithVolatility(jed.VolatilityImmutable).WithTraps(false).
			WithComponentID(componentOf(distance.name, ltArgs))
		if err := b.RegisterFunction(f); err != nil {
			return err
		}
		op := jed.NewHostOperator(distance.symbol, distance.name, "band64", "band64").WithCommutator(distance.symbol)
		if err := b.RegisterOperator(op); err != nil {
			return err
		}
	}
	prepareDistance := func(query jed.Value) func([]byte) float64 {
		q, _ := query.HostInt()
		return func(bound []byte) float64 {
			return max(0, float64(bandKey(bound[:8]))-float64(q), float64(q)-float64(bandKey(bound[8:])))
		}
	}
	if err := b.RegisterGistOpclass("band64", &jed.HostGistOpclass{
		Name: "band_ops",
		// `=` is the type's own equality (builtin-registration.md §7 step 7d), so `b = q` and
		// EXCLUDE … (b WITH =) take the opclass.
		Operators: []jed.HostGistOperator{
			{Symbol: "~=", Right: "i64"},
			{Symbol: "~=", Right: "i64[]"},
			{Symbol: "~", Right: "i64"},
			{Symbol: "~~", Right: "i64"},
			{Symbol: "~#", Right: "i64"},
			{Symbol: "=", Right: "band64"},
		},
		Ordering: []jed.HostGistOrder{
			{Symbol: "<^>", Right: "band64", Prepare: prepareDistance},
			{Symbol: "<#>", Right: "band64", Prepare: prepareDistance},
		},
		PredicateBounds: []jed.HostGistPredicate{{
			Name: "band_near", Args: nearArgs, IndexedArgs: []int{0, 1},
			Prepare: func(_ int, args []jed.Value) func([]byte) bool {
				v, _ := args[0].HostInt()
				q := float64(v)
				var radius float64
				if args[1].Kind() != jed.ValFloat64 || args[1].Scan(&radius) != nil {
					return func([]byte) bool { return false }
				}
				// Admit one extra unit on either side to exercise exact rechecks.
				return func(bound []byte) bool {
					return float64(bandKey(bound[:8]))-q <= radius+1 && q-float64(bandKey(bound[8:])) <= radius+1
				}
			},
		}, {
			Name: "band_lt", Args: ltArgs, IndexedArgs: []int{0},
			Prepare: func(_ int, args []jed.Value) func([]byte) bool {
				q, _ := args[0].HostInt()
				return func(bound []byte) bool { return bandKey(bound[:8]) < q }
			},
		}},
		// A leaf's bound is [v, v]: its key twice.
		LeafKey: func(key []byte) []byte { return append(append([]byte(nil), key...), key...) },
		Union: func(a, c []byte) []byte {
			lo, hi := a[:8], a[8:]
			if string(c[:8]) < string(lo) {
				lo = c[:8]
			}
			if string(c[8:]) > string(hi) {
				hi = c[8:]
			}
			return append(append([]byte(nil), lo...), hi...)
		},
		CanonicalUnion: true,
		Consistent: func(bound []byte, symbol string, q jed.Value) bool {
			if symbol == "=" {
				v, _ := q.HostInt()
				return bandKey(bound[:8]) <= v && v <= bandKey(bound[8:])
			}
			return hasBand(q, bandOf(bandKey(bound[:8])), bandOf(bandKey(bound[8:])))
		},
	}); err != nil {
		return err
	}
	// A distinct encoding with no useful distance bound. An interior
	// admits every query. A leaf holds a tag followed by the exact key.
	return b.RegisterNamedGistOpclass("band64", &jed.HostGistOpclass{
		Name:      "band_eq_ops",
		Operators: []jed.HostGistOperator{{Symbol: "=", Right: "band64"}},
		Ordering: []jed.HostGistOrder{{
			Symbol: "<^>", Right: "band64", Prepare: func(jed.Value) func([]byte) float64 { return nil },
		}},
		LeafKey: func(key []byte) []byte { return append([]byte{1}, key...) },
		Union:   func(_, _ []byte) []byte { return []byte{0} },
		Consistent: func(bound []byte, _ string, q jed.Value) bool {
			v, _ := q.HostInt()
			return bound[0] == 0 || bandKey(bound[1:]) == v
		},
	})
}

// wordset is a varbytes type whose value is a set of words, written comma-separated ('red,blue'), with
// a GIN operator class of its own (builtin-registration.md §7 step 7e): `a @> b` holds when every word
// of b is in a, `a && b` when they share a word, and wordset_ops indexes each word as a term. The body
// is the text as written (no canonical order), so two spellings of one set are distinct values.
var wordset = jed.NewHostType("wordset", ComponentID, func(text string) ([]byte, error) { return []byte(text), nil },
	func(body []byte) string { return string(body) })

// wordsOf is a wordset body's words: its comma-separated parts, empty parts dropped.
func wordsOf(body []byte) [][]byte {
	var out [][]byte
	for _, w := range bytes.Split(body, []byte(",")) {
		if len(w) > 0 {
			out = append(out, w)
		}
	}
	return out
}

func registerWordset(b *jed.EnvironmentBuilder) error {
	if err := b.RegisterType(wordset); err != nil {
		return err
	}
	has := func(words [][]byte, w []byte) bool {
		for _, x := range words {
			if bytes.Equal(x, w) {
				return true
			}
		}
		return false
	}
	contains := jed.NewHostFunction("wordset_contains", []string{"wordset", "wordset"}, "boolean",
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			a := wordsOf(args[0].HostBody())
			for _, w := range wordsOf(args[1].HostBody()) {
				if !has(a, w) {
					return jed.BoolValue(false), nil
				}
			}
			return jed.BoolValue(true), nil
		}).WithVolatility(jed.VolatilityImmutable).WithComponentID(componentOf("wordset_contains", []string{"wordset", "wordset"}))
	if err := b.RegisterFunction(contains); err != nil {
		return err
	}
	if err := b.RegisterOperator(jed.NewHostOperator("@>", "wordset_contains", "wordset", "wordset")); err != nil {
		return err
	}
	// The latter two operators share the overlap strategy on non-NULL inputs
	// but need ordinary evaluation for NULLs or volatile calls.
	for _, op := range []struct {
		symbol, name string
		strict       bool
		volatility   jed.Volatility
	}{
		{"&&", "wordset_overlaps", true, jed.VolatilityImmutable},
		{"&#", "wordset_or_null", false, jed.VolatilityImmutable},
		{"&%", "wordset_volatile", true, jed.VolatilityVolatile},
	} {
		f := jed.NewHostFunction(op.name, []string{"wordset", "wordset"}, "boolean",
			func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
				if args[0].IsNull() || args[1].IsNull() {
					return jed.BoolValue(true), nil
				}
				a := wordsOf(args[0].HostBody())
				for _, w := range wordsOf(args[1].HostBody()) {
					if has(a, w) {
						return jed.BoolValue(true), nil
					}
				}
				return jed.BoolValue(false), nil
			}).WithStrict(op.strict).WithVolatility(op.volatility).
			WithComponentID(componentOf(op.name, []string{"wordset", "wordset"}))
		if err := b.RegisterFunction(f); err != nil {
			return err
		}
		if err := b.RegisterOperator(jed.NewHostOperator(op.symbol, op.name, "wordset", "wordset").WithCommutator(op.symbol)); err != nil {
			return err
		}
	}
	terms := func(q jed.Value) [][]byte {
		var a jed.ArrayVal
		_ = q.Scan(&a)
		var out [][]byte
		for _, v := range a.Elements {
			if !v.IsNull() && v.String() != "" {
				out = append(out, []byte(v.String()))
			}
		}
		return out
	}
	for i, name := range []string{"wordset_any", "wordset_any_rev"} {
		sig := []string{"wordset", "text[]"}
		if i == 1 {
			sig[0], sig[1] = sig[1], sig[0]
		}
		f := jed.NewHostFunction(name, sig, "boolean", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			words := wordsOf(args[i].HostBody())
			for _, term := range terms(args[1-i]) {
				if has(words, term) {
					return jed.BoolValue(true), nil
				}
			}
			return jed.BoolValue(false), nil
		}).WithVolatility(jed.VolatilityImmutable).WithComponentID(componentOf(name, sig))
		if err := b.RegisterFunction(f); err != nil {
			return err
		}
	}
	if err := b.RegisterOperator(jed.NewHostOperator("?|", "wordset_any", "wordset", "text[]")); err != nil {
		return err
	}
	if err := b.RegisterOperator(jed.NewHostOperator("|?", "wordset_any_rev", "text[]", "wordset").WithCommutator("?|")); err != nil {
		return err
	}
	sig := []string{"wordset"}
	tokens := jed.NewHostFunction("wordset_words", sig, "text[]", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		words := wordsOf(args[0].HostBody())
		out := make([]jed.Value, len(words))
		for i, w := range words {
			out[i] = jed.TextValue(string(w))
		}
		return jed.ArrayValue(out), nil
	}).WithVolatility(jed.VolatilityImmutable).WithComponentID(componentOf("wordset_words", sig))
	if err := b.RegisterFunction(tokens); err != nil {
		return err
	}
	if err := b.RegisterOperator(jed.NewHostPrefixOperator("%%", "wordset_words", "wordset")); err != nil {
		return err
	}
	matrix := jed.NewHostFunction("wordset_matrix", sig, "text[]", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		words := wordsOf(args[0].HostBody())
		if len(words) == 0 {
			return (jed.ArrayVal{}).Value()
		}
		a := jed.ArrayVal{Dims: []int{len(words), 2}, Lbounds: []int32{0, -1}, Elements: make([]jed.Value, 2*len(words))}
		for i, w := range words {
			a.Elements[2*i] = jed.TextValue(string(w))
			if i > 0 {
				a.Elements[2*i-1] = a.Elements[2*i]
			}
		}
		a.Elements[len(a.Elements)-1] = jed.NullValue()
		return a.Value()
	}).WithVolatility(jed.VolatilityImmutable).WithComponentID(componentOf("wordset_matrix", sig))
	if err := b.RegisterFunction(matrix); err != nil {
		return err
	}
	return b.RegisterGinOpclass("wordset", &jed.HostGinOpclass{
		Name: "wordset_ops",
		Operators: []jed.HostGistOperator{
			{Symbol: "@>", Right: "wordset"},
			{Symbol: "&&", Right: "wordset"},
			{Symbol: "&#", Right: "wordset"},
			{Symbol: "&%", Right: "wordset"},
			{Symbol: "?|", Right: "text[]"},
		},
		ExtractValue: wordsOf,
		ExtractQuery: func(symbol string, q jed.Value) ([][]byte, jed.GinSearchMode) {
			if symbol == "?|" {
				return terms(q), jed.GinSearchAny
			}
			if symbol == "@>" {
				return wordsOf(q.HostBody()), jed.GinSearchAll
			}
			return wordsOf(q.HostBody()), jed.GinSearchAny
		},
	})
}

// registerAggregateExtras registers the aggregate extras (builtin-registration.md §3.4 item 3),
// after the prefix operators, in this order:
//
//   - the kernel nn_sum(i64, i64) → i64, immutable, non-strict: the sum with NULL as 0 (22003 past
//     i64), a non-strict transition for CREATE AGGREGATE;
//   - win_sum(i64) → i64, strict, no initial state: the sum; its moving implementation sums from the
//     moving state i64 (no initial state) and removes a row by subtracting it, except that its inverse
//     returns NULL for the value 3, forcing a refold;
//   - count_rows(*) → i64, initial 0: the row count, with a moving implementation (i64, initial 0)
//     whose inverse subtracts 1;
//   - collect(anycompatible) → anycompatiblearray, non-strict, KeepsInputs, order-dependent: the
//     arguments in fold order, NULLs included, NULL over no rows (PostgreSQL's array_append as a
//     transition);
//   - nn_count(i64) → i64, non-strict, initial 0: the row count, NULL arguments included;
//   - coll_of(text) → text, stable: the state keeps the first argument; the final returns the call's
//     input collation (HostContext.Collation);
//   - coll_of_imm(text) → text, immutable: the same, whose final's read is 38004;
//   - null_moving(i64) → i64: the sum, whose moving step (state i64, no initial state, inverse the
//     difference) returns NULL for a negative value (22004);
//   - last, the kernel array_append(anycompatiblearray, anycompatible) → anycompatiblearray,
//     immutable, non-strict, keeps inputs: PostgreSQL's array_append (a NULL array appends to an
//     empty one), the transition of a polymorphic CREATE AGGREGATE that charges its inputs to query
//     memory as array_agg does (builtin-registration.md §3.4 item 3); then the kernel
//     array_first(anycompatiblearray) → anycompatible, immutable and strict: the first element
//     (NULL for an empty array), a polymorphic aggregate's final function.
func registerAggregateExtras(b *jed.EnvironmentBuilder) error {
	t := jed.KernelType
	nnSum := jed.NewKernel(KernelPrefix+"nn_sum", []jed.KernelSlot{t("i64"), t("i64")}, t("i64"),
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			var a, c int64
			if !args[0].IsNull() {
				a = intArg(args[0])
			}
			if !args[1].IsNull() {
				c = intArg(args[1])
			}
			s, err := ordSum(a, c)
			if err != nil {
				return jed.Value{}, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "bigint out of range"}
			}
			return jed.IntValue(s), nil
		}).WithVolatility(jed.VolatilityImmutable).WithStrict(false)
	if err := b.RegisterKernel(nnSum); err != nil {
		return err
	}
	add := func(_ *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
		s, err := ordSum(intArg(state), intArg(args[0]))
		if err != nil {
			return jed.Value{}, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "bigint out of range"}
		}
		return jed.IntValue(s), nil
	}
	sub := func(_ *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
		if intArg(args[0]) == 3 {
			return jed.NullValue(), nil // cannot remove 3: refold
		}
		return jed.IntValue(intArg(state) - intArg(args[0])), nil
	}
	plusOne := func(_ *jed.HostContext, state jed.Value, _ []jed.Value) (jed.Value, error) {
		return jed.IntValue(intArg(state) + 1), nil
	}
	minusOne := func(_ *jed.HostContext, state jed.Value, _ []jed.Value) (jed.Value, error) {
		return jed.IntValue(intArg(state) - 1), nil
	}
	keepFirst := func(_ *jed.HostContext, state jed.Value, _ []jed.Value) (jed.Value, error) { return state, nil }
	collName := func(ctx *jed.HostContext, _ jed.Value) (jed.Value, error) {
		c, err := ctx.Collation()
		if err != nil {
			return jed.Value{}, err
		}
		return jed.TextValue(c), nil
	}
	agg := func(name string, args []string, state, result string, step jed.HostAggregateStep) *jed.HostAggregate {
		return jed.NewHostAggregate(name, args, state, result, step).WithComponentID(componentOf(name, args))
	}
	for _, a := range []*jed.HostAggregate{
		agg("win_sum", []string{"i64"}, "i64", "i64", add).WithMoving("i64", add, sub),
		agg("count_rows", nil, "i64", "i64", plusOne).WithInitial(jed.IntValue(0)).
			WithMoving("i64", plusOne, minusOne).WithMovingInitial(jed.IntValue(0)),
		agg("collect", []string{"anycompatible"}, "anycompatiblearray", "anycompatiblearray",
			func(_ *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
				var a jed.ArrayVal
				if !state.IsNull() {
					if err := state.Scan(&a); err != nil {
						return jed.Value{}, err
					}
				}
				return jed.ArrayValue(append(append([]jed.Value(nil), a.Elements...), args[0])), nil
			}).WithStrict(false).KeepsInputs().OrderDependent(),
		agg("nn_count", []string{"i64"}, "i64", "i64", plusOne).WithInitial(jed.IntValue(0)).WithStrict(false),
		agg("coll_of", []string{"text"}, "text", "text", keepFirst).WithFinal(collName).WithVolatility(jed.VolatilityStable),
		agg("coll_of_imm", []string{"text"}, "text", "text", keepFirst).WithFinal(collName),
		agg("null_moving", []string{"i64"}, "i64", "i64", add).WithMoving("i64",
			func(ctx *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
				if intArg(args[0]) < 0 {
					return jed.NullValue(), nil
				}
				return add(ctx, state, args)
			},
			func(_ *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
				return jed.IntValue(intArg(state) - intArg(args[0])), nil
			}),
	} {
		if err := b.RegisterAggregate(a); err != nil {
			return err
		}
	}
	appendKernel := jed.NewKernel(KernelPrefix+"array_append", []jed.KernelSlot{t("anycompatiblearray"), t("anycompatible")}, t("anycompatiblearray"),
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			var a jed.ArrayVal
			if !args[0].IsNull() {
				if err := args[0].Scan(&a); err != nil {
					return jed.Value{}, err
				}
			}
			return jed.ArrayValue(append(append([]jed.Value(nil), a.Elements...), args[1])), nil
		}).WithVolatility(jed.VolatilityImmutable).WithStrict(false).WithKeepsInputs(true)
	if err := b.RegisterKernel(appendKernel); err != nil {
		return err
	}
	firstKernel := jed.NewKernel(KernelPrefix+"array_first", []jed.KernelSlot{t("anycompatiblearray")}, t("anycompatible"),
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			var a jed.ArrayVal
			if err := args[0].Scan(&a); err != nil {
				return jed.Value{}, err
			}
			if len(a.Elements) == 0 {
				return jed.NullValue(), nil
			}
			return a.Elements[0], nil
		}).WithVolatility(jed.VolatilityImmutable)
	return b.RegisterKernel(firstKernel)
}

// registerPrefix registers the prefix operators (builtin-registration.md §3.4 item 2), after the
// kernels, in this order: the functions ord_neg(ord64) → ord64 (22003 for the least ord), hex_not(hex8)
// → hex8 (each byte complemented), flag_is(flag) → boolean and flag_isnt(flag) → boolean, all
// immutable with their component identities; then the operators `- ord64` (ord_neg), `~ hex8`
// (hex_not, PostgreSQL's `~inet` shape), `~ flag` (flag_isnt) and `!! flag` (flag_is, negator `~`,
// the match selectivity class).
func registerPrefix(b *jed.EnvironmentBuilder) error {
	for _, f := range []function{
		{"ord_neg", []string{"ord64"}, "ord64", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			n, _ := args[0].HostInt()
			if n == math.MinInt64 {
				return jed.Value{}, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "ord64 out of range"}
			}
			return ord64.IntValue(-n), nil
		}},
		{"hex_not", []string{"hex8"}, "hex8", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			in := args[0].HostBody()
			out := make([]byte, len(in))
			for i, c := range in {
				out[i] = ^c
			}
			return hex8.Value(out), nil
		}},
		{"flag_is", []string{"flag"}, "boolean", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			v, _ := args[0].HostBool()
			return jed.BoolValue(v), nil
		}},
		{"flag_isnt", []string{"flag"}, "boolean", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			v, _ := args[0].HostBool()
			return jed.BoolValue(!v), nil
		}},
	} {
		hf := jed.NewHostFunction(f.name, f.args, f.result, f.kernel).
			WithVolatility(jed.VolatilityImmutable).
			WithComponentID(componentOf(f.name, f.args))
		if err := b.RegisterFunction(hf); err != nil {
			return err
		}
	}
	for _, op := range []*jed.HostOperator{
		jed.NewHostPrefixOperator("-", "ord_neg", "ord64"),
		jed.NewHostPrefixOperator("~", "hex_not", "hex8"),
		jed.NewHostPrefixOperator("~", "flag_isnt", "flag"),
		jed.NewHostPrefixOperator("!!", "flag_is", "flag").WithNegator("~").WithSelectivity(jed.SelectivityMatch),
	} {
		if err := b.RegisterOperator(op); err != nil {
			return err
		}
	}
	return nil
}

// KernelPrefix qualifies the extension's kernel names: "jed.example/layouts.describe".
const KernelPrefix = ComponentID + "."

// kernels are the named kernels SQL binds with CREATE FUNCTION … LANGUAGE internal AS
// 'jed.example/layouts.<name>' (builtin-registration.md D12 item 1), registered last in this order:
//
//   - describe(anyelement) → text, immutable, non-strict, traps = false: the bound argument type as
//     describeType renders it, so one kernel serves every signature a definition gives it;
//   - int_sum(family:integer, family:integer) → i64, immutable: the sum (22003 past i64);
//   - label_of(enum ('sad', 'ok', 'happy')) → text, immutable, traps = false: "label:" and the label;
//   - later(enum ('sad', 'ok', 'happy'), the same) → the same enum, immutable, traps = false: the
//     later of its two labels, PostgreSQL's enum_larger;
//   - pair_text(composite (x i32, y text)) → text, immutable, traps = false: the row's text;
//   - twice(domain over i32) → i64, immutable, traps = false: twice the value;
//   - echo(text) → text, stable, traps = false, cost 3: its argument;
//   - prefix_all(text, text[]) → text, immutable, traps = false: the first argument and the array's
//     text, the shape of a VARIADIC text parameter;
//   - versioned(i64) → i64, immutable, traps = false, version 2: its argument.
func kernels() []*jed.Kernel {
	t := jed.KernelType
	return []*jed.Kernel{
		jed.NewKernel(KernelPrefix+"describe", []jed.KernelSlot{t("anyelement")}, t("text"),
			func(ctx *jed.HostContext, _ []jed.Value) (jed.Value, error) {
				return jed.TextValue(describeType(ctx.ArgType(0))), nil
			}).WithVolatility(jed.VolatilityImmutable).WithStrict(false).WithTraps(false),
		jed.NewKernel(KernelPrefix+"int_sum", []jed.KernelSlot{t("family:integer"), t("family:integer")}, t("i64"),
			func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
				a, b := intArg(args[0]), intArg(args[1])
				sum := a + b
				if (a > 0 && b > 0 && sum < 0) || (a < 0 && b < 0 && sum >= 0) {
					return jed.Value{}, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "bigint out of range"}
				}
				return jed.IntValue(sum), nil
			}).WithVolatility(jed.VolatilityImmutable),
		jed.NewKernel(KernelPrefix+"label_of", []jed.KernelSlot{jed.KernelEnum("sad", "ok", "happy")}, t("text"),
			func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
				return jed.TextValue("label:" + args[0].String()), nil
			}).WithVolatility(jed.VolatilityImmutable).WithTraps(false),
		jed.NewKernel(KernelPrefix+"later", []jed.KernelSlot{jed.KernelEnum("sad", "ok", "happy"), jed.KernelEnum("sad", "ok", "happy")}, jed.KernelEnum("sad", "ok", "happy"),
			func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
				rank := map[string]int{"sad": 0, "ok": 1, "happy": 2}
				if rank[args[1].String()] > rank[args[0].String()] {
					return args[1], nil
				}
				return args[0], nil
			}).WithVolatility(jed.VolatilityImmutable).WithTraps(false),
		jed.NewKernel(KernelPrefix+"pair_text", []jed.KernelSlot{jed.KernelComposite(jed.KernelField{Name: "x", Type: "i32"}, jed.KernelField{Name: "y", Type: "text"})}, t("text"),
			func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
				return jed.TextValue(args[0].String()), nil
			}).WithVolatility(jed.VolatilityImmutable).WithTraps(false),
		jed.NewKernel(KernelPrefix+"twice", []jed.KernelSlot{jed.KernelDomain("i32")}, t("i64"),
			func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
				return jed.IntValue(2 * intArg(args[0])), nil
			}).WithVolatility(jed.VolatilityImmutable).WithTraps(false),
		jed.NewKernel(KernelPrefix+"echo", []jed.KernelSlot{t("text")}, t("text"),
			func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
				return args[0], nil
			}).WithVolatility(jed.VolatilityStable).WithTraps(false).WithCost(3),
		jed.NewKernel(KernelPrefix+"prefix_all", []jed.KernelSlot{t("text"), t("text[]")}, t("text"),
			func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
				return jed.TextValue(args[0].String() + args[1].String()), nil
			}).WithVolatility(jed.VolatilityImmutable).WithTraps(false),
		jed.NewKernel(KernelPrefix+"versioned", []jed.KernelSlot{t("i64")}, t("i64"),
			func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
				return args[0], nil
			}).WithVolatility(jed.VolatilityImmutable).WithTraps(false).WithVersion(2),
	}
}

// typedFunctions are the host functions whose kernels read their call's types or a prepared state
// (builtin-registration.md §3.2 items 3–4, §3.1 item 4; extensibility.md §4.2.8), registered last in
// this order, all immutable with their component identities:
//
//   - describe(anyelement) → text, non-strict: the argument's type as describeType renders it;
//   - zero_of(anyelement) → anyelement, non-strict: the zero of the call's result type (0, 0.0,
//     false, the empty string), NULL for any other type;
//   - any_type("any") → text, non-strict: the argument's type name;
//   - join_any(sep text, VARIADIC "any") → text, non-strict: each variadic argument rendered as its
//     value's text, "::" and its type's name, joined by sep — through the VARIADIC keyword, each
//     element of the array with the element type — and NULL when sep (or the VARIADIC array) is NULL;
//   - matches(text, text) → boolean, strict: whether the subject contains one of the pattern's
//     '|'-separated alternatives. Compiling a pattern charges 10 units and fails on an empty
//     alternative (2201B); a prepare hook compiles a constant pattern once, and the kernel compiles a
//     non-constant one per call.
func typedFunctions() []*jed.HostFunction {
	fn := func(name string, args []string, result string, k jed.HostKernel) *jed.HostFunction {
		return jed.NewHostFunction(name, args, result, k).
			WithVolatility(jed.VolatilityImmutable).
			WithComponentID(componentOf(name, args))
	}
	text := func(v jed.Value) string {
		var s string
		_ = v.Scan(&s)
		return s
	}
	render := func(v jed.Value, t jed.TypeInfo) string {
		return v.String() + "::" + t.Name()
	}
	return []*jed.HostFunction{
		fn("describe", []string{"anyelement"}, "text", func(ctx *jed.HostContext, _ []jed.Value) (jed.Value, error) {
			return jed.TextValue(describeType(ctx.ArgType(0))), nil
		}).WithStrict(false),
		fn("zero_of", []string{"anyelement"}, "anyelement", func(ctx *jed.HostContext, _ []jed.Value) (jed.Value, error) {
			return zeroOf(ctx.ResultType()), nil
		}).WithStrict(false),
		fn("any_type", []string{"any"}, "text", func(ctx *jed.HostContext, _ []jed.Value) (jed.Value, error) {
			return jed.TextValue(ctx.ArgType(0).Name()), nil
		}).WithStrict(false),
		fn("join_any", []string{"text", "any"}, "text", func(ctx *jed.HostContext, a []jed.Value) (jed.Value, error) {
			if a[0].IsNull() {
				return jed.NullValue(), nil
			}
			var parts []string
			if ctx.Variadic() {
				// The VARIADIC keyword passed one array: its elements are the values.
				if a[1].IsNull() {
					return jed.NullValue(), nil
				}
				var arr jed.ArrayVal
				_ = a[1].Scan(&arr)
				elem := ctx.ArgType(1).Elem()
				for _, e := range arr.Elements {
					parts = append(parts, render(e, elem))
				}
			} else {
				for i := 1; i < len(a); i++ {
					parts = append(parts, render(a[i], ctx.ArgType(i)))
				}
			}
			return jed.TextValue(strings.Join(parts, text(a[0]))), nil
		}).WithParamNames("sep", "").WithVariadic().WithStrict(false),
		fn("matches", []string{"text", "text"}, "boolean", func(ctx *jed.HostContext, a []jed.Value) (jed.Value, error) {
			alts, _ := ctx.Prepared().([]string)
			if alts == nil {
				var err error
				if alts, err = compilePattern(ctx, text(a[1])); err != nil {
					return jed.Value{}, err
				}
			}
			subject := text(a[0])
			for _, alt := range alts {
				if strings.Contains(subject, alt) {
					return jed.BoolValue(true), nil
				}
			}
			return jed.BoolValue(false), nil
		}).WithPrepare(func(ctx *jed.HostContext) (any, error) {
			pattern, ok := ctx.ConstArg(1)
			if !ok || pattern.IsNull() {
				return nil, nil
			}
			return compilePattern(ctx, text(pattern))
		}),
	}
}

// compilePattern is matches' pattern compilation: its '|'-separated alternatives, charging 10 units;
// an empty alternative is 2201B.
func compilePattern(ctx *jed.HostContext, pattern string) ([]string, error) {
	if err := ctx.Charge(10); err != nil {
		return nil, err
	}
	alts := strings.Split(pattern, "|")
	for _, alt := range alts {
		if alt == "" {
			return nil, &jed.EngineError{State: jed.InvalidRegularExpression, Message: "invalid pattern: empty alternative"}
		}
	}
	return alts, nil
}

// describeType renders a type as describe reports it: a scalar's name (a host type's followed by
// "@" and its component identity), an array's or range's name and its element type in angle
// brackets, an enum's name and labels in braces, and a composite's name and fields in parentheses.
func describeType(t jed.TypeInfo) string {
	switch t.Kind() {
	case jed.TypeKindArray, jed.TypeKindRange:
		return t.Name() + "<" + describeType(t.Elem()) + ">"
	case jed.TypeKindComposite:
		parts := make([]string, t.NumFields())
		for i := range parts {
			parts[i] = t.FieldName(i) + " " + describeType(t.FieldType(i))
		}
		return t.Name() + "(" + strings.Join(parts, ", ") + ")"
	case jed.TypeKindEnum:
		labels := make([]string, t.NumLabels())
		for i := range labels {
			labels[i] = t.Label(i)
		}
		return t.Name() + "{" + strings.Join(labels, ",") + "}"
	}
	if c := t.ComponentID(); c != "" {
		return t.Name() + "@" + c
	}
	return t.Name()
}

// zeroOf is zero_of's value: the zero of an integer, float, boolean or text type, NULL for any other.
func zeroOf(t jed.TypeInfo) jed.Value {
	switch t.Name() {
	case "i16", "i32", "i64":
		return jed.IntValue(0)
	case "f32":
		return jed.Float32Value(0)
	case "f64":
		return jed.Float64Value(0)
	case "boolean":
		return jed.BoolValue(false)
	case "text":
		return jed.TextValue("")
	}
	return jed.NullValue()
}

// notationFunctions are the host functions with named parameters, defaults and a VARIADIC parameter
// (builtin-registration.md §3.1 item 4, extensibility.md §4.2.7), registered last in this order:
// greet(name text, greeting text DEFAULT 'hello', punct text DEFAULT '!') → text,
// span_days(weeks i32 DEFAULT 0, days i32 DEFAULT 0) → i64 (make_interval's shape), dflt(i64) and
// dflt(i64, i64 DEFAULT 10) → text (ambiguous through a default), total(VARIADIC i64[]) → i64,
// joined(sep text, VARIADIC items anyarray) → text, first_of(VARIADIC anycompatiblearray) →
// anycompatible, and one_or_many(i64) beside one_or_many(VARIADIC i64[]) → text. All immutable, with
// their component identities.
func notationFunctions() []*jed.HostFunction {
	text := func(v jed.Value) string {
		var s string
		_ = v.Scan(&s)
		return s
	}
	elements := func(v jed.Value) []jed.Value {
		var a jed.ArrayVal
		_ = v.Scan(&a)
		return a.Elements
	}
	fn := func(name string, args []string, result string, k jed.HostKernel) *jed.HostFunction {
		return jed.NewHostFunction(name, args, result, k).
			WithVolatility(jed.VolatilityImmutable).
			WithComponentID(componentOf(name, args))
	}
	return []*jed.HostFunction{
		// greeting || ', ' || name || punct.
		fn("greet", []string{"text", "text", "text"}, "text", func(_ *jed.HostContext, a []jed.Value) (jed.Value, error) {
			return jed.TextValue(text(a[1]) + ", " + text(a[0]) + text(a[2])), nil
		}).WithParamNames("name", "greeting", "punct").WithDefaults(jed.TextValue("hello"), jed.TextValue("!")),
		// 7 × weeks + days.
		fn("span_days", []string{"i32", "i32"}, "i64", func(_ *jed.HostContext, a []jed.Value) (jed.Value, error) {
			return jed.IntValue(7*intArg(a[0]) + intArg(a[1])), nil
		}).WithParamNames("weeks", "days").WithDefaults(jed.IntValue(0), jed.IntValue(0)),
		fn("dflt", []string{"i64"}, "text", func(_ *jed.HostContext, a []jed.Value) (jed.Value, error) {
			return jed.TextValue("one"), nil
		}),
		fn("dflt", []string{"i64", "i64"}, "text", func(_ *jed.HostContext, a []jed.Value) (jed.Value, error) {
			return jed.TextValue("two " + strconv.FormatInt(intArg(a[1]), 10)), nil
		}).WithDefaults(jed.IntValue(10)),
		// The sum of the non-NULL elements.
		fn("total", []string{"i64[]"}, "i64", func(_ *jed.HostContext, a []jed.Value) (jed.Value, error) {
			var sum int64
			for _, e := range elements(a[0]) {
				if !e.IsNull() {
					sum += intArg(e)
				}
			}
			return jed.IntValue(sum), nil
		}).WithVariadic(),
		// The non-NULL elements' text, joined by sep.
		fn("joined", []string{"text", "anyarray"}, "text", func(_ *jed.HostContext, a []jed.Value) (jed.Value, error) {
			var parts []string
			for _, e := range elements(a[1]) {
				if !e.IsNull() {
					parts = append(parts, e.String())
				}
			}
			return jed.TextValue(strings.Join(parts, text(a[0]))), nil
		}).WithParamNames("sep", "items").WithVariadic(),
		// The first element, of the arguments' common type.
		fn("first_of", []string{"anycompatiblearray"}, "anycompatible", func(_ *jed.HostContext, a []jed.Value) (jed.Value, error) {
			if es := elements(a[0]); len(es) > 0 {
				return es[0], nil
			}
			return jed.NullValue(), nil
		}).WithVariadic(),
		fn("one_or_many", []string{"i64"}, "text", func(_ *jed.HostContext, a []jed.Value) (jed.Value, error) {
			return jed.TextValue("one"), nil
		}),
		fn("one_or_many", []string{"i64[]"}, "text", func(_ *jed.HostContext, a []jed.Value) (jed.Value, error) {
			return jed.TextValue("many " + strconv.Itoa(len(elements(a[0])))), nil
		}).WithVariadic(),
	}
}

// signatureFunctions are the generic host functions (builtin-registration.md §3.1 items 1–2,
// extensibility.md §4.2.6), registered last in this order: a family slot beside an exact overload
// (fam_double), a promoted family result (fam_max), the polymorphic same, first_elem, pick,
// append_to, range_lo, enum_text and enum_first, and the container fixed slots arr_total, span_len and
// words.
func signatureFunctions() []function {
	var fs []function
	add := func(name string, args []string, result string, k jed.HostKernel) {
		fs = append(fs, function{name, args, result, k})
	}
	// Any integer width, the result of the argument's own width: 2n, out of the width's range 22003.
	add("fam_double", []string{"family:integer"}, "same_as_input", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		n := intArg(args[0])
		if n > math.MaxInt64/2 || n < math.MinInt64/2 {
			return jed.Value{}, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "bigint out of range"}
		}
		return jed.IntValue(2 * n), nil
	})
	// The exact i32 overload, which an i32 argument selects over the family slot.
	add("fam_double", []string{"i32"}, "text", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		return jed.TextValue("exact " + strconv.FormatInt(intArg(args[0]), 10)), nil
	})
	// The larger of two integers of any widths, as their promoted type.
	add("fam_max", []string{"family:integer", "family:integer"}, "promoted", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		return jed.IntValue(max(intArg(args[0]), intArg(args[1]))), nil
	})
	// The argument itself, of its own type.
	add("same", []string{"anyelement"}, "anyelement", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		return args[0], nil
	})
	// An array's first element (NULL for an empty array).
	add("first_elem", []string{"anyarray"}, "anyelement", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		var a jed.ArrayVal
		if err := args[0].Scan(&a); err != nil || len(a.Elements) == 0 {
			return jed.NullValue(), err
		}
		return a.Elements[0], nil
	})
	// The first argument, converted to the two arguments' common type.
	add("pick", []string{"anycompatible", "anycompatible"}, "anycompatible", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		return args[0], nil
	})
	// An array with one more element, all of their common type.
	add("append_to", []string{"anycompatiblearray", "anycompatible"}, "anycompatiblearray", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		var a jed.ArrayVal
		if err := args[0].Scan(&a); err != nil {
			return jed.Value{}, err
		}
		return jed.ArrayValue(append(append([]jed.Value(nil), a.Elements...), args[1])), nil
	})
	// A range's lower bound, of its subtype (NULL when unbounded below or empty).
	add("range_lo", []string{"anyrange"}, "anyelement", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		var r jed.RangeVal
		if err := args[0].Scan(&r); err != nil || r.Lower == nil {
			return jed.NullValue(), err
		}
		return *r.Lower, nil
	})
	// An enum value's label.
	add("enum_text", []string{"anyenum"}, "text", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		var s string
		if err := args[0].Scan(&s); err != nil {
			return jed.Value{}, err
		}
		return jed.TextValue(s), nil
	})
	// The first of two values of one enum type.
	add("enum_first", []string{"anyenum", "anyenum"}, "anyenum", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		return args[0], nil
	})
	// The sum of an i64 array's non-NULL elements (an i16[] or i32[] argument widens to it).
	add("arr_total", []string{"i64[]"}, "i64", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		var a jed.ArrayVal
		if err := args[0].Scan(&a); err != nil {
			return jed.Value{}, err
		}
		var total int64
		for _, e := range a.Elements {
			if !e.IsNull() {
				total += intArg(e)
			}
		}
		return jed.IntValue(total), nil
	})
	// An int8range's width (NULL when unbounded or empty).
	add("span_len", []string{"int8range"}, "i64", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		var r jed.RangeVal
		if err := args[0].Scan(&r); err != nil || r.Lower == nil || r.Upper == nil {
			return jed.NullValue(), err
		}
		return jed.IntValue(intArg(*r.Upper) - intArg(*r.Lower)), nil
	})
	// A text's space-separated words, a fixed text[] result.
	add("words", []string{"text"}, "text[]", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		var s string
		if err := args[0].Scan(&s); err != nil {
			return jed.Value{}, err
		}
		out := []jed.Value{}
		for _, w := range strings.Fields(s) {
			out = append(out, jed.TextValue(w))
		}
		return jed.ArrayValue(out), nil
	})
	return fs
}
