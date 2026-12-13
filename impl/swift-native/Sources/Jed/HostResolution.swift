/// Registered casts and operators over host types (host-types.md §5, §6), and
/// the resolver's coercion of an argument into a host slot.

extension HostRegistry {
    /// The category and preferred flag of a type (host-types.md §2.4).
    static func category(_ type: SQLType) -> (UInt8, Bool) {
        switch type {
        case .host(let host): return (host.category, host.preferred)
        case .scalar(let scalar):
            let metadata = TypeRules.scalarFacts[scalar.name]?.metadata ?? [:]
            var category: UInt8 = 85
            if case .text(let text) = metadata["category"], let first = text.utf8.first { category = first }
            var preferred = false
            if case .boolean(let flag) = metadata["preferred"] { preferred = flag }
            return (category, preferred)
        case .array: return (65, false)
        case .enumType: return (69, false)
        case .composite, .record: return (67, false)
        case .range: return (82, false)
        }
    }

    func cast(from source: SQLType, to target: SQLType) -> HostCast? {
        casts.first { $0.source.type == source && $0.target.type == target }
    }
    func implicitCast(from source: SQLType, to target: SQLType) -> HostCast? {
        guard let found = cast(from: source, to: target), found.context == .implicit else { return nil }
        return found
    }
    /// A registered cast usable in `mode`: explicit admits every context,
    /// assignment admits assignment and implicit ones.
    func cast(from source: SQLType, to target: SQLType, admitting mode: HostCastContext) -> HostCast? {
        guard let found = cast(from: source, to: target) else { return nil }
        switch (mode, found.context) {
        case (.explicit, _), (.assignment, .assignment), (.assignment, .implicit), (.implicit, .implicit): return found
        default: return nil
        }
    }
    func operators(_ symbol: String) -> [HostOperator] { operators.filter { $0.symbol == symbol } }

    mutating func registerCast(source: String, target: String, function name: String, context: HostCastContext,
                               functions: [HostFunction], coercionCost: Int? = nil) throws {
        if let cost = coercionCost, context != .implicit || cost < 1 || cost > Int(Int32.max) {
            throw JedError("22023", "invalid cast coercion cost")
        }
        guard let sourceType = resolveSlot(source) else { throw JedError("42704", "type does not exist: \(source)") }
        guard let targetType = resolveSlot(target) else { throw JedError("42704", "type does not exist: \(target)") }
        guard sourceType.type != targetType.type else { throw JedError("42P17", "source and target types are the same") }
        let text = SQLText(validatedUTF8: Array(name.utf8))
        guard let index = functions.firstIndex(where: {
            $0.name == text && $0.argumentTypes == [sourceType.type] && $0.resultType == targetType.type
        }) else { throw JedError("42883", "function \(name)(\(source)) returning \(target) does not exist") }
        if case .scalar(let s) = sourceType.type, case .scalar(let t) = targetType.type {
            if TypeRules.hasBuiltinCast(from: s, to: t) {
                throw JedError("42710", "cast from type \(source) to type \(target) already exists")
            }
            throw JedError("42501", "the cast owner must own the source or target type")
        }
        guard cast(from: sourceType.type, to: targetType.type) == nil else {
            throw JedError("42710", "cast from type \(source) to type \(target) already exists")
        }
        let function = functions[index]
        casts.append(HostCast(source: sourceType, target: targetType, function: UInt64(index), context: context,
                              name: function.name, cost: function.cost, volatility: function.volatility.rawValue,
                              coercionCost: coercionCost ?? 10))
    }

    mutating func registerOperator(symbol: String, function name: String, left: String, right: String,
                                   functions: [HostFunction], commutator: String? = nil, negator: String? = nil,
                                   selectivity: HostSelectivity = .opaque, shells: Bool = false) throws {
        guard SQLLexer.isOperator(symbol), symbol != "=>" else { throw JedError("42601", "invalid operator symbol") }
        let predicate = GeneratedSpec.hostPredicateOperators.contains(symbol)
        guard predicate || Self.overloadable.contains(symbol) || Self.genericOperator(symbol) else {
            throw JedError("0A000", "operator \(symbol) cannot be overloaded by a host")
        }
        guard let leftType = resolveSlot(left) else { throw JedError("42704", "type does not exist: \(left)") }
        guard let rightType = resolveSlot(right) else { throw JedError("42704", "type does not exist: \(right)") }
        let text = SQLText(validatedUTF8: Array(name.utf8))
        guard let index = functions.firstIndex(where: { $0.name == text && $0.argumentTypes == [leftType.type, rightType.type] }) else {
            throw JedError("42883", "function \(name)(\(left), \(right)) does not exist")
        }
        if predicate {
            guard TypeRules.hostInvolved(leftType.type) || TypeRules.hostInvolved(rightType.type) else {
                throw JedError("0A000", "a host predicate needs a host-defined operand")
            }
            guard functions[index].resultType == .scalar(.boolean) else {
                throw JedError("42P13", "a host predicate must return boolean")
            }
        }
        guard !operators.contains(where: { $0.symbol == symbol && $0.left.type == leftType.type && $0.right.type == rightType.type }) else {
            throw JedError("42723", "operator \(symbol)(\(left), \(right)) already exists")
        }
        if (negator != nil || selectivity != .opaque) && functions[index].resultType != .scalar(.boolean) {
            throw JedError("42P13", "operator fact requires boolean result")
        }
        if negator == symbol { throw JedError("42P13", "operator cannot be its own negator") }
        // Check both partners before changing either one. A failed
        // registration must leave the builder reusable.
        var reverse: Int?, opposite: Int?
        if let commutator, commutator != symbol || leftType.type != rightType.type {
            reverse = operators.firstIndex { $0.symbol == commutator && $0.left.type == rightType.type && $0.right.type == leftType.type }
            if let reverse, let other = operators[reverse].commutator, other != symbol {
                throw JedError("42P13", "commutator is already linked")
            }
            if reverse == nil && !shells { throw JedError("42883", "commutator does not exist") }
        }
        if let negator {
            opposite = operators.firstIndex { $0.symbol == negator && $0.left.type == leftType.type && $0.right.type == rightType.type }
            if let opposite {
                let partner = operators[opposite]
                guard functions[Int(partner.function)].resultType == .scalar(.boolean),
                      partner.negator == nil || partner.negator == symbol else {
                    throw JedError("42P13", "invalid operator negator")
                }
            } else if !shells { throw JedError("42883", "negator does not exist") }
        }
        if let reverse { operators[reverse].commutator = symbol }
        if let opposite { operators[opposite].negator = symbol }
        operators.append(HostOperator(symbol: symbol, function: UInt64(index), left: leftType, right: rightType,
                                      commutator: commutator, negator: negator, selectivity: selectivity))
    }

    static func genericOperator(_ symbol: String) -> Bool {
        symbol == "^" || (SQLLexer.isPrefixToken(symbol) && SQLLexer.isOperator(symbol)
            && !["~", "!~", "~*", "!~*", "~~"].contains(symbol))
    }

    static let overloadable: Set<String> = {
        var result: Set<String> = []
        for row in GeneratedSpec.overloadableOperators { result.insert(row) }
        return result
    }()
}

/// The resolver's host-slot coercion (host-types.md §6.2).
internal enum HostCoercion {
    static func unknown(_ syntax: SQLExpression, target: SQLType) -> Bool {
        switch syntax.kind {
        case .string, .null: true
        case .parameter: true
        case .parenthesized(let child): unknown(child, target: target)
        default: false
        }
    }

    /// PostgreSQL's func_select_candidate over the categories, at each unknown
    /// argument position, when more than one host candidate remains.
    /// The slot categories of the built-in binary operators spelled `symbol`.
    static func builtinOperatorSlots(_ symbol: String) -> [[(UInt8, Bool)]] {
        GeneratedSpec.functions.compactMap { fact in
            guard fact.category == "operator", case .text(let spelled) = fact.metadata["symbol"], spelled == symbol,
                  case .array(let families) = fact.metadata["arg_families"], families.count == 2 else { return nil }
            return families.map { family in
                guard case .text(let name) = family else { return (85, false) }
                return familyCategory(name)
            }
        }
    }
    static func familyCategory(_ family: String) -> (UInt8, Bool) {
        if family.hasPrefix("any") { return (80, false) }
        let scalar: ScalarType?
        switch family {
        case "numeric", "float": scalar = .f64
        case "integer": scalar = .i64
        default: scalar = ScalarType.allCases.first { $0.name == family }
        }
        guard let scalar else { return (85, false) }
        return HostRegistry.category(.scalar(scalar))
    }
    /// func_select_candidate's unknown-position narrowing over slot categories:
    /// the index of the one candidate left, or -1.
    static func pickCategory(_ candidates: [[(UInt8, Bool)]], unknown: [Bool]) -> Int {
        if candidates.count == 1 { return 0 }
        var category = [UInt8](repeating: 0, count: unknown.count), preferred = [Bool](repeating: false, count: unknown.count)
        for i in unknown.indices where unknown[i] {
            var conflict = false
            for (k, c) in candidates.enumerated() {
                if k == 0 { category[i] = c[i].0; preferred[i] = c[i].1 }
                else if c[i].0 == category[i] { preferred[i] = preferred[i] || c[i].1 }
                else if c[i].0 == 83 { category[i] = c[i].0; preferred[i] = c[i].1 }
                else { conflict = true }
            }
            if conflict && category[i] != 83 { return -1 }
        }
        var kept = -1
        for (k, c) in candidates.enumerated() {
            let keep = unknown.indices.allSatisfy { i in !unknown[i] || (c[i].0 == category[i] && (!preferred[i] || c[i].1)) }
            if keep { if kept >= 0 { return -1 }; kept = k }
        }
        return kept
    }
    static func narrow<C>(_ candidates: [C], syntax: [SQLExpression], original: [ResolvedExpression],
                          slots: (C) -> [SQLType]) -> [C] {
        guard candidates.count > 1 else { return candidates }
        var remaining = candidates
        for index in syntax.indices where original[index].type == nil || unknown(syntax[index], target: .scalar(.text)) {
            guard remaining.count > 1 else { break }
            let categories = remaining.map { HostRegistry.category(slots($0)[index]) }
            let chosen: UInt8
            if categories.contains(where: { $0.0 == 83 }) { chosen = 83 }
            else if Set(categories.map(\.0)).count == 1 { chosen = categories[0].0 }
            else { return remaining }
            remaining = remaining.filter { HostRegistry.category(slots($0)[index]).0 == chosen }
            if remaining.contains(where: { HostRegistry.category(slots($0)[index]).1 }) {
                remaining = remaining.filter { HostRegistry.category(slots($0)[index]).1 }
            }
        }
        return remaining
    }

    /// Converts a resolved argument (or re-resolves an unknown one) into a slot.
    static func convert(_ argument: ResolvedExpression, syntax: SQLExpression, to slot: TypeDescriptor,
                        resolve: FunctionResolver.Resolve) throws -> ResolvedExpression {
        if argument.type == nil || unknown(syntax, target: slot.type) && argument.type?.type != slot.type {
            if argument.type == nil || isLiteral(syntax) { return try resolve(syntax, slot) }
        }
        guard let source = argument.type, source.type != slot.type else { return argument }
        if case .scalar = source.type, case .scalar = slot.type {
            if FunctionResolver.numericLiteral(syntax) != nil { return try resolve(syntax, slot) }
            return ResolvedExpression(type: slot, node: .convert(argument, slot), position: argument.position)
        }
        guard let cast = HostScope.registry?.cast(from: source.type, to: slot.type) else {
            throw JedError("42804", "cannot convert \(source.type.name) to \(slot.type.name)")
        }
        return castCall(argument, cast)
    }
    static func into(_ argument: ResolvedExpression, _ target: SQLType) -> ResolvedExpression {
        guard let source = argument.type?.type, case .host = source,
              let cast = HostScope.registry?.implicitCast(from: source, to: target) else { return argument }
        return castCall(argument, cast)
    }

    /// A family slot cannot pick between two of its members. Separate
    /// per-type kernels compete at their registered coercion costs.
    static func builtinCast(_ registry: HostRegistry, source: SQLType, name: String, slot: Int) throws -> HostCast? {
        let choices = registry.casts.filter { cast in
            guard cast.context == .implicit, cast.source.type == source else { return false }
            if case .scalar = cast.target.type { return true }
            return false
        }
        guard choices.count > 1 else { return choices.first }
        var fitting: [HostCast] = []
        for kernel in GeneratedSpec.kernels.values where kernel.builtin == name && kernel.arguments.indices.contains(slot) {
            let matches = choices.filter { kernel.arguments[slot].admits($0.target.type) }
            if matches.count == 1, !fitting.contains(where: { $0.target.type == matches[0].target.type }) {
                fitting.append(matches[0])
            }
        }
        guard let best = fitting.map(\.coercionCost).min() else { return nil }
        let winners = fitting.filter { $0.coercionCost == best }
        guard winners.count == 1 else { throw JedError("42725", "function is not unique: \(name)") }
        return winners[0]
    }

    static func isLiteral(_ syntax: SQLExpression) -> Bool {
        switch syntax.kind {
        case .string, .null: true
        case .parenthesized(let child): isLiteral(child)
        default: false
        }
    }

    /// A registered cast is a call of its function (host-types.md §5.2).
    static func castCall(_ argument: ResolvedExpression, _ cast: HostCast) -> ResolvedExpression {
        ViewRoutineUsage.current?.selected(14, cast.source.type.name, [cast.target.type.name])
        let fact = FunctionSpecFact(category: "host", name: cast.name.description, kind: "function", metadata: [
            "result": .text(cast.target.type.name), "null": .text("propagates"), "cost": .integer(cast.cost),
            "volatility": .text(cast.volatility)])
        let function = ResolvedFunction(metadata: fact, arguments: [argument], resultType: cast.target,
                                        evaluationOrder: [0], constantArguments: [FunctionResolver.isConstant(argument)],
                                        hostID: cast.function, hostCallIdentity: HostCallIdentity(), hostCast: true, castKernel: cast.kernel)
        return ResolvedExpression(type: cast.target, node: .call(function), position: argument.position)
    }
}

extension ExpressionResolver {
    /// `left SYMBOL right` over the host operators of an overloadable symbol
    /// (extensibility.md §4.2.2, host-types.md §6). An operand of a host type
    /// goes straight to the host operators; otherwise the built-in resolution
    /// runs first and its operator-mismatch error stands when none matches.
    func hostBinary(_ op: String, _ left: SQLExpression, _ right: SQLExpression, position: Int,
                    builtin: (Operand, Operand) throws -> ResolvedExpression) throws -> ResolvedExpression? {
        guard let registry = HostScope.registry,
              !registry.operators(op).isEmpty else { return nil }
        let lhs = Operand(left, resolver: self), rhs = Operand(right, resolver: self)
        var hostOperand = false
        for operand in [lhs, rhs] where !adaptable(operand.syntax) {
            if case .host = try operand.resolve().type?.type { hostOperand = true }
        }
        if GeneratedSpec.hostPredicateOperators.contains(op) && !hostOperand { return try builtin(lhs, rhs) }
        var builtinError: Error?
        if !hostOperand {
            do { return try builtin(lhs, rhs) }
            catch let error as JedError where ["42883", "42804", "42725"].contains(error.code) { builtinError = error }
        }
        if let resolved = try hostOperator(op, lhs, rhs, registry: registry, position: position) { return resolved }
        if let builtinError { throw builtinError }
        return try builtin(lhs, rhs)
    }

    private func hostOperator(_ op: String, _ lhs: Operand, _ rhs: Operand,
                              registry: HostRegistry, position: Int) throws -> ResolvedExpression? {
        let operators = registry.operators(op), syntax = [lhs.syntax, rhs.syntax]
        let unknown = syntax.map { HostCoercion.unknown($0, target: .scalar(.text)) }
        var args = try [lhs.resolve(), rhs.resolve()]
        func earliest(_ entries: [HostOperator]) -> [HostOperator] {
            func rank(_ entry: HostOperator) -> Int { hostFunctions.first(where: { $0.id == entry.function })?.componentPriority ?? 0 }
            guard let priority = entries.map(rank).min() else { return [] }
            return entries.filter { rank($0) == priority }
        }
        func typeOf(_ i: Int) -> SQLType? { unknown[i] ? nil : args[i].type?.type }
        func call(_ entry: HostOperator) throws -> ResolvedExpression {
            for i in 0..<2 {
                let slot = i == 0 ? entry.left : entry.right
                args[i] = try HostCoercion.convert(args[i], syntax: syntax[i], to: slot) { try self.resolve($0, expected: $1) }
                if slot.domain != nil && args[i].type?.domain != slot.domain, let plan = try domainPlan(slot) {
                    args[i] = ResolvedExpression(type: slot, node: .domainCheck(args[i], plan), position: args[i].position)
                }
            }
            guard let signature = hostFunctions.first(where: { $0.id == entry.function }) else {
                throw JedError("42883", "host function is unavailable")
            }
            let fact = FunctionSpecFact(category: "host", name: op, kind: "function", metadata: [
                "result": .text(signature.result.name), "null": .text(signature.nullBehavior), "cost": .integer(signature.cost),
                "volatility": .text(signature.volatility)])
            var function = ResolvedFunction(metadata: fact, arguments: args, resultType: TypeDescriptor(signature.result),
                                            evaluationOrder: [0, 1], constantArguments: args.map(FunctionResolver.isConstant),
                                            hostID: entry.function, hostCallIdentity: HostCallIdentity())
            ViewRoutineUsage.current?.selected(12, op, [entry.left.type.name, entry.right.type.name])
            function.hostOperator = true
            function.selectivity = entry.selectivity
            return ResolvedExpression(type: function.resultType, node: .call(function), position: position)
        }
        // Exact.
        if let entry = operators.first(where: { $0.left.type == typeOf(0) && $0.right.type == typeOf(1) }) { return try call(entry) }
        // An unknown operand first assumes the other's type: (T, T) wins outright.
        for i in 0..<2 where unknown[i] {
            guard let known = typeOf(1 - i) else { continue }
            if let entry = operators.first(where: { $0.left.type == known && $0.right.type == known }) { return try call(entry) }
        }
        // Every operand unknown: the symbol's built-in operators are candidates
        // too, as PostgreSQL's set holds them (host-types.md §6.2).
        if unknown.allSatisfy({ $0 }) {
            let fitting = earliest(operators.filter { entry in
                [entry.left.type, entry.right.type].allSatisfy { slot in
                    if case .host = slot { return true }
                    if case .scalar = slot { return true }
                    return false
                }
            })
            guard !fitting.isEmpty else { return nil }
            var rows = fitting.map { [HostRegistry.category($0.left.type), HostRegistry.category($0.right.type)] }
            rows += HostCoercion.builtinOperatorSlots(op)
            let picked = HostCoercion.pickCategory(rows, unknown: [true, true])
            guard picked >= 0, picked < fitting.count else {
                throw JedError("42725", "operator is not unique: unknown \(op) unknown")
            }
            return try call(fitting[picked])
        }
        // Coerced candidates.
        var scored: [(HostOperator, Int)] = []
        for entry in operators {
            var score = 0, fits = true
            for i in 0..<2 {
                let slot = (i == 0 ? entry.left : entry.right).type
                guard let source = typeOf(i) else { continue }
                if source == slot { continue }
                if case .scalar(let s) = source, case .scalar(let t) = slot,
                   let cost = TypeRules.argumentCoercion(from: s, to: t, literal: FunctionResolver.numericLiteral(syntax[i])) {
                    score += cost
                } else if let cast = registry.implicitCast(from: source, to: slot) { score += cast.coercionCost }
                else { fits = false; break }
            }
            if fits { scored.append((entry, score)) }
        }
        guard let best = scored.map(\.1).min() else { return nil }
        var candidates = earliest(scored.filter { $0.1 == best }.map(\.0))
        if candidates.count > 1 {
            candidates = HostCoercion.narrow(candidates, syntax: syntax, original: args.enumerated().map { unknown[$0.offset] ? ResolvedExpression(type: nil, node: .constant(.null), position: 0) : $0.element },
                                             slots: { [$0.left.type, $0.right.type] })
            guard candidates.count == 1 else {
                throw JedError("42725", "operator is not unique: \(typeOf(0)?.name ?? "unknown") \(op) \(typeOf(1)?.name ?? "unknown")")
            }
        }
        return try call(candidates[0])
    }

    /// A comparison between two different types an implicit cast reconciles
    /// (host-types.md §5.2): the side the one-way cast reaches is converted.
    func reconcileHost(_ a: ResolvedExpression, _ b: ResolvedExpression) -> (ResolvedExpression, ResolvedExpression)? {
        guard let registry = HostScope.registry, let left = a.type?.type, let right = b.type?.type, left != right else { return nil }
        func hosted(_ type: SQLType) -> Bool {
            switch type { case .host: true; case .array(let element): hosted(element); default: false }
        }
        guard hosted(left) || hosted(right) else { return nil }
        let forward = registry.implicitCast(from: left, to: right), backward = registry.implicitCast(from: right, to: left)
        if let forward, backward == nil { return (HostCoercion.castCall(a, forward), b) }
        if let backward, forward == nil { return (a, HostCoercion.castCall(b, backward)) }
        return nil
    }
}
