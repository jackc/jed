namespace Jed;

// Format v54: an integer fixed-width column chooses among the plain region
// (kind 0), base plus offsets (kind 1) and base plus offsets with up to 16
// whole-stored exceptions (kind 6), by the larger positive saving, kind 1 on a
// tie (format.md *Leaf node*). The choice needs only the 17 smallest and 17
// largest present values (as a multiset), so measuring stays linear.
internal readonly record struct IntegerLayout(byte Kind, ulong Base, int OffsetWidth, int Exceptions)
{
    internal ulong Range => OffsetWidth == 0 ? 0 : OffsetWidth == 8 ? ulong.MaxValue : (1UL << (OffsetWidth * 8)) - 1;
    // A present value stored whole by a kind 6 region.
    internal bool Excepts(ulong value) => Kind == 6 && (value < Base || value - Base > Range);
    internal long Size(int count, int width) => Kind switch
    {
        0 => 1L + (count + 7L) / 8 + (long)count * width,
        1 => 2L + (count + 7L) / 8 + width + (long)count * OffsetWidth,
        _ => 3L + (count + 7L) / 8 + width + (long)Exceptions * (width + 2) + (long)count * OffsetWidth
    };
}

internal sealed class IntegerExtremes
{
    private const int Keep = 17;
    private readonly ulong[] low = new ulong[Keep], high = new ulong[Keep];
    private readonly ulong[] all = new ulong[2 * Keep];
    private int lowCount, highCount;
    internal int Present { get; private set; }

    internal void Clear() { lowCount = highCount = 0; Present = 0; }

    internal void Add(ulong value)
    {
        if (Present < all.Length) all[Present] = value;
        Present++;
        // Ascending 17 smallest.
        if (lowCount < Keep || value < low[Keep - 1])
        {
            var at = Math.Min(lowCount, Keep - 1);
            while (at > 0 && low[at - 1] > value) { low[at] = low[at - 1]; at--; }
            low[at] = value; if (lowCount < Keep) lowCount++;
        }
        // Ascending 17 largest.
        if (highCount < Keep) { var at = highCount++; while (at > 0 && high[at - 1] > value) { high[at] = high[at - 1]; at--; } high[at] = value; }
        else if (value > high[0])
        {
            var at = 0;
            while (at + 1 < Keep && high[at + 1] < value) { high[at] = high[at + 1]; at++; }
            high[at] = value;
        }
    }

    internal IntegerLayout Choose(int count, int width)
    {
        ulong minimum = 0, maximum = 0;
        if (Present > 0) { minimum = low[0]; maximum = high[highCount - 1]; }
        var range = maximum - minimum;
        var kind1 = range == 0 ? 0 : range <= byte.MaxValue ? 1 : range <= ushort.MaxValue ? 2 : range <= uint.MaxValue ? 4 : 8;
        long saving1 = kind1 < width ? (long)count * (width - kind1) - (width + 1) : 0;
        if (saving1 < 0) saving1 = 0;
        long saving6 = 0; var best = default(IntegerLayout);
        if (Present > 0)
        {
            // With at most 34 present values every value is one of the extremes.
            ReadOnlySpan<ulong> sortedLow, sortedHigh;
            ulong[]? sorted = null;
            if (Present <= all.Length)
            {
                sorted = all[..Present]; Array.Sort(sorted);
                sortedLow = sorted; sortedHigh = sorted;
            }
            else { sortedLow = low.AsSpan(0, lowCount); sortedHigh = high.AsSpan(0, highCount); }
            long bestSize = long.MaxValue;
            foreach (var offsetWidth in (ReadOnlySpan<int>)[0, 1, 2, 4])
            {
                if (offsetWidth >= kind1 || offsetWidth >= width) break;
                var reach = offsetWidth == 0 ? 0UL : (1UL << (offsetWidth * 8)) - 1;
                for (var i = 0; i < Math.Min(Keep, sortedLow.Length); i++)
                {
                    if (i > 0 && sortedLow[i] == sortedLow[i - 1]) continue;
                    var baseValue = sortedLow[i]; var exceptions = i;
                    var top = baseValue > ulong.MaxValue - reach ? ulong.MaxValue : baseValue + reach;
                    for (var j = sortedHigh.Length - 1; j >= 0 && sortedHigh[j] > top; j--) exceptions++;
                    if (exceptions > 16) continue;
                    if (sorted is null && exceptions >= Keep) continue;
                    var size = (long)(exceptions + 1) * (width + 2) + (long)count * offsetWidth;
                    if (size < bestSize) { bestSize = size; best = new(6, baseValue, offsetWidth, exceptions); }
                }
            }
            if (best.Kind == 6)
            {
                saving6 = (long)count * (width - best.OffsetWidth) - (long)(best.Exceptions + 1) * (width + 2);
                if (saving6 < 0) saving6 = 0;
            }
        }
        if (saving1 == 0 && saving6 == 0) return new(0, 0, width, 0);
        if (saving6 > saving1) return best;
        return new(1, minimum, kind1, 0);
    }
}
