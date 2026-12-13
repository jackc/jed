namespace Jed.HostExtensions;

public static partial class Layouts
{
    private static void RegisterAggregateExtras(DatabaseEnvironmentBuilder builder)
    {
        var number = SqlType.I64; var text = SqlType.Text;
        SqlValue Add(SqlValue state, IReadOnlyList<SqlValue> args) => CheckedInteger(() => checked(state.AsInteger() + args[0].AsInteger()));
        SqlValue Inverse(SqlValue state, IReadOnlyList<SqlValue> args) => args[0].AsInteger() == 3 ? SqlValue.Null() :
            CheckedInteger(() => checked(state.AsInteger() - args[0].AsInteger()));
        SqlValue Count(SqlValue state, IReadOnlyList<SqlValue> _) => SqlValue.Integer(state.AsInteger() + 1);
        var zero = SqlValue.Integer(0);
        builder.RegisterAggregate(new("count_rows", [], number, number, Count)
        {
            Initial = zero, Moving = new("count_rows", [], number, number, Count)
            { Initial = zero, Inverse = (s, _) => SqlValue.Integer(s.AsInteger() - 1) }
        });
        builder.RegisterAggregate(new("win_sum", [number], number, number, Add)
        { Moving = new("win_sum", [number], number, number, Add) { Inverse = Inverse } });
        builder.RegisterAggregate(new("null_moving", [number], number, number, Add)
        {
            Moving = new("null_moving", [number], number, number, (state, args) =>
                args[0].AsInteger() < 0 ? SqlValue.Null() : Add(state, args)) { Inverse = Inverse }
        });
        builder.RegisterAggregate(new("nn_count", [number], number, number, Count) { Initial = zero, Strict = false });
        HostAggregate Collect(SqlType element)
        {
            var array = SqlType.Array(element);
            return new("collect", [element], array, array, (state, args) => Append([state, args[0]]))
            { Strict = false, KeepsInputs = true, OrderDependent = true };
        }
        builder.RegisterAggregate(new("collect", [SqlType.Unknown], SqlType.Unknown, SqlType.Unknown, (s, _) => s) { Specialize = Collect });
        builder.RegisterAggregate(new("coll_of", [text], text, text, (s, _) => s) { CollationFinal = (_, collation) => SqlValue.Text(collation) });
        builder.RegisterAggregate(new("coll_of_imm", [text], text, text, (s, _) => s)
        { CollationFinal = (_, _) => throw new SqlException(SqlStates.ReadingSqlDataNotPermitted, "immutable aggregate cannot read collation") });

        HostAggregate FirstSorted(SqlType type) => new("sorted_first", [type], type, type, (state, _) => state)
        { DirectArguments = [], OrderDependent = true };
        builder.RegisterAggregate(new("sorted_first", [SqlType.Unknown], SqlType.Unknown, SqlType.Unknown, (s, _) => s)
        { DirectArguments = [], Specialize = FirstSorted });
        void Ordered(string name, SqlType direct, SqlType input, SqlType result, HostOrderedFinal final)
        {
            var array = SqlType.Array(input);
            builder.RegisterAggregate(new(name, [input], array, result, (state, args) => Append([state, args[0]]))
            {
                Initial = SqlValue.Array(new(input, [])), KeepsInputs = true, OrderDependent = true,
                DirectArguments = [direct], OrderedFinal = final
            });
        }
        Ordered("pct_disc", SqlType.F64, number, number, (state, direct) =>
        {
            var fraction = direct[0].AsFloat();
            if (!(fraction >= 0 && fraction <= 1)) throw new SqlException(SqlStates.NumericValueOutOfRange, "fraction out of range");
            var values = state.AsArray().Values;
            return values.Count == 0 ? SqlValue.Null(number) : values[Math.Max(0, (int)Math.Ceiling(values.Count * fraction) - 1)];
        });
        Ordered("ordered_join", text, text, text, (state, direct) => state.AsArray().Count == 0 ? SqlValue.Null(text) :
            SqlValue.Text(string.Join(direct[0].AsText(), state.AsArray().Values)));
        Ordered("hypo_rank", number, number, number, (state, direct) =>
            SqlValue.Integer(1L + state.AsArray().Values.Count(value => value.AsInteger() < direct[0].AsInteger())));
        builder.RegisterAggregate(new("key_pairs", [number, text], text, text, (state, args) =>
            SqlValue.Text((state.AsText().Length == 0 ? "" : state.AsText() + ",") + args[0] + ":" + args[1]))
        { DirectArguments = [], Initial = SqlValue.Text(""), Strict = false, OrderDependent = true });
    }
}
