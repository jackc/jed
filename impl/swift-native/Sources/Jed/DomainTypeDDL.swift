/// CREATE DOMAIN, ALTER DOMAIN, DROP DOMAIN (domain.md §1, §5, §6).
internal enum DomainTypeDDL {
    private static func duplicate(_ constraint: SQLText, _ domain: SQLText) -> JedError {
        JedError("42710", "constraint \"\(constraint)\" for domain \"\(domain)\" already exists")
    }
    private static func missing(_ constraint: SQLText, _ domain: SQLText) -> JedError {
        JedError("42704", "constraint \"\(constraint)\" of domain \"\(domain)\" does not exist")
    }
    private static func text(_ value: String) -> SQLText { SQLText(validatedUTF8: Array(value.utf8)) }

    static func typeNameTaken(_ name: SQLText, snapshot: DomainSnapshot) -> Bool {
        snapshot.types.contains(name: name) || TypeRules.scalar(named: name) != nil || HostScope.type(name) != nil
            || GeneratedSpec.ranges.contains(where: { $0.id == name.description || $0.aliases.contains(name.description) })
    }

    // MARK: CREATE DOMAIN

    static func create(_ definition: SQLCreateDomain, source: SQLText, snapshot: inout DomainSnapshot,
                       settings: SessionSettings, context: ExpressionContext) throws {
        guard settings.targetDomain == DomainNames.main else { throw JedError("0A000", "domains must be created in the main database") }
        let name = try CatalogDomain.name(definition.name, settings: settings)
        try CatalogSQL.reserved(name, kind: "type")
        guard !typeNameTaken(name, snapshot: snapshot) else { throw JedError("42710", "type \"\(name)\" already exists") }
        let declared = try TypeRules.resolve(definition.base, composites: snapshot.types)
        var base = try CatalogSQL.typeUse(declared)
        base.collation = nil
        var domain = CatalogDomainType(name: name, base: base)
        if case .direct(let baseName) = declared.domain, let baseDomain = snapshot.types.domains[baseName] {
            // A domain over a domain copies its base's default as of now and
            // inherits its collation (domain.md §1).
            domain.defaultExpression = baseDomain.defaultExpression
            domain.base.collation = snapshot.catalog.domains.first { $0.name == baseName }?.base.collation
        }
        var erased = declared; erased.domain = nil
        if definition.collations.count > 1 { throw JedError("42601", "multiple COLLATE clauses not allowed") }
        if let collation = definition.collations.first {
            guard ExpressionCollation.collatable(erased.type) else {
                throw JedError("42804", "collations are not supported by type \(erased.type.name)")
            }
            _ = try settings.environment.unicode.resolve(collation)
            domain.base.collation = collation
        }
        erased.collation = domain.base.collation
        if definition.defaults.count > 1 { throw JedError("42601", "multiple default expressions") }
        if let expression = definition.defaults.first {
            domain.defaultExpression = try defaultExpression(expression, erased: erased, source: source,
                                                              snapshot: snapshot, settings: settings, context: context)
        }
        var sawNull = false, notNull: SQLText??
        var checks: [(SQLText?, SQLExpression)] = []
        for constraint in definition.constraints {
            switch constraint.kind {
            case .null:
                if notNull != nil { throw JedError("42601", "conflicting NULL/NOT NULL constraints") }
                sawNull = true
            case .notNull:
                if sawNull { throw JedError("42601", "conflicting NULL/NOT NULL constraints") }
                if notNull != nil { throw JedError("42P17", "redundant NOT NULL constraint definition") }
                notNull = .some(constraint.name)
            case .check(let expression):
                try validateCheck(expression, erased: erased, snapshot: snapshot, settings: settings, context: context)
                checks.append((constraint.name, expression))
            }
        }
        let explicit = Set(checks.compactMap(\.0))
        if let notNull {
            if let name = notNull { domain.notNull = name }
            else { domain.notNull = CatalogSQL.objectName(name, label: "not_null", taken: explicit) }
        }
        var taken = Set(domain.notNull.map { [$0] } ?? [])
        for (constraintName, expression) in checks {
            let chosen: SQLText
            if let constraintName {
                guard !taken.contains(constraintName) else { throw duplicate(constraintName, name) }
                chosen = constraintName
            } else { chosen = CatalogSQL.objectName(name, label: "check", taken: taken.union(explicit)) }
            taken.insert(chosen)
            domain.checks.append(.init(name: chosen, expression: try CatalogSQL.expression(expression, source: source)))
        }
        domain.checks.sort { $0.name < $1.name }
        var image = snapshot.catalog
        image.domains.append(domain)
        try snapshot.updateCatalog(image, schemaChanged: true)
    }

    private static func checkResolver(_ erased: TypeDescriptor, snapshot: DomainSnapshot, settings: SessionSettings,
                                      context: ExpressionContext) throws -> ExpressionResolver {
        let resolver = try CatalogDDL.resolver(snapshot: snapshot, settings: settings, context: context)
        var type = erased; type.domain = nil
        resolver.columns = [ExpressionColumn(name: text("value"), qualifier: nil, type: type, index: 0)]
        return resolver
    }

    static func validateCheck(_ expression: SQLExpression, erased: TypeDescriptor, snapshot: DomainSnapshot,
                              settings: SessionSettings, context: ExpressionContext) throws {
        try CatalogExpressionPolicy.validate(expression, isDefault: false)
        let resolver = try checkResolver(erased, snapshot: snapshot, settings: settings, context: context)
        let resolved = try resolver.resolve(expression, expected: TypeDescriptor(.scalar(.boolean)))
        guard resolved.type == nil || resolved.type?.type == .scalar(.boolean) else {
            throw JedError("42804", "argument of CHECK must be type boolean").at(expression.expressionLocation)
        }
        if !(try StoredExpressionDependencies.hosts([resolved], environment: settings.environment)).isEmpty {
            throw JedError("0A000", "a host function in a domain check is not supported")
        }
    }

    static func defaultExpression(_ expression: SQLExpression, erased: TypeDescriptor, source: SQLText, snapshot: DomainSnapshot,
                                  settings: SessionSettings, context: ExpressionContext) throws -> CatalogExpression {
        let resolver = try CatalogDDL.resolver(snapshot: snapshot, settings: settings, context: context)
        var type = erased; type.domain = nil
        let resolved = try CatalogDDL.defaultValue(expression, target: type, source: source, resolver: resolver, context: context)
        _ = resolved
        let checked = try AssignmentValues.resolve(expression, to: type, resolver: resolver, assignmentPosition: 0)
        if !(try StoredExpressionDependencies.hosts([checked], environment: settings.environment)).isEmpty {
            throw JedError("0A000", "a host function in a domain default is not supported")
        }
        return try CatalogSQL.expression(expression, source: source)
    }

    // MARK: ALTER DOMAIN

    private static func target(_ name: SQLText, image: CatalogImage, snapshot: DomainSnapshot) throws -> Int {
        if let index = image.domains.firstIndex(where: { $0.name == name }) { return index }
        if snapshot.types.contains(name: name) { throw JedError("42809", "\(name) is not a domain") }
        throw JedError("42704", "type \"\(name)\" does not exist")
    }

    static func alter(_ definition: SQLAlterDomain, source: SQLText, snapshot: inout DomainSnapshot,
                      settings: SessionSettings, context: ExpressionContext) throws {
        let name = try CatalogDomain.name(definition.name, settings: settings)
        var image = snapshot.catalog
        let index = try target(name, image: image, snapshot: snapshot)
        var domain = image.domains[index]
        guard let resolved = snapshot.types.domains[name] else { throw JedError("XX000", "domain is not resolved") }
        var erased = resolved.erased; erased.domain = resolved.elementDomain.map { .element($0) }
        switch definition.action {
        case .unsupported: throw JedError("0A000", "this form of ALTER DOMAIN is not supported")
        case .setDefault(let expression):
            domain.defaultExpression = try defaultExpression(expression, erased: erased, source: source,
                                                             snapshot: snapshot, settings: settings, context: context)
        case .dropDefault: domain.defaultExpression = nil
        case .dropNotNull: domain.notNull = nil
        case .setNotNull:
            guard domain.notNull == nil else { return }
            try refuseContainers(name, snapshot: snapshot, settings: settings)
            try scanNotNull(name, snapshot: snapshot, settings: settings, context: context)
            domain.notNull = CatalogSQL.objectName(name, label: "not_null", taken: Set(domain.checks.map(\.name)))
        case .addConstraint(let constraint):
            switch constraint.kind {
            case .null: return
            case .notNull:
                if constraint.notValid { throw JedError("0A000", "NOT NULL constraints cannot be marked NOT VALID") }
                guard domain.notNull == nil else { return }
                if let explicit = constraint.name, domain.checks.contains(where: { $0.name == explicit }) { throw duplicate(explicit, name) }
                try refuseContainers(name, snapshot: snapshot, settings: settings)
                try scanNotNull(name, snapshot: snapshot, settings: settings, context: context)
                domain.notNull = constraint.name ?? CatalogSQL.objectName(name, label: "not_null", taken: Set(domain.checks.map(\.name)))
            case .check(let expression):
                var taken = Set(domain.checks.map(\.name)); if let notNull = domain.notNull { taken.insert(notNull) }
                if let explicit = constraint.name, taken.contains(explicit) { throw duplicate(explicit, name) }
                var checkType = resolved.erased; checkType.domain = nil
                try validateCheck(expression, erased: checkType, snapshot: snapshot, settings: settings, context: context)
                let chosen = constraint.name ?? CatalogSQL.objectName(name, label: "check", taken: taken)
                let check = DomainType.Check(name: chosen, expression: try CatalogSQL.expression(expression, source: source), notValid: constraint.notValid)
                if !constraint.notValid {
                    try refuseContainers(name, snapshot: snapshot, settings: settings)
                    try scanCheck(name, check: check, snapshot: snapshot, settings: settings, context: context)
                }
                domain.checks.append(check)
                domain.checks.sort { $0.name < $1.name }
            }
        case .dropConstraint(let constraint, let ifExists):
            if domain.notNull == constraint { domain.notNull = nil }
            else if let found = domain.checks.firstIndex(where: { $0.name == constraint }) { domain.checks.remove(at: found) }
            else if ifExists { return }
            else { throw missing(constraint, name) }
        case .renameConstraint(let old, let new):
            let exists = domain.notNull == old || domain.checks.contains { $0.name == old }
            guard exists else { throw missing(old, name) }
            if domain.notNull == new || domain.checks.contains(where: { $0.name == new }) { throw duplicate(new, name) }
            if domain.notNull == old { domain.notNull = new }
            else if let found = domain.checks.firstIndex(where: { $0.name == old }) { domain.checks[found].name = new }
            domain.checks.sort { $0.name < $1.name }
        case .validateConstraint(let constraint):
            if domain.notNull == constraint { throw JedError("42809", "constraint \"\(constraint)\" of domain \"\(name)\" is not a check constraint") }
            guard let found = domain.checks.firstIndex(where: { $0.name == constraint }) else { throw missing(constraint, name) }
            guard domain.checks[found].notValid else { return }
            try refuseContainers(name, snapshot: snapshot, settings: settings)
            try scanCheck(name, check: domain.checks[found], snapshot: snapshot, settings: settings, context: context)
            domain.checks[found].notValid = false
        case .rename(let new):
            guard !typeNameTaken(new, snapshot: snapshot) else { throw JedError("42710", "type \"\(new)\" already exists") }
            try CatalogSQL.reserved(new, kind: "type")
            try refuseRename(name, image: image, snapshot: snapshot, settings: settings)
            domain.name = new
            image.domains[index] = domain
            rename(name, to: new, in: &image)
            try snapshot.updateCatalog(image, schemaChanged: true)
            for table in image.tables {
                guard var store = snapshot.tables[table.name] else { continue }
                store.refreshDomainNames(try table.columns.map { try $0.type.resolve(snapshot.types) })
                snapshot.setTableStore(table.name, store)
            }
            return
        }
        image.domains[index] = domain
        try snapshot.updateCatalog(image, schemaChanged: true)
    }

    private static func renamed(_ type: CatalogType, _ old: SQLText, _ new: SQLText) -> CatalogType {
        switch type {
        case .domain(let name) where name == old: return .domain(new)
        case .array(let element): return .array(renamed(element, old, new))
        default: return type
        }
    }
    private static func rename(_ old: SQLText, to new: SQLText, in image: inout CatalogImage) {
        for table in image.tables.indices {
            for column in image.tables[table].columns.indices {
                image.tables[table].columns[column].type.type = renamed(image.tables[table].columns[column].type.type, old, new)
            }
        }
        for composite in image.composites.indices {
            for field in image.composites[composite].fields.indices {
                image.composites[composite].fields[field].type.type = renamed(image.composites[composite].fields[field].type.type, old, new)
            }
        }
        for domain in image.domains.indices { image.domains[domain].base.type = renamed(image.domains[domain].base.type, old, new) }
    }

    /// RENAME TO is 0A000 while a view or a stored expression names the domain
    /// as a type (domain.md §5).
    private static func refuseRename(_ name: SQLText, image: CatalogImage, snapshot: DomainSnapshot, settings: SessionSettings) throws {
        if image.views.contains(where: { $0.dependencies.contains { $0.kind == 3 && $0.name == name } }) {
            throw JedError("0A000", "cannot rename type \(name) because a view depends on it")
        }
        if let dependent = StoredTypeReferences.firstDependent(on: [name], image: image, temporary: temporaryImage(settings)) {
            throw JedError("0A000", "cannot rename type \(name) because \(dependent) uses it")
        }
    }
    static func temporaryImage(_ settings: SessionSettings) -> CatalogImage? {
        settings.domains?.snapshots[DomainNames.temporary]?.catalog
    }

    // MARK: scans

    private struct Use { let snapshot: DomainSnapshot; let table: CatalogTable; let column: Int }

    /// The columns (main then temporary; tables by name, columns in order)
    /// whose use is `Direct(d')` with `name` in `d'`'s chain.
    private static func directUses(_ name: SQLText, snapshot: DomainSnapshot, settings: SessionSettings) throws -> [Use] {
        var result: [Use] = []
        var snapshots = [snapshot]
        if let temporary = settings.domains?.snapshots[DomainNames.temporary], settings.targetDomain != DomainNames.temporary { snapshots.append(temporary) }
        for owner in snapshots {
            for table in owner.catalog.tables.sorted(by: { $0.name < $1.name }) {
                for (ordinal, column) in table.columns.enumerated() {
                    guard case .domain(let declared) = column.type.type, reaches(declared, name, types: snapshot.types) else { continue }
                    result.append(Use(snapshot: owner, table: table, column: ordinal))
                }
            }
        }
        return result
    }
    private static func reaches(_ start: SQLText, _ target: SQLText, types: TypeNamespace) -> Bool {
        var current: SQLText? = start, steps = 0
        while let name = current, steps <= types.domains.count {
            if name == target { return true }
            current = types.domains[name]?.baseDomain; steps += 1
        }
        return false
    }
    /// Whether a declaration holds `target` inside an array or a composite.
    private static func contained(_ type: CatalogType, _ target: SQLText, image: CatalogImage, types: TypeNamespace, depth: Int) -> Bool {
        guard depth < 64 else { return false }
        switch type {
        case .array(let element):
            if case .domain(let name) = element, reaches(name, target, types: types) { return true }
            return contained(element, target, image: image, types: types, depth: depth + 1)
        case .composite(let name):
            guard let composite = image.composites.first(where: { $0.name == name }) else { return false }
            return composite.fields.contains { field in
                if case .domain(let declared) = field.type.type, reaches(declared, target, types: types) { return true }
                return contained(field.type.type, target, image: image, types: types, depth: depth + 1)
            }
        case .domain(let name):
            guard let domain = image.domains.first(where: { $0.name == name }) else { return false }
            return contained(domain.base.type, target, image: image, types: types, depth: depth + 1)
        default: return false
        }
    }
    private static func refuseContainers(_ name: SQLText, snapshot: DomainSnapshot, settings: SessionSettings) throws {
        var snapshots = [snapshot]
        if let temporary = settings.domains?.snapshots[DomainNames.temporary], settings.targetDomain != DomainNames.temporary { snapshots.append(temporary) }
        for owner in snapshots {
            for table in owner.catalog.tables.sorted(by: { $0.name < $1.name }) {
                for column in table.columns where contained(column.type.type, name, image: snapshot.catalog, types: snapshot.types, depth: 0) {
                    throw JedError("0A000", "cannot alter type \"\(name)\" because column \"\(table.name).\(column.name)\" uses it")
                }
            }
        }
    }
    private static func scan(_ use: Use, context: ExpressionContext, _ body: (SQLValue) throws -> Void) throws {
        guard let store = use.snapshot.tables[use.table.name] else { return }
        try ScanCost.charge(store, touched: [use.column], meter: context.meter)
        var cursor = store.cursor(); defer { cursor.close() }
        while let record = try cursor.next() {
            try context.meter.step(); context.meter.charge(1)
            let row = ScanRecord(record, types: store.tree.types, pager: store.tree.pool?.pager)
            try body(try row.value(use.column))
        }
    }
    private static func scanNotNull(_ name: SQLText, snapshot: DomainSnapshot, settings: SessionSettings, context: ExpressionContext) throws {
        for use in try directUses(name, snapshot: snapshot, settings: settings) {
            let column = use.table.columns[use.column].name
            try scan(use, context: context) { value in
                if value.isNull {
                    throw JedError("23502", "column \"\(column)\" of table \"\(use.table.name)\" contains null values")
                        .object(table: use.table.name, column: column)
                }
            }
        }
    }
    private static func scanCheck(_ name: SQLText, check: DomainType.Check, snapshot: DomainSnapshot,
                                  settings: SessionSettings, context: ExpressionContext) throws {
        guard let syntax = check.expression.parsed else { throw JedError("XX003", "domain check expression cannot be parsed") }
        guard let domain = snapshot.types.domains[name] else { return }
        let resolver = try checkResolver(domain.erased, snapshot: snapshot, settings: settings, context: context)
        let expression = try resolver.resolve(syntax, expected: TypeDescriptor(.scalar(.boolean)))
        for use in try directUses(name, snapshot: snapshot, settings: settings) {
            let column = use.table.columns[use.column].name
            try scan(use, context: context) { value in
                var row = context; row.column = { _ in value }
                if case .boolean(false) = try row.evaluate(expression) {
                    throw JedError("23514", "column \"\(column)\" of table \"\(use.table.name)\" contains values that violate the new constraint")
                        .object(table: use.table.name, constraint: check.name, column: column)
                }
            }
        }
    }

    // MARK: DROP DOMAIN

    /// Whether a declared type names one of `targets` directly or as an
    /// array element.
    static func references(_ type: CatalogType, _ targets: Set<SQLText>) -> Bool {
        switch type {
        case .domain(let name): targets.contains(name)
        case .array(let element): references(element, targets)
        default: false
        }
    }
}
