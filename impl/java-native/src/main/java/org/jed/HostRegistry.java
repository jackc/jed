package org.jed;

import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * The host-registered types, casts and operators of one environment (host-types.md §2, §5.2, §6,
 * §7). Immutable once its environment is built.
 */
final class HostRegistry {
    enum CastContext { EXPLICIT, ASSIGNMENT, IMPLICIT }
    record Cast(SqlType source, SqlType target, HostFunction function, CastContext context, int cost) {
        Cast(SqlType source, SqlType target, HostFunction function, CastContext context) { this(source, target, function, context, 10); }
    }
    final Map<String, Integer> components = new LinkedHashMap<>();
    final Map<Object, Integer> ranks = new java.util.IdentityHashMap<>();
    int rank(Object entry) { return ranks.getOrDefault(entry, Integer.MAX_VALUE); }
    void place(Object entry, String component) {
        ranks.put(entry, components.computeIfAbsent(component, ignored -> components.size()));
    }
    record Operator(String symbol, HostFunction function, SqlType left, SqlType right, String commutator, int restrict) {
        Operator(String symbol, HostFunction function, SqlType left, SqlType right, String commutator) { this(symbol, function, left, right, commutator, 0); }
        Operator(String symbol, HostFunction function, SqlType left, SqlType right) { this(symbol, function, left, right, null); }
    }

    final Map<String, HostType> types = new LinkedHashMap<>();
    final List<Cast> casts = new ArrayList<>();
    final List<Operator> operators = new ArrayList<>();
    final List<Operator> prefixes = new ArrayList<>();

    final Map<String, List<HostSignature>> signatures = new LinkedHashMap<>();
    final Map<String,HostKernel> kernels = new LinkedHashMap<>();
    final List<RoutineCatalog.Aggregate> kernelAggregates = new ArrayList<>();
    final Map<String, java.util.function.Function<SqlType,HostAggregate>> polymorphicAggregates = new LinkedHashMap<>();
    final Map<String, HostSet> setKernels = new LinkedHashMap<>();
    final List<RoutineCatalog.Function> sets = new ArrayList<>();
    final Map<RoutineCatalog.Function, HostSet> setFunctions = new LinkedHashMap<>();
    final Map<String, HostWindow> windowKernels = new LinkedHashMap<>();
    final List<RoutineCatalog.Function> windows = new ArrayList<>();
    final List<HostOrderedSet> ordered = new ArrayList<>();
    final List<HostAggregate> aggregates = new ArrayList<>();

    HostRegistry copy() {
        HostRegistry r = new HostRegistry(); signatures.forEach((name,list) -> r.signatures.put(name,new ArrayList<>(list))); r.components.putAll(components); r.ranks.putAll(ranks); r.types.putAll(types); r.casts.addAll(casts); r.operators.addAll(operators); r.prefixes.addAll(prefixes); r.aggregates.addAll(aggregates); r.ordered.addAll(ordered); r.windows.addAll(windows); r.sets.addAll(sets); r.setFunctions.putAll(setFunctions); r.setKernels.putAll(setKernels); r.windowKernels.putAll(windowKernels); r.polymorphicAggregates.putAll(polymorphicAggregates); r.kernelAggregates.addAll(kernelAggregates); r.kernels.putAll(kernels); return r;
    }

    void registerAggregate(List<HostFunction> functions, HostAggregate aggregate) {
        if (aggregate.cost() < 0) throw new SqlException("22023", "host aggregate " + aggregate.name() + ": invalid arguments or cost");
        if (aggregate.laneStep() != null) for (SqlType t : aggregate.arguments()) HostLane.form(t);
        if (aggregate.finalFn() == null && !aggregate.stateType().equals(aggregate.result())) throw new SqlException("22023", "host aggregate " + aggregate.name() + ": without a final function the state type must be the result type");
        if (aggregate.strict() && aggregate.initialState() == null && (aggregate.arguments().isEmpty() || !aggregate.arguments().getFirst().equals(aggregate.stateType()))) throw new SqlException("22023", "host aggregate " + aggregate.name() + ": without an initial state the first argument must be of the state type");
        if (aggregate.initialState() != null && (aggregate.initialState().isNull() || !aggregate.initialState().type().equals(aggregate.stateType()))) throw new SqlException("22023", "host aggregate " + aggregate.name() + ": invalid initial state");
        for (HostAggregate a : aggregates) if (a.name().equals(aggregate.name()) && a.arguments().equals(aggregate.arguments())) throw new SqlException("42723", "host aggregate " + aggregate.name() + " already exists");
        for (HostFunction f : functions) if (f.name().equals(aggregate.name()) && f.arguments().size() == aggregate.arguments().size()) throw new SqlException("42723", "a host function is named " + aggregate.name());
        aggregates.add(aggregate);
    }
    boolean isEmpty() { return types.isEmpty() && casts.isEmpty() && operators.isEmpty(); }
    HostType type(String name) { return types.get(name); }

    /** A type named in a registration: a built-in scalar type or a registered host type; 42704 otherwise. */
    SqlType named(String name) {
        HostType host = types.get(name);
        if (host != null) return host.type();
        try {
            SqlType t = SqlType.named(name);
            if (t.kind() == SqlType.Kind.RANGE) throw new SqlException("42704", "type \"" + name + "\" does not exist");
            return t;
        } catch (IllegalStateException missing) { throw new SqlException("42704", "type \"" + name + "\" does not exist"); }
    }

    void registerType(HostType type) {
        type.validate();
        if (types.containsKey(type.name())) throw new SqlException("42710", "type \"" + type.name() + "\" already exists");
        type.registered = true; type.registry = this;
        types.put(type.name(), type);
    }

    void registerCast(List<HostFunction> functions, String sourceName, String targetName, String functionName, CastContext context) {
        SqlType source = named(sourceName), target = named(targetName);
        if (source.equals(target)) throw new SqlException("42P17", "source and target types are the same");
        HostFunction function = null;
        for (HostFunction f : functions) if (f.name().equals(functionName) && f.arguments().equals(List.of(source)) && f.result().equals(target)) function = f;
        if (function == null) throw new SqlException("42883", "function " + functionName + "(" + source + ") returning " + target + " does not exist");
        for (Cast c : casts) if (c.source().equals(source) && c.target().equals(target)) throw new SqlException("42710", "cast from type " + source + " to type " + target + " already exists");
        boolean builtin = source.kind() != SqlType.Kind.HOST && target.kind() != SqlType.Kind.HOST;
        if (builtin) {
            if (castRow(source, target)) throw new SqlException("42710", "cast from type " + source + " to type " + target + " already exists");
            if (context == CastContext.IMPLICIT) throw new SqlException("0A000", "an implicit cast between two built-in types is not supported");
        }
        casts.add(new Cast(source, target, function, context));
    }

    /** Whether casts.toml has a row for two built-in types. */
    static boolean castRow(SqlType source, SqlType target) {
        String s = TypeDirectory.name(source), t = TypeDirectory.name(target);
        for (CastCatalog.Fact f : CastCatalog.FACTS) if (f.from().equals(s) && f.to().equals(t)) return true;
        return false;
    }
    void registerPrefixOperator(List<HostFunction> functions, String symbol, String functionName, String rightName) {
        if (!Lexer.operatorSymbol(symbol)) throw new SqlException("42601", "invalid operator " + symbol);
        if (!symbol.equals("-") && !SqlParser.prefixOperator(symbol)) throw new SqlException("0A000", "invalid prefix operator " + symbol);
        SqlType right = named(rightName);
        HostFunction function = null;
        for (HostFunction f : functions) if (f.name().equals(functionName) && f.arguments().equals(List.of(right))) function = f;
        if (function == null) throw new SqlException("42883", "function " + functionName + "(" + right + ") does not exist");
        if (symbol.equals("-") && (right.isNumeric() || right.kind() == SqlType.Kind.INTERVAL))
            throw new SqlException("42723", "a built-in prefix operator already accepts " + right);
        for (Operator o : prefixes) if (o.symbol().equals(symbol) && o.right().equals(right))
            throw new SqlException("42723", "prefix operator already exists for " + right);
        prefixes.add(new Operator(symbol, function, null, right));
    }

    void registerOperator(List<HostFunction> functions, String symbol, String functionName, String leftName, String rightName, String commutator) {
        if (commutator != null && !Lexer.operatorSymbol(commutator)) throw new SqlException("42601", "invalid commutator");
        if (!Lexer.operatorSymbol(symbol)) throw new SqlException("42601", "operator " + symbol + " is not a lexed symbol");
        if (!SqlParser.genericOperator(symbol) && !List.of("~", "~~").contains(symbol) && !FunctionCatalog.OVERLOADABLE_OPERATORS.contains(symbol)) throw new SqlException("0A000", "operator " + symbol + " is not overloadable");
        SqlType left = named(leftName), right = named(rightName);
        HostFunction function = null;
        for (HostFunction f : functions) if (f.name().equals(functionName) && f.arguments().equals(List.of(left, right))) function = f;
        if (function == null) throw new SqlException("42883", "function " + functionName + "(" + left + ", " + right + ") does not exist");
        for (Operator o : operators) if (o.symbol().equals(symbol) && o.left().equals(left) && o.right().equals(right)) throw new SqlException("42723", "operator " + symbol + " already exists for " + left + ", " + right);
        if (left.kind() != SqlType.Kind.HOST && right.kind() != SqlType.Kind.HOST && HostOperators.builtinAccepts(symbol, left, right))
            throw new SqlException("42723", "a built-in operator " + symbol + " already accepts " + left + ", " + right);
        operators.add(new Operator(symbol, function, left, right, commutator));
    }

    void registerGinOpclass(String typeName, HostGinOpclass opclass) {
        HostType type = types.get(typeName);
        if (type == null) throw new SqlException("42704", "unknown GIN type: " + typeName);
        if (type.gin != null) throw new SqlException("42710", "duplicate GIN operator class");
        if (!type.hostClass().bytesLane() && !type.hostClass().integer() && !type.hostClass().isBool())
            throw new SqlException("0A000", "unsupported GIN key class");
        for (var candidate : opclass.operators()) {
            SqlType right = named(candidate.right());
            if (operators.stream().noneMatch(op -> op.symbol().equals(candidate.symbol()) && op.left().equals(type.type()) && op.right().equals(right)))
                throw new SqlException("42883", "unknown GIN operator: " + candidate.symbol());
        }
        type.gin = opclass;
    }

    void registerGistOpclass(String typeName, HostGistOpclass opclass) {
        HostType type = types.get(typeName);
        if (type == null) throw new SqlException("42704", "type \"" + typeName + "\" does not exist");
        if (type.gistClasses.containsKey(opclass.name())) throw new SqlException("42710", "duplicate GiST operator class: " + opclass.name());
        if (opclass.name() == null || opclass.name().isEmpty()) throw new SqlException("42602", "an empty operator class name");
        if (opclass.union() == null || opclass.consistent() == null) throw new SqlException("22023", "a GiST operator class needs union and consistent");
        if (type.hasClassRule()) throw new SqlException("22023", "host type " + typeName + ": a type with a class rule takes no GiST operator class");
        for (HostGistOpclass.Operator o : opclass.operators()) {
            SqlType right = named(o.right());
            boolean found = o.symbol().equals("=") && right.equals(type.type()) && HostTypes.comparable(right);
            for (Operator op : operators) if (op.symbol().equals(o.symbol()) && op.left().equals(type.type()) && op.right().equals(right)) found = true;
            if (!found) throw new SqlException("42883", "operator " + o.symbol() + "(" + typeName + ", " + o.right() + ") does not exist");
        }
        type.gistClasses.put(opclass.name(), opclass);
        if (type.gist == null) type.gist = opclass;
    }
}
