import Foundation

/// Plan spelling consumes resolved nodes. An explicit work stack keeps a flat
/// SQL operator chain from turning into recursive host calls during rendering.
internal enum ExplainExpression {
    private enum Work { case node(ResolvedExpression), text(String) }

    static func render(_ expression: ResolvedExpression) throws -> String {
        try render(expression, column: { $0 })
    }
    static func render(_ expression: ResolvedExpression, column: (Int) -> Int) throws -> String {
        var pending: [Work] = [.node(expression)], output = ""
        func list(_ expressions: [ResolvedExpression], start: String, end: String) -> [Work] {
            var result: [Work] = [.text(start)]
            for (index, expression) in expressions.enumerated() {
                if index > 0 { result.append(.text(", ")) }
                result.append(.node(expression))
            }
            result.append(.text(end)); return result
        }
        func binary(_ op: String, _ left: ResolvedExpression, _ right: ResolvedExpression) -> [Work] {
            [.text("("), .node(left), .text(" \(op) "), .node(right), .text(")")]
        }
        while let work = pending.popLast() {
            guard case .node(let expression) = work else {
                if case .text(let text) = work { output += text }; continue
            }
            let pieces: [Work]
            switch expression.node {
            case .constant(let value): pieces = [.text(try literal(value, type: expression.type))]
            case .column(let slot): pieces = [.text("#\(column(slot))")]
            case .outerColumn(let reference): pieces = [.text("outer(\(reference.depth),\(reference.index))")]
            case .parameter(let index): pieces = [.text("$\(index)")]
            case .currentTimestamp: pieces = [.text("current_timestamp")]
            case .currentDate: pieces = [.text("current_date")]
            case .dateInput(let text): pieces = [.text("cast(\(quote(text.description)) as date)")]
            case .cast(let source, let target, _):
                // A built-in target renders by its name alone; a host typmod is
                // part of the name it is spelled with (host-types.md §2.5).
                var named = target; named.decimal = nil; named.textLimit = nil; named.temporal = nil
                pieces = [.text("cast("), .node(source), .text(" as \(SystemRelationPlan.typeText(named)))")]
            case .convert(let source, let target):
                // An element-wise unifying host cast renders as array_cast (host-types.md §5.2).
                if case .array(let from)? = source.type?.type, case .array(let to) = target.type, from != to,
                   TypeRules.hostInvolved(from) || TypeRules.hostInvolved(to) {
                    pieces = [.text("array_cast("), .node(source), .text(")")]
                } else { pieces = [.node(source)] }
            case .domainCheck(let source, _):
                if case .cast = source.node { pieces = [.node(source)] }
                else { pieces = [.text("cast("), .node(source), .text(" as \(SystemRelationPlan.typeText(expression.type ?? TypeDescriptor(.scalar(.text)))))")] }
            case .unary(let op, let source): pieces = [.text("(\(op) "), .node(source), .text(")")]
            case .binary(let op, let a, let b, _), .rangeOperation(let op, let a, let b, _): pieces = binary(op, a, b)
            case .inList(let items):
                // The left-deep chain's parenthesization (cost.md §7f).
                var result: [Work] = [.text(String(repeating: "(", count: items.count - 1)), .node(items[0])]
                for item in items.dropFirst() { result += [.text(" or "), .node(item), .text(")")] }
                pieces = result
            case .isNull(let source, let negated): pieces = [.text("("), .node(source), .text(negated ? " is not null)" : " is null)")]
            case .distinct(let a, let b, _, let negated): pieces = binary(negated ? "is not distinct from" : "is distinct from", a, b)
            case .conditional(let arms, let fallback):
                var result: [Work] = [.text("(case")]
                for (condition, value) in arms { result += [.text(" when "), .node(condition), .text(" then "), .node(value)] }
                if let fallback { result += [.text(" else "), .node(fallback)] }
                result.append(.text(" end)")); pieces = result
            case .coalesce(let values): pieces = list(values, start: "coalesce(", end: ")")
            case .extreme(let values, let greatest): pieces = list(values, start: greatest ? "greatest(" : "least(", end: ")")
            case .nullif(let a, let b, _): pieces = list([a, b], start: "nullif(", end: ")")
            case .row(let values): pieces = list(values, start: "row(", end: ")")
            case .field(let source, let slot): pieces = [.text("field("), .node(source), .text(", \(slot))")]
            case .array(let values, _): pieces = list(values, start: "array[", end: "]")
            case .subscriptValue(let source, let subscripts):
                var result: [Work] = [.node(source)]
                for item in subscripts {
                    result.append(.text("["))
                    if item.isSlice {
                        if let lower = item.lower { result.append(.node(lower)) }
                        result.append(.text(":"))
                    }
                    if let upper = item.upper { result.append(.node(upper)) }
                    result.append(.text("]"))
                }
                pieces = result
            case .quantified(let op, let all, let a, let b, _):
                pieces = [.node(a), .text(" \(op) \(all ? "all" : "any")("), .node(b), .text(")")]
            case .call(let call) where call.hostID != nil:
                if call.hostOperator, call.arguments.count == 2 {
                    pieces = binary(call.name, call.arguments[0], call.arguments[1])
                } else if call.hostOperator, let argument = call.arguments.first {
                    pieces = [.text("(" + call.name + " "), .node(argument), .text(")")]
                } else { pieces = list(call.arguments, start: call.name + "(", end: ")") }
            case .call(let call):
                if call.arguments.count == 2, case .array = call.arguments[0].type?.type,
                   let name = ["@>": "contains", "<@": "contained_by", "&&": "overlaps"][call.name] {
                    // Array containment renders as its function (the supported cores' form).
                    pieces = list(call.arguments, start: name + "(", end: ")")
                } else if call.arguments.count == 2, ["||", "->", "->>", "#>", "#>>", "@>", "<@", "?", "?|", "?&", "-", "#-", "@?", "@@", "&&"].contains(call.name) {
                    pieces = binary(call.name, call.arguments[0], call.arguments[1])
                } else {
                    let name = ["substring": "substr", "position": "strpos"][call.name] ?? call.name
                    pieces = list(call.arguments, start: name + "(", end: ")")
                }
            case .pattern(let pattern):
                let op: String
                if pattern.like { op = (pattern.negated ? "not " : "") + (pattern.insensitive ? "ilike" : "like") }
                else if pattern.similar { op = pattern.negated ? "not similar to" : "similar to" }
                else { op = (pattern.negated ? "!" : "") + "~" + (pattern.insensitive ? "*" : "") }
                pieces = binary(op, pattern.subject, pattern.pattern)
            case .subquery(let query):
                switch query.kind {
                case .scalar: pieces = [.text("(subquery)")]
                case .exists: pieces = [.text("exists(subquery)")]
                case .membership(let op, let all, let negated, let membership, let operand):
                    pieces = [.text("("), .node(operand), .text(membership ? (negated ? " not in (subquery))" : " in (subquery))") : " \(op) \(all ? "all" : "any")(subquery))")]
                }
            case .json(let json):
                var result: [Work] = [.text(json.name + "("), .node(json.context)]
                if let path = json.path { result += [.text(", "), .node(path)] }
                for (index, passing) in json.passing.enumerated() {
                    result.append(.text(index == 0 ? " passing " : ", "))
                    if passing.value.type?.type == .scalar(.json) { result += [.text("cast("), .node(passing.value), .text(" as jsonb)")] }
                    else { result.append(.node(passing.value)) }
                    result.append(.text(" as " + identifier(passing.name)))
                }
                if json.name == "json" {
                    if json.uniqueKeys { result.append(.text(" with unique keys")) }
                } else {
                    result.append(.text(" returning " + SystemRelationPlan.typeText(json.result)))
                    if json.name == "json_query" {
                        result.append(.text(" " + (json.wrapper.map { "with " + $0 } ?? "without") + " array wrapper keep quotes on scalar string"))
                    }
                    for (name, behavior) in [("empty", json.onEmpty), ("error", json.onError)] {
                        if json.name == "json_exists", name == "empty" { continue }
                        result.append(.text(" " + (behavior?.action ?? (json.name == "json_exists" ? "false" : "null"))))
                        if let value = behavior?.value { result += [.text(" "), .node(value)] }
                        result.append(.text(" on " + name))
                    }
                }
                result.append(.text(")")); pieces = result
            }
            pending.append(contentsOf: pieces.reversed())
        }
        return output
    }
    /// Bound details admit only the frozen scalar literal spellings. NULL and
    /// other resolved values use the placeholder; verbose expressions retain
    /// their complete rendering separately.
    static func bound(_ expression: ResolvedExpression) throws -> String {
        switch expression.node {
        case .parameter(let index): return "$\(index)"
        case .outerColumn: return "outer"
        case .column: return "join"
        case .constant(let value):
            switch value {
            case .integer, .boolean, .decimal, .f32, .f64:
                return try literal(value, type: expression.type)
            case .text(let text):
                return quote(text.description).replacingOccurrences(of: "\n", with: "\\n")
                    .replacingOccurrences(of: "\r", with: "\\r").replacingOccurrences(of: "\t", with: "\\t")
            default: return "<value>"
            }
        default: return "<value>"
        }
    }

    static func identifier(_ value: SQLText) -> String {
        let bytes = Array(value.description.utf8)
        let plain = !bytes.isEmpty && bytes.enumerated().allSatisfy { index, byte in
            (byte >= 97 && byte <= 122) || byte == 95 || (index > 0 && byte >= 48 && byte <= 57)
        }
        if plain { return value.description }
        var output: [UInt8] = [34]
        for byte in bytes { output.append(byte); if byte == 34 { output.append(byte) } }
        output.append(34); return String(decoding: output, as: UTF8.self)
    }
    static func quote(_ text: String) -> String {
        var output: [UInt8] = [39]
        for byte in text.utf8 { output.append(byte); if byte == 39 || byte == 92 { output.append(byte) } }
        output.append(39); return String(decoding: output, as: UTF8.self)
    }
    static func literal(_ value: SQLValue, type: TypeDescriptor?) throws -> String {
        switch value {
        case .null: return "NULL"
        case .boolean(let value): return value ? "true" : "false"
        case .integer(let value): return String(value)
        case .decimal(let value): return value.description
        case .f32, .f64: return try FloatText.render(value).description
        default:
            guard let type else { throw JedError("XX000", "typed EXPLAIN constant has no descriptor") }
            return quote(try ContainerText.render(value, type: type).description)
        }
    }
}
