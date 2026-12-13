namespace Jed;

internal static partial class StatementExecution
{
    internal static bool RelationExists(Catalog catalog, string name) => catalog.Tables.Any(t => t.Name == name || (t.Indexes ?? []).Any(i => i.Name == name)) ||
        (catalog.Views ?? []).Any(v => v.Name == name) || (catalog.Sequences ?? []).Any(s => s.Name == name);
    private static IEnumerable<string> ConstraintNames(CatalogTable table) => (table.Checks ?? []).Select(c => c.Name)
        .Concat((table.ForeignKeys ?? []).Select(c => c.Name)).Concat((table.Exclusions ?? []).Select(c => c.Name))
        .Concat((table.Indexes ?? []).Where(i => i.IsConstraint).Select(i => i.Name));
    private static string GeneratedName(string table, string part, string label, Func<string, bool> occupied)
    {
        for (var suffix = 0; ; suffix++)
        {
            var tail = label + (suffix == 0 ? "" : suffix.ToString(System.Globalization.CultureInfo.InvariantCulture));
            var first = table; var second = part;
            while (TextEncoding.Utf8.GetByteCount(first) + TextEncoding.Utf8.GetByteCount(second) + tail.Length + (second.Length == 0 ? 1 : 2) > 63)
            {
                if (TextEncoding.Utf8.GetByteCount(first) > TextEncoding.Utf8.GetByteCount(second)) first = TrimRune(first);
                else second = TrimRune(second);
            }
            var name = first + "_" + (second.Length == 0 ? "" : second + "_") + tail;
            if (!occupied(name)) return name;
        }
    }
    private static string TrimRune(string text) => text.Length > 1 && char.IsLowSurrogate(text[^1]) ? text[..^2] : text[..^1];
    private static IEnumerable<Expression> ExpressionNodes(Expression expression)
    {
        yield return expression;
        foreach (var child in expression.Args) foreach (var node in ExpressionNodes(child)) yield return node;
        if (expression.Predicate is { } predicate) foreach (var node in ExpressionNodes(predicate)) yield return node;
    }
    private static void ValidateStoredExpression(Expression expression, bool isDefault = false, bool immutable = false)
    {
        foreach (var node in ExpressionNodes(expression))
        {
            if (node.Window is not null) throw new SqlException(SqlStates.WindowingError, "window in stored expression");
            if (node.Query is not null) throw Errors.Unsupported("subquery in stored expression");
            if (node.Op == "parameter") throw new SqlException(SqlStates.UndefinedParameter, "parameter in stored expression");
            if (AggregateResolve.IsAggregate(node)) throw new SqlException(SqlStates.GroupingError, "aggregate in stored expression");
            if (node.Op == "name" && isDefault) throw Errors.Unsupported("column reference in DEFAULT");
            if (immutable && node.Op == "stable_date") throw new SqlException(SqlStates.InvalidObjectDefinition, "index expression depends on statement clock");
            if (immutable && node.Op == "call" && node.Text is "now" or "clock_timestamp" or "current_timestamp" or "current_date" or "localtime" or "localtimestamp" or "uuidv4" or "uuidv7" or "nextval" or "currval" or "setval")
                throw new SqlException(SqlStates.InvalidObjectDefinition, "index expression must be immutable");
        }
    }
    private static CatalogColumn WithDefault(CatalogColumn column, Expression? expression, string? text, Meter meter, Catalog catalog)
    {
        column = column with { IntervalFields = column.Type.IntervalFields };
        if (expression is { Op: "null" } && column.Type.Domain is { Element: false } && text is not null) return column with { Default = null, DefaultExpression = text };
        if (expression is null || expression.Op == "null") return column with { Default = null, DefaultExpression = null };
        if (expression.Op == "text" && column.Type.Type == SqlType.Date && TemporalText.IsClockDate(expression.Text))
            return column with { Default = null, DefaultExpression = text ?? throw new InvalidOperationException("missing persisted default text") };
        expression = Resolve.BindTypes(expression, catalog, meter.Temporal);
        ValidateStoredExpression(expression, isDefault: true);
        if (column.Type.Type.Kind == SqlKind.Composite && expression.Op == "text")
        {
            // The format stores every non-NULL composite default as SQL text,
            // including record-input literals; validate the assignment now.
            _ = Assign(expression, column.Type, [], [], meter, catalog);
            return column with { Default = null, DefaultExpression = text ?? throw new InvalidOperationException("missing persisted default text") };
        }
        // host-types.md §2.5: a host column's default stores through its typmod when it is applied.
        if (column.Type.Type.IsHost && column.Type.Typmod is not null && expression.Op is "integer" or "decimal" or "text" or "boolean")
        {
            _ = Assign(expression, column.Type with { Domain = null, Typmod = OpenInput.HasInputModifier(column.Type) ? column.Type.Typmod : null }, [], [], meter, catalog);
            return column with { Default = null, DefaultExpression = text ?? throw new InvalidOperationException("missing persisted default text") };
        }
        if (expression.Op == "text" && (column.Type.Type.IsNumeric() || column.Type.Type == SqlType.Boolean)) throw Errors.Type("cross-family literal DEFAULT");
        if (expression.Op is "null" or "integer" or "decimal" or "text" or "boolean")
        {
            var constant = Assign(expression, column.Type with { Domain = null }, [], [], meter, catalog);
            // enum.md §4: an enum column keeps no constant default, only its expression text.
            return column.Type.Domain is null && column.Type.Type.Kind != SqlKind.Enum ? column with { Default = constant, DefaultExpression = null }
                : column with { Default = null, DefaultExpression = text ?? throw new InvalidOperationException("missing persisted default text") };
        }
        var resolved = Resolve.Expr(expression, column.Type.Type); Assignable(resolved.Type, column.Type.Type);
        return column with { Default = null, DefaultExpression = text ?? throw new InvalidOperationException("missing persisted default text") };
    }
    internal static void Assignable(SqlType source, SqlType target)
    {
        // host-types.md §5.2: an assignment-or-implicit registered cast stores into a host column.
        if (source == target || source == SqlType.Unknown) return;
        if (HostRegistry.Find(source, target, HostCastContext.Assignment) is not null) return;
        if (source.Kind == SqlKind.Array && target.Kind == SqlKind.Array)
        {
            Assignable(source.Element!, target.Element!);
            return;
        }
        if (source != target && source != SqlType.Unknown && (source.IsHost || target.IsHost))
        {
            throw Errors.Type($"cannot assign {source.Name()} to {target.Name()}");
        }
        if (source != target && source.Kind == SqlKind.Composite && target.Kind == SqlKind.Composite)
            throw new SqlException(SqlStates.CannotCoerce, "record value cannot be assigned to this composite type");
        if (source != target && source != SqlType.Unknown && !(source.IsNumeric() && target.IsFloat()) &&
            !(source == SqlType.Jsonb && target == SqlType.Json) &&
            !(source.Kind is SqlKind.Text or SqlKind.Bpchar && target.Kind is SqlKind.Text or SqlKind.Bpchar) &&
            !(source.Kind == SqlKind.Array && target.Kind == SqlKind.Array && source.Element!.Kind is SqlKind.Text or SqlKind.Bpchar && target.Element!.Kind is SqlKind.Text or SqlKind.Bpchar) &&
            !(source.IsInteger() && (target.IsInteger() || target == SqlType.Decimal)))
            throw Errors.Type($"cannot assign {source.Name()} to {target.Name()}");
    }
    internal static Expression StoredExpression(string text)
    {
        try { return Parser.ParseExpression(text); }
        catch (SqlException) { throw new SqlException(SqlStates.UnparsableStoredDefinition, "stored expression cannot be parsed"); }
    }
    // domain.md §4.3: a column's own DEFAULT wins; one with none takes its Direct domain's default.
    private static SqlValue DefaultValue(CatalogColumn column, Meter meter, Catalog catalog)
    {
        if (column.DefaultExpression is { } text) return Assign(StoredExpression(text), column.Type, [], [], meter, catalog);
        if (column.Type.Domain is { Element: false } use && column.Default is null && catalog.FindDomain(use.Name)?.Default is { } inherited)
            return Assign(StoredExpression(inherited), column.Type, [], [], meter, catalog);
        var value = column.Default ?? SqlValue.Null(column.Type.Type);
        if (column.Type.Length is not null)
        {
            Resolve.CheckVarchar(value, column.Type);
            value = Resolve.ApplyModifier(value, column.Type, explicitCast: false);
        }
        return DomainPlan.Apply(column.Type, value, meter, catalog);
    }

    private static StatementResult CreateType(PendingDatabase pending, CreateTypeSyntax create)
    {
        if (create.Name.StartsWith("jed_", StringComparison.Ordinal)) throw new SqlException(SqlStates.ReservedName, "reserved type name");
        if (pending.Catalog.HasTypeName(create.Name) || pending.Catalog.FindHostType(create.Name) is not null) throw new SqlException(SqlStates.DuplicateObject, "type already exists");
        var names = new HashSet<string>(StringComparer.Ordinal); var fields = new List<CatalogField>();
        foreach (var field in create.Fields)
        {
            if (!names.Add(field.Name)) throw new SqlException(SqlStates.DuplicateColumn, "duplicate composite field");
            var spec = pending.Catalog.ParseType(field.Type);
            fields.Add(new(field.Name, spec, field.NotNull, spec.IntervalFields));
        }
        pending.Catalog = (pending.Catalog with { Types = (pending.Catalog.Types ?? []).Append(new(create.Name, fields.ToArray())).ToArray() }).BindTypes();
        pending.Changed = true; return new([], []);
    }
    private static StatementResult CreateEnum(PendingDatabase pending, CreateEnumSyntax create)
    {
        if (create.Name.StartsWith("jed_", StringComparison.Ordinal)) throw new SqlException(SqlStates.ReservedName, "reserved type name");
        if (pending.Catalog.HasTypeName(create.Name) || pending.Catalog.FindHostType(create.Name) is not null) throw new SqlException(SqlStates.DuplicateObject, "type already exists");
        var labels = new List<EnumLabel>(); var seen = new HashSet<string>(StringComparer.Ordinal); byte[]? prior = null;
        foreach (var label in create.Labels)
        {
            EnumDefinition.CheckLabel(label);
            if (!seen.Add(label)) throw new SqlException(SqlStates.DuplicateObject, $"enum label \"{label}\" already exists");
            prior = EnumDefinition.Between(prior, null); labels.Add(new(label, prior));
        }
        pending.Catalog = (pending.Catalog with { Enums = (pending.Catalog.Enums ?? []).Append(new EnumDefinition(create.Name, labels.ToArray())).ToArray() }).BindTypes();
        pending.Changed = true; return new([], []);
    }
    private static StatementResult AlterEnum(PendingDatabase pending, AlterEnumSyntax alter)
    {
        var definition = (pending.Catalog.Enums ?? []).FirstOrDefault(item => item.Name == alter.Name);
        if (definition is null)
        {
            if (pending.Catalog.FindHostType(alter.Name) is not null) throw new SqlException(SqlStates.WrongObjectType, $"\"{alter.Name}\" is not an enum");
            if ((pending.Catalog.Types ?? []).Any(type => type.Name == alter.Name)) throw new SqlException(SqlStates.WrongObjectType, $"\"{alter.Name}\" is not an enum");
            throw new SqlException(SqlStates.UndefinedObject, $"type \"{alter.Name}\" does not exist");
        }
        EnumDefinition.CheckLabel(alter.Label);
        if (definition.Find(alter.Label) is not null)
        {
            if (alter.IfNotExists) return new([], []);
            throw new SqlException(SqlStates.DuplicateObject, $"enum label \"{alter.Label}\" already exists");
        }
        var labels = definition.Labels.ToList(); int at;
        if (alter.Neighbor is null) at = labels.Count;
        else
        {
            var neighbor = labels.FindIndex(label => label.Label == alter.Neighbor);
            if (neighbor < 0) throw new SqlException(SqlStates.InvalidParameterValue, $"\"{alter.Neighbor}\" is not an existing enum label");
            at = alter.Before ? neighbor : neighbor + 1;
        }
        var key = EnumDefinition.Between(at > 0 ? labels[at - 1].Key : null, at < labels.Count ? labels[at].Key : null);
        if (key.Length > 255) throw new SqlException(SqlStates.ProgramLimitExceeded, $"enum \"{definition.Name}\" has no room for a new label here");
        labels.Insert(at, new(alter.Label, key));
        pending.Catalog = (pending.Catalog with { Enums = (pending.Catalog.Enums ?? []).Select(item => item.Name == definition.Name ? new EnumDefinition(definition.Name, labels.ToArray()) : item).ToArray() }).BindTypes();
        pending.Changed = true; return new([], []);
    }
    private static bool ReferencesType(SqlType type, string name) => type.Kind is SqlKind.Composite or SqlKind.Enum && type.Identity == name || type.Element is { } element && ReferencesType(element, name);
    private static StatementResult DropTypes(PendingDatabase pending, DropTypeSyntax drop)
    {
        var names = new[] { drop.Name }.Concat(drop.More ?? []).ToArray();
        var dropping = names.Where(pending.Catalog.HasTypeName).ToHashSet(StringComparer.Ordinal);
        StatementResult result = new([], []);
        foreach (var name in names) result = DropType(pending, drop with { Name = name, More = null }, dropping);
        return result;
    }
    private static bool UsesDomain(TypeSpec spec, string name) => spec.Domain?.Name == name;
    private static StatementResult DropType(PendingDatabase pending, DropTypeSyntax drop, HashSet<string> dropping)
    {
        // host-types.md §4: a host type belongs to the environment; DROP TYPE cannot remove it.
        if (pending.Catalog.FindHostType(drop.Name) is not null && !pending.Catalog.HasTypeName(drop.Name))
            throw drop.Domain ? new SqlException(SqlStates.WrongObjectType, $"\"{drop.Name}\" is not a domain")
                : new SqlException(SqlStates.DependentObjectsStillExist, $"cannot drop type {drop.Name} because the environment registers it");
        if (!pending.Catalog.HasTypeName(drop.Name))
        {
            if (drop.IfExists) return new([], []);
            throw new SqlException(SqlStates.UndefinedObject, $"type \"{drop.Name}\" does not exist");
        }
        var isDomain = (pending.Catalog.Domains ?? []).Any(item => item.Name == drop.Name);
        if (drop.Domain && !isDomain) throw new SqlException(SqlStates.WrongObjectType, $"\"{drop.Name}\" is not a domain");
        bool Column(CatalogColumn column) => ReferencesType(column.Type.Type, drop.Name) || UsesDomain(column.Type, drop.Name);
        if ((pending.Catalog.Types ?? []).Any(type => !dropping.Contains(type.Name) && type.Fields.Any(field => ReferencesType(field.Type.Type, drop.Name) || UsesDomain(field.Type, drop.Name))) ||
            (pending.Catalog.Domains ?? []).Any(domain => !dropping.Contains(domain.Name) && domain.Name != drop.Name && (ReferencesType(domain.Base.Type, drop.Name) || UsesDomain(domain.Base, drop.Name))) ||
            pending.Catalog.Tables.Any(table => table.Columns.Any(Column)) ||
            pending.Catalog.Scope is { } scope && scope.Get("temp").Catalog.Tables.Any(table => table.Columns.Any(Column)))
        {
            if (drop.Cascade) throw Errors.Unsupported("DROP TYPE CASCADE with stored dependents");
            throw new SqlException(SqlStates.DependentObjectsStillExist, "type has dependents");
        }
        if (StoredExpressionNamesType(pending.Catalog with { Domains = (pending.Catalog.Domains ?? []).Where(domain => !dropping.Contains(domain.Name)).ToArray() }, drop.Name) ||
            pending.Catalog.Scope is { } temp && StoredExpressionNamesType(temp.Get("temp").Catalog, drop.Name))
        {
            if (drop.Cascade) throw Errors.Unsupported("DROP TYPE CASCADE with stored expression dependents");
            throw new SqlException(SqlStates.DependentObjectsStillExist, "type has dependents");
        }
        DropDependentViews(pending, drop.Name, 3, drop.Cascade);
        pending.Catalog = pending.Catalog with
        {
            Types = (pending.Catalog.Types ?? []).Where(type => type.Name != drop.Name).ToArray(),
            Enums = (pending.Catalog.Enums ?? []).Where(item => item.Name != drop.Name).ToArray(),
            Domains = pending.Catalog.Domains is null ? null : pending.Catalog.Domains.Where(item => item.Name != drop.Name).ToArray()
        };
        pending.Changed = true; return new([], []);
    }

    private static StatementResult CreateTable(PendingDatabase pending, CreateTableSyntax create, Meter meter)
    {
        if (create.Name.StartsWith("jed_", StringComparison.Ordinal)) throw new SqlException(SqlStates.ReservedName, "reserved table name");
        if (RelationExists(pending.Catalog, create.Name))
        {
            if (create.IfNotExists) return new([], []);
            throw new SqlException(SqlStates.DuplicateTable, "relation already exists");
        }
        if (create.OnCommit >= 128) throw new SqlException(SqlStates.InvalidTableDefinition, "ON COMMIT requires a temporary table");
        var names = new HashSet<string>(StringComparer.Ordinal); var columns = new List<CatalogColumn>();
        foreach (var column in create.Columns)
        {
            if (!names.Add(column.Name)) throw new SqlException(SqlStates.DuplicateColumn, "duplicate column");
            columns.Add(CreateColumn(pending, create.Name, columns.Count, column, meter, (create.Constraints ?? []).Where(constraint => constraint.Kind == "unique" && constraint.Name is not null).Select(constraint => constraint.Name!)));
        }
        var definitions = create.Constraints ?? [];
        if (create.PrimaryKey.Length != 0) definitions = [new("primary", null, create.PrimaryKey), .. definitions];
        var table = new CatalogTable(create.Name, columns.ToArray(), []);
        for (var i = 0; i < create.Columns.Length; i++)
            if (create.Columns[i].Generated is { } generation)
                table.Columns[i] = table.Columns[i] with { GeneratedDependencies = ValidateGeneration(pending.Catalog, table, i, generation, meter) };
        table = AddDefinitions(pending.Catalog, table, definitions, meter);
        Put(pending, table); return new([], []);
    }

    private static CatalogTable AddDefinitions(Catalog catalog, CatalogTable table, ConstraintSyntax[] definitions, Meter meter)
    {
        // Earlier actions in one ALTER frame may have released relation names.
        // Resolve new definitions against that frame's current table metadata.
        catalog = catalog with { Tables = catalog.Tables.Where(item => item.Name != table.Name).Append(table).ToArray() };
        var primaries = definitions.Where(c => c.Kind == "primary").ToArray();
        if (primaries.Length > 1 || primaries.Length != 0 && table.PrimaryKey.Length != 0)
            throw new SqlException(SqlStates.InvalidTableDefinition, "multiple primary keys");
        if (primaries.Length != 0)
        {
            var primary = primaries[0].Columns.Select(c => ColumnIndex(table, c)).ToArray();
            if (primary.Distinct().Count() != primary.Length) throw new SqlException(SqlStates.DuplicateColumn, "duplicate primary-key column");
            RejectVirtual(table, primary, "primary keys");
            foreach (var ordinal in primary) Keyable(table.Columns[ordinal].Type.Type);
            var columns = table.Columns.ToArray(); foreach (var ordinal in primary) columns[ordinal] = columns[ordinal] with { NotNull = true };
            table = table with { PrimaryKey = primary, Columns = columns };
        }
        var folded = new List<ConstraintSyntax>();
        foreach (var definition in definitions)
        {
            if (definition.Kind != "unique") { folded.Add(definition); continue; }
            var members = definition.Columns.Select(c => ColumnIndex(table, c)).ToArray();
            if (members.Distinct().Count() != members.Length) throw new SqlException(SqlStates.DuplicateColumn, "duplicate unique column");
            RejectVirtual(table, members, "unique constraints");
            foreach (var member in members) Keyable(table.Columns[member].Type.Type);
            if (members.SequenceEqual(table.PrimaryKey)) continue;
            var prior = folded.FindIndex(item => item.Kind == "unique" && item.Columns.SequenceEqual(definition.Columns));
            if (prior < 0) folded.Add(definition);
            else if (folded[prior].Name is null && definition.Name is not null) folded[prior] = folded[prior] with { Name = definition.Name };
        }
        definitions = folded.ToArray();
        foreach (var definition in definitions.Where(d => d.Kind == "check"))
        {
            ValidateStoredExpression(definition.Expression!);
            var resolved = Resolve.Expr(Resolve.Bind(Resolve.BindTypes(definition.Expression!, catalog, meter.Temporal), Columns(table)));
            if (!resolved.Type.IsBooleanContext()) throw Errors.Type("CHECK must be boolean");
        }
        var checks = (table.Checks ?? []).ToList(); var indexes = (table.Indexes ?? []).ToList(); var foreignKeys = (table.ForeignKeys ?? []).ToList(); var exclusions = (table.Exclusions ?? []).ToList();
        var names = ConstraintNames(table).ToHashSet(StringComparer.Ordinal);
        var globalNames = catalog.Tables.SelectMany(ConstraintNames).ToHashSet(StringComparer.Ordinal); globalNames.UnionWith(names);
        foreach (var definition in definitions.Where(d => d.Kind != "primary"))
        {
            if (definition.Exclusion is { } excluded)
            {
                if (excluded.Method == "gin") throw Errors.Unsupported("GIN does not support exclusion constraints");
                if (excluded.Method is not ("btree" or "gist")) throw new SqlException(SqlStates.UndefinedObject, "unknown exclusion access method");
                if (excluded.Elements.Any(element => element.Op != "name" || element.Text.Contains('.'))) throw Errors.Unsupported("exclusion elements must be bare columns");
            }
            var ordinals = definition.Kind == "check" ? [] : definition.Columns.Select(c => ColumnIndex(table, c)).ToArray();
            string label; string part;
            if (definition.Kind == "check")
            {
                var used = ExpressionNodes(definition.Expression!).Where(e => e.Op == "name").Select(e => e.Text.Split('.')[^1]).Distinct(StringComparer.Ordinal).ToArray();
                part = used.Length == 1 ? used[0] : ""; label = "check";
            }
            else { part = string.Join('_', definition.Columns); label = definition.Kind == "unique" ? "key" : definition.Kind == "exclude" ? "excl" : "fkey"; }
            var name = definition.Name ?? GeneratedName(table.Name, part, label, candidate => globalNames.Contains(candidate) || definition.Kind is "unique" or "exclude" && (RelationExists(catalog, candidate) || indexes.Any(i => i.Name == candidate)));
            if (definition.Kind is "unique" or "exclude" && definition.Name?.StartsWith("jed_", StringComparison.Ordinal) == true)
                throw new SqlException(SqlStates.ReservedName, "reserved backing index name");
            if (definition.Kind is "unique" or "exclude" && (name == table.Name || RelationExists(catalog, name) || indexes.Any(index => index.Name == name)))
                throw new SqlException(SqlStates.DuplicateTable, "relation already exists");
            if (!names.Add(name)) throw new SqlException(SqlStates.DuplicateObject, "duplicate constraint name");
            globalNames.Add(name);
            switch (definition.Kind)
            {
                case "check":
                    var checkExpression = Resolve.Expr(Resolve.Bind(Resolve.BindTypes(definition.Expression!, catalog, meter.Temporal), Columns(table)));
                    checks.Add(new(name, definition.Text!, HostDependencies.Collect([checkExpression], immutable: false))); break;
                case "unique":
                    if (ordinals.Distinct().Count() != ordinals.Length) throw new SqlException(SqlStates.DuplicateColumn, "duplicate unique column");
                    foreach (var ordinal in ordinals) Keyable(table.Columns[ordinal].Type.Type);
                    if (RelationExists(catalog, name) || indexes.Any(index => index.Name == name)) throw new SqlException(SqlStates.DuplicateTable, "relation already exists");
                    indexes.Add(new(name, ordinals.Select(ordinal => new CatalogIndexKey(ordinal)).ToArray(), Unique: true, IsConstraint: true)); break;
                case "exclude":
                {
                    var exclusion = definition.Exclusion!; var dependencies = new List<Resolved>();
                    RejectVirtual(table, ordinals, "unique constraints", exclusion.Predicate);
                    if (exclusion.Method == "gist" && ordinals.Distinct().Count() != ordinals.Length) throw new SqlException(SqlStates.DuplicateColumn, "duplicate GiST exclusion column");
                    var keys = ordinals.Select(column => new CatalogIndexKey(column)).ToArray();
                    var symbols = new string?[ordinals.Length];
                    var operators = new byte[ordinals.Length];
                    for (var i = 0; i < ordinals.Length; i++)
                    {
                        var type = table.Columns[ordinals[i]].Type.Type; var op = exclusion.Operators[i];
                        if (exclusion.Method == "btree")
                        {
                            Keyable(type);
                            if (op != "=") throw new SqlException(SqlStates.WrongObjectType, "operator is not supported by btree exclusion");
                        }
                        else
                        {
                            var selected = CatalogOpclass.Resolve(type, exclusion.Opclasses[i]);
                            if (selected is not null)
                            {
                                keys[i] = keys[i] with { Opclass = selected };
                                symbols[i] = op;
                                operators[i] = 2;
                                continue;
                            }
                            if (exclusion.Opclasses[i] is not null)
                                throw new SqlException(SqlStates.UndefinedObject, "GiST operator class does not exist");
                            if (op is not ("=" or "&&")) throw Errors.Unsupported("GiST exclusion operator");
                            if (op == "&&" && type.Kind != SqlKind.Range) throw new SqlException(SqlStates.UndefinedObject, "no overlap operator class for exclusion column");
                            if (op == "=" && type.Kind == SqlKind.Range) throw new SqlException(SqlStates.UndefinedObject, "no scalar equality operator class for exclusion range");
                            GistBounds.ValidateType(type);
                        }
                        operators[i] = op == "&&" ? (byte)0 : (byte)1;
                    }
                    if (exclusion.Predicate is { } predicate)
                    {
                        ValidateStoredExpression(predicate, immutable: true);
                        var resolved = Resolve.Expr(Resolve.Bind(Resolve.BindTypes(predicate, catalog, meter.Temporal), Columns(table)));
                        if (!resolved.Type.IsBooleanContext()) throw Errors.Type("exclusion predicate must be boolean");
                        ValidateIndexDependencies(resolved); dependencies.Add(resolved);
                    }
                    var constraint = new CatalogExclusion(name, name, ordinals, operators, symbols);
                    dependencies.AddRange(ExclusionDependencies(table, keys, constraint));
                    var backing = PinIndexDependencies(new(name, keys, Kind: exclusion.Method == "gist" ? (byte)2 : (byte)0, Predicate: exclusion.PredicateText), dependencies, meter);
                    if (backing.Kind != 0 && backing.TimezoneDependencies is not null) throw Errors.Unsupported("named time-zone dependencies on GiST predicates");
                    indexes.Add(backing);
                    exclusions.Add(constraint); break;
                }
                case "foreign":
                    if (definition.Parent != table.Name && (!catalog.Tables.Any(item => item.Name == definition.Parent) && RelationExists(catalog, definition.Parent!) || (catalog.Views ?? []).Any(view => view.Name == definition.Parent && view.Materialized)))
                        throw new SqlException(SqlStates.WrongObjectType, "foreign key parent is not a table");
                    var parent = definition.Parent == table.Name ? table : Table(catalog, definition.Parent!);
                    var referenced = definition.ParentColumns is null ? parent.PrimaryKey : definition.ParentColumns.Select(c => ColumnIndex(parent, c)).ToArray();
                    if (definition.ParentColumns is null && referenced.Length == 0) throw new SqlException(SqlStates.UndefinedObject, "referenced table has no primary key");
                    if (ordinals.Distinct().Count() != ordinals.Length || referenced.Distinct().Count() != referenced.Length) throw new SqlException(SqlStates.DuplicateColumn, "duplicate foreign key column");
                    if (referenced.Length == 0 || referenced.Length != ordinals.Length) throw new SqlException(SqlStates.InvalidForeignKey, "foreign key column count mismatch");
                    for (var i = 0; i < ordinals.Length; i++)
                        if (!ForeignKeyTypes(table.Columns[ordinals[i]].Type.Type, parent.Columns[referenced[i]].Type.Type)) throw Errors.Type("foreign key types must agree");
                    if (!SameColumns(referenced, parent.PrimaryKey) && !(parent.Indexes ?? []).Concat(parent.Name == table.Name ? indexes : []).Any(index => index.Unique && index.Predicate is null && index.Keys.All(k => k.Expression is null) && SameColumns(index.Keys.Select(k => k.Column), referenced)))
                        throw new SqlException(SqlStates.InvalidForeignKey, "foreign key target is not unique");
                    ValidateGeneratedForeignKey(table, ordinals, definition.OnDelete, definition.OnUpdate);
                    RejectVirtual(table, ordinals, "foreign key constraints");
                    foreignKeys.Add(new(name, ordinals, parent.Name, referenced, definition.OnDelete, definition.OnUpdate, definition.MatchFull)); break;
                default: throw Errors.Unsupported("constraint kind");
            }
        }
        return table with { Checks = checks.OrderBy(c => c.Name, Utf8NameComparer.Instance).ToArray(),
            Indexes = indexes.OrderBy(c => c.Name, Utf8NameComparer.Instance).ToArray(), ForeignKeys = foreignKeys.OrderBy(c => c.Name, Utf8NameComparer.Instance).ToArray(), Exclusions = exclusions.OrderBy(c => c.Name, Utf8NameComparer.Instance).ToArray() };
    }

    private static ValueTask<StatementResult> AlterTable(Database database, PendingDatabase pending, AlterTableSyntax alter, Meter meter, CancellationToken token) =>
        AlterFrame(database, pending, [alter], meter, token);
}
