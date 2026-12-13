package org.jed;

import java.util.ArrayList;
import java.util.List;

/** Immutable execution data supplied by a privileged host before opening a database. */
public final class Environment {
    private final List<HostFunction> functions;
    public List<HostFunction> functions() { return functions; }
    public HostFunction exactFunction(String name, List<SqlType> arguments) { for (HostFunction function : functions) if (function.name().equals(name) && function.arguments().equals(arguments)) return function; return null; }
    private final HostRegistry hosts;
    HostRegistry hosts() { return hosts; }
    /** A registered host type by name, or null. */
    public HostType hostType(String name) { return hosts.type(name); }
    private final List<TimeZoneData> timeZones;
    private final List<UnicodeData> unicode;
    private final java.util.function.Consumer<byte[]> random;
    private final java.util.function.LongSupplier clock;
    private final java.util.function.Supplier<java.util.function.Consumer<byte[]>> keyEntropy;
    private Environment(Builder builder) { this.functions = List.copyOf(builder.functions); this.hosts = builder.hosts.copy(); this.unicode = List.copyOf(builder.unicode); this.timeZones = List.copyOf(builder.timeZones); random = builder.random; clock = builder.clock; keyEntropy = builder.keyEntropy; }
    public static Environment empty() { return builder().build(); }
    public static Builder builder() { return new Builder(); }
    public Builder toBuilder() { Builder builder = new Builder(); builder.functions.addAll(functions); builder.hosts = hosts.copy(); builder.unicode.addAll(unicode); builder.timeZones.addAll(timeZones); builder.random = random; builder.clock = clock; builder.keyEntropy = keyEntropy; return builder; }
    public static final class Builder {
        private final List<HostFunction> functions = new ArrayList<>();
        private String component = "";
        public Builder component(String name, java.util.function.Consumer<Builder> registration) {
            if (name == null || name.isEmpty()) throw new SqlException("22023", "empty component name");
            String previous = component;
            component = name;
            try { registration.accept(this); } finally { component = previous; }
            return this;
        }
        private boolean owns(String name) {
            var type = hosts.type(name);
            return type != null && java.util.Objects.equals(hosts.components.get(component), hosts.rank(type));
        }
        private void requireOwner(String source, String target) {
            if (!owns(source) && !owns(target)) throw new SqlException("42501", "component owns neither type");
        }
        public Builder registerSignature(HostSignature signature) {
            var dependency = signature.dependency(hosts);
            var overloads = hosts.signatures.computeIfAbsent(signature.name(), ignored -> new ArrayList<>());
            if (overloads.stream().anyMatch(other -> HostDependencies.compare(dependency, other.dependency(hosts)) == 0))
                throw new SqlException("42723", "duplicate host signature: " + signature.name());
            overloads.add(signature); hosts.place(signature, component); return this;
        }
        public Builder registerKernel(HostKernel kernel) {
            hosts.place(kernel, component);
            if (hosts.kernels.putIfAbsent(kernel.name(), kernel) != null)
                throw new SqlException("42723", "duplicate kernel name " + kernel.name());
            return this;
        }
        public Builder registerFunction(HostFunction function) {
            java.util.Objects.requireNonNull(function);
            for (HostFunction prior : functions) if (prior.name().equals(function.name()) && prior.arguments().equals(function.arguments())) throw new SqlException("42723", "duplicate host function signature: " + function.name());
            for (var aggregate : hosts.kernelAggregates)
                if (aggregate.name().equals(function.name()) && function.arguments().size() == aggregate.args().size())
                    throw new SqlException("42723", "a host aggregate has the same name and arity: " + function.name());
            for (HostAggregate aggregate : hosts.aggregates)
                if (aggregate.name().equals(function.name()) && function.arguments().size() == aggregate.arguments().size())
                    throw new SqlException("42723", "a host aggregate has the same name and arity: " + function.name());
            functions.add(function); hosts.place(function, component); return this;
        }
        private HostRegistry hosts = new HostRegistry();
        /** Registers a host type (host-types.md §2); register it before the functions that name it. */
        public Builder registerType(HostType type) { hosts.registerType(java.util.Objects.requireNonNull(type)); hosts.place(type, component); return this; }
        /** Registers a cast backed by a registered one-argument host function (§5.2). Context: explicit, assignment or implicit. */
        public Builder registerCast(String source, String target, String function, String context) {
            HostRegistry.CastContext c = switch (context) { case "explicit" -> HostRegistry.CastContext.EXPLICIT; case "assignment" -> HostRegistry.CastContext.ASSIGNMENT; case "implicit" -> HostRegistry.CastContext.IMPLICIT; default -> throw new SqlException("22023", "invalid cast context " + context); };
            requireOwner(source, target);
            hosts.registerCast(functions, source, target, function, c); hosts.place(hosts.casts.getLast(), component); return this;
        }
        public Builder registerKernelCast(String source, String target, String kernel, String context, int cost) {
            var from = hosts.named(source); var to = hosts.named(target);
            requireOwner(source, target);
            var level = switch (context) {
                case "implicit" -> HostRegistry.CastContext.IMPLICIT;
                case "assignment" -> HostRegistry.CastContext.ASSIGNMENT;
                case "explicit" -> HostRegistry.CastContext.EXPLICIT;
                default -> throw new SqlException("22023", "invalid cast context");
            };
            if (cost < 1 || cost != 10 && level != HostRegistry.CastContext.IMPLICIT) throw new SqlException("22023", "invalid cast cost");
            if (from.equals(to)) throw new SqlException("42P17", "cast types are identical");
            for (var c : hosts.casts) if (c.source().equals(from) && c.target().equals(to)) throw new SqlException("42710", "duplicate cast");
            var fn = HostFunction.engine(kernel, List.of(from), to, kernel);
            var entry = new HostRegistry.Cast(from, to, fn, level, cost);
            hosts.casts.add(entry); hosts.place(entry, component); return this;
        }
        /** Binds a prefix symbol to a one-argument function (§6). */
        public Builder registerPrefixOperator(String symbol, String function, String right) { hosts.registerPrefixOperator(functions, symbol, function, right); hosts.place(hosts.prefixes.getLast(), component); return this; }
        public Builder registerOperator(String symbol, String function, String left, String right) { return registerOperator(symbol, function, left, right, null); }
        public Builder registerOperator(String symbol, String function, String left, String right, String commutator) {
            hosts.registerOperator(functions, symbol, function, left, right, commutator); hosts.place(hosts.operators.getLast(), component); return this; }
        public Builder registerOperator(String symbol, String function, String left, String right, String commutator, String restrict) {
            int selectivity = List.of("opaque", "match", "matching").indexOf(restrict);
            if (selectivity < 0) throw new SqlException("22023", "unknown restriction class");
            hosts.registerOperator(functions, symbol, function, left, right, commutator);
            var op = hosts.operators.removeLast();
            if (op.function().result() != SqlType.BOOLEAN) throw new SqlException("42P13", "restriction requires boolean result");
            hosts.operators.add(new HostRegistry.Operator(symbol, op.function(), op.left(), op.right(), commutator, selectivity)); hosts.place(hosts.operators.getLast(), component);
            return this;
        }
        /** Register a plain aggregate implemented by an engine kernel. */
        public Builder registerEngineAggregate(String name, List<String> arguments, String kernel) {
            var aggregate = SqlAggregates.engine(name, arguments, kernel, hosts::named);
            if (hosts.kernelAggregates.stream().anyMatch(a -> a.key().equals(aggregate.key()))
                    || functions.stream().anyMatch(f -> f.name().equals(name) && f.arguments().size() == arguments.size()))
                throw new SqlException("42723", "duplicate aggregate signature: " + aggregate.key());
            hosts.kernelAggregates.add(aggregate); return this;
        }
        /** Registers a host aggregate (extensibility.md §4.2.3). */
        public Builder registerSet(String name, HostSet function) {
            return registerSet(name, function, List.of(), List.of());
        }
        public Builder registerSet(String name, HostSet function, List<String> names, List<String> defaults) {
            var fn = function.signature(name, names, defaults);
            if (hosts.sets.stream().anyMatch(f -> f.key().equals(fn.key())))
                throw new SqlException("42723", "duplicate host set function");
            hosts.sets.add(fn); hosts.setFunctions.put(fn, function); hosts.place(function, component); return this;
        }
        public Builder registerSetKernel(HostSet function) {
            if (hosts.setKernels.putIfAbsent(function.kernel(), function) != null)
                throw new SqlException("42723", "duplicate host set kernel");
            hosts.place(function, component); return this;
        }
        public Builder registerWindow(String name, HostWindow window) {
            return registerWindow(name, window, List.of(), List.of());
        }
        public Builder registerWindow(String name, HostWindow window, List<String> names, List<String> defaults) {
            var fn = SqlFunctions.hostSignature(name, window.slots(), window.result(), 3, window.kernel(), names, defaults);
            if (hosts.windows.stream().anyMatch(f -> f.key().equals(fn.key())) || hosts.windowKernels.putIfAbsent(window.kernel(), window) != null)
                throw new SqlException("42723", "duplicate host window function");
            hosts.windows.add(fn); hosts.place(window, component); return this;
        }
        public Builder registerOrderedSet(HostOrderedSet signature) {
            if (hosts.ordered.stream().anyMatch(f -> f.name().equals(signature.name()) && f.slots().equals(signature.slots()))
                    || hosts.aggregates.stream().anyMatch(f -> f.name().equals(signature.name())))
                throw new SqlException("42723", "duplicate ordered-set aggregate");
            hosts.ordered.add(signature); hosts.place(signature, component); return this;
        }
        public Builder registerCompatibleAggregate(String name, java.util.function.Function<SqlType,HostAggregate> binder) {
            if (hosts.polymorphicAggregates.putIfAbsent(name, binder) != null) throw new SqlException("42723", "duplicate aggregate");
            hosts.place(binder, component); return this;
        }
        public Builder registerAggregate(HostAggregate aggregate) { hosts.registerAggregate(functions, java.util.Objects.requireNonNull(aggregate)); hosts.place(aggregate, component); return this; }
        public Builder registerGinOpclass(String type, HostGinOpclass opclass) { hosts.registerGinOpclass(type, java.util.Objects.requireNonNull(opclass)); return this; }
        /** Registers a GiST operator class of a host type. The first class is its default (§7). */
        public Builder registerGistOpclass(String type, HostGistOpclass opclass) { requireOwner(type, type); hosts.registerGistOpclass(type, java.util.Objects.requireNonNull(opclass)); return this; }
        private final List<TimeZoneData> timeZones = new ArrayList<>();
        private final List<UnicodeData> unicode = new ArrayList<>();
        public Builder loadUnicodeData(byte[] bytes) {
            UnicodeData data = UnicodeData.load(bytes);
            if (!unicode.isEmpty() && (!unicode.getFirst().unicodeVersion().equals(data.unicodeVersion()) || !unicode.getFirst().cldrVersion().equals(data.cldrVersion()))) throw new SqlException("22023", "loaded Unicode versions differ");
            unicode.add(data); return this;
        }
        private java.util.function.Consumer<byte[]> random = new java.security.SecureRandom()::nextBytes;
        private java.util.function.LongSupplier clock = () -> { java.time.Instant now = java.time.Instant.now(); return Math.addExact(Math.multiplyExact(now.getEpochSecond(), 1_000_000L), now.getNano() / 1000); };
        private java.util.function.Supplier<java.util.function.Consumer<byte[]>> keyEntropy = () -> new java.security.SecureRandom()::nextBytes;
        public Builder loadTimeZoneData(byte[] bytes) { timeZones.add(TimeZoneData.load(bytes)); return this; }
        public Builder randomSource(java.util.function.Consumer<byte[]> source) { random = java.util.Objects.requireNonNull(source); return this; }
        public Builder clockSource(java.util.function.LongSupplier source) { clock = java.util.Objects.requireNonNull(source); return this; }
        public Builder keyEntropy(java.util.function.Supplier<java.util.function.Consumer<byte[]>> streams) { keyEntropy = java.util.Objects.requireNonNull(streams); return this; }
        public Environment build() { return new Environment(this); }
    }
    public Collation collation(String name) {
        if (name.equals("C")) return Collation.C;
        for (UnicodeData data : unicode) { Collation found = data.collation(name); if (found != null) return found; }
        throw new SqlException("42704", "collation does not exist: " + name);
    }
    public List<String> loadedCollations() {
        java.util.TreeSet<String> names = new java.util.TreeSet<>(SqlText::compare); names.add("C");
        for (UnicodeData data : unicode) names.addAll(data.names()); return List.copyOf(names);
    }
    String caseText(String text, boolean upper) {
        for (UnicodeData data : unicode) if (data.hasProperties()) return upper ? data.upper(text) : data.lower(text);
        return UnicodeData.asciiCase(text, upper);
    }
    public java.util.function.Consumer<byte[]> newKeyEntropyStream() { return java.util.Objects.requireNonNull(keyEntropy.get()); }
    void random(byte[] bytes) { random.accept(bytes); }
    long clock() { return clock.getAsLong(); }
    public TimeZoneData.Zone zone(String name) { return zone(name, false); }
    TimeZoneData.Zone zone(String name, boolean iso) {
        TimeZoneData.Zone builtin = TimeZoneData.builtin(name, iso);
        if (builtin != null) return builtin;
        for (TimeZoneData data : timeZones) { TimeZoneData.Zone result = data.named(name); if (result != null) return result; }
        throw new SqlException("22023", "time zone not recognized: " + name);
    }
    IndexDependencies.ZonePin zonePin(String name) {
        if (TimeZoneData.builtin(name, false) != null) return null;
        for (TimeZoneData data : timeZones) { IndexDependencies.ZonePin pin = data.pin(name); if (pin != null) return pin; }
        throw new SqlException("22023", "time zone not recognized: " + name);
    }
    List<IndexDependencies.ZonePin> zonePins() {
        java.util.TreeMap<String, IndexDependencies.ZonePin> pins = new java.util.TreeMap<>(SqlText::compare);
        for (TimeZoneData data : timeZones) for (String name : data.names()) pins.putIfAbsent(name, data.pin(name));
        return List.copyOf(pins.values());
    }
    public List<String> loadedTimeZones() {
        java.util.TreeSet<String> names = new java.util.TreeSet<>();
        for (TimeZoneData data : timeZones) names.addAll(data.names());
        return List.copyOf(names);
    }
}
