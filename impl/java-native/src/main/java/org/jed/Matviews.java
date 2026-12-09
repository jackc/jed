package org.jed;

import java.util.HashSet;
import java.util.List;
import java.util.Set;
import java.util.TreeSet;

/**
 * Materialized views (spec/design/materialized-views.md): a view entry flagged {@code materialized}
 * (its definition and dependencies) plus a same-named table (its rows). These helpers classify a
 * name and decide the {@code 55000} admission gate of §4; the statements themselves live in {@link Engine}.
 */
final class Matviews {
    private Matviews() {}

    static final int MATERIALIZED = 4, POPULATED = 8;

    /** The materialized view {@code name} of {@code domain}, or null. */
    static Engine.View of(Engine.Snapshot domain, String name) {
        Engine.View view = domain.views().get(name);
        return view != null && view.materialized() ? view : null;
    }
    /** The plain (not materialized) view {@code name} of {@code domain}, or null. */
    static Engine.View plain(Engine.Snapshot domain, String name) {
        Engine.View view = domain.views().get(name);
        return view == null || view.materialized() ? null : view;
    }
    static boolean hasUnpopulated(Engine.Snapshot domain) {
        for (Engine.View view : domain.views().values()) if (view.materialized() && !view.populated()) return true;
        return false;
    }

    /** §4: a statement that executes and reads an unpopulated materialized view is 55000. */
    static void checkPopulated(SqlParser.Statement statement, Engine.Snapshot roots) {
        if (!hasUnpopulated(roots.domain("main"))) return;
        if (statement instanceof SqlParser.Explain explain) {
            if (!explain.analyze()) return;
            statement = explain.inner();
        }
        // A materialized view's fill and a refresh check their own body (§3).
        if (statement instanceof SqlParser.CreateView || statement instanceof SqlParser.RefreshMatview || statement instanceof SqlParser.Analyze) return;
        if (statement instanceof SqlParser.CreateTable create && (create.asQuery() == null || !create.withData())) return;
        checkBody(statement, roots);
    }

    /** The 55000 over the relations {@code node} reads, transitively through the plain views it reads. */
    static void checkBody(Object node, Engine.Snapshot roots) {
        if (!hasUnpopulated(roots.domain("main"))) return;
        TreeSet<String> hits = new TreeSet<>(SqlText::compare);
        walk(node, Set.of(), roots, new HashSet<>(), hits);
        if (!hits.isEmpty()) throw new SqlException("55000", "materialized view \"" + hits.first() + "\" has not been populated");
    }

    private static void walk(Object node, Set<String> ctes, Engine.Snapshot roots, Set<String> views, TreeSet<String> hits) {
        if (node == null) return;
        if (node instanceof List<?> list) { for (Object item : list) walk(item, ctes, roots, views, hits); return; }
        if (node instanceof SqlParser.With with) {
            Set<String> local = new HashSet<>(ctes);
            for (SqlParser.Cte cte : with.ctes()) { if (with.recursive()) local.add(cte.name()); walk(cte.body(), local, roots, views, hits); local.add(cte.name()); }
            walk(with.body(), local, roots, views, hits);
            return;
        }
        if (node instanceof SqlParser.Table source) {
            if (!(source.name().parts().size() == 1 && ctes.contains(source.name().parts().getFirst()))) relation(source.name(), roots, views, hits);
            return;
        }
        for (Object child : SqlParser.depthChildren(node)) walk(child, ctes, roots, views, hits);
    }

    private static void relation(SqlParser.Name name, Engine.Snapshot roots, Set<String> views, TreeSet<String> hits) {
        String domainName;
        try { domainName = DomainRouting.scope(roots, name, false); } catch (SqlException unresolved) { return; }
        if (!domainName.equals("main") && !domainName.equals("temp")) return;
        Engine.Snapshot domain = roots.domain(domainName);
        String key = name.parts().getLast();
        Engine.View view = domain.views().get(key);
        if (view == null) return;
        if (view.materialized()) { if (!view.populated()) hits.add(key); return; }
        if (!views.add(domainName + "." + key)) return;
        SqlParser.Statement body;
        try { body = view.query(); } catch (SqlException unparsable) { return; }
        walk(body, Set.of(), roots, views, hits);
    }
}
