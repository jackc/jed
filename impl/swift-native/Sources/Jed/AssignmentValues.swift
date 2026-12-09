/// Assignment uses the strict storage relation, independently of the broader
/// explicit-cast catalog. Literal adaptation happens before that relation.
internal enum AssignmentValues {
    static func admits(_ source: SQLType?, to target: SQLType) -> Bool {
        guard let source else { return true }
        if source == target { return true }
        if let hosts = HostScope.registry, !hosts.casts.isEmpty {
            if hosts.cast(from: source, to: target, admitting: .assignment) != nil { return true }
            if case .array(let a) = source, case .array(let b) = target, hosts.cast(from: a, to: b, admitting: .assignment) != nil { return true }
        }
        switch (source, target) {
        case (.scalar(let a), .scalar(let b)):
            return a.integerWidth != nil && (b.integerWidth != nil || b == .decimal)
                || a == .f32 && b == .f64 || a == .jsonb && b == .json
                || a == .text && b == .bpchar || a == .bpchar && b == .text
        default: return false
        }
    }

    /// An assigned value folds like any other expression (planner.md §3.7).
    static func resolve(_ syntax: SQLExpression, to target: TypeDescriptor,
                        resolver: ExpressionResolver, assignmentPosition: Int? = nil) throws -> ResolvedExpression {
        ConstantFolding.fold(try resolveUnfolded(syntax, to: target, resolver: resolver, assignmentPosition: assignmentPosition),
                             unicode: resolver.unicode)
    }
    private static func resolveUnfolded(_ syntax: SQLExpression, to target: TypeDescriptor,
                        resolver: ExpressionResolver, assignmentPosition: Int? = nil) throws -> ResolvedExpression {
        if case .parenthesized(let child) = syntax.kind {
            return try resolve(child, to: target, resolver: resolver, assignmentPosition: assignmentPosition)
        }
        if case .row(let children) = syntax.kind, case .composite(let composite) = target.type {
            guard children.count == composite.fields.count else { throw JedError("42846", "cannot cast type record to \(composite.name)").at(assignmentPosition ?? syntax.expressionLocation) }
            do {
                let fields = try zip(children, composite.fields).map { try resolve($0, to: $1.descriptor, resolver: resolver) }
                let types = zip(fields, composite.fields).map { expression, field in
                    TypeField(name: field.name, descriptor: expression.type ?? field.descriptor)
                }
                return ResolvedExpression(type: TypeDescriptor(.record(types)), node: .row(fields), position: syntax.position, location: syntax.expressionLocation)
            } catch let error as JedError where error.code == "42804" {
                throw JedError("42846", "cannot cast type record to \(composite.name)").at(assignmentPosition ?? syntax.expressionLocation)
            }
        }
        if case .string(let text) = syntax.kind {
            switch target.type {
            case .composite, .array, .range:
                do {
                    // Element modifiers apply when the row is stored, as for
                    // any assigned value: a too-long element fails at run time.
                    var parsed = target
                    if target.domain == nil, case .array = target.type { parsed = TypeDescriptor(target.type) }
                    let value = try ContainerText.input(text, to: parsed, explicit: false, context: resolver.scalar)
                    var expression = LiteralExpression.make(value, type: parsed, position: syntax.position)
                    expression.location = syntax.expressionLocation
                    return expression
                } catch let error as JedError { throw error.at(syntax.position) }
            default: break
            }
        }
        // Modifiers are checked by store, not an explicit literal cast (which
        // would silently truncate a varchar before assignment can reject it).
        var hint = TypeDescriptor(target.type)
        // Interval qualifiers affect the interpretation of an assigned string
        // itself ("2:03" MINUTE TO SECOND), before ordinary storage rounding.
        if case .string = syntax.kind, target.type == .scalar(.interval) { hint.temporal = target.temporal }
        let expression: ResolvedExpression
        do { expression = try resolver.resolve(syntax, expected: hint) }
        catch var error as JedError {
            // A numeric literal's target range belongs to storage diagnostics;
            // it is not a string input conversion with a source cursor.
            if case .number = syntax.kind, error.code == "22003" {
                error.position = nil; error.locationDecided = true
            }
            throw error
        }
        guard admits(expression.type?.type, to: target.type) else {
            if case .record = expression.type?.type, case .composite = target.type {
                throw JedError("42846", "cannot cast type record to \(target.type.name)").at(assignmentPosition ?? syntax.expressionLocation)
            }
            throw JedError("42804", "expression of type \(expression.type?.type.name ?? "unknown") cannot be assigned to \(target.type.name)").at(assignmentPosition ?? syntax.expressionLocation).hinted(ErrorHints.assignment)
        }
        return expression
    }

    /// The registered cast an assignment of `source` into `target` calls, if any
    /// (host-types.md §5.2), as ContainerCasts.cast selects it.
    static func registeredCast(from source: TypeDescriptor?, to target: TypeDescriptor, context: ScalarCasts.Context) -> HostCast? {
        guard let source, source.type != target.type, let hosts = context.hosts ?? HostScope.registry, !hosts.casts.isEmpty else { return nil }
        if case .scalar(let old) = source.type, case .scalar(let new) = target.type, TypeRules.hasBuiltinCast(from: old, to: new) { return nil }
        return hosts.cast(from: source.type, to: target.type, admitting: .assignment)
    }
    static func store(_ value: SQLValue, expression: ResolvedExpression, to target: TypeDescriptor,
                      context: ExpressionContext) throws -> SQLValue {
        if value.isNull { return .null }
        if case .row(let children) = expression.node, case .composite(let values) = value,
           let fields = TypeRules.fields(target.type), fields.count == children.count, values.count == fields.count {
            return .composite(try fields.indices.map {
                if values[$0].isNull && fields[$0].notNull { throw JedError("23502", "null value in composite field \(fields[$0].name)").withColumn(fields[$0].name) }
                return try store(values[$0], expression: children[$0], to: fields[$0].descriptor, context: context)
            })
        }
        guard let source = expression.type else { return .null }
        return try ContainerCasts.cast(value, from: source, to: target, mode: .assignment, context: context.scalar, growth: false)
    }

    /// INSERT's literal-field ROW/ARRAY constructors are the historical literal
    /// slot path: they incur no operator charge. General expressions still do.
    static func literalSlot(_ expression: ResolvedExpression) -> Bool {
        switch expression.node {
        case .constant, .parameter: return true
        case .row(let fields), .array(let fields, _): return fields.allSatisfy(literalSlot)
        default: return false
        }
    }
    static func evaluateSlot(_ expression: ResolvedExpression, context: ExpressionContext) throws -> SQLValue {
        if literalSlot(expression) {
            switch expression.node {
            case .row(let fields): return .composite(try fields.map { try evaluateSlot($0, context: context) })
            case .array(let fields, let nested):
                return try ArrayFunctions.construct(fields.map { try evaluateSlot($0, context: context) }, nested: nested, constant: true)
            default: break
            }
        }
        return try context.evaluate(expression)
    }
}
