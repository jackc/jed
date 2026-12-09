/// Materialized views (spec/design/materialized-views.md): a view entry flagged
/// materialized (its definition and dependencies) plus a same-named table (its
/// rows). Reading one reads the table; a fill empties the table and runs
/// `INSERT INTO main.mv <body>`, so its rows, cost and errors are that INSERT's.
internal enum MaterializedViews {
    static let notPopulatedHint = "Use the REFRESH MATERIALIZED VIEW command."

    /// §1 Scope: a materialized view lives in main.
    static func mainName(_ name: SQLName, working: QueryDomains) throws -> SQLText {
        if let qualifier = name.database {
            if qualifier == DomainNames.temporary { throw JedError("0A000", "materialized views cannot be temporary") }
            if qualifier != DomainNames.main {
                _ = try working.snapshot(qualifier)
                throw JedError("0A000", "materialized views in attached databases are not supported")
            }
        }
        return name.name
    }

    // MARK: CREATE MATERIALIZED VIEW (§2)

    static func create(_ syntax: SQLCreateView, source: SQLText, working: inout QueryDomains,
                       settings: SessionSettings, context: ExpressionContext, parameters: [SQLValue],
                       requireWritable: (SQLText) throws -> Void, explainOnly: Bool = false) throws -> MutationResult {
        let result = MutationResult(command: "CREATE MATERIALIZED VIEW", meter: context.meter)
        guard let prepared = try prepare(syntax, source: source, working: working, settings: settings, context: context,
                                         parameters: parameters, requireWritable: requireWritable) else { return result }
        var snapshot = prepared.snapshot
        let name = prepared.name
        // §2 step 5: CREATE TABLE … AS's columns.
        let view = prepared.view
        guard syntax.columns.count <= prepared.columns.count else { throw JedError("42601", "too many column names were specified") }
        for index in prepared.columns.indices where ExpressionCollation.collatable(prepared.columns[index].type?.type) {
            _ = try prepared.collations[index].comparisonName()
        }
        var seen: Set<SQLText> = []
        for column in view.columns where !seen.insert(column.name).inserted { throw JedError("42701", "column \(column.name) specified more than once") }
        var columns: [CatalogColumn] = [], storedTypes: [TypeDescriptor] = []
        for index in prepared.columns.indices {
            var type = prepared.columns[index].type ?? TypeDescriptor(.scalar(.text))
            switch type.type {
            case .record, .array(.record): throw JedError("42P16", "column \(view.columns[index].name) has pseudo-type \(type.type.name)")
            case .scalar(.jsonpath), .array(.array), .array(.range):
                throw JedError("0A000", "a \(type.type.name) column is not supported")
            default: break
            }
            if ExpressionCollation.collatable(type.type) {
                let derived = prepared.collations[index].name
                type.collation = derived?.description == "C" ? nil : derived ?? snapshot.catalog.collations.first(where: \.isDefault)?.name
            }
            storedTypes.append(type)
            columns.append(CatalogColumn(name: view.columns[index].name, type: try CatalogSQL.typeUse(type)))
        }
        if explainOnly { return result }
        let table = CatalogTable(name: name, columns: columns, root: PageSealer.nullReference(snapshot.pool.codec))
        try CatalogDomain.validateTable(table, settings: settings, types: snapshot.types)
        var image = snapshot.catalog
        image.tables.append(table)
        var entry = view; entry.materialized = true; entry.populated = false
        image.views.append(entry)
        for column in columns {
            if let collationName = column.type.collation, !image.collations.contains(where: { $0.name == collationName }),
               let collation = try settings.environment.unicode.resolve(collationName) {
                image.collations.append(CatalogCollation(name: collationName, unicode: collation.unicodeVersion,
                    cldr: collation.cldrVersion, description: collation.description))
            }
        }
        try snapshot.updateCatalog(image, schemaChanged: true)
        snapshot.setTableStore(name, snapshot.emptyStore(types: storedTypes, primaryKey: []))
        working.snapshots[DomainNames.main] = snapshot
        if syntax.withData {
            let filled = try fill(name, working: &working, settings: settings, context: context, requireWritable: requireWritable)
            result.affected = filled.affected; result.hasAffectedRows = filled.hasAffectedRows
        }
        return result
    }

    struct Prepared {
        let snapshot: DomainSnapshot
        let name: SQLText
        let view: CatalogView
        let columns: [ResultColumn]
        let collations: [CollationDerivation]
    }

    /// §2 steps 1–4 (shared with EXPLAIN CREATE MATERIALIZED VIEW). nil when
    /// IF NOT EXISTS skips a taken name.
    static func prepare(_ syntax: SQLCreateView, source: SQLText, working: QueryDomains, settings: SessionSettings,
                        context: ExpressionContext, parameters: [SQLValue]?,
                        requireWritable: (SQLText) throws -> Void) throws -> Prepared? {
        try CatalogDomain.requireDDL(settings)
        if let parameters, !parameters.isEmpty { throw JedError("42601", "DDL takes no bind parameters") }
        let name = try mainName(syntax.name, working: working)
        try requireWritable(DomainNames.main)
        try CatalogSQL.reserved(name, kind: "materialized view")
        let snapshot = try working.snapshot(DomainNames.main)
        var scoped = settings; scoped.targetDomain = DomainNames.main; scoped.domains = working
        if WritableCTEPlan.extract(.query(syntax.query)) != nil {
            throw JedError("0A000", "materialized views must not use data-modifying statements in WITH")
        }
        var view = CatalogView(name: name, columns: [], definition: SQLText(validatedUTF8: []), dependencies: [])
        let definition = try ViewDefinition.prepare(syntax.query, source: source, snapshot: snapshot, settings: scoped, context: context) { columns in
            for (index, column) in columns.enumerated() {
                view.columns.append(.init(name: index < syntax.columns.count ? syntax.columns[index] : column.name))
            }
        }
        var plain = syntax; plain.materialized = false
        if try ViewDomain.created(plain, domains: working) == DomainNames.temporary {
            throw JedError("0A000", "materialized views must not use temporary tables or views")
        }
        if CatalogDomain.relations(snapshot.catalog, settings: scoped).contains(name) {
            if syntax.ifNotExists { return nil }
            throw JedError("42P07", "relation \"\(name)\" already exists")
        }
        view.definition = definition.definition; view.dependencies = definition.dependencies
        return Prepared(snapshot: snapshot, name: name, view: view, columns: definition.columns, collations: definition.collations)
    }

    // MARK: The fill (§3.1)

    /// Empties the table half (rows, index entries, rowid counter) and sets
    /// the populated flag.
    static func empty(_ name: SQLText, populated: Bool, snapshot: inout DomainSnapshot,
                      settings: SessionSettings, context: ExpressionContext) throws {
        guard let position = snapshot.catalog.tables.firstIndex(where: { $0.name == name }),
              let viewPosition = snapshot.catalog.views.firstIndex(where: { $0.name == name && $0.materialized }) else {
            throw JedError("XX000", "materialized view has no table half")
        }
        let table = snapshot.catalog.tables[position]
        let types = try snapshot.tableTypes(table)
        var image = snapshot.catalog
        image.tables[position].rowCount = 0
        image.views[viewPosition].populated = populated
        for statistic in image.statistics.indices where image.statistics[statistic].table == name { image.statistics[statistic].stale = true }
        try snapshot.updateCatalog(image, schemaChanged: true)
        snapshot.setTableStore(name, snapshot.emptyStore(types: types, primaryKey: []))
        for index in table.indexes {
            let plan = try StoredIndexPlan.resolve(table: table, index: index, snapshot: snapshot, settings: settings, context: context)
            let built = try plan.build([], snapshot: snapshot, netStaging: settings.options.maxQueryMemoryBytes > 0)
            snapshot.setIndexStore(index.name, built)
            try plan.rebuild(built, snapshot: &snapshot)
        }
    }

    /// Fills materialized view `name`: the 55000 of an unpopulated view its
    /// body reads, then empty, mark populated, and run the INSERT.
    static func fill(_ name: SQLText, working: inout QueryDomains, settings: SessionSettings,
                     context: ExpressionContext, requireWritable: (SQLText) throws -> Void) throws -> MutationResult {
        var snapshot = try working.snapshot(DomainNames.main)
        guard let view = snapshot.catalog.materializedView(name) else { throw JedError("XX000", "materialized view does not exist") }
        let query = try ViewDefinition.query(view)
        try requirePopulated(.query(query), domains: try working.viewScope(owner: DomainNames.main))
        try empty(name, populated: true, snapshot: &snapshot, settings: settings, context: context)
        working.snapshots[DomainNames.main] = snapshot
        var filling = settings
        filling.domains = working; filling.targetDomain = DomainNames.main
        filling.privileges = settings.privileges.withTableAccess()
        filling.fillingMaterializedView = name
        let insert = SQLInsert(table: SQLName(database: DomainNames.main, name: name, span: SQLSourceSpan(byteStart: 0, byteEnd: 0, position: 1)),
                               source: .query(query))
        let oldPendingBase = context.meter.pendingDomainBase, oldPendingExcluded = context.meter.pendingDomainExcluded
        context.meter.pendingDomainBase = working.pendingBytes - snapshot.pendingBytes
        context.meter.pendingDomainExcluded = false
        defer { context.meter.pendingDomainBase = oldPendingBase; context.meter.pendingDomainExcluded = oldPendingExcluded }
        let insertion = try MutationExecutor.prepareInsert(insert, snapshot: snapshot, settings: filling, context: context)
        let result = try MutationExecutor.executeInsert(insertion, snapshot: &snapshot, context: context, parameters: [])
        working.snapshots[DomainNames.main] = snapshot
        return result
    }

    // MARK: REFRESH MATERIALIZED VIEW (§3.2)

    static func refresh(_ syntax: SQLRefreshMaterializedView, working: inout QueryDomains, settings: SessionSettings,
                        context: ExpressionContext, parameters: [SQLValue],
                        requireWritable: (SQLText) throws -> Void) throws -> MutationResult {
        try CatalogDomain.requireDDL(settings)
        do { try requireWritable(DomainNames.main) }
        catch let error as JedError where error.code == "25006" {
            throw JedError("25006", "cannot execute REFRESH MATERIALIZED VIEW in a read-only transaction")
        }
        if !parameters.isEmpty { throw JedError("42601", "DDL takes no bind parameters") }
        let name = try target(syntax.name, working: working)
        var snapshot = try working.snapshot(DomainNames.main)
        guard let view = snapshot.catalog.materializedView(name),
              let table = snapshot.catalog.tables.first(where: { $0.name == name }) else { throw JedError("XX000", "materialized view does not exist") }
        _ = try ViewDefinition.query(view)
        if syntax.concurrently {
            guard view.populated else { throw JedError("0A000", "CONCURRENTLY cannot be used when the materialized view is not populated") }
            guard syntax.withData else { throw JedError("42601", "CONCURRENTLY and WITH NO DATA options cannot be used together") }
            let qualifying = table.indexes.contains { index in
                index.unique && index.kind == 0 && index.predicate == nil && !index.keys.isEmpty
                    && index.keys.allSatisfy { if case .column = $0 { return true }; return false }
            }
            guard qualifying else {
                throw JedError("55000", "cannot refresh materialized view \"\(name)\" concurrently")
                    .hinted("Create a unique index with no WHERE clause on one or more columns of the materialized view.")
            }
        }
        let result = MutationResult(command: "REFRESH MATERIALIZED VIEW", meter: context.meter)
        if !syntax.withData {
            try empty(name, populated: false, snapshot: &snapshot, settings: settings, context: context)
            working.snapshots[DomainNames.main] = snapshot
            return result
        }
        let filled = try fill(name, working: &working, settings: settings, context: context, requireWritable: requireWritable)
        filled.close()
        return result
    }

    /// §3.2 step 2: the materialized view a REFRESH names.
    static func target(_ name: SQLName, working: QueryDomains) throws -> SQLText {
        if SystemRelationPlan.contains(name.name) { throw JedError("42809", "\"\(name.name)\" is not a table or materialized view") }
        if let qualifier = name.database, qualifier != DomainNames.main {
            if qualifier == DomainNames.temporary { throw JedError("0A000", "materialized views cannot be temporary") }
            _ = try working.snapshot(qualifier)
            throw JedError("0A000", "materialized views in attached databases are not supported")
        }
        if name.database == nil, let temp = working.snapshots[DomainNames.temporary], QueryDomains.hasRelation(name.name, in: temp) {
            if temp.catalog.tables.contains(where: { $0.name == name.name }) { throw JedError("0A000", "\"\(name.name)\" is not a materialized view") }
            throw JedError("42809", "\"\(name.name)\" is not a table or materialized view")
        }
        let image = try working.snapshot(DomainNames.main).catalog
        if image.isMaterializedTable(name.name) { return name.name }
        if image.tables.contains(where: { $0.name == name.name }) { throw JedError("0A000", "\"\(name.name)\" is not a materialized view") }
        if CatalogSQL.relationNames(image).contains(name.name) { throw JedError("42809", "\"\(name.name)\" is not a table or materialized view") }
        throw JedError("42P01", "relation \"\(name.name)\" does not exist")
    }

    // MARK: The 55000 gate (§4)

    /// Refuses a statement that reads an unpopulated materialized view,
    /// naming the first in name byte order among the statement's relation
    /// references and, transitively, those of the views it reads.
    static func requirePopulated(_ statement: SQLStatement, domains: QueryDomains) throws {
        guard let main = domains.snapshots[DomainNames.main],
              main.catalog.views.contains(where: { $0.materialized && !$0.populated }) else { return }
        let collector = StatementPrivileges(domains: domains)
        collector.collect(statement)
        var pending = collector.reads + collector.tables.map(\.name)
        var visited: Set<[SQLText]> = [], found: Set<SQLText> = []
        while let read = pending.popLast() {
            guard let owner = try? domains.relation(read) else { continue }
            guard visited.insert([owner.name, read.name]).inserted else { continue }
            if let view = owner.snapshot.catalog.views.first(where: { $0.name == read.name }) {
                if view.materialized {
                    if !view.populated { found.insert(view.name) }
                    continue
                }
                guard let body = try? ViewDefinition.parsed(view), let scope = try? domains.viewScope(owner: owner.name) else { continue }
                let nested = StatementPrivileges(domains: scope)
                nested.query(body.query)
                // Names inside a body resolve in its owner's scope.
                for name in nested.reads + nested.tables.map(\.name) {
                    pending.append(name.database == nil ? SQLName(database: owner.name == DomainNames.temporary ? nil : owner.name, name: name.name, span: name.span) : name)
                }
            }
        }
        if let first = found.min() {
            throw JedError("55000", "materialized view \"\(first)\" has not been populated").hinted(notPopulatedHint)
        }
    }

    /// Whether `statement` executes (and so is gated by §4).
    static func gated(_ statement: SQLStatement) -> Bool {
        switch statement {
        case .query, .with, .insert, .update, .delete, .merge: return true
        case .createTable(let value): return value.query != nil && value.withData
        default: return false
        }
    }

    // MARK: ALTER MATERIALIZED VIEW … RENAME (§9)

    static func alter(_ syntax: SQLAlterView, snapshot: inout DomainSnapshot,
                      settings: SessionSettings, context: ExpressionContext) throws {
        if let qualifier = syntax.name.database, qualifier != DomainNames.main {
            if qualifier == DomainNames.temporary { throw JedError("0A000", "materialized views cannot be temporary") }
            throw JedError("0A000", "materialized views in attached databases are not supported")
        }
        let name = syntax.name.name
        guard snapshot.catalog.isMaterializedTable(name) else {
            if CatalogSQL.relationNames(snapshot.catalog).contains(name) { throw JedError("42809", "\"\(name)\" is not a materialized view") }
            if syntax.ifExists { return }
            throw JedError("42P01", "relation \"\(name)\" does not exist")
        }
        let original = snapshot
        var image = snapshot.catalog, current = name
        for action in syntax.actions {
            let viewIndex = image.views.firstIndex { $0.name == current && $0.materialized }!
            let tableIndex = image.tables.firstIndex { $0.name == current }!
            var view = image.views[viewIndex], table = image.tables[tableIndex]
            switch action {
            case .rename(let renamed):
                try CatalogSQL.reserved(renamed, kind: "materialized view")
                guard !CatalogDomain.relations(image, settings: settings).contains(renamed) else {
                    throw JedError("42P07", "relation \"\(renamed)\" already exists")
                }
                try ViewRewrite.references(in: &image, name: current, kind: 1, renamed: renamed, columns: view.columns.map(\.name), domain: settings.targetDomain)
                try CatalogRewrite.tableExpressions(&table, renamedTable: renamed)
                view.name = renamed; table.name = renamed
                for index in image.statistics.indices where image.statistics[index].table == current { image.statistics[index].table = renamed }
            case .renameColumn(let old, let new):
                guard let position = view.columns.firstIndex(where: { $0.name == old }) else {
                    throw JedError("42703", "column \"\(old)\" does not exist")
                }
                guard !view.columns.contains(where: { $0.name == new }) else {
                    throw JedError("42701", "column \"\(new)\" of relation \"\(current)\" already exists")
                }
                try ViewRewrite.references(in: &image, name: current, kind: 1, column: (position, new), columns: view.columns.map(\.name), domain: settings.targetDomain)
                try CatalogRewrite.tableExpressions(&table, column: (old, new))
                view.columns[position].name = new; table.columns[position].name = new
            default:
                throw JedError("0A000", "ALTER MATERIALIZED VIEW supports only RENAME")
            }
            image.views[viewIndex] = view; image.tables[tableIndex] = table
            if current != view.name {
                let store = snapshot.tables[current]
                try snapshot.updateCatalog(image, schemaChanged: true)
                snapshot.setTableStore(current, nil); snapshot.setTableStore(view.name, store)
                current = view.name
            }
        }
        try snapshot.updateCatalog(image, schemaChanged: true)
        try CatalogDDL.revalidateViews(dependingOn: name, old: original, new: snapshot, settings: settings, context: context, replacement: false)
    }
}
