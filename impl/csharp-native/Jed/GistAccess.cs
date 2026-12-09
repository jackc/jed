using System.Runtime.CompilerServices;

namespace Jed;

// A GiST bound (gist.md §5, §5.1, §5.2, §6): one component per key column, each a query, its
// strategy (0 overlap, 1 equality, 2 contains) and the WHERE conjunct it came from.
internal sealed record GistAccess(CatalogIndex Index, SqlValue[] Queries, byte[] Strategies, QueryStorage Storage, Resolved[] Terms, Resolved? Partial = null, string?[]? Symbols = null)
{
    internal Resolved Predicate => PredicatePlan.Combine(Terms)!;
    // An empty @> query leaves its column unconstrained; a bound with none left is the full scan.
    private bool Unconstrained(int i) => Strategies[i] == 2 && !Queries[i].IsNull && Queries[i].Type.Kind == SqlKind.Range && Queries[i].AsRange().IsEmpty;
    internal bool Fallback => Enumerable.Range(0, Queries.Length).All(Unconstrained);
    // Any NULL query, or an empty && query, gathers nothing.
    internal bool Nothing => Queries.Any(query => query.IsNull) || Enumerable.Range(0, Queries.Length).Any(i => Strategies[i] == 0 && Queries[i].Type.Kind == SqlKind.Range && Queries[i].AsRange().IsEmpty);
    internal static GistAccess? Select(CatalogTable table, Resolved? filter, QueryStorage storage, Meter meter)
    => Candidates(table, filter, storage, meter).FirstOrDefault();
    internal static IEnumerable<GistAccess> Candidates(CatalogTable table, Resolved? filter, QueryStorage storage, Meter meter)
    {
        if (filter is null) yield break;
        foreach (var index in (table.Indexes ?? []).OrderBy(item => item.Name, Utf8NameComparer.Instance))
        {
            if (!StatementExecution.IndexDependenciesUsable(index, storage.Catalog)) continue;
            if (index.Kind != 2 || index.Keys.Length == 0) continue;
            // gist.md §5.1: a partial index serves a read only when the WHERE implies its predicate.
            var partial = StatementExecution.ResolveIndexPredicate(table, index, storage.Catalog);
            if (partial is not null && !SecondaryAccess.Implies(filter, partial)) continue;
            if (index.Keys.Length == 1)
            {
                foreach (var (query, strategy, term, symbol) in Matches(table, index.Keys[0].Column, filter, meter))
                    yield return new(index, [query], [strategy], storage, [term], partial, [symbol]);
                continue;
            }
            // gist.md §5.2: every key column constrained, each by its first AND-chain conjunct.
            var queries = new SqlValue[index.Keys.Length]; var strategies = new byte[index.Keys.Length]; var terms = new Resolved[index.Keys.Length]; var symbols = new string?[index.Keys.Length];
            var complete = true;
            for (var i = 0; i < index.Keys.Length && complete; i++)
            {
                var first = Matches(table, index.Keys[i].Column, filter, meter).Take(1).ToArray();
                if (first.Length == 0) { complete = false; break; }
                (queries[i], strategies[i], terms[i], symbols[i]) = first[0];
            }
            if (complete) yield return new(index, queries, strategies, storage, terms, partial, symbols);
        }
    }
    private static IEnumerable<(SqlValue Query, byte Strategy, Resolved Term, string? Symbol)> Matches(CatalogTable table, int column, Resolved filter, Meter meter)
    {
        var type = table.Columns[column].Type.Type;
        foreach (var term in PredicatePlan.Conjuncts(filter))
        {
            if (term.Args.Length != 2) continue;
            // host-types.md §7.2: `col SYMBOL q` over one of the opclass's operators, col uncast on the left.
            if (type.Host?.GistOpclass is { } opclass)
            {
                if (term.Op != "host" || term.HostOperator is not { } symbol || term.Args[0] is not { Op: "column" } hostColumn || hostColumn.Slot != column) continue;
                var operand = term.Args[1];
                if (!operand.ParameterUnbound && !Evaluate.Constant(operand) || !opclass.Accelerates(symbol, operand.Type)) continue;
                SqlValue hostQuery;
                using (meter.SuppressCost()) hostQuery = operand.ParameterUnbound ? SqlValue.Null(operand.Type) : Evaluate.Expr(operand, meter);
                yield return (hostQuery, 4, term, symbol);
                continue;
            }
            var left = term.Args[0]; var right = term.Args[1]; var op = term.Op == "open_predicate" ? term.Text : term.Op;
            if (Evaluate.Constant(left) && right.Op == "column")
            { (left, right) = (right, left); op = op == "<@" ? "@>" : op == "@>" ? "<@" : op; }
            if (left.Op != "column" || left.Slot != column || !right.ParameterUnbound && !Evaluate.Constant(right)) continue;
            SqlValue query;
            using (meter.SuppressCost()) query = right.ParameterUnbound ? SqlValue.Null(right.Type) : Evaluate.Expr(right, meter);
            if (type.Kind == SqlKind.Range)
            {
                if (op is not ("&&" or "@>")) continue;
                yield return (query, op == "&&" ? (byte)0 : (byte)2, term, null);
            }
            if (op == "=" && right.Type == type) yield return (query, 1, term, null);
        }
    }
    internal async IAsyncEnumerable<SqlValue[]> Rows(CatalogTable table, StorageTree primary, Meter meter,
        IReadOnlySet<int>? touched, [EnumeratorCancellation] CancellationToken token, bool reverse = false)
    {
        await foreach (var record in Records(table, primary, meter, touched, token, reverse).ConfigureAwait(false))
            yield return primary.DecodeDeferredRow(table, record);
    }
    internal async IAsyncEnumerable<StorageRecord> Records(CatalogTable table, StorageTree primary, Meter meter,
        IReadOnlySet<int>? touched, [EnumeratorCancellation] CancellationToken token, bool reverse = false)
    {
        if (Fallback)
        {
            var full = new AccessPlan(AccessKind.Full, table.RowCount, primary.NodeCount, 0, 0, Scan: new());
            await foreach (var record in full.Records(table, primary, Storage, meter, touched, token, reverse).ConfigureAwait(false)) yield return record;
            yield break;
        }
        var keys = await Probe(table, meter, token).ConfigureAwait(false);
        foreach (var key in reverse ? keys.Reverse() : keys)
        {
            meter.Charge(primary.Height + Costs.IndexFetch); meter.Checkpoint(token);
            var row = await primary.FindAsync(key, token).ConfigureAwait(false) ?? throw StorageFormat.Corrupt("GiST index names a missing row");
            meter.Charge(primary.ValueReadUnits(row, touched)); meter.Charge(Costs.StorageRowRead); meter.Checkpoint(token);
            yield return row;
        }
    }
    // The candidate storage keys in storage-key order; none for a bound that gathers nothing.
    internal async ValueTask<byte[][]> Probe(CatalogTable table, Meter meter, CancellationToken token)
    {
        if (Nothing) return [];
        var queries = new SqlValue[Queries.Length]; var strategies = new byte[Queries.Length];
        for (var i = 0; i < queries.Length; i++)
        {
            // host-types.md §13: a probe the use's class cannot hold matches nothing.
            var use = table.Columns[Index.Keys[i].Column].Type;
            if (!AccessConstant.Fits(Queries[i], use)) return [];
            queries[i] = GistBounds.Carrier(Queries[i], use); strategies[i] = Unconstrained(i) ? (byte)3 : Strategies[i];
        }
        var gist = await Storage.Database.GistAsync(table, Index, Storage.Pending, Storage.Snapshot, token).ConfigureAwait(false);
        return gist.Probe(queries, strategies, meter, Symbols);
    }
}
