/// SQL registration slots that bind an argument's type at the call site.
public struct HostSignature: Sendable {
    public let arguments: [String]
    public let result: String
    public let variadic: Bool
    public init(_ arguments: [String], result: String, variadic: Bool = false) {
        self.arguments = arguments; self.result = result; self.variadic = variadic
    }
    static func dynamic(_ slot: String) -> Bool {
        slot.hasPrefix("family:") || DefinitionDDL.pseudo.contains(slot) || ["same_as_input", "promoted"].contains(slot)
    }
    static func stored(_ name: String, _ type: SQLType) -> CatalogSignatureSlot {
        if dynamic(name) || name.hasSuffix("[]") || name.hasSuffix("range") {
            return .spelling(SQLText(validatedUTF8: Array(name.utf8)))
        }
        return CatalogSignatureSlot(type)
    }
}

extension FunctionResolver {
    /// Match a generic host call against its declaration. Exact concrete
    /// overloads keep priority over a polymorphic match.
    static func generic(_ call: SQLCall, hosts: [HostFunctionSignature],
                        resolve: Resolve) throws -> ResolvedFunction? {
        let overloads = hosts.filter { $0.name == call.name }
        guard overloads.contains(where: { $0.generic != nil }) else { return nil }
        let syntax = call.arguments.map(\.value)
        let original = try syntax.map { try resolve($0, nil) }
        if call.arguments.last?.variadic != true,
           overloads.contains(where: { host in
               host.generic == nil && host.arguments.count == original.count &&
               zip(host.arguments, original).allSatisfy { $0 == $1.type?.type }
           }) { return nil }
        let unbound = JedError("42804", "could not determine polymorphic type")
        for host in overloads {
            guard let signature = host.generic, !call.arguments.contains(where: { $0.name != nil }) else { continue }
            let spread = signature.variadic && call.arguments.last?.variadic != true
            guard spread ? syntax.count >= signature.arguments.count : syntax.count == signature.arguments.count,
                  signature.variadic || call.arguments.last?.variadic != true else { continue }
            let last = signature.arguments.count - 1
            if spread && overloads.contains(where: { $0.generic == nil && $0.arguments.count == original.count }) { continue }
            var slots = signature.arguments
            if spread {
                let tail = slots.removeLast()
                let element: String
                switch tail {
                case "anyarray": element = "anyelement"
                case "anycompatiblearray": element = "anycompatible"
                case "any": element = "any"
                default: element = String(tail.dropLast(2))
                }
                slots += Array(repeating: element, count: syntax.count - last)
            }
            var element: SQLType?, common: SQLType?, family: SQLType?, valid = true
            for (index, slot) in slots.enumerated() {
                guard let type = original[index].type?.type, !HostCoercion.isLiteral(syntax[index]) else { continue }
                var actual = type
                switch slot {
                case "anyarray", "anycompatiblearray":
                    guard case .array(let inner) = type else { valid = false; continue }
                    actual = inner
                case "anyrange":
                    guard case .range(let inner) = type else { valid = false; continue }
                    actual = inner
                case "anyenum":
                    guard case .enumType = type else { valid = false; continue }
                case "family:integer":
                    guard case .scalar(let scalar) = type, scalar.integerWidth != nil else { valid = false; continue }
                    family = try TypeRules.common(family, type); continue
                case "anyelement", "anycompatible": break
                default: continue
                }
                if slot.hasPrefix("anycompatible") {
                    do { common = try TypeRules.common(common, actual) }
                    catch {
                        if let old = common, HostScope.registry?.implicitCast(from: old, to: actual) != nil { common = actual }
                        else if let old = common, HostScope.registry?.implicitCast(from: actual, to: old) != nil { continue }
                        else { valid = false }
                    }
                } else if let bound = element, bound != actual { valid = false }
                else { element = actual }
            }
            guard valid else { continue }
            func binding(_ slot: String, actual: SQLType?) throws -> SQLType {
                switch slot {
                case "anyelement", "anyenum":
                    guard let element else { throw unbound }; return element
                case "anyarray":
                    guard let element else { throw unbound }; return .array(element)
                case "anyrange":
                    guard let element else { throw unbound }; return .range(element)
                case "anycompatible": return common ?? .scalar(.text)
                case "anycompatiblearray": return .array(common ?? .scalar(.text))
                case "any": return actual ?? .scalar(.text)
                case "same_as_input": guard let actual else { throw unbound }; return actual
                case "promoted": guard let family else { throw unbound }; return family
                case "family:integer": return actual ?? family ?? .scalar(.i64)
                default:
                    guard let descriptor = HostScope.registry?.resolveSlot(slot) else {
                        throw JedError("42704", "host function type unavailable: \(slot)")
                    }
                    return descriptor.type
                }
            }
            var values: [ResolvedExpression] = []
            for (index, slot) in slots.enumerated() {
                let value = original[index], type = value.type?.type
                if slot == "family:integer" && bareString(syntax[index]) { valid = false; break }
                if slot == "any", type == nil, bareParameter(syntax[index]) {
                    throw JedError("42P18", "could not determine data type of parameter")
                }
                if slot == "any", signature.variadic, !spread, index == last {
                    guard case .array = type else { throw JedError("42804", "VARIADIC argument must be an array") }
                }
                let target = try binding(slot, actual: type)
                if type == target { values.append(value); continue }
                if type == nil || bareString(syntax[index]) {
                    values.append(try resolve(syntax[index], TypeDescriptor(target))); continue
                }
                if case .array(let a) = type, case .array(let b) = target, (try? TypeRules.common(a, b)) == b {
                    let output = TypeDescriptor(target)
                    values.append(ResolvedExpression(type: output, node: .cast(value, output, .implicitCast), position: value.position))
                    continue
                }
                if let type, !TypeRules.admitsCast(from: type, to: target, mode: .implicitCast),
                   HostScope.registry?.implicitCast(from: type, to: target) == nil { valid = false; break }
                values.append(try HostCoercion.convert(value, syntax: syntax[index], to: TypeDescriptor(target), resolve: resolve))
            }
            guard valid else { continue }
            if spread && signature.arguments[last] != "any" {
                let tail = Array(values[last...]), type = try binding(signature.arguments[last], actual: nil)
                values.removeLast(tail.count)
                values.append(ResolvedExpression(type: TypeDescriptor(type), node: .array(tail, nested: false), position: syntax[last].position))
            }
            let result = try binding(signature.result, actual: values.first?.type?.type)
            let fact = FunctionSpecFact(category: "host", name: call.name.description, kind: "function", metadata: [
                "result": .text(result.name), "null": .text(host.nullBehavior), "cost": .integer(host.cost),
                "volatility": .text(host.volatility)])
            return ResolvedFunction(metadata: fact, arguments: values, resultType: TypeDescriptor(result),
                evaluationOrder: Array(values.indices), constantArguments: values.map(isConstant),
                hostID: host.id, hostCallIdentity: HostCallIdentity(),
                variadicArray: call.arguments.last?.variadic == true)
        }
        return nil
    }
}
