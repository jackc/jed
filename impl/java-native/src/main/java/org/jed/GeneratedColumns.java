package org.jed;

import java.util.ArrayList;
import java.util.List;
import java.util.Set;

/** Stored generated columns (spec/design/generated-columns.md): admission, the recompute set, and the row computation. */
final class GeneratedColumns {
    private static final Set<String> SET_RETURNING = Set.of("generate_series", "generate_subscripts", "unnest", "regexp_matches",
        "regexp_split_to_table", "string_to_table", "json_array_elements", "json_array_elements_text", "jsonb_array_elements",
        "jsonb_array_elements_text", "json_each", "json_each_text", "jsonb_each", "jsonb_each_text", "json_object_keys",
        "jsonb_object_keys", "jsonb_path_query", "jsonb_path_query_tz", "json_populate_recordset", "jsonb_populate_recordset", "json_to_recordset", "jsonb_to_recordset");

    private final ScalarPlan.Frame frame = new ScalarPlan.Frame();
    private final ScalarPlan.Expression[] expressions;
    private final boolean any;

    /** Resolves the generation expressions marked in {@code need} (all generated columns when null). An unparsable one is XX003. */
    GeneratedColumns(Engine.Table table, QueryEnvironment environment, boolean[] need) {
        expressions = new ScalarPlan.Expression[table.columns().size()];
        boolean found = false;
        ScalarPlan.Resolver resolver = null;
        for (int c = 0; c < expressions.length; c++) {
            Engine.Column column = table.columns().get(c);
            if (!column.isGenerated() || column.isVirtual() || need != null && !need[c]) continue;
            StoredDefinitions.require(column.generated(), "generation expression of column \"" + column.name() + "\" of table \"" + table.name() + "\"");
            if (resolver == null) resolver = environment.resolver(table.rawBindings(null), frame);
            resolver.pinned(column.generated().dependencies());
            HostDependencies.verify(column.generated(), resolver, true);
            expressions[c] = Engine.assignment(resolver, column.generated(), column.declaredType());
            found = true;
        }
        any = found;
    }

    static GeneratedColumns forInsert(Engine.Table table, QueryEnvironment environment) { return new GeneratedColumns(table, environment, null); }

    /** The UPDATE rule (§3.2): recompute exactly the generated columns referencing a SET target. */
    static GeneratedColumns forUpdate(Engine.Table table, QueryEnvironment environment, boolean[] assigned) {
        return new GeneratedColumns(table, environment, recompute(table, environment, assigned));
    }

    static boolean[] recompute(Engine.Table table, QueryEnvironment environment, boolean[] assigned) {
        boolean[] need = new boolean[table.columns().size()];
        for (int c = 0; c < need.length; c++) {
            Engine.Column column = table.columns().get(c);
            if (!column.isGenerated() || column.isVirtual() || !StoredDefinitions.parsed(column.generated())) continue;
            boolean[] references = references(table, column.generated(), environment);
            for (int r = 0; r < references.length; r++) if (references[r] && assigned[r]) need[c] = true;
        }
        return need;
    }

    static boolean[] references(Engine.Table table, SqlParser.Expr expression, QueryEnvironment environment) {
        ScalarPlan.Resolver resolver = environment.resolver(table.rawBindings(null), new ScalarPlan.Frame());
        environment.meter().unmetered(() -> resolver.resolve(expression, null));
        return resolver.touched();
    }

    boolean any() { return any; }
    boolean computes(int column) { return expressions[column] != null; }

    /** Computes the generated slots over the built base row, in column order (§3.1 step 2). */
    List<SqlValue> apply(List<SqlValue> row, CostMeter meter) {
        if (!any) return row;
        List<SqlValue> values = new ArrayList<>(row);
        frame.values = values;
        for (int c = 0; c < expressions.length; c++) if (expressions[c] != null) values.set(c, expressions[c].run(meter));
        return values;
    }

    static SqlException insertError(String column) {
        return new SqlException("428C9", "cannot insert a non-DEFAULT value into column \"" + column + "\"");
    }
    static SqlException updateError(String column) {
        return new SqlException("428C9", "column \"" + column + "\" can only be updated to DEFAULT");
    }

    /** Foreign keys whose referencing columns include a generated column may not write them (§2). */
    static void checkForeignKey(List<Engine.Column> columns, List<String> local, String onDelete, String onUpdate) {
        boolean generated = false;
        for (String name : local) for (Engine.Column column : columns) if (column.name().equals(name) && column.isGenerated()) generated = true;
        if (!generated) return;
        if (List.of("cascade", "set_null", "set_default").contains(onUpdate)) throw new SqlException("42601", "invalid ON UPDATE action for foreign key constraint containing generated column");
        if (List.of("set_null", "set_default").contains(onDelete)) throw new SqlException("42601", "invalid ON DELETE action for foreign key constraint containing generated column");
    }

    /** Admission of column {@code ordinal}'s generation expression against {@code table} (§2). */
    static Engine.Column admit(Engine.Table table, int ordinal, QueryEnvironment environment) {
        Engine.Column column = table.columns().get(ordinal);
        SqlParser.StoredExpression expression = column.generated();
        structure(expression.expression());
        ScalarPlan.Resolver resolver = environment.resolver(table.rawBindings(null), new ScalarPlan.Frame()).persisted();
        resolver.resolve(expression, column.type().isComposite() ? null : column.type());
        boolean[] touched = resolver.touched();
        for (int c = 0; c < touched.length; c++) if (touched[c] && table.columns().get(c).isGenerated())
            throw new SqlException("42P17", "cannot use generated column \"" + table.columns().get(c).name() + "\" in column generation expression");
        IndexDependencies.TimeZones zones;
        try { zones = IndexDependencies.analyze(expression, resolver); }
        catch (SqlException failure) {
            if (failure.sqlState().equals("42P17")) throw new SqlException("42P17", "generation expression is not immutable");
            throw failure;
        }
        var deps = HostDependencies.collect(expression, resolver, true);
        if (column.isVirtual()) {
            if (!deps.isEmpty()) throw new SqlException("0A000", "generation expression uses user-defined function");
            if (usesUserType(expression.expression(), table, environment)) throw new SqlException("0A000", "generation expression uses user-defined type");
        }
        if (zones.present()) throw new SqlException("0A000", "a time zone dependency in a column generation expression is not supported yet");
        Engine.assignment(environment.resolver(table.rawBindings(null), new ScalarPlan.Frame()), expression, column.declaredType());
        return column.withGenerated(expression.withDependencies(deps));
    }

    /** A user-defined type for §2.1 / §2.3 step 5: a composite (an enum or domain once the core has them), or an array of one. */
    /** A composite, an enum, a domain use, or an array of one (generated-columns.md §2.3). */
    static boolean userDefined(SqlType type) {
        return type.domain() != null || type.kind() == SqlType.Kind.COMPOSITE || type.kind() == SqlType.Kind.ENUM || type.kind() == SqlType.Kind.ARRAY && userDefined(type.element());
    }

    /** generated-columns.md §2.1: a virtual column's declared type, PostgreSQL's CheckAttributeType walk. */
    static void checkVirtualType(String name, SqlType type) {
        if (type.domain() != null) throw new SqlException("0A000", "virtual generated column \"" + name + "\" cannot have a domain type");
        if (type.kind() == SqlType.Kind.COMPOSITE) for (SqlType.Field field : type.fields()) checkVirtualType(field.name(), field.declaredType());
        else if (type.kind() == SqlType.Kind.ARRAY || type.kind() == SqlType.Kind.RANGE) checkVirtualType(name, type.element());
        if (type.kind() == SqlType.Kind.COMPOSITE || type.kind() == SqlType.Kind.ENUM) throw new SqlException("0A000", "virtual generated column \"" + name + "\" cannot have a user-defined type");
    }

    /** §2.3 step 5: a column reference of a user-defined type, or a cast / typed literal to one. */
    private static boolean usesUserType(SqlParser.Expr expression, Engine.Table table, QueryEnvironment environment) {
        expression = DefaultExpression.unwrap(expression);
        if (expression == null) return false;
        if (expression instanceof SqlParser.Name name) {
            for (Engine.Column column : table.columns()) if (column.name().equals(name.parts().getLast())) return userDefined(column.declaredType());
            return false;
        }
        if (expression instanceof SqlParser.Cast cast) {
            SqlType target;
            try { target = environment.resolver().declaredType(cast.target()); } catch (SqlException failure) { target = null; }
            if (target != null && userDefined(target)) return true;
        }
        for (SqlParser.Expr child : DefaultExpression.children(expression)) if (usesUserType(child, table, environment)) return true;
        return false;
    }

    /** The column names a row-level expression references (the last part of each name). */
    static java.util.Set<String> names(SqlParser.Expr expression) {
        java.util.Set<String> result = new java.util.HashSet<>(); collectNames(expression, result); return result;
    }
    private static void collectNames(SqlParser.Expr expression, java.util.Set<String> into) {
        expression = DefaultExpression.unwrap(expression);
        if (expression == null) return;
        if (expression instanceof SqlParser.Name name) { into.add(name.parts().getLast()); return; }
        for (SqlParser.Expr child : DefaultExpression.children(expression)) collectNames(child, into);
    }

    /** generated-columns.md §2.2: a value derived from a virtual column may not be persisted. */
    static SqlException virtualUse(String what) { return new SqlException("0A000", what + " on virtual generated columns are not supported"); }

    private static void structure(SqlParser.Expr expression) {
        expression = DefaultExpression.unwrap(expression);
        if (expression == null) return;
        if (expression instanceof SqlParser.Subquery || expression instanceof SqlParser.Exists
                || expression instanceof SqlParser.In x && x.query() != null
                || expression instanceof SqlParser.Quantified x && x.query() != null
                || expression instanceof SqlParser.ArrayConstructor x && x.query() != null)
            throw new SqlException("0A000", "cannot use subquery in column generation expression");
        if (expression instanceof SqlParser.Parameter parameter) throw new SqlException("42P02", "there is no parameter $" + parameter.index());
        if (expression instanceof SqlParser.Window) throw new SqlException("42P20", "window functions are not allowed in column generation expressions");
        if (expression instanceof SqlParser.Call call) {
            if (AggregatePlan.aggregateName(call.name())) throw new SqlException("42803", "aggregate functions are not allowed in column generation expressions");
            if (SET_RETURNING.contains(call.name())) throw new SqlException("0A000", "set-returning functions are not allowed in column generation expressions");
        }
        for (SqlParser.Expr child : DefaultExpression.children(expression)) structure(child);
    }
}
