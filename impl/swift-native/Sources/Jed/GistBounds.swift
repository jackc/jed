/// GiST bounds are typed tuples. Range components use the lossless value codec;
/// scalar components use fixed-width ordered keys and need no collation context.
internal enum GistBound: Sendable {
    case range(SQLRange)
    case scalar(min: [UInt8], max: [UInt8])
    /// A host opclass's bound: its routines' bytes (host-types.md §7.1).
    case host([UInt8])
}

internal enum GistStrategy: Sendable, Equatable { case overlaps, contains, equal, host(String) }
internal enum GistQuery: Sendable { case range(SQLRange), scalar([UInt8]), host(SQLValue), test(HostGistOpclass.Predicate.Test?) }

internal struct GistOpclass: Sendable {
    let type: TypeDescriptor
    let scalarWidth: Int?
    /// A host type's registered opclass (host-types.md §7).
    var host: HostGistOpclass?
    var isRange: Bool { scalarWidth == nil && host == nil }
    var isHost: Bool { host != nil }
    static let maximumHostBound = 1024

    init(type: TypeDescriptor, name: SQLText? = nil) throws {
        self.type = type
        if case .host(let reference) = type.type {
            if let gist = reference.gistClass(name) { host = gist; scalarWidth = nil; return }
            if name != nil { throw JedError("42704", "no such GiST operator class") }
            // A class type takes the scalar `=` opclass of its class (host-types.md §4).
            switch reference.useClass(typmod: type.hostTypmod) {
            case .int16: scalarWidth = 2
            case .int32, .float32: scalarWidth = 4
            case .int64, .float64: scalarWidth = 8
            case .interval: scalarWidth = 16
            case .decimal, .jsonb: throw JedError("0A000", "GiST operator class is not supported for this layout")
            case .bool: scalarWidth = 1
            case .bytes(let n): scalarWidth = n
            case .varbytes: throw JedError("42704", "type \(reference.name) has no default GiST operator class")
            }
            return
        }
        switch type.type {
        case .range(let element): _ = try ValueCodec.rangeElement(element); scalarWidth = nil
        case .scalar(.i16): scalarWidth = 2
        case .scalar(.i32), .scalar(.date), .scalar(.f32): scalarWidth = 4
        case .scalar(.i64), .scalar(.timestamp), .scalar(.timestamptz), .scalar(.time), .scalar(.f64): scalarWidth = 8
        case .scalar(.boolean): scalarWidth = 1
        // The interval key is its 128-bit span (encoding.md §2.10).
        case .scalar(.uuid), .scalar(.interval): scalarWidth = 16
        case .scalar(.text), .scalar(.bpchar), .scalar(.bytea), .scalar(.decimal):
            throw JedError("0A000", "GiST operator class is not supported yet for \(type.type.name)")
        default: throw JedError("42704", "type \(type.type.name) has no default GiST operator class")
        }
    }

    func leafBound(_ value: SQLValue) throws -> GistBound? {
        if value.isNull { return nil }
        if let host {
            guard case .host(let hosted) = value else { throw JedError("42804", "GiST host value has wrong type") }
            let body: [UInt8]
            if case .bytes(let raw) = hosted.payload { body = raw }
            else { body = try KeyEncoding.encode(value, type: type) }
            let key = host.leafKey?(body) ?? body
            guard key.count <= Self.maximumHostBound else {
                throw JedError("54000", "index row size \(key.count) exceeds maximum \(Self.maximumHostBound) for index")
            }
            return .host(key)
        }
        if isRange {
            guard case .range(let range) = value else { throw JedError("42804", "GiST range value has wrong type") }
            _ = try ValueCodec.encodeBody(value, type: type)
            return .range(range)
        }
        let key = try KeyEncoding.encode(value, type: type)
        return .scalar(min: key, max: key)
    }

    func query(_ value: SQLValue) throws -> GistQuery? {
        if host != nil { return value.isNull ? nil : .host(value) }
        var value = value
        switch (type.type, value) {
        case (.scalar(.f32), .f64(let bits)):
            let number = Double(bitPattern: bits), narrow = Float(number)
            guard number.isNaN || Double(narrow) == number else { return nil }
            value = .f32(narrow.bitPattern)
        case (.scalar(.f64), .f32(let bits)): value = .f64(Double(Float(bitPattern: bits)).bitPattern)
        default: break
        }
        // A probe its use's class cannot hold matches nothing (layout-classes.md §13.7 7i item 6).
        guard case .probe = IntervalPlan.useProbe(value, operation: "=", type: type) else { return nil }
        guard let bound = try leafBound(value) else { return nil }
        switch bound {
        case .range(let range): return .range(range)
        case .scalar(let key, _): return .scalar(key)
        case .host: return nil
        }
    }

    private func validateKey(_ key: [UInt8]) throws {
        guard key.count == scalarWidth,
              !isBoolean || key[0] <= 1 else {
            throw JedError.corruption("invalid GiST scalar key")
        }
    }

    private var isBoolean: Bool {
        if type.type == .scalar(.boolean) { return true }
        if case .host(let reference) = type.type, reference.useClass(typmod: type.hostTypmod) == .bool { return true }
        return false
    }

    func validate(_ bound: GistBound, leaf: Bool = false) throws {
        switch bound {
        case .host(let bytes):
            guard host != nil, bytes.count <= Self.maximumHostBound else { throw JedError.corruption("invalid GiST host bound") }
        case .range(let range):
            guard case .range(let element) = type.type else { throw JedError.corruption("GiST bound kind mismatch") }
            try ValueCodec.validateRange(range, element: TypeDescriptor(element), stored: true)
        case .scalar(let min, let max):
            try validateKey(min); try validateKey(max)
            guard !max.lexicographicallyPrecedes(min), !leaf || min == max else {
                throw JedError.corruption("invalid GiST scalar bounds")
            }
        }
    }

    func encode(_ bound: GistBound) throws -> [UInt8] {
        try validate(bound)
        switch bound {
        case .range(let range): return try ValueCodec.encodeBody(.range(range), type: type)
        case .host(let bytes):
            var writer = ByteWriter()
            writer.u16(UInt16(bytes.count)); writer.append(bytes)
            return writer.bytes
        case .scalar(let min, let max):
            var writer = ByteWriter()
            writer.u16(UInt16(min.count)); writer.append(min)
            writer.u16(UInt16(max.count)); writer.append(max)
            return writer.bytes
        }
    }

    func decode(_ reader: inout ByteReader, leaf: Bool) throws -> GistBound {
        let result: GistBound
        if host != nil {
            let size = Int(try reader.u16())
            result = .host(Array(try reader.take(size)))
        } else if isRange {
            guard case .range(let range) = try ValueCodec.readBody(&reader, type: type) else {
                throw JedError.corruption("invalid GiST range body")
            }
            result = .range(range)
        } else {
            let minSize = Int(try reader.u16())
            let min = Array(try reader.take(minSize))
            let maxSize = Int(try reader.u16())
            let max = Array(try reader.take(maxSize))
            result = .scalar(min: min, max: max)
        }
        try validate(result, leaf: leaf)
        return result
    }

    static func bytesCompare(_ a: [UInt8], _ b: [UInt8]) -> Int {
        a == b ? 0 : a.lexicographicallyPrecedes(b) ? -1 : 1
    }

    func compare(_ a: GistBound, _ b: GistBound) throws -> Int {
        switch (a, b) {
        case (.range(let a), .range(let b)):
            return try ValueComparison.total(.range(a), .range(b), type: type)
        case (.scalar(let amin, let amax), .scalar(let bmin, let bmax)):
            let min = Self.bytesCompare(amin, bmin)
            return min == 0 ? Self.bytesCompare(amax, bmax) : min
        case (.host(let a), .host(let b)): return Self.bytesCompare(a, b)
        default: throw JedError.corruption("GiST bound kind mismatch")
        }
    }

    private func boundCompare(_ a: SQLRange, _ b: SQLRange, lower: Bool) throws -> Int {
        guard case .range(let element) = type.type else { throw JedError.corruption("GiST bound kind mismatch") }
        return try ValueComparison.bound(lower ? a.lower : a.upper,
            inclusive: lower ? a.lowerInclusive : a.upperInclusive,
            lower ? b.lower : b.upper, inclusive: lower ? b.lowerInclusive : b.upperInclusive,
            lower: lower, type: TypeDescriptor(element))
    }

    func union(_ a: GistBound, _ b: GistBound) throws -> GistBound {
        switch (a, b) {
        case (.range(let a), .range(let b)):
            if a.isEmpty { return .range(b) }; if b.isEmpty { return .range(a) }
            // Equal endpoints retain the right operand's representation. In
            // numrange, equal values may have different display scales, so
            // this choice also fixes the union's value-codec penalty bytes.
            let low = try boundCompare(a, b, lower: true) < 0 ? a : b
            let high = try boundCompare(a, b, lower: false) > 0 ? a : b
            return .range(SQLRange(lower: low.lower, upper: high.upper,
                lowerInclusive: low.lowerInclusive, upperInclusive: high.upperInclusive))
        case (.scalar(let amin, let amax), .scalar(let bmin, let bmax)):
            return .scalar(min: amin.lexicographicallyPrecedes(bmin) ? amin : bmin,
                           max: amax.lexicographicallyPrecedes(bmax) ? bmax : amax)
        case (.host(let a), .host(let b)):
            guard let host else { throw JedError.corruption("GiST bound kind mismatch") }
            // An empty bound (an interior written while the type was
            // unavailable) covers everything (host-types.md §9).
            if a.isEmpty || b.isEmpty { return .host([]) }
            return .host(host.union(a, b))
        default: throw JedError.corruption("GiST bound kind mismatch")
        }
    }

    private func overlaps(_ a: SQLRange, _ b: SQLRange) throws -> Bool {
        if a.isEmpty || b.isEmpty { return false }
        guard case .range(let element) = type.type else { throw JedError.corruption("GiST bound kind mismatch") }
        for (upper, upperInclusive, lower, lowerInclusive) in [
            (a.upper, a.upperInclusive, b.lower, b.lowerInclusive),
            (b.upper, b.upperInclusive, a.lower, a.lowerInclusive)
        ] {
            if let upper, let lower {
                let order = try ValueComparison.total(upper, lower, type: TypeDescriptor(element))
                if order < 0 || (order == 0 && !(upperInclusive && lowerInclusive)) { return false }
            }
        }
        return true
    }

    func matches(_ bound: GistBound, query: GistQuery, strategy: GistStrategy, leaf: Bool) throws -> Bool {
        switch (bound, query, strategy) {
        case (.range(let bound), .range(let query), .overlaps): return try overlaps(bound, query)
        case (.range(let bound), .range(let query), .contains):
            if !leaf { return try overlaps(bound, query) }
            if query.isEmpty { return true }; if bound.isEmpty { return false }
            return try boundCompare(bound, query, lower: true) <= 0 && boundCompare(bound, query, lower: false) >= 0
        case (.host(let bound), .test(let test), .host):
            if bound.isEmpty && !leaf { return true }
            return test?(bound) ?? true
        case (.host(let bound), .host(let query), .host(let symbol)):
            guard let host else { throw JedError.corruption("GiST bound kind mismatch") }
            if bound.isEmpty && !leaf { return true }
            return host.consistent(bound, symbol, query)
        case (.scalar(let min, let max), .scalar(let key), .equal):
            try validateKey(key)
            return leaf ? min == key : !key.lexicographicallyPrecedes(min) && !max.lexicographicallyPrecedes(key)
        default: throw JedError("0A000", "GiST strategy does not match its operator class")
        }
    }
}

internal enum GistTuple {
    static func validateCount(_ count: Int, _ ops: [GistOpclass]) throws {
        guard !ops.isEmpty, count == ops.count else { throw JedError.corruption("GiST tuple width mismatch") }
    }
    static func encode(_ bound: [GistBound], ops: [GistOpclass]) throws -> [UInt8] {
        try validateCount(bound.count, ops)
        var bytes: [UInt8] = []
        for (op, value) in zip(ops, bound) { bytes += try op.encode(value) }
        return bytes
    }
    static func decode(_ reader: inout ByteReader, ops: [GistOpclass], leaf: Bool) throws -> [GistBound] {
        try validateCount(ops.count, ops)
        return try ops.map { try $0.decode(&reader, leaf: leaf) }
    }
    static func compare(_ a: [GistBound], _ b: [GistBound], ops: [GistOpclass]) throws -> Int {
        try validateCount(a.count, ops); try validateCount(b.count, ops)
        for index in ops.indices {
            let order = try ops[index].compare(a[index], b[index])
            if order != 0 { return order }
        }
        return 0
    }
    static func union(_ a: [GistBound], _ b: [GistBound], ops: [GistOpclass]) throws -> [GistBound] {
        try validateCount(a.count, ops); try validateCount(b.count, ops)
        return try ops.indices.map { try ops[$0].union(a[$0], b[$0]) }
    }
}
