/// The database's user-defined types by name (composite.md, enum.md, domain.md):
/// one shared namespace. Subscripting reads the composite types, which most
/// callers want; enum and domain types are separate maps.
internal struct TypeNamespace: Sendable, ExpressibleByDictionaryLiteral {
    var composites: [SQLText: CompositeType]
    var enums: [SQLText: EnumType] = [:]
    var domains: [SQLText: DomainType] = [:]

    init(composites: [SQLText: CompositeType] = [:], enums: [SQLText: EnumType] = [:], domains: [SQLText: DomainType] = [:]) {
        self.composites = composites; self.enums = enums; self.domains = domains
    }
    init(dictionaryLiteral elements: (SQLText, CompositeType)...) {
        composites = Dictionary(uniqueKeysWithValues: elements)
    }
    subscript(name: SQLText) -> CompositeType? {
        get { composites[name] }
        set { composites[name] = newValue }
    }
    var isEmpty: Bool { composites.isEmpty && enums.isEmpty && domains.isEmpty }
    var count: Int { composites.count }
    var keys: Dictionary<SQLText, CompositeType>.Keys { composites.keys }
    var values: Dictionary<SQLText, CompositeType>.Values { composites.values }
    mutating func merge(_ other: TypeNamespace) {
        composites.merge(other.composites) { current, _ in current }
        enums.merge(other.enums) { current, _ in current }
        domains.merge(other.domains) { current, _ in current }
    }
    func contains(name: SQLText) -> Bool { composites[name] != nil || enums[name] != nil || domains[name] != nil }
}
