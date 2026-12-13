/// Which accumulator fields make up the finite-state tuple. It follows
/// from the plan alone, so it is decided once and not by comparing the
/// function name on every pack and restore.
internal enum AggregateStateShape {
    case count, pairs, floatMoments, exactMoments, floatSum, average, integerSum, exactSum, current
    /// A host aggregate's `[state or NULL, started]` (extensibility.md §4.2.3).
    case host
    var width: Int {
        switch self {
        case .count, .current: 1
        case .host: 2
        case .pairs: 6
        case .floatMoments, .exactMoments: 3
        case .floatSum: 5
        case .average, .integerSum, .exactSum: 2
        }
    }
    init(name: String, result: SQLType) {
        if ["count", "count_star", "regr_count"].contains(name) { self = .count }
        else if AggregateStatistics.pairs.contains(name) { self = .pairs }
        else if AggregateStatistics.moments.contains(name) { self = result == .scalar(.f64) ? .floatMoments : .exactMoments }
        else if name == "sum" || name == "avg" {
            if result == .scalar(.f32) || result == .scalar(.f64) { self = .floatSum }
            else if name == "avg" { self = .average }
            else { self = result == .scalar(.i64) ? .integerSum : .exactSum }
        } else { self = .current }
    }
}

/// Aggregate input types have already passed literal/parameter adoption. The
/// catalog chooses overload and result type; the transitions remain handwritten.
internal struct AggregatePlan {
    /// Stored fields live in one copy-on-write box, so passing this value
    /// around costs one retain instead of a field-by-field copy.
    private final class Storage {
        let metadata: FunctionSpecFact
        let name: String
        let inputTypes: [TypeDescriptor]
        let directTypes: [TypeDescriptor]
        let withinGroup: [AggregateOrder]
        let resultType: TypeDescriptor
        let star: Bool
        let kernel: AggregateKernel
        let stateShape: AggregateStateShape
        init(metadata: FunctionSpecFact, name: String, inputTypes: [TypeDescriptor], directTypes: [TypeDescriptor], withinGroup: [AggregateOrder], resultType: TypeDescriptor, star: Bool, kernel: AggregateKernel, stateShape: AggregateStateShape) {
            self.stateShape = stateShape
            self.metadata = metadata
            self.name = name
            self.inputTypes = inputTypes
            self.directTypes = directTypes
            self.withinGroup = withinGroup
            self.resultType = resultType
            self.star = star
            self.kernel = kernel
        }
    }
    private let storage: Storage
    var metadata: FunctionSpecFact { storage.metadata }
    var name: String { storage.name }
    var inputTypes: [TypeDescriptor] { storage.inputTypes }
    var directTypes: [TypeDescriptor] { storage.directTypes }
    var withinGroup: [AggregateOrder] { storage.withinGroup }
    var resultType: TypeDescriptor { storage.resultType }
    var star: Bool { storage.star }
    var kernel: AggregateKernel { storage.kernel }
    var stateShape: AggregateStateShape { storage.stateShape }

    private init(metadata: FunctionSpecFact, name: String, inputTypes: [TypeDescriptor],
                 directTypes: [TypeDescriptor], withinGroup: [AggregateOrder],
                 resultType: TypeDescriptor, star: Bool) {
        storage = Storage(metadata: metadata, name: name, inputTypes: inputTypes, directTypes: directTypes,
            withinGroup: withinGroup, resultType: resultType, star: star,
            kernel: AggregateKernel.resolve(name: name, result: resultType.type, ordered: !withinGroup.isEmpty),
            stateShape: AggregateStateShape(name: name, result: resultType.type))
    }
    init(host: HostAggregate, withinGroup: [AggregateOrder] = []) {
        ViewRoutineUsage.current?.selected(13, host.name, host.argumentNames)
        let metadata = FunctionSpecFact(category: "host", name: host.name, kind: "aggregate", metadata: [
            "cost": .integer(host.cost), "order_dependent": .boolean(host.orderDependent)])
        let direct = host.directCount ?? 0
        storage = Storage(metadata: metadata, name: host.name, inputTypes: host.argumentTypes.dropFirst(direct).map { TypeDescriptor($0) },
            directTypes: host.argumentTypes.prefix(direct).map { TypeDescriptor($0) }, withinGroup: withinGroup,
            resultType: TypeDescriptor(host.resultType), star: false,
            kernel: .host(host), stateShape: .host)
    }
    var host: HostAggregate? { if case .host(let host) = kernel { return host }; return nil }

    /// A host aggregate of `name` over the argument types (§4.2.3 resolution:
    /// an exact match, then unknown arguments), after the built-ins.
    static func resolveHost(name: String, inputTypes: [TypeDescriptor?]) throws -> Self? {
        guard let registry = HostScope.registry else { return nil }
        let candidates = registry.aggregates.filter { $0.name == name && $0.argumentTypes.count == inputTypes.count }
        if let exact = candidates.first(where: { !$0.polymorphic && zip($0.argumentTypes, inputTypes).allSatisfy { $0 == $1?.type } }) {
            if exact.directCount != nil { throw JedError("42809", "ordered-set aggregate requires WITHIN GROUP") }
            var bound = exact; bound.inputCollation = inputTypes.first.flatMap { $0?.collation }
            return Self(host: bound)
        }
        for candidate in candidates where candidate.polymorphic && candidate.directCount == nil {
            if let bound = try candidate.bind(inputTypes.map { $0?.type ?? .scalar(.text) }) { return Self(host: bound) }
        }
        let loose = candidates.filter { zip($0.argumentTypes, inputTypes).allSatisfy { $1 == nil || $0 == $1?.type } }
        guard loose.count == 1 else { return nil }
        guard loose[0].directCount == nil else { throw JedError("42809", "ordered-set aggregate requires WITHIN GROUP") }
        return Self(host: loose[0])
    }
    /// The coercion pass over host aggregates: unknown arguments adopt the
    /// slot, others coerce by the built-in numeric rule or an implicit cast.
    static func coerceHost(name: String, arguments: [ResolvedExpression], syntax: [SQLExpression],
                           resolve: @escaping (SQLExpression, TypeDescriptor?) throws -> ResolvedExpression) throws -> (Self, [ResolvedExpression])? {
        guard let registry = HostScope.registry else { return nil }
        let candidates = registry.aggregates.filter { aggregate in
            aggregate.name == name && aggregate.argumentTypes.count == arguments.count
                && zip(aggregate.argumentTypes, zip(arguments, syntax)).allSatisfy { slot, pair in
                    let (argument, source) = pair
                    if HostCoercion.unknown(source, target: slot) { return true }
                    guard let type = argument.type?.type else { return true }
                    if type == slot { return true }
                    if case .scalar(let a) = type, case .scalar(let b) = slot,
                       TypeRules.argumentCoercion(from: a, to: b, literal: FunctionResolver.numericLiteral(source)) != nil { return true }
                    return registry.implicitCast(from: type, to: slot) != nil
                }
        }
        guard candidates.count == 1 else { return nil }
        let chosen = candidates[0]
        guard chosen.directCount == nil else { throw JedError("42809", "ordered-set aggregate requires WITHIN GROUP") }
        let converted = try zip(chosen.argumentTypes, zip(arguments, syntax)).map { slot, pair in
            try HostCoercion.convert(pair.0, syntax: pair.1, to: TypeDescriptor(slot), resolve: resolve)
        }
        return (Self(host: chosen), converted)
    }
    static func isHostAggregate(_ call: SQLCall) -> Bool {
        guard let hosts = HostScope.registry else { return false }
        let arity = call.arguments.count + call.withinGroup.count
        let name = call.name.description
        return hosts.aggregates.contains { $0.name == name && $0.argumentTypes.count == arity }
            || hosts.engineAggregates.contains { $0.name == name && $0.arguments.count == arity }
    }
    static func isHostAggregate(_ name: String) -> Bool {
        guard let hosts = HostScope.registry else { return false }
        return hosts.aggregates.contains { $0.name == name } || hosts.engineAggregates.contains { $0.name == name }
    }

    /// Aggregate overloads share their argument rules between grouped and window calls.
    /// Numeric pairs have an f64 slot, with f32 widened by the accumulation kernel.
    static func adaptArguments(_ call: SQLCall, _ arguments: inout [ResolvedExpression],
                               resolver: ExpressionResolver) throws {
        let name = call.name.description
        let families = GeneratedSpec.functions.compactMap { fact -> [String]? in
            guard fact.kind == "aggregate", fact.name == name else { return nil }
            let slots = FunctionResolver.strings(fact.metadata, "arg_families")
            return slots.count == arguments.count ? slots : nil
        }
        if arguments.count == 1, arguments[0].type == nil, !families.isEmpty {
            let slots = Set(families.map { $0[0] })
            if slots.count > 1 || slots.contains("integer") || slots.contains("float") {
                throw JedError("42725", "aggregate input type is ambiguous")
            }
            if let slot = slots.first, let type = ScalarType.allCases.first(where: { $0.name == slot }) {
                arguments[0] = try resolver.resolve(call.arguments[0].value, expected: TypeDescriptor(.scalar(type)))
            }
        }
        guard families.contains(["numeric", "numeric"]) else { return }
        let target = TypeDescriptor(.scalar(.f64))
        for i in arguments.indices {
            let argument = arguments[i], syntax = call.arguments[i].value
            if argument.type == nil || FunctionResolver.numericLiteral(syntax) != nil || FunctionResolver.bareString(syntax) {
                arguments[i] = try resolver.resolve(syntax, expected: target)
            } else if case .scalar(let scalar) = argument.type?.type, scalar.integerWidth != nil || scalar == .decimal {
                let cast = ResolvedExpression(type: target, node: .cast(argument, target, .implicitCast), position: argument.position)
                arguments[i] = ConstantFolding.fold(cast, unicode: resolver.unicode)
            }
        }
    }

    static func resolve(name: String, inputTypes: [TypeDescriptor], star: Bool = false,
                        withinGroup: [AggregateOrder] = [], directTypes: [TypeDescriptor] = []) throws -> Self {
        let name = name.lowercased(), lookup = star && name == "count" ? "count_star" : name
        if name == "count", !star, inputTypes.isEmpty { throw JedError("42809", "count(*) must be used to call a parameterless aggregate function") }
        if !withinGroup.isEmpty {
            guard !star else { throw JedError("42883", "aggregate does not exist: \(name)") }
            let result: TypeDescriptor
            if AggregateOrderedSet.hypothetical.contains(name) {
                guard inputTypes.count == withinGroup.count, directTypes.count == inputTypes.count,
                      zip(inputTypes, directTypes).allSatisfy({ hypotheticalCompatible($1.type, $0.type) }) else {
                    throw JedError("42883", "aggregate does not exist: \(name)")
                }
                for type in inputTypes { try TypeRules.comparable(type.type, type.type) }
                result = TypeDescriptor(.scalar(name == "rank" || name == "dense_rank" ? .i64 : .f64))
            } else {
                guard AggregateOrderedSet.ordered.contains(name), inputTypes.count == 1, withinGroup.count == 1,
                      directTypes.count == (name == "mode" ? 0 : 1) else { throw JedError("42883", "aggregate does not exist: \(name)") }
                try TypeRules.comparable(inputTypes[0].type, inputTypes[0].type)
                let base: TypeDescriptor
                if name == "percentile_cont" {
                    guard accepts("numeric", inputTypes[0].type) || inputTypes[0].type == .scalar(.interval) else {
                        throw JedError("42883", "aggregate does not exist: \(name)")
                    }
                    base = TypeDescriptor(inputTypes[0].type == .scalar(.interval) ? .scalar(.interval) : .scalar(.f64))
                } else { base = TypeDescriptor(inputTypes[0].type) }
                if let direct = directTypes.first {
                    let numeric: SQLType
                    if case .array(let element) = direct.type { numeric = element }
                    else { numeric = direct.type }
                    guard accepts("numeric", numeric) else { throw JedError("42883", "aggregate does not exist: \(name)") }
                    if case .array = direct.type { result = TypeDescriptor(.array(base.type)) }
                    else { result = base }
                } else { result = base }
            }
            return Self(metadata: FunctionSpecFact(category: "aggregate", name: name, kind: "aggregate", metadata: [:]),
                        name: name, inputTypes: inputTypes, directTypes: directTypes,
                        withinGroup: withinGroup, resultType: result, star: false)
        }
        guard directTypes.isEmpty else { throw JedError("42883", "aggregate does not exist: \(name)") }
        if ["json_object_agg", "jsonb_object_agg", "json_object_agg_unique", "jsonb_object_agg_unique"].contains(name) {
            guard !star, inputTypes.count == 2 else { throw JedError("42883", "aggregate does not exist: \(name)") }
            let result = TypeDescriptor(.scalar(name.hasPrefix("jsonb") ? .jsonb : .json))
            let metadata = FunctionSpecFact(category: "aggregate", name: name, kind: "aggregate", metadata: [:])
            return Self(metadata: metadata, name: name, inputTypes: inputTypes, directTypes: [], withinGroup: [], resultType: result, star: false)
        }
        let rows = GeneratedSpec.functions.filter { $0.kind == "aggregate" && $0.name == lookup }
        guard let metadata = rows.first(where: { row in
            if FunctionResolver.text(row.metadata, "arg") == "star" { return star && inputTypes.isEmpty }
            let families = FunctionResolver.strings(row.metadata, "arg_families")
            return !star && families.count == inputTypes.count && zip(families, inputTypes).allSatisfy { accepts($0, $1.type) }
        }) else {
            if let host = try resolveHost(name: name, inputTypes: inputTypes) {
                if !star && inputTypes.isEmpty { throw JedError("42809", "use (*) to call a parameterless aggregate") }
                return host
            }
            if let aliases = HostScope.registry?.engineAggregates {
                for alias in aliases where alias.name == name && alias.fact.builtin != name {
                    guard let lowered = alias.match(inputTypes) else { continue }
                    ViewRoutineUsage.current?.selected(13, alias.name, alias.arguments)
                    let builtin = alias.fact.builtin == "count_star" ? "count" : alias.fact.builtin
                    guard builtin != name else { continue }
                    return try resolve(name: builtin, inputTypes: lowered, star: star)
                }
            }
            throw JedError("42883", "aggregate does not exist: \(name)")
        }
        if name == "min" || name == "max" { try TypeRules.comparable(inputTypes[0].type, inputTypes[0].type) }
        let result: TypeDescriptor
        switch FunctionResolver.text(metadata.metadata, "result") {
        case "same_as_input": result = TypeDescriptor(inputTypes[0].type)
        case "sum_widen": result = TypeDescriptor(inputTypes[0].type == .scalar(.i64) ? .scalar(.decimal) : .scalar(.i64))
        case "array_of_input":
            if case .array = inputTypes[0].type { result = TypeDescriptor(inputTypes[0].type) }
            else { result = TypeDescriptor(.array(inputTypes[0].type)) }
        case .some(let name):
            guard let scalar = ScalarType.allCases.first(where: { $0.name == name }) else { throw JedError("XX000", "invalid aggregate result catalog") }
            result = TypeDescriptor(.scalar(scalar))
        case .none: throw JedError("XX000", "missing aggregate result catalog")
        }
        return Self(metadata: metadata, name: lookup, inputTypes: inputTypes, directTypes: directTypes,
                    withinGroup: withinGroup, resultType: result, star: star)
    }
    static func accepts(_ family: String, _ type: SQLType) -> Bool {
        if family == "any" { return true }
        guard case .scalar(let scalar) = type else { return false }
        switch family {
        case "integer": return scalar.integerWidth != nil
        case "float": return scalar == .f32 || scalar == .f64
        case "numeric": return scalar.integerWidth != nil || scalar == .decimal || scalar == .f32 || scalar == .f64
        default: return scalar.name == family
        }
    }
    static func hypotheticalCompatible(_ argument: SQLType, _ key: SQLType) -> Bool {
        // A comparable host type compares with itself (host-types.md §2.3).
        if case .host(let host) = key { return argument == key && host.comparable }
        guard case .scalar(let a) = argument, case .scalar(let b) = key else { return false }
        if a.integerWidth != nil && b.integerWidth != nil { return true }
        if [ScalarType.f32, .f64].contains(a) && [ScalarType.f32, .f64].contains(b) { return true }
        return a == b && [.decimal, .text, .boolean, .bytea, .uuid, .timestamp, .timestamptz, .date, .interval, .time].contains(a)
    }
    func makeState(context: ExpressionContext) -> AggregateState { AggregateState(plan: self, context: context) }
}

internal struct AggregateOrder {
    let type: TypeDescriptor
    let descending: Bool
    let nullsFirst: Bool
    init(type: TypeDescriptor, descending: Bool = false, nullsFirst: Bool? = nil) {
        self.type = type; self.descending = descending; self.nullsFirst = nullsFirst ?? descending
    }
}

/// Runtime transition selection is a resolved-plan fact. Every execution
/// owner uses this discriminator; SQL names and result types stay out of folds.
internal enum AggregateKernel {
    enum Bit { case and, or, xor }
    case countStar, count, pairCount, pairs
    case integerSum, exactSum, floatSum(binary32: Bool)
    case exactMoments, floatMoments
    case extreme(minimum: Bool), boolean(or: Bool), bit(Bit)
    case collection, orderedSet, unsupported
    case host(HostAggregate)

    static func resolve(name: String, result: SQLType, ordered: Bool) -> Self {
        if ordered { return .orderedSet }
        if AggregateCollection.names.contains(name) { return .collection }
        if name == "count_star" { return .countStar }
        if name == "count" { return .count }
        if name == "regr_count" { return .pairCount }
        if AggregateStatistics.pairs.contains(name) { return .pairs }
        if AggregateStatistics.moments.contains(name) {
            return result == .scalar(.f64) ? .floatMoments : .exactMoments
        }
        switch name {
        case "sum", "avg":
            if result == .scalar(.f32) { return .floatSum(binary32: true) }
            if result == .scalar(.f64) { return .floatSum(binary32: false) }
            return result == .scalar(.i64) ? .integerSum : .exactSum
        case "min": return .extreme(minimum: true)
        case "max": return .extreme(minimum: false)
        case "bool_and", "every": return .boolean(or: false)
        case "bool_or": return .boolean(or: true)
        case "bit_and": return .bit(.and)
        case "bit_or": return .bit(.or)
        case "bit_xor": return .bit(.xor)
        default: return .unsupported
        }
    }
}

/// One group/window owner creates and closes each state. The caller charges
/// aggregate_accumulate before DISTINCT admission and fold; it also owns FILTER,
/// argument evaluation, and in-aggregate ORDER BY. Fixed state rides group ENTRY.
internal final class AggregateState {
    let plan: AggregatePlan
    /// Only these two services are consulted while folding. Holding the whole
    /// expression context made every state construction copy it.
    private let meter: CostMeter
    /// A MIN/MAX fold over text, bpchar or bytea meters each comparison as
    /// GREATEST/LEAST does (cost.md §3 "varlen_compare", "collate").
    private func chargeVarlenCompare(_ a: SQLValue, _ b: SQLValue, type: TypeDescriptor) throws {
        switch (a, b) {
        case (.bpchar(let x), .bpchar(let y)):
            try chargeVarlenCompare(.text(x.strippedTrailingSpaces), .text(y.strippedTrailingSpaces), type: type)
        case (.text(let x), .text(let y)):
            if let name = type.collation, name.utf8 != [67] {
                meter.charge(saturatingAdd(Int64(x.scalarCount), Int64(y.scalarCount)))
            } else { meter.charge(Int64(max(0, min(x.scalarCount, y.scalarCount) - 1))) }
            try meter.guardCost()
        case (.host(let a), .host(let b)):
            if let x = a.body, let y = b.body, case .varbytes = a.type.registeredClass {
                meter.charge(Int64(max(0, min(x.count, y.count) - 1))); try meter.guardCost()
            }
        case (.bytea(let x), .bytea(let y)):
            meter.charge(Int64(max(0, min(x.count, y.count) - 1))); try meter.guardCost()
        default: break
        }
    }
    private let collatedKey: KeyEncoding.CollatedKey?
    private let supportContext: ExpressionContext?
    private let shape: AggregateStateShape
    /// Read on every fold; copied out of the plan's box once.
    private let kernel: AggregateKernel
    private let inputWidth: Int
    private var closed = false
    private var count: Int64 = 0
    private var integer: Int64 = 0
    private var sum = SQLDecimal(0)
    private var squares = SQLDecimal(0)
    private var current: SQLValue = .null
    /// A host aggregate's state has been set (an initial state, or the first row).
    private var started = false
    private var acceptedRows = 0
    private var retainedBytes: Int64 = 0
    private let bounded: Bool
    private var float = AggregateFloatSum()
    private var moments = AggregateFloatMoments()
    private var collection: AggregateCollection?
    private var orderedSet: AggregateOrderedSet?

    init(plan: AggregatePlan, context: ExpressionContext, bounded: Bool = false) {
        self.bounded = bounded
        self.plan = plan; meter = context.meter; collatedKey = context.collatedKey
        supportContext = plan.host == nil ? nil : context
        shape = plan.stateShape
        kernel = plan.kernel; inputWidth = plan.inputTypes.count
        if case .host(let host) = kernel, let initial = host.initial { current = initial; started = true }
        if case .collection = kernel { collection = AggregateCollection(plan: plan, context: context, measured: !bounded) }
        if case .orderedSet = kernel { orderedSet = AggregateOrderedSet(plan: plan, context: context, measured: !bounded) }
    }
    /// False for a plain accumulator: its whole state is the tuple that
    /// `restore` installs, so one object can serve every group in turn.
    var retainsInputs: Bool { collection != nil || orderedSet != nil }

    /// Kernels whose transitions over one leaf of integer cells a scan can
    /// compute itself and hand over once (`applyRun`).
    enum RunKernel { case countStar, count, integerSum, extreme(minimum: Bool) }
    var runKernel: RunKernel? {
        switch kernel {
        case .countStar: .countStar
        case .count: .count
        case .integerSum: .integerSum
        case .extreme(let minimum): .extreme(minimum: minimum)
        default: nil
        }
    }
    /// The integer accumulator a run continues from: the running sum, or the
    /// current extreme when one is held. `usable` is false when folding one
    /// value at a time is required (a closed state, a non-integer extreme).
    var runStart: (usable: Bool, value: Int64?) {
        if closed { return (false, nil) }
        if case .extreme = kernel {
            switch current {
            case .null: return (true, nil)
            case .integer(let value): return (true, value)
            default: return (false, nil)
            }
        }
        return (true, integer)
    }
    /// Rows this state can still count.
    var runHeadroom: Int64 { Int64.max - count }
    /// The result of folding a run: `rows` counted transitions and the new
    /// accumulator. The caller has checked `runStart` and `runHeadroom`.
    func applyRun(rows: Int64, value: Int64?) {
        switch kernel {
        case .extreme: if let value { current = .integer(value) }
        case .integerSum: count += rows; if let value { integer = value }
        default: count += rows
        }
    }
    /// Private finite-state tuple. Its field shape is also the bounded map's
    /// logical residency measure; retained inputs have a different owner.
    func packed() -> [SQLValue] {
        if orderedSet != nil { return [] }
        if let collection { return collection.packed() }
        switch shape {
        case .count: return [.integer(count)]
        case .pairs:
            return [moments.count, moments.sumX, moments.squareX, moments.sumY, moments.squareY, moments.cross].map { .f64($0.bitPattern) }
        case .floatMoments: return [moments.count, moments.sumX, moments.squareX].map { .f64($0.bitPattern) }
        case .exactMoments: return [.integer(count), .decimal(sum), .decimal(squares)]
        case .floatSum:
            return [.f64(float.total.bitPattern), .integer(float.count), .boolean(float.nan),
                    .boolean(float.positiveInfinity), .boolean(float.negativeInfinity)]
        case .average: return [.decimal(sum), .integer(count)]
        case .integerSum: return [.integer(integer), .boolean(count > 0)]
        case .exactSum: return [.decimal(sum), .boolean(count > 0)]
        case .current: return [current]
        case .host: return [current, .boolean(started)]
        }
    }
    func restore(_ values: [SQLValue]) throws {
        // Array-of-array state has a shape-dependent tail checked by its owner.
        if let collection { try collection.restore(values); return }
        let expected = orderedSet != nil ? 0 : shape.width
        guard values.count == expected else { throw JedError("58030", "invalid aggregate state width") }
        func integer(_ index: Int) throws -> Int64 {
            guard case .integer(let value) = values[index] else { throw JedError("58030", "invalid aggregate integer state") }; return value
        }
        func decimal(_ index: Int) throws -> SQLDecimal {
            guard case .decimal(let value) = values[index] else { throw JedError("58030", "invalid aggregate decimal state") }; return value
        }
        func number(_ index: Int) throws -> Double {
            guard case .f64(let bits) = values[index] else { throw JedError("58030", "invalid aggregate floating state") }; return Double(bitPattern: bits)
        }
        func boolean(_ index: Int) throws -> Bool {
            guard case .boolean(let value) = values[index] else { throw JedError("58030", "invalid aggregate boolean state") }; return value
        }
        if orderedSet != nil { return }
        switch shape {
        case .count: count = try integer(0)
        case .pairs:
            moments.count = try number(0); moments.sumX = try number(1); moments.squareX = try number(2)
            moments.sumY = try number(3); moments.squareY = try number(4); moments.cross = try number(5)
        case .floatMoments:
            moments.count = try number(0); moments.sumX = try number(1); moments.squareX = try number(2)
        case .exactMoments: count = try integer(0); sum = try decimal(1); squares = try decimal(2)
        case .floatSum:
            float.total = try number(0); float.count = try integer(1); float.nan = try boolean(2)
            float.positiveInfinity = try boolean(3); float.negativeInfinity = try boolean(4)
        case .average: sum = try decimal(0); count = try integer(1)
        case .integerSum: self.integer = try integer(0); count = try boolean(1) ? 1 : 0
        case .exactSum: sum = try decimal(0); count = try boolean(1) ? 1 : 0
        case .current: current = values[0]
        case .host: current = values[0]; started = try boolean(1)
        }
    }
    func drainRetained(_ visit: ([SQLValue]) throws -> Void) rethrows {
        try collection?.drainRetained(visit)
        try orderedSet?.drainRetained(visit)
    }
    func close() { meter.resources.query.release(retainedBytes); retainedBytes = 0; closed = true; current = .null; collection?.close(); collection = nil; orderedSet?.close(); orderedSet = nil }
    deinit { close() }
    private func increment() throws {
        guard count < Int64.max else { throw JedError("22003", "aggregate count out of range") }; count += 1
    }
    private func checkFold(width: Int) throws {
        guard !closed else { throw JedError("55000", "aggregate state is closed") }
        guard width == inputWidth else { throw JedError("XX000", "aggregate argument width mismatch") }
    }

    /// The general tuple adapter remains the entry for grouped, window and
    /// spill owners. A scalar owner need not allocate a one-element array.
    func fold(_ values: [SQLValue]) throws {
        try checkFold(width: values.count)
        switch kernel {
        case .host(let host): try foldHost(host, values)
        case .orderedSet: try orderedSet!.fold(values)
        case .collection: try collection!.fold(values)
        case .countStar: try increment()
        case .pairCount:
            if !values.contains(where: \.isNull) { try increment() }
        case .pairs:
            if !values.contains(where: \.isNull) {
                try moments.addPair(y: AggregateStatistics.number(values[0]), x: AggregateStatistics.number(values[1]))
            }
        default:
            guard let value = values.first else { throw JedError("XX000", "aggregate is missing its argument") }
            try foldValue(value)
        }
    }

    func foldScalar(_ value: SQLValue) throws {
        try checkFold(width: 1)
        switch kernel {
        case .host(let host): try foldHost(host, [value])
        case .orderedSet: try orderedSet!.fold([value])
        case .collection: try collection!.fold([value])
        default: try foldValue(value)
        }
    }

    /// COUNT's packed operand is stored nullness, not a fabricated SQL value.
    func foldCount(isNull: Bool) throws {
        try checkFold(width: 1)
        guard case .count = kernel else { throw JedError("XX000", "aggregate does not accept a nullness operand") }
        if !isNull { try increment() }
    }

    func foldStar() throws {
        try checkFold(width: 0)
        if case .host(let host) = kernel { return try foldHost(host, []) }
        guard case .countStar = kernel else { throw JedError("XX000", "aggregate is missing its argument") }
        try increment()
    }

    /// PostgreSQL's strict transition (extensibility.md §4.2.3): a NULL
    /// argument skips the row; with no state yet the first value is adopted
    /// uncharged; a NULL state stays NULL; otherwise the declared cost is
    /// charged, with a guard, before the step, whose state is checked.
    private func foldHost(_ host: HostAggregate, _ values: [SQLValue]) throws {
        if host.strict && values.contains(where: \.isNull) { return }
        if host.keepsInputs && !bounded {
            let bytes = values.reduce(Int64(0)) { saturatingAdd($0, MemorySizes.value($1)) }
            try meter.reserveQuery(bytes); retainedBytes = saturatingAdd(retainedBytes, bytes)
        }
        acceptedRows += 1
        if host.strict {
            if !started {
                guard let first = values.first else { throw JedError("42P13", "missing initial condition") }
                started = true; current = first; return
            }
            if current.isNull { return }
        } else { started = true }
        meter.charge(host.cost); try meter.guardCost()
        if let function = host.transitionFunction, let supportContext {
            if function.generic != nil {
                current = try function.evaluateTyped([current] + values, types: [host.stateType] + host.argumentTypes, output: host.stateType)
            } else { current = try function.evaluateSupport([current] + values, in: supportContext) }
        } else {
            current = try HostFunction.check(try host.call(current, values), type: host.stateType)
        }
        if host.sliding && current.isNull { throw JedError("22004", "moving-aggregate transition function must not return null") }
    }

    /// A NULL inverse asks for a restart of the whole current frame.
    func removeHost(_ values: [SQLValue]) throws -> Bool {
        guard case .host(let host) = kernel, let supportContext else { throw JedError("XX000", "missing inverse") }
        if host.strict && values.contains(where: \.isNull) { return true }
        guard acceptedRows > 0 else { throw JedError("XX000", "moving aggregate underflow") }
        acceptedRows -= 1
        if acceptedRows == 0 {
            current = host.initial ?? .null; started = host.initial != nil
            return true
        }
        meter.charge(host.inverseFunction?.cost ?? host.cost); try meter.guardCost()
        if let function = host.inverseFunction {
            current = try function.evaluateSupport([current] + values, in: supportContext)
        } else if let inverse = host.inverse {
            current = try HostFunction.check(inverse(current, values), type: host.stateType)
        }
        return !current.isNull
    }

    /// All scalar entry forms share these transitions and their existing
    /// accumulator fields, work charges, overflow order and finalization.
    private func foldValue(_ value: SQLValue) throws {
        if value.isNull { return }
        if case .host(let host) = value, case .scalar = plan.inputTypes.first?.type {
            return try foldValue(host.carrier)
        }
        switch kernel {
        case .count: try increment()
        case .integerSum:
            guard case .integer(let value) = value else { throw JedError("XX000", "integer aggregate operand mismatch") }
            let next = integer.addingReportingOverflow(value)
            guard !next.overflow else { throw JedError("22003", "bigint out of range").withDataType("i64") }; integer = next.partialValue
            try increment()
        case .exactSum:
            let value = try AggregateStatistics.decimal(value)
            try DecimalFunctions.chargeWork("+", sum, value, meter: meter)
            sum = sum.addingUncapped(value)
            try increment()
        case .floatSum(let binary32): try float.add(value, binary32: binary32)
        case .floatMoments: try moments.add(try FloatFunctions.number(value))
        case .exactMoments:
            let x = try AggregateStatistics.decimal(value)
            // Frozen cross-core transition schedule: the exact square's
            // precision determines the combined addition charge. See the
            // tracked pre-charge multiplication issue before changing this.
            let square = x.multiplyingUncapped(x)
            let work = DecimalFunctions.work("*", x, x) - 1 + DecimalFunctions.work("+", sum, x) - 1
                + DecimalFunctions.work("+", squares, square) - 1
            meter.charge(work); try meter.guardCost()
            sum = sum.addingUncapped(x); squares = squares.addingUncapped(square); try increment()
        case .extreme(let minimum):
            if current.isNull { current = value }
            else if case .integer(let incoming) = value, case .integer(let held) = current {
                // Integer types order numerically; no descriptor is needed.
                if minimum ? incoming < held : incoming > held { current = value }
            } else {
                try chargeVarlenCompare(value, current, type: plan.inputTypes[0])
                let comparison = try ValueComparison.total(value, current, type: plan.inputTypes[0], collatedKey: collatedKey)
                if minimum ? comparison < 0 : comparison > 0 { current = value }
            }
        case .boolean(let or):
            guard case .boolean(let incoming) = value else { throw JedError("XX000", "boolean aggregate operand mismatch") }
            if case .boolean(let previous) = current { current = .boolean(or ? previous || incoming : previous && incoming) }
            else { current = value }
        case .bit(let operation):
            guard case .integer(let incoming) = value else { throw JedError("XX000", "bit aggregate operand mismatch") }
            if case .integer(let previous) = current {
                switch operation {
                case .and: current = .integer(previous & incoming)
                case .or: current = .integer(previous | incoming)
                case .xor: current = .integer(previous ^ incoming)
                }
            } else { current = value }
        default: throw JedError("0A000", "aggregate kernel is not yet connected: \(plan.name)")
        }
    }
    /// Only COUNT has an exact inverse across a moving window boundary.
    func unfold(_ values: [SQLValue]) throws {
        guard !closed, plan.name == "count" || plan.name == "count_star",
              values.count == plan.inputTypes.count else { throw JedError("XX000", "aggregate cannot remove a frame operand") }
        if plan.name == "count_star" || values.first?.isNull == false {
            guard count > 0 else { throw JedError("XX000", "window count underflow") }
            count -= 1
        }
    }
    func finish(direct: [SQLValue] = []) throws -> SQLValue {
        guard !closed else { throw JedError("55000", "aggregate state is closed") }
        if let orderedSet { return try orderedSet.finish(direct: direct) }
        guard (plan.host?.directCount ?? 0) == direct.count else { throw JedError("XX000", "ordinary aggregate has direct arguments") }
        if let collection { return try collection.finish() }
        if case .host(let host) = kernel {
            if let final = host.orderedFinal {
                return try HostFunction.check(final(current, direct), type: host.resultType)
            }
            if current.isNull && host.finalFunction?.typedKernel?.strict != false { return .null }
            if let function = host.finalFunction, let supportContext {
                meter.charge(function.cost); try meter.guardCost()
                let values = [current] + direct + (host.finalExtra ? Array(repeating: SQLValue.null, count: plan.inputTypes.count) : [])
                if function.generic != nil {
                    return try function.evaluateTyped(values, types: [host.stateType] + host.argumentTypes.prefix(values.count - 1), output: host.resultType)
                }
                if function.typedKernel?.strict != false && values.contains(where: \.isNull) { return .null }
                return try function.evaluateSupport(values, in: supportContext)
            }
            if let final = host.collationFinal {
                guard host.volatility != .immutable else { throw JedError("38004", "immutable aggregate cannot read collation") }
                return try HostFunction.check(final(current, host.inputCollation?.description ?? "C"), type: host.resultType)
            }
            guard let final = host.final else { return current }
            return try HostFunction.check(try final(current), type: host.resultType)
        }
        let name = plan.name
        if AggregateStatistics.pairs.contains(name) { return moments.finishPair(name) }
        if AggregateStatistics.moments.contains(name) {
            let sample = !name.hasSuffix("_pop"), deviation = name.hasPrefix("stddev")
            if plan.resultType.type == .scalar(.f64) { return moments.finish(sample: sample, deviation: deviation) }
            return try AggregateStatistics.exact(count: count, sum: sum, squares: squares, sample: sample, deviation: deviation)
        }
        switch name {
        case "count", "count_star", "regr_count": return .integer(count)
        case "sum", "avg":
            if plan.resultType.type == .scalar(.f32) || plan.resultType.type == .scalar(.f64) {
                return try float.finish(average: name == "avg", binary32: plan.resultType.type == .scalar(.f32))
            }
            if count == 0 { return .null }
            if plan.resultType.type == .scalar(.i64) { return .integer(integer) }
            return .decimal(try name == "avg" ? sum.dividing(SQLDecimal(count)) : sum.checked())
        case "min", "max", "bool_and", "bool_or", "every", "bit_and", "bit_or", "bit_xor": return current
        default: throw JedError("0A000", "aggregate kernel is not yet connected: \(name)")
        }
    }
}
