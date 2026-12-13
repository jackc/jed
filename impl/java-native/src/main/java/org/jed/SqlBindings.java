package org.jed;

import java.util.ArrayList;
import java.util.Comparator;
import java.util.List;
import java.util.stream.Stream;

import static org.jed.RoutineCatalog.*;

/** The operator and cast groups of the database routine catalog (D12b). */
final class SqlBindings {
    private SqlBindings() {}
    private static final List<String> RESTRICT = List.of("opaque", "match", "matching");
    private static final List<String> CONTEXT = List.of("explicit", "assignment", "implicit");
    private static SqlException invalid(String message) { return new SqlException("42P13", message); }
    private static SqlException duplicate(String name) { return new SqlException("42723", "operator already exists: " + name); }
    private static SqlException dependent(String name) { return new SqlException("2BP01", "dependent objects use " + name); }
    private static SqlException missing(String name) { return new SqlException("42883", "routine does not exist: " + name); }
    private static SqlException invalidCast() { return new SqlException("42P17", "invalid cast function"); }
    private static SqlException unsupported() { return new SqlException("0A000", "unsupported operator or cast definition"); }
    private static String spelling(SqlParser.TypeName name, ScalarPlan.Resolver resolver) {
        if (name == null) return "";
        if (SqlFunctions.POLY.contains(name.name())) throw unsupported();
        return SqlFunctions.declaration(name, resolver);
    }
    record Bound(Function fn, KernelCatalog.Fact fact, HostKernel host, List<SqlType> types) implements HostFunction.BatchKernel {
        ScalarPlan.Expression compile(List<ScalarPlan.Expression> args, SqlType result) {
            var inputs = new ArrayList<ScalarPlan.Expression>();
            for (int i = 0; i < args.size(); i++) {
                var arg = args.get(i);
                SqlType expected = types.get(i);
                inputs.add(arg.type().equals(expected) ? arg : new ScalarPlan.Expression(expected,
                    meter -> SqlCasts.cast(arg.run(meter), expected, meter), arg.constant()));
            }
            return host == null ? EngineKernel.bind(fact, inputs, result) : host.bind(inputs, result);
        }
        public void apply(List<List<SqlValue>> columns, List<SqlValue> output) {
            throw new SqlException("38004", "SQL function needs a bound statement");
        }
    }
    private static HostFunction lookup(String name, List<SqlType> args, ScalarPlan.Resolver resolver) {
        var meter = resolver.meter();
        var preloaded = meter.environment().exactFunction(name, args);
        if (preloaded != null) return preloaded;
        for (var d : meter.routines) if (d instanceof Function fn && fn.name().equals(name) && fn.returns() == 0
                && fn.parameters().stream().map(p -> SqlFunctions.type(p.type(), resolver)).toList().equals(args)) {
            var host = meter.environment().hosts().kernels.get(fn.kernel());
            var fact = host == null ? SqlFunctions.kernel(fn.kernel()) : host.fact();
            if (fact == null || !fact.available()) throw missing(name);
            return HostFunction.bound(new Bound(fn, fact, host, args), args, SqlFunctions.type(fn.result(), resolver));
        }
        throw missing(name);
    }
    static void install(HostRegistry registry, ScalarPlan.Resolver resolver) {
        for (var d : resolver.meter().routines) {
            try {
                if (d instanceof Operator o) {
                    var right = SqlFunctions.type(o.right(), resolver);
                    var left = o.left().isEmpty() ? null : SqlFunctions.type(o.left(), resolver);
                    var function = lookup(o.function(), left == null ? List.of(right) : List.of(left, right), resolver);
                    var operator = new HostRegistry.Operator(o.symbol(), function, left, right, o.commutator().isEmpty() ? null : o.commutator(), o.restrict());
                    (left == null ? registry.prefixes : registry.operators).add(operator);
                } else if (d instanceof Cast c) {
                    var source = SqlFunctions.type(c.source(), resolver); var target = SqlFunctions.type(c.target(), resolver);
                    if (source.hasDomain() || target.hasDomain()) continue;
                    var function = lookup(c.function(), List.of(source), resolver);
                    if (function.result().equals(target)) registry.casts.add(new HostRegistry.Cast(source, target, function, HostRegistry.CastContext.values()[c.context()]));
                }
            } catch (SqlException failure) {
                if (!List.of("42883", "42704").contains(failure.sqlState())) throw failure;
                // A definition without its function on reopen is inert (format.md).
            }
        }
    }
    static Engine.Snapshot apply(SqlParser.Statement command, Engine.Snapshot snapshot, QueryEnvironment env, Engine engine) {
        var resolver = env.resolver();
        var registry = HostCasts.registry(resolver);
        var routines = new ArrayList<>(snapshot.routines());
        if (command instanceof SqlParser.CreateOperator create) {
            var t = create.target(); var symbol = t.symbol();
            if (create.function() == null || t.right() == null) throw invalid("operator needs FUNCTION and RIGHTARG");
            if (t.left() != null && List.of("~~", "!~~", "~~*", "!~~*", "=", "!=", "<>", "<", ">", "<=", ">=").contains(symbol)) throw unsupported();
            if (t.left() == null ? !SqlParser.prefixOperator(symbol) && !symbol.equals("-")
                    : !SqlParser.genericOperator(symbol) && !FunctionCatalog.OVERLOADABLE_OPERATORS.contains(symbol)) throw unsupported();
            String lhs = spelling(t.left(), resolver), rhs = spelling(t.right(), resolver);
            var left = t.left() == null ? null : SqlFunctions.type(lhs, resolver);
            var right = SqlFunctions.type(rhs, resolver);
            if (exists(registry, symbol, left, right)) throw duplicate(symbol);
            var fn = lookup(create.function(), left == null ? List.of(right) : List.of(left, right), resolver);
            int restrict = RESTRICT.indexOf(create.restrict());
            if (restrict < 0) throw new SqlException("22023", "unknown restriction estimator");
            String commutator = create.commutator(), negator = create.negator();
            if (left == null && !commutator.isEmpty() || (!negator.isEmpty() || restrict > 0) && fn.result() != SqlType.BOOLEAN || negator.equals(symbol))
                throw invalid("invalid operator links or facts");
            for (var op : registry.operators) {
                if (op.symbol().equals(commutator) && op.left().equals(right) && op.right().equals(left)
                        && op.commutator() != null && !op.commutator().equals(symbol)) throw invalid("commutator already linked");
            }
            for (int i = 0; i < routines.size(); i++) if (routines.get(i) instanceof Operator o) {
                boolean commute = o.left().equals(rhs) && o.right().equals(lhs) && (o.commutator().equals(symbol) || commutator.equals(o.symbol()));
                boolean negate = o.left().equals(lhs) && o.right().equals(rhs) && (o.negator().equals(symbol) || negator.equals(o.symbol()));
                if (commute) { commutator = link(commutator, o.symbol()); link(o.commutator(), symbol); }
                if (negate) { negator = link(negator, o.symbol()); link(o.negator(), symbol); }
                if (commute || negate) routines.set(i, new Operator(o.symbol(), o.left(), o.right(), o.function(),
                    commute ? symbol : o.commutator(), negate ? symbol : o.negator(), o.restrict()));
            }
            routines.add(new Operator(symbol, lhs, rhs, create.function(), commutator, negator, restrict));
        } else if (command instanceof SqlParser.CreateCast create) {
            SqlType source = resolver.declaredType(create.source()), target = resolver.declaredType(create.target());
            if (builtin(source) && builtin(target)) throw new SqlException("42501", "cannot create a cast between built-in types");
            if (source.equals(target)) throw invalidCast();
            if (HostCasts.find(registry, source, target, HostRegistry.CastContext.EXPLICIT) != null)
                throw new SqlException("42710", "cast already exists");
            var f = create.function(); var args = f.parameters() == null ? List.of(source)
                : f.parameters().stream().map(p -> resolver.declaredType(p.type())).toList();
            HostFunction host;
            try { host = lookup(f.name(), args, resolver); }
            catch (SqlException e) {
                if (SqlFunctions.definitions(snapshot).anyMatch(h -> h.name().equals(f.name()) && h.returns() != 0)) throw invalidCast();
                if (f.parameters() == null && (resolver.hostFunctions().stream().anyMatch(h -> h.name().equals(f.name()))
                        || SqlFunctions.definitions(snapshot).anyMatch(h -> h.name().equals(f.name())))) throw invalidCast();
                throw e;
            }
            if (!args.equals(List.of(source)) || !host.result().equals(target)) throw invalidCast();
            routines.add(new Cast(source.declared(), target.declared(), f.name(), create.context()));
        } else if (command instanceof SqlParser.DropOperators drop) {
            var targets = new ArrayList<Definition>();
            for (var t : drop.targets()) {
                try {
                    String key = signature(t.symbol(), List.of(spelling(t.left(), resolver), spelling(t.right(), resolver)));
                    var match = routines.stream().filter(d -> d instanceof Operator && d.key().equals(key)).findFirst();
                    if (match.isPresent()) targets.add(match.get());
                    else if (exists(registry, t.symbol(), t.left() == null ? null : resolver.type(t.left()), resolver.type(t.right()))) throw dependent(key);
                    else if (!drop.ifExists()) throw missing(key);
                } catch (SqlException error) { if (!drop.ifExists() || !error.sqlState().equals("42704")) throw error; }
            }
            return remove(targets, snapshot, drop.cascade(), engine, env);
        } else if (command instanceof SqlParser.DropCast drop) {
            try {
                var source = resolver.declaredType(drop.source()); var target = resolver.declaredType(drop.target());
                var key = source.declared() + "," + target.declared();
                var match = routines.stream().filter(d -> d instanceof Cast && d.key().equals(key)).findFirst();
                if (match.isPresent()) return remove(List.of(match.get()), snapshot, drop.cascade(), engine, env);
                if (HostCasts.find(registry, source, target, HostRegistry.CastContext.EXPLICIT) != null) throw dependent(key);
                throw new SqlException("42704", "cast does not exist: " + key);
            } catch (SqlException error) { if (!drop.ifExists() || !error.sqlState().equals("42704")) throw error; }
        }
        return snapshot.withRoutines(routines);
    }
    private static boolean builtin(SqlType type) {
        return !type.hasDomain() && !type.isHost() && type.kind() != SqlType.Kind.ENUM && type.kind() != SqlType.Kind.COMPOSITE
            && (type.kind() != SqlType.Kind.ARRAY || builtin(type.element()));
    }
    private static boolean exists(HostRegistry registry, String symbol, SqlType left, SqlType right) {
        if (left == null) return symbol.equals("-") && (right.isNumeric() || right.kind() == SqlType.Kind.INTERVAL)
            || registry.prefixes.stream().anyMatch(o -> o.symbol().equals(symbol) && o.right().equals(right));
        return HostOperators.builtinAccepts(symbol, left, right) || registry.operators.stream()
            .anyMatch(o -> o.symbol().equals(symbol) && o.left().equals(left) && o.right().equals(right));
    }
    private static String link(String current, String next) {
        if (!current.isEmpty() && !current.equals(next)) throw invalid("operator already linked");
        return next;
    }
    private static String function(Definition d) { return d instanceof Operator o ? o.function() : ((Cast)d).function(); }
    static List<Definition> users(Engine.Snapshot snapshot, Function fn) {
        var args = fn.parameters().stream().map(Parameter::type).toList();
        return snapshot.routines().stream().filter(d -> d instanceof Operator o && o.function().equals(fn.name())
            && args.equals(o.left().isEmpty() ? List.of(o.right()) : List.of(o.left(),o.right()))
            || d instanceof Cast c && c.function().equals(fn.name()) && args.equals(List.of(c.source()))).toList();
    }
    private static boolean uses(Object syntax, Definition d) {
        if (syntax == null) return false;
        if (syntax instanceof List<?> list) return list.stream().anyMatch(n -> uses(n,d));
        if (d instanceof Operator op && (syntax instanceof SqlParser.Binary b && b.op().equals(op.symbol()) && !op.left().isEmpty()
                || syntax instanceof SqlParser.Unary u && u.op().equals(op.symbol()) && op.left().isEmpty())) return true;
        if (d instanceof Cast c && syntax instanceof SqlParser.Cast cast && cast.target().name().equals(c.target())) return true;
        for (var child : SqlParser.depthChildren(syntax)) if (uses(child,d)) return true;
        return false;
    }
    private static boolean stored(List<HostDependencies.Dependency> deps, Definition d) {
        String role = d instanceof Operator o ? o.symbol() : "::";
        return deps.stream().anyMatch(dep -> dep.name().equals(function(d)) && dep.roles().contains(role));
    }
    static Engine.Snapshot remove(List<Definition> targets, Engine.Snapshot snapshot, boolean cascade, Engine engine, QueryEnvironment environment) {
        var views = new ArrayList<String>();
        var routines = new ArrayList<>(snapshot.routines()); routines.removeAll(targets);
        for (var d : targets) {
            for (var table : snapshot.tables().values()) {
                if (table.checks().stream().anyMatch(c -> stored(c.hostDependencies(),d))
                        || table.indexes().stream().anyMatch(i -> stored(i.hostDependencies(),d))
                        || table.columns().stream().anyMatch(c -> c.generated() != null && stored(c.generated().dependencies(),d)
                            || c.defaultValue() != null && uses(c.defaultValue(),d))) {
                    if (cascade) throw unsupported();
                    throw dependent(d.key());
                }
            }
            for (var view : snapshot.views().values()) if (uses(view.query(),d)) {
                if (d instanceof Operator && environment != null) {
                    var trace = environment.viewScope(view.name()).shape(); trace.selectedFunctions = new java.util.HashSet<>();
                    try (var plan = trace.plan(view.query())) { if (!trace.selectedFunctions.contains(d.key())) continue; }
                    catch (SqlException unavailable) { /* A broken view retains a conservative name dependency. */ }
                }
                if (!cascade) throw dependent(d.key());
                if (!views.contains(view.name())) views.add(view.name());
            }
            if (d instanceof Operator gone) for (int i = 0; i < routines.size(); i++) if (routines.get(i) instanceof Operator o) {
                boolean comm = o.commutator().equals(gone.symbol()) && o.left().equals(gone.right()) && o.right().equals(gone.left());
                boolean neg = o.negator().equals(gone.symbol()) && o.left().equals(gone.left()) && o.right().equals(gone.right());
                if (comm || neg) routines.set(i, new Operator(o.symbol(), o.left(), o.right(), o.function(),
                    comm ? "" : o.commutator(), neg ? "" : o.negator(), o.restrict()));
            }
        }
        if (!views.isEmpty()) snapshot = engine.dropViews(views, snapshot);
        return snapshot.withRoutines(routines);
    }
    private static SqlValue text(String s) { return s.isEmpty() ? SqlValue.nullValue(SqlType.TEXT) : SqlValue.ofText(s); }
    static Stream<List<SqlValue>> rows(Engine.Snapshot snapshot, String table) {
        return snapshot.routines().stream().filter(d -> table.equals("jed_casts") ? d instanceof Cast : d instanceof Operator)
            .sorted(Comparator.comparing(Definition::key, SqlText::compare)).map(d -> {
                if (d instanceof Cast c) {
                    String context = CONTEXT.get(c.context());
                    String sql = "CREATE CAST (" + c.source() + " AS " + c.target() + ") WITH FUNCTION " + TextQuotes.identifier(c.function())
                        + "(" + c.source() + ")" + (c.context() == 0 ? "" : " AS " + context.toUpperCase(java.util.Locale.ROOT));
                    return List.of(text(c.source()), text(c.target()), text(c.function()), text(context), text(sql));
                }
                var o = (Operator)d;
                var opts = new ArrayList<String>(); opts.add("FUNCTION = " + TextQuotes.identifier(o.function()));
                if (!o.left().isEmpty()) opts.add("LEFTARG = " + o.left());
                opts.add("RIGHTARG = " + o.right());
                if (!o.commutator().isEmpty()) opts.add("COMMUTATOR = " + o.commutator());
                if (!o.negator().isEmpty()) opts.add("NEGATOR = " + o.negator());
                if (o.restrict() != 0) opts.add("RESTRICT = " + RESTRICT.get(o.restrict()));
                String sql = "CREATE OPERATOR " + o.symbol() + " (" + String.join(", ",opts) + ")";
                return List.of(text(o.symbol()), text(o.left()), text(o.right()), text(o.function()), text(o.commutator()),
                    text(o.negator()), text(RESTRICT.get(o.restrict())), text(sql));
            });
    }
}
