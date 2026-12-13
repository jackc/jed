namespace Jed;

// domain.md §3: the check plan a domain use runs on an assigned value. Direct(d)
// runs the innermost base's structure plan, the chain's NOT NULL, then each
// level's checks innermost first (by name within a level); Element runs Direct
// on each array element; a composite runs its domain-typed fields' plans.
internal sealed class DomainPlan
{
    private const int MaxNesting = 32;
    [ThreadStatic] private static int nesting;

    private string? name;
    private CollationDerivation? declared;
    internal CollationDerivation? DeclaredCollation => declared ?? element?.DeclaredCollation;
    private bool notNull;
    private DomainPlan? structure;
    private (string Name, Resolved? Check)[] checks = [];
    private DomainPlan? element;
    private (int Index, DomainPlan Plan)[]? fields;

    internal static DomainPlan? For(TypeSpec spec, Catalog catalog, TemporalContext? context) =>
        catalog.AnyDomains ? For(spec.Type, spec.Domain, catalog, context, 0) : null;

    private static DomainPlan? For(SqlType type, DomainUse? use, Catalog catalog, TemporalContext? context, int walk)
    {
        if (walk > 256) throw new SqlException(SqlStates.ProgramLimitExceeded, "domain plan nesting");
        if (use is { Element: true })
        {
            if (type.Kind != SqlKind.Array) return null;
            var inner = For(type.Element!, use with { Element = false }, catalog, context, walk + 1);
            return inner is null ? null : new DomainPlan { element = inner };
        }
        if (use is { } direct)
        {
            var levels = new List<CatalogDomain>();
            var domain = catalog.FindDomain(direct.Name) ?? throw new SqlException(SqlStates.UndefinedObject, $"type \"{direct.Name}\" does not exist");
            while (true)
            {
                levels.Add(domain);
                if (levels.Count > 256) throw StorageFormat.Corrupt("domain base cycle");
                if (domain.Base.Domain is { Element: false } next) domain = catalog.FindDomain(next.Name) ?? throw StorageFormat.Corrupt("missing domain");
                else break;
            }
            var innermost = levels[^1];
            var plan = new DomainPlan
            {
                name = direct.Name,
                declared = levels[0].Collation is { } collation ? new(collation,
                    Table: collation == "C" ? null : context?.Unicode?.Resolve(collation)) : null,
                notNull = levels.Any(level => level.NotNullName is not null),
                structure = For(type, innermost.Base.Domain, catalog, context, walk + 1)
            };
            var compiled = new List<(string, Resolved?)>();
            for (var i = levels.Count - 1; i >= 0; i--)
                foreach (var check in levels[i].Checks.OrderBy(check => check.Name, Utf8NameComparer.Instance))
                {
                    HostDependencies.Verify(check.HostDependencies, context?.Environment ?? catalog.BoundEnvironment, catalog);
                    var expression = Compile(check.Expression, type, HostDependencies.Restrict(catalog, check.HostDependencies), context);
                    if (expression is not null) HostDependencies.VerifyResolved(check.HostDependencies, expression);
                    compiled.Add((check.Name, expression));
                }
            plan.checks = compiled.ToArray();
            return plan;
        }
        if (type.Kind == SqlKind.Composite)
        {
            var list = new List<(int, DomainPlan)>();
            for (var i = 0; i < type.Fields.Count; i++)
                if (For(type.Fields[i].Type, type.Fields[i].Domain, catalog, context, walk + 1) is { } fieldPlan) list.Add((i, fieldPlan));
            return list.Count == 0 ? null : new DomainPlan { fields = list.ToArray() };
        }
        if (type.Kind == SqlKind.Array && type.Element!.Kind == SqlKind.Composite)
        {
            var inner = For(type.Element, null, catalog, context, walk + 1);
            return inner is null ? null : new DomainPlan { element = inner };
        }
        return null;
    }

    // A check bound to VALUE as the only column. Compiling a check that casts to a
    // domain compiles that domain's plan inside it: bounded at 32 (54001).
    internal static Resolved? Compile(string text, SqlType type, Catalog catalog, TemporalContext? context)
    {
        Expression expression;
        try { expression = Parser.ParseExpression(text); }
        catch (SqlException) { return null; }
        nesting++;
        try
        {
            if (nesting > MaxNesting) throw new SqlException(SqlStates.StatementTooComplex, "domain check plans nest more than 32 levels deep");
            return Resolve.Expr(Resolve.Bind(Resolve.BindTypes(expression, catalog, context), [ValueColumn(type)]));
        }
        finally { nesting--; }
    }
    internal static BoundColumn ValueColumn(SqlType type) => new("value", type, Collation: CollationRules.Collatable(type) ? new(Name: "C") : null);

    internal static SqlValue Coerce(Resolved expression, SqlValue value, Meter meter)
    {
        if (expression.Text == "labeled") meter.Charge(Costs.OperatorEval);
        expression.Target!.Plan!.Apply(value, meter);
        return value;
    }

    internal static SqlValue Apply(TypeSpec spec, SqlValue value, Meter meter, Catalog catalog)
    {
        For(spec, catalog, meter.Temporal)?.Apply(value, meter);
        return value;
    }

    internal void Apply(SqlValue value, Meter meter)
    {
        if (fields is { } list)
        {
            if (value.IsNull) return;
            var composite = value.AsComposite();
            foreach (var (index, plan) in list) plan.Apply(composite.Fields[index], meter);
            return;
        }
        if (name is null)
        {
            if (value.IsNull || element is null) return;
            foreach (var item in value.AsArray().Values) element.Apply(item, meter);
            return;
        }
        structure?.Apply(value, meter);
        if (notNull && value.IsNull) throw new SqlException(SqlStates.NotNullViolation, $"domain {name} does not allow null values");
        foreach (var (checkName, check) in checks)
        {
            if (check is null) throw new SqlException(SqlStates.UnparsableStoredDefinition, "stored domain check cannot be parsed");
            var result = Evaluate.Expr(check, meter, row: [value]);
            if (!result.IsNull && !result.AsBoolean()) throw new SqlException(SqlStates.CheckViolation, $"value for domain {name} violates check constraint \"{checkName}\"");
        }
    }
}
