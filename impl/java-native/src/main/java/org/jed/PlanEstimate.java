package org.jed;

import java.util.ArrayList;
import java.util.List;

/** Saturating integer estimator arithmetic and source-ordered predicate cardinality. */
final class PlanEstimate {
    private PlanEstimate() {}
    static long add(long a, long b) { return a > Long.MAX_VALUE - b ? Long.MAX_VALUE : a + b; }
    static long mul(long a, long b) { return b != 0 && a > Long.MAX_VALUE / b ? Long.MAX_VALUE : a * b; }
    static long scale(long n, EstimatorFacts.Fraction fraction) {
        long p = fraction.numerator(), q = fraction.denominator();
        return add(mul(n / q, p), ((n % q) * p + q - 1) / q);
    }
    static long groups(long rows, int keys) {
        long distinct = 1; for (int i = 0; i < keys; i++) distinct = mul(distinct, EstimatorFacts.DEFAULT_DISTINCT_VALUES);
        return Math.min(rows, distinct);
    }
    static int conjuncts(SqlParser.Expr syntax) {
        if (syntax == null) return 0; syntax = DefaultExpression.unwrap(syntax);
        if (syntax instanceof SqlParser.Binary b && b.op().equals("and")) return conjuncts(b.left()) + conjuncts(b.right());
        return syntax instanceof SqlParser.Between between && !between.negated() ? 2 : 1;
    }
    static long operations(SqlParser.Expr syntax) {
        if (syntax == null) return 0; syntax = DefaultExpression.unwrap(syntax);
        if (syntax instanceof SqlParser.Name || syntax instanceof SqlParser.Literal || syntax instanceof SqlParser.Parameter || syntax instanceof SqlParser.StoredValue || syntax instanceof SqlParser.ColumnSlot || syntax instanceof SqlParser.Star) return 0;
        if (syntax instanceof SqlParser.Cast cast && cast.value() instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING) return 0;
        if (syntax instanceof SqlParser.Cast cast && cast.value() instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD && literal.text().equals("null") && cast.target().dimensions() > 0) return 0;
        // ROW(...)::type resolves to one row node with per-field casts (composite.md §8): the cast adds no operation.
        long count = syntax instanceof SqlParser.Collate || syntax instanceof SqlParser.Cast rowCast && DefaultExpression.unwrap(rowCast.value()) instanceof SqlParser.RowConstructor ? 0 : syntax instanceof SqlParser.Between ? 3 : 1;
        count = declaredCost(syntax, count);
        if (syntax instanceof SqlParser.In in && in.query() == null) count = Math.max(1, 2L * in.values().size() - 1) + (in.negated() ? 1 : 0);
        if (syntax instanceof SqlParser.Quantified value && value.array() instanceof SqlParser.ArrayConstructor array) count = add(count, array.values().size());
        if (syntax instanceof SqlParser.Quantified value && value.query() == null && value.array() instanceof SqlParser.StoredValue stored && stored.value().type().kind() == SqlType.Kind.ARRAY)
            count = add(count, stored.value().isNull() ? 0 : stored.value().asArray().elements().size());
        for (SqlParser.Expr child : DefaultExpression.children(syntax)) count = add(count, operations(child));
        return count;
    }
    static long operations(SqlParser.Expr syntax, ScalarPlan.Resolver constants, CostMeter meter) {
        if (syntax == null) return 0;
        syntax = DefaultExpression.unwrap(syntax);
        if (syntax instanceof SqlParser.Name || syntax instanceof SqlParser.Literal || syntax instanceof SqlParser.Parameter || syntax instanceof SqlParser.StoredValue || syntax instanceof SqlParser.ColumnSlot || syntax instanceof SqlParser.Star) return 0;
        if (syntax instanceof SqlParser.Cast cast && cast.value() instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING) return 0;
        if (syntax instanceof SqlParser.Cast cast && cast.value() instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD && literal.text().equals("null") && cast.target().dimensions() > 0) return 0;
        // ROW(...)::type resolves to one row node with per-field casts (composite.md §8): the cast adds no operation.
        long count = syntax instanceof SqlParser.Collate || syntax instanceof SqlParser.Cast rowCast && DefaultExpression.unwrap(rowCast.value()) instanceof SqlParser.RowConstructor ? 0 : syntax instanceof SqlParser.Between ? 3 : 1;
        count = declaredCost(syntax, count);
        if (syntax instanceof SqlParser.In in && in.query() == null) count = Math.max(1, 2L * in.values().size() - 1) + (in.negated() ? 1 : 0);
        if (syntax instanceof SqlParser.Quantified q && q.query() == null) {
            Long length = q.array() instanceof SqlParser.ArrayConstructor array ? (long)array.values().size() : null;
            if (length == null && arrayOperand(q.array()) && StatisticsEstimate.literalSyntax(q.array())) {
                try {
                    ScalarPlan.Expression resolved = constants.resolve(q.array(), null);
                    SqlValue value = resolved.constant() ? meter.unmetered(() -> resolved.run(meter)) : null;
                    if (value != null) length = value.isNull() ? 0 : value.type().kind() == SqlType.Kind.ARRAY ? (long)value.asArray().elements().size() : null;
                } catch (SqlException failure) { if (!List.of("42P02", "42703", "42P01").contains(failure.sqlState())) throw failure; }
            }
            if (length != null) count = add(count, length);
        }
        if (syntax instanceof SqlParser.Binary binary && constants != null
            && List.of("=", "<>", "!=", "<", ">", "<=", ">=", "is distinct from", "is not distinct from").contains(binary.op())
            && !HostFunctions.unknownArgument(binary.left()) && !HostFunctions.unknownArgument(binary.right())
            && !(binary.left() instanceof SqlParser.Parameter) && !(binary.right() instanceof SqlParser.Parameter)) {
            // A reconciling implicit cast (host-types.md §5.2) is one more node per row.
            try {
                SqlType a = constants.resolve(binary.left(), null).type(), b = constants.resolve(binary.right(), null).type();
                if (a.isNumeric() && b.isNumeric() && a.isFloat() != b.isFloat()) {
                    SqlParser.Expr cast = a.isFloat() ? binary.right() : binary.left();
                    if (!ScalarPlan.Resolver.foldedSyntax(cast)) count = add(count, 1);
                }
                if (HostCasts.registry(constants) != null && !HostCasts.registry(constants).casts.isEmpty()
                    && (a.kind() == SqlType.Kind.HOST || b.kind() == SqlType.Kind.HOST) && a != SqlType.UNKNOWN && b != SqlType.UNKNOWN
                    && !HostCasts.base(a).equals(HostCasts.base(b))) count = add(count, 1);
            } catch (SqlException ignored) { }
        }
        if (constants != null && HostCasts.registry(constants) != null && !HostCasts.registry(constants).casts.isEmpty()) count = add(count, hostConversions(syntax, constants));
        for (SqlParser.Expr child : DefaultExpression.children(syntax)) count = add(count, operations(child, constants, meter));
        return count;
    }
    /** Every registered-cast call an expression's unifications and built-in slots add, one node each. */
    static long hostWork(SqlParser.Expr syntax, ScalarPlan.Resolver constants) {
        if (syntax == null || constants == null || HostCasts.registry(constants) == null || HostCasts.registry(constants).casts.isEmpty()) return 0;
        syntax = DefaultExpression.unwrap(syntax);
        long n = hostConversions(syntax, constants);
        for (SqlParser.Expr child : DefaultExpression.children(syntax)) n = add(n, hostWork(child, constants));
        return n;
    }
    static boolean textSlots(SqlParser.Binary b) {
        return List.of("similar", "not similar", "||", "like", "not like", "ilike", "not ilike", "~", "~*", "!~", "!~*").contains(b.op());
    }
    static HostRegistry.Cast textSlotCast(SqlType type, ScalarPlan.Resolver resolver) {
        return !type.isHost() ? null : HostCasts.find(HostCasts.registry(resolver), type, SqlType.TEXT, HostRegistry.CastContext.IMPLICIT);
    }
    /** The registered-cast calls a unifying expression or a built-in call's slot adds (host-types.md §5.2), one node each. */
    private static long hostConversions(SqlParser.Expr syntax, ScalarPlan.Resolver constants) {
        try {
            if (syntax instanceof SqlParser.Binary b && textSlots(b)) {
                var a = constants.resolve(b.left(), null).type();
                var c = constants.resolve(b.right(), null).type();
                if (!a.isHost() && !c.isHost()) return 0;
                if (b.op().equals("||") && (a.isString() || c.isString())) return 1;
                long n = (textSlotCast(a, constants) == null ? 0 : 1) + (textSlotCast(c, constants) == null ? 0 : 1);
                if (n > 0 && b.right() instanceof SqlParser.Call translation && translation.name().equals("similar_to_escape")
                        && translation.args().stream().allMatch(SqlParser.Literal.class::isInstance)) return n - 1;
                return n;
            }
            List<SqlParser.Expr> inputs;
            if (syntax instanceof SqlParser.Call call && !call.name().equals("coalesce")) {
                SqlParser.Call converted = constants.hostConverted(call);
                if (converted == null) return 0;
                long n = 0; for (int i = 0; i < call.args().size(); i++) if (converted.args().get(i) != call.args().get(i)) n++;
                return n;
            }
            if (syntax instanceof SqlParser.Call call) inputs = call.args();
            else if (syntax instanceof SqlParser.Conditional conditional) { inputs = new java.util.ArrayList<>(conditional.results()); if (conditional.otherwise() != null) inputs.add(conditional.otherwise()); }
            else if (syntax instanceof SqlParser.Extrema extrema) inputs = extrema.args();
            else return 0;
            SqlType result = constants.resolve(syntax, null).type(); long n = 0;
            for (SqlParser.Expr input : inputs) {
                SqlType type = constants.resolve(input, null).type();
                if (type.kind() == SqlType.Kind.HOST && !HostCasts.base(type).equals(HostCasts.base(result))
                    && HostCasts.find(HostCasts.registry(constants), type, result, HostRegistry.CastContext.IMPLICIT) != null) n++;
            }
            return n;
        } catch (SqlException ignored) { return 0; }
    }
    /**
     * estimator.md §8.3: a filtered stream delivering {@code target} of {@code survivors} placed at
     * random among {@code maximum} rows pulls min(N, ceil(T(N + 1) / (S + 1))); S < T pulls all N.
     */
    static long pulled(long target, long maximum, long survivors) {
        if (target <= 0 || maximum <= 0) return 0;
        survivors = Math.min(survivors, maximum);
        if (survivors < target) return maximum;
        java.math.BigInteger numerator = java.math.BigInteger.valueOf(target).multiply(java.math.BigInteger.valueOf(add(maximum, 1)));
        java.math.BigInteger denominator = java.math.BigInteger.valueOf(add(survivors, 1));
        java.math.BigInteger[] division = numerator.divideAndRemainder(denominator);
        java.math.BigInteger result = division[1].signum() == 0 ? division[0] : division[0].add(java.math.BigInteger.ONE);
        return result.compareTo(java.math.BigInteger.valueOf(maximum)) >= 0 ? maximum : result.longValue();
    }
    static long rows(SqlParser.Expr syntax, long n, List<String> uniqueColumns) {
        return orderedRows(syntax, n, uniqueColumns);
    }
    static long declaredCost(SqlParser.Expr syntax, long fallback) {
        var env = HostTypes.CURRENT.get();
        if (env != null && syntax instanceof SqlParser.Call call) {
            for (var fn : env.functions()) if (fn.name().equals(call.name()) && fn.arguments().size() == call.args().size()) return fn.cost();
        }
        return fallback;
    }
    private static long orderedRows(SqlParser.Expr syntax, long n, List<String> uniqueColumns) {
        if (syntax == null || n == 0) return n; syntax = DefaultExpression.unwrap(syntax);
        if (syntax instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD) return literal.text().equals("true") ? n : 0;
        if (syntax instanceof SqlParser.StoredValue stored && (stored.value().isNull() || stored.value().type() == SqlType.BOOLEAN)) return !stored.value().isNull() && stored.value().asBoolean() ? n : 0;
        if (syntax instanceof SqlParser.Unary unary && (unary.op().equals("is null") || unary.op().equals("is not null"))) {
            long nulls = scale(n, EstimatorFacts.NULL_TEST); return unary.op().equals("is null") ? nulls : n - nulls;
        }
        if (syntax instanceof SqlParser.Unary unary && unary.op().equals("not")) return n - orderedRows(unary.value(), n, uniqueColumns);
        if (syntax instanceof SqlParser.Binary binary) {
            var meter = SqlAggregates.CURRENT.get();
            if (meter != null) {
                var registry = meter.routineRegistry == null ? meter.environment().hosts() : meter.routineRegistry;
                for (var op : registry.operators) if (op.restrict() != 0 && op.symbol().equals(binary.op())
                        && (binary.left() instanceof SqlParser.Name || op.commutator() != null && binary.right() instanceof SqlParser.Name))
                    return scale(n, op.restrict() == 1 ? EstimatorFacts.MATCH : EstimatorFacts.MATCHING);
            }
            if (binary.op().equals("or")) return Math.min(n, add(orderedRows(binary.left(), n, uniqueColumns), orderedRows(binary.right(), n, uniqueColumns)));
            if (binary.op().equals("and")) {
                List<SqlParser.Expr> terms = FilterRules.terms(syntax); List<SqlParser.Expr> consumed = new ArrayList<>(); long count = n;
                for (SqlParser.Expr term : terms) {
                    if (consumed.contains(term)) continue;
                    boolean paired = false;
                    if (term instanceof SqlParser.Binary lower && List.of(">", ">=").contains(lower.op())) {
                        for (SqlParser.Expr candidate : terms) if (candidate instanceof SqlParser.Binary upper && List.of("<", "<=").contains(upper.op()) && upper.left().equals(lower.left())) { consumed.add(candidate); paired = true; break; }
                    }
                    if (term instanceof SqlParser.Binary upper && List.of("<", "<=").contains(upper.op())) {
                        for (SqlParser.Expr candidate : terms) if (candidate instanceof SqlParser.Binary lower && List.of(">", ">=").contains(lower.op()) && lower.left().equals(upper.left())) { consumed.add(candidate); paired = true; break; }
                    }
                    count = paired ? scale(count, EstimatorFacts.PAIRED_RANGE) : orderedRows(term, count, uniqueColumns);
                }
                return count;
            }
            if (List.of("like", "ilike", "~", "~*", "not like", "not ilike", "!~", "!~*").contains(binary.op())) {
                if (nullLiteral(binary.left()) || nullLiteral(binary.right())) return 0;
                long matches = scale(n, EstimatorFacts.MATCH);
                return binary.op().startsWith("not ") || binary.op().startsWith("!") ? n - matches : matches;
            }
            if (List.of("=", "<>", "!=", "<", "<=", ">", ">=").contains(binary.op())) {
                if (nullLiteral(binary.left()) || nullLiteral(binary.right())) return 0;
                boolean unique = binary.left() instanceof SqlParser.Name name && uniqueColumns.contains(name.parts().getLast()) || binary.right() instanceof SqlParser.Name rightName && uniqueColumns.contains(rightName.parts().getLast());
                long equal = unique ? Math.min(n, 1) : scale(n, EstimatorFacts.EQUALITY);
                return binary.op().equals("=") ? equal : List.of("!=", "<>").contains(binary.op()) ? n - equal : scale(n, EstimatorFacts.INEQUALITY);
            }
        }
        if (syntax instanceof SqlParser.Between between) return between.negated() ? Math.min(n, mul(scale(n, EstimatorFacts.INEQUALITY), 2)) : scale(n, EstimatorFacts.PAIRED_RANGE);
        if (syntax instanceof SqlParser.In in && in.query() == null) {
            long count = 0; List<SqlParser.Expr> seen = new ArrayList<>();
            for (SqlParser.Expr item : in.values()) { if (nullLiteral(item)) { if (in.negated()) return 0; continue; } if (seen.contains(item)) continue; seen.add(item); count = Math.min(n, add(count, orderedRows(new SqlParser.Binary("=", in.subject(), item), n, uniqueColumns))); }
            return in.negated() ? n - count : count;
        }
        if (syntax instanceof SqlParser.Quantified quantified && quantified.operator().equals("=") && !quantified.quantifier().equals("all") && arrayOperand(quantified.array())) {
            long count = 0;
            List<SqlParser.Expr> items = quantified.array() instanceof SqlParser.ArrayConstructor array ? array.values() : java.util.Collections.nCopies((int)EstimatorFacts.DEFAULT_ARRAY_ELEMENTS, new SqlParser.Parameter(1));
            for (SqlParser.Expr item : items) count = Math.min(n, add(count, orderedRows(new SqlParser.Binary("=", quantified.subject(), item), n, uniqueColumns)));
            return count;
        }
        return scale(n, syntax instanceof SqlParser.Name ? EstimatorFacts.BOOLEAN : EstimatorFacts.OPAQUE);
    }
    static boolean arrayOperand(SqlParser.Expr syntax) {
        if (syntax instanceof SqlParser.ArrayConstructor array) return array.query() == null && array.values().stream().allMatch(value -> value instanceof SqlParser.Literal || value instanceof SqlParser.Parameter || value instanceof SqlParser.Name);
        return syntax instanceof SqlParser.Parameter || syntax instanceof SqlParser.Name || syntax instanceof SqlParser.StoredValue || syntax instanceof SqlParser.Cast cast && cast.value() instanceof SqlParser.Literal;
    }
    private static boolean nullLiteral(SqlParser.Expr syntax) { return syntax instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD && literal.text().equals("null"); }
}
