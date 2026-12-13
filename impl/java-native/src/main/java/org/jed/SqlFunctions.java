package org.jed;

import java.util.ArrayList;
import java.util.Collections;
import java.util.Comparator;
import java.util.HashSet;
import java.util.List;
import java.util.Set;
import java.util.stream.Stream;
import static org.jed.RoutineCatalog.*;

/** Main-database scalar LANGUAGE internal definitions (builtin-registration.md D12a). */
final class SqlFunctions {
    private SqlFunctions() {}
    static Stream<Function> definitions(Engine.Snapshot snapshot) {
        return snapshot.routines().stream().filter(Function.class::isInstance).map(Function.class::cast);
    }
    static Stream<List<SqlValue>> rows(Engine.Snapshot snapshot) {
        return definitions(snapshot).sorted(Comparator.comparing(Function::key, SqlText::compare)).map(fn -> {
            String args = String.join(", ", fn.parameters().stream().map(p -> (p.variadic() ? "VARIADIC " : "")
                + (p.name() == null ? "" : TextQuotes.identifier(p.name()) + " ") + p.type()
                + (p.defaultText() == null ? "" : " DEFAULT " + p.defaultText())).toList());
            String result = switch (fn.returns()) {
                case 1 -> "SETOF " + fn.result();
                case 2 -> "TABLE(" + String.join(", ", fn.fields().stream().map(f -> TextQuotes.identifier(f.name()) + " " + f.type()).toList()) + ")";
                default -> fn.result();
            };
            String sql = "CREATE FUNCTION " + TextQuotes.identifier(fn.name()) + "(" + args + ") RETURNS " + result
                + " LANGUAGE internal" + (fn.returns() == 3 ? " WINDOW" : "") + " AS " + TextQuotes.literal(fn.kernel());
            return List.of(SqlValue.ofText(fn.name()), SqlValue.ofText(args), SqlValue.ofText(result), SqlValue.ofText(fn.kernel()), SqlValue.ofText(sql));
        });
    }
    private static SqlException unavailable(String name) { return new SqlException("XX002", "unavailable kernel: " + name); }
    private static SqlException missing(String name) { return new SqlException("42883", "function does not exist: " + name); }
    private static SqlException invalid(String message) { return new SqlException("42P13", message); }
    private static SqlException duplicate(String key) { return new SqlException("42723", "function already exists: " + key); }
    private static SqlException dependent(String key) { return new SqlException("2BP01", "dependent objects use " + key); }
    static KernelCatalog.Fact kernel(String name) {
        for (var fact : KernelCatalog.FACTS) if (fact.name().equals(name)) return fact;
        return null;
    }
    static final Set<String> POLY = Set.of("any", "anyelement", "anycompatible", "anycompatiblearray", "anyarray", "anyenum", "anyrange");
    static String declaration(SqlParser.TypeName syntax, ScalarPlan.Resolver resolver) {
        if (POLY.contains(syntax.name()) || syntax.name().equals("record")) return syntax.name();
        if (resolver.environment() != null && resolver.environment().readRoot != null
                && resolver.environment().readRoot.tables().containsKey(syntax.name())) {
            if (syntax.dimensions() > 0) throw new SqlException("0A000", "arrays of table row types are unsupported");
            return syntax.name();
        }
        return resolver.declaredType(syntax).declared();
    }
    static SqlType type(String spelling, ScalarPlan.Resolver resolver) {
        if (POLY.contains(spelling)) return SqlType.UNKNOWN;
        if (resolver.environment() != null && resolver.environment().readRoot != null) {
            var table = resolver.environment().readRoot.tables().get(spelling);
            if (table != null) return SqlType.record(table.columns().stream().map(c -> new SqlType.Field(c.name(), c.type())).toList());
        }
        boolean array = spelling.endsWith("[]");
        return resolver.declaredType(new SqlParser.TypeName(array ? spelling.substring(0, spelling.length()-2) : spelling, -1, -1, array ? 1 : 0));
    }
    static boolean meets(KernelCatalog.Slot slot, SqlType use) {
        SqlType type = use.erased().withoutModifiers();
        if (!slot.layout()) return slot.names().contains(type.toString());
        if (type.isHost()) return slot.names().contains(type.hostStorageClass().id());
        if (!TypeDirectory.scalar(type) || type.kind() == SqlType.Kind.ENUM) return false;
        return slot.names().contains(TypeDirectory.preloaded(TypeDirectory.name(type)).layoutClass());
    }
    private static void checkContract(Function fn, KernelCatalog.Fact kernel, ScalarPlan.Resolver resolver) {
        if (!kernel.available()) throw new SqlException("0A000", "unavailable for registration: " + fn.kernel());
        if (!kernel.kind().equals("scalar") || fn.returns() != 0 || fn.parameters().size() != kernel.args().size()
            || !meets(kernel.result(), type(fn.result(), resolver))) throw new SqlException("22023", "kernel signature mismatch");
        for (int i = 0; i < fn.parameters().size(); i++) {
            if (!meets(kernel.args().get(i), type(fn.parameters().get(i).type(), resolver)))
                throw new SqlException("22023", "kernel parameter type mismatch");
        }
    }
    static boolean names(Object syntax, String name) {
        if (syntax == null) return false;
        if (syntax instanceof List<?> list) return list.stream().anyMatch(child -> names(child, name));
        if (syntax instanceof SqlParser.Call call && call.name().equals(name)) return true;
        for (Object child : SqlParser.depthChildren(syntax)) if (names(child, name)) return true;
        return false;
    }
    private static boolean bound(List<HostDependencies.Dependency> deps, Function fn) {
        for (var dep : deps) if (dep.origin() == 1 && dep.name().equals(fn.name())
            && dep.spellings().subList(0, dep.arguments().size()).equals(fn.parameters().stream().map(Parameter::type).toList())) return true;
        return false;
    }
    private static boolean stored(Engine.Snapshot snapshot, Function fn) {
        for (var table : snapshot.tables().values()) {
            for (var index : table.indexes()) if (bound(index.hostDependencies(), fn)) return true;
            for (var check : table.checks()) if (bound(check.hostDependencies(), fn)) return true;
            for (var column : table.columns()) if (names(column.defaultValue(), fn.name())
                || column.generated() != null && bound(column.generated().dependencies(), fn)) return true;
        }
        return false;
    }
    private static int kind(int form) { return form == 2 ? 1 : form; }
    private static void checkKind(Function fn, Engine.Snapshot snapshot, QueryEnvironment env) {
        var name = fn.name();
        int form = kind(fn.returns());
        if (AggregatePlan.aggregateName(name)
                || form != 3 && (HostWindow.named(name, env.meter()) || WindowCatalog.FACTS.stream().anyMatch(f -> f.name().equals(name)))
                || form != 1 && (SetReturningCatalog.FACTS.stream().anyMatch(f -> f.name().equals(name))
                        || env.meter().environment().hosts().sets.stream().anyMatch(f -> f.name().equals(name)))
                || form != 0 && (FunctionCatalog.FACTS.stream().anyMatch(f -> f.name().equals(name))
                        || env.resolver().hostFunctions().stream().anyMatch(f -> f.name().equals(name)))
                || definitions(snapshot).anyMatch(f -> f.name().equals(name) && kind(f.returns()) != form))
            throw duplicate(name);
    }
    static Engine.Snapshot create(SqlParser.CreateFunction command, Engine.Snapshot snapshot, QueryEnvironment environment) {
        var resolver = environment.resolver();
        var params = new ArrayList<Parameter>();
        for (var p : command.parameters()) {
            String declared = declaration(p.type(), resolver);
            params.add(new Parameter(p.name(), declared, p.defaultValue() == null ? null : p.defaultValue().text(), p.variadic()));
        }
        String result = command.form() == 2 ? "" : declaration(command.result(), resolver);
        var fields = new ArrayList<Field>();
        if (command.form() == 2) {
            var seen = new HashSet<String>();
            if (command.fields().isEmpty()) throw invalid("empty function column list");
            for (var field : command.fields()) {
                if (field.name() == null || !seen.add(field.name()) || field.variadic() || field.defaultValue() != null)
                    throw invalid("invalid function column");
                String type = declaration(field.type(), resolver);
                if (POLY.contains(type)) throw new SqlException("0A000", "polymorphic TABLE column");
                fields.add(new Field(field.name(), type));
            }
        }
        if (command.form() == 1 && !result.equals("record") && !POLY.contains(result)
                && type(result, resolver).kind() == SqlType.Kind.COMPOSITE)
            throw new SqlException("0A000", "named composite set result");
        if (POLY.contains(result) && params.stream().noneMatch(p -> POLY.contains(p.type())))
            throw invalid("polymorphic output needs a polymorphic input");
        Function fn = new Function(command.name(), params, result, command.form(), fields, command.kernel(), 0);
        Function old = definitions(snapshot).filter(f -> f.key().equals(fn.key())).findFirst().orElse(null);
        if (old != null) {
            if (!command.replace()) throw duplicate(fn.key());
            if (old.returns() != fn.returns() && (old.returns() == 3 || fn.returns() == 3))
                throw new SqlException("42809", "cannot change routine kind");
            if (!old.result().equals(result) || !old.fields().equals(fields) || old.returns() != fn.returns()) throw invalid("cannot change function result");
            for (int i = 0; i < params.size(); i++) {
                var previous = old.parameters().get(i);
                if (previous.name() != null && !previous.name().equals(params.get(i).name())
                    || previous.defaultText() != null && params.get(i).defaultText() == null) throw invalid("cannot change parameter name or remove default");
            }
            if (!params.equals(old.parameters()) && stored(snapshot, old)) throw dependent(fn.key());
        }
        checkKind(fn, snapshot, environment);
        boolean defaults = false;
        Set<String> names = new HashSet<>();
        for (var p : params) {
            if (p.name() != null && !names.add(p.name())) throw invalid("duplicate parameter name");
            if (p.variadic() && (p != params.getLast() || !(p.type().endsWith("[]") || p.type().equals("anyarray") || p.type().equals("anycompatiblearray"))))
                throw invalid("VARIADIC needs a final array parameter");
            if (p.defaultText() != null) defaults = true;
            else if (defaults) throw invalid("non-default parameter follows a default");
        }
        var hosts = environment.meter().environment().hosts();
        var window = hosts.windowKernels.get(fn.kernel());
        var set = hosts.setKernels.get(fn.kernel());
        if (window != null) window.validate(fn, command);
        else if (set != null) set.validate(fn, command);
        else {
            if (command.rows() != null || fn.returns() == 3) throw new SqlException("22023", "invalid kernel kind");
            var fact = kernel(fn.kernel());
            long cost = 1;
            if (fact == null) {
                var host = environment.meter().environment().hosts().kernels.get(fn.kernel());
                if (host == null) throw missing(fn.kernel());
                host.validate(fn, resolver);
                fact = host.fact(); cost = host.cost();
            } else checkContract(fn, fact, resolver);
            if (command.volatility() != null && !command.volatility().equals(fact.volatility())
                || command.strict() != null && command.strict() != fact.strict()
                || command.leakproof() != null && command.leakproof() == fact.traps() || command.cost() != null && command.cost() != cost)
                throw new SqlException("22023", "function facts differ from kernel");
        }
        for (var p : command.parameters()) if (p.defaultValue() != null) {
            DefaultExpression.validate(p.defaultValue());
            Engine.assignment(resolver, p.defaultValue().expression(), resolver.declaredType(p.type()));
        }
        var definitions = new ArrayList<>(snapshot.routines());
        definitions.remove(old);
        definitions.add(fn);
        return snapshot.withRoutines(definitions);
    }
    private static Function target(SqlParser.FunctionTarget target, Engine.Snapshot snapshot, QueryEnvironment environment, boolean ifExists) {
        String key = target.parameters() == null ? null : signature(target.name(),
            target.parameters().stream().map(p -> environment.resolver().declaredType(p.type()).declared()).toList());
        var candidates = definitions(snapshot).filter(f -> f.name().equals(target.name()) && (key == null || f.key().equals(key))).toList();
        if (candidates.size() > 1) throw new SqlException("42725", "ambiguous function: " + target.name());
        if (!candidates.isEmpty()) return candidates.getFirst();
        if (SqlAggregates.definitions(snapshot).anyMatch(a -> a.name().equals(target.name()) && (key == null || a.key().equals(key))))
            throw new SqlException("42809", "not a function: " + target.name());
        if (ifExists) return null;
        throw missing(target.name());
    }
    private static SqlParser.Expr defaultValue(Parameter parameter) {
        var expression = new SqlParser("SELECT " + parameter.defaultText()).parse().items().getFirst().expression();
        DefaultExpression.validate(expression);
        return expression;
    }
    private static boolean mentions(Function user, String name) {
        for (var param : user.parameters()) if (param.defaultText() != null && names(defaultValue(param), name)) return true;
        return false;
    }
    static void verifyShape(Engine.Snapshot snapshot, String name, SqlType replacement, QueryEnvironment environment) {
        if (!usesType(snapshot, name)) return;
        var resolver = environment.resolver();
        for (var fn : definitions(snapshot).toList()) {
            if (!name.equals(fn.result()) && fn.parameters().stream().noneMatch(p -> name.equals(p.type()))) continue;
            var kernel = environment.meter().environment().hosts().kernels.get(fn.kernel());
            if (kernel == null) continue;
            var args = fn.parameters().stream().map(p -> name.equals(p.type()) ? replacement : type(p.type(), resolver)).toList();
            var result = name.equals(fn.result()) ? replacement : type(fn.result(), resolver);
            if (!kernel.contract().accepts(args, result)) throw dependent(fn.key());
        }
    }
    static boolean usesType(Engine.Snapshot snapshot, String type) {
        return definitions(snapshot).anyMatch(fn -> type.equals(fn.result())
            || fn.parameters().stream().anyMatch(p -> type.equals(p.type()))
            || fn.fields().stream().anyMatch(f -> type.equals(f.type())));
    }
    static Engine.Snapshot dropTypes(List<String> types, Engine.Snapshot snapshot, boolean cascade, Engine engine) {
        var signatures = new HashSet<>(types);
        for (var type : types) signatures.add(type + "[]");
        var users = definitions(snapshot).filter(fn -> signatures.contains(fn.result())
            || fn.parameters().stream().anyMatch(p -> signatures.contains(p.type()))
            || fn.fields().stream().anyMatch(f -> signatures.contains(f.type()))).toList();
        if (!users.isEmpty() && !cascade) throw dependent(users.getFirst().key());
        return remove(users, snapshot, cascade, engine, null);
    }
    static Engine.Snapshot drop(SqlParser.DropFunction command, Engine.Snapshot snapshot, QueryEnvironment environment, Engine engine) {
        var targets = new ArrayList<Function>();
        for (var ref : command.targets()) {
            var fn = target(ref, snapshot, environment, command.ifExists());
            if (fn != null && !targets.contains(fn)) targets.add(fn);
        }
        return remove(targets, snapshot, command.cascade(), engine, environment);
    }
    private static boolean viewDefaultUses(Function fn, Engine.View view) {
        for (var column : view.columns()) if (column.defaultText() != null
                && names(CatalogCodec.storedExpression(column.defaultText(), "view default"), fn.name())) return true;
        return false;
    }
    private static boolean viewUses(Function fn, Engine.View view, QueryEnvironment environment) {
        if (viewDefaultUses(fn, view)) return true;
        if (!names(view.query(), fn.name())) return false;
        if (environment == null) return true;
        QueryEnvironment trace = environment.viewScope(view.name()).shape();
        trace.selectedFunctions = new HashSet<>();
        try (QueryPlan plan = trace.plan(view.query())) {
            return trace.selectedFunctions.contains(fn.key());
        } catch (SqlException cannotResolve) {
            return true; // A broken view retains the conservative name dependency.
        }
    }
    private static Engine.Snapshot remove(List<Function> targets, Engine.Snapshot snapshot, boolean cascade, Engine engine,
                                          QueryEnvironment environment) {
        if (targets.isEmpty()) return snapshot;
        var dropping = new ArrayList<>(targets);
        var views = new ArrayList<String>();
        for (int i = 0; i < dropping.size(); i++) {
            var fn = dropping.get(i);
            var bindingUsers = SqlBindings.users(snapshot, fn);
            if (!bindingUsers.isEmpty()) {
                if (!cascade) throw dependent(fn.key());
                snapshot = SqlBindings.remove(bindingUsers, snapshot, true, engine, environment);
            }
            var users = SqlAggregates.definitions(snapshot).filter(a -> SqlAggregates.uses(a, fn)).toList();
            if (!users.isEmpty()) snapshot = SqlAggregates.remove(users, snapshot, cascade, engine, environment, true);
            if (stored(snapshot, fn)) {
                if (cascade) throw new SqlException("0A000", "cannot cascade into stored expressions");
                throw dependent(fn.key());
            }
            for (var user : definitions(snapshot).toList()) if (!dropping.contains(user) && mentions(user, fn.name())) {
                if (!cascade) throw dependent(fn.key());
                dropping.add(user);
            }
            for (var view : snapshot.views().values()) if (viewUses(fn, view, environment)) {
                if (!cascade) throw dependent(fn.key());
                if (!views.contains(view.name())) views.add(view.name());
            }
        }
        if (!views.isEmpty()) snapshot = engine.dropViews(views, snapshot);
        var definitions = new ArrayList<>(snapshot.routines());
        definitions.removeAll(dropping);
        return snapshot.withRoutines(definitions);
    }
    static Engine.Snapshot rename(SqlParser.RenameFunction command, Engine.Snapshot snapshot, QueryEnvironment environment) {
        var old = target(command.target(), snapshot, environment, false);
        if (AggregatePlan.aggregateName(command.name())) throw duplicate(command.name());
        var fn = new Function(command.name(), old.parameters(), old.result(), old.returns(), old.fields(), old.kernel(), old.version());
        checkKind(fn, snapshot, environment);
        if (definitions(snapshot).anyMatch(f -> f.key().equals(fn.key()))) throw duplicate(fn.key());
        if (stored(snapshot, old) || !SqlBindings.users(snapshot, old).isEmpty() || definitions(snapshot).anyMatch(user -> mentions(user, old.name()))
                || snapshot.views().values().stream().anyMatch(v -> viewDefaultUses(old, v) || names(v.query(), old.name())))
            throw new SqlException("0A000", "cannot rename a function with stored uses");
        var definitions = new ArrayList<>(snapshot.routines());
        definitions.set(definitions.indexOf(old), fn);
        return snapshot.withRoutines(definitions);
    }
    record Call(Function definition, KernelCatalog.Fact kernel, ScalarPlan.Expression body) implements ScalarPlan.Eval {
        public SqlValue run(CostMeter meter) { return body.run(meter); }
        HostDependencies.Dependency dependency(String role) {
            var spelling = new ArrayList<>(definition.parameters().stream().map(Parameter::type).toList());
            spelling.add(definition.result());
            return new HostDependencies.Dependency(definition.name(), Collections.nCopies(definition.parameters().size(), SqlType.UNKNOWN),
                SqlType.UNKNOWN, definition.kernel(), definition.version(), List.of(role), 1, spelling);
        }
    }
    static boolean current(HostDependencies.Dependency dep, CostMeter meter) {
        return meter != null && meter.routines.stream().anyMatch(definition -> definition instanceof Function fn
            && bound(List.of(dep), fn) && fn.result().equals(dep.spellings().getLast()) && fn.kernel().equals(dep.componentId())
            && fn.version() == dep.semanticVersion() && fn.version() == 0 && (kernel(fn.kernel()) != null || meter.environment().hosts().kernels.containsKey(fn.kernel()) || meter.environment().hosts().windowKernels.containsKey(fn.kernel()) || meter.environment().hosts().setKernels.containsKey(fn.kernel())));
    }
    static Function hostSignature(String name, List<String> slots, String result, int form, String kernel, List<String> names, List<String> defaults) {
        int n = slots.size(), start = n - defaults.size();
        if (start < 0 || !names.isEmpty() && names.size() != n) throw new SqlException("22023", "invalid function signature");
        var params = new ArrayList<Parameter>();
        for (int i = 0; i < n; i++)
            params.add(new Parameter(names.isEmpty() ? null : names.get(i), slots.get(i), i < start ? null : defaults.get(i - start), false));
        return new Function(name, params, result, form, List.of(), kernel, 0);
    }
    static Candidate nonScalar(SqlParser.Call syntax, ScalarPlan.Resolver resolver, List<Function> registered, int form) {
        var functions = new ArrayList<>(registered);
        for (var d : resolver.meter().routines) if (d instanceof Function fn && kind(fn.returns()) == form) functions.add(fn);
        Candidate best = null;
        boolean tie = false;
        for (var fn : functions) {
            if (!fn.name().equals(syntax.name())) continue;
            var candidate = match(fn, syntax, resolver);
            if (candidate == null) continue;
            if (best == null || candidate.score() < best.score()) { best = candidate; tie = false; }
            else if (candidate.score() == best.score() && !registered.contains(best.fn())) tie = true;
        }
        if (tie) throw new SqlException("42725", "ambiguous function: " + syntax.name());
        var env = resolver.environment();
        if (best != null && !registered.contains(best.fn()) && env != null && env.selectedFunctions != null)
            env.selectedFunctions.add(best.fn().key());
        return best;
    }
    static List<ScalarPlan.Expression> inputs(Candidate best, ScalarPlan.Resolver resolver) {
        var fn = best.fn();
        var env = resolver.environment();
        List<ScalarPlan.Expression> inputs = new ArrayList<>();
        for (int i = 0; i < fn.parameters().size(); i++) {
            Parameter parameter = fn.parameters().get(i);
            SqlParser.Expr arg = best.args().get(i);
            SqlType target = type(parameter.type(), resolver);
            if (arg == null) {
                if (env.meter().routineDepth >= 32 || ++env.meter().expandedDefaults > 4096) throw new SqlException("54001", "function defaults nested too deeply");
                env.meter().routineDepth++;
                try {
                    var value = defaultValue(parameter);
                    env.meter().privileges().checkDefault(value, env);
                    inputs.add(Engine.assignment(env.resolver(), value, target));
                } finally { env.meter().routineDepth--; }
            } else if (POLY.contains(parameter.type())) {
                var input = resolver.resolve(arg, null);
                if (input.type() == SqlType.UNKNOWN || HostFunctions.unknownSlot(arg)) throw SqlException.typeMismatch("could not determine polymorphic type");
                inputs.add(input);
            } else if (target.kind() == SqlType.Kind.RECORD) inputs.add(resolver.resolve(arg, null));
            else inputs.add(Engine.assignment(resolver, arg, target));
        }
        return List.copyOf(inputs);
    }
    record Candidate(Function fn, List<SqlParser.Expr> args, int score) {}
    private static Candidate match(Function fn, SqlParser.Call call, ScalarPlan.Resolver resolver) {
        boolean variadic = !fn.parameters().isEmpty() && fn.parameters().getLast().variadic();
        if (variadic) {
            int fixed = fn.parameters().size() - 1;
            if (call.args().size() <= fixed || call.args().stream().anyMatch(SqlParser.NamedArgument.class::isInstance)) return null;
            var values = new ArrayList<>(call.args().subList(0, fixed));
            var tail = call.args().subList(fixed, call.args().size());
            if (tail.getLast() instanceof SqlParser.Unary spread && spread.op().equals("variadic")) {
                if (tail.size() != 1) return null;
                values.add(spread.value());
            } else values.add(new SqlParser.ArrayConstructor(tail, null));
            call = new SqlParser.Call(call.name(), values);
        }
        if (fn.parameters().size() < call.args().size()) return null;
        var args = new ArrayList<SqlParser.Expr>(Collections.nCopies(fn.parameters().size(), null));
        int score = 0;
        for (int i = 0; i < call.args().size(); i++) {
            int index = i;
            SqlParser.Expr arg = call.args().get(i);
            if (arg instanceof SqlParser.NamedArgument named) {
                index = 0;
                while (index < args.size() && !named.name().equals(fn.parameters().get(index).name())) index++;
                if (index == args.size()) return null;
                arg = named.value();
            }
            if (args.set(index, arg) != null) return null;
            if (POLY.contains(fn.parameters().get(index).type())) { score += 100; continue; }
            if (HostFunctions.unknownSlot(arg)) continue;
            var target = type(fn.parameters().get(index).type(), resolver).erased();
            int cost = HostFunctions.conversion(resolver.resolve(arg, null).type(), target, HostFunctions.origin(arg), HostCasts.registry(resolver));
            if (cost == Integer.MAX_VALUE) return null;
            score += cost;
        }
        for (int i = 0; i < args.size(); i++) if (args.get(i) == null && fn.parameters().get(i).defaultText() == null) return null;
        return new Candidate(fn, args, score);
    }
    static boolean cheaper(SqlParser.Call call, ScalarPlan.Resolver resolver, int hostCost) {
        var env = resolver.environment();
        if (env == null || env.readRoot == null) return false;
        for (var d : env.readRoot.routines()) if (d instanceof Function fn && fn.returns() == 0 && fn.name().equals(call.name())) {
            var candidate = match(fn, call, resolver);
            if (candidate != null && candidate.score() < hostCost) return true;
        }
        return false;
    }
    static ScalarPlan.Expression resolve(SqlParser.Call syntax, ScalarPlan.Resolver resolver) {
        var env = resolver.environment();
        if (env == null || env.readRoot == null || env.readRoot.routines().isEmpty()) return null;
        Candidate best = null;
        boolean tie = false;
        for (var definition : env.readRoot.routines()) {
            if (!(definition instanceof Function fn) || fn.returns() != 0 || !fn.name().equals(syntax.name())) continue;
            if (resolver.routinePins != null && !bound(resolver.routinePins, fn)) continue;
            Candidate candidate = match(fn, syntax, resolver);
            if (candidate == null) continue;
            if (best == null || candidate.score() < best.score()) { best = candidate; tie = false; }
            else if (candidate.score() == best.score()) tie = true;
        }
        if (best == null) return null;
        if (resolver.routinePins == null && syntax.args().stream().noneMatch(SqlParser.NamedArgument.class::isInstance)
                && FunctionCatalog.FACTS.stream().anyMatch(f -> f.name().equals(syntax.name()) && f.arity() == syntax.args().size())) {
            var actual = syntax.args().stream().map(a -> resolver.resolve(a, null)).toList();
            if (HostFunctions.builtinScore(syntax, actual) <= best.score()) return null;
        }
        if (tie) throw new SqlException("42725", "ambiguous function: " + syntax.name());
        if (syntax.distinct() || syntax.filter() != null || !syntax.order().isEmpty() || syntax.withinGroup())
            throw new SqlException("42809", "aggregate decoration on scalar function");
        Function fn = best.fn();
        if (env.selectedFunctions != null) env.selectedFunctions.add(fn.key());
        SqlType result = type(fn.result(), resolver).erased();
        var kernel = kernel(fn.kernel());
        var host = env.meter().environment().hosts().kernels.get(fn.kernel());
        if (kernel == null && host != null) {
            host.validate(fn, resolver); kernel = host.fact();
        } else if (kernel == null || fn.version() != 0 || !kernel.available())
            return new ScalarPlan.Expression(result, meter -> { throw unavailable(fn.kernel()); });
        else checkContract(fn, kernel, resolver);
        var inputs = inputs(best, resolver);
        if (result == SqlType.UNKNOWN) {
            var first = inputs.getFirst().type();
            result = fn.result().endsWith("array") || first.kind() != SqlType.Kind.ARRAY ? first : first.element();
        }
        ScalarPlan.Expression body = host == null ? EngineKernel.bind(kernel, inputs, result) : host.bind(inputs, result);
        if (!body.type().equals(result)) throw new SqlException("0A000", "kernel result layout is not supported");
        return new ScalarPlan.Expression(result, new Call(fn, kernel, body), body.constant(), body.collation());
    }
}
