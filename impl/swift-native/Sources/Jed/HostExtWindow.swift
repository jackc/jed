extension JedLayoutsExtension {
    static func registerWindows(_ builder: inout EnvironmentBuilder) throws {
        let number = HostWindowKernel(arguments: [], result: "i64") { .integer(Int64($0.currentPosition + 1)) }
        let lag = HostWindowKernel(arguments: ["anyelement", "i64"], result: "anyelement") { window in
            guard case .integer(let offset) = try window.argumentCurrent(1), offset != Int64.min else { return .null }
            return try window.argumentInPartition(0, offset: -offset, seek: .current) ?? .null
        }
        let sum = HostWindowKernel(arguments: ["i64"], result: "i64", frameSensitive: true, cost: 2) { window in
            var value: Int64?
            for index in 0..<(try window.frameBounds()).count {
                guard let next = try window.argumentInFrame(0, offset: Int64(index), seek: .head) else { break }
                if case .integer(let n) = next { value = try ordSum(value ?? 0, n) }
            }
            return value.map(SQLValue.integer) ?? .null
        }
        try builder.registerWindowFunction(name: "win_row_number", kernel: number)
        try builder.registerWindowFunction(name: "win_rank", kernel: .init(arguments: [], result: "i64", cost: 3) {
            .integer(Int64($0.peerGroup.lowerBound + 1))
        })
        try builder.registerWindowFunction(name: "win_dense_rank", kernel: .init(arguments: [], result: "i64") { window in
            var rank = window.partitionState as? Int64 ?? 0
            if window.currentPosition == window.peerGroup.lowerBound { rank += 1 }
            window.partitionState = rank
            return .integer(rank)
        })
        try builder.registerWindowFunction(name: "win_lag", kernel: lag, labels: ["value", "offset"], defaults: [nil, "1"])
        try builder.registerWindowFunction(name: "win_pos", kernel: .init(arguments: [], result: "text") {
            .text(try SQLText("\($0.currentPosition)/\($0.partitionRowCount)"))
        })
        try builder.registerWindowFunction(name: "win_tail", kernel: .init(arguments: ["anyelement"], result: "anyelement") {
            try $0.argumentInPartition(0, offset: 0, seek: .tail) ?? .null
        })
        try builder.registerWindowFunction(name: "frame_sum", kernel: sum)
        try builder.registerWindowFunction(name: "frame_last",
            kernel: .init(arguments: ["anyelement"], result: "anyelement", frameSensitive: true) {
                try $0.argumentInFrame(0, offset: 0, seek: .tail) ?? .null
            })
        try builder.registerWindowFunction(name: "frame_bounds", kernel: .init(arguments: [], result: "text", frameSensitive: true) {
            let bounds = try $0.frameBounds()
            return .text(try SQLText("\(bounds.lowerBound)..\(bounds.upperBound)"))
        })
        try builder.registerWindowFunction(name: "frame_peek", kernel: .init(arguments: [], result: "text") {
            _ = try $0.frameBounds(); return .null
        })
        try builder.registerWindowFunction(name: "bad_window",
            kernel: .init(arguments: ["i64"], result: "i16", frameSensitive: true) { window in
                switch try window.argumentCurrent(0) {
                case .integer(1): return .integer(Int64.max)
                case .integer(2): return .boolean(false)
                case .integer(3): return try window.argumentCurrent(1)
                case .integer(4): return try window.argumentInFrame(0, offset: 0, seek: .current) ?? .null
                case .integer(5): _ = try window.rowsArePeers(-1, 0)
                case .integer(6) where window.currentPosition != 0: throw JedError("22012", "division by zero")
                case .integer(7): _ = try? window.argumentCurrent(1)
                default: break
                }
                return .integer(1)
            })
        for (suffix, kernel) in [("row_number", number), ("lag", lag), ("frame_sum", sum)] {
            try builder.registerWindowKernel(name: componentID + "." + suffix, kernel: kernel)
        }
    }
}
