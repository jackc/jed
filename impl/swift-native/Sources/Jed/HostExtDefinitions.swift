extension JedLayoutsExtension {
    static func describe(_ type: SQLType) -> String {
        switch type {
        case .enumType(let t):
            return "\(t.name){" + t.labels.map(\.label.description).joined(separator: ",") + "}"
        case .array(let element), .range(let element): return "\(type.name)<\(element.name)>"
        case .host(let t): return "\(t.name)@\(t.componentID)"
        default:
            guard let fields = TypeRules.fields(type) else { return type.name }
            return type.name + "(" + fields.map { "\($0.name) \($0.descriptor.type.name)" }.joined(separator: ", ") + ")"
        }
    }

    static func registerDefinitions(_ builder: inout EnvironmentBuilder) throws {
        try registerSignatures(&builder)
        try registerWindows(&builder)
        try registerSets(&builder)
        try builder.register(HostFunction(name: "ord_sum", argumentTypes: ["ord64", "ord64"], resultType: "ord64",
                                          engineKernel: "int64_add", componentID: componentOf("ord_sum", ["ord64", "ord64"])))
        guard let ord = builder.hostType(named: "ord64") else { throw JedError("42704", "missing ord64") }
        let zero = HostScalarKernel(name: componentOf("ord_or_zero", ["ord64"]), arguments: [.type("ord64")],
                                    result: "ord64", strict: false) { _, values in
            values[0].isNull ? .host(typeName: "ord64", integer: 0) : values[0]
        }
        try builder.register(HostFunction(name: try SQLText("ord_or_zero"), arguments: [.host(ord)], result: .host(ord),
                                         declared: [try SQLText("ord64")], kernel: zero))
        try registerAggregateExtras(&builder)
        try registerOrderedSets(&builder)
        let prefix = componentID + "."
        let describe = HostScalarKernel(name: prefix + "describe", arguments: [.anyElement], result: "text",
                                        strict: false) { types, _ in .text(try SQLText(Self.describe(types[0]))) }
        try builder.registerKernel(describe)
        try builder.register(HostFunction(name: "describe", signature: .init(["anyelement"], result: "text"),
            componentID: describe.name, strict: false, evaluate: describe.evaluate))
        try registerContext(&builder)
        try builder.registerKernel(HostScalarKernel(name: prefix + "int_sum", arguments: [.integer, .integer],
            result: "i64") { _, args in .integer(try ordSum(integer(args[0]), integer(args[1]))) })
        try builder.registerKernel(HostScalarKernel(name: prefix + "later", arguments: [
            .enumeration(["sad", "ok", "happy"]), .enumeration(["sad", "ok", "happy"])], result: "anyelement") { _, args in
            guard case .enumValue(let a) = args[0], case .enumValue(let b) = args[1] else { throw JedError("22000", "expected enum") }
            return a.sortKey.lexicographicallyPrecedes(b.sortKey) ? args[1] : args[0]
        })
        try builder.registerKernel(HostScalarKernel(name: prefix + "label_of",
            arguments: [.enumeration(["sad", "ok", "happy"])], result: "text", leakproof: true) { _, args in
            guard case .enumValue(let value) = args[0] else { throw JedError("22000", "expected enum") }
            return .text(try SQLText("label:" + value.label.description))
        })
        try builder.registerKernel(HostScalarKernel(name: prefix + "pair_text",
            arguments: [.composite([("x", "i32"), ("y", "text")])], result: "text") { types, args in
            .text(try ContainerText.render(args[0], type: TypeDescriptor(types[0])))
        })
        try builder.registerKernel(HostScalarKernel(name: prefix + "twice", arguments: [.domain("i32")],
            result: "i64") { _, args in .integer(integer(args[0]) * 2) })
        try builder.registerKernel(HostScalarKernel(name: prefix + "echo", arguments: [.type("text")], result: "text",
            volatility: .stable, cost: 3) { _, args in args[0] })
        try builder.registerKernel(HostScalarKernel(name: prefix + "prefix_all",
            arguments: [.type("text"), .type("text[]")], result: "text") { types, args in
            guard case .text(let prefix) = args[0] else { throw JedError("22000", "expected prefix") }
            let body = try ContainerText.render(args[1], type: TypeDescriptor(types[1]))
            return .text(try SQLText(prefix.description + body.description))
        })
        try builder.registerKernel(HostScalarKernel(name: prefix + "nn_sum", arguments: [.type("i64"), .type("i64")],
            result: "i64", strict: false) { _, args in .integer(try ordSum(integer(args[0]), integer(args[1]))) })
        try builder.register(HostFunction(name: "ord_heavy", argumentTypes: ["ord64"], resultType: "i64", cost: 25,
            volatility: .immutable, componentID: componentOf("ord_heavy", ["ord64"]),
            kernel: { .integer(integer($0[0])) }))
        for (name, arguments, kernel) in [
            ("ksum", ["ord64"], "int64_sum"), ("kspread", ["ord64"], "integer_var_pop"),
            ("kcount", [], "star_count"), ("kcount", ["any"], "any_count"), ("kmin", ["anyelement"], "any_min"),
            ("kgather", ["anyelement"], "any_array_agg"), ("kglue", ["text", "text"], "text_string_agg")
        ] {
            try builder.registerKernelAggregate(name: name, arguments: arguments, kernel: kernel)
        }
    }
}
