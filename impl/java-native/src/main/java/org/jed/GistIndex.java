package org.jed;

import java.util.ArrayList;
import java.util.List;
import org.jed.storage.PersistentTree;

/** GiST schema validation and fixed-width/range operator-class dispatch. */
final class GistIndex {
    private GistIndex() {}
    /** The name and component recorded for each key using a registered class (format.md v86). */
    record Binding(String name, String component, long version) {
        static Binding current(SqlType type) {
            return current(type, null);
        }
        static Binding current(SqlType type, String name) {
            HostGistOpclass gist = GistTree.opclass(type);
            if (gist != null && name != null) gist = type.hostType().gistClasses.get(name);
            if (gist == null) return null;
            return new Binding(gist.name(), type.hostType().componentId(), type.hostType().version());
        }
    }
    static boolean current(Engine.Index index) {
        for (Engine.IndexKey key : index.keys()) if (!java.util.Objects.equals(key.opclass(), Binding.current(key.type(), key.opclass() == null ? null : key.opclass().name()))) return false;
        return true;
    }
    static void validateType(SqlType type) {
        if (type.kind() == SqlType.Kind.HOST) {
            type.hostType().requireAvailable();
            if (type.hostType().decimalTypmod() || type.hostType().codec() == SqlType.JSONB)
                throw new SqlException("0A000", "unsupported GiST key type " + type);
            // A host opclass (host-types.md §7), or the scalar = opclass over a fixed-width class (§4).
            if (type.hostType().hasGist() || !type.hostStorageClass().isVarbytes()) return;
            throw new SqlException("42704", "type has no default GiST operator class: " + type);
        }
        switch (type.kind()) {
            // The scalar = opclass admits every class with a constant key width (layout-classes.md §3).
            case RANGE, I16, I32, I64, F32, F64, INTERVAL, BOOLEAN, UUID, DATE, TIME, TIMESTAMP, TIMESTAMPTZ -> { }
            case TEXT, BYTEA, DECIMAL -> throw new SqlException("0A000", "GiST operator class is not supported for " + type);
            default -> throw new SqlException("42704", "type has no default GiST operator class: " + type);
        }
    }
    static Engine.Index definition(SqlParser.CreateIndex syntax, Engine.Table table, Engine.Snapshot snapshot, QueryEnvironment environment, Database database) {
        if (syntax.unique()) throw new SqlException("0A000", "GiST does not support unique indexes");
        // Up to 32 key columns, PostgreSQL's INDEX_MAX_KEYS (gist.md §5.2).
        if (syntax.keys().size() > 32) throw new SqlException("54011", "cannot use more than 32 columns in an index");
        List<Engine.IndexKey> keys = new ArrayList<>(); List<String> parts = new ArrayList<>();
        ScalarPlan.Resolver resolver = environment.resolver(table.bindings(null), new ScalarPlan.Frame()).persisted();
        for (var key : syntax.keys()) {
            var expression = DefaultExpression.unwrap(key.expression());
            int column = -1;
            if (expression instanceof SqlParser.Name name) {
                if (name.parts().size() != 1) throw new SqlException("42601", "qualified index column");
                column = table.column(name.parts().getLast());
            } else Indexes.validateExpression(expression, resolver);
            SqlType type = resolver.resolve(expression, null).type();
            validateType(type);
            var binding = Binding.current(type, key.opclass());
            if (key.opclass() != null && binding == null && !(type.kind() == SqlType.Kind.RANGE && key.opclass().equals("range_ops"))) throw new SqlException("42704", "operator class \"" + key.opclass() + "\" does not exist for access method \"gist\"");
            if (key.explicitDirection() || key.nullsFirst() != null) throw new SqlException("0A000", "GiST does not support key ordering options");
            keys.add(new Engine.IndexKey(column, column >= 0 ? null : (SqlParser.StoredExpression)key.expression(), type, false, false, "C", binding));
            String part = column >= 0 ? table.columns().get(column).name() : expression instanceof SqlParser.Call call ? call.name() : "expr", candidate = part;
            for (int suffix = 1; parts.contains(candidate); suffix++) candidate = part + suffix;
            parts.add(candidate);
        }
        // A partial GiST index (gist.md §5.1) validates its predicate exactly as a partial B-tree index does.
        SqlParser.StoredExpression predicate = (SqlParser.StoredExpression)syntax.where();
        if (predicate != null) {
            Indexes.validateExpression(predicate, resolver);
            if (resolver.resolve(predicate, SqlType.BOOLEAN).type() != SqlType.BOOLEAN) throw SqlException.typeMismatch("index predicate must be boolean");
        }
        String name = syntax.name() == null ? Sequences.autoName(snapshot, table.name(), String.join("_", parts), "idx") : syntax.name().parts().getLast();
        if (syntax.name() != null && name.startsWith("jed_")) throw new SqlException("42939", "reserved index name");
        Engine.Index index = new Engine.Index(name, keys, false, false, predicate, 2, PersistentTree.empty(database.pageSize(), TableLeafCodec.index(), database.pageCodec()));
        if (predicate == null && keys.stream().noneMatch(key -> key.expression() != null)) return index;
        return new Engine.Index(name, keys, false, false, predicate, 2, index.entries(), IndexDependencies.forIndex(index, table, environment), null, HostDependencies.forIndex(index, table, environment));
    }
}
