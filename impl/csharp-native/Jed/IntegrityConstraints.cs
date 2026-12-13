using static Jed.IntegrityKinds;
using static Jed.StatementExecution;

namespace Jed;

internal sealed partial class IntegrityWalk
{
    private static bool RequiresValue(SqlValue value, bool required)
    {
        if (value.IsNull) return required;
        if (value.Type.Kind == SqlKind.Array) return value.AsArray().Values.Any(v => RequiresValue(v, false));
        return value.Type.Kind == SqlKind.Composite && value.AsComposite().Fields.Where((field, i) =>
            RequiresValue(field, value.Type.Fields[i].NotNull)).Any();
    }
    private static bool InvalidModifier(SqlValue value, TypeSpec spec)
    {
        if (value.IsNull || spec.Type.Host?.Unavailable is not null) return false;
        if (value.Type.Kind == SqlKind.Array)
            return value.AsArray().Values.Any(item => InvalidModifier(item, spec with { Type = item.Type }));
        if (value.Type.Kind == SqlKind.Composite)
            return value.AsComposite().Fields.Where((field, i) => InvalidModifier(field, value.Type.Fields[i].Spec)).Any();
        if (!Resolve.HasModifier(spec)) return false;
        try
        {
            var coerced = Resolve.ApplyModifier(value, spec, false);
            return !StoredValues.Encode(value, spec.Typmod).AsSpan().SequenceEqual(StoredValues.Encode(coerced, spec.Typmod));
        }
        catch (SqlException) { return true; }
    }
    private static string Unavailable(SqlException error) => error.SqlState switch
    {
        SqlStates.UnparsableStoredDefinition => UnparsableDefinition,
        SqlStates.UndefinedFunction or SqlStates.CollationVersionMismatch => MissingHostFunction,
        _ => MissingLoadedData
    };
    private async Task Constraints(CatalogTable table)
    {
        var indexes = table.Indexes ?? [];
        var checks = table.Checks ?? [];
        var foreign = table.ForeignKeys ?? [];
        var exclusions = table.Exclusions ?? [];
        var broken = unreadable.Contains(table.Name);
        if (broken) skipped.Add(new(table.Name, TableUnreadable));
        else
        {
            var plans = new DomainPlan?[table.Columns.Length];
            for (var i = 0; i < plans.Length; i++)
            {
                var column = table.Columns[i];
                if (column.Virtual) continue;
                try { plans[i] = DomainPlan.For(column.Type, Catalog, Meter().Temporal); }
                catch (SqlException error) { skipped.Add(new(table.Name + "." + column.Name, Unavailable(error))); }
            }
            await foreach (var (record, row) in Rows(table).ConfigureAwait(false))
                for (var i = 0; i < row.Length; i++)
                {
                    var column = table.Columns[i];
                    if (column.Virtual) continue;
                    if (RequiresValue(row[i], column.NotNull)) Report(NotNullViolation, table.Name, key: record.Key);
                    else if (InvalidModifier(row[i], column.Type)) Report(TypmodViolation, table.Name, key: record.Key);
                    else if (plans[i] is { } plan)
                    {
                        try { plan.Apply(row[i], Meter()); }
                        catch (SqlException error)
                        {
                            Report(error.SqlState is SqlStates.CheckViolation or SqlStates.NotNullViolation ? DomainViolation : DomainCheckError,
                                table.Name, key: record.Key);
                        }
                    }
                }
        }
        var named = checks.Select(c => (c.Name, Kind: 0))
            .Concat(indexes.Where(i => i.Unique).Select(i => (i.Name, Kind: 1)))
            .Concat(foreign.Select(f => (f.Name, Kind: 2)))
            .Concat(exclusions.Select(e => (e.Name, Kind: 3)));
        foreach (var (obj, kind) in named.OrderBy(item => item.Name, Utf8NameComparer.Instance).ThenBy(item => item.Kind))
        {
            if (broken) { skipped.Add(new(obj, TableUnreadable)); continue; }
            if (kind == 0)
            {
                var check = checks.First(c => c.Name == obj);
                Resolved expression;
                try
                {
                    var restricted = HostDependencies.Restrict(Catalog, check.HostDependencies);
                    expression = Resolve.Expr(Resolve.Bind(Resolve.BindTypes(StoredExpression(check.Expression), restricted, Meter().Temporal), Columns(table)));
                    HostDependencies.Verify(check.HostDependencies, Catalog.BoundEnvironment, Catalog);
                    HostDependencies.VerifyResolved(check.HostDependencies, expression);
                }
                catch (SqlException error) { skipped.Add(new(obj, Unavailable(error))); continue; }
                await foreach (var (record, values) in Rows(table).ConfigureAwait(false))
                    try
                    {
                        var result = Evaluate.Expr(expression, Meter(), row: values);
                        if (!result.IsNull && !result.AsBoolean()) Report(CheckViolation, obj, key: record.Key);
                    }
                    catch (SqlException) { Report(CheckError, obj, key: record.Key); }
            }
            else if (kind == 1)
            {
                var index = indexes.First(index => index.Name == obj);
                if (index.Keys.Any(k => k.Expression is not null) && DefinitionSkip(table, index) is { } skip)
                { skipped.Add(new(obj, skip)); continue; }
                if (damaged.Contains(obj)) { skipped.Add(new(obj, IndexUnreadable)); continue; }
                byte[]? previous = null;
                await foreach (var entry in database.IndexTree(index, null, snapshot).ScanAsync(token).ConfigureAwait(false))
                    try
                    {
                        var key = IndexStorageKey(table, index, entry.Key, Catalog, out var hasNull);
                        var prefix = entry.Key[..^key.Length];
                        if (!hasNull && previous is not null && prefix.AsSpan().SequenceEqual(previous)) Report(UniqueViolation, obj, key: key);
                        previous = prefix;
                    }
                    catch (SqlException) { previous = null; }
            }
            else if (kind == 2)
            {
                var fk = foreign.First(f => f.Name == obj);
                var parent = Catalog.Tables.First(t => t.Name == fk.Parent);
                if (unreadable.Contains(fk.Parent)) { skipped.Add(new(obj, TableUnreadable)); continue; }
                var index = (parent.Indexes ?? []).FirstOrDefault(i => i.Unique && i.Predicate is null &&
                    i.Keys.Select(k => k.Column).Order().SequenceEqual(fk.ParentColumns.Order()));
                if (!parent.PrimaryKey.Order().SequenceEqual(fk.ParentColumns.Order()) && index is not null && damaged.Contains(index.Name))
                { skipped.Add(new(obj, IndexUnreadable)); continue; }
                await foreach (var (record, row) in Rows(table).ConfigureAwait(false))
                {
                    var nulls = fk.Columns.Count(i => row[i].IsNull);
                    if (nulls == fk.Columns.Length || nulls > 0 && !fk.MatchFull) continue;
                    if (nulls > 0 || !await ParentContains(database, pending, parent, fk.ParentColumns, row, fk.Columns, token).ConfigureAwait(false))
                        Report(ForeignKeyViolation, obj, key: record.Key);
                }
            }
            else
            {
                var exclusion = exclusions.First(e => e.Name == obj);
                var index = indexes.First(i => i.Name == exclusion.Index);
                if (DefinitionSkip(table, index) is { } skip) { skipped.Add(new(obj, skip)); continue; }
                if (damaged.Contains(exclusion.Index)) { skipped.Add(new(obj, IndexUnreadable)); continue; }
                await foreach (var (record, row) in Rows(table).ConfigureAwait(false))
                {
                    var ignored = new HashSet<string>(StringComparer.Ordinal) { Convert.ToHexString(record.Key) };
                    var prior = await ExclusionConflict(database, pending, table, exclusion, record, row, ignored, Meter(), token).ConfigureAwait(false);
                    if (prior is not null && prior.AsSpan().SequenceCompareTo(record.Key) < 0) Report(ExclusionViolation, obj, key: record.Key);
                }
            }
        }
    }
}
