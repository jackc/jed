import Synchronization
#if os(Linux)
import Glibc
#elseif canImport(Darwin)
import Darwin
#endif

public protocol RandomSource: AnyObject, Sendable {
    func bytes(count: Int) throws -> [UInt8]
}
public protocol ClockSource: AnyObject, Sendable {
    func microseconds() throws -> Int64
}

/// The only OS entropy seam. The C function borrows Swift-owned storage for
/// this synchronous call and retains no pointer. SQL cannot access the host.
public final class OSRandomSource: RandomSource {
    public init() {}
    public func bytes(count: Int) throws -> [UInt8] {
        guard count >= 0 else { throw JedError("22023", "negative random byte count") }
        var bytes = Array(repeating: UInt8(0), count: count)
        #if os(Linux) || canImport(Darwin)
        try bytes.withUnsafeMutableBytes { storage in
            var offset = 0
            while offset < count {
                let length = min(256, count - offset)
                guard getentropy(storage.baseAddress!.advanced(by: offset), length) == 0 else {
                    throw JedError("58030", "operating system entropy failed")
                }
                offset += length
            }
        }
        #else
        throw JedError("0A000", "OS random source is unavailable on this host")
        #endif
        return bytes
    }
}

/// Shared splitmix64 byte-stream contract, not a cryptographic source. A final
/// partial chunk consumes one whole draw and takes its most significant bytes.
public final class SeededRandomSource: RandomSource {
    private let state: Mutex<UInt64>
    public init(seed: UInt64) { state = Mutex(seed) }
    public func reseed(_ seed: UInt64) { state.withLock { $0 = seed } }
    public func bytes(count: Int) throws -> [UInt8] {
        guard count >= 0 else { throw JedError("22023", "negative random byte count") }
        return state.withLock { state in
            var output: [UInt8] = []; output.reserveCapacity(count)
            while output.count < count {
                state &+= 0x9e3779b97f4a7c15
                var value = state
                value = (value ^ (value >> 30)) &* 0xbf58476d1ce4e5b9
                value = (value ^ (value >> 27)) &* 0x94d049bb133111eb
                value ^= value >> 31
                for shift in stride(from: 56, through: 0, by: -8) {
                    if output.count == count { break }
                    output.append(UInt8(truncatingIfNeeded: value >> shift))
                }
            }
            return output
        }
    }
}

public final class WallClock: ClockSource {
    public init() {}
    public func microseconds() throws -> Int64 {
        #if os(Linux) || canImport(Darwin)
        var time = timespec()
        guard clock_gettime(CLOCK_REALTIME, &time) == 0 else { throw JedError("58030", "operating system clock failed") }
        let seconds = Int64(time.tv_sec).multipliedReportingOverflow(by: 1_000_000)
        let result = seconds.partialValue.addingReportingOverflow(Int64(time.tv_nsec) / 1000)
        guard !seconds.overflow, !result.overflow else { throw JedError("22008", "clock is out of range") }
        return result.partialValue
        #else
        throw JedError("0A000", "wall clock is unavailable on this host")
        #endif
    }
}

public final class ManualClock: ClockSource {
    private let value: Mutex<Int64>
    public init(microseconds: Int64) { value = Mutex(microseconds) }
    public func microseconds() -> Int64 { value.withLock { $0 } }
    public func set(_ microseconds: Int64) { value.withLock { $0 = microseconds } }
    public func advance(_ microseconds: Int64) throws {
        try value.withLock { value in
            let next = value.addingReportingOverflow(microseconds)
            guard !next.overflow else { throw JedError("22008", "clock is out of range") }; value = next.partialValue
        }
    }
}

public final class AdvancingClock: ClockSource {
    private struct State { var value: Int64; var step: Int64 }
    private let state: Mutex<State>
    public init(start: Int64, step: Int64) { state = Mutex(State(value: start, step: step)) }
    public func reset(start: Int64, step: Int64) { state.withLock { $0 = State(value: start, step: step) } }
    public func microseconds() throws -> Int64 {
        try state.withLock { state in
            let current = state.value, next = current.addingReportingOverflow(state.step)
            guard !next.overflow else { throw JedError("22008", "advancing clock is out of range") }
            state.value = next.partialValue; return current
        }
    }
}

public struct HostFunction: Sendable {
    public enum Volatility: String, Sendable { case immutable, stable, volatile }
    public typealias Kernel = @Sendable ([SQLValue]) throws -> SQLValue
    public typealias BatchKernel = @Sendable ([[SQLValue]], inout [SQLValue]) throws -> Void
    /// A lane kernel (extensibility.md §4.2.1 "Lane kernels"): fails at a row
    /// by throwing `HostLaneError`.
    public typealias LaneKernel = @Sendable ([HostLane], inout HostLaneOutput) throws -> Void
    public let name: SQLText
    /// The built-in argument and result types; a host-typed slot is named in
    /// `argumentNames`/`resultName` and resolved when registered.
    public var arguments: [ScalarType] { argumentTypes.map { if case .scalar(let s) = $0 { s } else { .bytea } } }
    public var result: ScalarType { if case .scalar(let s) = resultType { s } else { .bytea } }
    internal private(set) var argumentTypes: [SQLType]
    internal private(set) var resultType: SQLType
    private var argumentNames: [String]?
    private var resultName: String?
    public var cost: Int64
    /// A host may promise a total operation on its valid typed inputs. Without
    /// this promise the planner must keep a call behind preceding filters.
    public var traps = true
    public var preservesEquality = false
    public var volatility: Volatility
    public var crossCore: Bool
    public var componentID: SQLText?
    public var semanticVersion: UInt32?
    public let kernel: Kernel?
    public private(set) var engineKernel: String?
    internal private(set) var boundKernel: ScalarKernel?
    /// Present only when the implementation came from this catalog. SQL
    /// signatures use declared spelling, even for concrete builtin types.
    internal private(set) var generic: HostSignature?
    public var componentPriority = 0
    internal var contextKernel: HostKernelContext.Kernel?
    internal var prepareKernel: HostKernelContext.Prepare?
    public var sizeCost: Int64 = 0
    internal private(set) var typedKernel: HostScalarKernel?
    internal private(set) var declaredArguments: [SQLText]?
    internal var sqlDefinition: CatalogDefinition?
    public var parameterNames: [SQLText?] = []
    public var defaults: [SQLText?] = []
    internal var storedArguments: [CatalogSignatureSlot] {
        if let generic { return zip(generic.arguments, argumentTypes).map(HostSignature.stored) }
        return sqlDefinition?.arguments.map(CatalogSignatureSlot.spelling) ?? argumentTypes.map(CatalogSignatureSlot.init)
    }
    internal var storedResult: CatalogSignatureSlot {
        if let generic { return HostSignature.stored(generic.result, resultType) }
        return sqlDefinition?.result.map(CatalogSignatureSlot.spelling) ?? CatalogSignatureSlot(resultType)
    }
    public private(set) var batchKernel: BatchKernel?
    public let laneKernel: LaneKernel?
    public init(name: SQLText, arguments: [ScalarType], result: ScalarType, cost: Int64 = 1,
                volatility: Volatility = .volatile, crossCore: Bool = false,
                componentID: SQLText? = nil, semanticVersion: UInt32? = nil,
                kernel: Kernel? = nil, batchKernel: BatchKernel? = nil) {
        self.name = name; argumentTypes = arguments.map { .scalar($0) }; resultType = .scalar(result); self.cost = cost
        self.volatility = volatility; self.crossCore = crossCore; self.componentID = componentID
        self.semanticVersion = semanticVersion; self.kernel = kernel; self.batchKernel = batchKernel; laneKernel = nil
    }
    /// A function whose argument and result types are named: a built-in
    /// type's name or a registered host type's (host-types.md §2).
    public init(name: String, argumentTypes: [String], resultType: String, cost: Int64 = 1,
                volatility: Volatility = .volatile, crossCore: Bool = false,
                componentID: String? = nil, semanticVersion: UInt32? = nil,
                kernel: Kernel? = nil, batchKernel: BatchKernel? = nil, laneKernel: LaneKernel? = nil) {
        self.name = SQLText(validatedUTF8: Array(name.utf8)); self.argumentTypes = []; self.resultType = .scalar(.bytea)
        argumentNames = argumentTypes; resultName = resultType; self.cost = cost
        self.volatility = volatility; self.crossCore = crossCore
        self.componentID = componentID.map { SQLText(validatedUTF8: Array($0.utf8)) }
        self.semanticVersion = semanticVersion; self.kernel = kernel; self.batchKernel = batchKernel; self.laneKernel = laneKernel
    }
    /// Bind a named built-in scalar implementation against its generated contract.
    public init(name: String, argumentTypes: [String], resultType: String, engineKernel: String,
                componentID: String? = nil, semanticVersion: UInt32? = nil) {
        self.init(name: name, argumentTypes: argumentTypes, resultType: resultType,
                  cost: GeneratedSpec.costs.first(where: { $0.id == "operator_eval" })!.weight,
                  volatility: .immutable, crossCore: true, componentID: componentID, semanticVersion: semanticVersion)
        self.engineKernel = engineKernel
    }
    internal mutating func resolveNames(_ hosts: HostRegistry) throws {
        guard let argumentNames, let resultName else { return }
        func slot(_ name: String) throws -> SQLType {
            guard let found = hosts.resolveSlot(name) else { throw JedError("42704", "type does not exist: \(name)") }
            return found.type
        }
        argumentTypes = try argumentNames.map(slot); resultType = try slot(resultName)
        self.argumentNames = nil; self.resultName = nil
        if let engineKernel { boundKernel = try ScalarKernel(engineKernel, function: self) }
        if let laneKernel { batchKernel = try Self.laneBatch(laneKernel, name: name, arguments: argumentTypes, result: resultType) }
    }

    /// A lane kernel is a batch kernel to every rule (extensibility.md §4.2.1):
    /// the lanes are built from the argument columns, and a failure at row i
    /// answers the rows before it.
    static func laneBatch(_ kernel: @escaping LaneKernel, name: SQLText, arguments: [SQLType], result: SQLType) throws -> BatchKernel {
        func form(_ type: SQLType) throws -> HostLaneForm {
            guard let form = HostLaneForm(type) else { throw JedError("22023", "host function \(name): a lane kernel cannot take type \(type.name)") }
            return form
        }
        let forms = try arguments.map(form), output = try form(result)
        return { columns, out in
            let rows = columns.first?.count ?? 1
            let lanes = try zip(forms, columns).map { try $0.lane($1) }
            var lane = output.output(rows: rows)
            do { try kernel(lanes, &lane) }
            catch let failure as HostLaneError {
                guard failure.row >= 0, failure.row < rows else { throw JedError("22000", "host lane kernel named a row outside its run") }
                for row in 0 ..< failure.row { out.append(try output.value(lane, row: row, type: result)) }
                throw failure.error
            }
            for row in 0 ..< rows {
                do { out.append(try output.value(lane, row: row, type: result)) }
            }
        }
    }
    internal func validateResult(_ value: SQLValue) throws -> SQLValue { try Self.check(value, type: resultType) }
    /// A host-produced value checked against its declared type (§4.2): 22000
    /// wrong kind, 22003 out of width, a host type's class check.
    internal static func check(_ value: SQLValue, type resultType: SQLType) throws -> SQLValue {
        if value.isNull { return .null }
        switch resultType {
        case .host(let type):
            guard case .host(let host) = value, host.type.name == type.name else {
                throw JedError("22000", "host function returned a value outside its declared type")
            }
            return try type.admit(host)
        case .scalar(let result):
            if case .integer(let number) = value, result.integerWidth != nil, !result.admits(number) {
                throw JedError("22003", "value out of range for type \(result.name)").withDataType(result.name)
            }
            do { return try ContainerCasts.store(value, to: TypeDescriptor(.scalar(result))) }
            catch { throw JedError("22000", "host function returned a value outside its declared type") }
        case .enumType(let type):
            if case .enumValue(let member) = value,
               type.labels.contains(where: { $0.sortKey == member.sortKey && $0.label == member.label }) { return value }
            throw JedError("22000", "host returned an invalid enum")
        default:
            do { return try ContainerCasts.store(value, to: TypeDescriptor(resultType)) }
            catch { throw JedError("22000", "host function returned a value outside its declared type") }
        }
    }
    internal func evaluate(_ values: [SQLValue]) throws -> SQLValue {
        if typedKernel != nil { return try evaluateTyped(values, types: argumentTypes) }
        guard values.count == argumentTypes.count else { throw JedError("22000", "host function argument count mismatch") }
        if values.contains(where: \.isNull) { return .null }
        if let kernel { return try validateResult(kernel(values)) }
        guard let batchKernel else { throw JedError("22023", "host function has no kernel") }
        var output: [SQLValue] = []
        do { try batchKernel(values.map { [$0] }, &output) }
        catch {
            guard output.isEmpty else { throw JedError("22000", "host batch failed after answering every row") }
            throw error
        }
        guard output.count == 1 else { throw JedError("22000", "host batch returned an invalid result count") }
        return try validateResult(output[0])
    }
}

/// Immutable outside inputs shared by databases and their sessions. A derived
/// builder shares the value-semantic data and source objects until changed.
public final class Environment: Sendable {
    internal let unicode: UnicodeDatabase
    internal let timezones: TimeZoneDatabase
    internal let functions: [HostFunction]
    internal let hosts: HostRegistry
    public let randomSource: any RandomSource
    public let clockSource: any ClockSource
    fileprivate let keySeed: UInt64?
    fileprivate init(_ builder: EnvironmentBuilder) {
        unicode = builder.unicode; timezones = builder.timezones; functions = builder.functions; hosts = builder.hosts.detached()
        randomSource = builder.randomSource; clockSource = builder.clockSource; keySeed = builder.keySeed
    }
    public static func builder() -> EnvironmentBuilder { EnvironmentBuilder() }
    public func toBuilder() -> EnvironmentBuilder { EnvironmentBuilder(self) }
    internal func keyEntropy() -> KeyEntropy {
        let source = newKeySource()
        return { try source.bytes(count: $0) }
    }
    internal func newKeySource() -> any RandomSource {
        if let keySeed { return SeededRandomSource(seed: keySeed) }
        return OSRandomSource()
    }
    internal var signatures: [HostFunctionSignature] {
        functions.enumerated().map { index, function in
            HostFunctionSignature(id: UInt64(index), name: function.name, arguments: function.argumentTypes,
                                  result: function.resultType, cost: function.cost,
                                  nullBehavior: function.typedKernel?.strict == false ? "called" : "propagates",
                                  volatility: function.volatility.rawValue,
                                  generic: function.generic, componentPriority: function.componentPriority, declared: function.declaredArguments, variadic: function.sqlDefinition?.variadic ?? false,
                                  parameterNames: function.sqlDefinition?.parameterNames ?? function.parameterNames,
                                  defaults: function.sqlDefinition?.defaults ?? function.defaults)
        }
    }
    internal func call(_ id: UInt64, arguments: [SQLValue]) throws -> SQLValue {
        guard id < functions.count else { throw JedError("42883", "host function is unavailable") }
        return try functions[Int(id)].evaluate(arguments)
    }
}

public struct EnvironmentBuilder {
    fileprivate var unicode = UnicodeDatabase()
    fileprivate var timezones = TimeZoneDatabase()
    fileprivate var functions: [HostFunction] = []
    fileprivate var hosts = HostRegistry()
    fileprivate var randomSource: any RandomSource = OSRandomSource()
    fileprivate var clockSource: any ClockSource = WallClock()
    fileprivate var keySeed: UInt64?
    public init() {}
    fileprivate init(_ environment: Environment) {
        unicode = environment.unicode; timezones = environment.timezones; functions = environment.functions
        hosts = environment.hosts.detached()
        randomSource = environment.randomSource; clockSource = environment.clockSource; keySeed = environment.keySeed
    }
    public mutating func loadUnicodeData(_ bytes: [UInt8]) throws { try unicode.load(bytes) }
    public mutating func loadTimeZoneData(_ bytes: [UInt8]) throws { try timezones.load(bytes) }
    public mutating func setRandomSource(_ source: any RandomSource) { randomSource = source }
    public mutating func setClockSource(_ source: any ClockSource) { clockSource = source }
    /// Test/fixture-only key stream. Every database takes a fresh stream from
    /// this seed; SQL random reseeding can never affect it.
    /// Reachable from no embedding API: only tooling that imports the
    /// `JedTooling` SPI (encryption.md §9, encrypted.md §8).
    @_spi(JedTooling) public mutating func useInsecureKeyEntropy(seed: UInt64) { keySeed = seed }
    public mutating func useOSKeyEntropy() { keySeed = nil }
    public mutating func register(_ function: HostFunction) throws {
        var function = function
        try function.resolveNames(hosts)
        if let signature = function.generic, signature.variadic {
            guard let tail = signature.arguments.last, tail == "any" || tail == "anyarray" ||
                tail == "anycompatiblearray" || tail.hasSuffix("[]") else { throw JedError("42P13", "invalid variadic slot") }
        }
        let implementations = [function.kernel != nil, function.batchKernel != nil, function.boundKernel != nil, function.typedKernel != nil]
        guard function.cost >= 0, function.sizeCost >= 0, function.prepareKernel == nil || function.contextKernel != nil, implementations.filter({ $0 }).count == 1 else {
            throw JedError("22023", "host function requires a nonnegative cost and exactly one kernel")
        }
        guard !hosts.aggregates.contains(where: { $0.name == function.name.description &&
                  ($0.argumentTypes.count == function.argumentTypes.count || function.sqlDefinition != nil) }),
              !hosts.engineAggregates.contains(where: { $0.name == function.name.description }) else {
            throw JedError("42723", "function \(function.name) already exists as a host aggregate")
        }
        if let other = functions.first(where: { $0.name == function.name && $0.argumentTypes == function.argumentTypes
            && $0.declaredArguments == function.declaredArguments }) {
            if function.sqlDefinition != nil && other.sqlDefinition == nil { return }
            throw JedError("42723", "host function signature already exists")
        }
        functions.append(function)
    }
    /// Registers a host type (host-types.md §2) and returns its reference.
    @discardableResult public mutating func register(_ type: HostType) throws -> HostTypeReference {
        try hosts.register(type)
    }
    public func hostType(named name: String) -> HostTypeReference? { hosts.type(named: name) }
    /// Registers a cast backed by a registered one-argument function (host-types.md §5.2).
    public mutating func registerCast(source: String, target: String, function: String, context: HostCastContext,
                                      coercionCost: Int? = nil) throws {
        try hosts.registerCast(source: source.lowercased(), target: target.lowercased(), function: function,
                               context: context, functions: functions, coercionCost: coercionCost)
    }
    public mutating func registerKernelCast(source: String, target: String, kernel: String, context: HostCastContext,
                                            coercionCost: Int? = nil) throws {
        var function = HostFunction(name: kernel, argumentTypes: [source], resultType: target,
                                    engineKernel: kernel, componentID: "jed")
        try function.resolveNames(hosts)
        guard let implementation = function.boundKernel, kernel.contains("_to_") else {
            throw JedError("22023", "invalid cast kernel")
        }
        try hosts.registerCast(source: source, target: target, function: kernel, context: context,
                               functions: [function], coercionCost: coercionCost)
        let registration = hosts.casts.removeLast()
        hosts.casts.append(HostCast(source: registration.source, target: registration.target, function: nil,
                                  context: context, name: registration.name, cost: registration.cost,
                                  volatility: registration.volatility, coercionCost: registration.coercionCost, kernel: implementation))
    }
    /// Binds a binary symbol to a registered two-argument function (host-types.md §6).
    public mutating func registerOperator(symbol: String, function: String, left: String, right: String,
                                          commutator: String? = nil, negator: String? = nil,
                                          selectivity: HostSelectivity = .opaque) throws {
        try hosts.registerOperator(symbol: symbol, function: function, left: left.lowercased(), right: right.lowercased(),
                                   functions: functions, commutator: commutator, negator: negator, selectivity: selectivity)
    }
    /// SQL operators may name a not-yet-defined partner. The link is inert
    /// until replay finds a real, matching signature.
    mutating func catalogOperator(symbol: String, function: String, left: String, right: String,
                                  commutator: String?, negator: String?, grading: UInt8) throws {
        let selectivity: HostSelectivity = grading == 1 ? .match : grading == 2 ? .matching : .opaque
        try hosts.registerOperator(symbol: symbol, function: function, left: left, right: right,
                                   functions: functions, commutator: commutator, negator: negator,
                                   selectivity: selectivity, shells: true)
    }
    /// A prefix symbol has a separate overload set from its infix form.
    public mutating func registerPrefixOperator(symbol: String, function: String, operand: String) throws {
        guard SQLLexer.isOperator(symbol), symbol != "=>" else { throw JedError("42601", "invalid operator symbol") }
        guard symbol == "-" || SQLLexer.isPrefixToken(symbol) else { throw JedError("0A000", "invalid prefix operator") }
        guard let slot = hosts.resolveSlot(operand) else { throw JedError("42704", "unknown operand type") }
        if symbol == "-", case .scalar(let type) = slot.type,
           type.integerWidth != nil || [.f32, .f64, .decimal, .interval].contains(type) {
            throw JedError("42723", "built-in negation already exists")
        }
        let name = try SQLText(function)
        guard let i = functions.firstIndex(where: { $0.name == name && $0.argumentTypes == [slot.type] }) else {
            throw JedError("42883", "prefix function does not exist")
        }
        guard hosts.prefixOperators[symbol]?.contains(where: { $0.arguments == [slot.type] }) != true else {
            throw JedError("42723", "duplicate prefix operator")
        }
        let host = functions[i]
        let signature = HostFunctionSignature(id: UInt64(i), name: try SQLText(symbol), arguments: [slot.type],
            result: host.resultType, cost: host.cost, volatility: host.volatility.rawValue)
        hosts.prefixOperators[symbol, default: []].append(signature)
    }
    public mutating func registerKernelAggregate(name: String, arguments: [String], kernel: String) throws {
        let alias = try EngineAggregate(name: name, arguments: arguments, kernel: kernel, hosts: hosts)
        guard !hosts.engineAggregates.contains(where: { $0.name == name && $0.arguments == arguments }),
              !hosts.aggregates.contains(where: { $0.name == name && $0.argumentNames == arguments }),
              !functions.contains(where: { $0.name.description == name }),
              !GeneratedSpec.functions.contains(where: { $0.name == name && $0.kind != "aggregate" }) else {
            throw JedError("42723", "function already exists with the same argument types")
        }
        hosts.engineAggregates.append(alias)
    }

    mutating func registerSQLAggregate(_ entry: CatalogDefinition) throws {
        let name = entry.name.description, args = entry.arguments
        if entry.flags == 128 {
            return try registerKernelAggregate(name: name, arguments: args.map(\.description), kernel: entry.implementation.description)
        }
        guard let state = entry.attributes["stype"] else {
            throw JedError("42883", "aggregate state unavailable")
        }
        func support(_ attribute: String, _ args: [SQLText]) throws -> HostFunction? {
            guard let name = entry.attributes[attribute] else { return nil }
            guard let function = functions.first(where: { $0.name == name && $0.storedArguments.map(\.name) == args })
                else { throw JedError("42883", "aggregate support function unavailable") }
            return function
        }
        let directCount = entry.directCount ?? 0
        let direct = Array(args.prefix(directCount)), inputs = Array(args.dropFirst(directCount))
        let extra = entry.flags & 64 != 0
        guard let step = try support("sfunc", [state] + inputs) else { throw JedError("42883", "aggregate step unavailable") }
        let final = try support("finalfunc", [state] + (extra ? args : direct))
        var aggregate = HostAggregate(name: name, arguments: args.map(\.description), state: state.description,
                                      result: final?.storedResult.name.description ?? state.description,
                                      step: { try step.evaluate([$0] + $1) })
        aggregate.transitionFunction = step
        aggregate.strict = step.typedKernel?.strict != false
        aggregate.finalFunction = final
        aggregate.directCount = entry.directCount
        aggregate.finalExtra = extra
        aggregate.keepsInputs = step.engineKernel == "text_concat" ||
            step.sqlDefinition.flatMap { hosts.scalarKernels[$0.implementation.description] }?.keepsInputs == true
        aggregate.cost = step.cost
        if let initial = entry.attributes["initcond"] {
            if let type = hosts.resolveSlot(state.description) { aggregate.initial = try ContainerText.input(initial, to: type) }
            else { aggregate.pendingInitial = initial }
        }
        if let mstate = entry.attributes["mstype"], let type = hosts.resolveSlot(mstate.description),
           let step = try support("msfunc", [mstate] + inputs), let inverse = try support("minvfunc", [mstate] + inputs) {
            let final = try support("mfinalfunc", [mstate])
            let initial = try entry.attributes["minitcond"].map { try ContainerText.input($0, to: type) }
            var moving = HostMovingAggregate(initial: initial, step: { try step.evaluate([$0] + $1) },
                                             inverse: { try inverse.evaluate([$0] + $1) })
            moving.stepFunction = step; moving.inverseFunction = inverse; moving.finalFunction = final
            moving.type = type.type
            aggregate.moving = moving
        }
        try registerAggregate(aggregate)
    }

    /// A host aggregate (extensibility.md §4.2.3).
    public mutating func registerAggregate(_ aggregate: HostAggregate) throws {
        var aggregate = aggregate
        func slot(_ name: String) throws -> SQLType {
            guard let found = hosts.resolveSlot(name) else { throw JedError("42704", "type does not exist: \(name)") }
            return found.type
        }
        func parameter(_ name: String) throws -> SQLType {
            HostSignature.dynamic(name) ? .scalar(.text) : try slot(name)
        }
        aggregate.argumentTypes = try aggregate.argumentNames.map(parameter)
        aggregate.stateType = try parameter(aggregate.stateName)
        aggregate.resultType = try parameter(aggregate.resultName)
        guard aggregate.cost >= 0, !aggregate.argumentTypes.isEmpty || aggregate.initial != nil else { throw JedError("22023", "host aggregate \(aggregate.name): invalid declaration") }
        if aggregate.laneStep != nil {
            for type in aggregate.argumentTypes where HostLaneForm(type) == nil {
                throw JedError("22023", "host aggregate \(aggregate.name): a lane step cannot take type \(type.name)")
            }
        }
        if let direct = aggregate.directCount, !(0..<aggregate.argumentTypes.count).contains(direct) {
            throw JedError("42P13", "invalid number of ordered-set direct arguments")
        }
        if aggregate.final == nil, aggregate.orderedFinal == nil, aggregate.finalFunction == nil, aggregate.stateType != aggregate.resultType {
            throw JedError("22023", "host aggregate \(aggregate.name): without a final function the state type must be the result type")
        }
        if aggregate.initial == nil, aggregate.pendingInitial == nil, aggregate.strict, aggregate.argumentTypes.dropFirst(aggregate.directCount ?? 0).first != aggregate.stateType {
            throw JedError("22023", "host aggregate \(aggregate.name): without an initial state the first argument must be of the state type")
        }
        if let initial = aggregate.initial {
            guard !initial.isNull, let checked = try? HostFunction.check(initial, type: aggregate.stateType) else {
                throw JedError("22023", "host aggregate \(aggregate.name): the initial state is not a value of its state type")
            }
            aggregate.initial = checked
        }
        let names = aggregate.argumentNames
        if hosts.aggregates.contains(where: { $0.name == aggregate.name && $0.argumentNames == names })
            || functions.contains(where: { $0.name.description == aggregate.name && $0.argumentTypes.count == aggregate.argumentTypes.count })
            || (GeneratedSpec.functions.contains { $0.name == aggregate.name && $0.kind != "aggregate" }
                && !GeneratedSpec.functions.contains { $0.name == aggregate.name && $0.kind == "aggregate" }) {
            throw JedError("42723", "function \(aggregate.name) already exists with the same argument types")
        }
        hosts.aggregates.append(aggregate)
    }
    public mutating func registerGinOpclass(type: String, _ opclass: HostGinOpclass) throws {
        try hosts.registerGin(type.lowercased(), opclass)
    }

    public mutating func registerGistOpclass(type: String, _ opclass: HostGistOpclass) throws {
        try registerGist(type: type, opclass, named: false)
    }
    public mutating func registerNamedGistOpclass(type: String, _ opclass: HostGistOpclass) throws {
        try registerGist(type: type, opclass, named: true)
    }
    private mutating func registerGist(type: String, _ input: HostGistOpclass, named: Bool) throws {
        guard let reference = hosts.type(named: type.lowercased()) else { throw JedError("42704", "unknown GiST type") }
        var opclass = input
        let operators = hosts.operators
        func validate(_ id: Int, result: ScalarType) throws {
            let function = functions[id]
            guard function.componentID == reference.componentID else {
                throw JedError("42501", "GiST function must belong to the indexed type's component")
            }
            guard function.volatility == .immutable, function.typedKernel?.strict != false,
                  function.generic == nil, function.resultType == .scalar(result) else {
                throw JedError("22023", "invalid GiST support function")
            }
        }
        var seen: [Int: Set<Int>] = [:]
        for i in opclass.predicateBounds.indices {
            let entry = opclass.predicateBounds[i]
            let arguments = entry.arguments.compactMap { hosts.resolveSlot($0)?.type }
            guard arguments.count == entry.arguments.count,
                  let id = functions.firstIndex(where: { $0.name.description == entry.name && $0.argumentTypes == arguments }) else {
                throw JedError("42883", "GiST predicate function does not exist")
            }
            try validate(id, result: .boolean)
            guard !entry.indexedArguments.isEmpty else { throw JedError("22023", "missing GiST predicate position") }
            for position in entry.indexedArguments {
                guard arguments.indices.contains(position), arguments[position] == .host(reference),
                      seen[id, default: []].insert(position).inserted else { throw JedError("22023", "invalid GiST predicate position") }
            }
            opclass.predicateBounds[i].function = UInt64(id)
        }
        for i in opclass.ordering.indices {
            let entry = opclass.ordering[i]
            guard let right = hosts.resolveSlot(entry.right),
                  let op = operators.first(where: { $0.symbol == entry.symbol && $0.left.type == .host(reference) && $0.right.type == right.type }) else {
                throw JedError("42883", "GiST ordering operator does not exist")
            }
            try validate(Int(op.function), result: .f64)
            guard !opclass.ordering.prefix(i).contains(where: { $0.symbol == entry.symbol && $0.function == op.function }) else {
                throw JedError("22023", "duplicate GiST ordering operator")
            }
            opclass.ordering[i].function = op.function
        }
        try hosts.registerGist(type.lowercased(), opclass, named: named) { symbol, left, right in
            operators.contains { $0.symbol == symbol && $0.left.type == left.type && $0.right.type == right.type }
        }
    }
    public func build() -> Environment { Environment(self) }
}

extension EnvironmentBuilder {
    public mutating func registerKernel(_ kernel: HostScalarKernel) throws {
        guard kernel.cost >= 0, !kernel.name.isEmpty else { throw JedError("22023", "invalid host kernel") }
        guard hosts.scalarKernels[kernel.name] == nil && GeneratedSpec.kernels[kernel.name] == nil else {
            throw JedError("42723", "kernel already registered")
        }
        hosts.scalarKernels[kernel.name] = kernel
    }
}

extension HostFunction {
    init(name: SQLText, arguments: [SQLType], result: SQLType, declared: [SQLText], kernel: HostScalarKernel) {
        self.init(name: name, arguments: [], result: .bytea, cost: kernel.cost,
                  volatility: kernel.volatility, crossCore: true,
                  componentID: SQLText(validatedUTF8: Array(kernel.name.utf8)), semanticVersion: kernel.version)
        self.argumentTypes = arguments; self.resultType = result
        self.declaredArguments = declared; self.typedKernel = kernel
    }

    func evaluateTyped(_ values: [SQLValue], types: [SQLType], output: SQLType? = nil) throws -> SQLValue {
        guard let typedKernel, types.count == values.count,
              values.count == argumentTypes.count || generic?.variadic == true else {
            throw JedError("22000", "invalid host function invocation")
        }
        if typedKernel.strict && values.contains(where: \.isNull) { return .null }
        return try Self.check(typedKernel.evaluate(types, values), type: output ?? resultType)
    }
}

extension EnvironmentBuilder {
    mutating func useSignatureTypes(_ types: TypeNamespace) { hosts.signatureTypes = types }
}

extension EnvironmentBuilder {
    public mutating func registerWindowKernel(name: String, kernel: HostWindowKernel) throws {
        guard !name.isEmpty, kernel.cost >= 0 else { throw JedError("22023", "invalid window kernel") }
        guard hosts.windowKernels[name] == nil, hosts.scalarKernels[name] == nil, GeneratedSpec.kernels[name] == nil else {
            throw JedError("42723", "kernel name is already in use")
        }
        hosts.windowKernels[name] = kernel
    }

    public mutating func registerWindowFunction(name: String, kernel: HostWindowKernel, labels: [String?] = [],
                                                defaults: [String?] = []) throws {
        let name = try SQLText(name)
        guard kernel.cost >= 0, !name.utf8.isEmpty else { throw JedError("22023", "invalid window declaration") }
        guard labels.isEmpty || labels.count == kernel.arguments.count,
              defaults.isEmpty || defaults.count == kernel.arguments.count else { throw JedError("42P13", "bad window parameters") }
        guard !functions.contains(where: { $0.name == name }),
              hosts.windowFunctions[name]?.contains(where: { $0.kernel.arguments == kernel.arguments }) != true else {
            throw JedError("42723", "function name and arguments are already in use")
        }
        let registered = HostWindowFunction(name: name, kernel: kernel, labels: try labels.map { try $0.map { try SQLText($0) } },
                                            defaults: try defaults.map { try $0.map { try SQLText($0) } })
        hosts.windowFunctions[name, default: []].append(registered)
    }
}

extension EnvironmentBuilder {
    public mutating func registerSetKernel(name: String, kernel: HostSetKernel) throws {
        guard !name.isEmpty, kernel.rows > 0, kernel.cost >= 0, kernel.prepareCost >= 0 else {
            throw JedError("22023", "invalid set kernel")
        }
        guard hosts.setKernels[name] == nil, hosts.windowKernels[name] == nil,
              hosts.scalarKernels[name] == nil, GeneratedSpec.kernels[name] == nil else {
            throw JedError("42723", "kernel name is already in use")
        }
        hosts.setKernels[name] = kernel
    }
    public mutating func registerSetFunction(name: String, kernel: HostSetKernel, labels: [String?] = [],
                                            defaults: [String?] = []) throws {
        let name = try SQLText(name)
        guard kernel.cost >= 0, kernel.rows > 0, kernel.prepareCost >= 0, !name.utf8.isEmpty else {
            throw JedError("22023", "invalid set function")
        }
        guard labels.isEmpty || labels.count == kernel.arguments.count,
              defaults.isEmpty || defaults.count == kernel.arguments.count else { throw JedError("42P13", "bad set parameters") }
        guard !functions.contains(where: { $0.name == name }), hosts.windowFunctions[name] == nil,
              hosts.setFunctions[name]?.contains(where: { $0.kernel.arguments == kernel.arguments }) != true else {
            throw JedError("42723", "function name and arguments are already in use")
        }
        let registered = HostSetFunction(kernel: kernel, labels: try labels.map { try $0.map { try SQLText($0) } },
                                        defaults: try defaults.map { try $0.map { try SQLText($0) } })
        hosts.setFunctions[name, default: []].append(registered)
    }
}

extension HostFunction {
    public init(name: String, signature: HostSignature, componentID: String, semanticVersion: UInt32 = 0,
                cost: Int64 = 1, volatility: Volatility = .immutable, strict: Bool = true,
                evaluate: @escaping HostScalarKernel.Evaluate) {
        self.init(name: name, argumentTypes: signature.arguments.map { HostSignature.dynamic($0) ? "text" : $0 },
                  resultType: HostSignature.dynamic(signature.result) ? "text" : signature.result,
                  cost: cost, volatility: volatility, crossCore: true, componentID: componentID, semanticVersion: semanticVersion)
        self.generic = signature
        self.declaredArguments = signature.arguments.map { SQLText(validatedUTF8: Array($0.utf8)) }
        self.typedKernel = HostScalarKernel(name: componentID, arguments: [], result: signature.result,
                                           volatility: volatility, cost: cost, strict: strict, evaluate: evaluate)
    }
}
