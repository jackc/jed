/// jed's worked example of a host type extension: PostgreSQL's inet and cidr,
/// with their functions, operators, casts and a GiST operator class, built only
/// on the public host-type surface (spec/design/host-types.md §11). The address
/// layer ports PostgreSQL's inet_net_pton.c, inet_net_ntop.c and
/// inet_cidr_ntop.c line for line, so every quirk of the text forms carries over.
public enum JedInetExtension {
    public static let componentID = "jed.example/inet"

    /// Adds inet and cidr, their functions, casts, operators and the inet_ops
    /// GiST operator class to `builder`.
    public static func register(_ builder: inout EnvironmentBuilder) throws {
        let inet = try builder.register(HostType(name: "inet", componentID: componentID,
            input: { try input($0, cidr: false) }, output: { output($0, cidr: false) }).withCategory("I").asPreferred())
        let cidr = try builder.register(HostType(name: "cidr", componentID: componentID,
            input: { try input($0, cidr: true) }, output: { output($0, cidr: true) }).withCategory("I"))
        for function in functions(inet: inet, cidr: cidr) {
            try builder.register(HostFunction(name: function.name, argumentTypes: function.args, resultType: function.result,
                volatility: .immutable, crossCore: true,
                componentID: componentID + "/" + function.name + "(" + function.args.joined(separator: ",") + ")",
                kernel: function.kernel))
        }
        for (source, target, function, context) in [("cidr", "inet", "inet", HostCastContext.implicit),
                                                    ("inet", "cidr", "cidr", .assignment),
                                                    ("inet", "text", "text", .explicit), ("cidr", "text", "text", .explicit)] {
            try builder.registerCast(source: source, target: target, function: function, context: context)
        }
        let reversed = ["<<": ">>", ">>": "<<", "<<=": ">>=", ">>=": "<<=", "&&": "&&"]
        for (left, right) in [("inet", "inet"), ("cidr", "inet"), ("inet", "cidr"), ("cidr", "cidr")] {
            for (symbol, function) in networkOperators {
                let later = left == right ? !symbol.hasPrefix("<") : left == "inet"
                try builder.registerOperator(symbol: symbol, function: function, left: left, right: right,
                                             commutator: later ? reversed[symbol] : nil)
            }
        }
        for (symbol, function, left, right) in [("+", "inetpl", "inet", "i64"), ("+", "int8pl_inet", "i64", "inet"),
                                                ("-", "inetmi_int8", "inet", "i64"), ("-", "inetmi", "inet", "inet")] {
            try builder.registerOperator(symbol: symbol, function: function, left: left, right: right)
        }
        for type in ["inet", "cidr"] {
            var operators: [HostGistOpclass.Operator] = []
            for right in ["inet", "cidr"] {
                for (symbol, _) in networkOperators { operators.append(.init(symbol: symbol, right: right)) }
            }
            var op = HostGistOpclass(name: "inet_ops", operators: operators, leafKey: leafKey, union: union, consistent: consistent)
            op.canonicalUnion = true
            try builder.registerGistOpclass(type: type, op)
        }
    }

    static let networkOperators = [("<<", "network_sub"), ("<<=", "network_subeq"), (">>", "network_sup"),
                                   (">>=", "network_supeq"), ("&&", "network_overlap")]

    // ---- the address -------------------------------------------------------------------------

    static let familyV4: UInt8 = 0x04, familyV6: UInt8 = 0x06

    struct Address {
        var family: UInt8 = 0
        var bits = 0
        var ip = [UInt8](repeating: 0, count: 16)
        var size: Int { family == familyV4 ? 4 : 16 }
        var maxbits: Int { size * 8 }
        var bytes: [UInt8] { Array(ip[0..<size]) }
        /// `family ‖ network ‖ bits ‖ address`, whose byte order is network_cmp's.
        var body: [UInt8] { [family] + maskBytes(bytes, bits) + [UInt8(bits)] + bytes }
    }

    static func decode(_ body: [UInt8]) -> Address? {
        guard let family = body.first else { return nil }
        let n: Int
        switch family { case familyV4: n = 4; case familyV6: n = 16; default: return nil }
        guard body.count == 2 + 2 * n else { return nil }
        var a = Address(); a.family = family
        a.bits = Int(body[1 + n])
        guard a.bits <= n * 8 else { return nil }
        for k in 0..<n { a.ip[k] = body[2 + n + k] }
        return a
    }

    static func maskBytes(_ b: [UInt8], _ bits: Int) -> [UInt8] {
        var out = [UInt8](repeating: 0, count: b.count), bits = bits
        for i in b.indices {
            if bits >= 8 { out[i] = b[i]; bits -= 8 }
            else if bits > 0 { out[i] = b[i] & UInt8(truncatingIfNeeded: 0xff << (8 - bits)); bits = 0 }
        }
        return out
    }

    /// A NUL-terminated view of the input: past the end it reads 0.
    struct CString {
        let bytes: [UInt8]
        init(_ bytes: [UInt8]) { self.bytes = bytes }
        func at(_ i: Int) -> UInt8 { i < bytes.count ? bytes[i] : 0 }
        func from(_ i: Int) -> CString { CString(i < bytes.count ? Array(bytes[i...]) : []) }
    }
    static func isDigit(_ c: UInt8) -> Bool { c >= 48 && c <= 57 }
    static func hexValue(_ c: UInt8) -> Int? {
        if c >= 48 && c <= 57 { return Int(c - 48) }
        if c >= 97 && c <= 102 { return Int(c - 97) + 10 }
        if c >= 65 && c <= 70 { return Int(c - 65) + 10 }
        return nil
    }
    static func widthCap(_ bits: Int) -> Int { bits > 1000 ? 1000 : bits }

    static func input(_ text: String, cidr: Bool) throws -> [UInt8] {
        let type = cidr ? "cidr" : "inet"
        let src = CString(Array(text.utf8))
        var a = Address(), bits = -1
        if text.utf8.contains(58) {
            a.family = familyV6
            bits = cidrPtonV6(src, &a.ip)
        } else {
            a.family = familyV4
            bits = cidr ? cidrPtonV4(src, &a.ip) : netPtonV4(src, &a.ip)
        }
        if bits < 0 || bits > a.maxbits {
            throw JedError("22P02", "invalid input syntax for type \(type): \"\(text)\"")
        }
        if cidr && !addressOK(a.bytes, bits) {
            throw JedError("22P02", "invalid cidr value: \"\(text)\"").detailed("Value has bits set to right of mask.")
        }
        a.bits = bits
        return a.body
    }

    static func output(_ body: [UInt8], cidr: Bool) -> String {
        guard let a = decode(body) else { return "" }
        var s = netNtop(a.family, a.bytes, a.bits)
        if cidr && !s.contains("/") { s += "/\(a.bits)" }
        return s
    }

    /// inet_net_pton_ipv4 (inet input, IPv4): -1 on any error.
    static func netPtonV4(_ src: CString, _ dst: inout [UInt8]) -> Int {
        var i = 0
        func next() -> UInt8 { let c = src.at(i); i += 1; return c }
        var n = 0, size = 4
        var ch: UInt8 = 0
        while true {
            ch = next()
            if !isDigit(ch) { break }
            var tmp = 0
            while true {
                tmp = tmp * 10 + Int(ch - 48)
                if tmp > 255 { return -1 }
                ch = next()
                if ch == 0 || !isDigit(ch) { break }
            }
            if size == 0 { return -1 }
            size -= 1
            dst[n] = UInt8(tmp); n += 1
            if ch == 0 || ch == 47 { break }
            if ch != 46 { return -1 }
        }
        var bits = -1
        if ch == 47 && isDigit(src.at(i)) && n > 0 {
            ch = next(); bits = 0
            while true {
                bits = widthCap(bits * 10 + Int(ch - 48))
                ch = next()
                if ch == 0 || !isDigit(ch) { break }
            }
            if ch != 0 { return -1 }
            if bits > 32 { return -1 }
        }
        if ch != 0 { return -1 }
        if bits == -1 {
            if n == 4 { bits = 32 } else { return -1 }
        }
        if n == 0 { return -1 }
        if bits / 8 > n { return -1 }
        while n < 4 { dst[n] = 0; n += 1 }
        return bits
    }

    /// inet_cidr_pton_ipv4 (cidr input, IPv4): -1 on any error.
    static func cidrPtonV4(_ src: CString, _ dst: inout [UInt8]) -> Int {
        var i = 0
        func next() -> UInt8 { let c = src.at(i); i += 1; return c }
        var n = 0, size = 4
        var ch = next()
        if ch == 48 && (src.at(i) == 120 || src.at(i) == 88), hexValue(src.at(i + 1)) != nil {
            var dirty = 0, tmp = 0
            i += 1
            while true {
                ch = next()
                guard ch != 0, let h = hexValue(ch) else { break }
                tmp = dirty == 0 ? h : tmp << 4 | h
                dirty += 1
                if dirty == 2 {
                    if size <= 0 { return -1 }
                    size -= 1
                    dst[n] = UInt8(truncatingIfNeeded: tmp); n += 1
                    dirty = 0
                }
            }
            if dirty != 0 {
                if size <= 0 { return -1 }
                size -= 1
                dst[n] = UInt8(truncatingIfNeeded: tmp << 4); n += 1
            }
            return cidrV4Width(src, &i, ch, &dst, n, size)
        }
        if !isDigit(ch) { return -1 }
        while true {
            var tmp = 0
            while true {
                tmp = tmp * 10 + Int(ch - 48)
                if tmp > 255 { return -1 }
                ch = next()
                if ch == 0 || !isDigit(ch) { break }
            }
            if size <= 0 { return -1 }
            size -= 1
            dst[n] = UInt8(tmp); n += 1
            if ch == 0 || ch == 47 { break }
            if ch != 46 { return -1 }
            ch = next()
            if !isDigit(ch) { return -1 }
        }
        return cidrV4Width(src, &i, ch, &dst, n, size)
    }

    /// The tail of inet_cidr_pton_ipv4: the /width, the classful default and the zero extension.
    static func cidrV4Width(_ src: CString, _ index: inout Int, _ start: UInt8, _ dst: inout [UInt8], _ count: Int, _ remaining: Int) -> Int {
        var i = index, ch = start, n = count, size = remaining
        func next() -> UInt8 { let c = src.at(i); i += 1; return c }
        var bits = -1
        if ch == 47 && isDigit(src.at(i)) && n > 0 {
            ch = next(); bits = 0
            while true {
                bits = widthCap(bits * 10 + Int(ch - 48))
                ch = next()
                if ch == 0 || !isDigit(ch) { break }
            }
            if ch != 0 { return -1 }
            if bits > 32 { return -1 }
        }
        if ch != 0 { return -1 }
        if n == 0 { return -1 }
        if bits == -1 {
            if dst[0] >= 240 { bits = 32 }
            else if dst[0] >= 224 { bits = 8 }
            else if dst[0] >= 192 { bits = 24 }
            else if dst[0] >= 128 { bits = 16 }
            else { bits = 8 }
            if bits < n * 8 { bits = n * 8 }
            if bits == 8 && dst[0] == 224 { bits = 4 }
        }
        while bits > n * 8 {
            if size <= 0 { return -1 }
            size -= 1
            dst[n] = 0; n += 1
        }
        index = i
        return bits
    }

    /// inet_net_pton.c's getbits: a /width of at most 128 with no leading zeros.
    static func getbits(_ src: CString, _ bits: inout Int) -> Bool {
        var value = 0, n = 0, i = 0
        while true {
            let ch = src.at(i); i += 1
            if ch == 0 { break }
            if !isDigit(ch) { return false }
            if n != 0 && value == 0 { return false }
            n += 1
            value = value * 10 + Int(ch - 48)
            if value > 128 { return false }
        }
        if n == 0 { return false }
        bits = value
        return true
    }

    /// inet_net_pton.c's getv4: an embedded dotted quad (and optional /width) in IPv6 input.
    static func getv4(_ src: CString, _ dst: inout [UInt8], _ offset: Int, _ bits: inout Int) -> Bool {
        var value = 0, n = 0, o = 0, i = 0
        while true {
            let ch = src.at(i)
            if ch == 0 { break }
            if isDigit(ch) {
                if n != 0 && value == 0 { return false }
                n += 1
                value = value * 10 + Int(ch - 48)
                if value > 255 { return false }
                i += 1; continue
            }
            if ch == 46 || ch == 47 {
                if o > 3 { return false }
                dst[offset + o] = UInt8(value); o += 1
                if ch == 47 { return getbits(src.from(i + 1), &bits) }
                value = 0; n = 0
                i += 1; continue
            }
            return false
        }
        if n == 0 { return false }
        if o > 3 { return false }
        dst[offset + o] = UInt8(value)
        return true
    }

    /// inet_cidr_pton_ipv6 (inet and cidr input, IPv6): -1 on any error.
    static func cidrPtonV6(_ src: CString, _ dst: inout [UInt8]) -> Int {
        var tmp = [UInt8](repeating: 0, count: 16)
        var tp = 0, colonp = -1
        let endp = 16
        var i = 0
        if src.at(0) == 58 {
            i = 1
            if src.at(1) != 58 { return -1 }
        }
        var curtok = i, sawXdigit = false, value = 0, digits = 0, bits = -1
        while true {
            let ch = src.at(i); i += 1
            if ch == 0 { break }
            if let h = hexValue(ch) {
                value = value << 4 | h
                digits += 1
                if digits > 4 { return -1 }
                sawXdigit = true
                continue
            }
            if ch == 58 {
                curtok = i
                if !sawXdigit {
                    if colonp >= 0 { return -1 }
                    colonp = tp
                    continue
                } else if src.at(i) == 0 { return -1 }
                if tp + 2 > endp { return -1 }
                tmp[tp] = UInt8(truncatingIfNeeded: value >> 8); tmp[tp + 1] = UInt8(truncatingIfNeeded: value)
                tp += 2
                sawXdigit = false; digits = 0; value = 0
                continue
            }
            if ch == 46 && tp + 4 <= endp && getv4(src.from(curtok), &tmp, tp, &bits) {
                tp += 4
                sawXdigit = false
                break
            }
            if ch == 47 && getbits(src.from(i), &bits) { break }
            return -1
        }
        if sawXdigit {
            if tp + 2 > endp { return -1 }
            tmp[tp] = UInt8(truncatingIfNeeded: value >> 8); tmp[tp + 1] = UInt8(truncatingIfNeeded: value)
            tp += 2
        }
        if bits == -1 { bits = 128 }
        if colonp >= 0 {
            let n = tp - colonp
            if tp == endp { return -1 }
            if n > 0 {
                for k in 1...n {
                    tmp[endp - k] = tmp[colonp + n - k]
                    tmp[colonp + n - k] = 0
                }
            }
            tp = endp
        }
        if tp != endp { return -1 }
        dst = tmp
        return bits
    }

    /// network.c's addressOK: no bit set right of the mask.
    static func addressOK(_ a: [UInt8], _ bits: Int) -> Bool {
        if bits == a.count * 8 { return true }
        var b = bits / 8
        var mask: UInt8 = 0xff
        if bits != 0 { mask >>= UInt8(bits % 8) }
        while b < a.count {
            if a[b] & mask != 0 { return false }
            mask = 0xff
            b += 1
        }
        return true
    }

    /// pg_inet_net_ntop: inet output (the mask omitted when it is the whole address).
    static func netNtop(_ family: UInt8, _ ip: [UInt8], _ bits: Int) -> String {
        if family == familyV4 {
            var s = ip[0..<4].map { String($0) }.joined(separator: ".")
            if bits != 32 { s += "/\(bits)" }
            return s
        }
        var words = [Int](repeating: 0, count: 8)
        for k in 0..<16 { words[k / 2] |= Int(ip[k]) << ((1 - k % 2) * 8) }
        var bestBase = -1, bestLen = 0, curBase = -1, curLen = 0
        for k in 0..<8 {
            if words[k] == 0 {
                if curBase == -1 { curBase = k; curLen = 1 } else { curLen += 1 }
            } else if curBase != -1 {
                if bestBase == -1 || curLen > bestLen { bestBase = curBase; bestLen = curLen }
                curBase = -1
            }
        }
        if curBase != -1 && (bestBase == -1 || curLen > bestLen) { bestBase = curBase; bestLen = curLen }
        if bestBase != -1 && bestLen < 2 { bestBase = -1 }
        var s = ""
        for k in 0..<8 {
            if bestBase != -1 && k >= bestBase && k < bestBase + bestLen {
                if k == bestBase { s += ":" }
                continue
            }
            if k != 0 { s += ":" }
            if k == 6 && bestBase == 0 && (bestLen == 6 || (bestLen == 7 && words[7] != 0x0001) || (bestLen == 5 && words[5] == 0xffff)) {
                s += "\(ip[12]).\(ip[13]).\(ip[14]).\(ip[15])"
                break
            }
            s += String(words[k], radix: 16)
        }
        if bestBase != -1 && bestBase + bestLen == 8 { s += ":" }
        if bits != -1 && bits != 128 { s += "/\(bits)" }
        return s
    }

    /// pg_inet_cidr_ntop: abbrev(cidr), only the network's significant part.
    static func cidrNtop(_ family: UInt8, _ ip: [UInt8], _ bits: Int) -> String {
        var s = ""
        if family == familyV4 {
            if bits == 0 { s += "0" }
            var k = 0, b = bits / 8
            while b > 0 {
                s += String(ip[k]); k += 1
                if b > 1 { s += "." }
                b -= 1
            }
            let rest = bits % 8
            if rest > 0 {
                if !s.isEmpty { s += "." }
                let m = ((1 << rest) - 1) << (8 - rest)
                s += String(Int(ip[k]) & m)
            }
            return s + "/\(bits)"
        }
        if bits == 0 { s += "::" }
        else {
            var t = [UInt8](repeating: 0, count: 16)
            let p = (bits + 7) / 8
            for k in 0..<p { t[k] = ip[k] }
            if bits % 8 != 0 { t[p - 1] &= UInt8(truncatingIfNeeded: 0xff << (8 - bits % 8)) }
            var words = (bits + 15) / 16
            if words == 1 { words = 2 }
            var zeroS = 0, zeroL = 0, tmpS = 0, tmpL = 0
            var k = 0
            while k < words * 2 {
                if t[k] | t[k + 1] == 0 {
                    if tmpL == 0 { tmpS = k / 2 }
                    tmpL += 1
                } else if tmpL != 0 && zeroL < tmpL {
                    zeroS = tmpS; zeroL = tmpL
                    tmpL = 0
                }
                k += 2
            }
            if tmpL != 0 && zeroL < tmpL { zeroS = tmpS; zeroL = tmpL }
            let isV4 = zeroL != words && zeroS == 0 && (zeroL == 6 || (zeroL == 5 && t[10] == 0xff && t[11] == 0xff) || (zeroL == 7 && t[14] != 0 && t[15] != 1))
            var si = 0
            for w in 0..<words {
                if zeroL != 0 && w >= zeroS && w < zeroS + zeroL {
                    if w == zeroS { s += ":" }
                    if w == words - 1 { s += ":" }
                    si += 2
                    continue
                }
                if isV4 && w > 5 {
                    s += w == 6 ? ":" : "."
                    s += String(t[si]); si += 1
                    if w != 7 || bits > 120 {
                        s += "."
                        s += String(t[si]); si += 1
                    }
                } else {
                    if !s.isEmpty { s += ":" }
                    s += String(Int(t[si]) * 256 + Int(t[si + 1]), radix: 16)
                    si += 2
                }
            }
        }
        return s + "/\(bits)"
    }

    /// network.c's bitncmp: compare the first n bits of l and r.
    static func bitncmp(_ l: [UInt8], _ r: [UInt8], _ n: Int) -> Int {
        let b = n / 8
        for k in 0..<b where l[k] != r[k] { return l[k] > r[k] ? 1 : -1 }
        if n % 8 == 0 { return 0 }
        var lb = Int(l[b]), rb = Int(r[b])
        var k = n % 8
        while k > 0 {
            let lh = lb & 0x80 != 0, rh = rb & 0x80 != 0
            if lh != rh { return lh ? 1 : -1 }
            lb <<= 1; rb <<= 1
            k -= 1
        }
        return 0
    }

    /// network.c's bitncommon: how many leading bits of the first n l and r share.
    static func bitncommon(_ l: [UInt8], _ r: [UInt8], _ n: Int) -> Int {
        var nbits = n % 8, b = 0
        while b < n / 8 {
            if l[b] != r[b] { nbits = 7; break }
            b += 1
        }
        if nbits != 0 {
            let diff = Int(l[b] ^ r[b])
            while (diff >> (8 - nbits)) != 0 { nbits -= 1 }
        }
        return 8 * b + nbits
    }

    // ---- functions ---------------------------------------------------------------------------

    struct Function {
        let name: String
        let args: [String]
        let result: String
        let kernel: HostFunction.Kernel
    }

    static func argument(_ value: SQLValue) -> Address { decode(value.hostBody ?? []) ?? Address() }
    static func integer(_ value: SQLValue) -> Int64 { if case .integer(let n) = value { return n }; return 0 }
    static func text(_ s: String) -> SQLValue { .text(SQLText(validatedUTF8: Array(s.utf8))) }
    static func setMasklen(_ a: Address, _ bits: Int) -> Address {
        var d = Address(); d.family = a.family; d.bits = bits
        let masked = maskBytes(a.bytes, bits)
        for k in masked.indices { d.ip[k] = masked[k] }
        return d
    }
    static func outOfRange() -> JedError { JedError("22003", "result is out of range") }

    static func functions(inet: HostTypeReference, cidr: HostTypeReference) -> [Function] {
        var fs: [Function] = []
        func add(_ name: String, _ args: [String], _ result: String, _ kernel: @escaping HostFunction.Kernel) {
            fs.append(Function(name: name, args: args, result: result, kernel: kernel))
        }
        for t in ["inet", "cidr"] {
            let isCidr = t == "cidr"
            add("abbrev", [t], "text") { args in
                let a = argument(args[0])
                return text(isCidr ? cidrNtop(a.family, a.bytes, a.bits) : netNtop(a.family, a.bytes, a.bits))
            }
            // network_show: the whole address, always with /bits.
            add("text", [t], "text") { args in
                let a = argument(args[0])
                return text(netNtop(a.family, a.bytes, a.maxbits) + "/\(a.bits)")
            }
            add("set_masklen", [t, "i32"], t) { args in
                var a = argument(args[0])
                var bits = Int(integer(args[1]))
                if bits == -1 { bits = a.maxbits }
                if bits < 0 || bits > a.maxbits { throw JedError("22023", "invalid mask length: \(bits)") }
                if isCidr { return cidr.value(body: setMasklen(a, bits).body) }
                a.bits = bits
                return inet.value(body: a.body)
            }
        }
        add("broadcast", ["inet"], "inet") { args in
            var a = argument(args[0])
            var bits = a.bits
            for k in 0..<a.size {
                var mask: UInt8
                if bits >= 8 { mask = 0; bits -= 8 }
                else if bits == 0 { mask = 0xff }
                else { mask = 0xff >> UInt8(bits); bits = 0 }
                a.ip[k] |= mask
            }
            return inet.value(body: a.body)
        }
        add("family", ["inet"], "i32") { args in .integer(argument(args[0]).family == familyV4 ? 4 : 6) }
        add("host", ["inet"], "text") { args in
            let a = argument(args[0])
            return text(netNtop(a.family, a.bytes, a.maxbits))
        }
        add("hostmask", ["inet"], "inet") { args in
            let a = argument(args[0])
            var d = Address(); d.family = a.family
            var bits = a.maxbits - a.bits, k = a.size - 1
            while bits > 0 {
                if bits >= 8 { d.ip[k] = 0xff; bits -= 8 } else { d.ip[k] = 0xff >> UInt8(8 - bits); bits = 0 }
                k -= 1
            }
            d.bits = a.maxbits
            return inet.value(body: d.body)
        }
        add("netmask", ["inet"], "inet") { args in
            let a = argument(args[0])
            var d = Address(); d.family = a.family
            var bits = a.bits, k = 0
            while bits > 0 {
                if bits >= 8 { d.ip[k] = 0xff; bits -= 8 } else { d.ip[k] = UInt8(truncatingIfNeeded: 0xff << (8 - bits)); bits = 0 }
                k += 1
            }
            d.bits = a.maxbits
            return inet.value(body: d.body)
        }
        add("masklen", ["inet"], "i32") { args in .integer(Int64(argument(args[0]).bits)) }
        add("network", ["inet"], "cidr") { args in
            let a = argument(args[0])
            return cidr.value(body: setMasklen(a, a.bits).body)
        }
        add("inet_merge", ["inet", "inet"], "cidr") { args in
            let a = argument(args[0]), b = argument(args[1])
            guard a.family == b.family else { throw JedError("22023", "cannot merge addresses from different families") }
            return cidr.value(body: setMasklen(a, bitncommon(a.bytes, b.bytes, min(a.bits, b.bits))).body)
        }
        add("inet_same_family", ["inet", "inet"], "bool") { args in .boolean(argument(args[0]).family == argument(args[1]).family) }
        // The cast functions: cidr(inet) is inet_to_cidr; inet(cidr) relabels.
        add("cidr", ["inet"], "cidr") { args in
            let a = argument(args[0])
            return cidr.value(body: setMasklen(a, a.bits).body)
        }
        add("inet", ["cidr"], "inet") { args in inet.value(body: args[0].hostBody ?? []) }
        for l in ["inet", "cidr"] {
            for r in ["inet", "cidr"] {
                add("network_sub", [l, r], "bool", predicate { a, b in a.bits > b.bits && bitncmp(a.bytes, b.bytes, b.bits) == 0 })
                add("network_subeq", [l, r], "bool", predicate { a, b in a.bits >= b.bits && bitncmp(a.bytes, b.bytes, b.bits) == 0 })
                add("network_sup", [l, r], "bool", predicate { a, b in a.bits < b.bits && bitncmp(a.bytes, b.bytes, a.bits) == 0 })
                add("network_supeq", [l, r], "bool", predicate { a, b in a.bits <= b.bits && bitncmp(a.bytes, b.bytes, a.bits) == 0 })
                add("network_overlap", [l, r], "bool", predicate { a, b in bitncmp(a.bytes, b.bytes, min(a.bits, b.bits)) == 0 })
            }
        }
        add("inetpl", ["inet", "i64"], "inet") { args in try inetpl(argument(args[0]), integer(args[1]), inet) }
        add("int8pl_inet", ["i64", "inet"], "inet") { args in try inetpl(argument(args[1]), integer(args[0]), inet) }
        // PostgreSQL negates in two's complement: -minimum is minimum.
        add("inetmi_int8", ["inet", "i64"], "inet") { args in try inetpl(argument(args[0]), 0 &- integer(args[1]), inet) }
        add("inetmi", ["inet", "inet"], "i64") { args in try inetmi(argument(args[0]), argument(args[1])) }
        return fs
    }

    /// A family-checked binary predicate: different families are never related.
    static func predicate(_ f: @escaping @Sendable (Address, Address) -> Bool) -> HostFunction.Kernel {
        { args in
            let a = argument(args[0]), b = argument(args[1])
            return .boolean(a.family == b.family && f(a, b))
        }
    }

    /// internal_inetpl: the address plus addend, keeping the mask length.
    static func inetpl(_ a: Address, _ value: Int64, _ inet: HostTypeReference) throws -> SQLValue {
        var d = a, addend = value, carry = 0
        var k = a.size - 1
        while k >= 0 {
            carry = Int(a.ip[k]) + Int(addend & 0xff) + carry
            d.ip[k] = UInt8(truncatingIfNeeded: carry)
            carry >>= 8
            addend &= ~0xff
            addend /= 0x100
            k -= 1
        }
        guard (addend == 0 && carry == 0) || (addend == -1 && carry == 1) else { throw outOfRange() }
        return inet.value(body: d.body)
    }

    /// network.c's inetmi: the difference of two addresses as an i64.
    static func inetmi(_ a: Address, _ b: Address) throws -> SQLValue {
        guard a.family == b.family else { throw JedError("22023", "cannot subtract inet values of different sizes") }
        var res: Int64 = 0, carry = 1, byteN = 0
        var k = a.size - 1
        while k >= 0 {
            carry = Int(a.ip[k]) + (~Int(b.ip[k]) & 0xff) + carry
            let lobyte = carry & 0xff
            if byteN < 8 { res |= Int64(lobyte) << (byteN * 8) }
            else if (res < 0 && lobyte != 0xff) || (res >= 0 && lobyte != 0) { throw outOfRange() }
            carry >>= 8
            byteN += 1
            k -= 1
        }
        if carry == 0 && byteN < 8 { res |= Int64(-1) << (byteN * 8) }
        return .integer(res)
    }

    // ---- GiST opclass ------------------------------------------------------------------------
    // A bound is `family ‖ bits ‖ prefix`: the leading bits shared by every
    // network under it, its bytes masked past bits. Family 0 covers both.

    static func leafKey(_ body: [UInt8]) -> [UInt8] {
        guard let a = decode(body) else { return [0, 0] }
        return boundOf(a.family, a.bits, a.bytes)
    }
    static func boundOf(_ family: UInt8, _ bits: Int, _ ip: [UInt8]) -> [UInt8] {
        let n = (bits + 7) / 8
        return [family, UInt8(bits)] + maskBytes(Array(ip[0..<n]), bits)
    }
    static func union(_ x: [UInt8], _ y: [UInt8]) -> [UInt8] {
        guard x.count >= 2, y.count >= 2, x[0] != 0, y[0] != 0, x[0] == y[0] else { return [0, 0] }
        var n = min(Int(x[1]), Int(y[1]))
        n = bitncommon(padded(Array(x[2...]), n), padded(Array(y[2...]), n), n)
        return boundOf(x[0], n, padded(Array(x[2...]), n))
    }
    static func padded(_ p: [UInt8], _ bits: Int) -> [UInt8] {
        let need = (bits + 7) / 8
        if p.count >= need { return p }
        return p + [UInt8](repeating: 0, count: need - p.count)
    }
    static func consistent(_ bound: [UInt8], _ symbol: String, _ query: SQLValue) -> Bool {
        guard bound.count >= 2, bound[0] != 0 else { return true }
        guard let q = decode(query.hostBody ?? []) else { return true }
        if bound[0] != q.family { return false }
        let n = min(Int(bound[1]), q.bits)
        return bitncmp(padded(Array(bound[2...]), n), q.bytes, n) == 0
    }
}
