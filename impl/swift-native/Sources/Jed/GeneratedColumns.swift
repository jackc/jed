/// Stored generated columns (spec/design/generated-columns.md). A generated
/// column holds its expression's value over the other columns of its row; it
/// has no default. INSERT computes every generated column after the base row
/// and before NOT NULL/CHECK; an UPDATE recomputes those whose expression reads
/// a SET target.
internal enum GeneratedColumns {
    /// The structural pre-walk (§2 step 1), as for CHECK.
    static func validate(_ expression: SQLExpression) throws {
        var pending = [expression]
        while let expression = pending.popLast() {
            switch expression.kind {
            case .parameter(let index): throw JedError("42P02", "there is no parameter $\(index)")
            case .scalarQuery, .arrayQuery, .exists, .memberQuery, .quantifiedQuery:
                throw JedError("0A000", "cannot use subquery in column generation expression")
            case .call(let call):
                if call.over != nil || call.overName != nil {
                    throw JedError("42P20", "window functions are not allowed in column generation expressions")
                }
                let name = call.name.description
                if AggregatePlan.isHostAggregate(call) || GeneratedSpec.functions.contains(where: { $0.name == name && $0.kind == "aggregate" }) {
                    throw JedError("42803", "aggregate functions are not allowed in column generation expressions")
                }
                if GeneratedSpec.functions.contains(where: { $0.name == name && $0.kind == "set_returning" }) {
                    throw JedError("0A000", "set-returning functions are not allowed in column generation expressions")
                }
            default: break
            }
            pending.append(contentsOf: CatalogExpressionPolicy.children(expression).reversed())
        }
    }

    /// Admits a generation expression for column `ordinal` of `table` (whose
    /// columns are all declared) and returns its canonical stored text.
    static func admit(_ syntax: SQLExpression, ordinal: Int, table: CatalogTable, generated: Set<Int>,
                      target: TypeDescriptor, resolver: ExpressionResolver, environment: Environment,
                      source: SQLText) throws -> CatalogExpression {
        try validate(syntax)
        let saved = resolver.referencedColumns, savedExpands = resolver.expandsVirtual
        resolver.referencedColumns = []; resolver.expandsVirtual = false
        defer { resolver.referencedColumns = saved; resolver.expandsVirtual = savedExpands }
        let resolved: ResolvedExpression
        do { resolved = try AssignmentValues.resolve(syntax, to: target, resolver: resolver) }
        catch let error as JedError where error.code == "42804" && resolver.referencedColumns.isDisjoint(with: generated) {
            let name = table.columns[ordinal].name
            throw JedError("42804", "column \"\(name)\" is of type \(target.type.name) but default expression is of type \(error.message.split(separator: " ").dropFirst(3).first.map(String.init) ?? "unknown")")
                .hinted("You will need to rewrite or cast the expression.")
        }
        if let column = resolver.referencedColumns.intersection(generated).min() {
            throw JedError("42P17", "cannot use generated column \"\(table.columns[column].name)\" in column generation expression")
                .detailed("A generated column cannot reference another generated column.")
        }
        let facts: IndexDependencies.Facts
        do { facts = try IndexDependencies.resolve([resolved], environment: environment) }
        catch let error as JedError where error.code == "42P17" { throw JedError("42P17", "generation expression is not immutable") }
        if table.columns[ordinal].generatedVirtual {
            if !facts.hosts.isEmpty {
                throw JedError("0A000", "generation expression uses user-defined function")
                    .detailed("Virtual generated columns that make use of user-defined functions are not yet supported.")
            }
            if try usesUserType(syntax, table: table, resolver: resolver) {
                throw JedError("0A000", "generation expression uses user-defined type").detailed(userTypeDetail)
            }
        }
        guard facts.zones.isEmpty, !facts.dynamicZones else {
            throw JedError("0A000", "timezone-dependent column generation expressions are not supported")
        }
        var stored = try CatalogSQL.expression(syntax, source: source)
        stored.hosts = facts.hosts
        return stored
    }

    static let userTypeDetail = "Virtual generated columns that make use of user-defined types are not yet supported."

    /// §2.1: a virtual column's declared type may not be (or contain) a
    /// user-defined type.
    static func checkVirtualType(_ name: SQLText, _ descriptor: TypeDescriptor, types: TypeNamespace) throws {
        if descriptor.domain != nil { throw JedError("0A000", "virtual generated column \"\(name)\" cannot have a domain type") }
        try checkVirtualType(name, descriptor.type)
    }
    private static func checkVirtualType(_ name: SQLText, _ type: SQLType) throws {
        switch type {
        case .composite(let composite):
            for field in composite.fields {
                if field.descriptor.domain != nil { throw JedError("0A000", "virtual generated column \"\(field.name)\" cannot have a domain type") }
                try checkVirtualType(field.name, field.descriptor.type)
            }
        case .array(let element), .range(let element): try checkVirtualType(name, element)
        default: break
        }
        switch type {
        case .composite, .enumType:
            throw JedError("0A000", "virtual generated column \"\(name)\" cannot have a user-defined type").detailed(userTypeDetail)
        default: break
        }
    }
    static func userDefined(_ descriptor: TypeDescriptor) -> Bool {
        if descriptor.domain != nil { return true }
        var type = descriptor.type
        while case .array(let element) = type { type = element }
        switch type { case .composite, .enumType: return true; default: return false }
    }
    /// §2.3 step 5's type walk over the expression's syntax.
    static func usesUserType(_ syntax: SQLExpression, table: CatalogTable, resolver: ExpressionResolver) throws -> Bool {
        var pending = [syntax]
        while let expression = pending.popLast() {
            switch expression.kind {
            case .column(_, let name):
                if let column = resolver.columns.first(where: { $0.name == name }), userDefined(column.type) { return true }
            case .cast(_, let type), .typedString(let type, _):
                if let descriptor = try? TypeRules.resolve(type, composites: resolver.composites), userDefined(descriptor) { return true }
            default: break
            }
            pending.append(contentsOf: CatalogExpressionPolicy.children(expression))
        }
        return false
    }

    /// One generated column of a write target, resolved for computation.
    struct Plan {
        let column: Int
        /// nil when the stored text cannot be parsed: computing it is XX003.
        let expression: ResolvedExpression?
        let references: Set<Int>
    }

    /// The target's generated columns in column order. `columns` is the
    /// resolver scope of the target's physical row.
    static func plans(_ relation: MutationExecutor.Relation, resolver: ExpressionResolver) throws -> [Plan] {
        var output: [Plan] = []
        let old = resolver.columns, references = resolver.referencedColumns
        resolver.columns = relation.columns(physical: true)
        defer { resolver.columns = old; resolver.referencedColumns = references }
        let saveExpands = resolver.expandsVirtual
        resolver.expandsVirtual = false
        defer { resolver.expandsVirtual = saveExpands }
        for (column, definition) in relation.table.columns.enumerated() {
            guard let generated = definition.generated, !definition.generatedVirtual else { continue }
            if let environment = HostScope.environment {
                try StoredExpressionDependencies.validateTypes(generated.hosts, environment: environment)
            }
            guard let syntax = generated.parsed else {
                output.append(Plan(column: column, expression: nil, references: [])); continue
            }
            resolver.referencedColumns = []
            let expression = try StoredExpressionDependencies.bound(generated.hosts) { try AssignmentValues.resolve(syntax, to: relation.types[column], resolver: resolver) }
            if let environment = HostScope.environment {
                try StoredExpressionDependencies.validateHosts(generated.hosts, expressions: [expression], environment: environment)
            }
            output.append(Plan(column: column, expression: expression, references: resolver.referencedColumns))
        }
        return output
    }

    /// The generated columns an UPDATE recomputes: those reading a SET target.
    static func recomputed(_ plans: [Plan], assigned: Set<Int>) -> [Plan] {
        plans.filter { $0.expression == nil || !$0.references.isDisjoint(with: assigned) }
    }

    /// Computes `plans` over `values` in column order (§3.1 step 2): each is
    /// evaluated over the row and coerced to its column's type and typmod.
    static func compute(_ plans: [Plan], values: inout [SQLValue], relation: MutationExecutor.Relation,
                        context: ExpressionContext) throws {
        guard !plans.isEmpty else { return }
        let row = values
        var current = context; current.column = { row[$0] }
        for plan in plans {
            guard let expression = plan.expression else { throw JedError("XX003", "stored generation expression cannot be parsed") }
            try context.meter.checkpoint()
            let value = try current.evaluate(expression)
            values[plan.column] = try relation.coerce(value, expression: expression, column: plan.column, context: context)
        }
    }

    /// A foreign key whose referencing columns include a generated column may
    /// not have an action that writes them (§2): CASCADE/SET NULL/SET DEFAULT
    /// on update, SET NULL/SET DEFAULT on delete (codes 2, 3, 4).
    static func validateForeignKey(_ columns: [Int], table: CatalogTable, onDelete: UInt8, onUpdate: UInt8) throws {
        guard columns.contains(where: { table.columns[$0].generated != nil }) else { return }
        if onUpdate >= 2 { throw JedError("42601", "invalid ON UPDATE action for foreign key constraint containing generated column") }
        if onDelete >= 3 { throw JedError("42601", "invalid ON DELETE action for foreign key constraint containing generated column") }
    }

    /// 428C9 for an explicit INSERT value into a generated column.
    static func insertError(_ name: SQLText) -> JedError {
        JedError("428C9", "cannot insert a non-DEFAULT value into column \"\(name)\"").detailed("Column \"\(name)\" is a generated column.")
    }
    /// 428C9 for an UPDATE assignment of a generated column.
    static func updateError(_ name: SQLText) -> JedError {
        JedError("428C9", "column \"\(name)\" can only be updated to DEFAULT").detailed("Column \"\(name)\" is a generated column.")
    }
}
