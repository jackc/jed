package org.jed;

import java.nio.file.Files;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.HexFormat;
import java.util.List;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/** The shared enum vectors (spec/encoding/enum.toml): key_between, CREATE's keys, and the three key encodings. */
public final class EnumVectorsTest {
    private static final HexFormat HEX = HexFormat.of();
    private static final Pattern CASE = Pattern.compile("\\{([^}]*)}");

    public static void main(String[] args) throws Exception {
        String text = Files.readString(Path.of(args.length == 0 ? "spec/encoding/enum.toml" : args[0]));
        int count = 0;
        for (String section : text.split("(?m)(?=^\\[\\[)")) {
            if (!section.startsWith("[[")) continue;
            String kind = section.substring(2, section.indexOf("]]"));
            switch (kind) {
                case "key_between" -> {
                    for (String entry : cases(section)) {
                        String lo = value(entry, "lo"), hi = value(entry, "hi");
                        byte[] key = EnumLabels.between(lo == null ? null : HEX.parseHex(lo), hi == null ? null : HEX.parseHex(hi));
                        check(HEX.formatHex(key).equals(value(entry, "key")), "key_between " + entry.strip());
                        count++;
                    }
                }
                case "create" -> {
                    int labels = Integer.parseInt(scalar(section, "labels"));
                    List<String> texts = new ArrayList<>(); for (int i = 0; i < labels; i++) texts.add("l" + i);
                    List<String> keys = new ArrayList<>(); for (EnumLabels.Label label : EnumLabels.create(texts).labels) keys.add(HEX.formatHex(label.key()));
                    List<String> all = strings(section, "keys");
                    if (!all.isEmpty()) check(keys.equals(all), "create keys for " + labels + " labels");
                    List<String> first = strings(section, "first"), last = strings(section, "last");
                    if (!first.isEmpty()) check(keys.subList(0, first.size()).equals(first), "create first keys");
                    if (!last.isEmpty()) check(keys.subList(keys.size() - last.size(), keys.size()).equals(last), "create last keys");
                    count++;
                }
                case "bare", "nullable", "descending" -> {
                    boolean nullable = !kind.equals("bare"), descending = kind.equals("descending");
                    byte[] previous = null;
                    for (String entry : cases(section)) {
                        String sortKey = value(entry, "sort_key");
                        SqlType type = SqlType.enumType("e", new EnumLabels(List.of()));
                        SqlValue value = sortKey == null ? SqlValue.nullValue(type) : SqlValue.ofEnum(type, new EnumLabels.Label("x", HEX.parseHex(sortKey)));
                        byte[] encoded = Encoding.key(value, nullable, descending);
                        check(HEX.formatHex(encoded).equals(value(entry, "bytes")), kind + " encoding " + entry.strip());
                        if (previous != null) check(Arrays.compareUnsigned(previous, encoded) < 0, kind + " strict byte order at " + entry.strip());
                        previous = encoded; count++;
                    }
                }
                default -> throw new AssertionError("unknown enum vector section " + kind);
            }
        }
        check(count > 0, "no enum vectors read");
        hostMapping();
        System.out.println("EnumVectorsTest: passed " + count + " shared enum vectors and the host label mapping");
    }

    /** api.md §11.2: an enum reads into a string as its label; a bound text value in an enum context is read by enum_in. */
    private static void hostMapping() {
        try (Database database = Database.memory(); Session session = database.session()) {
            session.execute("CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')");
            session.execute("CREATE TABLE t (id i32 PRIMARY KEY, m mood)");
            check(session.execute("INSERT INTO t VALUES ($1, $2)", SqlValue.ofInteger(SqlType.I32, 1), SqlValue.ofText("happy")) == 1, "bound text into an enum column");
            try (Rows rows = session.query("SELECT m FROM t WHERE m = $1", SqlValue.ofText("happy"))) {
                SqlValue value = rows.next().get(0);
                check(value.type().kind() == SqlType.Kind.ENUM, "enum result type");
                check(value.asText().equals("happy") && "happy".equals(value.toJava()), "enum label mapping");
                check(rows.next() == null, "one enum row");
            }
            try { session.execute("INSERT INTO t VALUES ($1, $2)", SqlValue.ofInteger(SqlType.I32, 2), SqlValue.ofText("angry")); throw new AssertionError("bad label accepted"); }
            catch (SqlException expected) { check(expected.sqlState().equals("22P02"), "bad enum label is 22P02, got " + expected.sqlState()); }
        }
    }

    private static List<String> cases(String section) {
        List<String> out = new ArrayList<>(); Matcher matcher = CASE.matcher(section.replaceAll("#[^\\n]*", ""));
        while (matcher.find()) out.add(matcher.group(1));
        return out;
    }
    private static String value(String entry, String name) {
        Matcher matcher = Pattern.compile("(?:^|[\\s,])" + name + "\\s*=\\s*(\"([^\"]*)\"|true|false)").matcher(entry);
        if (!matcher.find()) return null;
        return matcher.group(2) != null ? matcher.group(2) : matcher.group(1);
    }
    private static String scalar(String section, String name) {
        Matcher matcher = Pattern.compile("(?m)^" + name + "\\s*=\\s*(\\S+)").matcher(section);
        if (!matcher.find()) throw new AssertionError("missing " + name);
        return matcher.group(1);
    }
    private static List<String> strings(String section, String name) {
        Matcher matcher = Pattern.compile("(?m)^" + name + "\\s*=\\s*\\[([^\\]]*)]").matcher(section);
        List<String> out = new ArrayList<>(); if (!matcher.find()) return out;
        Matcher values = Pattern.compile("\"([^\"]*)\"").matcher(matcher.group(1));
        while (values.find()) out.add(values.group(1));
        return out;
    }
    private static void check(boolean condition, String message) { if (!condition) throw new AssertionError(message); }
}
