/// Pure term extraction shared by index maintenance, query bounds, and ANALYZE.
/// These are bytes: truncation may split UTF-8 and never decodes the cut prefix.
internal enum GinTerms {
    static let maximumContentBytes = 128

    static let emptyItem: [UInt8] = [0x02]
    static func terminated(_ bytes: some Sequence<UInt8>) -> [UInt8] {
        var result: [UInt8] = []
        for byte in bytes { result.append(byte); if byte == 0 { result.append(255) } }
        result.append(contentsOf: [0, 1]); return result
    }
    static func distinct(_ terms: [[UInt8]]) -> [[UInt8]] {
        let ordered = terms.sorted { $0.lexicographicallyPrecedes($1) }
        var result: [[UInt8]] = []
        for term in ordered where result.last != term { result.append(term) }
        return result
    }
    private static func jsonFramed(_ flag: UInt8, _ bytes: [UInt8]) -> [UInt8] {
        [flag | (bytes.count > maximumContentBytes ? 0x10 : 0)] + terminated(bytes.prefix(maximumContentBytes))
    }
    static func jsonKey(_ key: SQLText) -> [UInt8] { jsonFramed(1, key.utf8) }
    static func jsonScalar(_ value: SQLJSONValue, asKey: Bool) throws -> [UInt8] {
        switch value {
        case .null: return [2]
        case .boolean(let value): return [3, value ? 1 : 0]
        case .number(let value): return jsonFramed(4, value.keyBytes())
        case .string(let value): return jsonFramed(asKey ? 1 : 5, value.utf8)
        default: throw JedError("42804", "GIN scalar term requires a JSON scalar")
        }
    }
    static func jsonIndex(_ document: SQLJSONValue) throws -> [[UInt8]] {
        var terms: [[UInt8]] = []
        func walk(_ value: SQLJSONValue, asKey: Bool, depth: Int) throws {
            switch value {
            case .object(let members):
                try SQLJSON.checkDepth(depth + 1)
                for member in members {
                    terms.append(jsonKey(member.key))
                    try walk(member.value, asKey: false, depth: depth + 1)
                }
            case .array(let elements):
                try SQLJSON.checkDepth(depth + 1)
                for element in elements { try walk(element, asKey: true, depth: depth + 1) }
            default: terms.append(try jsonScalar(value, asKey: asKey))
            }
        }
        try walk(document, asKey: true, depth: 0)
        return distinct(terms)
    }

    static func tagged(_ term: [UInt8], column: Int, columnCount: Int) throws -> [UInt8] {
        guard (1...32).contains(columnCount), column >= 0, column < columnCount else {
            throw JedError.corruption("invalid GIN column tag")
        }
        return columnCount == 1 ? term : [UInt8(column)] + term
    }
    static func successor(_ prefix: [UInt8]) -> [UInt8]? {
        var next = prefix
        while let last = next.popLast() {
            if last != 255 { next.append(last + 1); return next }
        }
        return nil
    }
}

/// Host GIN support routines (host-types.md §7.4). The query routine
/// receives the operator symbol and its resolved right-hand SQL operand.
public struct HostGinOpclass: Sendable {
    public typealias Operator = HostGistOpclass.Operator
    public enum SearchMode: Sendable { case any, all, everything }
    public let name: String
    public let operators: [Operator]
    public var componentID: SQLText?
    public var version: UInt32?
    public let extractValue: @Sendable ([UInt8]) -> [[UInt8]]
    public let extractQuery: @Sendable (String, SQLValue) -> (terms: [[UInt8]], mode: SearchMode)

    public init(name: String, operators: [Operator],
                extractValue: @escaping @Sendable ([UInt8]) -> [[UInt8]],
                extractQuery: @escaping @Sendable (String, SQLValue) -> (terms: [[UInt8]], mode: SearchMode)) {
        self.name = name; self.operators = operators
        self.extractValue = extractValue; self.extractQuery = extractQuery
    }
}

internal struct GinOpclass: Sendable {
    let type: TypeDescriptor
    private(set) var host: HostGinOpclass?
    static func hostTerms(_ terms: [[UInt8]]) -> [[UInt8]] {
        GinTerms.distinct(terms.map { GinTerms.terminated($0.prefix(GinTerms.maximumContentBytes)) })
    }
    static func forStatistics(_ type: TypeDescriptor) -> GinOpclass? {
        guard let op = try? GinOpclass(type: type), op.host == nil else { return nil }
        return op
    }
    /// The array element type; nil for JSON and host classes.
    let elementType: SQLType?
    /// The element when it is a scalar.
    let element: ScalarType?
    var isJSON: Bool { elementType == nil && host == nil }

    init(type: TypeDescriptor) throws {
        self.type = type
        switch type.type {
        case .scalar(.jsonb): elementType = nil; element = nil
        case .array(let elementType):
            switch elementType {
            // json has no equality, so containment cannot compare its elements (gin.md §3).
            case .scalar(.json): throw JedError("42883", "could not identify a comparison function for type json")
            case .scalar(.jsonpath): throw JedError("0A000", "GIN array element type is not supported")
            case .scalar(let scalar): element = scalar
            // A host element keys by its class's terms (gin.md §1, host-types.md §4).
            case .host(let host):
                guard host.comparable else { throw JedError("42883", "could not identify a comparison function for type \(host.name)") }
                element = nil
            // Enum, keyable composite and jsonb elements key by their own keys (gin.md §4.6).
            case .enumType: element = nil
            case .composite:
                do { try KeyEncoding.validateType(elementType) }
                catch { throw JedError("0A000", "GIN array element type is not supported") }
                element = nil
            default: throw JedError("0A000", "GIN array element type is not supported")
            }
            self.elementType = elementType
        case .host(let reference) where reference.gin != nil:
            host = reference.gin; elementType = nil; element = nil
        case .host(let host) where host.layoutClass == .jsonb:
            throw JedError("0A000", "GIN jsonb_ops over a host class is unsupported")
        default: throw JedError("42704", "type \(type.type.name) has no default GIN operator class")
        }
    }

    func elementTerm(_ value: SQLValue) throws -> [UInt8] {
        guard let elementType else { throw JedError("42804", "array term requires an array operator class") }
        let cut = GinTerms.maximumContentBytes
        if case .host(let host) = value {
            // A host element's term is its class's term (layout-classes.md §13.1).
            // The indexed use's class (layout-classes.md §13.7 7i item 3).
            var useType = host.type
            if case .host(let element) = elementType { useType = element }
            let use = useType.layoutClass
            switch (use, host.payload) {
            case (.varbytes, .bytes): return GinTerms.terminated(host.orderBytes!.prefix(cut))
            case (.bytes, .bytes(let body)): return body
            default:
                guard let carrier = useType.carrierType, case .scalar(let scalar) = carrier.type else {
                    throw JedError.corruption("a key value does not match its column type")
                }
                let carried = host.carrier
                if scalar == .decimal, case .decimal(let decimal) = carried { return Array(decimal.keyBytes().prefix(cut)) }
                return try KeyEncoding.encode(carried, type: carrier)
            }
        }
        switch (element, value) {
        case (.text, .text(let text)): return GinTerms.terminated(text.utf8.prefix(cut))
        // bpchar strips its trailing spaces before the cut (gin.md §4.2).
        case (.bpchar, .bpchar(let text)), (.bpchar, .text(let text)):
            var bytes = Array(text.utf8)
            while bytes.last == 0x20 { bytes.removeLast() }
            return GinTerms.terminated(bytes.prefix(cut))
        case (.bytea, .bytea(let bytes)): return GinTerms.terminated(bytes.prefix(cut))
        case (.decimal, .decimal(let decimal)): return Array(decimal.keyBytes().prefix(cut))
        case (.jsonb?, .jsonb(let document)): return Array(KeyEncoding.jsonbKey(document).prefix(cut))
        case (nil, _):
            return Array(try KeyEncoding.encode(value, type: TypeDescriptor(elementType)).prefix(cut))
        default: return try KeyEncoding.encode(value, type: TypeDescriptor(elementType))
        }
    }

    /// Whether a `c = ANY(col)` record operand keys as a stored composite
    /// element: every field of the field's kind, an integer within its width
    /// (gin.md §4.6). Otherwise the bound gathers by the full scan.
    func recordKeys(_ value: SQLValue) -> Bool {
        guard case .composite(let type)? = elementType, case .composite(let values) = value else { return true }
        let fields = type.fields
        guard fields.count == values.count else { return false }
        return zip(fields, values).allSatisfy { field, value in
            if value.isNull { return true }
            switch (field.descriptor.type, value) {
            case (.scalar(let scalar), .integer(let number)): return scalar.integerWidth != nil && scalar.admits(number)
            case (.scalar(let scalar), _): return scalar.integerWidth == nil && (try? ContainerCasts.store(value, to: field.descriptor)) != nil
                && Self.sameKind(scalar, value)
            default: return true
            }
        }
    }
    private static func sameKind(_ scalar: ScalarType, _ value: SQLValue) -> Bool {
        switch (scalar, value) {
        case (.text, .text), (.bpchar, .bpchar), (.bytea, .bytea), (.uuid, .uuid), (.decimal, .decimal), (.boolean, .boolean),
             (.timestamp, .timestamp), (.timestamptz, .timestamptz), (.time, .time), (.date, .date), (.interval, .interval),
             (.f32, .f32), (.f64, .f64), (.json, .json), (.jsonb, .jsonb), (.jsonpath, .jsonpath): return true
        default: return false
        }
    }
    func indexTerms(_ value: SQLValue) throws -> [[UInt8]] {
        if value.isNull { return [] }
        if let host {
            guard case .host(let hosted) = value else { throw JedError("42804", "GIN host value has wrong type") }
            let body: [UInt8]
            if case .bytes(let bytes) = hosted.payload { body = bytes }
            else { body = try KeyEncoding.encode(value, type: type) }
            return Self.hostTerms(host.extractValue(body))
        }
        if isJSON {
            guard case .jsonb(let document) = value else { throw JedError("42804", "GIN value does not match jsonb operator class") }
            return try GinTerms.jsonIndex(document)
        }
        guard case .array(let array) = value else { throw JedError("42804", "GIN value does not match array operator class") }
        return try GinTerms.distinct(array.elements.filter { !$0.isNull }.map(elementTerm))
    }

    /// The posting prefixes a value's row carries (gin.md §4, format v64): an
    /// array element term behind the category byte 0x00, and the empty item
    /// 0x02 for an array with no element at all. jsonb terms carry no category.
    func postingPrefixes(_ value: SQLValue) throws -> [[UInt8]] {
        if isJSON || host != nil { return try indexTerms(value) }
        if case .array(let array) = value, array.elements.isEmpty { return [GinTerms.emptyItem] }
        return try indexTerms(value).map { [0x00] + $0 }
    }

    /// A comparison operand may be a wider integer, decimal or float than the
    /// indexed element. An inexact conversion cannot equal any stored element.
    func queryTerm(_ value: SQLValue) throws -> [UInt8]? {
        guard !isJSON, !value.isNull else { return nil }
        guard let element else { return try elementTerm(value) }
        var converted = value
        if element.integerWidth != nil {
            let integer: Int64
            switch value {
            case .integer(let value): integer = value
            case .decimal(let value):
                let whole = try value.truncated()
                guard value.compare(to: whole) == 0, whole.compare(to: SQLDecimal(Int64.min)) >= 0,
                      whole.compare(to: SQLDecimal(Int64.max)) <= 0 else { return nil }
                integer = try whole.integerValue()
            default: return nil
            }
            guard element.admits(integer) else { return nil }
            converted = .integer(integer)
        } else if element == .decimal, case .integer(let integer) = value { converted = .decimal(SQLDecimal(integer)) }
        else if element == .f32, case .f64(let bits) = value {
            let wide = Double(bitPattern: bits), narrow = Float(wide)
            guard wide.isNaN || Double(narrow) == wide else { return nil }
            converted = .f32(narrow.bitPattern)
        } else if element == .f64, case .f32(let bits) = value { converted = .f64(Double(Float(bitPattern: bits)).bitPattern) }
        return try elementTerm(converted)
    }
}
