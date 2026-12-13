/// Host implementations that SQL can name in a CREATE FUNCTION declaration.
/// Shape checks run both at definition time and when binding a reopened catalog.
public struct HostScalarKernel: Sendable {
    public typealias Evaluate = @Sendable ([SQLType], [SQLValue]) throws -> SQLValue
    public enum Slot: Sendable {
        case type(String)
        case integer
        case anyElement
        case enumeration([String])
        case composite([(String, String)])
        case domain(String)

        func accepts(_ type: SQLType, spelling: SQLText, in namespace: TypeNamespace) -> Bool {
            switch self {
            case .type(let name): return type.name == name
            case .integer:
                if case .scalar(let scalar) = type { return scalar.integerWidth != nil }
            case .anyElement: return true
            case .enumeration(let labels):
                if case .enumType(let enumeration) = type { return labels == enumeration.labels.map(\.label.description) }
            case .composite(let fields):
                if let columns = TypeRules.fields(type) {
                    return columns.count == fields.count && zip(columns, fields).allSatisfy {
                        $0.name.description == $1.0 && $0.descriptor.type.name == $1.1
                    }
                }
            case .domain(let name): return namespace.domains[spelling]?.erased.type.name == name
            }
            return false
        }
    }

    public let name: String
    public let version: UInt32
    public let arguments: [Slot]
    public let result: String
    public let volatility: HostFunction.Volatility
    public let cost: Int64
    public let strict: Bool
    public let leakproof: Bool
    public let evaluate: Evaluate
    public var keepsInputs = false

    public init(name: String, version: UInt32 = 0, arguments: [Slot], result: String,
                volatility: HostFunction.Volatility = .immutable, cost: Int64 = 1, strict: Bool = true,
                leakproof: Bool = false, evaluate: @escaping Evaluate) {
        self.name = name; self.version = version; self.arguments = arguments; self.result = result
        self.volatility = volatility; self.cost = cost; self.strict = strict; self.leakproof = leakproof
        self.evaluate = evaluate
    }

    func bind(name: SQLText, slots: [SQLText], output: SQLText, types: TypeNamespace) throws -> HostFunction {
        let invalid = JedError("22023", "signature does not match host kernel")
        guard arguments.count == slots.count, result == output.description || result == "anyelement" && output == slots.first else { throw invalid }
        if slots.contains(where: { DefinitionDDL.pseudo.contains($0.description) }) {
            for (slot, spelling) in zip(arguments, slots) {
                switch slot {
                case .anyElement where spelling.description == "anyelement": break
                case .type(let name) where name == spelling.description: break
                default: throw invalid
                }
            }
            return HostFunction(name: name.description, signature: HostSignature(slots.map(\.description), result: output.description),
                componentID: self.name, semanticVersion: version, cost: cost, volatility: volatility, strict: strict, evaluate: evaluate)
        }
        let parameters = try zip(arguments, slots).map { rule, spelling -> SQLType in
            if DefinitionDDL.pseudo.contains(spelling.description) {
                guard case .anyElement = rule, spelling.description == "anyelement" else { throw invalid }
                return .scalar(.text)
            }
            let type = try DefinitionDDL.descriptor(spelling, types).type
            guard rule.accepts(type, spelling: spelling, in: types) else { throw invalid }
            return type
        }
        let result = try DefinitionDDL.descriptor(output, types).type
        return HostFunction(name: name, arguments: parameters, result: result, declared: slots, kernel: self)
    }
}
