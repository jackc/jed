namespace Jed;

public enum FunctionVolatility { Immutable, Stable, Volatile }
public delegate SqlValue HostScalarKernel(IReadOnlyList<SqlValue> arguments);
public delegate void HostBatchKernel(IReadOnlyList<IReadOnlyList<SqlValue>> arguments, IList<SqlValue> output);

/// <summary>Services available during a host scalar call (extensibility.md §4.2.6).</summary>
public readonly ref struct HostCallContext
{
    private readonly Meter meter;
    private readonly FunctionVolatility volatility;
    internal Meter Meter => meter;
    internal HostCallContext(Meter meter, FunctionVolatility volatility) { this.meter = meter; this.volatility = volatility; }
    public void Charge(long units) { meter.Charge(units); meter.Guard(); }
    public void ReserveScalar(long bytes) => meter.ScalarReserve(bytes);
    public int TimeZoneOffset(long instantMicros)
    {
        if (volatility == FunctionVolatility.Immutable)
            throw new SqlException(SqlStates.ReadingSqlDataNotPermitted, "immutable function cannot read the session time zone");
        Charge(Costs.Timezone);
        return meter.Temporal.ResolveZone().OffsetAt(instantMicros).Seconds;
    }
    public byte[] RandomBytes(int count)
    {
        if (volatility != FunctionVolatility.Volatile)
            throw new SqlException(SqlStates.ReadingSqlDataNotPermitted, "only volatile functions can read the random source");
        return meter.Uuid.Draw(count);
    }
}
public delegate SqlValue HostContextKernel(HostCallContext context, IReadOnlyList<SqlValue> arguments);

/// <summary>A host scalar overload. Host code owns its declared semantics and cost.</summary>
public sealed class HostFunction
{
    public string Name { get; }
    internal HostGenericFunction? Generic { get; init; }
    internal CatalogFunction? Definition { get; init; }
    internal Lazy<DomainPlan?[]>? ArgumentDomains { get; init; }
    internal CatalogParameter[]? Parameters { get; init; }
    public IReadOnlyList<SqlType> Arguments { get; }
    public SqlType Result { get; }
    public FunctionVolatility Volatility { get; init; } = FunctionVolatility.Volatile;
    public bool Strict { get; init; } = true;
    public bool Traps { get; init; } = true;
    public bool PreservesEquality { get; init; }
    internal bool ChargesGrowth { get; init; }
    public bool CrossCoreDeterministic { get; init; }
    public long Cost { get; init; } = 1;
    public long SizeCost { get; init; }
    internal HostContextKernel? ContextKernel { get; init; }
    public HostFunction(string name, IEnumerable<SqlType> arguments, SqlType result, HostContextKernel kernel)
        : this(name, arguments, result, _ => throw new SqlException(SqlStates.ReadingSqlDataNotPermitted, "call context unavailable"))
    { ContextKernel = kernel ?? throw new ArgumentNullException(nameof(kernel)); }
    public string? ComponentId { get; init; }
    public uint? SemanticVersion { get; init; }
    internal HostBatchKernel Kernel { get; }
    internal bool Batched { get; }
    public HostFunction(string name, IEnumerable<SqlType> arguments, SqlType result, HostScalarKernel kernel)
        : this(name, arguments, result, (columns, output) =>
        {
            var count = columns.Count == 0 ? 1 : columns[0].Count;
            for (var row = 0; row < count; row++) output.Add(kernel(columns.Select(column => column[row]).ToArray()));
        }, false)
    { ArgumentNullException.ThrowIfNull(kernel); }
    public HostFunction(string name, IEnumerable<SqlType> arguments, SqlType result, HostBatchKernel kernel)
        : this(name, arguments, result, kernel, true) { }
    private HostFunction(string name, IEnumerable<SqlType> arguments, SqlType result, HostBatchKernel kernel, bool batched)
    {
        ArgumentNullException.ThrowIfNull(name); ArgumentNullException.ThrowIfNull(arguments);
        ArgumentNullException.ThrowIfNull(result); ArgumentNullException.ThrowIfNull(kernel);
        Name = name; Arguments = Array.AsReadOnly(arguments.ToArray()); Result = result; Kernel = kernel; Batched = batched;
    }
    public static HostFunction Batch(string name, IEnumerable<SqlType> arguments, SqlType result, HostBatchKernel kernel,
        FunctionVolatility volatility = FunctionVolatility.Volatile, long cost = 1, string? componentId = null, uint? semanticVersion = null, bool crossCoreDeterministic = false)
        => new(name, arguments, result, kernel, true)
        { Volatility = volatility, Cost = cost, ComponentId = componentId, SemanticVersion = semanticVersion, CrossCoreDeterministic = crossCoreDeterministic };
    /// <summary>A function with a lane kernel only (extensibility.md §4.2.1 *Lane kernels*).</summary>
    public static HostFunction Lanes(string name, IEnumerable<SqlType> arguments, SqlType result, HostLaneKernel kernel,
        FunctionVolatility volatility = FunctionVolatility.Volatile, long cost = 1, string? componentId = null, uint? semanticVersion = null, bool crossCoreDeterministic = false)
    {
        var types = arguments.ToArray();
        foreach (var type in types.Append(result))
            if (!HostLanes.HasLane(type)) throw new SqlException(SqlStates.InvalidParameterValue, $"host function {name}: a lane kernel cannot take type {type.Name()}");
        return new(name, types, result, HostLanes.Adapt(types, result, kernel), true)
        { Volatility = volatility, Cost = cost, ComponentId = componentId, SemanticVersion = semanticVersion, CrossCoreDeterministic = crossCoreDeterministic };
    }
    internal void Validate()
    {
        if (Name.Length == 0 || Name.Contains('\0') || Cost < 0 || SizeCost < 0 || !Enum.IsDefined(Volatility))
            throw new SqlException(SqlStates.InvalidParameterValue, "invalid host function declaration");
        if (Arguments.Append(Result).Any(type => type.Kind == SqlKind.Unknown || type.Identity == "record"))
            throw new SqlException(SqlStates.InvalidParameterValue, "host functions require exact types");
    }
    internal bool Signature(string name, IReadOnlyList<SqlType> arguments) => Name == name && Arguments.SequenceEqual(arguments);
}
