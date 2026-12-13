package org.jed;

import java.util.ArrayList;
import java.util.List;

/** Resolved FROM-less SELECT. Table plans will share these typed expression kernels. */
final class ScalarPlan implements QueryPlan {
    interface Eval { SqlValue run(CostMeter meter); }
    /** {@code folded}: a fold-domain constant (a literal or a plan-time fold, never a parameter), whose implicit coercions fold too. */
    record Expression(SqlType type, Eval eval, boolean constant, CollationDerivation collation, boolean folded, SqlType declaredType) {
        Expression(SqlType type, Eval eval, boolean constant, CollationDerivation collation, boolean folded) {
            this(type.erased(), eval, constant, collation, folded, type);
        }
        Expression(SqlType type, Eval eval, boolean constant, CollationDerivation collation) { this(type, eval, constant, collation, false); }
        Expression(SqlType type, Eval eval, boolean constant) { this(type, eval, constant, CollationDerivation.NONE); }
        Expression(SqlType type, Eval eval) { this(type, eval, false); }
        SqlValue run(CostMeter meter) { return eval.run(meter); }
    }
    /** The implicit bpchar → text cast (bpchar.md §5): strips trailing spaces, charged as a cast node. */
    static Expression stripped(Expression expression) {
        if (expression.type().kind() != SqlType.Kind.BPCHAR) return expression;
        return new Expression(SqlType.TEXT, meter -> {
            meter.operation(); SqlValue value = expression.run(meter);
            return value.isNull() ? SqlValue.nullValue(SqlType.TEXT) : SqlValue.ofText(Bpchar.strip(value.asText()));
        }, expression.constant(), expression.collation());
    }
    /** A bpchar LIKE / regex subject read padded as text (bpchar.md §7): an identity cast node. */
    static Expression paddedText(Expression expression) {
        if (expression.type().kind() != SqlType.Kind.BPCHAR) return expression;
        return new Expression(SqlType.TEXT, meter -> {
            meter.operation(); SqlValue value = expression.run(meter);
            return value.isNull() ? SqlValue.nullValue(SqlType.TEXT) : SqlValue.ofText(value.asText());
        }, expression.constant(), expression.collation());
    }
    /** The implicit text → bpchar cast: the value unchanged, charged as a cast node. */
    static Expression padded(Expression expression) {
        if (expression.type().kind() != SqlType.Kind.TEXT) return expression;
        return new Expression(SqlType.BPCHAR, meter -> {
            meter.operation(); SqlValue value = expression.run(meter);
            return value.isNull() ? SqlValue.nullValue(SqlType.BPCHAR) : SqlValue.ofBpcharStored(SqlType.BPCHAR, value.asText());
        }, expression.constant(), expression.collation());
    }
    /** {@code relation} identifies one FROM item's columns; {@code virtual} marks a virtual generated column (generated-columns.md §5). */
    record WholeField(String name, boolean notNull, boolean nullable, boolean allowed, Object relation, Virtual virtual) {
        WholeField(String name, boolean notNull, boolean nullable, boolean allowed) { this(name, notNull, nullable, allowed, null, null); }
    }
    /** A virtual generated column's expansion source: its table, catalog name, generation expression, and declared type. */
    record Virtual(String table, String column, SqlParser.StoredExpression expression, SqlType type) {}
    record Binding(List<String> qualifier, String name, SqlType type, boolean qualifiedOnly, boolean scalarFunction, CollationDerivation collation, WholeField whole, SqlType declaredType) {
        Binding(List<String> qualifier, String name, SqlType type, boolean qualifiedOnly, boolean scalarFunction, CollationDerivation collation, WholeField whole) {
            this(qualifier, name, type.erased(), qualifiedOnly, scalarFunction, collation, whole, type);
        }
        Binding(List<String> qualifier, String name, SqlType type, boolean qualifiedOnly, boolean scalarFunction, CollationDerivation collation) { this(qualifier, name, type, qualifiedOnly, scalarFunction, collation, new WholeField(name, false, false, !qualifiedOnly)); }
        Binding catalog(String fieldName, boolean notNull) { return new Binding(qualifier, name, declaredType, qualifiedOnly, scalarFunction, collation, new WholeField(fieldName, notNull, whole.nullable(), whole.allowed(), whole.relation(), whole.virtual())); }
        Binding extendNulls(boolean nullable) { return new Binding(qualifier, name, declaredType, qualifiedOnly, scalarFunction, collation, new WholeField(whole.name(), whole.notNull(), nullable || whole.nullable(), whole.allowed(), whole.relation(), whole.virtual())); }
        Binding hidden(boolean hidden) { return new Binding(qualifier, name, declaredType, hidden, scalarFunction, collation, whole); }
        Binding wholeAllowed(boolean allowed) { return new Binding(qualifier, name, declaredType, qualifiedOnly, scalarFunction, collation, new WholeField(whole.name(), whole.notNull(), whole.nullable(), allowed, whole.relation(), whole.virtual())); }
        Binding relation(Object relation, Virtual virtual) { return new Binding(qualifier, name, declaredType, qualifiedOnly, scalarFunction, collation, new WholeField(whole.name(), whole.notNull(), whole.nullable(), whole.allowed(), relation, virtual)); }
        boolean virtual() { return whole.virtual() != null; }
        Binding(List<String> qualifier, String name, SqlType type, boolean qualifiedOnly, boolean scalarFunction) { this(qualifier, name, type, qualifiedOnly, scalarFunction, CollationDerivation.NONE); }
        Binding(List<String> qualifier, String name, SqlType type) { this(qualifier, name, type, false, false); }
        Binding(List<String> qualifier, String name, SqlType type, boolean qualifiedOnly) { this(qualifier, name, type, qualifiedOnly, false); }
    }
    static final class Frame { List<SqlValue> values = List.of(); }
    private final List<String> names;
    private final List<Expression> projections;
    private final Expression where;
    private final Expression limit;
    private final Expression offset;
    private final boolean empty;
    private boolean produced;
    private final PlanMetrics metrics = new PlanMetrics();
    public void requireAnalyze() {}
    public PlanNode actualPlan(boolean verbose) { return metrics.render(explain(verbose)); }
    private SqlParser.Select explainSyntax;
    private Resolver explainResolver;
    private QueryEnvironment explainEnvironment;

    private ScalarPlan(List<String> names, List<Expression> projections, Expression where,
                       Expression limit, Expression offset, boolean empty) {
        this.names = List.copyOf(names); this.projections = List.copyOf(projections);
        this.where = where; this.limit = limit; this.offset = offset; this.empty = empty;
    }
    @Override public List<String> names() { return names; }
    @Override public List<CollationDerivation> collations() { return projections.stream().map(Expression::collation).toList(); }
    @Override public List<SqlType> types() { return projections.stream().map(Expression::type).toList(); }
    @Override public List<SqlType> declaredTypes() { return projections.stream().map(Expression::declaredType).toList(); }

    static ScalarPlan resolve(SqlParser.Select syntax, SqlValue[] args) {
        return resolve(syntax, args, null);
    }
    static ScalarPlan resolve(SqlParser.Select syntax, SqlValue[] args, QueryEnvironment environment) {
        if (!syntax.from().isEmpty() || !syntax.group().isEmpty() || syntax.having() != null || !syntax.distinctOn().isEmpty()) {
            throw new SqlException("0A000", "relational query execution is not connected yet");
        }
        Resolver resolver = environment == null ? new Resolver(args) : environment.resolver();
        List<String> names = new ArrayList<>();
        List<Expression> projections = new ArrayList<>();
        for (SqlParser.Item item : ProjectionSyntax.expand(syntax.items(), resolver)) {
            names.add(item.alias() != null ? item.alias() : outputName(item.expression()));
            projections.add(resolver.resolve(item.expression(), null));
            if (syntax.distinct()) CollationDerivation.requireSort(projections.getLast(), item.expression());
        }
        Expression where = syntax.where() == null ? null : syntax.where() instanceof SqlParser.Binary binary && binary.op().equals("and")
            ? resolver.binary(binary, true) : resolver.resolve(syntax.where(), SqlType.BOOLEAN);
        if (where != null && where.type != SqlType.BOOLEAN) throw new SqlException("42804", "WHERE requires boolean");
        for (SqlParser.Order order : syntax.order()) {
            if (order.expression() instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.INTEGER) {
                long ordinal = integer(literal.text());
                if (ordinal < 1 || ordinal > projections.size()) throw new SqlException("42P10", "ORDER BY position is out of range");
            } else if (order.expression() instanceof SqlParser.Name name && name.parts().size() == 1 && names.contains(name.parts().getFirst())) {
                // Resolved output reference. One virtual row needs no comparison.
            } else CollationDerivation.requireSort(resolver.resolve(order.expression(), null), order.expression());
        }
        Expression limit = syntax.limit() == null ? null : resolver.resolve(syntax.limit(), SqlType.I64);
        Expression offset = syntax.offset() == null ? null : resolver.resolve(syntax.offset(), SqlType.I64);
        if (limit != null && !limit.type.isInteger() || offset != null && !offset.type.isInteger()) {
            throw new SqlException("42804", "LIMIT and OFFSET require integers");
        }
        ScalarPlan plan = new ScalarPlan(names, projections, where, limit, offset, Contradictions.proven(syntax.where(), args));
        plan.explainSyntax = syntax; plan.explainResolver = resolver; plan.explainEnvironment = environment; return plan;
    }

    @Override public PlanNode explain(boolean verbose) {
        SqlParser.Select syntax = explainSyntax; ExplainExpression printer = new ExplainExpression(List.of(), explainResolver, explainEnvironment.meter());
        long rows = PlanEstimate.rows(syntax.where(), 1, List.of());
        PlanNode node = new PlanNode("Result", "", empty ? 0 : 1, 0, List.of(), "buffered");
        if (syntax.where() != null) node = node.wrap("Filter", (verbose ? "filter=" + printer.print(syntax.where()) : "conjuncts=" + FilterRules.terms(syntax.where()).size()) + (empty ? "; contradiction" : ""), rows, empty ? 0 : PlanEstimate.operations(syntax.where()));
        long offset = TableExplanation.boundEstimate(syntax.offset(), 0, explainResolver, explainEnvironment.meter()), limit = TableExplanation.boundEstimate(syntax.limit(), Long.MAX_VALUE, explainResolver, explainEnvironment.meter());
        if (syntax.limit() != null || syntax.offset() != null) node = node.wrap("Limit", (limit == Long.MAX_VALUE ? "" : "limit=" + limit) + (syntax.offset() == null ? "" : (limit == Long.MAX_VALUE ? "" : " ") + "offset=" + offset), Math.min(limit, Math.max(0, rows - offset)), 0);
        List<SqlParser.Expr> output = syntax.items().stream().map(SqlParser.Item::expression).toList(); long work = 1;
        for (SqlParser.Expr expression : output) work = PlanEstimate.add(work, PlanEstimate.add(PlanEstimate.operations(expression), PlanEstimate.hostWork(expression, explainResolver)));
        return node.finish(verbose ? TableExplanation.append(node.detail(), "output=[" + printer.list(output) + "]") : node.detail(), PlanEstimate.mul(node.rows(), work), "buffered");
    }

    @Override public Row next(CostMeter meter) {
        long before = meter.cost();
        try { return nextMeasured(meter); } finally { metrics.total(before, meter); }
    }
    private Row nextMeasured(CostMeter meter) {
        if (produced) return null;
        produced = true;
        long take = bound(limit, meter, Long.MAX_VALUE, "2201W");
        long skip = bound(offset, meter, 0, "2201X");
        if (take == 0 || empty) return null;
        meter.guard(); meter.memory().reserve(MemorySchedule.ROW);
        try {
            if (where != null) { long before = meter.cost(); boolean accepted; try { accepted = filter(where, meter); } finally { metrics.add("Filter", before, meter); } if (!accepted) return null; }
            if (skip != 0) return null;
            meter.charge(Costs.ROW_PRODUCED); meter.guard();
            List<SqlValue> values = new ArrayList<>(projections.size());
            for (Expression expression : projections) values.add(expression.run(meter));
            return new Row(names, values);
        } finally { meter.memory().release(MemorySchedule.ROW); }
    }
    private static long bound(Expression expression, CostMeter meter, long fallback, String state) {
        if (expression == null) return fallback;
        SqlValue value = expression.run(meter);
        if (value.isNull()) return fallback;
        long number = value.asInteger();
        if (number < 0) throw new SqlException(state, "negative LIMIT or OFFSET");
        return number;
    }
    private static boolean filter(Expression expression, CostMeter meter) {
        SqlValue value = expression.run(meter);
        return !value.isNull() && value.asBoolean();
    }
    static String outputName(SqlParser.Expr expr) {
        if (expr instanceof SqlParser.Name name) return name.parts().getLast();
        if (expr instanceof SqlParser.Call call) return call.name();
        if (expr instanceof SqlParser.Window window) return window.function().name();
        if (expr instanceof SqlParser.Field field && field.name() != null) return field.name();
        if (expr instanceof SqlParser.Cast cast) return outputName(cast.value());
        if (expr instanceof SqlParser.Access access) return outputName(access.base());
        if (expr instanceof SqlParser.Extrema extrema) return extrema.kind();
        return "?column?";
    }
    static Expression constant(SqlValue value) { return new Expression(value.type(), ignored -> value, true); }
    static boolean bareString(SqlParser.Expr expr) {
        return expr instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING;
    }
    /**
     * The type a bare string literal at a common-type site is read as (types.md §5): the type the
     * other inputs chose when it is string-native, an array or a range; otherwise null (text).
     */
    static SqlType literalContext(SqlType chosen) {
        if (chosen == null) return null;
        return switch (chosen.kind()) {
            case BYTEA, UUID, DATE, TIME, TIMESTAMP, TIMESTAMPTZ, INTERVAL, JSON, JSONB, JSONPATH, ARRAY, RANGE, ENUM, HOST -> chosen;
            default -> null;
        };
    }
    private static boolean unknown(SqlParser.Expr expr) {
        return expr instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD && literal.text().equals("null");
    }
    private static boolean integerLiteral(SqlParser.Expr expr) { return expr instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.INTEGER; }
    static int ordinal(String text) {
        long value = integer(text);
        if (value < Integer.MIN_VALUE || value > Integer.MAX_VALUE) throw new NumberFormatException("ordinal outside i32");
        return (int) value;
    }
    static boolean numericLiteral(SqlParser.Expr expr) { return expr instanceof SqlParser.Literal literal && (literal.kind() == Lexer.Kind.INTEGER || literal.kind() == Lexer.Kind.DECIMAL); }
    private static boolean adaptableLiteral(SqlParser.Expr expr) { return expr instanceof SqlParser.Parameter || expr instanceof SqlParser.Literal literal && (literal.kind() == Lexer.Kind.STRING || literal.kind() == Lexer.Kind.INTEGER || literal.kind() == Lexer.Kind.DECIMAL); }
    static long integer(String text) {
        boolean negative = text.startsWith("-");
        String magnitude = negative ? text.substring(1) : text;
        int radix = 10;
        if (magnitude.length() > 2 && magnitude.charAt(0) == '0') {
            radix = switch (magnitude.charAt(1)) { case 'x', 'X' -> 16; case 'o', 'O' -> 8; case 'b', 'B' -> 2; default -> 10; };
            if (radix != 10) magnitude = magnitude.substring(2);
        }
        // Negative accumulation represents the i64 minimum without an overflowing positive magnitude.
        long value = 0;
        for (int i = 0; i < magnitude.length(); i++) {
            int digit = Character.digit(magnitude.charAt(i), radix);
            if (digit < 0 || value < (Long.MIN_VALUE + digit) / radix) throw new SqlException("42601", "integer literal magnitude exceeds 2^63");
            value = value * radix - digit;
        }
        if (!negative && value == Long.MIN_VALUE) throw SqlException.numericOverflow();
        return negative ? value : -value;
    }

    static final class Resolver {
        private final SqlValue[] arguments;
        private final List<Binding> bindings;
        private List<Binding> groupedBindings = List.of();
        Resolver grouped(Resolver input) { groupedBindings = input.bindings; return this; }
        private final Frame frame;
        private final QueryEnvironment environment;
        QueryEnvironment queryEnvironment() { return environment; }
        private final Resolver outer;
        private boolean metadataBridge;
        private List<String> excludedLocalNames = List.of();
        private String excludedLocalAlias;
        Resolver excludeLocal(List<String> names, String alias) {
            excludedLocalNames = List.copyOf(names); excludedLocalAlias = alias; return this;
        }

        private final java.util.BitSet touched = new java.util.BitSet();
        private final java.util.BitSet forbidden = new java.util.BitSet();
        void forbidLocal() { forbidden.set(0, bindings.size()); }
        private java.util.function.IntConsumer touchObserver;
        private boolean outerReference;
        private long localReads, outerReads;
        private boolean persistedCollations;
        final java.util.IdentityHashMap<SqlParser.Call, List<HostFunctions.Call>> hostCalls = new java.util.IdentityHashMap<>();
        private List<HostFunction> schemaFunctions;
        Resolver schemaFunctions(List<HostFunction> functions) { schemaFunctions = List.copyOf(functions); return this; }
        List<HostFunction> hostFunctions() { return schemaFunctions != null ? schemaFunctions : meter() == null ? List.of() : meter().environment().functions(); }
        List<HostDependencies.Dependency> routinePins;
        HostRegistry pinnedRegistry;
        Resolver pinned(List<HostDependencies.Dependency> pins) { routinePins = pins; pinnedRegistry = null; return this; }
        Resolver persisted() { persistedCollations = true; return this; }
        boolean persistedCollations() { return persistedCollations; }
        CostMeter meter() { return environment == null ? null : environment.meter(); }
        private boolean immutableHostCalls(SqlParser.Expr syntax) {
            if (syntax == null || hostFunctions().isEmpty()) return true;
            SqlParser.Expr expression = DefaultExpression.unwrap(syntax);
            if (expression instanceof SqlParser.Call call) {
                Expression resolved = HostFunctions.resolve(call, this);
                if (resolved != null && resolved.eval() instanceof HostFunctions.Call host && host.function.volatility() != HostFunction.Volatility.IMMUTABLE) return false;
            }
            for (SqlParser.Expr child : DefaultExpression.children(expression)) if (!immutableHostCalls(child)) return false;
            return true;
        }
        SqlValue literalValue(String text, SqlType type) { return SqlCasts.literal(text, type, environment == null ? null : environment.meter()); }
        long[] referenceUsage() { return new long[] {localReads, outerReads}; }
        boolean outerOnlySince(long[] usage) { return outerReads > usage[1] && localReads == usage[0]; }
        boolean usedOuterReference() { return outerReference; }
        private void markTouched(int index) { if (forbidden.get(index)) throw new SqlException("42P10", "LATERAL reference requires INNER or LEFT JOIN"); localReads++; touched.set(index); if (touchObserver != null) touchObserver.accept(index); }
        Resolver mergeEarlier(Resolver earlier) {
            if (earlier == null) return this;
            var combined = new ArrayList<Binding>(earlier.bindings); combined.addAll(bindings);
            Frame combinedFrame = new Frame(); int boundary = earlier.bindings.size();
            combinedFrame.values = new java.util.AbstractList<>() {
                public int size() { return combined.size(); }
                public SqlValue get(int index) { return index < boundary ? earlier.frame.values.get(index) : frame.values.get(index - boundary); }
            };
            // Preserve the original query's correlation observer when a lookup leaves the merged sibling namespace.
            Resolver outside = earlier.outer == null ? null : new Resolver(arguments, List.of(), new Frame(), earlier.environment, earlier.outer);
            if (outside != null) outside.metadataBridge = true;
            Resolver result = new Resolver(arguments, combined, combinedFrame, environment, outside);
            for (int i = earlier.forbidden.nextSetBit(0); i >= 0; i = earlier.forbidden.nextSetBit(i + 1)) result.forbidden.set(i);
            for (int i = forbidden.nextSetBit(0); i >= 0; i = forbidden.nextSetBit(i + 1)) result.forbidden.set(boundary + i);
            result.touchObserver = index -> { if (index < boundary) earlier.markTouched(index); else markTouched(index - boundary); };
            return result;
        }
        SqlValue planParameter(int index) { return index > 0 && index <= arguments.length ? arguments[index - 1] : null; }
        boolean provenContradiction(SqlParser.Expr expression) { return Contradictions.proven(expression, arguments); }
        boolean[] touched() {
            boolean[] result = new boolean[bindings.size()];
            for (int i = touched.nextSetBit(0); i >= 0; i = touched.nextSetBit(i + 1)) result[i] = true;
            return result;
        }
        Resolver(SqlValue[] arguments) { this(arguments, List.of(), new Frame()); }
        Resolver(SqlValue[] arguments, List<Binding> bindings, Frame frame) {
            this(arguments, bindings, frame, null, null);
        }
        Resolver(SqlValue[] arguments, List<Binding> bindings, Frame frame, QueryEnvironment environment, Resolver outer) {
            this.arguments = arguments; this.bindings = List.copyOf(bindings); this.frame = frame;
            this.environment = environment; this.outer = outer;
        }

        private record Resolved(Expression expression, boolean[] local, boolean[] inherited) {}
        private final java.util.IdentityHashMap<SqlParser.Expr, java.util.Map<SqlType, Resolved>> resolved = new java.util.IdentityHashMap<>();
        private final java.util.IdentityHashMap<SqlParser.Expr, Boolean> constants = new java.util.IdentityHashMap<>();
        private int resolving;

        Expression resolve(SqlParser.Expr syntax, SqlType context) {
            // Dispatch may inspect an operand before supplying a contextual type. Keep the
            // already resolved subtree, keyed by syntax identity (record hashing is recursive).
            // Only forms which consume a hint need a distinct entry for that hint.
            if (!(syntax instanceof SqlParser.Literal || syntax instanceof SqlParser.Parameter
                    || syntax instanceof SqlParser.ArrayConstructor || syntax instanceof SqlParser.RowConstructor
                    || syntax instanceof SqlParser.Conditional || syntax instanceof SqlParser.StoredExpression
                    || syntax instanceof SqlParser.Collate || syntax instanceof SqlParser.StoredValue stored && stored.origin() != null)) context = null;
            resolving++;
            try {
                var variants = resolved.get(syntax);
                Resolved cached = variants == null ? null : variants.get(context);
                if (cached != null) {
                    int index = 0;
                    for (Resolver scope = this; scope != null; scope = scope.outer, index++) {
                        if (cached.local()[index]) scope.localReads++;
                        if (cached.inherited()[index]) scope.outerReads++;
                    }
                    return cached.expression();
                }
                List<long[]> before = new ArrayList<>();
                for (Resolver scope = this; scope != null; scope = scope.outer) before.add(scope.referenceUsage());
                Expression result = resolveInner(syntax, context);
                boolean folded = result.folded || (syntax instanceof SqlParser.Literal || syntax instanceof SqlParser.StoredValue) && result.constant && ConstantFolding.foldable(result);
                result = new Expression(result.declaredType, result.eval, (result.constant || constantSyntax(syntax, constants)) && immutableHostCalls(syntax), CollationDerivation.derive(syntax, result.type, this, result.collation), folded);
                boolean[] local = new boolean[before.size()], inherited = new boolean[before.size()];
                int index = 0;
                for (Resolver scope = this; scope != null; scope = scope.outer, index++) {
                    local[index] = scope.localReads != before.get(index)[0];
                    inherited[index] = scope.outerReads != before.get(index)[1];
                }
                resolved.computeIfAbsent(syntax, ignored -> new java.util.HashMap<>()).put(context, new Resolved(result, local, inherited));
                return result;
            } finally {
                // Resolution reuse never becomes an execution-result cache or crosses plans.
                if (--resolving == 0) { resolved.clear(); constants.clear(); }
            }
        }
        // A compiled kernel uses the existing evaluator over the bound expressions.
        // The private resolver has no SQL or host registrations that can shadow it.
        private List<Expression> kernelInputs;
        Expression kernel(KernelCatalog.Fact fact, List<Expression> inputs, SqlType result) {
            Resolver inner = new Resolver(new SqlValue[0]);
            inner.kernelInputs = inputs;
            List<SqlParser.Expr> slots = new ArrayList<>();
            for (int i = 0; i < inputs.size(); i++) slots.add(new SqlParser.ColumnSlot(i));
            if (fact.builtin().equals("not")) return inner.unary(new SqlParser.Unary("not", slots.getFirst()));
            for (var op : OperatorCatalog.FACTS) {
                if (!op.name().equals(fact.builtin()) || op.arity() != slots.size() || op.symbol().isEmpty()) continue;
                return slots.size() == 1 ? inner.unary(new SqlParser.Unary(op.symbol(), slots.getFirst()))
                    : inner.binaryWritten(new SqlParser.Binary(op.symbol(), slots.getFirst(), slots.getLast()), false);
            }
            if (fact.builtin().isEmpty()) {
                Expression input = inputs.getFirst();
                return new Expression(result, meter -> { meter.operation(); return SqlCasts.cast(input.run(meter), result, meter); }, input.constant());
            }
            return inner.normalizedCall(new SqlParser.Call(fact.builtin(), slots));
        }
        private Expression resolveInner(SqlParser.Expr syntax, SqlType context) {
            if (syntax instanceof SqlParser.Extrema extrema) return extrema(extrema);
            if (syntax instanceof SqlParser.JsonSql json) return JsonSqlFunctions.resolve(json, this);
            if (syntax instanceof SqlParser.Window) throw new SqlException("42P20", "window function is not allowed here");
            if (syntax instanceof SqlParser.ColumnSlot slot) return kernelInputs == null ? columnAt(slot.index()) : kernelInputs.get(slot.index());
            if (syntax instanceof SqlParser.Collate collate) {
                Expression value = resolve(collate.value(), context == null && unknown(collate.value()) ? SqlType.TEXT : context);
                if (!CollationDerivation.collatable(value.type())) throw SqlException.typeMismatch("COLLATE requires text or text array");
                if (meter() != null) meter().environment().collation(collate.name());
                return new Expression(value.type(), value.eval(), value.constant(), CollationDerivation.explicit(collate.name()));
            }
            if (syntax instanceof SqlParser.UnparsedExpression unparsed) throw StoredDefinitions.error(unparsed.detail());
            if (syntax instanceof SqlParser.StoredExpression stored) return resolve(stored.expression(), context);
            if (syntax instanceof SqlParser.Subquery query && environment != null) return environment.subquery(syntax, query.query(), false, this);
            if (syntax instanceof SqlParser.Exists query && environment != null) return environment.subquery(syntax, query.query(), true, this);
            if (syntax instanceof SqlParser.ArrayConstructor array) return ArrayExpressions.constructor(array, context, this);
            if (syntax instanceof SqlParser.Quantified quantified) return quantified.query() != null && environment != null ? environment.quantified(quantified, this) : ArrayExpressions.quantified(quantified, this);
            if (syntax instanceof SqlParser.RowConstructor row) return CompositeExpressions.constructor(row, context, this);
            if (syntax instanceof SqlParser.Field field) return CompositeExpressions.field(field, this);
            if (syntax instanceof SqlParser.Access access) return ArrayExpressions.access(access, this);
            if (syntax instanceof SqlParser.StoredValue stored) {
                if (stored.origin() != null && context != null && context != SqlType.UNKNOWN && !context.equals(stored.value().type())) {
                    Expression refolded = ConstantFolding.refold(stored, context, this, meter());
                    // An f32 constant meets an f64 context through the widening §3.7 folds.
                    return refolded.type() == SqlType.F32 && context == SqlType.F64 && refolded.constant() ? ConstantFolding.coerced(refolded, SqlType.F64) : refolded;
                }
                if (stored.origin() instanceof SqlParser.Cast cast) {
                    SqlType declared = declaredType(cast.target());
                    if (declared.hasDomain()) return new Expression(declared, ignored -> stored.value(), true);
                }
                return constant(stored.value());
            }
            if (syntax instanceof SqlParser.Literal literal) {
                return switch (literal.kind()) {
                    case INTEGER -> {
                        long value;
                        try { value = integer(literal.text()); }
                        catch (SqlException overflow) {
                            var decimal = SqlValue.ofDecimal(Decimal.parse(literal.text()));
                            yield constant(context != null && context.isFloat() ? SqlCasts.cast(decimal, context) : decimal);
                        }
                        if (context == SqlType.I64) yield constant(SqlValue.ofInteger(context, value));
                        if (context != null && context.kind() == SqlType.Kind.DECIMAL) yield constant(SqlValue.ofDecimal(Decimal.of(value)));
                        if (context != null && context.isFloat()) yield constant(SqlValue.ofFloat(context, context == SqlType.F32 ? (double)(float)value : (double)value));
                        yield constant(SqlValue.ofInteger((int)value == value ? SqlType.I32 : SqlType.I64, value));
                    }
                    case DECIMAL -> constant(context != null && context.isFloat()
                        ? SqlCasts.cast(SqlValue.ofDecimal(Decimal.parse(literal.text())), context)
                        : SqlValue.ofDecimal(Decimal.parse(literal.text())));
                    case STRING -> context != null && context.kind() == SqlType.Kind.HOST ? constant(HostTypes.input(literal.text(), context.hostType().readsTypmod() ? context : context.hostBase(), false, meter()))
                        : context == SqlType.DATE && Temporal.clockDate(literal.text()) ? Temporal.dateLiteral(literal.text())
                        : context != null && context.kind() == SqlType.Kind.BPCHAR ? constant(SqlValue.ofBpcharStored(SqlType.BPCHAR, literal.text())) : constant(context != null && switch (context.kind()) {
                        case BYTEA, UUID, DATE, TIME, TIMESTAMP, TIMESTAMPTZ, INTERVAL, JSON, JSONB, JSONPATH, ARRAY, RANGE, COMPOSITE, ENUM -> true;
                        default -> false;
                    } ? SqlCasts.literal(literal.text(), context, environment == null ? null : environment.meter()) : SqlValue.ofText(literal.text()));
                    case WORD -> constant(literal.text().equals("null") ? SqlValue.nullValue(context == null ? SqlType.UNKNOWN : context) : SqlValue.ofBoolean(literal.text().equals("true")));
                    default -> throw new IllegalStateException("unexpected literal kind");
                };
            }
            if (syntax instanceof SqlParser.Name name) {
                Expression expression = lookup(name);
                if (expression == null) throw new SqlException("42703", "column does not exist: " + String.join(".", name.parts()));
                return expression;
            }
            if (syntax instanceof SqlParser.Parameter parameter) {
                if (parameter.index() > arguments.length) {
                    if (environment != null && environment.explainProbe()) return new Expression(context == null ? SqlType.UNKNOWN : context, ignored -> { throw new SqlException("42P02", "missing parameter $" + parameter.index()); }, true);
                    throw new SqlException("42P02", "missing parameter $" + parameter.index());
                }
                SqlValue value = arguments[parameter.index() - 1];
                if (context != null && context.isInteger() && value.type().isInteger()) value = value.isNull() ? SqlValue.nullValue(context) : SqlValue.ofInteger(context, value.asInteger());
                if (context != null && context.kind() == SqlType.Kind.INTERVAL && value.type().kind() == SqlType.Kind.TEXT) value = SqlCasts.cast(value, context);
                if (context != null && context.kind() == SqlType.Kind.ENUM && (value.type().kind() == SqlType.Kind.TEXT || value.isNull() && value.type() == SqlType.UNKNOWN)) value = SqlCasts.cast(value, context);
                if (context != null && context.kind() == SqlType.Kind.HOST && (value.type().kind() == SqlType.Kind.TEXT || value.isNull() && value.type() == SqlType.UNKNOWN)) value = value.isNull() ? SqlValue.nullValue(context.hostBase()) : HostTypes.input(value.asText(), context.hostBase(), false, meter());
                return constant(value);
            }
            if (syntax instanceof SqlParser.Cast cast) {
                SqlType declared = declaredType(cast.target());
                DomainChecks.Plan plan = environment == null ? null : DomainChecks.plan(declared, environment);
                Expression base = cast(cast, declared.erased());
                if (plan == null) return base;
                // A cast to a domain is one more node (one operator_eval), then the plan (domain.md §3).
                boolean domainCast = declared.hasDomain();
                return new Expression(declared, meter -> { SqlValue value = base.run(meter); if (domainCast) meter.operation(); plan.apply(value, meter); return value; }, false, base.collation());
            }
            if (syntax instanceof SqlParser.Unary unary) return unary(unary);
            if (syntax instanceof SqlParser.Binary binary) return binary(binary, false);
            if (syntax instanceof SqlParser.Between between) {
                Expression result = binary(new SqlParser.Binary("and", new SqlParser.Binary(">=", between.subject(), between.lower()), new SqlParser.Binary("<=", between.subject(), between.upper())), false);
                return between.negated() ? negate(result) : result;
            }
            if (syntax instanceof SqlParser.In in) {
                if (in.query() != null && environment != null) return environment.membership(in, this);
                if (in.query() != null) throw new SqlException("0A000", "IN subquery execution is not connected yet");
                List<Expression> comparisons = new ArrayList<>();
                // The common type of a bpchar subject and its list reads a text element as bpchar (bpchar.md §5).
                boolean bpcharSubject = !unknown(in.subject()) && !(in.subject() instanceof SqlParser.Parameter) && resolve(in.subject(), null).type.kind() == SqlType.Kind.BPCHAR;
                for (SqlParser.Expr candidate : in.values()) {
                    SqlParser.Expr element = candidate;
                    if (bpcharSubject && !(candidate instanceof SqlParser.Literal) && !(candidate instanceof SqlParser.Parameter) && resolve(candidate, null).type.kind() == SqlType.Kind.TEXT)
                        element = new SqlParser.Cast(candidate, new SqlParser.TypeName("bpchar", -1, -1, 0));
                    comparisons.add(binary(new SqlParser.Binary("=", in.subject(), element), false));
                }
                Expression result = new Expression(SqlType.BOOLEAN, meter -> {
                    for (int i = 1; i < comparisons.size(); i++) meter.operation();
                    boolean unknown = false;
                    for (Expression comparison : comparisons) {
                        SqlValue value = comparison.run(meter);
                        if (value.isNull()) unknown = true;
                        else if (value.asBoolean()) return SqlValue.ofBoolean(true);
                    }
                    return unknown ? SqlValue.nullValue(SqlType.BOOLEAN) : SqlValue.ofBoolean(false);
                });
                return in.negated() ? negate(result) : result;
            }
            if (syntax instanceof SqlParser.Call call) {
                if (call.name().equals("merge_action")) {
                    if (environment == null || environment.mergeAction == null) throw new SqlException("42601", "merge_action() is only valid in MERGE RETURNING");
                    if (!call.args().isEmpty()) throw new SqlException("42883", "merge_action() takes no arguments");
                    return environment.mergeAction;
                }
                if (WindowPlan.lookup(call) != null || HostWindow.bind(call, this) != null) throw new SqlException("42809", "window function requires OVER");
                return call(call);
            }
            if (syntax instanceof SqlParser.Conditional conditional) return conditional(conditional, context);
            if (syntax instanceof SqlParser.Assigned assigned) {
                Expression coerced = Engine.assignment(this, assigned.value(), assigned.type());
                return new Expression(assigned.type(), meter -> { meter.operation(); return coerced.run(meter); }, false, coerced.collation());
            }
            throw new SqlException("0A000", "expression is not implemented yet");
        }
        /** The enum type of a unified list's first enum member, which its bind parameters take (enum.md §6). */
        SqlType enumHint(List<SqlParser.Expr> members) {
            for (SqlParser.Expr member : members) {
                if (member == null || member instanceof SqlParser.Literal || member instanceof SqlParser.Parameter) continue;
                SqlType type = resolve(member, null).type();
                if (type.kind() == SqlType.Kind.ENUM) return type;
            }
            return null;
        }
        List<Binding> metadataBindings() { return bindings; }
        Resolver metadataOuter() {
            Resolver next = outer;
            while (next != null && next.metadataBridge) next = next.outer;
            return next;
        }
        boolean hasColumn(SqlParser.Name name) { return lookup(name) != null; }
        SqlParser.Name canonicalColumn(SqlParser.Name name) {
            List<Binding> matches = bindings.stream().filter(binding -> binding.name().equals(name.parts().getLast()) && (name.parts().size() == 1 && !binding.qualifiedOnly() || name.parts().size() > 1 && binding.qualifier().equals(name.parts().subList(0, name.parts().size() - 1)))).toList();
            if (matches.size() == 1) { var parts = new ArrayList<>(matches.getFirst().qualifier()); parts.add(matches.getFirst().name()); return new SqlParser.Name(parts); }
            return matches.isEmpty() && outer != null ? outer.canonicalColumn(name) : name;
        }
        private Expression lookup(SqlParser.Name name) {
            Expression column = lookup(name, false);
            return column != null || name.parts().size() != 1 ? column : lookup(name, true);
        }
        private Expression lookup(SqlParser.Name name, boolean wholeRow) {
                if (name.parts().size() == 1 && (excludedLocalNames.contains(name.parts().getFirst()) || name.parts().getFirst().equals(excludedLocalAlias))
                    || name.parts().size() > 1 && name.parts().get(name.parts().size() - 2).equals(excludedLocalAlias)) return null;

                if (wholeRow) {
                    var positions = new ArrayList<Integer>(); var fields = new ArrayList<SqlType.Field>(); var virtuals = new java.util.HashMap<Integer, Expression>();
                    boolean nullable = false; int sentinel = -1;
                    for (int i = 0; i < bindings.size(); i++) {
                        Binding binding = bindings.get(i);
                        if (!binding.whole().allowed() || !binding.qualifier().equals(name.parts())) continue;
                        if (binding.scalarFunction()) { markTouched(i); int column = i; return new Expression(binding.type(), ignored -> frame.values.get(column), false, binding.collation()); }
                        positions.add(i); fields.add(new SqlType.Field(binding.whole().name(), binding.declaredType()));
                        if (binding.virtual()) virtuals.put(i, virtualExpansion(i));
                        nullable |= binding.whole().nullable(); if (sentinel < 0 && binding.whole().notNull()) sentinel = i;
                    }
                    if (!positions.isEmpty()) {
                        if (persistedCollations) throw new SqlException("0A000", "whole-row references are not supported in persisted indexes");
                        if (nullable && sentinel < 0) throw new SqlException("0A000", "a nullable whole-row reference requires a NOT NULL column");
                        positions.forEach(this::markTouched); SqlType type = SqlType.record(fields); int guard = nullable ? sentinel : -1;
                        return new Expression(type, meter -> {
                            if (guard >= 0) { meter.operation(); meter.operation(); if (frame.values.get(guard).isNull()) return SqlValue.nullValue(type); }
                            meter.operation(); var values = new ArrayList<SqlValue>(positions.size());
                            for (int position : positions) values.add(virtuals.containsKey(position) ? virtuals.get(position).run(meter) : frame.values.get(position));
                            return SqlValue.ofComposite(type, values);
                        });
                    }
                }
                int found = -1;
                List<String> prefix = name.parts().subList(0, name.parts().size() - 1);
                for (int i = 0; i < bindings.size(); i++) {
                    Binding binding = bindings.get(i);
                    boolean qualifierMatches = prefix.isEmpty() && !binding.qualifiedOnly || !prefix.isEmpty() && prefix.equals(binding.qualifier)
                        || prefix.size() == 1 && !binding.qualifier.isEmpty() && prefix.getFirst().equals(binding.qualifier.getLast());
                    if (wholeRow ? binding.scalarFunction() && binding.qualifier().equals(name.parts()) : binding.name.equals(name.parts().getLast()) && qualifierMatches) {
                        if (found >= 0) throw new SqlException("42702", "ambiguous column: " + name.parts().getLast());
                        if (forbidden.get(i)) throw new SqlException("42P10", "LATERAL reference requires INNER or LEFT JOIN");
                        found = i;
                    }
                }
                if (found < 0 && groupedBindings.stream().anyMatch(binding -> binding.name().equals(name.parts().getLast()) && (prefix.isEmpty() && !binding.qualifiedOnly() || !prefix.isEmpty() && prefix.equals(binding.qualifier()))))
                    throw new SqlException("42803", "subquery uses ungrouped column: " + String.join(".", name.parts()));
                if (found < 0 && outer != null) {
                    if (!prefix.isEmpty() && bindings.stream().anyMatch(binding -> prefix.equals(binding.qualifier)
                        || prefix.size() == 1 && !binding.qualifier.isEmpty() && prefix.getFirst().equals(binding.qualifier.getLast()))) return null;
                    Expression inherited = outer.lookup(name, wholeRow);
                    if (inherited != null) { outerReference = true; outerReads++; if (environment != null) environment.markCorrelated(); return inherited; }
                }
                if (found < 0) {
                    if (!prefix.isEmpty() && bindings.stream().noneMatch(binding -> prefix.equals(binding.qualifier)
                        || prefix.size() == 1 && !binding.qualifier.isEmpty() && prefix.getFirst().equals(binding.qualifier.getLast()))) {
                        throw new SqlException("42P01", "relation does not exist: " + String.join(".", prefix));
                    }
                    return null;
                }
                return columnAt(found);
        }
        /** The column at {@code index}: its slot, or a virtual generated column's expansion (generated-columns.md §5). */
        Expression columnAt(int index) {
            markTouched(index);
            Binding binding = bindings.get(index);
            if (binding.virtual()) return virtualExpansion(index);
            return new Expression(binding.declaredType, ignored -> frame.values.get(index), false, binding.collation());
        }
        /**
         * A virtual column's expansion (generated-columns.md §5.1–§5.3): its generation expression over the same
         * relation instance under the catalog column names, coerced to the column's type and typmod, guarded on a
         * NULL-extendable relation.
         */
        private Expression virtualExpansion(int index) {
            Binding binding = bindings.get(index);
            Virtual virtual = binding.whole().virtual();
            Object relation = binding.whole().relation();
            StoredDefinitions.require(virtual.expression(), "generation expression of column \"" + virtual.column() + "\" of table \"" + virtual.table() + "\"");
            List<Binding> scope = new ArrayList<>(bindings.size());
            int guard = -1;
            for (Binding other : bindings) {
                boolean same = relation != null && other.whole().relation() == relation;
                if (same) scope.add(new Binding(List.of(virtual.table()), other.whole().name(), other.type(), false, false, other.collation()));
                else scope.add(new Binding(List.of("\u0000"), "\u0000", other.type(), true, false, other.collation()));
                if (same && guard < 0 && other.whole().notNull() && !other.virtual()) guard = scope.size() - 1;
            }
            boolean nullable = binding.whole().nullable() && !nullPropagating(virtual.expression().expression());
            if (nullable && guard < 0) throw new SqlException("0A000", "cannot read virtual generated column \"" + virtual.column() + "\" of a relation an outer join may NULL-extend");
            Resolver body = new Resolver(arguments, scope, frame, environment, null).pinned(virtual.expression().dependencies());
            body.touchObserver = this::markTouched;
            SqlType type = virtual.type();
            Expression bare = body.resolve(virtual.expression(), type.isComposite() ? null : type);
            Expression expansion = bare;
            if (!bare.type().equals(type) || !type.equals(type.withoutModifiers())) {
                Expression coerced = Engine.assignment(body, virtual.expression(), type);
                expansion = new Expression(type, meter -> { meter.operation(); return coerced.run(meter); }, false, binding.collation());
            }
            if (!nullable) return expansion;
            int test = guard; Expression value = expansion; markTouched(test);
            return new Expression(type, meter -> {
                meter.operation(); meter.operation();
                return frame.values.get(test).isNull() ? SqlValue.nullValue(type) : value.run(meter);
            }, false, binding.collation());
        }
        /**
         * {@code syntax} with every reference to a virtual generated column written out as its expansion, in this
         * scope's names (generated-columns.md §5.1): what the syntax-driven planner consumers (conjunct order, access
         * paths, estimates) see. Nested queries are left to their own scopes.
         */
        SqlParser.Expr expandSyntax(SqlParser.Expr syntax) {
            if (syntax == null || !anyVirtual() || !readsVirtual(syntax)) return syntax;
            return WindowSyntax.map(syntax, node -> node instanceof SqlParser.Name name ? virtualSyntax(name) : node);
        }
        /** Whether {@code syntax} (outside nested queries) names a virtual column of this scope; an unchanged tree keeps its identity. */
        private boolean readsVirtual(SqlParser.Expr syntax) {
            boolean[] found = {false};
            WindowSyntax.map(syntax, node -> { if (node instanceof SqlParser.Name name && virtualSyntax(name) != name) found[0] = true; return node; });
            return found[0];
        }
        private boolean anyVirtual() {
            for (Resolver scope = this; scope != null; scope = scope.outer) for (Binding binding : scope.bindings) if (binding.virtual()) return true;
            return false;
        }
        private SqlParser.Expr virtualSyntax(SqlParser.Name name) {
            List<String> prefix = name.parts().subList(0, name.parts().size() - 1);
            int found = -1; boolean qualifierSeen = false;
            for (int i = 0; i < bindings.size(); i++) {
                Binding binding = bindings.get(i);
                boolean qualifier = !prefix.isEmpty() && (prefix.equals(binding.qualifier) || prefix.size() == 1 && !binding.qualifier.isEmpty() && prefix.getFirst().equals(binding.qualifier.getLast()));
                qualifierSeen |= qualifier;
                if (!binding.name.equals(name.parts().getLast()) || !(prefix.isEmpty() && !binding.qualifiedOnly || qualifier)) continue;
                if (found >= 0) return name;
                found = i;
            }
            if (found < 0) return outer != null && !qualifierSeen ? outer.virtualSyntax(name) : name;
            Binding binding = bindings.get(found);
            if (!binding.virtual()) return name;
            Virtual virtual = binding.whole().virtual();
            if (!StoredDefinitions.parsed(virtual.expression())) return name;
            Object relation = binding.whole().relation();
            java.util.Map<String, SqlParser.Name> visible = new java.util.HashMap<>(); SqlParser.Name guard = null;
            for (Binding other : bindings) if (other.whole().relation() == relation) {
                var parts = new ArrayList<>(other.qualifier()); parts.add(other.name()); SqlParser.Name reference = new SqlParser.Name(parts);
                visible.put(other.whole().name(), reference);
                if (guard == null && other.whole().notNull() && !other.virtual()) guard = reference;
            }
            SqlParser.Expr expansion = WindowSyntax.map(virtual.expression().expression(), node -> node instanceof SqlParser.Name n && visible.containsKey(n.parts().getLast()) ? visible.get(n.parts().getLast()) : node);
            if (coerces(found)) expansion = new SqlParser.Assigned(expansion, virtual.type());
            if (binding.whole().nullable() && !nullPropagating(virtual.expression().expression()) && guard != null)
                expansion = new SqlParser.Conditional(null, List.of(new SqlParser.Unary("is null", guard)), List.of(new SqlParser.Literal(Lexer.Kind.WORD, "null")), expansion);
            return expansion;
        }
        private List<Binding> virtualScope(int index) {
            Virtual virtual = bindings.get(index).whole().virtual();
            Object relation = bindings.get(index).whole().relation();
            List<Binding> scope = new ArrayList<>(bindings.size());
            for (Binding other : bindings) scope.add(relation != null && other.whole().relation() == relation
                ? new Binding(List.of(virtual.table()), other.whole().name(), other.type(), false, false, other.collation())
                : new Binding(List.of("\u0000"), "\u0000", other.type(), true, false, other.collation()));
            return scope;
        }
        /** Whether the expansion of the virtual column at {@code index} carries the assignment coercion (§5.2). */
        private boolean coerces(int index) {
            Virtual virtual = bindings.get(index).whole().virtual();
            if (!virtual.type().equals(virtual.type().withoutModifiers())) return true;
            return !new Resolver(arguments, virtualScope(index), new Frame(), environment, null).resolve(virtual.expression(), virtual.type().isComposite() ? null : virtual.type()).type().equals(virtual.type());
        }
        /** generated-columns.md §5.3: NULL whenever every column it reads is NULL, by a conservative syntactic rule. */
        static boolean nullPropagating(SqlParser.Expr expression) {
            expression = DefaultExpression.unwrap(expression);
            if (expression instanceof SqlParser.Name) return true;
            if (expression instanceof SqlParser.Cast cast) return nullPropagating(cast.value());
            if (expression instanceof SqlParser.Unary unary) return (unary.op().equals("-") || unary.op().equals("+")) && nullPropagating(unary.value());
            if (expression instanceof SqlParser.Binary binary && List.of("+", "-", "*", "/", "%", "=", "<>", "!=", "<", "<=", ">", ">=").contains(binary.op()))
                return nullPropagating(binary.left()) || nullPropagating(binary.right());
            return false;
        }
        private static Expression negate(Expression operand) {
            return new Expression(SqlType.BOOLEAN, meter -> { meter.operation(); SqlValue value = operand.run(meter); return value.isNull() ? value : SqlValue.ofBoolean(!value.asBoolean()); });
        }

        private Expression cast(SqlParser.Cast cast, SqlType target) {
            if (target == SqlType.DATE && cast.value() instanceof SqlParser.Literal text && text.kind() == Lexer.Kind.STRING && Temporal.clockDate(text.text())) return Temporal.dateLiteral(text.text());
            if (target.isComposite() && cast.value() instanceof SqlParser.RowConstructor row) {
                Expression value = CompositeExpressions.constructor(row, target, this, true);
                // Each scalar field takes an explicit cast, free when it folds (planner.md §3.7).
                long casts = CompositeExpressions.fieldCasts(row, target, this);
                return new Expression(target, meter -> { if (casts != 0) { meter.charge(casts * Costs.OPERATOR_EVAL); meter.guard(); } return value.run(meter); }, value.constant());
            }
            // A bind parameter cast to a non-numeric, non-boolean scalar declares the parameter's
            // type (api.md §5): the parameter is the operand itself, with no cast node to charge.
            if (cast.value() instanceof SqlParser.Parameter bound && bound.index() <= arguments.length && (target.equals(SqlType.TEXT) || switch (target.kind()) {
                    case BYTEA, UUID, JSON, JSONB, JSONPATH, DATE, TIME, TIMESTAMP, TIMESTAMPTZ, INTERVAL -> true;
                    default -> false; })) {
                Expression parameter = resolve(cast.value(), target);
                if (parameter.type.equals(target)) return parameter;
                if (!SqlCasts.allowed(parameter.type, target)) throw new SqlException("42846", "cannot cast " + parameter.type + " to " + target);
                SqlValue source = arguments[bound.index() - 1];
                return constant(source.isNull() ? SqlValue.nullValue(target) : SqlCasts.cast(source, target));
            }
            SqlType inputContext = unknown(cast.value()) || target.kind() == SqlType.Kind.ARRAY && cast.value() instanceof SqlParser.ArrayConstructor array && ArrayExpressions.needsContext(array) ? target
                : null;
            Expression operand = resolve(cast.value(), inputContext);
            Expression registered = HostCasts.explicit(operand, target, this);
            if (registered != null) return registered;
            // A cast naming the typmod a host value already has is not applied again (host-types.md §2.5).
            if (hostTypmodCast(operand.type, target) && operand.type.equals(target)) return operand;
            if (unknown(cast.value())) {
                SqlValue value = SqlValue.nullValue(target);
                if (target.kind() == SqlType.Kind.ARRAY || target.kind() == SqlType.Kind.RANGE || target.isComposite() || target.kind() == SqlType.Kind.TEXT || target == SqlType.JSONPATH) return constant(value);
                return new Expression(target, meter -> { meter.operation(); return value; }, true);
            }
            if ((target.kind() == SqlType.Kind.RANGE || target.kind() == SqlType.Kind.ARRAY) && operand.type.equals(target)) return operand;
            if (operand.type.kind() == SqlType.Kind.RECORD && target.kind() == SqlType.Kind.COMPOSITE || !SqlCasts.allowed(operand.type, target) && (operand.type.isComposite() || target.isComposite())) throw CompositeValues.cannotCast();
            if (!SqlCasts.allowed(operand.type, target)) throw SqlCasts.missing(operand.type, target);
            if (cast.value() instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING) {
                SqlValue parsed = SqlCasts.literal(literal.text(), target, environment == null ? null : environment.meter());
                if (target.isComposite()) return new Expression(target, meter -> { meter.operation(); return parsed; }, true);
                return constant(parsed);
            }
            // An array cast to a host typmod charges one typmod_apply call per non-NULL element (host-types.md §2.5).
            if (hostTypmodCast(operand.type, target) && target.kind() == SqlType.Kind.ARRAY) return new Expression(target, meter -> {
                SqlValue source = operand.run(meter);
                if (!source.isNull()) for (SqlValue element : source.asArray().elements()) if (!element.isNull()) { meter.charge(Costs.OPERATOR_EVAL); meter.guard(); }
                return SqlCasts.cast(source, target, meter);
            });
            return new Expression(target, meter -> {
                meter.operation(); SqlValue source = operand.run(meter);
                SqlValue result = SqlCasts.cast(source, target, meter);
                if (!operand.constant && !result.isNull()) {
                    if (target.kind() == SqlType.Kind.TEXT) {
                        if (operand.type == SqlType.JSONB) meter.scalarInput(source.asJsonb().renderedBytes());
                        else if (operand.type == SqlType.BYTEA) meter.scalarInput(2L + 2L * source.asBytes().length);
                        else if (operand.type.kind() == SqlType.Kind.ARRAY || operand.type.isComposite()) meter.scalarInput(SqlText.encodedLength(Temporal.renderValue(source, meter.zone())));
                    } else if (target == SqlType.JSON && operand.type == SqlType.JSONB) meter.scalarInput(source.asJsonb().renderedBytes());
                    else if (target.kind() == SqlType.Kind.ARRAY && target.element().kind() == SqlType.Kind.TEXT && operand.type.kind() == SqlType.Kind.ARRAY && operand.type.element() == SqlType.BYTEA) meter.scalarInput(MemoryAccount.payload(result));
                }
                return result;
            });
        }

        QueryEnvironment environment() { return environment; }
        /** The type a type name denotes in an expression: a domain reads as its erased base (domain.md §2). */
        SqlType type(SqlParser.TypeName type) { return declaredType(type).erased(); }
        /** The type a type name declares, keeping a domain use ({@code d} or {@code d[]}) for a declaration site. */
        SqlType declaredType(SqlParser.TypeName type) {
            SqlType result;
            try { result = SqlType.named(type.name()); }
            catch (SqlException failure) {
                HostType host = environment == null ? null : environment.hostType(type.name());
                if (host == null && meter() != null && meter().environment() != null) host = meter().environment().hostType(type.name());
                if (host != null) {
                    SqlType use = HostTypes.use(host, type);
                    return type.dimensions() == 0 ? use : SqlType.array(use);
                }
                result = environment == null ? null : environment.namedType(type.name()); if (result == null) throw failure;
            }
            if (result.kind() == SqlType.Kind.DOMAIN) {
                if (type.precision() != -1 || type.intervalFields() != 0) throw new SqlException("42601", "type modifier is not allowed for type \"" + result.name() + "\"");
                SqlType use = result.definition().use();
                if (type.dimensions() == 0) return use;
                if (use.kind() == SqlType.Kind.ARRAY) throw new SqlException("0A000", "an array of domain \"" + result.name() + "\" over an array type is not supported");
                return SqlType.array(use);
            }
            if (result.kind() == SqlType.Kind.INTERVAL) {
                if (type.intervalFields() != 0 || type.precision() >= 0) result = SqlType.interval(type.intervalFields(), type.precision());
                return type.dimensions() == 0 ? result : SqlType.array(result);
            }
            if (type.precision() != -1) {
                if (result.kind() == SqlType.Kind.DECIMAL) result = SqlType.decimal(type.precision(), type.scale());
                else if (result.kind() == SqlType.Kind.TEXT) result = SqlType.varchar(type.precision());
                else if (result.kind() == SqlType.Kind.TIMESTAMP || result.kind() == SqlType.Kind.TIMESTAMPTZ) result = SqlType.timestamp(result.kind() == SqlType.Kind.TIMESTAMPTZ, type.precision());
                else if (result.kind() == SqlType.Kind.TIME) result = SqlType.time(type.precision());
                else if (result.kind() == SqlType.Kind.BPCHAR) result = SqlType.bpchar(type.precision());
                else throw new SqlException("0A000", "type modifier is not implemented yet");
            }
            if (type.dimensions() != 0) result = SqlType.array(result);
            return result;
        }

        private Expression unary(SqlParser.Unary syntax) {
            Expression jsonPredicate = JsonPredicates.resolve(syntax, this); if (jsonPredicate != null) return jsonPredicate;
            String op = syntax.op();
            if ((op.equals("-") || op.equals("+")) && unknownOperand(syntax.value())) throw new SqlException("42725", "operator is not unique: " + op + " unknown");
            Expression operand = resolve(syntax.value(), op.equals("not") ? SqlType.BOOLEAN : null);
            if (SqlParser.prefixOperator(op) || op.equals("-") && !operand.type.isNumeric() && operand.type.kind() != SqlType.Kind.INTERVAL) {
                Expression host = HostOperators.prefix(syntax, operand, this);
                if (host != null) return host;
                throw new SqlException("42883", "operator does not exist: " + op + " " + operand.type);
            }
            if (op.equals("not") && operand.type != SqlType.BOOLEAN) throw new SqlException("42804", "NOT requires boolean");
            if (op.equals("+") || op.equals("-")) {
                if (op.equals("-") && operand.type.kind() == SqlType.Kind.INTERVAL) return TemporalOps.negateInterval(operand);
                if (!operand.type.isNumeric()) throw new SqlException("42883", "numeric unary operator requires numeric input");
                return new Expression(operand.type, meter -> {
                    meter.operation(); SqlValue value = operand.run(meter);
                    if (value.isNull() || op.equals("+")) return value;
                    if (value.type().isInteger()) {
                        try { return SqlValue.ofInteger(value.type(), Math.negateExact(value.asInteger())); }
                        catch (ArithmeticException error) { throw SqlException.numericOverflow(); }
                    }
                    if (value.type().isFloat()) return SqlValue.ofFloat(value.type(), -value.asFloat());
                    return SqlValue.ofDecimal(value.asDecimal().negate());
                });
            }
            return new Expression(SqlType.BOOLEAN, meter -> {
                meter.operation(); SqlValue value = operand.run(meter);
                return switch (op) {
                    case "not" -> value.isNull() ? value : SqlValue.ofBoolean(!value.asBoolean());
                    case "is null", "is unknown" -> SqlValue.ofBoolean(value.type().isComposite() ? CompositeValues.allNull(value) : value.isNull());
                    case "is not null", "is not unknown" -> SqlValue.ofBoolean(value.type().isComposite() ? CompositeValues.allPresent(value) : !value.isNull());
                    case "is true" -> SqlValue.ofBoolean(!value.isNull() && value.asBoolean());
                    case "is false" -> SqlValue.ofBoolean(!value.isNull() && !value.asBoolean());
                    case "is not true" -> SqlValue.ofBoolean(value.isNull() || !value.asBoolean());
                    case "is not false" -> SqlValue.ofBoolean(value.isNull() || value.asBoolean());
                    default -> throw new SqlException("0A000", "unary expression not implemented");
                };
            });
        }

        Expression binary(SqlParser.Binary syntax, boolean filterContext) {
            if (filterContext && syntax.op().equals("and")) {
                List<SqlParser.Expr> terms = FilterRules.terms(syntax);
                List<Expression> expressions = new ArrayList<>();
                for (SqlParser.Expr term : terms) {
                    Expression expression = predicate(term);
                    if (expression.type() != SqlType.BOOLEAN) throw SqlException.typeMismatch("logical operator requires boolean");
                    expressions.add(expression);
                }
                // planner.md §3.0 sorts the resolved AND chain, in which a BETWEEN is two comparisons.
                List<SqlParser.Expr> split = FilterRules.orderTerms(syntax);
                List<Integer> order = new ArrayList<>();
                for (int i = 0; i < split.size(); i++) order.add(i);
                order.sort(java.util.Comparator.<Integer>comparingInt(i -> FilterRules.correlated(split.get(i), environment) ? 1 : 0)
                    .thenComparingLong(i -> FilterRules.nodes(expandSyntax(split.get(i)), environment)));
                boolean changed = false;
                for (int i = 0; i < order.size(); i++) changed |= order.get(i) != i;
                List<Expression> chain = new ArrayList<>();
                if (changed) for (SqlParser.Expr term : split) chain.add(split.size() == terms.size() ? expressions.get(chain.size()) : predicate(term));
                if (changed) return new Expression(SqlType.BOOLEAN, meter -> {
                    meter.charge((chain.size() - 1L) * Costs.OPERATOR_EVAL); meter.guard();
                    for (int index : order) {
                        SqlValue value = chain.get(index).run(meter);
                        if (value.isNull() || !value.asBoolean()) return value;
                    }
                    return SqlValue.ofBoolean(true);
                });
                return filterWritten(syntax, expressions.iterator());
            }
            if ((syntax.op().equals("~") || syntax.op().equals("~~")) && HostOperators.registered(syntax.op(), this)) {
                if (!HostFunctions.unknownArgument(syntax.left())) {
                    Expression host = HostOperators.resolve(syntax, this);
                    if (host != null) return host;
                }
                return binaryWritten(syntax, filterContext);
            }
            if (SqlParser.genericOperator(syntax.op())) {
                if (HostOperators.registered(syntax.op(), this)) {
                    Expression host = HostOperators.resolve(syntax, this);
                    if (host != null) return host;
                } else {
                    resolve(syntax.left(), null);
                    resolve(syntax.right(), null);
                }
                throw new SqlException("42883", "operator does not exist: " + syntax.op());
            }
            if (!HostOperators.registered(syntax.op(), this)) return binaryWritten(syntax, filterContext);
            // Two unknown operands weigh every operator of the symbol (host-types.md §6.2): the host
            // slots' category against the built-in ones', so only || (category S) or a host-only symbol resolves.
            if (HostFunctions.unknownArgument(syntax.left()) && HostFunctions.unknownArgument(syntax.right()) && !syntax.op().equals("||")) {
                if (!syntax.op().equals("<<=") && !syntax.op().equals(">>=")) throw new SqlException("42725", "operator is not unique: unknown " + syntax.op() + " unknown");
                Expression host = HostOperators.resolve(syntax, this);
                if (host != null) return host;
            }
            // extensibility.md §4.2.2: the built-in resolution first; host operators only when it fails.
            try { return binaryWritten(syntax, filterContext); }
            catch (SqlException builtin) {
                Expression host;
                try { host = HostOperators.resolve(syntax, this); }
                catch (SqlException failure) { if (failure.sqlState().equals("42725")) throw failure; throw builtin; }
                if (host == null) throw builtin;
                return host;
            }
        }
        Expression predicate(SqlParser.Expr syntax) {
            if (syntax instanceof SqlParser.Between between && !between.negated()) return binary(new SqlParser.Binary("and", new SqlParser.Binary(">=", between.subject(), between.lower()), new SqlParser.Binary("<=", between.subject(), between.upper())), true);
            return syntax instanceof SqlParser.Binary binary && binary.op().equals("and") ? binary(binary, true) : resolve(syntax, SqlType.BOOLEAN);
        }
        Expression writtenPredicate(SqlParser.Expr syntax) {
            if (syntax instanceof SqlParser.Binary binary && binary.op().equals("and")) {
                Expression left = writtenPredicate(binary.left()), right = writtenPredicate(binary.right());
                if (left.type() != SqlType.BOOLEAN || right.type() != SqlType.BOOLEAN) throw SqlException.typeMismatch("logical operator requires boolean");
                return new Expression(SqlType.BOOLEAN, meter -> { meter.operation(); SqlValue value = left.run(meter); return value.isNull() || !value.asBoolean() ? value : right.run(meter); });
            }
            return resolve(syntax, SqlType.BOOLEAN);
        }
        private Expression filterWritten(SqlParser.Expr syntax, java.util.Iterator<Expression> terms) {
            if (!(syntax instanceof SqlParser.Binary binary) || !binary.op().equals("and")) return terms.next();
            Expression left = filterWritten(binary.left(), terms), right = filterWritten(binary.right(), terms);
            return new Expression(SqlType.BOOLEAN, meter -> {
                meter.operation(); SqlValue first = left.run(meter);
                return first.isNull() || !first.asBoolean() ? first : right.run(meter);
            });
        }
        private Expression binaryWritten(SqlParser.Binary syntax, boolean filterContext) {
            String op = syntax.op();
            if (environment != null && syntax.left() instanceof SqlParser.RowConstructor && syntax.right() instanceof SqlParser.Subquery
                    && List.of("=", "<>", "!=", "<", ">", "<=", ">=").contains(op)) return environment.rowComparison(syntax, this);
            if (List.of("+", "-", "*", "/", "%").contains(op) && unknownOperand(syntax.left()) && unknownOperand(syntax.right()))
                throw new SqlException("42725", "operator is not unique: unknown " + op + " unknown");
            Expression textConcat = TextConcat.resolve(syntax, this); if (textConcat != null) return textConcat;
            Expression regex = RegexFunctions.binary(syntax, this); if (regex != null) return regex;
            Expression like = LikePatterns.binary(syntax, this); if (like != null) return like;
            Expression jsonBinary = JsonOperators.binary(syntax, this);
            if (jsonBinary != null) return jsonBinary;
            Expression rangeBinary = RangeFunctions.binary(syntax, this);
            if (rangeBinary != null) return rangeBinary;
            Expression arrayBinary = ArrayFunctions.binary(syntax, this);
            if (arrayBinary != null) return arrayBinary;
            if (op.equals("and") || op.equals("or")) {
                Expression left = filterContext && syntax.left() instanceof SqlParser.Binary b && b.op().equals("and") ? binary(b, true) : resolve(syntax.left(), SqlType.BOOLEAN);
                Expression right = filterContext && syntax.right() instanceof SqlParser.Binary b && b.op().equals("and") ? binary(b, true) : resolve(syntax.right(), SqlType.BOOLEAN);
                if (left.type != SqlType.BOOLEAN || right.type != SqlType.BOOLEAN) throw new SqlException("42804", "logical operator requires boolean");
                return new Expression(SqlType.BOOLEAN, meter -> {
                    meter.operation(); SqlValue a = left.run(meter);
                    if (op.equals("and") && (filterContext && a.isNull() || !a.isNull() && !a.asBoolean())) return a;
                    if (op.equals("or") && !a.isNull() && a.asBoolean()) return a;
                    SqlValue b = right.run(meter);
                    if (!b.isNull() && b.asBoolean() == op.equals("or")) return b;
                    if (a.isNull() || b.isNull()) return SqlValue.nullValue(SqlType.BOOLEAN);
                    return b;
                });
            }
            boolean compare = switch (op) { case "=", "<>", "!=", "<", ">", "<=", ">=", "is distinct from", "is not distinct from" -> true; default -> false; };
            Expression a, b;
            if (compare && (syntax.left() instanceof SqlParser.Parameter || syntax.right() instanceof SqlParser.Parameter)) {
                a = resolve(syntax.left(), null); b = resolve(syntax.right(), null);
                if (unknown(syntax.left()) || syntax.left() instanceof SqlParser.Parameter && (b.type.kind() == SqlType.Kind.ENUM || b.type.kind() == SqlType.Kind.HOST)) a = resolve(syntax.left(), b.type);
                if (unknown(syntax.right()) || syntax.right() instanceof SqlParser.Parameter && (a.type.kind() == SqlType.Kind.ENUM || a.type.kind() == SqlType.Kind.HOST)) b = resolve(syntax.right(), a.type);
            } else if (unknown(syntax.left()) || adaptableLiteral(syntax.left()) && !adaptableLiteral(syntax.right()) && !unknown(syntax.right())) {
                b = resolve(syntax.right(), null); a = resolve(syntax.left(), operatorContext(op, syntax.left(), b.type, true));
            } else {
                a = resolve(syntax.left(), null);
                if (a.type.isHost() && a.type.hostType().codec() == SqlType.JSONB && !compare && !HostOperators.registered(op, this))
                    throw new SqlException("42883", "operator does not exist: " + op);
                b = resolve(syntax.right(), operatorContext(op, syntax.right(), a.type, false));
            }
            if (a.type.kind() == SqlType.Kind.BPCHAR && b.type.kind() == SqlType.Kind.TEXT) a = stripped(a);
            else if (b.type.kind() == SqlType.Kind.BPCHAR && a.type.kind() == SqlType.Kind.TEXT) b = stripped(b);
            if (compare && a.type.isComposite() && b.type.isComposite()) {
                boolean direct = syntax.left() instanceof SqlParser.RowConstructor && syntax.right() instanceof SqlParser.RowConstructor;
                SqlParser.Expr lhs = CompositeExpressions.comparisonRow(syntax.left(), a.type, b.type, direct);
                SqlParser.Expr rhs = CompositeExpressions.comparisonRow(syntax.right(), b.type, a.type, direct);
                a = resolve(CompositeExpressions.comparisonNulls(lhs, b.type), null);
                b = resolve(CompositeExpressions.comparisonNulls(rhs, a.type), null);
            }
            if (a.type.isNumeric() && b.type.isNumeric() && (a.type.isFloat() || b.type.isFloat()) && a.type != b.type) {
                if (!a.type.isFloat()) a = widenFloat(a);
                if (!b.type.isFloat()) b = widenFloat(b);
            }
            if (compare && (a.type.containsHost() || b.type.containsHost())) { Expression[] pair = HostCasts.reconcile(a, b, this); a = pair[0]; b = pair[1]; }
            Expression left = a, right = b;
            if (compare) {
                compatible(left.type, right.type);
                String collationName = CollationDerivation.comparison(left.collation(), right.collation()).require();
                Collation collation = meter() == null ? Collation.C : meter().environment().collation(collationName);
                return new Expression(SqlType.BOOLEAN, meter -> {
                    meter.operation(); SqlValue x = left.run(meter), y = right.run(meter);
                    if (op.equals("is distinct from") || op.equals("is not distinct from")) {
                        boolean equal = x.isNull() && y.isNull() || !x.isNull() && !y.isNull() && compare(x, y, x.type().kind() == SqlType.Kind.HOST ? null : meter) == 0;
                        return SqlValue.ofBoolean(op.equals("is not distinct from") == equal);
                    }
                    if (x.isNull() || y.isNull()) return SqlValue.nullValue(SqlType.BOOLEAN);
                    if (x.type().isComposite()) return CompositeValues.sqlCompare(op, x, y, meter);
                    int order = List.of("=", "!=", "<>").contains(op) ? compare(x, y, meter) : CollationDerivation.compare(x, y, meter, collation);
                    return SqlValue.ofBoolean(switch (op) { case "=" -> order == 0; case "!=", "<>" -> order != 0; case "<" -> order < 0; case ">" -> order > 0; case "<=" -> order <= 0; case ">=" -> order >= 0; default -> false; });
                });
            }
            if (op.equals("||")) {
                boolean bytes = left.type.kind() == SqlType.Kind.BYTEA && right.type.kind() == SqlType.Kind.BYTEA;
                if (!bytes && (left.type.kind() != SqlType.Kind.TEXT || right.type.kind() != SqlType.Kind.TEXT)) throw new SqlException("42883", "concatenation requires matching text or bytea operands");
                SqlType result = bytes ? SqlType.BYTEA : SqlType.TEXT;
                return new Expression(result, meter -> {
                    meter.operation(); SqlValue x = left.run(meter);
                    SqlValue y = right.run(meter); if (x.isNull() || y.isNull()) return SqlValue.nullValue(result);
                    SqlValue value;
                    if (bytes) {
                        byte[] first = x.asBytes(), second = y.asBytes();
                        if (first.length > Integer.MAX_VALUE - second.length) throw new SqlException("54000", "concatenation result too large");
                        byte[] output = java.util.Arrays.copyOf(first, first.length + second.length); System.arraycopy(second, 0, output, first.length, second.length); value = SqlValue.ofBytes(output);
                    } else value = SqlValue.ofText(x.asText() + y.asText());
                    if (!left.constant || !right.constant) meter.scalarInput(MemoryAccount.payload(value));
                    return value;
                });
            }
            Expression temporal = TemporalOps.resolve(op, left, right);
            if (temporal != null) return temporal;
            if (List.of(SqlType.Kind.DATE, SqlType.Kind.TIME, SqlType.Kind.TIMESTAMP, SqlType.Kind.TIMESTAMPTZ, SqlType.Kind.INTERVAL).contains(left.type.kind())
                || List.of(SqlType.Kind.DATE, SqlType.Kind.TIME, SqlType.Kind.TIMESTAMP, SqlType.Kind.TIMESTAMPTZ, SqlType.Kind.INTERVAL).contains(right.type.kind())) throw new SqlException("42883", "unsupported temporal operands");
            if (!left.type.isNumeric() || !right.type.isNumeric()) throw new SqlException("42883", "arithmetic requires numeric operands");
            SqlType result = numeric(left.type, right.type);
            return new Expression(result, meter -> {
                meter.operation(); SqlValue x = left.run(meter), y = right.run(meter);
                if (x.isNull() || y.isNull()) return SqlValue.nullValue(result);
                if (result.isInteger()) return integerOperation(op, x.asInteger(), y.asInteger(), result);
                if (result.isFloat()) return floatOperation(op, x.asFloat(), y.asFloat(), result);
                Decimal dx = decimal(x), dy = decimal(y);
                if ((op.equals("/") || op.equals("%")) && dy.isZero()) throw new SqlException("22012", "division by zero");
                decimalWork(op, dx, dy, meter);
                return SqlValue.ofDecimal(switch (op) {
                    case "+" -> dx.add(dy); case "-" -> dx.subtract(dy); case "*" -> dx.multiply(dy);
                    case "/" -> dx.divide(dy); case "%" -> dx.modulo(dy);
                    default -> throw new SqlException("0A000", "numeric operator not implemented: " + op);
                });
            });
        }

        private static boolean unknownOperand(SqlParser.Expr syntax) {
            return unknown(syntax) || syntax instanceof SqlParser.Parameter || HostFunctions.unknownArgument(syntax);
        }
        private static SqlType operatorContext(String op, SqlParser.Expr syntax, SqlType sibling, boolean left) {
            if (!adaptableLiteral(syntax) && !unknown(syntax)) return null;
            if (sibling.isFloat() && numericLiteral(syntax)) return SqlType.F64;
            if (unknownOperand(syntax) && op.equals("+")) {
                if (sibling.kind() == SqlType.Kind.TIME && HostFunctions.unknownArgument(syntax) || sibling.kind() == SqlType.Kind.TIMESTAMP || sibling.kind() == SqlType.Kind.TIMESTAMPTZ) return SqlType.INTERVAL;
                if ((sibling.kind() == SqlType.Kind.DATE || sibling.kind() == SqlType.Kind.TIME) && unknown(syntax))
                    throw new SqlException("42725", "operator is not unique: " + sibling + " + unknown");
            }
            if (unknown(syntax) && sibling.kind() == SqlType.Kind.INTERVAL && (op.equals("*") || !left && op.equals("/"))) return SqlType.F64;
            return sibling;
        }

        private Expression nullIf(SqlParser.Extrema syntax) {
            SqlParser.Expr first = syntax.args().getFirst(), second = syntax.args().get(1);
            Expression a, b;
            if (unknown(first) || adaptableLiteral(first)) { b = resolve(second, null); a = resolve(first, b.type == SqlType.UNKNOWN ? SqlType.TEXT : b.type); }
            else { a = resolve(first, null); b = resolve(second, unknown(second) || adaptableLiteral(second) ? a.type : null); }
            if (a.type.containsHost() || b.type.containsHost()) { Expression[] pair = HostCasts.reconcile(a, b, this); a = pair[0]; b = pair[1]; }
            if (a.type.isNumeric() && b.type.isNumeric() && a.type.isFloat() != b.type.isFloat()) {
                a = widenFloat(a); b = widenFloat(b);
            }
            compatible(a.type, b.type); requireComparable(a.type); requireComparable(b.type);
            CollationDerivation.comparison(a.collation(), b.collation()).require();
            SqlType result = a.type.isInteger() && b.type.kind() == SqlType.Kind.DECIMAL ? SqlType.DECIMAL : a.type;
            Expression left = a, right = b;
            return new Expression(result, meter -> {
                meter.operation(); SqlValue x = left.run(meter), y = right.run(meter);
                return !x.isNull() && !y.isNull() && compare(x, y, meter) == 0 ? SqlValue.nullValue(result) : SqlCasts.unified(x, result, meter);
            });
        }
        private Expression extrema(SqlParser.Extrema syntax) {
            if (syntax.kind().equals("nullif")) return nullIf(syntax);
            List<Expression> args = new ArrayList<>(); SqlType type = SqlType.UNKNOWN; SqlType hint = enumHint(syntax.args());
            for (SqlParser.Expr arg : syntax.args()) {
                if (bareString(arg)) { args.add(null); continue; }
                // A bind parameter takes a facing enum member's type (enum.md §6).
                args.add(resolve(arg, hint != null && arg instanceof SqlParser.Parameter ? hint : null));
            }
            requireArrayCategories(args);
            for (Expression value : args) if (value != null) type = common(type, value.type());
            SqlType literalContext = literalContext(type);
            for (int i = 0; i < args.size(); i++) if (args.get(i) == null) {
                Expression value = resolve(syntax.args().get(i), literalContext); args.set(i, value); type = common(type, value.type());
            }
            SqlType result = type == SqlType.UNKNOWN ? SqlType.TEXT : type;
            requireComparable(result);
            CollationDerivation derivation = CollationDerivation.NONE; for (Expression arg : args) derivation = CollationDerivation.merge(derivation, arg.collation());
            String collationName = derivation.require(); Collation collation = meter() == null ? Collation.C : meter().environment().collation(collationName);
            return new Expression(result, meter -> {
                meter.operation(); SqlValue winner = SqlValue.nullValue(result);
                for (Expression arg : args) {
                    SqlValue value = arg.run(meter); if (value.isNull()) continue;
                    value = SqlCasts.unified(value, result, meter);
                    if (winner.isNull()) winner = value;
                    else { int order = CollationDerivation.compare(value, winner, meter, collation); if (syntax.kind().equals("greatest") ? order > 0 : order < 0) winner = value; }
                }
                return winner;
            });
        }
        /** 1 when arm i's condition is a constant TRUE (a match), 0 a constant FALSE or NULL, -1 otherwise. */
        private int decidedArm(SqlParser.Conditional syntax, int i, Expression input, Expression condition) {
            if (meter() == null || !foldedSyntax(syntax.conditions().get(i)) || syntax.input() != null && !foldedSyntax(syntax.input())) return -1;
            try {
                CostMeter scratch = CostMeter.folding(meter(), ConstantFolding.LIMIT);
                SqlValue value = condition.run(scratch);
                if (input == null) return value.isNull() ? 0 : value.asBoolean() ? 1 : 0;
                SqlValue subject = input.run(scratch);
                if (scratch.ceilingReached()) return -1;
                return value.isNull() || subject.isNull() ? 0 : compare(subject, value, scratch) == 0 ? 1 : 0;
            } catch (RuntimeException failure) { return -1; }
        }
        /** A constant of the fold domain as written: a literal, or a value plan-time folding produced. */
        static boolean foldedSyntax(SqlParser.Expr syntax) {
            if (syntax instanceof SqlParser.Collate collate) return foldedSyntax(collate.value());
            if (syntax instanceof SqlParser.StoredValue stored) return ConstantFolding.domain(stored.value());
            return syntax instanceof SqlParser.Literal literal && switch (literal.kind()) {
                case INTEGER, DECIMAL, STRING -> true;
                case WORD -> literal.text().equals("true") || literal.text().equals("false") || literal.text().equals("null");
                default -> false;
            };
        }
        private SqlType softCommon(SqlType hint, SqlType armType) {
            try { return common(hint, armType); } catch (SqlException failure) { if (!failure.sqlState().equals("42804") && !failure.sqlState().equals("42846")) throw failure; return armType; }
        }
        private Expression conditional(SqlParser.Conditional syntax, SqlType context) {
            Expression input = syntax.input() == null ? null : resolve(syntax.input(), null);
            List<Expression> conditions = new ArrayList<>(), results = new ArrayList<>();
            SqlType resultType = context;
            // A host-typed assignment context only hints the arms: the first typed arm that cannot meet it
            // chooses the CASE type, and the assignment casts afterwards (host-types.md §5.2–§5.3).
            boolean soft = context != null && context.containsHost();
            if (resultType == null) { List<SqlParser.Expr> members = new ArrayList<>(syntax.results()); members.add(syntax.otherwise()); resultType = enumHint(members); }
            for (int i = 0; i < syntax.conditions().size(); i++) {
                Expression condition = resolve(syntax.conditions().get(i), input == null ? SqlType.BOOLEAN : input.type);
                if (input == null && condition.type != SqlType.BOOLEAN) throw new SqlException("42804", "CASE WHEN requires boolean");
                if (input != null) CollationDerivation.comparison(input.collation(), condition.collation()).require();
                if (input != null && input.type.isFloat() && condition.type.isNumeric() && !condition.type.isFloat()) condition = widenFloat(condition);
                conditions.add(condition);
                // A bare string takes no part in choosing the type (types.md §5); it is read below.
                if (bareString(syntax.results().get(i))) { results.add(null); continue; }
                Expression result = resolve(syntax.results().get(i), resultType);
                if (!unknown(syntax.results().get(i))) { resultType = soft ? softCommon(resultType, result.type) : resultType == null ? result.type : common(resultType, result.type); soft = false; }
                results.add(result);
            }
            Expression otherwise = bareString(syntax.otherwise()) ? null : resolve(syntax.otherwise(), resultType);
            if (otherwise != null && !unknown(syntax.otherwise())) { resultType = soft ? softCommon(resultType, otherwise.type) : resultType == null ? otherwise.type : common(resultType, otherwise.type); soft = false; }
            SqlType literalContext = literalContext(resultType);
            for (int i = 0; i < results.size(); i++) if (results.get(i) == null) {
                Expression result = resolve(syntax.results().get(i), literalContext); results.set(i, result);
                resultType = resultType == null ? result.type : common(resultType, result.type);
            }
            if (otherwise == null) { otherwise = resolve(syntax.otherwise(), literalContext); resultType = resultType == null ? otherwise.type : common(resultType, otherwise.type); }
            SqlType selected = resultType == null ? SqlType.TEXT : resultType;
            // CASE considers its ELSE result first (PostgreSQL's transformCaseExpr): it decides a bpchar/text mix.
            if (selected.isString() && !unknown(syntax.otherwise()) && otherwise.type.isString() && otherwise.type.kind() != selected.kind()) selected = otherwise.type.kind() == SqlType.Kind.BPCHAR ? SqlType.BPCHAR : SqlType.TEXT;
            if (unknown(syntax.otherwise())) selected = switch (selected.kind()) {
                case TEXT -> SqlType.TEXT; case DECIMAL -> SqlType.DECIMAL; case TIMESTAMP -> SqlType.TIMESTAMP; case TIMESTAMPTZ -> SqlType.TIMESTAMPTZ; case INTERVAL -> SqlType.INTERVAL; default -> selected;
            };
            SqlType type = selected;
            // Arm pruning (planner.md §3.7): a constant FALSE / NULL condition drops its arm, the first
            // constant TRUE one ends the CASE; a CASE left with no arm is its ELSE. A decimal CASE stays.
            if (type.kind() != SqlType.Kind.DECIMAL) {
                List<Integer> kept = new ArrayList<>(); Expression chosen = otherwise; boolean pruned = false;
                for (int i = 0; i < conditions.size(); i++) {
                    int decided = decidedArm(syntax, i, input, conditions.get(i));
                    if (decided == 0) { pruned = true; continue; }
                    if (decided == 1) { chosen = results.get(i); pruned = true; break; }
                    kept.add(i);
                }
                if (pruned) {
                    Expression fallback = chosen;
                    if (kept.isEmpty()) {
                        if (fallback == null) return new Expression(type, ignored -> SqlValue.nullValue(type), true);
                        return new Expression(type, meter -> SqlCasts.unified(fallback.run(meter), type, meter), fallback.constant());
                    }
                    List<Expression> keptConditions = new ArrayList<>(), keptResults = new ArrayList<>();
                    for (int i : kept) { keptConditions.add(conditions.get(i)); keptResults.add(results.get(i)); }
                    conditions = keptConditions; results = keptResults; otherwise = fallback;
                }
            }
            List<Expression> finalConditions = conditions, finalResults = results; Expression finalOtherwise = otherwise;
            return new Expression(type, meter -> {
                List<Expression> conditions1 = finalConditions, results1 = finalResults; Expression otherwise1 = finalOtherwise;
                meter.operation();
                for (int i = 0; i < conditions1.size(); i++) {
                    // A simple CASE desugars each branch to operand = value: the operand runs once per tested branch (cost.md).
                    SqlValue subject = input == null ? null : input.run(meter);
                    SqlValue condition = conditions1.get(i).run(meter);
                    if (input != null) {
                        meter.operation();
                        if (input.type.isNumeric() && !input.type.isFloat() && condition.type().isFloat()) {
                            if (!input.constant()) meter.operation();
                            subject = SqlCasts.cast(subject, SqlType.F64);
                        }
                    }
                    boolean matches = input == null ? !condition.isNull() && condition.asBoolean() : !condition.isNull() && !subject.isNull() && compare(subject, condition, meter) == 0;
                    if (matches) return SqlCasts.unified(results1.get(i).run(meter), type, meter);
                }
                return otherwise1 == null ? SqlValue.nullValue(type) : SqlCasts.unified(otherwise1.run(meter), type, meter);
            });
        }

        void checkScalarStar(SqlParser.Call call) {
            if (!call.star()) return;
            String name = call.name();
            boolean zero = FunctionCatalog.FACTS.stream().anyMatch(f -> f.name().equals(name) && f.arity() == f.defaults().size())
                || hostFunctions().stream().anyMatch(f -> f.name().equals(name) && f.arguments().isEmpty())
                || WindowCatalog.FACTS.stream().anyMatch(f -> f.name().equals(name) && f.arguments().equals("none"))
                || meter() != null && (meter().environment().hosts().windows.stream().anyMatch(f -> f.name().equals(name) && f.parameters().isEmpty())
                    || meter().routines.stream().anyMatch(d -> d instanceof RoutineCatalog.Function f && f.name().equals(name)
                            && f.parameters().stream().allMatch(p -> p.defaultText() != null)))
                || List.of("json_build_array", "jsonb_build_array", "json_build_object", "jsonb_build_object").contains(name);
            if (!zero) throw new SqlException("42883", "function " + name + "() does not exist");
            throw new SqlException("42809", name + " is not an aggregate function");
        }
        private Expression call(SqlParser.Call syntax) {
            if (syntax.star() && AggregatePlan.aggregateCall(syntax))
                throw new SqlException("42803", "aggregate is not allowed in this context");
            checkScalarStar(syntax);
            Expression host = HostFunctions.resolve(syntax, this); if (host != null && host.eval() instanceof HostSignature.Call) return host;
            if (host != null) { HostFunctions.Call node = (HostFunctions.Call)host.eval(); node.frame = frame; hostCalls.computeIfAbsent(syntax, ignored -> new ArrayList<>()).add(node); return host; }
            Expression sql = SqlFunctions.resolve(syntax, this);
            if (sql != null) return sql;
            Expression setting = SessionVariables.resolve(syntax, this); if (setting != null) return setting;
            Expression builder = TextBuilders.resolve(syntax, this); if (builder != null) return builder;
            Expression enumCall = EnumDdl.call(syntax, this); if (enumCall != null) return enumCall;
            if (environment != null && environment.sequences() != null) {
                Expression sequence = environment.sequences().resolve(syntax, this, environment);
                if (sequence != null) return sequence;
            }
            try { return normalizedCall(NamedFunctions.normalize(syntax)); }
            catch (SqlException failure) {
                // A host argument fills a built-in slot through its implicit cast to a built-in type (host-types.md §5.2).
                if (!failure.sqlState().equals("42883")) throw failure;
                SqlParser.Call converted = implicitlyCast(syntax);
                if (converted == null) throw failure;
                return normalizedCall(NamedFunctions.normalize(converted));
            }
        }
        /** The call with its host arguments implicitly cast, when only that form resolves (EXPLAIN shows the casts). */
        SqlParser.Call hostConverted(SqlParser.Call syntax) {
            if (hostFunctions().stream().anyMatch(function -> function.name().equals(syntax.name()))) {
                var host = HostFunctions.resolve(syntax, this);
                if (host != null && host.eval() instanceof HostFunctions.Call call) {
                    var args = new ArrayList<>(syntax.args()); boolean changed = false;
                    for (int i = 0; i < args.size(); i++) if (call.arguments.get(i).eval() instanceof HostCasts.CastEval cast && !cast.explicit()) {
                        args.set(i, new SqlParser.Cast(args.get(i), new SqlParser.TypeName(cast.target().toString(), -1, -1, 0)));
                        changed = true;
                    }
                    return changed ? new SqlParser.Call(syntax.name(), args) : null;
                }
            }
            SqlParser.Call converted = implicitlyCast(syntax);
            if (converted == null) return null;
            try { if (meter() == null) normalizedCall(NamedFunctions.normalize(syntax)); else meter().unmetered(() -> normalizedCall(NamedFunctions.normalize(syntax))); return null; }
            catch (SqlException failure) { return failure.sqlState().equals("42883") ? converted : null; }
        }
        private SqlParser.Call implicitlyCast(SqlParser.Call syntax) {
            HostRegistry registry = HostCasts.registry(this);
            if (registry == null || registry.casts.isEmpty()) return null;
            List<SqlParser.Expr> args = new ArrayList<>(); boolean changed = false;
            for (SqlParser.Expr arg : syntax.args()) {
                SqlType type = arg instanceof SqlParser.NamedArgument ? null : resolve(arg, null).type();
                HostRegistry.Cast only = null; int count = 0;
                if (type != null && type.kind() == SqlType.Kind.HOST)
                    for (HostRegistry.Cast cast : registry.casts) if (cast.context() == HostRegistry.CastContext.IMPLICIT && cast.source().equals(type.hostBase()) && cast.target().kind() != SqlType.Kind.HOST) { only = cast; count++; }
                if (count > 1) {
                    // One family slot admits no ambiguous conversion. Distinct physical
                    // kernel contracts contribute competing concrete overloads.
                    int position = args.size();
                    int lowest = Integer.MAX_VALUE, matches = 0;
                    for (var fact : KernelCatalog.FACTS) {
                        if (!fact.builtin().equals(syntax.name()) || fact.args().size() != syntax.args().size()) continue;
                        var slot = fact.args().get(position);
                        var options = registry.casts.stream().filter(c -> c.context() == HostRegistry.CastContext.IMPLICIT
                            && c.source().equals(type.hostBase()) && !c.target().isHost() && SqlFunctions.meets(slot, c.target())).toList();
                        if (options.size() != 1) continue;
                        var option = options.getFirst();
                        if (option.cost() < lowest) { lowest = option.cost(); matches = 0; only = option; }
                        if (option.cost() == lowest) matches++;
                    }
                    if (matches > 1) throw new SqlException("42725", "ambiguous implicit cast for " + syntax.name());
                    count = matches;
                }
                if (count == 1) { args.add(new SqlParser.Cast(arg, new SqlParser.TypeName(only.target().toString(), -1, -1, 0))); changed = true; }
                else args.add(arg);
            }
            return changed ? new SqlParser.Call(syntax.name(), args, syntax.distinct(), syntax.star(), syntax.order(), syntax.filter(), syntax.withinGroup()) : null;
        }
        private Expression normalizedCall(SqlParser.Call syntax) {
            Expression formatting = Formatting.resolve(syntax, this); if (formatting != null) return formatting;
            Expression regex = RegexFunctions.resolve(syntax, this); if (regex != null) return regex;
            Expression like = LikePatterns.resolve(syntax, this); if (like != null) return like;
            Expression jsonFunction = JsonFunctions.resolve(syntax, this);
            if (jsonFunction != null) return jsonFunction;
            Expression rangeFunction = RangeFunctions.resolve(syntax, this);
            if (rangeFunction != null) return rangeFunction;
            Expression arrayFunction = ArrayFunctions.resolve(syntax, this);
            if (arrayFunction != null) return arrayFunction;
            if (syntax.name().equals("extract") && syntax.args().size() == 2 && syntax.args().getFirst() instanceof SqlParser.Literal field && field.kind() == Lexer.Kind.STRING) {
                Expression source = resolve(syntax.args().get(1), null);
                TemporalFunctions.validateExtract(field.text(), source.type);
                return new Expression(SqlType.DECIMAL, meter -> {
                    meter.operation(); SqlValue value = source.run(meter);
                    return value.isNull() ? SqlValue.nullValue(SqlType.DECIMAL) : TemporalFunctions.extract(field.text(), value, false, meter);
                });
            }
            if (AggregatePlan.aggregateCall(syntax)) throw new SqlException("42803", "aggregate is not allowed in this context");
            if (syntax.distinct() || syntax.star() || !syntax.order().isEmpty() || syntax.filter() != null) {
                throw new SqlException("42809", "aggregate decoration on scalar function");
            }
            if (syntax.name().equals("coalesce")) {
                if (syntax.args().isEmpty()) throw new SqlException("42601", "COALESCE requires arguments");
                List<Expression> args = new ArrayList<>();
                // Typed arguments choose the type on their own (an integer literal is i64, as in every core);
                // bare strings and NULLs take no part (types.md §5) and resolve afterwards. A bind parameter
                // takes a facing enum member's type (enum.md §6).
                SqlType type = null, hint = enumHint(syntax.args());
                boolean nonLiteralText = false;
                for (SqlParser.Expr arg : syntax.args()) {
                    if (bareString(arg) || unknown(arg)) { args.add(null); continue; }
                    Expression resolved = resolve(arg, hint != null && arg instanceof SqlParser.Parameter ? hint : null); args.add(resolved);
                    if (resolved.type.kind() == SqlType.Kind.TEXT) nonLiteralText = true;
                }
                requireArrayCategories(args);
                for (Expression resolved : args) if (resolved != null) type = type == null ? resolved.type : common(type, resolved.type);
                SqlType literalContext = literalContext(type);
                for (int i = 0; i < args.size(); i++) if (args.get(i) == null && bareString(syntax.args().get(i))) {
                    Expression resolved = resolve(syntax.args().get(i), literalContext); args.set(i, resolved);
                    // A string literal beside a bpchar input adapts to it (bpchar.md §5: the first non-literal input wins).
                    if (type != null && type.kind() == SqlType.Kind.BPCHAR && !nonLiteralText) { type = SqlType.BPCHAR; continue; }
                    type = type == null ? resolved.type : common(type, resolved.type);
                }
                for (int i = 0; i < args.size(); i++) if (args.get(i) == null) args.set(i, resolve(syntax.args().get(i), type));
                SqlType resultType = type == null ? SqlType.TEXT : type;
                // An f32 argument beside an f64 pays the ordinary widening cast when it evaluates (cost.md "Mixed-width floats").
                if (resultType == SqlType.F64) for (int i = 0; i < args.size(); i++) if (args.get(i).type == SqlType.F32) args.set(i, widenFloat(args.get(i)));
                // Argument pruning (planner.md §3.7): a constant NULL drops out, the first non-NULL
                // constant ends the list; one argument left is that argument, none is NULL.
                if (resultType.kind() != SqlType.Kind.DECIMAL && meter() != null) {
                    List<Expression> kept = new ArrayList<>(); boolean pruned = false;
                    for (int i = 0; i < args.size(); i++) {
                        SqlParser.Expr arg = syntax.args().get(i);
                        if (foldedSyntax(arg)) {
                            boolean isNull;
                            try { isNull = args.get(i).run(CostMeter.folding(meter(), ConstantFolding.LIMIT)).isNull(); } catch (RuntimeException failure) { kept.add(args.get(i)); continue; }
                            if (isNull) { pruned = true; continue; }
                            kept.add(args.get(i)); if (i < args.size() - 1) pruned = true;
                            break;
                        }
                        kept.add(args.get(i));
                    }
                    if (kept.isEmpty()) return new Expression(resultType, ignored -> SqlValue.nullValue(resultType), true);
                    if (kept.size() == 1) { Expression only = kept.getFirst(); return new Expression(resultType, meter -> SqlCasts.unified(only.run(meter), resultType, meter), only.constant()); }
                    if (pruned) { args.clear(); args.addAll(kept); }
                }
                return new Expression(resultType, meter -> {
                    meter.operation();
                    for (Expression arg : args) { SqlValue value = arg.run(meter); if (!value.isNull()) return SqlCasts.unified(value, resultType, meter); }
                    return SqlValue.nullValue(resultType);
                });
            }
            List<Expression> arguments = new ArrayList<>();
            for (SqlParser.Expr argument : syntax.args()) arguments.add(resolve(argument, null));
            List<String> origins = syntax.args().stream().map(argument -> {
                if (argument instanceof SqlParser.Literal literal) return switch (literal.kind()) {
                    case INTEGER -> "integer_literal"; case DECIMAL -> "decimal_literal"; case STRING -> "string_literal";
                    case WORD -> literal.text().equals("null") ? "unknown" : "value"; default -> "value";
                };
                return "value";
            }).toList();
            Expression builtin = ScalarFunctions.resolve(syntax.name(), arguments, origins);
            if (builtin != null) return builtin;
            throw new SqlException("42883", "function is not implemented: " + syntax.name());
        }
    }

    static SqlType common(SqlType a, SqlType b) {
        if (a == SqlType.UNKNOWN) return b;
        if (b == SqlType.UNKNOWN) return a;
        if (a.equals(b)) return a;
        SqlType host = HostCasts.common(a, b); if (host != null) return host;
        if (a.kind() == SqlType.Kind.RANGE || b.kind() == SqlType.Kind.RANGE) throw SqlException.typeMismatch("different range types");
        if (a.kind() == SqlType.Kind.ENUM || b.kind() == SqlType.Kind.ENUM) throw SqlException.typeMismatch("incompatible enum types");
        if (a.isComposite() || b.isComposite()) return CompositeExpressions.common(a, b);
        if (a.kind() == SqlType.Kind.ARRAY && b.kind() == SqlType.Kind.ARRAY) {
            // Arrays of anonymous records keep the record rule; any other two arrays unify by their
            // element types, each input converted element-wise, or are 42846 (types.md §4).
            if (a.element().kind() == SqlType.Kind.RECORD || b.element().kind() == SqlType.Kind.RECORD) { compatible(a, b); return SqlType.array(common(a.element(), b.element())); }
            try { return SqlType.array(common(a.element(), b.element())); }
            catch (SqlException failure) {
                if (!failure.sqlState().equals("42804")) throw failure;
                throw new SqlException("42846", "could not convert type " + b + " to " + a);
            }
        }
        if (a.kind() == b.kind()) return switch (a.kind()) {
            case TEXT -> SqlType.TEXT; case DECIMAL -> SqlType.DECIMAL;
            case TIMESTAMP -> SqlType.TIMESTAMP; case TIMESTAMPTZ -> SqlType.TIMESTAMPTZ;
            case INTERVAL -> SqlType.INTERVAL; case BPCHAR -> SqlType.BPCHAR; case TIME -> SqlType.TIME; default -> a;
        };
        // bpchar and text cast implicitly both ways: the first input's type wins (bpchar.md §5).
        if (a.isString() && b.isString()) return a.kind() == SqlType.Kind.BPCHAR ? SqlType.BPCHAR : SqlType.TEXT;
        if (!(a.isNumeric() && b.isNumeric())) throw SqlException.typeMismatch("types must be compatible");
        if (a.isFloat() != b.isFloat()) return a.isFloat() ? a : b;
        return numeric(a, b);
    }
    /**
     * PostgreSQL's select_common_type checks every input's category before converting any (types.md §4):
     * an array beside a non-array is 42804 even where two of the arrays would fail to convert (42846).
     */
    static void requireArrayCategories(List<Expression> inputs) {
        boolean array = false, scalar = false;
        for (Expression input : inputs) {
            if (input == null || input.type() == SqlType.UNKNOWN || input.type().isComposite() || input.type().kind() == SqlType.Kind.RECORD) continue;
            if (input.type().kind() == SqlType.Kind.ARRAY) array = true; else scalar = true;
        }
        if (array && scalar) throw SqlException.typeMismatch("an array and a non-array cannot be matched");
    }
    static void compatible(SqlType a, SqlType b) {
        if (a == SqlType.JSON || b == SqlType.JSON || a == SqlType.JSONPATH || b == SqlType.JSONPATH) throw new SqlException("42883", "type has no comparison operator");
        if (a == SqlType.UNKNOWN || b == SqlType.UNKNOWN) return;
        if (a.kind() == SqlType.Kind.RANGE || b.kind() == SqlType.Kind.RANGE) { if (!a.equals(b)) throw new SqlException("42883", "different range types"); return; }
        if (a.isComposite() != b.isComposite()) throw new SqlException("42883", "cannot compare " + a + " and " + b);
        if (a.isComposite()) { CompositeExpressions.compatible(a, b); return; }
        if (a.kind() == SqlType.Kind.ENUM || b.kind() == SqlType.Kind.ENUM) { if (!a.equals(b)) throw new SqlException("42883", "operator does not exist: " + a + " = " + b); return; }
        if (!HostTypes.comparable(a) || !HostTypes.comparable(b)) throw new SqlException("42883", "operator does not exist: " + a + " = " + b);
        if (a.kind() == SqlType.Kind.HOST || b.kind() == SqlType.Kind.HOST) { if (a.kind() != b.kind() || !a.hostType().equals(b.hostType())) throw new SqlException("42883", "cannot compare a " + (a.kind() == SqlType.Kind.HOST ? a : b).hostBase() + " value with a non-" + (a.kind() == SqlType.Kind.HOST ? a : b).hostBase() + " value"); return; }
        if (a.kind() == SqlType.Kind.ARRAY && b.kind() == SqlType.Kind.ARRAY) {
            if ((a.element().kind() == SqlType.Kind.ENUM || b.element().kind() == SqlType.Kind.ENUM) && !a.element().withoutModifiers().equals(b.element().withoutModifiers())) throw new SqlException("42883", "operator does not exist: " + a + " = " + b);
            if (!HostTypes.comparable(a.element()) || !HostTypes.comparable(b.element())) throw new SqlException("42883", "operator does not exist: " + a + " = " + b);
            if (!a.element().withoutModifiers().equals(b.element().withoutModifiers())) throw new SqlException("42883", "incompatible array element types");
            return;
        }
        if (a.kind() == b.kind() || a.isString() && b.isString()) return;
        if (a.isNumeric() && b.isNumeric()) return;
        throw new SqlException("42883", "cannot compare " + a + " and " + b);
    }
    private static SqlType numeric(SqlType a, SqlType b) {
        if (a.isInteger() && b.isInteger()) return a == SqlType.I64 || b == SqlType.I64 ? SqlType.I64 : a == SqlType.I32 || b == SqlType.I32 ? SqlType.I32 : SqlType.I16;
        if ((a.isInteger() || a.kind() == SqlType.Kind.DECIMAL) && (b.isInteger() || b.kind() == SqlType.Kind.DECIMAL)) return SqlType.DECIMAL;
        if (a.isFloat() && b.isFloat()) return a == SqlType.F64 || b == SqlType.F64 ? SqlType.F64 : SqlType.F32;
        throw SqlException.typeMismatch("arithmetic types must be compatible: " + a + " and " + b);
    }
    private static SqlValue integerOperation(String op, long a, long b, SqlType type) {
        try {
            long value = switch (op) {
                case "+" -> Math.addExact(a, b);
                case "-" -> Math.subtractExact(a, b);
                case "*" -> Math.multiplyExact(a, b);
                case "/" -> {
                    if (b == 0) throw new SqlException("22012", "division by zero");
                    if (a == Long.MIN_VALUE && b == -1) throw SqlException.numericOverflow();
                    yield a / b;
                }
                case "%" -> { if (b == 0) throw new SqlException("22012", "division by zero"); yield a % b; }
                default -> throw new SqlException("0A000", "integer operator not implemented: " + op);
            };
            return SqlValue.ofInteger(type, value);
        } catch (ArithmeticException error) { throw SqlException.numericOverflow(); }
    }
    private static Decimal decimal(SqlValue value) { return value.type().isInteger() ? Decimal.of(value.asInteger()) : value.asDecimal(); }
    private static SqlValue floatOperation(String op, double a, double b, SqlType type) {
        if ((op.equals("/") || op.equals("%")) && b == 0 && !Double.isNaN(a)) throw new SqlException("22012", "division by zero");
        double result = switch (op) {
            case "+" -> a + b; case "-" -> a - b; case "*" -> a * b; case "/" -> a / b; case "%" -> a % b;
            default -> throw new SqlException("42883", "float operator does not exist: " + op);
        };
        if (type == SqlType.F32) result = (float) result;
        if (Double.isInfinite(result) && Double.isFinite(a) && Double.isFinite(b)) throw SqlException.numericOverflow();
        if (result == 0 && a != 0 && b != 0 && (op.equals("*") || op.equals("/") && Double.isFinite(b))) throw SqlException.numericOverflow();
        return SqlValue.ofFloat(type, result);
    }
    static void decimalWork(String op, Decimal a, Decimal b, CostMeter meter) {
        int scale = Math.max(a.scale(), b.scale());
        long groups;
        if (op.equals("/")) {
            int shift = a.divisionScale(b) + b.scale() - a.scale();
            groups = Math.max(1, (a.precision() + Math.max(0, shift) + 3L) / 4)
                * Math.max(1, (b.precision() + Math.max(0, -shift) + 3L) / 4);
        } else if (op.equals("*")) groups = Math.max(1, (a.precision() + 3L) / 4) * Math.max(1, (b.precision() + 3L) / 4);
        else if (op.equals("%")) groups = a.groupsAtScale(scale) * b.groupsAtScale(scale);
        else groups = Math.max(a.groupsAtScale(scale), b.groupsAtScale(scale));
        meter.charge(Math.max(0, groups - 1) * Costs.DECIMAL_WORK); meter.guard();
    }
    static boolean hostTypmodCast(SqlType source, SqlType target) {
        SqlType s = source.kind() == SqlType.Kind.ARRAY && target.kind() == SqlType.Kind.ARRAY ? source.element() : source;
        SqlType t = source.kind() == SqlType.Kind.ARRAY && target.kind() == SqlType.Kind.ARRAY ? target.element() : target;
        return s.kind() == SqlType.Kind.HOST && t.kind() == SqlType.Kind.HOST && s.hostType().equals(t.hostType()) && t.hostTypmod() >= 0;
    }
    static void requireComparable(SqlType type) {
        if (type == SqlType.JSON || type == SqlType.JSONPATH) throw new SqlException("42883", "type has no comparison operator");
        if (!HostTypes.comparable(type)) throw new SqlException("42883", "could not identify an equality operator for type " + type);
        if (type.kind() == SqlType.Kind.ARRAY) requireComparable(type.element());
        if (type.isComposite()) for (SqlType.Field field : type.fields()) requireComparable(field.type());
    }
    static Expression widenFloat(Expression source) {
        if (source.type() == SqlType.F64) return source;
        if (source.folded() || source.constant() && ConstantFolding.foldable(source)) return ConstantFolding.coerced(source, SqlType.F64);
        return new Expression(SqlType.F64, meter -> { meter.operation(); return SqlCasts.cast(source.run(meter), SqlType.F64); }, source.constant());
    }
    static int compare(SqlValue a, SqlValue b, CostMeter meter) {
        if (a.type() == SqlType.JSON || a.type() == SqlType.JSONPATH) throw new SqlException("42883", "type has no comparison operator");
        if (a.type() == SqlType.JSONB) return a.asJsonb().compare(b.asJsonb());
        if (a.type().kind() == SqlType.Kind.RANGE) return a.asRange().compare(b.asRange());
        if (a.type().isComposite()) return CompositeValues.compare(a, b, meter);
        if (a.type().kind() == SqlType.Kind.ARRAY) return a.asArray().compare(b.asArray(), meter);
        if (a.type().isInteger() && b.type().isInteger()) return Long.compare(a.asInteger(), b.asInteger());
        if (a.type().isNumeric() && b.type().isNumeric() && a.type().isFloat() != b.type().isFloat()) {
            if (!a.type().isFloat()) a = SqlCasts.cast(a, SqlType.F64);
            if (!b.type().isFloat()) b = SqlCasts.cast(b, SqlType.F64);
        }
        if (a.type().kind() == SqlType.Kind.DECIMAL || b.type().kind() == SqlType.Kind.DECIMAL) {
            Decimal x = decimal(a), y = decimal(b); if (meter != null) decimalWork("compare", x, y, meter); return x.compareTo(y);
        }
        if (a.type().isFloat() && b.type().isFloat()) {
            double x = a.asFloat(), y = b.asFloat();
            return x == y ? 0 : Double.compare(x, y);
        }
        if (a.type() == SqlType.BOOLEAN) return Boolean.compare(a.asBoolean(), b.asBoolean());
        if (a.type() == SqlType.UUID) return a.asUuid().compareTo(b.asUuid());
        if (a.type().kind() == SqlType.Kind.ENUM) return a.asEnum().compareTo(b.asEnum());
        if (a.type().kind() == SqlType.Kind.HOST) return HostTypes.compare(a, b, meter);
        if (a.type() == SqlType.DATE) return Integer.compare(a.asDate(), b.asDate());
        if (a.type().kind() == SqlType.Kind.TIME) return Long.compare(a.asTime(), b.asTime());
        if (a.type().kind() == SqlType.Kind.BPCHAR || b.type().kind() == SqlType.Kind.BPCHAR) {
            String x = a.type().kind() == SqlType.Kind.BPCHAR ? Bpchar.strip(a.asText()) : a.asText(), y = b.type().kind() == SqlType.Kind.BPCHAR ? Bpchar.strip(b.asText()) : b.asText();
            if (meter != null) { meter.charge(Math.max(0, Math.min(SqlText.length(x), SqlText.length(y)) - 1L) * Costs.VARLEN_COMPARE); meter.guard(); }
            return SqlText.compare(x, y);
        }
        if (a.type().kind() == SqlType.Kind.INTERVAL) return a.asInterval().compareTo(b.asInterval());
        if (a.type().kind() == SqlType.Kind.TIMESTAMP || a.type().kind() == SqlType.Kind.TIMESTAMPTZ) return Long.compare(a.asTimestamp(), b.asTimestamp());
        if (a.type().kind() == SqlType.Kind.TEXT) {
            String x = a.asText(), y = b.asText();
            if (meter != null) { meter.charge(Math.max(0, Math.min(SqlText.length(x), SqlText.length(y)) - 1L) * Costs.VARLEN_COMPARE); meter.guard(); }
            return SqlText.compare(x, y);
        }
        if (a.type().kind() == SqlType.Kind.BYTEA) {
            byte[] x = a.asBytes(), y = b.asBytes();
            if (meter != null) { meter.charge(Math.max(0, Math.min(x.length, y.length) - 1L) * Costs.VARLEN_COMPARE); meter.guard(); }
            return java.util.Arrays.compareUnsigned(x, y);
        }
        throw new SqlException("0A000", "comparison is not implemented for " + a.type());
    }
    private static boolean constantSyntax(SqlParser.Expr syntax, java.util.IdentityHashMap<SqlParser.Expr, Boolean> cache) {
        Boolean known = cache.get(syntax);
        if (known != null) return known;
        boolean result = constantSyntaxInner(syntax, cache);
        cache.put(syntax, result);
        return result;
    }
    private static boolean constantSyntaxInner(SqlParser.Expr syntax, java.util.IdentityHashMap<SqlParser.Expr, Boolean> cache) {
        if (syntax instanceof SqlParser.Extrema extrema) return extrema.args().stream().allMatch(item -> constantSyntax(item, cache));
        if (syntax instanceof SqlParser.JsonSql json) return json.children().stream().allMatch(item -> constantSyntax(item, cache));
        if (syntax instanceof SqlParser.StoredExpression stored) return constantSyntax(stored.expression(), cache);
        if (syntax instanceof SqlParser.Literal || syntax instanceof SqlParser.Parameter || syntax instanceof SqlParser.StoredValue) return true;
        if (syntax instanceof SqlParser.Cast cast) return !(cast.target().name().equals("date") && cast.value() instanceof SqlParser.Literal value && value.kind() == Lexer.Kind.STRING && Temporal.clockDate(value.text())) && constantSyntax(cast.value(), cache);
        if (syntax instanceof SqlParser.RowConstructor row) return row.values().stream().allMatch(item -> constantSyntax(item, cache));
        if (syntax instanceof SqlParser.Field field) return constantSyntax(field.base(), cache);
        if (syntax instanceof SqlParser.ArrayConstructor array) return array.query() == null && array.values().stream().allMatch(item -> constantSyntax(item, cache));
        if (syntax instanceof SqlParser.Access access) return constantSyntax(access.base(), cache) && access.subscripts().stream().allMatch(subscript -> (subscript.lower() == null || constantSyntax(subscript.lower(), cache)) && (subscript.upper() == null || constantSyntax(subscript.upper(), cache)));
        if (syntax instanceof SqlParser.Quantified quantified) return quantified.query() == null && constantSyntax(quantified.subject(), cache) && constantSyntax(quantified.array(), cache);
        if (syntax instanceof SqlParser.Unary unary) return constantSyntax(unary.value(), cache);
        if (syntax instanceof SqlParser.Binary binary) return constantSyntax(binary.left(), cache) && constantSyntax(binary.right(), cache);
        if (syntax instanceof SqlParser.Between between) return constantSyntax(between.subject(), cache) && constantSyntax(between.lower(), cache) && constantSyntax(between.upper(), cache);
        if (syntax instanceof SqlParser.In in) return in.query() == null && constantSyntax(in.subject(), cache) && in.values().stream().allMatch(item -> constantSyntax(item, cache));
        if (syntax instanceof SqlParser.Call call) return call.args().stream().allMatch(item -> constantSyntax(item, cache))
            && !List.of("now", "clock_timestamp", "current_timestamp", "current_date", "localtime", "localtimestamp", "uuidv4", "gen_random_uuid", "uuidv7", "nextval", "setval", "currval", "lastval").contains(call.name());
        if (syntax instanceof SqlParser.Conditional branch) return (branch.input() == null || constantSyntax(branch.input(), cache))
            && branch.conditions().stream().allMatch(item -> constantSyntax(item, cache))
            && branch.results().stream().allMatch(item -> constantSyntax(item, cache)) && constantSyntax(branch.otherwise(), cache);
        return false;
    }
}
