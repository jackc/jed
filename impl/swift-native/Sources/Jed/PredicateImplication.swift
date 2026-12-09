/// The shared bounded implication procedure. Planning consumes no SQL cost;
/// explicit continuation frames keep a flat AND/OR tree off the Swift stack.
internal enum PredicateImplication {
    /// An inner partial index must not invent a NULL-extended outer-join row
    /// that survives WHERE. The join's own ON is sufficient by itself; a proof
    /// using WHERE also requires the specified syntactic NULL rejection test.
    static func inlAdmissible(on: ResolvedExpression?, whereFilter: ResolvedExpression?,
                              predicate: ResolvedExpression, columnOffset: Int = 0) -> Bool {
        if let on, implies([on], predicate: predicate, columnOffset: columnOffset) { return true }
        return rejectsNull(predicate) && implies([on, whereFilter].compactMap { $0 },
                                                predicate: predicate, columnOffset: columnOffset)
    }

    /// This recognizes only the frozen bare-column shapes from indexes.md
    /// section 9.1. Casts and otherwise strict functions do not add proofs.
    static func rejectsNull(_ predicate: ResolvedExpression) -> Bool {
        enum Step {
            case visit(ResolvedExpression)
            case conjunction(ResolvedExpression)
            case disjunction(ResolvedExpression)
        }
        func bare(_ expression: ResolvedExpression) -> Bool {
            if case .column = expression.node { return true }; return false
        }
        var pending: [Step] = [.visit(predicate)], result = false
        while let step = pending.popLast() {
            switch step {
            case .conjunction(let right):
                if !result { pending.append(.visit(right)) }
            case .disjunction(let right):
                if result { pending.append(.visit(right)) }
            case .visit(let expression):
                switch expression.node {
                case .binary("and", let left, let right, _):
                    pending.append(.conjunction(right)); pending.append(.visit(left))
                case .binary("or", let left, let right, _):
                    pending.append(.disjunction(right)); pending.append(.visit(left))
                case .inList(let items):
                    for item in items.dropFirst().reversed() { pending.append(.disjunction(item)) }
                    pending.append(.visit(items[0]))
                case .binary(let operation, let left, let right, _) where ["=", "<>", "<", "<=", ">", ">="].contains(operation):
                    result = bare(left) || bare(right)
                case .isNull(let child, true), .unary("not", let child): result = bare(child)
                case .column: result = true
                case .quantified(_, false, let child, _, _): result = bare(child)
                case .pattern(let pattern): result = bare(pattern.subject)
                default: result = false
                }
            }
        }
        return result
    }

    private struct Atom {
        let expression: ResolvedExpression
        let operation: String
        let value: SQLValue
        let collated: Bool
    }

    /// indexes.md §9.1: six mutually recursive procedures (four proving TRUE,
    /// two refuting), each consuming one step of a 10,000-step budget.
    private final class Prover {
        var steps = 10_000
        let offset: Int
        let parameter: (Int) -> SQLValue?
        init(offset: Int, parameter: @escaping (Int) -> SQLValue?) { self.offset = offset; self.parameter = parameter }
        /// A premise parameter is read only when the target mentions its operand.
        func reader(_ target: ResolvedExpression) -> Read {
            { operand, number in self.mentions(target, operand) ? self.parameter(number) : nil }
        }
        func mentions(_ p: ResolvedExpression, _ x: ResolvedExpression) -> Bool {
            if same(x, p) { return true }
            switch p.node {
            case .binary("and", let a, let b, _), .binary("or", let a, let b, _): return mentions(a, x) || mentions(b, x)
            case .inList(let items): return items.contains { mentions($0, x) }
            case .unary("not", let a): return mentions(a, x)
            case .binary(let op, let a, let b, _) where ["=", "<>", "<", "<=", ">", ">="].contains(op):
                return same(x, a) || same(x, b) || same(x, PredicateImplication.integerOperand(a)) || same(x, PredicateImplication.integerOperand(b))
            case .isNull(let a, _): return same(x, a)
            default: return false
            }
        }
        func tick() -> Bool { guard steps > 0 else { return false }; steps -= 1; return true }
        func same(_ a: ResolvedExpression, _ b: ResolvedExpression) -> Bool { PredicateImplication.same(a, b, offset: offset) }

        /// conj(W, P)
        func conj(_ ws: [ResolvedExpression], _ p: ResolvedExpression) -> Bool {
            guard tick() else { return false }
            if let (a, b) = boolean(p, "and") { return conj(ws, a) && conj(ws, b) }
            for w in ws where clause(w, p) { return true }
            if let ds = disjuncts(p) { return ds.contains { conj(ws, $0) } }
            if let q = negation(p) { return conjRefutes(ws, q) }
            return false
        }
        /// conj⁻(W, q)
        func conjRefutes(_ ws: [ResolvedExpression], _ q: ResolvedExpression) -> Bool {
            guard tick() else { return false }
            if let ds = disjuncts(q) { return ds.allSatisfy { conjRefutes(ws, $0) } }
            for w in ws where clauseRefutes(w, q) { return true }
            if let (a, b) = boolean(q, "and") { return conjRefutes(ws, a) || conjRefutes(ws, b) }
            if let r = negation(q) { return conj(ws, r) }
            return false
        }
        /// clause(w, p)
        func clause(_ w: ResolvedExpression, _ p: ResolvedExpression) -> Bool {
            guard tick() else { return false }
            if same(w, p) { return true }
            if let (a, b) = boolean(p, "and") { return clause(w, a) && clause(w, b) }
            if let ds = disjuncts(w) { return ds.allSatisfy { clause($0, p) } }
            if let (a, b) = boolean(w, "and") { return clause(a, p) || clause(b, p) }
            if let atoms = quantified(w, read: reader(p)) {
                guard !atoms.isEmpty else { return false }
                for atom in atoms where !implies(atom, p) { return false }
                return true
            }
            if let ds = disjuncts(p), ds.contains(where: { clause(w, $0) }) { return true }
            if let q = negation(p), clauseRefutes(w, q) { return true }
            guard let atom = atom(w, read: reader(p)) else { return false }
            return implies(atom, p)
        }
        /// atom(x op₁ c₁, p)
        func implies(_ x: Atom, _ p: ResolvedExpression) -> Bool {
            guard tick() else { return false }
            if let (a, b) = boolean(p, "and") { return implies(x, a) && implies(x, b) }
            if let ds = disjuncts(p) { return ds.contains { implies(x, $0) } }
            if case .isNull(let y, true) = p.node { return same(x.expression, y) }
            if let q = negation(p) { return refutes(x, q) }
            return compare(x, p, table: PredicateImplication.table)
        }
        /// clause⁻(w, q)
        func clauseRefutes(_ w: ResolvedExpression, _ q: ResolvedExpression) -> Bool {
            guard tick() else { return false }
            if let ds = disjuncts(q) { return ds.allSatisfy { clauseRefutes(w, $0) } }
            if let (a, b) = boolean(q, "and") { return clauseRefutes(w, a) || clauseRefutes(w, b) }
            if let (a, b) = boolean(w, "and") { return clauseRefutes(a, q) || clauseRefutes(b, q) }
            if let ds = disjuncts(w) { return ds.allSatisfy { clauseRefutes($0, q) } }
            if let r = negation(w), same(r, q) { return true }
            if case .isNull(let a, let x) = w.node, case .isNull(let b, let y) = q.node, x != y, same(a, b) { return true }
            if let atoms = quantified(w, read: reader(q)) {
                guard !atoms.isEmpty else { return false }
                for atom in atoms where !refutes(atom, q) { return false }
                return true
            }
            if let r = negation(q), clause(w, r) { return true }
            guard let atom = atom(w, read: reader(q)) else { return false }
            return refutes(atom, q)
        }
        /// atom⁻(x op₁ c₁, q)
        func refutes(_ x: Atom, _ q: ResolvedExpression) -> Bool {
            guard tick() else { return false }
            if let ds = disjuncts(q) { return ds.allSatisfy { refutes(x, $0) } }
            if let (a, b) = boolean(q, "and") { return refutes(x, a) || refutes(x, b) }
            if case .isNull(let y, false) = q.node { return same(x.expression, y) }
            if let r = negation(q) { return implies(x, r) }
            return compare(x, q, table: PredicateImplication.refutation)
        }
        /// The comparison step shared by atom and atom⁻.
        func compare(_ premise: Atom, _ p: ResolvedExpression, table: (String, String, Int) -> Bool) -> Bool {
            guard let wanted = atom(p), same(premise.expression, wanted.expression),
                  let order = PredicateImplication.compare(premise.value, wanted.value),
                  !(ordering(premise.operation) || ordering(wanted.operation)) || (!premise.collated && !wanted.collated) else { return false }
            return table(premise.operation, wanted.operation, order)
        }
    }

    static func implies(_ filters: [ResolvedExpression], predicate: ResolvedExpression, columnOffset: Int = 0,
                        parameter: @escaping (Int) -> SQLValue? = { _ in nil }) -> Bool {
        Prover(offset: columnOffset, parameter: parameter).conj(filters.flatMap { QueryEstimate.conjuncts($0) }, predicate)
    }
    private static func boolean(_ expression: ResolvedExpression, _ operation: String) -> (ResolvedExpression, ResolvedExpression)? {
        if case .binary(let op, let a, let b, _) = expression.node, op == operation { return (a, b) }; return nil
    }
    /// An OR's two sides, or an IN list's operands: the prover visits the
    /// list as an n-ary OR, one step per element (indexes.md §9.1, cost.md §7f).
    private static func disjuncts(_ expression: ResolvedExpression) -> [ResolvedExpression]? {
        if case .binary("or", let a, let b, _) = expression.node { return [a, b] }
        if case .inList(let items) = expression.node { return items }
        return nil
    }
    private static func negation(_ expression: ResolvedExpression) -> ResolvedExpression? {
        if case .unary("not", let child) = expression.node { return child }; return nil
    }
    private static func ordering(_ operation: String) -> Bool { ["<", "<=", ">", ">="].contains(operation) }
    /// Reads a premise parameter `$N` for the operand it is compared with; nil
    /// when it may not be read (the predicate does not mention the operand, or
    /// a probe frame hides the value). A bound NULL reads as `.null`.
    typealias Read = (_ operand: ResolvedExpression, _ number: Int) -> SQLValue?
    static func noParameters(_ operand: ResolvedExpression, _ number: Int) -> SQLValue? { nil }

    private static func provable(_ value: SQLValue) -> SQLValue? {
        switch value {
        case .integer, .decimal, .text, .date, .timestamp, .timestamptz, .boolean, .uuid: return value
        // A comparable host constant orders by its type (host-types.md §2.3).
        case .host(let host) where host.type.comparable: return value
        default: return nil
        }
    }
    private static func parameterNumber(_ expression: ResolvedExpression) -> Int? {
        switch expression.node {
        case .parameter(let number): return number
        case .convert(let child, let target):
            if child.type?.type == target.type, case .parameter(let number) = child.node { return number }
            return nil
        default: return nil
        }
    }
    /// A prover constant or a parameter: the side a comparison atom reads.
    private static func isSource(_ expression: ResolvedExpression) -> Bool {
        if parameterNumber(expression) != nil { return true }
        if case .convert(let child, let type) = expression.node, type.type == .scalar(.decimal),
           case .constant(.integer) = child.node { return true }
        if case .constant(let value) = expression.node { return provable(value) != nil }
        return false
    }
    private static func constant(_ expression: ResolvedExpression, operand: ResolvedExpression, read: Read) -> SQLValue? {
        if let number = parameterNumber(expression) { return read(operand, number).flatMap(provable) }
        // An integer literal typed to a decimal column stays the integer as
        // written (indexes.md §9.1: integer and decimal order by value).
        if case .convert(let child, let type) = expression.node, type.type == .scalar(.decimal),
           case .constant(.integer(let value)) = child.node { return .integer(value) }
        guard case .constant(let value) = expression.node else { return nil }
        return provable(value)
    }
    /// A comparison atom (indexes.md §9.1): a comparison with a prover constant
    /// or parameter, NOT of one (the operator negated), or a bare boolean column / its NOT.
    private static func atom(_ expression: ResolvedExpression, read: Read = noParameters) -> Atom? {
        switch expression.node {
        case .column:
            guard expression.type?.type == .scalar(.boolean) else { return nil }
            return Atom(expression: expression, operation: "=", value: .boolean(true), collated: false)
        case .unary("not", let child):
            if case .column = child.node, child.type?.type == .scalar(.boolean) {
                return Atom(expression: child, operation: "=", value: .boolean(false), collated: false)
            }
            guard case .binary = child.node, let inner = comparison(child, read: read) else { return nil }
            let negated = ["=": "<>", "<>": "=", "<": ">=", ">=": "<", ">": "<=", "<=": ">"][inner.operation]!
            return Atom(expression: inner.expression, operation: negated, value: inner.value, collated: inner.collated)
        default: return comparison(expression, read: read)
        }
    }
    private static func comparison(_ expression: ResolvedExpression, read: Read) -> Atom? {
        guard case .binary(let operation, let a, let b, let type) = expression.node,
              ["=", "<>", "<", "<=", ">", ">="].contains(operation) else { return nil }
        let collated = type.collation.map { $0.description != "C" } ?? false
        if isSource(b) {
            let operand = integerOperand(a)
            guard let value = constant(b, operand: operand, read: read) else { return nil }
            return Atom(expression: operand, operation: operation, value: value, collated: collated)
        }
        guard isSource(a) else { return nil }
        let operand = integerOperand(b)
        guard let value = constant(a, operand: operand, read: read) else { return nil }
        let flipped = ["<": ">", "<=": ">=", ">": "<", ">=": "<="][operation] ?? operation
        return Atom(expression: operand, operation: flipped, value: value, collated: collated)
    }
    /// jed compares an integer operand with a decimal constant directly, so the
    /// widening an integer operand carries is not part of the atom's operand.
    private static func integerOperand(_ expression: ResolvedExpression) -> ResolvedExpression {
        if case .convert(let child, let type) = expression.node, type.type == .scalar(.decimal),
           let inner = child.type?.type, [.scalar(.i16), .scalar(.i32), .scalar(.i64)].contains(inner) { return child }
        return expression
    }
    /// An `x = ANY(array)` premise: the atoms of its non-NULL elements, or nil
    /// when the premise is unusable (indexes.md §9.1).
    private static func quantified(_ expression: ResolvedExpression, read: Read = noParameters) -> [Atom]? {
        guard case .quantified("=", false, let source, let array, let type) = expression.node,
              TypeRules.fields(type.type) == nil else { return nil }
        let values: [SQLValue]
        if let number = parameterNumber(array) {
            guard case .array(let bound)? = read(source, number) else { return nil }
            values = bound.elements
        } else {
            switch array.node {
            case .constant(.array(let array)): values = array.elements
            case .array(let elements, false):
                guard elements.count <= 100 else { return nil }
                var result: [SQLValue] = []
                for element in elements {
                    if case .constant(.null) = element.node { result.append(.null) }
                    else if let number = parameterNumber(element) {
                        guard let value = read(source, number) else { return nil }
                        result.append(value)
                    } else if let value = constant(element, operand: source, read: noParameters) { result.append(value) }
                    else { return nil }
                }
                values = result
            default: return nil
            }
        }
        guard values.count <= 100 else { return nil }
        var atoms: [Atom] = []
        for value in values {
            if value.isNull { continue }
            guard let value = provable(value) else { return nil }
            atoms.append(Atom(expression: source, operation: "=", value: value, collated: type.collation.map { $0.description != "C" } ?? false))
        }
        return atoms
    }
    private static func compare(_ a: SQLValue, _ b: SQLValue, mixed: Bool = true) -> Int? {
        func order<T: Comparable>(_ a: T, _ b: T) -> Int { a == b ? 0 : a < b ? -1 : 1 }
        switch (a, b) {
        case (.integer(let a), .integer(let b)): return order(a, b)
        case (.integer(let a), .decimal(let b)): return mixed ? SQLDecimal(a).compare(to: b) : nil
        case (.decimal(let a), .integer(let b)): return mixed ? a.compare(to: SQLDecimal(b)) : nil
        case (.decimal(let a), .decimal(let b)): return a.compare(to: b)
        case (.text(let a), .text(let b)): return order(a, b)
        case (.date(let a), .date(let b)): return order(a, b)
        case (.timestamp(let a), .timestamp(let b)), (.timestamptz(let a), .timestamptz(let b)): return order(a, b)
        case (.boolean(let a), .boolean(let b)): return a == b ? 0 : a ? 1 : -1
        case (.uuid(let a), .uuid(let b)): return a.bytes == b.bytes ? 0 : a.bytes.lexicographicallyPrecedes(b.bytes) ? -1 : 1
        case (.host(let a), .host(let b)) where a.type == b.type: return try? a.compare(b)
        default: return nil
        }
    }
    private static func table(_ a: String, _ b: String, order: Int) -> Bool {
        switch a {
        case "=": switch b { case "=": return order == 0; case "<>": return order != 0; case "<": return order < 0; case "<=": return order <= 0; case ">": return order > 0; case ">=": return order >= 0; default: return false }
        case "<": return ["<", "<=", "<>"].contains(b) && order <= 0
        case "<=": return ["<", "<>"].contains(b) && order < 0 || b == "<=" && order <= 0
        case ">": return [">", ">=", "<>"].contains(b) && order >= 0
        case ">=": return [">", "<>"].contains(b) && order > 0 || b == ">=" && order >= 0
        case "<>": return b == "<>" && order == 0
        default: return false
        }
    }
    /// PostgreSQL's BT_refute_table: `x op₁ c₁` makes `x op₂ c₂` FALSE.
    private static func refutation(_ a: String, _ b: String, order: Int) -> Bool {
        switch a {
        case "=": return !table("=", b, order: order) && ["=", "<>", "<", "<=", ">", ">="].contains(b)
        case "<": return ["=", ">=", ">"].contains(b) && order <= 0
        case "<=": return ["=", ">="].contains(b) && order < 0 || b == ">" && order <= 0
        case ">": return ["<", "<=", "="].contains(b) && order >= 0
        case ">=": return ["<=", "="].contains(b) && order > 0 || b == "<" && order >= 0
        case "<>": return b == "=" && order == 0
        default: return false
        }
    }
    static func same(_ a: ResolvedExpression, _ b: ResolvedExpression, offset: Int) -> Bool {
        // Named-zone conversion is valid in a pinned index definition, but the
        // frozen conservative identity matcher does not recognize its dedicated
        // temporal node. Do not obtain a broader partial-index proof merely
        // because Swift represents that node using a resolved function call.
        var shapes = [a, b]
        while let expression = shapes.popLast() {
            if case .call(let function) = expression.node,
               function.hostID == nil, function.name == "timezone" { return false }
            shapes.append(contentsOf: StoredExpressionDependencies.children(expression))
        }
        var work = [(a, b)]
        while let (a, b) = work.popLast() {
            switch (a.node, b.node) {
            case (.column(let x), .column(let y)): if x != y + offset || a.type?.type != b.type?.type { return false }
            case (.binary(let x, let a1, let a2, let xt), .binary(let y, let b1, let b2, let yt)):
                guard x == y, !ordering(x) || xt.collation == yt.collation else { return false }
                work.append((a2, b2)); work.append((a1, b1))
            case (.inList, .inList), (.inList, .binary("or", _, _, _)), (.binary("or", _, _, _), .inList):
                // An OR chain and an IN list compare by their left spines (cost.md §7f).
                let x = ExpressionIdentity.orSpine(a), y = ExpressionIdentity.orSpine(b)
                guard x.count == y.count else { return false }
                for pair in zip(x, y).reversed() { work.append(pair) }
            case (.unary(let x, let a), .unary(let y, let b)):
                guard x == y else { return false }; work.append((a, b))
            case (.isNull(let a, let x), .isNull(let b, let y)):
                guard x == y else { return false }; work.append((a, b))
            case (.quantified(let xo, let xa, let x, let xv, let xt), .quantified(let yo, let ya, let y, let yv, let yt)):
                guard xo == yo, xa == ya, !ordering(xo) || xt.collation == yt.collation else { return false }
                work.append((xv, yv)); work.append((x, y))
            case (.pattern(let x), .pattern(let y)):
                guard x.like == y.like, x.negated == y.negated, x.insensitive == y.insensitive, x.similar == y.similar else { return false }
                work.append((x.pattern, y.pattern)); work.append((x.subject, y.subject))
            case (.rangeOperation(let xo, let xa, let xb, let xt), .rangeOperation(let yo, let ya, let yb, let yt)):
                guard xo == yo, xt == yt else { return false }; work.append((xb, yb)); work.append((xa, ya))
            case (.subscriptValue(let x, let xb), .subscriptValue(let y, let yb)):
                guard xb.count == yb.count else { return false }
                work.append((x, y))
                for (x, y) in zip(xb, yb) {
                    guard x.isSlice == y.isSlice else { return false }
                    if let a = x.lower, let b = y.lower { work.append((a, b)) }
                    else if x.lower != nil || y.lower != nil { return false }
                    if let a = x.upper, let b = y.upper { work.append((a, b)) }
                    else if x.upper != nil || y.upper != nil { return false }
                }
            case (.constant(let x), .constant(let y)):
                if let result = compare(x, y, mixed: false) { if result != 0 { return false } }
                else if !ExpressionIdentity.same(a, b) { return false }
            default:
                if !ExpressionIdentity.same(a, b, columns: { $0 == $1 + offset }) { return false }
            }
        }
        return true
    }
}
