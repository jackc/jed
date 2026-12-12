//! Materialized views (spec/design/materialized-views.md): `CREATE MATERIALIZED VIEW`, `REFRESH
//! MATERIALIZED VIEW`, and the `55000` gate on reading an unpopulated one. A materialized view is a
//! view entry flagged `materialized` (its definition and dependencies, views.md) plus a same-named
//! table (its rows): reading it reads the table, and a fill empties the table and runs `INSERT INTO
//! main.mv <body>`, so its rows, cost, and errors are that INSERT's. `DROP` and `ALTER … RENAME` are
//! the view statements' (views.rs), which carry both halves. Mirrors impl/go matviews.go and impl/ts
//! matviews.ts.

use super::*;
use crate::ast::RefreshMatView;
use crate::token::Token;

/// The 0A000 of a materialized-view narrowing.
fn matview_not_supported(msg: impl Into<String>) -> EngineError {
    EngineError::new(SqlState::FeatureNotSupported, msg)
}

/// `"x" is not a materialized view` (42809), hinted with the statement for the relation's kind
/// (materialized-views.md §6). `hint` is `None` where PostgreSQL gives none.
pub(crate) fn not_a_matview(name: &str, hint: Option<&str>) -> EngineError {
    let err = EngineError::new(
        SqlState::WrongObjectType,
        format!("\"{name}\" is not a materialized view"),
    );
    match hint {
        Some(h) => err.hinted(h),
        None => err,
    }
}

/// What a `CREATE MATERIALIZED VIEW` has planned before anything is created (§2 steps 1–4).
pub(crate) struct PreparedMatview {
    tokens: Vec<Token>,
    body: QueryExpr,
    depth: usize,
    plan: QueryPlan,
    trace: ViewTrace,
}

impl Engine {
    /// The materialized view `name` of the main database, if any (materialized-views.md §5). A
    /// bare name that is a session temp table names that table, never a materialized view.
    pub(crate) fn matview(&self, name: &str) -> Option<&ViewDef> {
        if self.is_temp_table(name) {
            return None;
        }
        self.read_snap().matview(name)
    }

    /// The word a dependent view's kind takes in a message (`view` / `materialized view`).
    pub(crate) fn view_kind_word(&self, name: &str) -> &'static str {
        if self.matview(name).is_some() {
            "materialized view"
        } else {
            "view"
        }
    }

    /// A write to a materialized view's table half is 42809 (§6), except the fill's own INSERT.
    pub(crate) fn reject_matview_write(&self, name: &str) -> Result<()> {
        if !self.matview_fill.get() && self.read_snap().matview(name).is_some() {
            return Err(EngineError::new(
                SqlState::WrongObjectType,
                format!("cannot change materialized view \"{name}\""),
            ));
        }
        // A write to a table with a column of an unavailable host type is XX002 (host-types.md §9).
        if let Some(t) = self.read_snap().table(name) {
            return unavailable_host_column(&self.read_snap(), t);
        }
        Ok(())
    }

    /// The checks of a `CREATE MATERIALIZED VIEW` before anything is created (§2 steps 2–4), shared
    /// with `EXPLAIN CREATE MATERIALIZED VIEW` (§7): the qualifier, the `jed_` reservation, the body
    /// planned in the isolated view scope with PostgreSQL's 0A000 checks, and the name. `None` when
    /// `IF NOT EXISTS` skips a taken name.
    pub(crate) fn matview_prepare(&self, cv: &CreateView) -> Result<Option<PreparedMatview>> {
        match cv.db.as_deref() {
            None | Some("main") => {}
            Some("temp") => {
                return Err(matview_not_supported(
                    "materialized views cannot be temporary",
                ));
            }
            Some(q) => {
                if self.attach_read_snap(q).is_none() {
                    return Err(EngineError::new(
                        SqlState::UndefinedTable,
                        format!("database \"{q}\" is not attached"),
                    ));
                }
                return Err(matview_not_supported(
                    "materialized views in an attached database are not supported",
                ));
            }
        }
        check_reserved_name("materialized view", &cv.name)?;
        let (tokens, body, depth, plan, trace) = self.plan_new_view_body(cv)?;
        if matches!(&body, QueryExpr::With(w) if super::create_table_as::with_is_data_modifying(w))
        {
            return Err(matview_not_supported(
                "materialized views must not use data-modifying statements in WITH",
            ));
        }
        if trace.reads_temp {
            return Err(matview_not_supported(
                "materialized views must not use temporary tables or views",
            ));
        }
        if self.relation_exists(&cv.name) {
            if cv.if_not_exists {
                return Ok(None);
            }
            return Err(EngineError::new(
                SqlState::DuplicateTable,
                format!("relation \"{}\" already exists", cv.name),
            ));
        }
        Ok(Some(PreparedMatview {
            tokens,
            body,
            depth,
            plan,
            trace,
        }))
    }

    /// The body `EXPLAIN CREATE MATERIALIZED VIEW` renders, after §2 steps 1–4; `None` when `IF NOT
    /// EXISTS` skips a taken name (materialized-views.md §7).
    pub(crate) fn matview_prepared_body(&self, cv: &CreateView) -> Result<Option<QueryExpr>> {
        Ok(self.matview_prepare(cv)?.map(|p| p.body))
    }

    /// `CREATE MATERIALIZED VIEW` (materialized-views.md §2).
    pub(crate) fn execute_create_matview(&mut self, cv: CreateView) -> Result<Outcome> {
        let Some(prep) = self.matview_prepare(&cv)? else {
            return Ok(Outcome::Statement {
                cost: 0,
                rows_affected: None,
            });
        };
        let PreparedMatview {
            tokens,
            body,
            depth,
            plan,
            trace,
        } = prep;
        // 5. The columns, CREATE TABLE … AS's (create-table-as.md §2/§3), then at least one.
        let ct = CreateTable {
            name: cv.name.clone(),
            temp: false,
            if_not_exists: false,
            columns: Vec::new(),
            table_pks: Vec::new(),
            checks: Vec::new(),
            uniques: Vec::new(),
            foreign_keys: Vec::new(),
            excludes: Vec::new(),
            db: None,
            on_commit: None,
            as_query: None,
        };
        let cta = CreateTableAs {
            column_names: cv.columns.clone(),
            query: body.clone(),
            with_data: cv.with_data,
        };
        let mut columns = self.ctas_columns(&ct, &cta, &plan, false)?;
        // The materialized table is constraint-free (materialized-views.md §5).
        for c in &mut columns {
            c.domain = None;
        }
        if columns.is_empty() {
            return Err(matview_not_supported(
                "a materialized view must have at least one column",
            ));
        }
        // 6. Freeze every `*`.
        let (definition, body, depth, trace) =
            self.freeze_new_view_body(&cv, &tokens, body, depth, trace, &plan)?;
        let deps = self.trace_dependencies(&trace, plan.column_types());
        // 7. The table half, then the view half.
        let names: Vec<String> = columns.iter().map(|c| c.name.clone()).collect();
        self.create_table_with_columns(ct, Some(columns))?;
        let def = ViewDef {
            name: cv.name.clone(),
            defaults: vec![None; names.len()],
            columns: names,
            definition,
            deps,
            body: Some(std::sync::Arc::new(body)),
            depth,
            check_option: None,
            security_barrier: false,
            security_invoker: false,
            materialized: true,
            populated: cv.with_data,
        };
        self.put_view_scoped(def, false);
        if !cv.with_data {
            return Ok(Outcome::Statement {
                cost: 0,
                rows_affected: None,
            });
        }
        // 8. The fill.
        self.fill_matview(&cv.name)
    }

    /// Fill the materialized view `name` (materialized-views.md §3.1): the `55000` of an unpopulated
    /// view its body reads, then empty the table half, mark the view populated, and run `INSERT INTO
    /// main.name <body>`. The outcome is that INSERT's.
    pub(crate) fn fill_matview(&mut self, name: &str) -> Result<Outcome> {
        let view = self
            .read_snap()
            .matview(name)
            .cloned()
            .expect("the caller resolved the materialized view");
        let Some(body) = view.body.clone() else {
            return Err(unparsable_view_error(name));
        };
        self.check_query_matviews_populated(&body)?;
        self.working_mut().empty_matview_table(name);
        self.working_mut().put_view(ViewDef {
            populated: true,
            ..view
        });
        let insert = Insert {
            table: name.to_string(),
            table_pos: SrcPos::NONE,
            db: Some("main".to_string()),
            alias: None,
            columns: None,
            column_pos: Vec::new(),
            overriding: None,
            source: InsertSource::Query(Box::new((*body).clone())),
            on_conflict: None,
            returning: None,
        };
        let saved = self.matview_fill.replace(true);
        let out = self.execute_insert_cached(insert, &[], CteCtx::empty(), None, false);
        self.matview_fill.set(saved);
        out
    }

    /// `REFRESH MATERIALIZED VIEW` (materialized-views.md §3.2).
    pub(crate) fn execute_refresh_matview(&mut self, rm: RefreshMatView) -> Result<Outcome> {
        let name = self.resolve_matview_target(rm.db.as_deref(), &rm.name)?;
        let view = self
            .read_snap()
            .matview(&name)
            .cloned()
            .expect("resolved above");
        if view.body.is_none() {
            return Err(unparsable_view_error(&name));
        }
        if rm.concurrently {
            if !view.populated {
                return Err(matview_not_supported(
                    "CONCURRENTLY cannot be used when the materialized view is not populated",
                ));
            }
            if !rm.with_data {
                return Err(EngineError::new(
                    SqlState::SyntaxError,
                    "CONCURRENTLY and WITH NO DATA options cannot be used together",
                ));
            }
            let table = self.read_snap().table(&name).expect("the table half");
            let qualifying = table.indexes.iter().any(|ix| {
                ix.unique
                    && ix.kind == IndexKind::Btree
                    && ix.predicate.is_none()
                    && ix.keys.iter().all(|k| matches!(k, IndexKey::Column(_)))
            });
            if !qualifying {
                return Err(EngineError::new(
                    SqlState::ObjectNotInPrerequisiteState,
                    format!("cannot refresh materialized view \"{name}\" concurrently"),
                )
                .hinted(error_hint::MATVIEW_CONCURRENT_INDEX));
            }
        }
        if !rm.with_data {
            self.working_mut().empty_matview_table(&name);
            self.working_mut().put_view(ViewDef {
                populated: false,
                ..view
            });
            return Ok(Outcome::Statement {
                cost: 0,
                rows_affected: None,
            });
        }
        let out = self.fill_matview(&name)?;
        Ok(Outcome::Statement {
            cost: out.cost(),
            rows_affected: None,
        })
    }

    /// Resolve a `REFRESH` target (§3.2 step 2): the materialized view's name, 42P01 for no
    /// relation, 0A000 for a table, and 42809 for any other kind.
    fn resolve_matview_target(&self, db: Option<&str>, name: &str) -> Result<String> {
        let missing = || {
            EngineError::new(
                SqlState::UndefinedTable,
                format!("relation \"{name}\" does not exist"),
            )
        };
        let wrong = || {
            EngineError::new(
                SqlState::WrongObjectType,
                format!("\"{name}\" is not a table or materialized view"),
            )
        };
        let table_not_matview =
            || matview_not_supported(format!("\"{name}\" is not a materialized view"));
        let snap = match db {
            None => {
                if self.is_temp_table(name) {
                    return Err(table_not_matview());
                }
                if self.is_temp_view(name)
                    || self.temp_read_snap().find_index(name).is_some()
                    || self.is_temp_sequence(name)
                {
                    return Err(wrong());
                }
                self.read_snap()
            }
            Some("main") => self.read_snap(),
            Some("temp") => self.temp_read_snap(),
            Some(q) => match self.attach_read_snap(q) {
                None => {
                    return Err(EngineError::new(
                        SqlState::UndefinedTable,
                        format!("database \"{q}\" is not attached"),
                    ));
                }
                Some(snap) => {
                    if snap.table(name).is_none() && snap.view(name).is_none() {
                        return Err(missing());
                    }
                    return Err(matview_not_supported(
                        "materialized views in an attached database are not supported",
                    ));
                }
            },
        };
        if is_catalog_rel_name(name) {
            return Err(wrong());
        }
        if snap.matview(name).is_some() {
            return Ok(name.to_string());
        }
        if snap.table(name).is_some() {
            return Err(table_not_matview());
        }
        if snap.view(name).is_some()
            || snap.find_index(name).is_some()
            || snap.sequence(name).is_some()
        {
            return Err(wrong());
        }
        Err(missing())
    }

    /// The hint a `DROP MATERIALIZED VIEW` of another relation kind carries: the statement for
    /// that kind (materialized-views.md §6).
    pub(crate) fn drop_hint_for(&self, name: &str) -> &'static str {
        if self.is_view(name) {
            error_hint::DROP_VIEW_INSTEAD
        } else if self.find_index(name).is_some() || self.is_temp_index(name) {
            error_hint::DROP_INDEX_INSTEAD
        } else if self.sequence(name).is_some() {
            error_hint::DROP_SEQUENCE_INSTEAD
        } else {
            error_hint::DROP_TABLE_INSTEAD
        }
    }

    /// Rename a materialized view's table half with its view half (materialized-views.md §9): the
    /// table or its column, as `ALTER TABLE … RENAME` renames a table's (indexes keep their names;
    /// statistics follow). The view half is renamed by the caller.
    pub(crate) fn rename_matview_table(
        &mut self,
        view: &ViewDef,
        change: &ViewAlterChange,
    ) -> Result<()> {
        let action = match change {
            ViewAlterChange::RenameRelation(new) => AlterTableAction::RenameTable(new.clone()),
            ViewAlterChange::RenameColumn { ordinal, new } => AlterTableAction::RenameColumn {
                old: view.columns[*ordinal].clone(),
                new: new.clone(),
            },
            ViewAlterChange::Other { .. } => unreachable!("a materialized view only renames"),
        };
        let saved = self.matview_fill.replace(true);
        let out = self.execute_alter_table(AlterTable {
            name: view.name.clone(),
            db: Some("main".to_string()),
            if_exists: false,
            action,
        });
        self.matview_fill.set(saved);
        out.map(|_| ())
    }

    // ---------------------------------------------------------------------------------------------
    // The 55000 gate (materialized-views.md §4).
    // ---------------------------------------------------------------------------------------------

    /// Refuse a statement that reads an unpopulated materialized view (§4): `55000`, naming the
    /// first such view in name byte order. Plain `EXPLAIN` and `CREATE [MATERIALIZED] VIEW` are not
    /// checked here (a materialized view's fill checks its own body). A no-op when the database
    /// holds no unpopulated materialized view.
    pub(crate) fn check_matviews_populated(&self, stmt: &Statement) -> Result<()> {
        if !self.read_snap().has_unpopulated_matview() {
            return Ok(());
        }
        let inner = match stmt {
            Statement::Explain { analyze: false, .. } => return Ok(()),
            Statement::Explain { inner, .. } => inner.as_ref(),
            stmt => stmt,
        };
        if matches!(inner, Statement::CreateView(_)) {
            return Ok(());
        }
        let mut req = PrivReq::default();
        collect_stmt_privs(inner, &mut req);
        self.check_relations_populated(req.relations)
    }

    /// The `55000` check over a stored query (a materialized view's body at a fill).
    pub(crate) fn check_query_matviews_populated(&self, body: &QueryExpr) -> Result<()> {
        if !self.read_snap().has_unpopulated_matview() {
            return Ok(());
        }
        let mut req = PrivReq::default();
        collect_query_privs(body, &mut req, &HashSet::new());
        self.check_relations_populated(req.relations)
    }

    /// The first unpopulated materialized view, in name byte order, among the relation references
    /// `relations` and those of the bodies of the views they read, transitively (§4).
    fn check_relations_populated(&self, relations: Vec<(Option<String>, String)>) -> Result<()> {
        let mut hits: BTreeSet<String> = BTreeSet::new();
        let mut note = |db: &Option<String>, name: &str| {
            if matches!(db.as_deref(), None | Some("main"))
                && let Some(v) = self.matview(name)
                && !v.populated
            {
                hits.insert(v.name.clone());
            }
        };
        for (db, name) in &relations {
            note(db, name);
        }
        self.walk_read_views(relations, |_, body| {
            for (db, name) in &body.relations {
                note(db, name);
            }
            false
        });
        match hits.into_iter().next() {
            None => Ok(()),
            Some(name) => Err(EngineError::new(
                SqlState::ObjectNotInPrerequisiteState,
                format!("materialized view \"{name}\" has not been populated"),
            )
            .hinted(error_hint::MATVIEW_NOT_POPULATED)),
        }
    }
}
