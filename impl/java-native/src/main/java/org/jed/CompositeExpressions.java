package org.jed;

import java.util.ArrayList;
import java.util.List;

/** Resolved row constructors preserve an immutable static field list. */
final class CompositeExpressions {
    private CompositeExpressions() {}
    static ScalarPlan.Expression constructor(SqlParser.RowConstructor row, SqlType context, ScalarPlan.Resolver resolver) { return constructor(row, context, resolver, false); }
    static ScalarPlan.Expression constructor(SqlParser.RowConstructor row, SqlType context, ScalarPlan.Resolver resolver, boolean explicit) {
        boolean named = context != null && context.isComposite();
        if (named && context.fields().size() != row.values().size()) throw CompositeValues.cannotCast();
        var expressions = new ArrayList<ScalarPlan.Expression>(); var fields = new ArrayList<SqlType.Field>();
        for (int i = 0; i < row.values().size(); i++) {
            SqlType wanted = named ? context.fields().get(i).type() : null;
            ScalarPlan.Expression expression;
            try { expression = wanted == null ? resolver.resolve(row.values().get(i), null) : explicit ? resolver.resolve(row.values().get(i), wanted) : Engine.assignment(resolver, row.values().get(i), wanted); }
            catch (SqlException failure) { if (failure.sqlState().equals("42804") || failure.sqlState().equals("0A000")) throw CompositeValues.cannotCast(); throw failure; }
            if (expression.type() == SqlType.UNKNOWN) expression = ScalarPlan.constant(SqlValue.nullValue(wanted == null ? SqlType.TEXT : wanted));
            if (wanted != null && !SqlCasts.allowed(expression.type(), wanted)) throw CompositeValues.cannotCast();
            expressions.add(expression); fields.add(new SqlType.Field("f" + (i + 1), wanted == null ? expression.type() : wanted));
        }
        SqlType type = named ? context : SqlType.record(fields);
        return new ScalarPlan.Expression(type, meter -> {
            meter.operation(); var values = new ArrayList<SqlValue>(expressions.size());
            for (int i = 0; i < expressions.size(); i++) values.add(SqlCasts.cast(expressions.get(i).run(meter), type.fields().get(i).type(), meter));
            return SqlValue.ofComposite(type, values);
        }, expressions.stream().allMatch(ScalarPlan.Expression::constant));
    }
    /** The charged explicit field casts of ROW(...)::type: a scalar field whose value is not a folded constant. */
    static long fieldCasts(SqlParser.RowConstructor row, SqlType target, ScalarPlan.Resolver resolver) {
        long casts = 0;
        for (int i = 0; i < row.values().size(); i++) {
            SqlType wanted = target.fields().get(i).type();
            if (wanted.kind() == SqlType.Kind.ARRAY || wanted.kind() == SqlType.Kind.RANGE || wanted.isComposite()) continue;
            SqlParser.Expr item = row.values().get(i);
            // A folded field's cast folded with it; a string or NULL literal is parsed as the field type.
            if (item instanceof SqlParser.StoredValue stored && stored.origin() != null) continue;
            if (item instanceof SqlParser.Literal literal && (literal.kind() == Lexer.Kind.STRING || literal.kind() == Lexer.Kind.WORD && literal.text().equals("null"))) continue;
            // A text value already of the field's type: the resolver elides the cast (composite.md §8).
            if (wanted.kind() == SqlType.Kind.TEXT) {
                SqlType actual; try { actual = resolver.resolve(item, null).type(); } catch (SqlException failure) { actual = null; }
                if (wanted.equals(actual)) continue;
            }
            casts++;
        }
        return casts;
    }
    static ScalarPlan.Expression field(SqlParser.Field access, ScalarPlan.Resolver resolver) {
        ScalarPlan.Expression base = resolver.resolve(access.base(), null);
        if (!base.type().isComposite()) throw new SqlException("42809", "field selection requires composite type");
        for (int i = 0; i < base.type().fields().size(); i++) if (base.type().fields().get(i).name().equals(access.name())) {
            int index = i; SqlType type = base.type().fields().get(i).type();
            return new ScalarPlan.Expression(base.type().fields().get(index).declaredType(), meter -> { meter.operation(); SqlValue value = base.run(meter); return value.isNull() ? SqlValue.nullValue(type) : value.asComposite().get(index); }, base.constant());
        }
        throw new SqlException("42703", "field does not exist: " + access.name());
    }
    static SqlParser.Expr comparisonNulls(SqlParser.Expr syntax, SqlType other) {
        if (!(syntax instanceof SqlParser.RowConstructor row) || !other.isComposite() || row.values().size() != other.fields().size()) return syntax;
        var values = new ArrayList<SqlParser.Expr>();
        for (int i = 0; i < row.values().size(); i++) {
            SqlParser.Expr value = row.values().get(i); SqlType type = other.fields().get(i).type();
            if (value instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD && literal.text().equals("null")) value = new SqlParser.StoredValue(SqlValue.nullValue(type));
            else value = comparisonNulls(value, type);
            values.add(value);
        }
        return new SqlParser.RowConstructor(values);
    }
    /** Only two direct row constructors use scalar comparisons. Nested rows and
     * records against a named composite or array element require matching fields. */
    static SqlParser.Expr comparisonRow(SqlParser.Expr syntax, SqlType actual, SqlType other, boolean direct) {
        if (actual.fields().size() != other.fields().size()) throw SqlException.typeMismatch("incompatible record types");
        SqlParser.RowConstructor row = syntax instanceof SqlParser.RowConstructor r ? r : null;
        var values = new ArrayList<SqlParser.Expr>();
        for (int i = 0; i < actual.fields().size(); i++) {
            SqlType left = actual.fields().get(i).type(), right = other.fields().get(i).type();
            SqlParser.Expr value = row == null ? null : row.values().get(i);
            if (left.isComposite() && right.isComposite()) {
                value = comparisonRow(value, left, right, false);
            } else if (!direct) {
                if (ScalarPlan.bareString(value) || !left.withoutModifiers().equals(right.withoutModifiers()))
                    throw SqlException.typeMismatch("cannot compare dissimilar column types");
            } else if (ScalarPlan.bareString(value) && right.kind() == SqlType.Kind.ENUM) {
                value = new SqlParser.StoredValue(SqlCasts.literal(((SqlParser.Literal)value).text(), right));
            }
            if (row != null) values.add(value);
        }
        return row == null ? syntax : new SqlParser.RowConstructor(values);
    }
    static void compatible(SqlType a, SqlType b) {
        if (!a.isComposite() || !b.isComposite() || a.fields().size() != b.fields().size()) throw SqlException.typeMismatch("incompatible record types");
        if (a.kind() == SqlType.Kind.COMPOSITE && b.kind() == SqlType.Kind.COMPOSITE && !a.name().equals(b.name())) throw SqlException.typeMismatch("different named composite types");
        for (int i = 0; i < a.fields().size(); i++) {
            SqlType x = a.fields().get(i).type(), y = b.fields().get(i).type();
            // A non-comparable host field makes the record non-comparable (host-types.md §2.3).
            if (!HostTypes.comparable(x) || !HostTypes.comparable(y)) throw new SqlException("42883", "could not identify an equality operator for type " + (HostTypes.comparable(x) ? y : x));
            ScalarPlan.compatible(x, y);
        }
    }
    static SqlType common(SqlType a, SqlType b) {
        compatible(a, b);
        if (a.kind() != SqlType.Kind.RECORD || b.kind() != SqlType.Kind.RECORD) { if (!a.equals(b)) throw SqlException.typeMismatch("different named composite types"); return a; }
        var fields = new ArrayList<SqlType.Field>();
        for (int i = 0; i < a.fields().size(); i++) fields.add(new SqlType.Field(a.fields().get(i).name(), ScalarPlan.common(a.fields().get(i).type(), b.fields().get(i).type())));
        return SqlType.record(fields);
    }
}
