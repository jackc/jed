namespace Jed;

internal static class HostDependencies
{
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
                var role = expression.HostOperator ?? (expression.HostCast ? "::" : "");
                var index = entries.FindIndex(prior => prior.Name == entry.Name && Same(prior.Arguments, entry.Arguments));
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
    internal static void Verify(CatalogHostDependency[]? pins, DatabaseEnvironment? environment)
    {
        foreach (var pin in pins ?? [])
        {
            if (pin.SqlDefinition || pin.Spellings is not null)
                throw new SqlException(SqlStates.CollationVersionMismatch, "stored signature is unavailable: " + pin.Name);
            var function = environment?.Functions.FirstOrDefault(function => function.Name == pin.Name && Same(function.Arguments, pin.Arguments));
            if (function is null) throw new SqlException(SqlStates.UndefinedFunction, "stored expression host function is missing: " + pin.Name);
            if (TypeDirectory.NameOf(function.Result) != TypeDirectory.NameOf(pin.Result) || function.ComponentId != pin.Component || (function.SemanticVersion ?? 0) != pin.Version)
                throw new SqlException(SqlStates.CollationVersionMismatch, "stored host function component or version changed: " + pin.Name);
        }
    }
    internal static void VerifyResolved(CatalogHostDependency[]? pins, Resolved expression) => VerifyResolved(pins, [expression]);
    internal static void VerifyResolved(CatalogHostDependency[]? pins, IEnumerable<Resolved> expressions)
    {
        var seen = new List<HostFunction>();
        void Visit(Resolved node)
        {
            if (node.HostFunction is { } function)
            {
                seen.Add(function);
                if (!(pins ?? []).Any(pin => pin.Name == function.Name && pin.Roles.Contains(node.HostOperator ?? (node.HostCast ? "::" : "")) && Same(pin.Arguments, function.Arguments) &&
                    TypeDirectory.NameOf(pin.Result) == TypeDirectory.NameOf(function.Result) && pin.Component == function.ComponentId && pin.Version == (function.SemanticVersion ?? 0)))
                    throw new SqlException(SqlStates.CollationVersionMismatch, "stored expression resolves to a different host function");
            }
            foreach (var argument in node.Args) Visit(argument);
        }
        foreach (var expression in expressions) Visit(expression);
        if ((pins ?? []).Any(pin => !seen.Any(function => function.Name == pin.Name && Same(pin.Arguments, function.Arguments))))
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
            HostDependencies.Verify(column.GeneratedDependencies, meter.Temporal.Environment);
            var expression = Resolve.Expr(Resolve.Bind(Resolve.BindTypes(StoredExpression(column.Generated), catalog, meter.Temporal), Columns(table)), column.Type.Type);
            HostDependencies.VerifyResolved(column.GeneratedDependencies, expression);
        }
        foreach (var check in table.Checks ?? [])
        {
            var expression = Resolve.Expr(Resolve.Bind(Resolve.BindTypes(StoredExpression(check.Expression), catalog, meter.Temporal), Columns(table)));
            HostDependencies.Verify(check.HostDependencies, meter.Temporal.Environment);
            HostDependencies.VerifyResolved(check.HostDependencies, expression);
        }
    }
}
