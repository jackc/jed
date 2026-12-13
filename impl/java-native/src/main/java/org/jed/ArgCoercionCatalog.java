// Generated data from d2ba131fb81233097f52e990f197be703a02fb75.
// Regenerate only with mise run java-native:codegen.
package org.jed;

public final class ArgCoercionCatalog {
    private ArgCoercionCatalog() {}
    public record Fact(String from, String to, int cost) {}
    public static final java.util.List<Fact> FACTS = java.util.List.of(
        new Fact("i16", "i32", 1),
        new Fact("i16", "i64", 2),
        new Fact("i32", "i64", 1),
        new Fact("i16", "decimal", 3),
        new Fact("i32", "decimal", 3),
        new Fact("i64", "decimal", 3),
        new Fact("i16", "f64", 4),
        new Fact("i32", "f64", 4),
        new Fact("i64", "f64", 4),
        new Fact("decimal", "f64", 4),
        new Fact("f32", "f64", 1),
        new Fact("i16", "f32", 5),
        new Fact("i32", "f32", 5),
        new Fact("i64", "f32", 5),
        new Fact("decimal", "f32", 5),
        new Fact("bpchar", "text", 3),
        new Fact("text", "bpchar", 3),
        new Fact("integer_literal", "i16", 2)
    );
}
