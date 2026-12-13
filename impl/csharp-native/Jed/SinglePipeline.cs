namespace Jed;

internal sealed record SinglePipeline(AccessPlan Access, SelectPlan Plan, bool Ordered, bool Reverse, long Cost)
{
    internal static SinglePipeline Select(CatalogTable table, StorageTree tree, SelectPlan plan, QueryStorage storage, Meter meter)
    {
        var simple = plan.Group is null && plan.Windows is null && (!plan.Distinct || plan.DistinctOnCount != 0);
        var limited = plan.Limit is not null;
        if (!simple)
        {
            var original = AccessPlan.Select(table, tree, plan.Filter, storage, meter);
            var prepared = TableAccess.Prepare(plan, table);
            return new(original, prepared.Plan with { Access = original, ScanReverse = prepared.Scan.Reverse },
                plan.Order is { Length: > 0 } && prepared.Plan.Order is not { Length: > 0 }, prepared.Scan.Reverse, original.EstimatedCost);
        }
        var candidates = AccessPlan.Inventory(table, tree, plan.Filter, storage, meter).ToList();
        var order = plan.Order ?? [];
        if (simple && table.Domain is not { Name: not ("main" or "temp") } && order.Length != 0 && limited)
            foreach (var index in (table.Indexes ?? []).OrderBy(index => index.Name, Utf8NameComparer.Instance))
            {
                if (candidates.Any(candidate => candidate.Index == index) || !IndexOrder(table, index, order, storage.Catalog)) continue;
                if (index.Predicate is not null && (plan.Filter is null || !SecondaryAccess.Implies(plan.Filter, StatementExecution.ResolveIndexPredicate(table, index, storage.Catalog)!))) continue;
                var indexTree = storage.Database.IndexTree(index, storage.Pending, storage.Snapshot);
                var rows = index.Predicate is null ? table.RowCount : Estimate.Rows(table, storage.Catalog, StatementExecution.ResolveIndexPredicate(table, index, storage.Catalog));
                var access = new SecondaryAccess(index, indexTree, new(), rows, indexTree.NodeCount, 0, null);
                candidates.Add(new(AccessKind.Btree, rows, indexTree.NodeCount, 0, 0, Index: index, Btree: access));
            }
        var pk = TableAccess.Prepare(plan, table);
        var pkOrder = order.Length != 0 && pk.Plan.Order is not { Length: > 0 };
        var projection = plan.Projections.Aggregate(plan.ChargeRows ? 1L : 0, (count, item) => Estimate.Add(count, PredicatePlan.Nodes(item.Expression)));
        var filterNodes = plan.Filter is null ? 0 : PredicatePlan.Nodes(plan.Filter);
        SinglePipeline? best = null;
        foreach (var original in candidates.OrderBy(candidate => candidate.Kind).ThenBy(candidate => candidate.Index?.Name ?? "", Utf8NameComparer.Instance))
        {
            var access = original with { Ordered = original.Kind is AccessKind.Btree or AccessKind.IndexIntervals };
            var indexOrder = simple && order.Length != 0 && access.Index is { } index && (access.Btree is not null || access.IndexSet is not null) && IndexOrder(table, index, order, storage.Catalog);
            var naturallyOrdered = indexOrder || pkOrder && access.Btree is null && access.IndexSet is null;
            if (indexOrder) access = access with { Backward = IndexWalk(table, access.Index!, order, storage.Catalog) < 0 };
            var streaming = simple && limited && (order.Length == 0 || naturallyOrdered);
            access = access with { Streaming = streaming };
            if ((access.Btree is not null || access.IndexSet is not null) && (indexOrder || streaming)) access = access with { Ordered = true };
            var matched = Math.Min(access.EstimatedRows, Estimate.Rows(table, storage.Catalog, plan.Filter));
            var groups = plan.DistinctOnCount == 0 ? matched : ExplainPlanning.Groups(matched,
                order.Take(plan.DistinctOnCount).Select(key => key.Expression), table, storage.Catalog);
            var pulled = access.EstimatedRows;
            if (streaming)
            {
                var needed = plan.Limit == 0 ? 0 : Estimate.Add(plan.Offset, plan.Limit!.Value);
                pulled = plan.DistinctOnCount == 0 ? Estimate.LimitPull(pulled, matched, needed, plan.Filter is not null)
                    : Estimate.DistinctPull(pulled, matched, groups, needed, plan.Filter is not null);
            }
            var output = Math.Max(0, groups - plan.Offset);
            if (plan.Limit is { } limit) output = Math.Min(output, limit);
            var pages = access.EstimatedPages;
            if (streaming && access.Kind is AccessKind.Full or AccessKind.Primary or AccessKind.PrimaryIntervals && pulled != 0)
                pages = Math.Min(pages, Math.Clamp(pulled, tree.Height, Math.Max(tree.Height, tree.NodeCount)));
            // estimator.md §8.3: an unbounded secondary-index order walk prices the expected
            // index prefix, clamp(pulled, index height, index nodes), not the whole index.
            if (streaming && indexOrder && access.Btree is { Predicate: null } walk && pulled != 0)
                pages = Math.Min(Math.Max(pulled, walk.Tree.Height), walk.Tree.NodeCount);
            if (pulled == 0) pages = 0;
            var fetch = access.Kind is AccessKind.Btree or AccessKind.Gin or AccessKind.Gist or AccessKind.IndexIntervals ? tree.Height + 1L + Costs.IndexFetch : 1;
            var cost = Estimate.Add(Estimate.Add(Estimate.Add(pages, access.EstimatedEntries), access.FetchCost(pulled)), Estimate.Multiply(pulled, Estimate.Add(fetch, filterNodes)));
            if (!naturallyOrdered) cost = Estimate.Add(cost, Estimate.Multiply(matched, order.Aggregate(0L, (count, key) => Estimate.Add(count, PredicatePlan.Nodes(key.Expression)))));
            cost = Estimate.Add(cost, Estimate.Multiply(output, projection));
            var active = !naturallyOrdered ? plan : plan.DistinctOnCount != 0 ? plan with { Order = [], StreamDistinctOn = order.Take(plan.DistinctOnCount).ToArray() } : plan with { Order = [] };
            var reverse = naturallyOrdered && !indexOrder && pk.Scan.Reverse;
            active = active with { Access = access, ScanReverse = reverse, AccessOrdering = naturallyOrdered, BeforeZeroLimit = streaming && plan.Limit == 0 ? () => access.Prime(table, tree, storage, meter, StorageTouchedColumns.Collect(plan), meter.Cancellation) : null };
            var choice = new SinglePipeline(access, active, naturallyOrdered, reverse, cost);
            if (best is null || choice.Cost < best.Cost || choice.Cost == best.Cost && access.ProvablyEmpty && !best.Access.ProvablyEmpty) best = choice;
        }
        if (best!.Access.Kind == AccessKind.Full && !best.Ordered &&
            GistNearest.Select(table, plan, storage.Catalog) is { } nearest)
        {
            var access = best.Access with { Nearest = nearest, Streaming = true };
            return best with { Access = access, Plan = best.Plan with { Access = access, Order = [] } };
        }
        return best;
    }
    private static bool FixedKey(SqlType type) => type.Kind is SqlKind.Boolean or SqlKind.I16 or SqlKind.I32 or SqlKind.I64 or SqlKind.F32 or SqlKind.F64 or SqlKind.Date or SqlKind.Timestamp or SqlKind.Timestamptz or SqlKind.Time or SqlKind.Uuid or SqlKind.Interval;
    internal static bool IndexOrder(CatalogTable table, CatalogIndex index, SortPlan[] order, Catalog catalog) => IndexWalk(table, index, order, catalog) != 0;
    // indexes.md §11, §11.1: 1 walks the index forward, -1 backward (every element
    // inverted), 0 neither. Keys past the elements must be a leading ASC PK prefix.
    internal static int IndexWalk(CatalogTable table, CatalogIndex index, SortPlan[] order, Catalog catalog)
    {
        if (index.Kind != 0 || order.Length < index.Keys.Length || order.Length > index.Keys.Length + table.PrimaryKey.Length || table.PrimaryKey.Length == 0 ||
            !table.PrimaryKey.All(slot => FixedKey(table.Columns[slot].Type.Type)) || !StatementExecution.IndexDependenciesUsable(index, catalog)) return 0;
        var direction = 0;
        for (var i = 0; i < index.Keys.Length; i++)
        {
            var key = index.Keys[i];
            if (key.Expression is not null || key.CollationSkew || SortPlan.Column(order[i].Expression) != key.Column ||
                !TableAccess.Compatible(order[i].Expression, table.Columns[key.Column])) return 0;
            var descending = (key.Options & 1) != 0; var nullsFirst = (key.Options & 2) != 0;
            var element = order[i].Descending == descending && order[i].NullsFirst == nullsFirst ? 1 :
                order[i].Descending != descending && order[i].NullsFirst != nullsFirst ? -1 : 0;
            if (element == 0 || direction != 0 && element != direction) return 0;
            direction = element;
        }
        for (var i = index.Keys.Length; i < order.Length; i++)
        {
            var slot = table.PrimaryKey[i - index.Keys.Length];
            if (SortPlan.Column(order[i].Expression) != slot || order[i].Descending || !TableAccess.Compatible(order[i].Expression, table.Columns[slot])) return 0;
        }
        return direction;
    }
}
