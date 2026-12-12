// Package inet is jed's worked example of a host type extension: PostgreSQL's inet and cidr
// network address types, with their functions, operators, casts and a GiST operator class, built
// only on the public host-type surface (spec/design/host-types.md §11).
//
// Register it on an environment before opening a database that uses it:
//
//	b := jed.NewEnvironmentBuilder()
//	if err := inet.Register(b); err != nil { … }
//	env := b.Build()
package inet

import (
	"fmt"
	"strings"

	jed "github.com/jackc/jed/impl/go"
)

// ComponentID is the component identity recorded for both types and every function.
const ComponentID = "jed.example/inet"

// The two types. The kernels build their results from these (HostType.Value), which resolves no
// type name per value (spec/design/host-types.md §3 "Building a value"). Both are of PostgreSQL's
// network category I, and inet is its preferred type (§2.4, §11).
var (
	inetType = jed.NewHostType("inet", ComponentID, func(text string) ([]byte, error) { return input(text, false) }, func(body []byte) string { return output(body, false) }).
			WithCategory('I').Preferred()
	cidrType = jed.NewHostType("cidr", ComponentID, func(text string) ([]byte, error) { return input(text, true) }, func(body []byte) string { return output(body, true) }).
			WithCategory('I')
)

// Register adds the inet and cidr types, their functions, casts, operators and the inet_ops GiST
// operator class to b, under the one component ComponentID (EnvironmentBuilder.Component).
func Register(b *jed.EnvironmentBuilder) error { return b.Component(ComponentID, register) }

func register(b *jed.EnvironmentBuilder) error {
	for _, t := range []*jed.HostType{inetType, cidrType} {
		if err := b.RegisterType(t); err != nil {
			return err
		}
	}
	for _, f := range functions() {
		hf := jed.NewHostFunction(f.name, f.args, f.result, f.kernel).
			WithVolatility(jed.VolatilityImmutable).
			WithComponentID(ComponentID + "/" + f.name + "(" + strings.Join(f.args, ",") + ")")
		if err := b.RegisterFunction(hf); err != nil {
			return err
		}
	}
	for _, c := range []struct {
		source, target, fn string
		ctx                jed.CastContext
	}{
		{"cidr", "inet", "inet", jed.CastImplicit},
		{"inet", "cidr", "cidr", jed.CastAssignment},
		{"inet", "text", "text", jed.CastExplicit},
		{"cidr", "text", "text", jed.CastExplicit},
	} {
		if err := b.RegisterCast(jed.NewHostCast(c.source, c.target, c.fn, c.ctx)); err != nil {
			return err
		}
	}
	// Each operator declares PostgreSQL's commutator for it. A commutator must be registered before
	// the operator naming it (registration then links the pair both ways), so the later of each pair
	// declares it: networkOps lists << and <<= before >> and >>=, and && over (inet, cidr) follows
	// && over (cidr, inet), whose pair comes first; && over one type commutes with itself.
	pairs := [][2]string{{"inet", "inet"}, {"cidr", "inet"}, {"inet", "cidr"}, {"cidr", "cidr"}}
	registered := map[string]bool{}
	for _, p := range pairs {
		for _, o := range networkOps {
			op := jed.NewHostOperator(o.symbol, o.fn, p[0], p[1])
			if registered[o.commutator+" "+p[1]+" "+p[0]] || (o.commutator == o.symbol && p[0] == p[1]) {
				op.WithCommutator(o.commutator)
			}
			if err := b.RegisterOperator(op); err != nil {
				return err
			}
			registered[o.symbol+" "+p[0]+" "+p[1]] = true
		}
	}
	for _, op := range []*jed.HostOperator{
		jed.NewHostOperator("+", "inetpl", "inet", "i64"),
		jed.NewHostOperator("+", "int8pl_inet", "i64", "inet").WithCommutator("+"),
		jed.NewHostOperator("-", "inetmi_int8", "inet", "i64"),
		jed.NewHostOperator("-", "inetmi", "inet", "inet"),
	} {
		if err := b.RegisterOperator(op); err != nil {
			return err
		}
	}
	for _, t := range []string{"inet", "cidr"} {
		var ops []jed.HostGistOperator
		for _, right := range []string{"inet", "cidr"} {
			for _, o := range networkOps {
				ops = append(ops, jed.HostGistOperator{Symbol: o.symbol, Right: right})
			}
		}
		if err := b.RegisterGistOpclass(t, &jed.HostGistOpclass{
			Name: "inet_ops", Operators: ops,
			LeafKey: leafKey, Union: union, CanonicalUnion: true, Consistent: consistent,
		}); err != nil {
			return err
		}
	}
	return nil
}

// networkOps are the five containment/overlap operators, the functions behind them, and each one's
// commutator (PostgreSQL's pg_operator: << and >> commute, as do <<= and >>=; && commutes with
// itself).
var networkOps = []struct{ symbol, fn, commutator string }{
	{"<<", "network_sub", ">>"},
	{"<<=", "network_subeq", ">>="},
	{">>", "network_sup", "<<"},
	{">>=", "network_supeq", "<<="},
	{"&&", "network_overlap", "&&"},
}

// ---- input / output ---------------------------------------------------------------------------

// input is network_in.
func input(text string, isCidr bool) ([]byte, error) {
	typ := "inet"
	if isCidr {
		typ = "cidr"
	}
	var a addr
	bits := -1
	hasColon := false
	for i := 0; i < len(text); i++ {
		if text[i] == ':' {
			hasColon = true
			break
		}
	}
	if hasColon {
		a.family = familyV6
		bits = cidrPtonV6(cstr(text), a.ip[:16])
	} else {
		a.family = familyV4
		if isCidr {
			bits = cidrPtonV4(cstr(text), a.ip[:4])
		} else {
			bits = netPtonV4(cstr(text), a.ip[:4])
		}
	}
	if bits < 0 || bits > a.maxbits() {
		return nil, &jed.EngineError{State: jed.InvalidTextRepresentation, Message: fmt.Sprintf("invalid input syntax for type %s: \"%s\"", typ, text)}
	}
	if isCidr && !addressOK(a.bytes(), bits) {
		return nil, &jed.EngineError{State: jed.InvalidTextRepresentation, Message: fmt.Sprintf("invalid cidr value: \"%s\"", text), Detail: "Value has bits set to right of mask."}
	}
	a.bits = bits
	return a.body(), nil
}

// output is network_out.
func output(body []byte, isCidr bool) string {
	a, ok := decode(body)
	if !ok {
		return ""
	}
	s := netNtop(a.family, a.bytes(), a.bits)
	if isCidr && !hasSlash(s) {
		s += fmt.Sprintf("/%d", a.bits)
	}
	return s
}

func hasSlash(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			return true
		}
	}
	return false
}

// ---- GiST opclass -----------------------------------------------------------------------------

// A bound is `family ‖ bits ‖ prefix`: the leading bits shared by every network under it, its bytes
// masked past bits. Family 0 (with bits 0) covers both families (host-types.md §11).

// leafKey is a row's bound: its own network.
func leafKey(body []byte) []byte {
	a, ok := decode(body)
	if !ok {
		return []byte{0, 0}
	}
	return boundOf(a.family, a.bits, a.bytes())
}

func boundOf(family byte, bits int, ip []byte) []byte {
	n := (bits + 7) / 8
	return append([]byte{family, byte(bits)}, maskBytes(ip[:n], bits)...)
}

// union keeps the prefix two bounds share.
func union(x, y []byte) []byte {
	if len(x) < 2 || len(y) < 2 || x[0] == 0 || y[0] == 0 || x[0] != y[0] {
		return []byte{0, 0}
	}
	n := int(x[1])
	if int(y[1]) < n {
		n = int(y[1])
	}
	n = bitncommon(padded(x[2:], n), padded(y[2:], n), n)
	return boundOf(x[0], n, padded(x[2:], n))
}

// padded returns p extended with zero bytes to hold bits bits.
func padded(p []byte, bits int) []byte {
	need := (bits + 7) / 8
	if len(p) >= need {
		return p
	}
	out := make([]byte, need)
	copy(out, p)
	return out
}

// consistent reports whether a row under bound could satisfy `row SYMBOL query` for any of the five
// operators: same family, and bound and query agree on their first min(bound bits, query bits) bits.
func consistent(bound []byte, _ string, query jed.Value) bool {
	if len(bound) < 2 || bound[0] == 0 {
		return true
	}
	q, ok := decode(query.HostBody())
	if !ok {
		return true
	}
	if bound[0] != q.family {
		return false
	}
	n := int(bound[1])
	if q.bits < n {
		n = q.bits
	}
	return bitncmp(padded(bound[2:], n), q.bytes(), n) == 0
}
