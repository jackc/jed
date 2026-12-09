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
    internal IReadOnlyDictionary<string, HostGistOpclass> GistOpclasses { get; }
    internal IReadOnlyList<HostAggregate> Aggregates { get; }
    internal Func<IRandomSource> KeyEntropyFactory { get; }
    internal DatabaseEnvironment(UnicodeData? unicode, TimeZoneData? zones, IRandomSource random, IClockSource clock,
        Func<IRandomSource> keyEntropy, IEnumerable<HostFunction> functions, HostRegistry? hosts = null,
        IReadOnlyDictionary<string, HostGistOpclass>? gist = null, IEnumerable<HostAggregate>? aggregates = null)
    {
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
    public DatabaseEnvironmentBuilder() { }
    internal DatabaseEnvironmentBuilder(DatabaseEnvironment source)
    {
        unicode = source.UnicodeData; zones = source.TimeZones; random = source.RandomSource; clock = source.ClockSource;
        keyEntropy = source.KeyEntropyFactory; functions.AddRange(source.Functions);
        types.AddRange(source.Hosts.Types); casts.AddRange(source.Hosts.Casts); operators.AddRange(source.Hosts.Operators);
        foreach (var (name, opclass) in source.GistOpclasses) gist[name] = opclass;
        aggregates.AddRange(source.Aggregates);
    }
    /// <summary>Registers a host type (host-types.md §2), before the functions that name it.</summary>
    public DatabaseEnvironmentBuilder RegisterType(HostType type)
    {
        ArgumentNullException.ThrowIfNull(type);
        HostRegistration.ValidateType(type, types);
        types.Add(type); return this;
    }
    /// <summary>Registers a cast backed by a registered one-argument host function (host-types.md §5.2).</summary>
    public DatabaseEnvironmentBuilder RegisterCast(string source, string target, string function, HostCastContext context)
    {
        var from = HostRegistration.ResolveTypeName(source, types); var to = HostRegistration.ResolveTypeName(target, types);
        casts.Add(HostRegistration.Cast(from, to, function, context, functions, casts)); return this;
    }
    /// <summary>Binds an overloadable binary symbol to a registered host function (extensibility.md §4.2.2).</summary>
    public DatabaseEnvironmentBuilder RegisterOperator(string symbol, string function, string left, string right)
    {
        var l = HostRegistration.ResolveTypeName(left, types); var r = HostRegistration.ResolveTypeName(right, types);
        operators.Add(HostRegistration.Operator(symbol, function, l, r, functions, operators, HostOperatorResolve.BuiltinAccepts)); return this;
    }
    /// <summary>Registers the default GiST operator class of a host type (host-types.md §7).</summary>
    public DatabaseEnvironmentBuilder RegisterGistOpclass(string typeName, HostGistOpclass opclass)
    {
        ArgumentNullException.ThrowIfNull(opclass);
        var type = types.FirstOrDefault(t => t.Name == TextEncoding.FoldName(typeName))
            ?? throw new SqlException(SqlStates.UndefinedObject, $"type \"{typeName}\" does not exist");
        if (gist.ContainsKey(type.Name)) throw new SqlException(SqlStates.DuplicateObject, $"type {type.Name} already has a GiST operator class");
        if (opclass.Name.Length == 0) throw new SqlException(SqlStates.InvalidName, "a GiST operator class needs a name");
        if (opclass.Union is null || opclass.Consistent is null) throw new SqlException(SqlStates.InvalidParameterValue, "a GiST operator class needs union and consistent");
        if (!type.Class.IsBytes) throw Errors.Unsupported($"a GiST operator class on host type {type.Name} of class {type.Class}");
        if (type.ClassRule is not null) throw new SqlException(SqlStates.InvalidParameterValue, $"host type {type.Name}: a type with a class rule takes no GiST operator class");
        foreach (var (symbol, right) in opclass.Operators)
            if (!operators.Any(op => op.Symbol == symbol && op.Left == type.Type && op.Right == right))
                throw new SqlException(SqlStates.UndefinedFunction, $"operator {symbol}({type.Name}, {right.Name()}) is not a registered host operator");
        gist[type.Name] = opclass; type.GistOpclass = opclass; return this;
    }
    /// <summary>Registers a host aggregate (extensibility.md §4.2.3).</summary>
    public DatabaseEnvironmentBuilder RegisterAggregate(HostAggregate aggregate)
    {
        ArgumentNullException.ThrowIfNull(aggregate);
        HostAggregateRegistration.Validate(aggregate, aggregates, types);
        aggregates.Add(aggregate); return this;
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
        functions.Add(function); return this;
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
        new HostRegistry(types, casts, operators), new Dictionary<string, HostGistOpclass>(gist), aggregates);
}
