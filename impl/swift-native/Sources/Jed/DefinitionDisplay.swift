extension CatalogDefinition {
    /// Reconstruct CREATE statements using the stored spellings, including for
    /// unbound signatures, without needing to look up the current environment.
    var displayRow: [SQLValue] {
        let identifier = ExplainExpression.identifier
        let quote = ExplainExpression.quote
        func optional(_ field: SQLText?) -> SQLValue { field.map(SQLValue.text) ?? .null }
        func text(_ field: String) -> SQLValue { .text(SQLText(validatedUTF8: Array(field.utf8))) }
        switch group {
        case 11:
            let parameters = arguments.enumerated().map { index, type in
                var value = variadic && index == arguments.count - 1 ? "VARIADIC " : ""
                if let name = parameterNames[index] { value += identifier(name) + " " }
                value += type.description
                if let expr = defaults[index] { value += " DEFAULT \(expr)" }
                return value
            }.joined(separator: ", ")
            var resultText = result?.description ?? ""
            if returns == 1 { resultText = "SETOF " + resultText }
            if returns == 2 {
                resultText = "TABLE(" + columns.map { "\(identifier($0.0)) \($0.1)" }.joined(separator: ", ") + ")"
            }
            let definition = "CREATE FUNCTION \(identifier(name))(\(parameters)) RETURNS \(resultText) LANGUAGE internal"
                + (returns == 3 ? " WINDOW" : "") + " AS \(quote(implementation.description))"
            return [.text(name), text(parameters), text(resultText), .text(implementation), text(definition)]
        case 12:
            let restriction = ["opaque", "match", "matching"][Int(flags)]
            let left = arguments[0].utf8.isEmpty ? nil : arguments[0]
            var clauses = ["FUNCTION = \(identifier(implementation))"]
            if let left { clauses.append("LEFTARG = \(left)") }
            clauses.append("RIGHTARG = \(arguments[1])")
            if let commutator = attributes["commutator"] { clauses.append("COMMUTATOR = \(commutator)") }
            if let negator = attributes["negator"] { clauses.append("NEGATOR = \(negator)") }
            if flags != 0 { clauses.append("RESTRICT = \(restriction)") }
            let definition = "CREATE OPERATOR \(name) (" + clauses.joined(separator: ", ") + ")"
            return [.text(name), optional(left), .text(arguments[1]), .text(implementation),
                optional(attributes["commutator"]), optional(attributes["negator"]), text(restriction), text(definition)]
        case 13:
            let types = arguments.map(\.description)
            var signature = types.isEmpty ? "*" : types.joined(separator: ", ")
            if let count = directCount {
                signature = types.prefix(count).joined(separator: ", ") + (count > 0 ? " " : "")
                    + "ORDER BY " + types.dropFirst(count).joined(separator: ", ")
            }
            var clauses: [String] = []
            let kernel = flags == 128 ? implementation : nil
            if let kernel { clauses.append("KERNEL = \(quote(kernel.description))") }
            for key in ["sfunc", "stype", "finalfunc", "initcond", "msfunc", "minvfunc", "mstype",
                        "mfinalfunc", "minitcond", "combinefunc"] {
                guard let value = attributes[key] else { continue }
                let rendered = key.hasSuffix("cond") ? quote(value.description)
                    : key.hasSuffix("type") ? value.description : identifier(value)
                clauses.append("\(key.uppercased()) = \(rendered)")
                if key == "finalfunc", flags & 64 != 0 { clauses.append("FINALFUNC_EXTRA") }
            }
            if flags & 32 != 0 { clauses.append("HYPOTHETICAL") }
            let definition = "CREATE AGGREGATE \(identifier(name))(\(signature)) (" + clauses.joined(separator: ", ") + ")"
            return [.text(name), text(signature), optional(attributes["sfunc"]), optional(attributes["stype"]),
                optional(attributes["finalfunc"]), optional(attributes["initcond"]), optional(kernel), text(definition)]
        case 14:
            let context = ["explicit", "assignment", "implicit"][Int(flags)]
            let definition = "CREATE CAST (\(name) AS \(arguments[0])) WITH FUNCTION \(identifier(implementation))(\(name))"
                + (flags == 0 ? "" : " AS \(context.uppercased())")
            return [.text(name), .text(arguments[0]), .text(implementation), text(context), text(definition)]
        default: return []
        }
    }
}
