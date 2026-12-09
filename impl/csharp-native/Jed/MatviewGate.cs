namespace Jed;

// materialized-views.md §4: a statement that reads an unpopulated materialized view is refused at
// admission, naming the first such view in name byte order.
internal static class MatviewGate
{
    private static bool Unpopulated(Catalog catalog, string name) =>
        (catalog.Views ?? []).Any(view => view.Name == name && view.Materialized && !view.Populated);
    private static bool AnyUnpopulated(Catalog catalog) =>
        (catalog.Views ?? []).Any(view => view.Materialized && !view.Populated) ||
        catalog.Scope?.Items.Any(domain => domain.Name == "main" && (domain.Catalog.Views ?? []).Any(view => view.Materialized && !view.Populated)) == true;
    internal static void Check(StatementSyntax statement, Catalog catalog)
    {
        if (!AnyUnpopulated(catalog)) return;
        var inner = statement;
        if (statement is ExplainSyntax explain) { if (!explain.Analyze) return; inner = explain.Inner; }
        if (inner is CreateViewSyntax or AnalyzeSyntax or RefreshMatviewSyntax) return;
        Walk(catalog, discovery => discovery.Statement(inner, [], true, 0));
    }
    internal static void CheckQuery(SelectSyntax query, Catalog catalog)
    {
        if (!AnyUnpopulated(catalog)) return;
        Walk(catalog, discovery => discovery.Statement(query, [], true, 0));
    }
    private static void Walk(Catalog catalog, Action<PrivilegeDiscovery> walk)
    {
        var hits = new SortedSet<string>(Utf8NameComparer.Instance);
        walk(new PrivilegeDiscovery(catalog, (_, _) => { }, _ => { }) { RelationSeen = (home, name) => { if (Unpopulated(home, name)) hits.Add(name); } });
        if (hits.Count != 0) throw new SqlException(SqlStates.ObjectNotInPrerequisiteState, $"materialized view \"{hits.Min}\" has not been populated");
    }
}
