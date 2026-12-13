using System.Globalization;

namespace Jed.HostExtensions;

public static partial class Layouts
{
    private static long InputNumber(string text)
    {
        var start = text.StartsWith('-') ? 1 : 0;
        if (text.Length <= start || text.AsSpan(start).IndexOfAnyExceptInRange('0', '9') >= 0)
            throw new InputError();
        if (!long.TryParse(text, NumberStyles.AllowLeadingSign, CultureInfo.InvariantCulture, out var value))
            throw Errors.Overflow();
        return value;
    }
    private static long Ticks(string text, int unit)
    {
        try { return checked(InputNumber(text) * unit); }
        catch (OverflowException) { throw Errors.Overflow(); }
    }
    private static long Zoned(HostInputContext context, string text)
    {
        if (text == "now")
        {
            var micros = context.TransactionMicros;
            return micros / 1000000 - (micros % 1000000 < 0 ? 1 : 0);
        }
        if (text.EndsWith(" coll", StringComparison.Ordinal))
        {
            _ = context.Collation;
            return InputNumber(text[..^5]);
        }
        if (!text.EndsWith(" local", StringComparison.Ordinal)) return InputNumber(text);
        var seconds = InputNumber(text[..^6]);
        try
        {
            var first = context.OffsetSeconds(checked(seconds * 1000000));
            var second = context.OffsetSeconds(checked((seconds - first) * 1000000));
            return seconds - second;
        }
        catch (OverflowException) { throw Errors.Overflow(); }
    }
}
