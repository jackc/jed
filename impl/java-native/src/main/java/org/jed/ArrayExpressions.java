package org.jed;

import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;

/** Structural expression resolution and evaluation for array constructors and access. */
final class ArrayExpressions {
    private ArrayExpressions() {}
    static boolean needsContext(SqlParser.ArrayConstructor syntax) {
        return syntax.values().stream().allMatch(value -> value instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD && literal.text().equals("null") || value instanceof SqlParser.ArrayConstructor array && needsContext(array));
    }
    static ScalarPlan.Expression constructor(SqlParser.ArrayConstructor syntax, SqlType context, ScalarPlan.Resolver resolver) {
        if (syntax.query() != null) {
            if (resolver.environment() == null) throw new SqlException("0A000", "array subquery requires a query scope");
            return resolver.environment().subquery(syntax, syntax.query(), false, resolver);
        }
        SqlType hint = context != null && context.kind() == SqlType.Kind.ARRAY ? context.element() : null;
        SqlType element = null;
        List<ScalarPlan.Expression> args = new ArrayList<>(); Boolean nested = null; SqlException pending = null;
        List<SqlParser.Expr> items = syntax.values();
        for (SqlParser.Expr item : items) {
            if (ScalarPlan.bareString(item) && hint == null) { args.add(null); continue; }
            boolean bareNull = item instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD && literal.text().equals("null");
            ScalarPlan.Expression arg = resolver.resolve(item, bareNull ? null : item instanceof SqlParser.ArrayConstructor || item instanceof SqlParser.StoredValue folded && folded.value().type().kind() == SqlType.Kind.ARRAY ? context : hint);
            boolean isArray = arg.type().kind() == SqlType.Kind.ARRAY;
            if (arg.type() != SqlType.UNKNOWN) {
                if (nested != null && nested != isArray) throw SqlException.typeMismatch("mixed array and scalar constructor elements");
                nested = isArray;
                SqlType candidate = isArray ? arg.type().element() : arg.type();
                // Sub-arrays unify by the two-array rule (types.md §4): a pair that does not convert is
                // 42846, raised after every input's category is checked (an array beside a scalar is 42804).
                if (pending == null) {
                    try { element = element == null ? candidate : ScalarPlan.common(element, candidate); }
                    catch (SqlException failure) {
                        if (!isArray) throw SqlException.typeMismatch("array elements have incompatible types");
                        pending = new SqlException("42846", "could not convert type " + arg.type() + " to " + SqlType.array(element));
                    }
                }
            }
            args.add(arg);
        }
        if (pending != null) throw pending;
        // A bare string takes no part in choosing the element type; it is read as the chosen one (types.md §5).
        SqlType literalContext = element == null ? null : ScalarPlan.literalContext(nested == Boolean.TRUE ? SqlType.array(element) : element);
        for (int i = 0; i < args.size(); i++) if (args.get(i) == null) {
            ScalarPlan.Expression arg = resolver.resolve(items.get(i), literalContext);
            boolean isArray = arg.type().kind() == SqlType.Kind.ARRAY;
            if (nested != null && nested != isArray) throw SqlException.typeMismatch("mixed array and scalar constructor elements");
            nested = isArray;
            SqlType candidate = isArray ? arg.type().element() : arg.type();
            try { element = element == null ? candidate : ScalarPlan.common(element, candidate); }
            catch (SqlException failure) { throw SqlException.typeMismatch("array elements have incompatible types"); }
            args.set(i, arg);
        }
        if (element == null || element == SqlType.UNKNOWN) element = hint == null ? SqlType.TEXT : hint;
        // A flat f32 element beside an f64 one is widened by the ordinary cast, charged when it evaluates (cost.md).
        if (element == SqlType.F64 && !Boolean.TRUE.equals(nested))
            for (int i = 0; i < args.size(); i++) if (args.get(i).type() == SqlType.F32) args.set(i, ScalarPlan.widenFloat(args.get(i)));
        SqlType type = SqlType.array(element); boolean stack = Boolean.TRUE.equals(nested); boolean constant = args.stream().allMatch(ScalarPlan.Expression::constant);
        return new ScalarPlan.Expression(type, meter -> {
            meter.operation();
            List<SqlValue> values = new ArrayList<>(); int[] dims = null, lower = null;
            for (ScalarPlan.Expression arg : args) {
                SqlValue value = arg.run(meter);
                if (stack) {
                    if (value.isNull()) throw SqlArray.shape();
                    SqlArray array = value.asArray();
                    if (dims == null) { dims = array.dims(); lower = array.lowerBounds(); }
                    else if (!Arrays.equals(dims, array.dims()) || !Arrays.equals(lower, array.lowerBounds())) throw SqlArray.shape();
                    for (SqlValue item : array.elements()) values.add(SqlCasts.cast(item, type.element(), meter));
                } else values.add(SqlCasts.cast(value, type.element(), meter));
            }
            SqlArray output;
            if (stack && dims != null && dims.length != 0) {
                int[] full = new int[dims.length + 1], bounds = new int[dims.length + 1]; full[0] = args.size(); bounds[0] = 1;
                System.arraycopy(dims, 0, full, 1, dims.length); System.arraycopy(lower, 0, bounds, 1, lower.length);
                output = new SqlArray(full, bounds, values);
            } else output = stack ? SqlArray.empty() : SqlArray.vector(values);
            SqlValue result = SqlValue.ofArray(type, output); if (!constant) meter.scalarInput(MemoryAccount.payload(result)); return result;
        }, args.stream().allMatch(ScalarPlan.Expression::constant));
    }
    static ScalarPlan.Expression quantified(SqlParser.Quantified syntax, ScalarPlan.Resolver resolver) {
        if (syntax.query() != null) throw new SqlException("0A000", "quantified subquery is not connected yet");
        ScalarPlan.Expression subject = resolver.resolve(syntax.subject(), null);
        ScalarPlan.Expression array;
        if (subject.type().kind() == SqlType.Kind.HOST && !(syntax.array() instanceof SqlParser.Parameter)) {
            // host-types.md §5.2: a host subject against a host array of another type reconciles through an implicit cast.
            ScalarPlan.Expression bare = resolver.resolve(syntax.array(), null);
            if (bare.type().kind() == SqlType.Kind.ARRAY && bare.type().element().kind() == SqlType.Kind.HOST && !HostCasts.base(bare.type().element()).equals(subject.type().hostBase())) {
                ScalarPlan.Expression[] pair = HostCasts.reconcile(new ScalarPlan.Expression(SqlType.array(subject.type()), null), bare, resolver);
                if (pair[0].type().equals(bare.type())) {
                    HostRegistry.Cast cast = HostCasts.find(HostCasts.registry(resolver), subject.type(), bare.type().element(), HostRegistry.CastContext.IMPLICIT);
                    return quantifiedHost(syntax, HostCasts.call(subject, cast, bare.type().element(), false), bare, resolver);
                }
                return quantifiedHost(syntax, subject, pair[1], resolver);
            }
        }
        HostRegistry.Cast elementCast = hostArrayCast(syntax, subject, resolver);
        if (elementCast != null) return quantifiedHost(syntax, subject, HostCasts.arrayCast(resolver.resolve(syntax.array(), null), elementCast, SqlType.array(subject.type())), resolver);
        try { array = resolver.resolve(syntax.array(), subject.type() == SqlType.UNKNOWN || subject.type().kind() == SqlType.Kind.RECORD ? null : SqlType.array(subject.type())); }
        catch (SqlException failure) { if (failure.sqlState().equals("42804")) throw new SqlException("42883", "quantified comparison element types are incompatible"); throw failure; }
        if (syntax.array() instanceof SqlParser.Parameter && subject.type() != SqlType.UNKNOWN && (array.type() == SqlType.UNKNOWN || array.type() == SqlType.TEXT)) {
            ScalarPlan.Expression original = array; SqlType target = SqlType.array(subject.type());
            array = new ScalarPlan.Expression(target, meter -> { SqlValue value = original.run(meter); return value.isNull() ? SqlValue.nullValue(target) : SqlCasts.cast(value, target); }, original.constant());
        }
        if (array.type() == SqlType.UNKNOWN) throw new SqlException("42P18", "cannot determine array element type");
        if (array.type().kind() != SqlType.Kind.ARRAY) throw new SqlException("42809", "quantified comparison requires array operand");
        // An anonymous record against composite elements is compared field by field, never converted (gin.md §4.6).
        boolean record = subject.type().kind() == SqlType.Kind.RECORD && array.type().element().isComposite();
        if (record) CompositeExpressions.comparisonRow(syntax.subject(), subject.type(), array.type().element(), false);
        if (!record) {
            SqlType element = array.type().element();
            subject = resolver.resolve(syntax.subject(), element.isFloat() && ScalarPlan.numericLiteral(syntax.subject()) ? SqlType.F64 : element);
        }
        try { if (!record && subject.type() != SqlType.UNKNOWN && !(syntax.array() instanceof SqlParser.Parameter)) array = resolver.resolve(syntax.array(), SqlType.array(subject.type())); }
        catch (SqlException failure) { if (failure.sqlState().equals("42804")) throw new SqlException("42883", "quantified comparison element types are incompatible"); throw failure; }
        return quantifiedHost(syntax, subject, array, resolver);
    }
    /** A built-in subject beside a host array: the implicit cast converting each element to the subject's type (host-types.md §5.2), or null. */
    static HostRegistry.Cast hostArrayCast(SqlParser.Quantified syntax, ScalarPlan.Expression subject, ScalarPlan.Resolver resolver) {
        if (syntax.query() != null || syntax.array() instanceof SqlParser.Parameter || subject.type() == SqlType.UNKNOWN || subject.type().kind() == SqlType.Kind.HOST || subject.type().kind() == SqlType.Kind.ARRAY) return null;
        HostRegistry registry = HostCasts.registry(resolver);
        if (registry == null || registry.casts.isEmpty()) return null;
        SqlType bare = resolver.resolve(syntax.array(), null).type();
        if (bare.kind() != SqlType.Kind.ARRAY || bare.element().kind() != SqlType.Kind.HOST) return null;
        return HostCasts.find(registry, bare.element(), subject.type(), HostRegistry.CastContext.IMPLICIT);
    }
    private static ScalarPlan.Expression quantifiedHost(SqlParser.Quantified syntax, ScalarPlan.Expression subject, ScalarPlan.Expression array, ScalarPlan.Resolver resolver) {
        try { ScalarPlan.compatible(subject.type(), array.type().element()); }
        catch (SqlException failure) { throw new SqlException("42883", "quantified comparison element types are incompatible"); }
        String collationName = CollationDerivation.comparison(subject.collation(), array.collation()).require();
        Collation collation = resolver.meter() == null ? Collation.C : resolver.meter().environment().collation(collationName);
        ScalarPlan.Expression source = array, left = subject; boolean all = syntax.quantifier().equals("all");
        return new ScalarPlan.Expression(SqlType.BOOLEAN, meter -> {
            meter.operation(); SqlValue x = left.run(meter), value = source.run(meter);
            if (value.isNull()) return SqlValue.nullValue(SqlType.BOOLEAN);
            boolean unknown = false;
            for (SqlValue item : value.asArray().elements()) {
                meter.operation();
                if (x.isNull() || item.isNull()) { unknown = true; continue; }
                // Quantified membership meters each element and decimal work; its internal
                // text/bytea comparison has no standalone comparison-operator node.
                int c = !List.of("=", "!=", "<>").contains(syntax.operator()) && collation != Collation.C ? CollationDerivation.compare(x, item, meter, collation)
                    : ScalarPlan.compare(x, item, x.type().isString() || x.type().kind() == SqlType.Kind.BYTEA || x.type().kind() == SqlType.Kind.HOST ? null : meter);
                boolean match = switch (syntax.operator()) { case "=" -> c == 0; case "!=", "<>" -> c != 0; case "<" -> c < 0; case "<=" -> c <= 0; case ">" -> c > 0; case ">=" -> c >= 0; default -> throw new AssertionError(syntax.operator()); };
                if (match != all) return SqlValue.ofBoolean(match);
            }
            return unknown ? SqlValue.nullValue(SqlType.BOOLEAN) : SqlValue.ofBoolean(all);
        });
    }

    static ScalarPlan.Expression access(SqlParser.Access syntax, ScalarPlan.Resolver resolver) {
        ScalarPlan.Expression base = resolver.resolve(syntax.base(), null);
        if (base.type().kind() != SqlType.Kind.ARRAY) throw SqlException.typeMismatch("cannot subscript a non-array");
        boolean slice = syntax.subscripts().stream().anyMatch(SqlParser.Subscript::slice);
        List<ScalarPlan.Expression> low = new ArrayList<>(), high = new ArrayList<>();
        for (SqlParser.Subscript spec : syntax.subscripts()) {
            low.add(spec.lower() == null ? null : resolver.resolve(spec.lower(), SqlType.I64));
            high.add(spec.upper() == null ? null : resolver.resolve(spec.upper(), SqlType.I64));
        }
        for (ScalarPlan.Expression arg : low) if (arg != null && !arg.type().isInteger()) throw SqlException.typeMismatch("array index must be integer");
        for (ScalarPlan.Expression arg : high) if (arg != null && !arg.type().isInteger()) throw SqlException.typeMismatch("array index must be integer");
        SqlType result = slice ? base.type() : base.type().element();
        return new ScalarPlan.Expression(result, meter -> {
            meter.operation(); SqlValue source = base.run(meter); if (source.isNull()) return SqlValue.nullValue(result);
            long[] starts = new long[low.size()], ends = new long[low.size()];
            SqlValue[] lows = new SqlValue[low.size()], highs = new SqlValue[low.size()]; boolean anyNull = false;
            for (int i = 0; i < low.size(); i++) {
                lows[i] = low.get(i) == null ? null : low.get(i).run(meter); highs[i] = high.get(i) == null ? null : high.get(i).run(meter);
                anyNull |= lows[i] != null && lows[i].isNull() || highs[i] != null && highs[i].isNull();
            }
            if (anyNull) return SqlValue.nullValue(result);
            for (int i = 0; i < low.size(); i++) {
                SqlValue l = lows[i], h = highs[i];
                starts[i] = l == null ? Long.MIN_VALUE : l.asInteger(); ends[i] = h == null ? Long.MAX_VALUE : h.asInteger();
                if (slice && !syntax.subscripts().get(i).slice()) { ends[i] = starts[i]; starts[i] = 1; }
            }
            return slice ? SqlValue.ofArray(result, source.asArray().slice(starts, ends)) : source.asArray().subscript(result, starts);
        });
    }
}
