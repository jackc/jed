/// Resolved virtual generated column expansions for write-time NOT NULL
/// checks (generated-columns.md §3.1 step 3, §4.1).
internal final class VirtualNotNullCache: @unchecked Sendable {
    private var expressions: [Int: ResolvedExpression] = [:]
    func expression(_ column: Int, relation: MutationExecutor.Relation, context: ExpressionContext) throws -> ResolvedExpression {
        if let cached = expressions[column] { return cached }
        let resolved = try VirtualColumn.resolveOver(relation.table, types: relation.types, column: column,
                                                     namespace: relation.namespace, context: context)
        expressions[column] = resolved
        return resolved
    }
}

extension VirtualColumn {
    /// The expansion of `table`'s virtual column `column` over its physical row.
    static func resolveOver(_ table: CatalogTable, types: [TypeDescriptor], column: Int,
                            namespace: TypeNamespace, context: ExpressionContext) throws -> ResolvedExpression {
        let columns = attach(table.columns.enumerated().map {
            ExpressionColumn(name: $0.element.name, qualifier: table.name, type: types[$0.offset], index: $0.offset)
        }, table: table)
        let resolver = ExpressionResolver(columns: columns, composites: namespace, scalar: context.scalar)
        guard let virtual = columns[column].virtual else { throw JedError("XX000", "column is not virtual") }
        return try resolver.expandVirtual(virtual, delta: 0, nullable: false, position: 0)
    }
}

extension GeneratedColumns {
    /// §2.2's 0A000 for persisting a value derived from a virtual column.
    static func virtualUse(_ what: String) -> JedError {
        JedError("0A000", "\(what) on virtual generated columns are not supported")
    }
    static func anyVirtual(_ ordinals: [Int], table: CatalogTable) -> Bool {
        ordinals.contains { table.columns[$0].generatedVirtual }
    }
    /// Whether `expression` names a virtual column of `table`.
    static func readsVirtual(_ expression: SQLExpression, table: CatalogTable) -> Bool {
        guard table.columns.contains(where: \.generatedVirtual) else { return false }
        var pending = [expression]
        while let value = pending.popLast() {
            if case .column(let qualifier, let name) = value.kind, qualifier == nil || qualifier == table.name,
               table.columns.contains(where: { $0.name == name && $0.generatedVirtual }) { return true }
            pending += CatalogExpressionPolicy.children(value)
        }
        return false
    }
}
