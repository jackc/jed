// Generated data from 6788ec9b6d4e5ed97de2874c7a6ebe90b36acf2f.
// Regenerate only with mise run java-native:codegen.
package org.jed;

public final class LayoutCatalog {
    private LayoutCatalog() {}
    public record LayoutClass(String id, int code, boolean host, boolean integer, boolean string) {}
    public record Preloaded(String id, String layoutClass, int classCode, int width, int directoryFlags) {}
    public static final java.util.List<LayoutClass> CLASSES = java.util.List.of(
        new LayoutClass("bool", 1, true, false, false),
        new LayoutClass("int16", 2, true, true, false),
        new LayoutClass("int32", 3, true, true, false),
        new LayoutClass("int64", 4, true, true, false),
        new LayoutClass("float32", 5, false, false, false),
        new LayoutClass("float64", 6, false, false, false),
        new LayoutClass("bytes", 7, true, false, false),
        new LayoutClass("interval", 8, false, false, false),
        new LayoutClass("decimal", 9, false, false, false),
        new LayoutClass("varbytes", 0, true, false, true),
        new LayoutClass("jsonb", 10, false, false, false)
    );
    public static final java.util.List<Preloaded> PRELOADED = java.util.List.of(
        new Preloaded("i16", "int16", 2, 0, 0),
        new Preloaded("i32", "int32", 3, 0, 0),
        new Preloaded("i64", "int64", 4, 0, 0),
        new Preloaded("boolean", "bool", 1, 0, 0),
        new Preloaded("text", "varbytes", 0, 0, 0),
        new Preloaded("bpchar", "varbytes", 0, 0, 7),
        new Preloaded("decimal", "decimal", 9, 0, 0),
        new Preloaded("bytea", "varbytes", 0, 0, 0),
        new Preloaded("uuid", "bytes", 7, 16, 0),
        new Preloaded("timestamp", "int64", 4, 0, 0),
        new Preloaded("timestamptz", "int64", 4, 0, 0),
        new Preloaded("interval", "interval", 8, 0, 0),
        new Preloaded("f32", "float32", 5, 0, 0),
        new Preloaded("f64", "float64", 6, 0, 0),
        new Preloaded("date", "int32", 3, 0, 0),
        new Preloaded("time", "int64", 4, 0, 0),
        new Preloaded("json", "varbytes", 0, 0, 24),
        new Preloaded("jsonb", "jsonb", 10, 0, 0),
        new Preloaded("jsonpath", "varbytes", 0, 0, 24)
    );
}
