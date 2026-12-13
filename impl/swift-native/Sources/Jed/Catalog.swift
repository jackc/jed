import Synchronization

/// Catalog type references retain names until the complete type graph has been
/// collected. Stream name order is deliberately unrelated to dependency order.
internal indirect enum CatalogType: Sendable, Equatable {
    case scalar(ScalarType), composite(SQLText), array(CatalogType), range(ScalarType)
    case enumType(SQLText), domain(SQLText)
    /// A host type, resolved against the handle's registry when the type
    /// directory was read (host-types.md §8, §9).
    case host(HostTypeReference)
    var code: UInt8 {
        switch self {
        case .scalar, .host: 26
        case .composite: 14
        case .enumType: 21
        case .domain: 22
        case .array: 15
        case .range: 17
        }
    }
}

internal struct CatalogTypeUse: Sendable {
    var type: CatalogType
    var decimal: DecimalTypmod?
    var textLimit: Int?
    var temporal: TemporalTypmod?
    var collation: SQLText?
    /// A host type use's typmod (host-types.md §2.5).
    var hostTypmod: Int32?

    init(_ type: CatalogType) { self.type = type }
    func resolve(_ types: TypeNamespace) throws -> TypeDescriptor {
        func resolveType(_ raw: CatalogType) throws -> SQLType {
            switch raw {
            case .scalar(let type): return .scalar(type)
            case .composite(let name):
                guard let found = types[name] else { throw JedError.corruption("missing composite type") }
                return .composite(found)
            case .enumType(let name):
                guard let found = types.enums[name] else { throw JedError.corruption("missing enum type") }
                return .enumType(found)
            case .array(let element): return .array(try resolveType(element))
            case .host(let type): return .host(type)
            case .range(let element): return .range(.scalar(element))
            case .domain(let name):
                guard let found = types.domains[name] else { throw JedError.corruption("missing domain") }
                return found.erased.type
            }
        }
        if case .domain(let name) = type {
            guard let found = types.domains[name] else { throw JedError.corruption("missing domain") }
            var result = found.erased
            result.domain = .direct(name)
            if let collation { result.collation = collation }
            return result
        }
        if case .array(.domain(let name)) = type {
            guard let found = types.domains[name] else { throw JedError.corruption("missing domain") }
            var result = TypeDescriptor(.array(found.erased.type))
            result.decimal = found.erased.decimal; result.textLimit = found.erased.textLimit; result.temporal = found.erased.temporal; result.hostTypmod = found.erased.hostTypmod
            result.collation = collation ?? found.erased.collation
            result.domain = .element(name)
            return result
        }
        var result = TypeDescriptor(try resolveType(type))
        result.decimal = decimal; result.textLimit = textLimit
        result.temporal = temporal; result.collation = collation; result.hostTypmod = hostTypmod
        return result
    }
}

/// Structural service loading never parses SQL. The first ordinary use caches
/// either the AST or its absent result; every snapshot copy shares that outcome.
private final class CatalogExpressionCache: Sendable {
    private struct State { var attempted = false; var value: SQLExpression? }
    private let state = Mutex(State())
    func parsed(_ text: SQLText) -> SQLExpression? {
        state.withLock { state in
            if !state.attempted {
                state.value = try? SQLParser(utf8: text.utf8).parseExpressionOnly()
                state.attempted = true
            }
            return state.value
        }
    }
}
internal struct CatalogExpression: Sendable {
    let text: SQLText
    private let cache = CatalogExpressionCache()
    var hosts: [CatalogHostDependency] = []
    var parsed: SQLExpression? { cache.parsed(text) }
    init(_ text: SQLText) { self.text = text }
}

internal enum CatalogDefault: Sendable {
    case constant(SQLValue), expression(CatalogExpression)
}

internal struct CatalogColumn: Sendable {
    var name: SQLText
    var type: CatalogTypeUse
    var notNull = false
    var defaultValue: CatalogDefault?
    /// nil = ordinary, false = BY DEFAULT, true = ALWAYS.
    var identity: Bool?
    /// A stored generated column's expression (generated-columns.md §6). A
    /// generated column has no default.
    var generated: CatalogExpression?
    /// v62: a VIRTUAL generated column; its slot is always NULL.
    var generatedVirtual = false
}

internal struct CatalogDomainType: Sendable {
    var name: SQLText
    /// The base reference: a scalar with its typmod, a composite, enum,
    /// array, range, or another domain. Its collation is the domain's own.
    var base: CatalogTypeUse
    var notNull: SQLText?
    var defaultExpression: CatalogExpression?
    var checks: [DomainType.Check] = []
}

internal struct CatalogEnum: Sendable, Equatable {
    var name: SQLText
    var labels: [EnumLabel]
}

internal struct CatalogComposite: Sendable {
    var name: SQLText
    var fields: [CatalogColumn]
}

extension CatalogType {
    /// The name a host dependency signature sorts by.
    var typeName: String {
        switch self {
        case .scalar(let scalar), .range(let scalar): scalar.name
        case .host(let host): host.name
        case .composite(let name), .enumType(let name), .domain(let name): name.description
        case .array(let element): element.typeName + "[]"
        }
    }
    init(signature type: SQLType) {
        switch type {
        case .host(let host): self = .host(host)
        case .scalar(let scalar): self = .scalar(scalar)
        default: self = .scalar(.bytea)
        }
    }
}

/// Generic registrations and SQL-defined functions name their slots by
/// spelling. These slots do not consume a type-directory entry.
internal enum CatalogSignatureSlot: Equatable, Sendable {
    case concrete(CatalogType)
    case spelling(SQLText)
    init(_ type: SQLType) { self = .concrete(CatalogType(signature: type)) }
    var name: SQLText {
        switch self {
        case .concrete(let type): SQLText(validatedUTF8: Array(type.typeName.utf8))
        case .spelling(let name): name
        }
    }
}

internal struct CatalogHostDependency: Sendable, Equatable {
    var name: SQLText
    var arguments: [CatalogSignatureSlot]
    var result: CatalogSignatureSlot
    var component: SQLText
    var version: UInt32
    var sqlDefined = false
    var roles: [SQLText] = []
}

internal struct CatalogZoneDependency: Sendable {
    var name: SQLText
    var version: SQLText
    var checksum: UInt32
}

internal struct CatalogCheck: Sendable {
    var name: SQLText
    var expression: CatalogExpression
    var hosts: [CatalogHostDependency] = []
}

internal enum CatalogIndexKey: Sendable {
    case column(Int), expression(CatalogExpression)
}

internal struct CatalogIndex: Sendable {
    var name: SQLText
    var keys: [CatalogIndexKey]
    var unique = false
    var isConstraint = false
    var kind: UInt8 = 0
    var root: PageReference
    var predicate: CatalogExpression?
    var hosts: [CatalogHostDependency] = []
    var dynamicZones = false
    var zones: [CatalogZoneDependency] = []
    var keyOptions: [UInt8] = []
    /// v90 stores only expression descriptors, in key order.
    var expressionTypes: [CatalogType] = []
    struct OpclassDependency: Sendable {
        var type: HostTypeReference
        var name: SQLText
        var component: SQLText
        var version: UInt32
    }
    var opclasses: [OpclassDependency] = []

    func gistOpclasses(_ rowTypes: [TypeDescriptor]) throws -> [GistOpclass] {
        var descriptors = expressionTypes.makeIterator(), dependencies = opclasses.makeIterator()
        func resolve(_ type: TypeDescriptor) throws -> GistOpclass {
            if case .host(let reference) = type.type, reference.gist != nil {
                guard let dependency = dependencies.next(), dependency.type == reference else {
                    throw JedError.corruption("missing GiST operator class")
                }
                var op = try GistOpclass(type: type)
                // Stale indexes retain the same opaque bound codec. Admission
                // checks the recorded identity before invoking any routines.
                if let named = reference.gistClass(dependency.name) { op.host = named }
                return op
            }
            return try GistOpclass(type: type)
        }
        return try keys.map { key in
            switch key {
            case .column(let ordinal):
                guard rowTypes.indices.contains(ordinal) else { throw JedError.corruption("invalid GiST column") }
                return try resolve(rowTypes[ordinal])
            case .expression:
                guard let type = descriptors.next() else { throw JedError.corruption("missing GiST expression descriptor") }
                return try resolve(CatalogTypeUse(type).resolve([:]))
            }
        }
    }
}

internal struct CatalogForeignKey: Sendable {
    var name: SQLText
    var columns: [Int]
    var referencedTable: SQLText
    var referencedColumns: [Int]
    var onDelete: UInt8 = 0
    var onUpdate: UInt8 = 0
    var matchFull = false
}

internal struct CatalogExclusion: Sendable {
    struct Element: Sendable {
        var column: Int
        var strategy: UInt8
        var symbol: SQLText?
        var operand: HostTypeReference?
    }
    var name: SQLText
    var index: SQLText
    var elements: [Element]
}

internal struct CatalogTable: Sendable {
    /// Stored fields live in one copy-on-write box, so passing this value
    /// around costs one retain instead of a field-by-field copy.
    private final class Storage: @unchecked Sendable {
        var name: SQLText
        var columns: [CatalogColumn]
        var primaryKey: [Int]
        var checks: [CatalogCheck]
        var indexes: [CatalogIndex]
        var foreignKeys: [CatalogForeignKey]
        var exclusions: [CatalogExclusion]
        var root: PageReference
        var rowCount: Int64
        init(name: SQLText, columns: [CatalogColumn], primaryKey: [Int], checks: [CatalogCheck], indexes: [CatalogIndex], foreignKeys: [CatalogForeignKey], exclusions: [CatalogExclusion], root: PageReference, rowCount: Int64) {
            self.name = name
            self.columns = columns
            self.primaryKey = primaryKey
            self.checks = checks
            self.indexes = indexes
            self.foreignKeys = foreignKeys
            self.exclusions = exclusions
            self.root = root
            self.rowCount = rowCount
        }
        func copy() -> Storage {
            Storage(name: name, columns: columns, primaryKey: primaryKey, checks: checks, indexes: indexes, foreignKeys: foreignKeys, exclusions: exclusions, root: root, rowCount: rowCount)
        }
    }
    private var storage: Storage
    @inline(__always) private mutating func unique() {
        if !isKnownUniquelyReferenced(&storage) { storage = storage.copy() }
    }
    init(name: SQLText, columns: [CatalogColumn], primaryKey: [Int] = [], checks: [CatalogCheck] = [], indexes: [CatalogIndex] = [], foreignKeys: [CatalogForeignKey] = [], exclusions: [CatalogExclusion] = [], root: PageReference, rowCount: Int64 = 0) {
        storage = Storage(name: name, columns: columns, primaryKey: primaryKey, checks: checks, indexes: indexes, foreignKeys: foreignKeys, exclusions: exclusions, root: root, rowCount: rowCount)
    }
    var name: SQLText {
        get { storage.name }
        _modify { unique(); yield &storage.name }
    }
    var columns: [CatalogColumn] {
        get { storage.columns }
        _modify { unique(); yield &storage.columns }
    }
    var primaryKey: [Int] {
        get { storage.primaryKey }
        _modify { unique(); yield &storage.primaryKey }
    }
    var checks: [CatalogCheck] {
        get { storage.checks }
        _modify { unique(); yield &storage.checks }
    }
    var indexes: [CatalogIndex] {
        get { storage.indexes }
        _modify { unique(); yield &storage.indexes }
    }
    var foreignKeys: [CatalogForeignKey] {
        get { storage.foreignKeys }
        _modify { unique(); yield &storage.foreignKeys }
    }
    var exclusions: [CatalogExclusion] {
        get { storage.exclusions }
        _modify { unique(); yield &storage.exclusions }
    }
    var root: PageReference {
        get { storage.root }
        _modify { unique(); yield &storage.root }
    }
    var rowCount: Int64 {
        get { storage.rowCount }
        _modify { unique(); yield &storage.rowCount }
    }
}

internal struct CatalogSequence: Sendable {
    var name: SQLText
    var increment: Int64 = 1
    var minimum: Int64 = 1
    var maximum: Int64 = .max
    var start: Int64 = 1
    var cache: Int64 = 1
    var last: Int64 = 1
    var cycle = false
    var called = false
    var owner: (table: SQLText, column: Int)?
}

internal struct CatalogCollation: Sendable {
    var name: SQLText
    var isDefault = false
    var unicode: SQLText
    var cldr: SQLText
    var description: SQLText
}

internal struct CatalogStatistics: Sendable {
    struct MCV: Sendable { var frequency: UInt32; var bytes: [UInt8] }
    struct Term: Sendable { var count: Int64; var bytes: [UInt8] }
    var table: SQLText
    var column: Int
    var stale: Bool
    var distributionEligible: Bool
    var termEligible: Bool
    var analyzed: Int64
    var nulls: Int64
    var widthSum: Int64
    var distinct: Int64
    var sampleRows: UInt32
    var sampleNonnull: UInt32
    var termOccurrences: Int64 = 0
    var untrackedTermRows: Int64 = 0
    var mcv: [MCV] = []
    var histogram: [[UInt8]] = []
    var terms: [Term] = []
}

internal struct CatalogView: Sendable {
    struct Column: Sendable { var name: SQLText; var defaultText: SQLText? }
    struct Dependency: Sendable { var kind: UInt8; var name: SQLText; var columns: [SQLText] }
    var name: SQLText
    var columns: [Column]
    var definition: SQLText
    var dependencies: [Dependency]
    var checkOption: UInt8 = 0
    var securityBarrier = false
    var securityInvoker = false
    /// A materialized view's view half (materialized-views.md §5); its rows
    /// are the same-named table.
    var materialized = false
    var populated = false
}

extension CatalogImage {
    /// The materialized view named `name`, if any.
    func materializedView(_ name: SQLText) -> CatalogView? {
        views.first { $0.name == name && $0.materialized }
    }
    func isMaterializedTable(_ name: SQLText) -> Bool { materializedView(name) != nil }
    /// Removes views and, for a materialized one, its table half.
    mutating func removeViews(_ names: Set<SQLText>) -> [CatalogTable] {
        let halves = tables.filter { table in views.contains { $0.name == table.name && $0.materialized && names.contains($0.name) } }
        views.removeAll { names.contains($0.name) }
        let removed = Set(halves.map(\.name))
        tables.removeAll { removed.contains($0.name) }
        statistics.removeAll { removed.contains($0.table) }
        return halves
    }
}

extension DomainSnapshot {
    /// Forgets the stores of materialized table halves a view drop removed
    /// (materialized-views.md §9): a table no longer in the catalog.
    mutating func forgetDroppedMaterializedHalves(_ before: CatalogImage) {
        let kept = Set(catalog.tables.map(\.name))
        for table in before.tables where !kept.contains(table.name) && before.isMaterializedTable(table.name) {
            setTableStore(table.name, nil)
            for index in table.indexes { setIndexStore(index.name, nil); setGistTree(index.name, nil) }
        }
    }
}

internal struct CatalogImage: Sendable {
    var composites: [CatalogComposite] = []
    var enums: [CatalogEnum] = []
    var domains: [CatalogDomainType] = []
    var sequences: [CatalogSequence] = []
    var collations: [CatalogCollation] = []
    var tables: [CatalogTable] = []
    var statistics: [CatalogStatistics] = []
    var views: [CatalogView] = []
    var definitions: [CatalogDefinition] = []

    /// Resolve nominal identities without trusting file order. The catalog ID
    /// is supplied by the owning database; persisted bytes never select it.
    func resolvedTypes(catalogID: UInt64, borrowedTypes: TypeNamespace = [:]) throws -> TypeNamespace {
        guard borrowedTypes.isEmpty || composites.isEmpty else { throw JedError.corruption("borrowed and owned composite catalogs cannot be mixed") }
        var definitions: [SQLText: CatalogComposite] = [:], ids: [SQLText: UInt32] = [:]
        for (index, definition) in composites.sorted(by: { $0.name < $1.name }).enumerated() {
            guard borrowedTypes[definition.name] == nil, !definition.name.utf8.isEmpty, !definition.fields.isEmpty,
                  definitions.updateValue(definition, forKey: definition.name) == nil else {
                throw JedError.corruption("duplicate or empty composite definition")
            }
            ids[definition.name] = UInt32(index + 1)
        }
        var resolved = borrowedTypes, active: Set<SQLText> = [], depths: [SQLText: Int] = [:]
        try resolveEnumsAndDomains(catalogID: catalogID, into: &resolved)
        func visit(_ name: SQLText) throws {
            if resolved[name] != nil { return }
            guard let definition = definitions[name], active.insert(name).inserted else {
                throw JedError.corruption("dangling or cyclic composite type")
            }
            guard active.count <= 32 else { throw JedError.corruption("composite type graph exceeds nesting limit") }
            var names: Set<SQLText> = []
            var depth = 1
            for field in definition.fields {
                guard !field.name.utf8.isEmpty, names.insert(field.name).inserted else {
                    throw JedError.corruption("duplicate or empty composite field")
                }
                for dependency in compositeDependencies(field.type.type) {
                    try visit(dependency); depth = max(depth, 1 + depths[dependency]!)
                }
                if case .domain = field.type.type { try resolveDomainBases(into: &resolved, final: false) }
                if case .array(.domain) = field.type.type { try resolveDomainBases(into: &resolved, final: false) }
            }
            guard depth <= 32 else { throw JedError.corruption("composite type graph exceeds nesting limit") }
            depths[name] = depth
            let fields = try definition.fields.map {
                TypeField(name: $0.name, descriptor: try $0.type.resolve(resolved), notNull: $0.notNull)
            }
            resolved[name] = CompositeType(catalogID: catalogID, id: ids[name]!, name: name, fields: fields)
            active.remove(name)
        }
        for name in definitions.keys.sorted() { try visit(name) }
        try resolveDomainBases(into: &resolved)
        return resolved
    }

    /// Enum label tables first: composites, domains and tables name them.
    func resolveEnumsAndDomains(catalogID: UInt64, into resolved: inout TypeNamespace) throws {
        for definition in enums {
            guard resolved.composites[definition.name] == nil, resolved.enums[definition.name] == nil else {
                throw JedError.corruption("an enum shares a name with another type")
            }
            resolved.enums[definition.name] = EnumType(catalogID: catalogID, name: definition.name, labels: definition.labels)
        }
        try resolveDomainBases(into: &resolved, final: false)
    }

    /// The composite types a reference reaches, through arrays and domains.
    func compositeDependencies(_ type: CatalogType) -> [SQLText] {
        var seen: Set<SQLText> = []
        func walk(_ type: CatalogType) -> [SQLText] {
            switch type {
            case .composite(let name): return [name]
            case .array(let element): return walk(element)
            case .domain(let name):
                guard seen.insert(name).inserted, let definition = domains.first(where: { $0.name == name }) else { return [] }
                return walk(definition.base.type)
            default: return []
            }
        }
        return walk(type)
    }

    /// Resolves each domain to its erased base once its base is resolvable;
    /// the final pass requires every domain resolved.
    func resolveDomainBases(into resolved: inout TypeNamespace, final: Bool = true) throws {
        var pending = domains.filter { resolved.domains[$0.name] == nil }
        while !pending.isEmpty {
            var progressed = false
            for definition in pending {
                if case .domain(let base) = definition.base.type, resolved.domains[base] == nil { continue }
                guard let erased = try? definition.base.resolve(resolved) else { continue }
                var type = DomainType(name: definition.name, erased: erased)
                type.erased.domain = nil
                if case .domain(let base) = definition.base.type {
                    type.baseDomain = base
                    if definition.base.collation == nil { type.erased.collation = resolved.domains[base]!.erased.collation }
                }
                type.notNull = definition.notNull; type.defaultExpression = definition.defaultExpression
                type.checks = definition.checks
                type.elementDomain = erased.domain.flatMap { if case .element(let name) = $0 { name } else { nil } }
                resolved.domains[definition.name] = type
                progressed = true
            }
            pending = pending.filter { resolved.domains[$0.name] == nil }
            if !progressed { break }
        }
        if final && !pending.isEmpty { throw JedError.corruption("a dangling or cyclic domain base") }
    }
}
