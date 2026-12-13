/// A recursive binding has one immutable anchor and one term. The term's
/// reference is non-owning; the enclosing WITH owns their common binding.
internal struct RecursiveCTEPlan {
    let term: SelectPlan
    let all: Bool
    let augmentation: RecursiveColumns?
    var expressions: [ResolvedExpression] {
        term.expressions + (augmentation.map { $0.anchor + $0.recursive + ($0.filter.map { [$0] } ?? []) } ?? [])
    }

    struct Shape {
        let anchor: SQLQuery
        let term: SQLQuery
        let all: Bool
        let label: SQLText
    }
    static func unwrap(_ query: SQLQuery) -> SQLQuery {
        if case .nested(let inner) = query.body, query.orderBy.isEmpty, query.limit == nil, query.offset == nil { return unwrap(inner) }
        return query
    }
    static func analyze(_ query: SQLQuery, name: SQLText, augmented: Bool) throws -> Shape? {
        guard count(query, name: name) > 0 else { return nil }
        let query = unwrap(query)
        guard case .set("union", let all, let lhs, let rhs) = query.body else {
            throw JedError("42P19", "recursive query \"\(name)\" does not have the form non-recursive-term UNION [ALL] recursive-term")
        }
        guard query.orderBy.isEmpty else { throw JedError("0A000", "ORDER BY in a recursive query is not implemented") }
        guard query.limit == nil, query.offset == nil else { throw JedError("0A000", "LIMIT in a recursive query is not implemented") }
        // PostgreSQL's checkWellFormedRecursion: one context-carrying walk per
        // term (recursive-cte.md §6).
        var anchorWalk = RecursionWalk(name: name)
        try anchorWalk.query(lhs, .nonRecursiveTerm, shadowed: false)
        let anchor = unwrap(lhs), term = unwrap(rhs)
        if augmented {
            if case .set = anchor.body { throw JedError("0A000", "with a SEARCH or CYCLE clause, the left side of the UNION must be a SELECT") }
            if case .set = term.body { throw JedError("42601", "with a SEARCH or CYCLE clause, the right side of the UNION must be a SELECT") }
        }
        var walk = RecursionWalk(name: name)
        try walk.query(rhs, .ok, shadowed: false)
        if walk.aggregateLevel { throw JedError("42P19", "aggregate functions are not allowed in a recursive query's recursive term") }
        var label = name
        if augmented {
            guard let found = searchCycleLabel(term, name: name) else {
                throw JedError("0A000", "with a SEARCH or CYCLE clause, the recursive reference to WITH query \"\(name)\" must be at the top level of its right-hand SELECT")
            }
            label = found
        }
        return Shape(anchor: anchor, term: term, all: all, label: label)
    }
    /// The label of the self-reference of a SEARCH / CYCLE term: a relation of
    /// the term SELECT's own FROM / JOIN list, possibly under a WITH that does
    /// not shadow the name (recursive-cte.md §9).
    static func searchCycleLabel(_ term: SQLQuery, name: SQLText) -> SQLText? {
        switch term.body {
        case .select(let select):
            func relations(_ input: SQLFrom) -> [SQLFrom] {
                var own: [SQLFrom]
                if case .joined(let inner) = input.source { own = relations(inner) } else { own = [input] }
                for join in input.joins { own += relations(join.right) }
                return own
            }
            for item in select.from.flatMap(relations) {
                if case .table(let table) = item.source, table.database == nil, table.name == name { return item.alias ?? name }
            }
            return nil
        case .with(let clause, let body):
            if clause.bindings.contains(where: { $0.name == name }) { return nil }
            return searchCycleLabel(body, name: name)
        case .nested(let inner) where term.orderBy.isEmpty && term.limit == nil && term.offset == nil:
            return searchCycleLabel(inner, name: name)
        default: return nil
        }
    }
    /// A RECURSIVE list's planning order: PostgreSQL's topological sort, so a
    /// CTE may read one declared after it; a cycle is 0A000 (recursive-cte.md §3).
    static func order(_ bindings: [SQLCTE]) throws -> [Int] {
        var dependencies: [Set<Int>] = bindings.indices.map { index in
            let names = CTEReferenceCounts.count(bindings[index].body)
            var result: Set<Int> = []
            for (other, binding) in bindings.enumerated() where other != index && names[binding.name, default: 0] > 0 {
                result.insert(other)
            }
            return result
        }
        var order = Array(bindings.indices)
        for position in order.indices {
            guard let found = order[position...].firstIndex(where: { dependencies[$0].isEmpty }) else {
                throw JedError("0A000", "mutual recursion between WITH items is not implemented")
            }
            order.swapAt(position, found)
            let done = order[position]
            for other in order[(position + 1)...] { dependencies[other].remove(done) }
        }
        return order
    }
    /// PostgreSQL's checkWellFormedRecursionWalker (recursive-cte.md §6).
    struct RecursionWalk {
        enum Context { case ok, nonRecursiveTerm, sublink, outerJoin, intersect, except }
        let name: SQLText
        var references = 0
        var aggregateLevel = false
        init(name: SQLText) { self.name = name }
        func error(_ context: Context) -> JedError {
            let place: String
            switch context {
            case .nonRecursiveTerm: place = "within its non-recursive term"
            case .sublink: place = "within a subquery"
            case .outerJoin: place = "within an outer join"
            case .intersect: place = "within INTERSECT"
            case .except: place = "within EXCEPT"
            case .ok: place = "more than once"
            }
            return JedError("42P19", "recursive reference to query \"\(name)\" must not appear \(place)")
        }
        mutating func query(_ input: SQLQuery, _ context: Context, shadowed: Bool) throws {
            if shadowed { return }
            switch input.body {
            case .select(let select): try self.select(select, context)
            case .values(let rows): for value in rows.flatMap({ $0 }) { try expression(value) }
            case .nested(let inner): try query(inner, context, shadowed: false)
            case .set(let operation, let all, let a, let b):
                var left = context, right = context
                if context == .ok {
                    if operation == "intersect" && all { left = .intersect; right = .intersect }
                    else if operation == "except" && all { left = .except; right = .except }
                    else if operation == "except" { right = .except }
                }
                try query(a, left, shadowed: false); try query(b, right, shadowed: false)
            case .with(let clause, let body):
                var hidden = clause.recursive && clause.bindings.contains { $0.name == name }
                for binding in clause.bindings {
                    if let body = binding.body.queryBody { try query(body, context, shadowed: hidden) }
                    else if !hidden, CTEReferenceCounts.count(binding.body)[name, default: 0] > 0 { throw error(.sublink) }
                    if binding.name == name { hidden = true }
                }
                try query(body, context, shadowed: hidden)
            }
            for term in input.orderBy { try expression(term.expression) }
        }
        mutating func select(_ select: SQLSelect, _ context: Context) throws {
            for item in select.items { if let value = item.expression { try expression(value) } }
            let aggregate = (select.items.compactMap(\.expression) + (select.having.map { [$0] } ?? [])).contains(where: AggregateQueryPlan.containsAggregate)
            func from(_ input: SQLFrom, joins: Int, _ context: Context) throws {
                guard joins > 0 else {
                    switch input.source {
                    case .table(let table):
                        guard table.database == nil, table.name == name else { return }
                        guard context == .ok else { throw error(context) }
                        references += 1
                        guard references == 1 else { throw error(.ok) }
                        aggregateLevel = aggregate
                    case .joined(let inner): try from(inner, joins: inner.joins.count, context)
                    case .query(let value): try query(value, context, shadowed: false)
                    case .function(let value): try expression(value)
                    case .jsonTable(let table): for value in [table.context, table.path] + table.passing.map(\.value) { try expression(value) }
                    }
                    return
                }
                let join = input.joins[joins - 1]
                var left = context, right = context
                if context == .ok {
                    switch join.kind {
                    case "left": right = .outerJoin
                    case "right": left = .outerJoin
                    case "full": left = .outerJoin; right = .outerJoin
                    default: break
                    }
                }
                try from(input, joins: joins - 1, left)
                try from(join.right, joins: join.right.joins.count, right)
                if let condition = join.condition { try expression(condition) }
            }
            for input in select.from { try from(input, joins: input.joins.count, context) }
            let rest = [select.predicate].compactMap { $0 } + select.grouping.flatMap(RecursiveCTEPlan.groupExpressions)
                + (select.having.map { [$0] } ?? []) + select.distinctOn + select.windows.flatMap { RecursiveCTEPlan.windowExpressions($0.definition) }
            for value in rest { try expression(value) }
        }
        func expression(_ value: SQLExpression) throws {
            if RecursiveCTEPlan.count(value, name: name) > 0 { throw error(.sublink) }
        }
    }
    static func groupExpressions(_ value: SQLGroup) -> [SQLExpression] {
        switch value { case .set(let values): values; case .rollup(let values), .cube(let values), .sets(let values): values.flatMap(groupExpressions) }
    }
    static func expressions(_ select: SQLSelect) -> [SQLExpression] {
        func group(_ value: SQLGroup) -> [SQLExpression] {
            switch value { case .set(let values): values; case .rollup(let values), .cube(let values), .sets(let values): values.flatMap(group) }
        }
        func joins(_ input: SQLFrom) -> [SQLExpression] {
            let nested: [SQLExpression]
            if case .joined(let inner) = input.source { nested = joins(inner) } else { nested = [] }
            return nested + input.joins.flatMap { ($0.condition.map { [$0] } ?? []) + joins($0.right) }
        }
        return select.items.compactMap(\.expression) + [select.predicate, select.having].compactMap { $0 }
            + select.grouping.flatMap(group) + select.distinctOn + select.from.flatMap(joins)
            + select.windows.flatMap { windowExpressions($0.definition) }
    }
    static func windowExpressions(_ window: SQLWindow) -> [SQLExpression] {
        var result = window.partitionBy + window.orderBy.map(\.expression)
        if let frame = window.frame {
            if case .offset(let expression, _) = frame.start { result.append(expression) }
            if case .offset(let expression, _)? = frame.end { result.append(expression) }
        }
        return result
    }
    static func count(_ expression: SQLExpression, name: SQLText) -> Int {
        let nested: Int
        switch expression.kind {
        case .scalarQuery(let query), .arrayQuery(let query), .exists(let query): nested = count(query, name: name)
        case .memberQuery(let child, let query, _), .quantifiedQuery(_, let child, _, let query):
            return count(child, name: name) + count(query, name: name)
        default: nested = 0
        }
        var children = CatalogExpressionPolicy.children(expression)
        if case .call(let call) = expression.kind, let over = call.over { children += windowExpressions(over) }
        return nested + children.reduce(0) { $0 + count($1, name: name) }
    }
    static func count(_ query: SQLQuery, name: SQLText) -> Int {
        func from(_ input: SQLFrom) -> Int {
            let own: Int
            switch input.source {
            case .table(let table): own = table.database == nil && table.name == name ? 1 : 0
            case .query(let query): own = count(query, name: name)
            case .function(let expression): own = count(expression, name: name)
            case .joined(let inner): own = from(inner)
            case .jsonTable(let table): own = ([table.context, table.path] + table.passing.map(\.value)).reduce(0) { $0 + count($1, name: name) }
            }
            return own + input.joins.reduce(0) { $0 + from($1.right) }
        }
        let own: Int
        switch query.body {
        case .select(let select): own = select.from.reduce(0) { $0 + from($1) } + expressions(select).reduce(0) { $0 + count($1, name: name) }
        case .values(let rows): own = rows.flatMap { $0 }.reduce(0) { $0 + count($1, name: name) }
        case .set(_, _, let a, let b): own = count(a, name: name) + count(b, name: name)
        case .nested(let query): own = count(query, name: name)
        case .with(let clause, let body):
            var visible = true, total = 0
            for binding in clause.bindings {
                if binding.name == name && clause.recursive { visible = false }
                if visible, let query = binding.body.queryBody { total += count(query, name: name) }
                if binding.name == name { visible = false }
            }
            own = total + (visible ? count(body, name: name) : 0)
        }
        return own + query.orderBy.reduce(0) { $0 + count($1.expression, name: name) }
    }
    static func checkColumns(anchor: SelectPlan, term: SelectPlan, all: Bool, carried: Int) throws {
        guard term.columns.count == anchor.columns.count + carried else { throw JedError("42601", "each UNION query must have the same number of columns") }
        for index in anchor.columns.indices {
            let a = anchor.projections[index], b = term.projections[index]
            // No common type: a set operation's right operand's column (§10.2).
            let common: SQLType?
            do { common = try TypeRules.common(a.type?.type, b.type?.type) }
            catch let error as JedError { throw error.at(b.location) }
            guard common == a.type?.type else { throw JedError("42804", "recursive term widens its anchor column type").hinted(ErrorHints.recursiveType).at(a.location) }
            if let type = a.type, type.decimal != nil || type.textLimit != nil || type.temporal != nil {
                guard type.decimal == b.type?.decimal, type.textLimit == b.type?.textLimit, type.temporal == b.type?.temporal else {
                    throw JedError("42804", "recursive term changes its anchor column type modifier").hinted(ErrorHints.recursiveType).at(a.location)
                }
            }
            if !all { try TypeRules.comparable(common, common) }
            if ExpressionCollation.collatable(common) {
                let first = try ExpressionCollation.derive(a), combined = try ExpressionCollation.combine([a, b])
                if !all { _ = try combined.orderingName() }
                func identity(_ value: CollationDerivation) -> CollationDerivation {
                    value == .none ? .implicit(SQLText(validatedUTF8: [67])) : value.asColumn
                }
                guard identity(first) == identity(combined) else { throw JedError("42P21", "recursive term changes its anchor column collation").hinted(ErrorHints.recursiveCollation).at(a.location) }
            }
        }
    }
}

/// SEARCH and CYCLE are ordinary resolved expression trees over a synthetic
/// row. Their existing operators and growth kernels own all evaluation charges.
internal struct RecursiveColumns {
    let names: [SQLText]
    let anchor: [ResolvedExpression]
    let recursive: [ResolvedExpression]
    let filter: ResolvedExpression?
    static let span = SQLSourceSpan(byteStart: 0, byteEnd: 0, position: 1)
    static func expression(_ kind: SQLExpression.Kind) -> SQLExpression { SQLExpression(kind: kind, span: span, position: 1) }
    static func text(_ value: String) -> SQLText { SQLText(validatedUTF8: Array(value.utf8)) }
    static func column(_ index: Int) -> SQLExpression { expression(.column(qualifier: nil, name: text("*recursive\(index)*"))) }
    static func integer(_ value: Int) -> SQLExpression { expression(.number(String(value))) }
    static func binary(_ op: String, _ a: SQLExpression, _ b: SQLExpression) -> SQLExpression { expression(.binary(op, a, b)) }
    struct Marks { let value: SQLExpression; let fallback: SQLExpression; let type: TypeDescriptor; let fallbackType: TypeDescriptor? }
    static func marks(_ syntax: SQLCycle?, resolver: ExpressionResolver) throws -> Marks? {
        guard let syntax else { return nil }
        var value = syntax.markValue ?? expression(.boolean(true)), fallback = syntax.defaultValue ?? expression(.boolean(false))
        let a = try resolver.resolve(value), b = try resolver.resolve(fallback)
        func adopt(_ syntax: SQLExpression, other: TypeDescriptor?) -> SQLExpression {
            if case .string(let text) = syntax.kind, let other, case .scalar(let scalar) = other.type, scalar != .text {
                return expression(.typedString(SQLTypeSyntax(name: Self.text(scalar.name), span: span), text))
            }
            return syntax
        }
        value = adopt(value, other: b.type); fallback = adopt(fallback, other: a.type)
        let left = try resolver.resolve(value), right = try resolver.resolve(fallback)
        let type = TypeDescriptor(try TypeRules.common(left.type?.type, right.type?.type) ?? .scalar(.text))
        try TypeRules.comparable(type.type, type.type)
        return Marks(value: value, fallback: fallback, type: type, fallbackType: right.type)
    }
    static func resolve(_ syntax: SQLCTE, columns: [ResultColumn], marks: Marks?, resolver: ExpressionResolver) throws -> Self? {
        guard syntax.search != nil || syntax.cycle != nil else { return nil }
        func indices(_ names: [SQLText]) throws -> [Int] {
            var seen: Set<SQLText> = []
            return try names.map { name in
                guard let index = columns.firstIndex(where: { $0.name == name }) else { throw JedError("42601", "SEARCH or CYCLE column is not in the WITH output") }
                guard seen.insert(name).inserted else { throw JedError("42701", "SEARCH or CYCLE column is repeated") }
                return index
            }
        }
        let searchIndices = try syntax.search.map { try indices($0.columns) }
        let cycleIndices = try syntax.cycle.map { try indices($0.columns) }
        let names = (syntax.search.map { [$0.output] } ?? []) + (syntax.cycle.map { [$0.mark, $0.path] } ?? [])
        guard Set(names).count == names.count, !names.contains(where: { name in columns.contains { $0.name == name } }) else {
            throw JedError("42601", "SEARCH and CYCLE output names must be new and distinct")
        }
        let old = resolver.columns
        defer { resolver.columns = old }
        resolver.columns = columns.enumerated().map { ExpressionColumn(name: text("*recursive\($0.offset)*"), qualifier: nil,
            type: $0.element.type ?? TypeDescriptor(.scalar(.text)), index: $0.offset) }
        func record(_ indices: [Int]) -> SQLExpression { expression(.row(indices.map(column))) }
        func path(_ indices: [Int]) -> SQLExpression { expression(.array([record(indices)])) }
        var initial: [SQLExpression] = [], next: [SQLExpression] = [], predicate: SQLExpression?
        if let search = syntax.search, let indices = searchIndices {
            let parent = column(columns.count + initial.count)
            if search.depthFirst {
                initial.append(path(indices)); next.append(binary("||", parent, path(indices)))
            } else {
                initial.append(expression(.row([integer(0)] + indices.map(column))))
                let depth = binary("+", expression(.field(parent, text("f1"))), integer(1))
                next.append(expression(.row([depth] + indices.map(column))))
            }
        }
        if let indices = cycleIndices, let marks {
            let mark = column(columns.count + initial.count), parent = column(columns.count + initial.count + 1)
            var fallback = marks.fallback
            if let source = marks.fallbackType, source.type != marks.type.type {
                fallback = expression(.cast(fallback, SQLTypeSyntax(name: text(marks.type.type.name), span: span)))
            }
            initial += [fallback, path(indices)]
            let found = expression(.quantified("=", record(indices), all: false, parent))
            next.append(expression(.conditional(operand: nil, arms: [SQLCaseArm(condition: found, result: marks.value)], fallback: marks.fallback)))
            next.append(binary("||", parent, path(indices)))
            predicate = binary("<>", mark, marks.value)
        }
        let markIndex = syntax.search == nil ? 0 : 1
        let first = try initial.enumerated().map { index, expression in
            try resolver.resolve(expression, expected: marks != nil && index == markIndex ? marks?.type : nil)
        }
        for (index, output) in first.enumerated() {
            resolver.columns.append(ExpressionColumn(name: text("*recursive\(columns.count + index)*"), qualifier: nil,
                type: output.type ?? marks?.type ?? TypeDescriptor(.scalar(.text)), index: columns.count + index))
        }
        return RecursiveColumns(names: names, anchor: first, recursive: try next.map { try resolver.resolve($0) },
                                filter: try predicate.map { try resolver.resolve($0) })
    }
}
