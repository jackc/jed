using System.Security.Cryptography;

namespace Jed;

public interface IRandomSource { byte[] Fill(int count); }
public interface IClockSource { long NowMicroseconds(); }
public sealed class OsRandomSource : IRandomSource
{
    public byte[] Fill(int count) => RandomNumberGenerator.GetBytes(count);
}
public sealed class WallClock : IClockSource
{
    public long NowMicroseconds() => SessionOptions.HostClock();
}
public sealed class ManualClock(long microseconds = 0) : IClockSource
{
    private long value = microseconds;
    public long NowMicroseconds() => Interlocked.Read(ref value);
    public void Set(long microseconds) => Interlocked.Exchange(ref value, microseconds);
    public void Advance(long microseconds) => Interlocked.Add(ref value, microseconds);
}
public sealed class AdvancingClock(long start, long step) : IClockSource
{
    private readonly object gate = new();
    private long current = start, increment = step;
    public long NowMicroseconds() { lock (gate) { var result = current; current = unchecked(current + increment); return result; } }
    public void Reset(long start, long step) { lock (gate) { current = start; increment = step; } }
}

/// <summary>Immutable outside inputs shared explicitly by database handles.</summary>
public sealed class DatabaseEnvironment
{
    public UnicodeData? UnicodeData { get; }
    public TimeZoneData? TimeZones { get; }
    public IRandomSource RandomSource { get; }
    public IClockSource ClockSource { get; }
    public IReadOnlyList<HostFunction> Functions { get; }
    internal HostRegistry Hosts { get; }
    internal HostComponents Components { get; }
    internal IReadOnlyDictionary<string, HostGistOpclass> GistOpclasses { get; }
    internal IReadOnlyList<HostAggregate> Aggregates { get; }
    internal Func<IRandomSource> KeyEntropyFactory { get; }
    internal DatabaseEnvironment(UnicodeData? unicode, TimeZoneData? zones, IRandomSource random, IClockSource clock,
        Func<IRandomSource> keyEntropy, IEnumerable<HostFunction> functions, HostRegistry? hosts = null,
        IReadOnlyDictionary<string, HostGistOpclass>? gist = null, IEnumerable<HostAggregate>? aggregates = null, HostComponents? components = null)
    {
        Components = components is null ? new() : new(components);
        UnicodeData = unicode; TimeZones = zones; RandomSource = random; ClockSource = clock;
        KeyEntropyFactory = keyEntropy; Functions = Array.AsReadOnly(functions.ToArray());
        Hosts = hosts ?? HostRegistry.Empty; GistOpclasses = gist ?? new Dictionary<string, HostGistOpclass>();
        Aggregates = Array.AsReadOnly((aggregates ?? []).ToArray());
    }
    /// <summary>A registered host type of this name, or null.</summary>
    public HostType? FindType(string name) => Hosts.Find(name);
    internal HostGistOpclass? Gist(HostType type) => GistOpclasses.GetValueOrDefault(type.Name);
    public static DatabaseEnvironmentBuilder Builder() => new();
    public DatabaseEnvironmentBuilder ToBuilder() => new(this);
    internal Func<int, byte[]> NewKeyEntropy() => KeyEntropyFactory().Fill;
    internal HostFunction? Find(string name, IReadOnlyList<SqlType> arguments) => Functions.FirstOrDefault(function => function.Signature(name, arguments));
}

// builtin-registration.md D1. A scope places a component only on its first registration.
// Object identity keeps operator ownership separate from the backing function's component.
internal sealed class HostComponents
{
    private readonly Dictionary<string, int> order = new(StringComparer.Ordinal);
    private readonly Dictionary<object, int> owner = new(ReferenceEqualityComparer.Instance);
    internal HostComponents() { }
    internal HostComponents(HostComponents source)
    {
        order = new(source.order, StringComparer.Ordinal);
        owner = new(source.owner, ReferenceEqualityComparer.Instance);
    }
    internal void Place(string component, object registration)
    {
        if (!order.TryGetValue(component, out var rank)) order[component] = rank = order.Count;
        owner[registration] = rank;
    }
    internal bool Owns(string component, HostType? type) => type is not null &&
        order.TryGetValue(component, out var rank) && owner.TryGetValue(type, out var actual) && actual == rank;

    // Unknown operands consult one component at a time. Typed operands compare the
    // coercion score first, consulting component order only to break ties.
    internal List<T> Winners<T>(List<(T Item, int Score)> candidates, bool unknown) where T : class
    {
        (int, int) Rank((T Item, int Score) candidate)
        {
            var component = owner.GetValueOrDefault(candidate.Item, int.MaxValue);
            return unknown ? (component, candidate.Score) : (candidate.Score, component);
        }
        var best = candidates.Min(Rank);
        return candidates.Where(candidate => Rank(candidate) == best).Select(candidate => candidate.Item).ToList();
    }
}

public sealed class DatabaseEnvironmentBuilder
{
    private UnicodeData? unicode;
    private TimeZoneData? zones;
    private IRandomSource random = new OsRandomSource();
    private IClockSource clock = new WallClock();
    private Func<IRandomSource> keyEntropy = () => new OsRandomSource();
    private readonly List<HostFunction> functions = [];
    private readonly List<HostType> types = [];
    private readonly List<HostCast> casts = [];
    private readonly List<HostOperator> operators = [];
    private readonly Dictionary<string, HostGistOpclass> gist = new(StringComparer.Ordinal);
    private readonly List<HostAggregate> aggregates = [];
    private readonly HostComponents components = new();
    private string component = "";
    public DatabaseEnvironmentBuilder() { }
    /// <summary>Scope registrations to one extension, preserving order across repeated scopes.</summary>
    public DatabaseEnvironmentBuilder Component(string name, Action<DatabaseEnvironmentBuilder> register)
    {
        if (string.IsNullOrEmpty(name)) throw new SqlException(SqlStates.InvalidParameterValue, "component name is empty");
        ArgumentNullException.ThrowIfNull(register);
        var outer = component;
        component = name;
        try { register(this); }
        finally { component = outer; }
        return this;
    }
    internal DatabaseEnvironmentBuilder(DatabaseEnvironment source)
    {
        unicode = source.UnicodeData; zones = source.TimeZones; random = source.RandomSource; clock = source.ClockSource;
        keyEntropy = source.KeyEntropyFactory; functions.AddRange(source.Functions);
        types.AddRange(source.Hosts.Types); casts.AddRange(source.Hosts.Casts); operators.AddRange(source.Hosts.Operators);
        foreach (var (name, opclass) in source.GistOpclasses) gist[name] = opclass;
        aggregates.AddRange(source.Aggregates);
        components = new(source.Components);
    }
    /// <summary>Registers a host type (host-types.md §2), before the functions that name it.</summary>
    public DatabaseEnvironmentBuilder RegisterType(HostType type)
    {
        ArgumentNullException.ThrowIfNull(type);
        HostRegistration.ValidateType(type, types);
        types.Add(type); components.Place(component, type); return this;
    }
    /// <summary>Registers a cast backed by a registered one-argument host function (host-types.md §5.2).</summary>
    public DatabaseEnvironmentBuilder RegisterCast(string source, string target, string function, HostCastContext context)
    {
        var from = HostRegistration.ResolveTypeName(source, types); var to = HostRegistration.ResolveTypeName(target, types);
        if ((from.IsHost || to.IsHost) && !components.Owns(component, from.Host) && !components.Owns(component, to.Host))
            throw new SqlException(SqlStates.InsufficientPrivilege, "a cast must own its source or target type");
        casts.Add(HostRegistration.Cast(from, to, function, context, functions, casts));
        components.Place(component, casts[^1]); return this;
    }
    /// <summary>Binds an overloadable binary symbol to a registered host function (extensibility.md §4.2.2).</summary>
    public DatabaseEnvironmentBuilder RegisterOperator(string symbol, string function, string left, string right, string? commutator = null, HostSelectivity selectivity = HostSelectivity.Opaque)
    {
        var l = HostRegistration.ResolveTypeName(left, types); var r = HostRegistration.ResolveTypeName(right, types);
        operators.Add(HostRegistration.Operator(symbol, function, l, r, functions, operators, HostOperatorResolve.BuiltinAccepts) with { Commutator = commutator, Selectivity = selectivity });
        components.Place(component, operators[^1]); return this;
    }
    public DatabaseEnvironmentBuilder RegisterPrefixOperator(string symbol, string function, string right)
    {
        if (symbol != "-" && !Lexer.PrefixOperator(symbol)) throw Errors.Syntax($"invalid prefix operator {symbol}");
        var type = HostRegistration.ResolveTypeName(right, types);
        var target = functions.FirstOrDefault(item => item.Signature(function, [type]))
            ?? throw new SqlException(SqlStates.UndefinedFunction, $"function {function}({right}) does not exist");
        if (operators.Any(op => op.Symbol == symbol && op.Left == SqlType.Unknown && op.Right == type))
            throw new SqlException("42723", $"prefix operator {symbol}({right}) already exists");
        operators.Add(new(symbol, target, SqlType.Unknown, type));
        components.Place(component, operators[^1]);
        return this;
    }
    /// <summary>Registers the default GiST operator class of a host type (host-types.md §7).</summary>
    public DatabaseEnvironmentBuilder RegisterGistOpclass(string typeName, HostGistOpclass opclass, bool isDefault = true)
    {
        ArgumentNullException.ThrowIfNull(opclass);
        var type = types.FirstOrDefault(t => t.Name == TextEncoding.FoldName(typeName))
            ?? throw new SqlException(SqlStates.UndefinedObject, $"type \"{typeName}\" does not exist");
        if (!components.Owns(component, type))
            throw new SqlException(SqlStates.InsufficientPrivilege, "a GiST operator class must own its indexed type");
        if (isDefault && gist.ContainsKey(type.Name) || type.SelectGist(opclass.Name) is not null) throw new SqlException(SqlStates.DuplicateObject, $"type {type.Name} already has a GiST operator class");
        if (opclass.Name.Length == 0) throw new SqlException(SqlStates.InvalidName, "a GiST operator class needs a name");
        if (opclass.Union is null || opclass.Consistent is null) throw new SqlException(SqlStates.InvalidParameterValue, "a GiST operator class needs union and consistent");
        if (!type.Class.IsBytes && !type.Class.IsInteger && type.Class.Kind != HostClassKind.Bool) throw Errors.Unsupported($"a GiST operator class on host type {type.Name} of class {type.Class}");
        if (type.ClassRule is not null) throw new SqlException(SqlStates.InvalidParameterValue, $"host type {type.Name}: a type with a class rule takes no GiST operator class");
        foreach (var (symbol, right) in opclass.Operators)
            if (!(symbol == "=" && right == type.Type && type.Comparable) && !operators.Any(op => op.Symbol == symbol && op.Left == type.Type && op.Right == right))
                throw new SqlException(SqlStates.UndefinedFunction, $"operator {symbol}({type.Name}, {right.Name()}) is not a registered host operator");
        var indexed = new HashSet<(HostFunction Function, int Position)>();
        foreach (var predicate in opclass.PredicateBounds)
        {
            var function = functions.FirstOrDefault(f => f.Signature(predicate.Name, predicate.Arguments))
                ?? throw new SqlException(SqlStates.UndefinedFunction, "unknown GiST predicate function");
            if (!function.Strict || function.Volatility != FunctionVolatility.Immutable || function.Result != SqlType.Boolean ||
                predicate.Prepare is null || predicate.IndexedArguments.Length == 0)
                throw new SqlException(SqlStates.InvalidParameterValue, "invalid GiST predicate function");
            foreach (var position in predicate.IndexedArguments)
                if ((uint)position >= predicate.Arguments.Length || predicate.Arguments[position] != type.Type || !indexed.Add((function, position)))
                    throw new SqlException(SqlStates.InvalidParameterValue, "invalid GiST predicate position");
        }
        if (isDefault) { gist[type.Name] = opclass; type.GistOpclass = opclass; }
        else type.NamedGist.Add(opclass.Name, opclass);
        components.Place(component, opclass);
        return this;
    }
    /// <summary>Registers a host aggregate (extensibility.md §4.2.3).</summary>
    public DatabaseEnvironmentBuilder RegisterAggregate(HostAggregate aggregate)
    {
        ArgumentNullException.ThrowIfNull(aggregate);
        HostAggregateRegistration.Validate(aggregate, aggregates, types);
        aggregates.Add(aggregate); components.Place(component, aggregate); return this;
    }
    public DatabaseEnvironmentBuilder LoadUnicodeData(ReadOnlySpan<byte> bytes)
    { var loaded = Jed.UnicodeData.Load(bytes); unicode = unicode is null ? loaded : unicode.Add(loaded); return this; }
    public DatabaseEnvironmentBuilder LoadTimeZoneData(ReadOnlySpan<byte> bytes)
    { var loaded = TimeZoneData.Load(bytes); zones = zones is null ? loaded : zones.Add(loaded); return this; }
    public DatabaseEnvironmentBuilder RegisterFunction(HostFunction function)
    {
        ArgumentNullException.ThrowIfNull(function); function.Validate();
        foreach (var type in function.Arguments.Append(function.Result))
            if (type.Host is { } host && !types.Any(registered => registered.Name == host.Name))
                throw new SqlException(SqlStates.UndefinedObject, $"type \"{host.Name}\" does not exist");
        if (functions.Any(existing => existing.Signature(function.Name, function.Arguments)))
            throw new SqlException("42723", "duplicate host function signature");
        functions.Add(function); components.Place(component, function); return this;
    }
    public DatabaseEnvironmentBuilder WithRandomSource(IRandomSource source) { random = source ?? throw new ArgumentNullException(nameof(source)); return this; }
    public DatabaseEnvironmentBuilder WithClockSource(IClockSource source) { clock = source ?? throw new ArgumentNullException(nameof(source)); return this; }
    public DatabaseEnvironmentBuilder WithKeyEntropySource(Func<IRandomSource> factory) { keyEntropy = factory ?? throw new ArgumentNullException(nameof(factory)); return this; }
    // Predictable keys: reachable only from the in-repo tests and simulator,
    // never from the embedding API (encrypted.md, the seeded source).
    internal DatabaseEnvironmentBuilder WithInsecureKeySeed(ulong seed) { keyEntropy = () => new SeededRandomSource(seed); return this; }
    internal DatabaseEnvironmentBuilder WithLoadedData(UnicodeData? unicode, TimeZoneData? zones)
    { this.unicode = unicode; this.zones = zones; return this; }
    public DatabaseEnvironment Build() => new(unicode, zones, random, clock, keyEntropy, functions,
        new HostRegistry(types, casts, operators), new Dictionary<string, HostGistOpclass>(gist), aggregates, components);
}
