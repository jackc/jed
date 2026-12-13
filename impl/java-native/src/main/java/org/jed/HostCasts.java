package org.jed;

import java.util.ArrayList;
import java.util.List;

/** Registered casts (host-types.md §5.2): explicit casts, comparison reconciliation, unification. */
final class HostCasts {
    private HostCasts() { }

    static HostRegistry registry(ScalarPlan.Resolver resolver) {
        CostMeter meter = resolver.meter();
        if (meter != null && meter.environment() != null) {
            if (meter.routines.isEmpty()) return meter.environment().hosts();
            if (meter.routineRegistry == null) {
                meter.routineRegistry = meter.environment().hosts().copy();
                SqlBindings.install(meter.routineRegistry, resolver);
            }
            if (resolver.routinePins == null) return meter.routineRegistry;
            if (resolver.pinnedRegistry == null) {
                var pinned = meter.routineRegistry.copy(); var base = meter.environment().hosts();
                pinned.operators.removeIf(o -> !base.operators.contains(o) && !allows(resolver.routinePins, o.function(), o.symbol()));
                pinned.prefixes.removeIf(o -> !base.prefixes.contains(o) && !allows(resolver.routinePins, o.function(), o.symbol()));
                pinned.casts.removeIf(c -> !base.casts.contains(c) && !allows(resolver.routinePins, c.function(), "::"));
                resolver.pinnedRegistry = pinned;
            }
            return resolver.pinnedRegistry;
        }
        // A persisted expression resolved as a file opens: the opening environment's casts.
        Environment opening = TypeDirectory.OPENING.get();
        if (opening == null) opening = HostTypes.CURRENT.get();
        return opening == null ? null : opening.hosts();
    }

    private static boolean allows(List<HostDependencies.Dependency> deps, HostFunction fn, String role) {
        for (var dep : deps) {
            if (!dep.name().equals(fn.name()) || !dep.roles().contains(role)) continue;
            if (dep.origin() == 0 && dep.arguments().equals(fn.arguments())) return true;
            if (dep.origin() == 1 && dep.spellings().subList(0,dep.arguments().size()).equals(fn.arguments().stream().map(SqlType::declared).toList())) return true;
        }
        return false;
    }
    /** The registered cast from {@code source} to {@code target} usable in {@code context} (or a wider one), ignoring typmods; null for none. */
    static HostRegistry.Cast find(HostRegistry registry, SqlType source, SqlType target, HostRegistry.CastContext context) {
        if (registry == null) return null;
        SqlType s = base(source), t = base(target);
        for (HostRegistry.Cast cast : registry.casts) {
            if (!cast.source().equals(s) || !cast.target().equals(t)) continue;
            if (cast.context().ordinal() >= context.ordinal()) return cast;
        }
        return null;
    }
    static SqlType base(SqlType type) { return type.kind() == SqlType.Kind.HOST ? type.hostBase() : type.withoutModifiers(); }

    /** A cast {@code operand::target}: the registered cast when one exists (element-wise over arrays), else null for the built-in or I/O path. */
    static ScalarPlan.Expression explicit(ScalarPlan.Expression operand, SqlType target, ScalarPlan.Resolver resolver) {
        SqlType from = operand.type();
        if (from == SqlType.UNKNOWN) return null;
        HostRegistry registry = registry(resolver);
        if (registry != null && !registry.casts.isEmpty()) {
            if (from.kind() == SqlType.Kind.ARRAY && target.kind() == SqlType.Kind.ARRAY && from.element().kind() != SqlType.Kind.ARRAY) {
                HostRegistry.Cast cast = find(registry, from.element(), target.element(), HostRegistry.CastContext.EXPLICIT);
                if (cast != null && !base(from.element()).equals(base(target.element()))) return arrayCast(operand, cast, target);
            } else if (from.kind() != SqlType.Kind.ARRAY) {
                HostRegistry.Cast cast = find(registry, from, target, HostRegistry.CastContext.EXPLICIT);
                if (cast != null && !base(from).equals(base(target))) return call(operand, cast, target, true);
            }
        }
        SqlType f = from.kind() == SqlType.Kind.ARRAY && target.kind() == SqlType.Kind.ARRAY ? from.element() : from;
        SqlType t = from.kind() == SqlType.Kind.ARRAY && target.kind() == SqlType.Kind.ARRAY ? target.element() : target;
        if (f.kind() == SqlType.Kind.HOST && !t.isString() && !(t.kind() == SqlType.Kind.HOST && t.hostType().equals(f.hostType()))
                || t.kind() == SqlType.Kind.HOST && !f.isString() && !(f.kind() == SqlType.Kind.HOST && f.hostType().equals(t.hostType())))
            throw SqlCasts.missing(f, t);
        return null;
    }

    /** The registry a host type (or an array of one) among two types was registered into; null for none. */
    static HostRegistry registryOf(SqlType a, SqlType b) {
        for (SqlType t : new SqlType[] {a, b}) {
            SqlType e = t.kind() == SqlType.Kind.ARRAY ? t.element() : t;
            if (e.kind() == SqlType.Kind.HOST && e.hostType().registry != null) return e.hostType().registry;
        }
        return null;
    }
    /** A runtime conversion through a registered cast (element-wise over arrays), or null when none applies. */
    static SqlValue convert(SqlValue source, SqlType target, CostMeter meter) {
        SqlType from = source.type();
        if (from == SqlType.UNKNOWN) return null;
        HostRegistry registry = registryOf(from, target);
        if (registry == null) return null;
        if (from.kind() == SqlType.Kind.ARRAY && target.kind() == SqlType.Kind.ARRAY) {
            if (base(from.element()).equals(base(target.element()))) return null;
            HostRegistry.Cast cast = find(registry, from.element(), target.element(), HostRegistry.CastContext.EXPLICIT);
            return cast == null ? null : convertArray(source, cast, target, true, meter);
        }
        if (base(from).equals(base(target))) return null;
        HostRegistry.Cast cast = find(registry, from, target, HostRegistry.CastContext.EXPLICIT);
        return cast == null ? null : apply(cast, source, target, true, meter);
    }

    /** select_common_type over two types, one containing a host type (host-types.md §5.3); null when the built-in rule decides. */
    static SqlType common(SqlType a, SqlType b) {
        HostRegistry registry = registryOf(a, b);
        boolean hostInvolved = registry != null || a.containsHost() || b.containsHost();
        if (!hostInvolved) return null;
        boolean arrays = a.kind() == SqlType.Kind.ARRAY && b.kind() == SqlType.Kind.ARRAY;
        if (base(a).equals(base(b))) return a.equals(b) ? a : base(a);
        char ca = HostFunctions.category(a), cb = HostFunctions.category(b);
        if (ca != cb) throw SqlException.typeMismatch("types " + a + " and " + b + " cannot be matched");
        SqlType candidate = a;
        if (!(arrays ? HostFunctions.preferred(a.element()) : HostFunctions.preferred(a)) && reaches(registry, a, b) && !reaches(registry, b, a)) candidate = b;
        SqlType other = candidate == a ? b : a;
        if (!reaches(registry, other, candidate)) throw new SqlException("42846", "could not convert type " + other + " to " + candidate);
        return base(candidate);
    }
    private static boolean reaches(HostRegistry registry, SqlType x, SqlType y) {
        if (x.kind() == SqlType.Kind.ARRAY && y.kind() == SqlType.Kind.ARRAY) return reaches(registry, x.element(), y.element());
        if (base(x).equals(base(y))) return true;
        if (x.kind() != SqlType.Kind.HOST && y.kind() != SqlType.Kind.HOST) {
            try { return base(ScalarPlan.common(x, y)).equals(base(y)); } catch (SqlException failure) { return false; }
        }
        return find(registry, x, y, HostRegistry.CastContext.IMPLICIT) != null;
    }

    /** One value through a registered cast's function, charged its declared cost; then the target's typmod. */
    static SqlValue apply(HostRegistry.Cast cast, SqlValue value, SqlType target, boolean explicit, CostMeter meter) {
        if (value.isNull()) return SqlValue.nullValue(target);
        if (cast.function().kernel() instanceof SqlBindings.Bound || cast.function().kernel() instanceof EngineKernel || cast.function().kernel() instanceof HostFunction.Contextual) {
            SqlValue converted = new HostFunctions.Call(cast.function(), List.of(ScalarPlan.constant(value))).run(meter);
            return typmod(converted, target, explicit, meter);
        }
        if (meter != null) { meter.charge(cast.function().cost()); meter.guard(); }
        HostFunctions.Batch batch = HostFunctions.invoke(cast.function(), List.of(List.of(value)), 1);
        if (batch.error() != null) throw batch.error();
        SqlValue result = HostFunctions.checked(cast.function(), batch.values().getFirst());
        return typmod(result, target, explicit, meter);
    }
    /** A cast result coerced to a target written with a modifier. */
    static SqlValue typmod(SqlValue result, SqlType target, boolean explicit, CostMeter meter) {
        if (result.isNull()) return SqlValue.nullValue(target);
        // The typmod step on a modified target charges one operator_eval (host-types.md §2.5, §5.2).
        if (meter != null && !base(target).equals(target) && (target.kind() != SqlType.Kind.HOST || target.hostTypmod() >= 0)) { meter.charge(Costs.OPERATOR_EVAL); meter.guard(); }
        if (target.kind() == SqlType.Kind.HOST) return HostTypes.coerce(result, target, explicit);
        if (result.type().equals(target)) return result;
        return explicit ? SqlCasts.cast(result, target, meter) : SqlCasts.assign(result, target, meter);
    }

    /** A registered cast's call node: constant folding reads its function's volatility. */
    record CastEval(HostRegistry.Cast cast, ScalarPlan.Expression operand, SqlType target, boolean explicit) implements ScalarPlan.Eval {
        @Override public SqlValue run(CostMeter meter) {
            SqlValue value = operand.run(meter);
            // A cast node in the tree is a call: charged like a host function call, a NULL operand included.
            if (value.isNull()) { meter.charge(cast.function().cost()); meter.guard(); return SqlValue.nullValue(target); }
            return apply(cast, value, target, explicit, meter);
        }
    }
    static ScalarPlan.Expression call(ScalarPlan.Expression operand, HostRegistry.Cast cast, SqlType target, boolean explicit) {
        return new ScalarPlan.Expression(target, new CastEval(cast, operand, target, explicit));
    }
    static ScalarPlan.Expression arrayCast(ScalarPlan.Expression operand, HostRegistry.Cast cast, SqlType target) {
        // An array cast node charges one operator_eval, then a call per non-NULL element.
        return new ScalarPlan.Expression(target, meter -> { meter.operation(); return convertArray(operand.run(meter), cast, target, true, meter); });
    }
    static SqlValue convertArray(SqlValue value, HostRegistry.Cast cast, SqlType target, boolean explicit, CostMeter meter) {
        if (value.isNull()) return SqlValue.nullValue(target);
        SqlArray array = value.asArray();
        var elements = new ArrayList<SqlValue>(array.size());
        for (SqlValue element : array.elements()) elements.add(apply(cast, element, target.element(), explicit, meter));
        return SqlValue.ofArray(target, new SqlArray(array.dims(), array.lowerBounds(), elements));
    }

    record Rows(ScalarPlan.Expression subject, HostRegistry.Cast rowCast) { }
    /** A subquery comparison reconciled (§5.2): the subject wrapped in an implicit cast, or each row converted by one. */
    static Rows rows(ScalarPlan.Expression subject, SqlType element, ScalarPlan.Resolver resolver) {
        if (base(subject.type()).equals(base(element))) return new Rows(subject, null);
        HostRegistry registry = registry(resolver);
        HostRegistry.Cast forward = find(registry, subject.type(), element, HostRegistry.CastContext.IMPLICIT), backward = find(registry, element, subject.type(), HostRegistry.CastContext.IMPLICIT);
        if (forward != null && backward == null) return new Rows(call(subject, forward, base(element), false), null);
        if (backward != null && forward == null) return new Rows(subject, backward);
        return new Rows(subject, null);
    }

    /** A comparison's operands reconciled by a registered implicit cast (§5.2), or as they are. */
    static ScalarPlan.Expression[] reconcile(ScalarPlan.Expression a, ScalarPlan.Expression b, ScalarPlan.Resolver resolver) {
        ScalarPlan.Expression[] pair = {a, b};
        SqlType x = a.type(), y = b.type();
        boolean arrays = x.kind() == SqlType.Kind.ARRAY && y.kind() == SqlType.Kind.ARRAY;
        SqlType ex = arrays ? x.element() : x, ey = arrays ? y.element() : y;
        if (ex == SqlType.UNKNOWN || ey == SqlType.UNKNOWN || base(ex).equals(base(ey))) return pair;
        HostRegistry registry = registry(resolver);
        HostRegistry.Cast forward = find(registry, ex, ey, HostRegistry.CastContext.IMPLICIT), backward = find(registry, ey, ex, HostRegistry.CastContext.IMPLICIT);
        if (forward != null && backward == null) pair[0] = arrays ? arrayCast(a, forward, SqlType.array(base(ey))) : call(a, forward, base(ey), false);
        else if (backward != null && forward == null) pair[1] = arrays ? arrayCast(b, backward, SqlType.array(base(ex))) : call(b, backward, base(ex), false);
        return pair;
    }
}
