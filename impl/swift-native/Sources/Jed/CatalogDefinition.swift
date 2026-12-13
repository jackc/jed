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
    private(set) var variadic = false
    private(set) var columns: [(SQLText, SQLText)] = []
    private(set) var attributes: [String: SQLText] = [:]
    private(set) var flags: UInt8 = 0
    private(set) var directCount: Int?

    var typeSpellings: [SQLText] {
        var slots = arguments.filter { !$0.utf8.isEmpty }
        if group == 14 { slots.append(name) } // source of a cast
        if let result { slots.append(result) }
        slots += columns.map(\.1)
        if let state = attributes["stype"] { slots.append(state) }
        if let movingState = attributes["mstype"] { slots.append(movingState) }
        return slots
    }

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
                if flags & 1 != 0 { variadic = true }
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
                for _ in 0..<count { columns.append((try field(), try field())) }
            } else { result = type }
            implementation = try field(); version = try reader.u32()
        case 12:
            arguments = [try field(optional: true), try field()]
            implementation = try field()
            for key in ["commutator", "negator"] {
                let value = try field(optional: true)
                if !value.utf8.isEmpty { attributes[key] = value }
            }
            flags = try reader.u8()
            guard flags <= 2 else { throw invalid }
        case 13:
            for _ in 0..<Int(try reader.u16()) { arguments.append(try field()) }
            let transition = try field(optional: true), state = try field(optional: true), final = try field(optional: true)
            let flags = try reader.u8()
            self.flags = flags
            if flags & 128 != 0 {
                guard flags == 128, transition.utf8.isEmpty, state.utf8.isEmpty, final.utf8.isEmpty else { throw invalid }
                implementation = try field()
            } else {
                guard !transition.utf8.isEmpty, !state.utf8.isEmpty,
                      flags & 4 == 0 || flags & 2 != 0, flags & 32 == 0 || flags & 16 != 0,
                      flags & 18 != 18 else { throw invalid }
                implementation = transition
                attributes["sfunc"] = transition; attributes["stype"] = state
                if !final.utf8.isEmpty { attributes["finalfunc"] = final }
                if flags & 1 != 0 { attributes["initcond"] = try reader.text(Int(reader.u32())) }
                if flags & 2 != 0 {
                    for key in ["msfunc", "minvfunc", "mstype", "mfinalfunc"] {
                        let value = try field(optional: key == "mfinalfunc")
                        if !value.utf8.isEmpty { attributes[key] = value }
                    }
                }
                if flags & 4 != 0 { attributes["minitcond"] = try reader.text(Int(reader.u32())) }
                if flags & 8 != 0 { attributes["combinefunc"] = try field() }
                if flags & 16 != 0 {
                    let direct = Int(try reader.u16())
                    guard direct < arguments.count else { throw invalid }
                    directCount = direct
                    if flags & 32 != 0 {
                        guard arguments.prefix(direct).suffix(arguments.count - direct)
                            .elementsEqual(arguments.dropFirst(direct)) else { throw invalid }
                    }
                }
            }
        case 14:
            arguments = [try field()]
            implementation = try field()
            flags = try reader.u8()
            guard flags <= 2 else { throw invalid }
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

extension CatalogDefinition {
    func scalar(_ types: TypeNamespace, hosts: HostRegistry) throws -> HostFunction {
        guard let result else { throw JedError("42P13", "missing function result") }
        if let kernel = hosts.scalarKernels[implementation.description] {
            guard kernel.version == version else { throw JedError("42883", "host kernel version does not match") }
            var function = try kernel.bind(name: name, slots: arguments, output: result, types: types)
            function.sqlDefinition = self
            return function
        }
        guard version == 0 else { throw JedError("42883", "unknown kernel version") }
        func base(_ name: SQLText) -> String { types.domains[name]?.erased.type.name ?? name.description }
        var function = HostFunction(name: name.description, argumentTypes: arguments.map(base),
            resultType: base(result), engineKernel: implementation.description, componentID: implementation.description,
            semanticVersion: version)
        function.sqlDefinition = self
        return function
    }
}

extension Environment {
    /// Bind concrete SQL scalar definitions in a private copy of the embedding
    /// environment. A missing kernel or unresolved type leaves its definition
    /// in the catalog for round trips. Only a bound signature may supply the
    /// implementation of a stored operator.
    func binding(_ image: CatalogImage, types: TypeNamespace = [:]) -> Environment {
        guard !image.definitions.isEmpty else { return self }
        var builder = toBuilder()
        let types = types.signatures(image)
        builder.useSignatureTypes(types)
        for definition in image.definitions where definition.group == 11 && definition.returns == 0 {
            do {
                try builder.register(definition.scalar(types, hosts: hosts))
            } catch {
                // Unavailable definitions affect their own uses only.
                continue
            }
        }
        for definition in image.definitions where definition.group == 11 && [1, 2].contains(definition.returns) {
            guard let kernel = hosts.setKernels[definition.implementation.description], definition.version == 0,
                  kernel.matches(definition) else { continue }
            try? builder.registerSetFunction(name: definition.name.description, kernel: kernel,
                labels: definition.parameterNames.map { $0?.description }, defaults: definition.defaults.map { $0?.description })
        }
        for definition in image.definitions where definition.group == 11 && definition.returns == 3 {
            guard let kernel = hosts.windowKernels[definition.implementation.description], definition.version == 0,
                  kernel.arguments == definition.arguments.map(\.description), kernel.result == definition.result?.description else { continue }
            try? builder.registerWindowFunction(name: definition.name.description, kernel: kernel,
                labels: definition.parameterNames.map { $0?.description }, defaults: definition.defaults.map { $0?.description })
        }
        for definition in image.definitions where definition.group == 12 {
            let arguments = definition.arguments.filter { !$0.utf8.isEmpty }
            do {
                if arguments.count == 1 {
                    try builder.registerPrefixOperator(symbol: definition.name.description,
                        function: definition.implementation.description, operand: arguments[0].description)
                } else {
                    try builder.catalogOperator(symbol: definition.name.description,
                        function: definition.implementation.description, left: arguments[0].description, right: arguments[1].description,
                        commutator: definition.attributes["commutator"]?.description,
                        negator: definition.attributes["negator"]?.description, grading: definition.flags)
                }
            } catch {
                continue
            }
        }
        for definition in image.definitions where definition.group == 13 {
            try? builder.registerSQLAggregate(definition)
        }
        for definition in image.definitions where definition.group == 14 {
            try? builder.registerCast(source: definition.name.description, target: definition.arguments[0].description,
                function: definition.implementation.description,
                context: definition.flags == 2 ? .implicit : definition.flags == 1 ? .assignment : .explicit)
        }
        return builder.build()
    }
}
