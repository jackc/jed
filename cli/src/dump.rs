//! `.dump`-style SQL export (spec/design/cli.md §3): `--dump` writes a SQL script that
//! recreates the database — every standalone sequence with its current value, user-defined
//! types in dependency order, then every function
//! definition (one naming a table's row type after that table), then the schema (CREATE TABLE with PRIMARY KEY / NOT NULL / DEFAULT / CHECK; a `serial` column as its
//! pseudo-type, which recreates its owned sequence), one INSERT per row, then CREATE INDEX statements (after the rows, so a replay
//! builds each index once), then every view (spec/design/views.md §11) and materialized view
//! (materialized-views.md §11) with its indexes, then a REFRESH of each populated materialized
//! view — wrapped in one
//! BEGIN/COMMIT so a file-backed replay commits durably once. Replaying the script into a fresh
//! database yields the same logical state: dump → replay → dump is byte-identical.

use std::collections::{BTreeMap, BTreeSet};
use std::io::{self, Write};

use jed::Value;
use jed::tooling::{
    CheckOption, Column, IdentityKind, SequenceDef, Table, UserTypes, declared_type_sql,
};

/// A schema-only replay of the dump's DDL into a scratch in-memory database with the source's
/// environment, kept in step as the dump is written. The replay names a `serial` column's owned
/// sequence by the engine's own rule against the relations that exist at that point
/// (sequences.md §12.2), so asking the shadow is how the dump learns that name without restating
/// the rule. Rows never matter to a name, so the shadow gets none. If a statement fails here it
/// would fail in the real replay too; the shadow is then dropped and the dump writes no renames.
struct Shadow(Option<jed::Session>);

impl Shadow {
    fn new(env: &jed::Environment) -> Shadow {
        let opts = jed::MemoryOptions {
            environment: env.clone(),
            ..jed::MemoryOptions::default()
        };
        Shadow(
            jed::Database::create_memory(opts)
                .ok()
                .map(|d| d.session(jed::SessionOptions::default()).unwrap()),
        )
    }

    fn run(&mut self, sql: &str) {
        // The dump writes each statement with its terminator; the engine takes one statement.
        if let Some(s) = &mut self.0
            && s.execute(sql.trim_end_matches(';'), &[]).is_err()
        {
            self.0 = None;
        }
    }

    /// The sequence the shadow's `table.column` owns, if the shadow is alive.
    fn owned_sequence(&mut self, table: &str, column: &str) -> Option<String> {
        let s = self.0.as_mut()?;
        let rows = s
            .query(
                "SELECT name FROM jed_sequences WHERE owned_by_table = $1 AND owned_by_column = $2",
                &[Value::Text(table.into()), Value::Text(column.into())],
            )
            .ok()?;
        for row in rows {
            if let Ok(row) = row
                && let Some(Value::Text(name)) = row.first()
            {
                return Some(name.to_string());
            }
        }
        None
    }
}

/// Write the whole database as SQL. Tables come out in the catalog's standing order
/// (sorted by lowercased name — api.md §6); rows in primary-key order via `ORDER BY`
/// (a no-PK table dumps in storage order, which replays into the same rowid order).
pub fn dump(db: &mut jed::Session, out: &mut dyn Write) -> io::Result<()> {
    writeln!(out, "BEGIN;")?;
    let mut shadow = Shadow::new(db.environment());
    // Standalone sequences come first, in name byte order, as pg_dump writes them: a column default
    // may name one. Each is created with its options spelled out, then set to its current value.
    // An owned sequence (a `serial` or identity column's) is recreated with its column below.
    let sequences = sequence_names(db)?;
    for name in &sequences {
        let Some(seq) = db.sequence(name) else {
            continue;
        };
        if seq.owned_by.is_some() {
            continue;
        }
        let create = format!(
            "CREATE SEQUENCE {} {};",
            q(&seq.name),
            sequence_options(seq, None)
        );
        writeln!(out, "{create}")?;
        shadow.run(&create);
        if let Some(setval) = setval_sql(seq) {
            writeln!(out, "{setval}")?;
        }
    }
    let types = type_definitions(db.user_types())?;
    for stmt in types.create {
        writeln!(out, "{stmt}")?;
        shadow.run(&stmt);
    }
    let names = db.table_names();
    let views = db.views_in_dependency_order();
    // Function, operator, aggregate and cast definitions (builtin-registration.md D12) follow the
    // types, ahead of every table whose default, CHECK, index or generated column may use one:
    // the functions, then the operators, the aggregates and the casts, each in catalog key order. A
    // definition naming a table's row type instead follows the CREATE TABLE of the last such table.
    let mut pending: Vec<(String, Vec<String>)> = Vec::new();
    for (def, tables) in db.function_definitions() {
        if !tables.is_empty() {
            pending.push((def, tables));
        } else {
            let stmt = format!("{def};");
            writeln!(out, "{stmt}")?;
            shadow.run(&stmt);
        }
    }
    for stmt in types.before_tables {
        writeln!(out, "{stmt}")?;
        shadow.run(&stmt);
    }
    for name in &names {
        // A materialized view's table half is dumped with the view (below), not as a table.
        if views.iter().any(|v| v.materialized && &v.name == name) {
            continue;
        }
        let serials = serial_columns(db, &sequences, name);
        let (create, order_by, stored_cols) = {
            let table = db.table(name).expect("listed table exists");
            (
                create_table_sql(table, &serials),
                pk_order_by(table),
                stored_column_list(table),
            )
        };
        writeln!(out, "{create}")?;
        shadow.run(&create);
        for stmt in serial_sql(db, &mut shadow, name, &serials) {
            writeln!(out, "{stmt}")?;
        }
        for (_, tables) in &mut pending {
            tables.retain(|t| t != name);
        }
        let (ready, later): (Vec<_>, Vec<_>) = pending
            .into_iter()
            .partition(|(_, tables)| tables.is_empty());
        pending = later;
        for (def, _) in ready {
            let stmt = format!("{def};");
            writeln!(out, "{stmt}")?;
            shadow.run(&stmt);
        }
        // A generated column takes no value on replay (a stored one is recomputed from the row, a
        // virtual one is never stored — spec/design/generated-columns.md §7), so such a table dumps
        // and inserts the other columns by name.
        let (select_list, insert_cols) = match &stored_cols {
            Some(cols) => (cols.clone(), format!(" ({cols})")),
            None => ("*".to_string(), String::new()),
        };
        let mut rows = db
            .query(
                &format!("SELECT {select_list} FROM {}{order_by}", q(name)),
                &[],
            )
            .expect("a full-table scan of a cataloged table cannot fail");
        for row in rows.values() {
            // A read that fails part-way must fail the dump, never shorten it.
            let row = row.map_err(io::Error::other)?;
            let values: Vec<String> = row.iter().map(Value::sql_literal).collect();
            writeln!(
                out,
                "INSERT INTO {}{insert_cols} VALUES ({});",
                q(name),
                values.join(", ")
            )?;
        }
        let identity: Vec<String> = {
            let table = db.table(name).expect("listed table exists");
            identity_sql(db, table)
        };
        for stmt in identity {
            writeln!(out, "{stmt}")?;
            shadow.run(&stmt);
        }
        let table = db.table(name).expect("listed table exists");
        for stmt in index_sql(table) {
            writeln!(out, "{stmt}")?;
            shadow.run(&stmt);
        }
    }
    // A definition naming a table the loop did not create (a materialized view's) comes last.
    for (def, _) in pending {
        let stmt = format!("{def};");
        writeln!(out, "{stmt}")?;
        shadow.run(&stmt);
    }
    for stmt in types.after_tables {
        writeln!(out, "{stmt}")?;
        shadow.run(&stmt);
    }
    // Views come after every table, its rows, and its indexes, in dependency order (a view after
    // every view it reads; ties in name byte order). The output column list is always written, so
    // the recreated view keeps its column names even when the body's own names differ. A check
    // option follows the body (views.md §15.6); the other options precede it as a WITH list, and
    // each column default follows as an ALTER VIEW (§16).
    // A materialized view (materialized-views.md §11) is created WITH NO DATA in the same order,
    // followed by its indexes; every populated one is then refreshed, in dependency order, after all
    // views exist — pg_dump's shape. Its rows are not dumped: a replay recomputes them from the
    // replayed tables, so a stale materialized view comes back current.
    for view in &views {
        let cols: Vec<String> = view.columns.iter().map(|c| q(c)).collect();
        if view.materialized {
            writeln!(
                out,
                "CREATE MATERIALIZED VIEW {} ({}) AS {} WITH NO DATA;",
                q(&view.name),
                cols.join(", "),
                view.definition
            )?;
            let table = db
                .table(&view.name)
                .expect("a materialized view has a table half");
            for stmt in index_sql(table) {
                writeln!(out, "{stmt}")?;
            }
            continue;
        }
        let check = match view.check_option {
            None => "",
            Some(CheckOption::Local) => " WITH LOCAL CHECK OPTION",
            Some(CheckOption::Cascaded) => " WITH CASCADED CHECK OPTION",
        };
        let mut options: Vec<&str> = Vec::new();
        if view.security_barrier {
            options.push("security_barrier");
        }
        if view.security_invoker {
            options.push("security_invoker");
        }
        let options = if options.is_empty() {
            String::new()
        } else {
            format!(" WITH ({})", options.join(", "))
        };
        writeln!(
            out,
            "CREATE VIEW {} ({}){options} AS {}{check};",
            q(&view.name),
            cols.join(", "),
            view.definition
        )?;
        for (col, default) in view.columns.iter().zip(&view.defaults) {
            if let Some(default) = default {
                writeln!(
                    out,
                    "ALTER VIEW {} ALTER COLUMN {} SET DEFAULT {};",
                    q(&view.name),
                    q(col),
                    default.expr_text
                )?;
            }
        }
    }
    for view in views.iter().filter(|v| v.materialized && v.populated) {
        writeln!(out, "REFRESH MATERIALIZED VIEW {};", q(&view.name))?;
    }
    writeln!(out, "COMMIT;")
}

#[derive(Default)]
struct TypeDefinitions {
    create: Vec<String>,
    before_tables: Vec<String>,
    after_tables: Vec<String>,
}

/// Order declarations by their field/base references. Domain expressions are separate ALTERs:
/// they can name a later type or function, and a derived domain must not accidentally inherit
/// a default set on its base after the derived domain was created (domain.md §1).
fn type_definitions(types: UserTypes<'_>) -> io::Result<TypeDefinitions> {
    let mut out = TypeDefinitions::default();
    // Each declaration waits for one edge per reference, including repeated fields of a type.
    let mut pending = BTreeMap::new();
    let mut users: BTreeMap<&str, Vec<&str>> = BTreeMap::new();
    for e in types.enums {
        let labels: Vec<String> = e
            .labels()
            .iter()
            .map(|l| format!("'{}'", l.label.replace('\'', "''")))
            .collect();
        let sql = format!(
            "CREATE TYPE {} AS ENUM ({});",
            q(&e.name),
            labels.join(", ")
        );
        pending.insert(e.name.as_str(), (sql, 0usize));
    }
    for c in types.composites {
        let mut fields = Vec::new();
        let mut count = 0;
        for f in &c.fields {
            let (ty, dep) = declared_type_sql(
                &f.ty,
                f.domain.as_ref(),
                f.decimal.as_ref(),
                f.varchar_len,
                f.temporal,
            );
            if let Some(dep) = dep {
                users.entry(dep).or_default().push(&c.name);
                count += 1;
            }
            let nn = if f.not_null { " NOT NULL" } else { "" };
            fields.push(format!("{} {ty}{nn}", q(&f.name)));
        }
        let sql = format!("CREATE TYPE {} AS ({});", q(&c.name), fields.join(", "));
        pending.insert(c.name.as_str(), (sql, count));
    }
    for d in types.domains {
        let (base, dep) = declared_type_sql(
            &d.ty,
            d.base_domain.as_ref(),
            d.decimal.as_ref(),
            d.varchar_len,
            d.temporal,
        );
        if let Some(dep) = dep {
            users.entry(dep).or_default().push(&d.name);
        }
        let name = q(&d.name);
        let mut sql = format!("CREATE DOMAIN {name} AS {base}");
        if let Some(collation) = &d.collation {
            sql.push_str(&collate_sql(collation));
        }
        if let Some(nn) = &d.not_null {
            sql.push_str(&format!(" CONSTRAINT {} NOT NULL", q(nn)));
        }
        sql.push(';');
        pending.insert(d.name.as_str(), (sql, usize::from(dep.is_some())));
        if let Some(default) = &d.default {
            out.before_tables.push(format!(
                "ALTER DOMAIN {name} SET DEFAULT {};",
                default.expr_text
            ));
        }
        for check in &d.checks {
            let stmt = format!(
                "ALTER DOMAIN {name} ADD CONSTRAINT {} CHECK ({})",
                q(&check.name),
                check.expr_text
            );
            if check.not_valid {
                // Old rows need not satisfy this check. Enforce it only once they are restored.
                out.after_tables.push(format!("{stmt} NOT VALID;"));
            } else {
                out.before_tables.push(format!("{stmt};"));
            }
        }
    }
    let mut ready: BTreeSet<&str> = pending
        .iter()
        .filter_map(|(&name, (_, count))| (*count == 0).then_some(name))
        .collect();
    while let Some(name) = ready.pop_first() {
        let (sql, _) = pending.remove(name).expect("ready type is pending");
        out.create.push(sql);
        for user in users.remove(name).unwrap_or_default() {
            let (_, count) = pending.get_mut(user).expect("dependent type is pending");
            *count -= 1;
            if *count == 0 {
                ready.insert(user);
            }
        }
    }
    if !pending.is_empty() {
        return Err(io::Error::other("unresolved type dependencies in catalog"));
    }
    Ok(out)
}

/// COLLATE requires a quoted identifier even for a lowercase name (collation.md §1).
fn collate_sql(name: &str) -> String {
    format!(" COLLATE \"{}\"", name.replace('"', "\"\""))
}

/// Quote user-defined names in column types, leaving the array suffix outside the quotes.
fn column_type_sql(col: &Column) -> String {
    declared_type_sql(
        &col.ty,
        col.domain.as_ref(),
        col.decimal.as_ref(),
        col.varchar_len,
        col.temporal,
    )
    .0
}

/// The CREATE INDEX statements for a table's secondary indexes, in catalog order. A column key dumps
/// its column name; an EXPRESSION key its canonical text, wrapped in parentheses so the emitted
/// CREATE INDEX re-parses (a bare operator expression is a syntax error — indexes.md §1). Each key's
/// non-default sort order follows it as PostgreSQL's pg_get_indexdef prints it (indexes.md §11):
/// ` DESC`, plus ` NULLS LAST` on a DESC key or ` NULLS FIRST` on an ASC key when the placement is
/// not the direction's default. A PARTIAL index appends its WHERE predicate (canonical text,
/// indexes.md §9) so a replay rebuilds the same partial index.
fn index_sql(table: &Table) -> Vec<String> {
    table
        .indexes
        .iter()
        .map(|idx| {
            let unique = if idx.unique { "UNIQUE " } else { "" };
            let cols: Vec<String> = idx
                .keys
                .iter()
                .enumerate()
                .map(|(i, k)| {
                    let key = match k {
                        jed::tooling::IndexKey::Column(c) => q(&table.columns[*c].name),
                        jed::tooling::IndexKey::Expr(e) => format!("({})", e.expr_text),
                    };
                    let order = idx.key_order(i);
                    match (order.desc, order.nulls_first) {
                        (false, false) => key,
                        (false, true) => format!("{key} NULLS FIRST"),
                        (true, true) => format!("{key} DESC"),
                        (true, false) => format!("{key} DESC NULLS LAST"),
                    }
                })
                .collect();
            let where_clause = match &idx.predicate {
                Some(p) => format!(" WHERE {}", p.expr_text),
                None => String::new(),
            };
            format!(
                "CREATE {unique}INDEX {} ON {} ({}){where_clause};",
                q(&idx.name),
                q(&table.name),
                cols.join(", ")
            )
        })
        .collect()
}

/// The CREATE TABLE statement for a catalog entry: columns with their canonical type text
/// (introspection.md §5, typmods included: `decimal(p,s)`, `varchar(n)`), NOT
/// NULL (skipped on PK members — implied), DEFAULT; then a table-level PRIMARY KEY in key
/// order and each CHECK with its persisted name and text.
fn create_table_sql(table: &Table, serials: &[(usize, String)]) -> String {
    let mut parts: Vec<String> = Vec::new();
    for (i, col) in table.columns.iter().enumerate() {
        // A column that owns a sequence through `serial` is written as its pseudo-type, which
        // recreates the owned sequence, NOT NULL, and the `nextval` default (sequences.md §12.2);
        // `serial_sql` then restores the sequence's name and state and any later change to the
        // column. The pseudo-type follows the column type; another type is `serial`, retyped after.
        if serials.iter().any(|(c, _)| *c == i) {
            let pseudo = match col.type_text().as_str() {
                "i16" => "smallserial",
                "i64" => "bigserial",
                _ => "serial",
            };
            parts.push(format!("  {} {pseudo}", q(&col.name)));
            continue;
        }
        let mut line = format!("  {} {}", q(&col.name), column_type_sql(col));
        // An explicit "C" overrides a domain's collation and is stored as None.
        if col.domain.is_some() && col.ty.is_collatable() {
            line.push_str(&collate_sql(col.collation.as_deref().unwrap_or("C")));
        }
        if col.not_null && !col.primary_key {
            line.push_str(" NOT NULL");
        }
        // A generated column writes its persisted generation text (it re-parses on replay;
        // spec/design/generated-columns.md §7) and its kind. It has no default.
        if let Some(g) = &col.generated {
            let kind = if col.generated_virtual {
                "VIRTUAL"
            } else {
                "STORED"
            };
            line.push_str(&format!(" GENERATED ALWAYS AS ({}) {kind}", g.expr_text));
        }
        // The canonical DEFAULT text jed_columns.column_default shows (introspection.md §5): an
        // expression default's persisted expr-text (it re-parses to the same expression on replay),
        // or a constant's SQL literal. `DEFAULT NULL` is omitted — it is the same as no default. An
        // identity column's synthesized `nextval` default is not written: `identity_sql` adds the
        // identity back after the rows.
        if col.identity.is_none()
            && let Some(default) = col.default_text()
        {
            line.push_str(" DEFAULT ");
            line.push_str(&default);
        }
        parts.push(line);
    }
    if !table.pk.is_empty() {
        let cols: Vec<String> = table
            .pk
            .iter()
            .map(|&i| q(&table.columns[i].name))
            .collect();
        parts.push(format!("  PRIMARY KEY ({})", cols.join(", ")));
    }
    for check in &table.checks {
        parts.push(format!(
            "  CONSTRAINT {} CHECK ({})",
            q(&check.name),
            check.expr_text
        ));
    }
    format!(
        "CREATE TABLE {} (\n{}\n);",
        q(&table.name),
        parts.join(",\n")
    )
}

/// The comma-separated names of `table`'s non-generated columns when it has a generated column,
/// else `None` (the dump then selects and inserts `*`).
fn stored_column_list(table: &Table) -> Option<String> {
    if table.columns.iter().all(|c| c.generated.is_none()) {
        return None;
    }
    let cols: Vec<String> = table
        .columns
        .iter()
        .filter(|c| c.generated.is_none())
        .map(|c| q(&c.name))
        .collect();
    Some(cols.join(", "))
}

/// Every sequence name of the main database, in name byte order (the `jed_sequences` listing).
fn sequence_names(db: &mut jed::Session) -> io::Result<Vec<String>> {
    let rows = db
        .query("SELECT name FROM jed_sequences", &[])
        .map_err(io::Error::other)?;
    let mut names = Vec::new();
    for row in rows {
        let row = row.map_err(io::Error::other)?;
        if let Some(Value::Text(name)) = row.first() {
            names.push(name.to_string());
        }
    }
    names.sort();
    Ok(names)
}

/// A sequence's options spelled out in full, in pg_dump's order, so a replay rebuilds the same
/// definition whatever the defaults: `INCREMENT BY … MINVALUE … MAXVALUE … START WITH …`, then
/// `RESTART WITH r` when given (an `ALTER SEQUENCE`), `CACHE …` and `[NO] CYCLE`.
fn sequence_options(seq: &SequenceDef, restart: Option<i64>) -> String {
    let restart = match restart {
        Some(r) => format!(" RESTART WITH {r}"),
        None => String::new(),
    };
    format!(
        "INCREMENT BY {} MINVALUE {} MAXVALUE {} START WITH {}{restart} CACHE {} {}",
        seq.increment,
        seq.min_value,
        seq.max_value,
        seq.start,
        seq.cache,
        if seq.cycle { "CYCLE" } else { "NO CYCLE" },
    )
}

/// The `setval` that restores a sequence's counter, or `None` when the counter is untouched (it
/// still holds `start` and `nextval` has not been called).
fn setval_sql(seq: &SequenceDef) -> Option<String> {
    (seq.is_called || seq.last_value != seq.start).then(|| {
        format!(
            "SELECT setval('{}', {}, {});",
            q(&seq.name).replace('\'', "''"),
            seq.last_value,
            seq.is_called
        )
    })
}

/// The columns of table `name` that own a sequence through `serial` (an owned sequence whose
/// column is not an identity column), by ordinal with the sequence's name, in column order.
fn serial_columns(db: &jed::Session, seqs: &[String], name: &str) -> Vec<(usize, String)> {
    let table = db.table(name).expect("listed table exists");
    let mut out: Vec<(usize, String)> = seqs
        .iter()
        .filter_map(|s| db.sequence(s))
        .filter_map(|seq| {
            let owner = seq.owned_by.as_ref()?;
            let col = table.columns.get(owner.column as usize)?;
            (owner.table == table.name && col.identity.is_none())
                .then(|| (owner.column as usize, seq.name.clone()))
        })
        .collect();
    out.sort();
    out
}

/// The statements that follow the `CREATE TABLE` of a table with `serial` columns (cli.md §3), for
/// each in column order: the replay's owned sequence is renamed to the dumped one's name when they
/// differ (the shadow says what the replay named it); its options are spelled out with `RESTART`
/// when they differ from what `serial` created, and its counter restored; then a column changed
/// since `CREATE TABLE` is changed back — its type, a dropped `NOT NULL`, a replaced or dropped
/// default. Renames go through a scratch name when one would take a name another sequence of the
/// same table still holds.
fn serial_sql(
    db: &jed::Session,
    shadow: &mut Shadow,
    table_name: &str,
    serials: &[(usize, String)],
) -> Vec<String> {
    let mut out = Vec::new();
    if serials.is_empty() {
        return out;
    }
    let table = db.table(table_name).expect("listed table exists");
    let tq = q(&table.name);
    // The replay's name for each serial column's sequence.
    let replayed: Vec<Option<String>> = serials
        .iter()
        .map(|(c, _)| shadow.owned_sequence(&table.name, &table.columns[*c].name))
        .collect();
    let renames: Vec<(String, String)> = serials
        .iter()
        .zip(&replayed)
        .filter_map(|((_, want), got)| {
            let got = got.as_ref()?;
            (got != want).then(|| (got.clone(), want.clone()))
        })
        .collect();
    let clash = renames
        .iter()
        .any(|(_, want)| renames.iter().any(|(got, _)| got == want));
    let mut rename = |from: &str, to: &str, out: &mut Vec<String>| {
        let stmt = format!("ALTER SEQUENCE {} RENAME TO {};", q(from), q(to));
        shadow.run(&stmt);
        out.push(stmt);
    };
    if clash {
        for (i, (got, _)) in renames.iter().enumerate() {
            rename(got, &format!("{got}_dump_{i}"), &mut out);
        }
        for (i, (got, want)) in renames.iter().enumerate() {
            rename(&format!("{got}_dump_{i}"), want, &mut out);
        }
    } else {
        for (got, want) in &renames {
            rename(got, want, &mut out);
        }
    }
    for (c, seq_name) in serials {
        let col = &table.columns[*c];
        let Some(seq) = db.sequence(seq_name) else {
            continue;
        };
        let created = shadow
            .0
            .as_ref()
            .and_then(|s| s.sequence(seq_name))
            .map(|s| {
                (
                    s.increment,
                    s.min_value,
                    s.max_value,
                    s.start,
                    s.cache,
                    s.cycle,
                )
            });
        let wanted = (
            seq.increment,
            seq.min_value,
            seq.max_value,
            seq.start,
            seq.cache,
            seq.cycle,
        );
        if created != Some(wanted) {
            let alter = format!(
                "ALTER SEQUENCE {} {};",
                q(seq_name),
                sequence_options(seq, Some(seq.last_value))
            );
            shadow.run(&alter);
            out.push(alter);
            if seq.is_called {
                out.push(format!(
                    "SELECT setval('{}', {}, true);",
                    q(seq_name).replace('\'', "''"),
                    seq.last_value
                ));
            }
        } else if let Some(setval) = setval_sql(seq) {
            out.push(setval);
        }
        let cq = q(&col.name);
        // Each column change runs in the shadow at once: a retype rewrites the default there as it
        // will in the replay, so the default comparison below sees the replay's text.
        let mut changes = Vec::new();
        if !matches!(col.type_text().as_str(), "i16" | "i32" | "i64") {
            changes.push(format!(
                "ALTER TABLE {tq} ALTER COLUMN {cq} TYPE {};",
                column_type_sql(col)
            ));
        }
        if !col.not_null {
            changes.push(format!("ALTER TABLE {tq} ALTER COLUMN {cq} DROP NOT NULL;"));
        }
        for stmt in changes {
            shadow.run(&stmt);
            out.push(stmt);
        }
        let replayed_default = shadow
            .0
            .as_ref()
            .and_then(|s| s.table(&table.name))
            .and_then(|t| t.columns.get(*c))
            .and_then(|c| c.default_text());
        let default = col.default_text();
        if shadow.0.is_some() && replayed_default != default {
            let stmt = match &default {
                Some(d) => format!("ALTER TABLE {tq} ALTER COLUMN {cq} SET DEFAULT {d};"),
                None => format!("ALTER TABLE {tq} ALTER COLUMN {cq} DROP DEFAULT;"),
            };
            shadow.run(&stmt);
            out.push(stmt);
        }
    }
    out
}

/// The statements that make each identity column of `table` an identity column again once its rows
/// are in (cli.md §3): `ALTER TABLE … ADD GENERATED … AS IDENTITY` naming the existing sequence and
/// spelling out every option, then — unless the counter is untouched — a `setval` that restores it.
/// Adding the identity after the INSERTs lets a GENERATED ALWAYS column take its dumped values.
fn identity_sql(db: &jed::Session, table: &Table) -> Vec<String> {
    let mut out = Vec::new();
    for col in &table.columns {
        let Some(kind) = col.identity else {
            continue;
        };
        let Some(seq) = col
            .default_expr
            .as_ref()
            .and_then(|d| nextval_sequence_name(&d.expr_text))
            .and_then(|n| db.sequence(&n))
        else {
            continue;
        };
        let when = match kind {
            IdentityKind::Always => "ALWAYS",
            IdentityKind::ByDefault => "BY DEFAULT",
        };
        out.push(format!(
            "ALTER TABLE {} ALTER COLUMN {} ADD GENERATED {when} AS IDENTITY (SEQUENCE NAME {} \
             START WITH {} INCREMENT BY {} MINVALUE {} MAXVALUE {} CACHE {} {});",
            q(&table.name),
            q(&col.name),
            q(&seq.name),
            seq.start,
            seq.increment,
            seq.min_value,
            seq.max_value,
            seq.cache,
            if seq.cycle { "CYCLE" } else { "NO CYCLE" },
        ));
        if seq.is_called || seq.last_value != seq.start {
            out.push(format!(
                "SELECT setval('{}', {}, {});",
                q(&seq.name).replace('\'', "''"),
                seq.last_value,
                seq.is_called
            ));
        }
    }
    out
}

/// The sequence an identity column's synthesized default names: the name text inside its
/// `nextval ( '…' )` literal (`''` undoubled), parsed by grammar.md §3's name rule.
fn nextval_sequence_name(default_text: &str) -> Option<String> {
    let start = default_text.find("nextval ( '")? + "nextval ( '".len();
    let mut text = String::new();
    let mut chars = default_text[start..].chars().peekable();
    while let Some(c) = chars.next() {
        if c == '\'' {
            if chars.peek() == Some(&'\'') {
                chars.next();
            } else {
                return jed::tooling::parse_name_text(&text).ok();
            }
        }
        text.push(c);
    }
    None
}

/// `ORDER BY` over the primary-key columns in key order, or empty for a no-PK table.
fn pk_order_by(table: &Table) -> String {
    if table.pk.is_empty() {
        return String::new();
    }
    let cols: Vec<String> = table
        .pk
        .iter()
        .map(|&i| q(&table.columns[i].name))
        .collect();
    format!(" ORDER BY {}", cols.join(", "))
}

/// A name as SQL identifier text (grammar.md §3's quoting rule), so a mixed-case or otherwise
/// non-plain name round-trips through the dump.
fn q(name: &str) -> String {
    jed::tooling::quote_identifier(name)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn dump_to_string(db: &mut jed::Session) -> String {
        let mut buf = Vec::new();
        dump(db, &mut buf).unwrap();
        String::from_utf8(buf).unwrap()
    }

    fn rich_db() -> jed::Session {
        let mut db = jed::Database::create_memory(jed::MemoryOptions::default())
            .expect("in-memory create is infallible")
            .session(jed::SessionOptions::default())
            .unwrap();
        for sql in [
            "CREATE TABLE users (
                id i32,
                age i32 UNIQUE,
                name text NOT NULL,
                score numeric(5,2) DEFAULT 0.50,
                ok boolean DEFAULT true,
                n i32 DEFAULT 1 + 1,
                blob bytea,
                PRIMARY KEY (id),
                CONSTRAINT score_pos CHECK (score >= 0)
             )",
            "CREATE INDEX users_age_idx ON users (age)",
            "CREATE INDEX users_ok_idx ON users (age) WHERE ok",
            "CREATE INDEX users_ord_idx ON users (age DESC, name NULLS FIRST, id DESC NULLS LAST)",
            "INSERT INTO users (id, age, name, blob) VALUES (2, 30, 'it''s bob', '\\x6869')",
            "INSERT INTO users (id, age, name, score) VALUES (1, 40, 'alice', 9.50)",
            "CREATE TABLE nopk (v i64)",
            "INSERT INTO nopk VALUES (10), (20)",
            "CREATE TABLE typed (
                id i32 PRIMARY KEY,
                code varchar(10),
                tags text[],
                amounts decimal[],
                span i32range
             )",
            "INSERT INTO typed VALUES (1, 'abc', ARRAY['x', 'yz'], ARRAY[1.50, 2.00], '[1,5)')",
            // `a_top` reads `z_base`, so dependency order puts it after `z_base` even though it
            // sorts first by name; `Mixed` leads by name byte order.
            "CREATE VIEW z_base AS SELECT id, name FROM users WHERE age > 18 WITH LOCAL CHECK OPTION",
            "CREATE VIEW a_top (n) AS SELECT name FROM z_base",
            "CREATE VIEW \"Mixed\" WITH (security_barrier) AS SELECT * FROM nopk",
            "ALTER VIEW z_base ALTER COLUMN name SET DEFAULT 'anon', ALTER id SET DEFAULT 1 + 1",
        ] {
            db.execute(sql, &[]).unwrap();
        }
        db
    }

    #[test]
    fn dump_emits_schema_rows_and_indexes_in_order() {
        let mut db = rich_db();
        assert_eq!(
            dump_to_string(&mut db),
            "BEGIN;\n\
             CREATE TABLE nopk (\n  v i64\n);\n\
             INSERT INTO nopk VALUES (10);\n\
             INSERT INTO nopk VALUES (20);\n\
             CREATE TABLE typed (\n\
             \x20 id i32,\n\
             \x20 code varchar(10),\n\
             \x20 tags text[],\n\
             \x20 amounts decimal[],\n\
             \x20 span i32range,\n\
             \x20 PRIMARY KEY (id)\n\
             );\n\
             INSERT INTO typed VALUES (1, 'abc', '{x,yz}', '{1.50,2.00}', '[1,5)');\n\
             CREATE TABLE users (\n\
             \x20 id i32,\n\
             \x20 age i32,\n\
             \x20 name text NOT NULL,\n\
             \x20 score decimal(5,2) DEFAULT 0.50,\n\
             \x20 ok boolean DEFAULT true,\n\
             \x20 n i32 DEFAULT 1 + 1,\n\
             \x20 blob bytea,\n\
             \x20 PRIMARY KEY (id),\n\
             \x20 CONSTRAINT score_pos CHECK (score >= 0)\n\
             );\n\
             INSERT INTO users VALUES (1, 40, 'alice', 9.50, true, 2, NULL);\n\
             INSERT INTO users VALUES (2, 30, 'it''s bob', 0.50, true, 2, '\\x6869');\n\
             CREATE INDEX users_age_idx ON users (age);\n\
             CREATE UNIQUE INDEX users_age_key ON users (age);\n\
             CREATE INDEX users_ok_idx ON users (age) WHERE ok;\n\
             CREATE INDEX users_ord_idx ON users (age DESC, name NULLS FIRST, id DESC NULLS LAST);\n\
             CREATE VIEW \"Mixed\" (v) WITH (security_barrier) AS select \"nopk\" . \"v\" from nopk;\n\
             CREATE VIEW z_base (id, name) AS select id , name from users where age > 18 WITH LOCAL CHECK OPTION;\n\
             ALTER VIEW z_base ALTER COLUMN id SET DEFAULT 1 + 1;\n\
             ALTER VIEW z_base ALTER COLUMN name SET DEFAULT 'anon';\n\
             CREATE VIEW a_top (n) AS select name from z_base;\n\
             COMMIT;\n"
        );
    }

    #[test]
    fn dump_replays_to_an_identical_dump() {
        let mut db = rich_db();
        let first = dump_to_string(&mut db);
        let mut replayed = jed::Database::create_memory(jed::MemoryOptions::default())
            .expect("in-memory create is infallible")
            .session(jed::SessionOptions::default())
            .unwrap();
        for stmt in crate::splitter::split(&first).unwrap() {
            replayed.execute(&stmt.sql, &[]).unwrap();
        }
        assert_eq!(dump_to_string(&mut replayed), first);
        // The replayed `varchar(10)` keeps its length check.
        let err = replayed
            .execute(
                "INSERT INTO typed (id, code) VALUES (2, 'abcdefghijk')",
                &[],
            )
            .unwrap_err();
        assert_eq!(err.code(), "22001");
    }

    #[test]
    fn materialized_views_round_trip() {
        let mut db = jed::Database::create_memory(jed::MemoryOptions::default())
            .expect("in-memory create is infallible")
            .session(jed::SessionOptions::default())
            .unwrap();
        for sql in [
            "CREATE TABLE t (a i32 PRIMARY KEY, b text)",
            "INSERT INTO t VALUES (1, 'x'), (2, 'y')",
            "CREATE MATERIALIZED VIEW mv AS SELECT a, b FROM t WHERE a > 0",
            "CREATE UNIQUE INDEX mv_a ON mv (a)",
            "CREATE VIEW v AS SELECT a FROM mv",
            "CREATE MATERIALIZED VIEW m2 (n) AS SELECT count(*) FROM v",
            "CREATE MATERIALIZED VIEW mz AS SELECT b FROM t WITH NO DATA",
        ] {
            db.execute(sql, &[]).unwrap();
        }
        let first = dump_to_string(&mut db);
        assert_eq!(
            first,
            "BEGIN;\n\
             CREATE TABLE t (\n  a i32,\n  b text,\n  PRIMARY KEY (a)\n);\n\
             INSERT INTO t VALUES (1, 'x');\n\
             INSERT INTO t VALUES (2, 'y');\n\
             CREATE MATERIALIZED VIEW mv (a, b) AS select a , b from t where a > 0 WITH NO DATA;\n\
             CREATE UNIQUE INDEX mv_a ON mv (a);\n\
             CREATE MATERIALIZED VIEW mz (b) AS select b from t WITH NO DATA;\n\
             CREATE VIEW v (a) AS select a from mv;\n\
             CREATE MATERIALIZED VIEW m2 (n) AS select count ( * ) from v WITH NO DATA;\n\
             REFRESH MATERIALIZED VIEW mv;\n\
             REFRESH MATERIALIZED VIEW m2;\n\
             COMMIT;\n"
        );
        let mut replayed = jed::Database::create_memory(jed::MemoryOptions::default())
            .expect("in-memory create is infallible")
            .session(jed::SessionOptions::default())
            .unwrap();
        for stmt in crate::splitter::split(&first).unwrap() {
            replayed.execute(&stmt.sql, &[]).unwrap();
        }
        assert_eq!(dump_to_string(&mut replayed), first);
        let rows: Vec<Vec<Value>> = replayed
            .query("SELECT n FROM m2", &[])
            .unwrap()
            .map(|r| r.unwrap())
            .map(jed::Row::into_values)
            .collect();
        assert_eq!(rows, vec![vec![Value::Int(2)]]);
    }

    #[test]
    fn empty_database_dumps_an_empty_transaction() {
        let mut db = jed::Database::create_memory(jed::MemoryOptions::default())
            .expect("in-memory create is infallible")
            .session(jed::SessionOptions::default())
            .unwrap();
        assert_eq!(dump_to_string(&mut db), "BEGIN;\nCOMMIT;\n");
    }

    #[test]
    fn user_types_round_trip_in_dependency_order() {
        let mut db = replay(
            r#"CREATE TYPE "z""Mood" AS ENUM ('sad', 'great');
               ALTER TYPE "z""Mood" ADD VALUE 'it''s ok' BEFORE 'great';
               CREATE DOMAIN "y Mood" AS "z""Mood" CONSTRAINT "Required" NOT NULL;
               CREATE DOMAIN moods AS "y Mood"[];
               CREATE TYPE "b Pair" AS ("First" "y Mood" NOT NULL, others moods, price numeric(6,2));
               CREATE TYPE a AS (p "b Pair", ps "b Pair"[], tags varchar(3)[]);
               CREATE DOMAIN aa AS a;
               CREATE TYPE unused AS ENUM ();
               CREATE DOMAIN code AS varchar(8) COLLATE "C";
               CREATE TABLE t (id i32 PRIMARY KEY, x aa, m "z""Mood"[], d "y Mood"[]);
               INSERT INTO t VALUES (1, NULL, '{sad,great}', '{great}');"#,
        );
        let first = dump_to_string(&mut db);
        assert!(
            first.starts_with(
                r#"BEGIN;
CREATE DOMAIN code AS varchar(8) COLLATE "C";
CREATE TYPE unused AS ENUM ();
CREATE TYPE "z""Mood" AS ENUM ('sad', 'it''s ok', 'great');
CREATE DOMAIN "y Mood" AS "z""Mood" CONSTRAINT "Required" NOT NULL;
CREATE DOMAIN moods AS "y Mood"[];
CREATE TYPE "b Pair" AS ("First" "y Mood" NOT NULL, others moods, price decimal(6,2));
CREATE TYPE a AS (p "b Pair", ps "b Pair"[], tags varchar(3)[]);
CREATE DOMAIN aa AS a;
CREATE TABLE t ("#
            ),
            "{first}"
        );
        let mut replayed = replay(&first);
        assert_eq!(dump_to_string(&mut replayed), first);
        let err = replayed
            .execute(r#"SELECT NULL::"y Mood""#, &[])
            .unwrap_err();
        assert_eq!(err.code(), "23502");
    }

    #[test]
    fn type_references_keep_keyword_identifiers_quoted() {
        let mut db = replay(
            r#"CREATE TYPE "char" AS ENUM ('long');
               CREATE DOMAIN "character" AS "char";
               CREATE TYPE pair AS (first "character", others "char"[]);
               CREATE TABLE t (x "char", y "character", z pair);
               INSERT INTO t VALUES ('long', 'long', '(long,{long})');
               CREATE DOMAIN "nchar" AS i64;
               CREATE DOMAIN "setof" AS i64;
               CREATE FUNCTION addn("nchar", "nchar") RETURNS "setof" LANGUAGE internal AS 'int64_add';"#,
        );
        let first = dump_to_string(&mut db);
        assert!(first.contains(r#"AS "char";"#), "{first}");
        assert!(first.contains(r#"others "char"[]"#), "{first}");
        assert!(
            first.contains(r#"addn("nchar", "nchar") RETURNS "setof""#),
            "{first}"
        );
        let mut replayed = replay(&first);
        assert_eq!(dump_to_string(&mut replayed), first);
        assert_eq!(one_i64(&mut replayed, "SELECT addn(4, 5)"), 9);
    }

    #[test]
    fn domain_collation_and_column_override_round_trip() {
        let path = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../spec/collation/fixtures/unicode.jucd");
        let env = jed::Environment::builder()
            .load_unicode_data(&std::fs::read(path).unwrap())
            .unwrap()
            .build();
        let mut db = replay_in(
            r#"CREATE DOMAIN word AS text COLLATE "unicode";
               CREATE TABLE t (a word, b word COLLATE "C");"#,
            env.clone(),
        );
        let first = dump_to_string(&mut db);
        assert!(
            first.contains(r#"CREATE DOMAIN word AS text COLLATE "unicode";"#),
            "{first}"
        );
        let mut replayed = replay_in(&first, env);
        let t = replayed.table("t").unwrap();
        assert_eq!(t.columns[0].collation.as_deref(), Some("unicode"));
        assert_eq!(t.columns[1].collation, None);
        assert_eq!(dump_to_string(&mut replayed), first);
    }

    #[test]
    fn domain_expressions_round_trip_around_functions_and_historical_rows() {
        let mut db = replay(
            "CREATE DOMAIN n AS i64 CONSTRAINT positive CHECK (VALUE > 0);
             CREATE DOMAIN child AS n;
             CREATE DOMAIN \"z Number\" AS n;
             CREATE TABLE \"z Number\" (id i32 PRIMARY KEY);
             CREATE FUNCTION addn(\"z Number\", \"z Number\") RETURNS n LANGUAGE internal AS 'int64_add';
             ALTER DOMAIN n SET DEFAULT addn(4, 3);
             CREATE TABLE t (id i32 PRIMARY KEY, a n, b child);
             INSERT INTO t (id, a) VALUES (1, 1);
             ALTER DOMAIN n ADD CONSTRAINT bigger CHECK (VALUE > 2) NOT VALID;",
        );
        let first = dump_to_string(&mut db);
        assert!(first.contains("ALTER DOMAIN n ADD CONSTRAINT positive CHECK (value > 0);"));
        assert!(
            first.contains("ALTER DOMAIN n ADD CONSTRAINT bigger CHECK (value > 2) NOT VALID;")
        );
        let mut replayed = replay(&first);
        assert_eq!(dump_to_string(&mut replayed), first);
        replayed
            .execute("INSERT INTO t (id) VALUES (2)", &[])
            .unwrap();
        assert_eq!(
            one_i64(&mut replayed, "SELECT a FROM t WHERE id = 2 AND b IS NULL"),
            7
        );
        for value in [1, 2] {
            let sql = format!("INSERT INTO t (id, a) VALUES (3, {value})");
            assert_eq!(replayed.execute(&sql, &[]).unwrap_err().code(), "23514");
        }
    }

    // A generated column dumps its expression and kind and is left out of the INSERTs (replay
    // recomputes a stored one — spec/design/generated-columns.md §7): dump → replay → dump is
    // byte-identical.
    #[test]
    fn generated_columns_round_trip() {
        let mut db = jed::Database::create_memory(jed::MemoryOptions::default())
            .expect("in-memory create is infallible")
            .session(jed::SessionOptions::default())
            .unwrap();
        for sql in [
            "CREATE TABLE g (id i32 PRIMARY KEY, a i32, b i32 NOT NULL GENERATED ALWAYS AS (a * 2) STORED, c text, v i32 GENERATED ALWAYS AS (a + 1))",
            "INSERT INTO g (id, a, c) VALUES (1, 5, 'x'), (2, 7, NULL)",
        ] {
            db.execute(sql, &[]).unwrap();
        }
        let first = dump_to_string(&mut db);
        assert_eq!(
            first,
            "BEGIN;\n\
             CREATE TABLE g (\n\
             \x20 id i32,\n\
             \x20 a i32,\n\
             \x20 b i32 NOT NULL GENERATED ALWAYS AS (a * 2) STORED,\n\
             \x20 c text,\n\
             \x20 v i32 GENERATED ALWAYS AS (a + 1) VIRTUAL,\n\
             \x20 PRIMARY KEY (id)\n\
             );\n\
             INSERT INTO g (id, a, c) VALUES (1, 5, 'x');\n\
             INSERT INTO g (id, a, c) VALUES (2, 7, NULL);\n\
             COMMIT;\n"
        );
        let mut replayed = jed::Database::create_memory(jed::MemoryOptions::default())
            .expect("in-memory create is infallible")
            .session(jed::SessionOptions::default())
            .unwrap();
        for stmt in crate::splitter::split(&first).unwrap() {
            replayed.execute(&stmt.sql, &[]).unwrap();
        }
        assert_eq!(dump_to_string(&mut replayed), first);
        let rows = replayed
            .query("SELECT b, v FROM g ORDER BY id", &[])
            .unwrap();
        let bs: Vec<Vec<jed::Value>> = rows
            .map(|r| r.map(jed::Row::into_values))
            .collect::<Result<_, _>>()
            .unwrap();
        assert_eq!(
            bs,
            vec![
                vec![jed::Value::Int(10), jed::Value::Int(6)],
                vec![jed::Value::Int(14), jed::Value::Int(8)]
            ]
        );
    }

    /// Function definitions (builtin-registration.md D12) come before the tables that call them,
    /// except one naming a table's row type, which follows that table; the dump replays to itself.
    #[test]
    fn function_definitions_round_trip() {
        let mut db = jed::Database::create_memory(jed::MemoryOptions::default())
            .expect("in-memory create is infallible")
            .session(jed::SessionOptions::default())
            .unwrap();
        for sql in [
            "CREATE FUNCTION add1(a i64, b i64 DEFAULT 1) RETURNS i64 LANGUAGE internal AS 'int64_add'",
            "CREATE TABLE t (id i64 PRIMARY KEY, n i64 DEFAULT add1(41))",
            "INSERT INTO t (id) VALUES (1)",
            "CREATE FUNCTION up(s text) RETURNS text LANGUAGE internal AS 'text_upper'",
        ] {
            db.execute(sql, &[]).unwrap();
        }
        let first = dump_to_string(&mut db);
        assert_eq!(
            first,
            "BEGIN;\n\
             CREATE FUNCTION add1(a i64, b i64 DEFAULT 1) RETURNS i64 LANGUAGE internal AS 'int64_add';\n\
             CREATE FUNCTION up(s text) RETURNS text LANGUAGE internal AS 'text_upper';\n\
             CREATE TABLE t (\n  id i64,\n  n i64 DEFAULT add1 ( 41 ),\n  PRIMARY KEY (id)\n);\n\
             INSERT INTO t VALUES (1, 42);\n\
             COMMIT;\n"
        );
        let mut replayed = replay(&first);
        assert_eq!(dump_to_string(&mut replayed), first);
    }

    /// Operator, aggregate (a kernel aggregate's too) and cast definitions (builtin-registration.md
    /// D12b, §7 step 6c item 3) follow the functions,
    /// in that order, ahead of the tables that use them; the dump replays to itself.
    #[test]
    fn operator_aggregate_cast_definitions_round_trip() {
        let env = jed::hostext::layouts::register(jed::Environment::builder())
            .unwrap()
            .build();
        let opts = || jed::MemoryOptions {
            environment: env.clone(),
            ..jed::MemoryOptions::default()
        };
        let mut db = jed::Database::create_memory(opts())
            .unwrap()
            .session(jed::SessionOptions::default())
            .unwrap();
        for sql in [
            "CREATE FUNCTION add8(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_add'",
            "CREATE FUNCTION neg8(i64) RETURNS i64 LANGUAGE internal AS 'int64_neg'",
            "CREATE FUNCTION hex_name(hex8) RETURNS text LANGUAGE internal AS 'jed.example/layouts.describe'",
            "CREATE OPERATOR ### (FUNCTION = add8, LEFTARG = i64, RIGHTARG = i64, COMMUTATOR = ###)",
            "CREATE OPERATOR !! (FUNCTION = neg8, RIGHTARG = i64)",
            "CREATE AGGREGATE s2(i64) (SFUNC = add8, STYPE = i64, FINALFUNC = neg8, INITCOND = '10')",
            "CREATE AGGREGATE tally(*) (KERNEL = 'star_count')",
            "CREATE CAST (hex8 AS text) WITH FUNCTION hex_name(hex8)",
            "CREATE TABLE t (id i64 PRIMARY KEY, n i64 DEFAULT 1 ### 2)",
            "INSERT INTO t (id) VALUES (1)",
        ] {
            db.execute(sql, &[]).unwrap();
        }
        let first = dump_to_string(&mut db);
        assert_eq!(
            first,
            "BEGIN;\n\
             CREATE FUNCTION add8(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_add';\n\
             CREATE FUNCTION hex_name(hex8) RETURNS text LANGUAGE internal AS 'jed.example/layouts.describe';\n\
             CREATE FUNCTION neg8(i64) RETURNS i64 LANGUAGE internal AS 'int64_neg';\n\
             CREATE OPERATOR !! (FUNCTION = neg8, RIGHTARG = i64);\n\
             CREATE OPERATOR ### (FUNCTION = add8, LEFTARG = i64, RIGHTARG = i64, COMMUTATOR = ###);\n\
             CREATE AGGREGATE s2(i64) (SFUNC = add8, STYPE = i64, FINALFUNC = neg8, INITCOND = '10');\n\
             CREATE AGGREGATE tally(*) (KERNEL = 'star_count');\n\
             CREATE CAST (hex8 AS text) WITH FUNCTION hex_name(hex8);\n\
             CREATE TABLE t (\n  id i64,\n  n i64 DEFAULT 1 ### 2,\n  PRIMARY KEY (id)\n);\n\
             INSERT INTO t VALUES (1, 3);\n\
             COMMIT;\n"
        );
        let mut replayed = jed::Database::create_memory(opts())
            .unwrap()
            .session(jed::SessionOptions::default())
            .unwrap();
        for stmt in crate::splitter::split(&first).unwrap() {
            replayed
                .execute(&stmt.sql, &[])
                .unwrap_or_else(|e| panic!("{}: {e}", stmt.sql));
        }
        assert_eq!(dump_to_string(&mut replayed), first);
    }

    /// A definition naming a table's row type follows that table's CREATE TABLE.
    #[test]
    fn row_type_function_definition_follows_its_table() {
        let env = jed::hostext::layouts::register(jed::Environment::builder())
            .unwrap()
            .build();
        let opts = || jed::MemoryOptions {
            environment: env.clone(),
            ..jed::MemoryOptions::default()
        };
        let mut db = jed::Database::create_memory(opts())
            .unwrap()
            .session(jed::SessionOptions::default())
            .unwrap();
        for sql in [
            "CREATE TABLE pairs (x i32 PRIMARY KEY, y text)",
            "INSERT INTO pairs VALUES (1, 'a')",
            "CREATE FUNCTION pair_text(pairs) RETURNS text LANGUAGE internal AS 'jed.example/layouts.pair_text'",
        ] {
            db.execute(sql, &[]).unwrap();
        }
        let first = dump_to_string(&mut db);
        assert_eq!(
            first,
            "BEGIN;\n\
             CREATE TABLE pairs (\n  x i32,\n  y text,\n  PRIMARY KEY (x)\n);\n\
             CREATE FUNCTION pair_text(pairs) RETURNS text LANGUAGE internal AS 'jed.example/layouts.pair_text';\n\
             INSERT INTO pairs VALUES (1, 'a');\n\
             COMMIT;\n"
        );
        let mut replayed = jed::Database::create_memory(opts())
            .unwrap()
            .session(jed::SessionOptions::default())
            .unwrap();
        for stmt in crate::splitter::split(&first).unwrap() {
            replayed
                .execute(&stmt.sql, &[])
                .unwrap_or_else(|e| panic!("{}: {e}", stmt.sql));
        }
        assert_eq!(dump_to_string(&mut replayed), first);
    }

    fn replay(script: &str) -> jed::Session {
        replay_in(script, jed::Environment::default())
    }

    fn replay_in(script: &str, environment: jed::Environment) -> jed::Session {
        let mut replayed = jed::Database::create_memory(jed::MemoryOptions {
            environment,
            ..jed::MemoryOptions::default()
        })
        .expect("in-memory create is infallible")
        .session(jed::SessionOptions::default())
        .unwrap();
        for stmt in crate::splitter::split(script).unwrap() {
            replayed
                .execute(&stmt.sql, &[])
                .unwrap_or_else(|e| panic!("{}: {e}", stmt.sql));
        }
        replayed
    }

    fn one_i64(db: &mut jed::Session, sql: &str) -> i64 {
        let rows: Vec<Vec<jed::Value>> = db
            .query(sql, &[])
            .unwrap()
            .map(|r| r.map(jed::Row::into_values))
            .collect::<Result<_, _>>()
            .unwrap();
        match &rows[..] {
            [row] => match row[..] {
                [jed::Value::Int(v)] => v,
                _ => panic!("{sql}: {rows:?}"),
            },
            _ => panic!("{sql}: {rows:?}"),
        }
    }

    // Standalone sequences dump first with their options and counters; a `serial` column dumps as
    // its pseudo-type, so the replay recreates the owned sequence (cli.md §3). The dump restores the
    // owned sequence's name when the replay would choose another (a rename, a name suffixed past a
    // relation that is gone), its altered options and counter, and a changed column — so the
    // replayed `serial` default names a sequence that exists, at the same position, still owned.
    #[test]
    fn sequences_and_serial_columns_round_trip() {
        let mut db = jed::Database::create_memory(jed::MemoryOptions::default())
            .expect("in-memory create is infallible")
            .session(jed::SessionOptions::default())
            .unwrap();
        for sql in [
            "CREATE SEQUENCE plain",
            "CREATE SEQUENCE \"Odd's\" AS integer INCREMENT BY -2 CACHE 3 CYCLE",
            "SELECT nextval('\"Odd''s\"')",
            "CREATE SEQUENCE ordered START 100",
            "SELECT setval('ordered', 120, false)",
            // `t3_id_seq` is taken, so t3's serial sequence is `t3_id_seq1`; then it is dropped.
            "CREATE SEQUENCE t3_id_seq",
            "CREATE TABLE t3 (id serial PRIMARY KEY, v i32 DEFAULT nextval('ordered'))",
            "DROP SEQUENCE t3_id_seq",
            "INSERT INTO t3 (v) VALUES (1)",
            "CREATE TABLE t1 (id serial PRIMARY KEY, big bigserial, small smallserial, note text)",
            "INSERT INTO t1 (note) VALUES ('a'), ('b')",
            "ALTER SEQUENCE t1_big_seq RENAME TO renamed",
            "ALTER SEQUENCE t1_id_seq INCREMENT BY 10 MAXVALUE 1000",
            "INSERT INTO t1 (note) VALUES ('c')",
            "ALTER TABLE t1 ALTER COLUMN small DROP NOT NULL",
            "ALTER TABLE t1 ALTER COLUMN small SET DEFAULT 7",
            "CREATE TABLE t2 (a serial, b serial)",
            "ALTER TABLE t2 ALTER COLUMN a TYPE i64",
            "ALTER SEQUENCE t2_a_seq RENAME TO swap",
            "ALTER SEQUENCE t2_b_seq RENAME TO t2_a_seq",
            "ALTER SEQUENCE swap RENAME TO t2_b_seq",
        ] {
            db.execute(sql, &[])
                .unwrap_or_else(|e| panic!("{sql}: {e}"));
        }
        let first = dump_to_string(&mut db);
        assert_eq!(
            first,
            "BEGIN;\n\
             CREATE SEQUENCE \"Odd's\" INCREMENT BY -2 MINVALUE -2147483648 MAXVALUE -1 START WITH -1 CACHE 3 CYCLE;\n\
             SELECT setval('\"Odd''s\"', -1, true);\n\
             CREATE SEQUENCE ordered INCREMENT BY 1 MINVALUE 1 MAXVALUE 9223372036854775807 START WITH 100 CACHE 1 NO CYCLE;\n\
             SELECT setval('ordered', 120, false);\n\
             CREATE SEQUENCE plain INCREMENT BY 1 MINVALUE 1 MAXVALUE 9223372036854775807 START WITH 1 CACHE 1 NO CYCLE;\n\
             CREATE TABLE t1 (\n\
             \x20 id serial,\n\
             \x20 big bigserial,\n\
             \x20 small smallserial,\n\
             \x20 note text,\n\
             \x20 PRIMARY KEY (id)\n\
             );\n\
             ALTER SEQUENCE t1_big_seq RENAME TO renamed;\n\
             ALTER SEQUENCE t1_id_seq INCREMENT BY 10 MINVALUE 1 MAXVALUE 1000 START WITH 1 RESTART WITH 12 CACHE 1 NO CYCLE;\n\
             SELECT setval('t1_id_seq', 12, true);\n\
             SELECT setval('renamed', 3, true);\n\
             SELECT setval('t1_small_seq', 3, true);\n\
             ALTER TABLE t1 ALTER COLUMN small DROP NOT NULL;\n\
             ALTER TABLE t1 ALTER COLUMN small SET DEFAULT 7;\n\
             INSERT INTO t1 VALUES (1, 1, 1, 'a');\n\
             INSERT INTO t1 VALUES (2, 2, 2, 'b');\n\
             INSERT INTO t1 VALUES (12, 3, 3, 'c');\n\
             CREATE TABLE t2 (\n\
             \x20 a bigserial,\n\
             \x20 b serial\n\
             );\n\
             ALTER SEQUENCE t2_a_seq RENAME TO t2_a_seq_dump_0;\n\
             ALTER SEQUENCE t2_b_seq RENAME TO t2_b_seq_dump_1;\n\
             ALTER SEQUENCE t2_a_seq_dump_0 RENAME TO t2_b_seq;\n\
             ALTER SEQUENCE t2_b_seq_dump_1 RENAME TO t2_a_seq;\n\
             ALTER SEQUENCE t2_b_seq INCREMENT BY 1 MINVALUE 1 MAXVALUE 2147483647 START WITH 1 RESTART WITH 1 CACHE 1 NO CYCLE;\n\
             CREATE TABLE t3 (\n\
             \x20 id serial,\n\
             \x20 v i32 DEFAULT nextval ( 'ordered' ),\n\
             \x20 PRIMARY KEY (id)\n\
             );\n\
             ALTER SEQUENCE t3_id_seq RENAME TO t3_id_seq1;\n\
             SELECT setval('t3_id_seq1', 1, true);\n\
             INSERT INTO t3 VALUES (1, 1);\n\
             COMMIT;\n"
        );
        let mut replayed = replay(&first);
        assert_eq!(dump_to_string(&mut replayed), first);
        // The serial defaults name sequences that exist, continue where they were, and stay owned.
        replayed
            .execute("INSERT INTO t1 (note) VALUES ('d')", &[])
            .unwrap();
        assert_eq!(
            one_i64(&mut replayed, "SELECT id FROM t1 WHERE note = 'd'"),
            22
        );
        assert_eq!(
            one_i64(&mut replayed, "SELECT big FROM t1 WHERE note = 'd'"),
            4
        );
        assert_eq!(
            one_i64(&mut replayed, "SELECT small FROM t1 WHERE note = 'd'"),
            7
        );
        replayed
            .execute("INSERT INTO t3 DEFAULT VALUES", &[])
            .unwrap();
        assert_eq!(one_i64(&mut replayed, "SELECT max(id) FROM t3"), 2);
        assert_eq!(one_i64(&mut replayed, "SELECT max(v) FROM t3"), 120);
        replayed.execute("DROP TABLE t1", &[]).unwrap();
        assert_eq!(
            one_i64(
                &mut replayed,
                "SELECT count(*) FROM jed_sequences WHERE name IN ('t1_id_seq', 'renamed', 't1_small_seq')"
            ),
            0
        );
    }

    // Identity columns dump as plain NOT NULL columns, get their rows, and then become identity
    // columns again under their own sequence name and state (cli.md §3) — so an ALWAYS column takes
    // its dumped values, a renamed sequence keeps its name, and the counter carries over.
    #[test]
    fn identity_columns_round_trip_with_their_sequences() {
        let mut db = jed::Database::create_memory(jed::MemoryOptions::default())
            .expect("in-memory create is infallible")
            .session(jed::SessionOptions::default())
            .unwrap();
        for sql in [
            "CREATE TABLE ids (id i32 GENERATED ALWAYS AS IDENTITY (START 5 INCREMENT 5) PRIMARY KEY, \
             b i16 NOT NULL, fresh i64 GENERATED BY DEFAULT AS IDENTITY)",
            "INSERT INTO ids (b) VALUES (1), (2)",
            "ALTER TABLE ids ALTER b ADD GENERATED BY DEFAULT AS IDENTITY (SEQUENCE NAME \"B's seq\" CYCLE MAXVALUE 9)",
            "ALTER TABLE ids ALTER b RESTART WITH 7",
        ] {
            db.execute(sql, &[]).unwrap();
        }
        let first = dump_to_string(&mut db);
        assert_eq!(
            first,
            "BEGIN;\n\
             CREATE TABLE ids (\n\
             \x20 id i32,\n\
             \x20 b i16 NOT NULL,\n\
             \x20 fresh i64 NOT NULL,\n\
             \x20 PRIMARY KEY (id)\n\
             );\n\
             INSERT INTO ids VALUES (5, 1, 1);\n\
             INSERT INTO ids VALUES (10, 2, 2);\n\
             ALTER TABLE ids ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (SEQUENCE NAME ids_id_seq \
             START WITH 5 INCREMENT BY 5 MINVALUE 1 MAXVALUE 2147483647 CACHE 1 NO CYCLE);\n\
             SELECT setval('ids_id_seq', 10, true);\n\
             ALTER TABLE ids ALTER COLUMN b ADD GENERATED BY DEFAULT AS IDENTITY (SEQUENCE NAME \"B's seq\" \
             START WITH 1 INCREMENT BY 1 MINVALUE 1 MAXVALUE 9 CACHE 1 CYCLE);\n\
             SELECT setval('\"B''s seq\"', 7, false);\n\
             ALTER TABLE ids ALTER COLUMN fresh ADD GENERATED BY DEFAULT AS IDENTITY (SEQUENCE NAME ids_fresh_seq \
             START WITH 1 INCREMENT BY 1 MINVALUE 1 MAXVALUE 9223372036854775807 CACHE 1 NO CYCLE);\n\
             SELECT setval('ids_fresh_seq', 2, true);\n\
             COMMIT;\n"
        );
        let mut replayed = jed::Database::create_memory(jed::MemoryOptions::default())
            .expect("in-memory create is infallible")
            .session(jed::SessionOptions::default())
            .unwrap();
        for stmt in crate::splitter::split(&first).unwrap() {
            replayed.execute(&stmt.sql, &[]).unwrap();
        }
        assert_eq!(dump_to_string(&mut replayed), first);
        // The replayed ALWAYS column still refuses an explicit value and continues its sequence.
        let err = replayed
            .execute("INSERT INTO ids (id, b, fresh) VALUES (99, 1, 1)", &[])
            .unwrap_err();
        assert_eq!(err.code(), "428C9");
        replayed
            .execute("INSERT INTO ids (b, fresh) VALUES (3, 3)", &[])
            .unwrap();
        let rows = replayed
            .query("SELECT id FROM ids WHERE b = 3", &[])
            .unwrap();
        let ids: Vec<Vec<jed::Value>> = rows
            .map(|r| r.map(jed::Row::into_values))
            .collect::<Result<_, _>>()
            .unwrap();
        assert_eq!(ids, vec![vec![jed::Value::Int(15)]]);
    }
}
