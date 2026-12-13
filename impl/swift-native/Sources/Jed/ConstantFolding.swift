/// Plan-time constant folding (spec/design/planner.md §3.7). An admitted node
/// whose every operand is a constant of the fold domain is evaluated once, with
/// no row, no parameter and a fresh meter capped at 10000 units, and replaced by
/// the constant it produces. AND/OR then drop a constant operand that cannot
/// change the result. A failing evaluation leaves its subtree as written, so the
/// pass never introduces an error. Folded work becomes a leaf and charges nothing.
internal enum ConstantFolding {
    static let costLimit: Int64 = 10000

    static func fold(_ expression: ResolvedExpression?, unicode: UnicodeDatabase) -> ResolvedExpression? {
        expression.map { fold($0, unicode: unicode) }
    }

    static func fold(_ expression: ResolvedExpression, unicode: UnicodeDatabase) -> ResolvedExpression {
        var output = expression
        let f = { (child: ResolvedExpression) in fold(child, unicode: unicode) }
        switch expression.node {
        case .constant, .column, .parameter, .outerColumn, .subquery, .currentTimestamp, .currentDate, .dateInput:
            return expression
        case .cast(let source, let target, let mode): output.node = .cast(f(source), target, mode)
        case .convert(let source, let target):
            let child = f(source)
            output.node = .convert(child, target)
            // An implicit conversion charges nothing. A NULL or an integer
            // converted to another integer type is the typed literal the
            // estimator, proofs and access paths read (a failing one stays).
            if case .constant(let value) = child.node, case .scalar(let scalar) = target.type,
               value.isNull || (scalar.integerWidth != nil && { if case .integer = value { return true }; return false }()),
               let converted = evaluate(output, unicode: unicode) {
                output.node = .constant(converted)
            }
            return output
        case .domainCheck(let source, let plan): output.node = .domainCheck(f(source), plan)
        case .unary(let op, let source): output.node = .unary(op, f(source))
        case .binary(let op, let a, let b, let type): output.node = .binary(op, f(a), f(b), type)
        case .isNull(let source, let negated): output.node = .isNull(f(source), negated)
        case .distinct(let a, let b, let type, let negated): output.node = .distinct(f(a), f(b), type, negated)
        case .conditional(let arms, let fallback): output.node = .conditional(arms.map { (f($0.0), f($0.1)) }, fallback.map(f))
        case .coalesce(let children): output.node = .coalesce(children.map(f))
        case .extreme(let children, let greatest): output.node = .extreme(children.map(f), greatest: greatest)
        case .nullif(let a, let b, let type): output.node = .nullif(f(a), f(b), type)
        case .row(let children): output.node = .row(children.map(f))
        case .field(let source, let index): output.node = .field(f(source), index)
        case .call(var function):
            function.arguments = function.arguments.map(f)
            output.node = .call(function)
        case .inList(let items):
            return foldList(expression, items.map(f), unicode: unicode)
        case .array(let children, let nested): output.node = .array(children.map(f), nested: nested)
        case .subscriptValue(let source, let subscripts):
            output.node = .subscriptValue(f(source), subscripts.map {
                ResolvedSubscript(lower: $0.lower.map(f), upper: $0.upper.map(f), isSlice: $0.isSlice)
            })
        case .rangeOperation(let op, let a, let b, let type): output.node = .rangeOperation(op, f(a), f(b), type)
        case .quantified(let op, let all, let a, let b, let type): output.node = .quantified(op, all: all, f(a), f(b), type)
        case .pattern(let pattern):
            output.node = .pattern(ResolvedPattern(subject: f(pattern.subject), pattern: f(pattern.pattern), like: pattern.like,
                negated: pattern.negated, insensitive: pattern.insensitive, similar: pattern.similar, program: pattern.program))
        case .json(let json):
            func behavior(_ value: ResolvedJSONExpression.Behavior?) -> ResolvedJSONExpression.Behavior? {
                value.map { .init(action: $0.action, value: $0.value.map(f), itemCoercion: $0.itemCoercion) }
            }
            output.node = .json(ResolvedJSONExpression(name: json.name, context: f(json.context), path: json.path.map(f),
                result: json.result, passing: json.passing.map { .init(name: $0.name, value: f($0.value), formatJSON: $0.formatJSON) },
                wrapper: json.wrapper, uniqueKeys: json.uniqueKeys, onEmpty: behavior(json.onEmpty), onError: behavior(json.onError)))
        }
        guard admitted(output) else { return output }
        if operandsConstant(output), let value = evaluate(output, unicode: unicode), inDomain(value), sizeAdmitted(output, value) {
            var folded = output
            folded.node = .constant(value)
            return folded
        }
        return prune(connective(output))
    }

    /// The flat IN list folds as its left-deep OR chain, bottom-up (cost.md
    /// §7f): while the folded prefix is one operand, the next node folds as an
    /// OR does; once the prefix is a chain, a node drops only a FALSE right
    /// operand. A list folded to one operand is that operand.
    private static func foldList(_ expression: ResolvedExpression, _ items: [ResolvedExpression],
                                 unicode: UnicodeDatabase) -> ResolvedExpression {
        var chain = [items[0]]
        for item in items.dropFirst() {
            if chain.count > 1 {
                if case .constant(.boolean(false)) = item.node { continue }
                chain.append(item); continue
            }
            var node = expression
            node.node = .binary("or", chain[0], item, expression.type ?? TypeDescriptor(.scalar(.boolean)))
            if operandsConstant(node), let value = evaluate(node, unicode: unicode), inDomain(value) {
                node.node = .constant(value); chain = [node]; continue
            }
            let folded = connective(node)
            if case .binary("or", let left, let right, _) = folded.node { chain = [left, right] } else { chain = [folded] }
        }
        if chain.count == 1 { return chain[0] }
        var output = expression
        output.node = .inList(chain)
        return output
    }

    /// The output-size bound on a folded function call (planner.md §3.7).
    static let maximumCallBytes: Int64 = 1024
    private static func sizeAdmitted(_ expression: ResolvedExpression, _ value: SQLValue) -> Bool {
        switch expression.node {
        case .call, .binary("||", _, _, _): return MemorySizes.payload(value) <= maximumCallBytes
        default: return true
        }
    }

    /// CASE and COALESCE arm pruning (planner.md §3.7). A decimal node is
    /// left as written: it widens integer results, which a bare one would not.
    private static func prune(_ expression: ResolvedExpression) -> ResolvedExpression {
        if expression.type?.type == .scalar(.decimal) { return expression }
        switch expression.node {
        case .conditional(let arms, var fallback):
            var kept: [(ResolvedExpression, ResolvedExpression)] = []
            for arm in arms {
                if case .constant(let value) = arm.0.node {
                    if case .boolean(true) = value { fallback = arm.1; break }
                    if value.isNull { continue }
                    if case .boolean(false) = value { continue }
                }
                kept.append(arm)
            }
            if kept.isEmpty {
                return fallback ?? ResolvedExpression(type: expression.type, node: .constant(.null), position: expression.position)
            }
            var output = expression; output.node = .conditional(kept, fallback); return output
        case .coalesce(let children):
            var kept: [ResolvedExpression] = []
            for child in children {
                if case .constant(let value) = child.node, value.isNull { continue }
                kept.append(child)
                if constant(child) { break }
            }
            if kept.isEmpty { return ResolvedExpression(type: expression.type, node: .constant(.null), position: expression.position) }
            if kept.count == 1 { return kept[0] }
            var output = expression; output.node = .coalesce(kept); return output
        default: return expression
        }
    }

    /// The admitted interior kinds: cast to a scalar type, unary minus/plus,
    /// NOT, arithmetic, comparison, AND, OR, IS [NOT] NULL, IS [NOT] DISTINCT
    /// FROM, CASE, COALESCE, GREATEST/LEAST and the ARRAY constructor.
    private static func admitted(_ expression: ResolvedExpression) -> Bool {
        switch expression.node {
        case .cast(let source, let target, _):
            // A host typmod coercion is host code under the purity rule (host-types.md §2.5, §10).
            if case .host = target.type, target.hostTypmod != nil, source.type?.type == target.type { return HostScope.environment != nil }
            if case .host(let host) = target.type, host.stableInput { return false }
            if IndexDependencies.containsInstant(source.type?.type), target.type == .scalar(.text) { return false }
            // A pure host type's I/O casts are immutable (host-types.md §5.1).
            if case .host = target.type { return source.type == nil || source.type?.type == .scalar(.text) || source.type?.type == .scalar(.bpchar) }
            if case .host = source.type?.type { return target.type == .scalar(.text) }
            // Scalar to scalar only: array and composite casts are not folded.
            guard case .scalar = target.type else { return false }
            if let type = source.type?.type, case .scalar = type { return true }
            return source.type == nil
        case .unary(let op, _): return op == "-" || op == "+" || op == "not"
        // The Swift tree represents scalar concatenation as a binary node.
        // The immutable text and bytea kernels follow the function-call bound.
        case .binary("||", _, _, let type): return type.type == .scalar(.text) || type.type == .scalar(.bytea)
        case .binary(let op, _, _, _):
            return ["+", "-", "*", "/", "%", "=", "<>", "<", "<=", ">", ">=", "and", "or"].contains(op)
        case .isNull, .distinct, .conditional, .coalesce, .extreme, .array: return true
        case .pattern(let pattern): return pattern.like && !pattern.similar
        case .call(let function):
            // Host code declared immutable folds (planner.md §3.7).
            if function.hostID != nil {
                return HostScope.environment != nil && function.metadata.metadata["volatility"] == .text("immutable")
            }
            // Regex execution remains charged against the statement limit. An
            // array operator keeps its execution semantics even when resolved
            // through the same function as an immutable array call.
            if function.arrayOperator || function.name.hasPrefix("regexp_")
                || function.name == "substring" && function.arguments.count >= 2
                   && function.arguments[1].type?.type == .scalar(.text) { return false }
            if ["div", "gcd", "lcm", "width_bucket"].contains(function.name) { return true }
            // A failed immutable call stays in the plan. The movement
            // classification (traps) is independent of folding (§3.7).
            return function.metadata.metadata["volatility"] == .text("immutable")
        default: return false
        }
    }

    private static func operandsConstant(_ expression: ResolvedExpression) -> Bool {
        switch expression.node {
        case .cast(let source, let target, _):
            // Text to date / timestamp / interval parses the clock-relative
            // specials (date.md §6).
            if case .constant(let value) = source.node, { if case .text = value { return true }; if case .bpchar = value { return true }; return false }(),
               [.scalar(.date), .scalar(.timestamp), .scalar(.interval)].contains(target.type) { return false }
            return constant(source)
        case .unary(_, let source), .isNull(let source, _): return constant(source)
        case .pattern(let pattern): return constant(pattern.subject) && constant(pattern.pattern)
        case .call(let function): return function.arguments.allSatisfy(constant)
        case .binary(let op, let a, let b, _):
            if ["-", "=", "<>", "<", "<=", ">", ">="].contains(op) && instants(a, b) { return true }
            return constant(a) && constant(b)
        case .distinct(let a, let b, _, _): return instants(a, b) || (constant(a) && constant(b))
        case .conditional(let arms, let fallback):
            return arms.allSatisfy { constant($0.0) && constant($0.1) } && (fallback.map(constant) ?? true)
        case .coalesce(let children), .extreme(let children, _), .array(let children, _): return children.allSatisfy(constant)
        default: return false
        }
    }

    private static func instants(_ a: ResolvedExpression, _ b: ResolvedExpression) -> Bool {
        guard case .constant(.timestamptz) = a.node, case .constant(.timestamptz) = b.node else { return false }
        return true
    }

    /// A constant of the fold domain. An implicit conversion of one is
    /// transparent: the parent's evaluation applies it.
    private static func constant(_ expression: ResolvedExpression) -> Bool {
        switch expression.node {
        case .constant(let value): return inDomain(value)
        case .convert(let source, let target):
            if case .scalar = target.type { return constant(source) }
            return false
        default: return false
        }
    }

    /// NULL, the integers, decimal, f32/f64, boolean, text, bytea, uuid, and
    /// arrays of those.
    static func inDomain(_ value: SQLValue) -> Bool {
        switch value {
        case .host(let value): return value.type.codec != .timestamptz
        case .null, .integer, .boolean, .text, .decimal, .bytea, .uuid, .f32, .f64, .date, .timestamp, .interval: return true
        case .array(let array):
            return array.elements.allSatisfy {
                if case .array = $0 { return false }
                return inDomain($0)
            }
        default: return false
        }
    }

    private static func evaluate(_ expression: ResolvedExpression, unicode: UnicodeDatabase) -> SQLValue? {
        var context = ExpressionContext(meter: CostMeter(limit: costLimit))
        context.functions.unicode = unicode
        if let environment = HostScope.environment {
            context.functions.hostCall = { try environment.call($0, arguments: $1) }
            context.functions.hostFunctions = environment.functions
            context.scalar.hosts = environment.hosts
            context.scalar.hostCall = context.functions.hostCall
        }
        context.collatedKey = { try unicode.key($0, collation: $1) }
        guard let value = try? context.evaluate(expression), context.meter.resources.scalarUsed == 0 else { return nil }
        return value
    }

    /// TRUE AND x, x AND TRUE -> x; FALSE AND x -> FALSE; FALSE OR x,
    /// x OR FALSE -> x; TRUE OR x -> TRUE. A right operand that decides the
    /// connective is kept, so a left operand still runs first.
    private static func connective(_ expression: ResolvedExpression) -> ResolvedExpression {
        guard case .binary(let op, let left, let right, _) = expression.node, op == "and" || op == "or" else { return expression }
        let decides = op == "or"
        if case .constant(.boolean(let value)) = left.node {
            if value == decides {
                var output = expression
                output.node = .constant(.boolean(decides))
                return output
            }
            return right
        }
        if case .constant(.boolean(let value)) = right.node, value != decides { return left }
        return expression
    }
}
