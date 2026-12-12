internal enum CatalogEntry: Sendable {
    case composite(CatalogComposite), sequence(CatalogSequence), collation(CatalogCollation)
    case table(CatalogTable), statistic(CatalogStatisticEntry), view(CatalogView)
    case enumType(CatalogEnum), domain(CatalogDomainType)
    case definition(CatalogDefinition)
}

internal struct CatalogStatisticEntry: Sendable {
    enum Body: Sendable {
        case summary(CatalogStatistics, mcv: Int, histogram: Int, terms: Int)
        case mcv(Int, CatalogStatistics.MCV)
        case histogram(Int, [UInt8])
        case term(Int, CatalogStatistics.Term)
    }
    var table: SQLText
    var column: Int
    var body: Body
}

/// Handwritten catalog entry bytes. Keys and framing belong to CatalogTree; type
/// graphs, references and statistics are checked after collecting the stream.
internal enum CatalogCodec {
    private static func short(_ text: SQLText, _ w: inout ByteWriter) throws {
        try count(text.utf8.count, &w); w.append(text.utf8)
    }
    private static func long(_ text: SQLText, _ w: inout ByteWriter) throws {
        guard text.utf8.count <= UInt32.max else { throw JedError("0A000", "catalog text exceeds its length field") }
        w.u32(UInt32(text.utf8.count)); w.append(text.utf8)
    }
    private static func count(_ value: Int, _ w: inout ByteWriter) throws {
        guard value >= 0, value <= UInt16.max else { throw JedError("0A000", "catalog field exceeds its length limit") }
        w.u16(UInt16(value))
    }
    private static func short(_ r: inout ByteReader) throws -> SQLText { try r.text(Int(r.u16())) }
    private static func long(_ r: inout ByteReader) throws -> SQLText { try r.text(Int(r.u32())) }
    private static func reference(_ value: PageReference, _ encrypted: Bool, _ w: inout ByteWriter) throws {
        guard value.tag.count == (encrypted ? 16 : 0), value.index != 0 || value.tag.allSatisfy({ $0 == 0 }) else {
            throw JedError.corruption("invalid catalog root tag")
        }
        w.u32(value.index); w.append(value.tag)
    }
    private static func reference(_ r: inout ByteReader, _ encrypted: Bool) throws -> PageReference {
        let index = try r.u32(), tag = encrypted ? Array(try r.take(16)) : []
        guard index != 0 || tag.allSatisfy({ $0 == 0 }) else { throw JedError.corruption("nonzero tag on absent catalog root") }
        return PageReference(index, tag: tag)
    }
    /// The rest of a type reference after its code (format.md *Type reference*, v74).
    private static func typeRest(_ use: CatalogTypeUse, _ type: CatalogType, _ dir: TypeDirectory, _ w: inout ByteWriter) throws {
        switch type {
        case .scalar(let scalar): w.u16(try dir.rank(scalar)); w.i32(use.packedTypmod)
        case .host(let host): w.u16(try dir.rank(host)); w.i32(use.hostTypmod ?? -1)
        case .composite(let name), .enumType(let name), .domain(let name): try short(name, &w)
        case .array(let element):
            guard element.code != 15, element.code != 17 else { throw JedError.corruption("invalid array element descriptor") }
            w.u8(element.code); try typeRest(use, element, dir, &w)
        case .range(let scalar):
            _ = try ValueCodec.rangeElement(.scalar(scalar)); w.u8(26); w.u16(try dir.rank(scalar)); w.i32(-1)
        }
    }
    private static func typeRest(_ code: UInt8, _ use: inout CatalogTypeUse, _ dir: TypeDirectory, _ r: inout ByteReader) throws -> CatalogType {
        switch code {
        case 26:
            let resolved = try dir.type(at: r.u16()), typmod = try r.i32()
            guard case .scalar(let scalar) = resolved else {
                guard typmod >= -1 else { throw JedError.corruption("a typmod below -1") }
                if typmod >= 0, case .host(let host) = resolved {
                    // A use stores in its typmod's class (layout-classes.md §13.7 7i).
                    if host.decimalIO, HostTypeReference.decimalModifier(typmod) == nil {
                        throw JedError.corruption("invalid decimal host typmod")
                    }
                    use.hostTypmod = typmod
                    return .host(host.forUse(typmod: typmod))
                }
                return resolved
            }
            let outer = use.type
            use.type = .scalar(scalar)
            try use.unpackTypmod(typmod)
            use.type = outer
            return .scalar(scalar)
        case 14: return .composite(try short(&r))
        case 21: return .enumType(try short(&r))
        case 22: return .domain(try short(&r))
        case 15:
            let code = try r.u8()
            guard [26, 14, 21, 22].contains(code) else { throw JedError.corruption("invalid array element descriptor") }
            let element = try typeRest(code, &use, dir, &r)
            return .array(element)
        case 17:
            guard try r.u8() == 26 else { throw JedError.corruption("invalid range element descriptor") }
            let type = try dir.scalar(at: r.u16())
            guard try r.i32() == -1, [ScalarType.i32, .i64, .decimal, .timestamp, .timestamptz, .date].contains(type) else {
                throw JedError.corruption("invalid range element descriptor")
            }
            return .range(type)
        default: throw JedError.corruption("invalid type reference code")
        }
    }
    private static func column(_ column: CatalogColumn, field: Bool, _ dir: TypeDirectory, _ w: inout ByteWriter) throws {
        try short(column.name, &w); w.u8(column.type.type.code)
        var flags: UInt8 = column.notNull ? (field ? 1 : 2) : 0
        if field { try typeRest(column.type, column.type.type, dir, &w) }
        else {
            switch column.defaultValue {
            case .constant: flags |= 4
            case .expression: flags |= 8
            case nil: break
            }
            if let always = column.identity { flags |= 16; if always { flags |= 32 } }
            if column.type.collation != nil { flags |= 64 }
            // v55: bit7 is_generated, always with bit3; the text takes the
            // expression-default slot.
            if column.generated != nil { flags |= 8 | 128 }
            if column.generatedVirtual { flags |= 1 }
        }
        w.u8(flags)
        if !field { try typeRest(column.type, column.type.type, dir, &w) }
        if !field {
            if let generated = column.generated {
                try short(generated.text, &w); w.u8(generated.hosts.isEmpty ? 0 : 1)
                if !generated.hosts.isEmpty { try hosts(generated.hosts, dir, &w) }
            }
            else {
                switch column.defaultValue {
                case .constant(let value): w.append(try ValueCodec.encode(value, type: column.type.resolve([:])))
                case .expression(let expression): try short(expression.text, &w)
                case nil: break
                }
            }
            if let collation = column.type.collation { try short(collation, &w) }
        }
    }
    private static func column(_ r: inout ByteReader, field: Bool, _ dir: TypeDirectory) throws -> CatalogColumn {
        let name = try short(&r), code = try r.u8()
        var type = CatalogTypeUse(.scalar(.i64))
        let raw: CatalogType, flags: UInt8
        if field { raw = try typeRest(code, &type, dir, &r); flags = try r.u8() }
        else { flags = try r.u8(); raw = try typeRest(code, &type, dir, &r) }
        type.type = raw
        var column = CatalogColumn(name: name, type: type, notNull: flags & (field ? 1 : 2) != 0)
        if field {
            guard flags & ~1 == 0 else { throw JedError.corruption("invalid composite field flags") }
            return column
        }
        let generated = flags & 128 != 0
        guard flags & 0x01 == 0 || generated, flags & 12 != 12,
              flags & 32 == 0 || flags & 16 != 0,
              !generated || (flags & 8 != 0 && flags & 20 == 0) else { throw JedError.corruption("invalid column flags") }
        switch raw {
        case .composite, .enumType:
            guard flags & ~138 == 0 else { throw JedError.corruption("invalid composite column flags") }
        case .host:
            guard flags & ~143 == 0 else { throw JedError.corruption("invalid host column flags") }
        case .domain:
            guard flags & ~202 == 0 else { throw JedError.corruption("invalid domain column flags") }
        case .array(let element):
            guard flags & ~203 == 0, flags & 64 == 0 || element == .scalar(.text) || element == .scalar(.bpchar),
                  (flags & 8 != 0) == generated else {
                throw JedError.corruption("invalid array column flags")
            }
        case .range:
            guard flags & ~139 == 0, (flags & 8 != 0) == generated else { throw JedError.corruption("invalid range column flags") }
        case .scalar(let scalar):
            guard flags & 64 == 0 || scalar == .text || scalar == .bpchar else { throw JedError.corruption("collation on a non-text column") }
            if flags & 16 != 0 {
                guard scalar.integerWidth != nil, flags & 10 == 10 else { throw JedError.corruption("invalid identity column") }
                column.identity = flags & 32 != 0
            }
        }
        if flags & 4 != 0 {
            let present = try r.u8()
            guard present <= 1 else { throw JedError.corruption("invalid catalog default value") }
            column.defaultValue = .constant(present == 1 ? .null : try ValueCodec.readBody(&r, type: type.resolve([:])))
        } else if flags & 8 != 0 {
            let text = CatalogExpression(try short(&r))
            if generated {
                let dependencies = try r.u8()
                column.generatedVirtual = flags & 1 != 0
                guard dependencies == 0 || (dependencies == 1 && !column.generatedVirtual) else {
                    throw JedError.corruption("invalid generated column flags")
                }
                column.generated = text
                if dependencies == 1 { column.generated?.hosts = try hosts(&r, dir) }
            } else { column.defaultValue = .expression(text) }
        }
        if flags & 64 != 0 { column.type.collation = try short(&r) }
        return column
    }
    static func hostOrder(_ a: CatalogHostDependency, _ b: CatalogHostDependency) -> Bool {
        if a.name != b.name { return a.name < b.name }
        let left = a.arguments.map(\.name), right = b.arguments.map(\.name)
        if left == right { return !a.sqlDefined && b.sqlDefined }
        return left.lexicographicallyPrecedes(right)
    }
    private static func hosts(_ values: [CatalogHostDependency], _ dir: TypeDirectory, _ w: inout ByteWriter) throws {
        try count(values.count, &w)
        for value in values.sorted(by: hostOrder) {
            try short(value.name, &w); try count(value.arguments.count, &w)
            for slot in value.arguments + [value.result] {
                switch slot {
                case .concrete(let type):
                    w.u8(26); try typeRest(CatalogTypeUse(type), type, dir, &w)
                case .spelling(let name): w.u8(27); try short(name, &w)
                }
            }
            try short(value.component, &w); w.u32(value.version)
            w.u8(value.sqlDefined ? 1 : 0); try count(value.roles.count, &w)
            for role in value.roles { try short(role, &w) }
        }
    }
    private static func signatureType(_ dir: TypeDirectory, _ r: inout ByteReader) throws -> CatalogType {
        guard try r.u8() == 26 else { throw JedError.corruption("invalid host dependency type reference") }
        let type = try dir.type(at: r.u16())
        guard try r.i32() == -1 else { throw JedError.corruption("a typmod in a host function signature") }
        return type
    }
    private static func hosts(_ r: inout ByteReader, _ dir: TypeDirectory) throws -> [CatalogHostDependency] {
        var output: [CatalogHostDependency] = []
        let count = Int(try r.u16())
        guard count > 0 else { throw JedError.corruption("empty host dependency list") }
        for _ in 0..<count {
            let name = try short(&r), arity = Int(try r.u16())
            var slots: [CatalogSignatureSlot] = [], concrete = false
            for _ in 0...arity {
                switch try r.u8() {
                case 26:
                    let type = try dir.type(at: r.u16())
                    guard try r.i32() == -1 else { throw JedError.corruption("typmod in function signature") }
                    slots.append(.concrete(type)); concrete = true
                case 27:
                    let spelling = try short(&r)
                    guard !spelling.utf8.isEmpty else { throw JedError.corruption("empty function slot") }
                    slots.append(.spelling(spelling))
                default: throw JedError.corruption("invalid function signature")
                }
            }
            let result = slots.removeLast(), component = try short(&r), version = try r.u32()
            let origin = try r.u8(), roles = Int(try r.u16())
            guard !name.utf8.isEmpty, !component.utf8.isEmpty, roles > 0,
                  origin == 0 || (origin == 1 && !concrete) else { throw JedError.corruption("invalid function dependency") }
            var value = CatalogHostDependency(name: name, arguments: slots, result: result, component: component,
                                              version: version, sqlDefined: origin == 1)
            for _ in 0..<roles {
                let role = try short(&r)
                guard value.roles.last.map({ $0 < role }) ?? true,
                      role.utf8.isEmpty || role.description == "::" || SQLLexer.isOperator(role.description) else {
                    throw JedError.corruption("invalid function binding role")
                }
                value.roles.append(role)
            }
            if let previous = output.last {
                guard hostOrder(previous, value) else { throw JedError.corruption("host dependencies are not uniquely ordered") }
            }
            output.append(value)
        }
        return output
    }
    private static func ordinals(_ values: [Int], _ w: inout ByteWriter) throws {
        try count(values.count, &w)
        for value in values { try count(value, &w) }
    }
    private static func ordinals(_ r: inout ByteReader) throws -> [Int] {
        let count = Int(try r.u16())
        var values: [Int] = []
        for _ in 0..<count { values.append(Int(try r.u16())) }
        return values
    }

    /// `definition` writes a v56 table definition: no index roots and no
    /// trailing root/row count, which live in the table state entry.
    static func encode(_ entry: CatalogEntry, encrypted: Bool, definition: Bool = false, directory: TypeDirectory) throws -> [UInt8] {
        var w = ByteWriter()
        switch entry {
        case .definition(let value): return value.body
        case .composite(let value):
            w.u8(1); try short(value.name, &w); try count(value.fields.count, &w)
            for field in value.fields { try column(field, field: true, directory, &w) }
        case .sequence(let value):
            w.u8(2); try short(value.name, &w)
            for number in [value.increment, value.minimum, value.maximum, value.start, value.cache, value.last] { w.i64(number) }
            w.u8((value.cycle ? 1 : 0) | (value.called ? 2 : 0) | (value.owner == nil ? 0 : 4))
            if let owner = value.owner { try short(owner.table, &w); try count(owner.column, &w) }
        case .collation(let value):
            w.u8(3); w.u8(value.isDefault ? 1 : 0)
            for text in [value.name, value.unicode, value.cldr, value.description] { try short(text, &w) }
        case .table(let value):
            w.u8(0); try short(value.name, &w); try count(value.columns.count, &w)
            for item in value.columns { try column(item, field: false, directory, &w) }
            try ordinals(value.primaryKey, &w); try count(value.checks.count, &w)
            for item in value.checks {
                try short(item.name, &w); try short(item.expression.text, &w); w.u8(item.hosts.isEmpty ? 0 : 1)
                if !item.hosts.isEmpty { try hosts(item.hosts, directory, &w) }
            }
            try count(value.indexes.count, &w)
            for item in value.indexes {
                try short(item.name, &w); try count(item.keys.count, &w)
                for key in item.keys {
                    switch key {
                    case .column(let ordinal): try count(ordinal, &w)
                    case .expression(let expression): w.u16(.max); try short(expression.text, &w)
                    }
                }
                let zoneFlag = item.dynamicZones || !item.zones.isEmpty
                let options = item.keyOptions.contains { $0 != 0 }
                let flags: UInt8 = (item.unique ? 1 : 0) | (item.predicate == nil ? 0 : 2) |
                    (item.hosts.isEmpty ? 0 : 4) | (zoneFlag ? 8 : 0) | (options ? 16 : 0) | (item.isConstraint ? 32 : 0)
                w.u8(flags | (item.opclasses.isEmpty ? 0 : 64)); w.u8(item.kind)
                for type in item.expressionTypes {
                    w.u8(type.code); try typeRest(CatalogTypeUse(type), type, directory, &w)
                }
                if !definition { try reference(item.root, encrypted, &w) }
                if let predicate = item.predicate { try short(predicate.text, &w) }
                if !item.hosts.isEmpty { try hosts(item.hosts, directory, &w) }
                if zoneFlag {
                    w.u8(item.dynamicZones ? 1 : 0); try count(item.zones.count, &w)
                    for zone in item.zones { try short(zone.name, &w); try short(zone.version, &w); w.u32(zone.checksum) }
                }
                if options {
                    guard item.keyOptions.count == item.keys.count else { throw JedError.corruption("index key-option count mismatch") }
                    w.append(item.keyOptions)
                }
                if !item.opclasses.isEmpty {
                    try count(item.opclasses.count, &w)
                    for dep in item.opclasses {
                        w.u8(26); w.u16(try directory.rank(dep.type)); w.i32(-1)
                        try short(dep.name, &w); try short(dep.component, &w); w.u32(dep.version)
                    }
                }
            }
            try count(value.foreignKeys.count, &w)
            for item in value.foreignKeys {
                try short(item.name, &w); try ordinals(item.columns, &w); try short(item.referencedTable, &w)
                try ordinals(item.referencedColumns, &w)
                w.u8(item.onDelete | (item.onUpdate << 3) | (item.matchFull ? 64 : 0))
            }
            try count(value.exclusions.count, &w)
            for item in value.exclusions {
                try short(item.name, &w); try short(item.index, &w); try count(item.elements.count, &w)
                for element in item.elements {
                    try count(element.column, &w); w.u8(element.strategy)
                    if let symbol = element.symbol, let type = element.operand {
                        try short(symbol, &w); w.u8(26); w.u16(try directory.rank(type)); w.i32(-1)
                    }
                }
            }
            if !definition { try reference(value.root, encrypted, &w); w.i64(value.rowCount) }
        case .statistic(let value): try writeStatistic(value, &w)
        case .enumType(let value):
            w.u8(8); try short(value.name, &w); w.u32(UInt32(value.labels.count))
            for label in value.labels {
                w.u8(UInt8(label.label.utf8.count)); w.append(label.label.utf8)
                w.u8(UInt8(label.sortKey.count)); w.append(label.sortKey)
            }
        case .domain(let value):
            w.u8(9); try short(value.name, &w)
            w.u8(value.base.type.code); try typeRest(value.base, value.base.type, directory, &w)
            w.u8((value.notNull == nil ? 0 : 1) | (value.defaultExpression == nil ? 0 : 2) | (value.base.collation == nil ? 0 : 4))
            if let name = value.notNull { try short(name, &w) }
            if let expression = value.defaultExpression { try short(expression.text, &w) }
            if let collation = value.base.collation { try short(collation, &w) }
            try count(value.checks.count, &w)
            for check in value.checks.sorted(by: { $0.name < $1.name }) {
                try short(check.name, &w)
                w.u8((check.notValid ? 1 : 0) | (check.expression.hosts.isEmpty ? 0 : 2))
                try short(check.expression.text, &w)
                if !check.expression.hosts.isEmpty { try hosts(check.expression.hosts, directory, &w) }
            }
        case .view(let value):
            w.u8(5); try short(value.name, &w); try count(value.columns.count, &w)
            for column in value.columns {
                try short(column.name, &w); w.u8(column.defaultText == nil ? 0 : 1)
                if let text = column.defaultText { try long(text, &w) }
            }
            try long(value.definition, &w); try count(value.dependencies.count, &w)
            for dep in value.dependencies {
                w.u8(dep.kind); try short(dep.name, &w); try count(dep.columns.count, &w)
                for column in dep.columns { try short(column, &w) }
            }
            w.u8(value.checkOption); w.u8((value.securityBarrier ? 1 : 0) | (value.securityInvoker ? 2 : 0)
                | (value.materialized ? 4 : 0) | (value.populated ? 8 : 0))
        }
        return w.bytes
    }

    static func decode(_ r: inout ByteReader, encrypted: Bool, definition: Bool = false, directory: TypeDirectory) throws -> CatalogEntry {
        switch try r.u8() {
        case 0: return .table(try readTable(&r, encrypted: encrypted, definition: definition, directory: directory))
        case 1:
            let name = try short(&r), count = Int(try r.u16())
            guard count > 0 else { throw JedError.corruption("empty composite definition") }
            var fields: [CatalogColumn] = []
            for _ in 0..<count { fields.append(try column(&r, field: true, directory)) }
            return .composite(CatalogComposite(name: name, fields: fields))
        case 2:
            let name = try short(&r), increment = try r.i64(), minimum = try r.i64(), maximum = try r.i64()
            let start = try r.i64(), cache = try r.i64(), last = try r.i64(), flags = try r.u8()
            guard flags & ~7 == 0, increment != 0, minimum < maximum, cache > 0,
                  start >= minimum, start <= maximum, last >= minimum, last <= maximum else {
                throw JedError.corruption("invalid sequence definition")
            }
            var sequence = CatalogSequence(name: name, increment: increment, minimum: minimum, maximum: maximum,
                start: start, cache: cache, last: last, cycle: flags & 1 != 0, called: flags & 2 != 0)
            if flags & 4 != 0 { sequence.owner = (try short(&r), Int(try r.u16())) }
            return .sequence(sequence)
        case 3:
            let flags = try r.u8()
            guard flags <= 1 else { throw JedError.corruption("invalid collation flags") }
            return .collation(CatalogCollation(name: try short(&r), isDefault: flags != 0, unicode: try short(&r), cldr: try short(&r), description: try short(&r)))
        case 4: return .statistic(try readStatistic(&r))
        case 8:
            let name = try short(&r), count = Int(try r.u32())
            var labels: [EnumLabel] = [], seen: Set<SQLText> = []
            for _ in 0..<count {
                let length = Int(try r.u8())
                guard length <= 63 else { throw JedError.corruption("an enum label over 63 bytes") }
                let label = try r.text(length), keyLength = Int(try r.u8())
                let key = Array(try r.take(keyLength))
                guard EnumSortKey.isValid(key), seen.insert(label).inserted,
                      labels.last.map({ EnumSortKey.less($0.sortKey, key) }) ?? true else {
                    throw JedError.corruption("invalid enum label or sort key")
                }
                labels.append(EnumLabel(label: label, sortKey: key))
            }
            return .enumType(CatalogEnum(name: name, labels: labels))
        case 9:
            let name = try short(&r), code = try r.u8()
            var base = CatalogTypeUse(.scalar(.i64))
            base.type = try typeRest(code, &base, directory, &r)
            let flags = try r.u8()
            guard flags & ~7 == 0 else { throw JedError.corruption("invalid domain flags") }
            if case .domain = base.type, base.packedTypmod != -1 { throw JedError.corruption("a domain base domain with a typmod") }
            var domain = CatalogDomainType(name: name, base: base)
            if flags & 1 != 0 { domain.notNull = try short(&r) }
            if flags & 2 != 0 { domain.defaultExpression = CatalogExpression(try short(&r)) }
            if flags & 4 != 0 { domain.base.collation = try short(&r) }
            let checks = Int(try r.u16())
            for _ in 0..<checks {
                let checkName = try short(&r), checkFlags = try r.u8()
                guard checkFlags & ~3 == 0, domain.checks.last.map({ $0.name < checkName }) ?? true,
                      checkName != domain.notNull else { throw JedError.corruption("invalid domain check") }
                var expression = CatalogExpression(try short(&r))
                if checkFlags & 2 != 0 { expression.hosts = try hosts(&r, directory) }
                domain.checks.append(.init(name: checkName, expression: expression, notValid: checkFlags & 1 != 0))
            }
            return .domain(domain)
        case 5:
            let name = try short(&r), count = Int(try r.u16())
            guard count > 0 else { throw JedError.corruption("empty view column list") }
            var columns: [CatalogView.Column] = []
            for _ in 0..<count {
                let name = try short(&r), flags = try r.u8()
                guard flags <= 1 else { throw JedError.corruption("invalid view column flags") }
                columns.append(.init(name: name, defaultText: flags == 1 ? try long(&r) : nil))
            }
            let definition = try long(&r), dependencies = Int(try r.u16())
            var deps: [CatalogView.Dependency] = []
            for _ in 0..<dependencies {
                let kind = try r.u8(), name = try short(&r), count = Int(try r.u16())
                guard kind <= 3, kind == 0 || count == 0 else { throw JedError.corruption("invalid view dependency kind") }
                var columns: [SQLText] = []
                for _ in 0..<count { columns.append(try short(&r)) }
                deps.append(.init(kind: kind, name: name, columns: columns))
            }
            let check = try r.u8(), flags = try r.u8()
            guard check <= 2, flags & ~15 == 0, flags & 8 == 0 || flags & 4 != 0,
                  flags & 4 == 0 || (check == 0 && flags & 3 == 0 && columns.allSatisfy { $0.defaultText == nil }) else {
                throw JedError.corruption("invalid view flags")
            }
            return .view(CatalogView(name: name, columns: columns, definition: definition, dependencies: deps,
                checkOption: check, securityBarrier: flags & 1 != 0, securityInvoker: flags & 2 != 0,
                materialized: flags & 4 != 0, populated: flags & 8 != 0))
        default: throw JedError.corruption("invalid catalog entry kind")
        }
    }

    private static func readTable(_ r: inout ByteReader, encrypted: Bool, definition: Bool, directory: TypeDirectory) throws -> CatalogTable {
        let name = try short(&r), count = Int(try r.u16())
        var columns: [CatalogColumn] = []
        for _ in 0..<count { columns.append(try column(&r, field: false, directory)) }
        var table = CatalogTable(name: name, columns: columns, root: PageReference(0))
        table.primaryKey = try ordinals(&r)
        guard Set(table.primaryKey).count == table.primaryKey.count, table.primaryKey.allSatisfy({ $0 < count }) else {
            throw JedError.corruption("invalid primary-key ordinals")
        }
        let checks = Int(try r.u16())
        for _ in 0..<checks {
            let name = try short(&r), expression = CatalogExpression(try short(&r)), flags = try r.u8()
            guard flags <= 1 else { throw JedError.corruption("invalid check flags") }
            table.checks.append(CatalogCheck(name: name, expression: expression, hosts: flags == 1 ? try hosts(&r, directory) : []))
        }
        let indexes = Int(try r.u16())
        for _ in 0..<indexes {
            let name = try short(&r), keys = Int(try r.u16())
            guard keys > 0 else { throw JedError.corruption("empty index key list") }
            var elements: [CatalogIndexKey] = []
            for _ in 0..<keys {
                let ordinal = Int(try r.u16())
                if ordinal == 65535 { elements.append(.expression(CatalogExpression(try short(&r)))) }
                else {
                    guard ordinal < count else { throw JedError.corruption("invalid index column ordinal") }
                    elements.append(.column(ordinal))
                }
            }
            let flags = try r.u8(), kind = try r.u8()
            let root = definition ? PageReference(0, tag: encrypted ? [UInt8](repeating: 0, count: 16) : []) : try reference(&r, encrypted)
            guard flags & 128 == 0, kind <= 2, kind != 0 || flags & 64 == 0, kind == 0 || flags & 17 == 0,
                  kind != 1 || flags & 15 == 0, flags & 32 == 0 || flags & 1 != 0 else {
                throw JedError.corruption("invalid index flags or kind")
            }
            var index = CatalogIndex(name: name, keys: elements, unique: flags & 1 != 0,
                isConstraint: flags & 32 != 0, kind: kind, root: root)
            for case .expression in elements where kind != 0 {
                guard kind == 2 else { throw JedError.corruption("GIN expression key") }
                let code = try r.u8()
                guard code == 26 || code == 17 else { throw JedError.corruption("invalid GiST expression type") }
                var descriptor = CatalogTypeUse(.scalar(.bytea))
                let type = try typeRest(code, &descriptor, directory, &r)
                descriptor.type = type
                guard descriptor.hostTypmod == nil, descriptor.packedTypmod == -1 else {
                    throw JedError.corruption("typmod on GiST expression")
                }
                do { _ = try GistOpclass(type: descriptor.resolve([:])) }
                catch { throw JedError.corruption("unsupported GiST expression result type") }
                index.expressionTypes.append(type)
            }
            if flags & 2 != 0 { index.predicate = CatalogExpression(try short(&r)) }
            if flags & 4 != 0 { index.hosts = try hosts(&r, directory) }
            if flags & 8 != 0 {
                let dynamic = try r.u8(), count = Int(try r.u16())
                guard dynamic <= 1, dynamic == 1 || count > 0 else { throw JedError.corruption("invalid timezone dependency list") }
                index.dynamicZones = dynamic != 0
                for _ in 0..<count {
                    let name = try short(&r), version = try short(&r), checksum = try r.u32()
                    guard !name.utf8.isEmpty, !version.utf8.isEmpty,
                          index.zones.last.map({ $0.name < name }) ?? true else { throw JedError.corruption("invalid timezone dependency identity or order") }
                    index.zones.append(CatalogZoneDependency(name: name, version: version, checksum: checksum))
                }
            }
            if flags & 16 != 0 {
                index.keyOptions = Array(try r.take(keys))
                guard index.keyOptions.allSatisfy({ $0 <= 3 }), index.keyOptions.contains(where: { $0 != 0 }) else {
                    throw JedError.corruption("invalid index key options")
                }
            }
            if flags & 64 != 0 {
                let count = Int(try r.u16())
                guard count > 0 && count <= keys else { throw JedError.corruption("invalid operator class count") }
                for _ in 0..<count {
                    guard case .host(let host) = try signatureType(directory, &r), kind != 2 || host.gist != nil else {
                        throw JedError.corruption("invalid operator class type")
                    }
                    let name = try short(&r), component = try short(&r), version = try r.u32()
                    guard !name.utf8.isEmpty, !component.utf8.isEmpty else { throw JedError.corruption("empty operator class identity") }
                    index.opclasses.append(.init(type: host, name: name, component: component, version: version))
                }
            }
            table.indexes.append(index)
        }
        let foreignKeys = Int(try r.u16())
        for _ in 0..<foreignKeys {
            let name = try short(&r), local = try ordinals(&r), parent = try short(&r), remote = try ordinals(&r), flags = try r.u8()
            guard !local.isEmpty, local.count == remote.count, local.allSatisfy({ $0 < count }),
                  flags & 128 == 0, flags & 7 <= 4, (flags >> 3) & 7 <= 4 else {
                throw JedError.corruption("invalid foreign key definition")
            }
            table.foreignKeys.append(CatalogForeignKey(name: name, columns: local, referencedTable: parent,
                referencedColumns: remote, onDelete: flags & 7, onUpdate: (flags >> 3) & 7, matchFull: flags & 64 != 0))
        }
        let exclusions = Int(try r.u16())
        for _ in 0..<exclusions {
            let name = try short(&r), index = try short(&r), elements = Int(try r.u16())
            guard elements > 0 else { throw JedError.corruption("empty exclusion constraint") }
            var keys: [CatalogExclusion.Element] = []
            for _ in 0..<elements {
                let column = Int(try r.u16()), strategy = try r.u8()
                guard column < count, strategy <= 2 else { throw JedError.corruption("invalid exclusion element") }
                var element = CatalogExclusion.Element(column: column, strategy: strategy)
                if strategy == 2 {
                    let symbol = try short(&r)
                    guard !symbol.utf8.isEmpty, case .host(let host) = try signatureType(directory, &r),
                          host.gist != nil, columns[column].type.type == .host(host) else {
                        throw JedError.corruption("invalid exclusion operator")
                    }
                    element.symbol = symbol; element.operand = host
                }
                keys.append(element)
            }
            table.exclusions.append(CatalogExclusion(name: name, index: index, elements: keys))
        }
        if !definition {
            table.root = try reference(&r, encrypted); table.rowCount = try r.i64()
            guard table.rowCount >= 0, (table.root.index == 0) == (table.rowCount == 0) else { throw JedError.corruption("table cardinality disagrees with its root") }
        }
        return table
    }

    private static func writeStatistic(_ value: CatalogStatisticEntry, _ w: inout ByteWriter) throws {
        w.u8(4)
        switch value.body {
        case .summary: w.u8(0)
        case .mcv: w.u8(1)
        case .histogram: w.u8(2)
        case .term: w.u8(3)
        }
        try short(value.table, &w); try count(value.column, &w)
        switch value.body {
        case .summary(let summary, let mcv, let histogram, let terms):
            w.u8((summary.stale ? 1 : 0) | (summary.distributionEligible ? 2 : 0) | (summary.termEligible ? 4 : 0))
            for number in [summary.analyzed, summary.nulls, summary.widthSum, summary.distinct] { w.i64(number) }
            w.u32(summary.sampleRows); w.u32(summary.sampleNonnull); try count(mcv, &w); try count(histogram, &w)
            if summary.termEligible { w.i64(summary.termOccurrences); w.i64(summary.untrackedTermRows); try count(terms, &w) }
        case .mcv(let ordinal, let item): try count(ordinal, &w); w.u32(item.frequency); try count(item.bytes.count, &w); w.append(item.bytes)
        case .histogram(let ordinal, let bytes): try count(ordinal, &w); try count(bytes.count, &w); w.append(bytes)
        case .term(let ordinal, let item): try count(ordinal, &w); w.i64(item.count); try count(item.bytes.count, &w); w.append(item.bytes)
        }
    }

    private static func readStatistic(_ r: inout ByteReader) throws -> CatalogStatisticEntry {
        let kind = try r.u8(), table = try short(&r), column = Int(try r.u16())
        let body: CatalogStatisticEntry.Body
        if kind == 0 {
            let flags = try r.u8(), analyzed = try r.i64(), nulls = try r.i64(), width = try r.i64(), distinct = try r.i64()
            let sampled = try r.u32(), nonnull = try r.u32(), mcv = Int(try r.u16()), histogram = Int(try r.u16())
            guard flags & ~7 == 0, analyzed >= 0, nulls >= 0, nulls <= analyzed, width >= 0,
                  distinct >= 0, distinct <= analyzed - nulls, flags & 2 != 0 || distinct == 0,
                  sampled <= min(analyzed, 30_000), nonnull <= sampled, mcv <= 100,
                  histogram <= 101, histogram != 1, flags & 2 != 0 || (mcv == 0 && histogram == 0) else {
                throw JedError.corruption("invalid statistics summary")
            }
            var summary = CatalogStatistics(table: table, column: column, stale: flags & 1 != 0,
                distributionEligible: flags & 2 != 0, termEligible: flags & 4 != 0,
                analyzed: analyzed, nulls: nulls, widthSum: width, distinct: distinct, sampleRows: sampled, sampleNonnull: nonnull)
            var terms = 0
            if summary.termEligible {
                summary.termOccurrences = try r.i64(); summary.untrackedTermRows = try r.i64(); terms = Int(try r.u16())
                guard summary.termOccurrences >= 0, summary.untrackedTermRows >= 0,
                      summary.untrackedTermRows <= analyzed - nulls, terms <= 100 else { throw JedError.corruption("invalid term statistics summary") }
            }
            body = .summary(summary, mcv: mcv, histogram: histogram, terms: terms)
        } else {
            guard kind <= 3 else { throw JedError.corruption("invalid statistics entry kind") }
            let ordinal = Int(try r.u16()), frequency = kind == 1 ? try r.u32() : 0
            let termCount = kind == 3 ? try r.i64() : 0, length = Int(try r.u16())
            guard (1...128).contains(length) else { throw JedError.corruption("invalid statistics value length") }
            let bytes = Array(try r.take(length))
            switch kind {
            case 1: body = .mcv(ordinal, .init(frequency: frequency, bytes: bytes))
            case 2: body = .histogram(ordinal, bytes)
            default: body = .term(ordinal, .init(count: termCount, bytes: bytes))
            }
        }
        return CatalogStatisticEntry(table: table, column: column, body: body)
    }
}
