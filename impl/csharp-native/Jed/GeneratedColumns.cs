namespace Jed;

// Stored generated columns (generated-columns.md). A generated column's value is
// computed from the other columns of its own row after the base row is built and
// before NOT NULL / CHECK; an UPDATE recomputes it exactly when a column its
// expression references is a SET target of the statement.
internal static partial class StatementExecution
{
    private static readonly HashSet<string> SetReturningNames = new(StringComparer.Ordinal)
    {
        "generate_series", "unnest", "regexp_matches", "regexp_split_to_table", "json_each", "jsonb_each", "json_each_text",
        "jsonb_each_text", "json_array_elements", "jsonb_array_elements", "json_array_elements_text", "jsonb_array_elements_text",
        "json_object_keys", "jsonb_object_keys", "jsonb_path_query", "jsonb_path_query_tz", "json_populate_recordset",
        "jsonb_populate_recordset", "json_to_recordset", "jsonb_to_recordset", "json_table"
    };

    internal static bool HasGenerated(CatalogTable table) => table.Columns.Any(column => column.Generated is not null);

    private static SqlException NotGeneratedDefault(string column) =>
        new(SqlStates.GeneratedAlways, $"cannot insert a non-DEFAULT value into column \"{column}\"");
    private static SqlException GeneratedUpdate(string column) =>
        new(SqlStates.GeneratedAlways, $"column \"{column}\" can only be updated to DEFAULT");

    // §2: admission of a generation expression for table.Columns[ordinal].
    private static CatalogHostDependency[]? ValidateGeneration(Catalog catalog, CatalogTable table, int ordinal, Expression syntax, Meter meter, IReadOnlySet<string>? addedNow = null)
    {
        foreach (var node in ExpressionNodes(syntax))
        {
            if (node.Query is not null) throw new SqlException(SqlStates.FeatureNotSupported, "cannot use subquery in column generation expression");
            if (AggregateResolve.IsAggregate(node)) throw new SqlException(SqlStates.GroupingError, "aggregate functions are not allowed in column generation expressions");
            if (node.Window is not null) throw new SqlException(SqlStates.WindowingError, "window functions are not allowed in column generation expressions");
            if (node.Op == "call" && SetReturningNames.Contains(node.Text)) throw new SqlException(SqlStates.FeatureNotSupported, "set-returning functions are not allowed in column generation expressions");
            if (node.Op == "parameter") throw new SqlException(SqlStates.UndefinedParameter, "there is no parameter in a column generation expression");
        }
        foreach (var node in ExpressionNodes(syntax).Where(node => node.Op == "name"))
        {
            var leaf = node.Text.Split('.')[^1];
            var index = Array.FindIndex(table.Columns, column => column.Name == leaf);
            if (index < 0) continue;
            if (table.Columns[index].Generated is not null || index == ordinal)
                throw new SqlException(SqlStates.InvalidObjectDefinition, $"cannot use generated column \"{leaf}\" in column generation expression");
            if (addedNow?.Contains(leaf) == true) throw Errors.Unsupported("generation expression over a column added by the same statement");
        }
        var column = table.Columns[ordinal];
        var bound = Resolve.Bind(Resolve.BindTypes(syntax, catalog, meter.Temporal), Columns(table));
        var resolved = Resolve.Expr(bound, column.Type.Type);
        try
        {
            ValidateStoredExpression(syntax, immutable: true);
            ValidateIndexDependencies(resolved);
        }
        catch (SqlException error) when (error.SqlState == SqlStates.InvalidObjectDefinition)
        { throw new SqlException(SqlStates.InvalidObjectDefinition, "generation expression is not immutable"); }
        void Narrowings(Resolved node)
        {
            Resolved? zone = node.Op == "at_time_zone" ? node.Args[1] : node.Op == "call" && node.Text == "date_trunc" && node.Args.Length == 3 ? node.Args[2] :
                node.Op == "call" && node.Text == "make_timestamptz" && node.Args.Length == 7 ? node.Args[6] : null;
            if (zone is not null)
            {
                if (zone.Op != "constant") throw Errors.Unsupported("time-zone-dependent generation expression");
                if (!zone.Constant.IsNull)
                {
                    bool fixedZone;
                    try { fixedZone = meter.Temporal.ResolveZone(zone.Constant.AsText()).IsFixed; }
                    catch (SqlException) { fixedZone = false; }
                    if (!fixedZone) throw Errors.Unsupported("time-zone-dependent generation expression");
                }
            }
            foreach (var argument in node.Args) Narrowings(argument);
        }
        if (column.Virtual)
        {
            void Security(Resolved node)
            {
                if (node.HostFunction is not null) throw new SqlException(SqlStates.FeatureNotSupported, "generation expression uses user-defined function");
                foreach (var argument in node.Args) Security(argument);
            }
            Security(resolved);
            foreach (var node in ExpressionNodes(bound))
            {
                if (node.Op == "name" && Array.FindIndex(table.Columns, item => item.Name == node.Text.Split('.')[^1]) is var index && index >= 0 && UserDefined(table.Columns[index].Type.Type, table.Columns[index].Type.Domain) ||
                    node.Op == "bound" && node.Binding is { Op: "column" } binding && UserDefined(table.Columns[binding.Slot].Type.Type, table.Columns[binding.Slot].Type.Domain) ||
                    node.Op == "cast" && node.Type is { } target && UserDefined(target.Type, target.Domain))
                    throw new SqlException(SqlStates.FeatureNotSupported, "generation expression uses user-defined type");
            }
        }
        Narrowings(resolved);
        if (resolved.Type != SqlType.Unknown && !CanAssignGeneration(resolved.Type, column.Type.Type))
            throw new SqlException(SqlStates.DatatypeMismatch, $"column \"{column.Name}\" is of type {column.Type.Type.Name()} but default expression is of type {resolved.Type.Name()}");
        return HostDependencies.Collect([resolved], immutable: true);
    }

    private static bool CanAssignGeneration(SqlType source, SqlType target)
    {
        try { Assignable(source, target); return true; }
        catch (SqlException) { return false; }
    }

    // §2 foreign keys: an action that writes a generated referencing column is 42601.
    private static void ValidateGeneratedForeignKey(CatalogTable table, int[] columns, byte onDelete, byte onUpdate)
    {
        if (!columns.Any(column => table.Columns[column].Generated is not null)) return;
        if (onUpdate is 2 or 3 or 4) throw Errors.Syntax("invalid ON UPDATE action for foreign key constraint containing generated column");
        if (onDelete is 3 or 4) throw Errors.Syntax("invalid ON DELETE action for foreign key constraint containing generated column");
    }

    // §3.1: an INSERT target naming a generated column is 428C9 unless every VALUES
    // row writes DEFAULT there. Checked before any source row is read.
    private static void ValidateGeneratedInsertTargets(CatalogTable table, int[] slots, Expression[][] rows, bool selectSource, IReadOnlyDictionary<int, Expression>? viewDefaults)
    {
        for (var i = 0; i < slots.Length; i++)
        {
            var column = table.Columns[slots[i]];
            if (column.Generated is null) continue;
            if (selectSource || rows.Any(row => i < row.Length && row[i].Op != "default")) throw NotGeneratedDefault(column.Name);
        }
        foreach (var slot in viewDefaults?.Keys ?? [])
            if (slot < table.Columns.Length && table.Columns[slot].Generated is { }) throw NotGeneratedDefault(table.Columns[slot].Name);
    }

    private static bool GenerationReferences(Expression syntax, CatalogTable table, IReadOnlyCollection<int> assigned) =>
        ExpressionNodes(syntax).Any(node => node.Op == "name" && Array.FindIndex(table.Columns, column => column.Name == node.Text.Split('.')[^1]) is var index &&
            index >= 0 && assigned.Contains(index));

    // The generated columns a statement recomputes: all of them for an insert
    // (assigned is null), else those whose expression references an assigned column.
    internal static int[] RecomputedColumns(CatalogTable table, IReadOnlyCollection<int>? assigned)
    {
        var result = new List<int>();
        for (var i = 0; i < table.Columns.Length; i++)
        {
            if (table.Columns[i].Generated is not { } text || table.Columns[i].Virtual) continue;
            if (assigned is null || GenerationReferences(StoredExpression(text), table, assigned)) result.Add(i);
        }
        return result.ToArray();
    }

    // §3.1 step 2: compute the selected generated columns in column order over the row.
    private static void GenerateColumns(CatalogTable table, SqlValue[] row, Meter meter, Catalog catalog, int[] columns)
    {
        if (columns.Length == 0) return;
        var bound = Columns(table);
        foreach (var ordinal in columns)
        {
            var column = table.Columns[ordinal];
            row[ordinal] = Assign(StoredExpression(column.Generated!), column.Type, bound, row, meter, HostDependencies.Restrict(catalog, column.GeneratedDependencies));
        }
    }

    private static void Generate(CatalogTable table, SqlValue[] row, Meter meter, Catalog catalog, IReadOnlyCollection<int>? assigned = null)
    {
        if (!HasGenerated(table)) return;
        GenerateColumns(table, row, meter, catalog, RecomputedColumns(table, assigned));
    }
}

internal static partial class StatementExecution
{
    // §2.1: a virtual column may not have a user-defined type (PostgreSQL's CheckAttributeType walk).
    private static void VirtualColumnType(SqlType type, DomainUse? domain, string name)
    {
        if (domain is { Element: false }) throw new SqlException(SqlStates.FeatureNotSupported, $"virtual generated column \"{name}\" cannot have a domain type");
        if (type.Kind == SqlKind.Array) { VirtualColumnType(type.Element!, domain is { Element: true } ? domain with { Element = false } : null, name); return; }
        if (type.Kind == SqlKind.Range) { VirtualColumnType(type.Element!, null, name); return; }
        if (type.Kind == SqlKind.Composite) foreach (var field in type.Fields) VirtualColumnType(field.Type, field.Domain, field.Name);
        if (type.Kind is SqlKind.Composite or SqlKind.Enum)
            throw new SqlException(SqlStates.FeatureNotSupported, $"virtual generated column \"{name}\" cannot have a user-defined type");
    }
    private static bool UserDefined(SqlType type, DomainUse? domain) => domain is not null || type.Kind is SqlKind.Composite or SqlKind.Enum ||
        type.Kind is SqlKind.Array or SqlKind.Range && UserDefined(type.Element!, null);

    // §2.2: the persisted uses a virtual column may not have.
    private static bool UsesVirtual(CatalogTable table, IEnumerable<int> ordinals, params Expression?[] expressions) =>
        ordinals.Any(ordinal => ordinal >= 0 && table.Columns[ordinal].Virtual) ||
        expressions.Any(expression => expression is not null && ExpressionNodes(expression).Any(node => node.Op == "name" &&
            Array.FindIndex(table.Columns, column => column.Name == node.Text.Split('.')[^1]) is var index && index >= 0 && table.Columns[index].Virtual));
    private static void RejectVirtual(CatalogTable table, IEnumerable<int> ordinals, string what, params Expression?[] expressions)
    {
        if (UsesVirtual(table, ordinals, expressions)) throw new SqlException(SqlStates.FeatureNotSupported, $"{what} on virtual generated columns are not supported");
    }
}
