namespace Jed;

/// <summary>Services for stable host input. Reading a service makes a
/// literal depend on the session (host-types.md §5.1).</summary>
public readonly struct HostInputContext
{
    private readonly TemporalContext? context;
    internal HostInputContext(TemporalContext? context) { this.context = context; }
    private TemporalContext Read()
    {
        var current = context ?? throw new SqlException(SqlStates.ReadingSqlDataNotPermitted, "session unavailable during type input");
        current.MarkSessionRead();
        return current;
    }
    public long TransactionMicros => Read().StatementMicros;
    public int OffsetSeconds(long micros) => Read().ResolveZone().OffsetAt(micros).Seconds;
    public string Collation { get { _ = Read(); return "C"; } }
}
