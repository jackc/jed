/// SQL definitions are catalog objects even if a kernel has become
/// unavailable. Their spelling-based signatures never contribute entries to
/// the type directory. Keep the validated body for unrelated catalog writes.
internal struct CatalogDefinition: Sendable {
    let group: UInt8
    let key: SQLText
    let body: [UInt8]
    let name: SQLText
    let arguments: [SQLText]
    let result: SQLText?
    let implementation: SQLText
    let version: UInt32
    let returns: UInt8
    let parameterNames: [SQLText?]
    let defaults: [SQLText?]

    init(group: UInt8, key: SQLText, body: [UInt8]) throws {
        var reader = ByteReader(body)
        let invalid = JedError.corruption("invalid SQL definition entry")
        func field(optional: Bool = false) throws -> SQLText {
            let value = try reader.text(Int(reader.u16()))
            guard optional || !value.utf8.isEmpty else { throw invalid }
            return value
        }
        let name = try field()
        var arguments: [SQLText] = [], names: [SQLText?] = [], defaults: [SQLText?] = []
        var returns: UInt8 = 0, version: UInt32 = 0, result: SQLText?
        let implementation: SQLText
        switch group {
        case 11:
            for _ in 0..<Int(try reader.u16()) {
                let flags = try reader.u8()
                guard flags & ~7 == 0 else { throw invalid }
                names.append(flags & 2 == 0 ? nil : try field())
                arguments.append(try field())
                defaults.append(flags & 4 == 0 ? nil : try field())
            }
            let type = try field(optional: true)
            returns = try reader.u8()
            guard returns <= 3, type.utf8.isEmpty == (returns == 2) else { throw invalid }
            if returns == 2 {
                let count = Int(try reader.u16())
                guard count > 0 else { throw invalid }
                for _ in 0..<count { _ = try field(); _ = try field() }
            } else { result = type }
            implementation = try field(); version = try reader.u32()
        case 12:
            arguments = [try field(optional: true), try field()]
            implementation = try field()
            _ = try field(optional: true); _ = try field(optional: true)
            guard try reader.u8() <= 2 else { throw invalid }
        case 13:
            for _ in 0..<Int(try reader.u16()) { arguments.append(try field()) }
            let transition = try field(optional: true), state = try field(optional: true), final = try field(optional: true)
            let flags = try reader.u8()
            if flags & 128 != 0 {
                guard flags == 128, transition.utf8.isEmpty, state.utf8.isEmpty, final.utf8.isEmpty else { throw invalid }
                implementation = try field()
            } else {
                guard !transition.utf8.isEmpty, !state.utf8.isEmpty,
                      flags & 4 == 0 || flags & 2 != 0, flags & 32 == 0 || flags & 16 != 0,
                      flags & 18 != 18 else { throw invalid }
                implementation = transition
                if flags & 1 != 0 { _ = try reader.text(Int(reader.u32())) }
                if flags & 2 != 0 {
                    _ = try field(); _ = try field(); _ = try field(); _ = try field(optional: true)
                }
                if flags & 4 != 0 { _ = try reader.text(Int(reader.u32())) }
                if flags & 8 != 0 { _ = try field() }
                if flags & 16 != 0 {
                    let direct = Int(try reader.u16())
                    guard direct < arguments.count else { throw invalid }
                    if flags & 32 != 0 {
                        guard arguments.prefix(direct).suffix(arguments.count - direct)
                            .elementsEqual(arguments.dropFirst(direct)) else { throw invalid }
                    }
                }
            }
        case 14:
            arguments = [try field()]
            implementation = try field()
            guard try reader.u8() <= 2 else { throw invalid }
        default: throw invalid
        }
        var expected = name.utf8
        if group == 14 { expected.append(44); expected += arguments[0].utf8 }
        else {
            expected.append(40)
            for (i, argument) in arguments.enumerated() {
                if i > 0 { expected.append(44) }
                expected += argument.utf8
            }
            expected.append(41)
        }
        guard reader.remaining == 0, key.utf8 == expected else { throw invalid }
        self.group = group; self.name = name; self.key = key; self.body = body
        self.arguments = arguments; self.result = result; self.implementation = implementation
        self.version = version; self.returns = returns
        self.parameterNames = names; self.defaults = defaults
    }
}

extension Environment {
    /// Bind concrete SQL scalar definitions in a private copy of the embedding
    /// environment. A missing kernel or unresolved type leaves its definition
    /// in the catalog for round trips. Only a bound signature may supply the
    /// implementation of a stored operator.
    func binding(_ image: CatalogImage) -> Environment {
        guard !image.definitions.isEmpty else { return self }
        var builder = toBuilder()
        var signatures = Set<SQLText>()
        for definition in image.definitions where definition.group == 11 && definition.returns == 0 {
            guard let result = definition.result, definition.version == 0 else { continue }
            var function = HostFunction(name: definition.name.description,
                argumentTypes: definition.arguments.map(\.description), resultType: result.description,
                engineKernel: definition.implementation.description, componentID: definition.implementation.description,
                semanticVersion: definition.version)
            function.sqlDefinition = definition
            do {
                try builder.register(function)
                signatures.insert(definition.key)
            } catch {
                // Unavailable definitions affect their own uses only.
                continue
            }
        }
        for definition in image.definitions where definition.group == 12 {
            let arguments = definition.arguments.filter { !$0.utf8.isEmpty }
            let key = definition.implementation.description + "(" + arguments.map(\.description).joined(separator: ",") + ")"
            guard signatures.contains(SQLText(validatedUTF8: Array(key.utf8))) else { continue }
            do {
                if arguments.count == 1 {
                    try builder.registerPrefixOperator(symbol: definition.name.description,
                        function: definition.implementation.description, operand: arguments[0].description)
                } else {
                    try builder.registerOperator(symbol: definition.name.description,
                        function: definition.implementation.description, left: arguments[0].description, right: arguments[1].description)
                }
            } catch {
                continue
            }
        }
        return builder.build()
    }
}
