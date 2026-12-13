/// Persisted definitions bind host signatures to an explicit component/version.
/// Walking resolved nodes preserves the selected overload and adopted literals.
internal enum StoredExpressionDependencies {
    @TaskLocal private static var callable: Set<UInt64>?

    static func functions(_ signatures: [HostFunctionSignature]) -> [HostFunctionSignature] {
        guard let callable else { return signatures }
        return signatures.filter { callable.contains($0.id) }
    }

    /// Re-resolve a stored expression against the routines it selected when
    /// admitted, including negative bindings (a built-in or type I/O). Keep
    /// IDs in the original environment so the execution dispatch is unchanged.
    /// A REINDEX refreshes identities only after resolving those same slots.
    static func bound<T>(_ dependencies: [CatalogHostDependency]?, environment: Environment? = HostScope.environment,
                         _ body: () throws -> T) rethrows -> T {
        guard let dependencies, let environment else { return try body() }
        var roles: [UInt64: Set<String>] = [:]
        for dependency in dependencies {
            for (index, host) in environment.functions.enumerated() where host.name == dependency.name &&
                (host.sqlDefinition != nil) == dependency.sqlDefined && host.storedArguments == dependency.arguments {
                roles[UInt64(index), default: []].formUnion(dependency.roles.map(\.description))
            }
        }
        var registry = environment.hosts
        registry.casts.removeAll { cast in
            guard let id = cast.function else { return false }
            return roles[id]?.contains("::") != true
        }
        registry.operators.removeAll { roles[$0.function]?.contains($0.symbol) != true }
        for (symbol, functions) in registry.prefixOperators {
            registry.prefixOperators[symbol] = functions.filter { roles[$0.id]?.contains(symbol) == true }
        }
        let selected = Set(roles.compactMap { $0.value.contains("") ? $0.key : nil })
        return try $callable.withValue(selected) {
            try HostScope.$registry.withValue(registry, operation: body)
        }
    }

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
            if let id = expression.elementCast { try add(id, try SQLText("::")) }
            guard case .call(let call) = expression.node, let id = call.hostID else { return }
            try add(id, SQLText(call.hostOperator ? call.name : call.hostCast ? "::" : ""))
        }
        for op in operators { try add(op.function, SQLText(op.symbol)) }
        return result.values.sorted(by: CatalogCodec.hostOrder)
    }
    /// The SQL resolver compares type names. A persisted signature also
    /// records the concrete types' identities, including types used nowhere
    /// else. Validate every slot before invoking any literal input routine.
    static func validateTypes(_ stored: [CatalogHostDependency], environment: Environment) throws {
        func check(_ type: CatalogType) throws {
            switch type {
            case .host(let recorded):
                guard let current = environment.hosts.type(recorded.sqlName),
                      TypeDirectory.Entry.host(recorded) == TypeDirectory.Entry.host(current) else {
                    throw JedError("XX002", "type in stored function signature has changed: \(recorded.name)")
                }
            case .array(let element): try check(element)
            default: break
            }
        }
        for dependency in stored {
            for case .concrete(let type) in dependency.arguments + [dependency.result] { try check(type) }
        }
    }

    /// With expressions, verify calls only after ordinary resolution: an absent
    /// function must retain resolution's 42883, while changed registrations are
    /// XX002. Without expressions, inspect persisted metadata for host reporting.
    static func validateHosts(_ stored: [CatalogHostDependency], expressions: [ResolvedExpression]? = nil,
                              environment: Environment, operators: [HostOperator] = [], checkTypes: Bool = true) throws {
        if checkTypes { try validateTypes(stored, environment: environment) }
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
