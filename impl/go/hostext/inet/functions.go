package inet

import (
	"strconv"

	jed "github.com/jackc/jed/impl/go"
)

// The SQL functions, ported from PostgreSQL's network.c. Every function is strict (jed never passes
// a NULL to a host kernel), immutable and cross-core.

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
	for _, t := range []string{"inet", "cidr"} {
		cidr := t == "cidr"
		add("abbrev", []string{t}, "text", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			a := arg(args[0])
			if cidr {
				return jed.TextValue(cidrNtop(a.family, a.bytes(), a.bits)), nil
			}
			return jed.TextValue(netNtop(a.family, a.bytes(), a.bits)), nil
		})
		// text: network_show — the whole address, always with /bits.
		add("text", []string{t}, "text", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			a := arg(args[0])
			s := netNtop(a.family, a.bytes(), a.maxbits())
			return jed.TextValue(s + "/" + strconv.Itoa(a.bits)), nil
		})
		add("set_masklen", []string{t, "i32"}, t, func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			a := arg(args[0])
			bits := int(intArg(args[1]))
			if bits == -1 {
				bits = a.maxbits()
			}
			if bits < 0 || bits > a.maxbits() {
				return jed.Value{}, &jed.EngineError{State: jed.InvalidParameterValue, Message: "invalid mask length: " + strconv.Itoa(bits)}
			}
			if cidr {
				return hostValue(cidrType, setMasklen(a, bits)), nil
			}
			a.bits = bits
			return hostValue(inetType, a), nil
		})
	}
	add("broadcast", []string{"inet"}, "inet", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		a := arg(args[0])
		bits := a.bits
		for k := 0; k < a.size(); k++ {
			var mask byte
			switch {
			case bits >= 8:
				mask = 0
				bits -= 8
			case bits == 0:
				mask = 0xff
			default:
				mask = 0xff >> uint(bits)
				bits = 0
			}
			a.ip[k] |= mask
		}
		return hostValue(inetType, a), nil
	})
	add("family", []string{"inet"}, "i32", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		if arg(args[0]).family == familyV4 {
			return jed.IntValue(4), nil
		}
		return jed.IntValue(6), nil
	})
	// host: the whole address, never a mask.
	add("host", []string{"inet"}, "text", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		a := arg(args[0])
		return jed.TextValue(netNtop(a.family, a.bytes(), a.maxbits())), nil
	})
	add("hostmask", []string{"inet"}, "inet", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		a := arg(args[0])
		var d addr
		d.family = a.family
		bits := a.maxbits() - a.bits
		for k := a.size() - 1; bits > 0; k-- {
			if bits >= 8 {
				d.ip[k] = 0xff
				bits -= 8
			} else {
				d.ip[k] = 0xff >> uint(8-bits)
				bits = 0
			}
		}
		d.bits = a.maxbits()
		return hostValue(inetType, d), nil
	})
	add("netmask", []string{"inet"}, "inet", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		a := arg(args[0])
		var d addr
		d.family = a.family
		bits := a.bits
		for k := 0; bits > 0; k++ {
			if bits >= 8 {
				d.ip[k] = 0xff
				bits -= 8
			} else {
				d.ip[k] = byte(0xff << uint(8-bits))
				bits = 0
			}
		}
		d.bits = a.maxbits()
		return hostValue(inetType, d), nil
	})
	add("masklen", []string{"inet"}, "i32", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		return jed.IntValue(int64(arg(args[0]).bits)), nil
	})
	add("network", []string{"inet"}, "cidr", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		a := arg(args[0])
		return hostValue(cidrType, setMasklen(a, a.bits)), nil
	})
	add("inet_merge", []string{"inet", "inet"}, "cidr", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		a, b := arg(args[0]), arg(args[1])
		if a.family != b.family {
			return jed.Value{}, &jed.EngineError{State: jed.InvalidParameterValue, Message: "cannot merge addresses from different families"}
		}
		n := a.bits
		if b.bits < n {
			n = b.bits
		}
		return hostValue(cidrType, setMasklen(a, bitncommon(a.bytes(), b.bytes(), n))), nil
	})
	add("inet_same_family", []string{"inet", "inet"}, "bool", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		return jed.BoolValue(arg(args[0]).family == arg(args[1]).family), nil
	})
	// The cast functions: cidr(inet) is inet_to_cidr; inet(cidr) relabels (PostgreSQL's binary
	// coercion), since a cidr's body is already a valid inet body.
	add("cidr", []string{"inet"}, "cidr", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		a := arg(args[0])
		return hostValue(cidrType, setMasklen(a, a.bits)), nil
	})
	add("inet", []string{"cidr"}, "inet", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		return inetType.Value(args[0].HostBody()), nil
	})
	// The operator functions, over every inet/cidr operand pair so a cidr column is indexable
	// without a cast.
	for _, l := range []string{"inet", "cidr"} {
		for _, r := range []string{"inet", "cidr"} {
			add("network_sub", []string{l, r}, "bool", boolOp(func(a, b addr) bool {
				return a.bits > b.bits && bitncmp(a.bytes(), b.bytes(), b.bits) == 0
			}))
			add("network_subeq", []string{l, r}, "bool", boolOp(func(a, b addr) bool {
				return a.bits >= b.bits && bitncmp(a.bytes(), b.bytes(), b.bits) == 0
			}))
			add("network_sup", []string{l, r}, "bool", boolOp(func(a, b addr) bool {
				return a.bits < b.bits && bitncmp(a.bytes(), b.bytes(), a.bits) == 0
			}))
			add("network_supeq", []string{l, r}, "bool", boolOp(func(a, b addr) bool {
				return a.bits <= b.bits && bitncmp(a.bytes(), b.bytes(), a.bits) == 0
			}))
			add("network_overlap", []string{l, r}, "bool", boolOp(func(a, b addr) bool {
				n := a.bits
				if b.bits < n {
					n = b.bits
				}
				return bitncmp(a.bytes(), b.bytes(), n) == 0
			}))
		}
	}
	add("inetpl", []string{"inet", "i64"}, "inet", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		return inetpl(arg(args[0]), intArg(args[1]))
	})
	add("int8pl_inet", []string{"i64", "inet"}, "inet", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		return inetpl(arg(args[1]), intArg(args[0]))
	})
	add("inetmi_int8", []string{"inet", "i64"}, "inet", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		// PostgreSQL negates in two's complement: -minimum is minimum.
		return inetpl(arg(args[0]), -intArg(args[1]))
	})
	add("inetmi", []string{"inet", "inet"}, "i64", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		return inetmi(arg(args[0]), arg(args[1]))
	})
	return fs
}

// arg decodes a host argument (always a well-formed inet or cidr body).
func arg(v jed.Value) addr {
	a, _ := decode(v.HostBody())
	return a
}

// intArg reads an integer argument.
func intArg(v jed.Value) int64 {
	var n int64
	_ = v.Scan(&n)
	return n
}

func hostValue(t *jed.HostType, a addr) jed.Value { return t.Value(a.body()) }

// boolOp wraps a family-checked binary predicate: different families are never related.
func boolOp(f func(a, b addr) bool) jed.HostKernel {
	return func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		a, b := arg(args[0]), arg(args[1])
		if a.family != b.family {
			return jed.BoolValue(false), nil
		}
		return jed.BoolValue(f(a, b)), nil
	}
}

// setMasklen is cidr_set_masklen_internal: the address masked to bits.
func setMasklen(a addr, bits int) addr {
	var d addr
	d.family = a.family
	d.bits = bits
	copy(d.ip[:], maskBytes(a.bytes(), bits))
	return d
}

func outOfRange() error {
	return &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "result is out of range"}
}

// inetpl is internal_inetpl: the address plus addend, keeping the mask length.
func inetpl(a addr, addend int64) (jed.Value, error) {
	d := a
	carry := 0
	for k := a.size() - 1; k >= 0; k-- {
		carry = int(a.ip[k]) + int(addend&0xff) + carry
		d.ip[k] = byte(carry)
		carry >>= 8
		addend &^= 0xff
		addend /= 0x100
	}
	if !((addend == 0 && carry == 0) || (addend == -1 && carry == 1)) {
		return jed.Value{}, outOfRange()
	}
	return hostValue(inetType, d), nil
}

// inetmi is network.c's inetmi: the difference of two addresses as an i64.
func inetmi(a, b addr) (jed.Value, error) {
	if a.family != b.family {
		return jed.Value{}, &jed.EngineError{State: jed.InvalidParameterValue, Message: "cannot subtract inet values of different sizes"}
	}
	var res int64
	carry := 1
	byteN := 0
	for k := a.size() - 1; k >= 0; k-- {
		carry = int(a.ip[k]) + (^int(b.ip[k]) & 0xff) + carry
		lobyte := carry & 0xff
		if byteN < 8 {
			res |= int64(lobyte) << (uint(byteN) * 8)
		} else if (res < 0 && lobyte != 0xff) || (res >= 0 && lobyte != 0) {
			return jed.Value{}, outOfRange()
		}
		carry >>= 8
		byteN++
	}
	if carry == 0 && byteN < 8 {
		res |= int64(-1) << (uint(byteN) * 8)
	}
	return jed.IntValue(res), nil
}
