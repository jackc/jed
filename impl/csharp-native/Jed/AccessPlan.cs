using System.Runtime.CompilerServices;

namespace Jed;

internal enum AccessKind { Primary, Btree, Gist, Gin, PrimaryIntervals, IndexIntervals, Full }

// Retained physical facts shared by execution, join selection and EXPLAIN.
// Candidate estimates never inspect table values or charge the runtime meter.
internal sealed record AccessPlan(AccessKind Kind, long EstimatedRows, long EstimatedPages, long EstimatedEntries,
    long EstimatedCost, Resolved? Predicate = null, CatalogIndex? Index = null, TableScan? Scan = null,
    TableScan[]? Ranges = null, SecondaryAccess? Btree = null, GistAccess? Gist = null, GinAccess? Gin = null, bool Ordered = false, bool Streaming = false, IndexSetAccess? IndexSet = null)
{
    // estimator.md §8.1: the PK point descents this candidate makes, each one index_fetch.
    internal GistNearest? Nearest { get; init; }
    internal long Fetches { get; init; }
    // indexes.md §11.1: an ordered secondary walk taken backward by tie group.
    internal bool Backward { get; init; }
    // estimator.md §9.1: a candidate that provably reads nothing wins an exact cost tie.
    internal bool ProvablyEmpty { get; init; }
    internal long FetchCost(long pulled) => Estimate.Multiply(Streaming && Kind == AccessKind.PrimaryIntervals || pulled == 0 ? Math.Min(Fetches, pulled) : Fetches, Costs.IndexFetch);
    internal static AccessPlan Primary(CatalogTable table, StorageTree tree, Resolved? filter, Catalog? catalog = null)
    {
        var scan = TableAccess.Bounds(filter, table); var facts = TableAccess.Predicate(filter, table);
        var bounded = facts.Predicate is not null || scan.Empty || scan.Lower is not null || scan.Upper is not null;
        var rows = scan.Empty ? 0 : catalog is null ? Estimate.Rows(table.RowCount, facts.Predicate) : Estimate.Rows(table, catalog, facts.Predicate);
        if (facts.Unique) rows = Math.Min(1, rows);
        var pages = rows == 0 ? 0 : facts.Unique ? tree.Height : Math.Clamp(catalog is null ? Estimate.Rows(tree.NodeCount, facts.Predicate) : Estimate.Rows(table, catalog, facts.Predicate, tree.NodeCount), tree.Height, tree.NodeCount);
        // cost.md §3 "index_fetch": a whole-key equality is one point descent, its value known or a
        // join's probe (estimator.md §8.1).
        var fetches = facts.Unique && !scan.Empty && tree.Height >= 2 ? 1 : 0;
        return new(bounded ? AccessKind.Primary : AccessKind.Full, rows, pages, 0,
            Estimate.Add(ScanCost(rows, pages, filter), Estimate.Multiply(fetches, Costs.IndexFetch)), facts.Predicate, Scan: scan) { Fetches = fetches, ProvablyEmpty = scan.Empty };
    }
    internal static long ScanCost(long rows, long pages, Resolved? filter) =>
        Estimate.Add(pages, Estimate.Multiply(rows, Estimate.Add(1, filter is null ? 0 : PredicatePlan.Nodes(filter))));

    internal static AccessPlan Select(CatalogTable table, StorageTree tree, Resolved? filter, QueryStorage storage, Meter meter)
    {
        var selected = Inventory(table, tree, filter, storage, meter).OrderBy(candidate => candidate.EstimatedCost).ThenBy(candidate => !candidate.ProvablyEmpty).ThenBy(candidate => candidate.Kind).ThenBy(candidate => candidate.Index?.Name ?? "", Utf8NameComparer.Instance).First();
        return selected with { Ordered = selected.Kind is AccessKind.Btree or AccessKind.IndexIntervals };
    }

    internal static AccessPlan Rebind(AccessPlan selected, CatalogTable table, StorageTree tree, Resolved? filter, QueryStorage storage, Meter meter)
    {
        // Selection and estimates are already pinned. A primary-tree execution
        // only needs its bound bytes; rebuilding the entire candidate inventory
        // per outer row needlessly repeats statistics and expression analysis.
        if (selected.Kind == AccessKind.Primary)
            return selected with { Scan = TableAccess.Bounds(filter, table) };
        if (selected.Kind == AccessKind.Full)
            return selected with { Scan = new() };
        var rebound = Inventory(table, tree, filter, storage, meter).FirstOrDefault(candidate => candidate.Kind == selected.Kind && candidate.Index?.Name == selected.Index?.Name);
        if (rebound is not null) return rebound with { Ordered = selected.Ordered, Streaming = selected.Streaming, Backward = selected.Backward };
        // A promoted fractional range endpoint drops its half-bound. Keep the
        // chosen physical tree even when the remaining range spans that tree.
        if (selected.Btree is { } btree)
        {
            var keys = StatementExecution.ResolveIndexKeys(table, btree.Index, storage.Catalog);
            var scan = filter is null ? new TableScan() : SecondaryAccess.Bounds(filter, keys, btree.Index.Keys)?.Scan ?? new();
            return selected with { Scan = scan, Btree = btree with { Scan = scan } };
        }
        if (selected.Kind is AccessKind.Primary or AccessKind.Full)
            return selected with { Scan = TableAccess.Bounds(filter, table) };
        if (selected.Kind == AccessKind.Gin && filter is not null)
        {
            // gin.md §6: a correlated operand is evaluated at scan open; one that raises raises here.
            using (meter.SuppressCost())
                foreach (var conjunct in PredicatePlan.Conjuncts(filter))
                    foreach (var operand in conjunct.Args)
                        if (operand.Op != "constant" && Evaluate.Constant(operand)) _ = Evaluate.Expr(operand, meter);
            return new(AccessKind.Full, table.RowCount, tree.NodeCount, 0, ScanCost(table.RowCount, tree.NodeCount, filter), Scan: new());
        }
        throw new InvalidOperationException("selected access path disappeared during value binding");
    }

    internal static IEnumerable<AccessPlan> Inventory(CatalogTable table, StorageTree tree, Resolved? filter, QueryStorage storage, Meter meter)
    {
        if (table.Domain is { Name: not ("main" or "temp") })
        {
            yield return new(AccessKind.Full, table.RowCount, tree.NodeCount, 0, ScanCost(table.RowCount, tree.NodeCount, filter), Scan: new());
            yield break;
        }
        var primary = Primary(table, tree, filter, storage.Catalog);
        if (primary.Kind == AccessKind.Primary) yield return primary;
        foreach (var access in SecondaryAccess.Candidates(table, tree, filter, storage))
            yield return new(AccessKind.Btree, access.EstimatedRows, access.EstimatedPages, 0, access.EstimatedCost,
                access.Predicate, access.Index, access.Scan, Btree: access);
        foreach (var access in GistAccess.Candidates(table, filter, storage, meter))
        {
            var unknown = access.Terms.Any(term => term.Args.Any(arg => arg.ParameterUnbound));
            // estimator.md §7: scalar GiST = is the structural equality class, range strategies
            // matching, a multi-column bound the AND of its components' classes in key order; a
            // partial index then ANDs each predicate conjunct that reads no key column. The shared
            // structural estimator uses table shape for GiST; resident opclass nodes are execution
            // facts, not planning inputs.
            long Scan(long population)
            {
                var count = population;
                foreach (var strategy in access.Strategies) count = Estimate.Fraction(count, strategy != 1 ? "matching" : "equality");
                if (access.Partial is { } partial)
                {
                    var keyColumns = access.Index.Keys.Select(key => key.Column).ToHashSet();
                    foreach (var conjunct in PredicatePlan.Conjuncts(partial))
                        if (!PredicatePlan.Slots(conjunct).Overlaps(keyColumns)) count = Estimate.Rows(table, storage.Catalog, conjunct, count);
                }
                return count;
            }
            var rows = !unknown && access.Nothing ? 0 : Scan(table.RowCount);
            var height = tree.Height;
            var nodeCount = tree.NodeCount;
            var pages = rows == 0 ? 0 : Math.Clamp(Scan(nodeCount), height, nodeCount);
            var descents = pages;
            var cost = Estimate.Add(Estimate.Add(pages, descents), Estimate.Multiply(rows, Estimate.Add(tree.Height + 1L + Costs.IndexFetch, filter is null ? 0 : PredicatePlan.Nodes(filter))));
            yield return new(AccessKind.Gist, rows, pages, descents, cost, access.Predicate, access.Index, Gist: access);
        }
        foreach (var access in GinAccess.Candidates(table, tree, filter, storage, meter))
            yield return new(AccessKind.Gin, access.EstimatedRows, access.EstimatedPages, access.EstimatedEntries,
                access.EstimatedCost, filter, access.Index, Gin: access);
        if (PointAccess.Ranges(filter, table) is { } ranges)
        {
            long rows = 0, pages = 0;
            foreach (var range in ranges)
            {
                var point = KeyIntervals.Point(range);
                var n = range.Empty ? 0 : point ? Math.Min(1, table.RowCount) : Estimate.Fraction(table.RowCount, "paired_range");
                rows = Math.Min(table.RowCount, Estimate.Add(rows, n));
                pages = Estimate.Add(pages, n == 0 ? 0 : point ? tree.Height : Math.Clamp(Estimate.Fraction(tree.NodeCount, "paired_range"), tree.Height, tree.NodeCount));
            }
            var keys = table.PrimaryKey.Select(slot => new Resolved("column", table.Columns[slot].Type.Type, default, [], Slot: slot,
                Collation: CollationRules.Collatable(table.Columns[slot].Type.Type) ? new(table.Columns[slot].Collation ?? "C", Table: table.Columns[slot].CollationData) : null)).ToArray();
            rows = KeySetEstimate.Rows(table, storage.Catalog, filter!, keys, true, table.RowCount);
            pages = rows == 0 ? 0 : Math.Clamp(KeySetEstimate.Rows(table, storage.Catalog, filter!, keys, true, tree.NodeCount), tree.Height, tree.NodeCount);
            // estimator.md §8.1: readable sources count canonical points; others their disjuncts.
            var unknown = KeySetShape.Read(filter, keys) is { Unknown: true };
            var fetches = tree.Height < 2 ? 0 : unknown ? KeySetEstimate.Descents(filter!, keys) : ranges.Count(range => !range.Empty && KeyIntervals.Point(range));
            yield return new(AccessKind.PrimaryIntervals, rows, pages, 0, Estimate.Add(ScanCost(rows, pages, filter), Estimate.Multiply(fetches, Costs.IndexFetch)), filter, Ranges: ranges)
                { Fetches = fetches, ProvablyEmpty = !unknown && ranges.All(range => range.Empty) };
        }
        foreach (var set in IndexSetAccess.Candidates(table, tree, filter, storage))
            yield return new(AccessKind.IndexIntervals, set.EstimatedRows, set.EstimatedPages, 0, set.EstimatedCost,
                set.Predicate, set.Index, Ranges: set.Ranges, IndexSet: set);
        foreach (var generic in KeySetShape.UnknownCandidates(table, tree, filter, storage)) yield return generic;
        yield return new(AccessKind.Full, table.RowCount, tree.NodeCount, 0, ScanCost(table.RowCount, tree.NodeCount, filter), Scan: new());
    }
    internal async ValueTask Prime(CatalogTable table, StorageTree tree, QueryStorage storage, Meter meter, IReadOnlySet<int>? touched, CancellationToken token)
    {
        if (IndexSet is not null) return;
        if (Btree is not null)
        {
            if (!Btree.Scan.Empty) meter.Charge(Btree.Tree.CountRangeNodes(Btree.Scan.Lower, Btree.Scan.LowerInclusive, Btree.Scan.Upper, Btree.Scan.UpperInclusive));
        }
        else if (Gin is not null)
        {
            if (Gin.Fallback) await ChargeRange(tree, new(), meter, touched, token).ConfigureAwait(false);
            else for (var i = 0; i < Gin.Arms.Length; i++) _ = await GinGather.Run(Gin.ArmTrees?[i] ?? Gin.Tree, Gin.Arms[i], meter, token).ConfigureAwait(false);
        }
        else if (Gist is not null)
        {
            if (Gist.Fallback) await ChargeRange(tree, new(), meter, touched, token).ConfigureAwait(false);
            else _ = await Gist.Probe(table, meter, token).ConfigureAwait(false);
        }
        else
        {
            if (Streaming && Ranges is not null) return;
            var ranges = Ranges ?? [Scan ?? new()];
            foreach (var range in ranges)
                await ChargeRange(tree, range, meter, touched, token).ConfigureAwait(false);
        }
        meter.Checkpoint(token);
    }
    private static async ValueTask ChargeRange(StorageTree tree, TableScan range, Meter meter, IReadOnlySet<int>? touched, CancellationToken token)
    {
        if (range.Empty) return;
        meter.Charge(await KeyIntervals.PointPagesAsync(tree, range, token).ConfigureAwait(false));
        if (tree.HasValueReadUnits(touched))
            await foreach (var record in tree.ScanRangeAsync(range.Lower, range.LowerInclusive, range.Upper, range.UpperInclusive, cancellationToken: token).ConfigureAwait(false))
                meter.Charge(tree.ValueReadUnits(record, touched));
    }
    internal async IAsyncEnumerable<SqlValue[]> Rows(CatalogTable table, StorageTree tree, QueryStorage storage, Meter meter,
        IReadOnlySet<int>? touched, [EnumeratorCancellation] CancellationToken token, bool reverse = false, HostScanBatch? hostBatch = null)
    {
        if (hostBatch is not null && Ranges is null && IndexSet is null && Btree is null && Gist is null && Gin is null)
        {
            SqlValue[]? failedRow = null; Exception? decodeFailure = null;
            async IAsyncEnumerable<SqlValue[]> UnmeteredRows()
            {
                await foreach (var record in Records(table, tree, storage, meter, touched, token, reverse, chargeRows: false).ConfigureAwait(false))
                {
                    SqlValue[] row;
                    try { row = tree.DecodeDeferredRow(table, record); }
                    catch (Exception error) { decodeFailure = error; row = failedRow = new SqlValue[0]; }
                    yield return row;
                    if (decodeFailure is not null) yield break;
                }
            }
            await foreach (var row in HostPullWindow.Read(UnmeteredRows(), hostBatch.Roots, meter, Costs.StorageRowRead,
                () => hostBatch.Remaining, token).ConfigureAwait(false))
            {
                meter.Charge(Costs.StorageRowRead); meter.Checkpoint(token);
                if (ReferenceEquals(row, failedRow)) System.Runtime.ExceptionServices.ExceptionDispatchInfo.Capture(decodeFailure!).Throw();
                yield return row;
            }
            yield break;
        }
        if (IndexSet is null && Btree is null && Gist is null && Gin is null && !tree.HasValueReadUnits())
        {
            var ranges = Ranges ?? [Scan ?? new()];
            if (!(Streaming && Ranges is not null))
            {
                meter.Checkpoint(token);
                foreach (var range in ranges)
                    if (!range.Empty) meter.Charge(await KeyIntervals.PointPagesAsync(tree, range, token).ConfigureAwait(false));
                meter.Checkpoint(token);
            }
            foreach (var range in reverse ? ranges.Reverse() : ranges)
            {
                if (range.Empty) continue;
                if (Streaming && Ranges is not null)
                    meter.Charge(await KeyIntervals.PointPagesAsync(tree, range, token).ConfigureAwait(false));
                // Keep the single-descent point path. General ranges cross an
                // async boundary only at leaves; each emitted row still owns
                // its values and observes cancellation before its row charge.
                if (KeyIntervals.Point(range))
                {
                    await foreach (var row in tree.ScanRangeRowsAsync(range.Lower, range.LowerInclusive, range.Upper, range.UpperInclusive, reverse, token).ConfigureAwait(false))
                    {
                        meter.Charge(Costs.StorageRowRead); meter.Checkpoint(token);
                        yield return row.DecodeFixed(table, tree);
                    }
                    continue;
                }
                await foreach (var chunk in tree.ScanRangeChunksAsync(range.Lower, range.LowerInclusive, range.Upper, range.UpperInclusive, reverse, token).ConfigureAwait(false))
                    for (var i = reverse ? chunk.Until - 1 : chunk.From; reverse ? i >= chunk.From : i < chunk.Until; i += reverse ? -1 : 1)
                    {
                        token.ThrowIfCancellationRequested();
                        meter.Charge(Costs.StorageRowRead); meter.Checkpoint(token);
                        yield return chunk.Row(i).DecodeFixed(table, tree);
                    }
            }
            yield break;
        }
        await foreach (var record in Records(table, tree, storage, meter, touched, token, reverse).ConfigureAwait(false))
            yield return tree.DecodeDeferredRow(table, record);
    }
    internal async IAsyncEnumerable<StorageRecord> Records(CatalogTable table, StorageTree tree, QueryStorage storage, Meter meter,
        IReadOnlySet<int>? touched, [EnumeratorCancellation] CancellationToken token, bool reverse = false, bool chargeRows = true)
    {
        if (IndexSet is not null)
        {
            await foreach (var record in IndexSet.Records(table, tree, storage.Catalog, meter, touched, Streaming || Ordered, token, Ordered && Backward).ConfigureAwait(false)) yield return record;
            yield break;
        }
        if (Btree is not null)
        {
            await foreach (var row in (Ordered ? Btree.OrderedRecords(table, tree, storage.Catalog, meter, touched, token, Backward) : Btree.Records(table, tree, storage.Catalog, meter, touched, token, reverse)).ConfigureAwait(false)) yield return row;
            yield break;
        }
        if (Gist is not null)
        {
            await foreach (var row in Gist.Records(table, tree, meter, touched, token, reverse).ConfigureAwait(false)) yield return row;
            yield break;
        }
        if (Gin is not null)
        {
            await foreach (var row in Gin.Records(tree, meter, touched, token, reverse).ConfigureAwait(false)) yield return row;
            yield break;
        }
        var ranges = Ranges ?? [Scan ?? new()];
        if (Streaming && Ranges is not null)
        {
            foreach (var range in reverse ? ranges.Reverse() : ranges)
            {
                if (range.Empty) continue;
                await ChargeRange(tree, range, meter, touched, token).ConfigureAwait(false);
                await foreach (var record in tree.ScanRangeAsync(range.Lower, range.LowerInclusive, range.Upper, range.UpperInclusive, reverse, token).ConfigureAwait(false))
                { meter.Charge(Costs.StorageRowRead); meter.Checkpoint(token); yield return record; }
            }
            yield break;
        }
        meter.Checkpoint(token);
        // All structural and touched-value units precede the first emitted row,
        // including for a disjoint interval set and a consumer that stops early.
        foreach (var range in ranges)
        {
            if (range.Empty) continue;
            meter.Charge(await KeyIntervals.PointPagesAsync(tree, range, token).ConfigureAwait(false));
            if (tree.HasValueReadUnits(touched))
                await foreach (var record in tree.ScanRangeAsync(range.Lower, range.LowerInclusive, range.Upper, range.UpperInclusive, cancellationToken: token).ConfigureAwait(false))
                    meter.Charge(tree.ValueReadUnits(record, touched));
        }
        meter.Checkpoint(token);
        foreach (var range in reverse ? ranges.Reverse() : ranges)
        {
            if (range.Empty) continue;
            await foreach (var record in tree.ScanRangeAsync(range.Lower, range.LowerInclusive, range.Upper, range.UpperInclusive, reverse, token).ConfigureAwait(false))
            { if (chargeRows) { meter.Charge(Costs.StorageRowRead); meter.Checkpoint(token); } yield return record; }
        }
    }
}
