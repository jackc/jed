internal struct ExpressionColumn {
    let name: SQLText
    let qualifier: SQLText?
    let type: TypeDescriptor
    let index: Int
    /// Synthetic relations supply their output derivation explicitly. Ordinary
    /// table columns use the descriptor's frozen name (C when omitted).
    var collation: CollationDerivation?
    var qualifiedOnly = false
    var unresolved = false
    var scalarFunction = false
    var hiddenFromStar = false
    /// Only ON CONFLICT can introduce two relations under the label excluded.
    var ambiguousRelation = false
    /// Context-only marker for the left side of a RIGHT/FULL lateral join.
    var lateralDenied = false
    /// Correlation into a grouped ancestor can read only its grouping columns.
    var ungroupedAncestor = false
    /// Original relation name, used only by missing-name diagnostics.
    var catalogName: SQLText? = nil
    var hintSubrelation = false
    var hintQualifiedOnly = false
    var hintSkipHidden = false
    /// An aliased parenthesized join's inner relations, which the hint walk
    /// visits hidden in the join's place (error-fields.md §11.8).
    var hintJoinInner: [NameHintRelation]? = nil
    /// RETURNING relation order is independent of its old/new storage slots.
    /// Ordinary FROM scopes retain their existing physical-order walk.
    var hintRelationOrder = 0
    var rowName: SQLText? = nil
    var rowNotNull = false
    var rowNullable = false
    /// A VIRTUAL generated column: a reference resolves to its expansion
    /// (generated-columns.md §5).
    var virtual: VirtualColumn? = nil
}

/// A virtual generated column's expansion over its own relation instance.
internal final class VirtualColumn {
    let name: SQLText
    let syntax: SQLExpression?
    let hosts: [CatalogHostDependency]
    let target: TypeDescriptor
    /// The relation's columns under their catalog names (same row indices).
    let siblings: [ExpressionColumn]
    /// The first NOT NULL non-virtual column (the §5.3 presence guard).
    let presence: Int?
    /// The column's row index when attached; a relation that later shifts
    /// its row (a join side) shifts every sibling by the same delta.
    let baseIndex: Int
    init(name: SQLText, syntax: SQLExpression?, hosts: [CatalogHostDependency], target: TypeDescriptor, siblings: [ExpressionColumn], presence: Int?, baseIndex: Int) {
        self.hosts = hosts
        self.name = name; self.syntax = syntax; self.target = target; self.siblings = siblings; self.presence = presence; self.baseIndex = baseIndex
    }
    /// The relation's columns with each virtual one's expansion attached.
    static func attach(_ columns: [ExpressionColumn], table: CatalogTable) -> [ExpressionColumn] {
        guard table.columns.contains(where: \.generatedVirtual) else { return columns }
        let siblings = table.columns.enumerated().map { ordinal, column in
            ExpressionColumn(name: column.name, qualifier: nil, type: columns[ordinal].type, index: columns[ordinal].index)
        }
        let presence = table.columns.indices.first { table.columns[$0].notNull && !table.columns[$0].generatedVirtual }.map { columns[$0].index }
        var output = columns
        for (ordinal, column) in table.columns.enumerated() where column.generatedVirtual && ordinal < output.count {
            output[ordinal].virtual = VirtualColumn(name: column.name, syntax: column.generated?.parsed, hosts: column.generated?.hosts ?? [],
                target: columns[ordinal].type, siblings: siblings, presence: presence, baseIndex: columns[ordinal].index)
        }
        return output
    }
    /// §5.3's syntactic null-propagation rule.
    static func nullPropagating(_ expression: SQLExpression) -> Bool {
        switch expression.kind {
        case .column: return true
        case .parenthesized(let child), .cast(let child, _): return nullPropagating(child)
        case .unary(let op, let child): return (op == "-" || op == "+") && nullPropagating(child)
        case .binary(let op, let a, let b):
            return ["+", "-", "*", "/", "%", "=", "<>", "!=", "<", "<=", ">", ">="].contains(op) && (nullPropagating(a) || nullPropagating(b))
        default: return false
        }
    }
}

/// One resolver per statement. Parameter inference is shared across every
/// expression in that statement; a value cannot alter its resolved type.
internal final class ExpressionResolver {
    var columns: [ExpressionColumn]
    var composites: TypeNamespace
    var inference = ParameterInference()
    var parameters: [Int: TypeDescriptor] {
        get { inference.types }
        set { inference.types = newValue }
    }
    var parameterUses: Set<Int> {
        get { inference.uses }
        set { inference.uses = newValue }
    }
    var scalar: ScalarCasts.Context
    var hostFunctions: [HostFunctionSignature] = []
    /// Nested domain check compiles (domain.md §3: bounded at 32).
    var domainPlanDepth = 0
    var unicode = UnicodeDatabase()
    var storageCollation = false
    var referencedColumns: Set<Int> = []
    /// Admission of a generation expression resolves generated columns as
    /// themselves (generated-columns.md §2.3 step 2).
    var expandsVirtual = true
    var checkFunction: ((SQLText) throws -> Void)?
    var viewExpansion = ViewExpansionState()
    var queryScope: SubqueryScope?
    var outerScopes: [[ExpressionColumn]] = []
    var nameHints = NameHintScope()
    var outerNameHints: [NameHintScope] = []
    var nameHintFrames: [NameHintFrame] = []
    /// nil means input-row scope; a set means the grouped output scope.
    var groupedColumns: Set<Int>?
    var outerReferences: Set<OuterColumnReference> = []
    var subqueryPlans: [SubqueryPlanKey: ResolvedSubquery] = [:]
    var cteBindings: [SQLText: CTEBinding] = [:]
    var cteExpansionEnabled = true
    var mergeActionSlot: Int?
    var resolveAggregate: ((SQLCall, Int) throws -> ResolvedExpression?)?
    /// Which desugared copy of a syntax node is resolving. A positive BETWEEN
    /// resolves its subject once per bound (grammar.md §21), so an aggregate
    /// subject is two aggregate occurrences at one source position. The path is
    /// a binary-tree index (0 outside any BETWEEN), so nesting stays injective and
    /// re-resolving the same node (literal adoption) yields the same occurrences.
    var syntaxOccurrence = 0
    var resolveWindow: ((SQLCall, Int) throws -> ResolvedExpression?)? = WindowQueryBuilder.forbidden
    /// Query stages may substitute an already-materialized expression value.
    /// Input expressions temporarily disable this hook while they resolve.
    var rewriteResolved: ((ResolvedExpression) throws -> ResolvedExpression)?
    /// The resolved type of the operand of the CAST being resolved (§10.2).
    var castOperand: TypeDescriptor??

    init(columns: [ExpressionColumn] = [], composites: TypeNamespace = [:], scalar: ScalarCasts.Context = .init()) {
        self.columns = columns; self.composites = composites; self.scalar = scalar
    }

    func resolve(_ syntax: SQLExpression, expected: TypeDescriptor? = nil,
                 operands: [Operand]? = nil) throws -> ResolvedExpression {
        do {
            var expression = try finishCollation(resolveInner(syntax, expected: expected, operands: operands))
            expression = try rewriteResolved?(expression) ?? expression
            expression.location = syntax.expressionLocation
            if let collation = expression.collation { expression.collation = collation.located(expression.location) }
            return expression
        }
        catch let error as JedError { throw ResolutionDiagnostics.locate(locateName(error, syntax: syntax), syntax: syntax) }
    }

    // Keep recursive families in separate stack frames. The combined debug
    // switch reserves space for unrelated case temporaries and can exhaust
    // the host stack before the shared 256-level boundary is reached.
    private func resolveInner(_ syntax: SQLExpression, expected: TypeDescriptor?, operands: [Operand]?) throws -> ResolvedExpression {
        switch syntax.kind {
        case .null, .number, .string, .boolean, .parameter, .column, .currentTimestamp, .currentDate, .typedString:
            return try resolveAtom(syntax, expected: expected, operands: operands)
        case .scalarQuery, .arrayQuery, .exists, .memberQuery, .quantifiedQuery:
            return try resolveQuery(syntax, expected: expected, operands: operands)
        case .parenthesized, .collate, .cast, .unary, .isNull, .isJSON, .pattern, .extract, .json:
            return try resolveWrapper(syntax, expected: expected, operands: operands)
        case .binary:
            return try resolveBinary(syntax, expected: expected, operands: operands)
        case .isDistinct, .between, .member, .quantified:
            return try resolvePredicate(syntax, expected: expected, operands: operands)
        case .conditional, .conditionalFunction:
            return try resolveConditional(syntax, expected: expected, operands: operands)
        case .row, .array, .subscripted, .field:
            return try resolveContainer(syntax, expected: expected, operands: operands)
        case .call:
            return try resolveCall(syntax, expected: expected, operands: operands)
        }
    }

    private func resolveAtom(_ syntax: SQLExpression, expected: TypeDescriptor?, operands: [Operand]?) throws -> ResolvedExpression {
        func result(_ type: TypeDescriptor?, _ node: ResolvedExpression.Node) -> ResolvedExpression {
            ResolvedExpression(type: type, node: node, position: syntax.position)
        }
        let boolean = TypeDescriptor(.scalar(.boolean))
        switch syntax.kind {
        case .null: return result(expected, .constant(.null))
        case .number(let spelling):
            let decimal = spelling.utf8.contains(46) || (!spelling.lowercased().contains("0x") && spelling.utf8.contains { $0 == 101 || $0 == 69 })
            let target: ScalarType? = { if case .scalar(let t) = expected?.type { return t }; return nil }()
            let unsigned = spelling.first == "-" ? String(spelling.dropFirst()) : spelling
            let magnitude = decimal ? nil : try? TypeRules.unsignedLiteral(unsigned)
            let type: ScalarType
            let value: SQLValue
            if decimal || magnitude == nil || magnitude! > UInt64(Int64.max) + (spelling.first == "-" ? 1 : 0) {
                let number = try SQLDecimal.parse(spelling)
                type = target == .f32 || target == .f64 ? target! : .decimal
                value = type == .decimal ? .decimal(number) : try FloatText.fromDecimal(number, type: type)
            } else {
                let n = magnitude! == 1 << 63 ? Int64.min : spelling.first == "-" ? -Int64(magnitude!) : Int64(magnitude!)
                if let target, [.decimal, .f32, .f64].contains(target) {
                    type = target
                    value = type == .decimal ? .decimal(SQLDecimal(n)) : try FloatText.fromDecimal(SQLDecimal(n), type: type)
                } else {
                    type = target == .i64 || Int32(exactly: n) == nil ? .i64 : .i32
                    value = .integer(n)
                }
            }
            return result(TypeDescriptor(.scalar(type)), .constant(value))
        case .string(let text):
            if let expected, expected.type == .scalar(.bpchar) {
                // A literal adapted to bpchar is the unbounded type (bpchar.md §3).
                var unbounded = expected; unbounded.textLimit = nil
                return result(unbounded, .constant(.bpchar(text)))
            }
            if var expected, adaptsString(to: expected.type) {
                // An unknown literal adopts the type, not its typmod: a store
                // applies that (host-types.md §2.5).
                if !expected.readsHostTypmod { expected.hostTypmod = nil }
                // A host typmod nested in a container is the store's to apply.
                return try literalInput(text, type: expected, position: syntax.position, explicit: !TypeRules.hostInvolved(expected.type))
            }
            return result(TypeDescriptor(.scalar(.text)), .constant(.text(text)))
        case .boolean(let value): return result(boolean, .constant(.boolean(value)))
        case .parameter(let index):
            parameterUses.insert(index)
            if let expected, case .record = expected.type { return result(nil, .parameter(index)) }
            if let expected {
                let inferred = TypeDescriptor(expected.type)
                if let previous = parameters[index], previous.type != inferred.type {
                    if case .scalar(let a) = previous.type, case .scalar(let b) = inferred.type,
                       let aw = a.integerWidth, let bw = b.integerWidth {
                        parameters[index] = aw >= bw ? previous : inferred
                    } else { throw JedError("42804", "inconsistent types inferred for parameter $\(index)") }
                } else { parameters[index] = inferred }
            }
            // Each occurrence keeps its local constraint while admission uses
            // the widest integer constraint across the complete statement.
            return result(expected.map { TypeDescriptor($0.type) } ?? parameters[index], .parameter(index))
        case .column(let qualifier, let name):
            if let qualifier, columns.contains(where: { $0.qualifier == qualifier && $0.ambiguousRelation }) {
                throw JedError("42P09", "table reference is ambiguous: \(qualifier)")
            }
            if let qualifier, columns.contains(where: { $0.qualifier == qualifier && $0.lateralDenied }) {
                throw JedError("42P10", "invalid reference to FROM-clause entry in a lateral outer join").detailed(ErrorHints.lateralDetail)
            }
            let candidates = columns.filter { $0.name == name && (qualifier == nil ? !$0.qualifiedOnly : $0.qualifier == qualifier) }
            if candidates.isEmpty { return try resolveOuterColumn(qualifier: qualifier, name: name, position: syntax.position) }
            guard !candidates.isEmpty else { throw JedError("42703", "column does not exist: \(name)") }
            if candidates[0].lateralDenied { throw JedError("42P10", "invalid reference to FROM-clause entry in a lateral outer join").detailed(ErrorHints.lateralDetail) }
            guard candidates.count == 1 else { throw JedError("42702", "column reference is ambiguous: \(name)") }
            // A column of an unavailable host type is XX002 (host-types.md §9).
            try HostTypeReference.requireAvailable(candidates[0].type.type)
            // A virtual column's slot is never read: its expansion's columns are.
            if candidates[0].virtual == nil || !expandsVirtual { referencedColumns.insert(candidates[0].index) }
            if let virtual = candidates[0].virtual, expandsVirtual {
                let expansion = try expandVirtual(virtual, delta: candidates[0].index - virtual.baseIndex, nullable: candidates[0].rowNullable, position: syntax.position)
                // §5.4: in a grouped scope the column is grouped as itself —
                // a GROUP BY key naming it, or its table's primary key.
                if let grouped = groupedColumns, !grouped.contains(candidates[0].index) {
                    let rewritten = try rewriteResolved?(expansion) ?? expansion
                    guard !ExpressionIdentity.same(rewritten, expansion) else {
                        throw JedError("42803", "column \"\(name)\" must appear in the GROUP BY clause or be used in an aggregate function").at(syntax.position)
                    }
                    return rewritten
                }
                return expansion
            }
            var value = result(candidates[0].unresolved ? nil : candidates[0].type, .column(candidates[0].index))
            if ExpressionCollation.collatable(value.type?.type) {
                value.collation = candidates[0].collation ?? .implicit(candidates[0].type.collation ?? SQLText(validatedUTF8: [67]))
            }
            return value
        case .currentTimestamp: return result(TypeDescriptor(.scalar(.timestamptz)), .currentTimestamp)
        case .currentDate: return result(TypeDescriptor(.scalar(.date)), .currentDate)
        case .typedString(let target, let text):
            let type = try TypeRules.resolve(target, composites: composites)
            let base = try literalInput(text, type: type, position: syntax.position)
            guard DomainChecks.involved(type), let plan = try domainPlan(type) else { return base }
            return ResolvedExpression(type: type, node: .domainCheck(base, plan), position: base.position)
        default: throw JedError("XX000", "invalid expression resolver dispatch")
        }
    }

    private func resolveQuery(_ syntax: SQLExpression, expected: TypeDescriptor?, operands: [Operand]?) throws -> ResolvedExpression {
        switch syntax.kind {
        case .arrayQuery(let query): return try subqueryExpression(query, kind: .array, position: syntax.position)
        case .scalarQuery(let query): return try subqueryExpression(query, kind: .scalar, position: syntax.position)
        case .exists(let query): return try subqueryExpression(query, kind: .exists, position: syntax.position)
        case .memberQuery(let left, let query, let negated):
            return try membershipSubquery(left, query: query, operation: "=", all: false, negated: negated, membership: true, position: syntax.position)
        case .quantifiedQuery(let operation, let left, let all, let query):
            return try membershipSubquery(left, query: query, operation: operation, all: all, negated: false, membership: false, position: syntax.position)
        default: throw JedError("XX000", "invalid expression resolver dispatch")
        }
    }

    private func resolveWrapper(_ syntax: SQLExpression, expected: TypeDescriptor?, operands: [Operand]?) throws -> ResolvedExpression {
        func result(_ type: TypeDescriptor?, _ node: ResolvedExpression.Node) -> ResolvedExpression {
            ResolvedExpression(type: type, node: node, position: syntax.position)
        }
        func child(_ index: Int, _ value: SQLExpression, expected: TypeDescriptor? = nil) throws -> ResolvedExpression {
            if let operands { return try operands[index].resolve(expected: expected) }
            return try resolve(value, expected: expected)
        }
        let boolean = TypeDescriptor(.scalar(.boolean))
        switch syntax.kind {
        case .parenthesized(let value): return try child(0, value, expected: expected)
        case .collate(let source, let name): return try collateExpression(source, name: name, at: syntax.position)
        case .cast(let source, let target):
            let type = try TypeRules.resolve(target, composites: composites)
            castOperand = nil
            let cast = try explicitCast(source, to: type)
            if let verdict = target.castVerdict {
                verdict.value.store(castVerdict(source, target: type, operand: castOperand), ordering: .relaxed)
            }
            return cast
        case .unary(let op, let source):
            if op == "-", HostCoercion.unknown(source, target: .scalar(.text)) {
                throw JedError("42725", "operator is not unique: - unknown")
            }
            let value = try child(0, source, expected: op == "not" ? boolean : expected)
            if op == "not" { try requireBoolean(value); return result(boolean, .unary(op, value)) }
            if let hosts = HostScope.registry?.prefixOperators[op],
               op != "-" || TypeRules.hostInvolved(value.type?.type) || hosts.contains(where: { $0.arguments.first == value.type?.type }) {
                let call = SQLCall(name: try SQLText(op), arguments: [SQLArgument(value: source)])
                var function = try FunctionResolver.resolve(call, hosts: hosts) { try self.resolve($0, expected: $1) }
                if let selected = hosts.first(where: { $0.id == function.hostID }) {
                    ViewRoutineUsage.current?.selected(12, op, [""] + selected.arguments.map(\.name))
                }
                function.hostOperator = true
                return result(function.resultType, .call(function))
            }
            if op != "+" && op != "-" { throw JedError("42883", "operator does not exist: \(op)") }
            if let type = value.type?.type {
                guard case .scalar(let scalar) = type,
                      scalar.integerWidth != nil || [.decimal, .f32, .f64, .interval].contains(scalar) else {
                    throw JedError("42883", "invalid operand type for \(op)")
                }
            }
            return result(value.type, .unary(op, value))
        case .isNull(let source, let negated): return result(boolean, .isNull(try resolve(source), negated))
        case .isJSON(let source, let kind, let unique, let negated):
            return try jsonPredicate(source, kind: kind, unique: unique, negated: negated, position: syntax.position)
        case .pattern(let op, let source, let pattern, let escape, let negated):
            return try patternExpression(op, source, pattern, escape: escape, negated: negated, position: syntax.position)
        case .extract(let unit, let source): return try extractExpression(unit, source, position: syntax.position)
        case .json(let expression): return try jsonExpression(expression, position: syntax.position)
        default: throw JedError("XX000", "invalid expression resolver dispatch")
        }
    }

    private func resolveBinary(_ syntax: SQLExpression, expected: TypeDescriptor?, operands: [Operand]?) throws -> ResolvedExpression {
        func result(_ type: TypeDescriptor?, _ node: ResolvedExpression.Node) -> ResolvedExpression {
            ResolvedExpression(type: type, node: node, position: syntax.position)
        }
        let boolean = TypeDescriptor(.scalar(.boolean))
        switch syntax.kind {
        case .binary(let op, let left, let right):
            if ["=", "<>", "<", "<=", ">", ">="].contains(op), let arity = syntacticRowArity(left),
               let query = scalarSubquery(right) {
                let b = try subqueryExpression(query, kind: .scalar, rowArity: arity, position: right.position)
                let a = try resolve(left, expected: b.type)
                do { try TypeRules.comparable(a.type?.type, b.type?.type) }
                catch let error as JedError where error.code == "42804" {
                    throw JedError("42883", "row comparison operator does not exist")
                }
                return result(boolean, .binary(op, a, b, a.type ?? b.type ?? TypeDescriptor(.scalar(.text))))
            }
            if op == "at time zone" {
                let call = SQLCall(name: SQLText(validatedUTF8: Array("timezone".utf8)),
                    arguments: [SQLArgument(value: right), SQLArgument(value: left)])
                let function = try FunctionResolver.resolve(call) { syntax, expected in
                    let value = try self.resolve(syntax, expected: expected)
                    return expected.map { HostCoercion.into(value, $0.type) } ?? value
                }
                return result(function.resultType, .call(function))
            }
            if ["~", "~*", "!~", "!~*"].contains(op) {
                if op == "~", let hosted = try hostBinary(op, left, right, position: syntax.position, builtin: { lhs, rhs in
                    try self.patternExpression(op, left, right, position: syntax.position, operands: (lhs, rhs))
                }) { return hosted }
                return try patternExpression(op, left, right, position: syntax.position)
            }
            if let hosted = try hostBinary(op, left, right, position: syntax.position, builtin: { lhs, rhs in
                try self.builtinBinary(syntax, op, left, right, lhs, rhs)
            }) { return hosted }
            return try builtinBinary(syntax, op, left, right, Operand(left, resolver: self), Operand(right, resolver: self))
        default: throw JedError("XX000", "invalid expression resolver dispatch")
        }
    }

    private func builtinBinary(_ syntax: SQLExpression, _ op: String, _ left: SQLExpression, _ right: SQLExpression,
                               _ lhs: Operand, _ rhs: Operand) throws -> ResolvedExpression {
        func result(_ type: TypeDescriptor?, _ node: ResolvedExpression.Node) -> ResolvedExpression {
            ResolvedExpression(type: type, node: node, position: syntax.position)
        }
        let boolean = TypeDescriptor(.scalar(.boolean))
        do {
            // The built-in operators reject a host operand (host-types.md §3):
            // anything but a comparison is `operator does not exist`.
            if !["=", "<>", "<", ">", "<=", ">=", "||", "and", "or"].contains(op) {
                for operand in [lhs, rhs] where !adaptable(operand.syntax) {
                    if case .host(let host) = try operand.resolve().type?.type {
                        throw JedError("42883", "operator does not exist: \(host.name) \(op)")
                    }
                }
            }
            if !HostRegistry.overloadable.contains(op), SQLLexer.isPrefixToken(op) || op == "^" {
                throw JedError("42883", "operator does not exist: \(op)")
            }
            if ["+", "-", "*", "/", "%"].contains(op) {
                let x = HostCoercion.unknown(left, target: .scalar(.text))
                let y = HostCoercion.unknown(right, target: .scalar(.text))
                if x && y { throw JedError("42725", "operator is not unique: unknown \(op) unknown") }
                if op == "+", x || y {
                    let anchored = try (x ? rhs : lhs).resolve().type?.type
                    if anchored == .scalar(.date) || anchored == .scalar(.time) && !FunctionResolver.bareString(x ? left : right) {
                        throw JedError("42725", "operator is not unique: +")
                    }
                }
            }
            if let json = try jsonOperation(op, lhs, rhs, position: syntax.position) { return json }
            if let container = try containerOperation(op, lhs, rhs, position: syntax.position) { return container }
            if op == "||" { return try concatenate(lhs, rhs, position: syntax.position) }
            if op == "and" || op == "or" {
                let a = try resolve(left, expected: boolean), b = try resolve(right, expected: boolean)
                try requireBoolean(a); try requireBoolean(b)
                return result(boolean, .binary(op, a, b, boolean))
            }
            var a: ResolvedExpression, b: ResolvedExpression, type: TypeDescriptor
            do { (a, b, type) = try pair(left, right, operation: op, operands: (lhs, rhs)) }
            catch let error as JedError where error.code == "42804" {
                // Inconsistent uses of a parameter are a statement typing
                // error, even when the surrounding operator itself exists.
                if FunctionResolver.bareParameter(left) || FunctionResolver.bareParameter(right) { throw error }
                throw JedError("42883", "operator does not exist: \(op)")
            }
            if ["=", "<>", "<", ">", "<=", ">="].contains(op) {
                if let (x, y) = reconcileHost(a, b) { a = x; b = y; type = x.type ?? type }
                try recordComparison(left, right, a.type?.type, b.type?.type)
                try TypeRules.comparable(a.type?.type, b.type?.type)
                return result(boolean, .binary(op, a, b, type))
            }
            guard case .scalar(let scalar) = type.type else { throw JedError("0A000", "container operators are not yet connected") }
            if op == "||" {
                guard scalar == .text || scalar == .bytea else { throw JedError("42804", "invalid concatenation operand") }
            } else {
                guard scalar.integerWidth != nil || [.decimal, .f32, .f64, .date, .timestamp, .timestamptz, .interval, .time].contains(scalar) else { throw JedError("42883", "invalid arithmetic operand") }
                if [.date, .timestamp, .timestamptz, .interval, .time].contains(scalar) || [a.type?.type, b.type?.type].contains(.scalar(.time)), temporalResult(op, a.type?.type, b.type?.type) == nil {
                    throw JedError("42883", "invalid temporal arithmetic operands")
                }
                guard ["+", "-", "*", "/", "%"].contains(op) else { throw JedError("42883", "operator does not exist: \(op)") }
            }
            return result(type, .binary(op, a, b, type))
        }
    }

    private func resolvePredicate(_ syntax: SQLExpression, expected: TypeDescriptor?, operands: [Operand]?) throws -> ResolvedExpression {
        func result(_ type: TypeDescriptor?, _ node: ResolvedExpression.Node) -> ResolvedExpression {
            ResolvedExpression(type: type, node: node, position: syntax.position)
        }
        let boolean = TypeDescriptor(.scalar(.boolean))
        switch syntax.kind {
        case .isDistinct(let left, let right, let negated):
            let (a, b, type) = try pair(left, right, operation: "=")
            try recordComparison(left, right, a.type?.type, b.type?.type)
            try TypeRules.comparable(a.type?.type, b.type?.type)
            return result(boolean, .distinct(a, b, type, negated))
        case .between(let source, let lower, let upper, let negated):
            let low = SQLExpression(kind: .binary(">=", source, lower), span: syntax.span, position: syntax.position)
            let high = SQLExpression(kind: .binary("<=", source, upper), span: syntax.span, position: syntax.position)
            // `x >= lo AND x <= hi`, resolved as the AND would be, with each
            // comparison's copy of the subject as its own occurrence.
            let outer = syntaxOccurrence
            defer { syntaxOccurrence = outer }
            syntaxOccurrence = outer &* 2 &+ 1
            let a = try resolve(low, expected: boolean)
            syntaxOccurrence = outer &* 2 &+ 2
            let b = try resolve(high, expected: boolean)
            try requireBoolean(a); try requireBoolean(b)
            let resolved = result(boolean, .binary("and", a, b, boolean))
            return negated ? result(boolean, .unary("not", resolved)) : resolved
        case .member(let source, let candidates, let negated):
            var comparisons: [ResolvedExpression] = []
            comparisons.reserveCapacity(candidates.count)
            // x IN (...) resolves by the common type with x first: a bpchar x
            // reads a text element as bpchar (bpchar.md §5).
            let bpcharSource = !adaptable(source) && (try? resolve(source))?.type?.type == .scalar(.bpchar)
            for var candidate in candidates {
                if bpcharSource, !adaptable(candidate), (try? resolve(candidate))?.type?.type == .scalar(.text) {
                    candidate = SQLExpression(kind: .cast(candidate, SQLTypeSyntax(name: SQLText(validatedUTF8: Array("bpchar".utf8)), span: candidate.span)),
                                              span: candidate.span, position: candidate.position)
                }
                let comparison = try resolve(SQLExpression(kind: .binary("=", source, candidate), span: syntax.span, position: syntax.position))
                comparisons.append(comparison)
            }
            // One flat node: the left-deep OR chain in every observable
            // (cost.md §7f), so no walk descends once per element.
            let value = comparisons.count > 1 ? result(boolean, .inList(comparisons))
                : comparisons.first ?? result(boolean, .constant(.boolean(false)))
            return negated ? result(boolean, .unary("not", value)) : value
        case .quantified(let op, let operand, let all, let source):
            return try quantifiedExpression(op, operand, all: all, source: source, position: syntax.position)
        default: throw JedError("XX000", "invalid expression resolver dispatch")
        }
    }

    private func resolveConditional(_ syntax: SQLExpression, expected: TypeDescriptor?, operands: [Operand]?) throws -> ResolvedExpression {
        func result(_ type: TypeDescriptor?, _ node: ResolvedExpression.Node) -> ResolvedExpression {
            ResolvedExpression(type: type, node: node, position: syntax.position)
        }
        let boolean = TypeDescriptor(.scalar(.boolean))
        switch syntax.kind {
        case .conditional(let operand, let arms, let fallback):
            let conditions = try arms.map { arm -> ResolvedExpression in
                let condition = try operand.map { try resolve(SQLExpression(kind: .binary("=", $0, arm.condition), span: syntax.span, position: arm.whenPosition)) } ?? resolve(arm.condition, expected: boolean)
                try requireBoolean(condition); return condition
            }
            let sources = arms.map(\.result) + (fallback.map { [$0] } ?? [])
            let outputs = try adaptEnumLiterals(sources, sources.map { try resolve($0) })
            var type = try common(fallback == nil ? outputs : [outputs.last!] + Array(outputs.dropLast()), keepTypmod: true)
            if fallback == nil { type.decimal = nil; type.textLimit = nil; type.temporal = nil }
            let unified = try zip(sources, outputs).map { source, output in
                try promote(output.type == nil ? resolve(source, expected: type) : output, to: type, floatCast: true)
            }
            let branches = Array(zip(conditions, unified.prefix(arms.count)))
            return result(type, .conditional(branches, fallback == nil ? nil : unified.last))
        case .conditionalFunction(let name, let args):
            if name == "nullif" {
                guard args.count == 2 else { throw JedError("42601", "NULLIF requires two arguments") }
                var (a, b, type) = try pair(args[0], args[1], floatCast: false, operation: "=", promoteValues: false)
                try TypeRules.comparable(a.type?.type, b.type?.type)
                if let (x, y) = reconcileHost(a, b) { a = x; b = y; type = x.type ?? type }
                if type.type == .scalar(.f64), case .scalar(let left) = a.type?.type, case .scalar(let right) = b.type?.type,
                   TypeRules.scalarComparison(left, right) == "promote-to-float" {
                    a = try promote(a, to: type, floatCast: false)
                    b = try promote(b, to: type, floatCast: false)
                }
                if type.type == .scalar(.decimal), case .scalar(let left) = a.type?.type, left.integerWidth != nil {
                    a = try promote(a, to: type, floatCast: false)
                }
                return result(a.type ?? type, .nullif(a, b, type))
            }
            let children = try adaptEnumLiterals(args, args.map { try resolve($0) }), type = try common(children, keepTypmod: true)
            let unified = try zip(args, children).map { source, child in
                try promote(child.type == nil ? resolve(source, expected: type) : child, to: type, floatCast: true)
            }
            if name == "coalesce" { return result(type, .coalesce(unified)) }
            if name == "greatest" || name == "least" { try TypeRules.comparable(type.type, type.type); return result(type, .extreme(unified, greatest: name == "greatest")) }
            throw JedError("42883", "conditional function does not exist: \(name)")
        default: throw JedError("XX000", "invalid expression resolver dispatch")
        }
    }

    private func resolveContainer(_ syntax: SQLExpression, expected: TypeDescriptor?, operands: [Operand]?) throws -> ResolvedExpression {
        func result(_ type: TypeDescriptor?, _ node: ResolvedExpression.Node) -> ResolvedExpression {
            ResolvedExpression(type: type, node: node, position: syntax.position)
        }
        func child(_ index: Int, _ value: SQLExpression, expected: TypeDescriptor? = nil) throws -> ResolvedExpression {
            if let operands { return try operands[index].resolve(expected: expected) }
            return try resolve(value, expected: expected)
        }
        switch syntax.kind {
        case .row(let fields):
            let hints = expected.flatMap { TypeRules.fields($0.type) }
            let children = try fields.enumerated().map { index, syntax -> ResolvedExpression in
                let value = try child(index, syntax)
                if let hints, hints.count == fields.count {
                    if value.type == nil { return try child(index, syntax, expected: hints[index].descriptor) }
                    if case .record = expected?.type, case .enumType = hints[index].descriptor.type,
                       FunctionResolver.bareString(syntax) {
                        return try child(index, syntax, expected: hints[index].descriptor)
                    }
                }
                return value
            }
            let types = children.enumerated().map { index, child in TypeField(name: SQLText(validatedUTF8: Array("f\(index + 1)".utf8)), descriptor: child.type ?? TypeDescriptor(.scalar(.text))) }
            return result(TypeDescriptor(.record(types)), .row(children))
        case .array(let fields): return try arrayConstructor(fields, expected: expected, position: syntax.position, operands: operands)
        case .subscripted(let source, let subscripts):
            let child = try resolve(source)
            guard case .array(let element) = child.type?.type else { throw JedError("42804", "subscripted value is not an array") }
            let indices = try subscripts.map { entry -> ResolvedSubscript in
                func index(_ syntax: SQLExpression?) throws -> ResolvedExpression? {
                    guard let syntax else { return nil }
                    let expression = try resolve(syntax, expected: TypeDescriptor(.scalar(.i64)))
                    if let type = expression.type?.type {
                        guard case .scalar(let scalar) = type, scalar.integerWidth != nil else { throw JedError("42804", "array subscript must be an integer") }
                    }
                    return expression
                }
                return ResolvedSubscript(lower: try index(entry.lower), upper: try index(entry.upper), isSlice: entry.isSlice)
            }
            // An element keeps the array's element typmod (array.md §13).
            var elementType = TypeDescriptor(element)
            if let array = child.type { elementType.decimal = array.decimal; elementType.textLimit = array.textLimit; elementType.temporal = array.temporal }
            var sliceType = child.type; sliceType?.domain = nil
            return result(subscripts.contains(where: \.isSlice) ? sliceType : elementType, .subscriptValue(child, indices))
        case .field(let source, let name):
            let child = try resolve(source)
            guard let type = child.type?.type, let fields = TypeRules.fields(type) else { throw JedError("42809", "field selection requires a composite type") }
            guard let name else { throw JedError("0A000", "record wildcard must expand in a target list") }
            guard let index = fields.firstIndex(where: { $0.name == name }) else { throw JedError("42703", "field does not exist: \(name)") }
            return result(fields[index].descriptor, .field(child, index))
        default: throw JedError("XX000", "invalid expression resolver dispatch")
        }
    }

    private func resolveCall(_ syntax: SQLExpression, expected: TypeDescriptor?, operands: [Operand]?) throws -> ResolvedExpression {
        func result(_ type: TypeDescriptor?, _ node: ResolvedExpression.Node) -> ResolvedExpression {
            ResolvedExpression(type: type, node: node, position: syntax.position)
        }
        switch syntax.kind {
        case .call(let call):
            if call.name.description == "merge_action" {
                guard let slot = mergeActionSlot else { throw JedError("42601", "MERGE_ACTION() can only be used in the RETURNING list of a MERGE command") }
                guard call.arguments.isEmpty, !call.star, !call.distinct, call.orderBy.isEmpty,
                      call.withinGroup.isEmpty, call.filter == nil, call.over == nil, call.overName == nil else {
                    throw JedError("42883", "function does not exist: merge_action")
                }
                return result(TypeDescriptor(.scalar(.text)), .column(slot))
            }
            if let window = try resolveWindow?(call, syntax.position) { return window }
            if !call.withinGroup.isEmpty, !AggregatePlan.isHostAggregate(call), !AggregateOrderedSet.ordered.contains(call.name.description),
               !AggregateOrderedSet.hypothetical.contains(call.name.description) {
                // Ordinary overload lookup sees the direct arguments followed by
                // the ordered inputs. A match is the wrong kind of function.
                var plain = call
                plain.star = false
                plain.arguments += call.withinGroup.map { SQLArgument(value: $0.expression) }
                plain.withinGroup = []
                plain.filter = nil
                let invocation = SQLExpression(kind: .call(plain), span: syntax.span, position: syntax.position)
                _ = try resolveCall(invocation, expected: expected, operands: nil)
                throw JedError("42809", "\(call.name) is not an ordered-set aggregate")
            }
            if let aggregate = try resolveAggregate?(call, syntax.position) { return aggregate }
            if call.star || call.over != nil || call.overName != nil {
                var plain = call; plain.star = false; plain.filter = nil; plain.over = nil; plain.overName = nil
                let invocation = SQLExpression(kind: .call(plain), span: syntax.span, position: syntax.position)
                _ = try resolveCall(invocation, expected: expected, operands: operands)
                if !call.star { throw JedError("42809", "\(call.name) is not a window function").at(syntax.position) }
                throw JedError("42809", "\(call.name)(*) specified, but \(call.name) is not an aggregate function")
            }
            let arguments = callArguments(call, operands: operands)
            let hostFunctions = StoredExpressionDependencies.functions(self.hostFunctions)
            func resolveFunction(_ arguments: @escaping FunctionResolver.Resolve) throws -> ResolvedFunction {
                if let resolved = try JsonFunctionResolver.resolve(call, resolve: arguments) { return resolved }
                do {
                    if let resolved = try ContainerFunctionResolver.resolve(call, resolve: arguments) { return resolved }
                } catch let error as JedError where error.code == "42883" && hostFunctions.contains(where: { $0.name == call.name }) {
                    // A function with a different arity can share a built-in container name.
                }
                return try FunctionResolver.resolve(call, hosts: hostFunctions, resolve: arguments)
            }
            var function: ResolvedFunction
            do { function = try resolveFunction(arguments) }
            catch let error as JedError where error.code == "42883" {
                // A host argument fills a built-in slot through its implicit
                // cast to a built-in type (host-types.md §5.2).
                guard let registry = HostScope.registry, !registry.casts.isEmpty else { throw error }
                var converted = false
                let hosted: FunctionResolver.Resolve = { syntax, expected in
                    let value = try arguments(syntax, expected)
                    guard let source = value.type?.type, case .host = source,
                          let slot = call.arguments.firstIndex(where: { $0.value.span == syntax.span }),
                          let cast = try HostCoercion.builtinCast(registry, source: source, name: call.name.description, slot: slot)
                    else { return value }
                    converted = true
                    return HostCoercion.castCall(value, cast)
                }
                do { function = try resolveFunction(hosted) }
                catch let failure as JedError where failure.code != "42725" { throw error }
                guard converted else { throw error }
            }
            if let id = function.hostID, let environment = HostScope.environment, id < environment.functions.count,
               let definition = environment.functions[Int(id)].sqlDefinition {
                ViewRoutineUsage.current?.selected(11, definition.name.description, definition.arguments.map(\.description))
                for (index, slot) in definition.arguments.enumerated() where composites.domains[slot] != nil || slot.description.hasSuffix("[]") {
                    let type = try DefinitionDDL.descriptor(slot, composites)
                    if let plan = try domainPlan(type) {
                        let argument = function.arguments[index]
                        function.arguments[index] = ResolvedExpression(type: type, node: .domainCheck(argument, plan), position: argument.position)
                    }
                }
            }
            function.regex = try ResolvedRegexFunction.prepare(function, unicode: unicode)
            try checkFunction?(call.name)
            return result(function.resultType, .call(function))
        default: throw JedError("XX000", "invalid expression resolver dispatch")
        }
    }

    /// A constructor cast is a typed ROW whose fields are ordinary explicit
    /// casts. It adds no synthetic outer operation or dynamic record coercion.
    private func explicitCast(_ source: SQLExpression, to type: TypeDescriptor) throws -> ResolvedExpression {
        let base = try explicitCastBase(source, to: type)
        guard DomainChecks.involved(type), let plan = try domainPlan(type) else { return base }
        var cast = ResolvedExpression(type: type, node: .domainCheck(base, plan), position: base.position)
        if let collation = type.collation {
            let input = try ExpressionCollation.derive(base, storage: storageCollation)
            if case .explicit = input { cast.collation = input }
            else { cast.collation = .implicit(collation) }
        }
        return cast
    }
    private func explicitCastBase(_ source: SQLExpression, to type: TypeDescriptor) throws -> ResolvedExpression {
        if case .parenthesized(let child) = source.kind { return try explicitCastBase(child, to: type) }
        func result(_ type: TypeDescriptor?, _ node: ResolvedExpression.Node) -> ResolvedExpression {
            ResolvedExpression(type: type, node: node, position: source.position)
        }
        if let text = stringLiteral(source) {
            // A host target written with a typmod reads the literal by the type's
            // input, then applies typmod_apply as a run-time cast (host-types.md §2.5).
            if case .host = type.type, type.hostTypmod != nil, !type.readsHostTypmod {
                var untyped = type; untyped.hostTypmod = nil
                let base = try literalInput(text, type: untyped, position: source.position)
                return result(type, .cast(base, type, .explicit))
            }
            return try literalInput(text, type: type, position: source.position)
        }
        if nullLiteral(source) {
            if case .scalar(let scalar) = type.type, scalar.integerWidth != nil || [.decimal, .f32, .f64, .boolean].contains(scalar) {
                return result(type, .cast(result(nil, .constant(.null)), type, .explicit))
            }
            return result(type, .constant(.null))
        }
        if case .composite(let composite) = type.type, case .row(let fields) = source.kind {
            guard fields.count == composite.fields.count else { throw JedError("42846", "cannot cast type record to \(composite.name)") }
            let children = try zip(fields, composite.fields).map { try finishCollation(explicitCastBase($0, to: $1.descriptor)) }
            return result(type, .row(children))
        }
        let hint: TypeDescriptor?
        if FunctionResolver.bareParameter(source) {
            hint = type
        } else if case .array(let fields) = source.kind, fields.isEmpty, case .array = type.type {
            hint = type
        } else {
            // A cast's target constrains a bare parameter, not its runtime
            // source. Numeric literal narrowing belongs to evaluation, after
            // the query has admitted its input rows (types.md §5).
            hint = nil
        }
        let child = try resolve(source, expected: hint)
        castOperand = .some(child.type)
        if let hosted = try hostCast(child, to: type) { return hosted }
        if child.type?.type == type.type {
            switch type.type {
            case .range, .composite, .enumType: return child
            // An array cast to an element typmod applies it per element (array.md §13).
            case .array where type.decimal == nil && type.textLimit == nil && type.temporal == nil: return child
            case .array: break
            case .scalar(let scalar):
                let identity: Bool
                switch scalar {
                case .text: identity = type.textLimit == nil
                case .timestamp, .timestamptz, .interval, .time: identity = type.temporal == nil
                case .date, .bytea, .uuid: identity = true
                default: identity = false
                }
                if identity {
                    var value = child; value.type = type
                    // Stored expression results use their own derivation even
                    // when an identity cast elides the evaluator node.
                    if storageCollation { value.collation = .some(.none) }
                    return value
                }
            default: break
            }
        }
        if let from = child.type?.type, !TypeRules.admitsCast(from: from, to: type.type, mode: .explicit) {
            var a = from, b = type.type
            if case .array(let x) = a, case .array(let y) = b { a = x; b = y }
            if case .scalar(let source) = a, case .scalar(let target) = b,
               (source == .bytea && target.integerWidth != nil) ||
               (target == .bytea && source.integerWidth != nil) ||
               (source == .jsonb && (target == .boolean || target.integerWidth != nil || [.decimal, .f32, .f64].contains(target))) {
                throw JedError("0A000", "casting from \(from.name) to \(type.type.name) is not supported yet")
            }
            if a == .scalar(.text), case .range = b { throw JedError("0A000", "range input from text is not supported yet") }
            throw JedError("42846", "cannot cast type \(from.name) to \(type.type.name)")
        }
        return result(type, .cast(child, type, .explicit))
    }

    /// A cast with a host type on either side (host-types.md §5): identity,
    /// a registered cast's call, or the I/O casts.
    private func hostCast(_ child: ResolvedExpression, to type: TypeDescriptor) throws -> ResolvedExpression? {
        guard let from = child.type?.type else { return nil }
        func hostInvolved(_ type: SQLType) -> Bool {
            switch type { case .host: true; case .array(let element): hostInvolved(element); default: false }
        }
        func registered() -> ResolvedExpression? {
            guard let registry = HostScope.registry else { return nil }
            if let cast = registry.cast(from: from, to: type.type) {
                let call = HostCoercion.castCall(child, cast)
                // The target's typmod step follows the cast function (host-types.md §2.5, §5.2).
                if type.decimal != nil || type.textLimit != nil || type.temporal != nil || type.hostTypmod != nil {
                    return ResolvedExpression(type: type, node: .cast(call, type, .explicit), position: child.position)
                }
                return call
            }
            // Element-wise over arrays (host-types.md §5.1).
            if case .array(let a) = from, case .array(let b) = type.type, a != b, let cast = registry.cast(from: a, to: b) {
                var value = ResolvedExpression(type: type, node: .cast(child, type, .explicit), position: child.position)
                ViewRoutineUsage.current?.selected(14, a.name, [b.name])
                value.elementCast = cast.function
                return value
            }
            return nil
        }
        guard hostInvolved(from) || hostInvolved(type.type) else {
            // A registered cast between two built-in types where jed has none
            // (layout-classes.md §13.9 item 5).
            if case .scalar(let a) = from, case .scalar(let b) = type.type, TypeRules.hasBuiltinCast(from: a, to: b) { return nil }
            if case .array(.scalar(let a)) = from, case .array(.scalar(let b)) = type.type, TypeRules.hasBuiltinCast(from: a, to: b) { return nil }
            return registered()
        }
        if from == type.type, case .host = from {
            // A cast naming a typmod its operand lacks applies it (host-types.md §2.5).
            if let typmod = type.hostTypmod, child.type?.hostTypmod != typmod {
                return ResolvedExpression(type: type, node: .cast(child, type, .explicit), position: child.position)
            }
            var value = child; value.type = type; return value
        }
        if let hosted = registered() { return hosted }
        let textual: (SQLType) -> Bool = { $0 == .scalar(.text) || $0 == .scalar(.bpchar) }
        switch (from, type.type) {
        case (.host, let target) where textual(target):
            var value = ResolvedExpression(type: type, node: .cast(child, type, .explicit), position: child.position)
            value.usesTypeIO = true
            return value
        case (let source, .host) where textual(source):
            var value = ResolvedExpression(type: type, node: .cast(child, type, .explicit), position: child.position)
            value.usesTypeIO = true
            return value
        case (.array(let a), .array(let b)) where (textual(a) && { if case .host = b { true } else { false } }())
                                               || (textual(b) && { if case .host = a { true } else { false } }()):
            var value = ResolvedExpression(type: type, node: .cast(child, type, .explicit), position: child.position)
            value.usesTypeIO = true
            return value
        case (.array(let a), .array(let b)) where a == b:
            if let typmod = type.hostTypmod, child.type?.hostTypmod != typmod {
                return ResolvedExpression(type: type, node: .cast(child, type, .explicit), position: child.position)
            }
            var value = child; value.type = type; return value
        // An array renders to text by each element's output (array.md §7).
        case (.array, let target) where textual(target):
            return ResolvedExpression(type: type, node: .cast(child, type, .explicit), position: child.position)
        default: break
        }
        throw JedError("42846", "cannot cast type \(from.name) to \(type.type.name)")
    }

    /// Whether a CAST(x AS t) is a no-op — PostgreSQL's coerce_to_target_type
    /// returning x itself (error-fields.md §10.2): x's type is exactly t's and
    /// so is its typmod. A numeric literal has PostgreSQL's literal type, a
    /// bind parameter is never a no-op, and a domain is its own type.
    private func castVerdict(_ source: SQLExpression, target: TypeDescriptor, operand: TypeDescriptor??) -> UInt8 {
        var source = source
        while case .parenthesized(let child) = source.kind { source = child }
        func verdict(_ noop: Bool) -> UInt8 { noop ? CastVerdict.noop : CastVerdict.converts }
        // The domain x is typed by syntactically: a column of it, or a cast to it.
        var operandDomain: SQLText?
        switch source.kind {
        case .column, .cast: if case .direct(let name) = operand??.domain { operandDomain = name }
        default: break
        }
        if case .direct(let name) = target.domain { return verdict(operandDomain == name) }
        let type: TypeDescriptor
        switch source.kind {
        case .parameter, .row: return CastVerdict.converts
        case .number(let text):
            if text.contains(where: { $0 == "." || $0 == "e" || $0 == "E" }) { type = TypeDescriptor(.scalar(.decimal)) }
            else if let value = Int64(text) { type = TypeDescriptor(.scalar(Int32(exactly: value) != nil ? .i32 : .i64)) }
            else { type = TypeDescriptor(.scalar(.decimal)) }
        default:
            guard let resolved = operand, let resolved else { return CastVerdict.unresolved }
            type = resolved
        }
        if operandDomain != nil { return CastVerdict.converts }
        return verdict(type.type == target.type && type.decimal == target.decimal && type.textLimit == target.textLimit
                       && type.temporal == target.temporal && type.hostTypmod == target.hostTypmod)
    }
    private func requireBoolean(_ expression: ResolvedExpression) throws {
        if let type = expression.type, type.type != .scalar(.boolean) { throw JedError("42804", "boolean expression required").at(expression.location) }
    }
    private func numberLiteral(_ expression: SQLExpression) -> Bool {
        switch expression.kind { case .number: true; case .parenthesized(let child): numberLiteral(child); default: false }
    }
    private func nullLiteral(_ expression: SQLExpression) -> Bool {
        switch expression.kind { case .null: true; case .parenthesized(let child): nullLiteral(child); default: false }
    }
    private func literalInput(_ text: SQLText, type: TypeDescriptor, position: Int, explicit: Bool = true) throws -> ResolvedExpression {
        if type.type == .scalar(.date), ["today", "tomorrow", "yesterday", "now"].contains(String(decoding: Temporal.trimmed(text.utf8).map(Temporal.asciiLower), as: UTF8.self)) {
            return ResolvedExpression(type: type, node: .dateInput(text), position: position)
        }
        var context = scalar
        context.meter = nil // literal conversion is preparation, not per-row work
        var nonimmutable = false
        context.sessionDependency = { nonimmutable = true }
        do {
            let value = try ContainerText.input(text, to: type, explicit: explicit, context: context)
            return LiteralExpression.make(value, type: type, position: position, nonimmutable: nonimmutable)
        } catch let error as JedError { throw error.at(position) }
    }
    /// In a unified list, a bare string literal reads as the enum any member
    /// has (enum.md §6).
    func adaptEnumLiterals(_ sources: [SQLExpression], _ outputs: [ResolvedExpression]) throws -> [ResolvedExpression] {
        // A bare string literal takes no part in choosing the common type; when
        // the other inputs' type is string-native, an enum, an array, a range or
        // bpchar, the literal reads through its input (types.md §5, enum.md §6,
        // bpchar.md §5).
        var chosen: TypeDescriptor?
        for (source, output) in zip(sources, outputs) where stringLiteral(source) == nil {
            guard let type = output.type else { continue }
            if let current = chosen {
                guard let common = try? ResolutionDiagnostics.common(current.type, output), common == current.type || common == type.type else { return outputs }
                if common == type.type { chosen = type }
            } else { chosen = type }
        }
        guard let target = literalTarget(chosen) else { return outputs }
        return try zip(sources, outputs).map { source, output in
            stringLiteral(source) != nil ? try resolve(source, expected: target) : output
        }
    }
    /// The type a bare string literal reads as beside a non-literal input of
    /// `type`, or nil when the literal stays text (types.md §5).
    func literalTarget(_ type: TypeDescriptor?) -> TypeDescriptor? {
        guard var target = type else { return nil }
        switch target.type {
        case .enumType, .array, .range, .host: break
        case .scalar(let scalar):
            guard [.bytea, .uuid, .json, .jsonb, .jsonpath, .date, .time, .timestamp, .timestamptz, .interval, .bpchar].contains(scalar) else { return nil }
        default: return nil
        }
        target.textLimit = nil; target.decimal = nil; target.temporal = nil; target.domain = nil
        return target
    }
    /// A set-operation or recursive arm's bare string literal column, read as
    /// the other arm's type at resolution.
    func adoptLiteral(_ plan: inout SelectPlan, syntax: SQLQuery, index: Int, other: ResolvedExpression) throws {
        guard CompoundQueryPlan.bareString(syntax, index),
              case .select(let select) = syntax.body, let expression = select.items[index].expression,
              let target = literalTarget(other.type) else { return }
        let resolved = try resolve(expression, expected: target)
        plan.projections[index] = resolved
        plan.columns[index] = ResultColumn(name: plan.columns[index].name, type: resolved.type)
        // The arm's rows hold the literal's text until the set operation reads
        // it as the common type (memory.md §5.2).
        if let text = stringLiteral(expression) { plan.adoptedLiteralBytes[index] = Int64(text.utf8.count) }
    }
    /// A star-expanded column: a virtual one reads as its expansion.
    func starExpansion(_ column: ExpressionColumn, position: Int) throws -> ResolvedExpression? {
        guard let virtual = column.virtual, expandsVirtual else { return nil }
        return try expandVirtual(virtual, delta: column.index - virtual.baseIndex, nullable: column.rowNullable, position: position)
    }
    /// A virtual column reference: its generation expression over the same
    /// row, assignment-coerced to the column type (generated-columns.md §5).
    func expandVirtual(_ virtual: VirtualColumn, delta: Int, nullable: Bool, position: Int, depth: Int = 0) throws -> ResolvedExpression {
        guard let syntax = virtual.syntax else { throw JedError("XX003", "stored generation expression cannot be parsed") }
        let savedColumns = columns, savedGrouped = groupedColumns, savedOuter = outerScopes
        let savedRewrite = rewriteResolved
        let siblings = virtual.siblings.map { ExpressionColumn(name: $0.name, qualifier: nil, type: $0.type, index: $0.index + delta) }
        if depth == 0 { columns = siblings }
        else { columns = []; outerScopes = Array(repeating: [], count: depth - 1) + [siblings] }
        groupedColumns = nil; rewriteResolved = nil
        // The expansion's own column reads stay referenced: a scan must
        // read every column the expansion reads.
        defer { columns = savedColumns; groupedColumns = savedGrouped; rewriteResolved = savedRewrite; outerScopes = savedOuter }
        var expression = try StoredExpressionDependencies.bound(virtual.hosts) {
            try AssignmentValues.resolve(syntax, to: virtual.target, resolver: self)
        }
        let target = virtual.target
        if expression.type?.type != target.type || target.decimal != nil || target.textLimit != nil || target.temporal != nil
            || target.hostTypmod != nil {
            expression = ResolvedExpression(type: target, node: .cast(expression, target, .assignment), position: position)
        }
        expression.position = position
        if nullable && !VirtualColumn.nullPropagating(syntax) {
            guard let presence = virtual.presence.map({ $0 + delta }) else {
                throw JedError("0A000", "cannot read virtual generated column \"\(virtual.name)\" of a relation an outer join may NULL-extend")
                    .hinted("Declare a NOT NULL column on the table, or read the column below the join.")
            }
            let boolean = TypeDescriptor(.scalar(.boolean))
            let presenceType = virtual.siblings.first { $0.index + delta == presence }?.type
            let column: ResolvedExpression
            if depth == 0 { column = ResolvedExpression(type: presenceType, node: .column(presence), position: position) }
            else {
                let reference = OuterColumnReference(depth: depth, index: presence)
                outerReferences.insert(reference)
                column = ResolvedExpression(type: presenceType, node: .outerColumn(reference), position: position)
            }
            let test = ResolvedExpression(type: boolean, node: .isNull(column, false), position: position)
            expression = ResolvedExpression(type: target, node: .conditional([(test, ResolvedExpression(type: target, node: .constant(.null), position: position))], expression), position: position)
        }
        return expression
    }
    private func stringLiteral(_ expression: SQLExpression) -> SQLText? {
        switch expression.kind { case .string(let text): text; case .parenthesized(let child): stringLiteral(child); default: nil }
    }
    func adaptable(_ expression: SQLExpression) -> Bool {
        switch expression.kind {
        case .number, .string, .null, .parameter: true
        case .parenthesized(let child): adaptable(child)
        default: false
        }
    }
    private func adaptsString(to type: SQLType) -> Bool {
        switch type {
        case .scalar(let scalar): [.bytea, .uuid, .timestamp, .timestamptz, .date, .interval, .time, .f32, .f64, .json, .jsonb, .jsonpath].contains(scalar)
        case .array, .range, .composite, .enumType, .host: true
        case .record: false
        }
    }
    /// Composite comparison and array ANY/ALL compare records as stored
    /// (composite.md §5). Only the outer pair of row constructors can use
    /// cross-type scalar operators or adapt an unknown literal.
    func recordComparison(_ left: SQLExpression, _ right: SQLExpression?, _ a: SQLType?, _ b: SQLType?) throws {
        guard let a, let b, let l = TypeRules.fields(a), let r = TypeRules.fields(b) else { return }
        guard l.count == r.count else { throw JedError("42804", "cannot compare rows of different sizes").hinted(nil) }
        func fields(_ value: SQLExpression?) -> [SQLExpression]? {
            switch value?.kind {
            case .parenthesized(let child): return fields(child)
            case .row(let children): return children
            default: return nil
            }
        }
        let x = fields(left), y = fields(right)
        for i in l.indices {
            let lt = l[i].descriptor.type, rt = r[i].descriptor.type
            if x != nil && y != nil && TypeRules.fields(lt) == nil && TypeRules.fields(rt) == nil { continue }
            guard lt == rt, x.map({ !FunctionResolver.bareString($0[i]) }) ?? true,
                  y.map({ !FunctionResolver.bareString($0[i]) }) ?? true else {
                throw JedError("42804", "cannot compare dissimilar column types")
            }
        }
    }

    private func pair(_ left: SQLExpression, _ right: SQLExpression, floatCast: Bool = true, operation: String? = nil,
                      promoteValues: Bool = true, operands: (Operand, Operand)? = nil) throws -> (ResolvedExpression, ResolvedExpression, TypeDescriptor) {
        let lhs = operands?.0 ?? Operand(left, resolver: self), rhs = operands?.1 ?? Operand(right, resolver: self)
        var a: ResolvedExpression, b: ResolvedExpression
        func hint(_ sibling: TypeDescriptor?, _ literal: SQLExpression) -> TypeDescriptor? {
            if let sibling, FunctionResolver.numericLiteral(literal) != nil,
               sibling.type == .scalar(.f32) || sibling.type == .scalar(.f64) {
                return TypeDescriptor(.scalar(.f64))
            }
            if let operation, ["=", "<>", "<", ">", "<=", ">="].contains(operation),
               sibling?.type == .scalar(.decimal), FunctionResolver.numericLiteral(literal) == "integer_literal" {
                // Integer/decimal comparison promotes the integer operand.
                // Retain that conversion node so the access detector preserves
                // the frozen same-family constant-source admission rule.
                return nil
            }
            if (operation == "*" || operation == "/") && sibling?.type == .scalar(.interval) {
                // Interval scaling casts a numeric factor to f64. Retain the
                // cast so an out-of-range literal fails at evaluation if the
                // constant folder cannot fold it (interval.md §5).
                return FunctionResolver.numericLiteral(literal) == nil ? TypeDescriptor(.scalar(.f64)) : nil
            }
            if operation == "+", HostCoercion.unknown(literal, target: .scalar(.text)),
               sibling?.type == .scalar(.timestamp) || sibling?.type == .scalar(.timestamptz) || sibling?.type == .scalar(.time) { return TypeDescriptor(.scalar(.interval)) }
            return sibling
        }
        if FunctionResolver.bareParameter(left) && FunctionResolver.bareParameter(right) {
            // Each unanchored parameter pair has its own default width. A
            // narrower occurrence elsewhere cannot constrain this one.
            let local = TypeDescriptor(.scalar(.i64))
            a = try lhs.resolve(expected: local); b = try rhs.resolve(expected: local)
        } else if adaptable(left) && adaptable(right) && !nullLiteral(left) && !nullLiteral(right) {
            if FunctionResolver.numericLiteral(right) != nil && FunctionResolver.numericLiteral(left) == nil {
                b = try rhs.resolve(); a = try lhs.resolve(expected: b.type)
            } else {
                a = try lhs.resolve(); b = try rhs.resolve(expected: FunctionResolver.numericLiteral(right) == nil ? a.type : nil)
            }
        } else if adaptable(left) && !adaptable(right) { b = try rhs.resolve(); a = try lhs.resolve(expected: hint(b.type, left)) }
        else { a = try lhs.resolve(); b = try rhs.resolve(expected: adaptable(right) ? hint(a.type, right) : nil) }
        if a.type == nil { a = try lhs.resolve(expected: hint(b.type, left)) }
        if b.type == nil { b = try rhs.resolve(expected: a.type) }
        if let operation, ["=", "<>", "<", ">", "<=", ">="].contains(operation),
           a.type?.type == .scalar(.json) || b.type?.type == .scalar(.json) { throw JedError("42883", "json has no comparison operator") }
        if let l = a.type, let r = b.type, TypeRules.fields(l.type) != nil && TypeRules.fields(r.type) != nil {
            a = try lhs.resolve(expected: r)
            b = try rhs.resolve(expected: a.type)
        }
        if let operation, let temporal = temporalResult(operation, a.type?.type, b.type?.type) {
            if temporal == .interval && (operation == "*" || operation == "/") {
                let factor = TypeDescriptor(.scalar(.f64))
                if a.type?.type == .scalar(.interval) { b = try promote(b, to: factor, floatCast: true) }
                else { a = try promote(a, to: factor, floatCast: true) }
            }
            return (a, b, TypeDescriptor(.scalar(temporal)))
        }
        let type: TypeDescriptor
        if let l = a.type, let r = b.type, TypeRules.fields(l.type) != nil && TypeRules.fields(r.type) != nil {
            // A row-size or field mismatch is 42804. Let the operator apply
            // the record rules outside the scalar overload fallback.
            type = l
        } else {
            // The pair belongs to its enclosing operator. A mismatch is at
            // that operator, unlike a CASE/COALESCE common-type failure.
            if let l = a.type?.type, let r = b.type?.type, l != r, TypeRules.involvesEnum(l) || TypeRules.involvesEnum(r) {
                throw JedError("42883", "operator does not exist: \(l.name) \(operation ?? "=") \(r.name)")
            }
            // Arrays compared with each other keep the comparison rule (42804),
            // not the unification rule's 42846 (types.md §4).
            if let operation, ["=", "<>", "!=", "<", ">", "<=", ">="].contains(operation),
               case .array = a.type?.type, case .array = b.type?.type { try TypeRules.comparable(a.type?.type, b.type?.type) }
            // So does a host operand (host-types.md §5.2): 42804, not 42846.
            if let operation, ["=", "<>", "!=", "<", ">", "<=", ">="].contains(operation),
               TypeRules.hostInvolved(a.type?.type) || TypeRules.hostInvolved(b.type?.type) { try TypeRules.comparable(a.type?.type, b.type?.type) }
            if case .scalar(let x) = a.type?.type, case .scalar(let y) = b.type?.type,
               TypeRules.scalarComparison(x, y) == "promote-to-float" {
                type = TypeDescriptor(.scalar(.f64))
            } else {
                do { type = TypeDescriptor(try TypeRules.common(a.type?.type, b.type?.type) ?? .scalar(.text)) }
                catch let error as JedError where error.code == "42804" && operation == "=" {
                    throw JedError("42883", "no equality operator for these operands")
                }
            }
        }
        if !promoteValues { return (a, b, type) }
        if let operation, ["=", "<>", "<", ">", "<=", ">="].contains(operation),
           case .scalar(let x) = a.type?.type, case .scalar(let y) = b.type?.type,
           (x == .f32 && y == .f64) || (x == .f64 && y == .f32) {
            // Comparison accepts both widths directly. A widening wrapper
            // here would hide the key from the index matcher.
            return (a, b, type)
        }
        if let operation, ["=", "<>", "<", ">", "<=", ">="].contains(operation), case .array = type.type {
            // Recursive comparison reads each operand in its original type;
            // integer widths share the same lossless value representation.
            // Keep the bare column visible to the access-method matcher.
            return (a, b, type)
        }
        return (try promote(a, to: type, floatCast: false), try promote(b, to: type, floatCast: false), type)
    }
    /// A bpchar argument to a text slot, stripped by a charged cast (bpchar.md §7).
    static func strippedBpchar(_ expression: ResolvedExpression) -> ResolvedExpression {
        guard expression.type?.type == .scalar(.bpchar) else { return expression }
        let text = TypeDescriptor(.scalar(.text))
        return ResolvedExpression(type: text, node: .cast(expression, text, .implicitCast), position: expression.position, location: expression.location)
    }
    private func temporalResult(_ op: String, _ left: SQLType?, _ right: SQLType?) -> ScalarType? {
        guard case .scalar(let a) = left, case .scalar(let b) = right else { return nil }
        func factor(_ type: ScalarType) -> Bool {
            type.integerWidth != nil || type == .decimal || type == .f32 || type == .f64
        }
        if (op == "*" || op == "/") && a == .interval && factor(b) { return .interval }
        if op == "*" && b == .interval && factor(a) { return .interval }
        guard op == "+" || op == "-" else { return nil }
        if a == .interval && b == .interval { return .interval }
        if (a == .timestamp || a == .timestamptz) && b == .interval { return a }
        if op == "+" && a == .interval && (b == .timestamp || b == .timestamptz) { return b }
        if a == .date && b == .interval || op == "+" && a == .interval && b == .date { return .timestamp }
        if a == .date && b.integerWidth != nil || op == "+" && a.integerWidth != nil && b == .date { return .date }
        if op == "-" && a == b && (a == .timestamp || a == .timestamptz) { return .interval }
        if op == "-" && a == .date && b == .date { return .i32 }
        // time arithmetic (time.md §6).
        if op == "-" && a == .time && b == .time { return .interval }
        if a == .time && b == .interval || op == "+" && a == .interval && b == .time { return .time }
        if op == "+" && (a == .date && b == .time || a == .time && b == .date) { return .timestamp }
        return nil
    }
    private func concatenate(_ lhs: Operand, _ rhs: Operand, position: Int) throws -> ResolvedExpression {
        let left = lhs.syntax, right = rhs.syntax
        var a = try lhs.resolve(), b = try rhs.resolve()
        let text = TypeDescriptor(.scalar(.text))
        let typedTextA = a.type?.type == text.type && stringLiteral(left) == nil
        let typedTextB = b.type?.type == text.type && stringLiteral(right) == nil
        for scalar in [ScalarType.jsonb, .bytea] {
            let type = TypeDescriptor(.scalar(scalar))
            if a.type?.type == type.type && !typedTextB || b.type?.type == type.type && !typedTextA {
                a = try lhs.resolve(expected: type); b = try rhs.resolve(expected: type)
                guard (a.type == nil || a.type?.type == type.type) && (b.type == nil || b.type?.type == type.type) else {
                    throw JedError("42883", "operator does not exist for concatenation operands")
                }
                return ResolvedExpression(type: type, node: .binary("||", a, b, type), position: position)
            }
        }
        // A bpchar side is stripped to text (bpchar.md §7).
        let bpchar = SQLType.scalar(.bpchar)
        if let leftType = a.type?.type, let rightType = b.type?.type,
           ![text.type, bpchar].contains(leftType), ![text.type, bpchar].contains(rightType) {
            a = HostCoercion.into(a, text.type)
            b = HostCoercion.into(b, text.type)
        }
        guard a.type == nil || b.type == nil || a.type?.type == text.type || b.type?.type == text.type
                || a.type?.type == bpchar || b.type?.type == bpchar else {
            throw JedError("42883", "operator does not exist for concatenation operands")
        }
        func asText(_ syntax: SQLExpression, _ value: ResolvedExpression) throws -> ResolvedExpression {
            if value.type == nil { return try resolve(syntax, expected: text) }
            if value.type?.type == text.type { return value }
            if value.type?.type == bpchar {
                return ResolvedExpression(type: text, node: .cast(value, text, .implicitCast), position: syntax.position)
            }
            switch value.type?.type {
            case .scalar, .enumType: break
            // A host value renders by its output (anytextcat), not a registered cast.
            case .host: return ResolvedExpression(type: text, node: .cast(value, text, .implicitCast), position: syntax.position)
            default: throw JedError("0A000", "container text concatenation is not supported")
            }
            return ResolvedExpression(type: text, node: .cast(value, text, .explicit), position: syntax.position)
        }
        return ResolvedExpression(type: text, node: .binary("||", try asText(left, a), try asText(right, b), text), position: position)
    }
    private func common(_ expressions: [ResolvedExpression], keepTypmod: Bool = false) throws -> TypeDescriptor {
        var type: SQLType?
        try ResolutionDiagnostics.requireCategories(expressions)
        for expression in expressions { type = try ResolutionDiagnostics.common(type, expression) }
        var descriptor = TypeDescriptor(type ?? .scalar(.text))
        if keepTypmod, let first = expressions.first?.type, expressions.allSatisfy({
            $0.type?.type == first.type && $0.type?.decimal == first.decimal
                && $0.type?.textLimit == first.textLimit && $0.type?.temporal == first.temporal
        }) {
            descriptor.decimal = first.decimal; descriptor.textLimit = first.textLimit; descriptor.temporal = first.temporal
        }
        if ExpressionCollation.collatable(descriptor.type) {
            descriptor.collation = try ExpressionCollation.combine(expressions, storage: storageCollation).name
        }
        return descriptor
    }
    func promote(_ expression: ResolvedExpression, to target: TypeDescriptor, floatCast: Bool) throws -> ResolvedExpression {
        if expression.type == nil { var output = expression; output.type = target; return output }
        if expression.type?.type == target.type { return expression }
        if TypeRules.fields(expression.type!.type) != nil && TypeRules.fields(target.type) != nil { return expression }
        if expression.type?.type == .scalar(.bpchar) && target.type == .scalar(.text)
            || expression.type?.type == .scalar(.text) && target.type == .scalar(.bpchar) {
            // An implicit bpchar/text conversion is an ordinary charged cast (bpchar.md §11).
            return ResolvedExpression(type: target, node: .cast(expression, target, .implicitCast), position: expression.position, location: expression.location)
        }
        if let source = expression.type?.type, let cast = HostScope.registry?.implicitCast(from: source, to: target.type) {
            // A unifying implicit cast is a call of its function (host-types.md §5.3).
            return HostCoercion.castCall(expression, cast)
        }
        if case .scalar(let source) = expression.type?.type, case .scalar(let destination) = target.type,
           (source == .f32 && destination == .f64 && floatCast) ||
           TypeRules.scalarComparison(source, destination) == "promote-to-float" {
            return ResolvedExpression(type: target, node: .cast(expression, target, .implicitCast), position: expression.position, location: expression.location)
        }
        return ResolvedExpression(type: target, node: .convert(expression, target), position: expression.position, location: expression.location)
    }
}
