/// Catalog-driven proof used only by the logical rewrite. Resource aborts retain
/// their selected-plan timing; ordinary scalar errors may never be moved earlier.
internal enum PushdownSafety {
    /// `outer` admits a depth-1 outer column as a value (MERGE's source side).
    static func value(_ expression: ResolvedExpression, parameters: [SQLValue]? = nil, planningProbe: PlanningProbe? = nil, outer: Bool = false) -> Bool {
        func value(_ child: ResolvedExpression) -> Bool { PushdownSafety.value(child, parameters: parameters, planningProbe: planningProbe, outer: outer) }
        switch expression.node {
        case .column, .parameter: return true
        case .outerColumn(let reference): return outer && reference.depth == 1
        case .constant(let value): if case .composite = value { return false }; return true
        case .cast(let source, let target, _), .convert(let source, let target):
            return value(source) && cast(source.type, target, fact: "traps") == false
        case .domainCheck: return false
        case .call(let function):
            if let id = function.hostID, let environment = HostScope.environment, id < environment.functions.count {
                let host = environment.functions[Int(id)]
                return !host.traps && host.volatility != .volatile && function.arguments.allSatisfy(value)
            }
            if function.hostID == nil && (function.name == "substr" || function.name == "substring"),
               function.arguments.count >= 2, integer(function.arguments[1].type), function.arguments.allSatisfy(value) {
                if function.arguments.count == 2 { return true }
                switch literal(function.arguments[2], parameters: parameters, planningProbe: planningProbe) {
                case .null: return true
                case .integer(let length): return length >= 0
                default: return false
                }
            }
            if function.hostID == nil && function.name == "regexp_like", function.arguments.allSatisfy(value) {
                let args = function.arguments
                var insensitive = false
                if args.count == 3 {
                    guard let flags = literal(args[2], parameters: parameters, planningProbe: planningProbe) else { return false }
                    if flags.isNull { return true }
                    guard case .text(let text) = flags, text.utf8.allSatisfy({ $0 == 105 }) else { return false }
                    insensitive = !text.utf8.isEmpty
                }
                guard let pattern = literal(args[1], parameters: parameters, planningProbe: planningProbe) else { return false }
                if pattern.isNull || function.regex?.program != nil { return true }
                guard !insensitive, case .text(let text) = pattern else { return false }
                return (try? RegexProgram.compile(pattern: text, options: RegexOptions(ignoreCase: false))) != nil
            }
            return function.hostID == nil && !FunctionResolver.strings(function.metadata.metadata, "arg_families").contains(where: { $0.hasPrefix("any") })
                && function.metadata.metadata["traps"] == .boolean(false)
                && function.arguments.allSatisfy(value)
        case .binary(let op, let left, let right, let type):
            // An integer `/` or `%` traps only on a zero divisor and on MIN / -1;
            // a plan-time literal divisor outside {0, -1} (or NULL) is proven
            // (planner.md §3.5).
            guard op == "/" || op == "%", integer(type), integer(left.type), integer(right.type),
                  value(left) else { return false }
            guard let divisor = literal(right, parameters: parameters, planningProbe: planningProbe) else { return false }
            switch divisor {
            case .null: return true
            case .integer(let v): return v != 0 && v != -1
            default: return false
            }
        default: return false
        }
    }
    private static func integer(_ type: TypeDescriptor?) -> Bool {
        switch type?.type {
        case .scalar(.i16), .scalar(.i32), .scalar(.i64): return true
        default: return false
        }
    }
    /// A literal, or a parameter read through the custom-plan frame (an
    /// unbound one, or the probe frame, is never proven). An implicit
    /// conversion of a literal is read through.
    private static func literal(_ expression: ResolvedExpression, parameters: [SQLValue]?, planningProbe: PlanningProbe?) -> SQLValue? {
        switch expression.node {
        case .constant(let value): return value
        case .parameter(let index): return PlanningProbe.parameter(index, parameters: parameters, probe: planningProbe)
        default: return nil
        }
    }
    static func predicate(_ expression: ResolvedExpression, parameters: [SQLValue]? = nil, planningProbe: PlanningProbe? = nil, outer: Bool = false) -> Bool {
        switch expression.node {
        case .binary(let op, let left, let right, let type):
            if op == "and" || op == "or" { return predicate(left, parameters: parameters, planningProbe: planningProbe, outer: outer) && predicate(right, parameters: parameters, planningProbe: planningProbe, outer: outer) }
            guard ["=", "<>", "!=", "<", "<=", ">", ">="].contains(op), value(left, parameters: parameters, planningProbe: planningProbe, outer: outer),
                  value(right, parameters: parameters, planningProbe: planningProbe, outer: outer) else { return false }
            return ["=", "<>", "!="].contains(op) || (type.collation?.description ?? "C") == "C"
        case .inList(let items): return items.allSatisfy { predicate($0, parameters: parameters, planningProbe: planningProbe, outer: outer) }
        case .unary("not", let child): return predicate(child, parameters: parameters, planningProbe: planningProbe, outer: outer)
        case .isNull(let child, _): return value(child, parameters: parameters, planningProbe: planningProbe, outer: outer)
        case .distinct(let left, let right, _, _):
            return value(left, parameters: parameters, planningProbe: planningProbe, outer: outer) && value(right, parameters: parameters, planningProbe: planningProbe, outer: outer)
        case .pattern(let pattern):
            guard value(pattern.subject, parameters: parameters, planningProbe: planningProbe, outer: outer) else { return false }
            if !pattern.like {
                // A regex traps only when its pattern fails to compile: proven
                // when compiled at resolve, or for a case-sensitive plan-time
                // literal that is NULL or compiles.
                if pattern.program != nil { return true }
                if pattern.similar, case .call(let translation) = pattern.pattern.node,
                   translation.hostID == nil, translation.name == "similar_to_escape" {
                    let values = translation.arguments.compactMap {
                        literal($0, parameters: parameters, planningProbe: planningProbe)
                    }
                    guard values.count == translation.arguments.count else { return false }
                    if values.contains(where: { $0.isNull }) { return true }
                    let text = values.compactMap { value -> SQLText? in
                        if case .text(let input) = value { return input }
                        return nil
                    }
                    guard text.count == values.count,
                          let result = try? Similar.translate(text[0], escape: text.count == 2 ? text[1] : nil) else { return false }
                    return (try? RegexProgram.compile(pattern: result.text, options: RegexOptions(ignoreCase: false, dotAll: true))) != nil
                }
                guard !pattern.insensitive,
                      let input = literal(pattern.pattern, parameters: parameters, planningProbe: planningProbe) else { return false }
                if input.isNull { return true }
                guard case .text(let text) = input else { return false }
                return (try? RegexProgram.compile(pattern: text, options: RegexOptions(ignoreCase: false, dotAll: pattern.similar))) != nil
            }
            let literal: SQLValue
            switch pattern.pattern.node {
            case .constant(let input): literal = input
            case .parameter(let index):
                guard let input = PlanningProbe.parameter(index, parameters: parameters, probe: planningProbe) else { return false }
                literal = input
            default: return false
            }
            if literal.isNull { return true }
            guard case .text(let text) = literal else { return false }
            var escaped = false
            for byte in text.utf8 {
                if escaped { escaped = false }
                else if byte == 92 { escaped = true }
            }
            return !escaped
        default: return value(expression, parameters: parameters, planningProbe: planningProbe, outer: outer)
        }
    }
    static func preservesEquality(_ expression: ResolvedExpression) -> Bool {
        var preserves = true
        StoredExpressionDependencies.walk([expression]) { node in
            switch node.node {
            case .cast(let source, let target, _), .convert(let source, let target):
                if cast(source.type, target, fact: "preserves_equality") == false { preserves = false }
            case .call(let call):
                if let id = call.hostID {
                    guard let environment = HostScope.environment, id < environment.functions.count,
                          environment.functions[Int(id)].preservesEquality else { preserves = false; return }
                } else if call.metadata.metadata["preserves_equality"] == .boolean(false) { preserves = false }
            default: break
            }
        }
        return preserves
    }
    private static func cast(_ source: TypeDescriptor?, _ target: TypeDescriptor, fact: String) -> Bool? {
        if fact == "traps", target.decimal != nil { return true }
        guard let source else { return fact == "preserves_equality" }
        // Surviving same-family casts may round temporal typmods and trap.
        guard case .scalar(let from) = source.type, case .scalar(let to) = target.type else { return nil }
        let row = TypeRules.rows(GeneratedSpec.casts, "cast").first { $0["from"] == .text(from.name) && $0["to"] == .text(to.name) }
        guard case .boolean(let value) = row?[fact] else { return nil }
        return value
    }
    static func columns(_ expression: ResolvedExpression) -> Set<Int> {
        var columns: Set<Int> = []
        StoredExpressionDependencies.walk([expression]) { if case .column(let index) = $0.node { columns.insert(index) } }
        return columns
    }
    /// All traversed forms are admitted by the proof above. Values outside that
    /// closed set remain untouched and can never become a pushed expression.
    static func rewrite(_ expression: ResolvedExpression, column: (ResolvedExpression, Int) -> ResolvedExpression) -> ResolvedExpression {
        var result = expression
        func child(_ value: ResolvedExpression) -> ResolvedExpression { rewrite(value, column: column) }
        switch expression.node {
        case .column(let index): return column(expression, index)
        case .binary(let op, let a, let b, let type): result.node = .binary(op, child(a), child(b), type)
        case .inList(let items): result.node = .inList(items.map(child))
        case .unary(let op, let input): result.node = .unary(op, child(input))
        case .isNull(let input, let negated): result.node = .isNull(child(input), negated)
        case .distinct(let a, let b, let type, let negated): result.node = .distinct(child(a), child(b), type, negated)
        case .cast(let input, let type, let mode): result.node = .cast(child(input), type, mode)
        case .convert(let input, let type): result.node = .convert(child(input), type)
        case .domainCheck(let input, let plan): result.node = .domainCheck(child(input), plan)
        case .call(var function): function.arguments = function.arguments.map(child); result.node = .call(function)
        case .pattern(let pattern):
            result.node = .pattern(ResolvedPattern(subject: child(pattern.subject), pattern: child(pattern.pattern),
                like: pattern.like, negated: pattern.negated, insensitive: pattern.insensitive,
                similar: pattern.similar, program: pattern.program))
        default: break
        }
        return result
    }
}
