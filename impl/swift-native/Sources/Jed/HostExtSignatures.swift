extension JedLayoutsExtension {
    static func registerSignatures(_ builder: inout EnvironmentBuilder) throws {
        func add(_ name: String, _ slots: [String], _ result: String, variadic: Bool = false, strict: Bool = true,
                 _ evaluate: @escaping HostScalarKernel.Evaluate) throws {
            try builder.register(HostFunction(name: name, signature: .init(slots, result: result, variadic: variadic),
                componentID: componentOf(name, slots), strict: strict, evaluate: evaluate))
        }
        func concrete(_ name: String, _ slots: [String], _ result: String, names: [String] = [],
                      defaults: [String?] = [], _ evaluate: @escaping HostFunction.Kernel) throws {
            var function = HostFunction(name: name, argumentTypes: slots, resultType: result, volatility: .immutable,
                                        crossCore: true, componentID: componentOf(name, slots), kernel: evaluate)
            function.parameterNames = try names.map { try SQLText($0) }
            function.defaults = try defaults.map { value in try value.map { try SQLText($0) } }
            try builder.register(function)
        }
        try concrete("fam_double", ["i32"], "text") { .text(try SQLText("exact \(integer($0[0]))")) }
        try add("fam_double", ["family:integer"], "same_as_input") { _, args in
            .integer(try ordSum(integer(args[0]), integer(args[0])))
        }
        try add("fam_max", ["family:integer", "family:integer"], "promoted") { _, args in
            .integer(max(integer(args[0]), integer(args[1])))
        }
        try add("same", ["anyelement"], "anyelement") { _, args in args[0] }
        try add("first_elem", ["anyarray"], "anyelement", firstElement)
        try add("pick", ["anycompatible", "anycompatible"], "anycompatible") { _, args in args[0] }
        try add("append_to", ["anycompatiblearray", "anycompatible"], "anycompatiblearray") { _, args in
            guard case .array(let a) = args[0] else { throw JedError("42804", "expected array") }
            return .array(try SQLArray(elements: a.elements + [args[1]]))
        }
        try add("range_lo", ["anyrange"], "anyelement") { _, args in
            guard case .range(let range) = args[0] else { throw JedError("42804", "expected range") }
            return range.lower ?? .null
        }
        try add("enum_text", ["anyenum"], "text") { _, args in
            guard case .enumValue(let value) = args[0] else { throw JedError("42804", "expected enum") }
            return .text(value.label)
        }
        try add("enum_first", ["anyenum", "anyenum"], "anyenum") { _, args in args[0] }
        try add("arr_total", ["i64[]"], "i64", arrayTotal)
        try add("span_len", ["i64range"], "i64") { _, args in
            guard case .range(let r) = args[0], let lower = r.lower, let upper = r.upper else { return .null }
            let (width, overflow) = integer(upper).subtractingReportingOverflow(integer(lower))
            guard !overflow else { throw JedError("22003", "range width overflow") }
            return .integer(width)
        }
        try add("words", ["text"], "text[]") { _, args in
            guard case .text(let text) = args[0] else { throw JedError("42804", "expected text") }
            return .array(try SQLArray(elements: text.description.split(separator: " ").map { .text(try SQLText(String($0))) }))
        }
        try concrete("greet", ["text","text","text"], "text", names: ["name","greeting","punct"],
                     defaults: [nil, "'hello'", "'!'"]) { args in
            guard case .text(let name) = args[0], case .text(let greeting) = args[1], case .text(let punct) = args[2] else {
                throw JedError("42804", "expected text")
            }
            return .text(try SQLText("\(greeting), \(name)\(punct)"))
        }
        try concrete("span_days", ["i32","i32"], "i64", names: ["weeks","days"], defaults: ["0","0"]) {
            .integer(integer($0[0]) * 7 + integer($0[1]))
        }
        try concrete("dflt", ["i64"], "text") { _ in .text(try SQLText("one")) }
        try concrete("dflt", ["i64","i64"], "text", defaults: [nil, "10"]) { .text(try SQLText("two \(integer($0[1]))")) }
        try add("total", ["i64[]"], "i64", variadic: true, arrayTotal)
        try add("joined", ["text","anyarray"], "text", variadic: true) { types, args in
            guard case .text(let sep) = args[0], case .array(let array) = args[1], case .array(let element) = types[1] else {
                throw JedError("42804", "expected text and array")
            }
            let parts = try array.elements.map { try ContainerText.render($0, type: TypeDescriptor(element)).description }
            return .text(try SQLText(parts.joined(separator: sep.description)))
        }
        try add("first_of", ["anycompatiblearray"], "anycompatible", variadic: true, firstElement)
        try concrete("one_or_many", ["i64"], "text") { _ in .text(try SQLText("one")) }
        try add("one_or_many", ["i64[]"], "text", variadic: true) { _, args in
            guard case .array(let array) = args[0] else { throw JedError("42804", "expected array") }
            return .text(try SQLText("many \(array.elements.count)"))
        }
        try add("zero_of", ["anyelement"], "anyelement", strict: false) { types, _ in
            switch types[0] {
            case .scalar(.boolean): return .boolean(false)
            case .scalar(.f64): return .f64(0)
            case .scalar(.f32): return .f32(0)
            case .scalar(.text): return .text(try SQLText(""))
            default: return .integer(0)
            }
        }
        try add("any_type", ["any"], "text", strict: false) { types, _ in .text(try SQLText(types[0].name)) }
        try builder.register(HostFunction(name: "join_any", signature: .init(["text","any"], result: "text", variadic: true),
            componentID: componentOf("join_any", ["text","any"]), strict: false, invoke: { call, args in
            guard case .text(let sep) = args[0] else { return .null }
            let parts: [(SQLType, SQLValue)]
            if call.variadic {
                if args[1].isNull { return .null }
                guard case .array(let element) = call.argumentTypes[1], case .array(let array) = args[1] else {
                    throw JedError("42804", "expected array")
                }
                parts = array.elements.map { (element, $0) }
            } else { parts = Array(zip(call.argumentTypes.dropFirst(), args.dropFirst())) }
            let texts = try parts.map { type, value in
                let output = value.isNull ? "NULL" : try ContainerText.render(value, type: TypeDescriptor(type)).description
                return "\(output)::\(type.name)"
            }
            return .text(try SQLText(texts.joined(separator: sep.description)))
        }))
    }

    private static func firstElement(_ types: [SQLType], _ args: [SQLValue]) throws -> SQLValue {
        guard case .array(let array) = args[0] else { throw JedError("42804", "expected array") }
        return array.elements.first ?? .null
    }
    private static func arrayTotal(_ types: [SQLType], _ args: [SQLValue]) throws -> SQLValue {
        guard case .array(let array) = args[0] else { throw JedError("42804", "expected array") }
        return .integer(try array.elements.reduce(0) { try ordSum($0, integer($1)) })
    }
}

public enum JedTiersExtension {
    public static func register(_ builder: inout EnvironmentBuilder) throws {
        func add(_ name: String, _ types: [ScalarType], late: Bool = false) throws {
            let tier = late ? "late" : "early", slots = types.map { SQLType.scalar($0).name }
            let output = try SQLText(tier + " " + slots.joined(separator: ","))
            let kernel = HostScalarKernel(name: "jed.example/tiers-" + tier, arguments: slots.map(HostScalarKernel.Slot.type),
                                          result: "text", strict: false) { _, _ in .text(output) }
            var function = HostFunction(name: try SQLText(name), arguments: types.map(SQLType.scalar),
                                        result: .scalar(.text), declared: try slots.map { try SQLText($0) }, kernel: kernel)
            function.componentPriority = late ? 1 : 0
            try builder.register(function)
        }
        try add("tier_pick", [.i64])
        try add("tier_pick", [.text], late: true)
        try add("tier_amb", [.i32])
        try add("tier_amb", [.i64])
        try add("tier_amb", [.text], late: true)
        try add("tier_exact", [.i64])
        try add("tier_exact", [.i32], late: true)
        try add("tier_tie", [.i32,.i64])
        try add("tier_tie", [.i64,.i32], late: true)
        try builder.registerOperator(symbol: "<~>", function: "tier_tie", left: "i32", right: "i64")
        try builder.registerOperator(symbol: "<~>", function: "tier_tie", left: "i64", right: "i32")
    }
}

extension JedLayoutsExtension {
    static func registerContext(_ builder: inout EnvironmentBuilder) throws {
        func add(_ name: String, _ arguments: [String], volatility: HostFunction.Volatility = .immutable,
                 sizeCost: Int64 = 0, _ kernel: @escaping HostKernelContext.Kernel) throws {
            try builder.register(HostFunction(name: name, signature: .init(arguments, result: "i64"),
                componentID: componentOf(name, arguments), volatility: volatility, sizeCost: sizeCost, invoke: kernel))
        }
        try add("ctx_burn", ["i64"]) { context, args in
            for _ in 0..<max(0, integer(args[0])) { try context.charge(1) }
            return args[0]
        }
        try add("ctx_reserve", ["i64"]) { context, args in
            try context.reserveScalar(integer(args[0]))
            return args[0]
        }
        for (name, volatility) in [("zone_offset", HostFunction.Volatility.stable), ("zone_offset_immutable", .immutable)] {
            try add(name, ["timestamptz"], volatility: volatility) { call, args in
                guard case .timestamptz(let value) = args[0] else { throw JedError("42804", "expected timestamp") }
                return .integer(Int64(try call.timeZoneOffset(at: value)))
            }
        }
        try add("random_i64", [], volatility: .volatile) { call, _ in
            let bytes = try call.randomBytes(count: 8)
            return .integer(Int64(bitPattern: bytes.reduce(UInt64(0)) { ($0 << 8) | UInt64($1) }))
        }
        try add("sized_len", ["text"], sizeCost: 1) { _, args in .integer(MemorySizes.payload(args[0])) }
        let matches = HostFunction(name: "matches", signature: .init(["text", "text"], result: "boolean"),
            componentID: componentOf("matches", ["text", "text"]), invoke: { call, args in
                try matchesPattern(args[0], alternatives: compilePattern(args[1], call))
            })
        try builder.register(matches.preparing { call in
            let prepared = try call.constantArgument(1).map { try compilePattern($0, call) }
            return { context, args in
                try matchesPattern(args[0], alternatives: prepared ?? compilePattern(args[1], context))
            }
        })
    }

    private static func compilePattern(_ value: SQLValue, _ call: HostKernelContext) throws -> [[UInt8]] {
        guard case .text(let pattern) = value else { throw JedError("42804", "expected text") }
        try call.charge(10)
        let alternatives = pattern.utf8.split(separator: 124, omittingEmptySubsequences: false)
        guard !alternatives.contains(where: \.isEmpty) else { throw JedError("2201B", "empty pattern alternative") }
        return alternatives.map(Array.init)
    }
    private static func matchesPattern(_ value: SQLValue, alternatives: [[UInt8]]) throws -> SQLValue {
        guard case .text(let text) = value else { throw JedError("42804", "expected text") }
        return .boolean(alternatives.contains { text.utf8.contains($0) })
    }
}
