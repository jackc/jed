/// Function, operator, aggregate and cast declarations (grammar.md §§62–63).
/// The catalog resolves type names only after opening the statement snapshot.
internal struct SQLDefinition: Sendable {
    enum Kind: String, Sendable {
        case function, `operator`, aggregate, cast
        var group: UInt8 {
            switch self { case .function: 11; case .operator: 12; case .aggregate: 13; case .cast: 14 }
        }
    }
    struct Parameter: Sendable {
        var name: SQLText?
        var type: SQLTypeSyntax
        var variadic = false
        var initial: SQLExpression?
    }
    struct Signature: Sendable {
        var name: SQLText
        var parameters: [Parameter]?
        var direct: Int?
        var prefix = false
    }
    var kind: Kind
    var signatures: [Signature]
    var dropping = false
    var ifExists = false
    var cascade = false
    var replace = false
    var rename: SQLText?
    var returns: UInt8 = 0
    var result: SQLTypeSyntax?
    var columns: [Parameter] = []
    var attributes: [String: SQLText] = [:]
    var types: [String: SQLTypeSyntax] = [:]
    var command: String {
        (dropping ? "DROP " : rename == nil ? "CREATE " : "ALTER ") + kind.rawValue.uppercased()
    }
}

extension SQLParser {
    private func definitionSymbol() throws -> SQLText {
        guard case .symbol(let raw) = advance().kind, SQLLexer.isOperator(raw) else { throw syntax("expected an operator") }
        return try SQLText(raw)
    }

    private func definitionParameter(_ kind: SQLDefinition.Kind, creating: Bool) throws -> SQLDefinition.Parameter {
        if ["out", "inout"].contains(word()) { throw error("0A000", "output arguments are not supported") }
        let variadic = eat("variadic")
        if variadic && kind == .aggregate { throw error("0A000", "variadic aggregates are not supported") }
        var name: SQLText?
        if kind == .function || kind == .aggregate {
            let multiword = charKeywordCount() > 1 || charKeywordCount() > 0 && word(1) == "varying"
                || word() == "double" && word(1) == "precision"
                || ["timestamp", "time"].contains(word()) && ["with", "without"].contains(word(1))
                || word() == "interval" && Self.intervalQualifiers.contains(word(1))
            if isIdentifier(1), !multiword, !["default", "order", "array"].contains(word(1)) {
                name = try identifier()
            }
        }
        var parameter = SQLDefinition.Parameter(name: name, type: try typeSyntax(), variadic: variadic)
        if creating && kind == .function && (eat("default") || eatSymbol("=")) { parameter.initial = try expression() }
        return parameter
    }

    private func definitionSignature(_ kind: SQLDefinition.Kind, creating: Bool) throws -> SQLDefinition.Signature {
        if kind == .cast {
            try expectSymbol("(")
            let source = try typeSyntax()
            try expect("as")
            let target = try typeSyntax()
            try expectSymbol(")")
            return .init(name: source.name, parameters: [.init(type: source), .init(type: target)])
        }
        if kind == .operator, ["class", "family"].contains(word()) { throw error("0A000", "operator classes are not supported") }
        let name = try kind == .operator ? definitionSymbol() : identifier()
        var signature = SQLDefinition.Signature(name: name)
        if kind == .operator && creating { return signature }
        if kind == .function && !creating && !symbol("(") { return signature }
        try expectSymbol("(")
        var parameters: [SQLDefinition.Parameter] = []
        if kind == .operator {
            signature.prefix = word() == "none" && symbol(",", 1)
            if signature.prefix { advance() } else { parameters.append(.init(type: try typeSyntax())) }
            try expectSymbol(",")
            parameters.append(.init(type: try typeSyntax()))
        } else if kind == .aggregate && eatSymbol("*") {
            // The empty aggregate signature is written (*).
        } else {
            if kind == .aggregate && word() == "basetype" && symbol("=", 1) {
                throw error("0A000", "old aggregate syntax is not supported")
            }
            if !symbol(")"), !(kind == .aggregate && word() == "order") {
                repeat { parameters.append(try definitionParameter(kind, creating: creating)) } while eatSymbol(",")
            }
            if kind == .aggregate && eat("order") {
                try expect("by")
                signature.direct = parameters.count
                repeat { parameters.append(try definitionParameter(kind, creating: creating)) } while eatSymbol(",")
            }
            if kind == .aggregate && parameters.isEmpty { throw syntax("expected aggregate arguments") }
        }
        try expectSymbol(")")
        signature.parameters = parameters
        return signature
    }

    func dropDefinition(_ kind: SQLDefinition.Kind) throws -> SQLStatement {
        advance(); advance()
        let skip = try ifExists()
        var signatures = [try definitionSignature(kind, creating: false)]
        if kind != .cast {
            while eatSymbol(",") { signatures.append(try definitionSignature(kind, creating: false)) }
        }
        return .definition(SQLDefinition(kind: kind, signatures: signatures, dropping: true,
                                         ifExists: skip, cascade: cascade()))
    }

    func renameFunction() throws -> SQLStatement {
        let signature = try definitionSignature(.function, creating: false)
        guard eat("rename") else { throw error("0A000", "unsupported ALTER FUNCTION action") }
        try expect("to")
        return .definition(SQLDefinition(kind: .function, signatures: [signature], rename: try identifier()))
    }

    func createDefinition(_ kind: SQLDefinition.Kind, replace: Bool) throws -> SQLStatement {
        advance()
        if replace && kind != .function { throw error("0A000", "OR REPLACE is unsupported for this definition") }
        var definition = SQLDefinition(kind: kind, signatures: [try definitionSignature(kind, creating: true)], replace: replace)
        switch kind {
        case .function:
            try functionOptions(&definition)
        case .cast:
            if eat("without") { throw error("0A000", "binary casts are not supported") }
            try expect("with")
            if eat("inout") { throw error("0A000", "INOUT casts are not supported") }
            try expect("function"); definition.attributes["function"] = try identifier()
            if eatSymbol("(") { definition.types["function"] = try typeSyntax(); try expectSymbol(")") }
            if eat("as") {
                guard ["assignment", "implicit"].contains(word()) else { throw syntax("invalid cast context") }
                definition.attributes["context"] = try identifier()
            }
        case .operator, .aggregate:
            try expectSymbol("(")
            repeat {
                var key = try identifier().description.lowercased()
                if kind == .operator {
                    if ["join", "hashes", "merges"].contains(key) { throw error("0A000", "unsupported operator attribute") }
                    if key == "procedure" { key = "function" }
                    try expectSymbol("=")
                    switch key {
                    case "leftarg", "rightarg": definition.types[key] = try typeSyntax()
                    case "commutator", "negator": definition.attributes[key] = try definitionSymbol()
                    case "function", "restrict": definition.attributes[key] = try identifier()
                    default: throw syntax("unknown operator attribute")
                    }
                } else {
                    if ["serialfunc", "deserialfunc", "msspace", "mfinalfunc_extra", "mfinalfunc_modify", "sspace", "finalfunc_modify", "sortop", "parallel"].contains(key) {
                        throw error("0A000", "unsupported aggregate attribute")
                    }
                    if ["sfunc1", "stype1", "initcond1"].contains(key) { key.removeLast() }
                    if ["finalfunc_extra", "hypothetical"].contains(key) {
                        definition.attributes[key] = try SQLText("true")
                    } else {
                        try expectSymbol("=")
                        switch key {
                        case "stype", "mstype": definition.types[key] = try typeSyntax()
                        case "initcond", "minitcond": definition.attributes[key] = try stringLiteral()
                        case "kernel":
                            if case .string = peek().kind { definition.attributes[key] = try stringLiteral() }
                            else { definition.attributes[key] = try identifier() }
                        case "sfunc", "finalfunc", "combinefunc", "msfunc", "minvfunc", "mfinalfunc":
                            definition.attributes[key] = try identifier()
                        default: throw syntax("unknown aggregate attribute")
                        }
                    }
                }
            } while eatSymbol(",")
            try expectSymbol(")")
        }
        return .definition(definition)
    }

    private func functionOptions(_ definition: inout SQLDefinition) throws {
        guard eat("returns") else { throw error("42P13", "function result type must be specified") }
        if word() == "table" && symbol("(", 1) {
            advance(); advance(); definition.returns = 2
            repeat {
                let name = try identifier()
                guard !definition.columns.contains(where: { $0.name == name }) else { throw error("42P13", "duplicate result column") }
                definition.columns.append(.init(name: name, type: try typeSyntax()))
            } while eatSymbol(",")
            try expectSymbol(")")
        } else {
            if eat("setof") { definition.returns = 1 }
            definition.result = try typeSyntax()
        }
        var multiple = false
        while !symbol(";") && peek().kind != .end {
            let option = word()
            advance()
            let key: String, value: SQLText
            switch option {
            case "language":
                key = option; value = try identifier()
                guard value.description == "internal" else { throw syntax("expected LANGUAGE internal") }
            case "as":
                key = option; value = try stringLiteral()
                if eatSymbol(",") { _ = try stringLiteral(); multiple = true }
            case "immutable", "stable", "volatile": key = "volatility"; value = try SQLText(option)
            case "window": key = option; value = try SQLText("true")
            case "strict", "returns", "called":
                key = "strict"; value = try SQLText(option == "called" ? "false" : "true")
                if option != "strict" {
                    if option == "returns" { try expect("null") }
                    try expect("on"); try expect("null"); try expect("input")
                }
            case "not", "leakproof":
                if option == "not" { try expect("leakproof") }
                key = "leakproof"; value = try SQLText(option == "not" ? "false" : "true")
            case "cost", "rows": key = option; value = try SQLText(integerSpelling())
            case "security", "set", "parallel", "support", "transform":
                throw error("0A000", "unsupported function option")
            default: throw syntax("unknown function option")
            }
            guard definition.attributes.updateValue(value, forKey: key) == nil else { throw syntax("conflicting or redundant options") }
        }
        if definition.attributes["window"] != nil {
            guard definition.returns == 0 else { throw error("42P13", "a window function cannot return a set") }
            definition.returns = 3
        }
        guard definition.attributes["language"] != nil, definition.attributes["as"] != nil, !multiple else {
            throw error("42P13", "LANGUAGE internal and one kernel name are required")
        }
    }
}
