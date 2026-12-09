package org.jed;

import java.util.Locale;

/** The time type (spec/design/time.md): microseconds since midnight, 0 ..= 24:00:00. */
final class TimeOfDay {
    private TimeOfDay() {}
    static final long DAY = Temporal.DAY_MICROS;

    static boolean valid(long micros) { return micros >= 0 && micros <= DAY; }

    /** §2: [date ' '] H:M[:S[.frac]] [offset] [' ' era], or allballs. 22007 malformed, 22008 out of range. */
    static long parse(String input) {
        String s = trim(input);
        String low = s.toLowerCase(Locale.ROOT);
        if (low.equals("allballs")) return 0;
        boolean bc = false;
        String b = s;
        if (low.endsWith(" bc")) { bc = true; b = trim(s.substring(0, s.length() - 3)); }
        else if (low.endsWith(" ad")) b = trim(s.substring(0, s.length() - 3));
        int[] at = {0};
        int j = 0;
        while (j < b.length() && digit(b.charAt(j))) j++;
        if (j > 0 && j < b.length() && b.charAt(j) == '-') {
            long year = number(b, at); expect(b, at, '-');
            long month = number(b, at); expect(b, at, '-');
            long day = number(b, at);
            if (at[0] < b.length() && b.charAt(at[0]) == ' ') at[0]++;
            else throw invalid();
            if (year < 1 || year > 999_999 || month < 1 || month > 12) throw Temporal.overflow();
            long astronomical = bc ? 1 - year : year;
            if (day < 1 || day > Temporal.monthDays(astronomical, (int) month)) throw Temporal.overflow();
        }
        long hour = number(b, at); expect(b, at, ':');
        long minute = number(b, at), second = 0, micro = 0;
        if (at[0] < b.length() && b.charAt(at[0]) == ':') {
            at[0]++;
            second = number(b, at);
            if (at[0] < b.length() && b.charAt(at[0]) == '.') { at[0]++; micro = fraction(b, at); }
        }
        if (at[0] < b.length()) {
            char c = b.charAt(at[0]);
            if (c == 'Z' || c == 'z') at[0]++;
            else if (c == '+' || c == '-') {
                at[0]++;
                long oh = number(b, at), om = 0, os = 0;
                if (at[0] < b.length() && b.charAt(at[0]) == ':') {
                    at[0]++; om = number(b, at);
                    if (at[0] < b.length() && b.charAt(at[0]) == ':') { at[0]++; os = number(b, at); }
                }
                if (oh > 15 || om > 59 || os > 59) throw Temporal.overflow();
            } else throw invalid();
        }
        if (at[0] != b.length()) throw invalid();
        boolean endOfDay = hour == 24 && minute == 0 && second == 0 && micro == 0;
        if (hour > 23 && !endOfDay || minute > 59 || second > 59) throw Temporal.overflow();
        return ((hour * 60 + minute) * 60 + second) * 1_000_000L + micro;
    }

    static String render(long micros) {
        long us = micros % 1_000_000, secs = micros / 1_000_000;
        StringBuilder out = new StringBuilder(15);
        pad(out, secs / 3600); out.append(':'); pad(out, secs / 60 % 60); out.append(':'); pad(out, secs % 60);
        if (us != 0) {
            String digits = Long.toString(us);
            digits = "0".repeat(6 - digits.length()) + digits;
            int end = digits.length();
            while (digits.charAt(end - 1) == '0') end--;
            out.append('.').append(digits, 0, end);
        }
        return out.toString();
    }

    /** §4: half up from midnight; may reach 24:00:00. */
    static long round(long micros, int precision) {
        if (precision >= 6) return micros;
        long scale = 1;
        for (int i = precision; i < 6; i++) scale *= 10;
        return (micros + scale / 2) / scale * scale;
    }

    static long add(long time, long span) { return Math.floorMod(time + Math.floorMod(span, DAY), DAY); }
    static long subtract(long time, long span) { return Math.floorMod(time - Math.floorMod(span, DAY), DAY); }
    static long ofDay(long wallMicros) { return Math.floorMod(wallMicros, DAY); }

    /** §8 make_time with PostgreSQL's float_time_overflows checks. */
    static long make(long hour, long minute, double seconds) {
        if (hour < 0 || hour > 24 || minute < 0 || minute > 59) throw outOfRange();
        double scaled = seconds * 1_000_000d;
        if (!Double.isFinite(scaled) || scaled < -1 || scaled > 60_000_001d) throw outOfRange();
        long micros = Decimal.fromDoubleExact(scaled).toLongRounded();
        if (micros < 0 || micros > 60_000_000L) throw outOfRange();
        long result = (hour * 60 + minute) * 60 * 1_000_000L + micros;
        if (result > DAY) throw outOfRange();
        return result;
    }
    private static SqlException outOfRange() { return new SqlException("22008", "time field value out of range"); }

    private static long fraction(String b, int[] at) {
        int start = at[0];
        while (at[0] < b.length() && digit(b.charAt(at[0]))) at[0]++;
        if (at[0] == start) throw invalid();
        long us = 0;
        for (int k = 0; k < 6; k++) { us *= 10; if (start + k < at[0]) us += b.charAt(start + k) - '0'; }
        if (at[0] - start > 6 && b.charAt(start + 6) >= '5') us++;
        return us;
    }
    private static long number(String b, int[] at) {
        int start = at[0];
        long value = 0;
        while (at[0] < b.length() && digit(b.charAt(at[0]))) {
            long next = value * 10 + (b.charAt(at[0]) - '0');
            if (next < value) throw new SqlException("22008", "numeric field too large");
            value = next; at[0]++;
        }
        if (at[0] == start) throw invalid();
        return value;
    }
    private static void expect(String b, int[] at, char c) { if (at[0] < b.length() && b.charAt(at[0]) == c) at[0]++; else throw invalid(); }
    private static boolean digit(char c) { return c >= '0' && c <= '9'; }
    private static boolean space(char c) { return c == ' ' || c == '\t' || c == '\n' || c == '\f' || c == '\r'; }
    private static String trim(String text) {
        int start = 0, end = text.length();
        while (start < end && space(text.charAt(start))) start++;
        while (end > start && space(text.charAt(end - 1))) end--;
        return text.substring(start, end);
    }
    private static void pad(StringBuilder out, long n) { if (n < 10) out.append('0'); out.append(n); }
    private static SqlException invalid() { return new SqlException("22007", "invalid input syntax for type time"); }
}
