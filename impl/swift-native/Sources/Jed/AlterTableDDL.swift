extension CatalogDDL {
    /// Apply the catalog frame left-to-right, then validate the final nullability
    /// in one scan. The caller publishes this working snapshot only on success.
    static func alterTable(_ definition: SQLAlterTable, source: SQLText, snapshot: inout DomainSnapshot,
                           settings: SessionSettings, context: ExpressionContext) throws {
        try SystemRelationPlan.rejectTarget(definition.name.name)
        let name = try CatalogDomain.name(definition.name, settings: settings)
        /// The catalogs a 2BP01 Detail walks: this one, then the temporary
        /// one whose private views may read it (error-fields.md §9.11).
        func dependentImages(_ image: CatalogImage) -> [CatalogImage] {
            guard settings.targetDomain != DomainNames.temporary,
                  let temporary = settings.domains?.snapshots[DomainNames.temporary]?.catalog else { return [image] }
            return [image, temporary]
        }
        if snapshot.catalog.isMaterializedTable(name) {
            // §6: only the renames apply to a materialized view.
            let actions = try definition.actions.map { action -> SQLAlterViewAction in
                switch action {
                case .renameTable(let new): return .rename(new)
                case .renameColumn(let old, let new): return .renameColumn(old, new)
                default: throw JedError("42809", "ALTER action cannot be performed on relation \"\(name)\"")
                        .detailed("This operation is not supported for materialized views.")
                }
            }
            return try MaterializedViews.alter(SQLAlterView(name: definition.name, ifExists: definition.ifExists, actions: actions, materialized: true),
                                               snapshot: &snapshot, settings: settings, context: context)
        }
        if snapshot.catalog.views.contains(where: { $0.name == name }) {
            let actions = try definition.actions.map { action -> SQLAlterViewAction in
                switch action {
                case .renameTable(let name): return .rename(name)
                case .renameColumn(let old, let new): return .renameColumn(old, new)
                case .setDefault(let name, let value): return .setDefault(name, value)
                case .dropDefault(let name): return .dropDefault(name)
                default: throw JedError("42809", "\(name) is not a table")
                }
            }
            return try alterView(SQLAlterView(name: definition.name, ifExists: definition.ifExists, actions: actions),
                                 source: source, snapshot: &snapshot, settings: settings, context: context)
        }
        guard let position = snapshot.catalog.tables.firstIndex(where: { $0.name == name }),
              let originalStore = snapshot.tables[name] else {
            if CatalogSQL.relationNames(snapshot.catalog).contains(name) { throw JedError("42809", "\(name) is not a table") }
            if definition.ifExists { return }
            throw JedError("42P01", "table does not exist: \(name)")
        }
        let original = snapshot.catalog.tables[position]
        if DomainNames.isAttachment(settings.targetDomain), snapshot.catalog.views.contains(where: {
            $0.dependencies.contains { $0.kind == 0 && $0.name == name }
        }) { throw JedError("0A000", "ALTER of an attached table referenced by a view is not supported") }
        let before = snapshot
        try context.sequences?.apply(to: &snapshot)
        context.sequences?.synchronizeDefinitions(from: snapshot.catalog, domain: settings.targetDomain)
        var image = snapshot.catalog, table = original
        var externalViews = CatalogExternalViews.privateViews(settings)
        var removedIndexes: Set<SQLText> = [], renamedIndexes: [(SQLText, SQLText)] = []
        var addedConstraints: Set<SQLText> = []
        var sources = original.columns.indices.map(AlterRowSource.original)
        var steps: [AlterRowStep] = []
        var changedTypes: Set<Int> = []
        var clearStatistics = false
        var preparationCost: Int64 = 0
        func column(_ name: SQLText) throws -> Int {
            guard let found = table.columns.firstIndex(where: { $0.name == name }) else { throw JedError("42703", "column does not exist: \(name)") }
            return found
        }
        func ownedSequence(_ ordinal: Int) throws -> Int {
            guard case .expression(let expression) = table.columns[ordinal].defaultValue,
                  let found = image.sequences.firstIndex(where: {
                      $0.owner?.table == table.name && $0.owner?.column == ordinal
                          && SequenceReferences.contains($0.name, in: expression.text)
                  }) else { throw JedError.corruption("identity column has no owned sequence") }
            return found
        }
        for action in definition.actions {
            switch action {
            case .addColumn(let syntax, let ifNotExists):
                if table.columns.contains(where: { $0.name == syntax.name }) {
                    if ifNotExists { continue }
                    throw JedError("42701", "column already exists: \(syntax.name)")
                }
                let earlier = Set(sources.compactMap { source -> SQLText? in if case .added(let column) = source { column.name } else { nil } })
                let captured = try AlterColumnDDL.add(syntax, table: &table, image: &image, source: source,
                    snapshot: snapshot, settings: settings, context: context, added: &addedConstraints, earlier: earlier)
                sources.append(.added(captured))
                steps.append(try AlterRowRewrite.append(captured, snapshot: snapshot, settings: settings, context: context, table: table))
            case .renameTable(let new):
                try CatalogSQL.reserved(new, kind: "table")
                guard !CatalogDomain.relations(image, settings: settings).contains(new) else { throw JedError("42P07", "relation already exists: \(new)") }
                let oldName = table.name
                try ViewRewrite.references(in: &image, name: oldName, kind: 0, renamed: new, columns: table.columns.map(\.name), domain: settings.targetDomain)
                CatalogExternalViews.rename(&externalViews, name: oldName, renamed: new)
                try CatalogRewrite.tableExpressions(&table, renamedTable: new)
                table.name = new
                for child in image.tables.indices {
                    for foreign in image.tables[child].foreignKeys.indices where image.tables[child].foreignKeys[foreign].referencedTable == oldName {
                        image.tables[child].foreignKeys[foreign].referencedTable = new
                    }
                }
                for foreign in table.foreignKeys.indices where table.foreignKeys[foreign].referencedTable == oldName { table.foreignKeys[foreign].referencedTable = new }
                for index in image.sequences.indices where image.sequences[index].owner?.table == oldName { image.sequences[index].owner?.table = new }
                for index in image.statistics.indices where image.statistics[index].table == oldName { image.statistics[index].table = new }
            case .renameColumn(let old, let new):
                let ordinal = try column(old)
                guard !table.columns.contains(where: { $0.name == new }) else { throw JedError("42701", "column already exists: \(new)") }
                try ViewRewrite.references(in: &image, name: table.name, kind: 0, column: (ordinal, new), columns: table.columns.map(\.name), domain: settings.targetDomain)
                CatalogExternalViews.rename(&externalViews, name: table.name, column: (old, new))
                try CatalogRewrite.tableExpressions(&table, column: (old, new))
                table.columns[ordinal].name = new
            case .renameConstraint(let old, let new):
                guard CatalogSQL.constraints(table).contains(old) else { throw JedError("42704", "constraint does not exist: \(old)") }
                guard !CatalogSQL.constraints(table).contains(new) else { throw JedError("42710", "constraint already exists: \(new)") }
                if let index = table.indexes.firstIndex(where: { $0.name == old && ($0.isConstraint || table.exclusions.contains { $0.index == old }) }) {
                    try CatalogSQL.reserved(new, kind: "constraint")
                    guard !CatalogDomain.relations(image, settings: settings).contains(new) else { throw JedError("42P07", "relation already exists: \(new)") }
                    table.indexes[index].name = new; renamedIndexes.append((old, new))
                }
                for i in table.checks.indices where table.checks[i].name == old { table.checks[i].name = new }
                for i in table.foreignKeys.indices where table.foreignKeys[i].name == old { table.foreignKeys[i].name = new }
                for i in table.exclusions.indices where table.exclusions[i].name == old {
                    table.exclusions[i].name = new; table.exclusions[i].index = new
                }
            case .setDefault(let name, let expression):
                let ordinal = try column(name)
                guard table.columns[ordinal].generated == nil else {
                    throw JedError("42601", "column \"\(name)\" of relation \"\(table.name)\" is a generated column")
                        .hinted("Use ALTER TABLE ... ALTER COLUMN ... SET EXPRESSION instead.")
                }
                guard table.columns[ordinal].identity == nil else { throw JedError("42601", "identity column cannot have an explicit default") }
                let resolver = try resolver(snapshot: snapshot, settings: settings, context: context)
                table.columns[ordinal].defaultValue = try defaultValue(expression, target: table.columns[ordinal].type.resolve(snapshot.types), source: source, resolver: resolver, context: context)
            case .dropDefault(let name):
                let ordinal = try column(name)
                guard table.columns[ordinal].generated == nil else {
                    let error = JedError("42601", "column \"\(name)\" of relation \"\(table.name)\" is a generated column")
                    if table.columns[ordinal].generatedVirtual { throw error }
                    throw error.hinted("Use ALTER TABLE ... ALTER COLUMN ... DROP EXPRESSION instead.")
                }
                guard table.columns[ordinal].identity == nil else { throw JedError("42601", "identity column cannot drop its default") }
                table.columns[ordinal].defaultValue = nil
            case .setNotNull(let name, let enabled):
                let ordinal = try column(name)
                if !enabled {
                    guard table.columns[ordinal].identity == nil else { throw JedError("42601", "identity column cannot drop not null") }
                    guard !table.primaryKey.contains(ordinal) else { throw JedError("42P16", "column is in a primary key") }
                }
                if enabled && !table.columns[ordinal].notNull && table.columns[ordinal].generatedVirtual {
                    // A virtual column checks its rows by evaluating the expression (§4.1).
                    steps.append(.convert(ordinal, ResolvedExpression(type: try table.columns[ordinal].type.resolve(snapshot.types), node: .constant(.null), position: 0)))
                }
                table.columns[ordinal].notNull = enabled
            case .addIdentity(let name, let identity):
                let ordinal = try column(name), resolvedTarget = try table.columns[ordinal].type.resolve(snapshot.types), target = resolvedTarget.type
                guard case .scalar(let scalar) = target, scalar.integerWidth != nil, resolvedTarget.domain == nil else { throw JedError("22023", "identity column type must be smallint, integer, or bigint") }
                let sequence = try SequenceDefinition.owned(table: table.name, column: name, ordinal: ordinal,
                    type: scalar, options: identity.options, taken: CatalogSQL.relationNames(image), composites: snapshot.types)
                guard table.columns[ordinal].notNull, table.columns[ordinal].identity == nil, table.columns[ordinal].defaultValue == nil else {
                    throw JedError("55000", "identity requires a NOT NULL column without an identity or default")
                }
                image.sequences.append(sequence); table.columns[ordinal].identity = identity.always
                table.columns[ordinal].defaultValue = .expression(SequenceName.defaultExpression(sequence.name))
            case .alterIdentity(let name, let always, let options):
                let ordinal = try column(name)
                guard table.columns[ordinal].identity != nil else { throw JedError("55000", "column is not an identity column") }
                let sequence = try ownedSequence(ordinal)
                guard case .scalar(let scalar) = table.columns[ordinal].type.type else { throw JedError.corruption("identity column is not an integer") }
                if let always { table.columns[ordinal].identity = always }
                if !options.isEmpty { image.sequences[sequence] = try SequenceDefinition.alter(image.sequences[sequence], options: options, type: scalar) }
            case .dropExpression(let name, let ifExists):
                // The column becomes ordinary and keeps its stored values
                // (generated-columns.md §4.2): a catalog-only change.
                let ordinal = try column(name)
                if table.columns[ordinal].generatedVirtual {
                    throw JedError("0A000", "ALTER TABLE / DROP EXPRESSION is not supported for virtual generated columns")
                        .detailed("Column \"\(name)\" of relation \"\(table.name)\" is a virtual generated column.")
                }
                if table.columns[ordinal].generated == nil {
                    if ifExists { continue }
                    throw JedError("55000", "column \"\(name)\" of relation \"\(table.name)\" is not a generated column")
                }
                table.columns[ordinal].generated = nil
            case .setExpression(let name, let expression):
                let ordinal = try column(name)
                guard table.columns[ordinal].generated != nil else {
                    throw JedError("55000", "column \"\(name)\" of relation \"\(table.name)\" is not a generated column")
                }
                let virtual = table.columns[ordinal].generatedVirtual
                if !virtual, image.tables.contains(where: { $0.foreignKeys.contains { $0.referencedTable == table.name && $0.referencedColumns.contains(ordinal) } })
                    || table.foreignKeys.contains(where: { $0.referencedTable == table.name && $0.referencedColumns.contains(ordinal) }) {
                    throw JedError("0A000", "SET EXPRESSION on a column a foreign key references is not supported yet")
                }
                if virtual && !table.checks.isEmpty {
                    throw JedError("0A000", "ALTER TABLE / SET EXPRESSION is not supported for virtual generated columns in tables with check constraints")
                        .detailed("Column \"\(name)\" of relation \"\(table.name)\" is a virtual generated column.")
                }
                let target = try table.columns[ordinal].type.resolve(snapshot.types)
                let generated = Set(table.columns.indices.filter { table.columns[$0].generated != nil })
                let admissionResolver = try resolver(snapshot: snapshot, settings: settings, context: context, table: table)
                table.columns[ordinal].generated = try GeneratedColumns.admit(expression, ordinal: ordinal, table: table,
                    generated: generated, target: target, resolver: admissionResolver, environment: settings.environment, source: source)
                if virtual {
                    if table.columns[ordinal].notNull { steps.append(.convert(ordinal, ResolvedExpression(type: target, node: .constant(.null), position: 0))) }
                } else {
                    let valueResolver = try resolver(snapshot: snapshot, settings: settings, context: context, table: table)
                    valueResolver.expandsVirtual = false
                    steps.append(.convert(ordinal, try AssignmentValues.resolve(expression, to: target, resolver: valueResolver)))
                    clearStatistics = true
                    addedConstraints.formUnion(table.checks.map(\.name)); addedConstraints.formUnion(table.indexes.map(\.name))
                    addedConstraints.formUnion(table.foreignKeys.map(\.name)); addedConstraints.formUnion(table.exclusions.map(\.name))
                }
            case .dropIdentity(let name, let ifExists):
                let ordinal = try column(name)
                if table.columns[ordinal].identity == nil {
                    if ifExists { continue }
                    throw JedError("55000", "column is not an identity column")
                }
                let owned = try ownedSequence(ordinal), sequenceName = image.sequences[owned].name
                guard !(image.views + externalViews).contains(where: { $0.dependencies.contains { $0.kind == 2 && $0.name == sequenceName } }) else {
                    var error = JedError("2BP01", "cannot drop identity because other objects depend on its sequence")
                    error.detail = DependentObjects.sequence(image.sequences[owned], withOwner: false, images: dependentImages(image))
                    throw error
                }
                image.sequences.remove(at: owned)
                table.columns[ordinal].identity = nil; table.columns[ordinal].defaultValue = nil
            case .dropColumn(let name, let ifExists, let cascade):
                guard let target = table.columns.firstIndex(where: { $0.name == name }) else {
                    if ifExists { continue }
                    throw JedError("42703", "column does not exist: \(name)")
                }
                // A generated column that reads this one depends on it
                // (generated-columns.md §4.4): 2BP01, or CASCADE drops it too.
                var dependents: [SQLText] = []
                for (index, other) in table.columns.enumerated() where index != target {
                    if let generated = other.generated, try AlterColumnDDL.uses(generated, column: name, table: table.name) {
                        dependents.append(other.name)
                    }
                }
                // Every dependent is listed (error-fields.md §9.11), and a
                // primary-key column with dependents is 2BP01 before jed's 0A000.
                if !cascade, let detail = DependentObjects.column(table, ordinal: target, images: dependentImages(image)) {
                    throw JedError("2BP01", "cannot drop column \(name) of table \(table.name) because other objects depend on it")
                        .detailed(detail).hinted(DependencyDiagnostics.cascade)
                }
                for dropped in dependents + [name] {
                let ordinal = table.columns.firstIndex(where: { $0.name == dropped })!
                let removedSequences = Set(image.sequences.filter {
                    $0.owner?.table == table.name && $0.owner?.column == ordinal
                }.map(\.name))
                let removedTable = table.name
                try AlterColumnDDL.drop(ordinal, table: &table, image: &image, cascade: cascade,
                    removedIndexes: &removedIndexes, added: &addedConstraints,
                    externalViews: externalViews, domain: settings.targetDomain)
                CatalogExternalViews.drop(&externalViews, table: removedTable, column: dropped, sequences: removedSequences)
                sources.remove(at: ordinal); steps.append(.remove(ordinal)); clearStatistics = true
                changedTypes = Set(changedTypes.filter { $0 != ordinal }.map { $0 > ordinal ? $0 - 1 : $0 })
                }
            case .dropConstraint(let name, let ifExists, let cascade):
                guard CatalogSQL.constraints(table).contains(name) else {
                    if ifExists { continue }
                    throw JedError("42704", "constraint does not exist: \(name)")
                }
                if let index = table.indexes.first(where: { $0.name == name && ($0.isConstraint || table.exclusions.contains { $0.index == name }) }) {
                    removedIndexes.insert(index.name); table.indexes.removeAll { $0.name == index.name }
                }
                table.checks.removeAll { $0.name == name }; table.foreignKeys.removeAll { $0.name == name }; table.exclusions.removeAll { $0.name == name }
                addedConstraints.remove(name)
                image.tables[position] = table
                if !cascade { try refuseKeyDependents(image, table: table, index: name, message: "foreign key depends on the constraint") }
                for child in image.tables.indices {
                    var kept: [CatalogForeignKey] = []
                    for foreign in image.tables[child].foreignKeys {
                        if !(foreign.referencedTable == table.name && !uniqueCover(foreign.referencedColumns, table: table)) { kept.append(foreign) }
                    }
                    image.tables[child].foreignKeys = kept
                }
                table.foreignKeys = image.tables[position].foreignKeys
            case .addConstraint(let syntax):
                if case .primaryKey(let names) = syntax.kind {
                    guard table.primaryKey.isEmpty else { throw JedError("42P16", "multiple primary keys are not allowed") }
                    table.primaryKey = try keyColumns(names, own: nil, table: table, kind: "primary key", keyable: true, types: snapshot.types)
                    for ordinal in table.primaryKey { table.columns[ordinal].notNull = true }
                } else {
                    let name = try addAlterConstraint(syntax, table: &table, image: image, source: source,
                        snapshot: snapshot, settings: settings, context: context)
                    addedConstraints.insert(name)
                }
            case .dropPrimaryKey(let cascade):
                guard !table.primaryKey.isEmpty else { throw JedError("42704", "table has no primary key") }
                table.primaryKey = []
                image.tables[position] = table
                if !cascade {
                    try refuseKeyDependents(image, table: table, index: SQLText(validatedUTF8: Array("\(table.name)_pkey".utf8)), message: "foreign key depends on the primary key")
                }
                for child in image.tables.indices {
                    var kept: [CatalogForeignKey] = []
                    for foreign in image.tables[child].foreignKeys {
                        if foreign.referencedTable == table.name && !uniqueCover(foreign.referencedColumns, table: table) {
                            if child == position { addedConstraints.remove(foreign.name) }
                        } else { kept.append(foreign) }
                    }
                    image.tables[child].foreignKeys = kept
                }
                table.foreignKeys = image.tables[position].foreignKeys
            case .setType(let name, let target, let using):
                let ordinal = try column(name)
                if table.columns[ordinal].generated != nil {
                    if using != nil { throw JedError("42611", "cannot specify USING when altering type of generated column").detailed("Column \"\(name)\" is a generated column.") }
                    // §6.4: the expression must coerce to the new type.
                    let newType = try TypeRules.resolve(target, composites: snapshot.types)
                    if table.columns[ordinal].generatedVirtual { try GeneratedColumns.checkVirtualType(name, newType, types: snapshot.types) }
                    guard let syntax = table.columns[ordinal].generated?.parsed else { throw JedError("XX003", "stored generation expression cannot be parsed") }
                    let coercion = try resolver(snapshot: snapshot, settings: settings, context: context, table: table)
                    coercion.expandsVirtual = false
                    do {
                        _ = try StoredExpressionDependencies.bound(table.columns[ordinal].generated?.hosts) {
                            try AssignmentValues.resolve(syntax, to: newType, resolver: coercion)
                        }
                    }
                    catch let error as JedError where error.code == "42804" {
                        throw JedError("42804", "generation expression for column \"\(name)\" cannot be cast automatically to type \(newType.type.name)")
                    }
                }
                for other in table.columns where other.generated != nil {
                    if try AlterColumnDDL.uses(other.generated!, column: name, table: table.name) {
                        throw JedError("0A000", "cannot alter type of a column used by a generated column")
                            .detailed("Column \"\(name)\" is used by generated column \"\(other.name)\".")
                    }
                }
                var value = try AlterColumnType.apply(ordinal, target: target, using: using, table: &table,
                    image: &image, source: source, snapshot: snapshot, settings: settings, context: context, preparationCost: &preparationCost)
                if table.columns[ordinal].generatedVirtual {
                    value = ResolvedExpression(type: try table.columns[ordinal].type.resolve(snapshot.types), node: .constant(.null), position: 0)
                }
                changedTypes.insert(ordinal); clearStatistics = true; steps.append(.convert(ordinal, value))
                addedConstraints.formUnion(table.checks.map(\.name)); addedConstraints.formUnion(table.indexes.map(\.name))
                addedConstraints.formUnion(table.foreignKeys.map(\.name)); addedConstraints.formUnion(table.exclusions.map(\.name))
            }
            image.tables[position] = table
        }
        let changedViewColumns = Set(changedTypes.map { table.columns[$0].name })
        for view in image.views + externalViews {
            if view.dependencies.contains(where: { $0.kind == 0 && $0.name == table.name && !$0.columns.filter(changedViewColumns.contains).isEmpty }) {
                throw JedError("0A000", "cannot alter type of a column used by a view")
            }
        }
        if !changedTypes.isEmpty {
            try AlterColumnType.refreshGistClasses(table: &table, original: original, changed: changedTypes,
                                                   snapshot: snapshot, environment: settings.environment)
            try AlterColumnType.validateEndState(table: table, changed: changedTypes, image: image, snapshot: snapshot)
            try AlterColumnType.readmitExpressions(table: &table, changed: changedViewColumns,
                                                  snapshot: snapshot, settings: settings, context: context)
            image.tables[position] = table
        }
        let rekey = table.primaryKey.count != original.primaryKey.count || table.primaryKey.enumerated().contains { position, ordinal in
            guard case .original(let old) = sources[ordinal] else { return true }
            return old != original.primaryKey[position] || changedTypes.contains(ordinal)
        }
        // A virtual column's NOT NULL re-check changes no stored cell: its rows
        // are scanned and checked, the table is not rewritten (generated-columns.md).
        let checkOnly = !rekey && !steps.isEmpty && steps.allSatisfy { step in
            guard case .convert(let ordinal, let value) = step, table.columns.indices.contains(ordinal),
                  table.columns[ordinal].generatedVirtual,
                  !changedTypes.contains(ordinal), case .constant(.null) = value.node else { return false }
            return true
        }
        let rewriting = (rekey || !steps.isEmpty) && !checkOnly
        // Frozen cores charge each saved-default conversion to a session meter,
        // then transfer its cost after action/end-state validation. This also
        // preserves their current lifetime double accrual for that preparation.
        try CatalogDomain.validateTable(table, sequences: image.sequences.filter { $0.owner?.table == table.name }, settings: settings, types: snapshot.types)
        context.meter.charge(preparationCost); try context.meter.checkpoint()
        if clearStatistics { image.statistics.removeAll { $0.table == table.name } }
        context.sequences?.synchronizeDefinitions(from: image, domain: settings.targetDomain)
        var actionSnapshot = snapshot
        try actionSnapshot.updateCatalog(image, schemaChanged: false)
        // Routine signatures constrain the final row type. Reject a shape
        // change before reading or materializing any rows for the rewrite.
        try DefinitionDDL.checkTypeChange(.alterTable(definition), before: snapshot, after: &actionSnapshot,
                                           settings: settings)
        let rewritten: (rows: [AlterRowRewrite.Row], nextID: Int64)?
        if rewriting {
            rewritten = try AlterRowRewrite.materialize(table: table, steps: steps, original: originalStore, originalPrimaryKey: original.primaryKey,
                rekey: rekey, snapshot: actionSnapshot, context: context)
        } else {
            if checkOnly {
                _ = try AlterRowRewrite.materialize(table: table, steps: steps, original: originalStore, originalPrimaryKey: original.primaryKey,
                    rekey: false, snapshot: actionSnapshot, context: context)
            }
            rewritten = nil
        }
        // The frozen contract validates newly NOT NULL original columns with a
        // second original-row scan even if a preceding rewrite checked its rows.
        let notNull = table.columns.indices.compactMap { index -> (Int, SQLText)? in
            guard table.columns[index].notNull, !table.columns[index].generatedVirtual, case .original(let ordinal) = sources[index], !original.columns[ordinal].notNull else { return nil }
            return (ordinal, table.columns[index].name)
        }
        if !notNull.isEmpty {
            try ScanCost.charge(originalStore, touched: notNull.map { $0.0 }, meter: context.meter)
            var scan = originalStore.cursor(); defer { scan.close() }
            while let record = try scan.next() {
                try context.meter.step(); context.meter.charge(1)
                let row = ScanRecord(record, types: originalStore.tree.types, pager: originalStore.tree.pool?.pager)
                for (ordinal, name) in notNull where try row.value(ordinal).isNull {
                    throw JedError("23502", "column \(name) contains null values").object(table: table.name, column: name)
                }
            }
        }
        let built: [SQLText: TableStore], tableStore: TableStore
        if let rewritten {
            let validation = try AlterConstraintValidation(table: &table, added: addedConstraints,
                rebuilt: rekey ? Set(table.indexes.map(\.name)) : [], snapshot: actionSnapshot, settings: settings, context: context)
            for row in rewritten.rows {
                try context.meter.step()
                try validation.consume(key: row.key, value: { row.values[$0] })
            }
            built = try validation.finish()
            tableStore = try AlterRowRewrite.publish(rewritten.rows, nextID: rewritten.nextID,
                types: table.columns.map { try $0.type.resolve(snapshot.types) }, original: originalStore, settings: settings, primaryKey: table.primaryKey)
        } else {
            tableStore = originalStore
            built = try validateAlterConstraints(&table, added: addedConstraints, store: originalStore,
                snapshot: actionSnapshot, settings: settings, context: context)
        }
        table.checks.sort { $0.name < $1.name }; table.indexes.sort { $0.name < $1.name }
        table.foreignKeys.sort { $0.name < $1.name }; table.exclusions.sort { $0.name < $1.name }
        image.tables[position] = table
        try snapshot.updateCatalog(image, schemaChanged: true)
        snapshot.forgetDroppedMaterializedHalves(before.catalog)
        if table.name != name { snapshot.setTableStore(name, nil) }
        if rewriting || table.name != name { snapshot.setTableStore(table.name, tableStore) }
        for name in removedIndexes { snapshot.setIndexStore(name, nil); snapshot.setGistTree(name, nil) }
        for (old, new) in renamedIndexes {
            snapshot.setIndexStore(new, snapshot.indexes[old]); snapshot.setIndexStore(old, nil)
            if let tree = snapshot.gistTrees[old] { snapshot.setGistTree(new, tree); snapshot.setGistTree(old, nil) }
        }
        for name in built.keys.sorted() {
            let store = built[name]!
            snapshot.setIndexStore(name, store)
            if let index = table.indexes.first(where: { $0.name == name }), index.kind == 2 {
                let plan = try StoredIndexPlan.resolve(table: table, index: index, snapshot: snapshot, settings: settings, context: context)
                try plan.rebuild(store, snapshot: &snapshot)
            }
        }
        try context.sequences?.apply(to: &snapshot)
        try revalidateViews(dependingOn: name, old: before, new: snapshot, settings: settings, context: context, replacement: false)
        try context.meter.syncPending(snapshot.pendingBytes)
    }

    /// A dropped primary key or unique constraint that foreign keys rely on:
    /// 2BP01 listing them against the key's index (error-fields.md §9.11).
    private static func refuseKeyDependents(_ image: CatalogImage, table: CatalogTable, index: SQLText, message: String) throws {
        var foreignKeys: [(name: SQLText, table: SQLText)] = []
        for child in image.tables {
            for foreign in child.foreignKeys where foreign.referencedTable == table.name && !uniqueCover(foreign.referencedColumns, table: table) {
                foreignKeys.append((foreign.name, child.name))
            }
        }
        guard !foreignKeys.isEmpty else { return }
        throw JedError("2BP01", message).detailed(DependentObjects.key(index, foreignKeys: foreignKeys) ?? "").hinted(DependencyDiagnostics.cascade)
    }
}
