namespace Jed;

/// <summary>Host-owned session configuration. Clock callbacks return Unix microseconds.</summary>
public sealed record SessionOptions
{
    public TablePrivileges DefaultPrivileges { get; init; } = TablePrivileges.All;
    public bool AllowDdl { get; init; } = true;
    public bool AllowHostKernels { get; init; } = true;
    public bool? AllowTempDdl { get; init; }
    public long MaxQueryMemoryBytes { get; init; }
    public long LifetimeMaxCost { get; init; }
    public long TempBuffers { get; init; } = 32L * 1024 * 1024;
    public long MaxTempStorageBytes { get; init; } = 1024L * 1024 * 1024;
    public long MaxSqlLength { get; init; } = 1024 * 1024;
    internal Func<long>? Clock { get; init; }
    internal Func<int, byte[]>? RandomSource { get; init; }
    public string TimeZone { get; init; } = "UTC";
    internal TimeZoneData? TimeZones { get; init; }
    internal UnicodeData? UnicodeData { get; init; }
    // The operating-system clock is confined to the host configuration seam.
    internal static long HostClock() => (TimeProvider.System.GetUtcNow().Ticks - DateTime.UnixEpoch.Ticks) / 10;
}

// entropy.md §1: the transaction clock, resolved on its transaction's first clock read.
internal sealed class TxClock { internal long? Micros; }
// One statement's clocks: its own statement clock and its transaction's clock.
internal sealed class ClockState(TxClock transaction) { internal long? Statement; internal TxClock Transaction { get; } = transaction; }
internal sealed class TemporalContext(Func<long> clock, string zone, TimeZoneData? data = null, UnicodeData? unicode = null, DatabaseEnvironment? environment = null, ClockState? clocks = null)
{
    private readonly ClockState clocks = clocks ?? new(new TxClock());
    internal DatabaseEnvironment? Environment { get; } = environment;
    internal HashSet<string>? DefinitionUses { get; set; }
    internal UnicodeData? Unicode { get; } = unicode;
    internal TimeZoneData? Data => data;
    internal bool UsesSessionZone { get; private set; }
    internal void MarkSessionRead() => UsesSessionZone = true;
    internal TemporalContext LiteralContext() => new(clock, Zone, data, Unicode, Environment, clocks);
    internal string Zone { get; } = zone;
    // The transaction clock: now(), CURRENT_DATE, LOCALTIME[STAMP], the clock-relative literals, age(x).
    internal long StatementMicros => clocks.Transaction.Micros ?? Read(true);
    // The statement clock: uuidv7.
    internal long UuidMicros => clocks.Statement ?? Read(true);
    // clock_timestamp(): every call reads the source.
    internal long ClockMicros() => Read(false);
    private long Read(bool statement)
    {
        var value = TemporalValue.FiniteTimestamp(clock());
        clocks.Transaction.Micros ??= value;
        if (statement) clocks.Statement ??= value;
        return value;
    }
    internal TimeZoneRule ResolveZone(string? name = null)
    { if (name is null) UsesSessionZone = true; return TimeZoneData.Resolve(name ?? Zone, data); }
    internal static int Offset(string zone) => TimeZoneData.Resolve(zone, null).OffsetAt(0).Seconds;
    internal int OffsetSeconds => ResolveZone().OffsetAt(StatementMicros).Seconds;
}
