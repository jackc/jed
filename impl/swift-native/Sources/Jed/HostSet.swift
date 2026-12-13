/// The owner calls close on exhaustion, failure, cancellation and early LIMIT.
public final class HostSetStream {
    private var pull: (() throws -> [SQLValue]?)?
    private var cleanup: (() -> Void)?
    public init(next: @escaping () throws -> [SQLValue]?, close: @escaping () -> Void = {}) {
        pull = next; cleanup = close
    }
    public func next() throws -> [SQLValue]? {
        guard let pull else { return nil }
        do {
            guard let row = try pull() else { close(); return nil }
            return row
        } catch { close(); throw error }
    }
    public func close() {
        pull = nil
        let finish = cleanup
        cleanup = nil
        finish?()
    }
    deinit { close() }
}

public struct HostSetKernel: Sendable {
    public enum Output: Sendable {
        case scalar(String)
        case table([(String, String)])
        case record
    }
    public typealias Open = @Sendable ([SQLValue], [TypeField]) throws -> HostSetStream?
    public let arguments: [String]
    public let output: Output
    public let strict: Bool
    public let cost: Int64
    public let rows: Int64
    public let prepareCost: Int64
    public let open: Open
    public init(arguments: [String], output: Output, strict: Bool = true, cost: Int64 = 1,
                rows: Int64 = 1_000, prepareCost: Int64 = 0, open: @escaping Open) {
        self.arguments = arguments; self.output = output; self.strict = strict; self.cost = cost
        self.rows = rows; self.prepareCost = prepareCost; self.open = open
    }
    func matches(_ entry: CatalogDefinition) -> Bool {
        guard entry.arguments.map(\.description) == arguments else { return false }
        switch output {
        case .scalar(let type): return entry.returns == 1 && entry.result?.description == type
        case .record: return entry.returns == 1 && entry.result?.description == "record"
        case .table(let fields):
            return entry.returns == 2 && fields.count == entry.columns.count
                && zip(fields, entry.columns).allSatisfy { $0.0 == $1.0.description && $0.1 == $1.1.description }
        }
    }
}

internal struct HostSetFunction: Sendable {
    let kernel: HostSetKernel
    let labels: [SQLText?]
    let defaults: [SQLText?]

    func plan(_ input: SQLFrom, call: SQLCall, resolver: ExpressionResolver) throws -> TableFunctionPlan {
        guard let hosts = HostScope.registry else { throw JedError("42883", "missing set function") }
        let arguments = try kernel.arguments.map { slot -> SQLType in
            if slot == "anyelement" { return .scalar(.text) }
            guard let type = hosts.resolveSlot(slot) else { throw JedError("42704", "set argument type unavailable") }
            return type.type
        }
        let signature = HostFunctionSignature(id: 0, name: call.name, arguments: arguments, result: .scalar(.text),
            declared: try kernel.arguments.map { try SQLText($0) }, parameterNames: labels, defaults: defaults)
        let resolved = try FunctionResolver.resolve(call, hosts: [signature], resolve: resolver.callArguments(call))
        let qualifier = input.alias ?? call.name
        func descriptor(_ name: String) throws -> TypeDescriptor {
            if name == "anyelement", let index = kernel.arguments.firstIndex(of: name),
               let type = resolved.arguments[index].type { return type }
            guard let type = hosts.resolveSlot(name) else { throw JedError("42704", "set result type unavailable") }
            return type
        }
        let fields: [TypeField]
        switch kernel.output {
        case .scalar(let name):
            guard input.columnDefinitions.isEmpty else { throw JedError("42601", "column definition list requires record") }
            fields = [TypeField(name: qualifier, descriptor: try descriptor(name))]
        case .table(let columns):
            guard input.columnDefinitions.isEmpty else { throw JedError("42601", "column definition list requires record") }
            fields = try columns.map { TypeField(name: try SQLText($0.0), descriptor: try descriptor($0.1)) }
        case .record:
            guard !input.columnDefinitions.isEmpty else { throw JedError("42601", "column definition list required") }
            var seen = Set<SQLText>()
            fields = try input.columnDefinitions.map {
                guard seen.insert($0.name).inserted else { throw JedError("42701", "duplicate output column") }
                return TypeField(name: $0.name, descriptor: try TypeRules.resolve($0.type, composites: resolver.composites))
            }
        }
        let columns = fields.enumerated().map {
            ExpressionColumn(name: $0.element.name, qualifier: qualifier, type: $0.element.descriptor, index: $0.offset, scalarFunction: fields.count == 1)
        }
        let result = fields.count == 1 ? fields[0].descriptor : TypeDescriptor(.record(fields))
        let metadata = FunctionSpecFact(category: "host", name: call.name.description, kind: "set_returning",
            metadata: ["cost": .integer(kernel.cost), "rows": .integer(kernel.rows)])
        let function = ResolvedFunction(metadata: metadata, arguments: resolved.arguments, resultType: result,
            evaluationOrder: resolved.evaluationOrder, constantArguments: resolved.constantArguments)
        let plan = TableFunctionPlan(function: function, columns: columns, recordFields: fields)
        ViewRoutineUsage.current?.selected(11, call.name.description, kernel.arguments)
        plan.hostSet = kernel
        try resolver.checkFunction?(call.name)
        return plan
    }
}

internal extension TableFunctionPlan {
    func openSet(context: ExpressionContext) throws -> HostSetStream {
        guard let hostSet, let fields = recordFields else { throw JedError("XX000", "no host set function") }
        let meter = context.meter, domains = recordDomains
        try meter.poll()
        var arguments = Array(repeating: SQLValue.null, count: function.arguments.count)
        for index in function.evaluationOrder { arguments[index] = try context.evaluate(function.arguments[index]) }
        if hostSet.strict && arguments.contains(where: \.isNull) { return HostSetStream { nil } }
        meter.charge(hostSet.prepareCost); try meter.guardCost()
        guard let source = try hostSet.open(arguments, fields) else { return HostSetStream { nil } }
        return HostSetStream(next: {
            try meter.poll()
            guard let row = try source.next() else { return nil }
            try meter.step(); meter.charge(1); meter.charge(hostSet.cost); try meter.guardCost()
            guard row.count == fields.count else { throw JedError("22000", "host function returned the wrong row width") }
            return try row.indices.map { i in
                let value = try HostFunction.check(row[i], type: fields[i].descriptor.type)
                try domains[i]?.apply(value, context: context)
                return value
            }
        }, close: { source.close() })
    }
}
