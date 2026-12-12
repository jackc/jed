namespace Jed;

internal static class IntervalMath
{
    // interval.md §5. Preserve PostgreSQL's order of operations, including both
    // micro-unit roundings. Dividing by the factor is distinct from using its reciprocal.
    internal static SqlInterval Scale(SqlInterval interval, double factor, bool divide)
    {
        if (divide && factor == 0) throw new SqlException(SqlStates.DivisionByZero, "division by zero");
        if (double.IsNaN(factor) || !divide && double.IsInfinity(factor)) throw TemporalValue.Overflow();
        double Apply(double value) => divide ? value / factor : value * factor;
        static double Quantize(double value) => Math.Round(value * 1e6) / 1e6;
        var months = Apply(interval.Months);
        var days = Apply(interval.Days);
        if (months < int.MinValue || months >= 2147483648d || days < int.MinValue || days >= 2147483648d)
            throw TemporalValue.Overflow();
        var monthDays = Quantize((months - (int)months) * 30);
        var seconds = Quantize((days - (int)days + (monthDays - (int)monthDays)) * 86400);
        var carry = (int)(seconds / 86400);
        var totalDays = (long)days + (int)monthDays + carry;
        seconds -= carry * 86400;
        var micros = Math.Round(Apply(interval.Micros) + seconds * 1e6);
        if (micros < long.MinValue || micros >= 9223372036854775808d ||
            (int)months == int.MinValue && totalDays == int.MinValue && micros == long.MinValue)
            throw TemporalValue.Overflow();
        return SqlInterval.Create((int)months, totalDays, (long)micros);
    }

    internal static SqlInterval Age(long first, long second, long? firstWall = null, long? secondWall = null)
    {
        if (TemporalValue.IsInfinite(first) || TemporalValue.IsInfinite(second)) throw TemporalValue.Overflow();
        var left = firstWall ?? first;
        var right = secondWall ?? second;
        var a = TemporalValue.CivilFromDays(TemporalValue.FloorDiv(left, TemporalValue.MicrosPerDay));
        var b = TemporalValue.CivilFromDays(TemporalValue.FloorDiv(right, TemporalValue.MicrosPerDay));
        var sign = first < second ? -1L : 1L;
        var years = (a.Year - b.Year) * sign;
        long months = (a.Month - b.Month) * sign, days = (a.Day - b.Day) * sign;
        var micros = (TemporalValue.FloorMod(left, TemporalValue.MicrosPerDay) - TemporalValue.FloorMod(right, TemporalValue.MicrosPerDay)) * sign;
        if (micros < 0) { micros += TemporalValue.MicrosPerDay; days--; }
        var earlier = sign < 0 ? a : b;
        while (days < 0) { days += TemporalValue.DaysInMonth(earlier.Year, earlier.Month); months--; }
        while (months < 0) { months += 12; years--; }
        return SqlInterval.Create((years * 12 + months) * sign, days * sign, micros * sign);
    }
}
