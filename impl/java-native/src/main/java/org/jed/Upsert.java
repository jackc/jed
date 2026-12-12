package org.jed;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import org.jed.storage.PersistentTree;

/** Sequential conflict planning over committed rows, with end-state publication. */
final class Upsert implements AutoCloseable {
    private final Engine.Table table;
    private final SqlParser.Conflict syntax;
    private final QueryEnvironment environment;
    private final Database database;
    private final CostMeter meter;
    private final Returning returning;
    private final ViewWrites.Checks viewChecks;
    private final Engine.CheckEvaluator checks;
    private final ScalarPlan.Frame frame = new ScalarPlan.Frame();
    private final List<Integer> targets = new ArrayList<>();
    private final List<ScalarPlan.Expression> assignments = new ArrayList<>();
    private final GeneratedColumns generation;
    /**
     * The columns DO UPDATE writes: assigned, recomputed generated, or a primary-key member. Any other
     * column keeps its stored form and chain (large-values.md §15.2).
     */
    private final boolean[] written;
    private final ScalarPlan.Expression where;
    private final List<Arbiter> arbiters = new ArrayList<>();
    private final List<ExclusionArbiter> exclusions = new ArrayList<>();
    private final RowSpool inserts, updates;
    private final IndexMutation indexes;
    private final ForeignKeys.Batch references;
    private PersistentTree remaining, physical;
    private long rowId;
    private boolean changed, rekeyed;
    private final class ExclusionArbiter {
        private Engine.Index index;
        private final Engine.Exclusion exclusion;
        private final Indexes.Evaluator evaluator;
        private Indexes.Key proposed;
        private Engine.Table candidates = table;
        ExclusionArbiter(Engine.Exclusion exclusion) {
            this.exclusion = exclusion; index = table.indexes().stream().filter(i -> i.name().equals(exclusion.index())).findFirst().orElseThrow();
            evaluator = new Indexes.Evaluator(index, table, environment);
        }
        boolean conflict(List<SqlValue> row, byte[] key) throws IOException {
            proposed = evaluator.key(row, key, meter);
            if (proposed == null || !Exclusions.participates(exclusion, row)) return false;
            if (index.keys().stream().anyMatch(column -> column.opclass() != null))
                return Exclusions.hostConflict(candidates, index, exclusion, row, null);
            return Exclusions.hasConflict(index, proposed.entry(), key);
        }
        void record(List<SqlValue> row, byte[] key) throws IOException {
            if (proposed == null) return;
            if (index.keys().stream().anyMatch(column -> column.opclass() != null)) {
                var entry = Encoding.entry(key, row, null, null, database.pageLayout(), null, table.primaryKey());
                candidates = candidates.changed(candidates.rows().put(entry), candidates.nextRowId());
            }
            var entries = index.entries().put(new PersistentTree.Entry(proposed.entry(), new byte[0]));
            if (index.gist() == null || index.gist().empty()) index = index.changed(entries);
            else index = new Engine.Index(index.name(), index.keys(), false, index.constraint(), index.predicate(), 2, entries,
                index.timezoneDependencies(), index.gist().edit(proposed.entry(), true, null, entries.layout().capacity()), index.hostDependencies());
        }
    }

    private final class Arbiter {
        final Engine.Index index;
        final Indexes.Evaluator evaluator;
        PersistentTree affected;
        Arbiter(Engine.Index index) {
            this.index = index; evaluator = index == null ? null : new Indexes.Evaluator(index, table, environment);
            affected = PersistentTree.empty(database.pageSize(), TableLeafCodec.index(), database.pageCodec());
        }
        byte[] key(List<SqlValue> row) {
            if (index == null) return Engine.key(table, row, 0, database.environment());
            Indexes.Key key = evaluator.key(row, new byte[0], meter);
            return key == null ? null : key.uniquePrefix();
        }
        PersistentTree.Entry existing(byte[] prefix) throws IOException {
            if (prefix == null) return null;
            if (index == null) return remaining.getEntry(prefix);
            try (var cursor = index.entries().cursor(prefix, true, Indexes.after(prefix), false)) {
                PersistentTree.Entry entry;
                while ((entry = cursor.next()) != null) {
                    byte[] key = Arrays.copyOfRange(entry.key(), prefix.length, entry.key().length);
                    PersistentTree.Entry row = remaining.getEntry(key);
                    if (row != null) return row;
                }
            }
            return null;
        }
        void record(List<SqlValue> row) throws IOException {
            byte[] key = key(row); if (key != null) affected = affected.put(new PersistentTree.Entry(key, new byte[0]));
        }
    }

    Upsert(Engine.Table table, SqlParser.Insert command, QueryEnvironment environment, Database database, long workMem, Returning returning, ForeignKeys.Batch references, ViewWrites.Checks viewChecks) {
        this.table = table; this.syntax = command.conflict(); this.environment = environment; this.database = database;
        this.meter = environment.meter(); this.returning = returning; this.viewChecks = viewChecks; this.references = references; this.checks = new Engine.CheckEvaluator(table, environment);
        remaining = table.rows(); physical = table.rows(); rowId = table.nextRowId();
        chooseArbiters(command);
        List<ScalarPlan.Binding> bindings = new ArrayList<>(table.bindings(command.alias()));
        List<ScalarPlan.Binding> excluded = new ArrayList<>();
        for (Engine.Column column : table.columns()) excluded.add(new ScalarPlan.Binding(List.of("excluded"), column.name(), column.type(), true).catalog(column.name(), column.notNull()));
        bindings.addAll(table.relation(excluded));
        ScalarPlan.Resolver resolver = environment.resolver(bindings, frame);
        String label = command.alias() == null ? table.name() : command.alias();
        for (SqlParser.Assignment assignment : syntax.assignments()) {
            int ordinal = table.column(assignment.column());
            if (targets.contains(ordinal)) throw new SqlException("42601", "multiple assignments to column");
            Engine.Column column = table.columns().get(ordinal);
            if (column.isGenerated()) {
                if (!(assignment.expression() instanceof SqlParser.Default)) throw GeneratedColumns.updateError(column.name());
                continue;
            }
            if (column.identity() == 2 && !(assignment.expression() instanceof SqlParser.Default)) throw new SqlException("428C9", "GENERATED ALWAYS column can only be updated to DEFAULT");
            SqlParser.Expr value = assignment.expression() instanceof SqlParser.Default ? Engine.defaultOf(column, environment) : assignment.expression();
            if (label.equals("excluded")) ambiguous(value);
            targets.add(ordinal); assignments.add(Engine.assignment(resolver, value, column.declaredType()));
        }
        boolean[] assigned = new boolean[table.columns().size()];
        for (int target : targets) assigned[target] = true;
        generation = GeneratedColumns.forUpdate(table, environment, assigned);
        written = assigned.clone();
        for (int c = 0; c < written.length; c++) written[c] |= generation.computes(c);
        for (int column : table.primaryKey()) written[column] = true;
        if (label.equals("excluded")) ambiguous(syntax.where());
        where = syntax.where() == null ? null : resolver.writtenPredicate(syntax.where());
        if (where != null && where.type() != SqlType.BOOLEAN) throw SqlException.typeMismatch("WHERE requires boolean");
        List<SqlType> types = new ArrayList<>(table.types()); types.add(SqlType.BYTEA); types.add(SqlType.BYTEA);
        inserts = new RowSpool(types, workMem, database.scratchDirectory(), meter.memory());
        updates = new RowSpool(types, workMem, database.scratchDirectory(), meter.memory());
        indexes = new IndexMutation(table, environment, workMem, database.scratchDirectory()).upsert();
    }
    private static void ambiguous(SqlParser.Expr expression) {
        if (expression == null) return;
        if (expression instanceof SqlParser.Name name && name.parts().size() > 1 && name.parts().getFirst().equals("excluded")) throw new SqlException("42P09", "ambiguous excluded relation");
        for (SqlParser.Expr child : DefaultExpression.children(expression)) ambiguous(child);
    }
    private void chooseArbiters(SqlParser.Insert command) {
        if (syntax.columns().isEmpty() && syntax.constraint() == null) {
            if (!syntax.nothing()) throw new SqlException("42601", "DO UPDATE requires a conflict target");
            if (table.primaryKey().length > 0) arbiters.add(new Arbiter(null));
            for (Engine.Index index : table.indexes()) if (index.unique()) arbiters.add(new Arbiter(index));
            for (Engine.Exclusion exclusion : table.exclusions()) exclusions.add(new ExclusionArbiter(exclusion));
            return;
        }
        if (syntax.constraint() != null) {
            if (table.primaryKey().length > 0 && syntax.constraint().equals(Sequences.primaryKeyName(table.name()))) { arbiters.add(new Arbiter(null)); return; }
            for (Engine.Index index : table.indexes()) if (index.unique() && index.constraint() && index.name().equals(syntax.constraint())) { arbiters.add(new Arbiter(index)); return; }
            for (Engine.Exclusion exclusion : table.exclusions()) if (exclusion.name().equals(syntax.constraint())) {
                if (!syntax.nothing()) throw new SqlException("42809", "DO UPDATE cannot use an exclusion arbiter");
                exclusions.add(new ExclusionArbiter(exclusion)); return;
            }
            throw new SqlException("42704", "constraint does not exist: " + syntax.constraint());
        }
        List<Integer> columns = new ArrayList<>(); boolean decorationsMatch = true;
        String label = command.alias() == null ? table.name() : command.alias();
        List<String> names = table.columns().stream().map(Engine.Column::name).toList();
        List<ExpressionElement> expressions = new ArrayList<>();
        for (SqlParser.ConflictElement element : syntax.columns()) {
            if (element.ordered()) throw new SqlException("42P10", "ordering is not allowed in conflict target");
            if (element.expression() != null) {
                // An expression element resolves like an index expression key (upsert.md §2).
                predicateStructure(element.expression());
                ScalarPlan.Expression resolved = environment.resolver(table.bindings(command.alias()), new ScalarPlan.Frame()).resolve(element.expression(), null);
                SqlParser.Expr normalized = normalize(element.expression(), names, label);
                if (!(normalized instanceof SqlParser.ColumnSlot)) {
                    if (element.collation() != null) meter.environment().collation(element.collation());
                    String opclass = element.opclass() == null ? null : requireOpclass(element.opclass());
                    expressions.add(new ExpressionElement(normalized, element.collation(), opclass, resolved.type()));
                    continue;
                }
            }
            int ordinal = element.expression() != null ? ((SqlParser.ColumnSlot) normalize(element.expression(), names, label)).index() : table.column(element.column()); SqlType type = table.columns().get(ordinal).type();
            if (!columns.contains(ordinal)) columns.add(ordinal);
            if (element.collation() != null) {
                meter.environment().collation(element.collation());
                decorationsMatch &= element.collation().equals(table.columns().get(ordinal).collation()) && (type.isString() || type.kind() == SqlType.Kind.ARRAY && type.element().isString());
            }
            if (element.opclass() != null) {
                String opclass = requireOpclass(element.opclass());
                decorationsMatch &= opclass.equals(opclass(type));
            }
        }
        if (syntax.predicate() != null) {
            predicateStructure(syntax.predicate());
            environment.resolver(table.bindings(command.alias()), new ScalarPlan.Frame()).resolve(syntax.predicate(), null);
        }
        int[] requested = columns.stream().mapToInt(Integer::intValue).sorted().toArray();
        // Every inferable unique index is an arbiter: the primary key first, then by name (upsert.md §2).
        if (decorationsMatch && expressions.isEmpty() && Arrays.equals(requested, Arrays.stream(table.primaryKey()).sorted().toArray())) arbiters.add(new Arbiter(null));
        List<Engine.Index> candidates = new ArrayList<>(table.indexes());
        candidates.sort((a, b) -> Arrays.compareUnsigned(SqlText.encode(a.name()), SqlText.encode(b.name())));
        if (decorationsMatch) for (Engine.Index index : candidates) {
            if (!index.unique()) continue;
            int[] plain = index.keys().stream().filter(key -> key.column() >= 0).mapToInt(Engine.IndexKey::column).distinct().sorted().toArray();
            if (!Arrays.equals(requested, plain)) continue;
            List<Engine.IndexKey> keyed = index.keys().stream().filter(key -> key.column() < 0).toList();
            List<SqlParser.Expr> keyTrees = keyed.stream().map(key -> normalize(key.expression(), names, table.name())).toList();
            boolean matches = keyTrees.stream().allMatch(tree -> expressions.stream().anyMatch(element -> element.tree().equals(tree)));
            for (ExpressionElement element : expressions) {
                boolean found = false;
                for (int k = 0; k < keyTrees.size() && !found; k++) {
                    if (!keyTrees.get(k).equals(element.tree())) continue;
                    found = (element.collation() == null || element.collation().equals(keyed.get(k).collation()) && CollationDerivation.collatable(element.type()))
                        && (element.opclass() == null || element.opclass().equals(opclass(element.type())));
                }
                matches &= found;
            }
            if (!matches || !HostDependencies.inferred(index, table, environment)) continue;
            if (index.predicate() != null && !PredicateImplication.implies(syntax.predicate(), index.predicate(), table, command.alias(), environment)) continue;
            arbiters.add(new Arbiter(index));
        }
        if (arbiters.isEmpty()) throw new SqlException("42P10", "no unique constraint matches the conflict target");
    }
    private record ExpressionElement(SqlParser.Expr tree, String collation, String opclass, SqlType type) {}
    private static SqlParser.Expr normalize(SqlParser.Expr expression, List<String> names, String alias) {
        expression = DefaultExpression.unwrap(expression);
        return WindowSyntax.map(expression, node -> {
            if (node instanceof SqlParser.Name name && (name.parts().size() == 1 || name.parts().size() == 2 && name.parts().getFirst().equals(alias))) {
                int index = names.indexOf(name.parts().getLast()); if (index >= 0) return new SqlParser.ColumnSlot(index);
            }
            return node;
        });
    }
    static String requireOpclass(String name) {
        String opclass = name.equals("varchar_ops") ? "text_ops" : name;
        if (!List.of("array_ops", "range_ops", "record_ops").contains(opclass) && ScalarCatalog.FACTS.stream().noneMatch(fact -> fact.btreeOpclass().equals(opclass))) throw new SqlException("42704", "unknown operator class: " + name);
        return opclass;
    }
    private static String opclass(SqlType type) {
        return switch (type.kind()) {
            case ARRAY -> "array_ops"; case RANGE -> "range_ops"; case COMPOSITE -> "record_ops";
            default -> ScalarCatalog.FACTS.stream().filter(fact -> fact.id().equals(type.kind().name().toLowerCase(java.util.Locale.ROOT))).map(ScalarCatalog.Fact::btreeOpclass).findFirst().orElse("");
        };
    }
    private static void predicateStructure(SqlParser.Expr expression) {
        if (expression == null) return;

        expression = DefaultExpression.unwrap(expression);
        if (expression instanceof SqlParser.Parameter) throw new SqlException("42P02", "parameter in conflict predicate");
        if (expression instanceof SqlParser.Window) throw new SqlException("42P20", "window in conflict predicate");
        if (expression instanceof SqlParser.Subquery || expression instanceof SqlParser.Exists || expression instanceof SqlParser.In in && in.query() != null) throw new SqlException("0A000", "subquery in conflict predicate");
        if (expression instanceof SqlParser.Call call && AggregatePlan.aggregateName(call.name())) throw new SqlException("42803", "aggregate in conflict predicate");
        for (SqlParser.Expr child : DefaultExpression.children(expression)) predicateStructure(child);
    }
    private long affectedRows;
    long affectedRows() { return affectedRows; }
    void accept(List<SqlValue> proposed) throws IOException {
        meter.guard(); Engine.validate(table, table.rows(), proposed, null, checks, meter);
        PersistentTree.Entry existing = null; boolean affected = false;
        // The arbiters are checked one at a time; the first on which the row conflicts decides (upsert.md §3).
        for (Arbiter arbiter : arbiters) {
            byte[] key = arbiter.key(proposed);
            if (key == null) continue;
            existing = arbiter.existing(key);
            if (existing != null) break;
            if (arbiter.affected.getEntry(key) != null) { affected = true; break; }
        }
        if (syntax.nothing() && (existing != null || affected)) return;
        if (!exclusions.isEmpty()) {
            byte[] key = Engine.key(table, proposed, rowId, database.environment());
            for (ExclusionArbiter exclusion : exclusions) if (exclusion.conflict(proposed, key)) return;
        }
        if (existing == null && affected) throw new SqlException("21000", "conflict update cannot affect a row twice");
        List<SqlValue> values = proposed, old = null; byte[] oldKey = null;
        if (existing != null) {
            // The existing row's large values stay deferred: an expression reads one through the demand
            // fault, and an unwritten one keeps its stored form (large-values.md §15.2).
            List<SqlValue> stored = Encoding.row(existing, table.types()); old = stored;
            viewChecks.visible(old);
            frame.values = new java.util.AbstractList<>() {
                public int size() { return stored.size() + proposed.size(); }
                public SqlValue get(int index) { return index < stored.size() ? stored.get(index) : proposed.get(index - stored.size()); }
            };
            if (where != null) { SqlValue condition = where.run(meter); if (condition.isNull() || !condition.asBoolean()) return; }
            SqlValue[] set = new SqlValue[stored.size()]; boolean[] isSet = new boolean[stored.size()];
            for (int i = 0; i < targets.size(); i++) { set[targets.get(i)] = assignments.get(i).run(meter); isSet[targets.get(i)] = true; }
            values = new java.util.AbstractList<>() {
                public int size() { return set.length; }
                public SqlValue get(int index) { return isSet[index] ? set[index] : stored.get(index); }
            };
            if (generation.any()) {
                List<SqlValue> computed = generation.apply(values, meter);
                for (int c = 0; c < set.length; c++) if (generation.computes(c)) { set[c] = computed.get(c); isSet[c] = true; }
            }
            Engine.validate(table, table.rows(), values, existing.key(), checks, meter);
            oldKey = existing.key(); remaining = remaining.remove(oldKey);
        }
        viewChecks.accept(values);
        byte[] newKey = table.primaryKey().length == 0 && oldKey != null ? oldKey : Engine.key(table, values, rowId, database.environment());
        if (oldKey != null && !Arrays.equals(oldKey, newKey)) rekeyed = true;
        if (oldKey == null && table.primaryKey().length == 0) { if (rowId == Long.MAX_VALUE) throw SqlException.numericOverflow(); rowId++; }
        List<SqlValue> staged = new ArrayList<>(values.size() + 2);
        // An unwritten column of an updated row is staged as a placeholder: finish() keeps its stored cell.
        for (int c = 0; c < values.size(); c++) staged.add(oldKey == null || written[c] ? values.get(c) : SqlValue.nullValue(table.types().get(c)));
        staged.add(oldKey == null ? SqlValue.nullValue(SqlType.BYTEA) : SqlValue.ofBytes(oldKey)); staged.add(SqlValue.ofBytes(newKey));
        (oldKey == null ? inserts : updates).append(staged);
        indexes.add(old, oldKey, values, newKey);
        references.record(old, values);
        for (Arbiter arbiter : arbiters) arbiter.record(values);
        for (ExclusionArbiter exclusion : exclusions) exclusion.record(values, newKey);
        if (returning != null) returning.add(old, values);
        affectedRows++; changed = true;
    }
    Engine.Table finish() throws IOException {
        if (!changed) return table;
        PersistentTree tree = remaining;
        if (rekeyed) try (var cursor = updates.cursor()) {
            List<SqlValue> staged;
            while ((staged = cursor.next()) != null) physical = physical.remove(staged.get(staged.size() - 2).asBytes());
        }
        for (RowSpool spool : List.of(inserts, updates)) try (var cursor = spool.cursor()) {
            List<SqlValue> staged;
            while ((staged = cursor.next()) != null) {
                byte[] key = staged.getLast().asBytes();
                if (tree.getEntry(key) != null) throw new SqlException("23505", "duplicate primary key");
                List<SqlValue> values = staged.subList(0, table.columns().size());
                // An updated row settles under its new key as an UPDATE's does, keeping each unwritten cell.
                PersistentTree.Entry previous = spool == updates ? table.rows().getEntry(staged.get(staged.size() - 2).asBytes()) : null;
                if (spool == updates && previous == null) throw new SqlException("XX001", "a conflicting row is missing from its table");
                PersistentTree.Entry entry = Encoding.entry(key, values, previous, previous == null ? null : written, database.pageLayout(), meter, table.primaryKey());
                tree = tree.put(entry); physical = physical.put(entry);
            }
        }
        return indexes.checkExclusions(indexes.apply(table.changed(physical, rowId)));
    }
    @Override public void close() { inserts.close(); updates.close(); indexes.close(); }
}
