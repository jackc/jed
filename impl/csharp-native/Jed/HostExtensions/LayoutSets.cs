namespace Jed.HostExtensions;

public static partial class Layouts
{
    private static void RegisterSets(DatabaseEnvironmentBuilder builder)
    {
        void Set(string name, string[] types, string result, HostSetKernel kernel, SqlField[]? columns = null, long cost = 1,
            long rows = 1000, bool strict = true, long prepareCost = 0, long? namedRows = null)
            => builder.RegisterRoutine(new(ComponentId + "." + name, types.Select(type => new HostParameter(type)).ToArray(), result)
            { Name = name, Set = kernel, Columns = columns, Cost = cost, Rows = rows, NamedRows = namedRows, Strict = strict, PrepareCost = prepareCost });
        Set("series", ["i64", "i64"], "i64", Series, cost: 2, namedRows: 10);
        Set("pairs", ["i64"], "", Pairs, [new("n", SqlType.I64), new("label", SqlType.Text)], rows: 5, namedRows: 1000);
        Set("squares", ["i32"], "", Squares, [new("sq", SqlType.I64)]);
        Set("rows_of", ["i64"], "record", RecordRows);
        Set("nullable_series", ["i64"], "text", NullableSeries, strict: false);
        Set("repeat_elem", ["anyelement", "i64"], "anyelement", Repeat);
        Set("split_on", ["text", "text"], "text", SplitOn, prepareCost: 5);
        Set("bad_rows", ["i64"], "i32", BadRows);
    }
    private static IEnumerable<long> Integers(long start, long end)
    {
        for (var i = start; i <= end; i++) { yield return i; if (i == end) yield break; }
    }
    private static IEnumerable<IReadOnlyList<SqlValue>> Series(IReadOnlyList<SqlValue> a, IReadOnlyList<SqlField> _) =>
        Integers(a[0].AsInteger(), a[1].AsInteger()).Select(value => new[] { SqlValue.Integer(value) });
    private static IEnumerable<IReadOnlyList<SqlValue>> Pairs(IReadOnlyList<SqlValue> a, IReadOnlyList<SqlField> _) =>
        Integers(1, a[0].AsInteger()).Select(value => new[] { SqlValue.Integer(value), SqlValue.Text(FormattableString.Invariant($"#{value}")) });
    private static IEnumerable<IReadOnlyList<SqlValue>> Squares(IReadOnlyList<SqlValue> a, IReadOnlyList<SqlField> _) =>
        Integers(1, a[0].AsInteger()).Select(value => new[] { SqlValue.Integer(value * value) });
    private static IEnumerable<IReadOnlyList<SqlValue>> NullableSeries(IReadOnlyList<SqlValue> a, IReadOnlyList<SqlField> _)
    {
        if (a[0].IsNull) yield return [SqlValue.Text("null")];
        else foreach (var i in Integers(1, a[0].AsInteger())) yield return [SqlValue.Text(FormattableString.Invariant($"v{i}"))];
    }
    private static IEnumerable<IReadOnlyList<SqlValue>> Repeat(IReadOnlyList<SqlValue> a, IReadOnlyList<SqlField> _) =>
        Integers(1, a[1].AsInteger()).Select(i => new[] { a[0] });
    private static IEnumerable<IReadOnlyList<SqlValue>> RecordRows(IReadOnlyList<SqlValue> a, IReadOnlyList<SqlField> fields)
    {
        foreach (var i in Integers(1, a[0].AsInteger()))
            yield return fields.Select((field, j) => field.Type.IsInteger() ? SqlValue.Integer(i * 10 + j) :
                field.Type == SqlType.Text ? SqlValue.Text(FormattableString.Invariant($"r{i}c{j}")) :
                field.Type == SqlType.Boolean ? SqlValue.Boolean((i + j) % 2 == 0) : SqlValue.Null(field.Type)).ToArray();
    }
    private static IEnumerable<IReadOnlyList<SqlValue>> SplitOn(IReadOnlyList<SqlValue> a, IReadOnlyList<SqlField> _)
    {
        var text = a[0].AsText(); var separator = a[1].AsText();
        if (separator.Length == 0) throw new SqlException(SqlStates.InvalidParameterValue, "empty separator");
        for (var start = 0; ; )
        {
            var at = text.IndexOf(separator, start, StringComparison.Ordinal);
            if (at < 0) { yield return [SqlValue.Text(text[start..])]; yield break; }
            yield return [SqlValue.Text(text[start..at])];
            start = at + separator.Length;
        }
    }
    private static IEnumerable<IReadOnlyList<SqlValue>> BadRows(IReadOnlyList<SqlValue> a, IReadOnlyList<SqlField> _)
    {
        switch (a[0].AsInteger())
        {
            case 1: yield return []; break;
            case 2: yield return [SqlValue.Integer(long.MaxValue)]; break;
            case 3: yield return [SqlValue.Text("wrong")]; break;
            case 4: yield return [SqlValue.Integer(1)]; throw new SqlException(SqlStates.DivisionByZero, "division by zero");
        }
    }
}
