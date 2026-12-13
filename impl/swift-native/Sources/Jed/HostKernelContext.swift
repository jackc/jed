/// The execution services exposed to a scalar callback. A callback may not
/// retain services beyond the call or read session state above its volatility.
public final class HostKernelContext {
    public typealias Kernel = @Sendable (HostKernelContext, [SQLValue]) throws -> SQLValue
    public typealias Prepare = @Sendable (HostKernelContext) throws -> Kernel
    public let argumentTypes: [SQLType]
    public let resultType: SQLType
    public let variadic: Bool
    private var context: ExpressionContext?
    private let volatility: HostFunction.Volatility
    fileprivate var constants: [Int: SQLValue]?
    fileprivate init(_ context: ExpressionContext, _ function: ResolvedFunction, volatility: HostFunction.Volatility) {
        self.context = context; self.volatility = volatility
        argumentTypes = function.arguments.map { $0.type?.type ?? .scalar(.text) }
        resultType = function.resultType.type; variadic = function.variadicArray
    }
    fileprivate func end() { context = nil; constants = nil }
    private func current(session: Bool = false, execution: Bool = false) throws -> ExpressionContext {
        guard let context else { throw JedError("55000", "host function call has ended") }
        if execution && constants != nil { throw JedError("0A000", "service is unavailable to a prepare hook") }
        if session && volatility == .immutable { throw JedError("38004", "immutable function cannot read session state") }
        return context
    }
    public func constantArgument(_ index: Int) -> SQLValue? { constants?[index] }
    public func charge(_ units: Int64) throws {
        guard units >= 0 else { throw JedError("22023", "negative host charge") }
        let meter = try current().meter
        meter.charge(units); try meter.checkpoint()
    }
    public func checkCancel() throws { try current().meter.poll() }
    public func reserveScalar(_ bytes: Int64) throws {
        guard bytes >= 0 else { throw JedError("22023", "negative reservation") }
        try current(execution: true).meter.reserveScalar(bytes)
    }
    public func timeZoneOffset(at micros: Int64) throws -> Int32 {
        let context = try current(session: true)
        try Temporal.chargeZone(context.meter)
        return context.scalar.timezone.offset(at: micros).seconds
    }
    public func transactionTime() throws -> Int64 {
        let scalar = try current(session: true, execution: true).scalar
        if let micros = scalar.statementMicros { return micros }
        guard let clock = scalar.statementClock else { throw JedError("55000", "no statement clock") }
        return try clock()
    }
    public func randomBytes(count: Int) throws -> [UInt8] {
        _ = try current(execution: true)
        guard volatility == .volatile else { throw JedError("38004", "random source requires a volatile function") }
        guard count >= 0 else { throw JedError("22023", "negative byte count") }
        guard let source = HostScope.environment?.randomSource else { throw JedError("55000", "missing random source") }
        let bytes = try source.bytes(count: count)
        guard bytes.count == count else { throw JedError("22000", "wrong random byte count") }
        return bytes
    }
}

extension HostFunction {
    public init(name: String, signature: HostSignature, componentID: String, semanticVersion: UInt32 = 0,
                cost: Int64 = 1, volatility: Volatility = .immutable, strict: Bool = true, sizeCost: Int64 = 0,
                invoke: @escaping HostKernelContext.Kernel) {
        self.init(name: name, signature: signature, componentID: componentID, semanticVersion: semanticVersion,
                  cost: cost, volatility: volatility, strict: strict,
                  evaluate: { _, _ in throw JedError("55000", "function requires an execution context") })
        self.sizeCost = sizeCost
        self.contextKernel = invoke
    }

    public func preparing(_ prepare: @escaping HostKernelContext.Prepare) -> Self {
        var copy = self; copy.prepareKernel = prepare; return copy
    }

    func invoke(_ function: ResolvedFunction, values: [SQLValue], context: ExpressionContext) throws -> SQLValue {
        let call = HostKernelContext(context, function, volatility: volatility)
        defer { call.end() }
        if sizeCost != 0 {
            let bytes = values.reduce(Int64(0)) { saturatingAdd($0, MemorySizes.payload($1)) }
            let (units, overflow) = bytes.multipliedReportingOverflow(by: sizeCost)
            try call.charge(overflow ? .max : units)
        }
        var kernel = contextKernel
        if let prepare = prepareKernel, let owner = function.hostCallIdentity {
            let key = ObjectIdentifier(owner)
            if let saved = context.patterns.hostPrepared[key] { kernel = saved.1 }
            else {
                call.constants = [:]
                for (i, arg) in function.arguments.enumerated() {
                    if case .constant(let value) = arg.node { call.constants?[i] = value }
                }
                let prepared = try prepare(call)
                call.constants = nil
                context.patterns.hostPrepared[key] = (owner, prepared)
                kernel = prepared
            }
        }
        if let kernel { return try Self.check(kernel(call, values), type: call.resultType) }
        return try evaluateTyped(values, types: call.argumentTypes, output: call.resultType)
    }
}
