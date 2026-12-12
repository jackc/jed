package org.jed;

import java.util.ArrayList;
import java.util.List;

/**
 * Domain check plans (domain.md §3): what assigning a value to a declared type checks. A plan is
 * built per statement from the statement's catalog, so an ALTER DOMAIN reaches the next statement.
 */
final class DomainChecks {
    private DomainChecks() {}

    /** Nested check compiles (a check casting to a domain compiles that domain's checks) are bounded here. */
    static final int MAX_DEPTH = 32;

    interface Plan { void apply(SqlValue value, CostMeter meter); }

    /** The check plan of a declared type, or null when nothing in it is a domain. */
    static Plan plan(SqlType declared, QueryEnvironment environment) {
        if (declared.domain() != null) return direct(declared.domain(), environment);
        if (declared.kind() == SqlType.Kind.ARRAY) {
            Plan element = plan(declared.element(), environment);
            return element == null ? null : new Elements(element);
        }
        if (declared.kind() == SqlType.Kind.COMPOSITE) {
            SqlType current = environment.typeDefinition(declared.name());
            List<SqlType.Field> fields = current != null && current.kind() == SqlType.Kind.COMPOSITE ? current.fields() : declared.fields();
            List<Integer> indexes = new ArrayList<>(); List<Plan> plans = new ArrayList<>();
            for (int i = 0; i < fields.size(); i++) {
                Plan field = plan(fields.get(i).declaredType(), environment);
                if (field != null) { indexes.add(i); plans.add(field); }
            }
            return plans.isEmpty() ? null : new Fields(indexes.stream().mapToInt(Integer::intValue).toArray(), plans);
        }
        return null;
    }

    /** The chain of domain {@code name}, outermost first. */
    static List<DomainDefinition> chain(String name, QueryEnvironment environment) {
        List<DomainDefinition> chain = new ArrayList<>();
        for (String current = name; current != null; ) {
            SqlType type = environment.typeDefinition(current);
            if (type == null || type.kind() != SqlType.Kind.DOMAIN) throw new SqlException("42704", "type \"" + current + "\" does not exist");
            DomainDefinition definition = type.definition();
            chain.add(definition);
            if (chain.size() > 1024) throw new SqlException("XX001", "domain " + name + " has a cyclic base");
            current = definition.base().domain();
        }
        return chain;
    }

    private static Plan direct(String name, QueryEnvironment environment) {
        List<DomainDefinition> chain = chain(name, environment);
        DomainDefinition innermost = chain.getLast();
        Plan base = plan(innermost.base(), environment);
        boolean notNull = false;
        for (DomainDefinition definition : chain) notNull |= definition.notNullName() != null;
        List<String> names = new ArrayList<>(); List<ScalarPlan.Expression> checks = new ArrayList<>(); List<ScalarPlan.Frame> frames = new ArrayList<>();
        for (int level = chain.size() - 1; level >= 0; level--) {
            DomainDefinition definition = chain.get(level);
            for (DomainDefinition.Check check : definition.checks()) {
                ScalarPlan.Frame frame = new ScalarPlan.Frame();
                checks.add(compile(definition, check, frame, environment)); frames.add(frame); names.add(check.name());
            }
        }
        return new Direct(name, base, notNull, names, checks, frames);
    }

    /** The one-binding scope a domain check or default resolves in: {@code value}, of the domain's erased base type. */
    static ScalarPlan.Binding value(DomainDefinition definition, QueryEnvironment environment) {
        SqlType type = definition.base().erased();
        CollationDerivation collation = CollationDerivation.NONE;
        if (CollationDerivation.collatable(type)) {
            String name = definition.collation() != null ? definition.collation() : collation(definition, environment);
            collation = CollationDerivation.implicit(name);
        }
        return new ScalarPlan.Binding(List.of("\0domain"), "value", type, false, false, collation);
    }
    private static String collation(DomainDefinition definition, QueryEnvironment environment) {
        for (String current = definition.base().domain(); current != null; ) {
            SqlType type = environment.typeDefinition(current);
            if (type == null || type.kind() != SqlType.Kind.DOMAIN) break;
            if (type.definition().collation() != null) return type.definition().collation();
            current = type.definition().base().domain();
        }
        return environment.readRoot == null ? "C" : CollationCompatibility.defaultName(environment.readRoot);
    }

    private static ScalarPlan.Expression compile(DomainDefinition definition, DomainDefinition.Check check, ScalarPlan.Frame frame, QueryEnvironment environment) {
        StoredDefinitions.require(check.expression(), "check constraint \"" + check.name() + "\" of domain \"" + definition.name() + "\"");
        if (environment.domainDepth() >= MAX_DEPTH) throw new SqlException("54001", "domain check plans nest more than " + MAX_DEPTH + " levels deep");
        environment.domainDepth(1);
        try {
            ScalarPlan.Resolver resolver = environment.child(null).resolver(List.of(value(definition, environment)), frame);
            HostDependencies.verify(check.expression(), resolver, false);
            return resolver.resolve(check.expression(), SqlType.BOOLEAN);
        } finally { environment.domainDepth(-1); }
    }

    static SqlException notNull(String domain) { return new SqlException("23502", "domain " + domain + " does not allow null values"); }
    static SqlException violation(String domain, String constraint) { return new SqlException("23514", "value for domain " + domain + " violates check constraint \"" + constraint + "\""); }

    private record Direct(String name, Plan base, boolean notNull, List<String> names, List<ScalarPlan.Expression> checks, List<ScalarPlan.Frame> frames) implements Plan {
        public void apply(SqlValue value, CostMeter meter) {
            if (base != null && !value.isNull()) base.apply(value, meter);
            if (notNull && value.isNull()) throw DomainChecks.notNull(name);
            for (int i = 0; i < checks.size(); i++) {
                ScalarPlan.Frame frame = frames.get(i); List<SqlValue> saved = frame.values;
                frame.values = List.of(value);
                SqlValue result;
                try { result = checks.get(i).run(meter); } finally { frame.values = saved; }
                if (!result.isNull() && !result.asBoolean()) throw violation(name, names.get(i));
            }
        }
    }
    private record Elements(Plan element) implements Plan {
        public void apply(SqlValue value, CostMeter meter) {
            if (value.isNull() || value.type().kind() != SqlType.Kind.ARRAY) return;
            for (SqlValue item : value.asArray().elements()) element.apply(item, meter);
        }
    }
    private record Fields(int[] indexes, List<Plan> plans) implements Plan {
        public void apply(SqlValue value, CostMeter meter) {
            if (value.isNull() || !value.type().isComposite()) return;
            List<SqlValue> fields = value.asComposite();
            for (int i = 0; i < indexes.length; i++) if (indexes[i] < fields.size()) plans.get(i).apply(fields.get(indexes[i]), meter);
        }
    }
}
