package org.jed;

import java.util.List;

/** Bounded, conservative predicate implication (indexes.md §9.1). */
final class PredicateImplication {
    private int steps = 10_000;
    private final ScalarPlan.Resolver constants;
    private final CostMeter meter;
    private PredicateImplication(QueryEnvironment environment) { constants = environment.resolver(); meter = environment.meter(); }
    private PredicateImplication(ScalarPlan.Resolver constants, CostMeter meter) { this.constants = constants; this.meter = meter; }
    static boolean normalized(SqlParser.Expr actual, SqlParser.Expr required, ScalarPlan.Resolver constants, CostMeter meter) {
        PredicateImplication prover = new PredicateImplication(constants, meter);
        return prover.conj(FilterRules.terms(prover.boundArrays(expand(actual))), expand(required));
    }
    private static SqlParser.Expr expand(SqlParser.Expr expression) {
        return WindowSyntax.map(expression, node -> {
            if (node instanceof SqlParser.Between between && !between.negated()) return new SqlParser.Binary("and", new SqlParser.Binary(">=", between.subject(), between.lower()), new SqlParser.Binary("<=", between.subject(), between.upper()));
            if (node instanceof SqlParser.Quantified q && q.query() == null && q.operator().equals("=") && !q.quantifier().equals("all") && q.array() instanceof SqlParser.ArrayConstructor array) {
                SqlParser.Expr result = null;
                for (SqlParser.Expr value : array.values()) {
                    if (value instanceof SqlParser.Literal literal && literal.text().equals("null")) continue;
                    SqlParser.Expr equal = new SqlParser.Binary("=", q.subject(), value); result = result == null ? equal : new SqlParser.Binary("or", result, equal);
                }
                if (result != null) return result;
            }
            if (node instanceof SqlParser.Quantified q && q.query() == null && q.operator().equals("=") && !q.quantifier().equals("all")
                    && q.array() instanceof SqlParser.StoredValue stored && stored.origin() != null && !stored.value().isNull() && stored.value().type().kind() == SqlType.Kind.ARRAY) {
                // A folded ARRAY[...] constant (planner.md §3.7) expands like its constructor.
                SqlParser.Expr result = null;
                for (SqlValue value : stored.value().asArray().elements()) {
                    if (value.isNull()) continue;
                    SqlParser.Expr equal = new SqlParser.Binary("=", q.subject(), new SqlParser.StoredValue(value)); result = result == null ? equal : new SqlParser.Binary("or", result, equal);
                }
                if (result != null) return result;
            }
            if (node instanceof SqlParser.In in && in.query() == null && !in.negated()) {
                SqlParser.Expr result = null;
                for (SqlParser.Expr value : in.values()) { SqlParser.Expr equal = new SqlParser.Binary("=", in.subject(), value); result = result == null ? equal : new SqlParser.Binary("or", result, equal); }
                if (result != null) return result;
            }
            return node;
        });
    }
    static boolean implies(SqlParser.Expr actual, SqlParser.Expr required, Engine.Table table, String alias, QueryEnvironment environment) {
        PredicateImplication prover = new PredicateImplication(environment);
        return prover.conj(FilterRules.terms(prover.boundArrays(normalize(actual, table, alias))), normalize(required, table, table.name()));
    }
    /** An `x = ANY($N)` premise reads its bound array (indexes.md §9.1 "Parameters"). */
    private SqlParser.Expr boundArrays(SqlParser.Expr expression) {
        if (expression == null) return null;
        return WindowSyntax.map(expression, node -> {
            if (!(node instanceof SqlParser.Quantified q) || q.query() != null || !q.operator().equals("=") || q.quantifier().equals("all") || !(q.array() instanceof SqlParser.Parameter parameter)) return node;
            SqlValue array = constants.planParameter(parameter.index());
            if (array == null || array.isNull() || array.type().kind() != SqlType.Kind.ARRAY || array.asArray().elements().size() > 100) return node;
            SqlParser.Expr result = null;
            for (SqlValue value : array.asArray().elements()) {
                if (value.isNull()) continue;
                if (provable(value) == null) return node;
                SqlParser.Expr equal = new SqlParser.Binary("=", q.subject(), new SqlParser.StoredValue(value));
                result = result == null ? equal : new SqlParser.Binary("or", result, equal);
            }
            return result == null ? node : result;
        });
    }
    private static SqlParser.Expr normalize(SqlParser.Expr expression, Engine.Table table, String alias) {
        if (expression == null) return null;
        return WindowSyntax.map(DefaultExpression.unwrap(expression), node -> {
            if (node instanceof SqlParser.Name name && (name.parts().size() == 1 || name.parts().size() == 2 && name.parts().getFirst().equals(alias == null ? table.name() : alias))) {
                for (int i = 0; i < table.columns().size(); i++) if (table.columns().get(i).name().equals(name.parts().getLast())) return new SqlParser.ColumnSlot(i);
            }
            if (node instanceof SqlParser.In in && in.query() == null) {
                SqlParser.Expr result = null;
                for (SqlParser.Expr value : in.values()) { SqlParser.Expr comparison = new SqlParser.Binary("=", in.subject(), value); result = result == null ? comparison : new SqlParser.Binary("or", result, comparison); }
                if (result != null) return in.negated() ? new SqlParser.Unary("not", result) : result;
            }
            if (node instanceof SqlParser.Between between && !between.negated()) return new SqlParser.Binary("and", new SqlParser.Binary(">=", between.subject(), between.lower()), new SqlParser.Binary("<=", between.subject(), between.upper()));
            return node;
        });
    }
    private boolean step() { return steps-- > 0; }
    private static SqlParser.Expr negand(SqlParser.Expr expression) { return expression instanceof SqlParser.Unary u && u.op().equals("not") ? u.value() : null; }
    private static boolean column(SqlParser.Expr expression) { return expression instanceof SqlParser.Name || expression instanceof SqlParser.ColumnSlot; }
    private boolean conj(List<SqlParser.Expr> premises, SqlParser.Expr required) {
        if (!step() || required == null) return false;
        if (required instanceof SqlParser.Binary b && b.op().equals("and")) return conj(premises, b.left()) && conj(premises, b.right());
        for (SqlParser.Expr premise : premises) if (clause(premise, required)) return true;
        if (required instanceof SqlParser.Binary b && b.op().equals("or")) return conj(premises, b.left()) || conj(premises, b.right());
        SqlParser.Expr q = negand(required);
        return q != null && refuted(premises, q);
    }
    /** conj⁻: the premises make q FALSE (indexes.md §9.1). */
    private boolean refuted(List<SqlParser.Expr> premises, SqlParser.Expr q) {
        if (!step()) return false;
        if (q instanceof SqlParser.Binary b && b.op().equals("or")) return refuted(premises, b.left()) && refuted(premises, b.right());
        for (SqlParser.Expr premise : premises) if (clauseRefutes(premise, q)) return true;
        if (q instanceof SqlParser.Binary b && b.op().equals("and")) return refuted(premises, b.left()) || refuted(premises, b.right());
        SqlParser.Expr r = negand(q);
        return r != null && conj(premises, r);
    }
    private boolean clause(SqlParser.Expr premise, SqlParser.Expr required) {
        if (!step()) return false;
        if (premise.equals(required)) return true;
        if (required instanceof SqlParser.Binary b && b.op().equals("and")) return clause(premise, b.left()) && clause(premise, b.right());
        if (premise instanceof SqlParser.Binary b && b.op().equals("or")) return clause(b.left(), required) && clause(b.right(), required);
        if (premise instanceof SqlParser.Binary b && b.op().equals("and")) return clause(b.left(), required) || clause(b.right(), required);
        if (required instanceof SqlParser.Binary b && b.op().equals("or") && (clause(premise, b.left()) || clause(premise, b.right()))) return true;
        SqlParser.Expr q = negand(required);
        if (q != null && clauseRefutes(premise, q)) return true;
        Atom atom = comparison(premise); return atom != null && atom(atom, required);
    }
    /** clause⁻: premise w makes q FALSE. */
    private boolean clauseRefutes(SqlParser.Expr premise, SqlParser.Expr q) {
        if (!step()) return false;
        if (q instanceof SqlParser.Binary b && b.op().equals("or")) return clauseRefutes(premise, b.left()) && clauseRefutes(premise, b.right());
        if (q instanceof SqlParser.Binary b && b.op().equals("and")) return clauseRefutes(premise, b.left()) || clauseRefutes(premise, b.right());
        if (premise instanceof SqlParser.Binary b && b.op().equals("and")) return clauseRefutes(b.left(), q) || clauseRefutes(b.right(), q);
        if (premise instanceof SqlParser.Binary b && b.op().equals("or")) return clauseRefutes(b.left(), q) && clauseRefutes(b.right(), q);
        SqlParser.Expr r = negand(premise);
        if (r != null && r.equals(q)) return true;
        if (premise instanceof SqlParser.Unary a && q instanceof SqlParser.Unary c && a.value().equals(c.value())
            && (a.op().equals("is null") && c.op().equals("is not null") || a.op().equals("is not null") && c.op().equals("is null"))) return true;
        SqlParser.Expr inner = negand(q);
        if (inner != null && clause(premise, inner)) return true;
        Atom atom = comparison(premise); return atom != null && atomRefutes(atom, q);
    }
    private record Atom(SqlParser.Expr expression, String operator, SqlParser.Expr constant) {}
    private static final java.util.Set<String> COMPARISONS = java.util.Set.of("=", "<>", "!=", "<", "<=", ">", ">=");
    private static String flip(String op) { return switch (op) { case "<" -> ">"; case ">" -> "<"; case "<=" -> ">="; case ">=" -> "<="; case "!=" -> "<>"; default -> op; }; }
    private static String negate(String op) { return switch (op) { case "=" -> "<>"; case "<>" -> "="; case "<" -> ">="; case ">=" -> "<"; case ">" -> "<="; case "<=" -> ">"; default -> op; }; }
    /** A comparison atom: a comparison with a constant or $N, NOT of one, a bare column, or NOT of a bare column. */
    private Atom comparison(SqlParser.Expr expression) {
        SqlParser.Expr inner = negand(expression);
        if (inner != null) {
            if (column(inner)) return new Atom(inner, "=", new SqlParser.StoredValue(SqlValue.ofBoolean(false)));
            Atom atom = plain(inner);
            return atom == null ? null : new Atom(atom.expression(), negate(atom.operator()), atom.constant());
        }
        if (column(expression)) return new Atom(expression, "=", new SqlParser.StoredValue(SqlValue.ofBoolean(true)));
        return plain(expression);
    }
    private static Atom plain(SqlParser.Expr expression) {
        if (!(expression instanceof SqlParser.Binary b) || !COMPARISONS.contains(b.op())) return null;
        if (constantSyntax(b.right())) return new Atom(b.left(), b.op().equals("!=") ? "<>" : b.op(), b.right());
        if (!constantSyntax(b.left())) return null;
        return new Atom(b.right(), flip(b.op()), b.left());
    }
    private static boolean constantSyntax(SqlParser.Expr expression) {
        return expression instanceof SqlParser.Literal || expression instanceof SqlParser.StoredValue || expression instanceof SqlParser.Parameter;
    }
    private SqlValue constant(SqlParser.Expr expression) {
        try {
            SqlValue value = expression instanceof SqlParser.Parameter parameter ? constants.planParameter(parameter.index())
                : expression instanceof SqlParser.StoredValue stored ? stored.value()
                : meter.unmetered(() -> constants.resolve(expression, null).run(meter));
            return value == null ? null : provable(value);
        } catch (SqlException failure) { return null; }
    }
    private static SqlValue provable(SqlValue value) {
        if (value.isNull()) return null;
        return switch (value.type().kind()) {
            case I16, I32, I64, DECIMAL, TEXT, DATE, TIMESTAMP, TIMESTAMPTZ, TIME, BOOLEAN, UUID -> value;
            default -> null;
        };
    }
    /** The comparison step's order of c₁ vs c₂; null when they are not ordered against each other. */
    private Integer order(Atom premise, Atom conclusion) {
        SqlValue a = constant(premise.constant()), b = constant(conclusion.constant());
        if (a == null || b == null) return null;
        boolean numericA = a.type().isInteger() || a.type().kind() == SqlType.Kind.DECIMAL, numericB = b.type().isInteger() || b.type().kind() == SqlType.Kind.DECIMAL;
        if (numericA && numericB) return Integer.signum(ScalarPlan.compare(a, b, null));
        if (a.type().kind() != b.type().kind()) return null;
        return Integer.signum(java.util.Arrays.compareUnsigned(Encoding.key(a), Encoding.key(b)));
    }
    private static boolean holds(String op, int order) {
        return switch (op) { case "=" -> order == 0; case "<>" -> order != 0; case "<" -> order < 0; case "<=" -> order <= 0; case ">" -> order > 0; case ">=" -> order >= 0; default -> false; };
    }
    private boolean atom(Atom premise, SqlParser.Expr required) {
        if (!step()) return false;
        if (required instanceof SqlParser.Binary b && b.op().equals("and")) return atom(premise, b.left()) && atom(premise, b.right());
        if (required instanceof SqlParser.Binary b && b.op().equals("or")) return atom(premise, b.left()) || atom(premise, b.right());
        if (required instanceof SqlParser.Unary u && u.op().equals("is not null") && premise.expression().equals(u.value())) return true;
        SqlParser.Expr q = negand(required);
        if (q != null) return atomRefutes(premise, q);
        Atom conclusion = plain(required);
        if (conclusion == null && column(required)) conclusion = comparison(required);
        if (conclusion == null || !premise.expression().equals(conclusion.expression())) return false;
        Integer order = order(premise, conclusion); if (order == null) return false;
        String op = conclusion.operator();
        return switch (premise.operator()) {
            case "=" -> holds(op, order);
            case "<" -> List.of("<", "<=", "<>").contains(op) && order <= 0;
            case "<=" -> List.of("<", "<>").contains(op) && order < 0 || op.equals("<=") && order <= 0;
            case ">" -> List.of(">", ">=", "<>").contains(op) && order >= 0;
            case ">=" -> List.of(">", "<>").contains(op) && order > 0 || op.equals(">=") && order >= 0;
            case "<>" -> op.equals("<>") && order == 0;
            default -> false;
        };
    }
    /** atom⁻: the premise atom makes q FALSE (the refutation table). */
    private boolean atomRefutes(Atom premise, SqlParser.Expr q) {
        if (!step()) return false;
        if (q instanceof SqlParser.Binary b && b.op().equals("or")) return atomRefutes(premise, b.left()) && atomRefutes(premise, b.right());
        if (q instanceof SqlParser.Binary b && b.op().equals("and")) return atomRefutes(premise, b.left()) || atomRefutes(premise, b.right());
        if (q instanceof SqlParser.Unary u && u.op().equals("is null") && premise.expression().equals(u.value())) return true;
        SqlParser.Expr r = negand(q);
        if (r != null) return atom(premise, r);
        Atom conclusion = plain(q);
        if (conclusion == null && column(q)) conclusion = comparison(q);
        if (conclusion == null || !premise.expression().equals(conclusion.expression())) return false;
        Integer order = order(premise, conclusion); if (order == null) return false;
        String op = conclusion.operator();
        return switch (premise.operator()) {
            case "=" -> !holds(op, order);
            case "<" -> List.of("=", ">=", ">").contains(op) && order <= 0;
            case "<=" -> List.of("=", ">=").contains(op) && order < 0 || op.equals(">") && order <= 0;
            case ">" -> List.of("<", "<=", "=").contains(op) && order >= 0;
            case ">=" -> List.of("<=", "=").contains(op) && order > 0 || op.equals("<") && order >= 0;
            case "<>" -> op.equals("=") && order == 0;
            default -> false;
        };
    }
}
