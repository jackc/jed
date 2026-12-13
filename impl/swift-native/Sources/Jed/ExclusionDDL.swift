extension CatalogDDL {
    struct ExclusionDefinition {
        let kind: UInt8
        let elements: [CatalogExclusion.Element]
        let predicate: CatalogExpression?
        let dependencies: IndexDependencies.Facts
        let opclasses: [CatalogIndex.OpclassDependency]
        var columns: [Int] { elements.map(\.column) }
        func index(_ name: SQLText, root: PageReference) -> CatalogIndex {
            var index = CatalogIndex(name: name, keys: columns.map(CatalogIndexKey.column), kind: kind, root: root, predicate: predicate)
            index.opclasses = opclasses
            index.hosts = dependencies.hosts; index.zones = dependencies.zones; index.dynamicZones = dependencies.dynamicZones
            return index
        }
    }
    static func exclusionDefinition(method: SQLText?, elements: [SQLExcludeElement], predicate: SQLExpression?,
                                    table: CatalogTable, source: SQLText, snapshot: DomainSnapshot,
                                    settings: SessionSettings, context: ExpressionContext) throws -> ExclusionDefinition {
        // A temporary table's GiST index keeps its tree on the temp snapshot (gist.md §4.2).
        guard !DomainNames.isAttachment(settings.targetDomain) else {
            throw JedError("0A000", "exclusion constraints on attached tables are not supported")
        }
        let kind: UInt8
        switch method?.description ?? "btree" {
        case "btree": kind = 0
        case "gist": kind = 2
        case "gin": throw JedError("0A000", "access method gin does not support exclusion constraints")
        default: throw JedError("42704", "access method does not exist: \(method!)")
        }
        for element in elements where GeneratedColumns.readsVirtual(element.expression, table: table) {
            throw GeneratedColumns.virtualUse("unique constraints")
        }
        if let predicate, GeneratedColumns.readsVirtual(predicate, table: table) { throw GeneratedColumns.virtualUse("unique constraints") }
        var resolved: [CatalogExclusion.Element] = [], opclasses: [CatalogIndex.OpclassDependency] = []
        var operators: [HostOperator] = [], expressions: [ResolvedExpression] = []
        for element in elements {
            guard case .column(let qualifier, let name) = element.expression.kind, qualifier == nil else {
                throw JedError("0A000", "exclusion expressions must be bare columns")
            }
            guard let column = table.columns.firstIndex(where: { $0.name == name }) else { throw JedError("42703", "column \(name) named in key does not exist") }
            if kind == 2, resolved.contains(where: { $0.column == column }) { throw JedError("42701", "column \(name) appears twice in exclusion constraint") }
            let type = try table.columns[column].type.resolve(snapshot.types)
            if let name = element.opclass {
                guard kind == 2, case .host(let host) = type.type, host.gistClass(name) != nil else {
                    throw JedError("42704", "operator class does not exist for this type and access method")
                }
            }
            let strategy: UInt8
            if kind == 0 {
                try KeyEncoding.validateType(type.type)
                guard element.op == "=" else { throw JedError("42809", "operator \(element.op) is not a commutative member of the btree operator family") }
                strategy = 1
            } else {
                if case .host(let reference) = type.type, let opclass = reference.gistClass(element.opclass) {
                    let key = CatalogExclusion.Element(column: column, strategy: 2, symbol: try SQLText(element.op), operand: reference)
                    if let op = try key.hostOperator(settings.environment, selected: opclass) { operators.append(op) }
                    opclasses.append(.init(type: reference, name: try SQLText(opclass.name), component: opclass.componentID ?? reference.componentID, version: opclass.version ?? reference.version))
                    resolved.append(key)
                    continue
                }
                switch element.op {
                case "&&":
                    guard case .range = type.type else { throw JedError("42704", "type \(type.type.name) has no GiST operator class accepting &&") }
                    _ = try GistOpclass(type: type); strategy = 0
                case "=":
                    if case .range = type.type { throw JedError("42704", "range has no GiST operator class accepting =") }
                    _ = try GistOpclass(type: type); strategy = 1
                default: throw JedError("0A000", "exclusion constraint operator \(element.op) is not supported yet")
                }
            }
            resolved.append(.init(column: column, strategy: strategy))
        }
        var stored: CatalogExpression?, dependencies = IndexDependencies.Facts()
        if let predicate {
            try CatalogExpressionPolicy.validate(predicate, isDefault: false)
            let resolver = try resolver(snapshot: snapshot, settings: settings, context: context, table: table)
            resolver.storageCollation = true
            let expression = try resolver.resolve(predicate, expected: TypeDescriptor(.scalar(.boolean)))
            guard expression.type == nil || expression.type?.type == .scalar(.boolean) else { throw JedError("42804", "argument of WHERE must be boolean").at(predicate.expressionLocation) }
            expressions.append(expression)
            dependencies = try IndexDependencies.resolve(expressions, environment: settings.environment)
            stored = try CatalogSQL.expression(predicate, source: source)
        }
        if !operators.isEmpty {
            dependencies.hosts = try StoredExpressionDependencies.hosts(expressions, environment: settings.environment, immutable: true, operators: operators)
        }
        return ExclusionDefinition(kind: kind, elements: resolved, predicate: stored, dependencies: dependencies, opclasses: opclasses)
    }
}

extension CatalogExclusion.Element {
    var gistStrategy: GistStrategy {
        if let symbol { return .host(symbol.description) }
        return strategy == 0 ? .overlaps : .equal
    }
    func hostOperator(_ environment: Environment, selected: HostGistOpclass? = nil) throws -> HostOperator? {
        guard let operand, let symbol = symbol?.description else { return nil }
        try operand.checkAvailable()
        let entry = environment.hosts.operators(symbol).first { $0.left.type == .host(operand) && $0.right.type == .host(operand) }
        guard symbol == "=" || entry != nil else { throw JedError("42883", "exclusion operator does not exist") }
        guard (selected ?? operand.gist)?.operators.contains(where: { $0.symbol == symbol && $0.right == operand.name }) == true,
              symbol == "=" || entry?.commutator == symbol else {
            throw JedError("42809", "exclusion operator is not a commutative member of the GiST operator class")
        }
        if let entry, environment.functions[Int(entry.function)].resultType != .scalar(.boolean) {
            throw JedError("42809", "exclusion operator must return boolean")
        }
        return entry
    }
}

extension CatalogTable {
    func exclusionOperators(_ index: SQLText, environment: Environment) throws -> [HostOperator] {
        guard let exclusion = exclusions.first(where: { $0.index == index }) else { return [] }
        var classes = (indexes.first { $0.name == index }?.opclasses ?? []).makeIterator()
        return try exclusion.elements.compactMap { element in
            let selected = element.operand?.gistClass(classes.next()?.name)
            return try element.hostOperator(environment, selected: selected)
        }
    }
}
