namespace Jed;

// WithEmpty (gin.md §2, format v64): the element terms plus the array_ops empty item, mode ANY; it has no term estimate.
internal sealed record GinQueryNode(bool All, byte[][] Terms, GinQueryNode[] Children, bool Unbound = false, bool Fallback = false, bool WithEmpty = false)
{
    // statistics.md §6.1: priced from term facts only when the operand is a plan-time value (a
    // constant, or an ARRAY[…] of constants); a ROW() constructor keeps the structural default.
    internal bool Priced { get; init; } = true;
    internal static GinQueryNode Empty { get; } = new(false, [], []);
    internal static GinQueryNode Make(bool all, IEnumerable<byte[]> terms, IEnumerable<GinQueryNode>? children = null)
    {
        var leaves = new SortedSet<byte[]>(terms, StatisticsBytes.Instance); var nested = new List<GinQueryNode>();
        foreach (var child in children ?? [])
            if (child.All == all) { leaves.UnionWith(child.Terms); nested.AddRange(child.Children); } else nested.Add(child);
        if (leaves.Count == 0 && nested.Count == 1) return nested[0];
        return new(all, leaves.ToArray(), nested.ToArray());
    }
    internal GinQueryNode Tagged(CatalogIndex index, int slot, bool array) => this with
    {
        Terms = Terms.Select(term => GinIndex.Tag(index, slot, array ? GinIndex.Element(term) : term))
            .Concat(WithEmpty ? [GinIndex.Tag(index, slot, [GinIndex.EmptyItem])] : []).ToArray(),
        Children = Children.Select(child => child.Tagged(index, slot, array)).ToArray()
    };
}

internal static class GinQuery
{
    internal static GinQueryNode[]? Match(Resolved filter, int column, TypeSpec use, Meter? meter = null)
    {
        var conjuncts = PredicatePlan.Conjuncts(filter).ToArray();
        foreach (var term in conjuncts) if (Single(term, column, use, meter, out var matched)) return matched is null ? null : [matched];
        foreach (var term in conjuncts)
        {
            var arms = Disjunction(term); if (arms is null) continue;
            var matches = new List<GinQueryNode>(); var valid = true;
            foreach (var arm in arms)
            {
                var found = false;
                foreach (var part in PredicatePlan.Conjuncts(arm))
                    if (Single(part, column, use, meter, out var match))
                    { found = true; if (match is null) valid = false; else matches.Add(match); break; }
                if (!found) valid = false;
                if (!valid) break;
            }
            if (valid) return matches.ToArray();
        }
        return null;
    }
    // gin.md §4.4: a column's first accelerable conjunct of the AND-chain, or null.
    internal static GinQueryNode? FirstSingle(Resolved filter, int column, TypeSpec use, Meter? meter = null)
    {
        foreach (var term in PredicatePlan.Conjuncts(filter)) if (Single(term, column, use, meter, out var matched)) return matched;
        return null;
    }
    // gin.md §6.3: the arms of the first OR conjunct whose every disjunct holds an accelerable conjunct on the column.
    internal static GinQueryNode[]? FirstDisjunction(Resolved filter, int column, TypeSpec use, Meter? meter = null)
    {
        foreach (var term in PredicatePlan.Conjuncts(filter))
        {
            var arms = Disjunction(term); if (arms is null) continue;
            var matches = new List<GinQueryNode>(); var valid = true;
            foreach (var arm in arms)
            {
                var match = ArmMatch(arm, column, use, meter);
                if (match is null) { valid = false; break; }
                matches.Add(match);
            }
            if (valid) return matches.ToArray();
        }
        return null;
    }
    // One disjunct's accelerable conjunct on a column (a disjunct may be an AND that contains one).
    internal static GinQueryNode? ArmMatch(Resolved arm, int column, TypeSpec use, Meter? meter = null)
    {
        foreach (var part in PredicatePlan.Conjuncts(arm))
            if (Single(part, column, use, meter, out var match)) return match;
        return null;
    }
    internal static IEnumerable<Resolved>? Disjunction(Resolved expression)
    {
        if (expression.Op == "in_list") return expression.Args.Skip(1).Select(value => new Resolved("=", SqlType.Boolean, default, [expression.Args[0], value]));
        if (expression.Op != "or") return null;
        IEnumerable<Resolved> Flatten(Resolved node)
        {
            if (node.Op == "or") foreach (var child in node.Args) foreach (var arm in Flatten(child)) yield return arm;
            else yield return node;
        }
        return Flatten(expression);
    }
    private static bool Single(Resolved expression, int column, TypeSpec use, Meter? meter, out GinQueryNode? result)
    {
        result = null;
        if (expression.Args.Length != 2) return false;
        var type = use.Type;
        var operation = expression.Op is "json_binary" or "json_path_binary" or "open_predicate" ? expression.Text : expression.Op;
        var operand = expression.Args[0]; var query = expression.Args[1];
        static Resolved Column(Resolved value) => value.Op == "promote" && value.Type.Kind == SqlKind.Array && value.Type.Element!.IsInteger() ? Column(value.Args[0]) : value;
        if (type.Host?.GinOpclass is { } gin)
        {
            if (expression.OperatorFacts is not { Function: { Strict: true, Volatility: not FunctionVolatility.Volatile } } op) return false;
            var reversed = operand.Op != "column" || operand.Slot != column;
            if (reversed) (operand, query) = (query, operand);
            var symbol = reversed ? op.Commutator : op.Symbol;
            if (symbol is null || operand.Op != "column" || operand.Slot != column ||
                !gin.Operators.Any(item => item.Symbol == symbol && item.Right == query.Type)) return false;
            if (query.ParameterUnbound) { result = new(false, [], [], Unbound: true); return true; }
            if (query.Op != "constant") return false;
            if (query.Constant.IsNull) { result = GinQueryNode.Empty; return true; }
            var extracted = gin.ExtractQuery(symbol, query.Constant);
            var fallback = extracted.Mode == HostGinMode.Everything || extracted.Mode == HostGinMode.All && extracted.Terms.Count == 0;
            result = GinQueryNode.Make(extracted.Mode == HostGinMode.All, extracted.Terms.Select(StatisticsTerms.HostTerm)) with { Priced = false, Fallback = fallback };
            return true;
        }
        if (expression.Op == "quantified" && expression.Text == "= any") { operation = "member"; (operand, query) = (query, operand); }
        else if (operation == "=" && Column(query).Op == "column" && Column(query).Slot == column || type == SqlType.Jsonb && operation == "<@")
        { (operand, query) = (query, operand); if (operation == "<@") operation = "@>"; }
        else if (type.Kind == SqlKind.Array && operation is "@>" or "<@" && Column(query).Op == "column" && Column(query).Slot == column)
        { (operand, query) = (query, operand); operation = operation == "@>" ? "<@" : "@>"; }
        operand = Column(operand);
        if (operand.Op != "column" || operand.Slot != column) return false;
        // A plan-time shape over an unknown value (a parameter or a marked subquery slot) is unbound.
        // gin.md §6: a correlated operand (outer columns, planned as unbound values) under pure operations.
        static bool Unknown(Resolved value) => value.ParameterUnbound ||
            value.Args.Any(Unknown) && Evaluate.Constant(value with { Args = [] }) && value.Args.All(arg => Unknown(arg) || Evaluate.Constant(arg));
        if (Unknown(query))
        {
            if (type.Kind == SqlKind.Array && operation is "@>" or "<@" or "&&" or "=" or "member" || type == SqlType.Jsonb && operation is "@>" or "?" or "?|" or "?&" or "@?" or "@@")
            { result = new(operation is not ("&&" or "?|" or "<@"), [], [], Unbound: true); return true; }
            return false;
        }
        if (!Value(query, out var value, meter)) return false;
        static bool Planned(Resolved node) => node.Op == "constant" || node.Op is "cast" or "promote" && Planned(node.Args[0]);
        var priced = Planned(query) || query.Op == "array" && query.Text != "nested" && query.Args.All(Planned);
        var matched = SingleValue(operation, value, use, out result);
        if (result is not null && !priced) result = result with { Priced = false };
        return matched;
    }
    private static bool SingleValue(string operation, SqlValue value, TypeSpec use, out GinQueryNode? result)
    {
        var type = use.Type;
        result = null;
        if (type.Kind == SqlKind.Array)
        {
            if (operation is not ("@>" or "<@" or "&&" or "=" or "member")) return false;
            if (value.IsNull) { result = GinQueryNode.Empty; return true; }
            var values = operation == "member" ? [value] : value.AsArray().Values.ToArray();
            // gin.md §4.6: an anonymous record whose fields are not the composite's field types gathers by the full scan.
            if (operation == "member" && type.Element!.Kind == SqlKind.Composite && !value.IsNull && value.Type.Kind == SqlKind.Composite && value.Type.Identity != type.Element.Identity
                && !RecordMatches(value, type.Element)) { result = new(false, [], [], Fallback: true); return true; }
            if (operation == "@>" && values.Any(item => item.IsNull)) { result = GinQueryNode.Empty; return true; }
            var converted = new List<SqlValue>();
            foreach (var item in values)
            {
                if (item.IsNull) continue;
                SqlValue cast;
                try { cast = Resolve.Cast(item, type.Element!); if (Evaluate.Compare(cast, item) != 0) throw Errors.Type("GIN term loses value"); }
                catch (SqlException)
                { if (operation is "&&" or "<@") continue; result = GinQueryNode.Empty; return true; }
                if (!AccessConstant.Fits(cast, use with { Type = type.Element! }))
                {
                    if (operation is "&&" or "<@") continue;
                    result = GinQueryNode.Empty; return true;
                }
                converted.Add(cast);
            }
            var terms = StatisticsTerms.Extract(SqlValue.Array(new(type.Element!, converted)), use.Typmod).ToArray();
            if (operation == "<@" || operation == "=" && values.Length == 0)
            { result = new(false, terms.Order(StatisticsBytes.Instance).ToArray(), [], WithEmpty: true); return true; }
            if (terms.Length == 0 && operation is "@>" or "=") { result = new(false, [], [], Fallback: true); return true; }
            result = GinQueryNode.Make(operation != "&&", terms); return true;
        }
        if (type != SqlType.Jsonb || operation is not ("@>" or "?" or "?|" or "?&" or "@?" or "@@")) return false;
        if (value.IsNull) { result = GinQueryNode.Empty; return true; }
        if (operation is "@?" or "@@") { result = GinJsonPath.Extract(value.AsJsonpath(), operation == "@@") ?? new(false, [], [], Fallback: true); return true; }
        var extracted = operation == "@>" ? StatisticsTerms.Extract(value) : operation == "?"
            ? StatisticsTerms.Extract(SqlValue.Jsonb(SqlJsonNode.String(value.AsText())))
            : value.AsArray().Values.Where(item => !item.IsNull).SelectMany(item => StatisticsTerms.Extract(SqlValue.Jsonb(SqlJsonNode.String(item.AsText()))));
        var list = extracted.ToArray();
        if (list.Length == 0 && operation is "@>" or "?&") { result = new(false, [], [], Fallback: true); return true; }
        result = GinQueryNode.Make(operation != "?|", list); return true;
    }
    private static bool RecordMatches(SqlValue record, SqlType composite)
    {
        var fields = record.AsComposite().Fields;
        if (fields.Count != composite.Fields.Count) return false;
        for (var i = 0; i < fields.Count; i++)
        {
            var field = fields[i]; var target = composite.Fields[i].Type;
            if (field.IsNull) continue;
            if (field.Type.IsInteger() && target.IsInteger())
            {
                var integer = field.AsInteger();
                var width = StoredValues.ScalarWidth(target);
                if (width == 2 && integer is < short.MinValue or > short.MaxValue || width == 4 && integer is < int.MinValue or > int.MaxValue) return false;
                continue;
            }
            if (field.Type.Kind != target.Kind) return false;
        }
        return true;
    }
    internal static bool Value(Resolved expression, out SqlValue value, Meter? meter = null)
    {
        value = default;
        if (expression.ParameterUnbound) return false;
        if (expression.Op == "constant") { value = expression.Constant; return true; }
        if (expression.Op is "cast" or "promote" && Value(expression.Args[0], out var original, meter))
        {
            try { value = Resolve.ApplyModifier(Resolve.Cast(original, expression.Type), expression.Target ?? new(expression.Type)); return true; }
            catch (SqlException) { return false; }
        }
        if (expression.Op != "array")
        {
            if (meter is null || !Evaluate.Constant(expression)) return false;
            try { using var unmetered = meter.SuppressCost(); value = Evaluate.Expr(expression, meter); return true; }
            catch (SqlException) { return false; }
        }
        var values = new SqlValue[expression.Args.Length];
        for (var i = 0; i < values.Length; i++) if (!Value(expression.Args[i], out values[i], meter)) return false;
        if (expression.Text != "nested") { value = SqlValue.Array(new(expression.Type.Element!, values)); return true; }
        if (values.Any(item => item.IsNull)) return false;
        var arrays = values.Select(item => item.AsArray()).ToArray();
        if (arrays.Length == 0 || arrays[0].Count == 0) { value = SqlValue.Array(new(expression.Type.Element!, [])); return true; }
        if (arrays.Any(array => !array.Dimensions.SequenceEqual(arrays[0].Dimensions) || !array.LowerBounds.SequenceEqual(arrays[0].LowerBounds))) return false;
        value = SqlValue.Array(new(expression.Type.Element!, arrays.SelectMany(array => array.Values), new[] { arrays.Length }.Concat(arrays[0].Dimensions), new[] { 1 }.Concat(arrays[0].LowerBounds))); return true;
    }
}
