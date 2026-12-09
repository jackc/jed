/// The indirection keeps query plans finite value types while retaining every
/// operand's typed plan. Set operations never substitute a decoded table store.
internal final class CompoundQueryPlan {
    enum Body { case set(String, Bool, SelectPlan, SelectPlan), values([[ResolvedExpression]], Bool), nested(SelectPlan) }
    let body: Body
    let settings: SessionSettings
    init(body: Body, settings: SessionSettings) { self.body = body; self.settings = settings }
    var expressions: [ResolvedExpression] { QueryExpressions.collect(.compound(self), folding: false) }
    var foldExpressions: [ResolvedExpression] { QueryExpressions.collect(.compound(self), folding: true) }
    func context(from parent: ExpressionContext) -> ExpressionContext {
        var context = parent; context.patterns = PatternExecution()
        StatementServices(settings: settings, meter: parent.meter).install(into: &context)
        return context
    }
    /// Whether a set-operation arm's output column is a bare string literal.
    static func bareString(_ query: SQLQuery, _ index: Int) -> Bool {
        func bare(_ expression: SQLExpression) -> Bool {
            switch expression.kind { case .string: true; case .parenthesized(let child): bare(child); default: false }
        }
        switch query.body {
        case .select(let select):
            guard index < select.items.count, !select.items.contains(where: \.star), let expression = select.items[index].expression else { return false }
            return bare(expression)
        case .values(let rows): return rows.allSatisfy { index < $0.count && bare($0[index]) }
        case .nested(let child), .with(_, let child): return bareString(child, index)
        case .set: return false
        }
    }
    static func resolve(_ query: SQLQuery, snapshot: DomainSnapshot, settings: SessionSettings,
                        scalar: ScalarCasts.Context, using shared: ExpressionResolver?, finalizeParameters: Bool) throws -> SelectPlan {
        let resolver = shared ?? ExpressionResolver(composites: snapshot.types, scalar: scalar)
        resolver.queryScope = SubqueryScope(snapshot: snapshot, settings: settings)
        resolver.hostFunctions = settings.environment.signatures; resolver.unicode = settings.environment.unicode
        resolver.checkFunction = { try settings.privileges.require(.execute, on: $0, function: true) }
        let body: Body, columns: [ResultColumn], projections: [ResolvedExpression]
        switch query.body {
        case .set(let operation, let all, let lhs, let rhs):
            var left = try SelectPlan.resolve(lhs, snapshot: snapshot, settings: settings, scalar: scalar, using: resolver, finalizeParameters: false)
            var right = try SelectPlan.resolve(rhs, snapshot: snapshot, settings: settings, scalar: scalar, using: resolver, finalizeParameters: false)
            guard left.columns.count == right.columns.count else { throw JedError("42601", "set-operation operands have different column counts") }
            // A bare string literal column reads as the other arm's type (types.md §5).
            for index in left.columns.indices {
                let leftLiteral = bareString(lhs, index), rightLiteral = bareString(rhs, index)
                if rightLiteral && !leftLiteral { try resolver.adoptLiteral(&right, syntax: rhs, index: index, other: left.projections[index]) }
                if leftLiteral && !rightLiteral { try resolver.adoptLiteral(&left, syntax: lhs, index: index, other: right.projections[index]) }
            }
            let matching = operation != "union" || !all
            projections = try left.columns.indices.map { index in
                let a = left.projections[index], b = right.projections[index]
                // A string-literal output column facing an enum column takes
                // the enum, read by enum_in as rows combine (enum.md §6).
                func literal(_ e: ResolvedExpression) -> Bool {
                    if case .constant(.text) = e.node { return true }; return false
                }
                if case .enumType = a.type?.type, literal(b) {
                    return ResolvedExpression(type: a.type, node: .column(index), position: 0, location: a.location, collation: nil)
                }
                if case .enumType = b.type?.type, literal(a) {
                    return ResolvedExpression(type: b.type, node: .column(index), position: 0, location: a.location, collation: nil)
                }
                // A literal arm beside a bpchar arm adapts to unbounded bpchar (bpchar.md §5).
                if a.type?.type == .scalar(.bpchar) && bareString(rhs, index) || b.type?.type == .scalar(.bpchar) && bareString(lhs, index) {
                    return ResolvedExpression(type: TypeDescriptor(.scalar(.bpchar)), node: .column(index), position: 0, location: a.location, collation: nil)
                }
                let type = try ResolutionDiagnostics.common(a.type?.type, b)
                if matching { try ResolutionDiagnostics.comparable(type, at: a.location, ordering: false) }
                var descriptor = type.map(TypeDescriptor.init)
                if a.type == b.type { descriptor = a.type }
                let derivation = try ExpressionCollation.combine([a, b])
                if matching { _ = try derivation.orderingName() }
                descriptor?.collation = derivation.name
                return ResolvedExpression(type: descriptor, node: .column(index), position: 0, location: a.location, collation: derivation.asColumn)
            }
            columns = left.columns.indices.map { ResultColumn(name: left.columns[$0].name, type: projections[$0].type) }
            body = .set(operation, all, left, right)
        case .values(let syntax):
            guard let first = syntax.first, !first.isEmpty else { throw JedError("42601", "VALUES requires at least one column") }
            let oldColumns = resolver.columns, oldAggregate = resolver.resolveAggregate
            resolver.columns = []; resolver.resolveAggregate = AggregateQueryPlan.forbidden
            defer { resolver.columns = oldColumns; resolver.resolveAggregate = oldAggregate }
            var rows: [[ResolvedExpression]] = [], types = Array<SQLType?>(repeating: nil, count: first.count)
            for row in syntax {
                guard row.count == first.count else { throw JedError("42601", "VALUES lists must all be the same length") }
                rows.append(try row.map { try resolver.resolve($0) })
            }
            // A bare string literal in a column with an enum row reads as the
            // enum, in either row order (enum.md §6).
            for index in types.indices {
                let adapted = try resolver.adaptEnumLiterals(syntax.map { $0[index] }, rows.map { $0[index] })
                for row in rows.indices { rows[row][index] = adapted[row] }
            }
            for index in types.indices { try ResolutionDiagnostics.requireCategories(rows.map { $0[index] }) }
            for resolved in rows {
                for index in types.indices { types[index] = try ResolutionDiagnostics.common(types[index], resolved[index]) }
            }
            for row in rows.indices {
                for index in types.indices {
                    if case .parameter = rows[row][index].node, let type = types[index] {
                        rows[row][index] = try resolver.resolve(syntax[row][index], expected: TypeDescriptor(type))
                    }
                }
            }
            projections = try types.indices.map { index in
                let operands = rows.map { $0[index] }
                var type: TypeDescriptor? = TypeDescriptor(types[index] ?? .scalar(.text))
                if let firstType = operands.first?.type, operands.allSatisfy({ $0.type == firstType }) { type = firstType }
                let derivation = try ExpressionCollation.combine(operands)
                type?.collation = derivation.name
                return ResolvedExpression(type: type, node: .column(index), position: 0, location: operands.first?.location ?? 0, collation: derivation.asColumn)
            }
            columns = types.indices.map { ResultColumn(name: SQLText(validatedUTF8: Array("column\($0 + 1)".utf8)),
                type: projections[$0].type) }
            body = .values(rows, false)
        case .nested(let query):
            let child = try SelectPlan.resolve(query, snapshot: snapshot, settings: settings, scalar: scalar, using: resolver, finalizeParameters: false)
            body = .nested(child); columns = child.columns
            projections = child.projections.enumerated().map { ResolvedExpression(type: $0.element.type, node: .column($0.offset), position: 0, location: $0.element.location, collation: $0.element.collation) }
        default: throw JedError("0A000", "compound query body is not yet connected")
        }
        let order = try query.orderBy.map { term -> ResolvedOrderTerm in
            var expression = term.expression
            var collations: [SQLText] = []
            while case .collate(let child, let name) = expression.kind {
                collations.append(name); expression = child
            }
            let index: Int
            switch expression.kind {
            case .number(let spelling):
                guard let ordinal = Int(spelling), ordinal > 0, ordinal <= columns.count else { throw JedError("42P10", "ORDER BY position is not in select list") }
                index = ordinal - 1
            case .column(nil, let name):
                let matches = columns.indices.filter { columns[$0].name == name }
                guard !matches.isEmpty else { throw JedError("42703", "column does not exist: \(name)") }
                guard matches.count == 1 else { throw JedError("42702", "ORDER BY reference is ambiguous: \(name)") }
                index = matches[0]
            case .column: throw JedError("42P01", "ORDER BY has no relation scope after a set operation")
            default: throw JedError("0A000", "invalid set-operation ORDER BY expression")
            }
            var value = projections[index]
            for name in collations.reversed() {
                guard ExpressionCollation.collatable(value.type?.type) else {
                    throw JedError("42804", "collations are not supported by this column's type")
                }
                _ = try resolver.unicode.resolve(name)
                value.collation = .explicit(name); value.type?.collation = name
            }
            var type = value.type ?? TypeDescriptor(.scalar(.text))
            type.collation = try ExpressionCollation.derive(value).orderingName()
            try ResolutionDiagnostics.comparable(type.type, at: term.expression.expressionLocation, ordering: true)
            return ResolvedOrderTerm(expression: value, type: type, descending: term.descending, nullsFirst: term.nullsFirst ?? term.descending)
        }

        let limit = try RowCountBound.resolve(query.limit, code: "2201W", resolver: resolver, settings: settings)
        let offset = try RowCountBound.resolve(query.offset, code: "2201X", resolver: resolver, settings: settings) ?? 0
        var result = SelectPlan(columns: columns, projections: projections, predicate: nil, store: nil, touched: [],
            parameters: try finalizeParameters ? ParameterBinding.finalize(resolver) : [],
            limit: limit, offset: offset,
            order: order, orderedByScan: false, descending: false, scan: BaseScanPlan(predicate: nil, keys: [], types: []),
            compound: CompoundQueryPlan(body: body, settings: settings))
        result.offsetPresent = query.offset != nil
        return result
    }
}
