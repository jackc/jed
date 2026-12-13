/// SQL declarations mutate the same private catalog snapshot as relation DDL.
/// Every encoded entry is read by the normal file decoder before publication.
internal enum DefinitionDDL {
    static let empty = SQLText(validatedUTF8: [])
    static let pseudo: Set<String> = ["any", "anyelement", "anyarray", "anynonarray", "anyenum", "anyrange",
                                     "anycompatible", "anycompatiblearray", "anycompatiblenonarray", "anycompatiblerange", "record"]
    struct Writer {
        private var output = ByteWriter()
        mutating func byte(_ n: UInt8) { output.u8(n) }
        mutating func count(_ n: Int) throws {
            guard let length = UInt16(exactly: n) else { throw JedError("54000", "SQL definition exceeds the catalog field limit") }
            output.u16(length)
        }
        mutating func field(_ text: SQLText?, long: Bool = false) throws {
            let bytes = text?.utf8 ?? []
            if long { output.u32(UInt32(bytes.count)) } else { try count(bytes.count) }
            output.append(bytes)
        }
        mutating func version(_ n: UInt32) { output.u32(n) }
        mutating func append(_ bytes: ArraySlice<UInt8>) { output.append(bytes) }
        func entry(_ group: UInt8, name: SQLText, arguments: [SQLText]) throws -> CatalogDefinition {
            let slots = arguments.map(\.description).joined(separator: ",")
            let key = try SQLText(name.description + (group == 14 ? "," + slots : "(" + slots + ")"))
            guard key.utf8.count <= Int(UInt16.max) else { throw JedError("54000", "SQL definition signature is too long") }
            return try CatalogDefinition(group: group, key: key, body: output.bytes)
        }
    }

    static func spelling(_ syntax: SQLTypeSyntax, _ namespace: TypeNamespace, concrete: Bool = false) throws -> SQLText {
        if pseudo.contains(syntax.name.description) {
            guard !concrete else { throw JedError("0A000", "a concrete type is required") }
            return syntax.name
        }
        if namespace.rows[syntax.name] != nil {
            guard syntax.arrayDimensions == 0 else { throw JedError("0A000", "array of table row type is not supported") }
            return syntax.name
        }
        let slot = try TypeRules.resolve(syntax, composites: namespace)
        if namespace.contains(name: syntax.name) {
            return syntax.arrayDimensions == 0 ? syntax.name : try SQLText(syntax.name.description + "[]")
        }
        return try SQLText(slot.type.name)
    }

    static func descriptor(_ spelling: SQLText, _ namespace: TypeNamespace) throws -> TypeDescriptor {
        if let fields = namespace.rows[spelling] { return TypeDescriptor(.record(fields)) }
        let array = spelling.description.hasSuffix("[]")
        let base = array ? try SQLText(String(spelling.description.dropLast(2))) : spelling
        return try TypeRules.resolve(SQLTypeSyntax(name: base, arrayDimensions: array ? 1 : 0,
             span: SQLSourceSpan(byteStart: 0, byteEnd: 0, position: 0)), composites: namespace)
    }

    static func execute(_ action: SQLDefinition, source: SQLText, snapshot: inout DomainSnapshot,
                        settings: SessionSettings) throws {
        guard settings.targetDomain == DomainNames.main else { throw JedError("0A000", "SQL definitions belong in main") }
        let initial = snapshot.catalog
        var image = initial
        let types = snapshot.types.signatures(initial)
        for signature in action.signatures {
            let name = signature.name, group = action.kind.group
            let args: [SQLText]
            do { args = try (signature.parameters ?? []).map { try spelling($0.type, types) } }
            catch let error as JedError where error.code == "42704" && action.ifExists { continue }
            if action.dropping || action.rename != nil {
                try change(action, signature, args, image: &image, snapshot: snapshot, settings: settings)
                continue
            }
            let entry: CatalogDefinition
            switch action.kind {
            case .function:
                let prior = image.definitions.first { $0.group == 11 && $0.name == name && $0.arguments == args }
                if !action.replace, prior != nil { throw JedError("42723", "function already exists") }
                if AggregateQueryPlan.names.contains(name.description) || AggregatePlan.isHostAggregate(name.description) ||
                    image.definitions.contains(where: { $0.group == 13 && $0.name == name }) {
                    throw JedError("42723", "name already used by an aggregate")
                }
                entry = try function(action, signature, args, source: source, snapshot: snapshot, prior: prior, settings: settings)
                if let prior {
                    if prior.defaults != entry.defaults || prior.parameterNames != entry.parameterNames || prior.variadic != entry.variadic {
                        try requireUnused(prior, image: &image, snapshot: snapshot, settings: settings, cascade: false, altering: false)
                    }
                    image.definitions.removeAll { $0.group == group && $0.key == entry.key }
                }
            case .operator: entry = try createOperator(action, name: name, snapshot: snapshot, image: &image, settings: settings)
            case .cast: entry = try createCast(action, args: args, snapshot: snapshot, settings: settings)
            case .aggregate: entry = try aggregate(action, signature, args, snapshot: snapshot, settings: settings)
            }
            guard !image.definitions.contains(where: { $0.group == group && $0.key == entry.key }) else {
                throw JedError(group == 14 ? "42710" : "42723", "definition already exists")
            }
            image.definitions.append(entry)
        }
        image.definitions.sort { $0.group == $1.group ? $0.key < $1.key : $0.group < $1.group }
        if image.definitions.elementsEqual(initial.definitions, by: { $0.group == $1.group && $0.body == $1.body }) { return }
        try snapshot.updateCatalog(image, schemaChanged: true)
        snapshot.forgetDroppedMaterializedHalves(initial)
    }

    static func function(_ action: SQLDefinition, _ signature: SQLDefinition.Signature, _ args: [SQLText],
                         source: SQLText, snapshot: DomainSnapshot, prior: CatalogDefinition?,
                         settings: SessionSettings) throws -> CatalogDefinition {
        let parameters = signature.parameters ?? []
        let output = try action.result.map { try spelling($0, snapshot.types) }
        let attrs = action.attributes
        guard let kernel = attrs["as"] else { throw JedError("42P13", "missing kernel name") }
        if let prior {
            if (prior.returns == 3) != (action.returns == 3) { throw JedError("42809", "cannot change function kind") }
            guard prior.result == output, prior.returns == action.returns else { throw JedError("42P13", "cannot change return type") }
            for i in parameters.indices where prior.parameterNames[i] != nil && prior.parameterNames[i] != parameters[i].name
                || prior.defaults[i] != nil && parameters[i].initial == nil {
                throw JedError("42P13", "cannot change argument names or remove defaults")
            }
        }
        if let rows = attrs["rows"] {
            guard [1, 2].contains(action.returns), (Int64(rows.description) ?? 0) > 0 else { throw JedError("22023", "invalid ROWS") }
        }
        if let output, output.description != "record", pseudo.contains(output.description), !args.contains(where: { pseudo.contains($0.description) }) {
            throw JedError("42P13", "a polymorphic result requires a polymorphic input")
        }
        let set = settings.environment.hosts.setKernels[kernel.description]
        let setResult = [1, 2].contains(action.returns)
        let existingSet = settings.environment.hosts.setFunctions[signature.name] != nil ||
            GeneratedSpec.functions.contains(where: { $0.name == signature.name.description && $0.kind == "set_returning" })
        if !setResult && existingSet || setResult && (settings.environment.functions.contains(where: { $0.name == signature.name })
            || GeneratedSpec.functions.contains(where: { $0.name == signature.name.description && $0.kind != "set_returning" })) {
            throw JedError("42723", "function kind already exists")
        }
        let window = settings.environment.hosts.windowKernels[kernel.description]
        let existingWindow = settings.environment.hosts.windowFunctions[signature.name] != nil
        let existingScalar = settings.environment.functions.contains { $0.name == signature.name }
        if action.returns == 3 && (existingScalar || GeneratedSpec.functions.contains(where: {
            $0.name == signature.name.description && $0.kind != "window"
        })) || action.returns != 3 && existingWindow { throw JedError("42723", "function kind already exists") }
        let host = settings.environment.hosts.scalarKernels[kernel.description]
        let expected: [String: String]
        if let set {
            guard settings.options.allowHostKernels else { throw JedError("42501", "host kernels are not permitted in this session") }
            guard setResult else { throw JedError("22023", "wrong kernel kind") }
            expected = ["volatility": "immutable", "strict": String(set.strict), "leakproof": "false",
                        "cost": String(set.cost), "rows": String(set.rows)]
        } else if let window {
            guard settings.options.allowHostKernels else { throw JedError("42501", "host kernels are not permitted in this session") }
            guard action.returns == 3, args.map(\.description) == window.arguments, output?.description == window.result else {
                throw JedError("22023", "invalid window kernel signature")
            }
            expected = ["volatility": "immutable", "strict": "true", "leakproof": "false", "cost": String(window.cost)]
        } else if let host {
            guard settings.options.allowHostKernels else { throw JedError("42501", "host kernels are not permitted in this session") }
            guard action.returns == 0 else { throw JedError("22023", "wrong kernel kind") }
            expected = ["volatility": host.volatility.rawValue, "strict": String(host.strict),
                        "leakproof": String(host.leakproof), "cost": String(host.cost)]
        } else {
            guard let fact = GeneratedSpec.kernels[kernel.description] else { throw JedError("42883", "kernel does not exist: \(kernel)") }
            guard fact.offered else { throw JedError("0A000", "kernel is not offered to registrations") }
            let kind = ["operator_eval", "generated_row", "generated_row", "window_result"][Int(action.returns)]
            guard kind == fact.cost else { throw JedError("22023", "kernel is of the wrong kind") }
            expected = ["volatility": fact.volatility, "strict": String(fact.strict), "leakproof": String(!fact.traps),
                        "cost": String(GeneratedSpec.costs.first(where: { $0.id == fact.cost })?.weight ?? 1)]
        }
        for (field, value) in expected where attrs[field] != nil && attrs[field]?.description != value {
            throw JedError("22023", "function facts disagree with kernel")
        }
        var writer = Writer()
        try writer.field(signature.name); try writer.count(args.count)
        var seenDefault = false, seenNames = Set<SQLText>()
        for (i, parameter) in parameters.enumerated() {
            if let label = parameter.name, !seenNames.insert(label).inserted { throw JedError("42P13", "duplicate parameter name") }
            if parameter.variadic && i + 1 != args.count { throw JedError("42P13", "VARIADIC must be last") }
            writer.byte((parameter.variadic ? 1 : 0) | (parameter.name == nil ? 0 : 2) | (parameter.initial == nil ? 0 : 4))
            if let label = parameter.name { try writer.field(label) }
            try writer.field(args[i])
            if let initial = parameter.initial {
                seenDefault = true
                try CatalogExpressionPolicy.validate(initial, isDefault: true)
                let resolver = ExpressionResolver(composites: snapshot.types)
                resolver.hostFunctions = settings.environment.signatures
                let expected = try descriptor(args[i], snapshot.types)
                let expression = try resolver.resolve(initial, expected: expected)
                if let actual = expression.type, actual.type != expected.type,
                   !TypeRules.admitsCast(from: actual.type, to: expected.type, mode: .implicitCast) {
                    throw JedError("42804", "default does not match parameter type")
                }
                try writer.field(CatalogSQL.expression(initial, source: source).text)
            } else if seenDefault { throw JedError("42P13", "missing default after parameter with default") }
        }
        try writer.field(output); writer.byte(action.returns)
        if action.returns == 2 {
            try writer.count(action.columns.count)
            for column in action.columns {
                guard let name = column.name, seenNames.insert(name).inserted else { throw JedError("42P13", "duplicate result column name") }
                try writer.field(column.name); try writer.field(spelling(column.type, snapshot.types))
            }
        }
        try writer.field(kernel); writer.version(host?.version ?? 0)
        let result = try writer.entry(11, name: signature.name, arguments: args)
        if let prior, !prior.columns.elementsEqual(result.columns, by: { $0.0 == $1.0 && $0.1 == $1.1 }) {
            throw JedError("42P13", "cannot change return type")
        }
        if action.returns == 1, let output, snapshot.types.composites[output] != nil {
            throw JedError("0A000", "a set of composite values requires RETURNS TABLE")
        }
        if let set, !set.matches(result) { throw JedError("22023", "set result shape disagrees with kernel") }
        if action.returns == 0 {
            var builder = settings.environment.toBuilder()
            let function = try result.scalar(snapshot.types.signatures(snapshot.catalog), hosts: settings.environment.hosts)
            if prior == nil { try builder.register(function) }
            else { var check = function; try check.resolveNames(settings.environment.hosts) }
        }
        return result
    }

    /// An unresolved SQL link stores only the symbol (builtin-registration.md
    /// §3.3). On creation of either partner, rewrite the existing relation in
    /// both directions. Dropping one clears only that exact signature.
    static func relink(_ definition: CatalogDefinition, fact: String, target: SQLText?) throws -> CatalogDefinition {
        var attributes = definition.attributes
        attributes[fact] = target
        var writer = Writer()
        for field in [definition.name, definition.arguments[0], definition.arguments[1], definition.implementation,
                      attributes["commutator"], attributes["negator"]] { try writer.field(field) }
        writer.byte(definition.flags)
        return try writer.entry(12, name: definition.name, arguments: definition.arguments)
    }

    static func unlink(_ definition: CatalogDefinition, image: inout CatalogImage) throws {
        guard definition.group == 12 else { return }
        for i in image.definitions.indices where image.definitions[i].group == 12 {
            for fact in ["commutator", "negator"] {
                let other = image.definitions[i]
                let slots = fact == "negator" ? definition.arguments : Array(definition.arguments.reversed())
                if other.arguments == slots && other.attributes[fact] == definition.name {
                    image.definitions[i] = try relink(other, fact: fact, target: nil)
                }
            }
        }
    }

    static func createOperator(_ action: SQLDefinition, name: SQLText, snapshot: DomainSnapshot,
                               image: inout CatalogImage, settings: SessionSettings) throws -> CatalogDefinition {
        var attrs = action.attributes
        if action.types["leftarg"] != nil && GeneratedSpec.hostPredicateOperators.contains(name.description) {
            throw JedError("0A000", "predicate operators are closed to SQL definitions")
        }
        guard let function = attrs["function"], let rightSyntax = action.types["rightarg"] else { throw JedError("42P13", "operator requires a function and right argument") }
        let types = snapshot.types.signatures(snapshot.catalog)
        let right = try spelling(rightSyntax, types, concrete: true)
        let left = try action.types["leftarg"].map { try spelling($0, types, concrete: true) } ?? empty
        guard let grading = ["opaque", "match", "matching"].firstIndex(of: attrs["restrict"]?.description ?? "opaque") else {
            throw JedError("22023", "invalid operator selectivity")
        }
        for fact in ["commutator", "negator"] {
            let slots = fact == "negator" ? [left, right] : [right, left]
            for i in image.definitions.indices where image.definitions[i].group == 12 && image.definitions[i].arguments == slots {
                let partner = image.definitions[i]
                if partner.attributes[fact] == name {
                    if let current = attrs[fact], current != partner.name { throw JedError("42P13", "conflicting operator links") }
                    attrs[fact] = partner.name
                }
                if attrs[fact] == partner.name {
                    if let current = partner.attributes[fact], current != name { throw JedError("42P13", "operator is already linked") }
                    image.definitions[i] = try relink(partner, fact: fact, target: name)
                }
            }
        }
        if attrs["negator"] == name { throw JedError("42P13", "operator cannot be its own negator") }
        if left == empty && attrs["commutator"] != nil { throw JedError("42P13", "a prefix operator cannot have a commutator") }
        var builder = settings.environment.toBuilder()
        builder.useSignatureTypes(types)
        if [left, right].contains(where: { $0.description.hasSuffix("[]") }),
           !settings.environment.functions.contains(where: { $0.name == function &&
               $0.storedArguments.map(\.name) == [left, right].filter { $0 != empty } }) {
            throw JedError("42883", "operator function does not exist")
        }
        if left == empty {
            try builder.registerPrefixOperator(symbol: name.description, function: function.description, operand: right.description)
        } else {
            try builder.catalogOperator(symbol: name.description, function: function.description,
                                        left: left.description, right: right.description, commutator: attrs["commutator"]?.description,
                                        negator: attrs["negator"]?.description, grading: UInt8(grading))
            if HostRegistry.overloadable.contains(name.description), TypeRules.scalar(named: left) != nil,
               TypeRules.scalar(named: right) != nil { throw JedError("42723", "operator already exists") }
        }
        if grading != 0 || attrs["negator"] != nil {
            let types = try [left, right].filter { $0 != empty }.map { try descriptor($0, snapshot.types).type }
            guard settings.environment.functions.contains(where: { $0.name == function && $0.argumentTypes == types && $0.resultType == .scalar(.boolean) }) else {
                throw JedError("42P13", "operator fact requires boolean result")
            }
        }
        var writer = Writer()
        for field in [name, left, right, function, attrs["commutator"], attrs["negator"]] { try writer.field(field) }
        writer.byte(UInt8(grading))
        return try writer.entry(12, name: name, arguments: [left, right])
    }

    static func createCast(_ action: SQLDefinition, args: [SQLText], snapshot: DomainSnapshot,
                           settings: SessionSettings) throws -> CatalogDefinition {
        let slots = try args.map { try descriptor($0, snapshot.types).type }
        guard slots.contains(where: TypeRules.hostInvolved) || args.contains(where: { snapshot.types.contains(name: $0) }) else { throw JedError("42501", "the cast owner must own the source or target type") }
        if settings.environment.hosts.cast(from: slots[0], to: slots[1]) != nil { throw JedError("42710", "cast already exists") }
        guard let function = action.attributes["function"] else { throw JedError("42P17", "missing cast function") }
        let operand = try action.types["function"].map { try TypeRules.resolve($0, composites: snapshot.types).type }
        if settings.environment.hosts.windowFunctions[function] != nil {
            throw JedError("42P17", "cast function cannot be a window function")
        }
        let candidates = settings.environment.functions.filter { $0.name == function && (operand == nil || $0.argumentTypes == [operand!]) }
        guard !candidates.isEmpty else { throw JedError("42883", "cast function does not exist") }
        guard slots[0] != slots[1], candidates.contains(where: { $0.argumentTypes == [slots[0]] && $0.resultType == slots[1] }) else {
            throw JedError("42P17", "invalid cast function signature")
        }
        let context = action.attributes["context"]?.description
        var writer = Writer()
        try writer.field(args[0]); try writer.field(args[1]); try writer.field(function)
        writer.byte(context == "implicit" ? 2 : context == "assignment" ? 1 : 0)
        return try writer.entry(14, name: args[0], arguments: [args[1]])
    }
}

extension DefinitionDDL {
    static func change(_ action: SQLDefinition, _ signature: SQLDefinition.Signature, _ args: [SQLText],
                       image: inout CatalogImage, snapshot: DomainSnapshot, settings: SessionSettings) throws {
        let environment = settings.environment
        let name = action.kind == .cast ? args[0] : signature.name
        let slots = action.kind == .cast ? [args[1]] : signature.prefix ? [empty] + args : args
        let matches = image.definitions.filter {
            $0.group == action.kind.group && $0.name == name && (signature.parameters == nil || $0.arguments == slots)
        }
        guard matches.count <= 1 else { throw JedError("42725", "function name is ambiguous") }
        guard let found = matches.first else {
            if action.kind == .function || action.kind == .aggregate {
                if image.definitions.contains(where: { $0.group == (action.kind == .function ? 13 : 11) &&
                    $0.name == name && (signature.parameters == nil || $0.arguments == slots) }) {
                    throw JedError("42809", "wrong routine kind")
                }
                if action.kind == .aggregate && (AggregateQueryPlan.names.contains(name.description) ||
                    environment.hosts.aggregates.contains(where: { $0.name == name.description }) ||
                    environment.hosts.engineAggregates.contains(where: { $0.name == name.description })) {
                    throw JedError("2BP01", "cannot remove an environment aggregate")
                }
                if environment.functions.contains(where: {
                    $0.name == name && $0.sqlDefinition == nil && (signature.parameters == nil || $0.storedArguments.map(\.name) == slots)
                }) {
                    throw JedError("2BP01", "cannot remove an environment routine")
                }
            }
            if action.kind == .operator && (HostRegistry.overloadable.contains(name.description)
                || !environment.hosts.operators(name.description).isEmpty) {
                throw JedError("2BP01", "cannot remove an environment operator")
            }
            if action.kind == .cast, let source = environment.hosts.resolveSlot(name.description),
               let target = environment.hosts.resolveSlot(slots[0].description),
               environment.hosts.cast(from: source.type, to: target.type) != nil {
                throw JedError("2BP01", "cannot remove an environment cast")
            }
            if action.ifExists { return }
            throw JedError(action.kind == .cast ? "42704" : "42883", "definition does not exist")
        }
        if let rename = action.rename, image.definitions.contains(where: { $0.group == 13 && $0.name == rename }) {
            throw JedError("42723", "definition already exists")
        }
        if let rename = action.rename, [1, 2].contains(found.returns),
           environment.functions.contains(where: { $0.name == rename }) ||
                GeneratedSpec.functions.contains(where: { $0.name == rename.description && $0.kind != "set_returning" }) {
            throw JedError("42723", "a scalar already uses this name")
        }
        if let rename = action.rename, found.returns == 3 && (environment.functions.contains(where: { $0.name == rename })
            || GeneratedSpec.functions.contains(where: { $0.name == rename.description && $0.kind != "window" })) {
            throw JedError("42723", "a scalar already uses this name")
        }
        try requireUnused(found, image: &image, snapshot: snapshot, settings: settings, cascade: action.cascade, altering: action.rename != nil)
        try unlink(found, image: &image)
        image.definitions.removeAll { $0.group == found.group && $0.key == found.key }
        if let rename = action.rename {
            guard !image.definitions.contains(where: { $0.name == rename && ($0.group == 13 || $0.group == 11 && $0.arguments == found.arguments) }),
                  !AggregateQueryPlan.names.contains(rename.description) else { throw JedError("42723", "definition already exists") }
            var writer = Writer()
            try writer.field(rename)
            writer.append(found.body.dropFirst(2 + found.name.utf8.count))
            image.definitions.append(try writer.entry(11, name: rename, arguments: found.arguments))
        }
    }

    static func requireUnused(_ entry: CatalogDefinition, image: inout CatalogImage, snapshot: DomainSnapshot,
                              settings: SessionSettings, cascade: Bool, altering: Bool) throws {
        let dependencies = image.definitions.filter { other in
            guard entry.group == 11 else { return false }
            switch other.group {
            case 12: return other.implementation == entry.name && other.arguments.filter { $0 != empty } == entry.arguments
            case 13: return other.attributes.contains { $0.key.hasSuffix("func") && $0.value == entry.name }
            case 14: return other.implementation == entry.name && [other.name] == entry.arguments
            default: return false
            }
        }
        func pinned(_ dependency: CatalogHostDependency) -> Bool {
            if entry.group == 11 {
                return dependency.sqlDefined && dependency.name == entry.name && dependency.arguments.map(\.name) == entry.arguments
            }
            let role = entry.group == 14 ? "::" : entry.name.description
            return dependency.name == entry.implementation && dependency.roles.contains { $0.description == role }
        }
        let pinnedExpression = image.tables.contains { table in
            if table.checks.contains(where: { $0.hosts.contains(where: pinned) }) { return true }
            if table.indexes.contains(where: { $0.hosts.contains(where: pinned) }) { return true }
            return table.columns.contains { column in
                if column.generated?.hosts.contains(where: pinned) == true { return true }
                if case .expression(let expr) = column.defaultValue { return expr.hosts.contains(where: pinned) }
                return false
            }
        } || image.domains.contains { domain in domain.checks.contains { $0.expression.hosts.contains(where: pinned) } }
        if pinnedExpression || !dependencies.isEmpty && !cascade {
            throw JedError(cascade || altering ? "0A000" : "2BP01", "a stored expression depends on this definition")
        }
        for other in dependencies {
            try requireUnused(other, image: &image, snapshot: snapshot, settings: settings, cascade: true, altering: false)
            try unlink(other, image: &image)
            image.definitions.removeAll { $0.group == other.group && $0.key == other.key }
        }
        var views = Set<SQLText>()
        for view in image.views {
            if try ViewRoutineUsage(entry).depends(view, snapshot: snapshot, settings: settings) {
                views.insert(view.name)
            }
        }
        guard !views.isEmpty else { return }
        guard cascade else { throw JedError(altering ? "0A000" : "2BP01", "a view depends on this definition") }
        var count = 0
        while count < views.count {
            count = views.count
            for view in image.views where view.dependencies.contains(where: { $0.kind == 1 && views.contains($0.name) }) {
                views.insert(view.name)
            }
        }
        _ = image.removeViews(views)
    }

    static func aggregate(_ action: SQLDefinition, _ signature: SQLDefinition.Signature, _ args: [SQLText],
                          snapshot: DomainSnapshot, settings: SessionSettings) throws -> CatalogDefinition {
        let name = signature.name
        guard !snapshot.catalog.definitions.contains(where: { $0.group == 11 && $0.name == name }),
              !settings.environment.functions.contains(where: { $0.name == name }),
              !GeneratedSpec.functions.contains(where: { $0.name == name.description && $0.kind != "aggregate" }),
              !settings.environment.hosts.aggregates.contains(where: { $0.name == name.description && $0.argumentNames == args.map(\.description) }) else {
            throw JedError("42723", "name is already a function")
        }
        if snapshot.catalog.definitions.contains(where: {
            $0.group == 13 && $0.name == name && ($0.directCount == nil) != (signature.direct == nil)
        }) { throw JedError("42723", "aggregate kind conflict") }
        var attrs = action.attributes
        for (key, value) in action.types { attrs[key] = try spelling(value, snapshot.types) }
        var writer = Writer()
        try writer.field(name); try writer.count(args.count)
        for arg in args { try writer.field(arg) }
        if let kernel = attrs["kernel"] {
            guard attrs.count == 1, signature.direct == nil else { throw JedError("42P13", "KERNEL cannot be combined with aggregate attributes") }
            guard let fact = GeneratedSpec.kernels[kernel.description] else { throw JedError("42883", "unknown aggregate kernel") }
            guard fact.offered else { throw JedError("0A000", "kernel is not offered to registrations") }
            guard fact.cost == "aggregate_accumulate", fact.arguments.count == args.count else { throw JedError("22023", "invalid aggregate kernel signature") }
            for (slot, argument) in zip(fact.arguments, args) {
                if let poly = slot.polymorphic {
                    if argument.description != poly { throw JedError("22023", "invalid polymorphic slot") }
                } else {
                    guard !pseudo.contains(argument.description), snapshot.types.domains[argument] == nil,
                          try slot.admits(descriptor(argument, snapshot.types).type) else { throw JedError("22023", "invalid aggregate argument") }
                }
            }
            try writer.field(nil); try writer.field(nil); try writer.field(nil)
            writer.byte(128); try writer.field(kernel)
        } else {
            guard let transition = attrs["sfunc"], let state = attrs["stype"] else {
                throw JedError("42P13", "aggregate requires SFUNC and STYPE")
            }
            let moving = attrs.keys.contains { $0.hasPrefix("m") }
            let direct = signature.direct ?? 0
            if args.contains(where: { $0.description == "any" }) {
                throw JedError("0A000", "unsupported aggregate input")
            }
            let poly = args.contains(where: { pseudo.contains($0.description) })
            if pseudo.contains(state.description) && !poly { throw JedError("42P13", "cannot determine transition data type") }
            if poly && moving { throw JedError("0A000", "moving polymorphic aggregate") }
            if moving && signature.direct != nil { throw JedError("0A000", "ordered-set aggregate cannot have moving state") }
            if moving && (attrs["msfunc"] == nil || attrs["minvfunc"] == nil || attrs["mstype"] == nil) {
                throw JedError("42P13", "missing moving aggregate function or state type")
            }
            if attrs["hypothetical"] != nil {
                guard signature.direct != nil, args.prefix(direct).suffix(args.count - direct).elementsEqual(args.dropFirst(direct))
                else { throw JedError("42P13", "hypothetical argument types must match") }
            }
            let aggregated = Array(args.dropFirst(direct))
            func require(_ key: String, _ parameters: [SQLText], result: SQLText? = nil) throws {
                guard let function = attrs[key] else { return }
                guard let found = settings.environment.functions.first(where: {
                    $0.name == function && $0.storedArguments.map(\.name) == parameters
                }) else { throw JedError("42883", "aggregate support function does not exist: \(function)") }
                if key == "finalfunc", attrs["finalfunc_extra"] != nil, found.typedKernel?.strict != false {
                    throw JedError("42P13", "FINALFUNC_EXTRA requires a non-strict final function")
                }
                if key == "minvfunc", let name = attrs["msfunc"],
                   let step = settings.environment.functions.first(where: { $0.name == name && $0.storedArguments.map(\.name) == parameters }),
                   (step.typedKernel?.strict != false) != (found.typedKernel?.strict != false) {
                    throw JedError("42P13", "moving step and inverse must agree on strictness")
                }
                if let result, found.storedResult.name != result { throw JedError("42804", "incorrect support function result") }
            }
            try require("sfunc", [state] + aggregated, result: state)
            if attrs["initcond"] == nil, args.first != state,
               let support = settings.environment.functions.first(where: { $0.name == transition && $0.storedArguments.map(\.name) == [state] + aggregated }),
               support.typedKernel?.strict != false {
                throw JedError("42P13", "must not omit initial value when transition function is strict and transition type is not compatible with input type")
            }
            try require("finalfunc", [state] + (attrs["finalfunc_extra"] == nil ? Array(args.prefix(direct)) : args))
            try require("combinefunc", [state, state], result: state)
            if let mstate = attrs["mstype"] {
                try require("msfunc", [mstate] + aggregated, result: mstate)
                try require("minvfunc", [mstate] + aggregated, result: mstate)
                try require("mfinalfunc", [mstate])
                if let text = attrs["minitcond"] { _ = try ContainerText.input(text, to: descriptor(mstate, snapshot.types)) }
            }
            if let text = attrs["initcond"], !pseudo.contains(state.description) {
                let type = try descriptor(state, snapshot.types)
                let initial = try ContainerText.input(text, to: type)
                let resolver = ExpressionResolver(composites: snapshot.types)
                if let plan = try resolver.domainPlan(type) {
                    try plan.apply(initial, context: ExpressionContext(meter: CostMeter()))
                }
            }
            try writer.field(transition); try writer.field(state); try writer.field(attrs["finalfunc"])
            var flags: UInt8 = 0
            for (index, key) in ["initcond", "mstype", "minitcond", "combinefunc", "order", "hypothetical", "finalfunc_extra"].enumerated()
                where key == "order" ? signature.direct != nil : attrs[key] != nil {
                flags |= 1 << index
            }
            writer.byte(flags)
            if let initial = attrs["initcond"] { try writer.field(initial, long: true) }
            if moving { for field in ["msfunc", "minvfunc", "mstype", "mfinalfunc"] { try writer.field(attrs[field]) } }
            if let text = attrs["minitcond"] { try writer.field(text, long: true) }
            if let combine = attrs["combinefunc"] { try writer.field(combine) }
            if let direct = signature.direct { try writer.count(direct) }
        }
        return try writer.entry(13, name: name, arguments: args)
    }
}
