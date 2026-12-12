/// Schema facts used only by the packed table leaf. Index keys never elide
/// columns or use a fixed stride; scalar codecs keep their independent forms.
internal struct LeafLayout: Sendable, Equatable {
    var fixedKeyLength: Int? = nil
    var keyOffsets: [Int: Int] = [:]
    static let index = LeafLayout()
    static func table(types: [TypeDescriptor], primaryKey: [Int]) -> LeafLayout {
        var result = LeafLayout()
        if primaryKey.isEmpty { result.fixedKeyLength = 8; return result }
        var offset = 0
        for column in primaryKey {
            guard types.indices.contains(column) else { return result }
            switch types[column].type {
            case .scalar(.i16), .scalar(.i32), .scalar(.i64), .scalar(.date),
                 .scalar(.timestamp), .scalar(.timestamptz), .scalar(.time), .scalar(.boolean), .scalar(.uuid):
                result.keyOffsets[column] = offset
                offset += ValueCodec.fixedWidth(types[column].type)!
            case .host(let host) where host.layoutClass.fixedKeyWidth && host.layoutClass.lane != .scalar:
                result.keyOffsets[column] = offset
                offset += ValueCodec.fixedWidth(types[column].type)!
            default: break
            }
            if result.keyOffsets[column] == nil { break }
        }
        var width = 0
        for column in primaryKey {
            guard let size = ValueCodec.fixedWidth(types[column].type) else { return result }
            // Interval's order key is an i128, like its stored body size.
            width += size
        }
        if width <= 65535 { result.fixedKeyLength = width }
        return result
    }
}

internal enum LeafValue {
    private static func decimalCarrier(_ type: TypeDescriptor) -> TypeDescriptor? {
        guard case .host(let host) = type.type, host.decimalIO,
              let typmod = type.hostTypmod, let modifier = HostTypeReference.decimalModifier(typmod) else { return nil }
        var carrier = TypeDescriptor(.scalar(.decimal))
        carrier.decimal = modifier
        return carrier
    }
    static func width(_ type: TypeDescriptor) -> Int? {
        if let carrier = decimalCarrier(type) { return width(carrier) }
        if type.type == .scalar(.decimal), let mod = type.decimal, mod.precision <= 38 {
            return mod.precision <= 4 ? 2 : mod.precision <= 9 ? 4 : mod.precision <= 18 ? 8 : 16
        }
        return ValueCodec.fixedWidth(type.type)
    }
    static func bare(_ type: SQLType) -> Bool {
        if case .host(let host) = type { return host.layoutClass == .varbytes }
        return type == .scalar(.text) || type == .scalar(.bytea) || type == .scalar(.json) || type == .scalar(.jsonpath) || type == .scalar(.bpchar)
    }
    static func integer(_ type: TypeDescriptor) -> Bool {
        switch type.type {
        case .scalar(.i16), .scalar(.i32), .scalar(.i64), .scalar(.date), .scalar(.timestamp), .scalar(.timestamptz), .scalar(.time): true
        case .scalar(.decimal): width(type).map { $0 <= 8 } ?? false
        // bytes(2/4/8) takes kinds 1 and 6 over the integer its body would
        // encode (format.md v68 notes).
        case .host(let host): host.layoutClass.lane == .integer || (host.decimalIO && width(type).map { $0 <= 8 } == true) || [.bytes(2), .bytes(4), .bytes(8)].contains(host.layoutClass)
        default: false
        }
    }
    /// The slot's unscaled integer `value × 10^s` (decimal.md §6a, v61).
    private static func unscaled(_ value: SQLDecimal, scale: Int) -> (negative: Bool, magnitude: String) {
        if scale >= 0 {
            let scaled = value.rescaled(to: scale, round: true)
            return (scaled.negative && !scaled.isZero, scaled.magnitude.description)
        }
        let whole = value.rescaled(to: scale, round: true).rescaled(to: 0, round: false)
        let digits = whole.magnitude.description
        let cut = -scale
        let kept = digits.count > cut ? String(digits.dropLast(cut)) : "0"
        return (whole.negative && kept != "0", kept)
    }
    static func encode(_ value: SQLValue, type: TypeDescriptor) throws -> [UInt8] {
        if let carrier = decimalCarrier(type), case .host(let host) = value { return try encode(host.carrier, type: carrier) }
        if type.type == .scalar(.decimal), let width = width(type), let mod = type.decimal {
            guard case .decimal(let value) = value else { throw JedError("42804", "expected decimal slot") }
            let (negative, digits) = unscaled(value, scale: mod.scale)
            if width == 16 {
                guard let magnitude = UInt128(digits), magnitude <= UInt128(Int128.max) else { throw JedError("22003", "decimal slot overflow") }
                let integer = negative ? -Int128(magnitude) : Int128(magnitude)
                let bits = UInt128(bitPattern: integer) ^ (UInt128(1) << 127)
                return (0..<16).map { UInt8(truncatingIfNeeded: bits >> ((15 - $0) * 8)) }
            }
            guard let magnitude = UInt64(digits), magnitude <= UInt64(Int64.max) else {
                throw JedError("22003", "decimal slot overflow")
            }
            let integer = negative ? -Int64(magnitude) : Int64(magnitude)
            let scalar: ScalarType = width == 2 ? .i16 : width == 4 ? .i32 : .i64
            return try ValueCodec.encodeBody(.integer(integer), type: TypeDescriptor(.scalar(scalar)))
        }
        return try ValueCodec.encodeRawBody(value, type: type)
    }
    private static func decimal(negative: Bool, magnitude: String, scale: Int) -> SQLValue {
        let digits = scale < 0 && magnitude != "0" ? magnitude + String(repeating: "0", count: -scale) : magnitude
        let big = BigMagnitude(decimalDigits: Array(digits.utf8)[...])
        return .decimal(SQLDecimal(negative: negative && !big.isZero, magnitude: big, scale: max(scale, 0)))
    }
    static func decode(_ bytes: ArraySlice<UInt8>, type: TypeDescriptor) throws -> SQLValue {
        if let carrier = decimalCarrier(type), case .host(let host) = type.type {
            return try host.wrap(carrier: decode(bytes, type: carrier))
        }
        if type.type == .scalar(.decimal), let width = width(type), let mod = type.decimal {
            if width == 16 {
                guard bytes.count == 16 else { throw JedError.corruption("invalid decimal slot") }
                let bits = bytes.reduce(UInt128(0)) { $0 << 8 | UInt128($1) } ^ (UInt128(1) << 127)
                let integer = Int128(bitPattern: bits)
                return decimal(negative: integer < 0, magnitude: integer.magnitude.description, scale: mod.scale)
            }
            let scalar: ScalarType = width == 2 ? .i16 : width == 4 ? .i32 : .i64
            guard case .integer(let integer) = try ValueCodec.decodeBody(bytes, type: TypeDescriptor(.scalar(scalar))) else {
                throw JedError.corruption("invalid decimal slot")
            }
            return decimal(negative: integer < 0, magnitude: integer.magnitude.description, scale: mod.scale)
        }
        return try ValueCodec.decodeBody(bytes, type: type)
    }
}
