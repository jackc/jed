// Package layouts is jed's test extension for host layout classes (spec/design/host-types.md §11.1):
// one host type of each class a host may claim besides varbytes — ord16, ord32 and ord64 (the
// integer classes) and hex3, hex8 and hex16 (bytes(n)) — two varbytes types of the other kinds
// (icase, a custom key; opaque, not comparable), and label, a varbytes type of the string category
// with an implicit cast to text (§2.4, §5.2, §5.3), with a few functions, casts and an operator, so
// the corpus can exercise every class's bytes, keys and plans and a host type's unification with a
// built-in one. It has no PostgreSQL counterpart.
package layouts

import (
	"encoding/hex"
	"errors"
	"math"
	"strconv"
	"strings"

	jed "github.com/jackc/jed/impl/go"
)

// ComponentID is the component identity recorded for every type and function.
const ComponentID = "jed.example/layouts"

var (
	ord16 = jed.NewHostIntType("ord16", ComponentID, jed.HostInt16, ordInput, ordOutput)
	ord32 = jed.NewHostIntType("ord32", ComponentID, jed.HostInt32, ordInput, ordOutput)
	ord64 = jed.NewHostIntType("ord64", ComponentID, jed.HostInt64, ordInput, ordOutput)
	hex3  = jed.NewHostBytesType("hex3", ComponentID, 3, hexInput(3), hexOutput)
	hex8  = jed.NewHostBytesType("hex8", ComponentID, 8, hexInput(8), hexOutput)
	hex16 = jed.NewHostBytesType("hex16", ComponentID, 16, hexInput(16), hexOutput)
	// icase and opaque are varbytes types of the two kinds of host-types.md §2.3: icase compares by
	// a custom key (its text with ASCII letters lowered), opaque is not comparable.
	icase  = jed.NewHostType("icase", ComponentID, textInput, textOutput).WithKey(icaseKey)
	opaque = jed.NewHostType("opaque", ComponentID, textInput, textOutput).NotComparable()
	// label is a varbytes type of PostgreSQL's string category S, not preferred, with an implicit
	// cast to text: it unifies with text and fills a built-in text slot as varchar does.
	label = jed.NewHostType("label", ComponentID, textInput, textOutput).WithCategory('S')
)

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
		add(name, []string{"i64"}, name, func(args []jed.Value) (jed.Value, error) {
			n := intArg(args[0])
			return t.IntValue(n), nil
		})
		add("ord_value", []string{name}, "i64", func(args []jed.Value) (jed.Value, error) {
			n, _ := args[0].HostInt()
			return jed.IntValue(n), nil
		})
	}
	add("ord_add", []string{"ord64", "i64"}, "ord64", func(args []jed.Value) (jed.Value, error) {
		a, _ := args[0].HostInt()
		b := intArg(args[1])
		s := a + b
		if (b > 0 && s < a) || (b < 0 && s > a) || (a == math.MinInt64 && b == math.MinInt64) {
			return jed.Value{}, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "ord64 out of range"}
		}
		return ord64.IntValue(s), nil
	})
	for _, tn := range []struct {
		t    *jed.HostType
		name string
	}{{hex3, "hex3"}, {hex8, "hex8"}, {hex16, "hex16"}} {
		t, name := tn.t, tn.name
		add(name, []string{"bytea"}, name, func(args []jed.Value) (jed.Value, error) {
			var b []byte
			_ = args[0].Scan(&b)
			return t.Value(b), nil
		})
		add("hex_bytes", []string{name}, "bytea", func(args []jed.Value) (jed.Value, error) {
			return jed.ByteaValue(args[0].HostBody()), nil
		})
	}
	add("label_text", []string{"label"}, "text", func(args []jed.Value) (jed.Value, error) {
		return jed.TextValue(string(args[0].HostBody())), nil
	})
	return fs
}

// Register adds the nine types, their functions, the i64/ord64 casts, the implicit label → text
// cast and `ord64 + i64` to b.
func Register(b *jed.EnvironmentBuilder) error {
	for _, t := range []*jed.HostType{ord16, ord32, ord64, hex3, hex8, hex16, icase, opaque, label} {
		if err := b.RegisterType(t); err != nil {
			return err
		}
	}
	for _, f := range functions() {
		hf := jed.NewHostFunction(f.name, f.args, f.result, f.kernel).
			WithVolatility(jed.VolatilityImmutable).
			WithCrossCore(true).
			WithComponentID(ComponentID + "/" + f.name + "(" + strings.Join(f.args, ",") + ")")
		if err := b.RegisterFunction(hf); err != nil {
			return err
		}
	}
	if err := b.RegisterCast("i64", "ord64", "ord64", jed.CastAssignment); err != nil {
		return err
	}
	if err := b.RegisterCast("ord64", "i64", "ord_value", jed.CastExplicit); err != nil {
		return err
	}
	if err := b.RegisterCast("label", "text", "label_text", jed.CastImplicit); err != nil {
		return err
	}
	return b.RegisterOperator("+", "ord_add", "ord64", "i64")
}
