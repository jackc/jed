namespace Jed;

/// <summary>One label of an enum type and its immutable sort key (enum.md §3).</summary>
internal sealed class EnumLabel(string label, byte[] key)
{
    internal string Label { get; } = label;
    internal byte[] Key { get; } = key;
    internal int LabelBytes { get; } = TextEncoding.ByteCount(label);
    public override string ToString() => Label;
}

/// <summary>An enum type's label table, in sort-key (declaration) order.</summary>
internal sealed class EnumDefinition
{
    internal string Name { get; }
    internal EnumLabel[] Labels { get; }
    private readonly Dictionary<string, EnumLabel> byLabel;
    internal EnumDefinition(string name, EnumLabel[] labels)
    {
        Name = name; Labels = labels;
        byLabel = new(StringComparer.Ordinal);
        foreach (var label in labels) byLabel.TryAdd(label.Label, label);
    }
    internal EnumLabel? Find(string label) => byLabel.GetValueOrDefault(label);
    internal EnumLabel? FindKey(ReadOnlySpan<byte> key)
    {
        int low = 0, high = Labels.Length - 1;
        while (low <= high)
        {
            var mid = (low + high) >>> 1;
            var order = Labels[mid].Key.AsSpan().SequenceCompareTo(key);
            if (order == 0) return Labels[mid];
            if (order < 0) low = mid + 1; else high = mid - 1;
        }
        return null;
    }
    internal SqlValue Parse(string text) => Find(text) is { } label ? SqlValue.EnumValue(SqlType.Enum(this), label) :
        throw new SqlException(SqlStates.InvalidTextRepresentation, $"invalid input value for enum {Name}: \"{text}\"");

    internal const int MaxLabelBytes = 63;
    internal static void CheckLabel(string label)
    {
        if (TextEncoding.ByteCount(label) > MaxLabelBytes) throw new SqlException(SqlStates.InvalidName, $"invalid enum label \"{label}\"");
    }

    // enum.md §3: key_between and its helpers, a compatibility pin.
    internal static byte[] Between(byte[]? low, byte[]? high)
    {
        if (low is null && high is null) return [0x80];
        if (high is null) return After(low!);
        if (low is null) return Before(high);
        return Midpoint(low, high);
    }
    internal static byte[] After(ReadOnlySpan<byte> key)
    {
        if (key[0] < 0xFF) return [(byte)(key[0] + 1)];
        return [0xFF, .. key.Length > 1 ? After(key[1..]) : [0x80]];
    }
    internal static byte[] Before(ReadOnlySpan<byte> key)
    {
        if (key[0] >= 0x03) return [(byte)(key[0] - 1)];
        if (key[0] == 0x02) return [0x01, 0x80];
        return [0x01, .. Before(key[1..])];
    }
    internal static byte[] Midpoint(byte[] low, byte[] high)
    {
        byte Pad(int i) => i < low.Length ? low[i] : (byte)0x01;
        var n = 0;
        while (Pad(n) == high[n]) n++;
        int a = Pad(n), b = high[n];
        if (b - a >= 2) return [.. high.AsSpan(0, n), (byte)((a + b) / 2)];
        if (high.Length > n + 1) return high.AsSpan(0, n + 1).ToArray();
        return [.. high.AsSpan(0, n), (byte)a, .. n + 1 < low.Length ? After(low.AsSpan(n + 1)) : [0x80]];
    }
    internal static bool ValidKey(ReadOnlySpan<byte> key)
    {
        if (key.Length is < 1 or > 255 || key[^1] == 0x01) return false;
        foreach (var b in key) if (b == 0) return false;
        return true;
    }
}
