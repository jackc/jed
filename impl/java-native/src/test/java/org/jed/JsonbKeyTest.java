package org.jed;

import java.nio.file.Files;
import java.nio.file.Path;
import java.util.Arrays;
import java.util.HexFormat;
import java.util.regex.Pattern;

/** The shared jsonb-order-preserving key vectors (encoding.md §2.13), ascending with `equal` runs. */
public final class JsonbKeyTest {
    public static void main(String[] args) throws Exception {
        String text = Files.readString(Path.of(args.length == 0 ? "spec/encoding/jsonb.toml" : args[0]));
        byte[] previous = null; int count = 0;
        for (String section : text.split("(?m)(?=^\\[\\[case]]$)")) {
            if (!section.startsWith("[[case]]")) continue;
            var doc = Pattern.compile("(?m)^doc = '(.*)'$").matcher(section); var key = Pattern.compile("(?m)^key = \"([0-9a-f]*)\"$").matcher(section);
            if (!doc.find() || !key.find()) throw new AssertionError("malformed case: " + section);
            byte[] expected = HexFormat.of().parseHex(key.group(1));
            byte[] actual = Encoding.key(SqlValue.ofJsonb(JsonNode.parse(doc.group(1), true).canonical()));
            if (!Arrays.equals(actual, expected)) throw new AssertionError("jsonb key " + doc.group(1) + ": expected " + key.group(1) + ", got " + HexFormat.of().formatHex(actual));
            boolean equal = section.contains("equal = true");
            if (previous != null && Integer.signum(Arrays.compareUnsigned(previous, actual)) != (equal ? 0 : -1)) throw new AssertionError("jsonb key order at " + doc.group(1));
            previous = actual; count++;
        }
        System.out.println("JsonbKeyTest: passed " + count + " shared jsonb key vectors");
    }
}
