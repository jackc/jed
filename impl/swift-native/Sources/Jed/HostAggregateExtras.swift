/// Moving support is selected for frames with a movable lower bound and
/// nonvolatile operands (extensibility.md §4.2.3).
public struct HostMovingAggregate: Sendable {
    public let initial: SQLValue?
    public let step: HostAggregate.Step
    public let inverse: HostAggregate.Step
    public let final: HostAggregate.Final?
    internal var stepFunction: HostFunction?
    internal var inverseFunction: HostFunction?
    internal var finalFunction: HostFunction?
    internal var type: SQLType?

    public init(initial: SQLValue? = nil, step: @escaping HostAggregate.Step,
                inverse: @escaping HostAggregate.Step, final: HostAggregate.Final? = nil) {
        self.initial = initial; self.step = step; self.inverse = inverse; self.final = final
    }
}

extension HostAggregate {
    /// Resolve state, initial text and result for this call. A polymorphic
    /// INITCOND cannot be read before binding the input's element type.
    func bind(_ supplied: [SQLType]) throws -> HostAggregate? {
        guard argumentNames.count == supplied.count else { return nil }
        var element: SQLType?
        for (index, slot) in argumentNames.enumerated() {
            let actual = supplied[index], candidate: SQLType
            switch slot {
            case "anycompatible", "anyelement": candidate = actual
            case "anyarray", "anycompatiblearray":
                guard case .array(let inner) = actual else { return nil }
                candidate = inner
            default:
                guard actual == argumentTypes[index] else { return nil }
                continue
            }
            if let element, element != candidate { return nil }
            element = candidate
        }
        guard let element else { return self }
        func bound(_ name: String, _ fallback: SQLType) -> SQLType {
            switch name {
            case "anycompatible", "anyelement": return element
            case "anycompatiblearray", "anyarray": return .array(element)
            default: return fallback
            }
        }
        var result = self
        result.argumentTypes = supplied
        result.stateType = bound(stateName, stateType)
        result.resultType = bound(resultName, resultType)
        if let text = pendingInitial { result.initial = try ContainerText.input(text, to: TypeDescriptor(result.stateType)) }
        return result
    }
}

extension AggregatePlan {
    func movingVariant(_ window: ResolvedWindow) -> AggregatePlan? {
        guard var variant = host, let moving = variant.moving, let frame = window.frame else { return nil }
        if case .unbounded(preceding: true) = frame.start { return nil }
        var volatile = false
        StoredExpressionDependencies.walk(window.arguments + (window.filter.map { [$0] } ?? [])) { expression in
            switch expression.node {
            case .subquery: volatile = true
            case .call(let fn) where FunctionResolver.text(fn.metadata.metadata, "volatility") == "volatile": volatile = true
            default: break
            }
        }
        if volatile { return nil }
        variant.initial = moving.initial; variant.movingStep = moving.step
        variant.inverse = moving.inverse; variant.inverseFunction = moving.inverseFunction
        variant.transitionFunction = moving.stepFunction; variant.finalFunction = moving.finalFunction
        variant.final = moving.final; variant.moving = nil
        if let state = moving.type { variant.stateType = state }
        if let step = moving.stepFunction { variant.strict = step.typedKernel?.strict != false; variant.cost = step.cost }
        return AggregatePlan(host: variant)
    }
}

extension JedLayoutsExtension {
    static func appendInput(_ state: SQLValue, _ values: [SQLValue]) throws -> SQLValue {
        var items: [SQLValue] = []
        if case .array(let array) = state { items = array.elements }
        items.append(contentsOf: values)
        return .array(try SQLArray(elements: items))
    }

    static func registerAggregateExtras(_ builder: inout EnvironmentBuilder) throws {
        let sum: HostAggregate.Step = { state, args in .integer(try ordSum(integer(state), integer(args[0]))) }
        let inverse: HostAggregate.Step = { state, args in
            let (n, overflow) = integer(state).subtractingReportingOverflow(integer(args[0]))
            guard !overflow else { throw JedError("22003", "moving sum overflow") }
            return .integer(n)
        }
        let increment: HostAggregate.Step = { state, _ in .integer(try ordSum(integer(state), 1)) }
        var count = HostAggregate(name: "count_rows", arguments: [], state: "i64", result: "i64", step: increment).withInitial(.integer(0))
        count.moving = HostMovingAggregate(initial: .integer(0), step: increment, inverse: { n, _ in
            .integer(try ordSum(integer(n), -1))
        })
        try builder.registerAggregate(count)
        var win = HostAggregate(name: "win_sum", arguments: ["i64"], state: "i64", result: "i64", step: sum)
        win.moving = HostMovingAggregate(step: sum, inverse: { state, args in
            if integer(args[0]) == 3 { return .null }
            return try inverse(state, args)
        })
        try builder.registerAggregate(win)
        var refusing = HostAggregate(name: "null_moving", arguments: ["i64"], state: "i64", result: "i64", step: sum)
        refusing.moving = HostMovingAggregate(step: { state, args in
            if integer(args[0]) < 0 { return .null }
            return try sum(state, args)
        }, inverse: inverse)
        try builder.registerAggregate(refusing)
        var collect = HostAggregate(name: "collect", arguments: ["anycompatible"], state: "anycompatiblearray",
                                    result: "anycompatiblearray", step: appendInput)
        collect.strict = false; collect.keepsInputs = true; collect.orderDependent = true
        try builder.registerAggregate(collect)
        var nonnull = HostAggregate(name: "nn_count", arguments: ["i64"], state: "i64", result: "i64", step: increment)
        nonnull.strict = false; nonnull.initial = .integer(0)
        try builder.registerAggregate(nonnull)
        for (name, volatility) in [("coll_of", HostFunction.Volatility.stable), ("coll_of_imm", .immutable)] {
            var collation = HostAggregate(name: name, arguments: ["text"], state: "text", result: "text", step: { state, _ in state })
            collation.collationFinal = { _, name in .text(try SQLText(name)) }
            collation.volatility = volatility
            try builder.registerAggregate(collation)
        }
        let prefix = componentID + "."
        var append = HostScalarKernel(name: prefix + "array_append",
            arguments: [.type("anycompatiblearray"), .type("anycompatible")], result: "anycompatiblearray",
            strict: false) { _, args in try appendInput(args[0], [args[1]]) }
        append.keepsInputs = true
        try builder.registerKernel(append)
        try builder.registerKernel(HostScalarKernel(name: prefix + "array_first", arguments: [.type("anycompatiblearray")],
            result: "anycompatible") { _, args in
            guard case .array(let array) = args[0] else { return .null }
            return array.elements.first ?? .null
        })
        try builder.registerKernel(HostScalarKernel(name: prefix + "sum_mark3", arguments: Array(repeating: .type("i64"), count: 3),
            result: "i64", strict: false) { _, args in
            .integer(try ordSum(ordSum(integer(args[0]), integer(args[1])), args[2].isNull ? 1000 : integer(args[2])))
        })
    }
}

extension HostAggregate {
    func coerce(_ syntax: SQLExpression, value: ResolvedExpression, index: Int,
                resolver: ExpressionResolver) throws -> ResolvedExpression {
        if HostSignature.dynamic(argumentNames[index]) {
            guard let _ = value.type else { throw JedError("42804", "cannot determine ordered-set key type") }
            return value
        }
        let slot = argumentTypes[index], target = TypeDescriptor(slot)
        if value.type?.type == slot { return value }
        if value.type == nil || HostCoercion.unknown(syntax, target: slot) { return try resolver.resolve(syntax, expected: target) }
        if case .scalar(let a) = value.type?.type, case .scalar(let b) = slot,
           TypeRules.argumentCoercion(from: a, to: b, literal: FunctionResolver.numericLiteral(syntax)) != nil {
            return try HostCoercion.convert(value, syntax: syntax, to: target) { try resolver.resolve($0, expected: $1) }
        }
        if let source = value.type?.type, let cast = HostScope.registry?.implicitCast(from: source, to: slot) {
            return HostCoercion.castCall(value, cast)
        }
        throw JedError("42883", "no matching ordered-set aggregate")
    }
}

extension JedLayoutsExtension {
    static func registerOrderedSets(_ builder: inout EnvironmentBuilder) throws {
        var first = HostAggregate(name: "sorted_first", arguments: ["anyelement"], state: "anyelement", result: "anyelement",
                                  step: { state, _ in state })
        first.directCount = 0
        try builder.registerAggregate(first)
        var pairs = HostAggregate(name: "key_pairs", arguments: ["i64", "text"], state: "text", result: "text",
                                  step: { state, values in
            guard case .text(let previous) = state else { throw JedError("22000", "invalid ordered-set state") }
            let n = values[0].isNull ? "NULL" : String(integer(values[0]))
            let s = if case .text(let value) = values[1] { value.description } else { "NULL" }
            let prefix = previous.utf8.isEmpty ? "" : previous.description + ","
            return .text(try SQLText("\(prefix)\(n):\(s)"))
        })
        pairs.directCount = 0; pairs.strict = false; pairs.initial = .text(try SQLText(""))
        try builder.registerAggregate(pairs)
        let initial = SQLValue.array(try SQLArray(elements: []))
        var percentile = HostAggregate(name: "pct_disc", arguments: ["f64", "i64"], state: "i64[]", result: "i64", step: appendInput)
        percentile.directCount = 1; percentile.keepsInputs = true; percentile.initial = initial
        percentile.orderedFinal = { state, direct in
            guard !direct[0].isNull else { return .null }
            let fraction = try FloatFunctions.number(direct[0])
            guard fraction >= 0 && fraction <= 1 else { throw JedError("22003", "percentile value outside [0, 1]") }
            guard case .array(let array) = state, !array.elements.isEmpty else { return .null }
            return array.elements[max(0, Int((fraction * Double(array.elements.count)).rounded(.up)) - 1)]
        }
        try builder.registerAggregate(percentile)
        var joined = HostAggregate(name: "ordered_join", arguments: ["text", "text"], state: "text[]", result: "text", step: appendInput)
        joined.directCount = 1; joined.keepsInputs = true; joined.initial = initial
        joined.orderedFinal = { state, direct in
            guard case .text(let separator) = direct[0], case .array(let array) = state, !array.elements.isEmpty else { return .null }
            let pieces = array.elements.compactMap { value -> String? in
                if case .text(let text) = value { return text.description }
                return nil
            }
            return .text(try SQLText(pieces.joined(separator: separator.description)))
        }
        try builder.registerAggregate(joined)
        var rank = HostAggregate(name: "hypo_rank", arguments: ["i64", "i64"], state: "i64[]", result: "i64", step: appendInput)
        rank.directCount = 1; rank.keepsInputs = true; rank.initial = initial
        rank.orderedFinal = { state, direct in
            guard case .array(let array) = state else { return .integer(1) }
            return .integer(array.elements.reduce(1) { $0 + (integer($1) < integer(direct[0]) ? 1 : 0) })
        }
        try builder.registerAggregate(rank)
    }
}
