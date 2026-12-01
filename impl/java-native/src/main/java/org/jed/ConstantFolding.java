package org.jed;

import java.util.ArrayList;
import java.util.List;
import java.util.Set;

/**
 * Plan-time constant folding (planner.md §3.7). A closed subtree, an admitted node whose every
 * operand is a constant of the fold domain, is evaluated once with a fresh meter and replaced by
 * the constant it produces. AND and OR then drop a constant operand that cannot change the value.
 * A failing evaluation leaves its subtree as written, so no new error is introduced.
 *
 * The replacement keeps the closed expression it came from ({@link SqlParser.StoredValue#origin}),
 * so a consumer that resolves the constant under a literal-adaptation context re-folds the
 * expression in that context, as the typed fold of the other cores does.
 */
final class ConstantFolding {
    static final long LIMIT = 10000;
    private static final Set<String> BINARY = Set.of("+", "-", "*", "/", "%", "=", "<>", "!=", "<", ">", "<=", ">=", "and", "or",
        "is distinct from", "is not distinct from");
    private static final Set<String> UNARY = Set.of("-", "not", "is null", "is not null");

    private final QueryEnvironment environment;

    private ConstantFolding(QueryEnvironment environment) { this.environment = environment; }

    static SqlParser.Expr fold(SqlParser.Expr expression, QueryEnvironment environment) {
        if (expression == null || environment == null || environment.meter() == null) return expression;
        return new ConstantFolding(environment).node(expression);
    }

    /** The SELECT clauses §3.7 folds: the select list, WHERE, each join ON and HAVING. */
    static SqlParser.Select select(SqlParser.Select select, QueryEnvironment environment) {
        if (environment == null || environment.meter() == null) return select;
        ConstantFolding folding = new ConstantFolding(environment);
        boolean grouped = !select.group().isEmpty() || select.having() != null || AggregatePlan.needed(select);
        List<SqlParser.Item> items = new ArrayList<>(select.items().size());
        java.util.Map<SqlParser.Expr, SqlParser.Expr> folded = new java.util.HashMap<>();
        boolean changed = false;
        for (SqlParser.Item item : select.items()) {
            SqlParser.Expr expression = folding.node(item.expression());
            if (expression != item.expression()) { changed = true; folded.putIfAbsent(item.expression(), expression); }
            items.add(expression == item.expression() ? item : new SqlParser.Item(expression, item.alias() != null ? item.alias() : ScalarPlan.outputName(item.expression())));
        }
        SqlParser.Expr where = folding.node(select.where()), having = folding.node(select.having());
        List<SqlParser.From> from = new ArrayList<>(select.from().size());
        for (SqlParser.From source : select.from()) { SqlParser.From next = folding.from(source); changed |= next != source; from.add(next); }
        changed |= where != select.where() || having != select.having();
        // A key that matched a select-list item still matches its folded form; a grouped query's
        // keys fold with its items, so grouped-expression matching is unchanged.
        List<SqlParser.Order> order = new ArrayList<>();
        for (SqlParser.Order key : select.order()) {
            SqlParser.Expr expression = grouped ? folding.node(key.expression()) : folded.getOrDefault(key.expression(), key.expression());
            changed |= expression != key.expression();
            order.add(expression == key.expression() ? key : new SqlParser.Order(expression, key.descending(), key.nullsFirst()));
        }
        List<SqlParser.Expr> group = new ArrayList<>();
        for (SqlParser.Expr key : select.group()) { SqlParser.Expr expression = folding.node(key); changed |= expression != key; group.add(expression); }
        List<SqlParser.Expr> distinctOn = new ArrayList<>();
        for (SqlParser.Expr key : select.distinctOn()) {
            SqlParser.Expr expression = grouped ? folding.node(key) : folded.getOrDefault(key, key);
            changed |= expression != key; distinctOn.add(expression);
        }
        if (!changed) return select;
        return new SqlParser.Select(items, where, order, select.limit(), select.offset(), select.distinct(), from, group, having, distinctOn, select.windows());
    }

    /** A mutation's WHERE (after view expansion, so a view filter folds too) and ON CONFLICT ... WHERE. */
    static SqlParser.Statement mutation(SqlParser.Statement statement, QueryEnvironment environment) {
        if (environment == null || environment.meter() == null) return statement;
        ConstantFolding folding = new ConstantFolding(environment);
        if (statement instanceof SqlParser.Update update) {
            SqlParser.Expr where = folding.node(update.where());
            List<SqlParser.From> from = new ArrayList<>(); boolean changed = where != update.where();
            for (SqlParser.From source : update.from()) { SqlParser.From next = folding.from(source); changed |= next != source; from.add(next); }
            return !changed ? update : new SqlParser.Update(update.table(), update.alias(), update.assignments(), from, where, update.returning(), update.oldAlias(), update.newAlias());
        }
        if (statement instanceof SqlParser.Delete delete) {
            SqlParser.Expr where = folding.node(delete.where());
            List<SqlParser.From> using = new ArrayList<>(); boolean changed = where != delete.where();
            for (SqlParser.From source : delete.using()) { SqlParser.From next = folding.from(source); changed |= next != source; using.add(next); }
            return !changed ? delete : new SqlParser.Delete(delete.table(), delete.alias(), using, where, delete.returning(), delete.oldAlias(), delete.newAlias());
        }
        if (statement instanceof SqlParser.Insert insert && insert.conflict() != null && insert.conflict().where() != null) {
            SqlParser.Conflict conflict = insert.conflict(); SqlParser.Expr where = folding.node(conflict.where());
            if (where == conflict.where()) return insert;
            return new SqlParser.Insert(insert.table(), insert.columns(), insert.values(), insert.query(), insert.defaultValues(), insert.returning(), insert.oldAlias(), insert.newAlias(), insert.overriding(), insert.alias(),
                new SqlParser.Conflict(conflict.columns(), conflict.constraint(), conflict.predicate(), conflict.nothing(), conflict.assignments(), where));
        }
        return statement;
    }

    private SqlParser.From from(SqlParser.From source) {
        if (source instanceof SqlParser.Join join) {
            SqlParser.From left = from(join.left()), right = from(join.right());
            SqlParser.Expr on = node(join.on());
            if (left == join.left() && right == join.right() && on == join.on()) return join;
            return new SqlParser.Join(left, right, join.kind(), on, join.using(), join.natural());
        }
        return source;
    }

    SqlParser.Expr node(SqlParser.Expr expression) {
        if (expression == null) return null;
        SqlParser.Expr rebuilt = children(expression);
        if (admitted(rebuilt) && operandsConstant(rebuilt)) {
            SqlParser.Expr value = evaluate(rebuilt);
            if (value != null) return value;
        }
        return connective(rebuilt);
    }

    private SqlParser.Expr children(SqlParser.Expr expression) {
        switch (expression) {
            case SqlParser.Unary unary -> { SqlParser.Expr value = node(unary.value()); return value == unary.value() ? unary : new SqlParser.Unary(unary.op(), value); }
            case SqlParser.Binary binary -> {
                SqlParser.Expr left = node(binary.left()), right = node(binary.right());
                return left == binary.left() && right == binary.right() ? binary : new SqlParser.Binary(binary.op(), left, right);
            }
            case SqlParser.Cast cast -> {
                SqlParser.Expr value = node(cast.value());
                if (value instanceof SqlParser.RowConstructor row) value = explicitFields(row, cast.target());
                return value == cast.value() ? cast : new SqlParser.Cast(value, cast.target());
            }
            case SqlParser.Collate collate -> { SqlParser.Expr value = node(collate.value()); return value == collate.value() ? collate : new SqlParser.Collate(value, collate.name()); }
            case SqlParser.Between between -> {
                SqlParser.Expr subject = node(between.subject()), lower = node(between.lower()), upper = node(between.upper());
                return subject == between.subject() && lower == between.lower() && upper == between.upper() ? between : new SqlParser.Between(subject, lower, upper, between.negated());
            }
            case SqlParser.Conditional conditional -> {
                SqlParser.Expr input = node(conditional.input()), otherwise = node(conditional.otherwise());
                List<SqlParser.Expr> conditions = list(conditional.conditions()), results = list(conditional.results());
                return input == conditional.input() && otherwise == conditional.otherwise() && conditions == conditional.conditions() && results == conditional.results()
                    ? conditional : new SqlParser.Conditional(input, conditions, results, otherwise);
            }
            case SqlParser.Extrema extrema -> { List<SqlParser.Expr> args = list(extrema.args()); return args == extrema.args() ? extrema : new SqlParser.Extrema(extrema.kind(), args); }
            case SqlParser.ArrayConstructor array -> {
                if (array.query() != null) return array;
                List<SqlParser.Expr> values = list(array.values()); return values == array.values() ? array : new SqlParser.ArrayConstructor(values, null);
            }
            case SqlParser.RowConstructor row -> { List<SqlParser.Expr> values = list(row.values()); return values == row.values() ? row : new SqlParser.RowConstructor(values); }
            case SqlParser.Call call -> {
                List<SqlParser.Expr> args = list(call.args());
                return args == call.args() ? call : new SqlParser.Call(call.name(), args, call.distinct(), call.star(), call.order(), call.filter(), call.withinGroup());
            }
            case SqlParser.NamedArgument named -> { SqlParser.Expr value = node(named.value()); return value == named.value() ? named : new SqlParser.NamedArgument(named.name(), value); }
            case SqlParser.In in -> {
                SqlParser.Expr subject = node(in.subject());
                List<SqlParser.Expr> values = in.query() == null ? list(in.values()) : in.values();
                return subject == in.subject() && values == in.values() ? in : new SqlParser.In(subject, values, in.query(), in.negated());
            }
            case SqlParser.Quantified quantified -> {
                SqlParser.Expr subject = node(quantified.subject()), array = quantified.query() == null ? node(quantified.array()) : quantified.array();
                return subject == quantified.subject() && array == quantified.array() ? quantified : new SqlParser.Quantified(quantified.operator(), subject, quantified.quantifier(), array, quantified.query());
            }
            case SqlParser.Access access -> {
                SqlParser.Expr base = node(access.base()); boolean changed = base != access.base();
                List<SqlParser.Subscript> subscripts = new ArrayList<>();
                for (SqlParser.Subscript subscript : access.subscripts()) {
                    SqlParser.Expr lower = node(subscript.lower()), upper = node(subscript.upper());
                    changed |= lower != subscript.lower() || upper != subscript.upper();
                    subscripts.add(lower == subscript.lower() && upper == subscript.upper() ? subscript : new SqlParser.Subscript(lower, upper, subscript.slice()));
                }
                return changed ? new SqlParser.Access(base, subscripts) : access;
            }
            case SqlParser.JsonSql json -> {
                SqlParser.JsonSql mapped = json.map(child -> child == null ? null : node(child));
                SqlParser.JsonBehavior empty = behavior(mapped.onEmpty(), json.onEmpty(), json.returning()), error = behavior(mapped.onError(), json.onError(), json.returning());
                if (mapped.equals(json) && empty == json.onEmpty() && error == json.onError()) return json;
                return new SqlParser.JsonSql(mapped.kind(), mapped.context(), mapped.path(), mapped.passing(), mapped.returning(), mapped.wrapper(), mapped.omitQuotes(), empty, error, mapped.unique(), mapped.contextFormat());
            }
            case SqlParser.Field field -> { SqlParser.Expr base = node(field.base()); return base == field.base() ? field : new SqlParser.Field(base, field.name()); }
            default -> { return expression; }
        }
    }

    /** A DEFAULT behavior coerces to RETURNING; a constant default folds through that coercion. */
    private SqlParser.JsonBehavior behavior(SqlParser.JsonBehavior folded, SqlParser.JsonBehavior original, SqlParser.TypeName returning) {
        if (original == null || original.value() == null || !original.kind().equals("default") || returning == null) return original;
        if (original.value() instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING) return original;
        try { JsonSqlFunctions.validate(original.value()); } catch (RuntimeException invalid) { return original; }
        SqlParser.Expr value = folded.value();
        if (constant(value)) {
            SqlParser.Expr coerced = evaluate(new SqlParser.Cast(value, returning));
            if (coerced != null) return new SqlParser.JsonBehavior("default", coerced);
        }
        return value == original.value() ? original : new SqlParser.JsonBehavior("default", value);
    }

    /** ROW(...)::type casts each field to its type explicitly; a constant field's cast folds. */
    private SqlParser.Expr explicitFields(SqlParser.RowConstructor row, SqlParser.TypeName target) {
        SqlType type;
        try { type = environment.resolver().type(target); } catch (RuntimeException unresolved) { return row; }
        if (!type.isComposite() || type.fields().size() != row.values().size()) return row;
        List<SqlParser.Expr> values = new ArrayList<>(row.values()); boolean changed = false;
        for (int i = 0; i < values.size(); i++) {
            SqlType wanted = type.fields().get(i).type(); SqlParser.Expr item = values.get(i);
            if (wanted.kind() == SqlType.Kind.ARRAY || wanted.kind() == SqlType.Kind.RANGE || wanted.isComposite() || !constant(item)) continue;
            if (item instanceof SqlParser.Literal literal && (literal.kind() == Lexer.Kind.STRING || literal.kind() == Lexer.Kind.WORD && literal.text().equals("null"))) continue;
            try {
                CostMeter base = environment.meter();
                ScalarPlan.Expression resolved = base.unmetered(() -> environment.resolver().resolve(item, wanted));
                CostMeter meter = CostMeter.folding(base, LIMIT);
                SqlValue value = resolved.run(meter);
                SqlValue cast = value.isNull() ? SqlValue.nullValue(wanted) : SqlCasts.cast(value, wanted, meter);
                if (meter.ceilingReached() || !domain(cast)) continue;
                values.set(i, new SqlParser.StoredValue(cast, item)); changed = true;
            } catch (RuntimeException | StackOverflowError failure) { }
        }
        return changed ? new SqlParser.RowConstructor(values) : row;
    }

    private List<SqlParser.Expr> list(List<SqlParser.Expr> values) {
        List<SqlParser.Expr> result = null;
        for (int i = 0; i < values.size(); i++) {
            SqlParser.Expr value = values.get(i), next = node(value);
            if (next != value && result == null) result = new ArrayList<>(values.subList(0, i));
            if (result != null) result.add(next);
        }
        return result == null ? values : result;
    }

    private static boolean admitted(SqlParser.Expr expression) {
        return switch (expression) {
            case SqlParser.Unary unary -> UNARY.contains(unary.op());
            case SqlParser.Binary binary -> BINARY.contains(binary.op());
            case SqlParser.Cast ignored -> true;
            case SqlParser.Between ignored -> true;
            case SqlParser.Conditional ignored -> true;
            case SqlParser.Extrema extrema -> !extrema.kind().equals("nullif");
            case SqlParser.ArrayConstructor array -> array.query() == null;
            case SqlParser.Call call -> coalesce(call);
            default -> false;
        };
    }
    private static boolean coalesce(SqlParser.Call call) {
        return call.name().equals("coalesce") && !call.distinct() && !call.star() && call.order().isEmpty() && call.filter() == null && !call.withinGroup();
    }

    private static boolean operandsConstant(SqlParser.Expr expression) {
        return switch (expression) {
            case SqlParser.Unary unary -> constant(unary.value());
            case SqlParser.Binary binary -> constant(binary.left()) && constant(binary.right());
            case SqlParser.Cast cast -> constant(cast.value());
            case SqlParser.Between between -> constant(between.subject()) && constant(between.lower()) && constant(between.upper());
            case SqlParser.Conditional conditional -> (conditional.input() == null || constant(conditional.input()))
                && (conditional.otherwise() == null || constant(conditional.otherwise()))
                && conditional.conditions().stream().allMatch(ConstantFolding::constant) && conditional.results().stream().allMatch(ConstantFolding::constant);
            case SqlParser.Extrema extrema -> extrema.args().stream().allMatch(ConstantFolding::constant);
            case SqlParser.ArrayConstructor array -> array.values().stream().allMatch(ConstantFolding::constant);
            case SqlParser.Call call -> call.args().stream().allMatch(ConstantFolding::constant);
            default -> false;
        };
    }

    private static boolean nullConstant(SqlParser.Expr expression) {
        if (expression instanceof SqlParser.Collate collate) return nullConstant(collate.value());
        return expression instanceof SqlParser.StoredValue stored && stored.value().isNull()
            || expression instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD && literal.text().equals("null");
    }

    /** A literal, or a constant already folded into the domain; COLLATE is a property of its operand. */
    private static boolean constant(SqlParser.Expr expression) {
        if (expression instanceof SqlParser.Collate collate) return constant(collate.value());
        if (expression instanceof SqlParser.StoredValue stored) return domain(stored.value());
        return expression instanceof SqlParser.Literal literal && switch (literal.kind()) {
            case INTEGER, DECIMAL, STRING -> true;
            case WORD -> List.of("true", "false", "null").contains(literal.text());
            default -> false;
        };
    }

    private SqlParser.Expr evaluate(SqlParser.Expr expression) {
        CostMeter base = environment.meter();
        try {
            // A cast to a type outside the fold domain (a datetime literal may read the clock) never resolves here.
            // A cast of NULL folds to NULL whatever its target (a NULL value is in the domain).
            boolean nullCast = expression instanceof SqlParser.Cast cast0 && nullConstant(cast0.value());
            if (expression instanceof SqlParser.Cast cast && !nullCast) {
                SqlType target = environment.resolver().type(cast.target());
                if (!(target.kind() == SqlType.Kind.ARRAY ? scalar(target.element()) : scalar(target))) return null;
            }
            ScalarPlan.Expression resolved = base.unmetered(() -> environment.resolver().resolve(expression, null));
            // Array casts never fold: to an array type, or from one.
            if (expression instanceof SqlParser.Cast cast && (resolved.type().kind() == SqlType.Kind.ARRAY
                || cast.value() instanceof SqlParser.StoredValue operand && operand.value().type().kind() == SqlType.Kind.ARRAY)) return null;
            if (!resolved.collation().equals(CollationDerivation.NONE)) return null;
            if (!nullCast && !(resolved.type().kind() == SqlType.Kind.ARRAY ? scalar(resolved.type().element()) : scalar(resolved.type()))) return null;
            CostMeter meter = CostMeter.folding(base, LIMIT);
            SqlValue value = resolved.run(meter);
            if (meter.ceilingReached() || !domain(value)) return null;
            return new SqlParser.StoredValue(value, expression);
        } catch (RuntimeException | StackOverflowError failure) {
            return null;
        }
    }

    /** Re-fold a folded constant's closed expression under a resolver's literal-adaptation context. */
    static ScalarPlan.Expression refold(SqlParser.StoredValue stored, SqlType context, ScalarPlan.Resolver resolver, CostMeter base) {
        ScalarPlan.Expression resolved = resolver.resolve(stored.origin(), context);
        if (base == null) return resolved;
        try {
            CostMeter meter = CostMeter.folding(base, LIMIT);
            SqlValue value = resolved.run(meter);
            if (!meter.ceilingReached() && domain(value) && resolved.collation().equals(CollationDerivation.NONE)) return ScalarPlan.constant(value);
        } catch (RuntimeException | StackOverflowError failure) { }
        return resolved;
    }

    /** A constant whose value is in the fold domain (its eval reads no meter). */
    static boolean foldable(ScalarPlan.Expression expression) {
        try { return domain(expression.run(null)); } catch (RuntimeException failure) { return false; }
    }
    /** The implicit coercion of a folded constant, folded: the cast node §3.7 would fold. */
    static ScalarPlan.Expression coerced(ScalarPlan.Expression source, SqlType target) {
        try {
            SqlValue value = source.run(null);
            SqlValue result = value.isNull() ? SqlValue.nullValue(target) : SqlCasts.cast(value, target);
            return new ScalarPlan.Expression(target, ignored -> result, true, source.collation(), true);
        } catch (RuntimeException failure) {
            return new ScalarPlan.Expression(target, meter -> { meter.operation(); return SqlCasts.cast(source.run(meter), target); }, source.constant());
        }
    }

    /** NULL, the integers, decimal, f32/f64, boolean, text, bytea, uuid, and one-level arrays of those. */
    static boolean domain(SqlValue value) {
        if (value.isNull()) return true;
        SqlType type = value.type();
        if (type.kind() == SqlType.Kind.ARRAY) {
            if (!scalar(type.element())) return false;
            if (value.isNull()) return true;
            for (SqlValue element : value.asArray().elements()) if (element.type().kind() == SqlType.Kind.ARRAY || !scalar(element.type())) return false;
            return true;
        }
        return scalar(type);
    }
    private static boolean scalar(SqlType type) {
        return switch (type.kind()) {
            case I16, I32, I64, DECIMAL, F32, F64, BOOLEAN, TEXT, BYTEA, UUID, UNKNOWN -> true;
            default -> false;
        };
    }

    /** §3.7's connective table: a deciding left constant decides; an identity constant drops out. */
    private static SqlParser.Expr connective(SqlParser.Expr expression) {
        if (!(expression instanceof SqlParser.Binary binary) || !binary.op().equals("and") && !binary.op().equals("or")) return expression;
        boolean decides = binary.op().equals("or");
        Boolean left = bool(binary.left()), right = bool(binary.right());
        if (left != null) return left == decides ? new SqlParser.StoredValue(SqlValue.ofBoolean(decides)) : binary.right();
        if (right != null && right != decides) return binary.left();
        return expression;
    }
    private static Boolean bool(SqlParser.Expr expression) {
        SqlValue value = null;
        if (expression instanceof SqlParser.StoredValue stored) value = stored.value();
        else if (expression instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD && (literal.text().equals("true") || literal.text().equals("false")))
            return literal.text().equals("true");
        return value != null && !value.isNull() && value.type() == SqlType.BOOLEAN ? value.asBoolean() : null;
    }
}

