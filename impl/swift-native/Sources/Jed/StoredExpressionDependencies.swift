/// Persisted definitions bind host signatures to an explicit component/version.
/// Walking resolved nodes preserves the selected overload and adopted literals.
internal enum StoredExpressionDependencies {
    static func hosts(_ expressions: [ResolvedExpression], environment: Environment,
                      immutable: Bool = false, operators: [HostOperator] = []) throws -> [CatalogHostDependency] {
        var result: [UInt64: CatalogHostDependency] = [:]
        func add(_ id: UInt64, _ role: SQLText) throws {
            guard id < environment.functions.count else { throw JedError("XX002", "stored host function is unavailable") }
            let host = environment.functions[Int(id)]
            guard let component = host.componentID else { throw JedError("42P17", "persisted expression requires host function component identity") }
            guard !immutable || host.volatility == .immutable else { throw JedError("42P17", "functions in index expressions must be marked IMMUTABLE") }
            if var existing = result[id] {
                if !existing.roles.contains(role) { existing.roles.append(role); existing.roles.sort(); result[id] = existing }
                return
            }
            result[id] = CatalogHostDependency(name: host.name, arguments: host.storedArguments,
                                                result: host.storedResult, component: component,
                                                version: host.semanticVersion ?? 0, sqlDefined: host.sqlDefinition != nil,
                                                roles: [role])
        }
        try walk(expressions, queryBodies: true) { expression in
            guard case .call(let call) = expression.node, let id = call.hostID else { return }
            try add(id, SQLText(call.hostOperator ? call.name : call.hostCast ? "::" : ""))
        }
        for op in operators { try add(op.function, SQLText(op.symbol)) }
        return result.values.sorted(by: CatalogCodec.hostOrder)
    }
    /// With expressions, verify calls only after ordinary resolution: an absent
    /// function must retain resolution's 42883, while changed registrations are
    /// XX002. Without expressions, inspect persisted metadata for host reporting.
    static func validateHosts(_ stored: [CatalogHostDependency], expressions: [ResolvedExpression]? = nil,
                              environment: Environment, operators: [HostOperator] = []) throws {
        func mismatch() -> JedError { JedError("XX002", "stored expression host function dependency does not match the environment") }
        if let expressions {
            let actual: [CatalogHostDependency]
            do { actual = try hosts(expressions, environment: environment, operators: operators) }
            catch { throw mismatch() }
            guard stored == actual else { throw mismatch() }
            return
        }
        for dependency in stored {
            guard let host = environment.functions.first(where: {
                $0.name == dependency.name && ($0.sqlDefinition != nil) == dependency.sqlDefined &&
                    $0.storedArguments == dependency.arguments
            }), host.storedResult == dependency.result, host.componentID == dependency.component,
                  (host.semanticVersion ?? 0) == dependency.version else { throw mismatch() }
        }
    }
    static func walk(_ expressions: [ResolvedExpression], queryBodies: Bool = false, visit: (ResolvedExpression) throws -> Void) rethrows {
        var work = Array(expressions.reversed())
        while let expression = work.popLast() {
            try visit(expression)
            work.append(contentsOf: children(expression).reversed())
            if queryBodies, case .subquery(let query) = expression.node { work.append(contentsOf: query.plan.expressions.reversed()) }
        }
    }
    static func children(_ expression: ResolvedExpression) -> [ResolvedExpression] {
        switch expression.node {
        case .cast(let value, _, _), .convert(let value, _), .unary(_, let value), .isNull(let value, _), .field(let value, _),
             .domainCheck(let value, _): return [value]
        case .binary(_, let a, let b, _), .distinct(let a, let b, _, _), .nullif(let a, let b, _),
             .rangeOperation(_, let a, let b, _), .quantified(_, _, let a, let b, _): return [a, b]
        case .conditional(let arms, let fallback): return arms.flatMap { [$0.0, $0.1] } + (fallback.map { [$0] } ?? [])
        case .coalesce(let items), .row(let items), .inList(let items), .extreme(let items, _), .array(let items, _): return items
        case .call(let call): return call.arguments
        case .subscriptValue(let value, let bounds): return [value] + bounds.flatMap { [$0.lower, $0.upper].compactMap { $0 } }
        case .json(let value): return [value.context] + (value.path.map { [$0] } ?? []) + value.passing.map(\.value)
            + [value.onEmpty?.value, value.onError?.value].compactMap { $0 }
        case .pattern(let value): return [value.subject, value.pattern]
        case .subquery(let query): return query.operand.map { [$0] } ?? []
        default: return []
        }
    }
}
