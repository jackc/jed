package org.jed;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.TreeMap;
import org.jed.storage.Pager;
import org.jed.storage.PersistentTree;
import org.jed.storage.PlaintextRecovery;

/** Canonical table and named-type catalog entries. Unsupported facts fail explicitly. */
final class CatalogCodec {
    private CatalogCodec() {}

    static Engine.Snapshot read(Pager pager, PlaintextRecovery.Meta meta) throws IOException { return load(pager, meta).snapshot(); }

    record Loaded(Engine.Snapshot snapshot, PersistentTree tree, TreeMap<byte[], byte[]> entries) { }

    /** v56: walk the catalog tree in key order; each body regains the fields its key carries. */
    static Loaded load(Pager pager, PlaintextRecovery.Meta meta) throws IOException {
        Map<String, Engine.Table> tables = new TreeMap<>();
        Map<String, Engine.View> views = new TreeMap<>();
        Map<String, Engine.Sequence> sequences = new TreeMap<>();
        Map<String, Engine.CollationReference> collations = new TreeMap<>();
        Map<String, SqlType> rawTypes = new TreeMap<>(), types = null;
        StatisticsCodec.Decoder statistics = new StatisticsCodec.Decoder();
        CatalogTree.Loaded catalog = CatalogTree.open(pager, meta);
        Map<String, byte[]> states = new TreeMap<>();
        List<byte[]> stream = new ArrayList<>();
        List<Map.Entry<byte[],byte[]>> routines = new ArrayList<>();
        boolean database = false;
        List<Map.Entry<String, byte[]>> directoryEntries = new ArrayList<>();
        Map<String, SqlType> enums = new TreeMap<>(); Map<String, byte[]> domainBodies = new TreeMap<>();
        for (var stored : catalog.entries().entrySet()) {
            CatalogTree.Split key = CatalogTree.split(stored.getKey()); byte[] body = stored.getValue();
            Encoding.Sink entry = new Encoding.Sink(false);
            switch (key.group()) {
                case RoutineCatalog.FUNCTION, RoutineCatalog.OPERATOR, RoutineCatalog.AGGREGATE, RoutineCatalog.CAST -> { routines.add(stored); continue; }
                case CatalogTree.DATABASE -> { if (body.length != 0) throw corrupt("the catalog's database entry has a body"); database = true; continue; }
                case CatalogTree.STATE -> { states.put(text(key.name()), body); continue; }
                // v74: the type directory sorts last but resolves first; every type reference indexes it.
                case CatalogTree.DIRECTORY -> { directoryEntries.add(Map.entry(text(key.name()), body)); continue; }
                // v57/v58: enum and domain entries sort after the tables but resolve before them.
                case CatalogTree.ENUM -> { String name = text(key.name()); enums.put(name, readEnum(name, body)); continue; }
                case CatalogTree.DOMAIN -> { domainBodies.put(text(key.name()), body); continue; }
                case CatalogTree.TYPE -> { entry.u8(1); entry.sized(key.name()); }
                case CatalogTree.SEQUENCE -> { entry.u8(2); entry.sized(key.name()); }
                case CatalogTree.COLLATION -> {
                    if (body.length == 0) throw corrupt("empty collation entry");
                    entry.u8(3); entry.u8(body[0] & 255); entry.sized(key.name()); body = Arrays.copyOfRange(body, 1, body.length);
                }
                case CatalogTree.TABLE -> { entry.u8(0); entry.sized(key.name()); }
                case CatalogTree.STATISTICS -> {
                    byte[] suffix = key.suffix(); int kind = suffix[2] & 255;
                    if (kind == 0 && (suffix[3] != 0 || suffix[4] != 0)) throw corrupt("a statistics summary's item ordinal is not 0");
                    entry.u8(4); entry.u8(kind); entry.sized(key.name()); entry.raw(Arrays.copyOf(suffix, 2));
                    if (kind != 0) entry.raw(Arrays.copyOfRange(suffix, 3, 5));
                }
                default -> { entry.u8(5); entry.sized(key.name()); }
            }
            entry.raw(body); stream.add(entry.bytes());
        }
        if (!database) throw corrupt("the catalog tree has no database entry");
        TypeDirectory.Loaded directory = TypeDirectory.Loaded.load(directoryEntries);
        Map<String, DomainDefinition> rawDomains = new TreeMap<>();
        for (var entry : domainBodies.entrySet()) {
            if (enums.containsKey(entry.getKey())) throw corrupt("a domain shares an enum type's name");
            rawDomains.put(entry.getKey(), readDomain(entry.getKey(), entry.getValue(), directory));
        }
        {
            for (byte[] bytes : stream) {
                Encoding.Reader in = new Encoding.Reader(bytes);
                {
                    int kind = in.u8();
                    if (kind == 4) { statistics.read(in, tables); in.end(); continue; }
                    int collationFlags = kind == 3 ? in.u8() : 0;
                    if ((collationFlags & ~1) != 0) throw corrupt("invalid collation reference flags");
                    String name = name(in);
                    if (kind == 3) {
                        if (name.equals("C") || collationFlags != 0 && collations.values().stream().anyMatch(Engine.CollationReference::isDefault)) throw corrupt("invalid default collation reference");
                        collations.put(name, new Engine.CollationReference(name, text(in.sized()), text(in.sized()), text(in.sized()), collationFlags != 0)); in.end(); continue;
                    }
                    if (kind == 2) { sequences.put(name, readSequence(in, name)); in.end(); continue; }
                    int count = in.u16();
                    if (kind == 5) { views.put(name, readView(in, name, count)); in.end(); continue; }
                    if (kind == 1) {
                        if (enums.containsKey(name) || rawDomains.containsKey(name)) throw corrupt("an enum or domain shares a composite type's name");
                        rawTypes.put(name, readDefinition(in, name, count, directory)); in.end(); continue;
                    }
                    if (types == null) types = resolveDefinitions(rawTypes, enums, rawDomains);
                    List<Engine.Column> columns = new ArrayList<>();
                    HashSet<String> names = new HashSet<>();
                    for (int col = 0; col < count; col++) {
                        String colName = name(in);
                        if (!names.add(colName)) throw corrupt("duplicate catalog column");
                        int typeCode = in.u8(), flags = in.u8();
                        boolean generated = (flags & 128) != 0;
                        boolean virtual = (flags & 1) != 0;
                        if (virtual && !generated || (flags & 12) == 12 || (flags & 16) != 0 && (flags & 10) != 10
                            || (flags & 32) != 0 && (flags & 16) == 0
                            || generated && ((flags & 8) == 0 || (flags & 20) != 0)) throw corrupt("invalid column flags");
                        SqlType type = resolveDescriptor(type(in, typeCode, directory), types);
                        if ((type.kind() == SqlType.Kind.COMPOSITE || type.kind() == SqlType.Kind.ENUM) && type.domain() == null && (flags & ~138) != 0) throw corrupt("invalid composite or enum column flags");
                        if (typeCode == 22 && (flags & ~202) != 0) throw corrupt("invalid domain column flags");
                        if ((type.kind() == SqlType.Kind.ARRAY || type.kind() == SqlType.Kind.RANGE) && typeCode != 22
                            && ((flags & 52) != 0 || (flags & 8) != 0 && !generated)) throw corrupt("invalid array or range column flags");
                        if ((flags & 64) != 0 && !CollationDerivation.collatable(type)) throw corrupt("collation on non-text column");
                        SqlParser.StoredExpression generation = generated ? storedExpression(text(in.sized()), "generation expression of column \"" + colName + "\" of table \"" + name + "\"") : null;
                        if (generated) {
                            int generationFlags = in.u8();
                            if (generationFlags > 1 || virtual && generationFlags != 0) throw corrupt("invalid generation flags");
                            if (generationFlags != 0) generation = generation.withDependencies(readHostDependencies(in, directory));
                        }
                        SqlParser.Expr value = generated ? null : (flags & 8) != 0 ? storedExpression(text(in.sized()), "default of column \"" + colName + "\" of table \"" + name + "\"")
                            : (flags & 4) == 0 ? null : new SqlParser.StoredValue(Encoding.read(in, type));
                        String collation = (flags & 64) == 0 ? "C" : name(in);
                        if ((flags & 64) != 0 && (collation.equals("C") || !collations.containsKey(collation))) throw corrupt("invalid column collation reference");
                        columns.add(new Engine.Column(colName, type, (flags & 2) != 0, value, (flags & 16) == 0 ? 0 : (flags & 32) == 0 ? 1 : 2, collation, generation, virtual));
                    }
                    int[] primary = new int[in.u16()];
                    HashSet<Integer> ordinals = new HashSet<>();
                    for (int col = 0; col < primary.length; col++) {
                        int ordinal = in.u16();
                        if (ordinal >= count || !ordinals.add(ordinal) || !columns.get(ordinal).notNull()) throw corrupt("invalid primary key ordinal");
                        primary[col] = ordinal;
                    }
                    int checkCount = in.u16();
                    List<Engine.Check> checks = new ArrayList<>(); byte[] previousCheck = null;
                    for (int c = 0; c < checkCount; c++) {
                        String checkName = text(in.sized()); byte[] checkBytes = SqlText.encode(checkName);
                        if (previousCheck != null && Arrays.compareUnsigned(previousCheck, checkBytes) >= 0) throw corrupt("unordered check constraints");
                        previousCheck = checkBytes;
                        SqlParser.StoredExpression expression = storedExpression(text(in.sized()), "check constraint \"" + checkName + "\" of table \"" + name + "\"");
                        int flags = in.u8();
                        if ((flags & ~1) != 0) throw corrupt("invalid check flags");
                        checks.add(new Engine.Check(checkName, expression, flags == 0 ? List.of() : readHostDependencies(in, directory)));
                    }
                    byte[] stateBody = states.remove(name);
                    if (stateBody == null) throw corrupt("a table definition has no state entry");
                    Encoding.Reader state = new Encoding.Reader(stateBody);
                    long root = state.unsigned(4); byte[] rootTag = state.raw(pager.layout().tagBytes()); long rows = state.unsigned(8);
                    List<Engine.Index> indexes = readIndexes(in, name, columns, pager, meta, state, directory, types);
                    if (state.remaining() != 0) throw corrupt("a table state entry has the wrong length");
                    List<Engine.ForeignKey> foreignKeys = new ArrayList<>(); byte[] previousForeignKey = null;
                    for (int f = in.u16(); f > 0; f--) {
                        String fkName = name(in); byte[] encoded = SqlText.encode(fkName);
                        if (previousForeignKey != null && Arrays.compareUnsigned(previousForeignKey, encoded) >= 0) throw corrupt("unordered foreign keys");
                        previousForeignKey = encoded;
                        List<Integer> local = new ArrayList<>(), referenced = new ArrayList<>();
                        for (int c = in.u16(); c > 0; c--) { int ordinal = in.u16(); if (ordinal >= columns.size() || local.contains(ordinal)) throw corrupt("invalid local foreign key ordinal"); local.add(ordinal); }
                        String parent = name(in);
                        for (int c = in.u16(); c > 0; c--) { int ordinal = in.u16(); if (referenced.contains(ordinal)) throw corrupt("repeated referenced foreign key ordinal"); referenced.add(ordinal); }
                        int actions = in.u8();
                        if (local.isEmpty() || local.size() != referenced.size() || (actions & 128) != 0 || (actions & 7) > 4 || ((actions >>> 3) & 7) > 4) throw corrupt("invalid foreign key metadata");
                        foreignKeys.add(new Engine.ForeignKey(fkName, local, parent, referenced, actions & 7, (actions >>> 3) & 7, (actions & 64) != 0));
                    }
                    List<Engine.Exclusion> exclusions = new ArrayList<>(); byte[] previousExclusion = null;
                    for (int e = in.u16(); e > 0; e--) {
                        String exclusionName = name(in), indexName = name(in); byte[] encoded = SqlText.encode(exclusionName);
                        if (previousExclusion != null && Arrays.compareUnsigned(previousExclusion, encoded) >= 0) throw corrupt("unordered exclusions"); previousExclusion = encoded;
                        List<Integer> ordinalsForExclusion = new ArrayList<>(); List<String> operators = new ArrayList<>();
                        for (int c = in.u16(); c > 0; c--) { int ordinal = in.u16(), operator = in.u8();
                            if (ordinal >= columns.size() || operator > 2) throw corrupt("invalid exclusion element");
                            ordinalsForExclusion.add(ordinal);
                            if (operator == 2) {
                                String symbol = name(in);
                                SqlType type = columns.get(ordinal).type();
                                if (!GistTree.hostBounds(type) || !directory.signature(in).equals(HostCasts.base(type))) throw corrupt("invalid host exclusion type");
                                operators.add(symbol);
                            } else operators.add(operator == 0 ? "&&" : "=");
                        }
                        Engine.Index backing = indexes.stream().filter(index -> index.name().equals(indexName)).findFirst().orElse(null);
                        if (ordinalsForExclusion.isEmpty() || !exclusionName.equals(indexName) || backing == null || backing.unique() || backing.kind() == 1
                            || !backing.keys().stream().map(Engine.IndexKey::column).toList().equals(ordinalsForExclusion)
                            || backing.kind() == 0 && operators.stream().anyMatch(operator -> !operator.equals("="))) throw corrupt("invalid exclusion backing index");
                        exclusions.add(new Engine.Exclusion(exclusionName, indexName, ordinalsForExclusion, operators));
                    }
                    for (var index : indexes) {
                        if (index.kind() == 2 && index.predicate() == null && index.keys().stream().noneMatch(key -> key.expression() != null)
                                && !index.hostDependencies().isEmpty() && exclusions.stream().noneMatch(e -> e.index().equals(index.name())))
                            throw corrupt("unattached GiST host dependencies");
                    }
                    in.end();
                    if (root == 0) for (byte value : rootTag) if (value != 0) throw corrupt("nonzero empty table tag");
                    if (rows < 0 || (root == 0) != (rows == 0) || root != 0 && (root < pager.layout().firstBody() || root >= meta.pageCount())
                        || rows > meta.pageCount() * pager.layout().capacity()) throw corrupt("invalid table root or cardinality");
                    var tree = PersistentTree.open(pager, root, rows, meta.pageCount(), meta.remaps(),
                        new TableLeafCodec(columns.stream().map(Engine.Column::type).toList(), primary, pager, meta.pageCount()), rootTag);
                    long nextRow = 0;
                    if (primary.length == 0 && rows != 0) {
                        byte[] last = tree.lastKey();
                        if (last.length != 8) throw corrupt("invalid implicit rowid key");
                        nextRow = new Encoding.Reader(last).signed(8);
                        if (nextRow < 0) throw corrupt("negative implicit rowid");
                        if (nextRow != Long.MAX_VALUE) nextRow++;
                    }
                    List<int[]> unique = indexes.stream().filter(index -> index.constraint() && index.keys().stream().allMatch(key -> key.column() >= 0))
                        .map(index -> index.keys().stream().mapToInt(Engine.IndexKey::column).toArray()).toList();
                    tables.put(name, new Engine.Table(name, columns, primary, unique, tree, nextRow, checks, indexes, foreignKeys, exclusions));
                }
            }
        }
        if (!states.isEmpty()) throw corrupt("a table state entry has no table definition");
        directory.finish();
        statistics.finish(tables);
        Engine.Snapshot snapshot = new Engine.Snapshot(tables, types == null ? resolveDefinitions(rawTypes, enums, rawDomains) : types, views, sequences, meta.txid(), collations);
        List<RoutineCatalog.Definition> definitions = new ArrayList<>();
        var signatureTypes = new java.util.TreeMap<>(snapshot.types());
        for (var table : snapshot.tables().values()) signatureTypes.putIfAbsent(table.name(), SqlType.record(List.of()));
        for (var stored : routines) {
            var key = CatalogTree.split(stored.getKey());
            definitions.add(RoutineCatalog.read(key.group(), text(key.name()), stored.getValue(), signatureTypes));
        }
        snapshot = snapshot.withRoutines(definitions);
        for (Engine.Sequence sequence : sequences.values()) {
            if (tables.containsKey(sequence.name()) || views.containsKey(sequence.name())) throw corrupt("duplicate relation name");
            if (sequence.owner() != null) {
                Engine.Table table = tables.get(sequence.owner());
                if (table == null || sequence.ownerColumn() >= table.columns().size()) throw corrupt("invalid sequence owner");
            }
        }
        HashSet<String> relations = new HashSet<>(tables.keySet()); relations.addAll(views.keySet()); relations.addAll(sequences.keySet());
        for (Engine.Table table : tables.values()) for (Engine.Index index : table.indexes()) if (!relations.add(index.name())) throw corrupt("duplicate relation or index name");
        for (Engine.Table table : tables.values()) for (Engine.ForeignKey key : table.foreignKeys()) {
            Engine.Table parent = tables.get(key.parent());
            if (parent == null || key.referenced().stream().anyMatch(ordinal -> ordinal >= parent.columns().size())) throw corrupt("invalid foreign key parent");
            for (int i = 0; i < key.local().size(); i++) if (!ForeignKeys.comparable(table.columns().get(key.local().get(i)).type(), parent.columns().get(key.referenced().get(i)).type()))
                throw corrupt("incompatible foreign key column types");
        }
        validateViews(snapshot);
        return new Loaded(snapshot, catalog.tree(), catalog.entries());
    }

    private static List<Engine.Index> readIndexes(Encoding.Reader in, String table, List<Engine.Column> columns, Pager pager, PlaintextRecovery.Meta meta, Encoding.Reader state, TypeDirectory.Loaded directory, Map<String, SqlType> types) throws IOException {
        int count = in.u16(); List<Engine.Index> indexes = new ArrayList<>(count); byte[] previous = null;
        var bindings = columns.stream().map(column -> new ScalarPlan.Binding(List.of(table), column.name(), column.type(), false, false, CollationDerivation.collatable(column.type()) ? CollationDerivation.implicit(column.collation()) : CollationDerivation.NONE)).toList();
        for (int n = 0; n < count; n++) {
            String indexName = name(in); byte[] encodedName = SqlText.encode(indexName);
            if (previous != null && Arrays.compareUnsigned(previous, encodedName) >= 0) throw corrupt("unordered index catalog"); previous = encodedName;
            int keyCount = in.u16(); if (keyCount == 0) throw corrupt("empty index key list");
            List<Engine.IndexKey> keys = new ArrayList<>(keyCount);
            for (int k = 0; k < keyCount; k++) {
                int ordinal = in.u16(); SqlParser.StoredExpression expression = null; SqlType type;
                if (ordinal == 65535) { ordinal = -1; expression = storedExpression(text(in.sized()), "index \"" + indexName + "\" of table \"" + table + "\"");
                    type = null; }
                else { if (ordinal >= columns.size()) throw corrupt("invalid index column ordinal"); type = columns.get(ordinal).type(); }
                keys.add(new Engine.IndexKey(ordinal, expression, type, false, false, ordinal >= 0 ? columns.get(ordinal).collation() : IndexCollations.derive(expression, bindings)));
            }
            int flags = in.u8(), kind = in.u8();
            if ((flags & 128) != 0 || (flags & 64) != 0 && kind == 0 || (flags & 32) != 0 && (flags & 1) == 0 || kind > 2 || kind != 0 && (flags & 17) != 0) throw corrupt("invalid index flags or kind");
            if (kind == 2) {
                if (keyCount > 32) throw corrupt("too many GiST keys");
                // v90 stores the bound codec before the predicate, so reopening never needs to run SQL.
                for (int k = 0; k < keyCount; k++) {
                    var key = keys.get(k);
                    SqlType keyType = key.type();
                    if (key.expression() != null) {
                        int code = in.u8();
                        if (code != TypeDirectory.SCALAR && code != 17) throw corrupt("invalid GiST expression type descriptor");
                        keyType = type(in, code, directory);
                        if (code == TypeDirectory.SCALAR && TypeDirectory.typmod(keyType) != -1) throw corrupt("modified GiST expression type");
                        keys.set(k, new Engine.IndexKey(-1, key.expression(), keyType, false, false));
                    }
                    if (keyType.kind() == SqlType.Kind.HOST && keyType.hostType().unavailable != null) continue;
                    try { GistIndex.validateType(keyType); } catch (SqlException failure) { throw corrupt("invalid GiST key type"); }
                }
            }
            if (kind == 1) {
                if (keyCount > 32) throw corrupt("too many GIN keys");
                for (var key : keys) {
                    if (key.column() < 0) throw corrupt("GIN expression key");
                    if (key.type().isHost()) {
                        var layout = key.type().hostStorageClass();
                        if (!layout.bytesLane() && !layout.integer() && !layout.isBool()) throw corrupt("invalid host GIN key class");
                        continue;
                    }
                    if (key.type().kind() == SqlType.Kind.ARRAY && key.type().element().kind() == SqlType.Kind.HOST && key.type().element().hostType().unavailable != null) continue;
                    try { GinIndex.validateType(key.type()); } catch (SqlException failure) { throw corrupt("invalid GIN key type"); }
                }
            }
            if (state.remaining() < 4 + pager.layout().tagBytes()) throw corrupt("a table state entry has the wrong length");
            long root = state.unsigned(4); byte[] tag = state.raw(pager.layout().tagBytes());
            if (root == 0) for (byte value : tag) if (value != 0) throw corrupt("nonzero empty index tag");
            SqlParser.StoredExpression predicate = (flags & 2) == 0 ? null : storedExpression(text(in.sized()), "index \"" + indexName + "\" of table \"" + table + "\"");
            List<HostDependencies.Dependency> hostDependencies = (flags & 4) == 0 ? List.of() : readHostDependencies(in, directory);
            if ((flags & (kind == 2 ? 8 : 12)) != 0 && predicate == null && keys.stream().noneMatch(key -> key.expression() != null))
                throw corrupt("dependencies on index without stored expressions");
            // An expression key may name a user type (ROW(...)::t, a cast to an enum or domain): resolve it against the loaded types.
            QueryEnvironment typeScope = new QueryEnvironment(null, new SqlValue[0]); typeScope.namedTypes(types);
            ScalarPlan.Resolver schemaResolver = new ScalarPlan.Resolver(new SqlValue[0], bindings, new ScalarPlan.Frame(), typeScope, null).persisted();
            schemaResolver.schemaFunctions(hostDependencies.stream().map(dep -> dep.schemaFunction(schemaResolver))
                .filter(java.util.Objects::nonNull).toList());
            for (int k = 0; k < keys.size(); k++) {
                var key = keys.get(k);
                if (kind == 2 || key.expression() == null) continue;
                SqlType keyType = SqlType.UNKNOWN;
                // An expression over a host cast the opening environment lacks is unusable, not corrupt (host-types.md §9).
                if (StoredDefinitions.parsed(key.expression())) try { keyType = schemaResolver.resolve(key.expression(), null).type(); } catch (SqlException failure) { if (hostDependencies.isEmpty()) throw failure; }
                keys.set(k, new Engine.IndexKey(-1, key.expression(), keyType, false, false, key.collation()));
            }
            IndexDependencies.TimeZones zones = IndexDependencies.TimeZones.none();
            if ((flags & 8) != 0) {
                int dynamic = in.u8(), zoneCount = in.u16();
                if (dynamic > 1 || dynamic == 0 && zoneCount == 0) throw corrupt("invalid timezone dependency list");
                List<IndexDependencies.ZonePin> pins = new ArrayList<>(); byte[] lastName = null;
                for (int z = 0; z < zoneCount; z++) {
                    byte[] nameBytes = in.sized(); String zoneName = text(nameBytes), version = text(in.sized());
                    if (zoneName.isEmpty() || version.isEmpty() || lastName != null && Arrays.compareUnsigned(lastName, nameBytes) >= 0) throw corrupt("invalid timezone dependency");
                    pins.add(new IndexDependencies.ZonePin(zoneName, version, (int)in.unsigned(4))); lastName = nameBytes;
                }
                zones = new IndexDependencies.TimeZones(dynamic != 0, pins);
            }
            if ((flags & 16) != 0) {
                int any = 0;
                for (int k = 0; k < keyCount; k++) { int option = in.u8(); if ((option & ~3) != 0) throw corrupt("reserved index key option"); any |= option;
                    var old = keys.get(k); keys.set(k, new Engine.IndexKey(old.column(), old.expression(), old.type(), (option & 1) != 0, (option & 2) != 0, old.collation())); }
                if (any == 0) throw corrupt("noncanonical empty index options");
            }
            if (kind == 1 || kind == 2) {
                int expected = (int)keys.stream().filter(key -> kind == 1 ? key.type().isHost() : GistTree.hostBounds(key.type())).count();
                if (((flags & 64) != 0) != (expected > 0) || expected > 0 && in.u16() != expected) throw corrupt("invalid GiST operator class count");
                for (int k = 0; k < keys.size(); k++) {
                    var key = keys.get(k);
                    if (!(kind == 1 ? key.type().isHost() : GistTree.hostBounds(key.type()))) continue;
                    if (!directory.signature(in).equals(HostCasts.base(key.type()))) throw corrupt("invalid GiST operator class type");
                    var opclass = new GistIndex.Binding(name(in), name(in), in.unsigned(4));
                    keys.set(k, new Engine.IndexKey(key.column(), key.expression(), key.type(), false, false, key.collation(), opclass));
                }
            }
            if (kind == 2) {
                var loaded = GistTree.open(pager, new org.jed.storage.PagePointer(root, tag), meta.pageCount(), keys);
                indexes.add(new Engine.Index(indexName, keys, false, false, predicate, kind, loaded.entries(), zones, loaded.tree(), hostDependencies));
            } else {
                var tree = PersistentTree.openIndex(pager, root, meta.pageCount(), meta.remaps(), TableLeafCodec.index(), tag);
                indexes.add(new Engine.Index(indexName, keys, (flags & 1) != 0, (flags & 32) != 0, predicate, kind, tree, zones, null, hostDependencies));
            }
        }
        return List.copyOf(indexes);
    }
    static List<Engine.Index> orderedIndexes(Engine.Table table) {
        return table.indexes().stream().sorted((a,b) -> Arrays.compareUnsigned(SqlText.encode(a.name()),SqlText.encode(b.name()))).toList();
    }

    static List<Engine.CollationReference> orderedCollations(Engine.Snapshot snapshot) {
        return snapshot.collations().values().stream().sorted((a, b) -> Arrays.compareUnsigned(SqlText.encode(a.name()), SqlText.encode(b.name()))).toList();
    }
    static byte[] collation(Engine.CollationReference collation) {
        Encoding.Sink out = new Encoding.Sink(); out.u8(3); out.u8(collation.isDefault() ? 1 : 0);
        for (String value : new String[]{collation.name(), collation.unicodeVersion(), collation.cldrVersion(), collation.description()}) out.sized(SqlText.encode(value));
        return out.bytes();
    }

    static List<Engine.Sequence> orderedSequences(Engine.Snapshot snapshot) {
        return snapshot.sequences().values().stream().sorted((a, b) -> Arrays.compareUnsigned(SqlText.encode(a.name()), SqlText.encode(b.name()))).toList();
    }
    static byte[] sequence(Engine.Sequence sequence) {
        Encoding.Sink out = new Encoding.Sink(); out.u8(2); out.sized(SqlText.encode(sequence.name()));
        for (long value : new long[]{sequence.increment(), sequence.minimum(), sequence.maximum(), sequence.start(), sequence.cache(), sequence.last()}) out.unsigned(value, 8);
        out.u8((sequence.cycle() ? 1 : 0) | (sequence.called() ? 2 : 0) | (sequence.owner() == null ? 0 : 4));
        if (sequence.owner() != null) { out.sized(SqlText.encode(sequence.owner())); out.u16(sequence.ownerColumn()); }
        return out.bytes();
    }
    private static Engine.Sequence readSequence(Encoding.Reader in, String name) {
        long increment = in.unsigned(8), minimum = in.unsigned(8), maximum = in.unsigned(8), start = in.unsigned(8), cache = in.unsigned(8), last = in.unsigned(8);
        int flags = in.u8();
        if ((flags & ~7) != 0 || increment == 0 || minimum >= maximum || start < minimum || start > maximum || cache <= 0 || last < minimum || last > maximum) throw corrupt("invalid sequence definition");
        String owner = (flags & 4) == 0 ? null : name(in); int column = owner == null ? -1 : in.u16();
        return new Engine.Sequence(name, increment, minimum, maximum, start, cache, last, (flags & 1) != 0, (flags & 2) != 0, owner, column);
    }

    static List<byte[]> statistics(Engine.Snapshot snapshot) { return StatisticsCodec.encode(snapshot); }

    static List<Engine.View> orderedViews(Engine.Snapshot snapshot) {
        return snapshot.views().values().stream().sorted((a, b) -> Arrays.compareUnsigned(SqlText.encode(a.name()), SqlText.encode(b.name()))).toList();
    }
    static byte[] view(Engine.View view) {
        Encoding.Sink out = new Encoding.Sink(); out.u8(5); out.sized(SqlText.encode(view.name())); out.u16(view.columns().size());
        for (Engine.ViewColumn column : view.columns()) {
            out.sized(SqlText.encode(column.name())); out.u8(column.defaultText() == null ? 0 : 1);
            if (column.defaultText() != null) longText(out, column.defaultText());
        }
        longText(out, view.definition()); out.u16(view.dependencies().size());
        for (Engine.ViewDependency dependency : view.dependencies()) {
            out.u8(dependency.kind()); out.sized(SqlText.encode(dependency.name())); out.u16(dependency.columns().size());
            for (String column : dependency.columns()) out.sized(SqlText.encode(column));
        }
        out.u8(view.checkOption()); out.u8(view.flags()); return out.bytes();
    }
    private static void longText(Encoding.Sink out, String text) {
        byte[] bytes = SqlText.encode(text); out.unsigned(bytes.length, 4); out.raw(bytes);
    }
    private static String longText(Encoding.Reader in) {
        long size = in.unsigned(4); if (size > in.remaining()) throw corrupt("truncated view text"); return text(in.raw((int)size));
    }
    private static Engine.View readView(Encoding.Reader in, String name, int count) {
        if (count == 0) throw corrupt("zero-column view");
        List<Engine.ViewColumn> columns = new ArrayList<>(); HashSet<String> names = new HashSet<>();
        for (int c = 0; c < count; c++) {
            String column = name(in); if (column.isEmpty() || !names.add(column)) throw corrupt("invalid view column name");
            int flags = in.u8(); if ((flags & ~1) != 0) throw corrupt("invalid view column flags");
            columns.add(new Engine.ViewColumn(column, flags == 0 ? null : longText(in)));
        }
        String definition = longText(in); int dependencies = in.u16();
        List<Engine.ViewDependency> deps = new ArrayList<>(); byte[] previous = null; int previousKind = -1;
        for (int d = 0; d < dependencies; d++) {
            int kind = in.u8(); if (kind > 3) throw corrupt("invalid view dependency kind");
            String dep = name(in); byte[] bytes = SqlText.encode(dep);
            if (previous != null) {
                int order = Arrays.compareUnsigned(previous, bytes);
                if (order > 0 || order == 0 && previousKind >= kind) throw corrupt("invalid view dependency order");
            }
            previous = bytes; previousKind = kind;
            int width = in.u16(); if (kind != 0 && width != 0) throw corrupt("non-table dependency columns");
            List<String> fields = new ArrayList<>(); byte[] last = null;
            for (int c = 0; c < width; c++) {
                String field = name(in); byte[] encoded = SqlText.encode(field);
                if (last != null && Arrays.compareUnsigned(last, encoded) >= 0) throw corrupt("invalid view dependency column order");
                last = encoded; fields.add(field);
            }
            deps.add(new Engine.ViewDependency(kind, dep, fields));
        }
        int check = in.u8(), flags = in.u8();
        // v63: bit 2 materialized, bit 3 populated (only with bit 2); a materialized view has no view option, check option, or default.
        if (check > 2 || (flags & ~15) != 0 || (flags & 8) != 0 && (flags & 4) == 0) throw corrupt("invalid view options");
        if ((flags & 4) != 0 && (check != 0 || (flags & 3) != 0 || columns.stream().anyMatch(column -> column.defaultText() != null))) throw corrupt("invalid materialized view options");
        return new Engine.View(name, columns, definition, deps, check, flags);
    }
    /** A materialized view's pairing (format.md, materialized-views.md §5): its table half matches its columns and carries no constraint. */
    private static void validateMatview(Engine.View view, Engine.Table table) {
        if (table == null) throw corrupt("materialized view without a table");
        if (table.columns().size() != view.columns().size()) throw corrupt("materialized view columns differ from its table");
        for (int i = 0; i < table.columns().size(); i++) {
            Engine.Column column = table.columns().get(i);
            if (!column.name().equals(view.columns().get(i).name())) throw corrupt("materialized view columns differ from its table");
            if (column.notNull() || column.defaultValue() != null || column.identity() != 0 || column.generated() != null) throw corrupt("invalid materialized view column flags");
        }
        if (table.primaryKey().length != 0 || !table.checks().isEmpty() || !table.foreignKeys().isEmpty() || !table.exclusions().isEmpty()) throw corrupt("materialized view table with a constraint");
        if (!view.populated() && !table.rows().isEmpty()) throw corrupt("unpopulated materialized view holds rows");
    }
    private static void validateViews(Engine.Snapshot snapshot) {
        Map<String, Integer> pending = new TreeMap<>(); Map<String, List<String>> users = new TreeMap<>();
        for (Engine.View view : snapshot.views().values()) {
            if (view.materialized()) validateMatview(view, snapshot.tables().get(view.name()));
            else if (snapshot.tables().containsKey(view.name())) throw corrupt("duplicate relation name");
            int count = 0;
            for (Engine.ViewDependency dependency : view.dependencies()) {
                if (dependency.kind() == 0) {
                    Engine.Table table = snapshot.tables().get(dependency.name()); if (table == null) throw corrupt("dangling view table dependency");
                    if (Matviews.of(snapshot, dependency.name()) != null) throw corrupt("table dependency on a materialized view");
                    for (String column : dependency.columns()) if (table.columns().stream().noneMatch(c -> c.name().equals(column))) throw corrupt("dangling view column dependency");
                } else if (dependency.kind() == 1) {
                    if (!snapshot.views().containsKey(dependency.name())) throw corrupt("dangling view dependency");
                    count++; users.computeIfAbsent(dependency.name(), ignored -> new ArrayList<>()).add(view.name());
                } else if (dependency.kind() == 3) {
                    if (!snapshot.types().containsKey(dependency.name())) throw corrupt("dangling view type dependency");
                } else if (!snapshot.sequences().containsKey(dependency.name())) throw corrupt("dangling view sequence dependency");
            }
            pending.put(view.name(), count);
        }
        java.util.ArrayDeque<String> ready = new java.util.ArrayDeque<>();
        pending.forEach((name, count) -> { if (count == 0) ready.add(name); }); int visited = 0;
        while (!ready.isEmpty()) {
            String name = ready.remove(); visited++;
            for (String user : users.getOrDefault(name, List.of())) if (pending.compute(user, (ignored, count) -> count - 1) == 0) ready.add(user);
        }
        if (visited != pending.size()) throw corrupt("cyclic view dependencies");
    }

    static List<Engine.Table> ordered(Engine.Snapshot snapshot) {
        return snapshot.tables().values().stream().sorted((a, b) -> Arrays.compareUnsigned(SqlText.encode(a.name()), SqlText.encode(b.name()))).toList();
    }
    static List<SqlType> orderedTypes(Engine.Snapshot snapshot) {
        return snapshot.types().values().stream().filter(type -> type.kind() == SqlType.Kind.COMPOSITE).sorted((a, b) -> Arrays.compareUnsigned(SqlText.encode(a.name()), SqlText.encode(b.name()))).toList();
    }
    static List<SqlType> orderedTypes(Engine.Snapshot snapshot, SqlType.Kind kind) {
        return snapshot.types().values().stream().filter(type -> type.kind() == kind).sorted((a, b) -> Arrays.compareUnsigned(SqlText.encode(a.name()), SqlText.encode(b.name()))).toList();
    }
    /** v74: the type directory of a snapshot's catalog, every scalar type its definitions reference. */
    static TypeDirectory.Writer directory(Engine.Snapshot snapshot) {
        TypeDirectory.Writer directory = new TypeDirectory.Writer();
        for (SqlType type : snapshot.types().values()) {
            for (SqlType.Field field : type.fields()) directory.collect(field.declaredType());
            if (type.kind() == SqlType.Kind.DOMAIN) {
                directory.collect(type.definition().base());
                for (var check : type.definition().checks()) collect(directory, check.expression().dependencies());
            }
        }
        for (Engine.Table table : snapshot.tables().values()) {
            for (Engine.Column column : table.columns()) {
                directory.collect(column.declaredType());
                if (column.isGenerated()) collect(directory, column.generated().dependencies());
            }
            for (Engine.Check check : table.checks()) collect(directory, check.hostDependencies());
            for (Engine.Index index : table.indexes()) {
                collect(directory, index.hostDependencies());
                if (index.kind() == 2) for (var key : index.keys()) if (key.expression() != null) directory.collect(key.type());
            }
        }
        return directory.build();
    }
    private static void collect(TypeDirectory.Writer directory, List<HostDependencies.Dependency> dependencies) {
        for (var dependency : dependencies) {
            for (SqlType argument : dependency.arguments()) if (argument != SqlType.UNKNOWN) directory.collect(argument);
            if (dependency.result() != SqlType.UNKNOWN) directory.collect(dependency.result());
        }
    }
    /** One composite type's entry against a directory of exactly its fields' scalar types. */
    static byte[] definition(SqlType type) {
        TypeDirectory.Writer directory = new TypeDirectory.Writer();
        for (SqlType.Field field : type.fields()) directory.collect(field.type());
        return definition(type, directory.build());
    }
    /** v74: each field is its type reference, then its flags byte. */
    static byte[] definition(SqlType type, TypeDirectory.Writer directory) {
        if (type.kind() != SqlType.Kind.COMPOSITE || type.fields().isEmpty()) throw new IllegalArgumentException("invalid named type definition");
        Encoding.Sink out = new Encoding.Sink(); out.u8(1); out.sized(SqlText.encode(type.name())); out.u16(type.fields().size());
        for (SqlType.Field field : type.fields()) {
            out.sized(SqlText.encode(field.name())); directory.reference(out, field.declaredType());
            out.u8(field.notNull() ? 1 : 0);
        }
        return out.bytes();
    }
    private static SqlType readDefinition(Encoding.Reader in, String name, int count, TypeDirectory.Loaded directory) {
        if (count == 0) throw corrupt("empty composite definition");
        List<SqlType.Field> fields = new ArrayList<>(); HashSet<String> names = new HashSet<>();
        for (int i = 0; i < count; i++) {
            String fieldName = name(in); if (!names.add(fieldName)) throw corrupt("duplicate composite field");
            SqlType member = type(in, in.u8(), directory);
            int flags = in.u8(); if (flags > 1) throw corrupt("invalid composite field flags");
            fields.add(new SqlType.Field(fieldName, member, flags == 1));
        }
        return SqlType.composite(name, fields);
    }
    /** Resolves composite types and domains together, in dependency order; enums need nothing (v57/v58). */
    private static Map<String, SqlType> resolveDefinitions(Map<String, SqlType> raw, Map<String, SqlType> enums, Map<String, DomainDefinition> domains) {
        Map<String, SqlType> resolved = new TreeMap<>(enums);
        Map<String, Integer> pending = new TreeMap<>(); Map<String, List<String>> users = new TreeMap<>();
        var ready = new java.util.ArrayDeque<String>();
        Map<String, List<SqlType>> members = new TreeMap<>();
        for (var entry : raw.entrySet()) members.put(entry.getKey(), entry.getValue().fields().stream().map(SqlType.Field::type).toList());
        for (var entry : domains.entrySet()) members.put(entry.getKey(), List.of(entry.getValue().base()));
        for (var entry : members.entrySet()) {
            HashSet<String> dependencies = new HashSet<>();
            for (SqlType member : entry.getValue()) dependencies(member, raw, enums, domains, dependencies);
            for (String dependency : dependencies) users.computeIfAbsent(dependency, ignored -> new ArrayList<>()).add(entry.getKey());
            pending.put(entry.getKey(), dependencies.size()); if (dependencies.isEmpty()) ready.add(entry.getKey());
        }
        while (!ready.isEmpty()) {
            String name = ready.remove();
            if (raw.containsKey(name)) {
                List<SqlType.Field> fields = new ArrayList<>();
                for (SqlType.Field field : raw.get(name).fields()) fields.add(new SqlType.Field(field.name(), resolveDescriptor(field.type(), resolved), field.notNull()));
                resolved.put(name, SqlType.composite(name, fields));
            } else {
                DomainDefinition unresolved = domains.get(name);
                SqlType base = resolveDescriptor(unresolved.base(), resolved);
                if (unresolved.collation() != null && !CollationDerivation.collatable(base.erased())) throw corrupt("a collation on a domain whose base is not text");
                resolved.put(name, SqlType.domainDefinition(new DomainDefinition(name, base, unresolved.notNullName(), unresolved.defaultValue(), unresolved.collation(), unresolved.checks())));
            }
            for (String user : users.getOrDefault(name, List.of())) if (pending.compute(user, (ignored, count) -> count - 1) == 0) ready.add(user);
        }
        if (resolved.size() != raw.size() + enums.size() + domains.size()) throw corrupt("cyclic composite type or domain definitions");
        return resolved;
    }
    private static void dependencies(SqlType type, Map<String, SqlType> raw, Map<String, SqlType> enums, Map<String, DomainDefinition> domains, java.util.Set<String> out) {
        switch (type.kind()) {
            case ARRAY -> dependencies(type.element(), raw, enums, domains, out);
            case COMPOSITE -> { if (!raw.containsKey(type.name())) throw corrupt("dangling composite type reference"); out.add(type.name()); }
            case ENUM -> { if (!enums.containsKey(type.name())) throw corrupt("dangling enum type reference"); }
            case DOMAIN -> { if (!domains.containsKey(type.name())) throw corrupt("dangling domain reference"); out.add(type.name()); }
            default -> { }
        }
    }
    private static SqlType resolveDescriptor(SqlType type, Map<String, SqlType> definitions) {
        switch (type.kind()) {
            case ARRAY -> {
                SqlType element = resolveDescriptor(type.element(), definitions);
                if (element.kind() == SqlType.Kind.ARRAY) throw corrupt("an array of a domain over an array");
                return SqlType.array(element);
            }
            case COMPOSITE, ENUM, DOMAIN -> {
                SqlType resolved = definitions.get(type.name());
                if (resolved == null || resolved.kind() != type.kind()) throw corrupt("dangling type reference");
                return resolved.kind() == SqlType.Kind.DOMAIN ? resolved.definition().use() : resolved;
            }
            default -> { return type; }
        }
    }

    /** Group 8 (v57): label_count u32, then per label in sort-key order its text (u8 length) and sort key (u8 length). */
    static byte[] enumDefinition(SqlType type) {
        Encoding.Sink out = new Encoding.Sink(); out.unsigned(type.labels().size(), 4);
        for (EnumLabels.Label label : type.labels().labels) {
            byte[] text = SqlText.encode(label.text), key = label.key();
            out.u8(text.length); out.raw(text); out.u8(key.length); out.raw(key);
        }
        return out.bytes();
    }
    private static SqlType readEnum(String name, byte[] body) {
        Encoding.Reader in = new Encoding.Reader(body);
        long count = in.unsigned(4); if (count > in.remaining()) throw corrupt("an enum's label count exceeds its entry");
        List<EnumLabels.Label> labels = new ArrayList<>(); HashSet<String> texts = new HashSet<>(); byte[] previous = null;
        for (long i = 0; i < count; i++) {
            int length = in.u8(); if (length > EnumLabels.MAX_LABEL_BYTES) throw corrupt("an enum label over 63 bytes");
            String text = text(in.raw(length));
            if (!texts.add(text)) throw corrupt("a duplicate enum label");
            int keyLength = in.u8(); byte[] key = in.raw(keyLength);
            if (!EnumLabels.validKey(key) || previous != null && Arrays.compareUnsigned(previous, key) >= 0) throw corrupt("a malformed or unordered enum sort key");
            previous = key; labels.add(new EnumLabels.Label(text, key));
        }
        in.end();
        return SqlType.enumType(name, new EnumLabels(labels));
    }

    /** Group 9 (v58): the base type reference, flags, the NOT NULL name, default, collation, then the checks. */
    static byte[] domainDefinition(DomainDefinition domain, TypeDirectory.Writer directory) {
        Encoding.Sink out = new Encoding.Sink(); directory.reference(out, domain.base());
        out.u8((domain.notNullName() != null ? 1 : 0) | (domain.defaultValue() != null ? 2 : 0) | (domain.collation() != null ? 4 : 0));
        if (domain.notNullName() != null) out.sized(SqlText.encode(domain.notNullName()));
        if (domain.defaultValue() != null) out.sized(SqlText.encode(domain.defaultValue().text()));
        if (domain.collation() != null) out.sized(SqlText.encode(domain.collation()));
        out.u16(domain.checks().size());
        for (DomainDefinition.Check check : domain.checks()) {
            var deps = check.expression().dependencies();
            out.sized(SqlText.encode(check.name()));
            out.u8((check.notValid() ? 1 : 0) | (deps.isEmpty() ? 0 : 2));
            out.sized(SqlText.encode(check.expression().text()));
            if (!deps.isEmpty()) writeHostDependencies(out, deps, directory);
        }
        return out.bytes();
    }
    private static DomainDefinition readDomain(String name, byte[] body, TypeDirectory.Loaded directory) {
        Encoding.Reader in = new Encoding.Reader(body);
        int code = in.u8(); if (code != TypeDirectory.SCALAR && code != 14 && code != 15 && code != 17 && code != 21 && code != 22) throw corrupt("invalid domain base type code");
        SqlType base = type(in, code, directory);
        int flags = in.u8(); if ((flags & ~7) != 0) throw corrupt("invalid domain flags");
        String notNull = (flags & 1) != 0 ? name(in) : null;
        SqlParser.StoredExpression defaultValue = (flags & 2) != 0 ? storedExpression(text(in.sized()), "default of domain \"" + name + "\"") : null;
        String collation = (flags & 4) != 0 ? name(in) : null;
        List<DomainDefinition.Check> checks = new ArrayList<>(); byte[] previous = null;
        for (int c = in.u16(); c > 0; c--) {
            String checkName = name(in); byte[] encoded = SqlText.encode(checkName);
            if (previous != null && Arrays.compareUnsigned(previous, encoded) >= 0 || checkName.equals(notNull)) throw corrupt("unordered or duplicate domain checks");
            previous = encoded;
            int checkFlags = in.u8(); if ((checkFlags & ~3) != 0) throw corrupt("invalid domain check flags");
            var expression = storedExpression(text(in.sized()), "check constraint \"" + checkName + "\" of domain \"" + name + "\"");
            if ((checkFlags & 2) != 0) expression = expression.withDependencies(readHostDependencies(in, directory));
            checks.add(new DomainDefinition.Check(checkName, (checkFlags & 1) != 0, expression));
        }
        in.end();
        return new DomainDefinition(name, base, notNull, defaultValue, collation, checks);
    }

    /** v56 table definition body: the v55 entry without its kind, name and every root (now in the state entry). */
    static byte[] tableDefinition(Engine.Table table, TypeDirectory.Writer directory) {
        if (!table.unique().isEmpty() && table.indexes().stream().noneMatch(Engine.Index::constraint)) throw unsupported("unique constraint missing backing index");
        Encoding.Sink out = new Encoding.Sink(); out.u16(table.columns().size());
        for (Engine.Column column : table.columns()) {
            SqlType.Kind kind = column.type().kind();
            SqlType declared = column.declaredType();
            boolean container = kind == SqlType.Kind.COMPOSITE || kind == SqlType.Kind.ARRAY || kind == SqlType.Kind.RANGE || kind == SqlType.Kind.ENUM || declared.domain() != null;
            // A bare DEFAULT NULL on a composite, array or range column is the same as no default and records nothing.
            SqlParser.Expr defaultValue = container && bareNull(column.defaultValue()) ? null : column.defaultValue();
            if ((kind == SqlType.Kind.ARRAY || kind == SqlType.Kind.RANGE) && declared.domain() == null && defaultValue != null && !column.isGenerated()) throw unsupported("a DEFAULT on an array- or range-typed column");
            SqlParser.StoredExpression expression = column.isGenerated() ? column.generated() : defaultValue instanceof SqlParser.StoredExpression stored ? stored : null;
            SqlValue value = defaultValue == null || expression != null ? null : constant(defaultValue, column.type());
            if ((column.type().kind() == SqlType.Kind.COMPOSITE || kind == SqlType.Kind.ENUM || declared.domain() != null) && value != null) throw unsupported("composite, enum or domain default without retained expression text");
            out.sized(SqlText.encode(column.name())); out.u8(code(declared));
            out.u8((column.notNull() ? 2 : 0) | (expression != null ? 8 : value == null ? 0 : 4) | (column.identity() == 0 ? 0 : column.identity() == 1 ? 16 : 48) | (column.collation().equals("C") ? 0 : 64) | (column.isGenerated() ? 128 : 0) | (column.isVirtual() ? 1 : 0));
            // v74: the flags byte sits between the reference's code and the rest of it.
            if (declared.domain() != null) out.sized(SqlText.encode(declared.domain()));
            else switch (column.type().kind()) {
                case ARRAY, RANGE -> directory.reference(out, declared.element());
                case COMPOSITE, ENUM -> out.sized(SqlText.encode(column.type().name()));
                default -> directory.rest(out, column.type());
            }
            if (expression != null) out.sized(SqlText.encode(expression.text()));
            else if (value != null) Encoding.write(out, value);
            if (column.isGenerated()) {
                var deps = column.generated().dependencies();
                out.u8(deps.isEmpty() ? 0 : 1);
                if (!deps.isEmpty()) writeHostDependencies(out, deps, directory);
            }
            if (!column.collation().equals("C")) out.sized(SqlText.encode(column.collation()));
        }
        out.u16(table.primaryKey().length);
        for (int ordinal : table.primaryKey()) out.u16(ordinal);
        out.u16(table.checks().size());
        for (Engine.Check check : table.checks()) {
            out.sized(SqlText.encode(check.name())); out.sized(SqlText.encode(check.expression().text())); out.u8(check.hostDependencies().isEmpty() ? 0 : 1);
            if (!check.hostDependencies().isEmpty()) writeHostDependencies(out, check.hostDependencies(), directory);
        }
        out.u16(table.indexes().size());
        for (Engine.Index index : orderedIndexes(table)) {
            out.sized(SqlText.encode(index.name())); out.u16(index.keys().size());
            for (Engine.IndexKey key : index.keys()) { out.u16(key.column() < 0 ? 65535 : key.column()); if (key.column() < 0) out.sized(SqlText.encode(key.expression().text())); }
            boolean options = index.keys().stream().anyMatch(key -> key.descending() || key.nullsFirst());
            int opclasses = (int)index.keys().stream().filter(key -> key.opclass() != null).count();
            out.u8((index.unique() ? 1 : 0) | (index.predicate() == null ? 0 : 2) | (index.hostDependencies().isEmpty() ? 0 : 4) | (index.timezoneDependencies().present() ? 8 : 0) | (options ? 16 : 0) | (index.constraint() ? 32 : 0) | (opclasses > 0 ? 64 : 0)); out.u8(index.kind());
            if (index.kind() == 2) for (var key : index.keys()) if (key.expression() != null) {
                if (key.type().kind() == SqlType.Kind.RANGE) directory.reference(out, key.type());
                else directory.signature(out, key.type());
            }
            if (index.predicate() != null) out.sized(SqlText.encode(index.predicate().text()));
            if (!index.hostDependencies().isEmpty()) writeHostDependencies(out, index.hostDependencies(), directory);
            if (index.timezoneDependencies().present()) {
                out.u8(index.timezoneDependencies().dynamic() ? 1 : 0); out.u16(index.timezoneDependencies().pins().size());
                for (var pin : index.timezoneDependencies().pins()) { out.sized(SqlText.encode(pin.name())); out.sized(SqlText.encode(pin.version())); out.unsigned(Integer.toUnsignedLong(pin.crc()), 4); }
            }
            if (options) for (Engine.IndexKey key : index.keys()) out.u8((key.descending() ? 1 : 0) | (key.nullsFirst() ? 2 : 0));
            if (opclasses > 0) {
                out.u16(opclasses);
                for (var key : index.keys()) if (key.opclass() != null) {
                    directory.signature(out, key.type());
                    out.sized(SqlText.encode(key.opclass().name()));
                    out.sized(SqlText.encode(key.opclass().component()));
                    out.unsigned(key.opclass().version(), 4);
                }
            }
        }
        out.u16(table.foreignKeys().size());
        for (Engine.ForeignKey key : table.foreignKeys()) {
            out.sized(SqlText.encode(key.name())); out.u16(key.local().size()); for (int ordinal : key.local()) out.u16(ordinal);
            out.sized(SqlText.encode(key.parent())); out.u16(key.referenced().size()); for (int ordinal : key.referenced()) out.u16(ordinal);
            out.u8(key.onDelete() | key.onUpdate() << 3 | (key.matchFull() ? 64 : 0));
        }
        out.u16(table.exclusions().size());
        for (Engine.Exclusion exclusion : table.exclusions()) {
            out.sized(SqlText.encode(exclusion.name())); out.sized(SqlText.encode(exclusion.index())); out.u16(exclusion.columns().size());
            var backing = table.indexes().stream().filter(index -> index.name().equals(exclusion.index())).findFirst().orElseThrow();
            for (int i = 0; i < exclusion.columns().size(); i++) {
                out.u16(exclusion.columns().get(i));
                var key = backing.keys().get(i);
                var operator = exclusion.operators().get(i);
                if (key.opclass() == null) out.u8(operator.equals("&&") ? 0 : 1);
                else { out.u8(2); out.sized(SqlText.encode(operator)); directory.signature(out, key.type()); }
            }
        }
        return out.bytes();
    }

    private static boolean bareNull(SqlParser.Expr expression) {
        if (expression instanceof SqlParser.StoredValue stored) return stored.value().isNull() && stored.origin() == null;
        SqlParser.Expr syntax = DefaultExpression.unwrap(expression);
        return syntax instanceof SqlParser.Literal literal && literal.kind() == Lexer.Kind.WORD && literal.text().equalsIgnoreCase("null");
    }
    private static SqlValue constant(SqlParser.Expr expression, SqlType target) {
        if (expression instanceof SqlParser.StoredValue value) return SqlCasts.cast(value.value(), target);
        if (expression instanceof SqlParser.Cast cast) return SqlCasts.cast(constant(cast.value(), new ScalarPlan.Resolver(new SqlValue[0]).type(cast.target())), target);
        if (expression instanceof SqlParser.Unary unary && (unary.op().equals("-") || unary.op().equals("+"))
            && unary.value() instanceof SqlParser.Literal literal) {
            return literal(new SqlParser.Literal(literal.kind(), (unary.op().equals("-") ? "-" : "") + literal.text()), target);
        }
        if (expression instanceof SqlParser.Literal literal) return literal(literal, target);
        throw unsupported("expression defaults without retained canonical token text");
    }
    static SqlParser.StoredExpression storedExpression(String text, String detail) {
        try {
            var query = new SqlParser("SELECT " + text).parse();
            if (query.items().size() != 1 || query.items().getFirst().alias() != null || !query.from().isEmpty() || query.where() != null
                || !query.order().isEmpty() || query.limit() != null || query.offset() != null || query.distinct() || !query.group().isEmpty() || query.having() != null)
                throw corrupt("invalid persisted default expression");
            return new SqlParser.StoredExpression(text, query.items().getFirst().expression());
        } catch (SqlException failure) { return new SqlParser.StoredExpression(text, new SqlParser.UnparsedExpression(text, detail)); }
    }
    private static SqlValue literal(SqlParser.Literal literal, SqlType target) {
        if (literal.kind() == Lexer.Kind.WORD && literal.text().equals("null")) return SqlValue.nullValue(target);
        if (literal.kind() == Lexer.Kind.STRING) return SqlCasts.cast(SqlValue.ofText(literal.text()), target);
        if (literal.kind() == Lexer.Kind.WORD && (literal.text().equals("true") || literal.text().equals("false"))) {
            return SqlCasts.cast(SqlValue.ofBoolean(literal.text().equals("true")), target);
        }
        if (literal.kind() == Lexer.Kind.INTEGER || literal.kind() == Lexer.Kind.DECIMAL) return SqlCasts.cast(SqlValue.ofText(literal.text()), target);
        throw unsupported("catalog literal default");
    }
    /** Code 26 names a concrete scalar. Code 27 preserves a generic slot or SQL type spelling. */
    private static List<HostDependencies.Dependency> readHostDependencies(Encoding.Reader in, TypeDirectory.Loaded directory) {
        int count = in.u16(); if (count == 0) throw corrupt("empty host dependency list");
        List<HostDependencies.Dependency> dependencies = new ArrayList<>(); HostDependencies.Dependency previous = null;
        for (int i = 0; i < count; i++) {
            String name = name(in); int argc = in.u16(); List<SqlType> arguments = new ArrayList<>();
            List<String> spellings = new ArrayList<>();
            for (int a = 0; a <= argc; a++) {
                int code = in.u8();
                if (code == TypeDirectory.SCALAR) { arguments.add(directory.signatureBody(in)); spellings.add(""); }
                else if (code == 27) { arguments.add(SqlType.UNKNOWN); spellings.add(name(in)); }
                else throw corrupt("invalid dependency type code");
            }
            SqlType result = arguments.removeLast(); String component = name(in); long version = in.unsigned(4);
            int origin = in.u8();
            if (origin > 1 || origin == 1 && spellings.stream().anyMatch(String::isEmpty)) throw corrupt("invalid routine binding origin");
            int roleCount = in.u16();
            if (roleCount == 0) throw corrupt("empty binding roles");
            List<String> roles = new ArrayList<>();
            for (int r = 0; r < roleCount; r++) {
                String role = text(in.sized());
                if (!role.isEmpty() && !role.equals("::") && !Lexer.operatorSymbol(role)) throw corrupt("invalid binding role");
                if (!roles.isEmpty() && SqlText.compare(roles.getLast(), role) >= 0) throw corrupt("unordered binding roles");
                roles.add(role);
            }
            var dependency = new HostDependencies.Dependency(name, arguments, result, component, version, roles, origin, spellings);
            if (previous != null && HostDependencies.compare(previous, dependency) >= 0) throw corrupt("unordered host dependencies");
            dependencies.add(dependency); previous = dependency;
        }
        return List.copyOf(dependencies);
    }
    private static void writeHostDependencies(Encoding.Sink out, List<HostDependencies.Dependency> dependencies, TypeDirectory.Writer directory) {
        out.u16(dependencies.size());
        for (var dependency : dependencies) {
            out.sized(SqlText.encode(dependency.name())); out.u16(dependency.arguments().size());
            for (int i = 0; i < dependency.spellings().size(); i++) {
                String spelling = dependency.spellings().get(i);
                if (spelling.isEmpty()) directory.signature(out, i < dependency.arguments().size() ? dependency.arguments().get(i) : dependency.result());
                else { out.u8(27); out.sized(SqlText.encode(spelling)); }
            }
            out.sized(SqlText.encode(dependency.componentId())); out.unsigned(dependency.semanticVersion(), 4);
            out.u8(dependency.origin()); out.u16(dependency.roles().size());
            for (String role : dependency.roles()) out.sized(SqlText.encode(role));
        }
    }
    private static String name(Encoding.Reader in) {
        String name = text(in.sized());
        if (name.isEmpty()) throw corrupt("empty catalog identifier");
        return name;
    }
    private static String text(byte[] bytes) {
        try { return SqlText.decode(bytes); } catch (SqlException failure) { throw corrupt("invalid UTF-8 catalog text"); }
    }
    /**
     * v74 type reference after its code (format.md *Type reference*): 26 a scalar through the directory, 14 a
     * composite's name, 15 an array's element reference, 17 a range's element reference. The retired scalar codes
     * (1–13, 16, 18–20, 23–25) are XX001; enum (21) and domain (22) are valid but not modeled by this core.
     */
    private static SqlType type(Encoding.Reader in, int code, TypeDirectory.Loaded directory) {
        return switch (code) {
            case TypeDirectory.SCALAR -> directory.scalar(in);
            case 14 -> SqlType.composite(name(in), List.of());
            case 15 -> SqlType.array(elementType(in, directory));
            case 17 -> {
                if (in.u8() != TypeDirectory.SCALAR) throw corrupt("invalid range element descriptor");
                yield SqlType.range(directory.rangeElement(in));
            }
            case 21 -> SqlType.enumType(name(in), new EnumLabels(List.of()));
            case 22 -> SqlType.domainReference(name(in));
            default -> throw corrupt("unknown catalog type code");
        };
    }
    private static SqlType elementType(Encoding.Reader in, TypeDirectory.Loaded directory) {
        int code = in.u8();
        return switch (code) {
            case TypeDirectory.SCALAR -> directory.scalar(in);
            case 14 -> SqlType.composite(name(in), List.of());
            case 21 -> SqlType.enumType(name(in), new EnumLabels(List.of()));
            case 22 -> SqlType.domainReference(name(in));
            default -> throw corrupt("invalid array element type code");
        };
    }
    /** A column's type code: 26 for a scalar type, or its structural code. */
    static int code(SqlType type) {
        if (type.domain() != null) return 22;
        return switch (type.kind()) {
            case COMPOSITE -> 14; case ARRAY -> 15; case RANGE -> 17; case ENUM -> 21;
            case RECORD, UNKNOWN -> throw unsupported("catalog type " + type);
            default -> TypeDirectory.SCALAR;
        };
    }
    private static SqlException corrupt(String message) { return Encoding.corrupt(message); }
    private static SqlException unsupported(String message) { return new SqlException("0A000", message + " is not implemented by the experimental Java catalog"); }
}
