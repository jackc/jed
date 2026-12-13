/// A type input may consult the session. Only an actual read marks a literal
/// STABLE, so a fixed-offset literal can still occur in a stored expression.
public final class HostInputContext {
    private var scalar: ScalarCasts.Context?
    internal init(_ scalar: ScalarCasts.Context) { self.scalar = scalar }
    internal func end() { scalar = nil }
    private func read() throws -> ScalarCasts.Context {
        guard let scalar else { throw JedError("55000", "type input has ended") }
        scalar.sessionDependency?()
        return scalar
    }
    public func timeZoneOffset(at micros: Int64) throws -> Int32 {
        let scalar = try read()
        try Temporal.chargeZone(scalar.meter)
        return scalar.timezone.offset(at: micros).seconds
    }
    public func transactionTime() throws -> Int64 {
        let scalar = try read()
        if let micros = scalar.statementMicros { return micros }
        guard let clock = scalar.statementClock else { throw JedError("0A000", "transaction clock unavailable") }
        return try clock()
    }
    public func collation() throws -> String {
        _ = try read()
        return "C"
    }
}

extension TypeDescriptor {
    var readsHostTypmod: Bool {
        var base = type
        while case .array(let element) = base { base = element }
        if case .host(let host) = base { return host.typmod?.valueInput != nil }
        return false
    }
}

extension SQLHostValue {
    func render(context: ScalarCasts.Context) throws -> SQLText {
        if type.codec == .timestamptz, let integer {
            return try Temporal.render(.timestamptz(integer), timezone: context.timezone, meter: context.meter)
        }
        return try SQLText(text)
    }
}

extension HostType {
    public static var engineCodecs: [String] { GeneratedSpec.hostCodecs.keys.sorted() }

    /// Host values use their layout's payload even when the selected codec
    /// has a distinct SQL representation (e.g. date's days in an int32).
    public static func codec(name: String, componentID: String, codec: String) throws -> Self {
        guard let nameOfType = GeneratedSpec.hostCodecs[codec],
              let scalar = TypeRules.scalar(named: try SQLText(nameOfType)) else {
            throw JedError("22023", "unknown host codec \(codec)")
        }
        let (code, width) = LayoutClass.of(scalar)
        guard let layout = HostLayoutClass.decode(code: code, width: width) else { throw JedError("22023", "invalid codec layout") }
        let read: @Sendable (String) throws -> SQLValue = { try ScalarCasts.input(SQLText($0), to: TypeDescriptor(.scalar(scalar))) }
        let output: @Sendable (SQLValue) -> String = { (try? ScalarCasts.render($0).description) ?? "" }
        var result: Self
        let invalid = JedError("22000", "codec returned a value outside its layout")
        switch layout.lane {
        case .integer:
            result = .integer(name: name, componentID: componentID, layoutClass: layout, input: {
                switch try read($0) {
                case .integer(let n), .timestamp(let n), .timestamptz(let n), .time(let n): return n
                case .date(let n): return Int64(n)
                default: throw invalid
                }
            }, output: {
                switch scalar {
                case .timestamp: output(.timestamp($0))
                case .timestamptz: output(.timestamptz($0))
                case .time: output(.time($0))
                case .date: output(.date(Int32(clamping: $0)))
                default: output(.integer($0))
                }
            })
        case .boolean:
            result = .boolean(name: name, componentID: componentID, input: {
                guard case .boolean(let b) = try read($0) else { throw invalid }
                return b
            }, output: { output(.boolean($0)) })
        case .bytes:
            if let width {
                result = .bytes(name: name, componentID: componentID, width: Int(width), input: {
                    guard case .uuid(let uuid) = try read($0) else { throw invalid }
                    return uuid.bytes
                }, output: { bytes in (try? output(.uuid(SQLUUID(bytes: bytes)))) ?? "" })
            } else {
                result = Self(name: name, componentID: componentID, input: {
                    guard case .bytea(let bytes) = try read($0) else { throw invalid }
                    return bytes
                }, output: { output(.bytea($0)) })
            }
        case .scalar:
            result = .scalar(name: name, componentID: componentID, layoutClass: layout, input: read, output: output)
        }
        result.codec = scalar
        result.timeIO = scalar == .time
        result.decimalIO = scalar == .decimal
        let precision: @Sendable ([Int64]) throws -> Int32 = {
            guard $0.count == 1 else { throw JedError("42601", "invalid time type modifier") }
            guard (0...6).contains($0[0]) else { throw JedError("22023", "precision must be between 0 and 6") }
            return Int32($0[0])
        }
        let display: @Sendable (Int32) -> String = { "(\($0))" }
        switch scalar {
        case .timestamp, .timestamptz, .time:
            result.typmod = HostTypmod(input: precision, output: display, apply: .integer({ value, p, _ in
                guard (0...6).contains(p) else { throw JedError("22023", "invalid precision") }
                if scalar == .time { return Temporal.roundedTime(value, precision: UInt8(p)) }
                return try Temporal.roundedTimestamp(value, precision: UInt8(p))
            }))
        case .interval:
            result.typmod = HostTypmod(input: precision, output: display, apply: .scalar({ value, p, _ in
                guard case .interval(let interval) = value, (0...6).contains(p) else { throw JedError("22023", "invalid interval modifier") }
                return .interval(try IntervalParser.adjust(interval, typmod: TemporalTypmod(precision: UInt8(p))))
            }))
        case .decimal:
            result.typmod = HostTypmod(input: { values in
                guard values.count == 1 || values.count == 2 else { throw JedError("42601", "invalid decimal type modifier") }
                let mod = try DecimalTypmod(precision: Int(values[0]), scale: values.count == 2 ? Int(values[1]) : 0)
                return Int32(mod.precision << 16) | Int32(UInt16(truncatingIfNeeded: mod.scale))
            }, output: { "(\($0 >> 16),\(Int16(truncatingIfNeeded: $0)))" }, apply: .scalar({ value, packed, _ in
                guard case .decimal(let number) = value, let modifier = HostTypeReference.decimalModifier(packed) else {
                    throw JedError("22023", "invalid decimal type modifier")
                }
                return .decimal(try number.coerced(precision: modifier.precision, scale: modifier.scale))
            }))
        default: break
        }
        return result
    }
}
