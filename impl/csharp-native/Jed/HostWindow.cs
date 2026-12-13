namespace Jed;

public enum WindowSeek { Head, Current, Tail }

/// <summary>A window function's partition and argument cache (extensibility.md §4.2.10).</summary>
public sealed class HostWindow
{
    private readonly WindowPlan plan;
    private readonly Meter meter;
    private readonly QueryInputMemory memory;
    private readonly int[] starts, ends, indices;
    private readonly List<SqlValue[]> rows;
    private readonly Dictionary<(int Argument, int Position), SqlValue> cache = [];
    private SqlException? refused;
    private int low, high;
    private Func<int, bool>? included;
    public int Count => indices.Length;
    public int Position { get; private set; }
    public object? State { get; set; }
    public (int Start, int End) PeerGroup => (starts[Position], ends[Position]);
    internal HostWindow(WindowPlan plan, Meter meter, QueryInputMemory memory, int[] starts, int[] ends, int[] indices, List<SqlValue[]> rows)
    {
        this.plan = plan; this.meter = meter; this.memory = memory; this.starts = starts; this.ends = ends;
        this.indices = indices; this.rows = rows;
    }
    private SqlException Refuse(string reason) => refused = new SqlException(SqlStates.InvalidParameterValue, reason);
    public bool RowsArePeers(int a, int b)
    {
        if (a < 0 || a >= Count || b < 0 || b >= Count) throw Refuse("position outside partition");
        return starts[a] == starts[b];
    }
    public (int Start, int End) FrameBounds()
    {
        if (!plan.Routine!.FrameSensitive) throw refused = Errors.Unsupported("frame access was not declared");
        return (low, high);
    }
    public SqlValue Current(int argument) => Partition(argument, 0, WindowSeek.Current)!.Value;
    public SqlValue? Partition(int argument, long offset, WindowSeek seek)
    {
        if (argument < 0 || argument >= plan.Args.Length) throw Refuse("invalid argument index");
        var at = (Int128)offset + (seek switch { WindowSeek.Current => Position, WindowSeek.Head => 0, WindowSeek.Tail => Count - 1, _ => throw Refuse("invalid seek") });
        if (at < 0 || at >= Count) return null;
        meter.Charge(Costs.WindowFrameStep); meter.Guard();
        var key = (argument, (int)at);
        if (!cache.TryGetValue(key, out var value))
        {
            value = Evaluate.Expr(plan.Args[argument], meter, row: rows[indices[key.Item2]]);
            memory.ReserveValue(value);
            cache.Add(key, value);
        }
        return value;
    }
    public SqlValue? Frame(int argument, long offset, WindowSeek seek)
    {
        _ = FrameBounds();
        if (argument < 0 || argument >= plan.Args.Length || seek is not (WindowSeek.Head or WindowSeek.Tail)) throw Refuse("invalid frame read");
        if (seek == WindowSeek.Head && offset < 0 || seek == WindowSeek.Tail && offset > 0) return null;
        var delta = seek == WindowSeek.Head ? 1 : -1;
        for (var i = delta > 0 ? low : high - 1; i >= low && i < high; i += delta)
            if (included!(i))
            {
                if (offset == 0) return Partition(argument, i, WindowSeek.Head);
                offset -= delta;
            }
        return null;
    }
    internal SqlValue Invoke(int at, int start, int end, Func<int, bool> keep)
    {
        Position = at; low = start; high = end; included = keep;
        meter.Charge(plan.Routine!.Cost); meter.Guard();
        SqlValue result;
        try { result = plan.Routine.Window!(this); }
        catch (Exception error) when (error is not (OperationCanceledException or SqlException)) { throw HostFunctionExecution.NormalizeError(error); }
        if (refused is not null) throw refused;
        meter.Guard();
        if (result.IsNull) return SqlValue.Null(plan.Type);
        if (plan.Type.IsInteger() && result.Type.IsInteger()) return Resolve.Cast(result, plan.Type);
        if (plan.Type.Host is { } host) return HostValues.Check(host, result);
        if (plan.Type != result.Type) throw new SqlException(SqlStates.DataException, "invalid window result type");
        return result;
    }
}
