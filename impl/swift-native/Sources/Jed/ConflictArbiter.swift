/// ON CONFLICT chooses one arbiter at resolution. Its probes are unmetered
/// validation against committed rows plus the caller's sequential overlay.
internal enum ConflictArbiter {
    case primary, index(Int), exclusion(Int), all

    static func resolve(_ syntax: SQLConflict, relation: MutationExecutor.Relation,
                        indexes: [StoredIndexPlan], exclusions: [ExclusionValidation],
                        resolver: ExpressionResolver) throws -> [ConflictArbiter] {
        if let name = syntax.constraint {
            guard relation.view == nil else { throw JedError("42704", "constraint does not exist on view: \(name)") }
            let primaryName = CatalogSQL.objectName(relation.table.name, label: "pkey")
            if !relation.table.primaryKey.isEmpty, name == primaryName { return [.primary] }
            if let index = indexes.firstIndex(where: { $0.index.name == name && $0.index.unique && $0.index.isConstraint }) { return [.index(index)] }
            if let exclusion = exclusions.firstIndex(where: { $0.definition.name == name }) {
                guard syntax.doNothing else { throw JedError("42809", "ON CONFLICT DO UPDATE not supported with exclusion constraints") }
                return [.exclusion(exclusion)]
            }
            throw JedError("42704", "constraint does not exist: \(name)")
        }
        if syntax.columns.isEmpty {
            guard syntax.doNothing else { throw JedError("42601", "ON CONFLICT DO UPDATE requires inference specification or constraint name") }
            return [.all]
        }
        struct Element { var column: Int?; var expression: ResolvedExpression?; var collation: SQLText?; var opclass: String? }
        var elements: [Element] = [], decorated = true
        let previousAggregate = resolver.resolveAggregate, previousWindow = resolver.resolveWindow
        resolver.resolveAggregate = AggregateQueryPlan.forbidden; resolver.resolveWindow = WindowQueryBuilder.forbidden
        defer { resolver.resolveAggregate = previousAggregate; resolver.resolveWindow = previousWindow }
        // A view's elements are written in its columns and denote their base
        // columns or read-only select items (views.md §15.7).
        func base(_ expression: ResolvedExpression) -> ResolvedExpression {
            guard let view = relation.view else { return expression }
            return view.baseExpression(expression)
        }
        // Names/decorations are resolved in list order; the index search runs
        // only after every element and the WHERE resolve.
        for item in syntax.columns {
            guard item.descending == nil, item.nullsFirst == nil else { throw noMatch() }
            var element = Element()
            if let syntax = item.expression {
                try CatalogExpressionPolicy.validate(syntax, isDefault: false)
                let resolved: ResolvedExpression = ConstantFolding.fold(base(try resolver.resolve(syntax)), unicode: resolver.unicode)
                if case .column(let index) = resolved.node { element.column = index } else { element.expression = resolved }
            } else {
                let visible = try relation.view?.column(item.name, position: item.position) ?? relation.column(item.name, position: item.position)
                if relation.view != nil {
                    let expression = base(ResolvedExpression(type: nil, node: .column(visible), position: 0))
                    if case .column(let index) = expression.node { element.column = index }
                    else { let folded: ResolvedExpression = ConstantFolding.fold(expression, unicode: resolver.unicode); element.expression = folded }
                } else { element.column = visible }
            }
            if let name = item.collation {
                if name.description != "C" { _ = try resolver.unicode.resolve(name) }
                element.collation = name
            }
            if let name = item.operatorClass {
                let spelling = name.description == "varchar_ops" ? "text_ops" : name.description
                guard classes.contains(spelling) else { throw JedError("42704", "operator class does not exist for access method btree: \(name)") }
                element.opclass = spelling
            }
            if let column = element.column {
                let type = relation.types[column]
                if let name = element.collation {
                    decorated = decorated && ExpressionCollation.collatable(type.type)
                        && (type.collation ?? SQLText(validatedUTF8: [67])) == name
                }
                if let requested = element.opclass { decorated = decorated && opclass(type.type) == requested }
            } else if let requested = element.opclass, let type = element.expression?.type?.type {
                decorated = decorated && opclass(type) == requested
            }
            elements.append(element)
        }
        var premise: ResolvedExpression?
        if let predicate = syntax.predicate {
            try CatalogExpressionPolicy.validate(predicate, isDefault: false)
            let resolvedPremise: ResolvedExpression = base(try resolver.resolve(predicate))
            let foldedPremise: ResolvedExpression = ConstantFolding.fold(resolvedPremise, unicode: resolver.unicode)
            premise = foldedPremise
        }
        guard decorated else { throw noMatch() }
        let wanted = Set(elements.compactMap(\.column))
        let expressions = elements.filter { $0.expression != nil }
        var result: [ConflictArbiter] = []
        if !relation.table.primaryKey.isEmpty, expressions.isEmpty, Set(relation.table.primaryKey) == wanted { result.append(.primary) }
        for ordinal in indexes.indices where indexes[ordinal].index.unique && indexes[ordinal].index.kind == 0 {
            let plan = indexes[ordinal].ordered
            var keyed: Set<Int> = [], keys: [(ResolvedExpression, TypeDescriptor)] = []
            for (position, key) in plan.index.keys.enumerated() {
                if case .column(let column) = key { keyed.insert(column) } else { keys.append((plan.keys[position], plan.types[position])) }
            }
            guard keyed == wanted else { continue }
            let elementsMatch = expressions.allSatisfy { element in
                keys.contains { key in
                    guard ExpressionIdentity.sameIndexKey(key.0, element.expression!) else { return false }
                    if let name = element.collation {
                        guard ExpressionCollation.collatable(key.1.type), (key.1.collation ?? SQLText(validatedUTF8: [67])) == name else { return false }
                    }
                    return true
                }
            }
            guard elementsMatch, keys.allSatisfy({ key in expressions.contains { ExpressionIdentity.sameIndexKey(key.0, $0.expression!) } }) else { continue }
            if let required = plan.predicate {
                guard let premise, PredicateImplication.implies([premise], predicate: required) else { continue }
            }
            result.append(.index(ordinal))
        }
        guard !result.isEmpty else { throw noMatch() }
        return result
    }
    private static func noMatch() -> JedError { JedError("42P10", "there is no unique or exclusion constraint matching the ON CONFLICT specification") }
    private static let classes: Set<String> = Set(GeneratedSpec.scalars.compactMap {
        if case .text(let value) = $0.metadata["btree_opclass"] { return value }; return nil
    } + ["array_ops", "range_ops", "record_ops", "enum_ops"])
    private static func opclass(_ type: SQLType) -> String? {
        switch type {
        case .scalar(let scalar):
            if let fact = GeneratedSpec.scalars.first(where: { $0.id == scalar.name }),
               case .text(let value) = fact.metadata["btree_opclass"] { return value }; return nil
        case .array: return "array_ops"
        case .range: return "range_ops"
        case .composite, .record: return "record_ops"
        case .enumType: return "enum_ops"
        case .host(let type): return type.name + "_ops"
        }
    }
    func key(_ values: [SQLValue], relation: MutationExecutor.Relation, indexes: [StoredIndexPlan],
             context: ExpressionContext) throws -> [UInt8]? {
        switch self {
        case .primary:
            var bytes: [UInt8] = []
            for column in relation.table.primaryKey {
                if values[column].isNull { return nil }
                bytes += try KeyEncoding.encode(values[column], type: relation.types[column], collatedKey: context.collatedKey)
            }
            return bytes
        case .index(let ordinal):
            guard let prefix = try indexes[ordinal].prefix({ values[$0] }), !prefix.hasNull else { return nil }
            return prefix.bytes
        case .all, .exclusion: return nil
        }
    }
    func existing(_ key: [UInt8], relation: MutationExecutor.Relation, indexes: [StoredIndexPlan],
                  snapshot: DomainSnapshot, vacated: Set<[UInt8]>) throws -> PackedRecord? {
        switch self {
        case .primary: return try vacated.contains(key) ? nil : relation.store.get(key)
        case .index(let ordinal):
            guard let store = snapshot.indexes[indexes[ordinal].index.name] else { throw JedError.corruption("missing arbiter index") }
            var cursor = store.cursor(lower: TreeBound(key), upper: OrderedIndexPlan.successor(key).map { TreeBound($0, inclusive: false) })
            defer { cursor.close() }
            while let record = try cursor.next() {
                let storageKey = Array(record.key.dropFirst(key.count))
                if !vacated.contains(storageKey) { return try relation.store.get(storageKey) }
            }
            return nil
        case .all, .exclusion: return nil
        }
    }
}
