package inet

import (
	"strconv"
	"strings"
)

// The address layer: PostgreSQL's inet_net_pton.c, inet_net_ntop.c and inet_cidr_ntop.c, ported
// line for line so every quirk of the text forms PostgreSQL accepts and prints carries over
// (spec/design/host-types.md §11). Bit and byte arithmetic only — no library parsing.

const (
	familyV4 = 0x04
	familyV6 = 0x06
)

// addr is one decoded inet/cidr value: family, mask length and the full address (4 or 16 bytes).
type addr struct {
	family byte
	bits   int
	ip     [16]byte
}

// size is the address length in bytes.
func (a *addr) size() int {
	if a.family == familyV4 {
		return 4
	}
	return 16
}

// maxbits is the address length in bits.
func (a *addr) maxbits() int { return a.size() * 8 }

// bytes returns the address bytes.
func (a *addr) bytes() []byte { return a.ip[:a.size()] }

// body encodes a as the canonical body `family ‖ network ‖ bits ‖ address` (host-types.md §11), whose
// byte order is PostgreSQL's network_cmp order.
func (a *addr) body() []byte {
	n := a.size()
	out := make([]byte, 0, 2+2*n)
	out = append(out, a.family)
	out = append(out, maskBytes(a.bytes(), a.bits)...)
	out = append(out, byte(a.bits))
	return append(out, a.bytes()...)
}

// decode reads a canonical body. ok is false for a body the input never produces.
func decode(body []byte) (addr, bool) {
	var a addr
	if len(body) == 0 {
		return a, false
	}
	a.family = body[0]
	n := 0
	switch a.family {
	case familyV4:
		n = 4
	case familyV6:
		n = 16
	default:
		return a, false
	}
	if len(body) != 2+2*n {
		return a, false
	}
	a.bits = int(body[1+n])
	if a.bits > n*8 {
		return a, false
	}
	copy(a.ip[:], body[2+n:])
	return a, true
}

// maskBytes returns b with every bit past the first bits cleared.
func maskBytes(b []byte, bits int) []byte {
	out := make([]byte, len(b))
	for i := range b {
		switch {
		case bits >= 8:
			out[i] = b[i]
			bits -= 8
		case bits > 0:
			out[i] = b[i] & byte(0xff<<(8-bits))
			bits = 0
		}
	}
	return out
}

// cstr reads a Go string as the NUL-terminated C string the PostgreSQL routines walk: past the end
// it reads '\0'.
type cstr string

func (s cstr) at(i int) byte {
	if i < len(s) {
		return s[i]
	}
	return 0
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func hexVal(c byte) (int, bool) {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0'), true
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10, true
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10, true
	}
	return 0, false
}

// widthCap saturates a /width being accumulated so absurdly long digit strings stay out of range
// deterministically (C's int overflow is undefined; any value above 255 is rejected anyway).
func widthCap(bits int) int {
	if bits > 1000 {
		return 1000
	}
	return bits
}

// netPtonV4 is inet_net_pton_ipv4 (inet input, IPv4): -1 on any error.
func netPtonV4(src cstr, dst []byte) int {
	i := 0
	next := func() byte { c := src.at(i); i++; return c }
	n := 0
	size := 4
	var ch byte
	for {
		ch = next()
		if !isDigit(ch) {
			break
		}
		tmp := 0
		for {
			tmp = tmp*10 + int(ch-'0')
			if tmp > 255 {
				return -1
			}
			ch = next()
			if ch == 0 || !isDigit(ch) {
				break
			}
		}
		if size == 0 {
			return -1
		}
		size--
		dst[n] = byte(tmp)
		n++
		if ch == 0 || ch == '/' {
			break
		}
		if ch != '.' {
			return -1
		}
	}
	bits := -1
	if ch == '/' && isDigit(src.at(i)) && n > 0 {
		ch = next()
		bits = 0
		for {
			bits = widthCap(bits*10 + int(ch-'0'))
			ch = next()
			if ch == 0 || !isDigit(ch) {
				break
			}
		}
		if ch != 0 {
			return -1
		}
		if bits > 32 {
			return -1
		}
	}
	if ch != 0 {
		return -1
	}
	if bits == -1 {
		if n == 4 {
			bits = 32
		} else {
			return -1
		}
	}
	if n == 0 {
		return -1
	}
	if bits/8 > n {
		return -1
	}
	for ; n < 4; n++ {
		dst[n] = 0
	}
	return bits
}

// cidrPtonV4 is inet_cidr_pton_ipv4 (cidr input, IPv4, size 4): -1 on any error.
func cidrPtonV4(src cstr, dst []byte) int {
	i := 0
	next := func() byte { c := src.at(i); i++; return c }
	n := 0
	size := 4
	ch := next()
	if ch == '0' && (src.at(i) == 'x' || src.at(i) == 'X') {
		if _, ok := hexVal(src.at(i + 1)); ok {
			// Hexadecimal: eat the nybble string.
			dirty := 0
			tmp := 0
			i++ // skip x or X
			for {
				ch = next()
				h, ok := hexVal(ch)
				if ch == 0 || !ok {
					break
				}
				if dirty == 0 {
					tmp = h
				} else {
					tmp = tmp<<4 | h
				}
				dirty++
				if dirty == 2 {
					if size <= 0 {
						return -1
					}
					size--
					dst[n] = byte(tmp)
					n++
					dirty = 0
				}
			}
			if dirty != 0 {
				if size <= 0 {
					return -1
				}
				size--
				dst[n] = byte(tmp << 4)
				n++
			}
			return cidrV4Width(src, &i, ch, dst, n, size)
		}
	}
	if !isDigit(ch) {
		return -1
	}
	// Decimal: eat the dotted digit string.
	for {
		tmp := 0
		for {
			tmp = tmp*10 + int(ch-'0')
			if tmp > 255 {
				return -1
			}
			ch = next()
			if ch == 0 || !isDigit(ch) {
				break
			}
		}
		if size <= 0 {
			return -1
		}
		size--
		dst[n] = byte(tmp)
		n++
		if ch == 0 || ch == '/' {
			break
		}
		if ch != '.' {
			return -1
		}
		ch = next()
		if !isDigit(ch) {
			return -1
		}
	}
	return cidrV4Width(src, &i, ch, dst, n, size)
}

// cidrV4Width finishes inet_cidr_pton_ipv4 after the address: the /width, the classful default,
// and the zero extension.
func cidrV4Width(src cstr, ip *int, ch byte, dst []byte, n, size int) int {
	i := *ip
	next := func() byte { c := src.at(i); i++; return c }
	bits := -1
	if ch == '/' && isDigit(src.at(i)) && n > 0 {
		ch = next()
		bits = 0
		for {
			bits = widthCap(bits*10 + int(ch-'0'))
			ch = next()
			if ch == 0 || !isDigit(ch) {
				break
			}
		}
		if ch != 0 {
			return -1
		}
		if bits > 32 {
			return -1
		}
	}
	if ch != 0 {
		return -1
	}
	if n == 0 {
		return -1
	}
	if bits == -1 {
		switch {
		case dst[0] >= 240: // class E
			bits = 32
		case dst[0] >= 224: // class D
			bits = 8
		case dst[0] >= 192: // class C
			bits = 24
		case dst[0] >= 128: // class B
			bits = 16
		default: // class A
			bits = 8
		}
		if bits < n*8 {
			bits = n * 8
		}
		if bits == 8 && dst[0] == 224 {
			bits = 4
		}
	}
	for bits > n*8 {
		if size <= 0 {
			return -1
		}
		size--
		dst[n] = 0
		n++
	}
	return bits
}

// getbits is inet_net_pton.c's getbits: a /width of at most 128 with no leading zeros.
func getbits(src cstr, bits *int) bool {
	val, n := 0, 0
	for i := 0; ; i++ {
		ch := src.at(i)
		if ch == 0 {
			break
		}
		if !isDigit(ch) {
			return false
		}
		if n != 0 && val == 0 { // no leading zeros
			return false
		}
		n++
		val = val*10 + int(ch-'0')
		if val > 128 {
			return false
		}
	}
	if n == 0 {
		return false
	}
	*bits = val
	return true
}

// getv4 is inet_net_pton.c's getv4: an embedded dotted quad (and optional /width) in IPv6 input.
func getv4(src cstr, dst []byte, bits *int) bool {
	val, n, o := 0, 0, 0
	for i := 0; ; i++ {
		ch := src.at(i)
		if ch == 0 {
			break
		}
		if isDigit(ch) {
			if n != 0 && val == 0 { // no leading zeros
				return false
			}
			n++
			val = val*10 + int(ch-'0')
			if val > 255 {
				return false
			}
			continue
		}
		if ch == '.' || ch == '/' {
			if o > 3 { // too many octets
				return false
			}
			dst[o] = byte(val)
			o++
			if ch == '/' {
				return getbits(src[i+1:], bits)
			}
			val, n = 0, 0
			continue
		}
		return false
	}
	if n == 0 {
		return false
	}
	if o > 3 {
		return false
	}
	dst[o] = byte(val)
	return true
}

// cidrPtonV6 is inet_cidr_pton_ipv6 (inet and cidr input, IPv6): -1 on any error.
func cidrPtonV6(src cstr, dst []byte) int {
	var tmp [16]byte
	tp, endp, colonp := 0, 16, -1
	i := 0
	if src.at(0) == ':' {
		i = 1
		if src.at(1) != ':' {
			return -1
		}
	}
	curtok := i
	sawXdigit := false
	val, digits := 0, 0
	bits := -1
	for {
		ch := src.at(i)
		i++
		if ch == 0 {
			break
		}
		if h, ok := hexVal(ch); ok {
			val = val<<4 | h
			digits++
			if digits > 4 {
				return -1
			}
			sawXdigit = true
			continue
		}
		if ch == ':' {
			curtok = i
			if !sawXdigit {
				if colonp >= 0 {
					return -1
				}
				colonp = tp
				continue
			} else if src.at(i) == 0 {
				return -1
			}
			if tp+2 > endp {
				return -1
			}
			tmp[tp] = byte(val >> 8)
			tmp[tp+1] = byte(val)
			tp += 2
			sawXdigit = false
			digits = 0
			val = 0
			continue
		}
		if ch == '.' && tp+4 <= endp && getv4(src[curtok:], tmp[tp:], &bits) {
			tp += 4
			sawXdigit = false
			break
		}
		if ch == '/' && getbits(src[i:], &bits) {
			break
		}
		return -1
	}
	if sawXdigit {
		if tp+2 > endp {
			return -1
		}
		tmp[tp] = byte(val >> 8)
		tmp[tp+1] = byte(val)
		tp += 2
	}
	if bits == -1 {
		bits = 128
	}
	if colonp >= 0 {
		n := tp - colonp
		if tp == endp {
			return -1
		}
		for k := 1; k <= n; k++ {
			tmp[endp-k] = tmp[colonp+n-k]
			tmp[colonp+n-k] = 0
		}
		tp = endp
	}
	if tp != endp {
		return -1
	}
	copy(dst, tmp[:])
	return bits
}

// addressOK is network.c's addressOK: no bit set right of the mask.
func addressOK(a []byte, bits int) bool {
	maxbits := len(a) * 8
	if bits == maxbits {
		return true
	}
	b := bits / 8
	mask := byte(0xff)
	if bits != 0 {
		mask >>= uint(bits % 8)
	}
	for ; b < len(a); b++ {
		if a[b]&mask != 0 {
			return false
		}
		mask = 0xff
	}
	return true
}

// netNtop is pg_inet_net_ntop: inet output (the mask omitted when it is the whole address).
func netNtop(family byte, ip []byte, bits int) string {
	if family == familyV4 {
		var sb strings.Builder
		for k := 0; k < 4; k++ {
			if k > 0 {
				sb.WriteByte('.')
			}
			sb.WriteString(strconv.Itoa(int(ip[k])))
		}
		if bits != 32 {
			sb.WriteString("/" + strconv.Itoa(bits))
		}
		return sb.String()
	}
	var words [8]int
	for k := 0; k < 16; k++ {
		words[k/2] |= int(ip[k]) << ((1 - k%2) * 8)
	}
	bestBase, bestLen, curBase, curLen := -1, 0, -1, 0
	for k := 0; k < 8; k++ {
		if words[k] == 0 {
			if curBase == -1 {
				curBase, curLen = k, 1
			} else {
				curLen++
			}
		} else if curBase != -1 {
			if bestBase == -1 || curLen > bestLen {
				bestBase, bestLen = curBase, curLen
			}
			curBase = -1
		}
	}
	if curBase != -1 && (bestBase == -1 || curLen > bestLen) {
		bestBase, bestLen = curBase, curLen
	}
	if bestBase != -1 && bestLen < 2 {
		bestBase = -1
	}
	var sb strings.Builder
	for k := 0; k < 8; k++ {
		if bestBase != -1 && k >= bestBase && k < bestBase+bestLen {
			if k == bestBase {
				sb.WriteByte(':')
			}
			continue
		}
		if k != 0 {
			sb.WriteByte(':')
		}
		if k == 6 && bestBase == 0 && (bestLen == 6 || (bestLen == 7 && words[7] != 0x0001) || (bestLen == 5 && words[5] == 0xffff)) {
			sb.WriteString(strconv.Itoa(int(ip[12])) + "." + strconv.Itoa(int(ip[13])) + "." + strconv.Itoa(int(ip[14])) + "." + strconv.Itoa(int(ip[15])))
			break
		}
		sb.WriteString(strconv.FormatInt(int64(words[k]), 16))
	}
	if bestBase != -1 && bestBase+bestLen == 8 {
		sb.WriteByte(':')
	}
	if bits != -1 && bits != 128 {
		sb.WriteString("/" + strconv.Itoa(bits))
	}
	return sb.String()
}

// cidrNtop is pg_inet_cidr_ntop: abbrev(cidr), which prints only the network's significant part.
func cidrNtop(family byte, ip []byte, bits int) string {
	var sb strings.Builder
	if family == familyV4 {
		if bits == 0 {
			sb.WriteByte('0')
		}
		k := 0
		for b := bits / 8; b > 0; b-- {
			sb.WriteString(strconv.Itoa(int(ip[k])))
			k++
			if b > 1 {
				sb.WriteByte('.')
			}
		}
		if b := bits % 8; b > 0 {
			if sb.Len() > 0 {
				sb.WriteByte('.')
			}
			m := ((1 << b) - 1) << (8 - b)
			sb.WriteString(strconv.Itoa(int(ip[k]) & m))
		}
		sb.WriteString("/" + strconv.Itoa(bits))
		return sb.String()
	}
	if bits == 0 {
		sb.WriteString("::")
	} else {
		var s [16]byte
		p := (bits + 7) / 8
		copy(s[:p], ip[:p])
		if b := bits % 8; b != 0 {
			s[p-1] &= byte(0xff << (8 - b))
		}
		words := (bits + 15) / 16
		if words == 1 {
			words = 2
		}
		zeroS, zeroL, tmpS, tmpL := 0, 0, 0, 0
		for k := 0; k < words*2; k += 2 {
			if s[k]|s[k+1] == 0 {
				if tmpL == 0 {
					tmpS = k / 2
				}
				tmpL++
			} else if tmpL != 0 && zeroL < tmpL {
				zeroS, zeroL = tmpS, tmpL
				tmpL = 0
			}
		}
		if tmpL != 0 && zeroL < tmpL {
			zeroS, zeroL = tmpS, tmpL
		}
		isV4 := zeroL != words && zeroS == 0 && (zeroL == 6 || (zeroL == 5 && s[10] == 0xff && s[11] == 0xff) || (zeroL == 7 && s[14] != 0 && s[15] != 1))
		si := 0
		for w := 0; w < words; w++ {
			if zeroL != 0 && w >= zeroS && w < zeroS+zeroL {
				if w == zeroS {
					sb.WriteByte(':')
				}
				if w == words-1 {
					sb.WriteByte(':')
				}
				si += 2
				continue
			}
			if isV4 && w > 5 {
				if w == 6 {
					sb.WriteByte(':')
				} else {
					sb.WriteByte('.')
				}
				sb.WriteString(strconv.Itoa(int(s[si])))
				si++
				if w != 7 || bits > 120 {
					sb.WriteByte('.')
					sb.WriteString(strconv.Itoa(int(s[si])))
					si++
				}
			} else {
				if sb.Len() > 0 {
					sb.WriteByte(':')
				}
				sb.WriteString(strconv.FormatInt(int64(int(s[si])*256+int(s[si+1])), 16))
				si += 2
			}
		}
	}
	sb.WriteString("/" + strconv.Itoa(bits))
	return sb.String()
}

// bitncmp is network.c's bitncmp: compare the first n bits of l and r.
func bitncmp(l, r []byte, n int) int {
	b := n / 8
	for k := 0; k < b; k++ {
		if l[k] != r[k] {
			if l[k] > r[k] {
				return 1
			}
			return -1
		}
	}
	if n%8 == 0 {
		return 0
	}
	lb, rb := int(l[b]), int(r[b])
	for k := n % 8; k > 0; k-- {
		lh, rh := lb&0x80 != 0, rb&0x80 != 0
		if lh != rh {
			if lh {
				return 1
			}
			return -1
		}
		lb <<= 1
		rb <<= 1
	}
	return 0
}

// bitncommon is network.c's bitncommon: how many leading bits of the first n l and r share.
func bitncommon(l, r []byte, n int) int {
	nbits := n % 8
	b := 0
	for ; b < n/8; b++ {
		if l[b] != r[b] {
			nbits = 7
			break
		}
	}
	if nbits != 0 {
		diff := int(l[b] ^ r[b])
		for (diff >> (8 - nbits)) != 0 {
			nbits--
		}
	}
	return 8*b + nbits
}
