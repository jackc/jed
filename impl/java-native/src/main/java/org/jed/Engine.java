package org.jed;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import java.util.Map;
import java.util.TreeMap;
import org.jed.storage.PersistentTree;
import org.jed.storage.TreeCapacityException;

/** Relational ownership over immutable table roots; all table access stays at the tree seam. */
final class Engine {
    /** A stored generated column has no default; its generation expression lives in {@code generated} (generated-columns.md §6). */
    /**
     * A table column. {@code type} is always erased (domain.md §2); {@code domainType} keeps a
     * declared domain use ({@code d} or {@code d[]}) and is what the catalog persists.
     */
    record Column(String name, SqlType type, boolean notNull, SqlParser.Expr defaultValue, int identity, String collation, SqlParser.StoredExpression generated, boolean virtual, SqlType domainType) {
        Column {
            if (domainType == null && type.hasDomain()) domainType = type;
            if (domainType != null && !domainType.hasDomain()) domainType = null;
            if (domainType != null) type = domainType.erased();
        }
        Column(String name, SqlType type, boolean notNull, SqlParser.Expr defaultValue, int identity, String collation, SqlParser.StoredExpression generated, boolean virtual) { this(name, type, notNull, defaultValue, identity, collation, generated, virtual, null); }
        Column(String name, SqlType type, boolean notNull, SqlParser.Expr defaultValue, int identity, String collation, SqlParser.StoredExpression generated) { this(name, type, notNull, defaultValue, identity, collation, generated, false, null); }
        Column(String name, SqlType type, boolean notNull, SqlParser.Expr defaultValue, int identity, String collation) { this(name, type, notNull, defaultValue, identity, collation, null); }
        /** A virtual generated column (generated-columns.md §5): never stored, every reference reads its expansion. */
        boolean isVirtual() { return generated != null && virtual; }
        /** The declared type: the domain use when there is one, else the type. */
        SqlType declaredType() { return domainType == null ? type : domainType; }
        Column(String name, SqlType type, boolean notNull, SqlParser.Expr defaultValue, int identity) { this(name, type, notNull, defaultValue, identity, "C"); }
        boolean isGenerated() { return generated != null; }
        Column withNotNull(boolean value) { return new Column(name, type, value, defaultValue, identity, collation, generated, virtual, domainType); }
        Column withName(String value) { return new Column(value, type, notNull, defaultValue, identity, collation, generated, virtual, domainType); }
        Column withGenerated(SqlParser.StoredExpression value) { return new Column(name, type, notNull, defaultValue, identity, collation, value, virtual && value != null, domainType); }
        Column withType(SqlType value) { return new Column(name, value, notNull, defaultValue, identity, collation, generated, virtual, null); }
        Column stored() { return virtual ? new Column(name, type, notNull, defaultValue, identity, collation, generated, false, domainType) : this; }
        Column(String name, SqlType type, boolean notNull, SqlParser.Expr defaultValue) { this(name, type, notNull, defaultValue, 0); }
    }
    record Check(String name, SqlParser.StoredExpression expression, List<HostDependencies.Dependency> hostDependencies) {
        Check(String name, SqlParser.StoredExpression expression) { this(name, expression, List.of()); }
        Check { hostDependencies = List.copyOf(hostDependencies); }
    }
    record IndexKey(int column, SqlParser.StoredExpression expression, SqlType type, boolean descending, boolean nullsFirst, String collation, GistIndex.Binding opclass) {
        IndexKey(int column, SqlParser.StoredExpression expression, SqlType type, boolean descending, boolean nullsFirst, String collation) { this(column, expression, type, descending, nullsFirst, collation, null); }
        IndexKey(int column, SqlParser.StoredExpression expression, SqlType type, boolean descending, boolean nullsFirst) { this(column, expression, type, descending, nullsFirst, "C"); }
    }
    record Index(String name, List<IndexKey> keys, boolean unique, boolean constraint, SqlParser.StoredExpression predicate, int kind, PersistentTree entries, IndexDependencies.TimeZones timezoneDependencies, GistTree gist, List<HostDependencies.Dependency> hostDependencies) {
        Index(String name, List<IndexKey> keys, boolean unique, boolean constraint, SqlParser.StoredExpression predicate, int kind, PersistentTree entries, IndexDependencies.TimeZones timezoneDependencies, GistTree gist) { this(name, keys, unique, constraint, predicate, kind, entries, timezoneDependencies, gist, List.of()); }
        Index(String name, List<IndexKey> keys, boolean unique, boolean constraint, SqlParser.StoredExpression predicate, int kind, PersistentTree entries, IndexDependencies.TimeZones timezoneDependencies) { this(name, keys, unique, constraint, predicate, kind, entries, timezoneDependencies, null); }
        Index(String name, List<IndexKey> keys, boolean unique, boolean constraint, SqlParser.StoredExpression predicate, int kind, PersistentTree entries) { this(name, keys, unique, constraint, predicate, kind, entries, IndexDependencies.TimeZones.none()); }
        Index { keys = List.copyOf(keys); hostDependencies = List.copyOf(hostDependencies); }
        Index changed(PersistentTree tree) {
            GistTree replacement = gist;
            if (kind == 2 && tree != entries) try { replacement = GistTree.build(keys, tree, gist); }
            catch (IOException failure) { throw storageError(failure); }
            return new Index(name, keys, unique, constraint, predicate, kind, tree, timezoneDependencies, replacement, hostDependencies);
        }
        org.jed.storage.PagePointer rootPointer() { return kind == 2 && gist != null ? gist.pointer() : new org.jed.storage.PagePointer(entries.rootPage(), entries.rootTag()); }
        java.util.Set<Long> physicalPages() throws IOException { return kind == 2 && gist != null ? gist.physicalPages() : entries.physicalPages(); }
    }
    record ForeignKey(String name, List<Integer> local, String parent, List<Integer> referenced, int onDelete, int onUpdate, boolean matchFull) {
        ForeignKey { local = List.copyOf(local); referenced = List.copyOf(referenced); }
    }
    record Exclusion(String name, String index, List<Integer> columns, List<String> operators) {
        Exclusion { columns = List.copyOf(columns); operators = List.copyOf(operators); }
    }
    record Table(String name, List<Column> columns, int[] primaryKey, List<int[]> unique,
                 PersistentTree rows, long nextRowId, List<Check> checks, List<Index> indexes, List<ForeignKey> foreignKeys, List<Exclusion> exclusions, Map<Integer, ColumnStatistics> statistics) {
        Table(String name, List<Column> columns, int[] primaryKey, List<int[]> unique, PersistentTree rows, long nextRowId, List<Check> checks, List<Index> indexes, List<ForeignKey> foreignKeys, List<Exclusion> exclusions) { this(name, columns, primaryKey, unique, rows, nextRowId, checks, indexes, foreignKeys, exclusions, Map.of()); }
        Table(String name, List<Column> columns, int[] primaryKey, List<int[]> unique, PersistentTree rows, long nextRowId, List<Check> checks, List<Index> indexes, List<ForeignKey> foreignKeys) { this(name, columns, primaryKey, unique, rows, nextRowId, checks, indexes, foreignKeys, List.of()); }
        Table(String name, List<Column> columns, int[] primaryKey, List<int[]> unique, PersistentTree rows, long nextRowId, List<Check> checks, List<Index> indexes) { this(name, columns, primaryKey, unique, rows, nextRowId, checks, indexes, List.of()); }
        Table(String name, List<Column> columns, int[] primaryKey, List<int[]> unique, PersistentTree rows, long nextRowId) { this(name, columns, primaryKey, unique, rows, nextRowId, List.of(), List.of()); }
        Table(String name, List<Column> columns, int[] primaryKey, List<int[]> unique, PersistentTree rows, long nextRowId, List<Check> checks) { this(name, columns, primaryKey, unique, rows, nextRowId, checks, List.of()); }
        Table { statistics = java.util.Collections.unmodifiableMap(new TreeMap<>(statistics)); exclusions = List.copyOf(exclusions); foreignKeys = List.copyOf(foreignKeys); indexes = List.copyOf(indexes); checks = List.copyOf(checks); columns = List.copyOf(columns); primaryKey = primaryKey.clone(); unique = List.copyOf(unique); }
        List<SqlType> types() { return columns.stream().map(Column::type).toList(); }
        int column(String name) {
            for (int i = 0; i < columns.size(); i++) if (columns.get(i).name.equals(name)) return i;
            throw new SqlException("42703", "column does not exist: " + name);
        }
        /** One FROM item's columns; a reference to a virtual generated column reads its expansion (generated-columns.md §5). */
        List<ScalarPlan.Binding> bindings(String alias) {
            Object relation = new Object();
            return columns.stream().map(c -> new ScalarPlan.Binding(List.of(alias == null ? name : alias), c.name, c.type, false, false, CollationDerivation.collatable(c.type) ? CollationDerivation.implicit(c.collation) : CollationDerivation.NONE).catalog(c.name, c.notNull)
                .relation(relation, c.isVirtual() ? new ScalarPlan.Virtual(name, c.name, c.generated, c.type) : null)).toList();
        }
        /** The columns as stored slots: a generation expression resolves a generated column as itself (generated-columns.md §2.3). */
        List<ScalarPlan.Binding> rawBindings(String alias) {
            return columns.stream().map(c -> new ScalarPlan.Binding(List.of(alias == null ? name : alias), c.name, c.type, false, false, CollationDerivation.collatable(c.type) ? CollationDerivation.implicit(c.collation) : CollationDerivation.NONE).catalog(c.name, c.notNull)).toList();
        }
        boolean hasVirtual() { return columns.stream().anyMatch(Column::isVirtual); }
        /** Marks {@code bindings} (this table's columns, in order) as one relation instance, with its virtual columns' expansions. */
        List<ScalarPlan.Binding> relation(List<ScalarPlan.Binding> bindings) {
            Object relation = new TableRelation.Reference(primaryKey); List<ScalarPlan.Binding> result = new ArrayList<>(bindings.size());
            for (int c = 0; c < bindings.size(); c++) { Column column = columns.get(c); result.add(bindings.get(c).relation(relation, column.isVirtual() ? new ScalarPlan.Virtual(name, column.name, column.generated, column.type) : null)); }
            return result;
        }
        Table changed(PersistentTree tree, long rowId) {
            Map<Integer,ColumnStatistics> facts = statistics;
            if (tree != rows && !statistics.isEmpty()) { facts = new TreeMap<>(); for (var entry : statistics.entrySet()) facts.put(entry.getKey(), entry.getValue().markStale()); }
            return new Table(name, columns, primaryKey, unique, tree, rowId, checks, indexes, foreignKeys, exclusions, facts);
        }
        Table withStatistics(Map<Integer,ColumnStatistics> facts) { return new Table(name, columns, primaryKey, unique, rows, nextRowId, checks, indexes, foreignKeys, exclusions, facts); }
        Table withIndexes(List<Index> replacement) { return new Table(name, columns, primaryKey, unique, rows, nextRowId, checks, replacement, foreignKeys, exclusions, statistics); }
        Table withExclusions(List<Exclusion> replacement) { return new Table(name, columns, primaryKey, unique, rows, nextRowId, checks, indexes, foreignKeys, replacement, statistics); }
        Table withForeignKeys(List<ForeignKey> replacement) { return new Table(name, columns, primaryKey, unique, rows, nextRowId, checks, indexes, replacement, exclusions, statistics); }
    }
    record ViewDependency(int kind, String name, List<String> columns) { ViewDependency { columns = List.copyOf(columns); } }
    record ViewColumn(String name, String defaultText) {}
    static final class View {
        private final String name, definition;
        private final List<ViewColumn> columns;
        private final List<ViewDependency> dependencies;
        private final int checkOption, flags;
        private volatile SqlParser.Statement parsed;
        View(String name, List<ViewColumn> columns, String definition, List<ViewDependency> dependencies, int checkOption, int flags) {
            this.name = name; this.columns = List.copyOf(columns); this.definition = definition;
            this.dependencies = dependencies.stream().sorted((a, b) -> { int order = SqlText.compare(a.name(), b.name()); return order == 0 ? Integer.compare(a.kind(), b.kind()) : order; }).toList();
            this.checkOption = checkOption; this.flags = flags;
        }
        String name() { return name; }
        String definition() { return definition; }
        List<ViewColumn> columns() { return columns; }
        List<ViewDependency> dependencies() { return dependencies; }
        int checkOption() { return checkOption; }
        int flags() { return flags; }
        /** A materialized view's view half (materialized-views.md §5): view_flags bit 2; bit 3 is populated. */
        boolean materialized() { return (flags & Matviews.MATERIALIZED) != 0; }
        boolean populated() { return (flags & Matviews.POPULATED) != 0; }
        View withFlags(int value) { return new View(name, columns, definition, dependencies, checkOption, value); }
        SqlParser.Statement query() {
            SqlParser.Statement query = parsed;
            if (query != null) return query;
            synchronized (this) {
                if (parsed != null) return parsed;
                try {
                    query = new SqlParser(definition).parseStatement();
                    if (writes(query)) throw new SqlException("XX003", "stored view definition is not a read query");
                    parsed = query; return query;
                } catch (SqlException error) { throw StoredDefinitions.error("view \"" + name + "\""); }
            }
        }
        @Override public boolean equals(Object other) {
            return other instanceof View view && name.equals(view.name) && columns.equals(view.columns) && definition.equals(view.definition)
                && dependencies.equals(view.dependencies) && checkOption == view.checkOption && flags == view.flags;
        }
        @Override public int hashCode() { return java.util.Objects.hash(name, columns, definition, dependencies, checkOption, flags); }
    }
    record Sequence(String name, long increment, long minimum, long maximum, long start, long cache, long last,
                    boolean cycle, boolean called, String owner, int ownerColumn) {}
    record CollationReference(String name, String unicodeVersion, String cldrVersion, String description, boolean isDefault) {}
    record Snapshot(Map<String, Table> tables, Map<String, SqlType> types, Map<String, View> views, Map<String, Sequence> sequences, long version, Map<String, CollationReference> collations, Map<String, Snapshot> domains, Map<String, String> tempActions, List<RoutineCatalog.Definition> routines) {
        Snapshot(Map<String, Table> tables, Map<String, SqlType> types, Map<String, View> views, Map<String, Sequence> sequences, long version, Map<String, CollationReference> collations, Map<String, Snapshot> domains, Map<String, String> tempActions) { this(tables, types, views, sequences, version, collations, domains, tempActions, List.of()); }
        Snapshot withRoutines(List<RoutineCatalog.Definition> value) {
            return new Snapshot(tables, types, views, sequences, version, collations, domains, tempActions, value);
        }
        Snapshot(Map<String, Table> tables, Map<String, SqlType> types, Map<String, View> views, Map<String, Sequence> sequences, long version, Map<String, CollationReference> collations, Map<String, Snapshot> domains) { this(tables, types, views, sequences, version, collations, domains, Map.of()); }
        Snapshot(Map<String, Table> tables, Map<String, SqlType> types, Map<String, View> views, Map<String, Sequence> sequences, long version, Map<String, CollationReference> collations) { this(tables, types, views, sequences, version, collations, Map.of()); }
        Snapshot(Map<String, Table> tables, Map<String, SqlType> types, Map<String, View> views, Map<String, Sequence> sequences, long version) { this(tables, types, views, sequences, version, Map.of()); }
        Snapshot { routines = List.copyOf(routines); tempActions = Map.copyOf(tempActions); domains = java.util.Collections.unmodifiableMap(new TreeMap<>(domains)); collations = java.util.Collections.unmodifiableMap(new TreeMap<>(collations)); tables = java.util.Collections.unmodifiableMap(new TreeMap<>(tables)); types = java.util.Collections.unmodifiableMap(new TreeMap<>(types)); views = java.util.Collections.unmodifiableMap(new TreeMap<>(views)); sequences = java.util.Collections.unmodifiableMap(new TreeMap<>(sequences)); }
        Snapshot(Map<String, Table> tables, Map<String, SqlType> types, Map<String, View> views, long version) { this(tables, types, views, Map.of(), version); }
        Snapshot(Map<String, Table> tables, Map<String, SqlType> types, long version) { this(tables, types, Map.of(), version); }
        Snapshot(Map<String, Table> tables, long version) { this(tables, Map.of(), version); }
        Snapshot withoutDomains() { return domains.getOrDefault("main", this); }
        Snapshot domain(String name) {
            if (name.equals("main")) return withoutDomains();
            Snapshot found = domains.get(name);
            if (found == null) throw new SqlException("42P01", "database \"" + name + "\" is not attached");
            return found;
        }
        Snapshot withDomains(Map<String, Snapshot> values) {
            if (values.isEmpty()) return withoutDomains();
            var combined = new TreeMap<>(values); combined.put("main", withoutDomains());
            return new Snapshot(tables, types, views, sequences, version, collations, combined, tempActions, routines);
        }
        Snapshot withDomain(String name, Snapshot value) {
            value = value.withoutDomains();
            if (name.equals("main")) return domains.isEmpty() ? value : value.withDomains(domains);
            var combined = new TreeMap<>(domains); combined.put("main", withoutDomains()); combined.put(name, value);
            return new Snapshot(tables, types, views, sequences, version, collations, combined, tempActions, routines);
        }
        private Snapshot mainChanged(Snapshot value) { value = value.withRoutines(routines).withTempActions(tempActions); return domains.isEmpty() ? value : value.withDomains(domains); }
        Snapshot withTempActions(Map<String, String> actions) {
            Snapshot value = new Snapshot(tables, types, views, sequences, version, collations, Map.of(), actions, routines);
            return domains.isEmpty() ? value : value.withDomains(domains);
        }
        Snapshot withTempAction(String name, String action) { var next = new TreeMap<>(tempActions); next.put(name, action); return withTempActions(next); }
        Snapshot renameTempAction(String before, String after) { if (!tempActions.containsKey(before)) return this; var next = new TreeMap<>(tempActions); next.put(after, next.remove(before)); return withTempActions(next); }
        Snapshot putSequence(Sequence sequence) { var next = new TreeMap<>(sequences); next.put(sequence.name(), sequence); return mainChanged(new Snapshot(tables, types, views, next, version, collations)); }
        Snapshot dropSequence(String name) { var next = new TreeMap<>(sequences); next.remove(name); return mainChanged(new Snapshot(tables, types, views, next, version, collations)); }
        Snapshot useCollation(Collation collation) {
            if (collation == Collation.C || collations.containsKey(collation.name())) return this;
            var next = new TreeMap<>(collations); next.put(collation.name(), new CollationReference(collation.name(), collation.unicodeVersion(), collation.cldrVersion(), "", false));
            return mainChanged(new Snapshot(tables, types, views, sequences, version, next));
        }
        static Snapshot empty() { return new Snapshot(Map.of(), 0); }
        Snapshot put(Table table) { var next = new TreeMap<>(tables); next.put(table.name, table); return mainChanged(new Snapshot(next, types, views, sequences, version, collations)); }
        Snapshot putType(SqlType type) { var next = new TreeMap<>(types); next.put(type.name(), type); return mainChanged(new Snapshot(tables, next, views, sequences, version, collations)); }
        Snapshot dropType(String name) { var next = new TreeMap<>(types); next.remove(name); return mainChanged(new Snapshot(tables, next, views, sequences, version, collations)); }
        Snapshot drop(String name) { var next = new TreeMap<>(tables); next.remove(name); var actions = new TreeMap<>(tempActions); actions.remove(name); return mainChanged(new Snapshot(next, types, views, sequences, version, collations)).withTempActions(actions); }
        Snapshot withViews(Map<String, View> value) { return views.equals(value) ? this : mainChanged(new Snapshot(tables, types, value, sequences, version, collations)); }
        Snapshot putView(View view) { var next = new TreeMap<>(views); next.put(view.name(), view); return mainChanged(new Snapshot(tables, types, next, sequences, version, collations)); }
        Snapshot dropView(String name) {
            var next = new TreeMap<>(views); View removed = next.remove(name);
            // Dropping a materialized view drops both halves (materialized-views.md §9).
            Map<String, Table> remaining = tables;
            if (removed != null && removed.materialized()) { var without = new TreeMap<>(tables); without.remove(name); remaining = without; }
            return mainChanged(new Snapshot(remaining, types, next, sequences, version, collations));
        }
    }
    private record Savepoint(String name, Snapshot snapshot, Sequences.History history) {}
    private final Database database;
    private final Session session;
    private Snapshot working;
    private Snapshot base;
    private Sequences.History sequenceHistory = Sequences.History.empty(), transactionHistory;
    private Database.Pin transactionPin;
    private ForeignKeys.Deferred deferredReferences;
    private long mutationAffected;
    private Database mutationDatabase;
    private Snapshot mutationPendingRoot;
    private String mutationDomain = "main";
    private Database storageDatabase() { return mutationDatabase == null ? database : mutationDatabase; }
    private boolean explicit;
    private boolean readOnly;
    /** The current transaction's clock cell (transactions.md §7): new at every begin and at each autocommit statement. */
    private TransactionClock clock = new TransactionClock();
    TransactionClock statementClock() { if (!explicit) clock = new TransactionClock(); return clock; }
    private boolean failed;
    private boolean writer;
    private final List<Savepoint> savepoints = new ArrayList<>();

    Engine(Database database, Session session) { this.database = database; this.session = session; }
    void openReadHandle() {
        transactionPin = database.pinSnapshot(session); base = working = transactionPin.snapshot(); explicit = true; readOnly = true; transactionHistory = sequenceHistory; clock = new TransactionClock();
    }
    QueryPlan prepare(SqlParser.Statement statement, SqlValue[] args, CostMeter meter) { return prepare(statement, args, meter, args.length); }
    QueryPlan prepare(SqlParser.Statement statement, SqlValue[] args, CostMeter meter, int parameterCount) {
        try (var tracking = org.jed.storage.PendingBytes.tracking(session.maxQueryMemoryBytes() != 0)) {
            Environment prior = HostTypes.CURRENT.get(); HostTypes.CURRENT.set(meter.environment());
            CostMeter outer = SqlAggregates.CURRENT.get(); SqlAggregates.CURRENT.set(meter);
            try { return prepareTracked(statement, args, meter, parameterCount); } finally { HostTypes.CURRENT.set(prior); SqlAggregates.CURRENT.set(outer); }
        }
    }
    private QueryPlan prepareTracked(SqlParser.Statement statement, SqlValue[] args, CostMeter meter, int parameterCount) {
        if (session.readHandle() && (writes(statement) || statement instanceof SqlParser.Transaction)) throw new SqlException("25006", "read handle cannot modify the database or transaction");
        if (transactionPin != null && !(statement instanceof SqlParser.Transaction transaction && transaction.action().equals("rollback"))) transactionPin.check();
        if (statement instanceof SqlParser.Transaction command) return transaction(command, meter);
        if (failed) throw new SqlException("25P02", "transaction is aborted");
        boolean writes = writes(statement);
        boolean temporaryWrite = writes && DomainRouting.tempOnly(statement, explicit ? working : database.snapshot(session));
        if (writes && !temporaryWrite && explicit && readOnly) throw new SqlException("25006", "read-only transaction");
        boolean automaticWriter = writes && !temporaryWrite && !explicit;
        if (automaticWriter) { database.acquireWriter(session, meter); writer = true; }
        Database.Pin pin = null;
        Returning returning = null;
        QueryEnvironment environment = null;
        try {
            pin = writes ? null : explicit ? database.pin(session, working) : database.pinSnapshot(session);
            Snapshot snapshot = pin == null ? explicit ? working : database.snapshot(session) : pin.snapshot();
            meter.pendingBytes(PendingMemory.bytes(snapshot));
            meter.routines = snapshot.routines();
            ViewLimits.check(statement, snapshot.views());
            ParameterBindings.bind(statement, snapshot, args, parameterCount, meter);
            environment = new QueryEnvironment((query, scope) -> read(query, snapshot, args, scope), args, meter);
            environment.readRoot = snapshot;
            environment.namedTypes(snapshot.types());
            if (!meter.routines.isEmpty()) HostCasts.registry(environment.resolver());
            meter.collations(snapshot.collations());
            environment.sequences(new Sequences(snapshot, sequenceHistory));
            session.privileges().check(statement, snapshot, environment);
            Matviews.checkPopulated(statement, snapshot);
            if (!writes) {
                QueryPlan plan = read(statement, snapshot, args, environment);
                if (statement instanceof SqlParser.Explain || !environment.sequences().mutating()) return pinned(plan, pin, environment);
                boolean temporarySequence = environment.sequences().temporaryOnly();
                plan.close(); pin.close(); pin = null; environment.close(); environment = null;
                return sequenceQuery(statement, args, meter, temporarySequence);
            }
            if (statement instanceof SqlParser.With with) {
                MutationResult execution = writableStatement(with, snapshot, args, meter, environment);
                try {
                    Snapshot changed = environment.sequences().apply(execution.snapshot());
                meter.pendingBytes(PendingMemory.bytes(changed));
                    if (explicit) working = changed;
                    else if (changed != snapshot) database.publish(session, snapshot, TempTables.applyCommit(changed));
                    sequenceHistory = environment.sequences().history();
                    environment.close(); return execution.result();
                } catch (RuntimeException | Error failure) { execution.result().close(); throw failure; }
            }
            MutationResult execution = mutate(statement, snapshot, snapshot, args, meter, environment);
            try {
                Snapshot changed = environment.sequences().apply(execution.snapshot());
                meter.pendingBytes(PendingMemory.bytes(changed));
                if (explicit) working = changed; else if (changed != snapshot) database.publish(session, snapshot, TempTables.applyCommit(changed));
                sequenceHistory = environment.sequences().history(); environment.close(); return execution.result();
            } catch (RuntimeException | Error failure) { execution.result().close(); throw failure; }
        } catch (IOException failure) { if (pin != null) pin.close(); if (returning != null) returning.close(); if (environment != null) environment.close(); throw storageError(failure); }
        catch (RuntimeException | Error failure) { if (pin != null) pin.close(); if (returning != null) returning.close(); if (environment != null) environment.close(); throw failure; }
        finally { if (automaticWriter) { writer = false; database.releaseWriter(session); } }
    }
    private QueryPlan sequenceQuery(SqlParser.Statement statement, SqlValue[] args, CostMeter meter, boolean temporary) {
        if (explicit && readOnly && !temporary) throw new SqlException("25006", "sequence advance in read-only transaction");
        boolean automatic = !explicit && !temporary;
        if (automatic) { database.acquireWriter(session, meter); writer = true; }
        QueryPlan result = null;
        try {
            Snapshot snapshot = explicit ? working : database.snapshot(session);
            try (QueryEnvironment environment = new QueryEnvironment((query, scope) -> read(query, snapshot, args, scope), args, meter)) {
                environment.readRoot = snapshot;
                environment.namedTypes(snapshot.types());
                meter.routines = snapshot.routines();
                meter.collations(snapshot.collations()); environment.sequences(new Sequences(snapshot, sequenceHistory));
                result = collectResult(read(statement, snapshot, args, environment), meter);
                Snapshot changed = environment.sequences().apply(snapshot);
                if (explicit) working = changed; else if (changed != snapshot) database.publish(session, snapshot, TempTables.applyCommit(changed));
                sequenceHistory = environment.sequences().history(); return result;
            }
        } catch (RuntimeException | Error failure) { if (result != null) result.close(); throw failure; }
        finally { if (automatic) { writer = false; database.releaseWriter(session); } }
    }

    private record MutationResult(Snapshot snapshot, QueryPlan result) {}
    private MutationResult mutate(SqlParser.Statement statement, Snapshot snapshot, Snapshot pending, SqlValue[] args, CostMeter meter, QueryEnvironment environment) throws IOException {
        if (statement instanceof SqlParser.Reindex reindex && (reindex.target().equals("database") || reindex.target().equals("system"))) {
            if (explicit) { failed = true; throw new SqlException("25001", "REINDEX form cannot run inside a transaction block"); }
            String domain = reindex.name() == null ? "main" : name(reindex.name()); if (domain.equals("temp") || !domain.equals("main") && !snapshot.domains().containsKey(domain)) throw unsupported("unknown database for REINDEX"); snapshot.domain(domain); database.requireWritable(domain);
            List<String> domains = domain.equals("main") ? List.of("main", "temp") : List.of(domain);
            for (String selected : domains) { Snapshot before = pending.domain(selected); Snapshot after = Reindex.run(new SqlParser.Reindex(reindex.target(), null, reindex.concurrently()), before, environment, database.domainDatabase(session, selected), session.workMem()); if (before != after) pending = pending.withDomain(selected, after); }
            return new MutationResult(pending, emptyPlan());
        }
        List<SqlParser.Statement> drops = DomainRouting.splitDrop(statement, snapshot);
        if (drops.size() > 1) { for (SqlParser.Statement drop : drops) { MutationResult result = mutate(drop, snapshot, pending, args, meter, environment); pending = result.snapshot(); result.result().close(); } return new MutationResult(pending, emptyPlan()); }
        if (matviewStatement(statement, snapshot)) return matview(statement, snapshot, pending, args, meter, environment);
        ViewWrites.Expanded expanded = ViewWrites.expand(statement, snapshot, environment);
        statement = expanded.statement();
        DomainRouting.Route route = DomainRouting.route(statement, snapshot);
        DomainRouting.validate(statement, snapshot, route.domain());
        database.requireWritable(route.domain());
        Snapshot local = snapshot.domain(route.domain()), staged = pending.domain(route.domain());
        Database previousDatabase = mutationDatabase; String previousDomain = mutationDomain; Snapshot previousPending = mutationPendingRoot;
        mutationPendingRoot = pending;
        mutationDatabase = database.domainDatabase(session, route.domain()); mutationDomain = route.domain();
        if (deferredReferences != null) deferredReferences.domain = mutationDomain;
        try {
            if (route.domain().equals("temp")) session.checkTempStorage();
            SqlParser.Name target = DomainRouting.target(route.statement());
            if ((route.domain().equals("main") || route.domain().equals("temp")) && (route.statement() instanceof SqlParser.CreateTable || route.statement() instanceof SqlParser.CreateView || route.statement() instanceof SqlParser.CreateSequence || route.statement() instanceof SqlParser.CreateIndex)) {
                Snapshot other = snapshot.domains().get(route.domain().equals("main") ? "temp" : "main");
                SqlParser.Name createdName = route.statement() instanceof SqlParser.CreateIndex index ? index.name() : target;
                if (createdName != null && !createdName.parts().isEmpty() && other != null && relationTaken(other, name(createdName))) {
                    boolean ifNotExists = switch (route.statement()) { case SqlParser.CreateTable create -> create.ifNotExists(); case SqlParser.CreateView create -> create.ifNotExists(); case SqlParser.CreateSequence create -> create.ifNotExists(); case SqlParser.CreateIndex create -> create.ifNotExists(); default -> false; };
                    if (ifNotExists) return new MutationResult(pending, emptyPlan());
                    throw new SqlException("42P07", "relation already exists in visible scope");
                }
            }
            if (route.statement() instanceof SqlParser.DropType drop && snapshot.domains().containsKey("temp"))
                for (SqlParser.Name type : drop.names()) if (snapshot.domain("temp").tables().values().stream().anyMatch(table -> table.columns().stream().anyMatch(column -> dependsOn(column.declaredType(), name(type))))) throw new SqlException("2BP01", "type has temporary dependent columns");
            Snapshot original = local;
            boolean includeTempViews = route.domain().equals("main") && (statement instanceof SqlParser.DropTable
                || statement instanceof SqlParser.DropView || statement instanceof SqlParser.DropSequence || statement instanceof SqlParser.AlterTable
                || statement instanceof SqlParser.AlterSequence || statement instanceof SqlParser.DropFunction || statement instanceof SqlParser.RenameFunction);
            java.util.Set<String> temporaryViews = includeTempViews ? snapshot.domain("temp").views().keySet() : java.util.Set.of();
            if (!temporaryViews.isEmpty()) {
                var visible = new TreeMap<>(local.views()); visible.putAll(snapshot.domain("temp").views()); local = local.withViews(visible);
                var stagedVisible = new TreeMap<>(staged.views()); stagedVisible.putAll(pending.domain("temp").views()); staged = staged.withViews(stagedVisible);
            }
            MutationResult result;
            if (route.statement() instanceof SqlParser.CreateTable create && create.asQuery() instanceof SqlParser.With with && writes(with)) {
                if (relationTaken(local, name(create.name()))) { if (create.ifNotExists()) return new MutationResult(pending, emptyPlan()); throw new SqlException("42P07", "table already exists"); }
                if (create.withData()) {
                    MutationResult input = writableStatement(with, snapshot, args, meter, environment);
                    pending = input.snapshot(); staged = pending.domain(route.domain());
                    result = new MutationResult(createFromPlan(create, staged, environment, input.result()), emptyPlan());
                } else result = new MutationResult(createFromPlan(create, staged, environment, read(with, snapshot, args, environment.shape())), emptyPlan());
            } else {
                ddlTemp = route.domain().equals("main") && pending.domains().containsKey("temp") ? pending.domain("temp") : null;
                try { result = mutateLocal(route.statement(), local, staged, args, meter, environment, expanded.checks()); } finally { ddlTemp = null; }
            }
            if (route.statement() instanceof SqlParser.AlterDomain renamed && renamed.action().equals("rename") && result.snapshot() != staged && pending.domains().containsKey("temp")) {
                Snapshot temp = pending.domain("temp"); Map<String, Table> tables = new TreeMap<>(); boolean changed = false;
                for (var entry : temp.tables().entrySet()) { Table table = DomainDdl.renameColumns(entry.getValue(), name(renamed.name()), renamed.newName()); changed |= table != entry.getValue(); tables.put(entry.getKey(), table); }
                if (changed) pending = pending.withDomain("temp", new Snapshot(tables, temp.types(), temp.views(), temp.sequences(), temp.version(), temp.collations(), Map.of(), temp.tempActions()));
            }
            if (route.statement() instanceof SqlParser.AlterTable alter)
                revalidateViews(local, result.snapshot(), name(alter.table()), local.views().containsKey(name(alter.table())) ? 1 : 0, false, environment);
            else if (route.statement() instanceof SqlParser.CreateView create && create.replace() && local.views().containsKey(name(create.name())))
                revalidateViews(local, result.snapshot(), name(create.name()), 1, true, environment);
            if (!temporaryViews.isEmpty()) {
                var mainViews = new TreeMap<>(result.snapshot().views()); var tempViews = new TreeMap<>(pending.domain("temp").views());
                for (String viewName : temporaryViews) { View edited = mainViews.remove(viewName); if (edited == null) tempViews.remove(viewName); else tempViews.put(viewName, edited); }
                Snapshot temp = pending.domain("temp"); Snapshot editedTemp = temp.withViews(tempViews);
                if (editedTemp != temp) pending = pending.withDomain("temp", editedTemp);
                Snapshot editedMain = result.snapshot().withViews(mainViews);
                if (result.snapshot() == local) editedMain = original;
                result = new MutationResult(editedMain, result.result());
            }
            if (route.statement() instanceof SqlParser.AlterType alterType && result.snapshot() != staged && pending.domains().containsKey("temp")) {
                SqlType changedType = result.snapshot().types().get(name(alterType.name()));
                Snapshot temp = pending.domain("temp"), refreshed = changedType == null ? temp : EnumDdl.refreshTables(temp, changedType);
                if (refreshed != temp) pending = pending.withDomain("temp", refreshed);
            }
            if (route.domain().equals("temp") && route.statement() instanceof SqlParser.CreateTable create && result.snapshot() != staged && create.onCommit() != null)
                result = new MutationResult(result.snapshot().withTempAction(name(create.name()), create.onCommit()), result.result());
            return new MutationResult(result.snapshot() == staged ? pending : pending.withDomain(route.domain(), result.snapshot()), result.result());
        } finally { mutationDatabase = previousDatabase; mutationDomain = previousDomain; mutationPendingRoot = previousPending; }
    }
    private Snapshot writePhase(Snapshot local, CostMeter meter) {
        meter.pendingBytes(PendingMemory.bytes(mutationPendingRoot == null ? local : mutationPendingRoot.withDomain(mutationDomain, local)));
        return local;
    }
    private MutationResult mutateLocal(SqlParser.Statement statement, Snapshot snapshot, Snapshot pending, SqlValue[] args, CostMeter meter, QueryEnvironment environment, List<ViewWrites.Check> checks) throws IOException {
        ViewWrites.Checks viewChecks = new ViewWrites.Expanded(statement, checks).resolve(snapshot, environment);
        Returning returning = null;
        if (statement instanceof SqlParser.Merge merge) {
            MergePlan.Result execution = merge(merge, snapshot, pending, args, environment, viewChecks);
            return new MutationResult(execution.snapshot(), execution.rows());
        }
        long savedAffected = mutationAffected; mutationAffected = 0;
        try {
            Snapshot changed;
            if (statement instanceof SqlParser.Analyze analyze) changed = analyze(analyze, snapshot, args, environment);
            else if (statement instanceof SqlParser.CreateTable create) changed = create(create, snapshot, args, environment);
            else if (statement instanceof SqlParser.CreateView create) changed = createView(create, snapshot, environment);
            else if (statement instanceof SqlParser.DropView drop) changed = dropView(validateDropView(drop, snapshot), snapshot);
            else if (statement instanceof SqlParser.CreateSequence create) changed = createSequence(create, snapshot, environment);
            else if (statement instanceof SqlParser.AlterSequence alter) changed = alterSequence(alter, snapshot, environment);
            else if (statement instanceof SqlParser.DropSequence drop) changed = dropSequence(drop, snapshot);
            else if (statement instanceof SqlParser.CreateIndex create) changed = createIndex(create, snapshot, args, environment);
            else if (statement instanceof SqlParser.DropIndex drop) changed = dropIndex(drop, snapshot);
            else if (statement instanceof SqlParser.Reindex command) {
                if (explicit && (command.concurrently() || command.target().equals("database") || command.target().equals("system"))) { failed = true; throw new SqlException("25001", "REINDEX form cannot run inside a transaction block"); }
                changed = Reindex.run(command, snapshot, environment, storageDatabase(), session.workMem());
            }
            else if (statement instanceof SqlParser.AlterTable alter) changed = alter(alter, snapshot, args, environment);
            else if (statement instanceof SqlParser.CreateOperator || statement instanceof SqlParser.DropOperators
                    || statement instanceof SqlParser.CreateCast || statement instanceof SqlParser.DropCast)
                changed = SqlBindings.apply(statement, snapshot, environment, this);
            else if (statement instanceof SqlParser.CreateAggregate create) changed = SqlAggregates.create(create, snapshot, environment);
            else if (statement instanceof SqlParser.DropAggregate drop) changed = SqlAggregates.drop(drop, snapshot, environment, this);
            else if (statement instanceof SqlParser.CreateFunction create) changed = SqlFunctions.create(create, snapshot, environment);
            else if (statement instanceof SqlParser.DropFunction drop) changed = SqlFunctions.drop(drop, snapshot, environment, this);
            else if (statement instanceof SqlParser.RenameFunction rename) changed = SqlFunctions.rename(rename, snapshot, environment);
            else if (statement instanceof SqlParser.CreateType create) changed = createType(create, snapshot, environment);
            else if (statement instanceof SqlParser.DropType drop) changed = DomainDdl.withTemp(ddlTemp, () -> DomainDdl.drop(drop.names(), drop.ifExists(), drop.cascade(), false, snapshot, this));
            else if (statement instanceof SqlParser.CreateEnum create) changed = EnumDdl.create(create, snapshot);
            else if (statement instanceof SqlParser.CreateDomain create) changed = DomainDdl.create(create, snapshot, environment);
            else if (statement instanceof SqlParser.AlterDomain alter) changed = DomainDdl.withTemp(ddlTemp, () -> DomainDdl.alter(alter, snapshot, environment));
            else if (statement instanceof SqlParser.DropDomain drop) changed = DomainDdl.withTemp(ddlTemp, () -> DomainDdl.drop(drop.names(), drop.ifExists(), drop.cascade(), true, snapshot, this));
            else if (statement instanceof SqlParser.AlterType alter) {
                changed = EnumDdl.alter(alter, snapshot);
                var typeName = name(alter.name());
                SqlFunctions.verifyShape(changed, typeName, changed.types().get(typeName), environment);
            }
            else if (statement instanceof SqlParser.DropTable drop) changed = drop(drop, snapshot);

            else if (statement instanceof SqlParser.Insert insert) {
                if (!insert.returning().isEmpty()) returning = new Returning(table(snapshot, insert.table()), insert.alias(), insert.returning(), insert.oldAlias(), insert.newAlias(), false, args, environment);
                changed = insert(insert, snapshot, pending, args, meter, returning, environment, viewChecks);
            } else if (statement instanceof SqlParser.Update update) {
                if (!update.returning().isEmpty()) returning = new Returning(table(snapshot, update.table()), update.alias(), update.returning(), update.oldAlias(), update.newAlias(), false, args, environment);
                changed = update(update, snapshot, pending, args, meter, returning, environment, viewChecks);
            } else if (statement instanceof SqlParser.Delete delete) {
                if (!delete.returning().isEmpty()) returning = new Returning(table(snapshot, delete.table()), delete.alias(), delete.returning(), delete.oldAlias(), delete.newAlias(), true, args, environment);
                changed = delete(delete, snapshot, pending, args, meter, returning, environment);
            } else throw unsupported("data-modifying CTE statement");
            long affected = statement instanceof SqlParser.Insert || statement instanceof SqlParser.Update
                || statement instanceof SqlParser.Delete || statement instanceof SqlParser.Analyze ? mutationAffected : -1;
            if (statement instanceof SqlParser.CreateTable create && create.asQuery() != null && create.withData() && changed != snapshot)
                affected = table(changed, create.name()).rows().size();
            return new MutationResult(changed, QueryPlan.counted(returning == null ? emptyPlan() : returning.finish(meter), affected));
        } catch (IOException | RuntimeException | Error failure) { if (returning != null) returning.close(); throw failure; }
        finally { mutationAffected = savedAffected; }
    }
private MutationResult writableStatement(SqlParser.With with, Snapshot snapshot, SqlValue[] args, CostMeter meter, QueryEnvironment environment) throws IOException {
    try (ForeignKeys.Deferred deferred = new ForeignKeys.Deferred()) {
        deferredReferences = deferred;
        MutationResult execution = writableWith(with, snapshot, args, meter, environment);
        try { deferred.validate(execution.snapshot()); return execution; }
        catch (IOException | RuntimeException | Error failure) { execution.result().close(); throw failure; }
    } finally { deferredReferences = null; }
}
    private MutationResult writableWith(SqlParser.With with, Snapshot snapshot, SqlValue[] args, CostMeter meter, QueryEnvironment environment) throws IOException {
        boolean measured = meter.writeMetrics != null;
        long started = meter.cost(); PlanNode estimate = null;
        if (measured) {
            boolean previous = environment.explainProbe(); environment.explainProbe(true);
            try (QueryPlan metadata = read(with, snapshot, args, environment)) { metadata.requireAnalyze(); estimate = metadata.explain(false); }
            finally { environment.explainProbe(previous); }
        }
        QueryEnvironment scope = environment.fork(); Snapshot pending = snapshot;
        java.util.Set<String> names = new java.util.HashSet<>();
        List<Integer> order = with.recursive() ? recursiveOrder(with.ctes()) : java.util.stream.IntStream.range(0, with.ctes().size()).boxed().toList();
        for (int position = 0; position < order.size(); position++) {
            int i = order.get(position);
            SqlParser.Cte cte = with.ctes().get(i);
            if (!names.add(cte.name())) throw new SqlException("42712", "duplicate CTE name");
            SearchCycle.requireRecursive(cte, with.recursive());
            if (writes(cte.body())) {
                MutationResult execution = measuredMutation(cte.body(), snapshot, pending, args, meter, scope);
                pending = execution.snapshot();
                QueryPlan result = execution.result();
                CtePlan definition = new CtePlan(() -> result, cte.columns(), true).sideEffectsOnly(result.types().isEmpty());
                scope.cte(cte.name(), definition); definition.eager(meter);
            } else {
                QueryEnvironment bodyScope = scope.body();
                if (with.recursive() && CteReferences.count(cte.body(), cte.name()) != 0) {
                    scope.cte(cte.name(), new CtePlan(() -> new RecursivePlan(cte, bodyScope), List.of(), true).correlated(bodyScope.correlated));
                    continue;
                }
                int references = CteReferences.count(with.body(), cte.name());
                for (int later = position + 1; later < order.size(); later++) {
                    int j = order.get(later);
                    SqlParser.Statement body = with.ctes().get(j).body(); int count = CteReferences.count(body, cte.name());
                    references += count;
                }
                boolean materialized = writes(cte.body()) || "materialized".equals(cte.materialization()) || references > 1 && !"not_materialized".equals(cte.materialization());
                CtePlan definition = new CtePlan(() -> read(cte.body(), snapshot, args, bodyScope), cte.columns(), materialized).correlated(bodyScope.correlated).inline(references == 1 ? cte.body() : null, bodyScope);
                scope.cte(cte.name(), definition);
                if (materialized) definition.eager(meter);
            }
        }
        QueryPlan result;
        if (writes(with.body())) {
            MutationResult body = measuredMutation(with.body(), snapshot, pending, args, meter, scope);
            pending = body.snapshot(); result = body.result();
        } else result = collectResult(read(with.body(), snapshot, args, scope), meter);
        if (measured) {
            List<PlanNode> children = new ArrayList<>();
            for (SqlParser.Cte cte : with.ctes()) children.add(scope.cte(cte.name()).actualDefinition(cte.name(), false));
            children.add(result.actualPlan(false));
            PlanNode actual = new PlanNode(estimate.label(), estimate.detail(), estimate.rows(), meter.cost() - started, children, estimate.lane());
            result = new CapturedPlan(result, estimate, actual);
        }
        return new MutationResult(pending, result);
    }
    private MutationResult measuredMutation(SqlParser.Statement statement, Snapshot snapshot, Snapshot pending, SqlValue[] args, CostMeter meter, QueryEnvironment scope) throws IOException {
        if (meter.writeMetrics == null) return mutate(statement, snapshot, pending, args, meter, scope);
        boolean previous = scope.explainProbe(); scope.explainProbe(true);
        QueryPlan metadata;
        try { metadata = read(statement, snapshot, args, scope); metadata.requireAnalyze(); }
        finally { scope.explainProbe(previous); }
        PlanMetrics outer = meter.writeMetrics; PlanNode outerSource = meter.writeSourceActual;
        meter.writeMetrics = new PlanMetrics(); meter.writeSourceActual = null;
        long started = meter.cost();
        try (metadata) {
            MutationResult result = mutate(statement, snapshot, pending, args, meter, scope);
            meter.writeMetrics.total(started, meter);
            if (statement instanceof SqlParser.Merge) return result;
            if (!(metadata instanceof DmlExplanation write)) { result.result().close(); throw unsupported("writable CTE actual checkpoints"); }
            return new MutationResult(result.snapshot(), new CapturedPlan(result.result(), write.explain(false), write.actualWrite(false, meter.writeMetrics, meter.writeSourceActual)));
        } finally { meter.writeMetrics = outer; meter.writeSourceActual = outerSource; }
    }
    private static QueryPlan collectResult(QueryPlan source, CostMeter meter) {
        RowSpool rows = new RowSpool(source.types(), 0, null, meter.memory());
        List<String> names = source.names(); List<SqlType> types = source.types();
        try (source) {
            Row row; while ((row = source.next(meter)) != null) rows.append(row.values());
            PlanNode estimate = meter.writeMetrics == null ? null : source.explain(false);
            PlanNode actual = meter.writeMetrics == null ? null : source.actualPlan(false);
            RowSpool.Cursor cursor = rows.cursor();
            return new QueryPlan() {
                public List<String> names() { return names; }
                public List<SqlType> types() { return types; }
                public void requireAnalyze() { if (actual == null) throw unsupported("uncaptured result checkpoints"); }
                public PlanNode explain(boolean verbose) { if (estimate == null) throw unsupported("uncaptured result metadata"); return estimate; }
                public PlanNode actualPlan(boolean verbose) { if (actual == null) throw unsupported("uncaptured result checkpoints"); return actual; }
                public Row next(CostMeter ignored) { List<SqlValue> values = cursor.next(); return values == null ? null : new Row(names, values); }
                public void close() { cursor.close(); rows.close(); }
            };
        } catch (RuntimeException | Error failure) { rows.close(); throw failure; }
    }
    String defaultCollation() { return CollationCompatibility.defaultName(explicit ? working : database.snapshot(session)); }
    int changeCollations(String defaultName, CostMeter meter) {
        if (failed) throw new SqlException("25P02", "transaction is aborted");
        if (explicit && readOnly) throw new SqlException("25006", "read-only transaction");
        boolean automatic = !explicit;
        if (automatic) { database.acquireWriter(session, meter); writer = true; }
        try {
            Snapshot snapshot = explicit ? working : database.snapshot(session); meter.collations(snapshot.collations());
            CollationMaintenance.Change change = defaultName == null ? CollationMaintenance.upgrade(snapshot, database, session, meter) : CollationMaintenance.setDefault(snapshot, defaultName, database.environment());
            if (explicit) working = change.snapshot(); else if (change.snapshot() != snapshot) database.publish(session, snapshot, TempTables.applyCommit(change.snapshot()));
            return change.upgraded();
        } catch (IOException failure) { throw storageError(failure); }
        finally { if (automatic) { writer = false; database.releaseWriter(session); } }
    }
    void fail(SqlException error) { if (explicit && !session.readHandle() && !error.sqlState().equals("25001")) failed = true; }
    boolean hasWriteTransaction() { return explicit && !readOnly; }
    void close() { rollback(); }

    private QueryPlan transaction(SqlParser.Transaction command, CostMeter meter) {
        String action = command.action();
        if (failed && !List.of("commit", "rollback", "rollback_to").contains(action)) throw new SqlException("25P02", "transaction is aborted");
        switch (action) {
            case "begin" -> {
                if (explicit) throw new SqlException("25001", "transaction already active");
                if (!command.readOnly()) { database.acquireWriter(session, meter); writer = true; }
                transactionPin = command.readOnly() ? database.pinSnapshot(session) : database.pinWriterSnapshot(session); base = working = transactionPin.snapshot(); explicit = true; readOnly = command.readOnly(); transactionHistory = sequenceHistory; clock = new TransactionClock();
            }
            case "commit" -> {
                try {
                    if (explicit && !failed && !readOnly) { Snapshot committed = TempTables.applyCommit(working); if (committed != base) database.publish(session, base, committed); }
                    if (!failed && !readOnly) transactionHistory = sequenceHistory;
                } catch (RuntimeException | Error failure) {
                    try { rollback(); } catch (RuntimeException | Error cleanup) { failure.addSuppressed(cleanup); }
                    throw failure;
                }
                rollback();
            }
            case "rollback" -> rollback();
            case "savepoint" -> {
                requireTransaction(); working = PendingMemory.forget(working); savepoints.add(new Savepoint(command.name(), working, sequenceHistory));
            }
            case "release", "rollback_to" -> {
                requireTransaction();
                int found = savepoints.size() - 1;
                while (found >= 0 && !savepoints.get(found).name.equals(command.name())) found--;
                if (found < 0) throw new SqlException("3B001", "savepoint does not exist");
                if (action.equals("rollback_to")) { working = savepoints.get(found).snapshot; sequenceHistory = savepoints.get(found).history; failed = false; found++; }
                savepoints.subList(found, savepoints.size()).clear();
            }
            default -> throw unsupported("transaction command");
        }
        return emptyPlan();
    }
    private void requireTransaction() { if (!explicit) throw new SqlException("25P01", "no active transaction"); }
    private void rollback() {
        if (transactionHistory != null) sequenceHistory = transactionHistory; transactionHistory = null;
        explicit = false; readOnly = false; failed = false; working = base = null; savepoints.clear();
        if (transactionPin != null) { transactionPin.close(); transactionPin = null; }
        if (writer) { writer = false; database.releaseWriter(session); }
    }

    private Snapshot create(SqlParser.CreateTable command, Snapshot snapshot, SqlValue[] args, QueryEnvironment environment) throws IOException {
        if (command.asQuery() != null) return createAs(command, snapshot, args, environment);
        String name = name(command.name());
        if (relationTaken(snapshot, name)) {
            if (command.ifNotExists()) return snapshot;
            throw new SqlException("42P07", "table already exists: " + name);
        }
        if (command.onCommit() != null && !mutationDomain.equals("temp")) throw new SqlException("42P16", "ON COMMIT requires a temporary table");
        ScalarPlan.Resolver resolver = environment.resolver();
        List<Column> columns = new ArrayList<>();
        List<SqlParser.Constraint> constraints = new ArrayList<>(command.constraints());
        java.util.Set<String> reservedNames = new java.util.HashSet<>();
        for (SqlParser.Constraint constraint : command.constraints()) if (constraint.name() != null && (constraint.kind().equals("unique") || constraint.kind().equals("exclude"))) reservedNames.add(constraint.name());
        for (SqlParser.Column column : command.columns()) for (SqlParser.Constraint constraint : column.constraints()) if (constraint.name() != null && constraint.kind().equals("unique")) reservedNames.add(constraint.name());
        for (SqlParser.Column syntax : command.columns()) {
            if (columns.stream().anyMatch(c -> c.name.equals(syntax.name()))) throw new SqlException("42701", "duplicate column: " + syntax.name());
            SqlType serialType = Sequences.serialType(syntax.type());
            SqlType type = serialType == null ? resolver.declaredType(syntax.type()) : serialType;
            storable(type);
            if (syntax.collation() != null) { if (!CollationDerivation.collatable(type)) throw SqlException.typeMismatch("COLLATE requires text or text array"); snapshot = snapshot.useCollation(storageDatabase().environment().collation(syntax.collation())); }
            boolean notNull = serialType != null; SqlParser.Expr defaultValue = null; SqlParser.StoredExpression generation = null; boolean virtual = false;
            for (SqlParser.Constraint constraint : syntax.constraints()) {
                switch (constraint.kind()) {
                    case "generated" -> { generation = (SqlParser.StoredExpression) constraint.expression(); virtual = "virtual".equals(constraint.name()); }
                    case "not_null" -> notNull = true;
                    case "null" -> { }
                    case "default" -> { if (defaultValue != null) throw new SqlException("42601", "multiple defaults"); defaultValue = constraint.expression(); }
                    case "check", "foreign_key" -> constraints.add(constraint);
                    case "primary_key", "unique" -> constraints.add(new SqlParser.Constraint(constraint.kind(), constraint.name(), List.of(syntax.name()), null, null, List.of(), null, null));
                    default -> throw unsupported("constraint " + constraint.kind());
                }
            }
            if (serialType != null || syntax.identity() != null) {
                if (defaultValue != null || serialType != null && syntax.identity() != null) throw new SqlException("42601", "multiple defaults for serial column");
                if (!type.isInteger() || type.hasDomain()) throw new SqlException("22023", "identity column type must be smallint, integer, or bigint");
                String sequenceName = syntax.identity() == null || syntax.identity().sequenceName() == null ? Sequences.autoName(snapshot, name, syntax.name(), "seq", reservedNames) : syntax.identity().sequenceName();
                if (sequenceName.startsWith("jed_") && syntax.identity() != null && syntax.identity().sequenceName() != null) throw new SqlException("42939", "reserved sequence name");
                if (sequenceName.equals(name) || relationTaken(snapshot, sequenceName)) throw new SqlException("42P07", "sequence name already exists");
                List<SqlParser.SequenceOption> options = new ArrayList<>(syntax.identity() == null ? List.of() : syntax.identity().options());
                options.add(new SqlParser.SequenceOption("as", null, new SqlParser.TypeName(type == SqlType.I16 ? "i16" : type == SqlType.I32 ? "i32" : "i64", -1, -1, 0)));
                Sequence definition = Sequences.definition(sequenceName, null, options, resolver);
                Sequence sequence = new Sequence(sequenceName, definition.increment(), definition.minimum(), definition.maximum(), definition.start(), definition.cache(), definition.last(), definition.cycle(), definition.called(), name, columns.size());
                notNull = true;
                snapshot = snapshot.putSequence(sequence); environment.sequences().install(mutationDomain, sequence);
                defaultValue = Sequences.defaultExpression(sequenceName);
            }
            defaultValue = defaultValue(defaultValue, type, environment);
            columns.add(new Column(syntax.name(), type, notNull, defaultValue, syntax.identity() == null ? 0 : syntax.identity().always() ? 2 : 1, syntax.collation() == null ? CollationDerivation.collatable(type) ? CollationCompatibility.defaultName(snapshot) : "C" : syntax.collation(), generation, virtual));
        }
        for (Column column : columns) if (column.isVirtual()) GeneratedColumns.checkVirtualType(column.name(), column.declaredType());
        if (!addingColumn) {
            Table shape = new Table(name, columns, new int[0], List.of(), PersistentTree.empty(storageDatabase().pageSize(), new TableLeafCodec(columns.stream().map(Column::type).toList(), new int[0]), storageDatabase().pageCodec()), 0);
            for (int c = 0; c < columns.size(); c++) if (columns.get(c).isGenerated()) columns.set(c, GeneratedColumns.admit(shape, c, environment));
        }
        for (SqlParser.Constraint constraint : constraints) if (constraint.kind().equals("foreign_key")) GeneratedColumns.checkForeignKey(columns, constraint.columns(), constraint.onDelete(), constraint.onUpdate());
        for (SqlParser.Constraint constraint : constraints) checkVirtualConstraint(columns, constraint);
        int[] primary = new int[0]; List<int[]> unique = new ArrayList<>();
        for (SqlParser.Constraint constraint : constraints) {
            if (constraint.kind().equals("check") || constraint.kind().equals("foreign_key") || constraint.kind().equals("exclude")) continue;
            if (!constraint.kind().equals("primary_key") && !constraint.kind().equals("unique")) throw unsupported("constraint " + constraint.kind());
            int[] indexes = new int[constraint.columns().size()];
            for (int i = 0; i < indexes.length; i++) {
                int found = -1;
                for (int c = 0; c < columns.size(); c++) if (columns.get(c).name.equals(constraint.columns().get(i))) found = c;
                if (found < 0) throw new SqlException("42703", "constraint column does not exist");
                indexes[i] = found;
                for (int j = 0; j < i; j++) if (indexes[j] == found) throw new SqlException("42701", "duplicate constraint column");
            }
            if (constraint.kind().equals("primary_key")) {
                if (primary.length != 0) throw new SqlException("42P16", "multiple primary keys");
                primary = indexes;
                for (int i : primary) if (!Indexes.keyable(columns.get(i).type())) throw unsupported("primary key type " + columns.get(i).type());
                for (int i : primary) columns.set(i, columns.get(i).withNotNull(true));
            } else unique.add(indexes);
        }
        List<SqlType> types = columns.stream().map(Column::type).toList();
        Table table = new Table(name, columns, primary, unique, PersistentTree.empty(storageDatabase().pageSize(), new TableLeafCodec(types, primary), storageDatabase().pageCodec()), 0);
        List<int[]> distinctUnique = new ArrayList<>();
        for (SqlParser.Constraint constraint : constraints) if (constraint.kind().equals("unique")) {
            int[] key = constraint.columns().stream().mapToInt(table::column).toArray();
            if (Arrays.equals(primary, key) || distinctUnique.stream().anyMatch(existing -> Arrays.equals(existing, key))) continue;
            distinctUnique.add(key);
            table = addUniqueIndex(table, constraint.name(), key, snapshot, constraints);
        }
        table = new Table(name, columns, primary, distinctUnique, table.rows(), 0, table.checks(), table.indexes(), table.foreignKeys(), table.exclusions(), table.statistics());
        List<SqlParser.Constraint> checkSyntax = constraints.stream().filter(c -> c.kind().equals("check")).sorted(java.util.Comparator.comparingInt(c -> ((SqlParser.StoredExpression)c.expression()).position())).toList();
        table = withChecks(table, checkSyntax, snapshot, environment);
        for (SqlParser.Constraint constraint : constraints) if (constraint.kind().equals("foreign_key")) table = ForeignKeys.define(table, constraint, snapshot);
        for (SqlParser.Constraint constraint : constraints) if (constraint.kind().equals("exclude")) table = Exclusions.define(table, constraint, snapshot, environment, database);
        return snapshot.put(table);
    }

    /** generated-columns.md §2.2: keys, unique and exclusion constraints, and referencing foreign-key columns may not be virtual. */
    static void checkVirtualConstraint(List<Column> columns, SqlParser.Constraint constraint) {
        String what = switch (constraint.kind()) { case "primary_key" -> "primary keys"; case "unique", "exclude" -> "unique constraints"; case "foreign_key" -> "foreign key constraints"; default -> null; };
        if (what == null) return;
        java.util.Set<String> virtual = new java.util.HashSet<>(); for (Column column : columns) if (column.isVirtual()) virtual.add(column.name());
        if (virtual.isEmpty()) return;
        boolean hit = constraint.columns().stream().anyMatch(virtual::contains);
        if (constraint.kind().equals("exclude")) {
            for (SqlParser.ExcludeElement element : constraint.excludeElements()) hit |= GeneratedColumns.names(element.expression()).stream().anyMatch(virtual::contains);
            if (constraint.expression() != null) hit |= GeneratedColumns.names(constraint.expression()).stream().anyMatch(virtual::contains);
        }
        if (hit) throw GeneratedColumns.virtualUse(what);
    }

    private Table addUniqueIndex(Table table, String requestedName, int[] ordinals, Snapshot snapshot, List<SqlParser.Constraint> declarations) {
        String name = requestedName == null ? Sequences.autoName(snapshot.put(table), table.name(), String.join("_", Arrays.stream(ordinals).mapToObj(i -> table.columns().get(i).name()).toList()), "key") : requestedName;
        if (table.checks().stream().anyMatch(check -> check.name().equals(name)) || declarations.stream().anyMatch(c -> c.kind().equals("check") && name.equals(c.name()))) throw new SqlException("42710", "constraint already exists: " + name);
        if (relationTaken(snapshot.put(table), name)) throw new SqlException("42P07", "relation already exists: " + name);
        List<IndexKey> keys = new ArrayList<>();
        for (int ordinal : ordinals) {
            SqlType type = table.columns().get(ordinal).type();
            if (!Indexes.keyable(type)) throw unsupported("unique key type " + type);
            keys.add(new IndexKey(ordinal, null, type, false, false, table.columns().get(ordinal).collation()));
        }
        List<Index> indexes = new ArrayList<>(table.indexes());
        indexes.add(new Index(name, keys, true, true, null, 0, PersistentTree.empty(storageDatabase().pageSize(), TableLeafCodec.index(), storageDatabase().pageCodec())));
        indexes.sort((a, b) -> Arrays.compareUnsigned(SqlText.encode(a.name()), SqlText.encode(b.name())));
        return table.withIndexes(indexes);
    }

    private static Table withChecks(Table table, List<SqlParser.Constraint> syntax, Snapshot snapshot, QueryEnvironment environment) {
        List<Check> checks = new ArrayList<>(table.checks());
        List<String> references = new ArrayList<>();
        List<List<HostDependencies.Dependency>> dependencies = new ArrayList<>();
        for (SqlParser.Constraint constraint : syntax) {
            DefaultExpression.validateCheck(constraint.expression());
            ScalarPlan.Resolver resolver = environment.resolver(table.rawBindings(null), new ScalarPlan.Frame());
            ScalarPlan.Expression expression = resolver.resolve(constraint.expression(), SqlType.BOOLEAN);
            if (expression.type() != SqlType.BOOLEAN) throw SqlException.typeMismatch("argument of CHECK must be boolean");
            String referenced = null; int count = 0;
            for (int c = 0; c < table.columns().size(); c++) if (resolver.touched()[c]) { referenced = table.columns().get(c).name(); count++; }
            references.add(count == 1 ? referenced : null);
            dependencies.add(HostDependencies.collect(constraint.expression(), resolver, false));
        }
        for (int i = 0; i < syntax.size(); i++) {
            SqlParser.Constraint constraint = syntax.get(i); String name = constraint.name();
            if (name == null) {
                for (int suffix = 0; ; suffix++) {
                    name = Sequences.objectName(table.name(), references.get(i), "check" + (suffix == 0 ? "" : suffix));
                    if (!checkNameTaken(name, checks, snapshot)) break;
                }
            } else {
                for (Check existing : checks) if (existing.name().equals(name)) throw new SqlException("42710", "constraint already exists: " + name);
                for (Index existing : table.indexes()) if (existing.constraint() && existing.name().equals(name)) throw new SqlException("42710", "constraint already exists: " + name);
            }
            checks.add(new Check(name, (SqlParser.StoredExpression)constraint.expression(), dependencies.get(i)));
        }
        checks.sort((a, b) -> Arrays.compareUnsigned(SqlText.encode(a.name()), SqlText.encode(b.name())));
        return new Table(table.name(), table.columns(), table.primaryKey(), table.unique(), table.rows(), table.nextRowId(), checks, table.indexes(), table.foreignKeys(), table.exclusions(), table.statistics());
    }
    private static boolean checkNameTaken(String name, List<Check> checks, Snapshot snapshot) {
        for (Check check : checks) if (check.name().equals(name)) return true;
        for (Table table : snapshot.tables().values()) for (Check check : table.checks()) if (check.name().equals(name)) return true;
        return false;
    }
    static final class CheckEvaluator {
        final ScalarPlan.Frame frame = new ScalarPlan.Frame();
        final List<ScalarPlan.Expression> expressions = new ArrayList<>();
        final List<Check> checks;
        CheckEvaluator(Table table, QueryEnvironment environment) {
            checks = table.checks();
            ScalarPlan.Resolver resolver = environment.resolver(table.bindings(null), frame);
            for (Check check : checks) {
                StoredDefinitions.require(check.expression(), "check constraint \"" + check.name() + "\" of table \"" + table.name() + "\"");
                resolver.pinned(check.hostDependencies());
                expressions.add(resolver.resolve(ConstantFolding.stored(check.expression(), environment), SqlType.BOOLEAN));
                HostDependencies.require(check.hostDependencies(), environment.meter());
                if (!HostDependencies.collect(check.expression(), resolver, false).equals(check.hostDependencies())) throw new SqlException("XX002", "host dependency changed for check constraint " + check.name());
            }
            virtualNotNull = new ScalarPlan.Expression[table.columns().size()];
            for (int c = 0; c < virtualNotNull.length; c++) if (table.columns().get(c).isVirtual() && table.columns().get(c).notNull())
                virtualNotNull[c] = resolver.columnAt(c);
        }
        /** generated-columns.md §3.1 step 3: a virtual NOT NULL column's expansion over the row, else null. */
        final ScalarPlan.Expression[] virtualNotNull;
        boolean isNull(List<SqlValue> values, int column, CostMeter meter) {
            if (column >= virtualNotNull.length || virtualNotNull[column] == null) return values.get(column).isNull();
            frame.values = values;
            return virtualNotNull[column].run(meter).isNull();
        }
        void evaluate(List<SqlValue> values, CostMeter meter) {
            frame.values = values;
            for (int i = 0; i < expressions.size(); i++) {
                SqlValue value = expressions.get(i).run(meter);
                if (!value.isNull() && !value.asBoolean()) throw new SqlException("23514", "check constraint violated: " + checks.get(i).name());
            }
        }
    }

    private static SqlParser.Expr defaultValue(SqlParser.Expr syntax, SqlType type, QueryEnvironment environment) {
        if (syntax == null) return null;
        DefaultExpression.validate(syntax);
        SqlParser.Literal literal = DefaultExpression.literal(syntax);
        boolean nullLiteral = literal != null && literal.kind() == Lexer.Kind.WORD && literal.text().equals("null");
        if ((type.kind() == SqlType.Kind.ARRAY || type.kind() == SqlType.Kind.RANGE) && !nullLiteral)
            throw unsupported("non-NULL default for array or range column");
        SqlParser.Expr expression = literal != null ? literal : DefaultExpression.unwrap(syntax);
        if (literal != null && literal.kind() == Lexer.Kind.STRING && (type.isInteger() || type.kind() == SqlType.Kind.DECIMAL || type == SqlType.BOOLEAN))
            throw SqlException.typeMismatch("text literal default cannot be assigned to " + type);
        // A host typmod is applied per row, so its default persists as expression text and is checked when applied (layout-classes.md §13.7 7i item 3).
        if (type.kind() == SqlType.Kind.HOST && type.hostTypmod() >= 0) { assignment(environment.resolver(), expression, type.hostBase()); return nullLiteral ? null : syntax; }
        ScalarPlan.Expression value = assignment(environment.resolver(), expression, type);
        if (literal != null && literal.kind() == Lexer.Kind.STRING && type == SqlType.DATE && Temporal.clockDate(literal.text())) return syntax;
        if (literal != null && !type.isComposite() && type.kind() != SqlType.Kind.ENUM && !type.hasDomain()) return new SqlParser.StoredValue(value.run(environment.meter()));
        return nullLiteral ? null : syntax;
    }

    private Snapshot createAs(SqlParser.CreateTable command, Snapshot snapshot, SqlValue[] args, QueryEnvironment environment) throws IOException {
        String name = name(command.name());
        if (name.startsWith("jed_")) throw new SqlException("42939", "reserved relation name");

        return createFromPlan(command, snapshot, environment, read(command.asQuery(), snapshot, args, environment));
    }
    private Snapshot createFromPlan(SqlParser.CreateTable command, Snapshot snapshot, QueryEnvironment environment, QueryPlan query) throws IOException {
        String name = name(command.name());
        try (query) {
            if (relationTaken(snapshot, name)) {
                if (command.ifNotExists()) return snapshot;
                throw new SqlException("42P07", "table already exists: " + name);
            }
            if (command.columnNames().size() > query.types().size()) throw new SqlException("42601", "too many column names were specified");
            if (command.onCommit() != null && !command.temporary()) throw new SqlException("42P16", "ON COMMIT requires a temporary table");

            List<Column> columns = new ArrayList<>();
            for (int i = 0; i < query.types().size(); i++) {
                String column = i < command.columnNames().size() ? command.columnNames().get(i) : query.names().get(i);
                if (columns.stream().anyMatch(c -> c.name().equals(column))) throw new SqlException("42701", "duplicate column: " + column);
                SqlType type = query.declaredTypes().get(i);
                if (type == SqlType.UNKNOWN) type = SqlType.TEXT;
                String collation = "C";
                if (CollationDerivation.collatable(type)) {
                    CollationDerivation derivation = query.collations().get(i);
                    collation = derivation.conflict() ? derivation.require() : derivation.name() == null ? CollationCompatibility.defaultName(snapshot) : derivation.require();
                    snapshot = snapshot.useCollation(storageDatabase().environment().collation(collation));
                }
                columns.add(new Column(column, type, false, null, 0, collation));
            }
            for (Column column : columns) storable(column.type());
            Table table = new Table(name, columns, new int[0], List.of(), PersistentTree.empty(storageDatabase().pageSize(), new TableLeafCodec(columns.stream().map(Column::type).toList(), new int[0]), storageDatabase().pageCodec()), 0);
            if (!command.withData()) return snapshot.put(table);
            PersistentTree tree = table.rows(); long rowId = 0; Row row;
            while ((row = query.next(environment.meter())) != null) {
                List<SqlValue> values = new ArrayList<>();
                for (int c = 0; c < columns.size(); c++) values.add(SqlCasts.cast(row.values().get(c), columns.get(c).type()));
                byte[] key = key(table, values, rowId, storageDatabase().environment());
                tree = tree.put(Encoding.entry(key, values, null, null, storageDatabase().pageLayout(), environment.meter(), table.primaryKey()));
                if (rowId == Long.MAX_VALUE) throw SqlException.numericOverflow();
                rowId++;
            }
            if (environment.meter().writeMetrics != null) {
                environment.meter().writeSourceActual = query.actualPlan(false);
                environment.meter().writeAffected = rowId;
            }
            return snapshot.put(table.changed(tree, rowId));
        }
    }
    private static void storable(SqlType type) {
        if (type.kind() == SqlType.Kind.RECORD || type.kind() == SqlType.Kind.ARRAY && type.element().kind() == SqlType.Kind.RECORD)
            throw new SqlException("42P16", "column has pseudo-type record");
        if (type.kind() == SqlType.Kind.ARRAY && (type.element().kind() == SqlType.Kind.ARRAY || type.element().kind() == SqlType.Kind.RANGE))
            throw unsupported("column type " + type);
    }

    /** ADD COLUMN declares its column through {@link #create}; its generation expression is admitted against the whole table there. */
    private boolean addingColumn;

    private Snapshot alter(SqlParser.AlterTable command, Snapshot snapshot, SqlValue[] args, QueryEnvironment environment) throws IOException {
        String name = name(command.table());
        Table table = snapshot.tables().get(name);
        if (!matviewFill && Matviews.of(snapshot, name) != null) {
            // ALTER TABLE renames a materialized view's two halves; ALTER VIEW and every other action are the wrong kind (§6, §9).
            if (command.viewOnly() || command.actions().stream().anyMatch(action -> !action.action().equals("rename_table") && !action.action().equals("rename_column")))
                throw new SqlException("42809", "ALTER action cannot be performed on materialized view \"" + name + "\"");
            return renameMatview(command, snapshot, args, environment);
        }
        if (Matviews.plain(snapshot, name) != null) return alterView(command, snapshot, environment);
        if (command.viewOnly() && relationTaken(snapshot, name)) throw new SqlException("42809", "relation is not a view: " + name);
        if (table == null) { if (relationTaken(snapshot, name)) throw new SqlException("42809", "relation is not a table"); if (command.ifExists()) return snapshot; throw new SqlException("42P01", "table does not exist: " + name); }
        Table original = table; boolean rewriteRows = false, validateRows = false, freshRowIds = false;
        java.util.Set<String> addedChecks = new java.util.HashSet<>();
        List<java.util.function.UnaryOperator<List<SqlValue>>> conversions = new ArrayList<>();
        java.util.Set<String> addedColumns = new java.util.HashSet<>();
        java.util.ArrayDeque<SqlParser.AlterAction> queue = new java.util.ArrayDeque<>(command.actions());
        while (!queue.isEmpty()) {
            final SqlParser.AlterAction action = queue.poll();
            StoredDefinitions.alter(table, action);
            List<Column> columns = new ArrayList<>(table.columns());
            switch (action.action()) {
                case "set_expression" -> {
                    int index = table.column(action.name()); Column old = columns.get(index);
                    if (!old.isGenerated()) throw new SqlException("55000", "column \"" + old.name() + "\" of relation \"" + table.name() + "\" is not a generated column");
                    if (old.isVirtual() && !table.checks().isEmpty()) throw new SqlException("0A000", "ALTER TABLE / SET EXPRESSION is not supported for virtual generated columns in tables with check constraints");
                    if (!old.isVirtual()) for (Table child : snapshot.tables().values()) for (ForeignKey key : child.foreignKeys()) if (key.parent().equals(table.name()) && key.referenced().contains(index))
                        throw unsupported("SET EXPRESSION on a column a foreign key references");
                    columns.set(index, old.withGenerated((SqlParser.StoredExpression) action.expression()));
                    Table shape = new Table(table.name(), columns, table.primaryKey(), table.unique(), table.rows(), table.nextRowId(), table.checks(), table.indexes(), table.foreignKeys(), table.exclusions(), table.statistics());
                    columns.set(index, GeneratedColumns.admit(shape, index, environment));
                    if (old.isVirtual()) { table = shape; validateRows |= old.notNull(); continue; }
                    ScalarPlan.Frame generationFrame = new ScalarPlan.Frame();
                    ScalarPlan.Expression generation = assignment(environment.resolver(shape.rawBindings(null), generationFrame), columns.get(index).generated(), old.type());
                    conversions.add(row -> { List<SqlValue> values = LazyRow.copy(row); generationFrame.values = row; values.set(index, generation.run(environment.meter())); return values; });
                    for (Check check : table.checks()) {
                        ScalarPlan.Resolver reads = environment.resolver(shape.bindings(null), new ScalarPlan.Frame()); reads.resolve(check.expression(), SqlType.BOOLEAN);
                        if (reads.touched()[index]) addedChecks.add(check.name());
                    }
                    table = new Table(table.name(), columns, table.primaryKey(), table.unique(), table.rows(), table.nextRowId(), table.checks(), table.indexes(), table.foreignKeys(), table.exclusions(), Map.of()); rewriteRows = true;
                }
                case "drop_expression" -> {
                    int index = table.column(action.name()); Column old = columns.get(index);
                    if (old.isVirtual()) throw new SqlException("0A000", "ALTER TABLE / DROP EXPRESSION is not supported for virtual generated columns");
                    if (!old.isGenerated()) {
                        if (action.ifExists()) continue;
                        throw new SqlException("55000", "column \"" + old.name() + "\" of relation \"" + table.name() + "\" is not a generated column");
                    }
                    columns.set(index, old.withGenerated(null));
                    table = new Table(table.name(), columns, table.primaryKey(), table.unique(), table.rows(), table.nextRowId(), table.checks(), table.indexes(), table.foreignKeys(), table.exclusions(), table.statistics());
                }
                case "set_default", "drop_default", "set_not_null", "drop_not_null", "rename_column" -> {
                    int index = table.column(action.name()); Column old = columns.get(index);
                    if (old.identity() != 0 && List.of("set_default", "drop_default", "drop_not_null").contains(action.action())) throw new SqlException("42601", "identity column cannot change its default or nullability");
                    if (old.isGenerated() && List.of("set_default", "drop_default").contains(action.action())) throw new SqlException("42601", "column \"" + old.name() + "\" of relation \"" + table.name() + "\" is a generated column");
                    Column replacement = switch (action.action()) {
                        case "set_default" -> new Column(old.name(), old.declaredType(), old.notNull(), defaultValue(action.expression(), old.declaredType(), environment), old.identity(), old.collation());
                        case "drop_default" -> new Column(old.name(), old.declaredType(), old.notNull(), null, old.identity(), old.collation());
                        case "set_not_null" -> old.withNotNull(true);
                        case "drop_not_null" -> {
                            for (int key : table.primaryKey()) if (key == index) throw new SqlException("42P16", "primary key column cannot drop NOT NULL");
                            yield old.withNotNull(false);
                        }
                        default -> {
                            if (columns.stream().anyMatch(c -> c.name().equals(action.newName()))) throw new SqlException("42701", "duplicate column: " + action.newName());
                            yield old.withName(action.newName());
                        }
                    };
                    if (action.action().equals("set_not_null") && !old.notNull()) validateRows = true;
                    columns.set(index, replacement);
                    if (action.action().equals("rename_column")) for (int c = 0; c < columns.size(); c++) if (columns.get(c).isGenerated() && StoredDefinitions.parsed(columns.get(c).generated()))
                        columns.set(c, columns.get(c).withGenerated(SqlParser.renameColumn(columns.get(c).generated(), table.name(), old.name(), action.newName(), false)));
                    List<Check> renamed = table.checks();
                    if (action.action().equals("rename_column")) {
                        renamed = new ArrayList<>();
                        for (Check check : table.checks()) renamed.add(new Check(check.name(), SqlParser.renameColumn(check.expression(), table.name(), old.name(), action.newName(), false), check.hostDependencies()));
                    }
                    List<Index> indexes = action.action().equals("rename_column") ? Indexes.rename(table, old.name(), action.newName(), false) : table.indexes();
                    table = new Table(table.name(), columns, table.primaryKey(), table.unique(), table.rows(), table.nextRowId(), renamed, indexes, table.foreignKeys(), table.exclusions(), table.statistics());
                    if (action.action().equals("rename_column")) snapshot = ViewRenames.apply(snapshot, table.name(), table.name(), action.name(), action.newName(), columns.stream().map(c -> c.name().equals(action.newName()) ? action.name() : c.name()).toList());
                }
                case "rename_table" -> {
                    if (SqlFunctions.usesType(snapshot, table.name())) throw unsupported("cannot rename a table used by a function signature");
                    if (relationTaken(snapshot, action.newName())) throw new SqlException("42P07", "relation already exists: " + action.newName());
                    for (Sequence sequence : snapshot.sequences().values()) if (table.name().equals(sequence.owner())) snapshot = snapshot.putSequence(new Sequence(sequence.name(), sequence.increment(), sequence.minimum(), sequence.maximum(), sequence.start(), sequence.cache(), sequence.last(), sequence.cycle(), sequence.called(), action.newName(), sequence.ownerColumn()));
                    List<Check> renamed = new ArrayList<>();
                    for (Check check : table.checks()) renamed.add(new Check(check.name(), SqlParser.renameColumn(check.expression(), table.name(), table.name(), action.newName(), true), check.hostDependencies()));
                    snapshot = ForeignKeys.renameParent(snapshot.put(table), table.name(), action.newName()).renameTempAction(table.name(), action.newName());
                    snapshot = ViewRenames.apply(snapshot, table.name(), action.newName(), null, null, columns.stream().map(Column::name).toList());
                    table = new Table(action.newName(), columns, table.primaryKey(), table.unique(), table.rows(), table.nextRowId(), renamed, Indexes.rename(table, table.name(), action.newName(), true), snapshot.tables().get(table.name()).foreignKeys(), table.exclusions(), table.statistics());
                }
                case "add_column" -> {
                    SqlParser.Column syntax = action.column();
                    if (columns.stream().anyMatch(c -> c.name().equals(syntax.name()))) {
                        if (action.ifExists()) continue;
                        throw new SqlException("42701", "duplicate column: " + syntax.name());
                    }
                    SqlParser.CreateTable declaration = new SqlParser.CreateTable(command.table(), false, false, List.of(syntax), List.of(), null, List.of(), null, true);
                    Snapshot declarationState;
                    addingColumn = true;
                    try { declarationState = create(declaration, snapshot.drop(name), args, environment); } finally { addingColumn = false; }
                    Table added = declarationState.tables().get(name);
                    snapshot = new Snapshot(snapshot.tables(), snapshot.types(), snapshot.views(), snapshot.sequences(), snapshot.version(), declarationState.collations()).withRoutines(snapshot.routines());
                    for (Sequence sequence : declarationState.sequences().values()) if (!snapshot.sequences().containsKey(sequence.name())) {
                        Sequence owned = new Sequence(sequence.name(), sequence.increment(), sequence.minimum(), sequence.maximum(), sequence.start(), sequence.cache(), sequence.last(), sequence.cycle(), sequence.called(), name, columns.size());
                        snapshot = snapshot.putSequence(owned); environment.sequences().install(mutationDomain, owned);
                    }
                    Column column = added.columns().getFirst(); columns.add(column);
                    Table before = table;
                    if (column.isGenerated()) {
                        Table shape = new Table(table.name(), columns, table.primaryKey(), table.unique(), table.rows(), table.nextRowId());
                        columns.set(columns.size() - 1, GeneratedColumns.admit(shape, columns.size() - 1, environment));
                    }
                    addedColumns.add(column.name());
                    int[] primary = table.primaryKey();
                    if (added.primaryKey().length != 0) {
                        if (primary.length != 0) throw new SqlException("42P16", "multiple primary keys");
                        primary = new int[]{columns.size() - 1};
                    }
                    List<int[]> unique = new ArrayList<>(table.unique());
                    for (int[] ignored : added.unique()) unique.add(new int[]{columns.size() - 1});
                    List<Index> indexes = new ArrayList<>(table.indexes());
                    for (Index index : added.indexes()) {
                        List<IndexKey> keys = new ArrayList<>();
                        for (IndexKey key : index.keys()) keys.add(new IndexKey(columns.size() - 1, null, key.type(), key.descending(), key.nullsFirst(), key.collation()));
                        indexes.add(new Index(index.name(), keys, index.unique(), index.constraint(), index.predicate(), index.kind(), index.entries(), index.timezoneDependencies(), index.gist(), index.hostDependencies()));
                    }
                    indexes.sort((a, b) -> Arrays.compareUnsigned(SqlText.encode(a.name()), SqlText.encode(b.name())));
                    List<ForeignKey> foreignKeys = new ArrayList<>(table.foreignKeys());
                    for (ForeignKey key : added.foreignKeys()) foreignKeys.add(new ForeignKey(key.name(), key.local().stream().map(i -> columns.size() - 1).toList(), key.parent(), key.referenced(), key.onDelete(), key.onUpdate(), key.matchFull()));
                    foreignKeys.sort((a, b) -> Arrays.compareUnsigned(SqlText.encode(a.name()), SqlText.encode(b.name())));
                    Table rewritten = new Table(table.name(), columns, primary, unique, PersistentTree.empty(storageDatabase().pageSize(), new TableLeafCodec(columns.stream().map(Column::type).toList(), primary), storageDatabase().pageCodec()), table.nextRowId(), table.checks(), indexes, foreignKeys, table.exclusions(), table.statistics());
                    List<Check> combinedChecks = new ArrayList<>(rewritten.checks()); combinedChecks.addAll(added.checks()); for (Check check : added.checks()) addedChecks.add(check.name());
                    combinedChecks.sort((a, b) -> Arrays.compareUnsigned(SqlText.encode(a.name()), SqlText.encode(b.name())));
                    rewritten = new Table(rewritten.name(), rewritten.columns(), rewritten.primaryKey(), rewritten.unique(), rewritten.rows(), rewritten.nextRowId(), combinedChecks, rewritten.indexes(), rewritten.foreignKeys(), rewritten.exclusions(), rewritten.statistics());
                    if (column.isVirtual()) {
                        SqlValue slot = SqlValue.nullValue(column.type());
                        // A copied large value keeps its stored form and chain, as for every other added column (large-values.md §15.2).
                        conversions.add(row -> { List<SqlValue> values = LazyRow.copy(row); values.add(slot); return values; });
                    } else if (column.isGenerated()) {
                        ScalarPlan.Frame generationFrame = new ScalarPlan.Frame();
                        ScalarPlan.Expression generation = assignment(environment.resolver(before.rawBindings(null), generationFrame), column.generated(), column.declaredType());
                        conversions.add(row -> { List<SqlValue> values = LazyRow.copy(row); generationFrame.values = row; values.add(generation.run(environment.meter())); return values; });
                    } else {
                        ScalarPlan.Expression value = assignment(environment.resolver(), defaultOf(column, environment), column.declaredType());
                        conversions.add(row -> { List<SqlValue> values = LazyRow.copy(row); values.add(value.run(environment.meter())); return values; });
                    }
                    table = rewritten; rewriteRows = true;
                }
                case "drop_column", "drop_column_cascade" -> {
                    int index = -1;
                    for (int i = 0; i < columns.size(); i++) if (columns.get(i).name().equals(action.name())) index = i;
                    if (index < 0) { if (action.ifExists()) continue; throw new SqlException("42703", "column does not exist: " + action.name()); }
                    List<String> generatedDependents = new ArrayList<>();
                    for (int c = 0; c < columns.size(); c++) if (c != index && columns.get(c).isGenerated() && StoredDefinitions.parsed(columns.get(c).generated())
                        && GeneratedColumns.references(table, columns.get(c).generated(), environment)[index]) generatedDependents.add(columns.get(c).name());
                    if (!generatedDependents.isEmpty()) {
                        if (!action.action().endsWith("_cascade")) throw new SqlException("2BP01", "cannot drop column " + action.name() + " of table " + table.name() + " because other objects depend on it");
                        queue.addFirst(action);
                        for (String dependent : generatedDependents.reversed()) queue.addFirst(new SqlParser.AlterAction("drop_column_cascade", dependent, null, null, null, null, null, false));
                        continue;
                    }
                    for (Exclusion exclusion : table.exclusions()) if (!exclusion.columns().contains(index)) {
                        Index backing = table.indexes().stream().filter(i -> i.name().equals(exclusion.index())).findFirst().orElseThrow();
                        if (backing.predicate() != null) {
                            ScalarPlan.Resolver check = environment.resolver(table.bindings(null), new ScalarPlan.Frame()); check.resolve(backing.predicate(), SqlType.BOOLEAN);
                            if (check.touched()[index] && !action.action().endsWith("_cascade")) throw new SqlException("2BP01", "column has dependent exclusion predicate");
                        }
                    }
                    boolean dropPrimary = false; for (int key : table.primaryKey()) dropPrimary |= key == index;
                    if (dropPrimary) throw unsupported("dropping a primary-key column");
                    String tableName = table.name();
                    List<String> dependentViews = snapshot.views().values().stream().filter(view -> view.dependencies().stream().anyMatch(dep -> dep.kind() == 0 && dep.name().equals(tableName) && dep.columns().contains(action.name()))).map(View::name).toList();
                    if (!dependentViews.isEmpty()) {
                        if (!action.action().endsWith("_cascade")) throw new SqlException("2BP01", "column has dependent views");
                        snapshot = dropView(new SqlParser.DropView(dependentViews.stream().map(n -> new SqlParser.Name(List.of(n))).toList(), false, true), snapshot);
                    }
                    List<Check> checks = new ArrayList<>();
                    for (Check check : table.checks()) {
                        ScalarPlan.Resolver resolver = environment.resolver(table.bindings(null), new ScalarPlan.Frame());
                        resolver.resolve(check.expression(), SqlType.BOOLEAN);
                        if (!resolver.touched()[index]) checks.add(check);
                    }
                    for (Sequence sequence : snapshot.sequences().values()) if (tableName.equals(sequence.owner())) {
                        if (sequence.ownerColumn() == index) {
                            List<String> users = snapshot.views().values().stream().filter(view -> view.dependencies().stream().anyMatch(dep -> dep.kind() == 2 && dep.name().equals(sequence.name()))).map(View::name).toList();
                            if (!users.isEmpty()) { if (!action.action().endsWith("_cascade")) throw new SqlException("2BP01", "owned sequence has dependent views"); snapshot = dropView(new SqlParser.DropView(users.stream().map(n -> new SqlParser.Name(List.of(n))).toList(), false, true), snapshot); }
                            snapshot = snapshot.dropSequence(sequence.name()); environment.sequences().discard(mutationDomain, sequence.name());
                        }
                        else if (sequence.ownerColumn() > index) snapshot = snapshot.putSequence(new Sequence(sequence.name(), sequence.increment(), sequence.minimum(), sequence.maximum(), sequence.start(), sequence.cache(), sequence.last(), sequence.cycle(), sequence.called(), sequence.owner(), sequence.ownerColumn() - 1));
                    }
                    snapshot = ViewRenames.dropColumn(snapshot, table.name(), index);
                    columns.remove(index); int removed = index;
                    snapshot = ForeignKeys.dropColumn(snapshot.put(table), table.name(), removed, action.action().endsWith("_cascade"));
                    table = table.withForeignKeys(snapshot.tables().get(table.name()).foreignKeys());
                    int[] primary = dropPrimary ? new int[0] : Arrays.stream(table.primaryKey()).map(key -> key > removed ? key - 1 : key).toArray();
                    freshRowIds |= dropPrimary;
                    List<int[]> unique = new ArrayList<>();
                    for (int[] key : table.unique()) if (Arrays.stream(key).noneMatch(c -> c == removed)) unique.add(Arrays.stream(key).map(c -> c > removed ? c - 1 : c).toArray());
                    conversions.add(row -> { List<SqlValue> values = LazyRow.copy(row); values.remove(removed); return values; });
                    table = new Table(table.name(), columns, primary, unique, table.rows(), table.nextRowId(), checks, Indexes.dropColumn(table, removed, environment), table.foreignKeys(), table.exclusions(), Map.of()); rewriteRows = true;
                    java.util.Set<String> keptIndexes = new java.util.HashSet<>(); for (Index kept : table.indexes()) keptIndexes.add(kept.name());
                    table = table.withExclusions(table.exclusions().stream().filter(e -> keptIndexes.contains(e.index())).map(e -> new Exclusion(e.name(), e.index(), e.columns().stream().map(c -> c > removed ? c - 1 : c).toList(), e.operators())).toList());
                }
                case "type" -> {
                    int index = table.column(action.name()); Column old = columns.get(index);
                    if (old.isGenerated() && action.expression() != null) throw new SqlException("42611", "cannot specify USING when altering type of generated column");
                    for (int c = 0; c < columns.size(); c++) if (columns.get(c).isGenerated() && StoredDefinitions.parsed(columns.get(c).generated())
                        && GeneratedColumns.references(table, columns.get(c).generated(), environment)[index])
                        throw new SqlException("0A000", "cannot alter type of a column used by a generated column");

                    SqlType type = environment.resolver().declaredType(action.type()); storable(type);
                    if (old.identity() != 0 && (!type.isInteger() || type.hasDomain())) throw new SqlException("22023", "identity column must have integer type");
                    if (old.isVirtual()) GeneratedColumns.checkVirtualType(old.name(), type);
                    if (old.isGenerated()) {
                        StoredDefinitions.require(old.generated(), "generation expression of column \"" + old.name() + "\" of table \"" + table.name() + "\"");
                        List<Column> retyped = new ArrayList<>(columns); retyped.set(index, old.withType(type));
                        Table shape = new Table(table.name(), retyped, new int[0], List.of(), table.rows(), table.nextRowId());
                        var generatedResolver = environment.resolver(shape.rawBindings(null), new ScalarPlan.Frame()).persisted();
                        HostDependencies.verify(old.generated(), generatedResolver, true);
                        try { assignment(generatedResolver, old.generated(), type); }
                        catch (SqlException failure) { if (failure.sqlState().equals("42804")) throw new SqlException("42804", "generation expression for column " + old.name() + " cannot be cast automatically to type " + type); throw failure; }
                    }
                    ScalarPlan.Frame frame = new ScalarPlan.Frame(); ScalarPlan.Resolver resolver = environment.resolver(table.bindings(null), frame);
                    SqlParser.Expr input = action.expression() == null ? new SqlParser.Name(List.of(old.name())) : action.expression();
                    SqlType element = type.kind() == SqlType.Kind.ARRAY ? type.element() : type;
                    boolean assignLength = action.expression() == null && !type.hasDomain() && element.isString() && element.maxLength() >= 0;
                    ScalarPlan.Expression conversion;
                    if (old.isVirtual()) conversion = ScalarPlan.constant(SqlValue.nullValue(type));
                    else if (assignLength) {
                        // alter.md §3.3: convert the base first, then charge one
                        // length check for the whole scalar or array value.
                        var base = type.withoutModifiers();
                        var bare = new SqlParser.TypeName(element.kind() == SqlType.Kind.BPCHAR ? "bpchar" : "text",
                            -1, -1, action.type().dimensions());
                        var source = old.type().withoutModifiers().equals(base) ? resolver.resolve(input, null)
                            : resolver.resolve(new SqlParser.Cast(input, bare), base);
                        conversion = new ScalarPlan.Expression(type, meter -> {
                            var value = source.run(meter);
                            meter.operation();
                            return SqlCasts.assign(value, type, meter);
                        });
                    } else conversion = resolver.resolve(new SqlParser.Cast(input, action.type()), type);
                    SqlParser.Expr defaultExpression = old.defaultValue();
                    if (assignLength && defaultExpression != null) {
                        // Keep the unbounded default until the row is inserted.
                        if (defaultExpression instanceof SqlParser.StoredValue value && !value.value().isNull())
                            defaultExpression = CatalogCodec.storedExpression(TextQuotes.literal(SqlCasts.cast(value.value(), SqlType.TEXT).asText()), "default");
                        assignment(environment.resolver(), defaultExpression, type);
                    } else if (defaultExpression instanceof SqlParser.StoredValue value && type.hasDomain()) {
                        // A domain column's default is an expression (format.md), checked when applied, not here (domain.md §4).
                        SqlValue converted = SqlCasts.cast(value.value(), type.erased());
                        String text = converted.isNull() ? "NULL" : converted.type().isNumeric() || converted.type() == SqlType.BOOLEAN ? converted.toString() : "'" + SqlCasts.cast(converted, SqlType.TEXT).asText().replace("'", "''") + "'";
                        defaultExpression = CatalogCodec.storedExpression(text, "default");
                    }
                    else if (defaultExpression instanceof SqlParser.StoredValue value) defaultExpression = new SqlParser.StoredValue(environment.resolver().resolve(new SqlParser.Cast(value, action.type()), type).run(environment.meter()));
                    else if (defaultExpression != null) {
                        defaultExpression = defaultValue(defaultExpression, type, environment);
                        // An expression default is kept as cast ( old as type ), in the canonical token
                        // rendering a DEFAULT written that way stores (alter.md §2.4).
                        if (old.identity() == 0 && defaultExpression instanceof SqlParser.StoredExpression stored) {
                            SqlParser.TypeName target = action.type();
                            String typeText = target.name() + (target.precision() < 0 ? "" : "(" + target.precision() + (target.scale() > 0 ? "," + target.scale() : "") + ")") + "[]".repeat(Math.max(0, target.dimensions()));
                            String text = SqlTokens.render(new Lexer("CAST ( " + stored.text() + " AS " + typeText + " )").scan().stream().filter(token -> token.kind() != Lexer.Kind.END).toList());
                            defaultExpression = new SqlParser.StoredExpression(text, new SqlParser.Cast(stored.expression(), target), 0);
                        }
                    }
                    columns.set(index, old.isGenerated() ? old.withType(type) : new Column(old.name(), type, old.notNull(), defaultExpression, old.identity(), old.collation()));
                    if (old.identity() != 0) {
                        SqlParser.Call call = (SqlParser.Call)DefaultExpression.unwrap(old.defaultValue());
                        String sequenceName = Sequences.name(((SqlParser.Literal)call.args().getFirst()).text()); Sequence sequence = snapshot.sequences().get(sequenceName);
                        long oldMin = old.type() == SqlType.I16 ? Short.MIN_VALUE : old.type() == SqlType.I32 ? Integer.MIN_VALUE : Long.MIN_VALUE;
                        long oldMax = old.type() == SqlType.I16 ? Short.MAX_VALUE : old.type() == SqlType.I32 ? Integer.MAX_VALUE : Long.MAX_VALUE;
                        long newMin = type == SqlType.I16 ? Short.MIN_VALUE : type == SqlType.I32 ? Integer.MIN_VALUE : Long.MIN_VALUE;
                        long newMax = type == SqlType.I16 ? Short.MAX_VALUE : type == SqlType.I32 ? Integer.MAX_VALUE : Long.MAX_VALUE;
                        List<SqlParser.SequenceOption> options = List.of(sequenceType(type), new SqlParser.SequenceOption("minimum", sequence.minimum() == oldMin ? newMin : sequence.minimum(), null), new SqlParser.SequenceOption("maximum", sequence.maximum() == oldMax ? newMax : sequence.maximum(), null));
                        Sequence edited = Sequences.definition(sequenceName, sequence, options, environment.resolver()); snapshot = snapshot.putSequence(edited); environment.sequences().install(mutationDomain, edited);
                    }
                    conversions.add(row -> { frame.values = row; List<SqlValue> values = LazyRow.copy(row); values.set(index, conversion.run(environment.meter())); return values; });
                    table = new Table(table.name(), columns, table.primaryKey(), table.unique(), table.rows(), table.nextRowId(), table.checks(), table.indexes(), table.foreignKeys(), table.exclusions(), Map.of()); rewriteRows = true;
                    for (int key : table.primaryKey()) if (!Indexes.keyable(table.columns().get(key).type())) throw unsupported("primary key type " + table.columns().get(key).type());

                }
                case "add_identity", "set_identity", "drop_identity" -> {
                    int index = table.column(action.name()); Column column = columns.get(index);
                    if (action.action().equals("add_identity")) {
                        if (!column.type().isInteger()) throw new SqlException("22023", "identity column must have integer type");
                        String sequenceName = action.identity().sequenceName() == null ? Sequences.autoName(snapshot, table.name(), column.name()) : action.identity().sequenceName();
                        if (sequenceName.startsWith("jed_") && action.identity().sequenceName() != null) throw new SqlException("42939", "reserved sequence name");
                        if (relationTaken(snapshot, sequenceName)) throw new SqlException("42P07", "sequence name already exists");
                        List<SqlParser.SequenceOption> options = new ArrayList<>(action.identity().options()); options.add(sequenceType(column.type()));
                        Sequence definition = Sequences.definition(sequenceName, null, options, environment.resolver());
                        if (!column.notNull() || column.identity() != 0 || column.defaultValue() != null) throw new SqlException("55000", "column must be NOT NULL without default or identity");
                        Sequence owned = new Sequence(sequenceName, definition.increment(), definition.minimum(), definition.maximum(), definition.start(), definition.cache(), definition.last(), definition.cycle(), definition.called(), table.name(), index);
                        snapshot = snapshot.putSequence(owned); environment.sequences().install(mutationDomain, owned);
                        columns.set(index, new Column(column.name(), column.type(), true, Sequences.defaultExpression(sequenceName), action.identity().always() ? 2 : 1, column.collation()));
                    } else {
                        if (column.identity() == 0) { if (action.action().equals("drop_identity") && action.ifExists()) continue; throw new SqlException("55000", "column is not an identity column"); }
                        SqlParser.Call call = (SqlParser.Call)DefaultExpression.unwrap(column.defaultValue());
                        String sequenceName = Sequences.name(((SqlParser.Literal)call.args().getFirst()).text());
                        Sequence sequence = snapshot.sequences().get(sequenceName);
                        if (sequence == null) throw new SqlException("XX001", "identity sequence is missing");
                        if (action.action().equals("drop_identity")) {
                            for (View view : snapshot.views().values()) if (view.dependencies().stream().anyMatch(dep -> dep.kind() == 2 && dep.name().equals(sequenceName))) throw new SqlException("2BP01", "identity sequence has dependent view");
                            snapshot = snapshot.dropSequence(sequenceName);
                            columns.set(index, new Column(column.name(), column.declaredType(), column.notNull(), null, 0, column.collation()));
                        } else {
                            List<SqlParser.SequenceOption> options = new ArrayList<>(action.sequenceOptions()); options.add(sequenceType(column.type()));
                            Sequence edited = Sequences.definition(sequenceName, sequence, options, environment.resolver());
                            snapshot = snapshot.putSequence(edited); environment.sequences().install(mutationDomain, edited);
                            columns.set(index, new Column(column.name(), column.declaredType(), column.notNull(), column.defaultValue(), action.generated() == null ? column.identity() : action.generated() ? 2 : 1, column.collation()));
                        }
                    }
                    table = new Table(table.name(), columns, table.primaryKey(), table.unique(), table.rows(), table.nextRowId(), table.checks(), table.indexes(), table.foreignKeys(), table.exclusions(), table.statistics());
                }
                case "add_constraint" -> {
                    SqlParser.Constraint constraint = action.constraint();
                    if (constraint.kind().equals("foreign_key")) GeneratedColumns.checkForeignKey(columns, constraint.columns(), constraint.onDelete(), constraint.onUpdate());
                    checkVirtualConstraint(columns, constraint);
                    if (constraint.kind().equals("check")) {
                        List<Check> previous = table.checks(); table = withChecks(table, List.of(constraint), snapshot, environment);
                        for (Check added : table.checks()) if (!previous.contains(added)) addedChecks.add(added.name()); validateRows = true;
                    }
                    else if (constraint.kind().equals("foreign_key")) { GeneratedColumns.checkForeignKey(columns, constraint.columns(), constraint.onDelete(), constraint.onUpdate()); table = ForeignKeys.define(table, constraint, snapshot); validateRows = true; }
                    else if (constraint.kind().equals("primary_key") || constraint.kind().equals("unique")) {
                        int[] key = new int[constraint.columns().size()];
                        for (int i = 0; i < key.length; i++) { key[i] = table.column(constraint.columns().get(i)); for (int j = 0; j < i; j++) if (key[i] == key[j]) throw new SqlException("42701", "duplicate constraint column"); }
                        if (constraint.kind().equals("primary_key")) {
                            if (table.primaryKey().length != 0) throw new SqlException("42P16", "multiple primary keys");
                            for (int index : key) columns.set(index, columns.get(index).withNotNull(true));
                            table = new Table(table.name(), columns, key, table.unique(), table.rows(), table.nextRowId(), table.checks(), table.indexes(), table.foreignKeys(), table.exclusions(), table.statistics()); rewriteRows = true;
                        } else {
                            List<int[]> unique = new ArrayList<>(table.unique()); unique.add(key);
                            table = new Table(table.name(), columns, table.primaryKey(), unique, table.rows(), table.nextRowId(), table.checks(), table.indexes(), table.foreignKeys(), table.exclusions(), table.statistics()); validateRows = true;
                            table = addUniqueIndex(table, constraint.name(), key, snapshot, List.of());
                        }
                    } else if (constraint.kind().equals("exclude")) { table = Exclusions.define(table, constraint, snapshot, environment, database); validateRows = true; }
                    else throw unsupported("ALTER constraint " + constraint.kind());
                }
                case "rename_constraint" -> {
                    if (action.newName().startsWith("jed_")) for (Index index : table.indexes()) if (index.name().equals(action.name()) && (index.constraint() || Exclusions.forIndex(table, index.name()) != null)) throw new SqlException("42939", "reserved constraint index name");
                    boolean found = false;
                    for (Check check : table.checks()) { if (check.name().equals(action.newName())) throw new SqlException("42710", "constraint already exists"); found |= check.name().equals(action.name()); }
                    for (Index index : table.indexes()) if (index.constraint()) { if (index.name().equals(action.newName())) throw new SqlException("42710", "constraint already exists"); found |= index.name().equals(action.name()); }
                    for (ForeignKey key : table.foreignKeys()) { if (key.name().equals(action.newName())) throw new SqlException("42710", "constraint already exists"); found |= key.name().equals(action.name()); }
                    for (Exclusion exclusion : table.exclusions()) { if (exclusion.name().equals(action.newName())) throw new SqlException("42710", "constraint already exists"); found |= exclusion.name().equals(action.name()); }
                    if (!found) throw new SqlException("42704", "constraint does not exist");
                    List<Index> indexes = new ArrayList<>();
                    for (Index index : table.indexes()) {
                        if ((index.constraint() || Exclusions.forIndex(table, index.name()) != null) && index.name().equals(action.name())) {
                            if (relationTaken(snapshot.put(table), action.newName())) throw new SqlException("42P07", "relation already exists");
                            index = new Index(action.newName(), index.keys(), index.unique(), index.constraint(), index.predicate(), index.kind(), index.entries(), index.timezoneDependencies(), index.gist(), index.hostDependencies());
                        }
                        indexes.add(index);
                    }
                    indexes.sort((left, right) -> Arrays.compareUnsigned(SqlText.encode(left.name()), SqlText.encode(right.name())));
                    List<Check> checks = new ArrayList<>(); for (Check check : table.checks()) checks.add(check.name().equals(action.name()) ? new Check(action.newName(), check.expression(), check.hostDependencies()) : check);
                    checks.sort((left, right) -> Arrays.compareUnsigned(SqlText.encode(left.name()), SqlText.encode(right.name())));
                    table = new Table(table.name(), columns, table.primaryKey(), table.unique(), table.rows(), table.nextRowId(), checks, indexes, table.foreignKeys(), table.exclusions(), table.statistics());
                    List<ForeignKey> foreignKeys = new ArrayList<>();
                    for (ForeignKey key : table.foreignKeys()) foreignKeys.add(key.name().equals(action.name()) ? new ForeignKey(action.newName(), key.local(), key.parent(), key.referenced(), key.onDelete(), key.onUpdate(), key.matchFull()) : key);
                    foreignKeys.sort((a, b) -> Arrays.compareUnsigned(SqlText.encode(a.name()), SqlText.encode(b.name()))); table = table.withForeignKeys(foreignKeys);
                    table = table.withExclusions(table.exclusions().stream().map(e -> e.name().equals(action.name()) ? new Exclusion(action.newName(), action.newName(), e.columns(), e.operators()) : e).sorted(java.util.Comparator.comparing(Exclusion::name)).toList());
                }
                case "drop_primary_key", "drop_primary_key_cascade", "drop_constraint", "drop_constraint_cascade" -> {
                    if (action.action().startsWith("drop_primary_key") && table.primaryKey().length == 0) throw new SqlException("42704", "table has no primary key");
                    if (table.primaryKey().length > 0 && (action.action().startsWith("drop_primary_key") || action.name().equals(Sequences.primaryKeyName(table.name())))) {
                        table = new Table(table.name(), columns, new int[0], table.unique(), table.rows(), table.nextRowId(), table.checks(), table.indexes(), table.foreignKeys(), table.exclusions(), table.statistics()); rewriteRows = true; freshRowIds = true; break;
                    }
                    List<Check> checks = table.checks().stream().filter(c -> !c.name().equals(action.name())).toList();
                    List<Index> indexes = new ArrayList<>(); List<int[]> unique = new ArrayList<>(table.unique());
                    for (Index index : table.indexes()) {
                        if ((index.constraint() || Exclusions.forIndex(table, index.name()) != null) && index.name().equals(action.name())) { int[] key = index.keys().stream().mapToInt(IndexKey::column).toArray(); unique.removeIf(columnsKey -> Arrays.equals(columnsKey, key)); }
                        else indexes.add(index);
                    }
                    List<ForeignKey> foreignKeys = table.foreignKeys().stream().filter(key -> !key.name().equals(action.name())).toList();
                    if (checks.size() == table.checks().size() && indexes.size() == table.indexes().size() && foreignKeys.size() == table.foreignKeys().size() && !action.ifExists()) throw new SqlException("42704", "constraint does not exist: " + action.name());
                    table = new Table(table.name(), table.columns(), table.primaryKey(), unique, table.rows(), table.nextRowId(), checks, indexes, foreignKeys, table.exclusions().stream().filter(e -> !e.name().equals(action.name())).toList(), table.statistics());
                }
                default -> throw unsupported("ALTER TABLE " + action.action());
            }
            if (SqlFunctions.usesType(snapshot, table.name())) {
                var fields = table.columns().stream().map(column -> new SqlType.Field(column.name(), column.type())).toList();
                SqlFunctions.verifyShape(snapshot, table.name(), SqlType.record(fields), environment);
            }
            snapshot = ForeignKeys.validateKeys(snapshot.drop(name).put(table), table.name(), action.action().endsWith("_cascade"));
            table = table.withForeignKeys(snapshot.tables().get(table.name()).foreignKeys());
        }
        if (command.actions().stream().anyMatch(action -> action.action().equals("type"))) {
            table = table.withIndexes(Indexes.retype(table, environment));
            var rebound = new ArrayList<Check>();
            var checkResolver = environment.resolver(table.bindings(null), new ScalarPlan.Frame());
            for (Check check : table.checks()) {
                checkResolver.pinned(check.hostDependencies());
                checkResolver.resolve(check.expression(), SqlType.BOOLEAN);
                rebound.add(new Check(check.name(), check.expression(), HostDependencies.collect(check.expression(), checkResolver, false)));
            }
            table = new Table(table.name(), table.columns(), table.primaryKey(), table.unique(), table.rows(), table.nextRowId(), rebound, table.indexes(), table.foreignKeys(), table.exclusions(), table.statistics());
        }
        if (rewriteRows || validateRows) {
            Table validated = command.actions().stream().anyMatch(action -> action.action().equals("type")) ? table : new Table(table.name(), table.columns(), table.primaryKey(), table.unique(), table.rows(), table.nextRowId(), table.checks().stream().filter(c -> addedChecks.contains(c.name())).toList(), table.indexes(), table.foreignKeys(), table.exclusions());
            CheckEvaluator checks = new CheckEvaluator(validated, environment);
            PersistentTree tree = rewriteRows ? PersistentTree.empty(storageDatabase().pageSize(), new TableLeafCodec(table.types(), table.primaryKey()), storageDatabase().pageCodec()) : table.rows();
            boolean[] touched = new boolean[original.columns().size()]; Arrays.fill(touched, true);
            environment.initialize(environment.meter()); long nextRowId = freshRowIds && table.primaryKey().length == 0 ? 0 : table.nextRowId();
            try (TableScan scan = new TableScan(original, null, original.columns().stream().map(Column::name).toList(), null, args, environment.meter(), touched, environment)) {
                PersistentTree.Entry entry;
                while ((entry = scan.next()) != null) {
                    environment.meter().charge(Costs.STORAGE_ROW_READ); environment.meter().guard();
                    // A copied large value stays deferred (large-values.md §15.2): a step reads it through
                    // the demand fault, and one copied unchanged keeps its stored form and chain.
                    List<SqlValue> values = rewriteRows ? LazyRow.over(Encoding.row(entry, original.types())) : Encoding.row(entry, original.types());
                    for (var conversion : conversions) values = conversion.apply(values);
                    validate(table, tree, values, rewriteRows ? null : entry.key(), checks, environment.meter());
                    byte[] finalKey = !rewriteRows || table.primaryKey().length == 0 && !freshRowIds ? entry.key() : key(table, values, nextRowId, storageDatabase().environment());
                    if (rewriteRows) {
                        byte[] key = finalKey;
                        if (table.primaryKey().length == 0 && freshRowIds) nextRowId++;
                        if (tree.getEntry(key) != null) throw new SqlException("23505", "duplicate primary key");
                        tree = tree.put(StoredRow.rewritten(key, values, entry, storageDatabase().pageLayout(), environment.meter(), table.primaryKey()));
                    }
                }
            }
            table = table.changed(tree, nextRowId).withStatistics(table.statistics());
            if (rewriteRows) {
                boolean[] notNull = new boolean[original.columns().size()];
                for (int i = 0; i < notNull.length; i++) {
                    Column before = original.columns().get(i);
                    notNull[i] = !before.notNull() && !before.isVirtual() && table.columns().stream().anyMatch(c -> c.name().equals(before.name()) && c.notNull());
                }
                boolean needed = false; for (boolean check : notNull) needed |= check;
                if (needed) try (TableScan scan = new TableScan(original, null, original.columns().stream().map(Column::name).toList(), null, args, environment.meter(), notNull, environment)) {
                    PersistentTree.Entry entry; while ((entry = scan.next()) != null) {
                        environment.meter().charge(Costs.STORAGE_ROW_READ); environment.meter().guard(); List<SqlValue> row = Encoding.row(entry, original.types());
                        for (int i = 0; i < notNull.length; i++) if (notNull[i] && row.get(i).isNull()) throw new SqlException("23502", "column contains NULL");
                    }
                }
            }
            List<Index> rebuiltIndexes = new ArrayList<>();
            Table finalTable = table;
            // Surviving stores are unchanged when a non-key column is added or removed.
            // Ordinals may shift. Check tree identity to distinguish a new index reusing a name.
            boolean preserveIndexEntries = command.actions().stream().allMatch(action ->
                    java.util.Set.of("add_column", "drop_column", "drop_column_cascade", "add_constraint").contains(action.action()))
                    && original.primaryKey().length == table.primaryKey().length;
            for (Index index : table.indexes()) {
                if (preserveIndexEntries && original.indexes().stream().anyMatch(existing -> existing.entries() == index.entries())) { rebuiltIndexes.add(index); continue; }
                try {
                    rebuiltIndexes.add(environment.meter().unmetered(() -> {
                        try { return Indexes.build(index, finalTable, args, environment, storageDatabase(), session.workMem()); }
                        catch (IOException failure) { throw new java.io.UncheckedIOException(failure); }
                    }));
                } catch (java.io.UncheckedIOException failure) { throw failure.getCause(); }
            }
            table = table.withIndexes(rebuiltIndexes);
            ForeignKeys.validateAlter(original, table, snapshot.put(table), environment, rewriteRows);
            if (!preserveIndexEntries || command.actions().stream().anyMatch(action -> action.action().equals("add_constraint")))
                Exclusions.validateAlter(table, environment);
        }
        for (SqlParser.AlterAction action : command.actions()) if (action.action().equals("type"))
            for (View view : snapshot.views().values()) for (ViewDependency dep : view.dependencies())
                if (dep.kind() == 0 && dep.name().equals(table.name()) && dep.columns().contains(action.name())) throw unsupported("changing type of column used by view");
        String onCommit = snapshot.tempActions().get(table.name());
        Snapshot result = snapshot.drop(name).put(table);
        return onCommit == null ? result : result.withTempAction(table.name(), onCommit);
    }

    static Table indexOwner(Snapshot snapshot, String name) {
        for (Table table : snapshot.tables().values()) for (Index index : table.indexes()) if (index.name().equals(name)) return table;
        return null;
    }
    private Snapshot createIndex(SqlParser.CreateIndex command, Snapshot snapshot, SqlValue[] args, QueryEnvironment environment) throws IOException {
        if (Matviews.plain(snapshot, name(command.table())) != null) throw new SqlException("42809", "index target is a view");
        Table table = table(snapshot, command.table());
        if (!command.method().equals("btree") && !command.method().equals("gin") && !command.method().equals("gist")) {
            if (command.method().equals("gist")) throw unsupported("index method gist");
            throw new SqlException("42704", "access method does not exist: " + command.method());
        }
        if (table.hasVirtual()) {
            java.util.Set<String> read = new java.util.HashSet<>();
            for (SqlParser.IndexKey key : command.keys()) read.addAll(GeneratedColumns.names(key.expression()));
            if (command.where() != null) read.addAll(GeneratedColumns.names(command.where()));
            for (Column column : table.columns()) if (column.isVirtual() && read.contains(column.name())) throw GeneratedColumns.virtualUse("indexes");
        }
        Index definition = Indexes.definition(command, table, snapshot, environment, database);
        if (relationTaken(snapshot, definition.name())) { if (command.ifNotExists()) return snapshot; throw new SqlException("42P07", "relation already exists: " + definition.name()); }
        CollationCompatibility.require(table, environment.meter());
        for (IndexKey key : definition.keys()) snapshot = snapshot.useCollation(storageDatabase().environment().collation(key.collation()));
        Index built = Indexes.build(definition, table, args, environment, storageDatabase(), session.workMem());
        List<Index> indexes = new ArrayList<>(table.indexes()); indexes.add(built);
        indexes.sort((left, right) -> Arrays.compareUnsigned(SqlText.encode(left.name()), SqlText.encode(right.name())));
        return snapshot.put(table.withIndexes(indexes));
    }
    private Snapshot dropIndex(SqlParser.DropIndex command, Snapshot snapshot) {
        for (SqlParser.Name syntax : command.names()) {
            String name = name(syntax); Table table = indexOwner(snapshot, name);
            if (table == null) {
                if (relationTaken(snapshot, name)) throw new SqlException("42809", "relation is not an index");
                if (command.ifExists()) continue; throw new SqlException("42704", "index does not exist: " + name);
            }
            for (Index index : table.indexes()) if (index.name().equals(name) && (index.constraint() || Exclusions.forIndex(table, name) != null)) throw new SqlException("2BP01", "index belongs to a constraint");
            Table changed = table.withIndexes(table.indexes().stream().filter(index -> !index.name().equals(name)).toList());
            for (Table child : snapshot.tables().values()) for (ForeignKey key : child.foreignKeys()) if (key.parent().equals(table.name())) {
                try { ForeignKeys.unique(changed, key.referenced()); } catch (SqlException failure) { if (failure.sqlState().equals("42830")) throw new SqlException("2BP01", "index is required by foreign key " + key.name()); throw failure; }
            }
            snapshot = snapshot.put(changed);
        }
        return snapshot;
    }

    private static SqlParser.SequenceOption sequenceType(SqlType type) { return new SqlParser.SequenceOption("as", null, new SqlParser.TypeName(type == SqlType.I16 ? "i16" : type == SqlType.I32 ? "i32" : "i64", -1, -1, 0)); }
    static boolean relationTaken(Snapshot snapshot, String name) { return snapshot.tables().containsKey(name) || snapshot.views().containsKey(name) || snapshot.sequences().containsKey(name) || indexOwner(snapshot, name) != null; }
    private Snapshot createSequence(SqlParser.CreateSequence command, Snapshot snapshot, QueryEnvironment environment) {
        String name = name(command.name()); if (name.startsWith("jed_")) throw new SqlException("42939", "reserved sequence name");
        if (relationTaken(snapshot, name)) { if (command.ifNotExists()) return snapshot; throw new SqlException("42P07", "relation already exists: " + name); }
        return snapshot.putSequence(Sequences.definition(name, null, command.options(), environment.resolver()));
    }
    private Snapshot alterSequence(SqlParser.AlterSequence command, Snapshot snapshot, QueryEnvironment environment) {
        String name = name(command.name()); Sequence previous = snapshot.sequences().get(name);
        if (previous == null) { if (command.ifExists()) return snapshot; throw new SqlException("42P01", "sequence does not exist: " + name); }
        if (command.newName() != null) {
            if (command.newName().startsWith("jed_")) throw new SqlException("42939", "reserved sequence name");
            if (relationTaken(snapshot, command.newName())) throw new SqlException("42P07", "relation already exists: " + command.newName());
            String newName = command.newName();
            for (Table table : snapshot.tables().values()) {
                List<Column> columns = new ArrayList<>(); boolean changed = false;
                for (Column column : table.columns()) {
                    SqlParser.Expr value = Sequences.renameReferences(column.defaultValue(), name, newName); changed |= value != column.defaultValue();
                    columns.add(new Column(column.name(), column.declaredType(), column.notNull(), value, column.identity(), column.collation()));
                }
                if (changed) snapshot = snapshot.put(new Table(table.name(), columns, table.primaryKey(), table.unique(), table.rows(), table.nextRowId(), table.checks(), table.indexes(), table.foreignKeys(), table.exclusions(), table.statistics()));
            }
            for (View view : snapshot.views().values()) {
                List<ViewColumn> columns = view.columns().stream().map(column -> new ViewColumn(column.name(), column.defaultText() == null ? null : Sequences.renameReferences(column.defaultText(), name, newName))).toList();
                List<ViewDependency> deps = view.dependencies().stream().map(dep -> dep.kind() == 2 && dep.name().equals(name) ? new ViewDependency(2, newName, dep.columns()) : dep).toList();
                snapshot = snapshot.putView(new View(view.name(), columns, Sequences.renameReferences(view.definition(), name, newName), deps, view.checkOption(), view.flags()));
            }
            environment.sequences().renameHistory(mutationDomain, name, newName);
            return snapshot.dropSequence(name).putSequence(new Sequence(newName, previous.increment(), previous.minimum(), previous.maximum(), previous.start(), previous.cache(), previous.last(), previous.cycle(), previous.called(), previous.owner(), previous.ownerColumn()));
        }
        return snapshot.putSequence(Sequences.definition(name, previous, command.options(), environment.resolver()));
    }
    private Snapshot dropSequence(SqlParser.DropSequence command, Snapshot snapshot) {
        // PostgreSQL's order (sequences.md §12.3): every name resolves first, then an identity column's
        // sequence is refused (even under CASCADE) before any other name's dependency.
        if (!command.ifExists()) for (SqlParser.Name syntax : command.names()) if (!snapshot.sequences().containsKey(name(syntax))) throw new SqlException("42P01", "sequence does not exist: " + name(syntax));
        for (SqlParser.Name syntax : command.names()) {
            Sequence sequence = snapshot.sequences().get(name(syntax));
            if (sequence == null || sequence.owner() == null) continue;
            Table owner = snapshot.tables().get(sequence.owner());
            if (owner != null && sequence.ownerColumn() < owner.columns().size() && owner.columns().get(sequence.ownerColumn()).identity() != 0)
                throw new SqlException("2BP01", "cannot drop sequence " + name(syntax) + " because column " + owner.columns().get(sequence.ownerColumn()).name() + " of table " + owner.name() + " requires it");
        }
        for (SqlParser.Name syntax : command.names()) {
            String name = name(syntax); Sequence sequence = snapshot.sequences().get(name);
            if (sequence == null) { if (!command.ifExists()) throw new SqlException("42P01", "sequence does not exist: " + name); continue; }
            if (sequence.owner() != null || sequenceReferenced(snapshot, name)) throw new SqlException(command.cascade() ? "0A000" : "2BP01", "sequence has dependent defaults or owner");
            List<String> users = snapshot.views().values().stream().filter(view -> view.dependencies().stream().anyMatch(dep -> dep.kind() == 2 && dep.name().equals(name))).map(View::name).toList();
            if (!users.isEmpty()) {
                if (!command.cascade()) throw new SqlException("2BP01", "sequence has dependent views");
                snapshot = dropView(new SqlParser.DropView(users.stream().map(n -> new SqlParser.Name(List.of(n))).toList(), false, true), snapshot);
            }
            snapshot = snapshot.dropSequence(name);
        }
        return snapshot;
    }
    private static boolean sequenceReferenced(Snapshot snapshot, String name) {
        for (Table table : snapshot.tables().values()) for (Column column : table.columns()) if (sequenceReferenced(column.defaultValue(), name)) return true;
        for (View view : snapshot.views().values()) for (ViewColumn column : view.columns()) if (column.defaultText() != null && sequenceReferenced(new SqlParser("SELECT " + column.defaultText()).parse().items().getFirst().expression(), name)) return true;
        return false;
    }
    private static boolean sequenceReferenced(SqlParser.Expr expression, String name) {
        if (expression == null) return false;
        expression = DefaultExpression.unwrap(expression);
        if (expression instanceof SqlParser.Call call && List.of("nextval", "currval", "setval").contains(call.name()) && !call.args().isEmpty()
                && call.args().getFirst() instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING && Sequences.name(literal.text()).equals(name)) return true;
        for (SqlParser.Expr child : DefaultExpression.children(expression)) if (sequenceReferenced(child, name)) return true;
        return false;
    }

    private Snapshot alterView(SqlParser.AlterTable command, Snapshot snapshot, QueryEnvironment environment) {
        View view = snapshot.views().get(name(command.table()));
        for (SqlParser.AlterAction action : command.actions()) {
            List<ViewColumn> columns = new ArrayList<>(view.columns());
            switch (action.action()) {
                case "set_option", "reset_option" -> {
                    int bits = action.action().equals("reset_option") ? 0 : viewFlags(List.of(new SqlParser.ViewOption(action.name(), action.newName())));
                    int check = view.checkOption(), flags = view.flags();
                    if (action.name().equals("check_option")) {
                        check = (bits & 4) != 0 ? 1 : (bits & 8) != 0 ? 2 : 0;
                        if (check != 0 && !ViewWrites.shape(view.query(), true)) throw unsupported("CHECK OPTION on a non-updatable view");
                    } else {
                        int mask = action.name().equals("security_barrier") ? 1 : action.name().equals("security_invoker") ? 2 : 0;
                        flags = flags & ~mask | bits & mask;
                    }
                    if ((view.flags() & 2) != 0 && (flags & 2) == 0) session.privileges().check(view.query(), environment.readRoot, environment);
                    view = new View(view.name(), columns, view.definition(), view.dependencies(), check, flags);
                }
                case "rename_table" -> {
                    if (action.newName().startsWith("jed_")) throw new SqlException("42939", "reserved view name");
                    if (relationTaken(snapshot, action.newName())) throw new SqlException("42P07", "relation already exists");
                    snapshot = ViewRenames.apply(snapshot, view.name(), action.newName(), null, null, columns.stream().map(ViewColumn::name).toList());
                    snapshot = snapshot.dropView(view.name()); view = new View(action.newName(), columns, view.definition(), view.dependencies(), view.checkOption(), view.flags());
                }
                case "rename_column", "set_default", "drop_default" -> {
                    int ordinal = -1; for (int i = 0; i < columns.size(); i++) if (columns.get(i).name().equals(action.name())) ordinal = i;
                    if (ordinal < 0) throw new SqlException("42703", "view column does not exist: " + action.name());
                    ViewColumn column = columns.get(ordinal);
                    if (action.action().equals("rename_column")) {
                        if (columns.stream().anyMatch(c -> c.name().equals(action.newName()))) throw new SqlException("42701", "duplicate view column");
                        snapshot = ViewRenames.apply(snapshot, view.name(), view.name(), action.name(), action.newName(), columns.stream().map(ViewColumn::name).toList());
                        columns.set(ordinal, new ViewColumn(action.newName(), column.defaultText()));
                    } else {
                        String text = null;
                        if (action.action().equals("set_default")) {
                            SqlType type; try (QueryPlan plan = environment.viewScope(view.name()).plan(view.query())) { type = plan.types().get(ordinal); }
                            if (type == SqlType.UNKNOWN) type = SqlType.TEXT;
                            SqlParser.Expr value = defaultValue(action.expression(), type, environment);
                            if (value instanceof SqlParser.StoredValue constant && !constant.value().isNull()) {
                                SqlParser.Literal literal = DefaultExpression.literal(action.expression());
                                SqlValue displayed = constant.value();
                                if (literal != null && (literal.kind() == Lexer.Kind.INTEGER || literal.kind() == Lexer.Kind.DECIMAL)) displayed = environment.resolver().resolve(literal, null).run(environment.meter());
                                String rendered = SqlCasts.cast(displayed, SqlType.TEXT).asText();
                                text = type.isNumeric() || type == SqlType.BOOLEAN ? rendered : "'" + rendered.replace("'", "''") + "'";
                            } else if (value instanceof SqlParser.StoredExpression expression && !DefaultExpression.unwrap(expression).equals(new SqlParser.Literal(Lexer.Kind.WORD, "null"))) text = expression.text();
                        }
                        columns.set(ordinal, new ViewColumn(column.name(), text));
                    }
                    view = new View(view.name(), columns, view.definition(), view.dependencies(), view.checkOption(), view.flags());
                }
                default -> throw new SqlException("42809", "ALTER action requires a table");
            }
            snapshot = snapshot.putView(view);
        }
        return snapshot;
    }
    private Snapshot createView(SqlParser.CreateView command, Snapshot snapshot, QueryEnvironment environment) {
        String name = name(command.name());
        if (name.startsWith("jed_")) throw new SqlException("42939", "reserved view name");

        boolean taken = relationTaken(snapshot, name);
        if (taken && command.ifNotExists()) return snapshot;
        if (writes(command.query())) throw unsupported("data-modifying WITH in a view");
        QueryEnvironment scope = environment.captureView();
        SqlParser stored = new SqlParser(command.definition()); SqlParser.Statement bodySyntax = stored.parseStatement();
        List<ViewColumn> columns = new ArrayList<>(); List<SqlType> types;
        try (QueryPlan body = read(bodySyntax, snapshot, new SqlValue[0], scope)) {
            types = List.copyOf(body.declaredTypes());
            int flags = viewFlags(command.options());
            if (command.checkOption() != 0 && (flags & 12) != 0) throw new SqlException("22023", "check option specified more than once");
            int checkOption = command.checkOption() != 0 ? command.checkOption() : (flags & 4) != 0 ? 1 : (flags & 8) != 0 ? 2 : 0;
            flags &= 3;
            if (checkOption != 0 && !ViewWrites.shape(bodySyntax, true)) throw unsupported("CHECK OPTION on a non-updatable view");
            if (command.columns().size() > types.size()) throw new SqlException("42601", "too many view column names");
            java.util.Set<String> names = new java.util.HashSet<>();
            for (int i = 0; i < types.size(); i++) {
                String column = i < command.columns().size() ? command.columns().get(i) : body.names().get(i);
                if (!names.add(column)) throw new SqlException("42701", "duplicate view column: " + column);
                columns.add(new ViewColumn(column, null));
            }
            for (SqlType type : types) if (type.kind() == SqlType.Kind.RECORD || type.kind() == SqlType.Kind.ARRAY && type.element().kind() == SqlType.Kind.RECORD) throw new SqlException("42P16", "view column has pseudo-type record");
            if (columns.isEmpty()) throw unsupported("zero-column views");
            if (taken) {
                if (!command.replace()) throw new SqlException("42P07", "relation already exists: " + name);
                View previous = snapshot.views().get(name);
                if (previous == null || previous.materialized()) throw new SqlException("42809", "relation is not a view: " + name);
                if (columns.size() < previous.columns().size()) throw new SqlException("42P16", "cannot drop view columns");
                List<SqlType> previousTypes = null; List<CollationDerivation> previousCollations = null;
                try (QueryPlan old = read(previous.query(), snapshot, new SqlValue[0], environment.viewScope(name))) { previousTypes = List.copyOf(old.declaredTypes()); previousCollations = List.copyOf(old.collations()); }
                catch (SqlException ignored) { /* A broken definition can be repaired. */ }
                for (int i = 0; i < previous.columns().size(); i++) {
                    if (!columns.get(i).name().equals(previous.columns().get(i).name()) || previousTypes != null && !types.get(i).declared().equals(previousTypes.get(i).declared())) throw new SqlException("42P16", "cannot change existing view columns");
                    if (previousCollations != null && CollationDerivation.collatable(types.get(i))) {
                        CollationDerivation before = previousCollations.get(i), after = body.collations().get(i);
                        String a = before.conflict() ? null : before.name() == null ? CollationCompatibility.defaultName(snapshot) : before.name();
                        String b = after.conflict() ? null : after.name() == null ? CollationCompatibility.defaultName(snapshot) : after.name();
                        if (!java.util.Objects.equals(a, b)) throw new SqlException("42P16", "cannot change view column collation");
                    }
                    columns.set(i, new ViewColumn(columns.get(i).name(), previous.columns().get(i).defaultText()));
                }
            }
            if (!scope.freezableStars()) throw unsupported("view star expansion has ambiguous column names");
            View view = new View(name, columns, stored.expanded(scope.viewStars()), scope.viewDependencies(), checkOption, flags);
            Snapshot result = snapshot.putView(view);
            if (viewCycle(result, name, name, new java.util.HashSet<>())) throw new SqlException("42P17", "recursive view definition: " + name);
            return result;
        }
    }
    // --- Materialized views (materialized-views.md) -------------------------------------------------

    /** Set while a fill writes a materialized view's table half or a rename renames it: the one writer the table half admits (§3.1, §9). */
    private boolean matviewFill;

    private static boolean matviewStatement(SqlParser.Statement statement, Snapshot roots) {
        return statement instanceof SqlParser.CreateView view && view.materialized() || statement instanceof SqlParser.RefreshMatview
            || statement instanceof SqlParser.DropView drop && drop.materialized() || statement instanceof SqlParser.AlterTable alter && alter.materializedOnly();
    }

    /** The materialized-view statements run in the main database (§1 Scope). */
    private MutationResult matview(SqlParser.Statement statement, Snapshot roots, Snapshot pending, SqlValue[] args, CostMeter meter, QueryEnvironment environment) throws IOException {
        Database previousDatabase = mutationDatabase; String previousDomain = mutationDomain; Snapshot previousPending = mutationPendingRoot;
        long savedAffected = mutationAffected; mutationAffected = 0;
        mutationPendingRoot = pending; mutationDatabase = database.domainDatabase(session, "main"); mutationDomain = "main";
        if (deferredReferences != null) deferredReferences.domain = mutationDomain;
        try {
            Snapshot local = pending.domain("main"); long affected = -1;
            Snapshot changed = switch (statement) {
                case SqlParser.CreateView create -> {
                    Snapshot created = createMatview(create, pending, local, meter, environment);
                    if (created != local && create.withData()) affected = created.tables().get(name(create.name())).rows().size();
                    yield created;
                }
                case SqlParser.RefreshMatview refresh -> refreshMatview(refresh, pending, local, meter, environment);
                case SqlParser.DropView drop -> dropMatviews(drop, pending, local);
                case SqlParser.AlterTable alter -> alterMatview(alter, pending, local, args, environment);
                default -> throw new IllegalStateException("not a materialized-view statement");
            };
            return new MutationResult(changed == local ? pending : pending.withDomain("main", changed), QueryPlan.counted(emptyPlan(), affected));
        } finally {
            mutationDatabase = previousDatabase; mutationDomain = previousDomain; mutationPendingRoot = previousPending; mutationAffected = savedAffected;
        }
    }

    /** The relation kinds a materialized-view statement tells apart (§3.2, §6, §9). */
    private enum RelationKind { NONE, MATVIEW, TABLE, VIEW, INDEX, SEQUENCE, CATALOG }
    private record MatviewTarget(String name, RelationKind kind) {}
    private static RelationKind relationKind(Snapshot domain, String name) {
        if (domain == null) return RelationKind.NONE;
        View view = domain.views().get(name);
        if (view != null) return view.materialized() ? RelationKind.MATVIEW : RelationKind.VIEW;
        if (domain.tables().containsKey(name)) return RelationKind.TABLE;
        if (indexOwner(domain, name) != null) return RelationKind.INDEX;
        if (domain.sequences().containsKey(name)) return RelationKind.SEQUENCE;
        return RelationKind.NONE;
    }
    /** Resolves the name a REFRESH, DROP, or ALTER MATERIALIZED VIEW names: a bare name a temporary relation takes names that relation. */
    private static MatviewTarget matviewTarget(SqlParser.Name syntax, Snapshot roots) {
        if (syntax.parts().size() > 2) throw new SqlException("42P01", "invalid database-qualified name");
        String name = syntax.parts().getLast();
        if (CatalogRelation.recognized(syntax)) return new MatviewTarget(name, RelationKind.CATALOG);
        Snapshot temp = roots.domains().get("temp");
        if (syntax.parts().size() == 2) {
            String qualifier = syntax.parts().getFirst();
            if (qualifier.equals("main")) return new MatviewTarget(name, relationKind(roots.domain("main"), name));
            if (qualifier.equals("temp")) return new MatviewTarget(name, relationKind(temp, name));
            Snapshot attached = roots.domains().get(qualifier);
            if (attached == null) throw new SqlException("42P01", "database \"" + qualifier + "\" is not attached");
            if (relationKind(attached, name) == RelationKind.NONE) throw new SqlException("42P01", "relation \"" + name + "\" does not exist");
            throw unsupported("materialized views in an attached database are not supported");
        }
        if (temp != null && relationKind(temp, name) != RelationKind.NONE) return new MatviewTarget(name, relationKind(temp, name));
        return new MatviewTarget(name, relationKind(roots.domain("main"), name));
    }

    /** CREATE MATERIALIZED VIEW's checks before anything is created (§2 steps 2–4), shared with EXPLAIN (§7). The caller closes {@code body}. */
    private record PreparedMatview(String name, SqlParser stored, QueryEnvironment scope, QueryPlan body, boolean taken) {}
    private PreparedMatview prepareMatview(SqlParser.CreateView command, Snapshot roots, QueryEnvironment environment) {
        SqlParser.Name syntax = command.name();
        if (syntax.parts().size() > 2) throw new SqlException("42P01", "invalid database-qualified name");
        if (syntax.parts().size() == 2) {
            String qualifier = syntax.parts().getFirst();
            if (qualifier.equals("temp")) throw unsupported("materialized views cannot be temporary");
            if (!qualifier.equals("main")) {
                if (!roots.domains().containsKey(qualifier)) throw new SqlException("42P01", "database \"" + qualifier + "\" is not attached");
                throw unsupported("materialized views in an attached database are not supported");
            }
        }
        String name = syntax.parts().getLast();
        if (name.startsWith("jed_")) throw new SqlException("42939", "reserved materialized view name");
        if (writes(command.query())) throw unsupported("materialized views must not use data-modifying statements in WITH");
        QueryEnvironment scope = environment.captureView();
        SqlParser stored = new SqlParser(command.definition()); SqlParser.Statement bodySyntax = stored.parseStatement();
        QueryPlan body = read(bodySyntax, roots, new SqlValue[0], scope);
        try {
            if (DomainRouting.viewUsesTemp(bodySyntax, roots, java.util.Set.of())) throw unsupported("materialized views must not use temporary tables or views");
            Snapshot temp = roots.domains().get("temp");
            boolean taken = relationTaken(roots.domain("main"), name) || temp != null && relationTaken(temp, name);
            if (taken && !command.ifNotExists()) throw new SqlException("42P07", "relation \"" + name + "\" already exists");
            return new PreparedMatview(name, stored, scope, body, taken);
        } catch (RuntimeException | Error failure) { body.close(); throw failure; }
    }

    /** CREATE MATERIALIZED VIEW (§2): the view half, the table half (CREATE TABLE … AS's columns), then the fill. */
    private Snapshot createMatview(SqlParser.CreateView command, Snapshot roots, Snapshot local, CostMeter meter, QueryEnvironment environment) throws IOException {
        PreparedMatview prepared = prepareMatview(command, roots, environment);
        String name = prepared.name();
        try (QueryPlan body = prepared.body()) {
            if (prepared.taken()) return local;
            if (command.columns().size() > body.types().size()) throw new SqlException("42601", "too many column names were specified");
            List<Column> columns = new ArrayList<>();
            for (int i = 0; i < body.types().size(); i++) {
                String column = i < command.columns().size() ? command.columns().get(i) : body.names().get(i);
                if (columns.stream().anyMatch(c -> c.name().equals(column))) throw new SqlException("42701", "duplicate column: " + column);
                SqlType type = body.types().get(i);
                if (type == SqlType.UNKNOWN) type = SqlType.TEXT;
                String collation = "C";
                if (CollationDerivation.collatable(type)) {
                    CollationDerivation derivation = body.collations().get(i);
                    collation = derivation.conflict() ? derivation.require() : derivation.name() == null ? CollationCompatibility.defaultName(local) : derivation.require();
                    local = local.useCollation(storageDatabase().environment().collation(collation));
                }
                columns.add(new Column(column, type, false, null, 0, collation));
            }
            for (Column column : columns) storable(column.type());
            if (columns.isEmpty()) throw unsupported("a materialized view must have at least one column");
            if (!prepared.scope().freezableStars()) throw unsupported("view star expansion has ambiguous column names");
            String definition = prepared.stored().expanded(prepared.scope().viewStars());
            View view = new View(name, columns.stream().map(column -> new ViewColumn(column.name(), null)).toList(), definition, prepared.scope().viewDependencies(), 0,
                Matviews.MATERIALIZED | (command.withData() ? Matviews.POPULATED : 0));
            Table table = new Table(name, columns, new int[0], List.of(), PersistentTree.empty(storageDatabase().pageSize(), new TableLeafCodec(columns.stream().map(Column::type).toList(), new int[0]), storageDatabase().pageCodec()), 0);
            local = local.put(table).putView(view);
        }
        if (!command.withData()) return local;
        return fillMatview(name, local, roots, meter, environment);
    }

    /** The fill (§3.1): the 55000 of an unpopulated view the body reads, then empty the table half, mark it populated, and run INSERT INTO mv <body>. */
    private Snapshot fillMatview(String name, Snapshot local, Snapshot roots, CostMeter meter, QueryEnvironment environment) throws IOException {
        View view = Matviews.of(local, name);
        SqlParser.Statement body = view.query();
        Matviews.checkBody(body, roots.withDomain("main", local));
        local = local.put(emptiedMatview(local.tables().get(name))).putView(view.withFlags(view.flags() | Matviews.POPULATED));
        SqlParser.Insert insert = (SqlParser.Insert) ConstantFolding.mutation(new SqlParser.Insert(new SqlParser.Name(List.of(name)), List.of(), List.of(), body, false, List.of()), environment);
        ViewWrites.Checks checks = new ViewWrites.Expanded(insert, List.of()).resolve(local, environment);
        boolean saved = matviewFill; matviewFill = true;
        try { return insert(insert, local, local, new SqlValue[0], meter, null, environment, checks); }
        finally { matviewFill = saved; }
    }

    /** A materialized view's table half emptied (§3.1 step 1): no row, no index entry, and the rowid counter back at 0. */
    private Table emptiedMatview(Table table) {
        PersistentTree rows = PersistentTree.empty(storageDatabase().pageSize(), new TableLeafCodec(table.types(), table.primaryKey()), storageDatabase().pageCodec());
        List<Index> indexes = new ArrayList<>();
        for (Index index : table.indexes()) indexes.add(index.changed(PersistentTree.empty(storageDatabase().pageSize(), TableLeafCodec.index(), storageDatabase().pageCodec())));
        return table.changed(rows, 0).withIndexes(indexes);
    }

    /** REFRESH MATERIALIZED VIEW (§3.2). */
    private Snapshot refreshMatview(SqlParser.RefreshMatview command, Snapshot roots, Snapshot local, CostMeter meter, QueryEnvironment environment) throws IOException {
        MatviewTarget target = matviewTarget(command.name(), roots);
        String name = target.name();
        switch (target.kind()) {
            case MATVIEW -> { }
            case NONE -> throw new SqlException("42P01", "relation \"" + name + "\" does not exist");
            case TABLE -> throw unsupported("\"" + name + "\" is not a materialized view");
            default -> throw new SqlException("42809", "\"" + name + "\" is not a table or materialized view");
        }
        View view = Matviews.of(local, name);
        view.query();
        if (command.concurrently()) {
            if (!view.populated()) throw unsupported("CONCURRENTLY cannot be used when the materialized view is not populated");
            if (!command.withData()) throw new SqlException("42601", "CONCURRENTLY and WITH NO DATA options cannot be used together");
            boolean qualifying = local.tables().get(name).indexes().stream().anyMatch(index -> index.unique() && index.kind() == 0 && index.predicate() == null
                && index.keys().stream().allMatch(key -> key.expression() == null));
            if (!qualifying) throw new SqlException("55000", "cannot refresh materialized view \"" + name + "\" concurrently");
        }
        if (!command.withData()) return local.put(emptiedMatview(local.tables().get(name))).putView(view.withFlags(view.flags() & ~Matviews.POPULATED));
        return fillMatview(name, local, roots, meter, environment);
    }

    /** DROP MATERIALIZED VIEW (§9): DROP VIEW's two phases over materialized views only. */
    private Snapshot dropMatviews(SqlParser.DropView command, Snapshot roots, Snapshot local) {
        List<SqlParser.Name> names = new ArrayList<>();
        for (SqlParser.Name syntax : command.names()) {
            MatviewTarget target = matviewTarget(syntax, roots);
            if (target.kind() == RelationKind.MATVIEW) names.add(new SqlParser.Name(List.of(target.name())));
            else if (target.kind() == RelationKind.NONE) { if (!command.ifExists()) throw new SqlException("42P01", "materialized view \"" + target.name() + "\" does not exist"); }
            else throw new SqlException("42809", "\"" + target.name() + "\" is not a materialized view");
        }
        if (names.isEmpty()) return local;
        return dropView(new SqlParser.DropView(names, false, command.cascade(), true), local);
    }

    /** DROP VIEW names views only (§6). */
    private static SqlParser.DropView validateDropView(SqlParser.DropView command, Snapshot snapshot) {
        for (SqlParser.Name syntax : command.names()) if (Matviews.of(snapshot, name(syntax)) != null) throw new SqlException("42809", "\"" + name(syntax) + "\" is not a view");
        return command;
    }

    /** ALTER MATERIALIZED VIEW … RENAME (§9). */
    private Snapshot alterMatview(SqlParser.AlterTable command, Snapshot roots, Snapshot local, SqlValue[] args, QueryEnvironment environment) throws IOException {
        MatviewTarget target = matviewTarget(command.table(), roots);
        if (target.kind() == RelationKind.NONE) { if (command.ifExists()) return local; throw new SqlException("42P01", "relation \"" + target.name() + "\" does not exist"); }
        if (target.kind() != RelationKind.MATVIEW) throw new SqlException("42809", "\"" + target.name() + "\" is not a materialized view");
        return renameMatview(new SqlParser.AlterTable(new SqlParser.Name(List.of(target.name())), false, command.actions()), local, args, environment);
    }

    /** Renames both halves (§9): the table half as ALTER TABLE renames a table (rewriting the dependents), then the view half's key or column. */
    private Snapshot renameMatview(SqlParser.AlterTable command, Snapshot snapshot, SqlValue[] args, QueryEnvironment environment) throws IOException {
        String name = name(command.table());
        for (SqlParser.AlterAction action : command.actions()) {
            View view = Matviews.of(snapshot, name);
            List<ViewColumn> columns = new ArrayList<>(view.columns());
            int ordinal = -1;
            if (action.action().equals("rename_table")) {
                if (action.newName().startsWith("jed_")) throw new SqlException("42939", "reserved materialized view name");
                if (relationTaken(snapshot, action.newName())) throw new SqlException("42P07", "relation \"" + action.newName() + "\" already exists");
            } else {
                for (int i = 0; i < columns.size(); i++) if (columns.get(i).name().equals(action.name())) ordinal = i;
                if (ordinal < 0) throw new SqlException("42703", "column \"" + action.name() + "\" does not exist");
                if (columns.stream().anyMatch(column -> column.name().equals(action.newName()))) throw new SqlException("42701", "column \"" + action.newName() + "\" already exists");
            }
            boolean saved = matviewFill; matviewFill = true;
            try { snapshot = alter(new SqlParser.AlterTable(new SqlParser.Name(List.of(name)), false, List.of(action)), snapshot, args, environment); }
            finally { matviewFill = saved; }
            var views = new TreeMap<>(snapshot.views()); views.remove(name);
            if (ordinal < 0) name = action.newName();
            else columns.set(ordinal, new ViewColumn(action.newName(), null));
            views.put(name, new View(name, columns, view.definition(), view.dependencies(), view.checkOption(), view.flags()));
            snapshot = snapshot.withViews(views);
        }
        return snapshot;
    }

    private void revalidateViews(Snapshot before, Snapshot after, String changed, int kind, boolean replacement, QueryEnvironment environment) {
        java.util.Set<String> dependents = new java.util.TreeSet<>((a, b) -> Arrays.compareUnsigned(SqlText.encode(a), SqlText.encode(b)));
        java.util.ArrayDeque<String> pending = new java.util.ArrayDeque<>();
        for (View view : before.views().values()) if (view.dependencies().stream().anyMatch(dep -> dep.kind() == kind && dep.name().equals(changed))) {
            dependents.add(view.name()); pending.add(view.name());
        }
        while (!pending.isEmpty()) {
            String dependency = pending.removeFirst();
            for (View view : before.views().values()) if (!dependents.contains(view.name()) && view.dependencies().stream().anyMatch(dep -> dep.kind() == 1 && dep.name().equals(dependency))) { dependents.add(view.name()); pending.add(view.name()); }
        }
        if (dependents.isEmpty()) return;
        Snapshot roots = environment.readRoot == null ? after : environment.readRoot.withDomain(mutationDomain, after);
        for (String dependent : dependents) {
            View view = after.views().get(dependent); if (view == null) continue;
            try (QueryEnvironment check = new QueryEnvironment((query, scope) -> read(query, roots, new SqlValue[0], scope), new SqlValue[0], environment.meter())) {
                check.readRoot = roots; check.namedTypes(roots.types()); check.sequences(new Sequences(roots, Sequences.History.empty()));
                QueryEnvironment trace = check.captureView();
                try (QueryPlan plan = read(view.query(), roots, new SqlValue[0], trace)) {
                    boolean direct = before.views().get(dependent).dependencies().stream().anyMatch(dep -> dep.kind() == kind && dep.name().equals(changed));
                    if (direct && (!trace.viewDependencies().equals(view.dependencies()) || replacement && trace.viewColumnAtOrAbove(changed, before.views().get(changed).columns().size())))
                        throw unsupported("catalog change would change view bindings: " + dependent + " (expected " + view.dependencies() + ", found " + trace.viewDependencies() + ")");
                }
            } catch (SqlException error) { if (error.sqlState().equals("XX003")) throw error; throw unsupported("catalog change would invalidate view: " + dependent + ": " + error.getMessage()); }
        }
    }
    private static int viewFlags(List<SqlParser.ViewOption> options) {
        int flags = 0; java.util.Set<String> seen = new java.util.HashSet<>();
        for (SqlParser.ViewOption option : options) {
            if (!seen.add(option.name())) throw new SqlException("22023", "duplicate view option");
            String value = option.value().toLowerCase(java.util.Locale.ROOT);
            if (option.name().equals("check_option")) {
                flags |= switch (value) { case "local" -> 4; case "cascaded" -> 8; default -> throw new SqlException("22023", "invalid view check option"); }; continue;
            }
            int bit = switch (option.name()) { case "security_barrier" -> 1; case "security_invoker" -> 2; default -> throw new SqlException("22023", "unknown view option"); };
            boolean yes = value.equals("1") || value.equals("on") || !value.isEmpty() && ("true".startsWith(value) || "yes".startsWith(value));
            boolean no = value.equals("0") || !value.isEmpty() && ("false".startsWith(value) || "no".startsWith(value)) || value.length() >= 2 && "off".startsWith(value);
            if (!yes && !no) throw new SqlException("22023", "invalid boolean view option");
            if (yes) flags |= bit;
        }
        return flags;
    }
    private static boolean viewCycle(Snapshot snapshot, String start, String current, java.util.Set<String> visited) {
        if (!visited.add(current)) return false;
        View view = snapshot.views().get(current); if (view == null) return false;
        for (ViewDependency dependency : view.dependencies()) if (dependency.kind() == 1
                && (dependency.name().equals(start) || viewCycle(snapshot, start, dependency.name(), visited))) return true;
        return false;
    }
    /** The temporary domain while a main-domain DDL statement runs (domain.md §5, §6), else null. */
    private Snapshot ddlTemp;
    Snapshot dropViews(List<String> names, Snapshot snapshot) { return dropView(new SqlParser.DropView(names.stream().map(n -> new SqlParser.Name(List.of(n))).toList(), false, true), snapshot); }
    private Snapshot dropView(SqlParser.DropView command, Snapshot snapshot) {
        java.util.Set<String> drops = new java.util.HashSet<>();
        for (SqlParser.Name syntax : command.names()) {
            String name = name(syntax);
            if (snapshot.tables().containsKey(name) && Matviews.of(snapshot, name) == null) throw new SqlException("42809", "relation is not a view: " + name);
            if (!snapshot.views().containsKey(name)) { if (!command.ifExists()) throw new SqlException("42P01", "view does not exist: " + name); }
            else drops.add(name);
        }
        boolean changed;
        do {
            changed = false;
            for (View view : snapshot.views().values()) if (!drops.contains(view.name()) && view.dependencies().stream().anyMatch(dep -> dep.kind() == 1 && drops.contains(dep.name()))) {
                if (!command.cascade()) throw new SqlException("2BP01", "view has dependents");
                changed |= drops.add(view.name());
            }
        } while (changed);
        for (String name : drops) snapshot = snapshot.dropView(name);
        return snapshot;
    }

    private Snapshot createType(SqlParser.CreateType command, Snapshot snapshot, QueryEnvironment environment) {
        String name = name(command.name());
        if (snapshot.types().containsKey(name) || EnumDdl.builtin(name)) throw new SqlException("42710", "type already exists: " + name);
        List<SqlType.Field> fields = new ArrayList<>();
        ScalarPlan.Resolver resolver = environment.resolver();
        for (SqlParser.Column column : command.fields()) {
            if (fields.stream().anyMatch(f -> f.name().equals(column.name()))) throw new SqlException("42701", "duplicate composite field");
            boolean notNull = false;
            for (SqlParser.Constraint constraint : column.constraints()) {
                if (constraint.kind().equals("not_null")) notNull = true;
                else if (!constraint.kind().equals("null")) throw unsupported("composite field constraint");
            }
            fields.add(new SqlType.Field(column.name(), resolver.declaredType(column.type()), notNull));
        }
        SqlType type = SqlType.composite(name, fields);
        if (compositeDepth(type) > 32) throw new SqlException("54001", "composite nesting exceeds 32");
        return snapshot.putType(type);
    }
    private static int compositeDepth(SqlType type) {
        if (type.kind() == SqlType.Kind.ARRAY) return compositeDepth(type.element());
        if (type.kind() != SqlType.Kind.COMPOSITE) return 0;
        int depth = 0; for (SqlType.Field field : type.fields()) depth = Math.max(depth, compositeDepth(field.type())); return depth + 1;
    }
    static boolean dependsOn(SqlType type, String name) {
        if (name.equals(type.domain())) return true;
        if (type.kind() == SqlType.Kind.ARRAY) return dependsOn(type.element(), name);
        if (type.kind() == SqlType.Kind.ENUM) return type.name().equals(name);
        if (type.kind() == SqlType.Kind.DOMAIN) return type.definition() != null && dependsOn(type.definition().base(), name);
        if (type.kind() != SqlType.Kind.COMPOSITE) return false;
        if (type.name().equals(name)) return true;
        return type.fields().stream().anyMatch(field -> dependsOn(field.declaredType(), name));
    }
    private Snapshot dropType(SqlParser.DropType command, Snapshot snapshot) {
        for (SqlParser.Name syntax : command.names()) {
            String name = name(syntax);
            if (!snapshot.types().containsKey(name)) { if (command.ifExists()) continue; throw new SqlException("42704", "type does not exist: " + name); }
            boolean used = snapshot.tables().values().stream().anyMatch(table -> table.columns().stream().anyMatch(column -> dependsOn(column.type(), name)))
                || snapshot.types().values().stream().anyMatch(type -> !type.name().equals(name) && dependsOn(type, name));
            if (used) throw new SqlException(command.cascade() ? "0A000" : "2BP01", "type has dependent columns or fields");
            List<String> views = snapshot.views().values().stream().filter(view -> view.dependencies().stream().anyMatch(dep -> dep.kind() == 3 && dep.name().equals(name))).map(View::name).toList();
            if (!views.isEmpty()) { if (!command.cascade()) throw new SqlException("2BP01", "type has dependent views"); snapshot = dropView(new SqlParser.DropView(views.stream().map(n -> new SqlParser.Name(List.of(n))).toList(), false, true), snapshot); }
            snapshot = snapshot.dropType(name);
        }
        return snapshot;
    }

    private Snapshot drop(SqlParser.DropTable command, Snapshot snapshot) {
        for (SqlParser.Name syntax : command.names()) { String target = name(syntax); if (snapshot.views().containsKey(target) || snapshot.sequences().containsKey(target) || indexOwner(snapshot, target) != null) throw new SqlException("42809", "relation is not a table: " + target); if (!command.ifExists() && !snapshot.tables().containsKey(target)) throw new SqlException("42P01", "table does not exist: " + target); }
        java.util.Set<String> dropped = new java.util.HashSet<>();
        for (SqlParser.Name syntax : command.names()) {
            String name = name(syntax); if (!dropped.add(name)) continue;
            if (snapshot.tables().containsKey(name)) snapshot = SqlFunctions.dropTypes(List.of(name), snapshot, command.cascade(), this);
            for (Table child : new ArrayList<>(snapshot.tables().values())) if (!command.names().stream().anyMatch(n -> name(n).equals(child.name()))) {
                List<ForeignKey> retained = child.foreignKeys().stream().filter(key -> !key.parent().equals(name)).toList();
                if (retained.size() != child.foreignKeys().size()) { if (!command.cascade()) throw new SqlException("2BP01", "table has foreign key dependents"); snapshot = snapshot.put(child.withForeignKeys(retained)); }
            }
            if (snapshot.views().containsKey(name) || snapshot.sequences().containsKey(name) || indexOwner(snapshot, name) != null) throw new SqlException("42809", "relation is not a table: " + name);
            List<String> dependents = snapshot.views().values().stream().filter(view -> view.dependencies().stream().anyMatch(dep -> dep.kind() == 0 && dep.name().equals(name))).map(View::name).toList();
            if (!dependents.isEmpty()) {
                if (!command.cascade()) throw new SqlException("2BP01", "table has dependent views");
                snapshot = dropView(new SqlParser.DropView(dependents.stream().map(n -> new SqlParser.Name(List.of(n))).toList(), false, true), snapshot);
            }
            if (!snapshot.tables.containsKey(name)) {
                if (!command.ifExists()) throw new SqlException("42P01", "table does not exist: " + name);
            } else {
                for (Sequence sequence : new ArrayList<>(snapshot.sequences().values())) if (name.equals(sequence.owner())) {
                    List<String> users = snapshot.views().values().stream().filter(view -> view.dependencies().stream().anyMatch(dep -> dep.kind() == 2 && dep.name().equals(sequence.name()))).map(View::name).toList();
                    if (!users.isEmpty()) { if (!command.cascade()) throw new SqlException("2BP01", "owned sequence has dependent views"); snapshot = dropView(new SqlParser.DropView(users.stream().map(n -> new SqlParser.Name(List.of(n))).toList(), false, true), snapshot); }
                    snapshot = snapshot.dropSequence(sequence.name());
                }
                snapshot = snapshot.drop(name);
            }
        }
        return snapshot;
    }

    private Snapshot insert(SqlParser.Insert command, Snapshot snapshot, Snapshot pending, SqlValue[] args, CostMeter meter, Returning returning, QueryEnvironment environment, ViewWrites.Checks viewChecks) throws IOException {
        Table table = table(snapshot, command.table());
        if (command.defaultValues() && (!command.columns().isEmpty() || command.overriding() != null)) throw new SqlException("42601", "DEFAULT VALUES cannot have a target column list or OVERRIDING");
        int[] targets = new int[command.columns().isEmpty() ? table.columns.size() : command.columns().size()];
        for (int i = 0; i < targets.length; i++) {
            targets[i] = command.columns().isEmpty() ? i : table.column(command.columns().get(i));
            for (int j = 0; j < i; j++) if (targets[j] == targets[i]) throw new SqlException("42701", "duplicate INSERT target");
        }
        for (int i = 0; i < targets.length; i++) {
            Column target = table.columns.get(targets[i]);
            if (!target.isGenerated()) continue;
            if (command.query() != null) throw GeneratedColumns.insertError(target.name());
            if (!command.defaultValues()) for (List<SqlParser.Expr> row : command.values()) if (i < row.size() && !(row.get(i) instanceof SqlParser.Default)) throw GeneratedColumns.insertError(target.name());
        }
        ScalarPlan.Resolver resolver = environment.resolver();
        CheckEvaluator checks = new CheckEvaluator(table, environment);
        GeneratedColumns generation = GeneratedColumns.forInsert(table, environment);
        List<List<ScalarPlan.Expression>> inputs = new ArrayList<>();
        List<List<SqlParser.Expr>> syntaxRows = command.defaultValues() ? List.of(List.of()) : command.values();
        for (List<SqlParser.Expr> syntax : syntaxRows) {
            if (!command.defaultValues() && syntax.size() != targets.length) throw new SqlException("42601", "INSERT column count mismatch");
            var expressions = new ArrayList<ScalarPlan.Expression>(java.util.Collections.nCopies(table.columns.size(), null));
            for (int i = 0; i < syntax.size(); i++) {
                Column c = table.columns.get(targets[i]);
                boolean generated = syntax.get(i) instanceof SqlParser.Default || c.identity() != 0 && "user".equals(command.overriding());
                if (c.identity() == 2 && !generated && !"system".equals(command.overriding())) throw new SqlException("428C9", "cannot insert explicit value in GENERATED ALWAYS column");
                expressions.set(targets[i], assignment(resolver, generated ? defaultOf(c, environment) : syntax.get(i), c.declaredType()));
            }
            for (int i = 0; i < expressions.size(); i++) if (expressions.get(i) == null) expressions.set(i, assignment(resolver, defaultOf(table.columns.get(i), environment), table.columns.get(i).declaredType()));
            inputs.add(expressions);
        }
        try (RowSpool candidates = new RowSpool(table.types(), 0, null, command.query() == null ? null : meter.memory()); IndexMutation indexes = new IndexMutation(table, environment, session.workMem(), storageDatabase().scratchDirectory()).insertOnly();
             ForeignKeys.Batch references = new ForeignKeys.Batch(table, storageDatabase(), environment, session.workMem(), pending);
             Upsert upsert = command.conflict() == null ? null : new Upsert(table(pending, command.table()), command, environment, storageDatabase(), session.workMem(), returning, references, viewChecks)) {
            if (command.query() != null) {
                try (QueryPlan source = read(command.query(), snapshot, args, environment)) {
                    if (source.types().size() != targets.length) throw new SqlException("42601", "INSERT source column count mismatch");
                    ScalarPlan.Frame frame = new ScalarPlan.Frame();
                    List<ScalarPlan.Binding> bindings = new ArrayList<>();
                    for (int c = 0; c < targets.length; c++) bindings.add(new ScalarPlan.Binding(List.of(), "column" + c, source.types().get(c)));
                    ScalarPlan.Resolver sourceResolver = environment.resolver(bindings, frame);
                    var projection = new ArrayList<ScalarPlan.Expression>(java.util.Collections.nCopies(table.columns.size(), null));
                    for (int c = 0; c < targets.length; c++) {
                        Column column = table.columns.get(targets[c]); boolean generated = column.identity() != 0 && "user".equals(command.overriding());
                        if (column.identity() == 2 && !generated && !"system".equals(command.overriding())) throw new SqlException("428C9", "cannot insert explicit value in GENERATED ALWAYS column");
                        SqlParser.Literal literal = generated ? null : AssignmentSources.stringLiteral(command.query(), c);
                        // A bare string literal reads by a host column's input as the statement is analyzed (22P02 over no rows).
                        if (literal != null && column.type().kind() == SqlType.Kind.HOST) HostTypes.input(literal.text(), column.type().hostBase(), false);
                        projection.set(targets[c], generated ? assignment(resolver, defaultOf(column, environment), column.declaredType())
                            : literal != null && AssignmentSources.stringNative(column.type()) ? ScalarPlan.constant(SqlCasts.literal(literal.text(), column.type(), meter))
                            : assignment(sourceResolver, new SqlParser.Name(List.of("column" + c)), column.declaredType(), false));
                    }
                    for (int c = 0; c < projection.size(); c++) if (projection.get(c) == null) projection.set(c, assignment(resolver, defaultOf(table.columns.get(c), environment), table.columns.get(c).declaredType()));
                    Row row;
                    while ((row = source.next(meter)) != null) {
                        frame.values = row.values();
                        List<SqlValue> values = new ArrayList<>();
                        for (ScalarPlan.Expression expression : projection) values.add(expression.run(meter));
                        values = generation.apply(values, meter);
                        if (upsert == null) candidates.append(values); else upsert.accept(values);
                    }
                    if (meter.writeMetrics != null) meter.writeSourceActual = source.actualPlan(false);
                }
            } else { long beforeValues = meter.cost(); environment.initialize(meter); meter.writePhase("Values", beforeValues); for (List<ScalarPlan.Expression> input : inputs) {
                beforeValues = meter.cost(); meter.guard();
                List<SqlValue> values = new ArrayList<>(input.size());
                for (ScalarPlan.Expression expression : input) values.add(expression.run(meter));
                values = generation.apply(values, meter);
                meter.writePhase("Values", beforeValues);
                if (upsert == null) candidates.append(values); else upsert.accept(values);
            } }
            Table writable = table(pending, command.table());
            if (upsert != null) { Table changed = upsert.finish(); mutationAffected += upsert.affectedRows(); return changed == writable ? pending : references.apply(writePhase(pending.put(changed), meter), deferredReferences); }
            PersistentTree tree = writable.rows; long rowId = writable.nextRowId;
            try (RowSpool.Cursor rows = candidates.cursor()) {
                List<SqlValue> values;
                while ((values = rows.next()) != null) {
                    meter.guard(); validate(table, tree, values, null, checks, meter);
                    byte[] key = key(table, values, rowId, storageDatabase().environment());
                    if (tree.getEntry(key) != null) throw new SqlException("23505", "duplicate primary key");
                    indexes.add(null, null, values, key);
                    viewChecks.accept(values);
                    references.record(null, values);
                    tree = tree.put(Encoding.entry(key, values, null, null, storageDatabase().pageLayout(), meter, table.primaryKey));
                    mutationAffected++; if (returning != null) returning.add(null, values);
                    if (table.primaryKey.length == 0) { if (rowId == Long.MAX_VALUE) throw SqlException.numericOverflow(); rowId++; }
                }
            }
            return candidates.size() == 0 ? pending : references.apply(writePhase(pending.put(indexes.checkExclusions(indexes.apply(writable.changed(tree, rowId)))), meter), deferredReferences);
        }
    }

    private MergePlan.Result merge(SqlParser.Merge command, Snapshot snapshot, Snapshot pending, SqlValue[] args, QueryEnvironment environment, ViewWrites.Checks viewChecks) throws IOException {
        Table target = table(snapshot, command.table());
        RelationPlan source = relation(command.source(), snapshot, args, environment);
        try { return new MergePlan(command, target, table(pending, command.table()), pending, source, environment, storageDatabase(), session.workMem(), args).execute(deferredReferences, viewChecks); }
        catch (IOException | RuntimeException | Error failure) { source.close(); throw failure; }
    }

    private Snapshot update(SqlParser.Update command, Snapshot snapshot, Snapshot pending, SqlValue[] args, CostMeter meter, Returning returning, QueryEnvironment environment, ViewWrites.Checks viewChecks) throws IOException {
        if (!command.from().isEmpty()) throw unsupported("UPDATE FROM");
        Table table = table(snapshot, command.table());
        CheckEvaluator checks = new CheckEvaluator(table, environment);
        ScalarPlan.Frame frame = new ScalarPlan.Frame();
        ScalarPlan.Resolver resolver = environment.resolver(table.bindings(command.alias()), frame);
        environment.keySources(command.where());
        ScalarPlan.Expression predicate = predicate(resolver, command.where());
        List<ScalarPlan.Expression> assignments = new ArrayList<>(); List<Integer> targets = new ArrayList<>(); List<Integer> generatedDefaults = new ArrayList<>();
        for (SqlParser.Assignment assignment : command.assignments()) {
            int column = table.column(assignment.column());
            if (targets.contains(column) || generatedDefaults.contains(column)) throw new SqlException("42701", "multiple assignments to column");
            Column c = table.columns.get(column);
            if (c.isGenerated()) {
                if (!(assignment.expression() instanceof SqlParser.Default)) throw GeneratedColumns.updateError(c.name());
                generatedDefaults.add(column); continue;
            }
            targets.add(column);
            if (c.identity() == 2 && !(assignment.expression() instanceof SqlParser.Default)) throw new SqlException("428C9", "GENERATED ALWAYS column can only be updated to DEFAULT");
            assignments.add(assignment(resolver, assignment.expression() instanceof SqlParser.Default ? defaultOf(c, environment) : assignment.expression(), c.declaredType()));
        }
        boolean[] assignedColumns = new boolean[table.columns.size()];
        for (int target : targets) assignedColumns[target] = true;
        GeneratedColumns generation = GeneratedColumns.forUpdate(table, environment, assignedColumns);
        long beforeInitialize = meter.cost(); environment.initialize(meter); meter.writePhase("Filter", beforeInitialize);
        boolean[] changedColumns = new boolean[table.columns.size()];
        for (int target : targets) changedColumns[target] = true;
        for (int c = 0; c < changedColumns.length; c++) if (generation.computes(c)) changedColumns[c] = true;
        boolean[] touched = resolver.touched();
        if (returning != null) { boolean[] extra = returning.readTouched(changedColumns); for (int c = 0; c < touched.length; c++) touched[c] |= extra[c]; }
        Table writable = table(pending, command.table());
        PersistentTree tree = writable.rows;
        PersistentTree physical = writable.rows;
        PersistentTree replacements = PersistentTree.empty(storageDatabase().pageSize(), new TableLeafCodec(table.types(), table.primaryKey()), storageDatabase().pageCodec());
        boolean primaryKeyAssigned = Arrays.stream(table.primaryKey()).anyMatch(targets::contains);
        long beforeScan = meter.cost();
        try (RowSpool checkedRows = viewChecks.present() ? new RowSpool(table.types(), session.workMem(), storageDatabase().scratchDirectory(), meter.memory()) : null;
             RowSpool replacementOrder = new RowSpool(List.of(SqlType.BYTEA), session.workMem(), storageDatabase().scratchDirectory(), meter.memory().physicalMetadata());
             IndexMutation indexes = new IndexMutation(table, environment, session.workMem(), storageDatabase().scratchDirectory()).update(primaryKeyAssigned); ForeignKeys.Batch references = new ForeignKeys.Batch(table, storageDatabase(), environment, session.workMem(), pending); var cursor = new TableScan(table, command.alias(), table.columns.stream().map(Column::name).toList(), (mutationDomain == null || mutationDomain.equals("main") || mutationDomain.equals("temp")) ? command.where() : null, args, meter, touched, environment)) {
            meter.writePhase("Scan", beforeScan);
            PersistentTree.Entry entry;
            while (true) {
                long beforeRead = meter.cost(); entry = cursor.next();
                if (entry == null) { meter.writePhase("Scan", beforeRead); break; }
                meter.charge(Costs.STORAGE_ROW_READ); meter.guard();
                frame.values = Encoding.row(entry, table.types());
                meter.writePhase("Scan", beforeRead);
                long beforeFilter = meter.cost(); boolean accepted = matches(predicate, meter); meter.writePhase("Filter", beforeFilter);
                if (!accepted) continue;
                List<SqlValue> oldValues = frame.values;
                SqlValue[] assigned = new SqlValue[table.columns.size()];
                for (int i = 0; i < assignments.size(); i++) assigned[targets.get(i)] = assignments.get(i).run(meter);
                List<SqlValue> values = new java.util.AbstractList<>() {
                    public int size() { return assigned.length; }
                    public SqlValue get(int index) { return changedColumns[index] ? assigned[index] : oldValues.get(index); }
                };
                if (generation.any()) {
                    List<SqlValue> computed = generation.apply(values, meter);
                    for (int c = 0; c < assigned.length; c++) if (generation.computes(c)) assigned[c] = computed.get(c);
                }
                byte[] key = table.primaryKey.length == 0 ? entry.key() : key(table, values, 0, storageDatabase().environment());
                validate(table, tree, values, entry.key(), checks, meter);
                if (replacements.getEntry(key) != null) throw new SqlException("23505", "duplicate primary key");
                indexes.add(oldValues, entry.key(), values, key);
                references.record(oldValues, values);
                if (checkedRows != null) checkedRows.append(values);
                tree = tree.remove(entry.key());
                if (primaryKeyAssigned) physical = physical.remove(entry.key());
                replacements = replacements.put(Encoding.entry(key, values, entry, changedColumns, storageDatabase().pageLayout(), meter, table.primaryKey));
                replacementOrder.append(List.of(SqlValue.ofBytes(key)));
                mutationAffected++; if (returning != null) returning.add(frame.values, values);
            }
            try (var changed = replacementOrder.cursor()) {
                List<SqlValue> ordered;
                while ((ordered = changed.next()) != null) {
                    entry = replacements.getEntry(ordered.getFirst().asBytes());
                    if (tree.getEntry(entry.key()) != null) throw new SqlException("23505", "duplicate primary key");
                    tree = tree.put(entry); physical = physical.put(entry);
                }
            }
            if (tree == writable.rows) return pending;
            Table changedTable = indexes.apply(writable.changed(physical, writable.nextRowId));
            if (checkedRows != null) try (var checked = checkedRows.cursor()) { List<SqlValue> values; while ((values = checked.next()) != null) viewChecks.accept(values); }
            return references.apply(writePhase(pending.put(indexes.checkExclusions(changedTable)), meter), deferredReferences);
        }
    }

    private Snapshot delete(SqlParser.Delete command, Snapshot snapshot, Snapshot pending, SqlValue[] args, CostMeter meter, Returning returning, QueryEnvironment environment) throws IOException {
        if (!command.using().isEmpty()) throw unsupported("DELETE USING");
        Table table = table(snapshot, command.table());
        ScalarPlan.Frame frame = new ScalarPlan.Frame();
        ScalarPlan.Resolver resolver = environment.resolver(table.bindings(command.alias()), frame);
        environment.keySources(command.where());
        ScalarPlan.Expression predicate = predicate(resolver, command.where());
        long beforeInitialize = meter.cost(); environment.initialize(meter); meter.writePhase("Filter", beforeInitialize);
        boolean[] touched = resolver.touched();
        if (returning != null) { boolean[] extra = returning.readTouched(null); for (int c = 0; c < touched.length; c++) touched[c] |= extra[c]; }
        Table writable = table(pending, command.table());
        PersistentTree tree = writable.rows;
        long beforeScan = meter.cost();
        try (IndexMutation indexes = new IndexMutation(table, environment, session.workMem(), storageDatabase().scratchDirectory()); ForeignKeys.Batch references = new ForeignKeys.Batch(table, storageDatabase(), environment, session.workMem(), pending); var cursor = new TableScan(table, command.alias(), table.columns.stream().map(Column::name).toList(), (mutationDomain == null || mutationDomain.equals("main") || mutationDomain.equals("temp")) ? command.where() : null, args, meter, touched, environment)) {
            meter.writePhase("Scan", beforeScan);
            PersistentTree.Entry entry;
            while (true) {
                long beforeRead = meter.cost(); entry = cursor.next();
                if (entry == null) { meter.writePhase("Scan", beforeRead); break; }
                meter.charge(Costs.STORAGE_ROW_READ); meter.guard(); frame.values = Encoding.row(entry, table.types());
                meter.writePhase("Scan", beforeRead);
                long beforeFilter = meter.cost(); boolean accepted = matches(predicate, meter); meter.writePhase("Filter", beforeFilter);
                if (accepted) { mutationAffected++; indexes.add(frame.values, entry.key(), null, null); references.record(frame.values, null); tree = tree.remove(entry.key()); if (returning != null) returning.add(frame.values, null); }
            }
            return tree == writable.rows ? pending : references.apply(writePhase(pending.put(indexes.apply(writable.changed(tree, writable.nextRowId))), meter), deferredReferences);
        }
    }

    private Snapshot analyze(SqlParser.Analyze command, Snapshot snapshot, SqlValue[] args, QueryEnvironment environment) throws IOException {
        if (Matviews.plain(snapshot, name(command.table())) != null) return snapshot;
        Table table = table(snapshot, command.table()); List<Integer> columns = new ArrayList<>();
        if (command.columns().isEmpty()) for (int i = 0; i < table.columns().size(); i++) columns.add(i);
        else for (String name : command.columns()) { int column = table.column(name); if (columns.contains(column)) throw new SqlException("42701", "duplicate ANALYZE column"); columns.add(column); }
        Map<Integer,ColumnStatistics> facts = new TreeMap<>(table.statistics());
        // A virtual generated column is never analyzed, named or not (statistics.md §8).
        for (int column : columns) if (!table.columns().get(column).isVirtual()) facts.put(column, ColumnStatistics.collect(table, column, args, environment));
        return snapshot.put(table.withStatistics(facts));
    }

    private QueryPlan select(SqlParser.Select query, Snapshot snapshot, SqlValue[] args, QueryEnvironment environment) {
        Snapshot roots = environment.readRoot == null ? snapshot : environment.readRoot;
        environment.keySources(query.where()); environment.keySources(query.from());
        QueryPlan nested = NestedSelectPlan.resolve(query, environment, name -> Matviews.plain(DomainRouting.readDomain(roots, name), name(name)), (body, scope) -> read(body, roots, args, scope), database.scratchDirectory(), session.workMem());
        if (nested != null) return nested;
        boolean contradictory = Contradictions.proven(query.where(), args);
        if (WindowSyntax.needed(query)) {
            RelationPlan input;
            if (query.from().isEmpty()) input = new RelationPlan() {
                private boolean done;
                public List<ScalarPlan.Binding> bindings() { return List.of(); }
                public List<String> names() { return List.of(); }
                public List<SqlType> types() { return List.of(); }
                public void touch(boolean[] touched) { }
                public Row next(CostMeter meter) { if (done) return null; done = true; return new Row(List.of(), List.of()); }
                public void close() { done = true; }
            };
            else {
                SqlParser.From from = query.from().getFirst();
                for (int i = 1; i < query.from().size(); i++) from = new SqlParser.Join(from, query.from().get(i), "cross", null, List.of(), false);
                input = relation(from, snapshot, args, environment, query.where());
            }
            if (contradictory) input = Contradictions.empty(input);
            environment.captureStars(query.items(), input.bindings());
            try {
                if (query.where() != null) {
                    ScalarPlan.Expression validation = environment.resolver(input.bindings(), new ScalarPlan.Frame()).resolve(query.where(), SqlType.BOOLEAN);
                    if (validation.type() != SqlType.BOOLEAN) throw SqlException.typeMismatch("WHERE requires boolean");
                    if (AggregatePlan.needed(query)) {
                        SqlParser.Expr residual = null;
                        for (SqlParser.Expr term : FilterRules.terms(query.where())) if (!input.push(term)) residual = FilterRules.and(residual, term);
                        query = new SqlParser.Select(query.items(), residual, query.order(), query.limit(), query.offset(), query.distinct(), query.from(), query.group(), query.having(), query.distinctOn(), query.windows());
                    }


                }
                QueryPlan windowInput = input; List<ScalarPlan.Binding> windowBindings = input.bindings();
                if (AggregatePlan.needed(query) || query.windows().stream().anyMatch(w -> w.spec().partition().stream().anyMatch(AggregatePlan::contains) || w.spec().order().stream().anyMatch(o -> AggregatePlan.contains(o.expression())))) {
                    GroupedWindow.Prepared grouped = GroupedWindow.prepare(query, input, input.bindings(), args, environment, database.scratchDirectory(), session.workMem());
                    query = grouped.query(); windowInput = grouped.source(); windowBindings = grouped.bindings();
                }
                WindowPlan window = new WindowPlan(query, windowInput, windowBindings, environment);
                return new ProjectionPlan(window.rewritten(), window, window.bindings(), environment, database.scratchDirectory(), session.workMem());
            } catch (RuntimeException | Error failure) { input.close(); throw failure; }
        }
        if (query.from().isEmpty()) return AggregatePlan.needed(query) ? new AggregatePlan(query, (Table) null, null, args, database.scratchDirectory(), session.workMem(), environment) : ScalarPlan.resolve(query, args, environment);
        if (query.from().size() == 1 && query.from().getFirst() instanceof SqlParser.Table source
            && (source.name().parts().size() != 1 || environment.cte(source.name().parts().getFirst()) == null)
            && !CatalogRelation.recognized(source.name())
            && Matviews.plain(DomainRouting.readDomain(snapshot, source.name()), name(source.name())) == null) {
            Table table = readTable(snapshot, source.name());
            environment.viewTable(table);
            if (AggregatePlan.needed(query)) return AggregatePlan.fromTable(query, table, source, args, database.scratchDirectory(), session.workMem(), environment);
            return new TableQueryPlan(query, table, source, args, session.workMem(), database.scratchDirectory(), environment);
        }
        SqlParser.From syntax = query.from().getFirst();
        for (int i = 1; i < query.from().size(); i++) syntax = new SqlParser.Join(syntax, query.from().get(i), "cross", null, List.of(), false);
        RelationPlan source = relation(syntax, snapshot, args, environment, contradictory ? null : query.where(), query);
        if (contradictory) source = Contradictions.empty(source);
        try {
            if (query.where() != null) {
                ScalarPlan.Resolver validation = environment.resolver(source.bindings(), new ScalarPlan.Frame());
                ScalarPlan.Expression filter = validation.resolve(query.where(), SqlType.BOOLEAN);
                if (filter.type() != SqlType.BOOLEAN) throw SqlException.typeMismatch("WHERE requires boolean");
                SqlParser.Expr residual = null;
                for (SqlParser.Expr term : FilterRules.terms(query.where())) if (!source.push(term)) residual = FilterRules.and(residual, term);
                query = new SqlParser.Select(query.items(), residual, query.order(), query.limit(), query.offset(), query.distinct(), query.from(), query.group(), query.having(), query.distinctOn());
            }
            if (AggregatePlan.needed(query)) return new AggregatePlan(query, source, source.bindings(), args, database.scratchDirectory(), session.workMem(), environment);
            return new ProjectionPlan(query, source, source.bindings(), environment, database.scratchDirectory(), session.workMem());
        } catch (RuntimeException | Error failure) { source.close(); throw failure; }
    }

    private RelationPlan relation(SqlParser.From syntax, Snapshot snapshot, SqlValue[] args, QueryEnvironment environment) {
        return relation(syntax, snapshot, args, environment, null);
    }
    private RelationPlan relation(SqlParser.From syntax, Snapshot snapshot, SqlValue[] args, QueryEnvironment environment, SqlParser.Expr predicate) {
        return relation(syntax, snapshot, args, environment, predicate, null);
    }
    private RelationPlan relation(SqlParser.From syntax, Snapshot snapshot, SqlValue[] args, QueryEnvironment environment, SqlParser.Expr predicate, SqlParser.Select queryContext) {
        Snapshot roots = environment.readRoot == null ? snapshot : environment.readRoot;
        return new RelationPlanner(args, name -> readTable(roots, name),
            name -> Matviews.plain(DomainRouting.readDomain(roots, name), name(name)),
            (query, scope) -> read(query, roots, args, scope),
            (query, scope) -> values(query, args, scope, false), database.scratchDirectory(), session.workMem()).select(queryContext).relation(syntax, environment, predicate);
    }

    private static boolean writes(SqlParser.Statement statement) {
        if (statement instanceof SqlParser.Explain) return false;
        if (statement instanceof SqlParser.With with) return writes(with.body()) || with.ctes().stream().anyMatch(cte -> writes(cte.body()));
        return !(statement instanceof SqlParser.Select || statement instanceof SqlParser.Values || statement instanceof SqlParser.SetOperation || statement instanceof SqlParser.QueryTail);
    }
    private QueryEnvironment withScope(SqlParser.With with, Snapshot snapshot, SqlValue[] args, QueryEnvironment environment) {
        QueryEnvironment scope = environment.fork();
        java.util.Set<String> names = new java.util.HashSet<>();
        for (SqlParser.Cte cte : with.ctes()) if (!names.add(cte.name())) throw new SqlException("42712", "duplicate CTE name");
        List<Integer> order = with.recursive() ? recursiveOrder(with.ctes()) : java.util.stream.IntStream.range(0, with.ctes().size()).boxed().toList();
        for (int position = 0; position < order.size(); position++) {
            int i = order.get(position);
            SqlParser.Cte cte = with.ctes().get(i);
            SearchCycle.requireRecursive(cte, with.recursive());
            if (with.recursive() && CteReferences.count(cte.body(), cte.name()) != 0) {
                QueryEnvironment recursiveScope = scope.body();
                scope.cte(cte.name(), new CtePlan(() -> new RecursivePlan(cte, recursiveScope), List.of(), true).correlated(recursiveScope.correlated));
                continue;
            }
            int references = CteReferences.count(with.body(), cte.name());
            for (int later = position + 1; later < order.size(); later++) {
                SqlParser.Statement body = with.ctes().get(order.get(later)).body(); int count = CteReferences.count(body, cte.name());
                references += count;
            }
            boolean materialized = writes(cte.body()) || "materialized".equals(cte.materialization()) || references > 1 && !"not_materialized".equals(cte.materialization());
            QueryEnvironment bodyScope = scope.body();
            scope.cte(cte.name(), new CtePlan(() -> read(cte.body(), snapshot, args, bodyScope), cte.columns(), materialized).correlated(bodyScope.correlated).inline(references == 1 ? cte.body() : null, bodyScope));
        }
        return scope;
    }
    /**
     * A WITH RECURSIVE list's planning order (recursive-cte.md §3): PostgreSQL's topological sort. Each
     * CTE depends on the other CTEs of the list its body names; position by position, the first
     * remaining CTE with no unplaced dependency is swapped in. None left is mutual recursion, 0A000.
     */
    private static List<Integer> recursiveOrder(List<SqlParser.Cte> ctes) {
        List<java.util.Set<Integer>> dependencies = new ArrayList<>();
        for (int i = 0; i < ctes.size(); i++) {
            java.util.Set<Integer> set = new java.util.HashSet<>();
            for (int j = 0; j < ctes.size(); j++) if (j != i && CteReferences.count(ctes.get(i).body(), ctes.get(j).name()) != 0) set.add(j);
            dependencies.add(set);
        }
        List<Integer> order = new ArrayList<>();
        for (int i = 0; i < ctes.size(); i++) order.add(i);
        for (int i = 0; i < order.size(); i++) {
            int found = -1;
            for (int k = i; k < order.size(); k++) if (dependencies.get(order.get(k)).isEmpty()) { found = k; break; }
            if (found < 0) throw new SqlException("0A000", "mutual recursion between WITH items is not implemented");
            int placed = order.get(found); order.set(found, order.get(i)); order.set(i, placed);
            for (int k = i + 1; k < order.size(); k++) dependencies.get(order.get(k)).remove(placed);
        }
        return order;
    }

    private QueryPlan read(SqlParser.Statement query, Snapshot snapshot, SqlValue[] args, QueryEnvironment environment) {
        if (environment.readRoot != null) snapshot = environment.readRoot;
        if (query instanceof SqlParser.Explain explain) {
            boolean previous = environment.explainProbe(); environment.explainProbe(true); QueryPlan inner = null;
            CostMeter outcome = environment.meter(), execution = explain.analyze() ? outcome.fork() : null;
            if (execution != null) environment.meter(execution);
            try {
                if (explain.inner() instanceof SqlParser.CreateTable create) {
                    if (create.asQuery() == null) throw new SqlException("42601", "EXPLAIN requires CREATE TABLE AS query");
                    inner = read(create.asQuery(), snapshot, args, environment);
                    DomainRouting.Route route = DomainRouting.route(create, snapshot);
                    String target = create.name().parts().getLast();
                    if (target.startsWith("jed_")) throw new SqlException("42939", "reserved relation name");
                    if (relationTaken(snapshot.domain(route.domain()), target)) {
                        if (!create.ifNotExists()) throw new SqlException("42P07", "table already exists: " + target);
                        return new ExplainPlan(explain, inner, outcome, execution, true);
                    }
                    if (execution != null) inner = new AnalyzedCreatePlan(inner, () -> prepare(create, args, execution), execution, create.withData());
                } else if (explain.inner() instanceof SqlParser.CreateView view && view.materialized()) {
                    // EXPLAIN CREATE MATERIALIZED VIEW renders the body's plan after §2 steps 1–4 (materialized-views.md §7).
                    PreparedMatview prepared = prepareMatview(view, snapshot, environment);
                    inner = prepared.body();
                    if (prepared.taken()) return new ExplainPlan(explain, inner, outcome, execution, true);
                    if (execution != null) inner = new AnalyzedCreatePlan(inner, () -> prepare(view, args, execution), execution, view.withData());
                } else if (explain.inner() instanceof SqlParser.CreateView) throw new SqlException("42601", "EXPLAIN requires a query or mutation");
                else inner = read(explain.inner(), snapshot, args, environment);
                if (execution != null && inner instanceof DmlExplanation metadata) inner = new AnalyzedWritePlan(metadata, () -> prepare(explain.inner(), args, execution), execution);
                else if (execution != null && (explain.inner() instanceof SqlParser.Merge || explain.inner() instanceof SqlParser.With with && writes(with))) inner = new AnalyzedStatementPlan(inner, () -> prepare(explain.inner(), args, execution), execution);
                return new ExplainPlan(explain, inner, outcome, execution);
            }
            catch (RuntimeException | Error failure) { if (inner != null) inner.close(); throw failure; }
            finally { environment.explainProbe(previous); }
        }
        if (environment.shapeOnly() && (query instanceof SqlParser.Insert || query instanceof SqlParser.Update || query instanceof SqlParser.Delete)) {
            SqlParser.Statement command = ViewWrites.expand(query, snapshot, environment).statement();
            SqlParser.Name target = DomainRouting.target(command); Table table = readTable(snapshot, target);
            String alias, oldAlias, newAlias; List<SqlParser.Item> items; boolean old;
            if (command instanceof SqlParser.Insert insert) { alias = insert.alias(); oldAlias = insert.oldAlias(); newAlias = insert.newAlias(); items = insert.returning(); old = false; }
            else if (command instanceof SqlParser.Update update) { alias = update.alias(); oldAlias = update.oldAlias(); newAlias = update.newAlias(); items = update.returning(); old = false; }
            else { SqlParser.Delete delete = (SqlParser.Delete)command; alias = delete.alias(); oldAlias = delete.oldAlias(); newAlias = delete.newAlias(); items = delete.returning(); old = true; }
            return new Returning(table, alias, items, oldAlias, newAlias, old, args, environment).finish(environment.meter());
        }
        if (environment.explainProbe() && (query instanceof SqlParser.Insert || query instanceof SqlParser.Update || query instanceof SqlParser.Delete)) {
            SqlParser.Statement command = ViewWrites.expand(query, snapshot, environment).statement();
            Table target = readTable(snapshot, DomainRouting.target(command)); Snapshot selected = snapshot;
            return new DmlExplanation(command, target, args, environment, body -> read(body, selected, args, environment));
        }
        if (query instanceof SqlParser.Merge merge) {
            if (!environment.explainProbe()) throw unsupported("MERGE as read query");
            ViewWrites.Expanded expanded = ViewWrites.expand(merge, snapshot, environment);
            SqlParser.Merge command = (SqlParser.Merge)expanded.statement(); Table target = table(snapshot, command.table());
            RelationPlan source = relation(command.source(), snapshot, args, environment);
            try { return new MergePlan(command, target, target, snapshot, source, environment, database, session.workMem(), args).metadata(); }
            catch (RuntimeException | Error failure) { source.close(); throw failure; }
        }
        if (query instanceof SqlParser.With with) { QueryEnvironment scope = withScope(with, snapshot, args, environment); return new WithPlan(with, scope, read(with.body(), snapshot, args, scope)); }
        if (query instanceof SqlParser.Select select) return environment.wrap(select(ConstantFolding.select(select, environment), snapshot, args, environment));
        if (query instanceof SqlParser.Values values) return environment.wrap(values(values, args, environment));
        if (query instanceof SqlParser.SetOperation set) {
            QueryPlan left = read(set.left(), snapshot, args, environment), right = null;
            try { right = read(set.right(), snapshot, args, environment); return environment.wrap(new SetPlan(left, right, set.kind(), set.all(), database.scratchDirectory(), session.workMem(), literalColumns(set.left()), literalColumns(set.right()))); }
            catch (RuntimeException | Error failure) { left.close(); if (right != null) right.close(); throw failure; }
        }
        if (query instanceof SqlParser.QueryTail tail) {
            if (tail.query() instanceof SqlParser.Select inner && (tail.order().isEmpty() || inner.order().isEmpty())
                && (tail.limit() == null || inner.limit() == null) && (tail.offset() == null || inner.offset() == null)) {
                return read(new SqlParser.Select(inner.items(), inner.where(), tail.order().isEmpty() ? inner.order() : tail.order(), tail.limit() == null ? inner.limit() : tail.limit(), tail.offset() == null ? inner.offset() : tail.offset(), inner.distinct(), inner.from(), inner.group(), inner.having(), inner.distinctOn(), inner.windows()), snapshot, args, environment);
            }
            if (tail.query() instanceof SqlParser.SetOperation) for (SqlParser.Order order : tail.order()) {
                SqlParser.Expr key = order.expression(); while (key instanceof SqlParser.Collate collate) key = collate.value();
                if (!(key instanceof SqlParser.Name || key instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.INTEGER)) throw unsupported("set-operation ORDER BY expressions");
            }
            QueryPlan source = read(tail.query(), snapshot, args, environment);
            try {
                List<ScalarPlan.Binding> bindings = new ArrayList<>();
                for (int c = 0; c < source.types().size(); c++) bindings.add(new ScalarPlan.Binding(List.of(), source.names().get(c), source.declaredTypes().get(c), false, false, source.collations().get(c).asColumn()));
                SqlParser.Select wrapper = new SqlParser.Select(List.of(new SqlParser.Item(new SqlParser.Star(List.of()), null)), null, tail.order(), tail.limit(), tail.offset(), false);
                return environment.wrap(new ProjectionPlan(wrapper, source, bindings, environment, database.scratchDirectory(), session.workMem(), false));
            } catch (RuntimeException | Error failure) { source.close(); throw failure; }
        }
        throw unsupported("query source");
    }

    /** The text of each column a set-operation arm projects as a bare string literal, else null (types.md §5). */
    static String[] literalColumns(SqlParser.Statement arm) {
        List<SqlParser.Expr> cells;
        if (arm instanceof SqlParser.QueryTail tail) return literalColumns(tail.query());
        if (arm instanceof SqlParser.Select select) cells = select.items().stream().map(SqlParser.Item::expression).toList();
        else if (arm instanceof SqlParser.Values values && values.rows().size() == 1) cells = values.rows().getFirst();
        else return new String[0];
        String[] result = new String[cells.size()];
        for (int c = 0; c < result.length; c++) {
            if (cells.get(c) instanceof SqlParser.Star) return new String[0];
            if (cells.get(c) instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING) result[c] = literal.text();
        }
        return result;
    }
    private QueryPlan values(SqlParser.Values values, SqlValue[] args, QueryEnvironment environment) {
        return values(values, args, environment, true);
    }
    private QueryPlan values(SqlParser.Values values, SqlValue[] args, QueryEnvironment environment, boolean wrapperNeeded) {
        ScalarPlan.Resolver resolver = environment.resolver();
        int width = values.rows().getFirst().size();
        List<List<ScalarPlan.Expression>> rows = new ArrayList<>();
        List<SqlType> types = new ArrayList<>(); List<String> names = new ArrayList<>();
        boolean[] bareNulls = new boolean[width];
        List<CollationDerivation> collations = new ArrayList<>();
        for (int c = 0; c < width; c++) { types.add(null); names.add("column" + (c + 1)); collations.add(CollationDerivation.NONE); }
        boolean[] literalOnly = new boolean[width]; java.util.Arrays.fill(literalOnly, true);
        for (List<SqlParser.Expr> row : values.rows()) {
            if (row.size() != width) throw new SqlException("42601", "VALUES rows have different widths");
            List<ScalarPlan.Expression> expressions = new ArrayList<>();
            for (int c = 0; c < width; c++) {
                if (row.get(c) instanceof SqlParser.Default) throw new SqlException("42601", "DEFAULT is only valid in INSERT VALUES");
                bareNulls[c] |= row.get(c) instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD && literal.text().equals("null");
                // A bare string takes no part in choosing the column type; it is read below (types.md §5).
                if (values.rows().size() > 1 && ScalarPlan.bareString(row.get(c))) { expressions.add(null); continue; }
                ScalarPlan.Expression expression = resolver.resolve(row.get(c), types.get(c)); expressions.add(expression); collations.set(c, CollationDerivation.merge(collations.get(c), expression.collation()));
                // A column typed only by string literals so far adapts to a later bpchar row (bpchar.md §5).
                boolean literal = row.get(c) instanceof SqlParser.Literal cell && cell.kind() == Lexer.Kind.STRING;
                if (types.get(c) != null && types.get(c).kind() == SqlType.Kind.TEXT && literalOnly[c] && expression.type().kind() == SqlType.Kind.BPCHAR) types.set(c, SqlType.BPCHAR);
                if (!literal && !(row.get(c) instanceof SqlParser.Literal word && word.kind() == Lexer.Kind.WORD && word.text().equals("null"))) literalOnly[c] = false;
                try { types.set(c, types.get(c) == null ? expression.type() : ScalarPlan.common(types.get(c), expression.type())); }
                catch (SqlException failure) { if (failure.sqlState().equals("42883")) throw SqlException.typeMismatch("VALUES column types cannot be matched"); throw failure; }
            }
            rows.add(expressions);
        }
        for (int r = 0; r < rows.size(); r++) for (int c = 0; c < width; c++) if (rows.get(r).get(c) == null) {
            ScalarPlan.Expression expression = resolver.resolve(values.rows().get(r).get(c), ScalarPlan.literalContext(types.get(c)));
            rows.get(r).set(c, expression); collations.set(c, CollationDerivation.merge(collations.get(c), expression.collation()));
            try { types.set(c, types.get(c) == null ? expression.type() : ScalarPlan.common(types.get(c), expression.type())); }
            catch (SqlException failure) { if (failure.sqlState().equals("42883")) throw SqlException.typeMismatch("VALUES column types cannot be matched"); throw failure; }
        }
        for (int c = 0; c < width; c++) types.set(c, types.get(c) == SqlType.UNKNOWN ? SqlType.TEXT : bareNulls[c] ? types.get(c).withoutModifiers() : types.get(c));
        QueryPlan relation = new QueryPlan() {
            int index; long actual;
            public void requireAnalyze() {}
            public PlanNode actualPlan(boolean verbose) { PlanNode node = explain(verbose); PlanNode leaf = new PlanNode("Values", "rows=" + rows.size(), rows.size(), actual, List.of(), "buffered"); return wrapperNeeded ? new PlanNode(node.label(), node.detail(), node.rows(), actual, List.of(leaf), node.lane()) : leaf; }
            public List<String> names() { return List.copyOf(names); }
            public List<SqlType> types() { return List.copyOf(types); }
            public List<SqlType> declaredTypes() {
                var declared = new ArrayList<>(types);
                for (int i = 0; i < width; i++) {
                    SqlType first = rows.getFirst().get(i).declaredType();
                    if (!first.hasDomain()) continue;
                    boolean same = true;
                    for (var row : rows) if (!row.get(i).declaredType().declared().equals(first.declared())) { same = false; break; }
                    if (same) declared.set(i, first);
                }
                return List.copyOf(declared);
            }
            public List<CollationDerivation> collations() { return List.copyOf(collations); }
            public PlanNode explain(boolean verbose) {
                long work = rows.size(); for (List<SqlParser.Expr> row : values.rows()) for (SqlParser.Expr cell : row) work = PlanEstimate.add(work, PlanEstimate.operations(cell));
                PlanNode leaf = new PlanNode("Values", "rows=" + rows.size(), rows.size(), work, List.of(), "buffered");
                return wrapperNeeded ? new PlanNode("Subquery *VALUES*", "", rows.size(), work, List.of(leaf), "buffered") : leaf;
            }
            public Row next(CostMeter meter) {
                long before = meter.cost(); try {
                if (index < rows.size()) {
                    List<ScalarPlan.Expression> expressions = rows.get(index++);
                    meter.charge(Costs.ROW_PRODUCED); meter.guard();
                    List<SqlValue> result = new ArrayList<>();
                    for (int c = 0; c < width; c++) result.add(SqlCasts.unified(expressions.get(c).run(meter), types.get(c), meter));
                    return new Row(names, result);
                }
                return null;
                } finally { actual += meter.cost() - before; }
            }
        };
        if (!wrapperNeeded) return relation;
        List<ScalarPlan.Binding> bindings = new ArrayList<>();
        for (int c = 0; c < width; c++) bindings.add(new ScalarPlan.Binding(List.of("*VALUES*"), names.get(c), relation.declaredTypes().get(c), false, false, collations.get(c).asColumn()));
        SqlParser.Select wrapper = new SqlParser.Select(List.of(new SqlParser.Item(new SqlParser.Star(List.of()), null)), null, values.order(), values.limit(), values.offset(), false);
        return new ProjectionPlan(wrapper, relation, bindings, environment, database.scratchDirectory(), session.workMem());
    }
    /** The output columns of a set-operation arm that are bare string literals (unknown-typed in PostgreSQL). */
    private static List<Boolean> stringLiterals(SqlParser.Statement arm) {
        if (!(arm instanceof SqlParser.Select select)) return List.of();
        List<Boolean> literals = new ArrayList<>();
        for (SqlParser.Item item : select.items()) literals.add(item.expression() instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING);
        return literals;
    }
    /** The placeholder {@link #defaultOf} gives a column with no default of its own: its domain's default, else NULL (domain.md §4). */
    static final SqlParser.Literal DOMAIN_DEFAULT = new SqlParser.Literal(Lexer.Kind.WORD, "null");
    /**
     * An assignment of {@code syntax} to a slot declared {@code declared}: the assignment conversion to
     * the erased type, then the declared type's domain check plan, if any (domain.md §3, §4).
     */
    static ScalarPlan.Expression assignment(ScalarPlan.Resolver resolver, SqlParser.Expr syntax, SqlType declared) { return assignment(resolver, syntax, declared, true); }
    /** {@code castNode} false: an INSERT … SELECT column, whose registered store cast charges per non-NULL value. */
    static ScalarPlan.Expression assignment(ScalarPlan.Resolver resolver, SqlParser.Expr syntax, SqlType declared, boolean castNode) {
        SqlType target = declared.erased();
        QueryEnvironment environment = resolver.environment();
        DomainChecks.Plan plan = environment == null ? null : DomainChecks.plan(declared, environment);
        if (syntax == DOMAIN_DEFAULT && declared.domain() != null && environment != null) {
            SqlParser.StoredExpression inherited = DomainChecks.chain(declared.domain(), environment).getFirst().defaultValue();
            if (inherited != null) {
                StoredDefinitions.require(inherited, "default of domain \"" + declared.domain() + "\"");
                syntax = inherited;
            }
        }
        ScalarPlan.Expression base = baseAssignment(resolver, syntax, target, castNode);
        if (plan == null) return base;
        return new ScalarPlan.Expression(target, meter -> { SqlValue value = base.run(meter); plan.apply(value, meter); return value; }, false, base.collation());
    }
    /**
     * A scalar assignment through a registered assignment (or implicit) cast is a cast node in the tree
     * (host-types.md §5.2): charged like a call per row, a NULL included, and folded over an immutable
     * constant operand.
     */
    private static ScalarPlan.Expression assignmentCastNode(ScalarPlan.Resolver resolver, ScalarPlan.Expression source, SqlType target) {
        SqlType from = source.type();
        if (from == SqlType.UNKNOWN || from.kind() == SqlType.Kind.ARRAY || target.kind() == SqlType.Kind.ARRAY || HostCasts.base(from).equals(HostCasts.base(target))) return source;
        HostRegistry registry = HostCasts.registry(resolver);
        if (registry == null || registry.casts.isEmpty()) return source;
        HostRegistry.Cast cast = HostCasts.find(registry, from, target, HostRegistry.CastContext.ASSIGNMENT);
        if (cast == null) return source;
        ScalarPlan.Expression node = HostCasts.call(source, cast, target, false);
        if (source.constant() && cast.function().volatility() == HostFunction.Volatility.IMMUTABLE) {
            try { SqlValue value = source.run(null); return ScalarPlan.constant(value.isNull() ? SqlValue.nullValue(target) : HostCasts.apply(cast, value, target, false, null)); }
            catch (RuntimeException failure) { return node; }
        }
        return node;
    }
    /** A registered assignment cast between two built-in types (layout-classes.md §13.9), element-wise over arrays. */
    private static boolean registeredAssignment(ScalarPlan.Resolver resolver, SqlType source, SqlType target) {
        HostRegistry registry = HostCasts.registry(resolver);
        if (registry == null || registry.casts.isEmpty()) return false;
        if (source.kind() == SqlType.Kind.ARRAY && target.kind() == SqlType.Kind.ARRAY) { source = source.element(); target = target.element(); }
        return !HostCasts.base(source).equals(HostCasts.base(target)) && HostCasts.find(registry, source, target, HostRegistry.CastContext.ASSIGNMENT) != null;
    }
    private static ScalarPlan.Expression baseAssignment(ScalarPlan.Resolver resolver, SqlParser.Expr syntax, SqlType target, boolean castNode) {
        SqlParser.Expr unwrapped = DefaultExpression.unwrap(syntax);
        SqlType context = target.isComposite() && !(unwrapped instanceof SqlParser.RowConstructor || unwrapped instanceof SqlParser.Literal || unwrapped instanceof SqlParser.Parameter) ? null : target;
        // A char(n)[] target reads its source unbounded, then pads each element or traps 22001 (bpchar.md §3).
        boolean bpcharArray = target.kind() == SqlType.Kind.ARRAY && target.element().kind() == SqlType.Kind.BPCHAR;
        if (bpcharArray && context != null) context = target.withoutModifiers();
        // An array typmod applies after the value is built, as an assignment coercion (array.md §13).
        if (target.kind() == SqlType.Kind.ARRAY && !unmodified(target.element()).equals(target.element())
                && !(target.element().isHost() && target.element().hostType().readsTypmod())) context = SqlType.array(unmodified(target.element()));
        if (unwrapped instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING && (target.isInteger() || target.kind() == SqlType.Kind.DECIMAL || target == SqlType.BOOLEAN))
            throw SqlException.typeMismatch("text literal cannot be assigned to " + target);
        ScalarPlan.Expression source = unwrapped instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.STRING && target.isFloat()
            ? ScalarPlan.constant(SqlCasts.literal(literal.text(), target, null)) : resolver.resolve(syntax, context);
        if (source.type().isInteger() && target.isInteger() && unwrapped instanceof SqlParser.Literal)
            source = ScalarPlan.constant(SqlCasts.cast(source.run(null), target));
        if (target.isComposite() && source.type().kind() == SqlType.Kind.RECORD) throw CompositeValues.cannotCast();
        if (target.kind() == SqlType.Kind.ARRAY && source.type().kind() == SqlType.Kind.ARRAY && !sameElement(source.type().element(), target.element()) && !(bpcharArray && source.type().element().isString())
                && !(target.element().isInteger() && source.type().element().isInteger() || target.element().isFloat() && source.type().element().isNumeric())
            || target.kind() == SqlType.Kind.RANGE && source.type().kind() == SqlType.Kind.RANGE && !source.type().equals(target)) throw SqlException.typeMismatch("array assignment requires the same element type");
        if ((source.type().kind() == SqlType.Kind.HOST || target.kind() == SqlType.Kind.HOST) && source.type() != SqlType.UNKNOWN && !HostCasts.base(source.type()).equals(HostCasts.base(target))) {
            // host-types.md §5.2: a host assignment needs a registered assignment (or implicit) cast, or a string source's I/O.
            boolean registered = HostCasts.find(HostCasts.registry(resolver), source.type(), target, HostRegistry.CastContext.ASSIGNMENT) != null;
            if (!registered && !(target.kind() == SqlType.Kind.HOST && source.type().isString())) throw SqlException.typeMismatch("cannot assign " + source.type() + " to " + target);
        } else if (source.type() != SqlType.UNKNOWN && !source.type().equals(target) && !registeredAssignment(resolver, source.type(), target) && !(source.type().isInteger() && target.isInteger())
                && !(source.type().isInteger() && target.kind() == SqlType.Kind.DECIMAL)
                && !(source.type().isNumeric() && target.isFloat())
                && !(source.type() == SqlType.JSONB && target == SqlType.JSON)
                && !(source.type().isString() && target.isString())
                && source.type().kind() != target.kind()) throw SqlException.typeMismatch("cannot assign " + source.type() + " to " + target);
        if (castNode) source = assignmentCastNode(resolver, source, target);
        final ScalarPlan.Expression assigned = source;
        return new ScalarPlan.Expression(target, meter -> {
            SqlValue value = assigned.run(meter);
            if (!value.isNull() && !bpcharArray && target.kind() == SqlType.Kind.ARRAY && value.type().kind() == SqlType.Kind.ARRAY && !value.type().equals(target)) {
                // An array typmod coerces every element as the scalar assignment would (array.md §13).
                if (target.element().kind() == SqlType.Kind.HOST || target.element().kind() == SqlType.Kind.TEXT && target.element().maxLength() >= 0)
                    return SqlCasts.assign(value, target, meter);
                return SqlCasts.cast(value, target, meter);
            }
            if (!value.isNull() && target.kind() == SqlType.Kind.TEXT && target.maxLength() >= 0) {
                String text = value.type().kind() == SqlType.Kind.BPCHAR ? Bpchar.strip(value.asText()) : value.asText();
                if (SqlText.length(text) > target.maxLength()) {
                    int cut = text.offsetByCodePoints(0, target.maxLength());
                    for (int i = cut; i < text.length(); i++) if (text.charAt(i) != ' ') throw new SqlException("22001", "value too long for " + target);
                    text = text.substring(0, cut);
                }
                return SqlValue.ofText(target, text);
            }
            return SqlCasts.assign(value, target, meter);
        }, assigned.constant());
    }
    /** An element type without its typmod. */
    static SqlType unmodified(SqlType type) {
        return switch (type.kind()) {
            case DECIMAL -> SqlType.DECIMAL; case TEXT -> type.name() == null ? SqlType.TEXT : type; case TIMESTAMP -> SqlType.TIMESTAMP; case TIMESTAMPTZ -> SqlType.TIMESTAMPTZ; case TIME -> SqlType.TIME; case INTERVAL -> SqlType.INTERVAL;
            case HOST -> type.hostBase();
            default -> type;
        };
    }
    /** Array assignment needs the same element type up to its typmod (array.md §13). */
    private static boolean sameElement(SqlType source, SqlType target) {
        if (source.equals(target)) return true;
        if (source.kind() == SqlType.Kind.HOST && target.kind() == SqlType.Kind.HOST) return source.hostType().equals(target.hostType());
        return unmodified(source).equals(unmodified(target));
    }
    static SqlParser.Expr defaultOf(Column column) {
        if (column.defaultValue != null) return column.defaultValue;
        return column.domainType() != null && column.domainType().domain() != null ? DOMAIN_DEFAULT : new SqlParser.Literal(Lexer.Kind.WORD, "null");
    }
    /** A column DEFAULT as a statement resolves it: folded (planner.md §3.7), never in what is stored. */
    static SqlParser.Expr defaultOf(Column column, QueryEnvironment environment) { return ConstantFolding.stored(defaultOf(column), environment); }
    private static ScalarPlan.Expression predicate(ScalarPlan.Resolver resolver, SqlParser.Expr syntax) {
        if (syntax == null) return null;
        ScalarPlan.Expression expression = resolver.predicate(syntax);
        if (expression.type() != SqlType.BOOLEAN) throw SqlException.typeMismatch("predicate requires boolean");
        return expression;
    }
    private static boolean matches(ScalarPlan.Expression predicate, CostMeter meter) { if (predicate == null) return true; SqlValue value = predicate.run(meter); return !value.isNull() && value.asBoolean(); }
    private static long bound(ScalarPlan.Expression expression, CostMeter meter, long fallback, String state) {
        if (expression == null) return fallback;
        if (!expression.type().isInteger()) throw SqlException.typeMismatch("row bound requires integer");
        SqlValue value = expression.run(meter); if (value.isNull()) return fallback;
        if (value.asInteger() < 0) throw new SqlException(state, "negative row bound"); return value.asInteger();
    }
    static byte[] key(Table table, List<SqlValue> values, long rowId) { return key(table, values, rowId, Environment.empty()); }
    static byte[] key(Table table, List<SqlValue> values, long rowId, Environment environment) {
        Encoding.Sink out = new Encoding.Sink();
        if (table.primaryKey.length == 0) out.signed(rowId, 8);
        else for (int ordinal : table.primaryKey) out.raw(IndexCollations.key(values.get(ordinal), table.columns().get(ordinal).collation(), environment));
        return out.bytes();
    }
    static void validate(Table table, PersistentTree tree, List<SqlValue> values, byte[] excluded, CheckEvaluator checks, CostMeter meter) throws IOException {
        for (int c = 0; c < values.size(); c++) if (table.columns.get(c).notNull && checks.isNull(values, c, meter)) throw new SqlException("23502", "NULL in column " + table.columns.get(c).name);
        checks.evaluate(values, meter);
        for (int[] columns : table.unique) {
            if (table.indexes().stream().anyMatch(index -> index.constraint() && Arrays.equals(columns, index.keys().stream().mapToInt(IndexKey::column).toArray()))) continue;
            boolean hasNull = false; for (int c : columns) hasNull |= values.get(c).isNull(); if (hasNull) continue;
            try (var cursor = tree.cursor()) {
                PersistentTree.Entry entry;
                while ((entry = cursor.next()) != null) {
                    if (excluded != null && Arrays.equals(entry.key(), excluded)) continue;
                    List<SqlValue> other = Encoding.row(entry, table.types());
                    boolean same = true;
                    for (int c : columns) same &= !other.get(c).isNull() && Arrays.equals(Encoding.key(values.get(c)), Encoding.key(other.get(c)));
                    if (same) throw new SqlException("23505", "duplicate unique value");
                }
            }
        }
    }
    private static Table readTable(Snapshot snapshot, SqlParser.Name syntax) {
        return table(DomainRouting.readDomain(snapshot, syntax), DomainRouting.local(syntax));
    }
    private static Table table(Snapshot snapshot, SqlParser.Name syntax) {
        String name = name(syntax); Table table = snapshot.tables.get(name);
        if (table == null && snapshot.views().containsKey(name)) throw new SqlException("55000", "view is not updatable");
        if (table == null) throw new SqlException("42P01", "table does not exist: " + name); return table;
    }
    static String name(SqlParser.Name syntax) {
        if (syntax.parts().size() > 2) throw new SqlException("42P01", "database is not attached");
        return syntax.parts().getLast();
    }
    static QueryPlan emptyPlan() {
        return new QueryPlan() { public List<String> names() { return List.of(); } public List<SqlType> types() { return List.of(); } public Row next(CostMeter meter) { return null; } };
    }
    private static QueryPlan pinned(QueryPlan plan, Database.Pin pin, QueryEnvironment environment) {
        return new QueryPlan() {
            public List<String> names() { return plan.names(); }
            public List<SqlType> types() { return plan.types(); }
            public List<SqlType> declaredTypes() { return plan.declaredTypes(); }
            public Row next(CostMeter meter) {
                pin.check();
                // Derived relations are replanned lazily, under this statement's catalog.
                var previous = HostTypes.CURRENT.get(); var outer = SqlAggregates.CURRENT.get();
                HostTypes.CURRENT.set(meter.environment()); SqlAggregates.CURRENT.set(meter);
                try { return plan.next(meter); }
                finally { HostTypes.CURRENT.set(previous); SqlAggregates.CURRENT.set(outer); }
            }
            public void close() { try { plan.close(); } finally { try { environment.close(); } finally { pin.close(); } } }
        };
    }
    static SqlException storageError(IOException error) {
        if (error instanceof org.jed.host.PageConnection.ConnectionLost) return new SqlException("08006", error.getMessage());
        if (error instanceof org.jed.host.PageConnection.RemoteFailure remote) return new SqlException(remote.sqlState(), error.getMessage());
        if (error instanceof org.jed.host.PageProtocol.Violation) return new SqlException("08P01", error.getMessage());
        return new SqlException(error instanceof org.jed.storage.CorruptStorageException ? "XX001" : error instanceof TreeCapacityException ? "0A000" : "58030", error.getMessage());
    }
    private static SqlException unsupported(String feature) { return new SqlException("0A000", feature + " is not implemented yet"); }
}
