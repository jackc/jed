namespace Jed;

// GiST bounds use the decodable range body or fixed-width scalar key brackets.
// Tuple bounds concatenate components; the catalog supplies each component type.
internal sealed record GistComponent(SqlValue? Range, byte[] Lower, byte[] Upper)
{
    // host-types.md §7: a host opclass component's bound bytes and its opclass.
    internal byte[]? Host { get; init; }
    internal HostGistOpclass? Opclass { get; init; }
}
internal sealed record GistBounds(GistComponent[] Components)
{
    internal static void ValidateType(SqlType type, TypeSpec? use = null)
    {
        // host-types.md §13: whether a host use takes the scalar `=` opclass is its class's question.
        if (type.Host is { } host)
        {
            if (host.GistOpclass is not null) return;
            var hostClass = use is null ? host.Class : HostCarrier.UseClass(use);
            if (hostClass.Kind == HostClassKind.Decimal) throw Errors.Unsupported("variable-width GiST key");
            if (!hostClass.FixedKey) throw new SqlException(SqlStates.UndefinedObject, $"no GiST operator class for {type.Name()}");
            return;
        }
        // gist.md §6 with the layout-classes §3 widening: the floats and interval take the scalar `=` opclass.
        if (type.Kind is SqlKind.Range or SqlKind.Boolean or SqlKind.I16 or SqlKind.I32 or SqlKind.I64 or SqlKind.Uuid or SqlKind.Date or SqlKind.Timestamp or SqlKind.Timestamptz or SqlKind.Time
            or SqlKind.F32 or SqlKind.F64 or SqlKind.Interval) return;
        if (type.Kind is SqlKind.Text or SqlKind.Bytea or SqlKind.Decimal) throw Errors.Unsupported("GiST scalar type is not supported");
        throw new SqlException(SqlStates.UndefinedObject, $"no GiST operator class for {type.Name()}");
    }
    internal static GistBounds? FromValues(SqlValue[] values, TypeSpec[] uses)
    {
        if (values.Any(value => value.IsNull)) return null;
        return new(values.Select((value, i) => value.Type.Kind == SqlKind.Range ? new GistComponent(value, [], [])
            : uses[i].Gist is { } opclass ? HostLeaf(value, opclass) : Scalar(Carrier(value, uses[i]))).ToArray());
    }
    // host-types.md §7.1: a host leaf bound is leaf_key(body); one past 1024 bytes is 54000.
    private static GistComponent HostLeaf(SqlValue value, HostGistOpclass opclass)
    {
        var bound = opclass.Leaf(value.Type.Host!.Class.IsBytes ? value.ByteSpan.ToArray() : KeyEncoding.Encode(HostCarrier.Of(value)));
        if (bound.Length > 1024) throw new SqlException(SqlStates.ProgramLimitExceeded, $"index row size {bound.Length} exceeds maximum 1024 for index");
        return new(null, [], []) { Host = bound, Opclass = opclass };
    }
    // A host value in its use's class (host-types.md §8); any other value as it is.
    internal static SqlValue Carrier(SqlValue value, TypeSpec use) =>
        !value.IsNull && value.Type.Host is { CustomKey: null, GistOpclass: null } && use.Type.Host is not null ? HostCarrier.Of(value, HostCarrier.UseClass(use)) : value;
    private static GistComponent Scalar(SqlValue value)
    {
        var key = KeyEncoding.Encode(value); return new(null, key, key);
    }
    internal byte[] Encode()
    {
        var writer = new WireWriter();
        foreach (var component in Components)
        {
            if (component.Range is { } range) OpenCodec.Write(writer, range, 0);
            else if (component.Host is { } host) { writer.U16(checked((ushort)host.Length)); writer.Bytes(host); }
            else { writer.U16(checked((ushort)component.Lower.Length)); writer.Bytes(component.Lower); writer.U16(checked((ushort)component.Upper.Length)); writer.Bytes(component.Upper); }
        }
        return writer.ToArray();
    }
    internal static GistBounds Decode(ReadOnlySpan<byte> bytes, TypeSpec[] types)
    {
        var reader = new WireReader(bytes); var components = new GistComponent[types.Length];
        for (var i = 0; i < types.Length; i++)
        {
            if (types[i].Type.Kind == SqlKind.Range) components[i] = new(OpenCodec.Read(ref reader, types[i].Type, 0), [], []);
            else if (types[i].Gist is { } opclass) components[i] = new(null, [], []) { Host = reader.Bytes(reader.U16()).ToArray(), Opclass = opclass };
            else
            {
                var lower = reader.Bytes(reader.U16()).ToArray(); var upper = reader.Bytes(reader.U16()).ToArray();
                var width = StoredValues.Width(types[i]);
                if (lower.Length != width || upper.Length != width || lower.AsSpan().SequenceCompareTo(upper) > 0) throw StorageFormat.Corrupt("invalid GiST scalar bracket");
                components[i] = new(null, lower, upper);
            }
        }
        reader.Finish(); return new(components);
    }
    internal GistBounds Union(GistBounds other)
    {
        var result = new GistComponent[Components.Length];
        for (var i = 0; i < result.Length; i++)
        {
            var a = Components[i]; var b = other.Components[i];
            result[i] = a.Range is { } range ? new(OpenFunctions.RangeSet("merge", range, b.Range!.Value), [], []) :
                a.Host is { } host ? new(null, [], []) { Host = a.Opclass!.Union(host, b.Host!), Opclass = a.Opclass } :
                new(null, Compare(a.Lower, b.Lower) <= 0 ? a.Lower : b.Lower, Compare(a.Upper, b.Upper) >= 0 ? a.Upper : b.Upper);
        }
        return new(result);
    }
    // Delete searches for an exact key. Native bounds may rule a subtree out
    // before an opclass is invoked. Opaque non-canonical unions cannot prune it.
    internal bool Covers(GistBounds other)
    {
        for (var i = 0; i < Components.Length; i++)
        {
            var cover = Components[i]; var leaf = other.Components[i];
            if (cover.Range is { } range)
            {
                if (!leaf.Range!.Value.AsRange().IsEmpty && !OpenFunctions.Predicate("@>", range, leaf.Range.Value).AsBoolean()) return false;
            }
            else if (cover.Host is null && (Compare(cover.Lower, leaf.Lower) > 0 || Compare(cover.Upper, leaf.Upper) < 0)) return false;
        }
        for (var i = 0; i < Components.Length; i++)
        {
            var cover = Components[i];
            if (cover.Host is { Length: > 0 } bytes && cover.Opclass is { CanonicalUnion: true } ops &&
                !ops.Union(bytes, other.Components[i].Host!).AsSpan().SequenceEqual(bytes)) return false;
        }
        return true;
    }
    internal int CompareTo(GistBounds other)
    {
        for (var i = 0; i < Components.Length; i++)
        {
            var a = Components[i]; var b = other.Components[i];
            var order = a.Range is { } range ? Evaluate.Compare(range, b.Range!.Value) : a.Host is { } host ? Compare(host, b.Host!) : Compare(a.Lower, b.Lower);
            if (order == 0 && a.Range is null && a.Host is null) order = Compare(a.Upper, b.Upper);
            if (order != 0) return order;
        }
        return 0;
    }
    // Strategies: 0 overlap, 1 equality, 2 contains (range or element), 3 any (unconstrained).
    internal bool Matches(SqlValue[] queries, byte[] strategies, bool leaf, string?[]? symbols = null, HostGistBoundTest?[]? tests = null)
    {
        for (var i = 0; i < Components.Length; i++)
        {
            // gist.md §5.2: strategy 3 leaves its column unconstrained (an empty @> component).
            if (strategies[i] == 3) continue;
            var query = queries[i]; if (query.IsNull) return false;
            var bound = Components[i];
            // host-types.md §7: strategy 4, the host opclass's consistent at every level.
            if (bound.Host is { } hostBound)
            {
                // A legacy empty interior bound covers its entire child.
                if (!leaf && hostBound.Length == 0) continue;
                if (strategies[i] == 5 ? tests?[i]?.Invoke(hostBound) == false : !bound.Opclass!.Consistent(hostBound, symbols![i]!, query)) return false;
                continue;
            }
            if (bound.Range is { } range)
            {
                if (strategies[i] == 1 && leaf)
                { if (Evaluate.Compare(range, query) != 0) return false; }
                else if (strategies[i] == 1 && query.AsRange().IsEmpty) { /* empty leaves may lie below any hull */ }
                else if (!OpenFunctions.Predicate(strategies[i] == 2 && (leaf || query.Type.Kind != SqlKind.Range) ? "@>" : "&&", range, query).AsBoolean()) return false;
            }
            else
            {
                var key = KeyEncoding.Encode(query);
                if (Compare(key, bound.Lower) < 0 || Compare(key, bound.Upper) > 0) return false;
            }
        }
        return true;
    }
    private static int Compare(byte[] a, byte[] b) => a.AsSpan().SequenceCompareTo(b);
}
