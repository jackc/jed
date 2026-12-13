/// Domain check plans (domain.md §3): built per statement from the catalog of
/// the statement's snapshot, applied at every assignment site (§4).
internal final class DomainCheckPlan: @unchecked Sendable {
    struct Check {
        let name: SQLText
        let expression: ResolvedExpression
    }
    enum Kind {
        /// `Direct(d)`: the outermost domain's name, its chain's NOT NULL and
        /// checks (innermost level first), and the innermost base's plan.
        case domain(name: SQLText, notNull: Bool, checks: [Check], base: DomainCheckPlan?)
        case elements(DomainCheckPlan)
        case fields([(Int, DomainCheckPlan)])
    }
    let kind: Kind
    init(_ kind: Kind) { self.kind = kind }

    func apply(_ value: SQLValue, context: ExpressionContext) throws {
        switch kind {
        case .domain(let name, let notNull, let checks, let base):
            if let base, !value.isNull { try base.apply(value, context: context) }
            if notNull && value.isNull {
                throw JedError("23502", "domain \(name) does not allow null values").dataType(name)
            }
            guard !checks.isEmpty else { return }
            var row = context
            row.column = { _ in value }
            for check in checks {
                if case .boolean(false) = try row.evaluate(check.expression) {
                    throw JedError("23514", "value for domain \(name) violates check constraint \"\(check.name)\"")
                        .dataType(name).constraint(check.name)
                }
            }
        case .elements(let plan):
            guard case .array(let array) = value else { return }
            for element in array.elements { try plan.apply(element, context: context) }
        case .fields(let plans):
            guard case .composite(let fields) = value else { return }
            for (index, plan) in plans where fields.indices.contains(index) { try plan.apply(fields[index], context: context) }
        }
    }
}

internal enum DomainChecks {
    static let maximumDepth = 32

    /// Whether a type has any domain in it: a use, or a composite field or
    /// array element reaching one.
    static func involved(_ descriptor: TypeDescriptor) -> Bool {
        if descriptor.domain != nil { return true }
        switch descriptor.type {
        case .composite(let composite): return composite.fields.contains { involved($0.descriptor) }
        case .array(let element): return involved(TypeDescriptor(element))
        default: return false
        }
    }
}

extension ExpressionResolver {
    /// The check plan of a declaration (domain.md §3); nil when nothing in it
    /// is a domain.
    func domainPlan(_ descriptor: TypeDescriptor) throws -> DomainCheckPlan? {
        switch descriptor.domain {
        case .element(let name):
            guard case .array(let inner) = descriptor.type else { return nil }
            var element = ContainerText.elementDescriptor(descriptor, element: inner); element.domain = .direct(name)
            return try domainPlan(element).map { DomainCheckPlan(.elements($0)) }
        case .direct(let outer):
            var chain: [DomainType] = [], current = outer
            while true {
                guard let domain = composites.domains[current] else { throw JedError("42704", "type \"\(current)\" does not exist") }
                chain.append(domain)
                guard chain.count <= composites.domains.count else { throw JedError.corruption("domain \(outer) has a cyclic base") }
                guard let base = domain.baseDomain else { break }
                current = base
            }
            let innermost = chain.last!
            var base = innermost.erased
            base.domain = innermost.elementDomain.map { .element($0) }
            let basePlan = try domainPlan(base)
            var checks: [DomainCheckPlan.Check] = []
            for domain in chain.reversed() {
                for check in domain.checks { checks.append(.init(name: check.name, expression: try compileDomainCheck(domain, check))) }
            }
            return DomainCheckPlan(.domain(name: outer, notNull: chain.contains { $0.notNull != nil }, checks: checks, base: basePlan))
        case nil:
            switch descriptor.type {
            case .composite(let composite):
                var plans: [(Int, DomainCheckPlan)] = []
                for (index, field) in composite.fields.enumerated() {
                    if let plan = try domainPlan(field.descriptor) { plans.append((index, plan)) }
                }
                return plans.isEmpty ? nil : DomainCheckPlan(.fields(plans))
            case .array(let element):
                guard case .composite = element else { return nil }
                return try domainPlan(TypeDescriptor(element)).map { DomainCheckPlan(.elements($0)) }
            default: return nil
            }
        }
    }

    /// The one-column scope a domain check resolves against: `value`, of the
    /// domain's erased base type, with no relation label.
    func domainScope(_ domain: DomainType) -> ExpressionResolver {
        var type = domain.erased
        type.domain = nil
        let column = ExpressionColumn(name: SQLText(validatedUTF8: Array("value".utf8)), qualifier: nil, type: type, index: 0)
        let child = ExpressionResolver(columns: [column], composites: composites, scalar: scalar)
        child.hostFunctions = hostFunctions; child.unicode = unicode
        child.domainPlanDepth = domainPlanDepth
        return child
    }

    private func compileDomainCheck(_ domain: DomainType, _ check: DomainType.Check) throws -> ResolvedExpression {
        guard let syntax = check.expression.parsed else {
            throw JedError("XX003", "check constraint \"\(check.name)\" of domain \"\(domain.name)\" cannot be parsed")
        }
        guard domainPlanDepth < DomainChecks.maximumDepth else {
            throw JedError("54001", "domain check plans nest more than \(DomainChecks.maximumDepth) levels deep")
        }
        if let environment = HostScope.environment {
            try StoredExpressionDependencies.validateTypes(check.expression.hosts, environment: environment)
        }
        let child = domainScope(domain)
        child.domainPlanDepth = domainPlanDepth + 1
        let resolved = try StoredExpressionDependencies.bound(check.expression.hosts) { try child.resolve(syntax, expected: TypeDescriptor(.scalar(.boolean))) }
        if let environment = HostScope.environment {
            try StoredExpressionDependencies.validateHosts(check.expression.hosts, expressions: [resolved], environment: environment)
        }
        return resolved
    }
}

extension JedError {
    func dataType(_ name: SQLText) -> JedError { var result = self; result.dataTypeName = name.description; return result }
    func constraint(_ name: SQLText) -> JedError { var result = self; result.constraintName = name.description; return result }
}

/// Lazily built per-column plans for a mutation target.
internal final class DomainPlanCache: @unchecked Sendable {
    private var plans: [Int: DomainCheckPlan?] = [:]
    func plan(_ column: Int, type: TypeDescriptor, namespace: TypeNamespace, context: ExpressionContext) throws -> DomainCheckPlan? {
        if let cached = plans[column] { return cached }
        guard DomainChecks.involved(type) else { plans[column] = .some(nil); return nil }
        let resolver = ExpressionResolver(columns: [], composites: namespace, scalar: context.scalar)
        resolver.hostFunctions = HostScope.environment?.signatures ?? []
        resolver.unicode = context.functions.unicode
        let plan = try resolver.domainPlan(type)
        plans[column] = .some(plan)
        return plan
    }
}
