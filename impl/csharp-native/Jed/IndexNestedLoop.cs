using System.Runtime.CompilerServices;

namespace Jed;

internal sealed record BaseRelationAccess(CatalogTable Table, StorageTree Tree, Resolved? Filter, QueryStorage Storage);

internal sealed record IndexNestedLoop(BaseRelationAccess Source, Resolved[] Bounds, int OuterWidth)
{
    internal AccessPlan? PinnedAccess { get; set; }
    internal Resolved? GenericPredicate() => PredicatePlan.Combine(Bounds.Select(Generic).Concat(Source.Filter is null ? [] : [Source.Filter]));
    private Resolved Generic(Resolved expression)
    {
        Resolved Placeholder() => new("constant", expression.Type, SqlValue.Null(expression.Type), [],
            Collation: expression.Collation, ParameterUnbound: true, BoundSource: true);
        if (expression.Op == "column")
            return expression.Slot >= OuterWidth ? expression with { Slot = expression.Slot - OuterWidth } : Placeholder();
        var arguments = expression.Args.Select(Generic).ToArray();
        // A promoted outer column still supplies a bound at probe time.
        return expression.Op is "promote" or "float_widen" && arguments is [{ ParameterUnbound: true, BoundSource: true }]
            ? Placeholder() : expression with { Args = arguments };
    }
    internal long EstimateRows(long outerRows, Resolved? predicate, Meter meter, bool logical = false)
    {
        var access = PinnedAccess ?? AccessPlan.Select(Source.Table, Source.Tree, GenericPredicate(), Source.Storage, meter);
        var inner = Estimate.Rows(Source.Table, Source.Storage.Catalog, Source.Filter, logical ? Source.Table.RowCount : access.EstimatedRows);
        var residual = predicate is null ? null : PredicatePlan.Combine(PredicatePlan.Conjuncts(predicate).Where(term => !Bounds.Any(bound => Resolve.Equivalent(bound, term))));
        return Estimate.Rows(Estimate.Multiply(outerRows, inner), residual);
    }
    internal static IndexNestedLoop? Select(PreparedRelation inner, int outerWidth, string kind, Resolved? predicate)
    {
        if (inner.BaseAccess is not { } source || kind is not ("inner" or "cross" or "left") || predicate is null) return null;
        var terms = new List<Resolved>(); var sibling = false;
        foreach (var term in PredicatePlan.Conjuncts(predicate))
        {
            if (term.Op is "host" or "=" && term.Args.Any(arg => arg.Type.Host?.GistOpclass is not null) &&
                PredicatePlan.Conjuncts(predicate).All(other => ReferenceEquals(other, term) || PredicatePlan.Safe(other)))
            {
                var generic = new IndexNestedLoop(source, [], outerWidth).Generic(term);
                foreach (var index in source.Table.Indexes ?? [])
                {
                    if (index.Kind != 2 || index.Keys.Length != 1 || !StatementExecution.IndexDependenciesUsable(index, source.Storage.Catalog) ||
                        index.Keys[0].GistType(source.Table).Gist is not { } opclass) continue;
                    var key = StatementExecution.ResolveIndexKeys(source.Table, index, source.Storage.Catalog)[0];
                    var found = false;
                    for (var i = 0; i < generic.Args.Length; i++)
                    {
                        if (!Resolve.Equivalent(generic.Args[i], key)) continue;
                        var probes = term.Args.Where((_, position) => position != i).ToArray();
                        if (!probes.Any(arg => SiblingOperand(arg, outerWidth)) ||
                            probes.Any(arg => !SiblingOperand(arg, outerWidth) && !Evaluate.Constant(arg))) continue;
                        if (term.Op == "=") found = opclass.Accelerates("=", probes[0].Type);
                        else if (term.HostFunction is { Strict: true, Volatility: not FunctionVolatility.Volatile } function)
                        {
                            if (term.HostOperator is null)
                                found = opclass.PredicateBounds.Any(p => function.Signature(p.Name, p.Arguments) && p.IndexedArguments.Contains(i));
                            else if ((i == 0 ? term.HostOperator : term.OperatorFacts?.Commutator) is { } symbol)
                                found = opclass.Accelerates(symbol, probes[0].Type);
                        }
                        if (found) break;
                    }
                    if (found) { terms.Add(term); sibling = true; break; }
                }
                if (terms.Contains(term)) continue;
            }
            if (term.Op == "open_predicate" && term.Args.Length == 2)
            {
                var generic = new IndexNestedLoop(source, [], outerWidth).Generic(term);
                foreach (var side in new[] { 0, 1 })
                {
                    if (!SiblingOperand(term.Args[1 - side], outerWidth) || PredicatePlan.Slots(term.Args[side]).Any(slot => slot < outerWidth)) continue;
                    var found = (source.Table.Indexes ?? []).Any(index => index.Kind == 2 && index.Keys.Length == 1 &&
                        index.Keys[0].Expression is not null && StatementExecution.IndexDependenciesUsable(index, source.Storage.Catalog) &&
                        Resolve.Equivalent(StatementExecution.ResolveIndexKeys(source.Table, index, source.Storage.Catalog)[0], generic.Args[side]));
                    if (found) { terms.Add(term); sibling = true; break; }
                }
            }
            if (term.Op is not ("=" or "<" or "<=" or ">" or ">=" or "open_predicate") || term.Args.Length != 2) continue;
            if (term.Op == "open_predicate" && term.Text is not ("&&" or "@>" or "<@")) continue;
            var a = term.Args[0]; var b = term.Args[1];
            if (a.Op != "column" || a.Slot < outerWidth) (a, b) = (b, a);
            if (a.Op != "column" || a.Slot < outerWidth || !source.Table.PrimaryKey.Contains(a.Slot - outerWidth) && !(source.Table.Indexes ?? []).Any(index => StatementExecution.IndexDependenciesUsable(index, source.Storage.Catalog) && index.Kind is 0 or 2 && index.Keys.Any(key => key.Expression is null && key.Column == a.Slot - outerWidth))) continue;
            if (b.Op != "constant" && (b.Op != "column" || b.Slot >= outerWidth)) continue;
            var column = source.Table.Columns[a.Slot - outerWidth];
            if (!TableAccess.Compatible(term, column)) continue;
            if (a.Type != b.Type && !(a.Type.IsFloat() && b.Type.IsFloat()) && !AccessConstant.NumericFamilies(a.Type, b.Type) && !(term.Op == "open_predicate" && a.Type.Kind == SqlKind.Range && a.Type.Element == b.Type)) continue;
            terms.Add(term);
            sibling |= b.Op == "column" && (source.Table.PrimaryKey.Length != 0 && a.Slot - outerWidth == source.Table.PrimaryKey[0] || (source.Table.Indexes ?? []).Any(index => StatementExecution.IndexDependenciesUsable(index, source.Storage.Catalog) && index.Kind is 0 or 2 && index.Keys.Length != 0 && index.Keys[0].Expression is null && index.Keys[0].Column == a.Slot - outerWidth));
        }
        var genericProbe = new IndexNestedLoop(source, [], outerWidth);
        Resolved probeGeneric(Resolved value) => genericProbe.Generic(value);
        foreach (var term in PredicatePlan.Conjuncts(predicate))
        {
            if (term.Args.Length != 2) continue;
            for (var side = 0; side < 2; side++)
            {
                var indexed = term.Args[side]; var query = term.Args[1 - side];
                if (indexed.Op != "column" || indexed.Slot < outerWidth || !SiblingOperand(query, outerWidth)) continue;
                var column = indexed.Slot - outerWidth;
                if (!(source.Table.Indexes ?? []).Any(index => StatementExecution.IndexDependenciesUsable(index, source.Storage.Catalog) && index.Kind == 1 && index.Keys.Any(key => key.Column == column))) continue;
                var args = term.Args.ToArray(); args[side] = indexed with { Slot = column };
                args[1 - side] = query.Op == "column" ? new("constant", query.Type, SqlValue.Null(query.Type), []) : probeGeneric(query);
                if (GinQuery.Match(term with { Args = args }, column, source.Table.Columns[column].Type) is null) continue;
                if (!terms.Contains(term)) terms.Add(term);
                sibling = true; break;
            }
        }
        var probe = new IndexNestedLoop(source, [], outerWidth);
        var keys = source.Table.PrimaryKey.Select(slot => new Resolved("column", source.Table.Columns[slot].Type.Type, default, [], Slot: slot))
            .Concat((source.Table.Indexes ?? []).Where(index => index.Kind == 0 && StatementExecution.IndexDependenciesUsable(index, source.Storage.Catalog))
                .SelectMany(index => StatementExecution.ResolveIndexKeys(source.Table, index, source.Storage.Catalog))).ToArray();
        foreach (var term in PredicatePlan.Conjuncts(predicate))
        {
            var generic = probe.Generic(term);
            if (!keys.Any(key => KeySetEstimate.Expand(generic, key) is not null)) continue;
            if (!terms.Contains(term)) terms.Add(term);
            sibling |= PredicatePlan.Slots(term).Any(slot => slot < outerWidth);
        }
        // A bare inner boolean conjunct rejects a null-extended LEFT row. Keep it
        // in the access predicate so it can prove a partial GiST index, leaving
        // the original ON and WHERE expressions in place for rechecks.
        if (sibling && terms.Any(PredicatePlan.HostGistTerm) && PredicatePlan.Safe(predicate))
            foreach (var term in PredicatePlan.Conjuncts(predicate))
                if (term.Op == "column" && term.Type == SqlType.Boolean && term.Slot >= outerWidth)
                    terms.Add(term);
        return sibling ? new(source, terms.ToArray(), outerWidth) : null;
    }

    // gin.md §6.1: a bare earlier-sibling column or, with query.gin_sibling_expression, a pure
    // expression over earlier-sibling columns (reading at least one), outer columns, literals and $N.
    private static bool SiblingOperand(Resolved query, int outerWidth)
    {
        var slots = PredicatePlan.Slots(query).ToArray();
        if (slots.Length == 0 || slots.Any(slot => slot >= outerWidth)) return false;
        static Resolved Fixed(Resolved value) => value.Op is "column" or "outer"
            ? new("constant", value.Type, SqlValue.Null(value.Type), [])
            : value with { Args = value.Args.Select(Fixed).ToArray() };
        return Evaluate.Constant(Fixed(query));
    }
    internal long EstimateWork(long outerRows, Resolved? residual, Meter meter)
    {
        var nodes = residual is null ? 0 : PredicatePlan.Nodes(residual);
        var sourceNodes = Source.Filter is null ? 0 : PredicatePlan.Nodes(Source.Filter);
        var best = AccessPlan.Inventory(Source.Table, Source.Tree, GenericPredicate(), Source.Storage, meter).Min(access =>
        {
            var fetch = access.Kind is AccessKind.Btree or AccessKind.IndexIntervals or AccessKind.Gin or AccessKind.Gist ? Source.Tree.Height + 1L + Costs.IndexFetch : 1;
            return Estimate.Add(Estimate.Add(Estimate.Add(access.EstimatedPages, access.EstimatedEntries), Estimate.Multiply(access.Fetches, Costs.IndexFetch)), Estimate.Multiply(access.EstimatedRows, fetch + nodes + sourceNodes));
        });
        return Estimate.Multiply(outerRows, best);
    }

    internal ExplainNode? Observation { get; set; }
    internal IAsyncEnumerable<SqlValue[]> Rows(SqlValue[] outer, Meter meter, CancellationToken cancellationToken)
    {
        var source = Read(outer, meter, cancellationToken);
        return Observation is null ? source : ExplainObservation.Rows(source, Observation, meter, cancellationToken, inclusive: true);
    }
    private IAsyncEnumerable<SqlValue[]> Read(SqlValue[] outer, Meter meter, CancellationToken cancellationToken)
    {
        if (PinnedAccess is { Kind: AccessKind.Primary } selected && Source.Filter is null &&
            Source.Table.PrimaryKey is [var key] && Bounds is [{ Op: "=", Args.Length: 2 } bound])
        {
            var inner = bound.Args[0]; var input = bound.Args[1];
            if (inner.Op != "column" || inner.Slot < OuterWidth) (inner, input) = (input, inner);
            if (inner.Op == "column" && inner.Slot == OuterWidth + key && input.Op == "column" &&
                input.Slot >= 0 && input.Slot < OuterWidth && input.Type == inner.Type &&
                inner.Type == Source.Table.Columns[key].Type.Type && TableAccess.Compatible(bound, Source.Table.Columns[key]))
                return ReadPoint(outer, input.Slot, key, selected, meter, cancellationToken);
        }
        return ReadGeneric(outer, meter, cancellationToken);
    }

    private async IAsyncEnumerable<SqlValue[]> ReadPoint(SqlValue[] outer, int slot, int keyColumn, AccessPlan selected, Meter meter,
        [EnumeratorCancellation] CancellationToken cancellationToken)
    {
        var value = await outer[slot].ResolveAsync(cancellationToken).ConfigureAwait(false);
        TableScan? scan = null;
        if (value.IsNull) scan = new(Empty: true);
        else
        {
            try
            {
                var key = KeyEncoding.Encode(value, collation: Source.Table.Columns[keyColumn].CollationData, use: Source.Table.Columns[keyColumn].Type);
                scan = new(key, true, key, true);
            }
            catch (SqlException) { } // Bounds drops an unencodable constraint; preserve its generic fallback.
        }
        var rows = scan is null ? ReadGeneric(outer, meter, cancellationToken) :
            (selected with { Scan = scan }).Rows(Source.Table, Source.Tree, Source.Storage, meter, null, cancellationToken);
        await foreach (var row in rows.ConfigureAwait(false)) yield return row;
    }

    internal async IAsyncEnumerable<SqlValue[]> ReadGeneric(SqlValue[] outer, Meter meter,
        [EnumeratorCancellation] CancellationToken cancellationToken)
    {
        async ValueTask<Resolved> Bind(Resolved expression)
        {
            if (expression.Op == "column") return expression.Slot >= OuterWidth ? expression with { Slot = expression.Slot - OuterWidth } :
                new("constant", expression.Type, await outer[expression.Slot].ResolveAsync(cancellationToken).ConfigureAwait(false), [], Collation: expression.Collation, BoundSource: true);
            if (expression.Args.Length == 0) return expression;
            var args = new Resolved[expression.Args.Length];
            for (var i = 0; i < args.Length; i++) args[i] = await Bind(expression.Args[i]).ConfigureAwait(false);
            return expression with { Args = args };
        }
        var terms = new List<Resolved>();
        foreach (var term in Bounds) terms.Add(await Bind(term).ConfigureAwait(false));
        var filter = PredicatePlan.Combine(terms.Concat(Source.Filter is null ? [] : [Source.Filter]));
        var selected = PinnedAccess ?? AccessPlan.Select(Source.Table, Source.Tree, GenericPredicate(), Source.Storage, meter);
        var access = AccessPlan.Rebind(selected, Source.Table, Source.Tree, filter, Source.Storage, meter);
        await foreach (var row in access.Rows(Source.Table, Source.Tree, Source.Storage, meter, null, cancellationToken).ConfigureAwait(false))
            if (await QueryExecution.KeepsAsync(Source.Filter, row, meter).ConfigureAwait(false)) yield return row;
    }
}
