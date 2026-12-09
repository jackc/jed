/// Column identities survive ordinal edits; conversion expressions themselves
/// retain the action-visible row layout in which they were resolved.
internal enum AlterRowSource {
    case original(Int)
    case added(CatalogColumn)
}
internal enum AlterRowStep {
    case append(CatalogColumn, TypeDescriptor, ResolvedExpression)
    case remove(Int)
    case convert(Int, ResolvedExpression)
}
internal enum AlterRowRewrite {
    struct Row { let key: [UInt8]; let values: [SQLValue]; let record: PackedRecord }
    static func append(_ column: CatalogColumn, snapshot: DomainSnapshot, settings: SessionSettings,
                       context: ExpressionContext, table: CatalogTable? = nil) throws -> AlterRowStep {
        let type = try column.type.resolve(snapshot.types)
        let expression: ResolvedExpression
        if column.generatedVirtual { return .append(column, type, ResolvedExpression(type: type, node: .constant(.null), position: 0)) }
        if let generated = column.generated, let table {
            guard let syntax = generated.parsed else { throw JedError("XX003", "stored generation expression cannot be parsed") }
            let resolver = try CatalogDDL.resolver(snapshot: snapshot, settings: settings, context: context, table: table)
            return .append(column, type, try AssignmentValues.resolve(syntax, to: type, resolver: resolver))
        }
        switch column.defaultValue {
        case .none:
            if case .direct(let name) = type.domain, let definition = snapshot.types.domains[name]?.defaultExpression {
                guard let syntax = definition.parsed else { throw JedError("XX003", "default expression of domain \(name) cannot be parsed") }
                let resolver = try CatalogDDL.resolver(snapshot: snapshot, settings: settings, context: context)
                expression = try AssignmentValues.resolve(syntax, to: type, resolver: resolver)
            } else {
                expression = ResolvedExpression(type: type, node: .constant(.null), position: 0)
            }
        case .constant(let value): expression = ResolvedExpression(type: type, node: .constant(value), position: 0)
        case .expression(let definition):
            guard let syntax = definition.parsed else { throw JedError("XX003", "stored default expression cannot be parsed") }
            let resolver = try CatalogDDL.resolver(snapshot: snapshot, settings: settings, context: context)
            expression = try AssignmentValues.resolve(syntax, to: type, resolver: resolver)
        }
        return .append(column, type, expression)
    }
    /// Conversion and compression admission precede the separate NOT NULL scan
    /// and final CHECK/index/FK/exclusion validation. Validation reuses these
    /// rows without charging another read of the rewritten table.
    static func materialize(table: CatalogTable, steps: [AlterRowStep], original: TableStore,
                            originalPrimaryKey: [Int], rekey: Bool, snapshot: DomainSnapshot, context: ExpressionContext) throws -> (rows: [Row], nextID: Int64) {
        let types = try table.columns.map { try $0.type.resolve(snapshot.types) }
        var allocation = TableStore(tree: BPlusTree(codec: original.tree.codec, types: types, pool: original.tree.pool, layout: .table(types: types, primaryKey: table.primaryKey)),
                                    nextRowID: rekey && table.primaryKey.isEmpty ? 0 : original.nextRowID)
        var rows: [Row] = [], keys: Set<[UInt8]> = []
        let plans = DomainPlanCache()
        let virtualNotNull = try table.columns.indices.filter { table.columns[$0].generatedVirtual && table.columns[$0].notNull }.map {
            ($0, try VirtualColumn.resolveOver(table, types: types, column: $0, namespace: snapshot.types, context: context))
        }
        let compression = CostMeter(resources: context.meter.resources, cancellation: context.meter.cancellation)
        try ScanCost.charge(original, touched: Array(original.tree.types.indices), meter: context.meter)
        var cursor = original.cursor(); defer { cursor.close() }
        while let record = try cursor.next() {
            try context.meter.step(); context.meter.charge(1)
            let source = ScanRecord(record, types: original.tree.types, pager: original.tree.pool?.pager)
            var values = try original.tree.types.indices.map { try source.value($0) }
            // Each new column's source column when no step replaced its value
            // (large-values.md §15.2): such a value keeps its stored form and chain.
            var origins: [Int?] = Array(original.tree.types.indices)
            for (stepIndex, step) in steps.enumerated() {
                switch step {
                case .append(let column, let type, let expression):
                    var execution = context; let stable = values
                    execution.column = { stable[$0] }
                    let value = try AssignmentValues.store(execution.evaluate(expression), expression: expression, to: type, context: context)
                    // Each existing row's new value is checked (domain.md §4).
                    if let plan = try plans.plan(stepIndex, type: type, namespace: snapshot.types, context: context) {
                        try plan.apply(value, context: context)
                    }
                    if column.notNull && !column.generatedVirtual && value.isNull { throw JedError("23502", "column \(column.name) contains null values").object(table: table.name, column: column.name) }
                    values.append(value); origins.append(nil)
                case .remove(let ordinal): values.remove(at: ordinal); origins.remove(at: ordinal)
                case .convert(let ordinal, let expression):
                    var execution = context; let stable = values
                    execution.column = { stable[$0] }
                    values[ordinal] = try execution.evaluate(expression); origins[ordinal] = nil
                }
            }
            for (index, expression) in virtualNotNull {
                var row = context; let stable = values; row.column = { stable[$0] }
                if try row.evaluate(expression).isNull {
                    throw JedError("23502", "column \(table.columns[index].name) contains null values").object(table: table.name, column: table.columns[index].name)
                }
            }
            for index in table.columns.indices where table.columns[index].notNull && !table.columns[index].generatedVirtual && values[index].isNull {
                throw JedError("23502", "column \(table.columns[index].name) contains null values").object(table: table.name, column: table.columns[index].name)
            }
            let key: [UInt8]
            if !rekey { key = record.key }
            else if table.primaryKey.isEmpty { key = try KeyEncoding.encode(.integer(allocation.allocateRowID()), type: TypeDescriptor(.scalar(.i64))) }
            else {
                var bytes: [UInt8] = []
                for column in table.primaryKey { bytes += try KeyEncoding.encode(values[column], type: types[column], collatedKey: context.collatedKey) }
                key = bytes
            }
            guard keys.insert(key).inserted else { throw JedError("23505", "duplicate key value violates primary key of \(table.name)")
                .object(table: table.name, constraint: CatalogSQL.objectName(table.name, label: "pkey"),
                    detail: context.errorDetail?.primary(table, types: types, value: { values[$0] }, ending: "is duplicated.")) }
            // A copied value of a column outside the new primary key, of an
            // unchanged stored type, is settled as an UPDATE's carried value is.
            let inputs = values.indices.map { index -> RecordInput in
                // A former key column has no stored cell to carry.
                if let origin = origins[index], !table.primaryKey.contains(index), !originalPrimaryKey.contains(origin),
                   types[index] == original.tree.types[origin] {
                    return .kept(record.cells[origin], pending: record.overflows[origin])
                }
                return .value(values[index])
            }
            let rewritten = try RecordDisposition.plan(key: key, values: inputs, types: types,
                codec: original.tree.codec, layout: .table(types: types, primaryKey: table.primaryKey), meter: compression, pager: original.tree.pool?.pager)
            rows.append(Row(key: key, values: values, record: rewritten))
        }
        context.meter.charge(compression.accrued); try context.meter.step()
        return (rows, allocation.nextRowID)
    }
    static func publish(_ rows: [Row], nextID: Int64, types: [TypeDescriptor], original: TableStore,
                        settings: SessionSettings, primaryKey: [Int]) throws -> TableStore {
        var result = TableStore(tree: BPlusTree(codec: original.tree.codec, types: types, pool: original.tree.pool, layout: .table(types: types, primaryKey: primaryKey)), nextRowID: nextID)
        for row in rows.sorted(by: { $0.key.lexicographicallyPrecedes($1.key) }) {
            // Frozen ALTER rewrites retain a cumulative pending balance. Later
            // DML starts tracking new versions without reclaiming these rows.
            try result.put(row.record, netStaging: false)
        }
        return result
    }
}
