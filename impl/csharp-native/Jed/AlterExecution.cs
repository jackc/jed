namespace Jed;

internal static partial class StatementExecution
{
    private sealed record AlterValue(int Original, CatalogColumn? Added = null, TypeSpec? Cast = null);
    private sealed record AlterRowStep(string Operation, int Ordinal, CatalogColumn? Added = null, TypeSpec? Type = null, Resolved? Expression = null);
    private static bool ExpressionUses(string text, string column) => ExpressionNodes(StoredExpression(text)).Any(node => node.Op == "name" && node.Text.Split('.')[^1] == column);
    private static string RenameExpression(string text, string before, string after)
    {
        _ = StoredExpression(text);
        var lexer = new Lexer(text); var tokens = new List<Token>();
        for (var token = lexer.Next(); token.Kind != TokenKind.End; token = lexer.Next()) tokens.Add(token);
        for (var i = 0; i < tokens.Count; i++)
        {
            if (tokens[i].Text == "(" && i > 0 && tokens[i - 1].Kind is TokenKind.Word or TokenKind.QuotedName)
            {
                var end = tokens.FindIndex(i + 1, token => token.Text == ")");
                if (end > i && (i > 1 && tokens[i - 2].Text is "::" or "as" || end + 1 < tokens.Count && tokens[end + 1].Kind == TokenKind.String))
                { i = end; continue; }
            }
            if (tokens[i].Kind is TokenKind.Word or TokenKind.QuotedName && tokens[i].Text == before && (i + 1 == tokens.Count || tokens[i + 1].Text != "("))
                tokens[i] = new(TokenKind.QuotedName, after);
        }
        return string.Join(' ', tokens.Select(Parser.RenderToken));
    }
    private static SqlValue GeneratedValue(CatalogColumn column, Resolved expression, SqlValue[] row, Meter meter, Catalog catalog)
    {
        var value = Resolve.Cast(Evaluate.Expr(expression, meter, row: row), column.Type.Type);
        Resolve.CheckVarchar(value, column.Type);
        return DomainPlan.Apply(column.Type, Resolve.ApplyModifier(value, column.Type, explicitCast: false), meter, catalog);
    }
    private static async ValueTask<StatementResult> AlterFrame(Database database, PendingDatabase pending, AlterTableSyntax[] actions, Meter meter, CancellationToken token, bool matviewHalf = false)
    {
        if (actions[0].TableIfExists && !RelationExists(pending.Catalog, actions[0].Table)) return new([], []);
        if (!matviewHalf && (pending.Catalog.Views ?? []).FirstOrDefault(view => view.Name == actions[0].Table) is { Materialized: true } matview)
        {
            // materialized-views.md §6: only the rename forms apply to a materialized view.
            foreach (var action in actions)
            {
                if (action.Operation is not ("rename" or "rename_column"))
                    throw new SqlException(SqlStates.WrongObjectType, $"ALTER action cannot be performed on relation \"{matview.Name}\"");
                await AlterView(database, pending, new AlterViewSyntax(action.Table, action.Operation, action.Column, action.Name) { Materialized = true }, meter, token).ConfigureAwait(false);
            }
            return new([], []);
        }
        if (!matviewHalf && (pending.Catalog.Views ?? []).Any(view => view.Name == actions[0].Table))
        {
            foreach (var action in actions)
            {
                var viewAction = action.Operation switch
                {
                    "default" => new AlterViewSyntax(action.Table, "default", action.Column, Default: action.Expression, DefaultText: action.Text),
                    "drop_default" => new AlterViewSyntax(action.Table, "default", action.Column),
                    "rename" => new AlterViewSyntax(action.Table, "rename", Value: action.Name),
                    "rename_column" => new AlterViewSyntax(action.Table, "rename_column", action.Column, action.Name),
                    _ => throw new SqlException(SqlStates.WrongObjectType, "ALTER TABLE action requires a table")
                };
                _ = await AlterView(database, pending, viewAction, meter, token).ConfigureAwait(false);
            }
            return new([], []);
        }
        if (!pending.Catalog.Tables.Any(table => table.Name == actions[0].Table) && RelationExists(pending.Catalog, actions[0].Table))
            throw new SqlException(SqlStates.WrongObjectType, "ALTER TABLE target is not a table");
        var original = Table(pending.Catalog, actions[0].Table);
        // host-types.md §9: on a table with a column of an unavailable host type, only an ALTER whose
        // every action drops such a column runs.
        if (original.Columns.Select(column => HostType.UnavailableIn(column.Type.Type)).FirstOrDefault(host => host is not null) is { } unavailable &&
            !actions.All(action => action.Operation == "drop_column" && original.Columns.FirstOrDefault(column => column.Name == action.Column) is { } dropped && HostType.UnavailableIn(dropped.Type.Type) is not null))
            throw unavailable.UnavailableError();
        actions = actions.SelectMany(action => action.Operation == "drop_column" && action.Cascade
            ? original.Columns.Where(column => column.Name != action.Column && column.Generated is { } text && ExpressionUses(text, action.Column!))
                .Select(column => action with { Column = column.Name }).Append(action)
            : [action]).ToArray();
        if (actions.Any(action => action.Operation is "type" or "drop_column" or "rename" or "rename_column"))
            foreach (var index in original.Indexes ?? []) ParseIndexDefinitions(index); var table = original;
        var removedIndexNames = new HashSet<string>(StringComparer.Ordinal);
        var retypedColumns = new HashSet<string>(StringComparer.Ordinal);
        var values = Enumerable.Range(0, original.Columns.Length).Select(i => new AlterValue(i)).ToList();
        var rewrite = false; var validate = false; var changed = false;
        var rowSteps = new List<AlterRowStep>();
        foreach (var action in actions)
        {
            var columns = table.Columns.ToArray();
            var ordinal = action.Column is null || action.Operation is "drop_constraint" or "rename_constraint" ? -1 : Array.FindIndex(columns, column => column.Name == action.Column);
            if (action.Column is not null && action.Operation is not ("drop_constraint" or "rename_constraint") && ordinal < 0)
            {
                if (action.Operation == "drop_column" && action.IfExists) continue;
                throw new SqlException(SqlStates.UndefinedColumn, "column does not exist");
            }
            switch (action.Operation)
            {
                case "default" or "drop_default" when columns[ordinal].Generated is not null:
                    throw Errors.Syntax($"column \"{columns[ordinal].Name}\" of relation \"{table.Name}\" is a generated column");
                case "set_expression":
                {
                    // generated-columns.md §6.3.
                    var column = columns[ordinal];
                    if (column.Generated is null)
                        throw new SqlException(SqlStates.ObjectNotInPrerequisiteState, $"column \"{column.Name}\" of relation \"{table.Name}\" is not a generated column");
                    if (column.Virtual && (table.Checks ?? []).Length != 0)
                        throw new SqlException(SqlStates.FeatureNotSupported, "ALTER TABLE / SET EXPRESSION is not supported for virtual generated columns in tables with check constraints");
                    var pins = ValidateGeneration(pending.Catalog, table, ordinal, action.Expression!, meter);
                    if (!column.Virtual && pending.Catalog.Tables.Any(child => (child.ForeignKeys ?? []).Any(foreign => foreign.Parent == table.Name && foreign.ParentColumns.Contains(ordinal))))
                        throw Errors.Unsupported("SET EXPRESSION on a stored column a foreign key references");
                    columns[ordinal] = column with { Generated = action.Text!, GeneratedDependencies = pins }; table = table with { Columns = columns };
                    if (column.Virtual) { validate |= column.NotNull; break; }
                    var generation = Resolve.Expr(Resolve.Bind(Resolve.BindTypes(action.Expression!, pending.Catalog, meter.Temporal), Columns(table)), column.Type.Type);
                    rowSteps.Add(new("set", ordinal, Added: columns[ordinal], Expression: generation));
                    values[ordinal] = values[ordinal] with { Cast = column.Type }; rewrite = true; break;
                }
                case "drop_expression":
                    if (columns[ordinal].Generated is null)
                    {
                        if (action.IfExists) continue;
                        throw new SqlException(SqlStates.ObjectNotInPrerequisiteState, $"column \"{columns[ordinal].Name}\" of relation \"{table.Name}\" is not a generated column");
                    }
                    if (columns[ordinal].Virtual) throw new SqlException(SqlStates.FeatureNotSupported, "ALTER TABLE / DROP EXPRESSION is not supported for virtual generated columns");
                    columns[ordinal] = columns[ordinal] with { Generated = null, GeneratedDependencies = null }; table = table with { Columns = columns }; break;
                case "default": if (columns[ordinal].Identity) throw Errors.Syntax("identity column default is owned"); columns[ordinal] = WithDefault(columns[ordinal], action.Expression, action.Text, meter, pending.Catalog); table = table with { Columns = columns }; break;
                case "drop_default": if (columns[ordinal].Identity) throw Errors.Syntax("identity column default is owned"); columns[ordinal] = columns[ordinal] with { Default = null, DefaultExpression = null }; table = table with { Columns = columns }; break;
                case "nullable":
                    if (columns[ordinal].Identity) throw Errors.Syntax("identity column nullability is owned");
                    if (table.PrimaryKey.Contains(ordinal)) throw new SqlException(SqlStates.InvalidTableDefinition, "primary key column cannot be nullable");
                    columns[ordinal] = columns[ordinal] with { NotNull = false }; table = table with { Columns = columns }; break;
                case "not_null": columns[ordinal] = columns[ordinal] with { NotNull = true }; table = table with { Columns = columns }; validate = true; break;
                case "add_identity":
                {
                    var column = columns[ordinal];
                    if (!column.Type.Type.IsInteger()) throw new SqlException(SqlStates.InvalidParameterValue, "identity column type must be integer");
                    _ = SequenceDefinition("", action.Sequence ?? new(), forcedType: column.Type.Type);
                    if (!column.NotNull || column.Identity || column.Default is not null || column.DefaultExpression is not null)
                        throw new SqlException(SqlStates.ObjectNotInPrerequisiteState, "column is not eligible for identity");
                    var syntax = new ColumnSyntax(column.Name, column.Type.Type.Name(), true, false, null, Identity: true, IdentityAlways: action.Name == "always", Sequence: action.Sequence);
                    columns[ordinal] = CreateColumn(pending, table.Name, ordinal, syntax, meter); table = table with { Columns = columns }; break;
                }
                case "drop_identity":
                {
                    if (!columns[ordinal].Identity)
                    {
                        if (action.IfExists) continue;
                        throw new SqlException(SqlStates.ObjectNotInPrerequisiteState, "column is not an identity");
                    }
                    var sequence = IdentitySequence(pending.Catalog, columns[ordinal]);
                    DropDependentViews(pending, sequence.Name, 2, cascade: false);
                    pending.Catalog = pending.Catalog with { Sequences = (pending.Catalog.Sequences ?? []).Where(item => item.Name != sequence.Name).ToArray() };
                    meter.Sequences.State.Current.Remove(sequence.Name);
                    columns[ordinal] = columns[ordinal] with { Identity = false, IdentityAlways = false, Default = null, DefaultExpression = null };
                    table = table with { Columns = columns }; break;
                }
                case "identity_options":
                {
                    if (!columns[ordinal].Identity) throw new SqlException(SqlStates.ObjectNotInPrerequisiteState, "column is not an identity");
                    var sequence = IdentitySequence(pending.Catalog, columns[ordinal]);
                    PutSequence(pending, SequenceDefinition(sequence.Name, action.Sequence ?? new(), sequence, columns[ordinal].Type.Type));
                    if (action.Name is { } generation) columns[ordinal] = columns[ordinal] with { IdentityAlways = generation == "always" };
                    table = table with { Columns = columns }; break;
                }
                case "add_column":
                {
                    var definition = action.Definition!;
                    if (columns.Any(column => column.Name == definition.Name))
                    {
                        if (action.IfExists) continue;
                        throw new SqlException(SqlStates.DuplicateColumn, "column already exists");
                    }
                    var column = CreateColumn(pending, table.Name, columns.Length, definition, meter, actions.SelectMany(action => action.AddedConstraints ?? []).Where(constraint => constraint.Kind == "unique" && constraint.Name is not null).Select(constraint => constraint.Name!));
                    Resolved? generation = null;
                    if (definition.Generated is { } generatedSyntax)
                    {
                        // generated-columns.md §4.1: backfill each existing row; a column added
                        // earlier in this statement is not readable this slice.
                        var widened = table with { Columns = [.. columns, column] };
                        column = column with { GeneratedDependencies = ValidateGeneration(pending.Catalog, widened, columns.Length, generatedSyntax, meter) };
                        // §6.1: a virtual column's slot is NULL; a stored one is computed per row.
                        if (!column.Virtual) generation = Resolve.Expr(Resolve.Bind(Resolve.BindTypes(generatedSyntax, pending.Catalog, meter.Temporal), Columns(widened)), column.Type.Type);
                    }
                    rowSteps.Add(new("add", columns.Length, Added: column, Expression: generation));
                    values.Add(new(-1, column)); table = table with { Columns = [.. columns, column] };
                    table = AddDefinitions(pending.Catalog, table, action.AddedConstraints ?? [], meter); rewrite = true; break;
                }
                case "drop_column":
                {
                    if (table.PrimaryKey.Contains(ordinal)) throw Errors.Unsupported("dropping primary key member");
                    var name = columns[ordinal].Name;
                    var dependents = columns.Where((column, index) => index != ordinal && column.Generated is { } text && ExpressionUses(text, name)).Select(column => column.Name).ToArray();
                    if (dependents.Length != 0 && !action.Cascade)
                        throw new SqlException(SqlStates.DependentObjectsStillExist, $"cannot drop column {name} of table {table.Name} because other objects depend on it");
                    DropDependentViews(pending, table.Name, 0, action.Cascade, name);
                    foreach (var owned in (pending.Catalog.Sequences ?? []).Where(sequence => sequence.OwnerTable == table.Name && sequence.OwnerColumn == ordinal).ToArray())
                        DropDependentViews(pending, owned.Name, 2, action.Cascade);
                    DropViewColumnAliases(pending, table.Name, ordinal);
                    static int Shift(int value, int removed) => value > removed ? value - 1 : value;
                    if (!action.Cascade && (table.Exclusions ?? []).Any(exclusion => !exclusion.Columns.Contains(ordinal) &&
                        table.Indexes!.Any(index => index.Name == exclusion.Index && index.Predicate is { } predicate && ExpressionUses(predicate, name))))
                        throw new SqlException(SqlStates.DependentObjectsStillExist, "exclusion predicate depends on column");
                    var retainedIndexes = (table.Indexes ?? []).Where(index => !index.Keys.Any(key => key.Column == ordinal || key.Expression is { } expr && ExpressionUses(expr, name)) &&
                        (index.Predicate is null || !ExpressionUses(index.Predicate, name))).ToArray();
                    removedIndexNames.UnionWith((table.Indexes ?? []).Except(retainedIndexes).Select(index => index.Name));
                    foreach (var child in pending.Catalog.Tables.Select(item => item.Name == table.Name ? table : item).ToArray())
                    {
                        var foreignKeys = new List<CatalogForeignKey>();
                        foreach (var foreign in child.ForeignKeys ?? [])
                        {
                            if (foreign.Parent != table.Name) { foreignKeys.Add(foreign); continue; }
                            if (foreign.ParentColumns.Contains(ordinal))
                            {
                                if (!action.Cascade) throw new SqlException(SqlStates.DependentObjectsStillExist, "foreign key references column");
                                continue;
                            }
                            foreignKeys.Add(foreign with { ParentColumns = foreign.ParentColumns.Select(value => Shift(value, ordinal)).ToArray() });
                        }
                        if (child.Name == table.Name) table = table with { ForeignKeys = foreignKeys.ToArray() };
                        else Put(pending, child with { ForeignKeys = foreignKeys.ToArray() });
                    }
                    table = table with
                    {
                        Columns = columns.Where((_, i) => i != ordinal).ToArray(),
                        PrimaryKey = table.PrimaryKey.Select(value => Shift(value, ordinal)).ToArray(),
                        Checks = (table.Checks ?? []).Where(check => !ExpressionUses(check.Expression, name)).ToArray(),
                        Indexes = retainedIndexes.Select(index => index with { Keys = index.Keys.Select(key => key.Column < 0 ? key : key with { Column = Shift(key.Column, ordinal) }).ToArray() }).ToArray(),
                        Exclusions = (table.Exclusions ?? []).Where(exclusion => retainedIndexes.Any(index => index.Name == exclusion.Index)).Select(exclusion => exclusion with { Columns = exclusion.Columns.Select(value => Shift(value, ordinal)).ToArray() }).ToArray(),
                        ForeignKeys = (table.ForeignKeys ?? []).Where(foreign => !foreign.Columns.Contains(ordinal)).Select(foreign => foreign with { Columns = foreign.Columns.Select(value => Shift(value, ordinal)).ToArray() }).ToArray()
                    };
                    foreach (var sequence in (pending.Catalog.Sequences ?? []).Where(sequence => sequence.OwnerTable == table.Name && sequence.OwnerColumn == ordinal)) meter.Sequences.State.Current.Remove(sequence.Name);
                    pending.Catalog = pending.Catalog with { Sequences = (pending.Catalog.Sequences ?? []).Where(sequence => sequence.OwnerTable != table.Name || sequence.OwnerColumn != ordinal)
                        .Select(sequence => sequence.OwnerTable == table.Name ? sequence with { OwnerColumn = Shift(sequence.OwnerColumn, ordinal) } : sequence).ToArray() };
                    rowSteps.Add(new("drop", ordinal)); values.RemoveAt(ordinal); rewrite = true; break;
                }
                case "type":
                    WritableCheckDependencies(table, pending.Catalog, meter);
                {
                    if (columns[ordinal].Generated is { } generatedText)
                    {
                        // generated-columns.md §6.4.
                        if (action.Expression is not null) throw new SqlException(SqlStates.InvalidColumnDefinition, "cannot specify USING when altering type of generated column");
                        var newType = pending.Catalog.ParseType(action.Name!);
                        if (columns[ordinal].Virtual) VirtualColumnType(newType.Type, newType.Domain, columns[ordinal].Name);
                        var expansion = Resolve.Expr(Resolve.Bind(Resolve.BindTypes(StoredExpression(generatedText), pending.Catalog, meter.Temporal), Columns(table)), newType.Type);
                        if (expansion.Type != SqlType.Unknown && !CanAssignGeneration(expansion.Type, newType.Type))
                            throw new SqlException(SqlStates.DatatypeMismatch, $"generation expression for column \"{columns[ordinal].Name}\" cannot be cast automatically to type {newType.Type.Name()}");
                    }
                    if (columns.Any(column => column.Generated is { } text && ExpressionUses(text, columns[ordinal].Name)))
                        throw new SqlException(SqlStates.FeatureNotSupported, "cannot alter type of a column used by a generated column");
                    retypedColumns.Add(columns[ordinal].Name);
                    var type = pending.Catalog.ParseType(action.Name!);
                    if (columns[ordinal].Identity)
                    {
                        if (!type.Type.IsInteger()) throw new SqlException(SqlStates.InvalidParameterValue, "identity column type must be integer");
                        var sequence = IdentitySequence(pending.Catalog, columns[ordinal]);
                        var oldDefault = SequenceDefinition("", new(Increment: sequence.Increment), forcedType: columns[ordinal].Type.Type);
                        var bounds = new SequenceOptions(NoMinimum: sequence.Minimum == oldDefault.Minimum, NoMaximum: sequence.Maximum == oldDefault.Maximum);
                        PutSequence(pending, SequenceDefinition(sequence.Name, bounds, sequence, type.Type));
                    }
                    var expression = action.Expression is null ? null : Resolve.Expr(Resolve.Bind(Resolve.BindTypes(action.Expression, pending.Catalog, meter.Temporal), Columns(table)));
                    expression ??= new("column", columns[ordinal].Type.Type, default, [], Slot: ordinal);
                    // alter.md §3.3: use the explicit base conversion, then check length
                    // by assignment unless the author supplied USING.
                    var checkLength = action.Expression is null && type.Length is not null;
                    var conversion = checkLength ? type with { Length = null } : type;
                    if (!checkLength || expression.Type != type.Type)
                        expression = new("cast", type.Type, default, [expression], Target: conversion);
                    if (checkLength) expression = new("assign_coerce", type.Type, default, [expression], Target: type);
                    rowSteps.Add(new("type", ordinal, Type: type, Expression: expression));
                    var changedColumn = columns[ordinal] with { Type = type, IntervalFields = type.IntervalFields };
                    if (!CollationRules.Collatable(type.Type)) changedColumn = changedColumn with { Collation = null, CollationData = null, CollationSkew = false };
                    else if (!CollationRules.Collatable(columns[ordinal].Type.Type)) changedColumn = ColumnCollation(pending, changedColumn, null, meter);
                    if (changedColumn.Default is { } constant && (type.Domain is not null || type.Type.Kind == SqlKind.Enum))
                    {
                        // enum.md §4, domain.md §7: an enum or domain column keeps no constant default; the
                        // converted value becomes the expression default of its literal, NULL no default.
                        var converted = Evaluate.Expr(new("cast", type.Type, default, [new Resolved("constant", constant.Type, constant, [])], Target: type with { Domain = null }), meter);
                        var literal = converted.IsNull ? null : converted.Type.IsInteger() || converted.Type.Kind is SqlKind.Boolean or SqlKind.Decimal && converted.Type.Host is null
                            ? converted.ToString() : "'" + converted.ToString().Replace("'", "''", StringComparison.Ordinal) + "'";
                        changedColumn = changedColumn with { Default = null, DefaultExpression = literal };
                    }
                    else if (changedColumn.Default is { } constant2) changedColumn = changedColumn with { Default = Evaluate.Expr(new("cast", type.Type, default, [new Resolved("constant", constant2.Type, constant2, [])], Target: conversion), meter) };
                    if (changedColumn.DefaultExpression is { } defaultText)
                    {
                        _ = StoredExpression(defaultText);
                        // alter.md §2.4: the converted default is stored canonically.
                        var defaultType = checkLength ? type.Type.Name() : action.Name;
                        var (castExpression, castText) = Parser.CanonicalExpression("CAST ( " + defaultText + " AS " + defaultType + " )");
                        changedColumn = WithDefault(changedColumn, castExpression, castText, meter, pending.Catalog);
                    }
                    columns[ordinal] = changedColumn; table = table with { Columns = columns };
                    values[ordinal] = values[ordinal] with { Cast = type }; rewrite = true; break;
                }
                case "add_constraint":
                    table = AddDefinitions(pending.Catalog, table, [action.Constraint!], meter); validate = true;
                    rewrite |= action.Constraint!.Kind == "primary"; break;
                case "drop_primary":
                {
                    if (table.PrimaryKey.Length == 0) throw new SqlException(SqlStates.UndefinedObject, "table has no primary key");
                    foreach (var child in pending.Catalog.Tables.Select(item => item.Name == table.Name ? table : item).ToArray())
                    {
                        var dependent = (child.ForeignKeys ?? []).Where(foreign => foreign.Parent == table.Name && SameColumns(foreign.ParentColumns, table.PrimaryKey)).ToArray();
                        if (dependent.Length == 0) continue;
                        if (!action.Cascade) throw new SqlException(SqlStates.DependentObjectsStillExist, "foreign key references primary key");
                        var updated = child with { ForeignKeys = (child.ForeignKeys ?? []).Except(dependent).ToArray() };
                        if (child.Name == table.Name) table = updated; else Put(pending, updated);
                    }
                    table = table with { PrimaryKey = [] }; rewrite = true; break;
                }
                case "drop_constraint":
                {
                    var name = action.Column!;
                    if (!ConstraintNames(table).Contains(name, StringComparer.Ordinal))
                    {
                        if (action.IfExists) continue;
                        throw new SqlException(SqlStates.UndefinedObject, "constraint does not exist");
                    }
                    var excludedIndex = (table.Exclusions ?? []).FirstOrDefault(exclusion => exclusion.Name == name)?.Index;
                    var remaining = (table.Indexes ?? []).Where(index => (!index.IsConstraint || index.Name != name) && index.Name != excludedIndex).ToArray();
                    removedIndexNames.UnionWith((table.Indexes ?? []).Except(remaining).Select(index => index.Name));
                    foreach (var child in pending.Catalog.Tables.Select(item => item.Name == table.Name ? table : item).ToArray())
                    {
                        var lost = (child.ForeignKeys ?? []).Where(foreign => foreign.Parent == table.Name && !SameColumns(foreign.ParentColumns, table.PrimaryKey) &&
                            !remaining.Any(index => index.Unique && index.Predicate is null && index.Keys.All(key => key.Expression is null) && SameColumns(foreign.ParentColumns, index.Keys.Select(key => key.Column)))).ToArray();
                        if (lost.Length == 0) continue;
                        if (!action.Cascade) throw new SqlException(SqlStates.DependentObjectsStillExist, "foreign key requires unique constraint");
                        var updated = child with { ForeignKeys = (child.ForeignKeys ?? []).Except(lost).ToArray() };
                        if (child.Name == table.Name) table = updated; else Put(pending, updated);
                    }
                    table = table with { Checks = (table.Checks ?? []).Where(check => check.Name != name).ToArray(),
                        ForeignKeys = (table.ForeignKeys ?? []).Where(foreign => foreign.Name != name).ToArray(),
                        Exclusions = (table.Exclusions ?? []).Where(exclusion => exclusion.Name != name).ToArray(),
                        Indexes = remaining }; break;
                }
                case "rename_constraint":
                {
                    var name = action.Column!; var renamed = action.Name!;
                    if (!ConstraintNames(table).Contains(name, StringComparer.Ordinal)) throw new SqlException(SqlStates.UndefinedObject, "constraint does not exist");
                    if (ConstraintNames(table).Contains(renamed, StringComparer.Ordinal)) throw new SqlException(SqlStates.DuplicateObject, "constraint already exists");
                    var index = (table.Indexes ?? []).FirstOrDefault(index => index.Name == name && (index.IsConstraint || (table.Exclusions ?? []).Any(exclusion => exclusion.Index == name)));
                    if (index is not null && renamed.StartsWith("jed_", StringComparison.Ordinal)) throw new SqlException(SqlStates.ReservedName, "reserved backing index name");
                    if (index is not null && RelationExists(pending.Catalog, renamed)) throw new SqlException(SqlStates.DuplicateTable, "relation already exists");
                    table = table with { Checks = (table.Checks ?? []).Select(check => check.Name == name ? check with { Name = renamed } : check).ToArray(),
                        ForeignKeys = (table.ForeignKeys ?? []).Select(foreign => foreign.Name == name ? foreign with { Name = renamed } : foreign).ToArray(),
                        Indexes = (table.Indexes ?? []).Select(item => item.Name == name ? item with { Name = renamed } : item).ToArray(),
                        Exclusions = (table.Exclusions ?? []).Select(exclusion => exclusion.Name == name ? exclusion with { Name = renamed, Index = renamed } : exclusion).ToArray() };
                    if (index is not null)
                    {
                        pending.IndexTrees[renamed] = database.IndexTree(index, pending, pending.Before);
                        pending.IndexTrees.Remove(name);
                    }
                    break;
                }
                case "rename_column":
                {
                    if (columns.Any(column => column.Name == action.Name)) throw new SqlException(SqlStates.DuplicateColumn, "column already exists");
                    RenameViews(pending, table.Name, table.Name, 0, columns.Select(column => column.Name).ToArray(), ordinal, action.Name!);
                    var old = columns[ordinal].Name; columns[ordinal] = columns[ordinal] with { Name = action.Name! };
                    for (var i = 0; i < columns.Length; i++)
                        if (columns[i].Generated is { } generationText) columns[i] = columns[i] with { Generated = RenameExpression(generationText, old, action.Name!) };
                    table = table with { Columns = columns,
                        Checks = (table.Checks ?? []).Select(check => check with { Expression = RenameExpression(check.Expression, old, action.Name!) }).ToArray(),
                        Indexes = (table.Indexes ?? []).Select(index => index with { Predicate = index.Predicate is null ? null : RenameExpression(index.Predicate, old, action.Name!),
                            Keys = index.Keys.Select(key => key.Expression is null ? key : key with { Expression = RenameExpression(key.Expression, old, action.Name!) }).ToArray() }).ToArray() }; break;
                }
                case "rename":
                {
                    foreach (var column in table.Columns) if (column.DefaultExpression is { } definition) _ = StoredExpression(definition);
                    if (RelationExistsAnywhere(pending.Catalog, action.Name!)) throw new SqlException(SqlStates.DuplicateTable, "relation already exists");
                    if (pending.Catalog.Definitions.Any(item => DefinitionUsesType(item, table.Name)))
                        throw Errors.Unsupported("renaming a table used as a signature type");
                    RenameViews(pending, table.Name, action.Name!, 0);
                    var old = table.Name;
                    pending.Catalog = pending.Catalog with { Statistics = pending.Catalog.Statistics?.Select(stat => stat.Table == old ? stat with { Table = action.Name! } : stat).ToArray() };
                    table = table with { Name = action.Name!,
                        Checks = (table.Checks ?? []).Select(check => check with { Expression = RenameExpression(check.Expression, old, action.Name!) }).ToArray() };
                    pending.Catalog = pending.Catalog with { Tables = pending.Catalog.Tables.Where(item => item.Name != old).Select(item => item with {
                        ForeignKeys = (item.ForeignKeys ?? []).Select(foreign => foreign.Parent == old ? foreign with { Parent = action.Name! } : foreign).ToArray() }).ToArray(),
                        Sequences = (pending.Catalog.Sequences ?? []).Select(sequence => sequence.OwnerTable == old ? sequence with { OwnerTable = action.Name! } : sequence).ToArray() };
                    table = table with { ForeignKeys = (table.ForeignKeys ?? []).Select(foreign => foreign.Parent == old ? foreign with { Parent = action.Name! } : foreign).ToArray() };
                    if (pending.Trees.Remove(old, out var tree)) pending.Trees[action.Name!] = tree;
                    break;
                }
                default: throw Errors.Unsupported($"ALTER TABLE {action.Operation}");
            }
            changed = true;
        }
        if (!changed)
        {
            // Skipped actions still complete an ALTER frame on an existing
            // table, staging its catalog generation without rewriting rows.
            Put(pending, table); return new([], []);
        }
        foreach (var name in retypedColumns)
            if (table.Columns.Any(column => column.Name == name) && DependentViews(pending.Catalog, [table.Name], 0, name).Count != 0)
                throw Errors.Unsupported("view depends on altered column type");
        foreach (var ordinal in table.PrimaryKey) Keyable(table.Columns[ordinal].Type.Type);
        foreach (var index in table.Indexes ?? [])
            foreach (var key in index.Keys.Where(key => key.Expression is null))
                if (index.Kind == 1) GinIndex.ValidateType(table.Columns[key.Column].Type.Type); else if (index.Kind == 2) GistBounds.ValidateType(table.Columns[key.Column].Type.Type, table.Columns[key.Column].Type); else Keyable(table.Columns[key.Column].Type.Type);
        var finalTables = pending.Catalog.Tables.Where(item => item.Name != original.Name && item.Name != table.Name).Append(table).ToArray();
        foreach (var child in finalTables)
            foreach (var foreign in child.ForeignKeys ?? [])
            {
                var parent = finalTables.First(item => item.Name == foreign.Parent);
                for (var i = 0; i < foreign.Columns.Length; i++)
                    if (!ForeignKeyTypes(child.Columns[foreign.Columns[i]].Type.Type, parent.Columns[foreign.ParentColumns[i]].Type.Type)) throw Errors.Type("foreign key types must remain comparable");
            }
        if (rowSteps.Any(step => step.Operation == "type"))
        {
            table = table with { Indexes = (table.Indexes ?? []).Select(index =>
            {
                var dependencies = new List<Resolved>();
                var keys = index.Keys.ToArray();
                for (var k = 0; k < keys.Length; k++)
                {
                    if (keys[k].Expression is not { } sql)
                    {
                        if (index.Kind == 1)
                        {
                            var type = table.Columns[keys[k].Column].Type.Type;
                            GinIndex.ValidateType(type);
                            keys[k] = keys[k] with { Opclass = CatalogOpclass.Gin(type) };
                        }
                        if (index.Kind == 2)
                        {
                            var type = table.Columns[keys[k].Column].Type.Type;
                            var priorClass = keys[k].Opclass;
                            var required = priorClass is not null && priorClass != CatalogOpclass.Resolve(priorClass.Type) ? priorClass.Name : null;
                            var selected = CatalogOpclass.Resolve(type, required);
                            if (required is not null && selected is null)
                                throw new SqlException(SqlStates.UndefinedObject, "operator class unavailable for altered column");
                            keys[k] = keys[k] with { Opclass = selected };
                        }
                        continue;
                    }
                    var resolved = Resolve.Expr(Resolve.Bind(Resolve.BindTypes(StoredExpression(sql), pending.Catalog, meter.Temporal), Columns(table)));
                    ValidateIndexDependencies(resolved);
                    if (index.Kind == 2)
                    {
                        if (keys[k].GistExpressionType is { } prior && prior.Type != resolved.Type)
                            throw Errors.Unsupported("ALTER would change the type of a GiST expression key");
                        GistBounds.ValidateType(resolved.Type);
                        keys[k] = keys[k] with { GistExpressionType = new(resolved.Type), Opclass = CatalogOpclass.Resolve(resolved.Type, keys[k].Opclass?.Name) };
                    }
                    else Keyable(resolved.Type);
                    dependencies.Add(resolved);
                }
                if (index.Predicate is { } predicate)
                {
                    var resolved = Resolve.Expr(Resolve.Bind(Resolve.BindTypes(StoredExpression(predicate), pending.Catalog, meter.Temporal), Columns(table)));
                    if (!resolved.Type.IsBooleanContext()) throw Errors.Type("index predicate requires boolean");
                    dependencies.Add(resolved);
                }
                dependencies.AddRange(ExclusionDependencies(table, index with { Keys = keys }));
                return PinIndexDependencies(index with { Keys = keys }, dependencies, meter);
            }).ToArray() };
            table = table with { Checks = (table.Checks ?? []).Select(check => check with { HostDependencies = HostDependencies.Collect(
                [Resolve.Expr(Resolve.Bind(Resolve.BindTypes(StoredExpression(check.Expression), HostDependencies.Restrict(pending.Catalog, check.HostDependencies), meter.Temporal), Columns(table)))], immutable: false) }).ToArray() };
            finalTables = finalTables.Select(candidate => candidate.Name == table.Name ? table : candidate).ToArray();
        }
        pending.Catalog = pending.Catalog with { Tables = finalTables };
        RevalidateViews(database, pending, table.Name, 0, meter, token);
        var source = database.Tree(original, pending, pending.Before); var result = source;
        var candidateRows = new List<SqlValue[]>();
        if (rewrite || validate)
        {
            if (rewrite)
            {
                long scanUnits = source.NodeCount;
                await foreach (var record in source.ScanAsync(token).ConfigureAwait(false)) scanUnits = Meter.Add(scanUnits, source.ValueReadUnits(record));
                meter.Charge(scanUnits);
            }
            else meter.Charge(await source.CountPagesAsync(token).ConfigureAwait(false));
            meter.Checkpoint();
            if (rewrite) result = database.Tree(table with { Root = 0 }, null, pending.Before);
            var checks = (table.Checks ?? []).Where(check => rowSteps.Any(step => step.Operation is "type" or "set") || !(original.Checks ?? []).Any(prior => prior.Name == check.Name && prior.Expression == check.Expression)).ToArray();
            long rewrittenRowid = -1;
            var keptChains = new HashSet<uint>();
            await foreach (var record in source.ScanAsync(token).ConfigureAwait(false))
            {
                meter.Charge(Costs.StorageRowRead);
                meter.Checkpoint();
                var row = original.DecodeRow(await source.MaterializeRecordAsync(record, token).ConfigureAwait(false));
                // large-values.md §15.2: the source column each new column copies unchanged (-1: replaced).
                var origin = Enumerable.Range(0, row.Length).ToArray();
                foreach (var step in rowSteps)
                {
                    if (step.Operation == "add") origin = [.. origin, -1];
                    else if (step.Operation == "drop") origin = origin.Where((_, ordinal) => ordinal != step.Ordinal).ToArray();
                    else origin[step.Ordinal] = -1;
                }
                foreach (var step in rowSteps)
                {
                    if (step.Operation == "add") row = [.. row, step.Expression is { } generation ? GeneratedValue(step.Added!, generation, row, meter, pending.Catalog) : step.Added!.Generated is not null ? SqlValue.Null(step.Added.Type.Type) : DefaultValue(step.Added!, meter, pending.Catalog)];
                    else if (step.Operation == "set") row[step.Ordinal] = GeneratedValue(step.Added!, step.Expression!, row, meter, pending.Catalog);
                    else if (step.Operation == "drop") row = row.Where((_, ordinal) => ordinal != step.Ordinal).ToArray();
                    else
                    {
                        var value = step.Expression is { } expression ? Evaluate.Expr(expression, meter, row: row) : row[step.Ordinal];
                        row[step.Ordinal] = DomainPlan.Apply(step.Type!, Resolve.ApplyModifier(Resolve.Cast(value, step.Type!.Type), step.Type, explicitCast: false), meter, pending.Catalog);
                    }
                }
                Validate(table with { Checks = checks }, row, meter, pending.Catalog); candidateRows.Add(row);
                if (rewrite)
                {
                    var encoded = result.PrepareRecord(table.EncodeRow(row, original.PrimaryKey.Length == 0 ? KeyEncoding.ReadInteger(record.Key) : checked(++rewrittenRowid)), meter);
                    // A copied value of a column outside the new primary key keeps its stored chain
                    // where the new plan stores it in the same form.
                    var previous = new StorageRecord(record.Key, origin.Select(source => source < 0 ? null : record.Cells[source]).ToArray())
                    { FreshChains = record.FreshChains is null ? null : origin.Select(source => source < 0 ? null : record.FreshChains[source]).ToArray() };
                    var unchanged = Enumerable.Range(0, origin.Length).Where(slot => origin[slot] >= 0 && !table.PrimaryKey.Contains(slot)).ToHashSet();
                    if (unchanged.Count > 0)
                    {
                        encoded = result.KeepUnchangedChains(encoded, previous, unchanged);
                        await result.KeptChainPagesAsync(encoded, keptChains, token).ConfigureAwait(false);
                    }
                    if (await result.FindAsync(encoded.Key, token).ConfigureAwait(false) is not null) throw new SqlException(SqlStates.UniqueViolation, "rewritten primary key duplicates");
                    result = await result.UpsertAsync(encoded, token).ConfigureAwait(false);
                }
            }
            if (rewrite)
            {
                var cleared = await source.ClearAsync(token).ConfigureAwait(false); pending.RetiredPages.UnionWith(cleared.RetiredPages.Where(page => !keptChains.Contains(page)));
                pending.Trees.Remove(original.Name); pending.Rewritten.Add(table.Name);
            }
        }
        if (rewrite && table.Columns.Select((column, i) => (Column: column, Source: values[i].Original)).Any(item => item.Source >= 0 && !original.Columns[item.Source].NotNull && item.Column.NotNull))
        {
            meter.Charge(await source.CountPagesAsync(token).ConfigureAwait(false));
            await foreach (var record in source.ScanAsync(token).ConfigureAwait(false)) { meter.Charge(Costs.StorageRowRead); meter.Checkpoint(); }
        }
        var rekeyed = table.PrimaryKey.Length != original.PrimaryKey.Length || table.PrimaryKey.Select((column, i) =>
            i >= original.PrimaryKey.Length || values[column].Original != original.PrimaryKey[i] || values[column].Cast is not null).Any(changed => changed);
        var rebuildExistingIndexes = rekeyed || values.Any(value => value.Cast is not null);
        var renamedIndexes = actions.Where(action => action.Operation == "rename_constraint").ToDictionary(action => action.Column!, action => action.Name!, StringComparer.Ordinal);
        Put(pending, table, rewrite ? result : null);
        CheckTypeDefinitions(pending.Catalog, table.Name);
        if (rowSteps.Any(step => step.Operation is "type" or "drop")) ClearStatistics(pending, table.Name);
        foreach (var index in original.Indexes ?? [])
            if (rebuildExistingIndexes || removedIndexNames.Contains(index.Name) || !renamedIndexes.ContainsKey(index.Name) && !(table.Indexes ?? []).Any(current => current.Name == index.Name))
            {
                var cleared = await database.IndexTree(index, pending, pending.Before).ClearAsync(token).ConfigureAwait(false);
                pending.RetiredPages.UnionWith(cleared.RetiredPages); if (index.Gist is { } gist) pending.RetiredPages.UnionWith(await gist.PagesAsync(token).ConfigureAwait(false)); pending.IndexTrees.Remove(index.Name);
            }
        foreach (var index in table.Indexes ?? [])
            if (rebuildExistingIndexes || removedIndexNames.Contains(index.Name) || !renamedIndexes.ContainsValue(index.Name) && !(original.Indexes ?? []).Any(prior => prior.Name == index.Name))
                await BuildIndex(database, pending, table, index, meter, token, chargeScan: false).ConfigureAwait(false);
        if (candidateRows.Count != 0)
        {
            ValidateAddedExclusions(table, original, candidateRows.ToArray(), meter, pending.Catalog);
            foreach (var foreign in table.ForeignKeys ?? [])
            {
                if (foreign.Parent != table.Name || (original.ForeignKeys ?? []).Any(prior => prior.Name == foreign.Name)) continue;
                foreach (var row in candidateRows)
                {
                    if (foreign.Columns.Any(column => row[column].IsNull)) continue;
                    foreach (var parentRow in candidateRows)
                    {
                        meter.Charge(Costs.ConstraintCheck); meter.Checkpoint();
                        if (SameForeignKey(row, foreign.Columns, parentRow, foreign.ParentColumns)) break;
                    }
                }
            }
            await ValidateForeignKeys(database, pending, table, candidateRows, token).ConfigureAwait(false);
        }
        return new([], []);
    }
}
