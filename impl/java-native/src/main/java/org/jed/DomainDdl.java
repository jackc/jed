package org.jed;

import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.TreeMap;

/** CREATE DOMAIN, ALTER DOMAIN and DROP DOMAIN (domain.md §1, §5, §6). */
final class DomainDdl {
    private DomainDdl() {}

    /** The session's temporary domain during one ALTER/DROP: its tables are users too (domain.md §5, §6). */
    private static final ThreadLocal<Engine.Snapshot> TEMP = new ThreadLocal<>();
    static <T> T withTemp(Engine.Snapshot temp, java.util.function.Supplier<T> body) {
        Engine.Snapshot saved = TEMP.get(); TEMP.set(temp);
        try { return body.get(); } finally { TEMP.set(saved); }
    }

    static Engine.Snapshot create(SqlParser.CreateDomain command, Engine.Snapshot snapshot, QueryEnvironment environment) {
        String name = Engine.name(command.name());
        if (name.startsWith("jed_")) throw new SqlException("42939", "reserved type name");
        if (snapshot.types().containsKey(name) || EnumDdl.builtin(name)) throw new SqlException("42710", "type \"" + name + "\" already exists");
        if (Sequences.serialType(command.base()) != null) throw new SqlException("42704", "type \"" + command.base().name() + "\" does not exist");
        SqlType base = environment.resolver().declaredType(command.base());
        if (base.kind() == SqlType.Kind.UNKNOWN || base.kind() == SqlType.Kind.RECORD) throw new SqlException("42704", "type \"" + command.base().name() + "\" does not exist");
        String collation = command.collation();
        if (collation != null) {
            if (!CollationDerivation.collatable(base.erased())) throw SqlException.typeMismatch("collations are not supported by type " + base.erased());
            snapshot = snapshot.useCollation(environment.meter().environment().collation(collation));
        }
        DomainDefinition definition = new DomainDefinition(name, base, null, null, collation, List.of());
        SqlParser.StoredExpression defaultValue = command.defaultValue();
        if (defaultValue != null) validateDefault(defaultValue, base, environment);
        else if (base.domain() != null) defaultValue = DomainChecks.chain(base.domain(), environment).getFirst().defaultValue();
        String notNull = null; List<DomainDefinition.Check> checks = new ArrayList<>(); Set<String> taken = new HashSet<>();
        for (SqlParser.DomainConstraint constraint : command.constraints()) {
            if (constraint.kind().equals("not_null")) {
                notNull = constraint.name() != null ? constraint.name() : Sequences.objectName(name, null, "not_null");
                if (!taken.add(notNull)) throw duplicate(notNull, name);
                continue;
            }
            validateCheck(constraint.check(), definition, environment);
            String checkName = constraint.name() != null ? constraint.name() : freeName(name, taken);
            if (!taken.add(checkName)) throw duplicate(checkName, name);
            checks.add(new DomainDefinition.Check(checkName, false, constraint.check()));
        }
        return snapshot.putType(SqlType.domainDefinition(new DomainDefinition(name, base, notNull, defaultValue, collation, checks)));
    }

    private static SqlException duplicate(String constraint, String domain) { return new SqlException("42710", "constraint \"" + constraint + "\" for domain \"" + domain + "\" already exists"); }
    private static String freeName(String domain, Set<String> taken) {
        for (int suffix = 0; ; suffix++) { String candidate = Sequences.objectName(domain, null, "check" + (suffix == 0 ? "" : suffix)); if (!taken.contains(candidate)) return candidate; }
    }

    /** A domain default is validated as a column expression default, assignable to the base (domain.md §1). */
    private static void validateDefault(SqlParser.StoredExpression expression, SqlType base, QueryEnvironment environment) {
        DefaultExpression.validate(expression);
        ScalarPlan.Resolver resolver = environment.resolver();
        SqlType target = base.erased();
        SqlParser.Literal literal = DefaultExpression.literal(expression);
        ScalarPlan.Expression value;
        if (literal != null && literal.kind() == Lexer.Kind.STRING) value = resolver.resolve(new SqlParser.Cast(literal, typeName(target)), null);
        else value = Engine.assignment(resolver, expression, target);
        if (!HostDependencies.collect(expression, resolver, false).isEmpty()) throw new SqlException("0A000", "host functions are not supported in a domain default");
        if (value.constant()) value.run(environment.meter());
    }
    private static SqlParser.TypeName typeName(SqlType type) {
        return new SqlParser.TypeName(type.kind() == SqlType.Kind.ARRAY ? type.element().toString() : type.toString(), -1, -1, type.kind() == SqlType.Kind.ARRAY ? 1 : 0);
    }

    /** A domain check is validated as a table CHECK over the one-column {@code value} scope (domain.md §1). */
    private static void validateCheck(SqlParser.StoredExpression expression, DomainDefinition definition, QueryEnvironment environment) {
        DefaultExpression.validateCheck(expression);
        ScalarPlan.Resolver resolver = environment.child(null).resolver(List.of(DomainChecks.value(definition, environment)), new ScalarPlan.Frame());
        ScalarPlan.Expression resolved = resolver.resolve(expression, SqlType.BOOLEAN);
        if (resolved.type() != SqlType.BOOLEAN) throw SqlException.typeMismatch("argument of CHECK must be type boolean");
        if (!HostDependencies.collect(expression, resolver, false).isEmpty()) throw new SqlException("0A000", "host functions are not supported in a domain check");
    }

    static Engine.Snapshot alter(SqlParser.AlterDomain command, Engine.Snapshot snapshot, QueryEnvironment environment) {
        String name = Engine.name(command.name());
        SqlType type = snapshot.types().get(name);
        if (type == null) throw new SqlException("42704", "type \"" + name + "\" does not exist");
        if (type.kind() != SqlType.Kind.DOMAIN) throw new SqlException("42809", "\"" + name + "\" is not a domain");
        DomainDefinition d = type.definition();
        switch (command.action()) {
            case "unsupported" -> throw new SqlException("0A000", "ALTER DOMAIN form is not supported");
            case "set_default" -> { validateDefault(command.defaultValue(), d.base(), environment); return put(snapshot, with(d, d.notNullName(), command.defaultValue(), d.checks())); }
            case "drop_default" -> { return d.defaultValue() == null ? snapshot : put(snapshot, with(d, d.notNullName(), null, d.checks())); }
            case "drop_not_null" -> { return d.notNullName() == null ? snapshot : put(snapshot, with(d, null, d.defaultValue(), d.checks())); }
            case "set_not_null" -> { return addNotNull(snapshot, d, null, environment); }
            case "add" -> {
                SqlParser.DomainConstraint constraint = command.constraint();
                if (constraint.kind().equals("not_null")) {
                    if (constraint.notValid()) throw new SqlException("0A000", "NOT NULL constraints cannot be marked NOT VALID");
                    return addNotNull(snapshot, d, constraint.name(), environment);
                }
                Set<String> taken = names(d);
                if (constraint.name() != null && taken.contains(constraint.name())) throw duplicate(constraint.name(), name);
                validateCheck(constraint.check(), d, environment);
                String checkName = constraint.name() != null ? constraint.name() : freeName(name, taken);
                DomainDefinition.Check check = new DomainDefinition.Check(checkName, constraint.notValid(), constraint.check());
                if (!constraint.notValid()) { refuseContainers(snapshot, name); scanCheck(snapshot, d, check, environment); }
                List<DomainDefinition.Check> checks = new ArrayList<>(d.checks()); checks.add(check);
                return put(snapshot, with(d, d.notNullName(), d.defaultValue(), checks));
            }
            case "validate" -> {
                DomainDefinition.Check check = d.checks().stream().filter(c -> c.name().equals(command.target())).findFirst().orElse(null);
                if (check == null) {
                    if (command.target().equals(d.notNullName())) throw new SqlException("42809", "constraint \"" + command.target() + "\" of domain \"" + name + "\" is not a check constraint");
                    throw new SqlException("42704", "constraint \"" + command.target() + "\" of domain \"" + name + "\" does not exist");
                }
                if (!check.notValid()) return snapshot;
                refuseContainers(snapshot, name); scanCheck(snapshot, d, check, environment);
                List<DomainDefinition.Check> checks = new ArrayList<>();
                for (DomainDefinition.Check c : d.checks()) checks.add(c == check ? new DomainDefinition.Check(c.name(), false, c.expression()) : c);
                return put(snapshot, with(d, d.notNullName(), d.defaultValue(), checks));
            }
            case "drop_constraint" -> {
                if (command.target().equals(d.notNullName())) return put(snapshot, with(d, null, d.defaultValue(), d.checks()));
                List<DomainDefinition.Check> checks = d.checks().stream().filter(c -> !c.name().equals(command.target())).toList();
                if (checks.size() == d.checks().size()) {
                    if (command.ifExists()) return snapshot;
                    throw new SqlException("42704", "constraint \"" + command.target() + "\" of domain \"" + name + "\" does not exist");
                }
                return put(snapshot, with(d, d.notNullName(), d.defaultValue(), checks));
            }
            case "rename_constraint" -> {
                Set<String> taken = names(d);
                if (!taken.contains(command.target())) throw new SqlException("42704", "constraint \"" + command.target() + "\" of domain \"" + name + "\" does not exist");
                if (taken.contains(command.newName())) throw duplicate(command.newName(), name);
                if (command.target().equals(d.notNullName())) return put(snapshot, with(d, command.newName(), d.defaultValue(), d.checks()));
                List<DomainDefinition.Check> checks = new ArrayList<>();
                for (DomainDefinition.Check c : d.checks()) checks.add(c.name().equals(command.target()) ? new DomainDefinition.Check(command.newName(), c.notValid(), c.expression()) : c);
                return put(snapshot, with(d, d.notNullName(), d.defaultValue(), checks));
            }
            case "rename" -> { return rename(snapshot, name, command.newName()); }
            default -> throw new IllegalStateException(command.action());
        }
    }

    private static Set<String> names(DomainDefinition d) {
        Set<String> names = new HashSet<>(); if (d.notNullName() != null) names.add(d.notNullName());
        for (DomainDefinition.Check check : d.checks()) names.add(check.name());
        return names;
    }
    private static DomainDefinition with(DomainDefinition d, String notNull, SqlParser.StoredExpression defaultValue, List<DomainDefinition.Check> checks) {
        return new DomainDefinition(d.name(), d.base(), notNull, defaultValue, d.collation(), checks);
    }
    private static Engine.Snapshot put(Engine.Snapshot snapshot, DomainDefinition d) { return snapshot.putType(SqlType.domainDefinition(d)); }

    private static Engine.Snapshot addNotNull(Engine.Snapshot snapshot, DomainDefinition d, String requested, QueryEnvironment environment) {
        if (d.notNullName() != null) return snapshot;
        String name = requested != null ? requested : Sequences.objectName(d.name(), null, "not_null");
        if (names(d).contains(name)) throw duplicate(name, d.name());
        refuseContainers(snapshot, d.name());
        for (Use use : uses(snapshot, d.name(), environment)) forEachValue(use, value -> {
            if (value.isNull()) throw new SqlException("23502", "column \"" + use.column() + "\" of table \"" + use.table().name() + "\" contains null values");
        });
        return put(snapshot, with(d, name, d.defaultValue(), d.checks()));
    }

    private static void scanCheck(Engine.Snapshot snapshot, DomainDefinition d, DomainDefinition.Check check, QueryEnvironment environment) {
        List<Use> uses = uses(snapshot, d.name(), environment);
        if (uses.isEmpty()) return;
        ScalarPlan.Frame frame = new ScalarPlan.Frame();
        StoredDefinitions.require(check.expression(), "check constraint \"" + check.name() + "\" of domain \"" + d.name() + "\"");
        ScalarPlan.Expression expression = environment.child(null).resolver(List.of(DomainChecks.value(d, environment)), frame).resolve(check.expression(), SqlType.BOOLEAN);
        for (Use use : uses) forEachValue(use, value -> {
            frame.values = List.of(value);
            SqlValue result = expression.run(environment.meter());
            if (!result.isNull() && !result.asBoolean()) throw new SqlException("23514", "column \"" + use.column() + "\" of table \"" + use.table().name() + "\" contains values that violate the new constraint");
        });
    }

    /** A Direct use of a domain whose chain reaches {@code name}: a table column to scan. */
    private record Use(Engine.Table table, int ordinal, String column) {}
    private static List<Use> uses(Engine.Snapshot snapshot, String name, QueryEnvironment environment) {
        List<Use> uses = new ArrayList<>();
        for (Engine.Snapshot scope : scopes(snapshot)) for (Engine.Table table : scope.tables().values()) {
            for (int c = 0; c < table.columns().size(); c++) {
                SqlType declared = table.columns().get(c).declaredType();
                if (declared.domain() == null) continue;
                boolean reaches = false;
                for (DomainDefinition link : DomainChecks.chain(declared.domain(), environment)) reaches |= link.name().equals(name);
                if (reaches) uses.add(new Use(table, c, table.columns().get(c).name()));
            }
        }
        return uses;
    }
    /** The first stored expression, main or session-temporary, naming one of {@code names} as a type (composite.md §7). */
    private static String storedUser(Engine.Snapshot snapshot, Set<String> names, Set<String> skip) {
        String user = TypeDependencies.storedUser(snapshot, names, skip);
        for (Engine.Snapshot scope : scopes(snapshot)) if (user == null && scope != snapshot)
            for (Engine.Table table : scope.tables().values()) if (user == null) user = TypeDependencies.tableUser(table, names);
        return user;
    }
    private static List<Engine.Snapshot> scopes(Engine.Snapshot snapshot) {
        List<Engine.Snapshot> scopes = new ArrayList<>(); scopes.add(snapshot);
        Engine.Snapshot temp = TEMP.get();
        if (temp != null && temp != snapshot) scopes.add(temp);
        return scopes;
    }
    private static void forEachValue(Use use, java.util.function.Consumer<SqlValue> action) {
        List<SqlType> types = use.table().columns().stream().map(Engine.Column::type).toList();
        try (var cursor = use.table().rows().cursor()) {
            org.jed.storage.PersistentTree.Entry entry;
            while ((entry = cursor.next()) != null) action.accept(Encoding.row(entry, types).get(use.ordinal()));
        } catch (java.io.IOException failure) { throw new java.io.UncheckedIOException(failure); }
    }

    /** ADD/SET NOT NULL and VALIDATE refuse while a table column holds the domain inside an array or composite (domain.md §5). */
    private static void refuseContainers(Engine.Snapshot snapshot, String name) {
        for (Engine.Snapshot scope : scopes(snapshot)) for (Engine.Table table : scope.tables().values()) for (Engine.Column column : table.columns()) {
            if (contained(column.declaredType(), name, snapshot, false, 0))
                throw new SqlException("0A000", "cannot alter type \"" + name + "\" because column \"" + table.name() + "." + column.name() + "\" uses it");
        }
    }
    private static boolean contained(SqlType type, String name, Engine.Snapshot snapshot, boolean inside, int depth) {
        if (depth > 64) return false;
        if (type.domain() != null) {
            if (inside && reaches(type.domain(), name, snapshot)) return true;
            SqlType definition = snapshot.types().get(type.domain());
            return definition != null && definition.kind() == SqlType.Kind.DOMAIN && contained(definition.definition().base(), name, snapshot, inside, depth + 1);
        }
        if (type.kind() == SqlType.Kind.ARRAY) return contained(type.element(), name, snapshot, true, depth + 1);
        if (type.kind() == SqlType.Kind.COMPOSITE) {
            SqlType current = snapshot.types().get(type.name());
            List<SqlType.Field> fields = current != null ? current.fields() : type.fields();
            for (SqlType.Field field : fields) if (contained(field.declaredType(), name, snapshot, true, depth + 1)) return true;
        }
        return false;
    }
    private static boolean reaches(String domain, String name, Engine.Snapshot snapshot) {
        for (int i = 0; domain != null && i < 1024; i++) {
            if (domain.equals(name)) return true;
            SqlType type = snapshot.types().get(domain);
            if (type == null || type.kind() != SqlType.Kind.DOMAIN) return false;
            domain = type.definition().base().domain();
        }
        return false;
    }

    // ---- RENAME TO ------------------------------------------------------------------------------------

    private static Engine.Snapshot rename(Engine.Snapshot snapshot, String from, String to) {
        if (snapshot.types().containsKey(to) || EnumDdl.builtin(to)) throw new SqlException("42710", "type \"" + to + "\" already exists");
        if (to.startsWith("jed_")) throw new SqlException("42939", "reserved type name");
        for (Engine.View view : snapshot.views().values()) if (view.dependencies().stream().anyMatch(dep -> dep.kind() == 3 && dep.name().equals(from)))
            throw new SqlException("0A000", "cannot rename type \"" + from + "\" while view \"" + view.name() + "\" depends on it");
        String user = storedUser(snapshot, Set.of(from), Set.of());
        if (user != null) throw new SqlException("0A000", "cannot rename type \"" + from + "\" while " + user + " names it");
        Map<String, SqlType> types = new TreeMap<>();
        for (SqlType type : snapshot.types().values()) {
            SqlType renamed = type.renamingDomain(from, to);
            types.put(renamed.name(), renamed);
        }
        Map<String, Engine.Table> tables = new TreeMap<>();
        for (var entry : snapshot.tables().entrySet()) tables.put(entry.getKey(), renameColumns(entry.getValue(), from, to));
        Engine.Snapshot next = new Engine.Snapshot(tables, types, snapshot.views(), snapshot.sequences(), snapshot.version(), snapshot.collations(), Map.of(), snapshot.tempActions());
        next = next.putType(types.get(to));
        if (!snapshot.domains().isEmpty()) next = next.withDomains(snapshot.domains());
        return next;
    }
    static Engine.Table renameColumns(Engine.Table table, String from, String to) {
        List<Engine.Column> columns = new ArrayList<>(); boolean changed = false;
        for (Engine.Column column : table.columns()) {
            if (column.domainType() == null) { columns.add(column); continue; }
            SqlType renamed = column.domainType().renamingDomain(from, to);
            changed |= renamed != column.domainType();
            columns.add(new Engine.Column(column.name(), renamed, column.notNull(), column.defaultValue(), column.identity(), column.collation(), column.generated(), column.virtual(), renamed));
        }
        if (!changed) return table;
        return new Engine.Table(table.name(), columns, table.primaryKey(), table.unique(), table.rows(), table.nextRowId(), table.checks(), table.indexes(), table.foreignKeys(), table.exclusions(), table.statistics());
    }

    // ---- DROP DOMAIN / DROP TYPE of a domain ----------------------------------------------------------

    /** DROP DOMAIN, or DROP TYPE ({@code domainOnly} false): composite, enum and domain types alike. */
    static Engine.Snapshot drop(List<SqlParser.Name> syntax, boolean ifExists, boolean cascade, boolean domainOnly, Engine.Snapshot snapshot, Engine engine) {
        List<String> names = new ArrayList<>();
        for (SqlParser.Name name : syntax) {
            String n = Engine.name(name);
            if (HostTypes.current(n) != null) {
                // A host type belongs to the environment (host-types.md §4): DROP TYPE is 2BP01, DROP DOMAIN 42809.
                if (domainOnly) throw new SqlException("42809", "\"" + n + "\" is not a domain");
                throw new SqlException("2BP01", "cannot drop type " + n + " because the environment requires it");
            }
            SqlType type = snapshot.types().get(n);
            if (type == null) { if (ifExists) continue; throw new SqlException("42704", "type \"" + n + "\" does not exist"); }
            if (domainOnly && type.kind() != SqlType.Kind.DOMAIN) throw new SqlException("42809", "\"" + n + "\" is not a domain");
            if (!names.contains(n)) names.add(n);
        }
        Set<String> dropping = new HashSet<>(names);
        for (String name : names) {
            boolean used = false;
            for (Engine.Snapshot scope : scopes(snapshot)) for (Engine.Table table : scope.tables().values())
                for (Engine.Column column : table.columns()) used |= Engine.dependsOn(column.declaredType(), name);
            for (SqlType type : snapshot.types().values()) used |= !dropping.contains(type.name()) && Engine.dependsOn(type, name) && !type.name().equals(name);
            if (used) throw new SqlException(cascade ? "0A000" : "2BP01", "cannot drop type " + name + " because other objects depend on it");
            String user = storedUser(snapshot, Set.of(name), dropping);
            if (user != null) throw new SqlException(cascade ? "0A000" : "2BP01", "cannot drop type " + name + " because " + user + " depends on it");
            List<String> views = snapshot.views().values().stream().filter(view -> view.dependencies().stream().anyMatch(dep -> dep.kind() == 3 && dep.name().equals(name))).map(Engine.View::name).toList();
            if (!views.isEmpty()) {
                if (!cascade) throw new SqlException("2BP01", "cannot drop type " + name + " because views depend on it");
                snapshot = engine.dropViews(views, snapshot);
            }
        }
        for (String name : names) snapshot = snapshot.dropType(name);
        return snapshot;
    }
}
