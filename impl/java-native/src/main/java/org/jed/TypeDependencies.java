package org.jed;

import java.util.List;
import java.util.Set;

/**
 * Stored expressions that name a user-defined type as a type — a cast target or typed literal — and so
 * depend on it (composite.md §7, domain.md §6): table CHECKs, column defaults and generation
 * expressions, index keys and predicates, and domain checks and defaults.
 */
final class TypeDependencies {
    private TypeDependencies() {}

    /** The first stored expression of {@code snapshot} naming one of {@code names} as a type, described, or null. Domains in {@code skip} are not dependents. */
    static String storedUser(Engine.Snapshot snapshot, Set<String> names, Set<String> skip) {
        for (Engine.Table table : snapshot.tables().values()) {
            String user = tableUser(table, names);
            if (user != null) return user;
        }
        for (SqlType type : snapshot.types().values()) {
            if (type.kind() != SqlType.Kind.DOMAIN || skip.contains(type.name())) continue;
            DomainDefinition d = type.definition();
            if (names(d.defaultValue(), names)) return "default of domain " + d.name();
            for (DomainDefinition.Check check : d.checks()) if (names(check.expression(), names)) return "constraint " + check.name() + " of domain " + d.name();
        }
        return null;
    }
    static String tableUser(Engine.Table table, Set<String> names) {
        for (Engine.Check check : table.checks()) if (names(check.expression(), names)) return "constraint " + check.name() + " on table " + table.name();
        for (Engine.Column column : table.columns()) {
            if (names(column.defaultValue(), names)) return "default value for column " + column.name() + " of table " + table.name();
            if (names(column.generated(), names)) return "column " + column.name() + " of table " + table.name();
        }
        for (Engine.Index index : table.indexes()) {
            if (names(index.predicate(), names)) return "index " + index.name();
            for (Engine.IndexKey key : index.keys()) if (names(key.expression(), names)) return "index " + index.name();
        }
        return null;
    }
    static boolean names(Object node, Set<String> names) {
        if (node == null) return false;
        if (node instanceof List<?> list) { for (Object item : list) if (names(item, names)) return true; return false; }
        if (node instanceof SqlParser.Cast cast && names.contains(cast.target().name())) return true;
        if (!(node instanceof SqlParser.Expr) && !(node instanceof SqlParser.Statement) && !(node instanceof Record)) return false;
        Object[] children;
        try { children = SqlParser.depthChildren(node); } catch (RuntimeException unknown) { return false; }
        for (Object child : children) if (names(child, names)) return true;
        return false;
    }
}
