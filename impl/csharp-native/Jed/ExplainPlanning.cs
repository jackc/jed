namespace Jed;

internal sealed record ExplainStages(ExplainNode Root, ExplainNode? Filter = null, ExplainNode? Aggregate = null,
    ExplainNode? Window = null, ExplainNode? Sort = null, ExplainNode? Distinct = null, ExplainNode? Limit = null);

internal static class ExplainPlanning
{
    internal static PreparedRelation Attach(PreparedRelation relation, ExplainNode node, Meter meter) => relation with
    {
        Plan = node,
        Rows = ExplainObservation.Rows(relation.Rows, node, meter, meter.Cancellation, inclusive: true)
    };
    internal static PreparedRelation Wrapper(PreparedRelation relation, string label, Meter meter)
    {
        if (meter.Explain is null) return relation;
        var child = relation.Plan ?? throw new InvalidOperationException("missing child EXPLAIN plan");
        var wrapped = Attach(relation, new(label, "-", child.EstimatedRows, child.EstimatedCost, child), meter);
        return wrapped with
        {
            PushFilter = relation.PushFilter is null ? null : predicate =>
            {
                var pushed = relation.PushFilter(predicate);
                return (Wrapper(pushed.Relation, label, meter), pushed.Residual);
            },
            WithTouched = relation.WithTouched is null ? null : mask => Wrapper(relation.WithTouched(mask), label, meter)
        };
    }
    internal static PreparedRelation CteReference(PreparedRelation relation, ExplainCte definition, Meter meter)
    {
        var body = relation.Plan ?? definition.Body;
        if (definition.Materialized)
        {
            PreparedRelation Scan(Resolved? filter)
            {
                var rows = filter is null ? body.EstimatedRows : Estimate.Rows(body.EstimatedRows, filter);
                var cost = Estimate.Add(body.EstimatedRows, Estimate.Multiply(body.EstimatedRows, filter is null ? 0 : Expressions([filter])));
                var source = relation with { Rows = filter is null ? relation.Rows : PredicatePlan.Rows(relation.Rows, filter, meter, meter.Cancellation, relation.MemoryOutput), EstimatedRows = rows };
                var scan = Attach(source, new("CTE Scan " + definition.Name, filter is null ? "-" : meter.Explain!.Verbose ? Predicate(filter, true) : "filter:" + Predicate(filter, false), rows, cost), meter);
                return scan with { WithTouched = null, PushFilter = next => (Scan(PredicatePlan.Order(PredicatePlan.Combine(new[] { filter, next }.OfType<Resolved>()))), null) };
            }
            return Scan(null);
        }
        var wrapped = Attach(relation, new("CTE Scan " + definition.Name, "-", body.EstimatedRows,
            definition.Materialized ? body.EstimatedRows : body.EstimatedCost,
            definition.Materialized || definition.DefinitionVisible ? [] : [body]), meter);
        return wrapped with
        {
            PushFilter = relation.PushFilter is null ? null : predicate =>
            {
                var pushed = relation.PushFilter(predicate);
                return (CteReference(pushed.Relation, definition, meter), pushed.Residual);
            },
            WithTouched = relation.WithTouched is null ? null : mask => CteReference(relation.WithTouched(mask), definition, meter)
        };
    }
    internal static PreparedRelation Function(PreparedRelation relation, string name, Resolved[] arguments, Meter meter, long? hostCost = null)
    {
        var rows = relation.EstimatedRows ?? PlannerFacts.SrfRows;
        static Resolved Promoted(Resolved argument) => argument.Op == "promote" && argument.Type == SqlType.Decimal && argument.Args[0] is { Op: "constant", ParameterUnbound: false } constant
            ? new Resolved("constant", SqlType.Decimal, constant.Constant.IsNull ? SqlValue.Null(SqlType.Decimal) : SqlValue.Decimal(ExactDecimal.FromInt64(constant.Constant.AsInteger())), []) : argument;
        if (name == "generate_series") arguments = arguments.Select(Promoted).ToArray();
        if (name == "generate_series" && arguments.All(argument => argument.Op == "constant" && !argument.ParameterUnbound))
        {
            if (arguments.Any(argument => argument.Constant.IsNull)) rows = 0;
            else if (arguments[0].Type == SqlType.Decimal)
            {
                // estimator.md §7.2: the unscaled integers at the largest scale, when each fits i64.
                var decimals = arguments.Select(argument => argument.Constant.AsDecimal()).ToArray();
                var scale = decimals.Max(value => value.Scale);
                var unscaled = decimals.Select(value => Unscaled(value, scale)).ToArray();
                if (unscaled.All(value => value is not null))
                {
                    var start = unscaled[0]!.Value; var finish = unscaled[1]!.Value; var step = unscaled.Length > 2 ? unscaled[2]!.Value : Unscaled(ExactDecimal.FromInt64(1), scale) ?? 0;
                    rows = step == 0 || step > 0 && start > finish || step < 0 && start < finish ? 0 :
                        (long)Int128.Min(long.MaxValue, ((Int128)finish - start) / step + 1);
                }
            }
            else
            {
                var start = arguments[0].Constant.AsInteger(); var finish = arguments[1].Constant.AsInteger();
                var step = arguments.Length > 2 ? arguments[2].Constant.AsInteger() : 1;
                rows = step == 0 || step > 0 && start > finish || step < 0 && start < finish ? 0 :
                    (long)Int128.Min(long.MaxValue, ((Int128)finish - start) / step + 1);
            }
        }
        relation = relation with { EstimatedRows = rows };
        if (meter.Explain is null) return relation;
        var rowCost = Estimate.Add(1, hostCost ?? 0);
        return Attach(relation, new ExplainNode("SRF " + name, "-", rows, Estimate.Add(Estimate.Multiply(rows, rowCost), Expressions(arguments)))
            { SetRowCost = hostCost is null ? null : rowCost }, meter);
    }
    private static long? Unscaled(ExactDecimal value, int scale)
    {
        var text = value.ToString(); var negative = text.StartsWith('-'); if (negative) text = text[1..];
        var point = text.IndexOf('.'); var whole = point < 0 ? text : text[..point]; var fraction = point < 0 ? "" : text[(point + 1)..];
        var digits = whole + fraction.PadRight(scale, '0');
        return long.TryParse((negative ? "-" : "") + digits, System.Globalization.NumberStyles.AllowLeadingSign, System.Globalization.CultureInfo.InvariantCulture, out var result) ? result : null;
    }
    internal static long Expressions(IEnumerable<Resolved> values) => values.Aggregate(0L, (cost, value) => Estimate.Add(cost, Expression(value)));
    private static long Expression(Resolved value)
    {
        var cost = PredicatePlan.Nodes(value);
        foreach (var subquery in Subqueries(value).Where(cell => cell.IsCorrelated || cell.OrderEvaluation)) cost = Estimate.Add(cost, subquery.Plan?.EstimatedCost ?? 0);
        return cost;
    }
    private static IEnumerable<SubqueryCell> Subqueries(Resolved value)
    {
        if (value.Subquery is { } cell) yield return cell;
        foreach (var argument in value.Args) foreach (var nested in Subqueries(argument)) yield return nested;
    }
    internal static PreparedRelation Set(PreparedRelation relation, PreparedRelation left, PreparedRelation right, string operation, bool all, Meter meter)
    {
        var leftRows = left.EstimatedRows ?? PlannerFacts.SrfRows;
        var rightRows = right.EstimatedRows ?? PlannerFacts.SrfRows;
        var rows = Estimate.Add(leftRows, rightRows);
        if (!all) rows = Groups(rows, relation.Columns.Length);
        if (operation == "intersect") rows = Math.Min(rows, Math.Min(leftRows, rightRows));
        if (operation == "except") rows = Math.Min(rows, Estimate.Fraction(leftRows, "opaque"));
        relation = relation with { EstimatedRows = rows };
        if (meter.Explain is null) return relation;
        var a = left.Plan ?? throw new InvalidOperationException("missing left set plan");
        var b = right.Plan ?? throw new InvalidOperationException("missing right set plan");
        return Attach(relation, new(operation switch { "union" => "Union", "intersect" => "Intersect", _ => "Except" },
            all ? "all" : "distinct", rows, Estimate.Add(a.EstimatedCost, b.EstimatedCost), a, b), meter);
    }
    // A fixed hash chain's earlier join checkpoints include the
    // materialization of later build inputs, before their hash work.
    internal static void HashBuildInput(PreparedRelation left, PreparedRelation right, Meter meter, HashJoinPlan? hash)
    {
        if (meter.Explain?.Analyze == true && hash is not null && right.Plan is { } build)
            for (var prefix = left.Plan; prefix is { Label: "Hash Join", Children.Count: > 0 }; prefix = prefix.Children[0])
                prefix.Attribute(build.ActualCost);
    }

    internal static PreparedRelation Join(PreparedRelation relation, PreparedRelation left, PreparedRelation right,
        string kind, Resolved? predicate, HashJoinPlan? hash, IndexNestedLoop? inl, Meter meter, bool lateral = false)
    {
        if (meter.Explain is null) return relation;
        var a = left.Plan ?? throw new InvalidOperationException("missing left join plan");
        var b = right.Plan ?? throw new InvalidOperationException("missing right join plan");
        var product = Estimate.Multiply(a.EstimatedRows, b.EstimatedRows);
        var matches = hash?.Matches(left, right, predicate) ?? Estimate.JoinRows(left, right, predicate);
        var rows = matches;
        if (kind is "left" or "full") rows = Math.Max(rows, a.EstimatedRows);
        if (kind is "right" or "full") rows = Math.Max(rows, b.EstimatedRows);
        var work = Estimate.Multiply(product, predicate is null ? 0 : Expressions([predicate]));
        if (hash is not null) work = HashJoinPlan.Work(a.EstimatedRows, b.EstimatedRows, hash.Types, predicate, matches);
        if (inl is not null)
        {
            b = new(b.Label, b.Detail, b.EstimatedRows, b.EstimatedCost, b.Children.ToArray())
            {
                LogicalRows = b.LogicalRows, Table = b.Table, Catalog = b.Catalog,
                Access = b.Access, ScanHeight = b.ScanHeight
            };
            var generic = inl.GenericPredicate();
            var access = inl.PinnedAccess ?? AccessPlan.Select(inl.Source.Table, inl.Source.Tree, generic, inl.Source.Storage, meter);
            var innerRows = Estimate.Rows(inl.Source.Table, inl.Source.Storage.Catalog, inl.Source.Filter, access.EstimatedRows);
            rows = inl.EstimateRows(a.EstimatedRows, predicate, meter);
            if (kind == "left") rows = Math.Max(a.EstimatedRows, rows);
            var scanCost = Math.Max(0, access.EstimatedCost - Estimate.Multiply(access.EstimatedRows, generic is null ? 0 : PredicatePlan.Nodes(generic)));
            scanCost = Estimate.Add(scanCost, Estimate.Multiply(access.EstimatedRows, inl.Source.Filter is null ? 0 : Expressions([inl.Source.Filter])));
            b.EstimatedRows = Estimate.Multiply(a.EstimatedRows, innerRows);
            b.EstimatedCost = Estimate.Multiply(a.EstimatedRows, scanCost);
            if (b.Label.StartsWith("Scan ", StringComparison.Ordinal))
            {
                var touched = b.Detail.IndexOf("; touched=", StringComparison.Ordinal);
                var accessDetail = access.Kind switch
                {
                    AccessKind.Primary => "PK bound: " + Bound(access.Predicate, inl.Source.Table),
                    AccessKind.Btree => "Index bound: using " + access.Index!.Name,
                    AccessKind.Gist => "GiST bound: using " + access.Index!.Name,
                    AccessKind.Gin => "GIN bound: using " + (access.Gin?.Name ?? access.Index!.Name),
                    AccessKind.PrimaryIntervals => SetDetail(access, inl.Source.Table, generic, inl.Source.Storage.Catalog),
                    AccessKind.IndexIntervals => SetDetail(access, inl.Source.Table, generic, inl.Source.Storage.Catalog),
                    _ => "Full scan"
                };
                b.Detail = "Index-nested-loop " + accessDetail + (touched < 0 ? "" : b.Detail[touched..]);
            }
            inl.Observation = b;
            work = Estimate.Add(b.EstimatedCost, Estimate.Multiply(b.EstimatedRows, predicate is null ? 0 : Expressions([predicate])));
        }
        if (lateral)
        {
            ExplainNode Scale(ExplainNode node) => new(node.Label, node.Detail,
                Estimate.Multiply(node.EstimatedRows, a.EstimatedRows), Estimate.Multiply(node.EstimatedCost, a.EstimatedRows), node.Children.Select(Scale).ToArray())
            {
                LogicalRows = node.LogicalRows, Table = node.Table, Catalog = node.Catalog,
                Access = node.Access, ScanHeight = node.ScanHeight, SumChildren = false,
                HiddenActual = () => node.ActualCost, ObservationSource = node
            };
            b = Scale(b);
        }
        var cost = inl is null ? Estimate.Add(Estimate.Add(a.EstimatedCost, b.EstimatedCost), work) : Estimate.Add(a.EstimatedCost, work);
        var detail = kind + (hash is null ? "" : "; keys=" + hash.Types.Length);
        if (predicate is not null) detail += "; " + Predicate(predicate, meter.Explain.Verbose, "on");
        // INL bounds restrict delivered rows. A residual WHERE estimates its survivors
        // over the logical population, then caps that estimate at the delivered rows.
        var logical = inl is { PinnedAccess.Kind: AccessKind.Primary }
            ? inl.EstimateRows(a.LogicalRows, predicate, meter, logical: true) : rows;
        if (kind == "left") logical = Math.Max(a.LogicalRows, logical);
        return Attach(relation, new(hash is null ? "Nested Loop" : "Hash Join", detail, rows, cost, a, b) { LogicalRows = logical }, meter);
    }
    internal static long Groups(long rows, int keys)
    {
        long count = 1; for (var i = 0; i < keys; i++) count = Estimate.Multiply(count, PlannerFacts.DistinctValues);
        return Math.Min(rows, count);
    }
    private static long Groups(long rows, IEnumerable<Resolved> keys, ExplainNode input) =>
        Groups(rows, keys, input.Table, input.Catalog);
    internal static long Groups(long rows, IEnumerable<Resolved> keys, CatalogTable? table, Catalog? catalog)
    {
        long count = 1;
        foreach (var key in keys)
        {
            long distinct = PlannerFacts.DistinctValues;
            if (table is not null && catalog is not null && key.Op == "column" &&
                (uint)key.Slot < table.Columns.Length && ColumnStatistics.DistributionEligible(key.Type) &&
                StatisticsView.Find(catalog, table, key.Slot) is { } facts)
                distinct = Estimate.Add(facts.DistinctValues, facts.NullRows > 0 ? 1 : 0);
            count = Estimate.Multiply(count, distinct);
        }
        return Math.Min(rows, count);
    }
    internal static void Touched(ExplainNode? node, int count)
    {
        if (node is null || !node.Label.StartsWith("Scan ", StringComparison.Ordinal)) return;
        var parts = node.Detail.Split("; ").Where(part => !part.StartsWith("touched=", StringComparison.Ordinal)).ToList();
        if (count != 0) parts.Insert(1, "touched=" + count);
        node.Detail = string.Join("; ", parts);
    }
    internal static void ScanFilterSlots(ExplainNode? node, Resolved? filter, int offset, Meter meter)
    {
        if (meter.Explain?.Verbose != true || filter is null || node is null || !node.Label.StartsWith("Scan ", StringComparison.Ordinal)) return;
        var marker = node.Detail.IndexOf("; filter=", StringComparison.Ordinal);
        if (marker >= 0) node.Detail = node.Detail[..marker] + "; " + Predicate(PredicatePlan.Shift(filter, offset), true);
    }
    internal static string Predicate(Resolved filter, bool verbose, string kind = "filter") => verbose
        ? kind + "=" + ExplainExpression.Print(filter) : (kind == "filter" ? "" : kind + ":") + "conjuncts=" + PredicatePlan.Conjuncts(filter).Count();
    internal static ExplainNode Scan(CatalogTable table, AccessPlan access, Resolved? filter, IReadOnlySet<int> touched,
        bool pushed, Meter meter, Catalog? catalog = null, int height = 1)
    {
        var detail = access.Kind switch
        {
            AccessKind.Primary => "PK bound: " + Bound(access.Predicate, table),
            AccessKind.PrimaryIntervals => SetDetail(access, table, filter, catalog),
            AccessKind.Btree => access.Predicate is null ? access.Ordered && access.Index!.Predicate is null ? "Full scan" : "Index scan: using " + access.Index!.Name : "Index bound: using " + access.Index!.Name,
            AccessKind.IndexIntervals => SetDetail(access, table, filter, catalog),
            AccessKind.Gin => "GIN bound: using " + (access.Gin?.Name ?? access.Index!.Name),
            AccessKind.Gist => "GiST bound: using " + access.Index!.Name,
            _ when access.Nearest is { } nearest => "GiST nearest: using " + nearest.Index.Name,
            _ => "Full scan"
        };
        var referenced = touched.Count(slot => (uint)slot < table.Columns.Length);
        if (referenced != 0) detail += "; touched=" + referenced;
        var rows = access.EstimatedRows;
        var cost = Math.Max(0, access.EstimatedCost - Estimate.Multiply(rows, filter is null ? 0 : PredicatePlan.Nodes(filter)));
        if (pushed && filter is not null)
        {
            detail += "; " + Predicate(filter, meter.Explain!.Verbose, "filter").Replace("conjuncts=", "filter:conjuncts=", StringComparison.Ordinal);
            cost = Estimate.Add(cost, Estimate.Multiply(rows, Expressions([filter])));
            rows = Math.Min(rows, catalog is null ? Estimate.Rows(table.RowCount, filter) : Estimate.Rows(table, catalog, filter));
        }
        return new("Scan " + table.Name, detail, rows, cost) { LogicalRows = pushed ? catalog is null ? Estimate.Rows(table.RowCount, filter) : Estimate.Rows(table, catalog, filter) : table.RowCount, Table = table, Catalog = catalog, Access = access, ScanHeight = height };
    }
    private static string SetDetail(AccessPlan access, CatalogTable table, Resolved? filter, Catalog? catalog)
    {
        var keys = access.Index is not null && catalog is not null ? StatementExecution.ResolveIndexKeys(table, access.Index, catalog) :
            table.PrimaryKey.Select(slot => new Resolved("column", table.Columns[slot].Type.Type, default, [], Slot: slot)).ToArray();
        var shape = KeySetShape.Read(filter, keys);
        var consumed = shape?.Keys ?? keys;
        var names = string.Join(", ", consumed.Select(key => table.Columns[key.Slot].Name));
        var detail = access.Index is null ? "PK interval set: " + names : "Index interval set: using " + access.Index.Name + (consumed.Length > 1 ? " (" + names + ")" : "");
        detail += "; intervals=" + (shape?.Intervals ?? access.Ranges?.Length ?? 0);
        if (shape is { Arrays: > 0 }) detail += "; arrays=" + shape.Arrays;
        return detail;
    }
    private static string Bound(Resolved? expression, CatalogTable table)
    {
        if (expression is null) return "-";
        var bounds = new List<string>();
        foreach (var term in PredicatePlan.Conjuncts(expression).OrderBy(term =>
            term.Args.FirstOrDefault(argument => argument.Op == "column") is { } column ? Array.IndexOf(table.PrimaryKey, column.Slot) : int.MaxValue))
        {
            if (term.Args.Length != 2) continue;
            var left = term.Args[0]; var right = term.Args[1]; var operation = term.Op;
            if (left.Op != "column" && right.Op == "column")
            {
                (left, right) = (right, left);
                operation = operation switch { "<" => ">", "<=" => ">=", ">" => "<", ">=" => "<=", _ => operation };
            }
            if (left.Op == "column") bounds.Add(table.Columns[left.Slot].Name + " " + operation + " " + (right.ParameterIndex > 0 ? ExplainExpression.Print(right) : right.BoundSource ? "join" : right.Op == "outer" ? "outer" : right.Op == "constant" && !right.ParameterUnbound && (right.Constant.IsNull || right.Type.IsHost) ? "<value>" : ExplainExpression.Print(right)));
        }
        return bounds.Count == 0 ? "-" : string.Join(" and ", bounds);
    }
    internal static ExplainStages Select(SelectPlan plan, ExplainNode input, Meter meter)
    {
        var node = input; ExplainNode? filter = null, aggregate = null, window = null, sort = null, distinct = null, limit = null;
        long? deliveredGroups = null;
        if (input.SetRowCost is { } setCost && plan.Limit is { } take && plan.Group is null && !plan.Distinct &&
            plan.Order is not { Length: > 0 } && plan.Windows is null && plan.Filter is null)
        {
            input.EstimatedRows = Math.Min(input.EstimatedRows, take == 0 ? 0 : Estimate.Add(take, plan.Offset));
            input.EstimatedCost = Estimate.Multiply(input.EstimatedRows, setCost);
        }
        if (plan.Limit is { } bounded && plan.Group is null && (!plan.Distinct || plan.StreamDistinctOn is not null) && plan.Order is not { Length: > 0 } &&
            (plan.Windows is null || plan.WindowPrefix) && input.Access is { } access && input.EstimatedRows != 0)
        {
            var needed = bounded == 0 ? 0 : Estimate.Add(plan.Offset, bounded);
            var output = plan.Filter is null ? input.EstimatedRows : input.Table is { } table && input.Catalog is { } catalog
                ? Estimate.Rows(table, catalog, plan.Filter) : Estimate.Rows(input.LogicalRows, plan.Filter);
            var survivors = Math.Min(output, input.EstimatedRows);
            var pulled = Estimate.LimitPull(input.EstimatedRows, survivors, needed, plan.Filter is not null);
            if (plan.StreamDistinctOn is { } keys)
            {
                var groups = Groups(survivors, keys.Select(key => key.Expression), input);
                deliveredGroups = Math.Min(needed, groups);
                pulled = Estimate.DistinctPull(input.EstimatedRows, survivors, groups, needed, plan.Filter is not null);
            }
            var pages = pulled == 0 ? 0 : access.Kind is AccessKind.Full or AccessKind.Primary or AccessKind.PrimaryIntervals
                ? Math.Min(access.EstimatedPages, Math.Max(input.ScanHeight, pulled))
                : access is { Kind: AccessKind.Btree, Ordered: true, Btree: { Predicate: null } walk }
                ? Math.Min(Math.Max(pulled, walk.Tree.Height), walk.Tree.NodeCount)
                : access.EstimatedPages;
            var fetch = access.Kind is AccessKind.Btree or AccessKind.IndexIntervals or AccessKind.Gin or AccessKind.Gist ? input.ScanHeight + 1L + Costs.IndexFetch : 1;
            if (access.Nearest is { } nearest) fetch = Estimate.Add(fetch, Estimate.Add(Costs.IndexFetch, Expressions([nearest.Expression])));
            input.EstimatedRows = pulled;
            input.EstimatedCost = Estimate.Add(Estimate.Add(Estimate.Add(pages, access.EstimatedEntries), (access with { Streaming = true }).FetchCost(pulled)), Estimate.Multiply(pulled, fetch));
        }
        if (plan.Empty) foreach (var (_, child) in node.Traverse()) { child.EstimatedRows = 0; child.EstimatedCost = 0; child.LogicalRows = 0; }
        if (plan.Filter is { } predicate)
        {
            var rows = Math.Min(node.EstimatedRows, node.Table is { } table && node.Catalog is { } catalog ? Estimate.Rows(table, catalog, predicate) :
                node.JoinColumns is { } joinColumns && node.JoinCatalog is { } joinCatalog ? Estimate.JoinFilterRows(node.LogicalRows, predicate, joinColumns, joinCatalog) : Estimate.Rows(node.LogicalRows, predicate));
            filter = node = new("Filter", Predicate(predicate, meter.Explain!.Verbose) + (plan.Empty ? "; contradiction" : ""), rows,
                Estimate.Add(Uncorrelated([predicate]), Estimate.Add(node.EstimatedCost, Estimate.Multiply(node.EstimatedRows, Expressions([predicate])))), node);
            var hidden = Subqueries(predicate).Where(cell => !cell.IsCorrelated && cell.KeyBound).Distinct().ToArray();
            filter.HiddenActual = () => hidden.Aggregate(0L, (cost, cell) => Estimate.Add(cost, cell.Plan?.ActualCost ?? 0));
        }
        if (plan.Group is { } group)
        {
            static IEnumerable<Resolved> Arguments(AggregatePlan value)
            {
                if (value.Argument is { } argument) yield return argument;
                foreach (var extra in value.Extra ?? []) yield return extra;
            }
            var rows = group.Keys.Length == 0 ? 1 : Groups(node.EstimatedRows, group.Keys, input);
            var cost = Estimate.Add(node.EstimatedCost, Estimate.Multiply(node.EstimatedRows, Estimate.Add(group.Aggregates.Length,
                Expressions(group.Keys.Concat(group.Aggregates.SelectMany(Arguments))))));
            var detail = "groups=" + group.Keys.Length + " aggs=" + group.Aggregates.Length;
            if (group.Sets is { Length: > 1 } sets)
            {
                rows = Estimate.Multiply(rows, sets.Length);
                detail += "; sets=" + sets.Length;
            }
            if (group.Having is { } having)
            {
                detail += "; " + Predicate(having, meter.Explain!.Verbose, "having");
                cost = Estimate.Add(cost, Estimate.Multiply(rows, Expressions([having]))); rows = Estimate.Rows(rows, having);
            }
            aggregate = node = new("Aggregate", detail, rows, cost, node);
        }
        if (plan.Windows is { } windows)
            window = node = new("Window", "funcs=" + windows.Plans.Length, node.EstimatedRows,
                Estimate.Add(node.EstimatedCost, Estimate.Multiply(node.EstimatedRows, windows.Plans.Aggregate(0L, (cost, plan) => Estimate.Add(cost, Estimate.Add(1, plan.Routine?.Cost ?? 0))))), node);
        if (plan.Distinct && plan.DistinctOnCount == 0)
            distinct = node = new("Distinct", "-", Groups(node.EstimatedRows, plan.Projections.Select(projection => projection.Expression), input),
                Estimate.Add(node.EstimatedCost, Estimate.Multiply(node.EstimatedRows, Expressions(plan.Projections.Select(projection => projection.Expression)))), node);
        if (plan.Order is { Length: > 0 } order)
        {
            var detail = "keys=" + order.Length;
            if (plan.Limit is { } top && !plan.Distinct && plan.Group is null && plan.Windows is null && plan.ChargeRows &&
                (top == 0 || top <= long.MaxValue - plan.Offset) && (plan.Spill is null || plan.Spill.TopK(plan))) detail += ", top-k=" + (top == 0 ? 0 : top + plan.Offset);
            sort = node = new("Sort", detail, node.EstimatedRows, Estimate.Add(node.EstimatedCost,
                Estimate.Multiply(node.EstimatedRows, Expressions(order.Select(key => key.Expression)))), node);
        }
        if (plan.DistinctOnCount != 0)
            distinct = node = new("Distinct", "on=" + plan.DistinctOnCount, deliveredGroups ?? Groups(node.EstimatedRows, (plan.StreamDistinctOn ?? plan.Order ?? []).Take(plan.DistinctOnCount).Select(key => key.Expression), input), node.EstimatedCost, node);
        if (plan.Limit is not null || plan.Offset != 0)
        {
            var rows = Math.Max(0, node.EstimatedRows - plan.Offset);
            if (plan.Limit is { } maximum) rows = Math.Min(rows, maximum);
            var detail = plan.Limit is { } count ? "limit=" + count : "";
            if (plan.Offset != 0) detail += (detail.Length == 0 ? "" : " ") + "offset=" + plan.Offset;
            limit = node = new("Limit", detail, rows, node.EstimatedCost, node);
        }
        var projected = plan.Distinct && plan.DistinctOnCount == 0 ? 0 : Expressions(plan.Projections.Select(projection => projection.Expression));
        node.EstimatedCost = Estimate.Add(node.EstimatedCost, Estimate.Multiply(node.EstimatedRows, Estimate.Add(projected, plan.ChargeRows ? 1 : 0)));
        var expressions = plan.Projections.Select(projection => projection.Expression)
            .Concat(plan.Filter is null ? [] : [plan.Filter]).Concat((plan.Order ?? []).Select(key => key.Expression))
            .Concat(plan.Group?.Keys ?? []).Concat(plan.Group?.Aggregates.SelectMany(item => new[] { item.Argument }.OfType<Resolved>().Concat(item.Extra ?? [])) ?? [])
            .Concat(plan.Group?.Having is { } havingExpression ? [havingExpression] : []);
        node.EstimatedCost = Estimate.Add(node.EstimatedCost, Math.Max(0, Uncorrelated(expressions) - (plan.Filter is null ? 0 : Uncorrelated([plan.Filter]))));
        if (meter.Explain!.Verbose && node.Label is not ("Union" or "Intersect" or "Except")) node.Append("output=[" + string.Join(", ", plan.Projections.Select(projection => ExplainExpression.Print(projection.Expression))) + "]");
        return new(node, filter, aggregate, window, sort, distinct, limit);
    }
    internal static long Uncorrelated(IEnumerable<Resolved> expressions) => expressions.SelectMany(Subqueries).Where(cell => !cell.IsCorrelated && !cell.OrderEvaluation).Distinct()
        .Aggregate(0L, (cost, cell) => Estimate.Add(cost, cell.Plan?.EstimatedCost ?? 0));
}
