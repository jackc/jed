package org.jed;

import java.util.List;
import java.util.stream.Collectors;

/** Canonical spelling after names and types have been resolved by the owning plan. */
final class ExplainExpression {
    private final List<ScalarPlan.Binding> bindings;
    private final ScalarPlan.Resolver resolver;
    private final CostMeter meter;
    ExplainExpression(List<ScalarPlan.Binding> bindings, ScalarPlan.Resolver resolver, CostMeter meter) { this.bindings = bindings; this.resolver = resolver; this.meter = meter; }
    String list(List<SqlParser.Expr> expressions) { return expressions.stream().map(this::print).collect(Collectors.joining(", ")); }
    /** TRUE / FALSE for a constant condition that decides its arm (NULL counts as FALSE); null otherwise. */
    private static Boolean constantCondition(SqlParser.Expr condition) {
        if (condition instanceof SqlParser.StoredValue stored) {
            if (stored.value().isNull()) return Boolean.FALSE;
            return stored.value().type() == SqlType.BOOLEAN ? stored.value().asBoolean() : null;
        }
        if (condition instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD)
            return switch (literal.text()) { case "true" -> Boolean.TRUE; case "false", "null" -> Boolean.FALSE; default -> null; };
        return null;
    }
    /** TRUE for a constant NULL, FALSE for a non-NULL constant, null for a non-constant. */
    private static Boolean constantNull(SqlParser.Expr argument) {
        if (argument instanceof SqlParser.StoredValue stored) return ConstantFolding.domain(stored.value()) ? stored.value().isNull() : null;
        if (argument instanceof SqlParser.Literal literal) return switch (literal.kind()) {
            case INTEGER, DECIMAL, STRING -> Boolean.FALSE;
            case WORD -> literal.text().equals("null") ? Boolean.TRUE : literal.text().equals("true") || literal.text().equals("false") ? Boolean.FALSE : null;
            default -> null;
        };
        return null;
    }
    static String quote(String text) { return "'" + text.replace("\\", "\\\\").replace("'", "''") + "'"; }
    /** A key bound's constant operand: a value of a type with no plain rendering (a host type) is {@code <value>}. */
    String bound(SqlParser.Expr expression, Engine.Table table, String key) {
        SqlType type = null;
        for (Engine.Column column : table.columns()) if (column.name().equals(key)) type = column.type();
        SqlParser.Expr bare = DefaultExpression.unwrap(expression);
        if (type != null && type.kind() == SqlType.Kind.HOST && (bare instanceof SqlParser.Literal || bare instanceof SqlParser.StoredValue || bare instanceof SqlParser.Cast cast && (cast.value() instanceof SqlParser.Literal || cast.value() instanceof SqlParser.StoredValue))) return "<value>";
        return print(expression);
    }
    String print(SqlParser.Expr expression) {
        expression = DefaultExpression.unwrap(expression);
        if (expression instanceof SqlParser.Literal literal) return switch (literal.kind()) {
            case STRING -> quote(literal.text());
            case INTEGER -> Long.toString(ScalarPlan.integer(literal.text()));
            case DECIMAL -> Decimal.parse(literal.text()).toString();
            default -> literal.text().equals("null") ? "NULL" : literal.text();
        };
        if (expression instanceof SqlParser.StoredValue stored) return value(stored.value());
        if (expression instanceof SqlParser.UnparsedExpression unparsed) throw StoredDefinitions.error(unparsed.detail());
        if (expression instanceof SqlParser.ColumnSlot slot) return "#" + slot.index();
        if (expression instanceof SqlParser.Parameter parameter) return "$" + parameter.index();
        if (expression instanceof SqlParser.Name name) return name(name);
        if (expression instanceof SqlParser.Cast cast) {
            SqlType type = resolver.type(cast.target());
            if (cast.value() instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING) {
                if (type == SqlType.DATE && Temporal.clockDate(literal.text())) return dateClock(literal.text());
                SqlValue value = meter.unmetered(() -> resolver.resolve(cast, null).run(meter));
                String text = value.type().kind() == SqlType.Kind.BYTEA ? "\\x" + java.util.HexFormat.of().formatHex(value.asBytes()) : SqlCasts.cast(value, SqlType.TEXT).asText();
                return value.type().isFloat() || value.type().isInteger() || value.type().kind() == SqlType.Kind.DECIMAL || value.type() == SqlType.BOOLEAN ? text : quote(text);
            }
            SqlType source = resolver.resolve(cast.value(), null).type();
            // A registered cast is a call of its function; a modified target adds the typmod step (host-types.md §5.2).
            if (resolver.resolve(cast, null).eval() instanceof HostCasts.CastEval registered) {
                String call = registered.cast().function().name() + "(" + print(cast.value()) + ")";
                SqlType base = HostCasts.base(type);
                return base.equals(type) ? call : "cast(" + call + " as " + (type.kind() == SqlType.Kind.HOST ? type : base) + ")";
            }
            if (ScalarPlan.hostTypmodCast(source, type)) return source.equals(type) ? print(cast.value()) : "cast(" + print(cast.value()) + " as " + type + ")";
            if (type.kind() == SqlType.Kind.ARRAY && source.kind() == SqlType.Kind.ARRAY)
                return type.equals(source) ? print(cast.value()) : "array_cast(" + print(cast.value()) + ")";
            return "cast(" + print(cast.value()) + " as " + type + ")";
        }
        if (expression instanceof SqlParser.Binary binary) {
            String left = print(binary.left()), right = print(binary.right());
            if ((binary.op().equals("similar") || binary.op().equals("not similar")) && binary.right() instanceof SqlParser.Call translation
                    && translation.args().size() == 1 && translation.args().getFirst() instanceof SqlParser.Literal literal) {
                var cast = PlanEstimate.textSlotCast(resolver.resolve(binary.left(), null).type(), resolver);
                if (cast != null) left = cast.function().name() + "(" + left + ")";
                return "(" + left + (binary.op().equals("similar") ? " ~ " : " !~ ") + quote(SimilarFunctions.translate(literal.text(), "\\").text()) + ")";
            }
            if (PlanEstimate.textSlots(binary)) {
                var a = resolver.resolve(binary.left(), null).type(); var b = resolver.resolve(binary.right(), null).type();
                if (!binary.op().equals("||") || !a.isString() && !b.isString()) {
                    var l = PlanEstimate.textSlotCast(a, resolver); var r = PlanEstimate.textSlotCast(b, resolver);
                    if (l != null) left = l.function().name() + "(" + left + ")";
                    if (r != null) right = r.function().name() + "(" + right + ")";
                    if (binary.op().equals("||") && (l != null || r != null)) {
                        if (a.isNumeric()) left = quote(left);
                        if (b.isNumeric()) right = quote(right);
                    }
                }
            }
            if (binary.op().equals("||")) {
                SqlType a = resolver.resolve(binary.left(), null).type(), b = resolver.resolve(binary.right(), null).type();
                if (a.kind() == SqlType.Kind.TEXT && b.kind() != SqlType.Kind.TEXT) right = "cast(" + right + " as text)";
                else if (b.kind() == SqlType.Kind.TEXT && a.kind() != SqlType.Kind.TEXT) left = "cast(" + left + " as text)";
            }
            if (binary.op().equals("@>") || binary.op().equals("<@") || binary.op().equals("&&")) {
                // Array containment and overlap are array functions in the plan tree.
                SqlType a = resolver.resolve(binary.left(), null).type();
                if (a.kind() == SqlType.Kind.ARRAY)
                    return (binary.op().equals("@>") ? "contains" : binary.op().equals("<@") ? "contained_by" : "overlaps") + "(" + left + ", " + right + ")";
            }
            return "(" + left + " " + binary.op() + " " + right + ")";
        }
        if (expression instanceof SqlParser.Unary unary) {
            if (unary.op().equals("+")) return print(unary.value());
            if (unary.op().equals("not") && unary.value() instanceof SqlParser.Exists) return "not exists(<subquery>)";
            if (unary.op().equals("-") && !(resolver.resolve(unary, null).eval() instanceof HostFunctions.Call)) return "(-" + print(unary.value()) + ")";
            return unary.op().startsWith("is ") ? "(" + print(unary.value()) + " " + unary.op() + ")" : "(" + unary.op() + " " + print(unary.value()) + ")";
        }
        if (expression instanceof SqlParser.Subquery) return "scalar(<subquery>)";
        if (expression instanceof SqlParser.Exists) return "exists(<subquery>)";
        if (expression instanceof SqlParser.Quantified quantified) {
            String array = quantified.query() == null ? print(quantified.array()) : "<subquery>";
            try { if (quantified.query() == null && ArrayExpressions.hostArrayCast(quantified, resolver.resolve(quantified.subject(), null), resolver) != null) array = "array_cast(" + array + ")"; } catch (SqlException ignored) { }
            return print(quantified.subject()) + " " + quantified.operator() + " " + quantified.quantifier() + "(" + array + ")";
        }
        if (expression instanceof SqlParser.Between between) {
            String subject = print(between.subject());
            String comparison = "((" + subject + " >= " + print(between.lower()) + ") and (" + subject + " <= " + print(between.upper()) + "))";
            return between.negated() ? "(not " + comparison + ")" : comparison;
        }
        if (expression instanceof SqlParser.Field field) {
            List<SqlType.Field> fields = resolver.resolve(field.base(), null).type().fields();
            for (int i = 0; i < fields.size(); i++) if (fields.get(i).name().equals(field.name())) return print(field.base()) + ".field" + i;
            throw new IllegalStateException("unresolved composite field in EXPLAIN");
        }
        if (expression instanceof SqlParser.Access access) {
            StringBuilder result = new StringBuilder(print(access.base()));
            for (SqlParser.Subscript subscript : access.subscripts()) {
                result.append('[');
                if (subscript.lower() != null) result.append(print(subscript.lower()));
                if (subscript.slice()) { result.append(':'); if (subscript.upper() != null) result.append(print(subscript.upper())); }
                result.append(']');
            }
            return result.toString();
        }
        if (expression instanceof SqlParser.JsonSql json) return json(json);
        if (expression instanceof SqlParser.Call call && JsonPathFunctions.recognized(call.name())) {
            SqlParser.Call normalized = JsonPathFunctions.normalize(call);
            SqlType[] types = {SqlType.JSONB, SqlType.JSONPATH, SqlType.JSONB, SqlType.BOOLEAN};
            java.util.ArrayList<String> args = new java.util.ArrayList<>();
            for (int i = 0; i < types.length; i++) args.add(typed(normalized.args().get(i), types[i]));
            return call.name() + "(" + String.join(", ", args) + ")";
        }
        if (expression instanceof SqlParser.Call call && call.name().equals("coalesce") && !call.star() && call.filter() == null) {
            java.util.List<SqlParser.Expr> kept = new java.util.ArrayList<>();
            for (SqlParser.Expr argument : call.args()) {
                Boolean isNull = constantNull(argument);
                if (isNull == Boolean.TRUE) continue;
                kept.add(argument);
                if (isNull == Boolean.FALSE) break;
            }
            if (kept.isEmpty()) return "NULL";
            if (kept.size() == 1) return print(kept.getFirst());
            return "coalesce(" + unified(kept, call) + ")";
        }
        if (expression instanceof SqlParser.Call call) {
            SqlParser.Call converted = resolver.hostConverted(call);
            if (converted != null) call = converted;
            call = NamedFunctions.normalize(call);
            return (call.name().equals("substring") ? "substr" : call.name().equals("position") ? "strpos" : call.name()) + "(" + (call.distinct() ? "distinct " : "") + (call.star() ? "*" : list(call.args())) + ")";
        }
        if (expression instanceof SqlParser.Extrema extrema) return extrema.kind() + "(" + unified(extrema.args(), extrema) + ")";
        if (expression instanceof SqlParser.ArrayConstructor array && array.query() == null) return "array[" + list(array.values()) + "]";
        if (expression instanceof SqlParser.RowConstructor row) return "row(" + list(row.values()) + ")";
        if (expression instanceof SqlParser.Conditional conditional) {
            // The plan prunes constant arms (planner.md §3.7); EXPLAIN shows the pruned CASE.
            SqlParser.Expr otherwise = conditional.otherwise();
            java.util.List<SqlParser.Expr> conditions = new java.util.ArrayList<>(), results = new java.util.ArrayList<>();
            for (int i = 0; i < conditional.conditions().size(); i++) {
                Boolean decided = conditional.input() == null ? constantCondition(conditional.conditions().get(i)) : null;
                if (decided == Boolean.FALSE) continue;
                if (decided == Boolean.TRUE) { otherwise = conditional.results().get(i); break; }
                conditions.add(conditional.conditions().get(i)); results.add(conditional.results().get(i));
            }
            if (conditions.isEmpty()) return otherwise == null ? "NULL" : print(otherwise);
            StringBuilder text = new StringBuilder("(case");
            for (int i = 0; i < conditions.size(); i++) {
                String condition = print(conditions.get(i));
                if (conditional.input() != null) condition = "(" + print(conditional.input()) + " = " + condition + ")";
                text.append(" when ").append(condition).append(" then ").append(printAs(results.get(i), conditional));
            }
            text.append(" else ").append(otherwise == null ? "NULL" : printAs(otherwise, conditional));
            return text.append(" end)").toString();
        }
        if (expression instanceof SqlParser.In in) {
            if (in.query() != null) return print(in.subject()) + (in.negated() ? " not in (<subquery>)" : " in (<subquery>)");
            String result = null;
            for (SqlParser.Expr member : in.values()) {
                String comparison = "(" + print(in.subject()) + " = " + print(member) + ")";
                result = result == null ? comparison : "(" + result + " or " + comparison + ")";
            }
            return in.negated() ? "(not " + result + ")" : result;
        }
        if (expression instanceof SqlParser.Collate collate) return print(collate.value());
        throw new SqlException("0A000", "EXPLAIN expression metadata is not connected for " + expression.getClass().getSimpleName());
    }
    private static String value(SqlValue value) {
        if (value.isNull()) return "NULL";
        return value.type().isNumeric() || value.type() == SqlType.BOOLEAN ? value.toString() : quote(value.toString());
    }
    private static String slot(int level, int index) { return level == 0 ? "#" + index : "outer(" + level + "," + index + ")"; }
    private String name(SqlParser.Name name) {
        for (boolean whole : new boolean[]{false, true}) {
            int level = 0; ScalarPlan.Resolver scope = resolver;
            for (List<ScalarPlan.Binding> columns = bindings; scope != null; scope = scope.metadataOuter(), level++, columns = scope == null ? List.of() : scope.metadataBindings()) {
                List<String> prefix = name.parts().subList(0, name.parts().size() - 1);
                int found = -1;
                for (int i = 0; i < columns.size(); i++) {
                    ScalarPlan.Binding binding = columns.get(i);
                    boolean qualified = prefix.isEmpty() ? !binding.qualifiedOnly() : prefix.equals(binding.qualifier()) || prefix.size() == 1 && !binding.qualifier().isEmpty() && prefix.getFirst().equals(binding.qualifier().getLast());
                    boolean matches = whole ? name.parts().size() == 1 && binding.scalarFunction() && binding.qualifier().equals(name.parts()) : binding.name().equals(name.parts().getLast()) && qualified;
                    if (matches) { if (found >= 0) throw new SqlException("42702", "ambiguous column in EXPLAIN"); found = i; }
                }
                if (found >= 0) return slot(level, found);
                if (whole && name.parts().size() == 1) {
                    java.util.ArrayList<String> fields = new java.util.ArrayList<>(); boolean nullable = false; int sentinel = -1;
                    for (int i = 0; i < columns.size(); i++) {
                        ScalarPlan.Binding binding = columns.get(i);
                        if (!binding.whole().allowed() || !binding.qualifier().equals(name.parts())) continue;
                        fields.add(slot(level, i)); nullable |= binding.whole().nullable();
                        if (sentinel < 0 && binding.whole().notNull()) sentinel = i;
                    }
                    if (!fields.isEmpty()) {
                        String row = "row(" + String.join(", ", fields) + ")";
                        return nullable && sentinel >= 0 ? "(case when (" + slot(level, sentinel) + " is null) then NULL else " + row + " end)" : row;
                    }
                }
                if (!prefix.isEmpty() && columns.stream().anyMatch(binding -> prefix.equals(binding.qualifier()) || prefix.size() == 1 && !binding.qualifier().isEmpty() && prefix.getFirst().equals(binding.qualifier().getLast()))) break;
            }
        }
        throw new IllegalStateException("unresolved column in EXPLAIN: " + String.join(".", name.parts()));
    }
    private static String dateClock(String input) {
        String word = input.trim().toLowerCase(java.util.Locale.ROOT);
        return "date_clock(" + (word.equals("tomorrow") ? 1 : word.equals("yesterday") ? -1 : 0) + ")";
    }
    private String typed(SqlParser.Expr syntax, SqlType type) {
        if (syntax instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING) {
            if (type == SqlType.DATE && Temporal.clockDate(literal.text())) return dateClock(literal.text());
            SqlValue value = meter.unmetered(() -> resolver.resolve(syntax, type).run(meter));
            return quote(SqlCasts.cast(value, SqlType.TEXT).asText());
        }
        SqlType source = resolver.resolve(syntax, null).type();
        String text = print(syntax);
        return source == SqlType.JSON && type == SqlType.JSONB ? "cast(" + text + " as jsonb)" : text;
    }
    private String json(SqlParser.JsonSql json) {
        SqlType type = resolver.resolve(json, null).type();
        if (json.path() == null) return json.kind() + "(" + print(json.context()) + " returning " + type + ")";
        StringBuilder result = new StringBuilder(json.kind()).append('(').append(typed(json.context(), SqlType.JSONB))
            .append(", ").append(quote(JsonPath.compile(json.path()).toString()));
        for (int i = 0; i < json.passing().size(); i++) {
            SqlParser.JsonPassing passing = json.passing().get(i);
            SqlType source = resolver.resolve(passing.value(), null).type();
            String value = source == SqlType.JSON || passing.format() ? typed(passing.value(), SqlType.JSONB) : print(passing.value());
            result.append(i == 0 ? " passing " : ", ").append(value).append(" as ").append(TextQuotes.identifier(passing.name()));
        }
        if (!json.kind().equals("json_exists")) result.append(" returning ").append(type);
        if (json.kind().equals("json_query")) {
            result.append(json.wrapper().equals("without") ? " without array wrapper" : " with " + json.wrapper() + " array wrapper");
            result.append(json.omitQuotes() ? " omit quotes on scalar string" : " keep quotes on scalar string");
        }
        if (!json.kind().equals("json_exists")) result.append(' ').append(behavior(json.onEmpty(), type, "null")).append(" on empty");
        result.append(' ').append(behavior(json.onError(), type, json.kind().equals("json_exists") ? "false" : "null")).append(" on error)");
        return result.toString();
    }
    private String behavior(SqlParser.JsonBehavior behavior, SqlType output, String fallback) {
        if (behavior == null) return fallback;
        if (!behavior.kind().equals("default")) return (behavior.kind().equals("array") || behavior.kind().equals("object") ? "empty " : "") + behavior.kind().replace('_', ' ');
        SqlParser.Expr value = behavior.value();
        if (value instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING) return "default " + typed(value, output);
        if (value instanceof SqlParser.StoredValue stored && stored.origin() instanceof SqlParser.Cast) return "default " + print(value);
        return "default cast(" + print(value) + " as " + output + ")";
    }

    /** An input of a unifying expression, shown through the registered cast that unifies it (host-types.md §5.2). */
    private String printAs(SqlParser.Expr input, SqlParser.Expr whole) {
        String text = print(input);
        try {
            SqlType type = resolver.resolve(input, null).type(), result = resolver.resolve(whole, null).type();
            if (type.kind() == SqlType.Kind.HOST && !HostCasts.base(type).equals(HostCasts.base(result))) {
                HostRegistry.Cast cast = HostCasts.find(HostCasts.registry(resolver), type, result, HostRegistry.CastContext.IMPLICIT);
                if (cast != null) return cast.function().name() + "(" + text + ")";
            }
        } catch (SqlException ignored) { }
        return text;
    }
    private String unified(java.util.List<SqlParser.Expr> inputs, SqlParser.Expr whole) {
        java.util.List<String> parts = new java.util.ArrayList<>();
        for (SqlParser.Expr input : inputs) parts.add(printAs(input, whole));
        return String.join(", ", parts);
    }

}
