package org.jed;

import java.util.ArrayList;
import java.util.Comparator;
import java.util.HashSet;
import java.util.List;
import java.util.Set;
import java.util.function.Function;
import java.util.stream.Stream;
import org.jed.RoutineCatalog.Aggregate;

/** SQL aggregate declarations and preloaded engine aggregates (builtin-registration.md D12b). */
final class SqlAggregates {
    private SqlAggregates() {}
    /** Syntactic aggregate detection runs before the scalar resolver exists. */
    static final ThreadLocal<CostMeter> CURRENT = new ThreadLocal<>();
    private static final Set<String> PSEUDO = Set.of("any", "anyelement", "anyarray", "anycompatible", "anycompatiblearray", "anyenum", "anyrange");
    static Stream<Aggregate> definitions(Engine.Snapshot snapshot) {
        return snapshot.routines().stream().filter(Aggregate.class::isInstance).map(Aggregate.class::cast);
    }
    static boolean named(String name) {
        var env = HostTypes.CURRENT.get();
        if (env != null && env.hosts().ordered.stream().anyMatch(a -> a.name().equals(name))) return true;
        if (env != null && env.hosts().polymorphicAggregates.containsKey(name)) return true;
        if (env != null) for (var a : env.hosts().kernelAggregates) if (a.name().equals(name)) return true;
        var meter = CURRENT.get();
        if (meter != null) for (var d : meter.routines) if (d instanceof Aggregate a && a.name().equals(name)) return true;
        return false;
    }
    private static String type(SqlParser.TypeName name, ScalarPlan.Resolver resolver) {
        return PSEUDO.contains(name.name()) ? name.name() : resolver.declaredType(name).declared();
    }
    private static SqlException missing(String name) { return new SqlException("42883", "function does not exist: " + name); }
    private static SqlException duplicate(String name) { return new SqlException("42723", "duplicate routine: " + name); }
    private static SqlException invalid(String detail) { return new SqlException("42P13", detail); }
    private static SqlException dependent(String key) { return new SqlException("2BP01", "dependent objects use " + key); }

    static Aggregate engine(String name, List<String> args, String kernel, Function<String, SqlType> type) {
        var fact = SqlFunctions.kernel(kernel);
        if (fact == null) throw missing(kernel);
        if (!fact.available()) throw new SqlException("0A000", "unavailable aggregate kernel: " + kernel);
        if (!fact.kind().equals("aggregate") || fact.args().size() != args.size())
            throw new SqlException("22023", "invalid aggregate kernel signature");
        for (int i = 0; i < args.size(); i++) {
            String arg = args.get(i); var slot = fact.args().get(i);
            if (PSEUDO.contains(arg) ? !slot.names().contains(arg)
                    : type.apply(arg).hasDomain() || !SqlFunctions.meets(slot, type.apply(arg)))
                throw new SqlException("22023", "invalid aggregate kernel argument: " + arg);
        }
        return new Aggregate(name, args, "", "", "", 128, kernel, null, null, null, null, null, null, null, -1);
    }

    static Engine.Snapshot create(SqlParser.CreateAggregate command, Engine.Snapshot snapshot, QueryEnvironment env) {
        var target = command.target(); String name = target.name();
        if (FunctionCatalog.FACTS.stream().anyMatch(f -> f.name().equals(name))
                || WindowCatalog.FACTS.stream().anyMatch(f -> f.name().equals(name))
                || env.resolver().hostFunctions().stream().anyMatch(f -> f.name().equals(name))
                || SqlFunctions.definitions(snapshot).anyMatch(f -> f.name().equals(name))) throw duplicate(name);
        var resolver = env.resolver();
        List<String> args = target.arguments().stream().map(t -> type(t, resolver)).toList();
        String key = RoutineCatalog.signature(name, args);
        if (definitions(snapshot).anyMatch(a -> a.key().equals(key)
                || a.name().equals(name) && (a.direct() >= 0) != (target.direct() >= 0))) throw duplicate(key);
        if (target.direct() < 0 && (OrderedSet.NAMES.contains(name) || HostOrderedSet.named(name, env.meter()))
                || target.direct() >= 0 && !HostAggregates.named(name).isEmpty()) throw duplicate(name);
        var options = command.options();
        Aggregate agg;
        if (options.containsKey("kernel")) {
            if (options.size() != 1 || target.direct() >= 0) throw invalid("KERNEL is exclusive");
            agg = engine(name, args, options.get("kernel"), t -> SqlFunctions.type(t, resolver));
        } else {
            if (!options.containsKey("sfunc") || !options.containsKey("stype")) throw invalid("aggregate requires SFUNC and STYPE");
            String state = type(command.types().get("stype"), resolver);
            boolean moving = options.containsKey("msfunc") || options.containsKey("minvfunc") || options.containsKey("mstype")
                || options.containsKey("mfinalfunc") || options.containsKey("minitcond");
            if (moving && target.direct() >= 0) throw new SqlException("0A000", "moving ordered-set aggregate");
            if (options.containsKey("hypothetical")) {
                int split = target.direct(), n = args.size() - split;
                if (split < n || !args.subList(split - n, split).equals(args.subList(split, args.size())))
                    throw invalid("hypothetical direct arguments must match aggregated arguments");
            }
            if (moving && (!options.containsKey("msfunc") || !options.containsKey("minvfunc") || !options.containsKey("mstype") || target.direct() >= 0))
                throw invalid("incomplete moving aggregate");
            int flags = (options.containsKey("initcond") ? 1 : 0) | (moving ? 2 : 0) | (options.containsKey("minitcond") ? 4 : 0)
                | (options.containsKey("combinefunc") ? 8 : 0) | (target.direct() >= 0 ? 16 : 0)
                | (options.containsKey("hypothetical") ? 32 : 0) | (options.containsKey("finalfunc_extra") ? 64 : 0);
            if ((flags & 32) != 0 && target.direct() < 0 || (flags & 64) != 0 && !options.containsKey("finalfunc"))
                throw invalid("invalid aggregate options");
            agg = new Aggregate(name, args, options.get("sfunc"), state, options.getOrDefault("finalfunc",""), flags, null,
                options.get("initcond"), options.get("msfunc"), options.get("minvfunc"),
                moving ? type(command.types().get("mstype"), resolver) : null, moving ? options.getOrDefault("mfinalfunc","") : null,
                options.get("minitcond"), options.get("combinefunc"), target.direct());
            if (PSEUDO.contains(state)) {
                if (args.contains("any") || moving) throw new SqlException("0A000", "unsupported polymorphic aggregate");
                if (args.stream().noneMatch(PSEUDO::contains)) throw invalid("cannot determine transition data type");
                var step = SqlFunctions.definitions(snapshot).filter(f -> f.name().equals(agg.step()) && f.parameters().size() == args.size()+1
                    && f.parameters().getFirst().type().equals(state) && f.parameters().getLast().type().equals(args.getLast())).findFirst().orElse(null);
                if (step == null) {
                    if (!resolver.meter().environment().hosts().kernels.containsKey(agg.step())) throw missing(agg.step());
                    if (agg.initial() == null) throw invalid("must not omit initial value");
                }
            } else callbacks(agg, resolver, null);
        }
        var routines = new ArrayList<>(snapshot.routines()); routines.add(agg);
        return snapshot.withRoutines(routines);
    }

    private record Callback(SqlType result, boolean strict, boolean keepsInputs, Function<List<SqlValue>,SqlValue> eval) {}
    private static Callback callback(String name, List<SqlType> args, ScalarPlan.Resolver resolver) {
        var meter = resolver.meter();
        List<ScalarPlan.Expression> inputs = new ArrayList<>();
        var frame = new ScalarPlan.Frame();
        for (int i = 0; i < args.size(); i++) {
            int slot = i; inputs.add(new ScalarPlan.Expression(args.get(i), ignored -> frame.values.get(slot)));
        }
        HostFunction host = meter.environment().exactFunction(name, args);
        ScalarPlan.Expression call;
        boolean strict, keepsInputs = false;
        if (host != null) {
            strict = host.strict();
            call = new ScalarPlan.Expression(host.result(), new HostFunctions.Call(host, inputs));
        } else if (meter.environment().hosts().kernels.containsKey(name)) {
            var kernel = meter.environment().hosts().kernels.get(name);
            strict = kernel.strict(); keepsInputs = kernel.keepsInputs();
            call = kernel.bind(inputs, args.getFirst());
        } else {
            var fn = SqlFunctions.definitions(resolver.environment().readRoot).filter(f -> f.name().equals(name) && f.returns() == 0
                && f.parameters().size() == args.size() && java.util.stream.IntStream.range(0, args.size()).allMatch(i -> {
                    String p = f.parameters().get(i).type();
                    return PSEUDO.contains(p) ? !p.endsWith("array") || args.get(i).kind() == SqlType.Kind.ARRAY : SqlFunctions.type(p, resolver).equals(args.get(i));
                })).findFirst().orElseThrow(() -> missing(name));
            var kernel = SqlFunctions.kernel(fn.kernel());
            var callback = meter.environment().hosts().kernels.get(fn.kernel());
            SqlType result = SqlFunctions.type(fn.result(), resolver);
            if (result == SqlType.UNKNOWN) result = fn.result().endsWith("array") ? args.getFirst() : args.getFirst().element();
            keepsInputs = callback != null ? callback.keepsInputs() : kernel != null && kernel.keepsInputs();
            strict = callback != null ? callback.strict() : kernel == null || kernel.strict();
            if (callback != null) call = callback.bind(inputs, result);
            else if (kernel == null || !kernel.available()) throw new SqlException("XX002", "unavailable kernel " + fn.kernel());
            else call = EngineKernel.bind(kernel, inputs, result);
        }
        return new Callback(call.type(), strict, keepsInputs, values -> {
            frame.values = values;
            try { return call.run(meter); } finally { frame.values = List.of(); }
        });
    }
    static HostAggregate callbacks(Aggregate a, ScalarPlan.Resolver resolver, SqlType element) {
        var args = a.args().stream().map(s -> PSEUDO.contains(s) ? element : SqlFunctions.type(s, resolver)).toList();
        SqlType state = PSEUDO.contains(a.state()) ? a.state().endsWith("array") ? SqlType.array(element) : element : SqlFunctions.type(a.state(), resolver);
        int split = Math.max(a.direct(), 0);
        var parameters = args.subList(split, args.size());
        var stepArgs = new ArrayList<SqlType>(); stepArgs.add(state); stepArgs.addAll(parameters);
        Callback step = callback(a.step(), stepArgs, resolver);
        if (!step.result().equals(state)) throw new SqlException("42804", "aggregate transition type mismatch");
        boolean extra = (a.flags() & 64) != 0;
        var finalArgs = new ArrayList<SqlType>(); finalArgs.add(state);
        finalArgs.addAll(extra ? args : args.subList(0, split));
        Callback finish = a.finish().isEmpty() ? null : callback(a.finish(), finalArgs, resolver);
        if (extra && finish != null && finish.strict()) throw invalid("FINALFUNC_EXTRA cannot use a strict final function");
        var aggregate = HostAggregate.of(a.name(), parameters, state, finish == null ? state : finish.result(), (value, operands) -> {
            var values = new ArrayList<SqlValue>(); values.add(value); values.addAll(operands);
            return step.eval().apply(values);
        }).cost(0).keepsInputs(step.keepsInputs()).strict(step.strict()).strictFinal(finish == null || finish.strict());
        if (a.initial() != null) {
            var initial = SqlCasts.literal(a.initial(), state.erased(), resolver.meter());
            var plan = DomainChecks.plan(state, resolver.environment());
            if (plan != null) plan.apply(initial, resolver.meter());
            aggregate.initial(initial);
        }
        else if (step.strict() && (parameters.isEmpty() || !args.getFirst().equals(state) || !parameters.getFirst().equals(state)))
            throw invalid("must not omit initial value");
        if (finish != null) {
            HostAggregate.Step finalCall = (value, direct) -> {
                var values = new ArrayList<SqlValue>(); values.add(value); values.addAll(direct);
                if (extra) for (var type : parameters) values.add(SqlValue.nullValue(type));
                return finish.eval().apply(values);
            };
            if (a.direct() >= 0) aggregate.orderedFinal(finalCall);
            else aggregate.finalFunction(value -> finalCall.step(value, List.of()));
        }
        if (a.combine() != null && !callback(a.combine(), List.of(state, state), resolver).result().equals(state))
            throw new SqlException("42804", "combine result mismatch");
        if (a.movingStep() != null) {
            var moving = new Aggregate(a.name(), a.args(), a.movingStep(), a.movingState(), a.movingFinish(),
                a.movingInitial() == null ? 0 : 1, null, a.movingInitial(), null, null, null, null, null, null, -1);
            var implementation = callbacks(moving, resolver, element);
            var inverseArgs = new ArrayList<SqlType>(); inverseArgs.add(implementation.stateType()); inverseArgs.addAll(args);
            Callback inverse = callback(a.inverse(), inverseArgs, resolver);
            if (inverse.strict() != implementation.strict()) throw invalid("inverse and step strictness differ");
            if (!inverse.result().equals(implementation.stateType()) || !aggregate.result().equals(implementation.result()))
                throw new SqlException("42804", "moving aggregate type mismatch");
            aggregate.moving(implementation, (value, operands) -> {
                var values = new ArrayList<SqlValue>(); values.add(value); values.addAll(operands);
                return inverse.eval().apply(values);
            });
        }
        return aggregate;
    }

    record Selection(KernelCatalog.Fact kernel, HostAggregate host) {}
    static Selection bind(SqlParser.Call call, ScalarPlan.Resolver input) {
        var meter = input.meter();
        if (meter == null) return null;
        var binder = meter.environment().hosts().polymorphicAggregates.get(call.name());
        if (binder != null && call.args().size() == 1 && !call.star()) {
            var arg = input.resolve(call.args().getFirst(), null).type();
            var host = binder.apply(arg == SqlType.UNKNOWN ? SqlType.TEXT : arg);
            return new Selection(null, host);
        }
        var candidates = new ArrayList<>(meter.environment().hosts().kernelAggregates);
        for (var definition : meter.routines) if (definition instanceof Aggregate a) candidates.add(a);
        Aggregate selected = null; int best = Integer.MAX_VALUE; boolean tie = false;
        for (var a : candidates) {
            if (!a.name().equals(call.name()) || a.args().size() != call.args().size()) continue;
            if (a.args().isEmpty() && !call.star()) throw new SqlException("42809", "aggregate requires *");
            int score = 0;
            for (int i = 0; i < a.args().size(); i++) {
                var syntax = call.args().get(i);
                if (syntax instanceof SqlParser.NamedArgument || syntax instanceof SqlParser.Unary u && u.op().equals("variadic")) throw missing(call.name());
                String arg = a.args().get(i);
                if (PSEUDO.contains(arg)) { score += 100; continue; }
                if (HostFunctions.unknownSlot(syntax)) continue;
                var actual = input.resolve(syntax, null).type();
                int cost = HostFunctions.conversion(actual, SqlFunctions.type(arg, input), HostFunctions.origin(syntax), HostCasts.registry(input));
                if (cost == Integer.MAX_VALUE) { score = cost; break; }
                score += cost;
            }
            if (score < best) { best = score; selected = a; tie = false; }
            else if (score == best) tie = true;
        }
        if (selected == null) return null;
        if (tie) throw new SqlException("42725", "ambiguous aggregate " + call.name());
        var env = input.environment();
        if (env != null && env.selectedFunctions != null) env.selectedFunctions.add(selected.key());
        if (selected.kernel() == null) {
            SqlType element = null;
            if (PSEUDO.contains(selected.state())) {
                element = input.resolve(call.args().getFirst(), null).type();
                if (element == SqlType.UNKNOWN) element = SqlType.TEXT;
            }
            return new Selection(null, callbacks(selected, input, element));
        }
        var kernel = SqlFunctions.kernel(selected.kernel());
        if (kernel == null || !kernel.available()) throw new SqlException("XX002", "unavailable kernel: " + selected.kernel());
        return new Selection(kernel, null);
    }

    static boolean uses(Aggregate a, RoutineCatalog.Function fn) {
        if (a.kernel() != null) return false;
        var args = fn.parameters().stream().map(RoutineCatalog.Parameter::type).toList();
        var transition = new ArrayList<String>(); transition.add(a.state()); transition.addAll(a.args().subList(Math.max(0, a.direct()), a.args().size()));
        return fn.name().equals(a.step()) && args.equals(transition) || fn.name().equals(a.finish()) && !args.isEmpty() && args.getFirst().equals(a.state())
            || fn.name().equals(a.combine()) || fn.name().equals(a.movingStep()) || fn.name().equals(a.inverse()) || fn.name().equals(a.movingFinish());
    }

    static Engine.Snapshot drop(SqlParser.DropAggregate command, Engine.Snapshot snapshot, QueryEnvironment env, Engine engine) {
        var targets = new ArrayList<Aggregate>();
        for (var t : command.targets()) {
            String key;
            try { key = RoutineCatalog.signature(t.name(), t.arguments().stream().map(arg -> type(arg, env.resolver())).toList()); }
            catch (SqlException e) { if (command.ifExists() && e.sqlState().equals("42704")) continue; throw e; }
            var a = definitions(snapshot).filter(candidate -> candidate.key().equals(key)).findFirst().orElse(null);
            if (a != null) targets.add(a);
            else if (SqlFunctions.definitions(snapshot).anyMatch(fn -> fn.key().equals(key))) throw new SqlException("42809", "not an aggregate");
            else if (AggregatePlan.aggregateName(t.name()) && definitions(snapshot).noneMatch(other -> other.name().equals(t.name()))) throw dependent(key);
            else if (!command.ifExists()) throw missing(key);
        }
        return remove(targets, snapshot, command.cascade(), engine, env, false);
    }
    static Engine.Snapshot remove(List<Aggregate> targets, Engine.Snapshot snapshot, boolean cascade, Engine engine, QueryEnvironment env, boolean indirect) {
        if (indirect && !cascade) throw dependent(targets.getFirst().key());
        var views = new ArrayList<String>();
        for (var view : snapshot.views().values()) for (var a : targets) if (SqlFunctions.names(view.query(), a.name())) {
            if (env != null) {
                var trace = env.viewScope(view.name()).shape(); trace.selectedFunctions = new HashSet<>();
                try (var plan = trace.plan(view.query())) { if (!trace.selectedFunctions.contains(a.key())) continue; }
                catch (SqlException unresolved) { /* A broken view retains the name dependency. */ }
            }
            if (!cascade) throw dependent(a.key());
            if (!views.contains(view.name())) views.add(view.name());
        }
        if (!views.isEmpty()) snapshot = engine.dropViews(views, snapshot);
        var routines = new ArrayList<>(snapshot.routines()); routines.removeAll(targets);
        return snapshot.withRoutines(routines);
    }

    private static SqlValue text(String value) { return value == null || value.isEmpty() ? SqlValue.nullValue(SqlType.TEXT) : SqlValue.ofText(value); }
    static Stream<List<SqlValue>> rows(Engine.Snapshot snapshot) {
        return definitions(snapshot).sorted(Comparator.comparing(Aggregate::key, SqlText::compare)).map(a -> {
            String args = a.args().isEmpty() ? "*" : String.join(", ", a.args());
            if (a.direct() >= 0) args = (a.direct() == 0 ? "" : String.join(", ", a.args().subList(0, a.direct())) + " ")
                    + "ORDER BY " + String.join(", ", a.args().subList(a.direct(), a.args().size()));
            var options = new ArrayList<String>();
            if (a.kernel() != null) options.add("KERNEL = " + TextQuotes.literal(a.kernel()));
            else {
                options.add("SFUNC = " + TextQuotes.identifier(a.step())); options.add("STYPE = " + a.state());
                if (!a.finish().isEmpty()) options.add("FINALFUNC = " + TextQuotes.identifier(a.finish()));
                if ((a.flags() & 64) != 0) options.add("FINALFUNC_EXTRA");
                if (a.initial() != null) options.add("INITCOND = " + TextQuotes.literal(a.initial()));
                if (a.movingStep() != null) {
                    options.add("MSFUNC = " + TextQuotes.identifier(a.movingStep()));
                    options.add("MINVFUNC = " + TextQuotes.identifier(a.inverse()));
                    options.add("MSTYPE = " + a.movingState());
                    if (!a.movingFinish().isEmpty()) options.add("MFINALFUNC = " + TextQuotes.identifier(a.movingFinish()));
                    if (a.movingInitial() != null) options.add("MINITCOND = " + TextQuotes.literal(a.movingInitial()));
                }
                if ((a.flags() & 32) != 0) options.add("HYPOTHETICAL");
                if (a.combine() != null) options.add("COMBINEFUNC = " + TextQuotes.identifier(a.combine()));
            }
            String sql = "CREATE AGGREGATE " + TextQuotes.identifier(a.name()) + "(" + args + ") (" + String.join(", ", options) + ")";
            return List.of(text(a.name()), text(args), text(a.step()), text(a.state()), text(a.finish()),
                a.initial() == null ? text(null) : SqlValue.ofText(a.initial()), text(a.kernel()), text(sql));
        });
    }
}
