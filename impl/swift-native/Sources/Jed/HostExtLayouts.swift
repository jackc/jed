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

    static func types() throws -> [HostType] {
        let c = componentID
        let ord: (String, HostLayoutClass) -> HostType = { HostType.integer(name: $0, componentID: c, layoutClass: $1, input: ordInput, output: ordOutput) }
        let hex: (String, Int) -> HostType = { HostType.bytes(name: $0, componentID: c, width: $1, input: hexInput($1), output: hexOutput) }
        let text: (String) -> HostType = { HostType(name: $0, componentID: c, input: textInput, output: textOutput) }
        return [
            ord("ord16", .int16), ord("ord32", .int32), ord("ord64", .int64), ord("band64", .int64),
            ord("wide16", .int16), ord("wide32", .int32), ord("wide64", .int64), ord("twin16", .int16),
            hex("hex3", 3), hex("hex8", 8), hex("hex16", 16),
            text("icase").withKey(icaseKey), text("wordset"),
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
        ] + (try classTypes())
    }

    static func classTypes() throws -> [HostType] {
        let c = componentID
        let celsius = HostType.scalar(name: "celsius", componentID: c, layoutClass: .float64,
            input: { try FloatText.parse(SQLText($0.hasSuffix("C") ? String($0.dropLast()) : $0), type: .f64) },
            output: { ((try? FloatText.render($0).description) ?? "") + "C" })
        let codecs = [("kelvin", "float32_io"), ("money2", "decimal_io"), ("lapse", "interval_io"),
                      ("doc", "jsonb_io"), ("tod", "time_io"), ("isodate", "date_io"),
                      ("isots", "timestamp_io"), ("isotstz", "timestamptz_io")]
        var types = try codecs.map { try HostType.codec(name: $0, componentID: c, codec: $1) }
        let limit: HostTypmod.Apply = .bytes { bytes, length, explicit in
            if bytes.count <= length { return bytes }
            guard explicit else { throw JedError("22001", "value too long for host byte limit") }
            return Array(bytes.prefix(Int(length)))
        }
        let raw = HostTypmod(input: { try oneModifier($0, 1, 1000, "length for type rawbytes must be between 1 and 1000") },
                             output: parenTypmodOut, apply: limit)
        types.append(try HostType.codec(name: "rawbytes", componentID: c, codec: "bytea_io").withTypmod(raw))
        var shape = HostTypmod(input: { _ in throw JedError("22023", "invalid shape modifier") },
                               output: { _ in "(point,-12)" }, apply: limit)
        shape.textInput = { names in
            guard [["point", "-12"], ["point", String(Int64.min)], ["123"], ["1", "Case"]].contains(names) else {
                throw JedError("22023", "invalid shape modifier")
            }
            return 2
        }
        types.append(try HostType.codec(name: "shape", componentID: c, codec: "bytea_io").withTypmod(shape))
        var ticks = HostTypmod(input: { try oneModifier($0, 1, 86400, "unit for type ticks must be between 1 and 86400") },
                                output: parenTypmodOut, apply: .integer { n, unit, _ in
            guard unit > 0 else { throw JedError("22023", "invalid unit") }
            return n - n % Int64(unit)
        })
        ticks.valueInput = { text, unit in
            let (n, overflow) = try seconds(text, "ticks").multipliedReportingOverflow(by: Int64(unit))
            guard !overflow else { throw JedError("22003", "value out of range for type ticks") }
            return .integer(n)
        }
        types.append(HostType.integer(name: "ticks", componentID: c, layoutClass: .int64,
            input: { try seconds($0, "ticks") }, output: { "\($0)s" }).withTypmod(ticks))
        var stamp = HostType.integer(name: "zstamp", componentID: c, layoutClass: .int64,
                                     input: { try seconds($0, "zstamp") }, output: { "@\($0)" })
        stamp.sessionInput = { text, call in
            if text == "now" { return .integer(Temporal.floorDiv(try call.transactionTime(), 1_000_000)) }
            if text.hasSuffix(" coll") {
                _ = try call.collation()
                return .integer(try seconds(String(text.dropLast(5)), "zstamp"))
            }
            guard text.hasSuffix(" local") else { return .integer(try seconds(text, "zstamp")) }
            let n = try seconds(String(text.dropLast(6)), "zstamp")
            let (micros, overflow) = n.multipliedReportingOverflow(by: 1_000_000)
            guard !overflow else { throw JedError("22003", "value out of range for type zstamp") }
            let first = Int64(try call.timeZoneOffset(at: micros))
            let (at, outside) = micros.subtractingReportingOverflow(first * 1_000_000)
            guard !outside else { throw JedError("22003", "value out of range for type zstamp") }
            return .integer(n - Int64(try call.timeZoneOffset(at: at)))
        }
        return types + [celsius, stamp]
    }

    private static func seconds(_ text: String, _ type: String) throws -> Int64 {
        let digits = text.utf8.dropFirst(text.hasPrefix("-") ? 1 : 0)
        guard !digits.isEmpty, digits.allSatisfy({ (48...57).contains($0) }) else { throw InputError() }
        guard let n = Int64(text) else { throw JedError("22003", "value out of range for type \(type)") }
        return n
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
        add("ord_near", ["ord64", "ord64"], "bool") { args in
            let delta = integer(args[0]).subtractingReportingOverflow(integer(args[1]))
            return .boolean(!delta.overflow && delta.partialValue.magnitude <= 1)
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
        for slots in [["wide32"], ["wide64"], ["wide32", "wide64"], ["wide64", "wide32"]] {
            add(slots.count == 1 ? "widest" : "rung", slots, "text") { _ in
                .text(try SQLText(slots.joined(separator: ",")))
            }
        }
        add("lower", ["icase"], "icase") { args in
            .host(typeName: "icase", body: icaseKey(body(args[0])))
        }
        add("mod", ["ord64", "ord64"], "ord64") { args in
            let divisor = integer(args[1])
            guard divisor != 0 else { throw JedError("22012", "division by zero") }
            return .host(typeName: "ord64", integer: divisor == -1 ? 0 : integer(args[0]) % divisor)
        }
        add("twice", ["text"], "text") { args in
            guard case .text(let text) = args[0] else { throw JedError("42804", "expected text") }
            return .text(try SQLText(utf8: text.utf8 + text.utf8))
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

    private static func bandNumber(_ key: ArraySlice<UInt8>) -> Int64 {
        Int64(bitPattern: key.reduce(UInt64(0)) { ($0 << 8) | UInt64($1) } ^ (1 << 63))
    }
    private static func bandRadius(_ value: SQLValue) -> Double {
        switch value {
        case .f64(let bits): return Double(bitPattern: bits)
        case .f32(let bits): return Double(Float(bitPattern: bits))
        default: return .nan
        }
    }
    private static func bandClass() -> HostGistOpclass {
        var result = HostGistOpclass(name: "band_ops", operators: ["~=", "~", "~~", "~#"].map { .init(symbol: $0, right: "i64") } + [.init(symbol: "=", right: "band64")],
            leafKey: { $0 + $0 }, union: { a, b in
                let lower = a.prefix(8).lexicographicallyPrecedes(b.prefix(8)) ? a : b
                let upper = a.suffix(8).lexicographicallyPrecedes(b.suffix(8)) ? b : a
                return Array(lower.prefix(8)) + upper.suffix(8)
            }, consistent: { bytes, symbol, query in
                guard bytes.count == 16 else { return true }
                if symbol == "=", case .host(let value) = query, let n = value.integer {
                    return bandNumber(bytes.prefix(8)) <= n && n <= bandNumber(bytes.suffix(8))
                }
                guard case .integer(let n) = query else { return true }
                return band(bandNumber(bytes.prefix(8))) <= n && n <= band(bandNumber(bytes.suffix(8)))
            })
        result.canonicalUnion = true
        result.predicateBounds = [
            .init(name: "band_near", arguments: ["band64", "band64", "f64"], indexedArguments: [0, 1]) { _, arguments in
                let q = Double(integer(arguments[0])), radius = bandRadius(arguments[1]) + 1
                return { bytes in
                    guard bytes.count == 16 else { return true }
                    return Double(bandNumber(bytes.prefix(8))) - q <= radius && q - Double(bandNumber(bytes.suffix(8))) <= radius
                }
            },
            .init(name: "band_lt", arguments: ["band64", "band64"], indexedArguments: [0]) { _, arguments in
                let q = integer(arguments[0])
                return { bytes in bytes.count != 16 || bandNumber(bytes.prefix(8)) < q }
            }
        ]
        result.ordering = ["<^>", "<#>"].map { symbol in
            .init(symbol: symbol, right: "band64") { query in
                let n = Double(integer(query))
                return { bytes in
                    guard bytes.count == 16 else { return -.infinity }
                    return max(0, Double(bandNumber(bytes.prefix(8))) - n, n - Double(bandNumber(bytes.suffix(8))))
                }
            }
        }
        return result
    }

    private static func bandEqualityClass() -> HostGistOpclass {
        var result = HostGistOpclass(name: "band_eq_ops", operators: [.init(symbol: "=", right: "band64")],
            leafKey: { [1] + $0 }, union: { _, _ in [0] }, consistent: { bytes, _, query in
                bytes.count != 9 || bandNumber(bytes.suffix(8)) == integer(query)
            })
        result.ordering = [.init(symbol: "<^>", right: "band64") { _ in nil }]
        return result
    }

    private static func words(_ bytes: [UInt8]) -> [[UInt8]] {
        bytes.split(separator: 44).map { Array($0) }
    }

    private static func registerWordset(_ builder: inout EnvironmentBuilder) throws {
        guard let type = builder.hostType(named: "wordset") else { throw JedError("42704", "missing wordset") }
        let names = ["wordset", "wordset"]
        var operators: [HostGinOpclass.Operator] = []
        for (symbol, function) in [("@>", "wordset_contains"), ("&&", "wordset_overlap"),
                                   ("&#", "wordset_or_null"), ("&%", "wordset_volatile")] {
            let support = HostScalarKernel(name: componentOf(function, names), arguments: [.type("wordset"), .type("wordset")],
                                           result: "bool", volatility: symbol == "&%" ? .volatile : .immutable,
                                           strict: symbol != "&#") { _, args in
                if args[0].isNull || args[1].isNull { return .boolean(true) }
                let left = Set(words(body(args[0]))), right = words(body(args[1]))
                return .boolean(symbol == "@>" ? right.allSatisfy(left.contains) : right.contains(where: left.contains))
            }
            try builder.register(HostFunction(name: try SQLText(function), arguments: [.host(type), .host(type)],
                                              result: .scalar(.boolean), declared: try names.map { try SQLText($0) }, kernel: support))
            try builder.registerOperator(symbol: symbol, function: function, left: "wordset", right: "wordset",
                                         commutator: symbol == "@>" ? nil : symbol)
            operators.append(.init(symbol: symbol, right: "wordset"))
        }
        try builder.registerGinOpclass(type: "wordset", HostGinOpclass(name: "wordset_ops", operators: operators,
            extractValue: words, extractQuery: { symbol, query in
                (words(body(query)), symbol == "@>" ? .all : .any)
            }))
    }

    /// Register the layouts corpus extension through the public environment API.
    public static func register(_ builder: inout EnvironmentBuilder) throws {
        for type in try types() { try builder.register(type) }
        try registerWordset(&builder)
        for (name, arguments, result, kernel) in functions() {
            var function = HostFunction(name: name, argumentTypes: arguments, resultType: result,
                volatility: .immutable, crossCore: true, componentID: componentOf(name, arguments), kernel: kernel)
            function.traps = !["ord_value", "flag_value", "band64"].contains(name)
            function.preservesEquality = name == "ord_value"
            try builder.register(function)
        }
        for (source, target, function, context) in [
            ("i64", "ord64", "ord64", HostCastContext.assignment), ("ord64", "i64", "ord_value", .explicit),
            ("label", "text", "label_text", .implicit)] {
            try builder.registerCast(source: source, target: target, function: function, context: context)
        }
        for (from, to, kernel, cost) in [("wide16", "wide32", "int16_to_int32", 1),
            ("wide32", "wide64", "int32_to_int64", 1), ("wide16", "wide64", "int16_to_int64", 2),
            ("twin16", "i32", "int16_to_int32", 10), ("twin16", "i64", "int16_to_int64", 10)] {
            try builder.registerKernelCast(source: from, target: to, kernel: kernel, context: .implicit, coercionCost: cost)
        }
        try builder.registerKernelCast(source: "wide64", target: "wide16", kernel: "int64_to_int16", context: .assignment)
        try builder.registerOperator(symbol: "##", function: "ord_near", left: "ord64", right: "ord64",
                                     commutator: "##", selectivity: .match)
        try builder.registerOperator(symbol: "+", function: "ord_add", left: "ord64", right: "i64")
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
            let identity = componentOf(name, name == "magnitude" ? ["family:float"] : arguments)
            try builder.register(HostFunction(name: name, argumentTypes: arguments, resultType: result,
                                              engineKernel: kernel, componentID: identity))
        }
        for (symbol, function, type) in [("+", "ord_plus", "ord64"), ("-", "ord_minus", "ord64"),
                                          ("/", "ord_quot", "ord64"), ("+", "ord16_plus", "ord16")] {
            try builder.registerOperator(symbol: symbol, function: function, left: type, right: type,
                                         commutator: symbol == "+" ? symbol : nil)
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
        guard let bandType = builder.hostType(named: "band64") else { throw JedError("42704", "missing band64") }
        let nullableBand = HostScalarKernel(name: componentID + ".band_or_null", arguments: [.type("band64"), .type("i64")],
                                            result: "bool", strict: false) { _, args in
            .boolean(args[0].isNull || args[1].isNull || band(integer(args[0])) == integer(args[1]))
        }
        try builder.register(HostFunction(name: try SQLText("band_or_null"), arguments: [.host(bandType), .scalar(.i64)],
                                         result: .scalar(.boolean), declared: [try SQLText("band64"), try SQLText("i64")], kernel: nullableBand))
        try builder.registerOperator(symbol: "~#", function: "band_or_null", left: "band64", right: "i64")
        try builder.register(HostFunction(name: "band_volatile", argumentTypes: ["i64", "band64"], resultType: "bool",
            volatility: .volatile, crossCore: true, componentID: componentID, kernel: { args in
                .boolean(band(integer(args[1])) == integer(args[0]))
            }))
        try builder.registerOperator(symbol: "~%", function: "band_volatile", left: "i64", right: "band64", commutator: "~=")
        var near = HostFunction(name: "band_near", argumentTypes: ["band64", "band64", "f64"], resultType: "bool",
            volatility: .immutable, crossCore: true, componentID: componentID, kernel: { args in
                .boolean(abs(Double(integer(args[0])) - Double(integer(args[1]))) <= bandRadius(args[2]))
            })
        near.traps = false
        try builder.register(near)
        let less = HostFunction(name: "band_lt", argumentTypes: ["band64", "band64"], resultType: "bool",
            engineKernel: "integer_lt", componentID: componentID)
        try builder.register(less)
        for (symbol, function, nullable) in [("<^>", "band_distance", false), ("<#>", "band_nullable_distance", true)] {
            var distance = HostFunction(name: function, argumentTypes: ["band64", "band64"], resultType: "f64",
                volatility: .immutable, crossCore: true, componentID: componentID, kernel: { args in
                    let a = integer(args[0]), b = integer(args[1])
                    if nullable && (a == 0 || b == 0) { return .null }
                    return .f64(abs(Double(a) - Double(b)).bitPattern)
                })
            distance.traps = false
            try builder.register(distance)
            try builder.registerOperator(symbol: symbol, function: function, left: "band64", right: "band64", commutator: symbol)
        }
        try builder.registerGistOpclass(type: "band64", bandClass())
        try builder.registerNamedGistOpclass(type: "band64", bandEqualityClass())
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
