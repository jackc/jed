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
    private static final Set<String> LIKE = Set.of("like", "not like", "ilike", "not ilike");
    /** The output-size bound on a folded function call (planner.md §3.7), in payload bytes. */
    static final long MAX_CALL_BYTES = 1024;
    // Volatility governs folding. An immutable call that raises stays in the executable tree.
    private static boolean immutable(SqlParser.Call call) {
        String name = call.name();
        if (name.startsWith("regexp_") || name.equals("similar_to_escape") || name.equals("timezone") || name.equals("extract")) return false;
        if (Set.of("width_bucket", "date_trunc", "gcd", "lcm", "div", "num_nulls", "num_nonnulls").contains(name)) return true;
        for (FunctionCatalog.Fact fact : FunctionCatalog.FACTS) {
            if (fact.name().equals(name) && fact.volatility().equals("immutable")
                    && fact.families().stream().noneMatch(type -> type.equals("jsonpath"))
                    && call.args().size() <= fact.arity() && call.args().size() >= fact.arity() - fact.defaults().size()) return true;
        }
        return false;
    }

    private final QueryEnvironment environment;

    private ConstantFolding(QueryEnvironment environment) { this.environment = environment; }

    static SqlParser.Expr fold(SqlParser.Expr expression, QueryEnvironment environment) {
        if (expression == null || environment == null || environment.meter() == null) return expression;
        return new ConstantFolding(environment).node(expression);
    }

    /** A persisted expression (DEFAULT, CHECK) folded as a statement resolves it; the stored text is untouched. */
    static SqlParser.Expr stored(SqlParser.Expr expression, QueryEnvironment environment) {
        if (expression == null || environment == null || environment.meter() == null) return expression;
        SqlParser.Expr inner = DefaultExpression.unwrap(expression);
        SqlParser.Expr folded = new ConstantFolding(environment).node(inner);
        return folded == inner ? expression : folded;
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
            SqlParser.Expr expression = folded.containsKey(key.expression()) ? folded.get(key.expression()) : folding.node(key.expression());
            changed |= expression != key.expression();
            order.add(expression == key.expression() ? key : new SqlParser.Order(expression, key.descending(), key.nullsFirst()));
        }
        List<SqlParser.Expr> group = new ArrayList<>();
        for (SqlParser.Expr key : select.group()) { SqlParser.Expr expression = folding.node(key); changed |= expression != key; group.add(expression); }
        List<SqlParser.Expr> distinctOn = new ArrayList<>();
        for (SqlParser.Expr key : select.distinctOn()) {
            SqlParser.Expr expression = folded.containsKey(key) ? folded.get(key) : folding.node(key);
            changed |= expression != key; distinctOn.add(expression);
        }
        List<SqlParser.NamedWindow> windows = new ArrayList<>();
        for (SqlParser.NamedWindow window : select.windows()) {
            SqlParser.WindowSpec spec = folding.spec(window.spec()); changed |= spec != window.spec();
            windows.add(spec == window.spec() ? window : new SqlParser.NamedWindow(window.name(), spec));
        }
        if (!changed) return select;
        return new SqlParser.Select(items, where, order, select.limit(), select.offset(), select.distinct(), from, group, having, distinctOn, windows);
    }

    /**
     * A mutation's WHERE (after view expansion, so a view filter folds too), ON CONFLICT ... WHERE, and
     * every per-row clause: assignments, INSERT ... VALUES slots, and RETURNING items (planner.md §3.7).
     */
    static SqlParser.Statement mutation(SqlParser.Statement statement, QueryEnvironment environment) {
        if (environment == null || environment.meter() == null) return statement;
        ConstantFolding folding = new ConstantFolding(environment);
        if (statement instanceof SqlParser.Update update) {
            SqlParser.Expr where = folding.node(update.where());
            List<SqlParser.From> from = new ArrayList<>(); boolean changed = where != update.where();
            for (SqlParser.From source : update.from()) { SqlParser.From next = folding.from(source); changed |= next != source; from.add(next); }
            List<SqlParser.Assignment> assignments = folding.assignments(update.assignments());
            List<SqlParser.Item> returning = folding.items(update.returning());
            changed |= assignments != update.assignments() || returning != update.returning();
            return !changed ? update : new SqlParser.Update(update.table(), update.alias(), assignments, from, where, returning, update.oldAlias(), update.newAlias());
        }
        if (statement instanceof SqlParser.Delete delete) {
            SqlParser.Expr where = folding.node(delete.where());
            List<SqlParser.From> using = new ArrayList<>(); boolean changed = where != delete.where();
            for (SqlParser.From source : delete.using()) { SqlParser.From next = folding.from(source); changed |= next != source; using.add(next); }
            List<SqlParser.Item> returning = folding.items(delete.returning()); changed |= returning != delete.returning();
            return !changed ? delete : new SqlParser.Delete(delete.table(), delete.alias(), using, where, returning, delete.oldAlias(), delete.newAlias());
        }
        if (statement instanceof SqlParser.Insert insert) {
            List<List<SqlParser.Expr>> values = new ArrayList<>(insert.values().size()); boolean changed = false;
            for (List<SqlParser.Expr> row : insert.values()) { List<SqlParser.Expr> next = folding.list(row); changed |= next != row; values.add(next); }
            List<SqlParser.Item> returning = folding.items(insert.returning()); changed |= returning != insert.returning();
            SqlParser.Conflict conflict = insert.conflict();
            if (conflict != null) {
                SqlParser.Expr where = folding.node(conflict.where());
                List<SqlParser.Assignment> assignments = folding.assignments(conflict.assignments());
                if (where != conflict.where() || assignments != conflict.assignments()) {
                    conflict = new SqlParser.Conflict(conflict.columns(), conflict.constraint(), conflict.predicate(), conflict.nothing(), assignments, where);
                    changed = true;
                }
            }
            if (!changed) return insert;
            return new SqlParser.Insert(insert.table(), insert.columns(), changed ? values : insert.values(), insert.query(), insert.defaultValues(), returning, insert.oldAlias(), insert.newAlias(), insert.overriding(), insert.alias(), conflict);
        }
        if (statement instanceof SqlParser.Merge merge) {
            boolean changed = false; List<SqlParser.MergeWhen> clauses = new ArrayList<>();
            for (SqlParser.MergeWhen clause : merge.clauses()) {
                List<SqlParser.Assignment> assignments = folding.assignments(clause.assignments());
                List<SqlParser.Expr> values = folding.list(clause.values());
                if (assignments == clause.assignments() && values == clause.values()) { clauses.add(clause); continue; }
                changed = true;
                clauses.add(new SqlParser.MergeWhen(clause.kind(), clause.condition(), clause.action(), assignments, clause.columns(), values, clause.defaultValues(), clause.overriding()));
            }
            List<SqlParser.Item> returning = folding.items(merge.returning()); changed |= returning != merge.returning();
            return !changed ? merge : new SqlParser.Merge(merge.table(), merge.alias(), merge.source(), merge.on(), clauses, returning, merge.oldAlias(), merge.newAlias(), merge.targetWhere());
        }
        return statement;
    }

    private List<SqlParser.Assignment> assignments(List<SqlParser.Assignment> assignments) {
        List<SqlParser.Assignment> result = new ArrayList<>(assignments.size()); boolean changed = false;
        for (SqlParser.Assignment assignment : assignments) {
            SqlParser.Expr expression = node(assignment.expression()); changed |= expression != assignment.expression();
            result.add(expression == assignment.expression() ? assignment : new SqlParser.Assignment(assignment.column(), expression));
        }
        return changed ? result : assignments;
    }
    /** RETURNING items fold; a folded item keeps the output name it had as written. */
    private List<SqlParser.Item> items(List<SqlParser.Item> items) {
        List<SqlParser.Item> result = new ArrayList<>(items.size()); boolean changed = false;
        for (SqlParser.Item item : items) {
            SqlParser.Expr expression = node(item.expression()); changed |= expression != item.expression();
            result.add(expression == item.expression() ? item : new SqlParser.Item(expression, item.alias() != null ? item.alias() : ScalarPlan.outputName(item.expression())));
        }
        return changed ? result : items;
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
        // An IN list folds as its left-deep OR chain of `x = v` does (cost.md §7f): only when an
        // element comparison is closed; otherwise the flat node stays.
        if (rebuilt instanceof SqlParser.In in && in.query() == null && !in.values().isEmpty() && !(in.subject() instanceof SqlParser.RowConstructor)
            && constant(in.subject()) && in.values().stream().anyMatch(ConstantFolding::constant)) {
            SqlParser.Expr chain = null;
            for (SqlParser.Expr value : in.values()) {
                SqlParser.Expr equal = new SqlParser.Binary("=", in.subject(), value);
                chain = chain == null ? node(equal) : fold(new SqlParser.Binary("or", chain, node(equal)));
            }
            return in.negated() ? fold(new SqlParser.Unary("not", chain)) : chain;
        }
        return fold(rebuilt);
    }

    /** One node whose operands are already folded. */
    private SqlParser.Expr fold(SqlParser.Expr rebuilt) {
        if (admitted(rebuilt) && (operandsConstant(rebuilt) || instantPair(rebuilt))) {
            SqlParser.Expr value = evaluate(rebuilt);
            if (value != null) return value;
        }
        return prune(connective(rebuilt));
    }

    /**
     * CASE / COALESCE arm pruning (planner.md §3.7) where it cannot change the node's type: every
     * dropped result has a type known without the row scope that a kept result shares (or is an untyped
     * NULL), and none is decimal. The resolver prunes the remaining cases with their types in hand.
     */
    private SqlParser.Expr prune(SqlParser.Expr expression) {
        if (expression instanceof SqlParser.Conditional conditional) {
            List<SqlParser.Expr> conditions = new ArrayList<>(), results = new ArrayList<>(), dropped = new ArrayList<>();
            SqlParser.Expr otherwise = conditional.otherwise(); boolean ended = false;
            for (int i = 0; i < conditional.conditions().size(); i++) {
                SqlParser.Expr condition = conditional.conditions().get(i), result = conditional.results().get(i);
                if (ended) { dropped.add(result); continue; }
                Boolean decided = decided(conditional.input(), condition);
                if (decided == Boolean.FALSE) { dropped.add(result); continue; }
                if (decided == Boolean.TRUE) { if (otherwise != null) dropped.add(otherwise); otherwise = result; ended = true; continue; }
                conditions.add(condition); results.add(result);
            }
            if (dropped.isEmpty() && !ended) return expression;
            List<SqlParser.Expr> kept = new ArrayList<>(results); kept.add(otherwise == null ? new SqlParser.Literal(Lexer.Kind.WORD, "null") : otherwise);
            if (!typeSafe(kept, dropped)) return expression;
            if (conditions.isEmpty()) return otherwise == null ? new SqlParser.Literal(Lexer.Kind.WORD, "null") : otherwise;
            return new SqlParser.Conditional(conditional.input(), conditions, results, otherwise);
        }
        if (expression instanceof SqlParser.Call call && coalesce(call) && !call.args().isEmpty()) {
            List<SqlParser.Expr> kept = new ArrayList<>(), dropped = new ArrayList<>(); boolean ended = false;
            for (SqlParser.Expr argument : call.args()) {
                if (ended) { dropped.add(argument); continue; }
                if (constant(argument) && nullConstant(argument)) { dropped.add(argument); continue; }
                kept.add(argument);
                if (constant(argument)) ended = true;
            }
            if (dropped.isEmpty()) return expression;
            if (!typeSafe(kept.isEmpty() ? List.of(new SqlParser.Literal(Lexer.Kind.WORD, "null")) : kept, dropped)) return expression;
            if (kept.isEmpty()) return new SqlParser.Literal(Lexer.Kind.WORD, "null");
            if (kept.size() == 1) return kept.getFirst();
            return new SqlParser.Call(call.name(), kept, call.distinct(), call.star(), call.order(), call.filter(), call.withinGroup());
        }
        return expression;
    }
    /** TRUE / FALSE when an arm's condition is constant (a NULL one counts as FALSE); null otherwise. */
    private Boolean decided(SqlParser.Expr input, SqlParser.Expr condition) {
        SqlParser.Expr test = condition;
        if (input != null) {
            if (!constant(input) || !constant(condition)) return null;
            if (nullConstant(input) || nullConstant(condition)) return Boolean.FALSE;
            test = evaluate(new SqlParser.Binary("=", input, condition));
            if (test == null) return null;
        }
        if (nullConstant(test)) return constant(test) ? Boolean.FALSE : null;
        Boolean value = bool(test);
        return value;
    }
    private boolean typeSafe(List<SqlParser.Expr> kept, List<SqlParser.Expr> dropped) {
        List<SqlType> keptTypes = new ArrayList<>();
        for (SqlParser.Expr result : kept) {
            if (untypedNull(result)) continue;
            SqlType type = staticType(result);
            if (type != null && type.kind() == SqlType.Kind.DECIMAL) return false;
            if (type != null) keptTypes.add(type);
        }
        // A kept result whose type needs the row scope is fine when every dropped one matches a known kept type.
        for (SqlParser.Expr result : dropped) {
            if (untypedNull(result)) continue;
            SqlType type = staticType(result);
            if (type == null || type.kind() == SqlType.Kind.DECIMAL || !keptTypes.contains(type)) return false;
        }
        if (kept.size() == 1 && !untypedNull(kept.getFirst()) && staticType(kept.getFirst()) == null) {
            // A bare operand becomes the node: every dropped result must be an untyped NULL.
            for (SqlParser.Expr result : dropped) if (!untypedNull(result)) return false;
        }
        return true;
    }
    private static boolean untypedNull(SqlParser.Expr expression) {
        return expression instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD && literal.text().equals("null");
    }
    /** The type of an expression when it is known without the row scope: a boolean form, or a closed tree. */
    private SqlType staticType(SqlParser.Expr expression) {
        switch (expression) {
            case SqlParser.Binary binary when BOOLEAN_BINARY.contains(binary.op()) || LIKE.contains(binary.op()) -> { return SqlType.BOOLEAN; }
            case SqlParser.Unary unary when !unary.op().equals("-") && !unary.op().equals("+") -> { return SqlType.BOOLEAN; }
            case SqlParser.In ignored -> { return SqlType.BOOLEAN; }
            case SqlParser.Between ignored -> { return SqlType.BOOLEAN; }
            case SqlParser.Exists ignored -> { return SqlType.BOOLEAN; }
            case SqlParser.Quantified ignored -> { return SqlType.BOOLEAN; }
            case SqlParser.StoredValue stored -> { return stored.value().isNull() && stored.value().type().kind() == SqlType.Kind.UNKNOWN ? null : stored.value().type(); }
            case SqlParser.Literal literal -> {
                if (literal.kind() == Lexer.Kind.STRING) return null;
                if (literal.kind() == Lexer.Kind.WORD) return literal.text().equals("true") || literal.text().equals("false") ? SqlType.BOOLEAN : null;
            }
            default -> { }
        }
        if (!closed(expression)) return null;
        try { return environment.meter().unmetered(() -> environment.resolver().resolve(expression, null)).type(); }
        catch (RuntimeException | StackOverflowError failure) { return null; }
    }
    private static final Set<String> BOOLEAN_BINARY = Set.of("=", "<>", "!=", "<", ">", "<=", ">=", "and", "or", "is distinct from", "is not distinct from");
    /** No column, parameter, subquery, or call (whose resolution could read a host or the session). */
    private static boolean closed(SqlParser.Expr expression) {
        return switch (expression) {
            case SqlParser.Literal ignored -> true;
            case SqlParser.StoredValue ignored -> true;
            case SqlParser.Unary unary -> closed(unary.value());
            case SqlParser.Binary binary -> BINARY.contains(binary.op()) && closed(binary.left()) && closed(binary.right());
            case SqlParser.Cast cast -> closed(cast.value());
            default -> false;
        };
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
            case SqlParser.Window window -> {
                SqlParser.Expr function = node(window.function()); SqlParser.WindowSpec spec = spec(window.spec());
                if (function == window.function() && spec == window.spec() || !(function instanceof SqlParser.Call call)) return window;
                return new SqlParser.Window(call, spec, window.reference());
            }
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

    /** A window's PARTITION BY and ORDER BY keys fold (planner.md §3.7); its frame offsets stay. */
    private SqlParser.WindowSpec spec(SqlParser.WindowSpec spec) {
        if (spec == null) return null;
        List<SqlParser.Expr> partition = list(spec.partition());
        List<SqlParser.Order> order = orders(spec.order());
        if (partition == spec.partition() && order == spec.order()) return spec;
        return new SqlParser.WindowSpec(spec.base(), partition, order, spec.frame());
    }
    List<SqlParser.Order> orders(List<SqlParser.Order> keys) {
        List<SqlParser.Order> result = new ArrayList<>(keys.size()); boolean changed = false;
        for (SqlParser.Order key : keys) {
            SqlParser.Expr expression = node(key.expression()); changed |= expression != key.expression();
            result.add(expression == key.expression() ? key : new SqlParser.Order(expression, key.descending(), key.nullsFirst()));
        }
        return changed ? result : keys;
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

    private boolean admitted(SqlParser.Expr expression) {
        // planner.md §3.7: immutable host functions and operators fold too; evaluate() checks the volatility.
        if (expression instanceof SqlParser.Call call && plainCall(call) && (environment.meter().environment().hosts().signatures.containsKey(call.name()) || environment.resolver().hostFunctions().stream().anyMatch(f -> f.name().equals(call.name())))) return true;
        if (expression instanceof SqlParser.Binary binary && HostOperators.registered(binary.op(), environment.resolver())) return true;
        return switch (expression) {
            case SqlParser.Unary unary -> UNARY.contains(unary.op()) || SqlParser.prefixOperator(unary.op());
            case SqlParser.Binary binary -> BINARY.contains(binary.op()) || LIKE.contains(binary.op()) || binary.op().equals("||");
            case SqlParser.Cast ignored -> true;
            case SqlParser.Between ignored -> true;
            case SqlParser.Conditional ignored -> true;
            case SqlParser.Extrema extrema -> !extrema.kind().equals("nullif");
            case SqlParser.ArrayConstructor array -> array.query() == null;
            case SqlParser.Call call -> coalesce(call) || plainCall(call) && immutable(call);
            default -> false;
        };
    }
    private static boolean plainCall(SqlParser.Call call) {
        return !call.distinct() && !call.star() && call.order().isEmpty() && call.filter() == null && !call.withinGroup();
    }
    private static boolean coalesce(SqlParser.Call call) {
        return call.name().equals("coalesce") && !call.distinct() && !call.star() && call.order().isEmpty() && call.filter() == null && !call.withinGroup();
    }

    /** Resolved instant literals admit UTC comparisons and differences only (planner.md §3.7). */
    private boolean instantPair(SqlParser.Expr expression) {
        if (!(expression instanceof SqlParser.Binary binary)
            || !(binary.op().equals("-") || BOOLEAN_BINARY.contains(binary.op()))) return false;
        return instant(binary.left()) && instant(binary.right());
    }
    private boolean instant(SqlParser.Expr expression) {
        if (expression instanceof SqlParser.StoredValue stored) return stored.value().type().kind() == SqlType.Kind.TIMESTAMPTZ;
        if (!(expression instanceof SqlParser.Cast cast && cast.value() instanceof SqlParser.Literal literal
                && literal.kind() == Lexer.Kind.STRING && !clockWord(literal.text()))) return false;
        try {
            SqlType target = environment.resolver().declaredType(cast.target());
            return target.kind() == SqlType.Kind.TIMESTAMPTZ && !target.hasDomain();
        } catch (SqlException unavailable) { return false; }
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
        if (expression instanceof SqlParser.NamedArgument named) return constant(named.value());
        if (expression instanceof SqlParser.Unary unary && unary.op().equals("variadic")) return constant(unary.value());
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
                // Text never folds to a datetime (its input admits the clock-relative specials, date.md §6);
                // a string literal of a datetime type is parsed at plan time already unless it reads the clock.
                if (datetime(target) && (cast.value() instanceof SqlParser.StoredValue text && text.value().type().kind() == SqlType.Kind.TEXT
                    || cast.value() instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING && clockWord(literal.text()))) return null;
            }
            ScalarPlan.Expression resolved = base.unmetered(() -> environment.resolver().resolve(expression, null));
            if (expression instanceof SqlParser.Binary binary && binary.op().equals("||") && resolved.type().kind() == SqlType.Kind.ARRAY) return null;
            if (resolved.eval() instanceof HostFunctions.Call host && host.function.volatility() != HostFunction.Volatility.IMMUTABLE) return null;
            // Every operand must be a constant in the fold value domain (a json or jsonpath one is not).
            if (resolved.eval() instanceof HostFunctions.Call host && host.arguments.stream().anyMatch(a -> !(a.type().kind() == SqlType.Kind.ARRAY ? scalar(a.type().element()) : scalar(a.type())))) return null;
            if (resolved.eval() instanceof HostCasts.CastEval cast && cast.cast().function().volatility() != HostFunction.Volatility.IMMUTABLE) return null;
            // Reading an untyped array literal or NULL constructs a constant. Array conversions stay executable.
            if (expression instanceof SqlParser.Cast cast && !nullCast
                && !(cast.value() instanceof SqlParser.StoredValue value && value.value().type().equals(resolved.type()))
                && (resolved.type().kind() == SqlType.Kind.ARRAY && !ScalarPlan.bareString(cast.value())
                    || cast.value() instanceof SqlParser.StoredValue operand && operand.value().type().kind() == SqlType.Kind.ARRAY)) return null;
            if (!resolved.collation().equals(CollationDerivation.NONE)) return null;
            // NULL is in the fold domain regardless of its type, including every
            // element of a one-level array made entirely from typed NULLs.
            boolean nullElements = expression instanceof SqlParser.ArrayConstructor array
                    && !array.values().isEmpty() && array.values().stream().allMatch(ConstantFolding::nullConstant);
            if (!nullCast && !nullElements && !(resolved.type().kind() == SqlType.Kind.ARRAY ? scalar(resolved.type().element()) : scalar(resolved.type()))) return null;
            CostMeter meter = CostMeter.folding(base, LIMIT);
            SqlValue value = resolved.run(meter);
            if (meter.ceilingReached() || meter.scalarReserved() || !domain(value)) return null;
            if ((expression instanceof SqlParser.Call || expression instanceof SqlParser.Binary b && b.op().equals("||")) && MemoryAccount.payload(value) > MAX_CALL_BYTES) return null;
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
            if (!meter.ceilingReached() && !meter.scalarReserved() && domain(value) && resolved.collation().equals(CollationDerivation.NONE)) return ScalarPlan.constant(value);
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
            if (value.asArray().elements().isEmpty()) return scalar(type.element());
            for (SqlValue element : value.asArray().elements()) if (!element.isNull() && !scalar(element.type())) return false;
            return true;
        }
        return scalar(type);
    }
    private static boolean scalar(SqlType type) {
        return switch (type.kind()) {
            case I16, I32, I64, DECIMAL, F32, F64, BOOLEAN, TEXT, BYTEA, UUID, DATE, TIMESTAMP, INTERVAL, UNKNOWN -> true;
            case HOST -> !IndexDependencies.containsZone(type);
            default -> false;
        };
    }

    private static boolean datetime(SqlType type) {
        return type.kind() == SqlType.Kind.DATE || type.kind() == SqlType.Kind.TIMESTAMP || type.kind() == SqlType.Kind.INTERVAL;
    }
    private static boolean clockWord(String text) {
        return Set.of("today", "now", "tomorrow", "yesterday").contains(text.trim().toLowerCase(java.util.Locale.ROOT));
    }

    /** §3.7's connective table: a deciding left constant decides; an identity constant drops out. */
    private static SqlParser.Expr connective(SqlParser.Expr expression) {
        if (!(expression instanceof SqlParser.Binary binary) || !binary.op().equals("and") && !binary.op().equals("or")) return expression;
        boolean decides = binary.op().equals("or");
        // A constant of another type (a bool-class host value among them) is not boolean: resolution refuses it (42804).
        if (nonBoolean(binary.left()) || nonBoolean(binary.right())) return expression;
        Boolean left = bool(binary.left()), right = bool(binary.right());
        if (left != null) return left == decides ? new SqlParser.StoredValue(SqlValue.ofBoolean(decides)) : binary.right();
        if (right != null && right != decides) return binary.left();
        return expression;
    }
    private static boolean nonBoolean(SqlParser.Expr expression) {
        return expression instanceof SqlParser.StoredValue stored && stored.value().type() != SqlType.BOOLEAN && stored.value().type().kind() != SqlType.Kind.UNKNOWN;
    }
    private static Boolean bool(SqlParser.Expr expression) {
        SqlValue value = null;
        if (expression instanceof SqlParser.StoredValue stored) value = stored.value();
        else if (expression instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD && (literal.text().equals("true") || literal.text().equals("false")))
            return literal.text().equals("true");
        return value != null && !value.isNull() && value.type() == SqlType.BOOLEAN ? value.asBoolean() : null;
    }
}

