package org.jed;

import java.util.ArrayList;
import java.util.List;
import java.util.TreeSet;

/** Persisted resolved signatures pin host implementations without making table reads need their code. */
final class HostDependencies {
    private HostDependencies() {}
    record Dependency(String name, List<SqlType> arguments, SqlType result, String componentId, long semanticVersion, List<String> roles, int origin, List<String> spellings) {
        Dependency(String name, List<SqlType> arguments, SqlType result, String componentId, long semanticVersion, List<String> roles) {
            this(name, arguments, result, componentId, semanticVersion, roles, 0, java.util.Collections.nCopies(arguments.size()+1, ""));
        }
        Dependency { arguments = List.copyOf(arguments); roles = List.copyOf(roles); spellings = List.copyOf(spellings); }
        boolean concrete() { return origin == 0 && spellings.stream().allMatch(String::isEmpty); }
        String argumentName(int i) { return spellings.get(i).isEmpty() ? TypeDirectory.name(arguments.get(i)) : spellings.get(i); }
        HostFunction schemaFunction(ScalarPlan.Resolver resolver) {
            if (origin == 1) {
                // Open may precede the function catalog. A persisted SQL
                // signature supplies a schema-only type for expression keys.
                try {
                    var params = spellings.subList(0, arguments.size()).stream()
                        .map(t -> SqlFunctions.type(t, resolver).erased()).toList();
                    var returns = SqlFunctions.type(spellings.getLast(), resolver).erased();
                    return HostFunction.scalar(name, params, returns, ignored -> { throw new IllegalStateException("schema-only SQL function"); });
                } catch (SqlException unsupported) { return null; }
            }
            if (!concrete()) return null;
            return HostFunction.scalar(name, arguments, result, ignored -> { throw new IllegalStateException("schema-only host function"); }).volatility(HostFunction.Volatility.IMMUTABLE).component(componentId, semanticVersion);
        }
    }
    static int compare(Dependency a, Dependency b) {
        int order = SqlText.compare(a.name(), b.name()); if (order != 0) return order;
        for (int i = 0; i < Math.min(a.arguments().size(), b.arguments().size()); i++) {
            // v74: argument types compare by their names (a preloaded type's id), not their encoded references.
            order = SqlText.compare(a.argumentName(i), b.argumentName(i)); if (order != 0) return order;
        }
        order = Integer.compare(a.arguments().size(), b.arguments().size());
        return order != 0 ? order : Integer.compare(a.origin(), b.origin());
    }
    static void verify(SqlParser.StoredExpression expression, ScalarPlan.Resolver resolver, boolean index) {
        resolver.pinned(expression.dependencies());
        HostCasts.registry(resolver);
        require(expression.dependencies(), resolver.meter());
        if (!expression.dependencies().equals(collect(expression, resolver, index)))
            throw new SqlException("XX002", "persisted function binding changed");
    }
    // One sorted entry per resolved signature across the entire expression list (format v91).
    private static void add(TreeSet<Dependency> entries, Dependency dep) {
        Dependency old = entries.ceiling(dep);
        if (old != null && compare(old, dep) == 0) {
            TreeSet<String> roles = new TreeSet<>(SqlText::compare);
            roles.addAll(old.roles()); roles.addAll(dep.roles());
            entries.remove(old);
            dep = new Dependency(dep.name(), dep.arguments(), dep.result(), dep.componentId(), dep.semanticVersion(), List.copyOf(roles), dep.origin(), dep.spellings());
        }
        entries.add(dep);
    }
    static List<Dependency> collect(SqlParser.Expr syntax, ScalarPlan.Resolver resolver, boolean index) {
        TreeSet<Dependency> dependencies = new TreeSet<>(HostDependencies::compare); visit(syntax, resolver, index, dependencies);
        if (dependencies.size() > 65535) throw new SqlException("54000", "too many host dependencies");
        return List.copyOf(dependencies);
    }
    private static void visit(SqlParser.Expr syntax, ScalarPlan.Resolver resolver, boolean index, TreeSet<Dependency> dependencies) {
        if (syntax == null) return;
        SqlParser.Expr expression = DefaultExpression.unwrap(syntax);
        for (SqlParser.Expr child : DefaultExpression.children(expression)) visit(child, resolver, index, dependencies);
        HostFunction function;
        String role;
        if (expression instanceof SqlParser.Cast cast) {
            var registry = HostCasts.registry(resolver);
            if (registry == null || registry.casts.isEmpty() || HostFunctions.unknownArgument(cast.value())) return;
            SqlType from = resolver.resolve(cast.value(), null).type(), to = resolver.declaredType(cast.target());
            if (from.kind() == SqlType.Kind.ARRAY && to.kind() == SqlType.Kind.ARRAY) { from = from.element(); to = to.element(); }
            var selected = HostCasts.find(registry, from, to, HostRegistry.CastContext.EXPLICIT);
            if (selected == null || selected.function().kernel() instanceof EngineKernel && selected.function().componentId() == null) return;
            function = selected.function(); role = "::";
        } else {
            ScalarPlan.Expression resolved;
            if (expression instanceof SqlParser.Binary binary && HostOperators.registered(binary.op(), resolver)) {
                resolved = resolver.resolve(binary, null);
                role = binary.op();
            } else if (expression instanceof SqlParser.Unary unary && (SqlParser.prefixOperator(unary.op()) || unary.op().equals("-"))) {
                resolved = resolver.resolve(unary, null);
                role = unary.op();
            } else if (expression instanceof SqlParser.Call call) {
                resolved = HostFunctions.resolve(call, resolver);
                if (resolved != null && resolved.eval() instanceof HostSignature.Call sig) {
                    var dependency = sig.signature().dependency(sig.registry());
                    if (dependency.componentId() == null || dependency.componentId().isEmpty())
                        throw new SqlException("42P17", "persisted host function must declare a component identity");
                    add(dependencies, dependency); return;
                }
                if (resolved == null) {
                    resolved = SqlFunctions.resolve(call, resolver);
                    if (resolved != null && resolved.eval() instanceof SqlFunctions.Call sql) {
                        if (index && !sql.kernel().volatility().equals("immutable")) throw new SqlException("42P17", "index function must be immutable");
                        add(dependencies, sql.dependency(""));
                    }
                    return;
                }
                role = "";
            } else return;
            if (resolved == null || !(resolved.eval() instanceof HostFunctions.Call host)) return;
            function = host.function;
        }
        if (function.kernel() instanceof SqlBindings.Bound body) {
            if (index && function.volatility() != HostFunction.Volatility.IMMUTABLE) throw new SqlException("42P17", "index function must be immutable");
            add(dependencies, new SqlFunctions.Call(body.fn(), body.fact(), null).dependency(role));
            return;
        }
        if (function.componentId() == null || function.componentId().isEmpty() || index && function.volatility() != HostFunction.Volatility.IMMUTABLE)
            throw new SqlException("42P17", "persisted host function must declare a component identity" + (index ? " and be immutable" : ""));
        if (SqlText.encodedLength(function.name()) > 65535 || SqlText.encodedLength(function.componentId()) > 65535 || function.arguments().size() > 65535) throw new SqlException("54000", "host dependency metadata too large");
        add(dependencies, new Dependency(function.name(), function.arguments(), function.result(), function.componentId(), function.semanticVersion(), List.of(role)));
    }
    static List<Dependency> forIndex(Engine.Index index, Engine.Table table, QueryEnvironment environment) {
        return forIndex(index, table, environment, environment.resolver(table.bindings(null), new ScalarPlan.Frame()).persisted());
    }
    // New queries (including inference) must select the stored overload. Writes
    // and REINDEX resolve against pinned signatures even after new DDL.
    static boolean inferred(Engine.Index index, Engine.Table table, QueryEnvironment environment) {
        if (environment == null) return index.hostDependencies().stream().noneMatch(d -> d.origin() == 1);
        if (environment.meter().routines.isEmpty()) return true;
        if (index.predicate() == null && index.keys().stream().noneMatch(k -> k.expression() != null)) return true;
        try { return index.hostDependencies().equals(forIndex(index, table, environment)); }
        catch (SqlException unavailable) { return false; }
    }
    static List<Dependency> forIndex(Engine.Index index, Engine.Table table, QueryEnvironment environment, ScalarPlan.Resolver resolver) {
        TreeSet<Dependency> dependencies = new TreeSet<>(HostDependencies::compare);
        for (Engine.IndexKey key : index.keys()) if (key.expression() != null) for (Dependency dep : collect(key.expression(), resolver, true)) add(dependencies, dep);
        for (Dependency dep : collect(index.predicate(), resolver, true)) add(dependencies, dep);
        var exclusion = Exclusions.forIndex(table, index.name());
        if (index.kind() == 2 && exclusion != null) for (int i = 0; i < index.keys().size(); i++) {
            var key = index.keys().get(i);
            String operator = exclusion.operators().get(i);
            if (key.opclass() == null || operator.equals("=")) continue;
            var fn = Exclusions.hostOperator(key.type(), operator);
            if (fn.componentId() == null || fn.componentId().isEmpty()) throw new SqlException("42P17", "missing exclusion operator component identity");
            add(dependencies, new Dependency(fn.name(), fn.arguments(), fn.result(), fn.componentId(), fn.semanticVersion(), List.of(operator)));
        }
        if (index.kind() == 1 && !dependencies.isEmpty()) throw new SqlException("42P17", "index method cannot persist host dependencies");
        return List.copyOf(dependencies);
    }
    // Overloads compare type names. A persisted signature also pins the concrete
    // positions' directory identities, including types used by no column.
    private static boolean available(SqlType type, Environment environment) {
        if (!type.isHost()) return true;
        HostType current = environment.hostType(type.name());
        return current != null && TypeDirectory.hostIdentity(current).equals(TypeDirectory.hostIdentity(type.hostType()));
    }
    static boolean available(Dependency dep, Environment environment) {
        for (int i = 0; i < dep.arguments().size(); i++)
            if (dep.spellings().get(i).isEmpty() && !available(dep.arguments().get(i), environment)) return false;
        return !dep.spellings().getLast().isEmpty() || available(dep.result(), environment);
    }
    private static boolean generic(Dependency dep, Environment env) {
        var registry = env.hosts();
        return registry.signatures.getOrDefault(dep.name(), List.of()).stream()
            .anyMatch(s -> dep.equals(s.dependency(registry)));
    }
    static boolean matches(List<Dependency> dependencies, CostMeter meter) {
        Environment environment = meter.environment();
        for (Dependency dependency : dependencies) {
            if (dependency.origin() == 1 && SqlFunctions.current(dependency, meter)) continue;
            if (!available(dependency, environment)) return false;
            if (generic(dependency, environment)) continue;
            if (!dependency.concrete()) return false;
            HostFunction current = environment.exactFunction(dependency.name(), dependency.arguments());
            if (current == null || !same(dependency, current, meter.routineRegistry == null ? environment.hosts() : meter.routineRegistry)) return false;
        }
        return true;
    }
    static void require(List<Dependency> dependencies, CostMeter meter) {
        Environment environment = meter.environment();
        for (Dependency dependency : dependencies) {
            if (dependency.origin() == 1 && SqlFunctions.current(dependency, meter)) continue;
            if (!available(dependency, environment)) throw new SqlException("XX002", "persisted signature type changed: " + dependency.name());
            if (generic(dependency, environment)) continue;
            if (!dependency.concrete()) throw new SqlException("XX002", "persisted routine is unavailable: " + dependency.name());
            HostFunction current = environment.exactFunction(dependency.name(), dependency.arguments());
            if (current == null) throw new SqlException("42883", "missing host function: " + dependency.name());
            if (!same(dependency, current, meter.routineRegistry == null ? environment.hosts() : meter.routineRegistry)) throw new SqlException("XX002", "persisted host function component/version differs: " + dependency.name());
        }
    }
    private static boolean same(Dependency dependency, HostFunction function, HostRegistry registry) {
        if (!dependency.result().equals(function.result()) || !dependency.componentId().equals(function.componentId())
                || dependency.semanticVersion() != function.semanticVersion()) return false;
        for (String role : dependency.roles()) {
            if (role.isEmpty()) continue;
            if (role.equals("::")) {
                if (registry.casts.stream().noneMatch(cast -> cast.function() == function)) return false;
            } else {
                var operators = function.arguments().size() == 1 ? registry.prefixes : registry.operators;
                if (operators.stream().noneMatch(op -> op.symbol().equals(role) && op.function() == function)) return false;
            }
        }
        return true;
    }
}
