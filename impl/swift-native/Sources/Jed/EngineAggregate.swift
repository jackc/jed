/// A signature aliases the engine accumulator. Keep the declared slots for
/// overload resolution and lower class arguments to the kernel's carriers
/// only once the call is bound. Polymorphic arguments retain their type.
internal struct EngineAggregate: Sendable {
    let name: String
    let arguments: [String]
    let fact: KernelSpecFact

    init(name: String, arguments: [String], kernel: String, hosts: HostRegistry) throws {
        guard let fact = GeneratedSpec.kernels[kernel] else { throw JedError("42883", "unknown aggregate kernel") }
        guard fact.offered else { throw JedError("0A000", "kernel is not offered to registrations") }
        guard fact.cost == "aggregate_accumulate", fact.arguments.count == arguments.count else {
            throw JedError("22023", "invalid aggregate kernel signature")
        }
        for (slot, type) in zip(fact.arguments, arguments) {
            if DefinitionDDL.pseudo.contains(type) {
                guard slot.polymorphic == type else { throw JedError("22023", "invalid polymorphic slot") }
            } else {
                guard let actual = hosts.resolveSlot(type), slot.polymorphic != nil || slot.admits(actual.type) else {
                    throw JedError("22023", "invalid aggregate argument")
                }
            }
        }
        self.name = name; self.arguments = arguments; self.fact = fact
    }

    func match(_ input: [TypeDescriptor]) -> [TypeDescriptor]? {
        guard arguments.count == input.count else { return nil }
        var result = input
        for (index, slot) in fact.arguments.enumerated() {
            let type = input[index].type
            guard arguments[index] == slot.polymorphic || type.name == arguments[index] else { return nil }
            if slot.polymorphic == nil, case .host(let reference) = type, let carrier = reference.layoutClass.carrier {
                result[index] = TypeDescriptor(.scalar(carrier))
            }
        }
        return result
    }
}

extension HostFunction {
    func evaluateSupport(_ values: [SQLValue], in context: ExpressionContext) throws -> SQLValue {
        if let boundKernel {
            return try boundKernel.evaluate(values, context: context, environment: context.functions, constant: false)
        }
        try context.meter.poll()
        return try evaluate(values)
    }
}
