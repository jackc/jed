package org.jed;

/** PostgreSQL's interval_mul / interval_div, including both TSROUND steps (interval.md §5). */
final class IntervalScale {
    private IntervalScale() {}

    private static double round(double x) { return Math.rint(x * 1_000_000) / 1_000_000; }
    private static int whole(double x) {
        if (!(x >= -0x1p31 && x < 0x1p31)) throw Temporal.overflow();
        return (int)x;
    }

    static SqlInterval apply(SqlInterval value, double factor, boolean divide) {
        if (divide && factor == 0) throw new SqlException("22012", "division by zero");
        double months = divide ? value.months() / factor : value.months() * factor;
        double days = divide ? value.days() / factor : value.days() * factor;
        int m = whole(months), d = whole(days);
        double extraDays = round((months - m) * 30);
        double seconds = round((days - d + extraDays - (int)extraDays) * 86400);
        int carry = (int)(seconds / 86400);
        try {
            d = Math.addExact(Math.addExact(d, carry), (int)extraDays);
        } catch (ArithmeticException overflow) { throw Temporal.overflow(); }
        seconds -= carry * 86400;
        double micros = Math.rint((divide ? value.micros() / factor : value.micros() * factor) + seconds * 1_000_000);
        if (!(micros >= -0x1p63 && micros < 0x1p63)
            || m == Integer.MIN_VALUE && d == Integer.MIN_VALUE && micros == -0x1p63) throw Temporal.overflow();
        return new SqlInterval(m, d, (long)micros);
    }
}
