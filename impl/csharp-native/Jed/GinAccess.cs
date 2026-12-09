using System.Runtime.CompilerServices;

namespace Jed;

// One arm of a GIN bound: its index, entry tree, column and (tagged) query tree.
internal sealed record GinArm(CatalogIndex Index, StorageTree Tree, int Column, int Slot, GinQueryNode Node);

// A GIN bound (gin.md §6): one or more arms, each gathered through its own index; the candidate set
// is their union. A combined multi-column bound (§4.4) is one arm whose tree ANDs its columns'.
internal sealed record GinAccess(CatalogIndex Index, StorageTree Tree, int Column, GinQueryNode[] Arms,
    long EstimatedRows, long EstimatedEntries, long EstimatedPages, long EstimatedCost)
{
    internal StorageTree[]? ArmTrees { get; init; }
    // gin.md §6.3: a multi-arm bound's identity is its distinct index names in first-arm order.
    internal string Name { get; init; } = Index.Name;
    internal bool Fallback => Arms.Any(arm => arm.Fallback);
    internal static GinAccess? Select(CatalogTable table, StorageTree primary, Resolved? filter, QueryStorage context, Meter? meter = null)
    {
        return Candidates(table, primary, filter, context, meter).OrderBy(candidate => candidate.EstimatedCost)
            .FirstOrDefault(candidate => candidate.EstimatedCost <= AccessPlan.Primary(table, primary, filter).EstimatedCost);
    }
    private static bool Enumerable(GinQueryNode node) => !node.Unbound && !node.Fallback && !node.WithEmpty;
    private static bool ProvablyEmpty(GinQueryNode node) => !node.Unbound && !node.Fallback && !node.WithEmpty && node.Terms.Length == 0 && node.Children.Length == 0;
    internal static IEnumerable<GinAccess> Candidates(CatalogTable table, StorageTree primary, Resolved? filter, QueryStorage context, Meter? meter = null)
    {
        if (filter is null) yield break;
        var usable = new List<CatalogIndex>();
        var any = false;
        foreach (var index in (table.Indexes ?? []).Where(index => index.Kind == 1).OrderBy(index => index.Name, Utf8NameComparer.Instance))
        {
            if (!StatementExecution.IndexDependenciesUsable(index, context.Catalog)) continue;
            if (index.Predicate is not null && !SecondaryAccess.Implies(filter, StatementExecution.ResolveIndexPredicate(table, index, context.Catalog)!)) continue;
            usable.Add(index);
            var tree = context.Database.IndexTree(index, context.Pending, context.Snapshot);
            // gin.md §4.4: each key column's first accelerable conjunct, in key order.
            var singles = new List<(int Slot, GinQueryNode Node)>();
            for (var slot = 0; slot < index.Keys.Length; slot++)
            {
                var column = index.Keys[slot].Column;
                if (GinQuery.FirstSingle(filter, column, table.Columns[column].Type.Type, meter) is { } node) singles.Add((slot, node));
            }
            if (singles.Count >= 2)
            {
                // Combined: one gather of the AND of the columns' trees. A provably empty column reads
                // nothing; a column the index cannot enumerate is left to the residual filter; with
                // every column falling back the bound is the full scan.
                var kept = singles.Where(item => !item.Node.Fallback).ToList();
                var arm = singles.Any(item => ProvablyEmpty(item.Node)) ? GinQueryNode.Empty
                    : kept.Count == 0 ? new GinQueryNode(false, [], [], Fallback: true)
                    : GinQueryNode.Make(true, [], kept.Select(item => Tag(table, index, item.Slot, item.Node)));
                var arms = singles.Select(item => new GinArm(index, tree, index.Keys[item.Slot].Column, item.Slot, item.Node)).ToArray();
                any = true; yield return Build(table, primary, filter, context, arms, [arm], combined: true);
                continue;
            }
            if (singles.Count == 1)
            {
                var (slot, node) = singles[0];
                any = true; yield return Build(table, primary, filter, context, [new(index, tree, index.Keys[slot].Column, slot, node)], [Tag(table, index, slot, node)]);
                continue;
            }
            for (var slot = 0; slot < index.Keys.Length; slot++)
            {
                var column = index.Keys[slot].Column;
                if (GinQuery.FirstDisjunction(filter, column, table.Columns[column].Type.Type, meter) is not { } nodes) continue;
                var armList = nodes.Select(node => new GinArm(index, tree, column, slot, node)).ToArray();
                any = true; yield return Build(table, primary, filter, context, armList, nodes.Select(node => Tag(table, index, slot, node)).ToArray());
                break;
            }
        }
        if (any || usable.Count == 0) yield break;
        // gin.md §6.3 "Across indexes and columns": the first OR whose every disjunct resolves to the
        // first (index, key column) accepting it.
        foreach (var term in PredicatePlan.Conjuncts(filter))
        {
            var disjuncts = GinQuery.Disjunction(term)?.ToArray(); if (disjuncts is null) continue;
            var arms = new List<GinArm>(); var valid = true;
            foreach (var disjunct in disjuncts)
            {
                GinArm? found = null;
                foreach (var index in usable)
                {
                    for (var slot = 0; slot < index.Keys.Length && found is null; slot++)
                    {
                        var column = index.Keys[slot].Column;
                        if (GinQuery.ArmMatch(disjunct, column, table.Columns[column].Type.Type, meter) is { } node)
                            found = new(index, context.Database.IndexTree(index, context.Pending, context.Snapshot), column, slot, node);
                    }
                    if (found is not null) break;
                }
                if (found is null) { valid = false; break; }
                arms.Add(found);
            }
            if (!valid) continue;
            yield return Build(table, primary, filter, context, arms.ToArray(), arms.Select(arm => Tag(table, arm.Index, arm.Slot, arm.Node)).ToArray()) with
            {
                ArmTrees = arms.Select(arm => arm.Tree).ToArray(),
                Name = string.Join(", ", arms.Select(arm => arm.Index.Name).Distinct()),
            };
            yield break;
        }
    }
    private static GinQueryNode Tag(CatalogTable table, CatalogIndex index, int slot, GinQueryNode node) =>
        node.Tagged(index, slot, table.Columns[index.Keys[slot].Column].Type.Type.Kind == SqlKind.Array);
    // gin.md §4.4 / §6.3 estimates: term statistics on every arm's column, else the structural default.
    private static GinAccess Build(CatalogTable table, StorageTree primary, Resolved filter, QueryStorage context, GinArm[] arms, GinQueryNode[] gather, bool combined = false)
    {
        var indexes = arms.Select(arm => arm.Index).DistinctBy(index => index.Name).ToArray();
        var stats = arms.Select(arm => StatisticsView.Find(context.Catalog, table, arm.Column)).ToArray();
        long rows = 0, entries = 0, pages = 0;
        if (arms.All(arm => Enumerable(arm.Node) && arm.Node.Priced) && stats.All(item => item is not null))
        {
            var perIndex = new Dictionary<string, long>(StringComparer.Ordinal);
            for (var i = 0; i < arms.Length; i++)
            {
                var estimate = EstimateNode(arms[i].Node, stats[i]!);
                if (combined && i > 0) rows = stats[i]!.Population == 0 ? 0 : Estimate.Scale(rows, estimate.Rows, stats[i]!.Population);
                else rows = combined ? estimate.Rows : Estimate.Add(rows, estimate.Rows);
                entries = Estimate.Add(entries, estimate.Entries);
                perIndex[arms[i].Index.Name] = Estimate.Add(perIndex.GetValueOrDefault(arms[i].Index.Name), estimate.Entries);
            }
            if (!combined)
            {
                var columns = arms.Select(arm => arm.Column).Distinct().ToArray();
                var limit = columns.Aggregate(0L, (sum, column) => Estimate.Add(sum, StatisticsView.Find(context.Catalog, table, column)!.NonnullRows));
                if (columns.Length > 1) limit = Math.Min(limit, table.RowCount);
                rows = Math.Min(rows, limit);
            }
            foreach (var index in entries == 0 ? [] : indexes)
            {
                var tree = arms.First(arm => arm.Index.Name == index.Name).Tree;
                var total = index.Keys.Aggregate(0L, (count, key) => Estimate.Add(count, StatisticsView.Find(context.Catalog, table, key.Column)?.TermEntries ?? 0));
                pages = Estimate.Add(pages, Math.Clamp(Estimate.Scale(tree.NodeCount, perIndex[index.Name], Math.Max(1, total)), tree.Height, tree.NodeCount));
            }
        }
        else
        {
            // estimator.md §7.1: the AND fold of a combined bound's classes, the OR fold of arms'.
            long Structural(long population)
            {
                if (combined) return arms.Aggregate(population, (count, _) => Estimate.Fraction(count, "matching"));
                long sum = 0;
                foreach (var arm in arms) if (!ProvablyEmpty(arm.Node)) sum = Estimate.Add(sum, Estimate.Fraction(population, "matching"));
                return Math.Min(population, sum);
            }
            rows = combined && arms.Any(arm => ProvablyEmpty(arm.Node)) ? 0 : Structural(table.RowCount);
            entries = rows;
            if (rows > 0)
                foreach (var index in indexes)
                {
                    var tree = arms.First(arm => arm.Index.Name == index.Name).Tree;
                    pages = Estimate.Add(pages, Math.Clamp(Structural(tree.NodeCount), tree.Height, tree.NodeCount));
                }
        }
        var cost = Estimate.Add(Estimate.Add(pages, entries), Estimate.Multiply(rows, Estimate.Add(primary.Height + 1L + Costs.IndexFetch, PredicatePlan.Nodes(filter))));
        return new(arms[0].Index, arms[0].Tree, arms[0].Column, gather, rows, entries, pages, cost);
    }
    internal static (long Rows, long Entries) EstimateNode(GinQueryNode node, StatisticsView statistics)
    {
        if (statistics.Population == 0) return (0, 0);
        long rows = 0, entries = 0; var initialized = false;
        var terms = node.Terms.Select(term => (Term: term, Rows: statistics.TermRows(term))).ToArray();
        if (node.All) terms = terms.OrderBy(item => item.Rows).ThenBy(item => item.Term, StatisticsBytes.Instance).ToArray();
        foreach (var term in terms)
        {
            if (node.All && initialized)
            { entries = Estimate.Add(entries, rows); rows = Estimate.Scale(rows, term.Rows, statistics.Population); }
            else { entries = Estimate.Add(entries, term.Rows); rows = Math.Min(statistics.NonnullRows, Estimate.Add(rows, term.Rows)); }
            initialized = true;
        }
        foreach (var child in node.Children)
        {
            var value = EstimateNode(child, statistics); entries = Estimate.Add(entries, value.Entries);
            rows = node.All && initialized ? Estimate.Scale(rows, value.Rows, statistics.Population) : Math.Min(statistics.NonnullRows, Estimate.Add(rows, value.Rows)); initialized = true;
        }
        return (rows, entries);
    }
    internal async IAsyncEnumerable<SqlValue[]> Rows(CatalogTable table, StorageTree primary, Catalog catalog, Meter meter,
        IReadOnlySet<int>? touched, [EnumeratorCancellation] CancellationToken token, bool reverse = false)
    {
        await foreach (var record in Records(primary, meter, touched, token, reverse).ConfigureAwait(false))
            yield return primary.DecodeDeferredRow(table, record);
    }
    internal async IAsyncEnumerable<StorageRecord> Records(StorageTree primary, Meter meter,
        IReadOnlySet<int>? touched, [EnumeratorCancellation] CancellationToken token, bool reverse = false)
    {
        if (Fallback)
        {
            meter.Charge(await primary.CountRangePagesAsync(null, true, null, true, token).ConfigureAwait(false));
            await foreach (var record in primary.ScanAsync(token).ConfigureAwait(false)) meter.Charge(primary.ValueReadUnits(record, touched));
            meter.Checkpoint(token);
            await foreach (var record in primary.ScanRangeAsync(null, true, null, true, reverse, token).ConfigureAwait(false))
            { meter.Charge(Costs.StorageRowRead); meter.Checkpoint(token); yield return record; }
            yield break;
        }
        var candidates = new SortedSet<byte[]>(StatisticsBytes.Instance);
        for (var i = 0; i < Arms.Length; i++) candidates.UnionWith(await GinGather.Run(ArmTrees?[i] ?? Tree, Arms[i], meter, token).ConfigureAwait(false));
        foreach (var key in reverse ? candidates.Reverse() : candidates)
        {
            meter.Charge(primary.Height + Costs.IndexFetch); meter.Checkpoint(token);
            var record = await primary.FindAsync(key, token).ConfigureAwait(false) ?? throw StorageFormat.Corrupt("GIN posting names a missing row");
            meter.Charge(primary.ValueReadUnits(record, touched)); meter.Charge(Costs.StorageRowRead); meter.Checkpoint(token);
            yield return record;
        }
    }
}
