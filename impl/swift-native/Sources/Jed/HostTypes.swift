import Synchronization

/// Host types (spec/design/host-types.md): a scalar type a host registers on
/// the Environment, with its text input and output, a layout class
/// (layout-classes.md §3) that fixes its bytes, and optionally a custom key,
/// a category, a type modifier and a GiST operator class. A value compares by
/// its class (§1): equal iff its body is equal, ordered by the body's bytes (or
/// its integer, or false before true), unless the type declares a custom key or
/// is not comparable (§2.3).

/// The layout class a host type claims (host-types.md §2.1).
public enum HostLayoutClass: Sendable, Equatable, CustomStringConvertible {
    case varbytes
    case bytes(Int)
    case int16, int32, int64
    case bool
    case float32, float64, interval, decimal, jsonb

    public var description: String {
        switch self {
        case .varbytes: "varbytes"
        case .bytes(let width): "bytes(\(width))"
        case .int16: "int16"
        case .int32: "int32"
        case .int64: "int64"
        case .bool: "bool"
        case .float32: "float32"
        case .float64: "float64"
        case .interval: "interval"
        case .decimal: "decimal"
        case .jsonb: "jsonb"
        }
    }
    /// The class's code in spec/types/layout_classes.toml and its bytes width.
    var code: UInt8 {
        switch self {
        case .varbytes: LayoutClass.code("varbytes")!
        case .bytes: LayoutClass.code("bytes")!
        case .int16: LayoutClass.code("int16")!
        case .int32: LayoutClass.code("int32")!
        case .int64: LayoutClass.code("int64")!
        case .bool: LayoutClass.code("bool")!
        case .float32, .float64, .interval, .decimal, .jsonb: LayoutClass.code(description)!
        }
    }
    var width: UInt8? { if case .bytes(let n) = self { return UInt8(clamping: n) }; return nil }
    static func decode(code: UInt8, width: UInt8?) -> HostLayoutClass? {
        guard let fact = LayoutClass.fact(code: code), fact.host else { return nil }
        switch fact.id {
        case "varbytes": return .varbytes
        case "bytes": return width.map { .bytes(Int($0)) }
        case "int16": return .int16
        case "int32": return .int32
        case "int64": return .int64
        case "bool": return .bool
        case "float32": return .float32
        case "float64": return .float64
        case "interval": return .interval
        case "decimal": return .decimal
        case "jsonb": return .jsonb
        default: return nil
        }
    }
    /// The built-in scalar whose byte rules the class follows (host-types.md §8):
    /// varbytes is bytea, int16/32/64 are i16/i32/i64, bool is boolean and
    /// bytes(16) is uuid. Other widths of bytes(n) have no built-in carrier.
    var carrier: ScalarType? {
        switch self {
        case .varbytes: .bytea
        case .int16: .i16
        case .int32: .i32
        case .int64: .i64
        case .bool: .boolean
        case .float32: .f32
        case .float64: .f64
        case .interval: .interval
        case .decimal: .decimal
        case .jsonb: .jsonb
        case .bytes(16): .uuid
        case .bytes: nil
        }
    }
    var lane: HostValueForm {
        switch self {
        case .varbytes, .bytes: .bytes
        case .int16, .int32, .int64: .integer
        case .bool: .boolean
        case .float32, .float64, .interval, .decimal, .jsonb: .scalar
        }
    }
    var integerRange: ClosedRange<Int64>? {
        switch self {
        case .int16: Int64(Int16.min)...Int64(Int16.max)
        case .int32: Int64(Int32.min)...Int64(Int32.max)
        case .int64: Int64.min...Int64.max
        default: nil
        }
    }
    /// A constant key width: the classes whose use takes the scalar `=` GiST
    /// opclass (host-types.md §4).
    var fixedKeyWidth: Bool { ![.varbytes, .decimal, .jsonb].contains(self) }
}

/// The value form a class hands host code (layout-classes.md §6).
public enum HostValueForm: Sendable, Equatable { case bytes, integer, boolean, scalar }

/// A host type's equality, order and key (host-types.md §2.3).
public enum HostTypeKind: Sendable {
    case classOrder
    case customKey(@Sendable ([UInt8]) -> [UInt8])
    case notComparable
}

/// A host type's typmod functions (host-types.md §2.5).
public struct HostTypmod: Sendable {
    public enum Apply: Sendable {
        case bytes(@Sendable ([UInt8], Int32, Bool) throws -> [UInt8])
        case integer(@Sendable (Int64, Int32, Bool) throws -> Int64)
        case scalar(@Sendable (SQLValue, Int32, Bool) throws -> SQLValue)
    }
    public let input: @Sendable ([Int64]) throws -> Int32
    public let output: @Sendable (Int32) -> String
    public let apply: Apply
    public var textInput: (@Sendable ([String]) throws -> Int32)?
    public var valueInput: (@Sendable (String, Int32) throws -> SQLHostValue.Payload)?
    public var classRule: (@Sendable (Int32) -> HostLayoutClass?)?
    public init(input: @escaping @Sendable ([Int64]) throws -> Int32, output: @escaping @Sendable (Int32) -> String,
                apply: Apply, classRule: (@Sendable (Int32) -> HostLayoutClass?)? = nil) {
        self.input = input; self.output = output; self.apply = apply; self.classRule = classRule
    }
}

/// A host GiST operator class (host-types.md §7).
public struct HostGistOpclass: Sendable {
    public struct Operator: Sendable, Equatable {
        public let symbol: String
        public let right: String
        public init(symbol: String, right: String) { self.symbol = symbol; self.right = right }
    }
    public let name: String
    public struct Predicate: Sendable {
        public typealias Test = @Sendable ([UInt8]) -> Bool
        public let name: String
        public let arguments: [String]
        public let indexedArguments: [Int]
        public let prepare: @Sendable (Int, [SQLValue]) -> Test?
        internal var function: UInt64?
        public init(name: String, arguments: [String], indexedArguments: [Int],
                    prepare: @escaping @Sendable (Int, [SQLValue]) -> Test?) {
            self.name = name; self.arguments = arguments; self.indexedArguments = indexedArguments
            self.prepare = prepare
        }
    }
    public struct Ordering: Sendable {
        public typealias Bound = @Sendable ([UInt8]) -> Double
        public let symbol: String
        public let right: String
        public let prepare: @Sendable (SQLValue) -> Bound?
        internal var function: UInt64?
        public init(symbol: String, right: String, prepare: @escaping @Sendable (SQLValue) -> Bound?) {
            self.symbol = symbol; self.right = right; self.prepare = prepare
        }
    }
    public let operators: [Operator]
    public var predicateBounds: [Predicate] = []
    public var ordering: [Ordering] = []
    public var canonicalUnion = false
    public var componentID: SQLText?
    public var version: UInt32?
    public let leafKey: (@Sendable ([UInt8]) -> [UInt8])?
    public let union: @Sendable ([UInt8], [UInt8]) -> [UInt8]
    public let consistent: @Sendable ([UInt8], String, SQLValue) -> Bool
    /// The routine-less stand-in of an unavailable type (host-types.md §9).
    internal var placeholder: Bool { name.isEmpty }
    public init(name: String, operators: [Operator], leafKey: (@Sendable ([UInt8]) -> [UInt8])? = nil,
                union: @escaping @Sendable ([UInt8], [UInt8]) -> [UInt8],
                consistent: @escaping @Sendable ([UInt8], String, SQLValue) -> Bool) {
        self.name = name; self.operators = operators; self.leafKey = leafKey; self.union = union; self.consistent = consistent
    }
}

/// A host type before registration: a value-type builder.
public struct HostType: Sendable {
    public enum Input: Sendable {
        case bytes(@Sendable (String) throws -> [UInt8])
        case integer(@Sendable (String) throws -> Int64)
        case boolean(@Sendable (String) throws -> Bool)
        case scalar(@Sendable (String) throws -> SQLValue)
    }
    public enum Output: Sendable {
        case bytes(@Sendable ([UInt8]) -> String)
        case integer(@Sendable (Int64) -> String)
        case boolean(@Sendable (Bool) -> String)
        case scalar(@Sendable (SQLValue) -> String)
    }
    public let name: String
    public let componentID: String
    public var version: UInt32 = 0
    public let layoutClass: HostLayoutClass
    public let input: Input
    public let output: Output
    public var kind: HostTypeKind = .classOrder
    /// PostgreSQL's typcategory: one printable ASCII character (host-types.md §2.4).
    public var category: Character = "U"
    public var preferred = false
    public var typmod: HostTypmod?
    public var sessionInput: (@Sendable (String, HostInputContext) throws -> SQLHostValue.Payload)?
    internal var codec: ScalarType?
    var timeIO = false
    var decimalIO = false

    /// A `varbytes` type.
    public init(name: String, componentID: String, input: @escaping @Sendable (String) throws -> [UInt8],
                output: @escaping @Sendable ([UInt8]) -> String) {
        self.name = name; self.componentID = componentID; layoutClass = .varbytes
        self.input = .bytes(input); self.output = .bytes(output)
    }
    /// A `bytes(n)` type.
    public static func bytes(name: String, componentID: String, width: Int, input: @escaping @Sendable (String) throws -> [UInt8],
                             output: @escaping @Sendable ([UInt8]) -> String) -> HostType {
        HostType(name: name, componentID: componentID, layoutClass: .bytes(width), input: .bytes(input), output: .bytes(output))
    }
    /// An `int16`, `int32` or `int64` type.
    public static func integer(name: String, componentID: String, layoutClass: HostLayoutClass,
                               input: @escaping @Sendable (String) throws -> Int64,
                               output: @escaping @Sendable (Int64) -> String) -> HostType {
        HostType(name: name, componentID: componentID, layoutClass: layoutClass, input: .integer(input), output: .integer(output))
    }
    /// A `bool` type.
    public static func boolean(name: String, componentID: String, input: @escaping @Sendable (String) throws -> Bool,
                               output: @escaping @Sendable (Bool) -> String) -> HostType {
        HostType(name: name, componentID: componentID, layoutClass: .bool, input: .boolean(input), output: .boolean(output))
    }
    /// A float, interval, decimal or jsonb class uses the same value as its built-in carrier.
    public static func scalar(name: String, componentID: String, layoutClass: HostLayoutClass,
                              input: @escaping @Sendable (String) throws -> SQLValue,
                              output: @escaping @Sendable (SQLValue) -> String) -> HostType {
        HostType(name: name, componentID: componentID, layoutClass: layoutClass, input: .scalar(input), output: .scalar(output))
    }
    private init(name: String, componentID: String, layoutClass: HostLayoutClass, input: Input, output: Output) {
        self.name = name; self.componentID = componentID; self.layoutClass = layoutClass; self.input = input; self.output = output
    }
    public func withVersion(_ version: UInt32) -> HostType { var copy = self; copy.version = version; return copy }
    public func withKey(_ key: @escaping @Sendable ([UInt8]) -> [UInt8]) -> HostType { var copy = self; copy.kind = .customKey(key); return copy }
    public func notComparable() -> HostType { var copy = self; copy.kind = .notComparable; return copy }
    public func withCategory(_ category: Character) -> HostType { var copy = self; copy.category = category; return copy }
    public func asPreferred() -> HostType { var copy = self; copy.preferred = true; return copy }
    public func withTypmod(_ typmod: HostTypmod) -> HostType { var copy = self; copy.typmod = typmod; return copy }
}

/// A registered host type. Identity is the name (layout-classes.md decision of
/// 2026-12-07): two references to one name are one type. A reference made by
/// name alone (`SQLValue.host(typeName:…)`) has no registration and is rebound
/// by name where the engine receives it.
public final class HostTypeReference: @unchecked Sendable, Hashable, CustomStringConvertible {
    public let name: String
    internal let sqlName: SQLText
    internal let registered: Bool
    internal let componentID: SQLText
    internal let version: UInt32
    internal fileprivate(set) var layoutClass: HostLayoutClass
    /// The registered class: a value's lane form everywhere (§2.5), whatever
    /// the class of the use that stores it.
    internal let registeredClass: HostLayoutClass
    internal let input: HostType.Input?
    internal let output: HostType.Output?
    internal let kind: HostTypeKind
    internal let category: UInt8
    internal let preferred: Bool
    internal let typmod: HostTypmod?
    internal let sessionInput: (@Sendable (String, HostInputContext) throws -> SQLHostValue.Payload)?
    internal let codec: ScalarType?
    var stableInput: Bool { sessionInput != nil || codec == .timestamptz }
    internal let timeIO: Bool
    private let hasDecimalIO: Bool
    var decimalIO: Bool { recordedEntry.map { $0.flags & 0x80 != 0 } ?? hasDecimalIO }
    /// Why a reference resolved from a file is unavailable (host-types.md §9).
    internal let unavailableReason: String?
    /// Set during registration only (an opclass is registered after the type).
    internal fileprivate(set) var gin: HostGinOpclass?
    internal fileprivate(set) var gist: HostGistOpclass?
    fileprivate var namedGist: [String: HostGistOpclass] = [:]
    func gistClass(_ name: SQLText?) -> HostGistOpclass? {
        guard let name, name.description != gist?.name, gist?.placeholder != true else { return gist }
        return namedGist[name.description]
    }
    /// An unavailable reference's directory entry as read, kept by later
    /// commits, and its pairs' classes for decoding its uses (format.md).
    internal var recordedEntry: TypeDirectory.Entry?
    internal var recordedPairs: [(Int32, HostLayoutClass)] = []

    init(_ type: HostType) {
        name = type.name; sqlName = SQLText(validatedUTF8: Array(type.name.utf8)); registered = true
        componentID = SQLText(validatedUTF8: Array(type.componentID.utf8)); version = type.version
        layoutClass = type.layoutClass; registeredClass = type.layoutClass; input = type.input; output = type.output; kind = type.kind
        category = type.category.asciiValue ?? 85; preferred = type.preferred; typmod = type.typmod
        sessionInput = type.sessionInput; codec = type.codec
        unavailableReason = nil; timeIO = type.timeIO; hasDecimalIO = type.decimalIO
    }
    init(placeholder name: String, layoutClass: HostLayoutClass = .varbytes, unavailable: String? = nil, ownGist: Bool = false) {
        self.name = name; sqlName = SQLText(validatedUTF8: Array(name.utf8)); registered = false
        componentID = SQLText(validatedUTF8: []); version = 0; self.layoutClass = layoutClass; registeredClass = layoutClass; input = nil; output = nil
        kind = .classOrder; category = 85; preferred = false; typmod = nil; unavailableReason = unavailable
        sessionInput = nil; codec = nil
        timeIO = false; hasDecimalIO = false
        // An unavailable type keeps its GiST bound codec through an opclass with
        // no routines (host-types.md §9); nothing writes or probes through it.
        if ownGist { gist = HostGistOpclass(name: "", operators: [], union: { left, _ in left }, consistent: { _, _, _ in true }) }
    }
    fileprivate init(copying other: HostTypeReference) {
        name = other.name; sqlName = other.sqlName; registered = other.registered; componentID = other.componentID
        version = other.version; layoutClass = other.layoutClass; registeredClass = other.registeredClass; input = other.input; output = other.output
        kind = other.kind; category = other.category; preferred = other.preferred; typmod = other.typmod; gin = other.gin; gist = other.gist; namedGist = other.namedGist
        sessionInput = other.sessionInput; codec = other.codec
        unavailableReason = other.unavailableReason; timeIO = other.timeIO; hasDecimalIO = other.hasDecimalIO
        recordedEntry = other.recordedEntry; recordedPairs = other.recordedPairs
    }

    public static func == (lhs: HostTypeReference, rhs: HostTypeReference) -> Bool { lhs.name == rhs.name }
    public func hash(into hasher: inout Hasher) { hasher.combine(name) }
    public var description: String { name }

    /// Builds a value of this type from its lane value.
    public func value(body: [UInt8]) -> SQLValue { .host(SQLHostValue(type: self, payload: .bytes(body))) }
    public func value(integer: Int64) -> SQLValue { .host(SQLHostValue(type: self, payload: .integer(integer))) }
    public func value(boolean: Bool) -> SQLValue { .host(SQLHostValue(type: self, payload: .boolean(boolean))) }

    var comparable: Bool { if case .notComparable = kind { return false }; return true }
    var customKey: (@Sendable ([UInt8]) -> [UInt8])? { if case .customKey(let key) = kind { return key }; return nil }
    /// The directory flags for §2.3's kind and the GiST bit (host-types.md §8).
    var directoryFlags: UInt8 {
        var flags: UInt8
        switch kind {
        case .classOrder: flags = 0
        case .customKey: flags = 0x07
        case .notComparable: flags = 0x18
        }
        if gist != nil { flags |= 0x40 }
        if decimalIO { flags |= 0x80 }
        return flags
    }
    /// The class of a use with this typmod (host-types.md §2.5, §8).
    func useClass(typmod: Int32?) -> HostLayoutClass {
        if !registered, let typmod, let pair = recordedPairs.first(where: { $0.0 == typmod }) { return pair.1 }
        guard let typmod, typmod >= 0 else { return layoutClass }
        guard let rule = self.typmod?.classRule, let ruled = rule(typmod) else { return registeredClass }
        return ruled
    }
    /// The type's own name with a typmod's text, as jed names it.
    func spelled(typmod: Int32?) -> String {
        guard let typmod, typmod >= 0, let output = self.typmod?.output else { return name }
        return name + output(typmod)
    }
}

/// A host value: its type and its lane value (host-types.md §3).
public struct SQLHostValue: Sendable {
    public enum Payload: Sendable {
        case bytes([UInt8])
        case integer(Int64)
        case boolean(Bool)
        indirect case scalar(SQLValue)
    }
    public let type: HostTypeReference
    public let payload: Payload
    public init(type: HostTypeReference, payload: Payload) { self.type = type; self.payload = payload }

    public var body: [UInt8]? { if case .bytes(let body) = payload { return body }; return nil }
    public var integer: Int64? { if case .integer(let value) = payload { return value }; return nil }
    public var boolean: Bool? { if case .boolean(let value) = payload { return value }; return nil }

    /// The type's output text (host-types.md §3 "Output to the client").
    public var text: String {
        switch (type.output, payload) {
        case (.bytes(let output)?, .bytes(let body)): output(body)
        case (.integer(let output)?, .integer(let value)): output(value)
        case (.boolean(let output)?, .boolean(let value)): output(value)
        case (.scalar(let output)?, .scalar(let value)): output(value)
        default: ""
        }
    }
}

extension SQLValue {
    /// A host value built by type name; the engine binds the name to the
    /// registered type where it receives the value (host-types.md §3).
    public static func host(typeName: String, body: [UInt8]) -> SQLValue {
        .host(SQLHostValue(type: HostTypeReference(placeholder: typeName), payload: .bytes(body)))
    }
    public static func host(typeName: String, integer: Int64) -> SQLValue {
        .host(SQLHostValue(type: HostTypeReference(placeholder: typeName), payload: .integer(integer)))
    }
    public static func host(typeName: String, boolean: Bool) -> SQLValue {
        .host(SQLHostValue(type: HostTypeReference(placeholder: typeName), payload: .boolean(boolean)))
    }
    public var hostTypeName: String? { if case .host(let value) = self { return value.type.name }; return nil }
    public var hostBody: [UInt8]? { if case .host(let value) = self { return value.body }; return nil }
}

/// A registered cast's context (host-types.md §5.2).
public enum HostCastContext: String, Sendable { case explicit, assignment, implicit }

internal struct HostCast: Sendable {
    let source: TypeDescriptor
    let target: TypeDescriptor
    let function: UInt64?
    let context: HostCastContext
    let name: SQLText
    let cost: Int64
    let volatility: String
    var coercionCost = 10
    var kernel: ScalarKernel?

    func run(_ value: SQLValue, call: (UInt64, [SQLValue]) throws -> SQLValue) throws -> SQLValue {
        if let kernel { return try kernel.integerCast(value) }
        guard let function else { throw JedError("55000", "cast function is unavailable") }
        return try call(function, [value])
    }
}

/// Estimate attached to the predicate spelling, never its backing function.
public enum HostSelectivity: String, Sendable {
    case opaque, match, matching
}

internal struct HostOperator: Sendable {
    let symbol: String
    let function: UInt64
    let left: TypeDescriptor
    let right: TypeDescriptor
    var commutator: String?
    var negator: String?
    var selectivity: HostSelectivity = .opaque
}

/// The environment's host registry: types by name, casts, operators.
internal struct HostRegistry: Sendable {
    var signatureTypes: TypeNamespace = [:]
    var setKernels: [String: HostSetKernel] = [:]
    var setFunctions: [SQLText: [HostSetFunction]] = [:]
    var windowKernels: [String: HostWindowKernel] = [:]
    var windowFunctions: [SQLText: [HostWindowFunction]] = [:]
    var scalarKernels: [String: HostScalarKernel] = [:]
    var engineAggregates: [EngineAggregate] = []
    var aggregates: [HostAggregate] = []
    var types: [SQLText: HostTypeReference] = [:]
    var order: [SQLText] = []
    var casts: [HostCast] = []
    var operators: [HostOperator] = []
    var prefixOperators: [String: [HostFunctionSignature]] = [:]

    func type(_ name: SQLText) -> HostTypeReference? { types[name] }
    func type(named name: String) -> HostTypeReference? { types[SQLText(validatedUTF8: Array(name.utf8))] }

    /// A copy whose references are fresh objects, so a builder derived from a
    /// built environment never mutates the environment's references.
    func detached() -> HostRegistry {
        var copy = self
        copy.types = types.mapValues { HostTypeReference(copying: $0) }
        return copy
    }

    mutating func register(_ type: HostType) throws -> HostTypeReference {
        let bytes = Array(type.name.utf8)
        guard !bytes.isEmpty, bytes.count <= 63, let first = bytes.first, (97...122).contains(first) || first == 95,
              bytes.allSatisfy({ (97...122).contains($0) || (48...57).contains($0) || $0 == 95 }) else {
            throw JedError("42602", "invalid host type name: \"\(type.name)\"")
        }
        let name = SQLText(validatedUTF8: bytes)
        guard TypeRules.scalar(named: name) == nil, !HostRegistry.reservedNames.contains(type.name) else {
            throw JedError("42710", "type \"\(type.name)\" already exists")
        }
        guard types[name] == nil else { throw JedError("42710", "type \"\(type.name)\" already exists") }
        guard !type.componentID.isEmpty else { throw JedError("22023", "host type \(type.name) requires a component id") }
        if case .bytes(let width) = type.layoutClass, !(1...255).contains(width) {
            throw JedError("22023", "host type \(type.name): a bytes class must be 1 to 255 bytes wide, not \(width)")
        }
        switch (type.layoutClass.lane, type.input, type.output) {
        case (.bytes, .bytes, .bytes), (.integer, .integer, .integer), (.boolean, .boolean, .boolean), (.scalar, .scalar, .scalar): break
        default: throw JedError("22023", "host type \(type.name): input and output do not match its class")
        }
        guard let ascii = type.category.asciiValue, (0x20...0x7E).contains(ascii) else {
            throw JedError("22023", "host type \(type.name): category must be one printable ASCII character")
        }
        switch type.kind {
        case .classOrder: break
        case .customKey, .notComparable:
            guard type.layoutClass == .varbytes else {
                throw JedError("22023", "host type \(type.name): a custom key or a non-comparable type must be of class varbytes")
            }
        }
        if let typmod = type.typmod {
            if type.layoutClass == .bool { throw JedError("22023", "host type \(type.name): a bool class takes no type modifier") }
            switch (typmod.apply, type.layoutClass.lane) {
            case (.bytes, .bytes), (.integer, .integer), (.scalar, .scalar): break
            default: throw JedError("22023", "host type \(type.name): the typmod apply form does not match its class")
            }
            if typmod.classRule != nil {
                guard case .classOrder = type.kind else {
                    throw JedError("22023", "host type \(type.name): a class rule needs the class's own equality, order and key")
                }
            }
        }
        let reference = HostTypeReference(type)
        types[name] = reference; order.append(name)
        return reference
    }

    mutating func registerGin(_ typeName: String, _ opclass: HostGinOpclass) throws {
        guard let reference = type(named: typeName) else { throw JedError("42704", "type does not exist: \(typeName)") }
        guard reference.gin == nil else { throw JedError("42710", "type \(typeName) already has a GIN operator class") }
        guard !opclass.name.isEmpty else { throw JedError("42602", "a GIN operator class needs a name") }
        _ = try SQLText(opclass.name)
        guard reference.layoutClass.lane != .scalar else { throw JedError("0A000", "unsupported GIN layout class") }
        guard reference.typmod?.classRule == nil else { throw JedError("22023", "a type with a class rule takes no GIN operator class") }
        for op in opclass.operators {
            guard let right = resolveSlot(op.right),
                  operators.contains(where: { $0.symbol == op.symbol && $0.left.type == .host(reference) && $0.right.type == right.type }) else {
                throw JedError("42883", "operator does not exist: \(typeName) \(op.symbol) \(op.right)")
            }
        }
        reference.gin = opclass
    }

    mutating func registerGist(_ typeName: String, _ opclass: HostGistOpclass, named: Bool, operatorExists: (String, TypeDescriptor, TypeDescriptor) -> Bool) throws {
        guard let reference = type(named: typeName) else { throw JedError("42704", "type does not exist: \(typeName)") }
        if named && reference.gist == nil { throw JedError("42704", "type has no default GiST operator class") }
        guard reference.gistClass(try SQLText(opclass.name)) == nil, named || reference.gist == nil else { throw JedError("42710", "type \(typeName) already has a GiST operator class") }
        guard !opclass.name.isEmpty else { throw JedError("42602", "a GiST operator class needs a name") }
        if reference.typmod?.classRule != nil {
            throw JedError("22023", "host type \(typeName): a type with a class rule takes no GiST operator class")
        }
        for op in opclass.operators {
            if op.symbol == "=", op.right == typeName, reference.comparable { continue }
            guard let right = resolveSlot(op.right), operatorExists(op.symbol, TypeDescriptor(.host(reference)), right) else {
                throw JedError("42883", "operator does not exist: \(typeName) \(op.symbol) \(op.right)")
            }
        }
        if named { reference.namedGist[opclass.name] = opclass }
        else { reference.gist = opclass }
    }

    /// A signature slot by name: a preloaded scalar or a registered host type.
    func resolveSlot(_ name: String) -> TypeDescriptor? {
        let text = SQLText(validatedUTF8: Array(name.lowercased().utf8))
        if let scalar = TypeRules.scalar(named: text) { return TypeDescriptor(.scalar(scalar)) }
        if let host = types[text] { return TypeDescriptor(.host(host)) }
        if let range = GeneratedSpec.ranges.first(where: { $0.id == name || $0.aliases.contains(name) }),
           let scalar = TypeRules.scalar(named: SQLText(validatedUTF8: Array(range.element.utf8))) {
            return TypeDescriptor(.range(.scalar(scalar)))
        }
        if signatureTypes.contains(name: text) || signatureTypes.rows[text] != nil || name.hasSuffix("[]") {
            return try? DefinitionDDL.descriptor(text, signatureTypes)
        }
        return nil
    }

    static let reservedNames: Set<String> = ["record"]
}

/// The registry of the environment a statement or an open runs under. Name
/// resolution (a type name in SQL, a type directory entry on open) reads it;
/// values carry their own type reference and never need it.
internal enum HostScope {
    @TaskLocal static var registry: HostRegistry?
    /// The environment itself, for plan-time folding of immutable host code.
    @TaskLocal static var environment: Environment?
    static func with<T>(_ environment: Environment?, _ body: () throws -> T) rethrows -> T {
        guard let environment else { return try body() }
        return try $environment.withValue(environment) {
            try $registry.withValue(environment.hosts, operation: body)
        }
    }
    static func type(_ name: SQLText) -> HostTypeReference? { registry?.type(name) }
}

extension SQLHostValue {
    /// The value in its class's built-in form (host-types.md §8): a varbytes
    /// body is a bytea, an integer class an integer, a bool class a boolean.
    var carrier: SQLValue {
        switch payload {
        case .bytes(let body): .bytea(body)
        case .integer(let value): .integer(value)
        case .boolean(let value): .boolean(value)
        case .scalar(let value): value
        }
    }
    /// The body a varbytes key or comparison reads: the custom key when the
    /// type declares one (host-types.md §2.3).
    var orderBytes: [UInt8]? {
        guard case .bytes(let body) = payload else { return nil }
        if let key = type.customKey { return key(body) }
        return body
    }
    func compare(_ other: SQLHostValue) throws -> Int {
        guard type.comparable else {
            throw JedError("42883", "could not identify a comparison function for type \(type.name)")
        }
        switch (payload, other.payload) {
        case (.scalar(let a), .scalar(let b)):
            guard let carrier = type.carrierType else { throw JedError("42804", "host class has no carrier") }
            return try ValueComparison.total(a, b, type: carrier)
        case (.bytes, .bytes):
            let a = orderBytes!, b = other.orderBytes!
            return a == b ? 0 : a.lexicographicallyPrecedes(b) ? -1 : 1
        case (.integer(let a), .integer(let b)): return a == b ? 0 : a < b ? -1 : 1
        case (.boolean(let a), .boolean(let b)): return a == b ? 0 : a ? 1 : -1
        default: throw JedError("42804", "cannot compare host values of different classes")
        }
    }
}

extension HostTypeReference {
    static func decimalModifier(_ packed: Int32) -> DecimalTypmod? {
        try? DecimalTypmod(precision: Int(packed >> 16), scale: Int(Int16(truncatingIfNeeded: packed)))
    }
    var descriptor: TypeDescriptor { TypeDescriptor(.host(self)) }
    /// The built-in scalar whose byte rules a use of this class follows, for
    /// the classes that have one.
    var carrierType: TypeDescriptor? { layoutClass.carrier.map { TypeDescriptor(.scalar($0)) } }

    /// XX002 when `type` is or contains an unavailable host type (§9).
    static func requireAvailable(_ type: SQLType) throws {
        switch type {
        case .host(let reference): try reference.checkAvailable()
        case .array(let element): try requireAvailable(element)
        case .range(let element): try requireAvailable(element)
        default: if let fields = TypeRules.fields(type) { for field in fields { try requireAvailable(field.descriptor.type) } }
        }
    }
    func checkAvailable() throws {
        guard registered else {
            throw JedError("XX002", "type \"\(name)\" is not available: \(unavailableReason ?? "not registered")")
        }
    }
    /// The type's input: text to a value, `22P02` for a non-jed host error.
    func parse(_ text: SQLText, typmod: Int32? = nil, context: ScalarCasts.Context = .init()) throws -> SQLValue {
        try checkAvailable()
        do {
            if let typmod, let input = self.typmod?.valueInput {
                return try admit(SQLHostValue(type: self, payload: input(text.description, typmod)), as: useClass(typmod: typmod))
            }
            if let sessionInput {
                let call = HostInputContext(context)
                defer { call.end() }
                return try admit(SQLHostValue(type: self, payload: sessionInput(text.description, call)))
            }
            if codec == .timestamptz {
                guard case .timestamptz(let instant) = try ScalarCasts.input(text, to: TypeDescriptor(.scalar(.timestamptz)), context: context)
                else { throw JedError("XX000", "unexpected timestamp input") }
                return value(integer: instant)
            }
            let payload: SQLHostValue.Payload
            switch input {
            case .bytes(let input)?: payload = .bytes(try input(text.description))
            case .integer(let input)?: payload = .integer(try input(text.description))
            case .boolean(let input)?: payload = .boolean(try input(text.description))
            case .scalar(let input)?: payload = .scalar(try input(text.description))
            case nil: throw JedError("XX002", "type \"\(name)\" is not available")
            }
            return try admit(SQLHostValue(type: self, payload: payload))
        } catch let error as JedError { throw error }
        catch { throw JedError("22P02", "invalid input syntax for type \(name): \"\(text)\"") }
    }
    /// A value entering the engine: of this type's class form (host-types.md §2.1).
    func admit(_ value: SQLHostValue) throws -> SQLValue { try admit(value, as: registeredClass) }
    /// The value checked against `layoutClass` (a use's class, §2.5).
    func admit(_ value: SQLHostValue, as layoutClass: HostLayoutClass) throws -> SQLValue {
        switch (layoutClass, value.payload) {
        case (.varbytes, .bytes): break
        case (.bytes(let width), .bytes(let body)):
            guard body.count == width else {
                throw JedError("22000", "a value of host type \(name) must be \(width) bytes, not \(body.count)")
            }
        case (.int16, .integer(let v)), (.int32, .integer(let v)), (.int64, .integer(let v)):
            guard layoutClass.integerRange!.contains(v) else {
                throw JedError("22003", "value out of range for type \(name)").withDataType(name)
            }
        case (.bool, .boolean), (.float32, .scalar(.f32)), (.float64, .scalar(.f64)),
             (.interval, .scalar(.interval)), (.decimal, .scalar(.decimal)), (.jsonb, .scalar(.jsonb)): break
        default:
            let form = switch layoutClass.lane { case .bytes: "bytes"; case .integer: "an integer"; case .boolean: "a boolean"; case .scalar: "a \(layoutClass) value" }
            throw JedError("22000", "a value of host type \(name) must be built from \(form)")
        }
        return .host(SQLHostValue(type: self, payload: value.payload))
    }
    /// typmod_apply (host-types.md §2.5): the value coerced to a use's typmod,
    /// its result checked against the use's class.
    func applyTypmod(_ value: SQLHostValue, typmod: Int32, explicit: Bool) throws -> SQLValue {
        guard let modifier = self.typmod, typmod >= 0 else { return .host(value) }
        let payload: SQLHostValue.Payload
        switch (modifier.apply, value.payload) {
        case (.bytes(let apply), .bytes(let body)): payload = .bytes(try apply(body, typmod, explicit))
        case (.integer(let apply), .integer(let v)): payload = .integer(try apply(v, typmod, explicit))
        case (.scalar(let apply), .scalar(let v)): payload = .scalar(try apply(v, typmod, explicit))
        default: return .host(value)
        }
        guard case .host(let checked) = try admit(SQLHostValue(type: self, payload: payload), as: useClass(typmod: typmod)) else { return .host(value) }
        return .host(SQLHostValue(type: self, payload: checked.payload))
    }
    func wrap(carrier value: SQLValue) throws -> SQLValue {
        switch value {
        case .null: return .null
        case .bytea(let body): return .host(SQLHostValue(type: self, payload: .bytes(body)))
        case .uuid(let uuid): return .host(SQLHostValue(type: self, payload: .bytes(uuid.bytes)))
        case .integer(let v):
            if timeIO { _ = try ValueCodec.time(v) }
            return .host(SQLHostValue(type: self, payload: .integer(v)))
        case .f32, .f64, .interval, .decimal, .jsonb: return .host(SQLHostValue(type: self, payload: .scalar(value)))
        case .boolean(let v): return .host(SQLHostValue(type: self, payload: .boolean(v)))
        default: throw JedError.corruption("invalid stored host value")
        }
    }
}

/// Scratch rows name a host value's type by an index into this process-wide
/// table of references (spill bytes are private and never leave the process).
internal final class HostSpillTable: @unchecked Sendable {
    static let shared = HostSpillTable()
    private let state = Mutex<(indexes: [ObjectIdentifier: UInt32], references: [HostTypeReference])>(([:], []))
    func index(_ type: HostTypeReference) -> UInt32 {
        state.withLock { state in
            if let found = state.indexes[ObjectIdentifier(type)] { return found }
            let index = UInt32(state.references.count)
            state.references.append(type); state.indexes[ObjectIdentifier(type)] = index
            return index
        }
    }
    func reference(_ index: UInt32) -> HostTypeReference? {
        state.withLock { Int(index) < $0.references.count ? $0.references[Int(index)] : nil }
    }
}

extension HostTypeReference {
    /// The reference a use with `typmod` carries: of the class the class rule
    /// names, when it names another (host-types.md §2.5). Identity is the name.
    func forUse(typmod: Int32) -> HostTypeReference {
        let useClass = useClass(typmod: typmod)
        guard useClass != layoutClass else { return self }
        return HostTypeReference(copying: self, layoutClass: useClass)
    }
    fileprivate convenience init(copying other: HostTypeReference, layoutClass: HostLayoutClass) {
        self.init(copying: other)
        self.layoutClass = layoutClass
    }
}
