package org.jed;

import java.util.ArrayList;
import java.util.List;

/** Exact host overloads share the catalog coercion costs with built-in families. */
final class HostFunctions {
    private HostFunctions() {}
    static ScalarPlan.Expression resolve(SqlParser.Call syntax, ScalarPlan.Resolver resolver) {
        CostMeter meter = resolver.meter();
        if (resolver.hostFunctions().stream().noneMatch(function -> function.name().equals(syntax.name()))) return HostSignature.resolve(syntax, resolver);
        if (syntax.distinct() || syntax.star() || syntax.filter() != null || !syntax.order().isEmpty()) return null;
        var arguments = new ArrayList<ScalarPlan.Expression>();
        for (SqlParser.Expr arg : syntax.args()) { if (arg instanceof SqlParser.NamedArgument) return null; arguments.add(resolver.resolve(arg, null)); }
        HostRegistry registry = HostCasts.registry(resolver);
        boolean[] unknown = new boolean[arguments.size()];
        for (int i = 0; i < arguments.size(); i++) unknown[i] = unknownSlot(syntax.args().get(i));
        boolean hasUnknown = syntax.args().stream().anyMatch(arg -> unknownSlot(arg) && !unknownArgument(arg));
        int best = Integer.MAX_VALUE, tier = Integer.MAX_VALUE; List<HostFunction> tied = new ArrayList<>();
        for (HostFunction candidate : resolver.hostFunctions()) {
            if (!candidate.name().equals(syntax.name()) || candidate.arguments().size() != arguments.size()) continue;
            int score = 0;
            for (int i = 0; i < arguments.size(); i++) {
                SqlType slot = candidate.arguments().get(i);
                int cost = unknown[i] ? (unknownArgument(syntax.args().get(i)) && slot.kind() != SqlType.Kind.TEXT ? 1 : 0) : conversion(arguments.get(i).type(), slot, origin(syntax.args().get(i)), registry);
                if (cost == Integer.MAX_VALUE) { score = cost; break; } score += cost;
            }
            if (score == Integer.MAX_VALUE) continue;
            int rank = registry == null ? 0 : registry.rank(candidate);
            if (hasUnknown ? rank < tier || rank == tier && score < best : score < best || score == best && rank < tier) {
                best = score; tier = rank; tied.clear();
            }
            if (score == best && rank == tier) tied.add(candidate);
        }
        if (tied.isEmpty() || builtinScore(syntax, arguments) <= best) return null;
        if (best > 0 && resolver.environment() != null && resolver.environment().readRoot != null
                && SqlFunctions.resolve(syntax, resolver) != null) return null;
        if (tied.size() > 1) tied = narrow(tied, unknown);
        if (tied.size() != 1) throw new SqlException("42725", "ambiguous host function: " + syntax.name());
        HostFunction selected = tied.getFirst();
        for (int i = 0; i < arguments.size(); i++) {
            SqlType slot = selected.arguments().get(i), from = arguments.get(i).type();
            if (unknown[i]) arguments.set(i, resolver.resolve(syntax.args().get(i), slot));
            else if (!HostCasts.base(from).equals(HostCasts.base(slot)) && (from.kind() == SqlType.Kind.HOST || slot.kind() == SqlType.Kind.HOST)) {
                HostRegistry.Cast cast = HostCasts.find(registry, from, slot, HostRegistry.CastContext.IMPLICIT);
                if (cast != null) arguments.set(i, HostCasts.call(arguments.get(i), cast, slot, false));
            }
        }
        for (int i = 0; i < arguments.size(); i++) {
            SqlParser.Literal literal = DefaultExpression.literal(syntax.args().get(i));
            if (literal != null && literal.kind() == Lexer.Kind.INTEGER && selected.arguments().get(i).isInteger()) SqlValue.ofInteger(selected.arguments().get(i), ScalarPlan.integer(literal.text()));
        }
        return new ScalarPlan.Expression(selected.result(), new Call(selected, arguments));
    }
    static final class Call implements ScalarPlan.Eval {
        ScalarPlan.Frame frame;
        final java.util.IdentityHashMap<List<SqlValue>, HostBatch.Outcome> prefetched = new java.util.IdentityHashMap<>();
        final HostFunction function;
        final List<ScalarPlan.Expression> arguments;
        final ScalarPlan.Expression compiled;
        Call(HostFunction function, List<ScalarPlan.Expression> arguments) {
            this.function = function; this.arguments = List.copyOf(arguments);
            compiled = function.kernel() instanceof SqlBindings.Bound bound ? bound.compile(arguments, function.result())
                : function.kernel() instanceof EngineKernel engine ? EngineKernel.bind(engine.fact(), arguments, function.result()) : null;
        }
        @Override public SqlValue run(CostMeter meter) {
            if (compiled != null) return compiled.run(meter);
            meter.charge(function.cost()); meter.guard();
            HostBatch.Outcome cached = frame == null ? null : prefetched.get(frame.values);
            if (cached != null) { if (cached.error() != null) throw cached.error(); return checked(function, cached.value()); }
            var columns = new ArrayList<List<SqlValue>>(arguments.size());
            var values = new ArrayList<SqlValue>(arguments.size()); boolean anyNull = false;
            for (int i = 0; i < arguments.size(); i++) { SqlValue value = arguments.get(i).run(meter); anyNull |= value.isNull(); values.add(value); }
            if (anyNull && function.strict()) return SqlValue.nullValue(function.result());
            for (int i = 0; i < arguments.size(); i++) columns.add(List.of(SqlCasts.cast(values.get(i), function.arguments().get(i), meter)));
            if (function.kernel() instanceof HostFunction.Contextual kernel) {
                var context = new HostFunction.Context(meter, function.volatility());
                try { return checked(function, kernel.callback().apply(context, columns.stream().map(List::getFirst).toList())); }
                catch (SqlException e) { throw e; }
                catch (RuntimeException failure) { throw new SqlException("38000", "host function " + function.name() + " failed"); }
                finally { context.close(); }
            }
            Batch result = invoke(function, List.copyOf(columns), 1);
            if (result.error() != null && result.values().isEmpty()) throw result.error();
            return checked(function, result.values().getFirst());
        }
    }
    record Batch(List<SqlValue> values, SqlException error) {}
    static Batch invoke(HostFunction function, List<List<SqlValue>> columns, int count) {
        var output = new ArrayList<SqlValue>(); SqlException error = null;
        try { function.kernel().apply(columns, output); }
        catch (SqlException failure) { error = failure; }
        catch (RuntimeException failure) { error = new SqlException("38000", "host function " + function.name() + " failed: " + failure.getClass().getSimpleName() + ": " + failure.getMessage()); }
        if (output.size() > count || error != null && output.size() >= count) return new Batch(List.of(), new SqlException("22000", "host batch result count is invalid"));
        if (error == null && output.size() < count) error = new SqlException("22000", "host batch returned too few results");
        return new Batch(java.util.Collections.unmodifiableList(new ArrayList<>(output)), error);
    }
    static SqlValue checked(HostFunction function, SqlValue value) {
        return checked(function.result(), value);
    }
    static SqlValue checked(SqlType type, SqlValue value) {
        if (value == null) throw new SqlException("22000", "host function returned a null Java reference");
        if (value.isNull()) return SqlValue.nullValue(type);
        if (type.isInteger() && value.type().isInteger()) return SqlValue.ofInteger(type, value.asInteger());
        if (value.type().kind() != type.kind()) throw new SqlException("22000", "host function returned the wrong value kind");
        if (type.kind() == SqlType.Kind.HOST) {
            // The engine checks a kernel's host result against its class (host-types.md §2.1).
            if (!value.type().hostType().equals(type.hostType())) throw new SqlException("22000", "host function returned a value of another host type");
            return type.hostType().checkClass(value.relabelHost(type), type.hostType().hostClass());
        }
        return value.relabel(type);
    }
    static int builtinScore(SqlParser.Call syntax, List<ScalarPlan.Expression> arguments) {
        int best = Integer.MAX_VALUE;
        for (FunctionCatalog.Fact fact : FunctionCatalog.FACTS) {
            if (!fact.name().equals(syntax.name()) || fact.arity() != arguments.size()) continue;
            int total = 0;
            for (int i = 0; i < arguments.size(); i++) {
                SqlType source = arguments.get(i).type(); String family = fact.families().get(i);
                if (source == SqlType.UNKNOWN || family(family, source)) continue;
                int score = Integer.MAX_VALUE;
                for (ArgCoercionCatalog.Fact conversion : ArgCoercionCatalog.FACTS) {
                    if (!conversion.from().equals(source.kind().name().toLowerCase(java.util.Locale.ROOT)) && !conversion.from().equals(origin(syntax.args().get(i)))) continue;
                    if (family(family, SqlType.named(conversion.to()))) score = Math.min(score, conversion.cost());
                }
                if (score == Integer.MAX_VALUE) { total = score; break; } total += score;
            }
            best = Math.min(best, total);
        }
        return best;
    }
    /** A bare string literal or NULL argument: PostgreSQL's unknown type (functions.md section 9.1). */
    /** An argument PostgreSQL types as unknown, which adopts any slot: a bare string literal, NULL or $N (host-types.md §6.2). */
    static boolean unknownSlot(SqlParser.Expr syntax) {
        return unknownArgument(syntax) || syntax instanceof SqlParser.Parameter || syntax instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD && literal.text().equals("null");
    }
    static boolean unknownArgument(SqlParser.Expr syntax) {
        return syntax instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING;
    }
    /** PostgreSQL's func_select_candidate narrowing over categories at each unknown position (host-types.md section 6.2). */
    static <T> List<T> narrow(List<T> candidates, boolean[] unknown, java.util.function.BiFunction<T, Integer, SqlType> slot) {
        List<T> remaining = new ArrayList<>(candidates);
        for (int i = 0; i < unknown.length; i++) {
            if (!unknown[i]) continue;
            final int at = i;
            java.util.Set<Character> categories = new java.util.TreeSet<>();
            for (T c : remaining) categories.add(category(slot.apply(c, at)));
            char chosen;
            if (categories.contains('S')) chosen = 'S';
            else if (categories.size() == 1) chosen = categories.iterator().next();
            else return List.of();
            remaining.removeIf(c -> category(slot.apply(c, at)) != chosen);
            if (remaining.stream().anyMatch(c -> preferred(slot.apply(c, at)))) remaining.removeIf(c -> !preferred(slot.apply(c, at)));
        }
        return remaining;
    }
    private static List<HostFunction> narrow(List<HostFunction> candidates, boolean[] unknown) { return narrow(candidates, unknown, (f, i) -> f.arguments().get(i)); }
    static char category(SqlType type) {
        if (type.kind() == SqlType.Kind.HOST) return type.hostType().category();
        if (type.kind() == SqlType.Kind.ARRAY) return 'A';
        if (type.kind() == SqlType.Kind.RANGE) return 'R';
        if (type.isComposite()) return 'C';
        if (type.kind() == SqlType.Kind.ENUM) return 'E';
        if (!TypeDirectory.scalar(type) || type.kind() == SqlType.Kind.DOMAIN) return 'U';
        String name = TypeDirectory.name(type);
        for (ScalarCatalog.Fact f : ScalarCatalog.FACTS) if (f.id().equals(name)) return f.category().charAt(0);
        return 'U';
    }
    static boolean preferred(SqlType type) {
        if (type.kind() == SqlType.Kind.HOST) return type.hostType().isPreferred();
        if (!TypeDirectory.scalar(type) || type.kind() == SqlType.Kind.ENUM || type.kind() == SqlType.Kind.DOMAIN) return false;
        String name = TypeDirectory.name(type);
        for (ScalarCatalog.Fact f : ScalarCatalog.FACTS) if (f.id().equals(name)) return f.preferred();
        return false;
    }
    static int conversion(SqlType from, SqlType to, String origin, HostRegistry registry) {
        if (from.kind() == SqlType.Kind.HOST || to.kind() == SqlType.Kind.HOST || from.isComposite() || to.isComposite() || from.kind() == SqlType.Kind.ENUM || to.kind() == SqlType.Kind.ENUM) {
            if (HostCasts.base(from).equals(HostCasts.base(to))) return 0;
            var cast = HostCasts.find(registry, from, to, HostRegistry.CastContext.IMPLICIT);
            return cast == null ? Integer.MAX_VALUE : cast.cost();
        }
        if (from == SqlType.UNKNOWN) return Integer.MAX_VALUE;
        if (from.kind() == to.kind()) return 0;
        int best = Integer.MAX_VALUE;
        for (ArgCoercionCatalog.Fact fact : ArgCoercionCatalog.FACTS) if ((fact.from().equals(from.kind().name().toLowerCase(java.util.Locale.ROOT)) || fact.from().equals(origin)) && fact.to().equals(to.kind().name().toLowerCase(java.util.Locale.ROOT))) best = Math.min(best, fact.cost());
        return best;
    }
    static String origin(SqlParser.Expr argument) {
        if (argument instanceof SqlParser.Literal literal) return switch (literal.kind()) { case INTEGER -> "integer_literal"; case DECIMAL -> "decimal_literal"; default -> "value"; };
        return "value";
    }
    private static boolean family(String family, SqlType type) {
        return switch (family) {
            case "any" -> true;
            case "integer" -> type.isInteger();
            case "float" -> type.isFloat();
            case "anyarray" -> type.kind() == SqlType.Kind.ARRAY;
            case "anyrange" -> type.kind() == SqlType.Kind.RANGE;
            case "anycomposite" -> type.isComposite();
            default -> family.equals(type.kind().name().toLowerCase(java.util.Locale.ROOT));
        };
    }
}
