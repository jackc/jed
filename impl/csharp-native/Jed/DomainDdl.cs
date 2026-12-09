namespace Jed;

// domain.md §1, §5, §6: CREATE DOMAIN, ALTER DOMAIN, and DROP DOMAIN's checks.
internal static partial class StatementExecution
{
    private static StatementResult CreateDomain(PendingDatabase pending, CreateDomainSyntax create, Meter meter)
    {
        if (create.Name.StartsWith("jed_", StringComparison.Ordinal)) throw new SqlException(SqlStates.ReservedName, "reserved type name");
        if (pending.Catalog.HasTypeName(create.Name) || pending.Catalog.FindHostType(create.Name) is not null) throw new SqlException(SqlStates.DuplicateObject, $"type \"{create.Name}\" already exists");
        var catalog = pending.Catalog;
        var baseSpec = catalog.ParseType(create.Base);
        var baseDomain = baseSpec.Domain is { Element: false } use ? catalog.FindDomain(use.Name) : null;
        string? collation = null;
        if (create.Collation is { } explicitName)
        {
            if (!CollationRules.Collatable(baseSpec.Type)) throw Errors.Type($"collations are not supported by type {baseSpec.Type.Name()}");
            _ = ReferenceCollation(pending, explicitName, meter.Unicode);
            collation = explicitName;
        }
        else collation = baseDomain?.Collation;
        string? defaultText = baseDomain?.Default;
        if (create.Default is { } value)
        {
            ValidateDomainDefault(catalog, baseSpec, value, create.DefaultText, meter);
            defaultText = create.DefaultText;
        }
        string? notNull = null; var checks = new List<CatalogDomainCheck>();
        bool Taken(string name) => name == notNull || checks.Any(check => check.Name == name);
        foreach (var constraint in create.Constraints)
        {
            if (constraint.NotNull)
            {
                var name = constraint.Name ?? create.Name + "_not_null";
                if (Taken(name)) throw new SqlException(SqlStates.DuplicateObject, $"constraint \"{name}\" for domain \"{create.Name}\" already exists");
                notNull = name; continue;
            }
            ValidateDomainCheck(catalog, baseSpec.Type, constraint.Check!, meter);
            var checkName = constraint.Name ?? GeneratedName(create.Name, "", "check", Taken);
            if (Taken(checkName)) throw new SqlException(SqlStates.DuplicateObject, $"constraint \"{checkName}\" for domain \"{create.Name}\" already exists");
            checks.Add(new(checkName, constraint.CheckText!, false));
        }
        var domain = new CatalogDomain(create.Name, baseSpec, notNull, defaultText, collation, checks.OrderBy(check => check.Name, Utf8NameComparer.Instance).ToArray());
        pending.Catalog = (catalog with { Domains = (catalog.Domains ?? []).Append(domain).ToArray() }).BindTypes();
        pending.Changed = true; return new([], []);
    }
    private static void ValidateDomainDefault(Catalog catalog, TypeSpec baseSpec, Expression value, string? text, Meter meter)
    {
        _ = WithDefault(new CatalogColumn("value", baseSpec with { Domain = null, Plan = null }), value, text ?? "", meter, catalog);
        if (value.Op is not ("null" or "integer" or "decimal" or "text" or "boolean") && HostCasts.ContainsHostCall(Resolve.Expr(Resolve.BindTypes(value, catalog, meter.Temporal), baseSpec.Type)))
            throw Errors.Unsupported("host function in a domain default");
    }
    private static void ValidateDomainCheck(Catalog catalog, SqlType type, Expression check, Meter meter)
    {
        ValidateStoredExpression(check);
        var resolved = Resolve.Expr(Resolve.Bind(Resolve.BindTypes(check, catalog, meter.Temporal), [DomainPlan.ValueColumn(type)]));
        if (resolved.Type != SqlType.Boolean && resolved.Type != SqlType.Unknown) throw Errors.Type("argument of CHECK must be type boolean");
        // domain.md §7: a domain check may call no host function.
        if (HostCasts.ContainsHostCall(resolved)) throw Errors.Unsupported("host function in a domain check");
    }
    private static CatalogDomain AlterTargetDomain(Catalog catalog, string name)
    {
        if ((catalog.Domains ?? []).FirstOrDefault(item => item.Name == name) is { } domain) return domain;
        if (catalog.HasTypeName(name)) throw new SqlException(SqlStates.WrongObjectType, $"{name} is not a domain");
        throw new SqlException(SqlStates.UndefinedObject, $"type \"{name}\" does not exist");
    }
    // A domain is in a use's chain when the use names it or a domain whose base reaches it.
    private static bool ChainReaches(Catalog catalog, string? use, string domain)
    {
        for (var depth = 0; use is not null && depth < 256; depth++)
        {
            if (use == domain) return true;
            use = catalog.FindDomain(use)?.Base.Domain is { Element: false } next ? next.Name : null;
        }
        return false;
    }
    private static bool ContainerUses(Catalog catalog, SqlType type, DomainUse? use, string domain, int depth = 0)
    {
        if (depth > 256) return false;
        if (use is { Element: true } && ChainReaches(catalog, use.Name, domain)) return true;
        if (use is { Element: false } && catalog.FindDomain(use.Name) is { } outer && outer.Base.Domain is { Element: true } && ContainerUses(catalog, type, ChainBase(catalog, use.Name), domain, depth + 1)) return true;
        if (type.Kind == SqlKind.Composite && type.Fields.Any(field => FieldUses(catalog, field.Type, field.Domain, domain, depth + 1))) return true;
        if (type.Element is { Kind: SqlKind.Composite } element) return ContainerUses(catalog, element, null, domain, depth + 1);
        return false;
    }
    private static DomainUse? ChainBase(Catalog catalog, string name)
    {
        var domain = catalog.FindDomain(name);
        for (var depth = 0; domain is not null && depth < 256; depth++)
        {
            if (domain.Base.Domain is not { } use) return null;
            if (use.Element) return use;
            domain = catalog.FindDomain(use.Name);
        }
        return null;
    }
    private static bool FieldUses(Catalog catalog, SqlType type, DomainUse? use, string domain, int depth) =>
        use is not null && ChainReaches(catalog, use.Name, domain) || ContainerUses(catalog, type, use, domain, depth);

    private static async ValueTask ScanDomainColumns(Database database, PendingDatabase pending, CatalogDomain domain, Func<SqlValue, bool> violates, Func<string, string, SqlException> failure, Meter meter, CancellationToken token)
    {
        var catalog = pending.Catalog;
        var tables = catalog.Tables.OrderBy(table => table.Name, Utf8NameComparer.Instance).ToArray();
        foreach (var table in tables)
            foreach (var column in table.Columns)
                if (ContainerUses(catalog, column.Type.Type, column.Type.Domain, domain.Name))
                    throw Errors.Unsupported($"cannot alter type \"{domain.Name}\" because column \"{table.Name}.{column.Name}\" uses it");
        if (pending.Catalog.Scope is { } scope)
            foreach (var table in scope.Get("temp").Catalog.Tables)
                foreach (var column in table.Columns)
                    if (ContainerUses(catalog, column.Type.Type, column.Type.Domain, domain.Name))
                        throw Errors.Unsupported($"cannot alter type \"{domain.Name}\" because column \"{table.Name}.{column.Name}\" uses it");
        foreach (var table in tables)
        {
            var ordinals = Enumerable.Range(0, table.Columns.Length).Where(i => table.Columns[i].Type.Domain is { Element: false } use && ChainReaches(catalog, use.Name, domain.Name)).ToArray();
            if (ordinals.Length == 0) continue;
            var source = database.Tree(table, pending, pending.Before);
            await foreach (var record in source.ScanAsync(token).ConfigureAwait(false))
            {
                var row = table.DecodeRow(await source.MaterializeRecordAsync(record, token).ConfigureAwait(false));
                foreach (var ordinal in ordinals)
                {
                    var value = await row[ordinal].ResolveAsync(token).ConfigureAwait(false);
                    if (violates(value)) throw failure(table.Name, table.Columns[ordinal].Name);
                }
            }
        }
    }
    private static async ValueTask<StatementResult> AlterDomain(Database database, PendingDatabase pending, AlterDomainSyntax alter, Meter meter, CancellationToken token)
    {
        var catalog = pending.Catalog;
        var domain = AlterTargetDomain(catalog, alter.Name);
        bool Taken(string name) => name == domain.NotNullName || domain.Checks.Any(check => check.Name == name);
        CatalogDomain updated;
        switch (alter.Action)
        {
            case "add" when alter.Added!.NotNull:
            {
                if (domain.NotNullName is not null) return new([], []);
                var name = alter.Added.Name ?? domain.Name + "_not_null";
                if (Taken(name)) throw new SqlException(SqlStates.DuplicateObject, $"constraint \"{name}\" for domain \"{domain.Name}\" already exists");
                await ScanDomainColumns(database, pending, domain, value => value.IsNull,
                    (table, column) => new SqlException(SqlStates.NotNullViolation, $"column \"{column}\" of table \"{table}\" contains null values"), meter, token).ConfigureAwait(false);
                updated = domain with { NotNullName = name };
                break;
            }
            case "add":
            {
                var check = alter.Added!;
                var baseType = catalog.DomainSpec(domain.Name)!.Type;
                ValidateDomainCheck(catalog, baseType, check.Check!, meter);
                var name = check.Name ?? GeneratedName(domain.Name, "", "check", Taken);
                if (Taken(name)) throw new SqlException(SqlStates.DuplicateObject, $"constraint \"{name}\" for domain \"{domain.Name}\" already exists");
                if (!check.NotValid) await ScanCheck(database, pending, domain, baseType, check.CheckText!, meter, token).ConfigureAwait(false);
                updated = domain with { Checks = domain.Checks.Append(new(name, check.CheckText!, check.NotValid)).OrderBy(item => item.Name, Utf8NameComparer.Instance).ToArray() };
                break;
            }
            case "validate":
            {
                var check = domain.Checks.FirstOrDefault(item => item.Name == alter.Constraint);
                if (check is null)
                {
                    if (alter.Constraint == domain.NotNullName) throw new SqlException(SqlStates.WrongObjectType, $"constraint \"{alter.Constraint}\" of domain \"{domain.Name}\" is not a check constraint");
                    throw new SqlException(SqlStates.UndefinedObject, $"constraint \"{alter.Constraint}\" of domain \"{domain.Name}\" does not exist");
                }
                if (!check.NotValid) return new([], []);
                await ScanCheck(database, pending, domain, catalog.DomainSpec(domain.Name)!.Type, check.Expression, meter, token).ConfigureAwait(false);
                updated = domain with { Checks = domain.Checks.Select(item => item.Name == check.Name ? item with { NotValid = false } : item).ToArray() };
                break;
            }
            case "drop_constraint":
                if (alter.Constraint == domain.NotNullName) updated = domain with { NotNullName = null };
                else if (domain.Checks.Any(item => item.Name == alter.Constraint)) updated = domain with { Checks = domain.Checks.Where(item => item.Name != alter.Constraint).ToArray() };
                else if (alter.IfExists) return new([], []);
                else throw new SqlException(SqlStates.UndefinedObject, $"constraint \"{alter.Constraint}\" of domain \"{domain.Name}\" does not exist");
                break;
            case "rename_constraint":
                if (!Taken(alter.Constraint!)) throw new SqlException(SqlStates.UndefinedObject, $"constraint \"{alter.Constraint}\" for domain \"{domain.Name}\" does not exist");
                if (Taken(alter.NewName!)) throw new SqlException(SqlStates.DuplicateObject, $"constraint \"{alter.NewName}\" for domain \"{domain.Name}\" already exists");
                updated = alter.Constraint == domain.NotNullName ? domain with { NotNullName = alter.NewName } :
                    domain with { Checks = domain.Checks.Select(item => item.Name == alter.Constraint ? item with { Name = alter.NewName! } : item).OrderBy(item => item.Name, Utf8NameComparer.Instance).ToArray() };
                break;
            case "set_default":
                ValidateDomainDefault(catalog, catalog.DomainSpec(domain.Name)!, alter.Default!, alter.DefaultText, meter);
                updated = domain with { Default = alter.DefaultText };
                break;
            case "drop_default": updated = domain with { Default = null }; break;
            case "drop_not_null": updated = domain with { NotNullName = null }; break;
            case "rename": return RenameDomain(pending, domain, alter.NewName!);
            default: throw Errors.Unsupported("this ALTER DOMAIN form");
        }
        pending.Catalog = (catalog with { Domains = catalog.Domains!.Select(item => item.Name == domain.Name ? updated : item).ToArray() }).BindTypes();
        pending.Changed = true; return new([], []);
    }
    private static async ValueTask ScanCheck(Database database, PendingDatabase pending, CatalogDomain domain, SqlType type, string text, Meter meter, CancellationToken token)
    {
        var check = DomainPlan.Compile(text, type, pending.Catalog, meter.Temporal) ?? throw new SqlException(SqlStates.UnparsableStoredDefinition, "stored domain check cannot be parsed");
        await ScanDomainColumns(database, pending, domain, value =>
        {
            var result = Evaluate.Expr(check, meter, row: [value]);
            return !result.IsNull && !result.AsBoolean();
        }, (table, column) => new SqlException(SqlStates.CheckViolation, $"column \"{column}\" of table \"{table}\" contains values that violate the new constraint"), meter, token).ConfigureAwait(false);
    }
    private static StatementResult RenameDomain(PendingDatabase pending, CatalogDomain domain, string name)
    {
        var catalog = pending.Catalog;
        if (catalog.HasTypeName(name) || catalog.FindHostType(name) is not null) throw new SqlException(SqlStates.DuplicateObject, $"type \"{name}\" already exists");
        if (DependentViews(catalog, [domain.Name], 3, null).Count != 0 || StoredExpressionNamesType(catalog, domain.Name))
            throw Errors.Unsupported($"cannot rename type \"{domain.Name}\" while a stored expression names it");
        TypeSpec Spec(TypeSpec spec) => spec.Domain is { } use && use.Name == domain.Name ? spec with { Domain = use with { Name = name } } : spec;
        pending.Catalog = (catalog with
        {
            Domains = catalog.Domains!.Select(item => (item.Name == domain.Name ? item with { Name = name } : item) with { Base = Spec(item.Base) }).ToArray(),
            Types = (catalog.Types ?? []).Select(type => type with { Fields = type.Fields.Select(field => field with { Type = Spec(field.Type) }).ToArray() }).ToArray(),
            Tables = catalog.Tables.Select(table => table with { Columns = table.Columns.Select(column => column with { Type = Spec(column.Type) }).ToArray() }).ToArray()
        }).BindTypes();
        pending.Changed = true; return new([], []);
    }
    // composite.md §7: a stored expression names a type when it casts to it or types a literal with it.
    private static bool StoredExpressionNamesType(Catalog catalog, string type)
    {
        bool Names(string? text)
        {
            if (text is null) return false;
            Expression expression;
            try { expression = Parser.ParseExpression(text); } catch (SqlException) { return false; }
            return ExpressionNodes(expression).Any(node => node.Op == "cast" && TypeTextNames(node.Text, type));
        }
        foreach (var table in catalog.Tables)
        {
            if (table.Columns.Any(column => Names(column.DefaultExpression) || Names(column.Generated))) return true;
            if ((table.Checks ?? []).Any(check => Names(check.Expression))) return true;
            if ((table.Indexes ?? []).Any(index => Names(index.Predicate) || index.Keys.Any(key => Names(key.Expression)))) return true;
        }
        return (catalog.Domains ?? []).Any(domain => Names(domain.Default) || domain.Checks.Any(check => Names(check.Expression)));
    }
    private static bool TypeTextNames(string text, string type)
    {
        while (text.EndsWith("[]", StringComparison.Ordinal)) text = text[..^2];
        var open = text.IndexOf('(');
        return (open < 0 ? text : text[..open]) == type;
    }
}
