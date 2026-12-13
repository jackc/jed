package org.jed;

import java.util.ArrayList;
import java.util.List;

/** Host operators: overloads of the built-in binary symbols (extensibility.md §4.2.2, host-types.md §6). */
final class HostOperators {
    private HostOperators() { }

    /** Whether a built-in operator of {@code symbol} accepts two built-in operand types, implicit promotions included. */
    static boolean builtinAccepts(String symbol, SqlType left, SqlType right) {
        if (List.of("+", "-", "*", "/", "%").contains(symbol) && left.isNumeric() && right.isNumeric()) return true;
        if (symbol.equals("||") && (left.isString() || right.isString())) return true;
        return false;
    }

    static boolean registered(String symbol, ScalarPlan.Resolver resolver) {
        HostRegistry registry = HostCasts.registry(resolver);
        if (registry == null) return false;
        for (HostRegistry.Operator o : registry.operators) if (o.symbol().equals(symbol)) return true;
        return false;
    }

    /** Step 2 of host-operator resolution: the host operators of the symbol matched like host functions; null when none match. */
    static ScalarPlan.Expression resolve(SqlParser.Binary syntax, ScalarPlan.Resolver resolver) {
        HostRegistry registry = HostCasts.registry(resolver);
        if (registry == null) return null;
        List<SqlParser.Expr> syntaxes = List.of(syntax.left(), syntax.right());
        boolean[] unknown = new boolean[2];
        List<ScalarPlan.Expression> operands = new ArrayList<>();
        for (int i = 0; i < 2; i++) {
            unknown[i] = HostFunctions.unknownArgument(syntaxes.get(i)) || syntaxes.get(i) instanceof SqlParser.Parameter || isNull(syntaxes.get(i));
            operands.add(unknown[i] ? null : resolver.resolve(syntaxes.get(i), null));
        }
        boolean hasUnknown = syntaxes.stream().anyMatch(arg -> HostFunctions.unknownSlot(arg) && !HostFunctions.unknownArgument(arg));
        int best = Integer.MAX_VALUE, tier = Integer.MAX_VALUE; List<HostRegistry.Operator> tied = new ArrayList<>();
        for (HostRegistry.Operator candidate : registry.operators) {
            if (!candidate.symbol().equals(syntax.op())) continue;
            int score = 0;
            for (int i = 0; i < 2; i++) {
                SqlType slot = i == 0 ? candidate.left() : candidate.right();
                int cost = unknown[i] ? 0 : HostFunctions.conversion(operands.get(i).type(), slot, HostFunctions.origin(syntaxes.get(i)), registry);
                if (cost == Integer.MAX_VALUE) { score = cost; break; }
                score += cost;
            }
            if (score == Integer.MAX_VALUE) continue;
            int rank = registry.rank(candidate);
            if (hasUnknown ? rank < tier || rank == tier && score < best : score < best || score == best && rank < tier) {
                best = score; tier = rank; tied.clear();
            }
            if (score == best && rank == tier) tied.add(candidate);
        }
        if (tied.isEmpty()) return null;
        if (tied.size() > 1) tied = HostFunctions.narrow(tied, unknown, (o, i) -> i == 0 ? o.left() : o.right());
        if (tied.size() != 1) throw new SqlException("42725", "operator is not unique: " + syntax.op());
        HostRegistry.Operator selected = tied.getFirst();
        for (int i = 0; i < 2; i++) {
            SqlType slot = i == 0 ? selected.left() : selected.right();
            if (unknown[i]) { operands.set(i, resolver.resolve(syntaxes.get(i), slot)); continue; }
            SqlType from = operands.get(i).type();
            if (!HostCasts.base(from).equals(HostCasts.base(slot))) {
                HostRegistry.Cast cast = HostCasts.find(registry, from, slot, HostRegistry.CastContext.IMPLICIT);
                if (cast != null) operands.set(i, HostCasts.call(operands.get(i), cast, slot, false));
            }
        }
        return bound(selected, operands, resolver);
    }
    static ScalarPlan.Expression prefix(SqlParser.Unary syntax, ScalarPlan.Expression operand, ScalarPlan.Resolver resolver) {
        HostRegistry registry = HostCasts.registry(resolver);
        if (registry == null) return null;
        var arg = syntax.value();
        boolean unknown = HostFunctions.unknownArgument(arg) || arg instanceof SqlParser.Parameter || isNull(arg);
        int best = Integer.MAX_VALUE;
        List<HostRegistry.Operator> tied = new ArrayList<>();
        for (var candidate : registry.prefixes) if (candidate.symbol().equals(syntax.op())) {
            int cost = unknown ? 0 : HostFunctions.conversion(operand.type(), candidate.right(), HostFunctions.origin(arg), registry);
            if (cost == Integer.MAX_VALUE) continue;
            if (cost < best) { best = cost; tied.clear(); }
            if (cost == best) tied.add(candidate);
        }
        if (tied.isEmpty()) return null;
        if (tied.size() > 1) tied = HostFunctions.narrow(tied, new boolean[]{unknown}, (o, i) -> o.right());
        if (tied.size() != 1) throw new SqlException("42725", "operator is not unique: " + syntax.op());
        var selected = tied.getFirst();
        if (unknown) operand = resolver.resolve(arg, selected.right());
        else if (!HostCasts.base(operand.type()).equals(HostCasts.base(selected.right()))) {
            var cast = HostCasts.find(registry, operand.type(), selected.right(), HostRegistry.CastContext.IMPLICIT);
            if (cast != null) operand = HostCasts.call(operand, cast, selected.right(), false);
        }
        return bound(selected, List.of(operand), resolver);
    }
    private static ScalarPlan.Expression bound(HostRegistry.Operator op, List<ScalarPlan.Expression> args, ScalarPlan.Resolver resolver) {
        var env = resolver.environment();
        if (env != null && env.selectedFunctions != null)
            env.selectedFunctions.add(RoutineCatalog.signature(op.symbol(), List.of(op.left() == null ? "" : op.left().declared(), op.right().declared())));
        if (env != null && op.function().kernel() instanceof SqlBindings.Bound) {
            var checked = new ArrayList<ScalarPlan.Expression>();
            for (int i = 0; i < args.size(); i++) {
                var type = op.function().arguments().get(i);
                var plan = DomainChecks.plan(type, env);
                var arg = args.get(i);
                checked.add(plan == null ? arg : new ScalarPlan.Expression(type, meter -> {
                    var value = arg.run(meter); plan.apply(value, meter); return value;
                }));
            }
            args = checked;
        }
        return new ScalarPlan.Expression(op.function().result(), new HostFunctions.Call(op.function(), args));
    }
    private static boolean isNull(SqlParser.Expr expr) {
        return expr instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD && literal.text().equals("null");
    }
}
