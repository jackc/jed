/// Lane kernels (extensibility.md §4.2.1 "Lane kernels", layout-classes.md
/// §7.4): a host function or aggregate step that takes each argument as a run
/// of `n ≥ 1` values of its layout class, unboxed, and writes each row's result
/// into an output lane of the result's class.

/// One argument's run of values in its class's lane form.
public enum HostLane: Sendable {
    case bool([Bool])
    case int16([Int16])
    case int32([Int32])
    case int64([Int64])
    case float32([Float])
    case float64([Double])
    /// `bytes(n)`: `n × stride` bytes, row `i` at `i × stride`.
    case fixed(bytes: [UInt8], stride: Int)
    /// `varbytes`: row `i` is `blob[ends[i-1] ..< ends[i]]`, `ends[-1]` read as 0.
    case variable(blob: [UInt8], ends: [UInt32])

    public var count: Int {
        switch self {
        case .bool(let v): v.count
        case .int16(let v): v.count
        case .int32(let v): v.count
        case .int64(let v): v.count
        case .float32(let v): v.count
        case .float64(let v): v.count
        case .fixed(let bytes, let stride): stride == 0 ? 0 : bytes.count / stride
        case .variable(_, let ends): ends.count
        }
    }
}

/// The output lane a kernel fills, with room for `n` rows.
public struct HostLaneOutput: Sendable {
    public var bool: [Bool] = []
    public var int16: [Int16] = []
    public var int32: [Int32] = []
    public var int64: [Int64] = []
    public var float32: [Float] = []
    public var float64: [Double] = []
    public var bytes: [UInt8] = []
    public var stride = 0
    public var variable: [[UInt8]] = []
}

/// A lane kernel's failure at row `row` of its run.
public struct HostLaneError: Error, Sendable {
    public let row: Int
    public let error: any Error
    public init(row: Int, error: any Error) { self.row = row; self.error = error }
}

/// A slot's lane form (the class of its declared type).
internal enum HostLaneForm: Equatable {
    case bool, int16, int32, int64, float32, float64, fixed(Int), variable

    init?(_ type: SQLType) {
        switch type {
        case .host(let reference):
            switch reference.layoutClass {
            case .bool: self = .bool
            case .int16: self = .int16
            case .int32: self = .int32
            case .int64: self = .int64
            case .bytes(let n): self = .fixed(n)
            case .varbytes: self = .variable
            case .float32: self = .float32
            case .float64: self = .float64
            case .decimal, .jsonb, .interval: return nil
            }
        case .scalar(let scalar):
            switch scalar {
            case .boolean: self = .bool
            case .i16: self = .int16
            case .i32, .date: self = .int32
            case .i64, .timestamp, .timestamptz, .time: self = .int64
            case .f32: self = .float32
            case .f64: self = .float64
            case .uuid: self = .fixed(16)
            case .text, .bpchar, .bytea, .json, .jsonpath: self = .variable
            default: return nil
            }
        default: return nil
        }
    }

    /// The lane of `values` (none NULL) of a slot of this form.
    func lane(_ values: [SQLValue]) throws -> HostLane {
        func integer(_ value: SQLValue) throws -> Int64 {
            switch value {
            case .integer(let n), .timestamp(let n), .timestamptz(let n), .time(let n): return n
            case .date(let d): return Int64(d)
            case .host(let host): if let n = host.integer { return n }
            default: break
            }
            throw JedError("22000", "lane argument is not an integer")
        }
        func carrier(_ value: SQLValue) -> SQLValue {
            if case .host(let host) = value { return host.carrier }
            return value
        }
        func body(_ value: SQLValue) throws -> [UInt8] {
            switch value {
            case .text(let t), .bpchar(let t), .json(let t), .jsonpath(let t): return t.utf8
            case .bytea(let b): return b
            case .uuid(let u): return u.bytes
            case .host(let host): if let b = host.body { return b }
            default: break
            }
            throw JedError("22000", "lane argument is not a byte string")
        }
        switch self {
        case .bool:
            return .bool(try values.map {
                switch $0 {
                case .boolean(let b): return b
                case .host(let host): if let b = host.boolean { return b }
                default: break
                }
                throw JedError("22000", "lane argument is not a boolean")
            })
        case .int16: return .int16(try values.map { Int16(truncatingIfNeeded: try integer($0)) })
        case .int32: return .int32(try values.map { Int32(truncatingIfNeeded: try integer($0)) })
        case .int64: return .int64(try values.map(integer))
        case .float32: return .float32(try values.map { guard case .f32(let bits) = carrier($0) else { throw JedError("22000", "lane argument is not f32") }; return Float(bitPattern: bits) })
        case .float64: return .float64(try values.map { guard case .f64(let bits) = carrier($0) else { throw JedError("22000", "lane argument is not f64") }; return Double(bitPattern: bits) })
        case .fixed(let stride):
            var bytes: [UInt8] = []; bytes.reserveCapacity(stride * values.count)
            for value in values { bytes += try body(value) }
            return .fixed(bytes: bytes, stride: stride)
        case .variable:
            var blob: [UInt8] = [], ends: [UInt32] = []
            for value in values { blob += try body(value); ends.append(UInt32(blob.count)) }
            return .variable(blob: blob, ends: ends)
        }
    }

    func output(rows: Int) -> HostLaneOutput {
        var out = HostLaneOutput()
        switch self {
        case .bool: out.bool = Array(repeating: false, count: rows)
        case .int16: out.int16 = Array(repeating: 0, count: rows)
        case .int32: out.int32 = Array(repeating: 0, count: rows)
        case .int64: out.int64 = Array(repeating: 0, count: rows)
        case .float32: out.float32 = Array(repeating: 0, count: rows)
        case .float64: out.float64 = Array(repeating: 0, count: rows)
        case .fixed(let stride): out.bytes = Array(repeating: 0, count: rows * stride); out.stride = stride
        case .variable: out.variable = Array(repeating: [], count: rows)
        }
        return out
    }

    /// Row `row` of the output lane as a value of `type`.
    func value(_ out: HostLaneOutput, row: Int, type: SQLType) throws -> SQLValue {
        func integer(_ n: Int64) throws -> SQLValue {
            switch type {
            case .host(let reference): return .host(SQLHostValue(type: reference, payload: .integer(n)))
            case .scalar(.date): return .date(Int32(truncatingIfNeeded: n))
            case .scalar(.timestamp): return .timestamp(n)
            case .scalar(.timestamptz): return .timestamptz(n)
            case .scalar(.time): return .time(n)
            default: return .integer(n)
            }
        }
        func bytes(_ body: [UInt8]) throws -> SQLValue {
            switch type {
            case .host(let reference): return .host(SQLHostValue(type: reference, payload: .bytes(body)))
            case .scalar(.uuid): return .uuid(try SQLUUID(bytes: body))
            case .scalar(.bytea): return .bytea(body)
            case .scalar(let scalar):
                // A text result is checked as convert_from(…, 'UTF8') checks its input.
                let text = try HostLaneFormUTF8.validated(body)
                switch scalar {
                case .bpchar: return .bpchar(text)
                case .json: return .json(text)
                case .jsonpath: return .jsonpath(text)
                default: return .text(text)
                }
            default: throw JedError("22000", "lane result has no value form")
            }
        }
        switch self {
        case .bool:
            if case .host(let reference) = type { return .host(SQLHostValue(type: reference, payload: .boolean(out.bool[row]))) }
            return .boolean(out.bool[row])
        case .int16: return try integer(Int64(out.int16[row]))
        case .int32: return try integer(Int64(out.int32[row]))
        case .int64: return try integer(out.int64[row])
        case .float32, .float64:
            let value: SQLValue = self == .float32 ? .f32(out.float32[row].bitPattern) : .f64(out.float64[row].bitPattern)
            if case .host(let reference) = type { return try reference.wrap(carrier: value) }
            return value
        case .fixed(let stride): return try bytes(Array(out.bytes[(row * stride) ..< ((row + 1) * stride)]))
        case .variable: return try bytes(out.variable[row])
        }
    }
}

internal enum HostLaneFormUTF8 {
    static func validated(_ bytes: [UInt8]) throws -> SQLText {
        if let nul = bytes.firstIndex(of: 0) {
            throw JedError("22021", "invalid byte sequence for encoding \"UTF8\": 0x\(hex([bytes[nul]]))")
        }
        do { return try SQLText(utf8: bytes) }
        catch {
            // Name the first invalid sequence's bytes, as convert_from does.
            var index = 0
            while index < bytes.count {
                let lead = bytes[index]
                let width = lead < 0x80 ? 1 : lead >= 0xc2 && lead <= 0xdf ? 2 : lead >= 0xe0 && lead <= 0xef ? 3 : lead >= 0xf0 && lead <= 0xf4 ? 4 : 0
                if width == 0 || index + width > bytes.count
                    || (try? SQLText(utf8: Array(bytes[index ..< index + width]))) == nil {
                    let end = min(bytes.count, index + max(width, 1))
                    throw JedError("22021", "invalid byte sequence for encoding \"UTF8\": 0x\(hex(Array(bytes[index ..< end])))")
                }
                index += width
            }
            throw JedError("22021", "invalid byte sequence for encoding \"UTF8\"")
        }
    }
    private static func hex(_ bytes: [UInt8]) -> String {
        let digits = Array("0123456789abcdef")
        return String(bytes.flatMap { [digits[Int($0 >> 4)], digits[Int($0 & 15)]] })
    }
}

/// A host aggregate (extensibility.md §4.2.3): PostgreSQL's CREATE AGGREGATE
/// with a strict transition function, registered in code.
public struct HostAggregate: Sendable {
    public typealias Step = @Sendable (SQLValue, [SQLValue]) throws -> SQLValue
    public typealias LaneStep = @Sendable (SQLValue, [HostLane]) throws -> SQLValue
    public typealias Final = @Sendable (SQLValue) throws -> SQLValue
    public let name: String
    public let argumentNames: [String]
    public let stateName: String
    public let resultName: String
    public let step: Step?
    public let laneStep: LaneStep?
    public var initial: SQLValue?
    public var final: Final?
    public var orderDependent = false
    public var strict = true
    public var keepsInputs = false
    public var moving: HostMovingAggregate?
    public var volatility: HostFunction.Volatility = .immutable
    public var collationFinal: (@Sendable (SQLValue, String) throws -> SQLValue)?
    internal var pendingInitial: SQLText?
    internal var finalExtra = false
    public var directCount: Int?
    public var orderedFinal: (@Sendable (SQLValue, [SQLValue]) throws -> SQLValue)?
    internal var inputCollation: SQLText?
    internal var movingStep: HostAggregate.Step?
    internal var inverse: HostAggregate.Step?
    internal var inverseFunction: HostFunction?
    internal var sliding: Bool { inverse != nil || inverseFunction != nil }
    internal var polymorphic: Bool { argumentNames.contains(where: HostSignature.dynamic) }

    public var cost: Int64 = 1
    public var componentID: String?
    internal var argumentTypes: [SQLType] = []
    internal var transitionFunction: HostFunction?
    internal var finalFunction: HostFunction?
    internal var stateType: SQLType = .scalar(.bytea)
    internal var resultType: SQLType = .scalar(.bytea)

    public init(name: String, arguments: [String], state: String, result: String, step: @escaping Step) {
        self.name = name; argumentNames = arguments; stateName = state; resultName = result; self.step = step; laneStep = nil
    }
    public init(name: String, arguments: [String], state: String, result: String, laneStep: @escaping LaneStep) {
        self.name = name; argumentNames = arguments; stateName = state; resultName = result; step = nil; self.laneStep = laneStep
    }
    public func withInitial(_ value: SQLValue) -> HostAggregate { var copy = self; copy.initial = value; return copy }
    public func withFinal(_ final: @escaping Final) -> HostAggregate { var copy = self; copy.final = final; return copy }
    public func asOrderDependent() -> HostAggregate { var copy = self; copy.orderDependent = true; return copy }
    public func withCost(_ cost: Int64) -> HostAggregate { var copy = self; copy.cost = cost; return copy }
    public func withComponentID(_ id: String) -> HostAggregate { var copy = self; copy.componentID = id; return copy }

    /// One step over one row (every site passes one row, §4.2.3).
    internal func call(_ state: SQLValue, _ values: [SQLValue]) throws -> SQLValue {
        if let step = movingStep ?? step { return try step(state, values) }
        guard let laneStep else { throw JedError("22023", "host aggregate has no step") }
        let lanes = try zip(argumentTypes, values).map { type, value -> HostLane in
            guard let form = HostLaneForm(type) else { throw JedError("22023", "host aggregate \(name): a lane step cannot take type \(type.name)") }
            return try form.lane([value])
        }
        do { return try laneStep(state, lanes) }
        catch let failure as HostLaneError {
            guard failure.row == 0 else { throw JedError("22000", "host lane step named a row outside its run") }
            throw failure.error
        }
    }
}
