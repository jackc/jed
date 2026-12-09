package org.jed;

/** The blank-padded character type (spec/design/bpchar.md): padding, stripping and the length typmod. */
final class Bpchar {
    private Bpchar() {}

    /** Removes trailing U+0020 spaces only (§2). */
    static String strip(String value) {
        int end = value.length();
        while (end > 0 && value.charAt(end - 1) == ' ') end--;
        return end == value.length() ? value : value.substring(0, end);
    }

    /** §3 explicit cast: pad a shorter value, cut a longer one to n code points. */
    static String explicit(String value, int length) {
        if (length < 0) return value;
        int count = SqlText.length(value);
        if (count > length) return value.substring(0, value.offsetByCodePoints(0, length));
        return count == length ? value : value + " ".repeat(length - count);
    }

    /** §3 assignment: pad a shorter value; a longer one is 22001 unless every code point past n is a space. */
    static String assign(String value, int length, SqlType target) {
        if (length < 0) return value;
        int count = SqlText.length(value);
        if (count > length) {
            int cut = value.offsetByCodePoints(0, length);
            for (int i = cut; i < value.length(); i++) if (value.charAt(i) != ' ') throw new SqlException("22001", "value too long for type character(" + length + ")");
            return value.substring(0, cut);
        }
        return count == length ? value : value + " ".repeat(length - count);
    }
}
