package org.jed;

import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.TreeMap;

/** CREATE TYPE … AS ENUM, ALTER TYPE … ADD VALUE and the enum support functions (enum.md). */
final class EnumDdl {
    private EnumDdl() {}

    static Engine.Snapshot create(SqlParser.CreateEnum command, Engine.Snapshot snapshot) {
        String name = Engine.name(command.name());
        if (snapshot.types().containsKey(name) || builtin(name)) throw new SqlException("42710", "type \"" + name + "\" already exists");
        HashSet<String> seen = new HashSet<>();
        for (String label : command.labels()) {
            EnumLabels.checkLabel(label);
            if (!seen.add(label)) throw new SqlException("42710", "enum label \"" + label + "\" already exists");
        }
        return snapshot.putType(SqlType.enumType(name, EnumLabels.create(command.labels())));
    }
    static boolean builtin(String name) {
        if (HostTypes.current(name) != null) return true;
        for (ScalarCatalog.Fact fact : ScalarCatalog.FACTS) if (fact.aliases().contains(name)) return true;
        for (RangeCatalog.Fact fact : RangeCatalog.FACTS) if (fact.aliases().contains(name)) return true;
        return false;
    }

    static Engine.Snapshot alter(SqlParser.AlterType command, Engine.Snapshot snapshot) {
        String name = Engine.name(command.name());
        if (HostTypes.current(name) != null) throw new SqlException("42809", "\"" + name + "\" is not an enum");
        SqlType type = snapshot.types().get(name);
        if (type == null) throw new SqlException("42704", "type \"" + name + "\" does not exist");
        if (!command.action().equals("add_value")) throw new SqlException("0A000", "ALTER TYPE " + command.action() + " is not supported");
        if (type.kind() != SqlType.Kind.ENUM) throw new SqlException("42809", "\"" + name + "\" is not an enum");
        EnumLabels labels = type.labels();
        EnumLabels.checkLabel(command.label());
        if (labels.position(command.label()) >= 0) {
            if (command.ifNotExists()) return snapshot;
            throw new SqlException("42710", "enum label \"" + command.label() + "\" already exists");
        }
        int at = labels.size();
        if (command.neighbor() != null) {
            int neighbor = labels.position(command.neighbor());
            if (neighbor < 0) throw new SqlException("22023", "\"" + command.neighbor() + "\" is not an existing enum label");
            at = command.before() ? neighbor : neighbor + 1;
        }
        return refresh(snapshot, SqlType.enumType(name, labels.with(name, command.label(), at)));
    }

    /**
     * Puts a changed enum type and re-resolves every type, domain and table column that uses it
     * (enum.md §4): nothing stored changes, but each value codec learns the new label table.
     */
    static Engine.Snapshot refresh(Engine.Snapshot snapshot, SqlType replacement) {
        Map<String, SqlType> types = new TreeMap<>();
        for (var entry : snapshot.types().entrySet()) types.put(entry.getKey(), retype(entry.getValue(), replacement));
        types.put(replacement.name(), replacement);
        Map<String, Engine.Table> tables = new TreeMap<>();
        for (var entry : snapshot.tables().entrySet()) tables.put(entry.getKey(), retable(entry.getValue(), replacement));
        Engine.Snapshot next = new Engine.Snapshot(tables, types, snapshot.views(), snapshot.sequences(), snapshot.version(), snapshot.collations(), Map.of(), snapshot.tempActions(), snapshot.routines());
        return snapshot.domains().isEmpty() ? next : next.withDomains(snapshot.domains());
    }
    /** A temporary domain's tables re-resolved against a changed enum (the enum lives in main's catalog). */
    static Engine.Snapshot refreshTables(Engine.Snapshot snapshot, SqlType replacement) {
        boolean changed = false; Map<String, Engine.Table> tables = new TreeMap<>();
        for (var entry : snapshot.tables().entrySet()) { Engine.Table table = retable(entry.getValue(), replacement); changed |= table != entry.getValue(); tables.put(entry.getKey(), table); }
        if (!changed) return snapshot;
        return new Engine.Snapshot(tables, snapshot.types(), snapshot.views(), snapshot.sequences(), snapshot.version(), snapshot.collations(), Map.of(), snapshot.tempActions(), snapshot.routines());
    }
    private static Engine.Table retable(Engine.Table table, SqlType replacement) {
        List<Engine.Column> columns = new ArrayList<>(); boolean changed = false;
        for (Engine.Column column : table.columns()) {
            SqlType type = retype(column.declaredType(), replacement);
            changed |= type != column.declaredType();
            columns.add(type == column.type() ? column : new Engine.Column(column.name(), type, column.notNull(), column.defaultValue(), column.identity(), column.collation(), column.generated(), column.virtual()));
        }
        if (!changed) return table;
        List<SqlType> types = columns.stream().map(Engine.Column::type).toList();
        var rows = table.rows().withCodec(((TableLeafCodec) table.rows().codec()).retyped(types));
        List<Engine.Index> indexes = new ArrayList<>();
        for (Engine.Index index : table.indexes()) {
            List<Engine.IndexKey> keys = index.keys().stream().map(key -> key.type() == null ? key : new Engine.IndexKey(key.column(), key.expression(), retype(key.type(), replacement), key.descending(), key.nullsFirst(), key.collation())).toList();
            indexes.add(new Engine.Index(index.name(), keys, index.unique(), index.constraint(), index.predicate(), index.kind(), index.entries(), index.timezoneDependencies(), index.gist(), index.hostDependencies()));
        }
        return new Engine.Table(table.name(), columns, table.primaryKey(), table.unique(), rows, table.nextRowId(), table.checks(), indexes, table.foreignKeys(), table.exclusions(), table.statistics());
    }
    /** {@code type} with every use of the replaced enum (directly, as an element, through fields or a domain base) re-resolved. */
    static SqlType retype(SqlType type, SqlType replacement) { return type.replacingEnum(replacement); }

    // ---- enum_first, enum_last, enum_range (enum.md §6) ----------------------------------------------

    static ScalarPlan.Expression call(SqlParser.Call syntax, ScalarPlan.Resolver resolver) {
        String name = syntax.name();
        if (!name.equals("enum_first") && !name.equals("enum_last") && !name.equals("enum_range")) return null;
        int arity = syntax.args().size();
        if (arity != 1 && !(arity == 2 && name.equals("enum_range"))) throw new SqlException("42883", "function " + name + " does not exist");
        List<ScalarPlan.Expression> args = new ArrayList<>();
        for (SqlParser.Expr arg : syntax.args()) args.add(resolver.resolve(arg, null));
        SqlType type = null;
        for (ScalarPlan.Expression arg : args) {
            if (arg.type() == SqlType.UNKNOWN && arity == 2) continue;
            if (arg.type().kind() != SqlType.Kind.ENUM) throw new SqlException("42883", "function " + name + "(" + arg.type() + ") does not exist");
            if (type != null && !type.equals(arg.type())) throw new SqlException("42883", "function " + name + " does not exist");
            type = arg.type();
        }
        if (type == null) throw new SqlException("42883", "function " + name + "(unknown, unknown) does not exist");
        SqlType enumType = type, arrayType = SqlType.array(type);
        if (arity == 2) {
            for (int i = 0; i < 2; i++) if (args.get(i).type() == SqlType.UNKNOWN) args.set(i, resolver.resolve(syntax.args().get(i), enumType));
        }
        return new ScalarPlan.Expression(name.equals("enum_range") ? arrayType : enumType, meter -> {
            meter.operation();
            List<SqlValue> values = new ArrayList<>();
            for (ScalarPlan.Expression arg : args) values.add(arg.run(meter));
            EnumLabels labels = enumType.labels();
            if (!name.equals("enum_range")) {
                if (labels.size() == 0) throw new SqlException("55000", "enum " + enumType.name() + " contains no values");
                return SqlValue.ofEnum(enumType, labels.get(name.equals("enum_first") ? 0 : labels.size() - 1));
            }
            int from = 0, to = labels.size();
            if (arity == 2) {
                if (!values.get(0).isNull()) from = index(labels, values.get(0));
                if (!values.get(1).isNull()) to = index(labels, values.get(1)) + 1;
            }
            List<SqlValue> elements = new ArrayList<>();
            for (int i = from; i < to; i++) elements.add(SqlValue.ofEnum(enumType, labels.get(i)));
            return SqlValue.ofArray(arrayType, SqlArray.vector(elements));
        });
    }
    private static int index(EnumLabels labels, SqlValue value) {
        int i = labels.indexOfKey(value.asEnum().key());
        if (i < 0) throw new SqlException("XX001", "an enum value names no label of its type");
        return i;
    }
}
