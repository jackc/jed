// Generated data from d2ba131fb81233097f52e990f197be703a02fb75.
// Regenerate only with mise run java-native:codegen.
package org.jed;

public final class ScalarCatalog {
    private ScalarCatalog() {}
    public record Fact(String id, String family, long min, long max, int rank, java.util.List<String> aliases, String btreeOpclass, String category, boolean preferred) {}
    public static final java.util.List<Fact> FACTS = java.util.List.of(
        new Fact("i16", "integer", -32768L, 32767L, 1, java.util.List.of("i16", "smallint", "int2"), "int2_ops", "N", false),
        new Fact("i32", "integer", -2147483648L, 2147483647L, 2, java.util.List.of("i32", "int", "integer", "int4"), "int4_ops", "N", false),
        new Fact("i64", "integer", -9223372036854775808L, 9223372036854775807L, 3, java.util.List.of("i64", "bigint", "int8"), "int8_ops", "N", false),
        new Fact("boolean", "boolean", 0L, 0L, 0, java.util.List.of("boolean", "bool"), "bool_ops", "B", true),
        new Fact("text", "text", 0L, 0L, 0, java.util.List.of("text", "varchar", "character varying", "string"), "text_ops", "S", true),
        new Fact("bpchar", "bpchar", 0L, 0L, 0, java.util.List.of("bpchar"), "bpchar_ops", "S", false),
        new Fact("decimal", "decimal", 0L, 0L, 0, java.util.List.of("decimal", "numeric", "dec"), "numeric_ops", "N", false),
        new Fact("bytea", "bytea", 0L, 0L, 0, java.util.List.of("bytea"), "bytea_ops", "U", false),
        new Fact("uuid", "uuid", 0L, 0L, 0, java.util.List.of("uuid"), "uuid_ops", "U", false),
        new Fact("timestamp", "timestamp", 0L, 0L, 0, java.util.List.of("timestamp", "timestamp without time zone"), "timestamp_ops", "D", false),
        new Fact("timestamptz", "timestamptz", 0L, 0L, 0, java.util.List.of("timestamptz", "timestamp with time zone"), "timestamptz_ops", "D", false),
        new Fact("interval", "interval", 0L, 0L, 0, java.util.List.of("interval"), "interval_ops", "T", true),
        new Fact("f32", "float", 0L, 0L, 1, java.util.List.of("f32", "real", "float4"), "float4_ops", "N", false),
        new Fact("f64", "float", 0L, 0L, 2, java.util.List.of("f64", "double precision", "float", "float8"), "float8_ops", "N", false),
        new Fact("date", "date", 0L, 0L, 0, java.util.List.of("date"), "date_ops", "D", false),
        new Fact("time", "time", 0L, 0L, 0, java.util.List.of("time", "time without time zone"), "time_ops", "D", false),
        new Fact("json", "json", 0L, 0L, 0, java.util.List.of("json"), "", "U", false),
        new Fact("jsonb", "jsonb", 0L, 0L, 0, java.util.List.of("jsonb"), "jsonb_ops", "U", false),
        new Fact("jsonpath", "jsonpath", 0L, 0L, 0, java.util.List.of("jsonpath"), "", "U", false)
    );
}
