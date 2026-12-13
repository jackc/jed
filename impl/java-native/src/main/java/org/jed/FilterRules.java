package org.jed;

import java.util.ArrayList;
import java.util.List;
import java.util.Set;

/** Non-trapping scan rewrites; unsupported expression forms stay in their original clause. */
final class FilterRules {
    private FilterRules() {}
    static List<SqlParser.Expr> terms(SqlParser.Expr expression) {
        List<SqlParser.Expr> terms = new ArrayList<>(); flatten(expression, terms); return terms;
    }
    private static void flatten(SqlParser.Expr expression, List<SqlParser.Expr> terms) {
        if (expression instanceof SqlParser.Binary b && b.op().equals("and")) { flatten(b.left(), terms); flatten(b.right(), terms); }
        else if (expression != null) terms.add(expression);
    }
    /**
     * The conjuncts planner.md §3.0 sorts: the AND chain of the resolved tree, where a positive
     * BETWEEN is the AND of its two comparisons (grammar.md §21's desugar).
     */
    static List<SqlParser.Expr> orderTerms(SqlParser.Expr expression) {
        List<SqlParser.Expr> terms = new ArrayList<>();
        for (SqlParser.Expr term : terms(expression)) {
            SqlParser.Expr unwrapped = DefaultExpression.unwrap(term);
            if (unwrapped instanceof SqlParser.Between between && !between.negated()) {
                terms.add(new SqlParser.Binary(">=", between.subject(), between.lower()));
                terms.add(new SqlParser.Binary("<=", between.subject(), between.upper()));
            } else terms.add(term);
        }
        return terms;
    }
    /** The planner.md §3.0 evaluation order of a top-level AND chain, rebuilt left-deep (or unchanged). */
    static SqlParser.Expr ordered(SqlParser.Expr expression, QueryEnvironment environment) {
        if (!(DefaultExpression.unwrap(expression) instanceof SqlParser.Binary binary && binary.op().equals("and"))) return expression;
        List<SqlParser.Expr> split = orderTerms(DefaultExpression.unwrap(expression));
        List<SqlParser.Expr> sorted = new ArrayList<>(split);
        sorted.sort(java.util.Comparator.<SqlParser.Expr>comparingInt(term -> correlated(term, environment) ? 1 : 0).thenComparingLong(term -> nodes(term, environment)));
        SqlParser.Expr result = null;
        for (SqlParser.Expr term : sorted) result = and(result, term);
        return result;
    }
    static SqlParser.Expr and(SqlParser.Expr a, SqlParser.Expr b) { return a == null ? b : b == null ? a : new SqlParser.Binary("and", a, b); }
    static boolean safe(SqlParser.Expr expression) { return safe(expression, null); }
    static boolean safe(SqlParser.Expr expression, ScalarPlan.Resolver resolver) {
        if (expression instanceof SqlParser.Name || expression instanceof SqlParser.ColumnSlot || expression instanceof SqlParser.Literal || expression instanceof SqlParser.Parameter || expression instanceof SqlParser.StoredValue) return true;
        if (expression instanceof SqlParser.Unary u) return Set.of("not", "is null", "is not null", "is unknown", "is not unknown", "is true", "is false", "is not true", "is not false").contains(u.op()) && safe(u.value(), resolver);
        if (expression instanceof SqlParser.Binary b) {
            if (Set.of("like", "not like", "ilike", "not ilike").contains(b.op())) return safe(b.left(), resolver) && provenPattern(b.right(), resolver);
            if (Set.of("~", "~*", "!~", "!~*", "similar", "not similar").contains(b.op())) return safe(b.left(), resolver) && provenRegex(b, resolver);
            if (Set.of("/", "%").contains(b.op())) {
                // planner.md §3.5: integer / and % trap only on a 0 or -1 divisor.
                if (resolver == null || !safe(b.left(), resolver) || !safe(b.right(), resolver)) return false;
                if (!resolver.resolve(b, null).type().isInteger()) return false;
                SqlValue divisor = planLiteral(b.right(), resolver);
                if (divisor == null) return false;
                if (divisor.isNull()) return true;
                if (!divisor.type().isInteger()) return false;
                long value = divisor.asInteger();
                return value != 0 && value != -1;
            }
            if (!Set.of("and", "or", "=", "<>", "!=", "<", ">", "<=", ">=", "is distinct from", "is not distinct from").contains(b.op()) || !safe(b.left(), resolver) || !safe(b.right(), resolver)) return false;
            if (resolver != null && !Set.of("and", "or").contains(b.op())) {
                ScalarPlan.Expression a = resolver.resolve(b.left(), null), c = resolver.resolve(b.right(), null);
                if (Set.of(SqlType.Kind.ARRAY, SqlType.Kind.RANGE, SqlType.Kind.JSON, SqlType.Kind.JSONB, SqlType.Kind.JSONPATH).contains(a.type().kind()) || Set.of(SqlType.Kind.ARRAY, SqlType.Kind.RANGE, SqlType.Kind.JSON, SqlType.Kind.JSONB, SqlType.Kind.JSONPATH).contains(c.type().kind())) return false;
                if (Set.of("<", ">", "<=", ">=").contains(b.op()) && !CollationDerivation.comparison(a.collation(), c.collation()).require().equals("C")) return false;
            }
            return true;
        }
        if (expression instanceof SqlParser.In in) return in.query() == null && safe(in.subject(), resolver) && in.values().stream().allMatch(value -> safe(value, resolver));
        if (expression instanceof SqlParser.Between between) return safe(between.subject(), resolver) && safe(between.lower(), resolver) && safe(between.upper(), resolver);
        if (expression instanceof SqlParser.Cast cast) {
            if (resolver == null || !safe(cast.value(), resolver)) return false;
            SqlType from = resolver.resolve(cast.value(), null).type(), to = resolver.type(cast.target());
            if (to.isHost() && cast.value() instanceof SqlParser.Literal) {
                try { resolver.meter().unmetered(() -> resolver.resolve(cast, null).run(resolver.meter())); return true; }
                catch (SqlException error) { return false; }
            }
            if (to.kind() == SqlType.Kind.DECIMAL && to.precision() >= 0) return false;
            String source = from.kind().name().toLowerCase(java.util.Locale.ROOT), target = to.kind().name().toLowerCase(java.util.Locale.ROOT);
            var host = HostCasts.find(HostCasts.registry(resolver), from, to, HostRegistry.CastContext.EXPLICIT);
            if (host != null) return safeHost(host.function());
            return CastCatalog.FACTS.stream().anyMatch(fact -> fact.from().equals(source) && fact.to().equals(target) && !fact.traps());
        }
        if (expression instanceof SqlParser.Call call) return !call.distinct() && !call.star() && call.filter() == null && call.order().isEmpty()
            && (provenCall(call, resolver) || hostFact(call, resolver, false) || FunctionCatalog.FACTS.stream().anyMatch(fact -> fact.name().equals(call.name()) && !fact.traps())) && call.args().stream().allMatch(value -> safe(value, resolver));
        return false;
    }
    /** A plan-time literal (a literal, or a parameter read through the custom-plan frame), else null. */
    private static SqlValue planLiteral(SqlParser.Expr expression, ScalarPlan.Resolver resolver) {
        if (expression instanceof SqlParser.Parameter parameter) return resolver == null ? null : resolver.planParameter(parameter.index());
        if (expression instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD && literal.text().equalsIgnoreCase("null")) return SqlValue.nullValue(SqlType.UNKNOWN);
        if (expression instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.INTEGER) {
            try { return SqlValue.ofInteger(Long.parseLong(literal.text())); } catch (NumberFormatException error) { return null; }
        }
        if (expression instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING) return SqlValue.ofText(literal.text());
        return null;
    }
    /**
     * planner.md §3.5: a regex traps only when its pattern fails to compile. A constant pattern was
     * compiled at resolve; a case-sensitive parameter pattern is compiled from its bound value.
     */
    private static boolean provenRegex(SqlParser.Binary b, ScalarPlan.Resolver resolver) {
        boolean similar = b.op().endsWith("similar");
        SqlParser.Expr pattern = b.right(); SqlParser.Expr escape = null;
        if (similar) {
            if (!(pattern instanceof SqlParser.Call call) || !call.name().equals("similar_to_escape")) return false;
            pattern = call.args().getFirst(); escape = call.args().size() > 1 ? call.args().get(1) : null;
        }
        if (pattern instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING
            && (escape == null || escape instanceof SqlParser.Literal e && e.kind() == Lexer.Kind.STRING)) return true;
        SqlValue value = planLiteral(pattern, resolver);
        if (value == null) return false;
        if (value.isNull()) return true;
        if (b.op().endsWith("*") || value.type().kind() != SqlType.Kind.TEXT) return false;
        String escapeText = "\\";
        if (escape != null) {
            SqlValue e = planLiteral(escape, resolver);
            if (e == null || e.isNull() || e.type().kind() != SqlType.Kind.TEXT) return false;
            escapeText = e.asText();
        }
        try {
            if (similar) RegexProgram.compile(SimilarFunctions.translate(value.asText(), escapeText).text(), "s", false);
            else RegexProgram.compile(value.asText(), "", false);
            return true;
        } catch (SqlException failure) { return false; }
    }
    /** Function-specific non-trapping proofs (planner.md §3.5). */
    private static boolean provenCall(SqlParser.Call call, ScalarPlan.Resolver resolver) {
        var args = call.args();
        if (resolver == null || args.size() < 2 || args.size() > 3) return false;
        if (call.name().equals("substr") || call.name().equals("substring")) {
            var type = resolver.resolve(args.getFirst(), null).type();
            if (type.kind() != SqlType.Kind.TEXT && type != SqlType.BYTEA) return false;
            if (!resolver.resolve(args.get(1), null).type().isInteger()) return false;
            if (args.size() == 2) return true;
            var length = planLiteral(args.getLast(), resolver);
            return length != null && (length.isNull() || length.type().isInteger() && length.asInteger() >= 0);
        }
        if (!call.name().equals("regexp_like")) return false;
        var flags = args.size() == 3 ? planLiteral(args.getLast(), resolver) : SqlValue.ofText("");
        if (flags == null) return false;
        if (flags.isNull()) return true;
        var pattern = planLiteral(args.get(1), resolver);
        if (pattern != null && pattern.isNull()) return true;
        if (flags.type().kind() != SqlType.Kind.TEXT || !flags.asText().chars().allMatch(c -> c == 'i')) return false;
        if (!flags.asText().isEmpty() && (!(args.get(1) instanceof SqlParser.Literal)
                || !(args.getLast() instanceof SqlParser.Literal))) return false;
        return provenRegex(new SqlParser.Binary(flags.asText().isEmpty() ? "~" : "~*", args.getFirst(), args.get(1)), resolver);
    }
    private static boolean provenPattern(SqlParser.Expr expression, ScalarPlan.Resolver resolver) {
        SqlValue pattern;
        if (expression instanceof SqlParser.Parameter parameter) pattern = resolver == null ? null : resolver.planParameter(parameter.index());
        else if (expression instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING) pattern = SqlValue.ofText(literal.text());
        else if (expression instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD && literal.text().equals("null")) pattern = SqlValue.nullValue(SqlType.TEXT);
        else return false;
        if (pattern == null) return false;
        if (pattern.isNull()) return true;
        if (pattern.type().kind() != SqlType.Kind.TEXT) return false;
        String text = pattern.asText();
        for (int i = 0; i < text.length(); i++) if (text.charAt(i) == '\\' && ++i == text.length()) return false;
        return true;
    }
    private static boolean safeHost(HostFunction fn) {
        return fn.volatility() == HostFunction.Volatility.IMMUTABLE && !fn.traps();
    }
    private static boolean hostFact(SqlParser.Call call, ScalarPlan.Resolver resolver, boolean equality) {
        if (resolver == null) return false;
        var resolved = HostFunctions.resolve(call, resolver);
        return resolved != null && resolved.eval() instanceof HostFunctions.Call host && safeHost(host.function)
            && (!equality || host.function.preservesEquality());
    }
    static boolean preservesEquality(SqlParser.Expr expression, ScalarPlan.Resolver resolver) {
        if (expression == null) return true;
        if (expression instanceof SqlParser.Cast cast) {
            String source = resolver.resolve(cast.value(), null).type().kind().name().toLowerCase(java.util.Locale.ROOT);
            String target = resolver.type(cast.target()).kind().name().toLowerCase(java.util.Locale.ROOT);
            var host = HostCasts.find(HostCasts.registry(resolver), resolver.resolve(cast.value(), null).type(), resolver.type(cast.target()), HostRegistry.CastContext.EXPLICIT);
            if (host != null ? !host.function().preservesEquality() : !CastCatalog.FACTS.stream().anyMatch(fact -> fact.from().equals(source) && fact.to().equals(target) && fact.preservesEquality())) return false;
        }
        if (expression instanceof SqlParser.Call call && !provenCall(call, resolver) && !hostFact(call, resolver, true) && !FunctionCatalog.FACTS.stream().anyMatch(fact -> fact.name().equals(call.name()) && fact.preservesEquality())) return false;
        for (SqlParser.Expr child : DefaultExpression.children(expression)) if (!preservesEquality(child, resolver)) return false;
        return true;
    }
    static boolean nullRejecting(SqlParser.Expr expression) {
        if (expression instanceof SqlParser.Name) return true;
        if (expression instanceof SqlParser.Binary binary) {
            if (binary.op().equals("and")) return nullRejecting(binary.left()) || nullRejecting(binary.right());
            if (binary.op().equals("or")) return nullRejecting(binary.left()) && nullRejecting(binary.right());
            return Set.of("=", "<>", "!=", "<", "<=", ">", ">=", "like", "ilike", "not like", "not ilike").contains(binary.op())
                && (binary.left() instanceof SqlParser.Name || binary.right() instanceof SqlParser.Name);
        }
        if (expression instanceof SqlParser.Unary unary) return unary.op().equals("is not null") && unary.value() instanceof SqlParser.Name;
        if (expression instanceof SqlParser.In in) return in.subject() instanceof SqlParser.Name;
        if (expression instanceof SqlParser.Between between) return between.subject() instanceof SqlParser.Name;
        if (expression instanceof SqlParser.Quantified quantified) return quantified.quantifier().equals("any") && quantified.subject() instanceof SqlParser.Name;
        return false;
    }
    static boolean accessHint(SqlParser.Expr expression) {
        if (expression instanceof SqlParser.Cast) return false;
        for (SqlParser.Expr child : DefaultExpression.children(expression)) if (child != null && !accessHint(child)) return false;
        return true;
    }
    static boolean belongs(SqlParser.Expr expression, List<ScalarPlan.Binding> bindings) {
        List<SqlParser.Name> names = new ArrayList<>(); names(expression, names);
        if (names.isEmpty()) return false;
        for (SqlParser.Name name : names) {
            int count = 0;
            for (ScalarPlan.Binding binding : bindings) {
                if (!name.parts().getLast().equals(binding.name())) continue;
                if (name.parts().size() == 1 ? binding.qualifiedOnly() : !name.parts().subList(0, name.parts().size() - 1).equals(binding.qualifier())) continue;
                count++;
            }
            if (count != 1) return false;
        }
        return true;
    }
    static boolean correlated(SqlParser.Expr expression, QueryEnvironment environment) {
        if (expression instanceof SqlParser.Subquery || expression instanceof SqlParser.Exists
                || expression instanceof SqlParser.In in && in.query() != null
                || expression instanceof SqlParser.Quantified quantified && quantified.query() != null)
            return environment == null || !environment.hasInit(expression);
        for (SqlParser.Expr child : DefaultExpression.children(expression)) if (child != null && correlated(child, environment)) return true;
        return false;
    }
    static long nodes(SqlParser.Expr expression, QueryEnvironment environment) {
        if (expression == null || expression instanceof SqlParser.Literal || expression instanceof SqlParser.Name || expression instanceof SqlParser.ColumnSlot
                || expression instanceof SqlParser.Parameter || expression instanceof SqlParser.StoredValue || expression instanceof SqlParser.Star) return 0;
        if (expression instanceof SqlParser.StoredExpression stored) return nodes(stored.expression(), environment);
        if (expression instanceof SqlParser.Subquery || expression instanceof SqlParser.Exists) return environment != null && environment.hasInit(expression) ? 0 : 1;
        if (expression instanceof SqlParser.In in) {
            if (in.query() != null) {
                return 1 + nodes(in.subject(), environment) + (environment == null ? 0 : environment.plannedMembershipSize(expression));
            }
            long cost = Math.max(0, in.values().size() - 1L) + in.values().size() * (1 + nodes(in.subject(), environment)) + (in.negated() ? 1 : 0);
            for (SqlParser.Expr value : in.values()) cost += nodes(value, environment);
            return cost;
        }
        if (expression instanceof SqlParser.Between between) return 3 + (between.negated() ? 1 : 0) + 2 * nodes(between.subject(), environment) + nodes(between.lower(), environment) + nodes(between.upper(), environment);
        long count = PlanEstimate.declaredCost(expression, 1);
        // A quantified comparison counts one node per element it compares when the elements are known (planner.md §3.0).
        if (expression instanceof SqlParser.Quantified quantified && quantified.query() == null) count += knownLength(quantified.array(), environment);
        for (SqlParser.Expr child : DefaultExpression.children(expression)) count += nodes(child, environment);
        return count;
    }
    private static long knownLength(SqlParser.Expr array, QueryEnvironment environment) {
        array = DefaultExpression.unwrap(array);
        if (array instanceof SqlParser.ArrayConstructor constructor && constructor.query() == null) {
            for (SqlParser.Expr value : constructor.values()) if (DefaultExpression.unwrap(value) instanceof SqlParser.ArrayConstructor) return 0;
            return constructor.values().size();
        }
        SqlValue value = array instanceof SqlParser.StoredValue stored ? stored.value()
            : array instanceof SqlParser.Parameter parameter && environment != null ? environment.argument(parameter.index()) : null;
        if (value == null) return 0;
        if (value.isNull()) return 0;
        return value.type().kind() == SqlType.Kind.ARRAY ? value.asArray().elements().size() : 0;
    }
    private static void names(SqlParser.Expr expression, List<SqlParser.Name> names) {
        if (expression instanceof SqlParser.Name name) names.add(name);
        else if (expression != null) for (SqlParser.Expr child : DefaultExpression.children(expression)) if (child != null) names(child, names);
    }
}
