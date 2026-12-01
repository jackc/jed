using System.Buffers.Binary;

namespace Jed;

internal sealed partial class StorageLeaf
{
    internal ReadOnlyMemory<byte> EncodedPage => encodedPage;
    internal int PayloadLength => U16(payload.Span, columnDirectory + schema.Columns.Length * 2);

    // Keep the leaf packed when an overwrite changes only fixed-width cells.
    // The untouched variable regions (including external pointers) are copied
    // verbatim; fixed regions are recoded by the same canonical kind 0/1/6
    // choice as EncodeRegion. Each result owns fresh bytes, so an older tree and
    // every cursor over it remain immutable.
    internal StorageLeaf? ReplaceFixed(int row, StorageRecord replacement, bool encrypted)
    {
        if (replacement.FreshChains?.Any(chain => chain is not null) == true || CompareKey(row, replacement.Key) != 0) return null;
        var regions = new byte[]?[schema.Columns.Length];
        var length = PayloadLength;
        for (var column = 0; column < schema.Columns.Length; column++)
        {
            var descriptor = schema.Columns[column];
            var value = replacement.Cells[column];
            if (descriptor.KeyOffset >= 0) continue;
            var existing = Cell(row, column);
            if (value is null ? existing is null : existing is { } prior && value.AsSpan().SequenceEqual(prior.Span)) continue;
            if (descriptor.Width == 0) return null;
            var region = EncodeFixedReplacement(row, column, value);
            regions[column] = region;
            length = checked(length - Region(column).Length + region.Length);
        }
        if (length > payload.Length) return null;
        var encoded = new byte[encodedPage.Length];
        encodedPage.Span[..16].CopyTo(encoded);
        payload.Span[..columnDirectory].CopyTo(encoded.AsSpan(16));
        var position = columnDirectory + (schema.Columns.Length + 1) * 2;
        BinaryPrimitives.WriteUInt16BigEndian(encoded.AsSpan(16 + columnDirectory), checked((ushort)position));
        for (var column = 0; column < schema.Columns.Length; column++)
        {
            var region = regions[column] is { } changed ? changed.AsSpan() : Region(column).Span;
            region.CopyTo(encoded.AsSpan(16 + position)); position += region.Length;
            BinaryPrimitives.WriteUInt16BigEndian(encoded.AsSpan(16 + columnDirectory + (column + 1) * 2), checked((ushort)position));
        }
        StorageFormat.SealPage(encoded);
        return new(encoded, schema, encrypted, verifyChecksum: true);
    }

    // An unchanged copy for a node written fresh with its content (the v56
    // catalog migration move). A decrypted page carries no checksum, so the
    // copy is resealed as every fresh page is before allocation.
    internal StorageLeaf FreshCopy(bool encrypted)
    {
        var encoded = encodedPage.ToArray(); StorageFormat.SealPage(encoded);
        return new(encoded, schema, encrypted, verifyChecksum: true);
    }

    private byte[] EncodeFixedReplacement(int edited, int column, byte[]? replacement)
    {
        var descriptor = schema.Columns[column];
        if (replacement is not null && replacement.Length != descriptor.Width) throw new ArgumentException("wrong fixed cell width");
        var cells = new byte[]?[Count];
        for (var i = 0; i < Count; i++) cells[i] = i == edited ? replacement : Cell(i, column)?.ToArray();
        return EncodeFixedRegion(descriptor, cells);
    }
}
