namespace Jed;

internal static class HostDependencies
{
    // A stored expression resolves only against the signatures and roles
    // present when it was defined. An empty list rules out later SQL overloads.
    internal static Catalog Restrict(Catalog catalog, CatalogHostDependency[]? pins)
    {
        if (catalog.Definitions.Length == 0) return catalog;
        var definitions = catalog.Definitions.Where(item => item switch
        {
            CatalogFunction function => (pins ?? []).Any(pin => Matches(function, pin)),
            CatalogOperator op => (pins ?? []).Any(pin => pin.Name == op.Function && pin.Roles.Contains(op.Symbol)),
            CatalogCast cast => (pins ?? []).Any(pin => pin.Name == cast.Function && pin.Roles.Contains("::")),
            _ => false
        }).ToArray();
        return catalog with { Definitions = definitions };
    }
    internal static IEnumerable<CatalogHostDependency> Stored(Catalog catalog) =>
        catalog.Tables.SelectMany(table => table.Columns.SelectMany(column => column.GeneratedDependencies ?? [])
            .Concat((table.Checks ?? []).SelectMany(check => check.HostDependencies ?? []))
            .Concat((table.Indexes ?? []).SelectMany(index => index.HostDependencies ?? [])))
        .Concat((catalog.Domains ?? []).SelectMany(domain => domain.Checks.SelectMany(check => check.HostDependencies ?? [])));

    internal static CatalogHostDependency[]? Collect(IEnumerable<Resolved> expressions, bool immutable)
    {
        var entries = new List<CatalogHostDependency>();
        void Visit(Resolved expression)
        {
            if (expression.HostFunction is { } function)
            {
                if (string.IsNullOrEmpty(function.ComponentId) || immutable && function.Volatility != FunctionVolatility.Immutable)
                    throw new SqlException(SqlStates.InvalidObjectDefinition, "stored host function requires a component identity and permitted volatility");
                var entry = new CatalogHostDependency(function.Name, function.Arguments.ToArray(), function.Result, function.ComponentId, function.SemanticVersion ?? 0);
                if (function.Definition is { } definition)
                    entry = entry with { SqlDefinition = true, Spellings = definition.Parameters.Select(parameter => parameter.Type).Append(definition.Result).ToArray() };
                var role = expression.HostOperator ?? (expression.HostCast ? "::" : "");
                var index = entries.FindIndex(prior => Order.Instance.Compare(prior, entry) == 0);
                if (index < 0) entries.Add(entry with { Roles = [role] });
                else if (!entries[index].Roles.Contains(role, StringComparer.Ordinal))
                    entries[index] = entry with { Roles = entries[index].Roles.Append(role).Order(Utf8NameComparer.Instance).ToArray() };
            }
            foreach (var argument in expression.Args) Visit(argument);
        }
        foreach (var expression in expressions) Visit(expression);
        return entries.Count == 0 ? null : entries.OrderBy(entry => entry, Order.Instance).ToArray();
    }
    // format.md v74: by name, then the argument types' names one by one, a list before every
    // list it is a prefix of.
    internal sealed class Order : IComparer<CatalogHostDependency>
    {
        internal static readonly Order Instance = new();
        public int Compare(CatalogHostDependency? left, CatalogHostDependency? right)
        {
            var order = Utf8NameComparer.Instance.Compare(left!.Name, right!.Name);
            for (var i = 0; order == 0 && i < Math.Min(left.Arguments.Length, right.Arguments.Length); i++)
                order = Utf8NameComparer.Instance.Compare(left.ArgumentName(i), right.ArgumentName(i));
            if (order == 0) order = left.Arguments.Length.CompareTo(right.Arguments.Length);
            return order != 0 ? order : left.SqlDefinition.CompareTo(right.SqlDefinition);
        }
    }
    internal static bool Same(IReadOnlyList<SqlType> left, IReadOnlyList<SqlType> right) =>
        left.Count == right.Count && left.Zip(right).All(pair => TypeDirectory.NameOf(pair.First) == TypeDirectory.NameOf(pair.Second));
    internal static void Verify(CatalogHostDependency[]? pins, DatabaseEnvironment? environment, Catalog catalog)
    {
        foreach (var pin in pins ?? [])
        {
            if (pin.SqlDefinition)
            {
                var found = catalog.Definitions.OfType<CatalogFunction>().FirstOrDefault(item => Matches(item, pin));
                if (found is null || found.Result != pin.Spellings![^1] || found.Kernel != pin.Component || found.Version != pin.Version)
                    throw new SqlException(SqlStates.CollationVersionMismatch, "stored SQL function is unavailable or changed: " + pin.Name);
                continue;
            }
            if (pin.Spellings is not null)
                throw new SqlException(SqlStates.CollationVersionMismatch, "stored signature is unavailable: " + pin.Name);
            var function = environment?.Functions.FirstOrDefault(function => function.Name == pin.Name && Same(function.Arguments, pin.Arguments));
            if (function is null) throw new SqlException(SqlStates.UndefinedFunction, "stored expression host function is missing: " + pin.Name);
            if (TypeDirectory.NameOf(function.Result) != TypeDirectory.NameOf(pin.Result) || function.ComponentId != pin.Component || (function.SemanticVersion ?? 0) != pin.Version)
                throw new SqlException(SqlStates.CollationVersionMismatch, "stored host function component or version changed: " + pin.Name);
        }
    }
    internal static bool Matches(CatalogFunction function, CatalogHostDependency pin) =>
        pin.SqlDefinition && pin.Name == function.Name && pin.Arguments.Length == function.Parameters.Length &&
        function.Parameters.Select(parameter => parameter.Type).SequenceEqual(pin.Spellings!.SkipLast(1));

    private static bool Matches(HostFunction function, CatalogHostDependency pin) =>
        function.Definition is { } definition ? Matches(definition, pin) && definition.Result == pin.Spellings![^1] :
        !pin.SqlDefinition && pin.Name == function.Name && Same(pin.Arguments, function.Arguments) &&
        TypeDirectory.NameOf(pin.Result) == TypeDirectory.NameOf(function.Result);

    internal static void VerifyResolved(CatalogHostDependency[]? pins, Resolved expression) => VerifyResolved(pins, [expression]);
    internal static void VerifyResolved(CatalogHostDependency[]? pins, IEnumerable<Resolved> expressions)
    {
        var seen = new List<HostFunction>();
        void Visit(Resolved node)
        {
            if (node.HostFunction is { } function)
            {
                seen.Add(function);
                if (!(pins ?? []).Any(pin => Matches(function, pin) && pin.Roles.Contains(node.HostOperator ?? (node.HostCast ? "::" : "")) &&
                    pin.Component == function.ComponentId && pin.Version == (function.SemanticVersion ?? 0)))
                    throw new SqlException(SqlStates.CollationVersionMismatch, "stored expression resolves to a different host function");
            }
            foreach (var argument in node.Args) Visit(argument);
        }
        foreach (var expression in expressions) Visit(expression);
        if ((pins ?? []).Any(pin => !seen.Any(function => Matches(function, pin))))
            throw new SqlException(SqlStates.CollationVersionMismatch, "stored host function was captured by a different overload");
    }

}

internal static partial class StatementExecution
{
    private static void WritableCheckDependencies(CatalogTable table, Catalog catalog, Meter meter)
    {
        foreach (var column in table.Columns)
        {
            if (column.Generated is null || column.Virtual) continue;
            HostDependencies.Verify(column.GeneratedDependencies, meter.Temporal.Environment, catalog);
            var expression = Resolve.Expr(Resolve.Bind(Resolve.BindTypes(StoredExpression(column.Generated), HostDependencies.Restrict(catalog, column.GeneratedDependencies), meter.Temporal), Columns(table)), column.Type.Type);
            HostDependencies.VerifyResolved(column.GeneratedDependencies, expression);
        }
        foreach (var check in table.Checks ?? [])
        {
            var expression = Resolve.Expr(Resolve.Bind(Resolve.BindTypes(StoredExpression(check.Expression), HostDependencies.Restrict(catalog, check.HostDependencies), meter.Temporal), Columns(table)));
            HostDependencies.Verify(check.HostDependencies, meter.Temporal.Environment, catalog);
            HostDependencies.VerifyResolved(check.HostDependencies, expression);
        }
    }
}
