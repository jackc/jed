package org.jed;

import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Objects;

/** Family, container and polymorphic row kernels (extensibility.md §§4.2.6–8). */
public record HostSignature(String name, List<String> slots, String result, List<String> names,
                            List<SqlValue> defaults, boolean variadic, boolean strict,
                            String componentId, long version, Binder binder) {
    @FunctionalInterface public interface Kernel {
        SqlValue apply(HostFunction.Context context, List<SqlValue> values);
    }
    @FunctionalInterface public interface Binder {
        Kernel bind(List<SqlType> types, SqlType result, List<Boolean> constants, boolean explicitVariadic);
    }
    public HostSignature {
        slots = List.copyOf(slots); names = List.copyOf(names); defaults = List.copyOf(defaults);
        Objects.requireNonNull(binder);
        if (name.isEmpty() || (!names.isEmpty() && (names.size() != slots.size() || names.stream().distinct().count() != names.size()))
                || defaults.size() > slots.size() || version < 0 || version > 0xffffffffL
                || variadic && (slots.isEmpty() || !defaults.isEmpty() || !(slots.getLast().endsWith("[]")
                    || List.of("anyarray", "anycompatiblearray", "any").contains(slots.getLast()))))
            throw new SqlException("22023", "invalid host function signature");
    }
    private static SqlType concrete(String slot, HostRegistry registry) {
        if (slot.startsWith("family:") || SqlFunctions.POLY.contains(slot)
                || slot.equals("promoted") || slot.startsWith("same_as_input")) return SqlType.UNKNOWN;
        if (slot.endsWith("[]")) return SqlType.array(registry.named(slot.substring(0, slot.length() - 2)));
        if (slot.endsWith("range") && registry.type(slot) == null) return SqlType.named(slot);
        return registry.named(slot);
    }
    HostDependencies.Dependency dependency(HostRegistry registry) {
        var types = new ArrayList<SqlType>();
        var spellings = new ArrayList<String>();
        for (int i = 0; i <= slots.size(); ++i) {
            String slot = i == slots.size() ? result : slots.get(i);
            var type = concrete(slot, registry);
            boolean container = type.kind() == SqlType.Kind.ARRAY || type.kind() == SqlType.Kind.RANGE;
            spellings.add(type == SqlType.UNKNOWN ? slot : container ? type.toString() : "");
            types.add(container ? SqlType.UNKNOWN : type);
        }
        var output = types.removeLast();
        return new HostDependencies.Dependency(name, types, output, componentId, version, List.of(""), 0, spellings);
    }
    record Call(HostSignature signature, HostRegistry registry, List<ScalarPlan.Expression> inputs,
                SqlType type, Kernel kernel) implements ScalarPlan.Eval {
        @Override public SqlValue run(CostMeter meter) {
            meter.operation();
            var values = new ArrayList<SqlValue>(inputs.size());
            boolean anyNull = false;
            for (var input : inputs) {
                var value = input.run(meter);
                values.add(value); anyNull |= value.isNull();
            }
            if (anyNull && signature.strict()) return SqlValue.nullValue(type);
            var context = new HostFunction.Context(meter, HostFunction.Volatility.IMMUTABLE);
            try {
                var value = kernel.apply(context, List.copyOf(values));
                if (value == null || !value.type().equals(type)) throw new SqlException("22000", "wrong host result type");
                return value;
            } catch (SqlException failure) { throw failure; }
            catch (RuntimeException failure) { throw new SqlException("38000", "host kernel " + signature.name() + " failed"); }
            finally { context.close(); }
        }
    }
    private record Candidate(HostSignature signature, List<ScalarPlan.Expression> args, SqlType result,
                             boolean explicitVariadic, int cost, int tier) {}
    static ScalarPlan.Expression resolve(SqlParser.Call call, ScalarPlan.Resolver resolver) {
        HostRegistry registry = HostCasts.registry(resolver);
        if (registry == null || !registry.signatures.containsKey(call.name()) || call.star() || call.distinct()
                || !call.order().isEmpty() || call.filter() != null || call.withinGroup()) return null;
        Candidate best = null;
        boolean tie = false;
        SqlException undecided = null;
        for (var sig : registry.signatures.get(call.name())) {
            if (resolver.routinePins != null && !resolver.routinePins.contains(sig.dependency(registry))) continue;
            Candidate match;
            try { match = sig.match(call, resolver, registry); }
            catch (SqlException failure) {
                if (!failure.sqlState().equals("42804")) throw failure;
                undecided = failure; continue;
            }
            if (match == null) continue;
            if (best == null || match.cost < best.cost || match.cost == best.cost && match.tier < best.tier) {
                best = match; tie = false;
            } else if (match.cost == best.cost && match.tier == best.tier) tie = true;
        }
        if (best == null) {
            if (undecided != null) throw undecided;
            return null;
        }
        if (tie) throw new SqlException("42725", "ambiguous host function: " + call.name());
        if (best.cost > 0 && resolver.routinePins == null && SqlFunctions.cheaper(call, resolver, best.cost)) return null;
        var types = best.args.stream().map(ScalarPlan.Expression::type).toList();
        var constants = best.args.stream().map(ScalarPlan.Expression::constant).toList();
        var kernel = best.signature.binder.bind(types, best.result, constants, best.explicitVariadic);
        return new ScalarPlan.Expression(best.result, new Call(best.signature, registry, best.args, best.result, kernel),
            constants.stream().allMatch(Boolean::booleanValue));
    }

    private Candidate match(SqlParser.Call call, ScalarPlan.Resolver resolver, HostRegistry registry) {
        int arity = slots.size();
        var args = new ArrayList<SqlParser.Expr>(Collections.nCopies(arity, null));
        boolean spread = !call.args().isEmpty() && call.args().getLast() instanceof SqlParser.Unary u && u.op().equals("variadic");
        if (spread && !variadic || !variadic && call.args().size() > arity || variadic && call.args().size() < arity) return null;
        var form = new ArrayList<>(slots);
        for (int i = 0; i < call.args().size(); ++i) {
            var arg = call.args().get(i);
            int position = i;
            if (arg instanceof SqlParser.NamedArgument named) {
                if (variadic || (position = names.indexOf(named.name())) < 0) return null;
                arg = named.value();
            }
            if (variadic && i == arity - 1) {
                if (spread) {
                    if (call.args().size() != arity) return null;
                    arg = ((SqlParser.Unary)arg).value();
                } else if (slots.getLast().equals("any")) {
                    args.removeLast(); form.removeLast();
                    for (var value : call.args().subList(i, call.args().size())) {
                        if (value instanceof SqlParser.NamedArgument) return null;
                        args.add(value); form.add("any");
                    }
                    break;
                } else {
                    var tail = call.args().subList(i, call.args().size());
                    if (tail.stream().anyMatch(SqlParser.NamedArgument.class::isInstance)) return null;
                    if (slots.getLast().equals("anyarray") && tail.stream().allMatch(HostFunctions::unknownSlot))
                        throw SqlException.typeMismatch("could not determine variadic element type");
                    arg = new SqlParser.ArrayConstructor(tail, null);
                    args.set(position, arg); break;
                }
            }
            if (args.set(position, arg) != null) return null;
        }
        var inputs = new ArrayList<ScalarPlan.Expression>();
        SqlType exact = SqlType.UNKNOWN, common = SqlType.UNKNOWN, promoted = SqlType.UNKNOWN;
        int score = variadic && !spread ? 1000 : 0;
        for (int i = 0; i < args.size(); ++i) {
            var arg = args.get(i);
            String slot = form.get(i);
            if (arg == null) {
                int index = i + defaults.size() - arity;
                if (index < 0) return null;
                inputs.add(ScalarPlan.constant(defaults.get(index))); continue;
            }
            boolean unknown = HostFunctions.unknownSlot(arg);
            if (slot.equals("any") && arg instanceof SqlParser.Parameter)
                throw new SqlException("42P18", "could not determine parameter type");
            if (unknown && (slot.startsWith("family:") || SqlFunctions.POLY.contains(slot) && !slot.equals("any"))) {
                inputs.add(null); continue;
            }
            var target = concrete(slot, registry);
            if (unknown && HostFunctions.unknownArgument(arg) && target.isNumeric()) return null;
            ScalarPlan.Expression input;
            try { input = resolver.resolve(arg, unknown ? target == SqlType.UNKNOWN ? SqlType.TEXT : target : null); }
            catch (SqlException failure) {
                if (variadic && !spread && (failure.sqlState().equals("42804") || failure.sqlState().equals("42846"))) return null;
                throw failure;
            }
            SqlType actual = input.type();
            if (slot.equals("any")) {
                if (spread && i == args.size() - 1 && actual.kind() != SqlType.Kind.ARRAY) throw SqlException.typeMismatch("VARIADIC requires an array");
                score += 100;
            } else if (slot.startsWith("family:")) {
                if (slot.equals("family:integer") ? !actual.isInteger() : slot.equals("family:float") ? !actual.isFloat() : true) return null;
                promoted = ScalarPlan.common(promoted, actual); score++;
            } else if (SqlFunctions.POLY.contains(slot)) {
                boolean array = slot.endsWith("array");
                if (array && actual.kind() != SqlType.Kind.ARRAY || slot.equals("anyrange") && actual.kind() != SqlType.Kind.RANGE
                        || slot.equals("anyenum") && actual.kind() != SqlType.Kind.ENUM) return null;
                SqlType element = array || slot.equals("anyrange") ? actual.element() : actual;
                if (slot.startsWith("anycompatible")) {
                    try { common = ScalarPlan.common(common, element); }
                    catch (SqlException incompatible) { return null; }
                } else if (exact == SqlType.UNKNOWN) exact = element;
                else if (!exact.equals(element)) return null;
                score += 100;
            } else if (!actual.equals(target)) {
                int cost = actual.kind() == SqlType.Kind.ARRAY && target.kind() == SqlType.Kind.ARRAY
                    ? HostFunctions.conversion(actual.element(), target.element(), "value", registry)
                    : HostFunctions.conversion(actual, target, HostFunctions.origin(arg), registry);
                if (cost == Integer.MAX_VALUE || actual.kind() == SqlType.Kind.RANGE) return null;
                score += 2 * cost;
            }
            inputs.add(input);
        }
        if (common == SqlType.UNKNOWN) common = SqlType.TEXT;
        for (int i = 0; i < inputs.size(); ++i) {
            var input = inputs.get(i); String slot = form.get(i);
            var target = switch (slot) {
                case "anycompatible" -> common;
                case "anycompatiblearray" -> SqlType.array(common);
                case "anyelement", "anyenum" -> exact;
                case "anyarray" -> exact == SqlType.UNKNOWN ? exact : SqlType.array(exact);
                case "anyrange" -> input == null ? SqlType.UNKNOWN : input.type();
                case "any" -> input.type();
                default -> slot.startsWith("family:") ? input == null ? promoted : input.type() : concrete(slot, registry);
            };
            if (target == SqlType.UNKNOWN) {
                if (slot.startsWith("family:")) return null;
                throw SqlException.typeMismatch("could not determine polymorphic type");
            }
            if (input == null) inputs.set(i, resolver.resolve(args.get(i), target));
            else if (!input.type().equals(target)) inputs.set(i, new ScalarPlan.Expression(target,
                meter -> SqlCasts.unified(input.run(meter), target, meter), input.constant()));
        }
        SqlType output = switch (result) {
            case "anycompatible" -> common;
            case "anycompatiblearray" -> SqlType.array(common);
            case "anyelement", "anyenum" -> exact;
            case "anyarray" -> SqlType.array(exact);
            case "promoted" -> promoted;
            case "same_as_input" -> inputs.getFirst().type();
            default -> concrete(result, registry);
        };
        return new Candidate(this, List.copyOf(inputs), output, spread, score, registry.rank(this));
    }
}
