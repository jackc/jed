namespace Jed.HostExtensions;

public static partial class Layouts
{
    private static void RegisterWindows(DatabaseEnvironmentBuilder builder)
    {
        void Window(string name, HostParameter[] parameters, string result, HostWindowKernel function,
            string? kernel = null, int cost = 1, bool frame = false) =>
            builder.RegisterRoutine(new(ComponentId + "." + (kernel ?? name), parameters, result)
                { Name = name, Window = function, FrameSensitive = frame, Cost = cost });
        Window("win_row_number", [], "i64", w => SqlValue.Integer(w.Position + 1), "row_number");
        Window("win_rank", [], "i64", w => SqlValue.Integer(w.PeerGroup.Start + 1), cost: 3);
        Window("win_dense_rank", [], "i64", w =>
        {
            var rank = (int?)w.State ?? 0;
            if (w.PeerGroup.Start == w.Position) w.State = ++rank;
            return SqlValue.Integer(rank);
        });
        Window("win_pos", [], "text", w => SqlValue.Text(FormattableString.Invariant($"{w.Position}/{w.Count}")));
        Window("win_lag", [new("anyelement", "value"), new("i64", "offset", "1")], "anyelement", w =>
        {
            var offset = w.Current(1);
            if (offset.IsNull || offset.AsInteger() == long.MinValue) return SqlValue.Null();
            return w.Partition(0, -offset.AsInteger(), WindowSeek.Current) ?? SqlValue.Null();
        }, "lag");
        Window("win_tail", [new("anyelement")], "anyelement", w => w.Partition(0, 0, WindowSeek.Tail) ?? SqlValue.Null());
        Window("frame_last", [new("anyelement")], "anyelement", w => w.Frame(0, 0, WindowSeek.Tail) ?? SqlValue.Null(), frame: true);
        Window("frame_sum", [new("i64")], "i64", w =>
        {
            long? sum = null;
            for (var i = 0; w.Frame(0, i, WindowSeek.Head) is { } value; i++)
            {
                if (value.IsNull) continue;
                try { sum = checked((sum ?? 0) + value.AsInteger()); }
                catch (OverflowException) { throw Errors.Overflow(); }
            }
            return sum is null ? SqlValue.Null() : SqlValue.Integer(sum.Value);
        }, cost: 2, frame: true);
        Window("frame_bounds", [], "text", w =>
        {
            var bounds = w.FrameBounds();
            return SqlValue.Text(FormattableString.Invariant($"{bounds.Start}..{bounds.End}"));
        }, frame: true);
        Window("frame_peek", [], "i64", w => SqlValue.Integer(w.FrameBounds().Start));
        Window("bad_window", [new("i64")], "i16", w =>
        {
            switch (w.Current(0).AsInteger())
            {
                case 1: return SqlValue.Integer(40000);
                case 2: return SqlValue.Text("not an integer");
                case 3: return w.Current(2);
                case 4: return w.Frame(0, 0, WindowSeek.Current) ?? SqlValue.Null();
                case 5: return SqlValue.Boolean(w.RowsArePeers(-1, 0));
                case 6 when w.Position > 0: throw new SqlException(SqlStates.DivisionByZero, "division by zero");
                case 7: try { _ = w.Current(-1); } catch (SqlException) { } break;
            }
            return SqlValue.Integer(1);
        }, frame: true);
    }
}
