package org.jed;

import java.util.ArrayList;
import java.util.List;
import org.jed.storage.PersistentTree;

/** GiST schema validation and fixed-width/range operator-class dispatch. */
final class GistIndex {
    private GistIndex() {}
    static void validateType(SqlType type) {
        if (type.kind() == SqlType.Kind.HOST) {
            type.hostType().requireAvailable();
            // A host opclass (host-types.md §7), or the scalar = opclass over a fixed-width class (§4).
            if (type.hostType().hasGist() || !type.hostStorageClass().isVarbytes()) return;
            throw new SqlException("42704", "type has no default GiST operator class: " + type);
        }
        switch (type.kind()) {
            // The scalar = opclass admits every class with a constant key width (layout-classes.md §3).
            case RANGE, I16, I32, I64, F32, F64, INTERVAL, BOOLEAN, UUID, DATE, TIMESTAMP, TIMESTAMPTZ -> { }
            case TEXT, BYTEA, DECIMAL -> throw new SqlException("0A000", "GiST operator class is not supported for " + type);
            default -> throw new SqlException("42704", "type has no default GiST operator class: " + type);
        }
    }
    static Engine.Index definition(SqlParser.CreateIndex syntax, Engine.Table table, Engine.Snapshot snapshot, QueryEnvironment environment, Database database) {
        if (syntax.unique()) throw new SqlException("0A000", "GiST does not support unique indexes");
        // Up to 32 key columns, PostgreSQL's INDEX_MAX_KEYS (gist.md §5.2).
        if (syntax.keys().size() > 32) throw new SqlException("54011", "cannot use more than 32 columns in an index");
        List<Engine.IndexKey> keys = new ArrayList<>(); List<String> parts = new ArrayList<>();
        for (var key : syntax.keys()) {
            var expression = DefaultExpression.unwrap(key.expression());
            if (!(expression instanceof SqlParser.Name name)) throw new SqlException("0A000", "GiST expression key is not supported");
            if (name.parts().size() != 1) throw new SqlException("42601", "qualified index column");
            int column = table.column(name.parts().getLast()); SqlType type = table.columns().get(column).type(); validateType(type);
            boolean hostOpclass = GistTree.opclass(type) != null && key.opclass() != null && key.opclass().equals(GistTree.opclass(type).name());
            if (key.opclass() != null && !hostOpclass && !(type.kind() == SqlType.Kind.RANGE && key.opclass().equals("range_ops"))) throw new SqlException("42704", "operator class \"" + key.opclass() + "\" does not exist for access method \"gist\"");
            if (key.explicitDirection() || key.nullsFirst() != null) throw new SqlException("0A000", "GiST does not support key ordering options");
            keys.add(new Engine.IndexKey(column, null, type, false, false)); parts.add(table.columns().get(column).name());
        }
        // A partial GiST index (gist.md §5.1) validates its predicate exactly as a partial B-tree index does.
        SqlParser.StoredExpression predicate = (SqlParser.StoredExpression)syntax.where();
        if (predicate != null) {
            ScalarPlan.Resolver resolver = environment.resolver(table.bindings(null), new ScalarPlan.Frame()).persisted();
            Indexes.validateExpression(predicate, resolver);
            if (resolver.resolve(predicate, SqlType.BOOLEAN).type() != SqlType.BOOLEAN) throw SqlException.typeMismatch("index predicate must be boolean");
        }
        String name = syntax.name() == null ? Sequences.autoName(snapshot, table.name(), String.join("_", parts), "idx") : syntax.name().parts().getLast();
        if (syntax.name() != null && name.startsWith("jed_")) throw new SqlException("42939", "reserved index name");
        Engine.Index index = new Engine.Index(name, keys, false, false, predicate, 2, PersistentTree.empty(database.pageSize(), TableLeafCodec.index(), database.pageCodec()));
        if (predicate == null) return index;
        return new Engine.Index(name, keys, false, false, predicate, 2, index.entries(), IndexDependencies.forIndex(index, table, environment), null, HostDependencies.forIndex(index, table, environment));
    }
}
