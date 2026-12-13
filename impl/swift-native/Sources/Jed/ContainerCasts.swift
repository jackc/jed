/// Open-type casts and store validation are derived recursively. The resolver
/// keeps ROW-constructor coercion separate from casting a dynamic record value.
internal enum ContainerCasts {
    static func cast(_ value: SQLValue, from source: TypeDescriptor, to target: TypeDescriptor,
                     mode: TypeRules.CastMode = .explicit, context: ScalarCasts.Context = .init(),
                     typeIO: Bool = false, growth: Bool = true) throws -> SQLValue {
        if case .scalar(let scalar) = source.type, case .scalar(let new) = target.type {
            // A registered cast between two built-in types jed has no cast for
            // (layout-classes.md §13.9).
            if !TypeRules.hasBuiltinCast(from: scalar, to: new),
               let output = try registeredCast(value, from: source, to: target, mode: mode, context: context) { return output }
            return try ScalarCasts.cast(value, from: scalar, to: target, mode: mode, context: context)
        }
        if source.type == target.type { return try store(value, to: target, explicit: mode == .explicit, context: context) }
        if mode == .implicitCast, case .host = source.type, target.type == .scalar(.text) {
            // The text concatenation fallback requests the type's output,
            // whereas a registered conversion is an explicit call node.
            return try hostCast(value, from: source, to: target, context: context) ?? .null
        }
        if !typeIO, let output = try registeredCast(value, from: source, to: target, mode: mode, context: context) { return output }
        if let output = try hostCast(value, from: source, to: target, context: context) { return output }
        if let output = try enumCast(value, from: source, to: target, mode: mode, context: context) { return output }
        if case .range = source.type { throw JedError("0A000", "runtime casts from ranges are not supported") }
        if case .range = target.type { throw JedError("0A000", "runtime casts to ranges are not supported") }
        if case .scalar(.text) = target.type,
           TypeRules.fields(source.type) != nil || isArray(source.type) {
            guard mode == .explicit else { throw cannotCast(source.type, target.type) }
            if value.isNull { return .null }
            let text = try ContainerText.render(value, type: source, context: context, growth: growth)
            return try ScalarCasts.applyTypmod(.text(text), descriptor: target, explicit: true)
        }
        if source.type == .scalar(.text), TypeRules.fields(target.type) != nil || isArray(target.type) {
            guard mode == .explicit else { throw cannotCast(source.type, target.type) }
            if value.isNull { return .null }
            guard case .text(let text) = value else { throw cannotCast(source.type, target.type) }
            return try ContainerText.input(text, to: target, context: context)
        }
        if case .array(let oldElement) = source.type, case .array(let newElement) = target.type {
            guard case .scalar(let old) = oldElement, case .scalar(let new) = newElement,
                  ![.json, .jsonb, .jsonpath].contains(old), ![.json, .jsonb, .jsonpath].contains(new) else {
                throw JedError("0A000", "casts between arrays of these element types are not supported")
            }
            guard mode == .explicit || TypeRules.admitsCast(from: source.type, to: target.type, mode: mode),
                  TypeRules.admitsCast(from: oldElement, to: newElement, mode: mode) else {
                throw cannotCast(source.type, target.type)
            }
            if value.isNull { return .null }
            guard case .array(let array) = value else { throw cannotCast(source.type, target.type) }
            let element = ContainerText.elementDescriptor(target, element: newElement)
            var values: [SQLValue] = []
            for item in array.elements {
                if old == .bytea && new == .text && !item.isNull {
                    // This cast is one array growth kernel, not one bytea render
                    // charge per element plus a second charge for the array.
                    values.append(try ScalarCasts.applyTypmod(.text(ScalarCasts.render(item, context: context)), descriptor: element, explicit: true))
                } else { values.append(try ScalarCasts.cast(item, from: old, to: element, context: context)) }
            }
            let output = SQLValue.array(try SQLArray(dimensions: array.dimensions, lowerBounds: array.lowerBounds, elements: values))
            if growth && old == .bytea && new == .text { context.meter?.charge(MemorySizes.payload(output)); try context.meter?.guardCost() }
            return output
        }
        throw cannotCast(source.type, target.type)
    }

    /// A registered cast applied at run time (an assignment from a query
    /// source): a charged call of its function, then the target's typmod.
    private static func registeredCast(_ value: SQLValue, from source: TypeDescriptor, to target: TypeDescriptor,
                                       mode: TypeRules.CastMode, context: ScalarCasts.Context) throws -> SQLValue? {
        guard let hosts = context.hosts ?? HostScope.registry, !hosts.casts.isEmpty else { return nil }
        let admitting: HostCastContext = mode == .explicit ? .explicit : mode == .assignment ? .assignment : .implicit
        if let cast = hosts.cast(from: source.type, to: target.type, admitting: admitting) {
            if value.isNull { return .null }
            guard let call = context.hostCall else { throw JedError("55000", "host function is unavailable") }
            context.meter?.charge(cast.cost); try context.meter?.guardCost()
            let result = try cast.run(value, call: call)
            return try store(result, to: target, explicit: mode == .explicit, context: context)
        }
        if case .array(let old) = source.type, case .array(let new) = target.type,
           let cast = hosts.cast(from: old, to: new, admitting: admitting) {
            guard case .array(let array) = value else { return value.isNull ? .null : nil }
            guard let call = context.hostCall else { throw JedError("55000", "host function is unavailable") }
            let element = ContainerText.elementDescriptor(target, element: new)
            var values: [SQLValue] = []
            for item in array.elements {
                if item.isNull { values.append(.null); continue }
                context.meter?.charge(cast.cost); try context.meter?.guardCost()
                values.append(try store(try cast.run(item, call: call), to: element, explicit: mode == .explicit, context: context))
            }
            return .array(try SQLArray(dimensions: array.dimensions, lowerBounds: array.lowerBounds, elements: values))
        }
        return nil
    }

    /// The I/O casts every host type has (host-types.md §5.1) and their
    /// one-level array forms. Registered casts resolve to calls instead.
    private static func hostCast(_ value: SQLValue, from source: TypeDescriptor, to target: TypeDescriptor,
                                 context: ScalarCasts.Context) throws -> SQLValue? {
        switch (source.type, target.type) {
        case (.scalar(let scalar), .host(let type)) where scalar == .text || scalar == .bpchar:
            switch value {
            case .null: return .null
            case .text(let text), .bpchar(let text):
                let parsed = try type.parse(text, typmod: target.hostTypmod, context: context)
                if let typmod = target.hostTypmod, case .host(let host) = parsed {
                    // The typmod_apply call charges one operator_eval beside the cast node (host-types.md §2.5).
                    context.meter?.charge(1); try context.meter?.guardCost()
                    return try type.applyTypmod(host, typmod: typmod, explicit: true)
                }
                return parsed
            default: return nil
            }
        case (.host, .scalar(let scalar)) where scalar == .text || scalar == .bpchar:
            guard case .host(let host) = value else { return value.isNull ? .null : nil }
            let text = try host.render(context: context)
            return try ScalarCasts.applyTypmod(scalar == .bpchar ? .bpchar(text) : .text(text), descriptor: target, explicit: true)
        case (.array(let old), .array(let new)):
            switch (old, new) {
            case (.scalar(.text), .host), (.host, .scalar(.text)), (.scalar(.bpchar), .host), (.host, .scalar(.bpchar)): break
            default: return nil
            }
            guard case .array(let array) = value else { return value.isNull ? .null : nil }
            let from = ContainerText.elementDescriptor(source, element: old), to = ContainerText.elementDescriptor(target, element: new)
            let values = try array.elements.map { try $0.isNull ? .null : cast($0, from: from, to: to, mode: .explicit, context: context) }
            return .array(try SQLArray(dimensions: array.dimensions, lowerBounds: array.lowerBounds, elements: values))
        default: return nil
        }
    }

    /// text/varchar <-> enum and their one-level array forms (enum.md §2).
    private static func enumCast(_ value: SQLValue, from source: TypeDescriptor, to target: TypeDescriptor,
                                 mode: TypeRules.CastMode, context: ScalarCasts.Context) throws -> SQLValue? {
        switch (source.type, target.type) {
        case (.scalar(.text), .enumType(let type)):
            guard mode == .explicit else { throw cannotCast(source.type, target.type) }
            guard case .text(let text) = value else { return value.isNull ? .null : nil }
            return try type.input(text)
        case (.enumType, .scalar(.text)):
            guard mode == .explicit else { throw cannotCast(source.type, target.type) }
            guard case .enumValue(let label) = value else { return value.isNull ? .null : nil }
            return try ScalarCasts.applyTypmod(.text(label.label), descriptor: target, explicit: true)
        case (.array(let old), .array(let new)):
            switch (old, new) {
            case (.scalar(.text), .enumType), (.enumType, .scalar(.text)): break
            default: return nil
            }
            guard mode == .explicit else { throw cannotCast(source.type, target.type) }
            guard case .array(let array) = value else { return value.isNull ? .null : nil }
            let from = ContainerText.elementDescriptor(source, element: old), to = ContainerText.elementDescriptor(target, element: new)
            let values = try array.elements.map { try $0.isNull ? .null : cast($0, from: from, to: to, mode: mode, context: context) }
            return .array(try SQLArray(dimensions: array.dimensions, lowerBounds: array.lowerBounds, elements: values))
        default: return nil
        }
    }
    private static func isArray(_ type: SQLType) -> Bool { if case .array = type { return true }; return false }
    private static func cannotCast(_ source: SQLType, _ target: SQLType) -> JedError {
        JedError(TypeRules.fields(source) != nil || TypeRules.fields(target) != nil
                 || TypeRules.involvesEnum(source) || TypeRules.involvesEnum(target) ? "42846" : "42804",
                 "cannot cast type \(source.name) to \(target.name)")
    }

    /// A ROW constructor reaches this seam only after field-by-field resolution
    /// has admitted the assignment/explicit conversions. It is not a runtime
    /// record-to-nominal cast, which remains rejected by cast(_:from:to:).
    static func row(_ values: [SQLValue], from fields: [TypeDescriptor], to target: TypeDescriptor,
                    mode: TypeRules.CastMode = .assignment, context: ScalarCasts.Context = .init()) throws -> SQLValue {
        guard let targetFields = TypeRules.fields(target.type), values.count == targetFields.count, fields.count == values.count else {
            throw JedError("42846", "cannot cast type record to \(target.type.name)")
        }
        var output: [SQLValue] = []
        for index in values.indices {
            let value = values[index], source = fields[index], destination = targetFields[index].descriptor
            if value.isNull { output.append(.null); continue }
            do { output.append(try cast(value, from: source, to: destination, mode: mode, context: context)) }
            catch let error as JedError where error.code == "42804" || error.code == "0A000" {
                throw JedError("42846", "cannot cast type record to \(target.type.name)")
            }
        }
        return .composite(output)
    }

    /// Same-type assignment/binding still checks every scalar domain and field
    /// modifier. Defaults to assignment semantics: varchar excess is not silently
    /// truncated. A literal text source belongs in ContainerText.input instead.
    static func store(_ value: SQLValue, to target: TypeDescriptor, explicit: Bool = false,
                      context: ScalarCasts.Context = .init()) throws -> SQLValue {
        try store(value, to: target, explicit: explicit, context: context, depth: 0)
    }
    private static func store(_ value: SQLValue, to target: TypeDescriptor, explicit: Bool,
                              context: ScalarCasts.Context, depth: Int) throws -> SQLValue {
        guard depth <= 64 else { throw JedError("54001", "container type nesting limit exceeded") }
        if value.isNull { return .null }
        switch target.type {
        case .scalar(let scalar):
            let matches: Bool
            switch (scalar, value) {
            case (.i16, .integer), (.i32, .integer), (.i64, .integer), (.boolean, .boolean),
                 (.text, .text), (.bpchar, .bpchar), (.decimal, .decimal), (.bytea, .bytea), (.uuid, .uuid),
                 (.date, .date), (.timestamp, .timestamp), (.timestamptz, .timestamptz), (.time, .time),
                 (.interval, .interval), (.f32, .f32), (.f64, .f64),
                 (.json, .json), (.jsonb, .jsonb), (.jsonpath, .jsonpath): matches = true
            default: matches = false
            }
            guard matches else { throw JedError("42804", "value does not match its static type \(scalar.name)") }
            if case .integer(let number) = value, scalar.integerWidth != nil {
                return .integer(try ScalarCasts.checkedInteger(number, type: scalar))
            }
            return try ScalarCasts.applyTypmod(value, descriptor: target, explicit: explicit)
        case .enumType(let type):
            guard case .enumValue(let enumValue) = value, type.label(sortKey: enumValue.sortKey) != nil else {
                throw JedError("42804", "value does not match its static type \(type.name)")
            }
            return value
        case .host(let type):
            guard case .host(let host) = value, host.type.name == type.name else {
                throw JedError("42804", "value does not match its static type \(type.name)")
            }
            let admitted = try type.admit(host)
            if let typmod = target.hostTypmod, case .host(let value) = admitted {
                // Each typmod_apply call charges one operator_eval (host-types.md §2.5):
                // a store's, and an explicit cast's from another type beside its
                // cast node (a same-type `x::H(n)` applies in Expression instead).
                context.meter?.charge(1); try context.meter?.guardCost()
                return try type.applyTypmod(value, typmod: typmod, explicit: explicit)
            }
            return admitted
        case .composite, .record:
            guard case .composite(let values) = value, let fields = TypeRules.fields(target.type), fields.count == values.count else {
                throw JedError("42846", "composite value does not match \(target.type.name)")
            }
            var output: [SQLValue] = []
            for (value, field) in zip(values, fields) {
                if value.isNull && field.notNull { throw JedError("23502", "null value in composite field \(field.name)").withColumn(field.name) }
                do { output.append(try store(value, to: field.descriptor, explicit: explicit, context: context, depth: depth + 1)) }
                catch let error as JedError where error.code == "22001" && error.columnName == nil { throw error.withColumn(field.name) }
            }
            return .composite(output)
        case .array(let element):
            guard case .array(let array) = value else { throw JedError("42804", "expected array value") }
            let descriptor = ContainerText.elementDescriptor(target, element: element)
            var output: [SQLValue] = []
            for value in array.elements { output.append(try store(value, to: descriptor, explicit: explicit, context: context, depth: depth + 1)) }
            return .array(try SQLArray(dimensions: array.dimensions, lowerBounds: array.lowerBounds, elements: output))
        case .range(let element):
            guard case .range(let range) = value else { throw JedError("42804", "expected range value") }
            let descriptor = TypeDescriptor(element)
            let lower = try range.lower.map { try store($0, to: descriptor, explicit: explicit, context: context, depth: depth + 1) }
            let upper = try range.upper.map { try store($0, to: descriptor, explicit: explicit, context: context, depth: depth + 1) }
            return .range(try RangeFunctions.canonicalize(SQLRange(empty: range.isEmpty, lower: lower, upper: upper,
                                                                   lowerInclusive: range.lowerInclusive, upperInclusive: range.upperInclusive), element: element))
        }
    }
}
