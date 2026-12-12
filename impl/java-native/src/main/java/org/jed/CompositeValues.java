package org.jed;

import java.util.ArrayList;
import java.util.List;

/** Recursive record text I/O and the separate SQL and sorting comparisons. */
final class CompositeValues {
    private CompositeValues() {}
    static String render(SqlValue value, TimeZoneData.Zone zone) {
        StringBuilder out = new StringBuilder("(");
        List<SqlValue> fields = value.asComposite();
        for (int i = 0; i < fields.size(); i++) {
            if (i != 0) out.append(',');
            SqlValue field = fields.get(i); if (field.isNull()) continue;
            String text = field.type() == SqlType.BOOLEAN ? field.asBoolean() ? "t" : "f" : Temporal.renderValue(field, zone);
            boolean quote = text.isEmpty();
            for (int j = 0; j < text.length(); j++) if (",()\"\\".indexOf(text.charAt(j)) >= 0 || Character.isWhitespace(text.charAt(j))) quote = true;
            if (quote) out.append('"');
            for (int j = 0; j < text.length(); j++) { char c = text.charAt(j); if (quote && (c == '"' || c == '\\')) out.append(c); out.append(c); }
            if (quote) out.append('"');
        }
        return out.append(')').toString();
    }
    // record_in applies character typmods by assignment, even for a
    // literal cast. Check array elements as each token is consumed.
    static SqlValue field(String text, SqlType type, CostMeter meter) {
        if (type.kind() == SqlType.Kind.ARRAY) return SqlValue.ofArray(type, ArrayInput.recordField(text, type.element(), meter));
        if (type.isString() && type.maxLength() >= 0) return SqlCasts.assign(SqlValue.ofText(text), type, meter);
        return SqlCasts.literal(text, type, meter);
    }
    static SqlValue parse(String source, SqlType type, CostMeter meter) {
        String text = source.strip();
        if (text.length() < 2 || text.charAt(0) != '(' || text.charAt(text.length() - 1) != ')') throw malformed();
        var fields = new ArrayList<SqlValue>();
        if (text.length() == 2 && type.fields().isEmpty()) return SqlValue.ofComposite(type, fields);
        int p = 1;
        while (true) {
            StringBuilder token = new StringBuilder(); boolean quoted = false, anyQuote = false;
            while (p < text.length() - 1) {
                char c = text.charAt(p++);
                if (c == '\\') { if (p >= text.length() - 1) throw malformed(); token.append(text.charAt(p++)); }
                else if (c == '"') {
                    anyQuote = true;
                    if (quoted && p < text.length() - 1 && text.charAt(p) == '"') { token.append('"'); p++; }
                    else quoted = !quoted;
                } else if (!quoted && c == ',') { p--; break; }
                else if (!quoted && (c == '(' || c == ')')) throw malformed();
                else token.append(c);
            }
            if (quoted || fields.size() >= type.fields().size()) throw malformed();
            SqlType fieldType = type.fields().get(fields.size()).type();
            fields.add(token.isEmpty() && !anyQuote ? SqlValue.nullValue(fieldType) : field(token.toString(), fieldType, meter));
            if (p == text.length() - 1) break;
            p++;
        }
        if (fields.size() != type.fields().size()) throw malformed();
        return SqlValue.ofComposite(type, fields);
    }
    static SqlException malformed() { return new SqlException("22P02", "malformed record literal"); }
    static SqlException cannotCast() { return new SqlException("42846", "cannot cast composite value"); }
    static boolean allNull(SqlValue value) { return value.isNull() || value.asComposite().stream().allMatch(SqlValue::isNull); }
    static boolean allPresent(SqlValue value) { return !value.isNull() && value.asComposite().stream().noneMatch(SqlValue::isNull); }
    // float.md §6 converts all paired fields before the first comparison, including pairs with NULL.
    private static java.util.List<SqlValue> comparableFields(SqlValue row, SqlValue other) {
        var fields = row.asComposite();
        java.util.ArrayList<SqlValue> converted = null;
        for (int i = 0; i < fields.size(); i++) {
            SqlValue value = fields.get(i);
            if (value.type().isNumeric() && !value.type().isFloat() && other.asComposite().get(i).type().isFloat()) {
                if (converted == null) converted = new java.util.ArrayList<>(fields);
                converted.set(i, SqlCasts.cast(value, SqlType.F64));
            }
        }
        return converted == null ? fields : converted;
    }
    static int compare(SqlValue a, SqlValue b, CostMeter meter) {
        var left = comparableFields(a, b);
        var right = comparableFields(b, a);
        for (int i = 0; i < left.size(); i++) {
            SqlValue x = left.get(i), y = right.get(i);
            int order = x.isNull() ? y.isNull() ? 0 : 1 : y.isNull() ? -1 : ScalarPlan.compare(x, y, null);
            if (order != 0) return order;
        }
        return 0;
    }
    static SqlValue sqlCompare(String op, SqlValue a, SqlValue b, CostMeter meter) {
        boolean equality = op.equals("=") || op.equals("!=") || op.equals("<>");
        boolean unknown = false; int order = 0;
        var left = comparableFields(a, b);
        var right = comparableFields(b, a);
        for (int i = 0; i < left.size(); i++) {
            SqlValue x = left.get(i), y = right.get(i);
            if (x.isNull() || y.isNull()) { if (!equality) return SqlValue.nullValue(SqlType.BOOLEAN); unknown = true; continue; }
            if (x.type().isComposite()) {
                SqlValue equal = sqlCompare("=", x, y, meter);
                if (equality) {
                    if (equal.isNull()) { unknown = true; continue; }
                    if (!equal.asBoolean()) { order = 1; break; }
                    continue;
                }
                if (!equal.isNull() && equal.asBoolean()) continue;
                return sqlCompare(op, x, y, meter);
            }
            order = ScalarPlan.compare(x, y, null);
            if (order != 0) break;
        }
        if (order == 0 && unknown) return SqlValue.nullValue(SqlType.BOOLEAN);
        return SqlValue.ofBoolean(switch (op) { case "=" -> order == 0; case "!=", "<>" -> order != 0; case "<" -> order < 0; case ">" -> order > 0; case "<=" -> order <= 0; case ">=" -> order >= 0; default -> throw new AssertionError(op); });
    }
    static void chargeZones(SqlValue value, CostMeter meter) {
        if (value.isNull()) return;
        if (value.type().kind() == SqlType.Kind.TIMESTAMPTZ && !TemporalOps.infinite(value.asTimestamp())) { meter.charge(Costs.TIMEZONE); meter.guard(); }
        else if (value.type().kind() == SqlType.Kind.RANGE) { if (value.asRange().lower() != null) chargeZones(value.asRange().lower(), meter); if (value.asRange().upper() != null) chargeZones(value.asRange().upper(), meter); }
        else if (value.type().isComposite()) for (SqlValue field : value.asComposite()) chargeZones(field, meter);
        else if (value.type().kind() == SqlType.Kind.ARRAY) for (SqlValue item : value.asArray().elements()) chargeZones(item, meter);
    }
}
