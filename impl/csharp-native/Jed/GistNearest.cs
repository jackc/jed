using System.Runtime.CompilerServices;

namespace Jed;

// gist.md §6.2. The plan retains only the operator and its probe expression.
// Each scan prepares a new bound, including each correlated invocation.
internal sealed record GistNearest(CatalogIndex Index, Resolved Expression, int Probe, HostGistOrder Ordering)
{
    internal ExplainNode? Scan { get; set; }
    internal ExplainNode? Filter { get; set; }

    internal static GistNearest? Select(CatalogTable table, SelectPlan plan, Catalog catalog)
    {
        if (plan.Empty || plan.Distinct || plan.Limit is not { } limit || limit <= 0 || limit > long.MaxValue - plan.Offset ||
            table.Domain is { Name: not ("main" or "temp") } || plan.Filter is { } filter && !PredicatePlan.Safe(filter) ||
            plan.Order is not [{ Descending: false, NullsFirst: false, Expression: var distance }, .. var tail] ||
            distance is not { OperatorFacts: { } operation, Args.Length: 2 } ||
            tail.Length > 0 && (tail.Any(item => SortPlan.Column(item.Expression) is null || item.Descending) ||
                TableAccess.Prepare(plan with { Order = tail }, table).Plan.Order is { Length: > 0 })) return null;
        foreach (var index in (table.Indexes ?? []).OrderBy(item => item.Name, Utf8NameComparer.Instance))
        {
            if (index is not { Kind: 2, Predicate: null, Keys.Length: 1 } || !StatementExecution.IndexDependenciesUsable(index, catalog) ||
                index.Keys[0].GistType(table).Gist is not { Ordering.Count: > 0 } opclass) continue;
            var key = StatementExecution.ResolveIndexKeys(table, index, catalog)[0];
            for (var side = 0; side < 2; side++)
            {
                if (!Resolve.Equivalent(distance.Args[side], key)) continue;
                var probe = distance.Args[1 - side];
                if (probe.Op is not ("constant" or "outer") && (!PredicatePlan.Value(probe) || PredicatePlan.Slots(probe).Any())) continue;
                var symbol = side == 0 ? operation.Symbol : operation.Commutator;
                var ordering = opclass.Ordering.FirstOrDefault(item => item.Symbol == symbol && item.Right == probe.Type);
                if (ordering is null) continue;
                var registered = catalog.BoundEnvironment?.Hosts.Operators.FirstOrDefault(op =>
                    op.Symbol == symbol && op.Left == key.Type && op.Right == probe.Type);
                if (registered is null || side == 0 && registered.Function != operation.Function) continue;
                return new(index, distance, 1 - side, ordering);
            }
        }
        return null;
    }

    private sealed record Item(double Distance, byte[] Key, GistNode? Node = null, int Depth = 0, long Sequence = 0, SqlValue[]? Row = null)
    {
        internal long Bytes => MemorySchedule.Entry + Key.Length;
        internal static int Compare(Item a, Item b)
        {
            var order = CompareDistance(a.Distance, b.Distance);
            if (order != 0) return order;
            if (a.Node is null) return b.Node is null ? a.Key.AsSpan().SequenceCompareTo(b.Key) : 1;
            return b.Node is null ? -1 : a.Sequence.CompareTo(b.Sequence);
        }
        internal static int CompareDistance(double a, double b) => double.IsNaN(a) ? double.IsNaN(b) ? 0 : 1 :
            double.IsNaN(b) ? -1 : a.CompareTo(b);
    }

    internal async IAsyncEnumerable<SqlValue[]> Rows(CatalogTable table, StorageTree primary, SelectPlan plan,
        QueryStorage storage, Meter meter, IReadOnlySet<int> touched, [EnumeratorCancellation] CancellationToken token)
    {
        long before = meter.Accrued;
        void AccountScan() { Scan?.Attribute(meter.Accrued - before); before = meter.Accrued; }
        async ValueTask<bool> Keeps(SqlValue[] row)
        {
            if (plan.Filter is null) return true;
            AccountScan();
            var keep = await QueryExecution.KeepsAsync(plan.Filter, row, meter, Filter).ConfigureAwait(false);
            before = meter.Accrued;
            return keep;
        }
        var limit = plan.Limit!.Value;
        var capacity = limit + plan.Offset;
        long skipped = 0, emitted = 0;
        SqlValue probe;
        using (meter.SuppressCost()) probe = await Evaluate.ExprAsync(Expression.Args[Probe], meter).ConfigureAwait(false);
        var arguments = (Resolved[])Expression.Args.Clone();
        arguments[Probe] = Resolve.Constant(probe);
        var exact = Expression with { Args = arguments };
        using var retained = new QueryInputMemory(meter);
        var winners = new PriorityQueue<Item, Item>(Comparer<Item>.Create((a, b) => Item.Compare(b, a)));
        void ReleaseWinner(Item item) { retained.ReleaseBytes(item.Bytes); retained.Release(item.Row!); }
        if (!probe.IsNull)
        {
            var bound = Ordering.Prepare(probe);
            var gist = await storage.Database.GistAsync(table, Index, storage.Pending, storage.Snapshot, token).ConfigureAwait(false);
            using var memory = new QueryInputMemory(meter);
            var queue = new PriorityQueue<Item, Item>(Comparer<Item>.Create(Item.Compare));
            var seen = new HashSet<uint>();
            long sequence = 0;
            void Enqueue(Item item)
            {
                memory.ReserveBytes(item.Bytes);
                queue.Enqueue(item, item);
            }
            if (gist.Root is { } root) Enqueue(new(double.NegativeInfinity, [], root));
            while (queue.TryPeek(out var next, out _))
            {
                meter.Checkpoint(token);
                if (winners.Count >= capacity && Item.CompareDistance(next.Distance, winners.Peek().Distance) > 0) break;
                queue.Dequeue(); memory.ReleaseBytes(next.Bytes);
                if (next.Node is not null)
                {
                    var node = await gist.ReadAsync(next.Node, seen, next.Depth, token).ConfigureAwait(false);
                    memory.ReserveBytes(MemorySchedule.Entry + 4);
                    meter.Charge(Costs.PageRead);
                    if (!node.Leaf) meter.Charge(Costs.GistDescent);
                    foreach (var entry in node.Entries)
                    {
                        var bytes = entry.Bound.Components[0].Host!;
                        double distance = double.NegativeInfinity;
                        if (node.Leaf || bytes.Length != 0)
                        {
                            meter.Charge(Costs.OperatorEval);
                            if (bound is not null) distance = bound(bytes);
                            if (double.IsNaN(distance)) distance = double.NegativeInfinity;
                        }
                        Enqueue(new(distance, entry.Key, entry.Child, next.Depth + 1, ++sequence));
                    }
                    meter.Checkpoint(token);
                    continue;
                }
                meter.Charge(primary.Height + Costs.IndexFetch); meter.Checkpoint(token);
                var record = await primary.FindAsync(next.Key, token).ConfigureAwait(false) ?? throw StorageFormat.Corrupt("GiST index names a missing row");
                meter.Charge(primary.ValueReadUnits(record, touched)); meter.Charge(Costs.StorageRowRead); meter.Checkpoint(token);
                var row = primary.DecodeDeferredRow(table, record);
                if (!await Keeps(row).ConfigureAwait(false)) continue;
                var value = await Evaluate.ExprAsync(exact, meter, row: row).ConfigureAwait(false);
                if (value.IsNull) continue;
                var candidate = new Item(value.AsFloat(), next.Key);
                if (winners.Count >= capacity)
                {
                    if (Item.Compare(candidate, winners.Peek()) >= 0) continue;
                    ReleaseWinner(winners.Dequeue());
                }
                retained.ReserveBytes(candidate.Bytes);
                candidate = candidate with { Row = await retained.TakeAsync(row, false, touched).ConfigureAwait(false) };
                winners.Enqueue(candidate, candidate);
            }
            queue.Clear(); seen.Clear();
        }
        var results = new Item[winners.Count];
        for (var i = results.Length - 1; i >= 0; i--) results[i] = winners.Dequeue();
        foreach (var winner in results)
        {
            ReleaseWinner(winner);
            if (skipped++ < plan.Offset) continue;
            AccountScan();
            yield return winner.Row!;
            before = meter.Accrued;
            if (++emitted == limit) yield break;
        }
        // NULL keys are absent from the tree. Recheck in storage order so that
        // they merge with NULL results of the exact distance operator.
        await foreach (var row in QueryExecution.TableSource(table, primary, meter, token, touched: touched).ConfigureAwait(false))
        {
            if (!await Keeps(row).ConfigureAwait(false)) continue;
            if (!probe.IsNull && !(await Evaluate.ExprAsync(exact, meter, row: row).ConfigureAwait(false)).IsNull) continue;
            if (skipped++ < plan.Offset) continue;
            AccountScan();
            yield return row;
            before = meter.Accrued;
            if (++emitted == limit) yield break;
        }
        AccountScan();
    }
}
