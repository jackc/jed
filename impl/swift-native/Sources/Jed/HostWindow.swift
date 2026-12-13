/// A window kernel reads through the partition owned by the window executor.
/// Offsets and positions are zero based. An out-of-bounds read returns nil,
/// distinct from a SQL NULL at a valid position.
public final class HostWindow {
    public enum Seek: Sendable { case head, tail, current }

    public let currentPosition: Int
    public let partitionRowCount: Int
    public let peerGroup: Range<Int>
    public var partitionState: Any?
    fileprivate var refused: JedError?
    fileprivate var read: ((Int, Int) throws -> SQLValue)?
    fileprivate var frame: (() throws -> Range<Int>)?
    fileprivate var excluded: ((Int) -> Bool)?
    fileprivate var peers: ((Int, Int) -> Bool)?
    fileprivate let argumentCount: Int

    fileprivate init(_ position: Int, size: Int, group: Range<Int>, state: Any?, argumentCount: Int) {
        currentPosition = position; partitionRowCount = size; peerGroup = group
        partitionState = state; self.argumentCount = argumentCount
    }
    private func reject(_ message: String, code: String = "22023") -> JedError {
        let error = JedError(code, message)
        if refused == nil { refused = error }
        return error
    }
    private func validate(_ argument: Int) throws {
        guard (0..<argumentCount).contains(argument), read != nil else { throw reject("invalid window argument") }
    }
    public func argumentCurrent(_ argument: Int) throws -> SQLValue {
        try validate(argument)
        return try read!(argument, currentPosition)
    }
    public func argumentInPartition(_ argument: Int, offset: Int64, seek: Seek) throws -> SQLValue? {
        try validate(argument)
        let base: Int = switch seek { case .head: 0; case .tail: partitionRowCount - 1; case .current: currentPosition }
        let target = Int128(base) + Int128(offset)
        guard target >= 0 && target < Int128(partitionRowCount) else { return nil }
        return try read!(argument, Int(target))
    }
    public func frameBounds() throws -> Range<Int> {
        guard let frame else { throw reject("window kernel has no frame access", code: "0A000") }
        return try frame()
    }
    public func argumentInFrame(_ argument: Int, offset: Int64, seek: Seek) throws -> SQLValue? {
        try validate(argument)
        guard seek != .current else { throw reject("a frame read requires head or tail") }
        let bounds = try frameBounds()
        if seek == .head && offset < 0 || seek == .tail && offset > 0 { return nil }
        var remaining = offset.magnitude
        if remaining >= UInt64(bounds.count) { return nil }
        if let excluded {
            for i in 0..<bounds.count {
                let index = seek == .head ? bounds.lowerBound + i : bounds.upperBound - 1 - i
                if excluded(index) { continue }
                if remaining == 0 { return try read!(argument, index) }
                remaining -= 1
            }
            return nil
        }
        return try read!(argument, (seek == .head ? bounds.lowerBound : bounds.upperBound - 1) + Int(offset))
    }
    public func rowsArePeers(_ a: Int, _ b: Int) throws -> Bool {
        guard let peers, (0..<partitionRowCount).contains(a), (0..<partitionRowCount).contains(b) else {
            throw reject("invalid window position")
        }
        return peers(a, b)
    }
    fileprivate func close() {
        read = nil; frame = nil; peers = nil; excluded = nil; partitionState = nil
    }
}

public struct HostWindowKernel: Sendable {
    public typealias Evaluate = @Sendable (HostWindow) throws -> SQLValue
    public let arguments: [String]
    public let result: String
    public let frameSensitive: Bool
    public let cost: Int64
    public let evaluate: Evaluate
    public init(arguments: [String], result: String, frameSensitive: Bool = false, cost: Int64 = 1,
                evaluate: @escaping Evaluate) {
        self.arguments = arguments; self.result = result; self.frameSensitive = frameSensitive
        self.cost = cost; self.evaluate = evaluate
    }
}

internal struct HostWindowFunction: Sendable {
    let name: SQLText
    let kernel: HostWindowKernel
    let labels: [SQLText?]
    let defaults: [SQLText?]

    func resolve(_ call: SQLCall, resolver: ExpressionResolver) throws -> BoundHostWindow {
        guard !call.star || kernel.arguments.isEmpty, call.arguments.count <= kernel.arguments.count else {
            throw JedError("42883", "window function has no matching signature")
        }
        var inputs = [SQLExpression?](repeating: nil, count: kernel.arguments.count)
        var named = false
        for (i, arg) in call.arguments.enumerated() {
            let index: Int
            if let label = arg.name {
                named = true
                guard let match = labels.firstIndex(of: label) else { throw JedError("42883", "unknown parameter") }
                index = match
            } else {
                guard !named else { throw JedError("42601", "positional argument follows named argument") }
                index = i
            }
            guard inputs.indices.contains(index), inputs[index] == nil else { throw JedError("42601", "duplicate argument") }
            inputs[index] = arg.value
        }
        var arguments: [ResolvedExpression] = [], element: TypeDescriptor?
        for (i, slot) in kernel.arguments.enumerated() {
            if inputs[i] == nil, defaults.indices.contains(i), let text = defaults[i] {
                inputs[i] = try SQLParser(utf8: text.utf8).parseExpressionOnly()
            }
            guard let input = inputs[i] else { throw JedError("42883", "missing window argument") }
            let value = try resolver.resolve(input)
            if slot == "anyelement" {
                guard let type = value.type, !FunctionResolver.bareString(input) else {
                    throw JedError("42804", "could not determine polymorphic argument type")
                }
                if let element, element.type != type.type { throw JedError("42883", "incompatible polymorphic arguments") }
                element = type; arguments.append(value)
            } else {
                guard let type = HostScope.registry?.resolveSlot(slot) else { throw JedError("42704", "window type unavailable") }
                arguments.append(try HostCoercion.convert(value, syntax: input, to: type) { try resolver.resolve($0, expected: $1) })
            }
        }
        guard let result = kernel.result == "anyelement" ? element : HostScope.registry?.resolveSlot(kernel.result)
            else { throw JedError("42804", "could not determine window result type") }
        ViewRoutineUsage.current?.selected(11, call.name.description, kernel.arguments)
        return BoundHostWindow(kernel: kernel, arguments: arguments, result: result)
    }
}

internal struct BoundHostWindow {
    let kernel: HostWindowKernel
    let arguments: [ResolvedExpression]
    let result: TypeDescriptor

    func evaluate(_ call: ResolvedWindow, ordered: [Int], peers: WindowFrameIndex, meter: CostMeter,
                  current: @escaping (Int) -> ExpressionContext, bounds: @escaping (Int) throws -> Range<Int>,
                  reserve: @escaping (Int64) throws -> Void, release: (Int64) -> Void,
                  results: inout [SQLValue]) throws {
        var caches = Array(repeating: [Int: SQLValue](), count: arguments.count)
        var bytes: Int64 = 0, state: Any?
        defer { release(bytes) }
        for position in ordered.indices {
            try meter.step(); meter.charge(1); meter.charge(kernel.cost); try meter.guardCost()
            let access = HostWindow(position, size: ordered.count, group: peers.starts[position]..<peers.ends[position],
                                    state: state, argumentCount: arguments.count)
            defer { access.close() }
            access.peers = { peers.group[$0] == peers.group[$1] }
            access.read = { index, row in
                meter.charge(1); try meter.step()
                if let held = caches[index][row] { return held }
                let value = try current(row).evaluate(arguments[index]), amount = MemorySizes.value(value)
                try reserve(amount); bytes = saturatingAdd(bytes, amount); caches[index][row] = value
                return value
            }
            if kernel.frameSensitive {
                var range: Range<Int>?
                access.frame = {
                    if let range { return range }
                    let computed = try bounds(position)
                    range = computed
                    return computed
                }
                if let frame = call.frame, ["current row", "group", "ties"].contains(frame.exclusion) { access.excluded = { peers.excludes(position, candidate: $0, frame: call.frame) } }
            }
            let value = try kernel.evaluate(access)
            if let error = access.refused { throw error }
            try meter.poll()
            results[ordered[position]] = try HostFunction.check(value, type: result.type)
            state = access.partitionState
        }
    }
}
