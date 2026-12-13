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
                else
                {
                    // format.md v85 stores the declared slot, not its specialization at this call.
                    var generic = function.Generic;
                    var slots = function.Arguments.Append(function.Result).ToArray();
                    var spellings = new string?[slots.Length];
                    for (var i = 0; i < slots.Length; i++)
                    {
                        var declaration = generic is null ? null : i == slots.Length - 1 ? generic.Result :
                            generic.Arguments[Math.Min(i, generic.Arguments.Count - 1)];
                        if (declaration is not null && declaration != slots[i].Name()) spellings[i] = declaration;
                        else if (slots[i].Kind is SqlKind.Array or SqlKind.Range or SqlKind.Enum or SqlKind.Composite) spellings[i] = slots[i].Name();
                    }
                    if (spellings.Any(slot => slot is not null)) entry = entry with { Spellings = spellings };
                }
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
    // extensibility.md §8.0: overload identity uses names. Implementation
    // identity also includes the type directory entries of concrete positions.
    internal static bool SameIdentity(HostType recorded, HostType current) =>
        recorded.Unavailable is null && current.Unavailable is null &&
        recorded.ComponentId == current.ComponentId && recorded.Version == current.Version &&
        recorded.Class == current.Class && recorded.IsNotComparable == current.IsNotComparable &&
        (recorded.CustomKey is null) == (current.CustomKey is null) &&
        (recorded.GistOpclass is null && recorded.Gist is null) == (current.GistOpclass is null && current.Gist is null) &&
        recorded.NumericStorage == current.NumericStorage;
    private static string Slot(CatalogHostDependency pin, int index) =>
        pin.Spellings?[index] ?? (index == pin.Arguments.Length ? pin.Result : pin.Arguments[index]).Name();
    private static bool Arguments(CatalogHostDependency pin, string name, IEnumerable<string> types) =>
        !pin.SqlDefinition && pin.Name == name && types.SequenceEqual(Enumerable.Range(0, pin.Arguments.Length).Select(i => Slot(pin, i)));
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
            for (var i = 0; i <= pin.Arguments.Length; i++)
            {
                var type = i == pin.Arguments.Length ? pin.Result : pin.Arguments[i];
                if (pin.Spellings?[i] is null && type.Host is { } host &&
                    (environment?.FindType(host.Name) is not { } current || !SameIdentity(host, current)))
                    throw new SqlException(SqlStates.CollationVersionMismatch, "stored signature type unavailable or changed: " + host.Name);
            }
            if (environment?.GenericFunctions.FirstOrDefault(generic => Arguments(pin, generic.Name, generic.Arguments)) is { } registration)
            {
                if (registration.Result != Slot(pin, pin.Arguments.Length) || registration.ComponentId != pin.Component || registration.SemanticVersion != pin.Version)
                    throw new SqlException(SqlStates.CollationVersionMismatch, "stored generic function unavailable or changed: " + pin.Name);
                continue;
            }
            var function = environment?.Functions.Concat(environment.Hosts.Casts.Select(cast => cast.Function)).FirstOrDefault(function => Arguments(pin, function.Name, function.Arguments.Select(t => t.Name())));
            if (function is null) throw new SqlException(SqlStates.UndefinedFunction, "stored expression host function is missing: " + pin.Name);
            if (function.Result.Name() != Slot(pin, pin.Arguments.Length) || function.ComponentId != pin.Component || (function.SemanticVersion ?? 0) != pin.Version)
                throw new SqlException(SqlStates.CollationVersionMismatch, "stored host function component or version changed: " + pin.Name);
        }
    }
    internal static bool Matches(CatalogFunction function, CatalogHostDependency pin) =>
        pin.SqlDefinition && pin.Name == function.Name && pin.Arguments.Length == function.Parameters.Length &&
        function.Parameters.Select(parameter => parameter.Type).SequenceEqual(pin.Spellings!.SkipLast(1));

    private static bool Matches(HostFunction function, CatalogHostDependency pin) =>
        function.Definition is { } definition ? Matches(definition, pin) && definition.Result == pin.Spellings![^1] :
        function.Generic is { } generic ? Arguments(pin, generic.Name, generic.Arguments) && generic.Result == Slot(pin, pin.Arguments.Length) :
        Arguments(pin, function.Name, function.Arguments.Select(t => t.Name())) && function.Result.Name() == Slot(pin, pin.Arguments.Length);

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
            HostDependencies.Verify(check.HostDependencies, meter.Temporal.Environment, catalog);
            var expression = Resolve.Expr(Resolve.Bind(Resolve.BindTypes(StoredExpression(check.Expression), HostDependencies.Restrict(catalog, check.HostDependencies), meter.Temporal), Columns(table)));
            HostDependencies.VerifyResolved(check.HostDependencies, expression);
        }
    }
}
