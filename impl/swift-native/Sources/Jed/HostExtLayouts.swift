/// jed's test extension for host layout classes (spec/design/host-types.md
/// §11.1): one host type of each class a host may claim besides varbytes, two
/// varbytes types of the other kinds (icase, a custom key; opaque, not
/// comparable), label (category S with an implicit cast to text), two typmod
/// types (bounded, step64), flag (the bool class), and tag and scaled, whose
/// class follows their typmod — with functions, casts, an operator, three
/// functions over the json types, six lane-kernel functions and six
/// aggregates. It has no PostgreSQL counterpart.
public enum JedLayoutsExtension {
    public static let componentID = "jed.example/layouts"

    private struct InputError: Error {}

    static func ordInput(_ text: String) throws -> Int64 {
        guard text.hasPrefix("#") else { throw InputError() }
        let rest = text.dropFirst()
        let digits = rest.hasPrefix("-") ? rest.dropFirst() : rest
        guard !digits.isEmpty, digits.utf8.allSatisfy({ $0 >= 48 && $0 <= 57 }), let value = Int64(rest) else { throw InputError() }
        return value
    }
    static func ordOutput(_ value: Int64) -> String { "#\(value)" }

    static func hexInput(_ n: Int) -> @Sendable (String) throws -> [UInt8] {
        { text in
            let bytes = Array(text.utf8)
            guard bytes.count == 2 * n else { throw InputError() }
            func digit(_ c: UInt8) throws -> UInt8 {
                switch c {
                case 48...57: return c - 48
                case 97...102: return c - 87
                case 65...70: return c - 55
                default: throw InputError()
                }
            }
            return try stride(from: 0, to: bytes.count, by: 2).map { try digit(bytes[$0]) << 4 | digit(bytes[$0 + 1]) }
        }
    }
    static func hexOutput(_ body: [UInt8]) -> String {
        let digits = Array("0123456789abcdef")
        return String(body.flatMap { [digits[Int($0 >> 4)], digits[Int($0 & 15)]] })
    }
    static func textInput(_ text: String) throws -> [UInt8] { Array(text.utf8) }
    static func textOutput(_ body: [UInt8]) -> String { String(decoding: body, as: UTF8.self) }

    static func tagInput(_ text: String) throws -> [UInt8] {
        let bytes = Array(text.utf8)
        guard bytes.allSatisfy({ $0 >= 0x20 && $0 <= 0x7e }) else { throw InputError() }
        return bytes
    }
    static func oneModifier(_ mods: [Int64], _ low: Int64, _ high: Int64, _ message: String) throws -> Int32 {
        guard mods.count == 1, mods[0] >= low, mods[0] <= high else { throw JedError("22023", message) }
        return Int32(mods[0])
    }
    static func parenTypmodOut(_ typmod: Int32) -> String { "(\(typmod))" }

    static func tagApply(_ body: [UInt8], _ n: Int32, _ explicit: Bool) throws -> [UInt8] {
        let width = Int(n)
        if body.count <= width { return body + Array(repeating: 0x20, count: width - body.count) }
        if !explicit, body[width...].contains(where: { $0 != 0x20 }) {
            throw JedError("22001", "value too long for type tag(\(n))")
        }
        return Array(body[..<width])
    }
    static func scaledApply(_ value: Int64, _ p: Int32, _ explicit: Bool) throws -> Int64 {
        var limit: Int64 = 1
        for _ in 0 ..< p { limit *= 10 }
        if value <= -limit || value >= limit { throw JedError("22003", "value out of range for type scaled(\(p))") }
        return value
    }
    static func scaledClass(_ p: Int32) -> HostLayoutClass? { p <= 4 ? .int16 : p <= 9 ? .int32 : .int64 }
    static func boundedApply(_ body: [UInt8], _ n: Int32, _ explicit: Bool) throws -> [UInt8] {
        let text = String(decoding: body, as: UTF8.self)
        if text.unicodeScalars.count <= Int(n) { return body }
        if !explicit { throw JedError("22001", "value too long for type bounded(\(n))") }
        return Array(String(String.UnicodeScalarView(text.unicodeScalars.prefix(Int(n)))).utf8)
    }
    static func icaseKey(_ body: [UInt8]) -> [UInt8] { body.map { $0 >= 65 && $0 <= 90 ? $0 + 32 : $0 } }

    static func flagInput(_ text: String) throws -> Bool {
        switch text { case "yes": return true; case "no": return false; default: throw InputError() }
    }
    static func flagOutput(_ value: Bool) -> String { value ? "yes" : "no" }

    static func types() -> [HostType] {
        let c = componentID
        let ord: (String, HostLayoutClass) -> HostType = { HostType.integer(name: $0, componentID: c, layoutClass: $1, input: ordInput, output: ordOutput) }
        let hex: (String, Int) -> HostType = { HostType.bytes(name: $0, componentID: c, width: $1, input: hexInput($1), output: hexOutput) }
        let text: (String) -> HostType = { HostType(name: $0, componentID: c, input: textInput, output: textOutput) }
        return [
            ord("ord16", .int16), ord("ord32", .int32), ord("ord64", .int64), ord("band64", .int64),
            hex("hex3", 3), hex("hex8", 8), hex("hex16", 16),
            text("icase").withKey(icaseKey),
            text("opaque").notComparable(),
            text("label").withCategory("S"),
            text("bounded").withTypmod(HostTypmod(
                input: { try oneModifier($0, 1, 1000, "length for type bounded must be between 1 and 1000") },
                output: parenTypmodOut, apply: .bytes(boundedApply))),
            ord("step64", .int64).withTypmod(HostTypmod(
                input: { try oneModifier($0, 1, 1_000_000, "step for type step64 must be between 1 and 1000000") },
                output: parenTypmodOut, apply: .integer({ value, n, _ in value - value % Int64(n) }))),
            HostType.boolean(name: "flag", componentID: c, input: flagInput, output: flagOutput),
            HostType(name: "tag", componentID: c, input: tagInput, output: textOutput).withTypmod(HostTypmod(
                input: { try oneModifier($0, 1, 255, "length for type tag must be between 1 and 255") },
                output: parenTypmodOut, apply: .bytes(tagApply), classRule: { .bytes(Int($0)) })),
            ord("scaled", .int64).withTypmod(HostTypmod(
                input: { try oneModifier($0, 1, 18, "precision for type scaled must be between 1 and 18") },
                output: parenTypmodOut, apply: .integer(scaledApply), classRule: scaledClass)),
        ] + classTypes()
    }

    static func classTypes() -> [HostType] {
        let c = componentID
        let precision: @Sendable ([Int64]) throws -> Int32 = {
            guard $0.count == 1 else { throw JedError("42601", "invalid time type modifier") }
            return try oneModifier($0, 0, 6, "precision must be between 0 and 6")
        }
        let celsius = HostType.scalar(name: "celsius", componentID: c, layoutClass: .float64,
            input: { try FloatText.parse(SQLText($0.hasSuffix("C") ? String($0.dropLast()) : $0), type: .f64) },
            output: { ((try? FloatText.render($0).description) ?? "") + "C" })
        let kelvin = HostType.scalar(name: "kelvin", componentID: c, layoutClass: .float32,
            input: { try FloatText.parse(SQLText($0), type: .f32) }, output: { (try? FloatText.render($0).description) ?? "" })
        var money = HostType.scalar(name: "money2", componentID: c, layoutClass: .decimal,
            input: { .decimal(try SQLDecimal.parse($0)) },
            output: { if case .decimal(let value) = $0 { value.description } else { "" } })
        money.decimalIO = true
        money.typmod = HostTypmod(input: { values in
            guard values.count == 1 || values.count == 2 else { throw JedError("42601", "invalid decimal type modifier") }
            let mod = try DecimalTypmod(precision: Int(values[0]), scale: values.count == 2 ? Int(values[1]) : 0)
            return Int32(mod.precision << 16) | Int32(UInt16(truncatingIfNeeded: mod.scale))
        }, output: { "(\($0 >> 16),\(Int16(truncatingIfNeeded: $0)))" }, apply: .scalar({ value, packed, _ in
            guard case .decimal(let number) = value, let modifier = HostTypeReference.decimalModifier(packed) else {
                throw JedError("22023", "invalid decimal type modifier")
            }
            return .decimal(try number.coerced(precision: modifier.precision, scale: modifier.scale))
        }))
        var lapse = HostType.scalar(name: "lapse", componentID: c, layoutClass: .interval,
            input: { try Temporal.parse(text: SQLText($0), type: .interval) },
            output: { (try? Temporal.render($0).description) ?? "" })
        lapse.typmod = HostTypmod(input: precision, output: parenTypmodOut, apply: .scalar({ value, p, _ in
            guard case .interval(let interval) = value, let precision = UInt8(exactly: p) else {
                throw JedError("22023", "invalid interval type modifier")
            }
            return .interval(try IntervalParser.adjust(interval, typmod: TemporalTypmod(precision: precision)))
        }))
        let doc = HostType.scalar(name: "doc", componentID: c, layoutClass: .jsonb,
            input: { try SQLJSON.parse(text: SQLText($0)) },
            output: { if case .jsonb(let value) = $0 { (try? SQLJSON.render(value).description) ?? "" } else { "" } })
        var tod = HostType.integer(name: "tod", componentID: c, layoutClass: .int64, input: {
            guard case .time(let time) = try Temporal.parse(text: SQLText($0), type: .time) else { throw InputError() }
            return time
        }, output: { (try? Temporal.render(.time($0)).description) ?? "" })
        tod.timeIO = true
        tod.typmod = HostTypmod(input: precision, output: parenTypmodOut, apply: .integer({ value, p, _ in
            guard (0...6).contains(p) else { throw JedError("22023", "invalid time type modifier") }
            return Temporal.roundedTime(value, precision: UInt8(p))
        }))
        return [celsius, kelvin, money, lapse, doc, tod]
    }

    static func componentOf(_ name: String, _ arguments: [String]) -> String {
        componentID + "/" + name + "(" + arguments.joined(separator: ",") + ")"
    }
    static func integer(_ value: SQLValue) -> Int64 {
        switch value {
        case .integer(let n): return n
        case .host(let host): return host.integer ?? 0
        default: return 0
        }
    }
    static func boolean(_ value: SQLValue) -> Bool {
        switch value {
        case .boolean(let b): return b
        case .host(let host): return host.boolean ?? false
        default: return false
        }
    }
    static func body(_ value: SQLValue) -> [UInt8] {
        switch value {
        case .bytea(let b): return b
        case .host(let host): return host.body ?? []
        default: return []
        }
    }

    static func functions() -> [(String, [String], String, HostFunction.Kernel)] {
        var result: [(String, [String], String, HostFunction.Kernel)] = []
        func add(_ name: String, _ arguments: [String], _ output: String, _ kernel: @escaping HostFunction.Kernel) {
            result.append((name, arguments, output, kernel))
        }
        for name in ["ord16", "ord32", "ord64"] {
            add(name, ["i64"], name) { .host(typeName: name, integer: integer($0[0])) }
            add("ord_value", [name], "i64") { .integer(integer($0[0])) }
        }
        add("ord_add", ["ord64", "i64"], "ord64") { args in
            let sum = integer(args[0]).addingReportingOverflow(integer(args[1]))
            guard !sum.overflow else { throw JedError("22003", "ord64 out of range") }
            return .host(typeName: "ord64", integer: sum.partialValue)
        }
        for name in ["hex3", "hex8", "hex16"] {
            add(name, ["bytea"], name) { .host(typeName: name, body: body($0[0])) }
            add("hex_bytes", [name], "bytea") { .bytea(body($0[0])) }
        }
        add("label_text", ["label"], "text") { .text(SQLText(validatedUTF8: body($0[0]))) }
        add("step64", ["i64"], "step64") { .host(typeName: "step64", integer: integer($0[0])) }
        add("step_value", ["step64"], "i64") { .integer(integer($0[0])) }
        add("flag", ["bool"], "flag") { .host(typeName: "flag", boolean: boolean($0[0])) }
        add("flag_value", ["flag"], "bool") { .boolean(boolean($0[0])) }
        // Built in another class's form, so the engine's 22000 applies (host-types.md §2.1).
        add("flag_from_int", ["i64"], "flag") { .host(typeName: "flag", integer: integer($0[0])) }
        add("ord_from_bool", ["bool"], "ord64") { .host(typeName: "ord64", boolean: boolean($0[0])) }
        add("ord_distance", ["ord64", "ord64"], "i64") { args in
            let a = integer(args[0]), b = integer(args[1])
            let (value, overflow) = max(a, b).subtractingReportingOverflow(min(a, b))
            guard !overflow else { throw JedError("22003", "ord_distance out of range") }
            return .integer(value)
        }
        add("ord_neg", ["ord64"], "ord64") { args in
            let n = integer(args[0])
            guard n != Int64.min else { throw JedError("22003", "ord64 out of range") }
            return .host(typeName: "ord64", integer: -n)
        }
        add("hex_not", ["hex8"], "hex8") { .host(typeName: "hex8", body: body($0[0]).map { ~$0 }) }
        add("flag_is", ["flag"], "bool") { .boolean(boolean($0[0])) }
        add("flag_isnt", ["flag"], "bool") { .boolean(!boolean($0[0])) }
        add("band64", ["i64"], "band64") { .host(typeName: "band64", integer: integer($0[0])) }
        add("band_has", ["band64", "i64"], "bool") { .boolean(band(integer($0[0])) == integer($0[1])) }
        add("json_size", ["json"], "i64") { args in
            guard case .json(let text) = args[0] else { return .integer(0) }
            return .integer(Int64(text.utf8.count))
        }
        add("jsonb_count", ["jsonb"], "i64") { args in
            guard case .jsonb(let node) = args[0] else { return .integer(0) }
            switch node {
            case .object(let members): return .integer(Int64(members.count))
            case .array(let items): return .integer(Int64(items.count))
            default: return .integer(0)
            }
        }
        add("path_size", ["jsonpath"], "i64") { args in
            guard case .jsonpath(let text) = args[0] else { return .integer(0) }
            return .integer(Int64(text.utf8.count))
        }
        return result
    }

    static func laneFail(_ row: Int, _ code: String, _ message: String) -> HostLaneError {
        HostLaneError(row: row, error: JedError(code, message))
    }

    static func laneFunctions() -> [(String, [String], String, HostFunction.LaneKernel)] {
        [
            ("lane_scale", ["i64", "i32"], "i64", { args, out in
                guard case .int64(let a) = args[0], case .int32(let b) = args[1] else { return }
                for i in a.indices {
                    let product = a[i].multipliedReportingOverflow(by: Int64(b[i]))
                    if product.overflow { throw laneFail(i, "22003", "lane_scale out of range") }
                    out.int64[i] = product.partialValue
                }
            }),
            ("lane_ord", ["ord16"], "i16", { args, out in
                guard case .int16(let a) = args[0] else { return }
                for i in a.indices {
                    if a[i] == Int16.min { throw laneFail(i, "22003", "lane_ord out of range") }
                    out.int16[i] = -a[i]
                }
            }),
            ("lane_flip", ["hex8"], "hex8", { args, out in
                guard case .fixed(let bytes, let stride) = args[0] else { return }
                for start in Swift.stride(from: 0, to: bytes.count, by: stride) {
                    for k in 0 ..< stride { out.bytes[start + k] = bytes[start + stride - 1 - k] }
                }
            }),
            ("lane_tag", ["label", "bool"], "label", { args, out in
                guard case .variable(let blob, let ends) = args[0], case .bool(let flags) = args[1] else { return }
                var start = 0
                for (i, end) in ends.enumerated() {
                    let upper = flags[i]
                    out.variable[i] = blob[start ..< Int(end)].map { c in
                        if upper, c >= 97, c <= 122 { return c - 32 }
                        if !upper, c >= 65, c <= 90 { return c + 32 }
                        return c
                    }
                    start = Int(end)
                }
            }),
            ("lane_flag_not", ["flag"], "flag", { args, out in
                guard case .bool(let a) = args[0] else { return }
                for i in a.indices { out.bool[i] = !a[i] }
            }),
            ("lane_ratio", ["f32", "f64"], "f64", { args, out in
                guard case .float32(let a) = args[0], case .float64(let b) = args[1] else { return }
                for i in a.indices {
                    if b[i] == 0 { throw laneFail(i, "22012", "division by zero") }
                    out.float64[i] = Double(a[i]) / b[i]
                }
            }),
        ]
    }

    private static func band(_ value: Int64) -> Int64 {
        value / 10 - (value % 10 < 0 ? 1 : 0)
    }

    private static func bandClass() -> HostGistOpclass {
        HostGistOpclass(name: "band_ops", operators: ["~=", "~", "~~"].map { .init(symbol: $0, right: "i64") } + [.init(symbol: "=", right: "band64")],
            leafKey: { $0 + $0 }, union: { a, b in
                let lower = a.prefix(8).lexicographicallyPrecedes(b.prefix(8)) ? a : b
                let upper = a.suffix(8).lexicographicallyPrecedes(b.suffix(8)) ? b : a
                return Array(lower.prefix(8)) + upper.suffix(8)
            }, consistent: { bytes, symbol, query in
                guard bytes.count == 16 else { return true }
                func decode(_ key: ArraySlice<UInt8>) -> Int64 {
                    Int64(bitPattern: key.reduce(UInt64(0)) { ($0 << 8) | UInt64($1) } ^ (1 << 63))
                }
                if symbol == "=", case .host(let value) = query, let n = value.integer {
                    return decode(bytes.prefix(8)) <= n && n <= decode(bytes.suffix(8))
                }
                guard case .integer(let n) = query else { return true }
                return band(decode(bytes.prefix(8))) <= n && n <= band(decode(bytes.suffix(8)))
            })
    }

    /// Register the layouts corpus extension through the public environment API.
    public static func register(_ builder: inout EnvironmentBuilder) throws {
        for type in types() { try builder.register(type) }
        for (name, arguments, result, kernel) in functions() {
            try builder.register(HostFunction(name: name, argumentTypes: arguments, resultType: result,
                volatility: .immutable, crossCore: true, componentID: componentOf(name, arguments), kernel: kernel))
        }
        for (source, target, function, context) in [
            ("i64", "ord64", "ord64", HostCastContext.assignment), ("ord64", "i64", "ord_value", .explicit),
            ("label", "text", "label_text", .implicit)] {
            try builder.registerCast(source: source, target: target, function: function, context: context)
        }
        try builder.registerOperator(symbol: "+", function: "ord_add", left: "ord64", right: "i64")
        try builder.register(HostFunction(name: "random_i64", argumentTypes: [], resultType: "i64",
            volatility: .volatile, componentID: componentID, kernel: { _ in
                guard let source = HostScope.environment?.randomSource else { throw JedError("55000", "missing random source") }
                let bytes = try source.bytes(count: 8)
                guard bytes.count == 8 else { throw JedError("22000", "wrong random byte count") }
                return .integer(Int64(bitPattern: bytes.reduce(UInt64(0)) { ($0 << 8) | UInt64($1) }))
            }))
        for (name, arguments, result, kernel) in [
            ("ord_plus", ["ord64", "ord64"], "ord64", "int64_add"),
            ("ord_minus", ["ord64", "ord64"], "ord64", "int64_sub"),
            ("ord_quot", ["ord64", "ord64"], "ord64", "int64_div"),
            ("ord_negate", ["ord64"], "ord64", "int64_neg"),
            ("ord_magnitude", ["ord64"], "ord64", "int64_abs"),
            ("ord16_plus", ["ord16", "ord16"], "ord16", "int16_add"),
            ("i64_plus", ["i64", "i64"], "i64", "int64_add"),
            ("ord_from_sum", ["i64", "i64"], "ord64", "int64_add"),
            ("shout", ["text"], "text", "text_upper"),
            ("glue", ["text", "text"], "text", "text_concat"),
            ("clip", ["text"], "text", "text_btrim"),
            ("ord_plus_restated", ["ord64", "ord64"], "ord64", "int64_add"),
            ("magnitude", ["f32"], "f32", "float_abs"),
            ("magnitude", ["f64"], "f64", "float_abs"),
        ] {
            try builder.register(HostFunction(name: name, argumentTypes: arguments, resultType: result,
                                              engineKernel: kernel, componentID: componentID))
        }
        for (symbol, function, type) in [("+", "ord_plus", "ord64"), ("-", "ord_minus", "ord64"),
                                          ("/", "ord_quot", "ord64"), ("+", "ord16_plus", "ord16")] {
            try builder.registerOperator(symbol: symbol, function: function, left: type, right: type)
        }
        for symbol in ["<->", "^"] {
            try builder.registerOperator(symbol: symbol, function: "ord_distance", left: "ord64", right: "ord64")
        }
        for (symbol, name, operand) in [("-", "ord_neg", "ord64"), ("~", "hex_not", "hex8"),
                                       ("~", "flag_isnt", "flag"), ("!!", "flag_is", "flag")] {
            try builder.registerPrefixOperator(symbol: symbol, function: name, operand: operand)
        }
        try builder.registerCast(source: "i64", target: "band64", function: "band64", context: .assignment)
        for symbol in ["~=", "~", "~~"] {
            try builder.registerOperator(symbol: symbol, function: "band_has", left: "band64", right: "i64")
        }
        try builder.registerGistOpclass(type: "band64", bandClass())
        for (source, target, function, context) in [
            ("i64", "step64", "step64", HostCastContext.assignment), ("step64", "i64", "step_value", .explicit),
            ("bool", "flag", "flag", .assignment), ("flag", "bool", "flag_value", .explicit)] {
            try builder.registerCast(source: source, target: target, function: function, context: context)
        }
        for (name, arguments, result, kernel) in laneFunctions() {
            try builder.register(HostFunction(name: name, argumentTypes: arguments, resultType: result,
                volatility: .immutable, crossCore: true, componentID: componentOf(name, arguments), laneKernel: kernel))
        }
        for aggregate in aggregates() { try builder.registerAggregate(aggregate) }
        try registerDefinitions(&builder)
    }
}

extension JedLayoutsExtension {
    static func ordSum(_ a: Int64, _ b: Int64) throws -> Int64 {
        let sum = a.addingReportingOverflow(b)
        guard !sum.overflow else { throw JedError("22003", "ord64 out of range") }
        return sum.partialValue
    }

    /// The six aggregates (host-types.md §11.1), each with the default cost.
    static func aggregates() -> [HostAggregate] {
        let ordStep: HostAggregate.Step = { state, args in
            .host(typeName: "ord64", integer: try ordSum(integer(state), integer(args[0])))
        }
        func row(_ name: String, _ args: [String], _ state: String, _ result: String, _ step: @escaping HostAggregate.Step) -> HostAggregate {
            HostAggregate(name: name, arguments: args, state: state, result: result, step: step).withComponentID(componentOf(name, args))
        }
        func lane(_ name: String, _ args: [String], _ state: String, _ result: String, _ step: @escaping HostAggregate.LaneStep) -> HostAggregate {
            HostAggregate(name: name, arguments: args, state: state, result: result, laneStep: step).withComponentID(componentOf(name, args))
        }
        return [
            row("ord_sum", ["ord64"], "ord64", "ord64", ordStep),
            row("sum", ["ord32"], "ord64", "ord64", ordStep).withInitial(.host(typeName: "ord64", integer: 0)),
            lane("lane_sumsq", ["i64"], "i64", "i64") { state, args in
                var acc = integer(state)
                guard case .int64(let values) = args[0] else { return state }
                for (i, v) in values.enumerated() {
                    let square = v.multipliedReportingOverflow(by: v)
                    if square.overflow { throw laneFail(i, "22003", "lane_sumsq out of range") }
                    let sum = acc.addingReportingOverflow(square.partialValue)
                    if sum.overflow { throw laneFail(i, "22003", "lane_sumsq out of range") }
                    acc = sum.partialValue
                }
                return .integer(acc)
            }.withInitial(.integer(0)),
            lane("hex_xor", ["hex8"], "hex8", "hex8") { state, args in
                var acc = body(state)
                guard case .fixed(let bytes, let stride) = args[0] else { return state }
                for start in Swift.stride(from: 0, to: bytes.count, by: stride) {
                    for k in 0 ..< stride { acc[k] ^= bytes[start + k] }
                }
                return .host(typeName: "hex8", body: acc)
            },
            row("label_join", ["label"], "label", "text") { state, args in
                var acc = body(state)
                if !acc.isEmpty { acc.append(0x2c) }
                return .host(typeName: "label", body: acc + body(args[0]))
            }.withInitial(.host(typeName: "label", body: []))
             .withFinal { state in .text(SQLText(validatedUTF8: Array("[".utf8) + body(state) + Array("]".utf8))) }
             .asOrderDependent(),
            row("sum_until_neg", ["i64"], "i64", "i64") { state, args in
                let v = integer(args[0])
                if v < 0 { return .null }
                let sum = integer(state).addingReportingOverflow(v)
                guard !sum.overflow else { throw JedError("22003", "sum_until_neg out of range") }
                return .integer(sum.partialValue)
            }.withInitial(.integer(0)),
        ]
    }
}
