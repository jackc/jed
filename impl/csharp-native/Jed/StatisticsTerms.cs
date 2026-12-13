namespace Jed;

// Shared GIN term bytes, also used by ANALYZE without requiring an index.
internal static class StatisticsTerms
{
    internal static bool Eligible(SqlType type) => type == SqlType.Jsonb || type.Kind == SqlKind.Array && type.Element!.Host is not { IsNotComparable: true } && (type.Element!.Kind is
        SqlKind.Boolean or SqlKind.Date or SqlKind.Timestamp or SqlKind.Timestamptz or SqlKind.Time or SqlKind.I16 or SqlKind.I32 or SqlKind.I64 or
        SqlKind.F32 or SqlKind.F64 or SqlKind.Decimal or SqlKind.Text or SqlKind.Bpchar or SqlKind.Bytea or SqlKind.Uuid or SqlKind.Interval or
        SqlKind.Enum or SqlKind.Jsonb || type.Element.Kind == SqlKind.Composite && KeyableComposite(type.Element));
    // gin.md §3: every field, recursively, a key type (the composite PRIMARY KEY gate).
    private static bool KeyableComposite(SqlType type) => type.Fields.All(field => Keyable(field.Type));
    private static bool Keyable(SqlType type) => type.Kind switch
    {
        SqlKind.Unknown or SqlKind.Json or SqlKind.Jsonb or SqlKind.Jsonpath => false,
        SqlKind.Array => type.Element!.Kind != SqlKind.Composite && Keyable(type.Element),
        SqlKind.Composite => KeyableComposite(type),
        _ => true
    };
    internal static IEnumerable<byte[]> Extract(SqlValue value, int? typmod = null)
    {
        var terms = new SortedSet<byte[]>(StatisticsBytes.Instance);
        if (value.IsNull) return terms;
        if (value.Type.Kind == SqlKind.Jsonb) Json(value.AsJsonb(), true, terms);
        else foreach (var element in value.AsArray().Values)
        {
            if (element.IsNull) continue;
            // host-types.md §4: a host element's term is its class's (or its custom key's) term.
            var item = element.Type.Host is { } host ? host.CustomKey is { } key ? SqlValue.OwnedBytes(key(element.ByteSpan.ToArray())) : HostCarrier.Of(element, HostTypmods.UseClass(host, typmod)) : element;
            byte[] term;
            if (item.Type == SqlType.Text) term = Escape(Prefix(TextEncoding.Utf8.GetBytes(item.AsText())));
            else if (item.Type.Kind == SqlKind.Bpchar) term = Escape(Prefix(TextEncoding.Utf8.GetBytes(item.ComparableText())));
            else if (item.Type == SqlType.Bytea) term = Escape(Prefix(item.ByteSpan));
            else if (item.Type.Kind == SqlKind.Jsonb) term = Prefix(JsonbKey(item.AsJsonb())).ToArray();
            else { term = KeyEncoding.Encode(item); if (item.Type.Kind is SqlKind.Decimal or SqlKind.Enum or SqlKind.Composite) term = Prefix(term).ToArray(); }
            terms.Add(term);
        }
        return terms;
    }
    // encoding.md §2.13 jsonb-order-preserving, exercised as the jsonb[] GIN element term (gin.md §4.6).
    internal static byte[] JsonbKey(SqlJsonNode root)
    {
        if (root.Kind == SqlJsonKind.Array && root.Elements.Count == 0) return [1];
        var writer = new WireWriter(); JsonbNode(writer, root); return writer.ToArray();
    }
    private static void JsonbNode(WireWriter writer, SqlJsonNode node)
    {
        switch (node.Kind)
        {
            case SqlJsonKind.Null: writer.Byte(2); break;
            case SqlJsonKind.String: writer.Byte(3); writer.Bytes(Escape(TextEncoding.Utf8.GetBytes(node.Text!))); break;
            case SqlJsonKind.Number: writer.Byte(4); writer.Bytes(KeyEncoding.Encode(SqlValue.StoredDecimal(node.Number!))); break;
            case SqlJsonKind.False: writer.Byte(5); break;
            case SqlJsonKind.True: writer.Byte(6); break;
            case SqlJsonKind.Array:
                writer.Byte(7); writer.U32((uint)node.Elements.Count);
                foreach (var element in node.Elements) JsonbNode(writer, element);
                break;
            case SqlJsonKind.Object:
                writer.Byte(8); writer.U32((uint)node.Members.Count);
                foreach (var member in node.Members) { writer.Bytes(Escape(TextEncoding.Utf8.GetBytes(member.Key))); JsonbNode(writer, member.Value); }
                break;
        }
    }
    internal static byte[] Scalar(SqlJsonNode scalar, bool arrayElement = true)
    {
        var terms = new SortedSet<byte[]>(StatisticsBytes.Instance); Json(scalar, arrayElement, terms);
        if (terms.Count != 1) throw new ArgumentException("GIN scalar term requires one scalar");
        return terms.Min!;
    }
    internal static byte[] HostTerm(byte[] term) => Escape(Prefix(term));
    private static ReadOnlySpan<byte> Prefix(ReadOnlySpan<byte> bytes) => bytes[..Math.Min(bytes.Length, StatisticsLimits.MaxValueBytes)];
    private static byte[] Escape(ReadOnlySpan<byte> bytes)
    {
        var writer = new WireWriter();
        foreach (var value in bytes) { writer.Byte(value); if (value == 0) writer.Byte(255); }
        writer.Byte(0); writer.Byte(1); return writer.ToArray();
    }
    private static void StringTerm(byte flag, ReadOnlySpan<byte> bytes, SortedSet<byte[]> terms)
    {
        var writer = new WireWriter(); writer.Byte((byte)(flag | (bytes.Length > StatisticsLimits.MaxValueBytes ? 16 : 0)));
        writer.Bytes(Escape(Prefix(bytes))); terms.Add(writer.ToArray());
    }
    private static void Json(SqlJsonNode node, bool arrayElement, SortedSet<byte[]> terms)
    {
        switch (node.Kind)
        {
            case SqlJsonKind.Null: terms.Add([2]); break;
            case SqlJsonKind.False: terms.Add([3, 0]); break;
            case SqlJsonKind.True: terms.Add([3, 1]); break;
            case SqlJsonKind.Number: StringTerm(4, KeyEncoding.Encode(SqlValue.StoredDecimal(node.Number!)), terms); break;
            case SqlJsonKind.String: StringTerm(arrayElement ? (byte)1 : (byte)5, TextEncoding.Utf8.GetBytes(node.Text!), terms); break;
            case SqlJsonKind.Array: foreach (var element in node.Elements) Json(element, true, terms); break;
            case SqlJsonKind.Object:
                foreach (var member in node.Members) { StringTerm(1, TextEncoding.Utf8.GetBytes(member.Key), terms); Json(member.Value, false, terms); }
                break;
        }
    }
}

internal sealed class StatisticsBytes : IComparer<byte[]>
{
    internal static readonly StatisticsBytes Instance = new();
    public int Compare(byte[]? left, byte[]? right) => left.AsSpan().SequenceCompareTo(right);
}
