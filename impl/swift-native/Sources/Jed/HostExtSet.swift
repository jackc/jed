extension JedLayoutsExtension {
    private static func sequence(from start: Int64 = 1, to end: Int64,
                                 output: @escaping (Int64) throws -> [SQLValue]) -> HostSetStream {
        var next = start, done = start > end
        return HostSetStream {
            guard !done else { return nil }
            let current = next
            if next == end { done = true } else { next += 1 }
            return try output(current)
        }
    }

    static func registerSets(_ builder: inout EnvironmentBuilder) throws {
        let series = HostSetKernel(arguments: ["i64", "i64"], output: .scalar("i64"), cost: 2) { values, _ in
            sequence(from: integer(values[0]), to: integer(values[1])) { [.integer($0)] }
        }
        let pairs = HostSetKernel(arguments: ["i64"], output: .table([("n", "i64"), ("label", "text")]), rows: 5) { values, _ in
            sequence(to: integer(values[0])) { [.integer($0), .text(try SQLText("#\($0)"))] }
        }
        let rows = HostSetKernel(arguments: ["i64"], output: .record) { values, fields in
            sequence(to: integer(values[0])) { n in
                try fields.enumerated().map { i, field -> SQLValue in
                    switch field.descriptor.type {
                    case .scalar(.boolean): return .boolean(n.isMultiple(of: 2))
                    case .scalar(.text): return .text(try SQLText("r\(n)c\(i)"))
                    case .scalar(let type) where type.integerWidth != nil:
                        guard let number = Int64(exactly: Int128(n) * 10 + Int128(i)) else { throw JedError("22003", "out of range") }
                        return .integer(number)
                    default: return .null
                    }
                }
            }
        }
        try builder.registerSetFunction(name: "series", kernel: series)
        try builder.registerSetFunction(name: "pairs", kernel: pairs)
        try builder.registerSetFunction(name: "rows_of", kernel: rows)
        try builder.registerSetFunction(name: "squares", kernel: .init(arguments: ["i32"], output: .table([("sq", "i64")])) { values, _ in
            sequence(to: integer(values[0])) { [.integer($0 * $0)] }
        })
        try builder.registerSetFunction(name: "nullable_series",
            kernel: .init(arguments: ["i64"], output: .scalar("text"), strict: false) { values, _ in
                if values[0].isNull { return sequence(to: 1) { _ in [.text(try SQLText("null"))] } }
                return sequence(to: integer(values[0])) { [.text(try SQLText("v\($0)"))] }
            })
        try builder.registerSetFunction(name: "repeat_elem",
            kernel: .init(arguments: ["anyelement", "i64"], output: .scalar("anyelement")) { values, _ in
                sequence(to: integer(values[1])) { _ in [values[0]] }
            })
        try builder.registerSetFunction(name: "bad_rows", kernel: .init(arguments: ["i64"], output: .scalar("i32")) { values, _ in
            let mode = integer(values[0])
            if mode == 0 { return nil }
            return sequence(to: 2) { n in
                switch mode {
                case 1: return []
                case 2: return [.integer(Int64.max)]
                case 3: return [.boolean(false)]
                case 4 where n == 2: throw JedError("22012", "division by zero")
                default: return [.integer(n)]
                }
            }
        })
        try builder.registerSetFunction(name: "split_on",
            kernel: .init(arguments: ["text", "text"], output: .scalar("text"), prepareCost: 5) { values, _ in
                guard case .text(let value) = values[0], case .text(let delimiter) = values[1], !delimiter.utf8.isEmpty else {
                    throw JedError("22023", "empty delimiter")
                }
                let bytes = value.utf8, separator = delimiter.utf8
                var start = 0
                return HostSetStream {
                    guard start <= bytes.count else { return nil }
                    var end = start
                    while end < bytes.count, !bytes[end...].starts(with: separator) { end += 1 }
                    let text = SQLText(validatedUTF8: Array(bytes[start..<end]))
                    start = end + separator.count
                    return [.text(text)]
                }
            })
        try builder.registerSetKernel(name: componentID + ".series",
            kernel: .init(arguments: series.arguments, output: series.output, cost: 2, rows: 10, open: series.open))
        try builder.registerSetKernel(name: componentID + ".pairs",
            kernel: .init(arguments: pairs.arguments, output: pairs.output, open: pairs.open))
        try builder.registerSetKernel(name: componentID + ".rows_of", kernel: rows)
    }
}
