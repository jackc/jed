using System.Globalization;

namespace Jed;

// The time type (time.md): i64 microseconds since midnight in 0 ..= 86 400 000 000.
internal static class TimeOfDay
{
    internal const long Day = TemporalValue.MicrosPerDay;

    // time.md §2: [date ' '] time [offset] [' ' era], or 'allballs'.
    internal static long Parse(string text)
    {
        text = TemporalInput.Trim(text);
        if (text.Equals("allballs", StringComparison.OrdinalIgnoreCase)) return 0;
        if (text.EndsWith(" bc", StringComparison.OrdinalIgnoreCase) || text.EndsWith(" ad", StringComparison.OrdinalIgnoreCase)) text = TemporalInput.Trim(text[..^3]);
        var space = text.IndexOf(' ');
        if (space >= 0)
        {
            var date = text[..space]; var at = 0;
            var year = Number(date, ref at); Expect(date, ref at, '-');
            var month = Number(date, ref at); Expect(date, ref at, '-');
            var day = Number(date, ref at);
            if (at != date.Length) throw TemporalValue.Invalid();
            if (year < 1 || year > 999_999) throw TemporalValue.Overflow();
            TemporalValue.ValidateCivil(year, month, day);
            text = text[(space + 1)..];
        }
        var position = 0;
        var hour = Number(text, ref position);
        Expect(text, ref position, ':');
        var minute = Number(text, ref position);
        long second = 0, micros = 0;
        if (position < text.Length && text[position] == ':')
        {
            position++;
            second = Number(text, ref position);
            if (position < text.Length && text[position] == '.')
            {
                position++;
                var start = position;
                while (position < text.Length && text[position] is >= '0' and <= '9') position++;
                if (position == start) throw TemporalValue.Invalid();
                for (var i = 0; i < 6; i++) micros = micros * 10 + (i < position - start ? text[start + i] - '0' : 0);
                if (position - start > 6 && text[start + 6] >= '5') micros++;
            }
        }
        if (position < text.Length)
        {
            var sign = text[position++];
            if (sign is not ('Z' or 'z'))
            {
                if (sign is not ('+' or '-')) throw TemporalValue.Invalid();
                var offsetHours = Number(text, ref position);
                long offsetMinutes = 0, offsetSeconds = 0;
                if (position < text.Length && text[position] == ':')
                {
                    position++;
                    offsetMinutes = Number(text, ref position);
                    if (position < text.Length && text[position] == ':') { position++; offsetSeconds = Number(text, ref position); }
                }
                if (position != text.Length) throw TemporalValue.Invalid();
                if (offsetHours > 15 || offsetMinutes > 59 || offsetSeconds > 59) throw TemporalValue.Overflow();
            }
        }
        if (position != text.Length) throw TemporalValue.Invalid();
        if (hour > 24 || hour == 24 && (minute != 0 || second != 0 || micros != 0) || minute > 59 || second > 59) throw TemporalValue.Overflow();
        return (hour * 3600 + minute * 60 + second) * TemporalValue.MicrosPerSecond + micros;
    }

    internal static string Render(long micros)
    {
        var seconds = micros / TemporalValue.MicrosPerSecond;
        var result = string.Create(CultureInfo.InvariantCulture, $"{seconds / 3600:D2}:{seconds / 60 % 60:D2}:{seconds % 60:D2}");
        if (micros % TemporalValue.MicrosPerSecond != 0) result += "." + (micros % TemporalValue.MicrosPerSecond).ToString("D6", CultureInfo.InvariantCulture).TrimEnd('0');
        return result;
    }

    // time.md §4: half up from midnight; may reach 24:00:00.
    internal static long Round(long micros, int precision)
    {
        if (precision >= 6) return micros;
        long scale = 1; for (var i = precision; i < 6; i++) scale *= 10;
        return (micros + scale / 2) / scale * scale;
    }

    internal static long Wrap(long micros) => TemporalValue.FloorMod(micros, Day);

    internal static SqlValue Checked(long micros) =>
        micros is < 0 or > Day ? throw new SqlException(SqlStates.DataCorrupted, "time value out of range") : SqlValue.Time(micros);

    private static long Number(string text, ref int position)
    {
        var start = position; long value = 0;
        while (position < text.Length && text[position] is >= '0' and <= '9')
        {
            var digit = text[position++] - '0';
            if (value > (long.MaxValue - digit) / 10) throw TemporalValue.Overflow();
            value = value * 10 + digit;
        }
        if (start == position) throw TemporalValue.Invalid();
        return value;
    }
    private static void Expect(string text, ref int position, char expected)
    {
        if (position == text.Length || text[position++] != expected) throw TemporalValue.Invalid();
    }
}
