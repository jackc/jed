package org.jed;

import java.util.List;

/**
 * One walk of a recursive CTE term for self-references, PostgreSQL's checkWellFormedRecursion walker
 * (recursive-cte.md §6). A reference in a disallowed context is that context's 42P19; a second one
 * in the allowed context is "must not appear more than once". A SELECT is visited in PostgreSQL's
 * order: the select list, the FROM items (each join's right operand, then its ON), WHERE, GROUP BY,
 * HAVING, so the first offending reference is the one PostgreSQL reports.
 */
final class RecursionWalk {
    enum Context { OK, NON_RECURSIVE, SUBLINK, OUTER_JOIN, INTERSECT, EXCEPT }

    private final String name;
    private int references;
    /** Whether the SELECT that reads the self-reference directly has an aggregate. */
    boolean aggregateLevel;

    RecursionWalk(String name) { this.name = name; }

    private SqlException error(Context context) {
        String suffix = switch (context) {
            case NON_RECURSIVE -> "within its non-recursive term";
            case SUBLINK -> "within a subquery";
            case OUTER_JOIN -> "within an outer join";
            case INTERSECT -> "within INTERSECT";
            case EXCEPT -> "within EXCEPT";
            case OK -> "more than once";
        };
        return new SqlException("42P19", "recursive reference to query \"" + name + "\" must not appear " + suffix);
    }

    void query(SqlParser.Statement statement, Context context, boolean shadowed) {
        if (shadowed) return;
        if (statement instanceof SqlParser.Select select) { select(select, context); return; }
        if (statement instanceof SqlParser.SetOperation set) {
            Context left = context, right = context;
            if (context == Context.OK) {
                if (set.kind().equals("intersect") && set.all()) { left = Context.INTERSECT; right = Context.INTERSECT; }
                else if (set.kind().equals("except") && set.all()) { left = Context.EXCEPT; right = Context.EXCEPT; }
                else if (set.kind().equals("except")) right = Context.EXCEPT;
            }
            query(set.left(), left, false); query(set.right(), right, false); return;
        }
        if (statement instanceof SqlParser.QueryTail tail) {
            query(tail.query(), context, false);
            for (SqlParser.Order order : tail.order()) expression(order.expression());
            expression(tail.limit()); expression(tail.offset()); return;
        }
        if (statement instanceof SqlParser.With with) {
            // An inner WITH's names shadow the CTE: a RECURSIVE list's for every body, a plain list's
            // for the bodies after each and the main query (cte.md §7).
            boolean inner = with.recursive() && with.ctes().stream().anyMatch(cte -> cte.name().equals(name));
            for (SqlParser.Cte cte : with.ctes()) {
                SqlParser.Statement body = cte.body();
                if (body instanceof SqlParser.Select || body instanceof SqlParser.SetOperation || body instanceof SqlParser.QueryTail || body instanceof SqlParser.With || body instanceof SqlParser.Values) query(body, context, inner);
                else if (!inner && CteReferences.count(body, name) != 0) throw error(Context.SUBLINK);
                if (!with.recursive() && cte.name().equals(name)) inner = true;
            }
            query(with.body(), context, inner); return;
        }
        if (statement instanceof SqlParser.Values values) {
            for (List<SqlParser.Expr> row : values.rows()) for (SqlParser.Expr value : row) expression(value);
            return;
        }
        if (CteReferences.count(statement, name) != 0) throw error(Context.SUBLINK);
    }

    private void select(SqlParser.Select select, Context context) {
        for (SqlParser.Item item : select.items()) expression(item.expression());
        for (SqlParser.From from : select.from()) from(from, context, select);
        expression(select.where());
        for (SqlParser.Expr group : select.group()) expression(group);
        expression(select.having());
        for (SqlParser.Expr distinct : select.distinctOn()) expression(distinct);
        for (var window : select.windows())
            if (CteReferences.window(window.spec(), name) != 0) throw error(Context.SUBLINK);
        for (SqlParser.Order order : select.order()) expression(order.expression());
        expression(select.limit()); expression(select.offset());
    }

    private void from(SqlParser.From from, Context context, SqlParser.Select owner) {
        if (from instanceof SqlParser.Table table) {
            if (!table.name().parts().equals(List.of(name))) return;
            if (context != Context.OK) throw error(context);
            if (++references > 1) throw error(Context.OK);
            aggregateLevel = owner.items().stream().anyMatch(item -> AggregatePlan.contains(item.expression())) || AggregatePlan.contains(owner.having());
            return;
        }
        if (from instanceof SqlParser.Grouped grouped) { from(grouped.source(), context, owner); return; }
        if (from instanceof SqlParser.Derived derived) { query(derived.query(), context, false); return; }
        if (from instanceof SqlParser.Join join) {
            boolean ok = context == Context.OK;
            from(join.left(), ok && (join.kind().equals("right") || join.kind().equals("full")) ? Context.OUTER_JOIN : context, owner);
            from(join.right(), ok && (join.kind().equals("left") || join.kind().equals("full")) ? Context.OUTER_JOIN : context, owner);
            expression(join.on());
            return;
        }
        if (CteReferences.from(from, name) != 0) throw error(Context.SUBLINK);
    }

    /** An expression reaches the CTE only through a sublink: "within a subquery", whatever the context. */
    private void expression(SqlParser.Expr expression) {
        if (expression != null && CteReferences.expr(expression, name) != 0) throw error(Context.SUBLINK);
    }

    /**
     * The SELECT whose own FROM / JOIN list holds the self-reference of a SEARCH / CYCLE recursive term
     * (recursive-cte.md §9): the term, or the body of a WITH wrapping it that does not rebind the name.
     */
    static SqlParser.Select searchCycleSelect(SqlParser.Statement term, String name) {
        if (term instanceof SqlParser.Select select) { for (SqlParser.From from : select.from()) if (direct(from, name)) return select; return null; }
        if (term instanceof SqlParser.With with) {
            for (SqlParser.Cte cte : with.ctes()) if (cte.name().equals(name)) return null;
            return searchCycleSelect(with.body(), name);
        }
        return null;
    }
    private static boolean direct(SqlParser.From from, String name) {
        if (from instanceof SqlParser.Table table) return table.name().parts().equals(List.of(name));
        if (from instanceof SqlParser.Grouped grouped) return direct(grouped.source(), name);
        if (from instanceof SqlParser.Join join) return direct(join.left(), name) || direct(join.right(), name);
        return false;
    }
}
