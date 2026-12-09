/// Stable scalar codes from spec/fileformat/format.md. Containers are open types
/// and never become members of this enum.
public enum ScalarType: UInt8, CaseIterable, Sendable {
    case i16 = 1, i32 = 2, i64 = 3, text = 4, boolean = 5, decimal = 6
    case bytea = 7, uuid = 8, timestamp = 9, timestamptz = 10, interval = 11
    case f64 = 12, f32 = 13, date = 16, json = 18, jsonb = 19, jsonpath = 20
    /// The blank-padded character type (bpchar.md).
    case bpchar = 23
    /// Time of day, microseconds since midnight (time.md).
    case time = 24

    public var name: String {
        switch self {
        case .i16: "i16"
        case .i32: "i32"
        case .i64: "i64"
        case .text: "text"
        case .boolean: "boolean"
        case .decimal: "decimal"
        case .bytea: "bytea"
        case .uuid: "uuid"
        case .timestamp: "timestamp"
        case .timestamptz: "timestamptz"
        case .interval: "interval"
        case .f32: "f32"
        case .f64: "f64"
        case .date: "date"
        case .json: "json"
        case .jsonb: "jsonb"
        case .jsonpath: "jsonpath"
        case .bpchar: "bpchar"
        case .time: "time"
        }
    }

    public var integerWidth: Int? {
        switch self {
        case .i16: 2
        case .i32: 4
        case .i64: 8
        default: nil
        }
    }

    internal func admits(_ integer: Int64) -> Bool {
        switch self {
        case .i16: integer >= Int16.min && integer <= Int16.max
        case .i32: integer >= Int32.min && integer <= Int32.max
        case .i64: true
        default: false
        }
    }
}

public struct TypeField: Sendable, Equatable {
    public let name: SQLText
    public let descriptor: TypeDescriptor
    public let notNull: Bool
    public init(name: SQLText, descriptor: TypeDescriptor, notNull: Bool = false) {
        self.name = name
        self.descriptor = descriptor
        self.notNull = notNull
    }
}

/// Nominal identity is scoped to a database catalog, not the field list.
public struct CompositeType: Sendable, Equatable {
    public let catalogID: UInt64
    public let id: UInt32
    public let name: SQLText
    public let fields: [TypeField]
    public init(catalogID: UInt64, id: UInt32, name: SQLText, fields: [TypeField]) {
        self.catalogID = catalogID
        self.id = id
        self.name = name
        self.fields = fields
    }
    public static func == (lhs: CompositeType, rhs: CompositeType) -> Bool {
        lhs.catalogID == rhs.catalogID && lhs.id == rhs.id
    }
}

/// One label of an enum type: its text and its immutable sort key (enum.md §3).
public struct EnumLabel: Sendable, Equatable {
    public let label: SQLText
    public let sortKey: [UInt8]
    public init(label: SQLText, sortKey: [UInt8]) { self.label = label; self.sortKey = sortKey }
}

/// A user-defined enum type (enum.md). Identity is the catalog and the name;
/// the label table may grow through ALTER TYPE ... ADD VALUE.
public struct EnumType: Sendable, Equatable {
    public let catalogID: UInt64
    public let name: SQLText
    public let labels: [EnumLabel]
    public init(catalogID: UInt64, name: SQLText, labels: [EnumLabel]) {
        self.catalogID = catalogID; self.name = name; self.labels = labels
    }
    public static func == (lhs: EnumType, rhs: EnumType) -> Bool {
        lhs.catalogID == rhs.catalogID && lhs.name == rhs.name
    }
    var descriptor: TypeDescriptor { TypeDescriptor(.enumType(self)) }
    func label(_ text: SQLText) -> EnumLabel? { labels.first { $0.label == text } }
    func label(sortKey: some Collection<UInt8>) -> EnumLabel? { labels.first { $0.sortKey.elementsEqual(sortKey) } }
    func input(_ text: SQLText) throws -> SQLValue {
        guard let found = label(text) else {
            throw JedError("22P02", "invalid input value for enum \(name): \"\(text)\"")
        }
        return .enumValue(SQLEnumValue(label: found.label, sortKey: found.sortKey))
    }
}

/// Scalar types do not need a heap box. Recursive and large descriptors retain
/// indirection; field lists already have their own shared array storage.
public enum SQLType: Sendable, Equatable {
    case scalar(ScalarType)
    indirect case composite(CompositeType)
    indirect case array(SQLType)
    indirect case range(SQLType)
    case record([TypeField])
    indirect case enumType(EnumType)
    /// A host-registered type (host-types.md); identity is the name.
    case host(HostTypeReference)

    public var name: String {
        switch self {
        case .scalar(let type): type.name
        case .composite(let type): type.name.description
        case .array(let element): element.name + "[]"
        case .record: "record"
        case .enumType(let type): type.name.description
        case .host(let type): type.name
        case .range(let element):
            switch element {
            case .scalar(.i32): "i32range"
            case .scalar(.i64): "i64range"
            case .scalar(.decimal): "numrange"
            case .scalar(.timestamp): "tsrange"
            case .scalar(.timestamptz): "tstzrange"
            case .scalar(.date): "daterange"
            default: "range<\(element.name)>"
            }
        }
    }
}

public struct DecimalTypmod: Sendable, Equatable {
    public let precision: Int
    public let scale: Int
    public init(precision: Int, scale: Int) throws {
        guard (1...1000).contains(precision), (-1000...1000).contains(scale) else {
            throw JedError("22023", "invalid decimal precision or scale")
        }
        self.precision = precision
        self.scale = scale
    }
}

public struct TemporalTypmod: Sendable, Equatable {
    public let fields: UInt8
    public let precision: UInt8?
    public init(fields: UInt8 = 0, precision: UInt8? = nil) throws {
        guard fields <= 13, precision == nil || precision! <= 6 else {
            throw JedError("22023", "invalid temporal type modifier")
        }
        self.fields = fields
        self.precision = precision
    }
}

internal enum DomainUse: Sendable, Equatable {
    case direct(SQLText), element(SQLText)
}

public struct TypeDescriptor: Sendable, Equatable {
    public let type: SQLType
    public var decimal: DecimalTypmod?
    public var textLimit: Int?
    public var temporal: TemporalTypmod?
    public var collation: SQLText?
    /// Where a domain was declared (domain.md §2): the domain is erased from
    /// `type`, and this records the use whose check plan an assignment runs.
    internal var domain: DomainUse?
    /// A host type use's (or a host array element's) typmod (host-types.md §2.5).
    public var hostTypmod: Int32?
    public init(_ type: SQLType) { self.type = type }
}
