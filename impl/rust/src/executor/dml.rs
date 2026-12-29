//! Row mutation — INSERT / UPDATE / DELETE and ON CONFLICT (mirrors impl/go dml.go): execute_insert and
//! its row engine (insert_rows/run_insert_rows/insert_rows_on_conflict, the arbiter), execute_delete,
//! execute_update (two-phase, PK re-keying), and RETURNING projection — as Engine methods.

use super::*;
use crate::gin_runs::{
    MIN_BATCH as GIN_MIN_BATCH, gin_insert_batch, gin_remove_batch, gin_should_batch_update,
    gin_update_batch,
};

#[inline]
fn single_values_insert_eligible(candidate_count: usize, has_conflict: bool) -> bool {
    candidate_count == 1 && !has_conflict
}

#[cfg(test)]
mod insert_fast_path_tests {
    use super::single_values_insert_eligible;

    #[test]
    fn only_one_plain_values_candidate_is_eligible() {
        assert!(single_values_insert_eligible(1, false));
        assert!(!single_values_insert_eligible(0, false));
        assert!(!single_values_insert_eligible(2, false));
        assert!(!single_values_insert_eligible(1, true));
    }
}

pub(crate) struct CachedInsert {
    pub(crate) signature: InsertTargetSignature,
    pub(crate) plan: std::rc::Rc<InsertValuesPlan>,
}

pub(crate) struct InsertTargetSignature {
    core: Option<std::sync::Weak<crate::shared::Shared>>,
    database: std::sync::Arc<EstimatorDatabaseIdentity>,
    cat_gen: u64,
    table: String,
}

struct InsertAlwaysTarget {
    col: usize,
    pos: usize,
}

/// Immutable resolution-derived metadata for a plain `INSERT ... VALUES`. No execution/session
/// state, store, pager, root, bound value, meter, or statement seam is retained here.
pub(crate) struct InsertValuesPlan {
    table: Table,
    col_types: Vec<ColType>,
    pk: Vec<(usize, Type)>,
    checks: Vec<(String, RExpr)>,
    default_exprs: Vec<Option<RExpr>>,
    rindexes: Vec<ResolvedIndex>,
    colls: Vec<Option<std::sync::Arc<Collation>>>,
    provided: Vec<Option<usize>>,
    arity: usize,
    value_exprs: ValueExprs,
    returning: Option<(Vec<RExpr>, Vec<String>, Vec<String>)>,
    param_types: Vec<ColType>,
    /// The unfinalized types of a plan resolved as a part of a WITH with data-modifying parts,
    /// whose binding the statement owns (`plan_params::take_part_params`); `param_types` is then
    /// empty.
    part_types: Option<Vec<Option<ColType>>>,
    cacheable: bool,
}

/// The resolved general-expression slots of an INSERT `VALUES` list (spec/design/grammar.md §16),
/// indexed `[row][value position]`. A row with no expression slot holds an empty vec, so a
/// literal-only list allocates nothing per row.
pub(crate) type ValueExprs = Vec<Vec<Option<RExpr>>>;

const MAX_FK_ACTION_DEPTH: usize = 256;

/// One foreign-key check saved for later. A [`FkDeferredCheck::Parent`] is an inbound NO
/// ACTION/RESTRICT probe saved until every generated write in the recursive closure has finished
/// (constraints.md §6.6). Inside a data-modifying `WITH`, every check — child-side existence and
/// MATCH FULL included — waits for the end of the whole statement (writable-cte.md §7).
pub(crate) enum FkDeferredCheck {
    /// `update` means the old parent key must first be re-probed in the final state.
    Parent {
        parent: Table,
        child_table: String,
        fk: ForeignKeyConstraint,
        probe: FkProbe,
        /// The parent tuple in FK slot order, for the child-key reverse probe.
        values: Vec<Value>,
        update: bool,
        /// The FK's domain (session-local temp or main — temp-tables.md §8).
        temp: bool,
    },
    /// A child row's existence check (constraints.md §6.4). `probe` is `None` when MATCH FULL
    /// rejects the row's partly-NULL tuple (§6.3).
    Child {
        relation: String,
        columns: Vec<Column>,
        fk: ForeignKeyConstraint,
        probe: Option<FkProbe>,
        row: Row,
        temp: bool,
    },
}

/// A total, fixed-cost predicate over one integer slot (planner.md §5.5).
/// Pull only as far as the next match, keeping assignment evaluation and
/// its cost guards between successive matches.
struct IntegerTarget {
    scan: crate::storage::StoreScan,
    column: usize,
    ty: ScalarType,
    divisor: Option<i64>,
    test: pipeline::IntegerPredicate,
    unit: i64,
}

impl IntegerTarget {
    fn bind(store: &TableStore, expr: &RExpr, params: &[Value]) -> Option<Self> {
        use pipeline::IntegerPredicate;
        let (column, divisor, test) =
            if let Some((c, test)) = IntegerPredicate::bound_column(expr, params) {
                (c, None, test)
            } else {
                let (
                    RExpr::Arith {
                        op: ArithOp::Mod,
                        lhs,
                        rhs,
                        result,
                        kreg: None,
                    },
                    test,
                ) = IntegerPredicate::comparison(expr)?
                else {
                    return None;
                };
                let (RExpr::Column(c), RExpr::ConstInt(d, _)) = (&**lhs, &**rhs) else {
                    return None;
                };
                if !result.is_integer() || matches!(*d, 0 | -1) {
                    return None;
                }
                (*c, Some(*d), test)
            };
        let ColType::Scalar(ty) = store.col_types().get(column)? else {
            return None;
        };
        if !ty.is_integer() {
            return None;
        }
        let unit = COSTS.storage_row_read
            + test.cost()
            + divisor.map_or(0, |_| operator_cost(ArithOp::Mod.op_name()));
        Some(Self {
            scan: store.store_scan(KeyBound::unbounded(), false),
            column,
            ty: *ty,
            divisor,
            test,
            unit,
        })
    }
}

/// Phase one of DELETE and UPDATE. A host assignment batch needs all its
/// in-hand rows, so it keeps the materialized input even on a full scan.
struct TargetRows {
    entries: Vec<(Vec<u8>, Row)>,
    integer: Option<Box<IntegerTarget>>,
    candidates: usize,
    scan_actual: i64,
    filter_actual: i64,
}

impl TargetRows {
    fn next(&mut self, meter: &mut Meter) -> Result<Option<(Vec<u8>, Row)>> {
        if let Some(t) = self.integer.as_deref_mut() {
            let mut found = None;
            while t.scan.try_slot(|node, i| {
                meter.checkpoint()?;
                meter.charge(t.unit);
                meter.guard()?;
                self.candidates += 1;
                self.scan_actual += COSTS.storage_row_read;
                self.filter_actual += t.unit;
                let x = node.integer_at(i, t.column, t.ty);
                let lhs = match t.divisor {
                    Some(d) => x.map(|v| v % d),
                    None => x,
                };
                if t.test.passes(lhs) {
                    found = Some((node.key_at(i).into_owned(), node.row_at(i)?));
                }
                Ok(true)
            })? {
                if found.is_some() {
                    break;
                }
            }
            return Ok(found);
        }
        let Some(entry) = self.entries.get_mut(self.candidates) else {
            return Ok(None);
        };
        meter.checkpoint()?;
        meter.charge(COSTS.storage_row_read);
        self.scan_actual += COSTS.storage_row_read;
        self.filter_actual += COSTS.storage_row_read;
        self.candidates += 1;
        Ok(Some(std::mem::take(entry)))
    }

    fn matches(
        &mut self,
        filter: Option<&RExpr>,
        row: &Row,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<bool> {
        if self.integer.is_none()
            && let Some(f) = filter
        {
            let before = meter.accrued;
            let matched = f.eval_filter(row, env, meter)?;
            self.filter_actual += meter.accrued - before;
            return Ok(matched);
        }
        Ok(true)
    }

    // Consume the scan and release its read snapshot before phase two.
    fn finish(self, engine: &Engine, table: &str, filtered: bool, matched: usize) {
        if let Some(profile) = engine.explain_actual.borrow_mut().as_mut() {
            profile
                .record(format!("Scan {table}"), self.scan_actual)
                .scan(self.candidates);
            if filtered {
                profile
                    .record("Filter".to_string(), self.filter_actual)
                    .rows(self.candidates, matched);
            }
        }
    }
}

impl Engine {
    #[allow(clippy::too_many_arguments)]
    fn target_rows(
        &self,
        db: Option<&str>,
        table: &Table,
        fk: Option<&FkTarget>,
        filter: Option<&RExpr>,
        contradiction: bool,
        prefetch: bool,
        env: &EvalEnv,
        meter: &mut Meter,
        mask: &[bool],
    ) -> Result<TargetRows> {
        let before = meter.accrued;
        let mut integer = None;
        let batch = if let Some(target) = fk {
            self.fk_keyed_scan(&target.0, &table.name, mask)?
        } else {
            let plan = self.plan_mutation_scan(db, table, filter, contradiction);
            let store = self.relation_snap(db, &table.name).store(&table.name);
            if !prefetch
                && !plan.contradiction
                && plan.bound.is_none()
                && let Some(f) = filter
                && !store.any_spillable_touched(mask)
                && let Some(scan) = IntegerTarget::bind(store, f, env.params)
            {
                integer = Some(Box::new(scan));
                MutationScanBatch {
                    entries: Vec::new(),
                    pages: store.node_count(),
                    slabs: 0,
                    fetches: 0,
                }
            } else {
                self.execute_mutation_scan(
                    &plan,
                    &table.name,
                    filter,
                    env.params,
                    env,
                    meter,
                    mask,
                )?
            }
        };
        let block = crate::cost::fetch_block_cost(batch.pages, batch.slabs, batch.fetches);
        let scan_actual = meter.accrued - before + block;
        meter.charge(block);
        Ok(TargetRows {
            entries: batch.entries,
            integer,
            candidates: 0,
            scan_actual,
            filter_actual: scan_actual,
        })
    }

    fn insert_target_signature(
        &self,
        db_scope: Option<&str>,
        table_name: &str,
    ) -> Option<InsertTargetSignature> {
        let table = table_name.to_string();
        let snap = match db_scope {
            None => {
                if self.temp_read_snap().table_by_key(&table).is_some() {
                    return None;
                }
                self.read_snap()
            }
            Some("temp") => return None,
            Some("main") => self.read_snap(),
            Some(scope) => self.attach_read_snap(scope)?,
        };
        snap.table_by_key(&table)?;
        Some(InsertTargetSignature {
            core: self.core.as_ref().map(std::sync::Arc::downgrade),
            database: snap.estimator_identity.clone(),
            cat_gen: snap.cat_gen,
            table,
        })
    }

    /// Fill guard for explicit transactions: row writes preserve this signature, so the first
    /// INSERT in a long block may fill and later executions may hit. Any working catalog change
    /// makes the visible signature differ from this committed-base signature and cannot publish.
    fn committed_insert_target_signature(
        &self,
        db_scope: Option<&str>,
        table_name: &str,
    ) -> Option<InsertTargetSignature> {
        let table = table_name.to_string();
        let snap = match db_scope {
            None => {
                if self.temp_read_snap().table_by_key(&table).is_some() {
                    return None;
                }
                &self.committed
            }
            Some("temp") => return None,
            Some("main") => &self.committed,
            Some(scope) => self.attached_committed.get(scope)?.as_ref(),
        };
        snap.table_by_key(&table)?;
        Some(InsertTargetSignature {
            core: self.core.as_ref().map(std::sync::Arc::downgrade),
            database: snap.estimator_identity.clone(),
            cat_gen: snap.cat_gen,
            table,
        })
    }

    fn insert_target_signature_matches(
        &self,
        db_scope: Option<&str>,
        want: &InsertTargetSignature,
    ) -> bool {
        let Some(got) = self.insert_target_signature(db_scope, &want.table) else {
            return false;
        };
        let core_matches = match (&got.core, &want.core) {
            (Some(got), Some(want)) => std::sync::Weak::ptr_eq(got, want),
            (None, None) => true,
            _ => false,
        };
        core_matches
            && std::sync::Arc::ptr_eq(&got.database, &want.database)
            && got.cat_gen == want.cat_gen
            && got.table == want.table
    }

    /// Analyze and run an INSERT whose rows come from a `VALUES` list or a `SELECT`
    /// (spec/design/grammar.md §12 / §24). An optional column list names the target columns
    /// (unknown → 42703, duplicate → 42701); an unlisted column, or a `DEFAULT` keyword slot,
    /// takes the column's stored default, else NULL. Each value is type-checked (NULL into NOT
    /// NULL traps 23502; an integer outside the column type's range traps 22003 — CLAUDE.md §8);
    /// a duplicate primary key traps 23505. An INSERT is **two-phase / all-or-nothing**, mirroring
    /// UPDATE: every row is validated — including its storage key — before any row is inserted,
    /// so a mid-batch failure stores nothing. The two sources differ only in where the candidate
    /// rows come from and in cost: `VALUES` is zero (literals + constant defaults), `SELECT` is
    /// the embedded query's accrued cost. The `SELECT` source additionally validates output
    /// arity (42601) and per-column type assignability (42804) **up front**, before any row is
    /// produced — so both fire even over an empty source.
    pub(crate) fn execute_insert(
        &mut self,
        ins: Insert,
        params: &[Value],
        ctx: CteCtx,
    ) -> Result<Outcome> {
        // A writable-CTE child names its own target database (spec/design/error-fields.md §12).
        let db = ins.db.clone();
        self.execute_insert_cached(ins, params, ctx, None, false)
            .map_err(|e| self.stamp_database(db.as_deref(), e))
    }

    /// Type each bare `$N` select item of an INSERT's source query that PostgreSQL leaves unknown by
    /// its target column, as a VALUES slot is (spec/design/api.md §5). Noted before planning, so a
    /// use elsewhere in the query unifies with it. A discarded planning of the source finds the
    /// column of one standing between two stars; its error, if any, is the real planning's.
    fn note_insert_source_params<'a>(
        &'a self,
        source: &QueryExpr,
        columns: &[Column],
        provided: &[Option<usize>],
        arity: usize,
        bindings: &'a [&'a CteBinding],
        ptypes: &mut ParamTypes,
    ) -> Result<()> {
        let note = |items: WrittenItems, ptypes: &mut ParamTypes| -> Result<()> {
            for (i, col) in columns.iter().enumerate() {
                if let Some(n) = provided[i].and_then(|p| items.param(p)) {
                    let ct = self.read_snap().resolve_col_type(&col.ty);
                    ptypes.note_col((n as usize) - 1, Some(ct))?;
                }
            }
            Ok(())
        };
        let known = items_by_width(source, arity);
        let items = WrittenItems::unplanned(source, known.as_deref());
        note(items, ptypes)?;
        if items.has_param_between_stars() {
            let mut agg = AggCtx::Forbidden;
            let mark = mark_probe(&agg, ptypes);
            let probe = self.plan_query(source, None, bindings, ptypes);
            rewind_probe(&mut agg, ptypes, &mark);
            if let Ok(plan) = &probe {
                note(WrittenItems::planned(source, plan), ptypes)?;
            }
        }
        Ok(())
    }

    pub(crate) fn execute_insert_cached(
        &mut self,
        mut ins: Insert,
        params: &[Value],
        ctx: CteCtx,
        insert_cache: Option<&std::cell::RefCell<Option<CachedInsert>>>,
        allow_cache_fill: bool,
    ) -> Result<Outcome> {
        // The general path (a SELECT source, ON CONFLICT, or a write through a view) is planned
        // before the values are bound; a probe that read one restarts the statement with the values
        // visible (estimator.md §6.1). The plain-VALUES path opens its own on a plan-cache miss.
        let general = matches!(&ins.source, InsertSource::Query(_))
            || ins.on_conflict.is_some()
            || self
                .dml_target_view(ins.db.as_deref(), &ins.table)
                .ok()
                .flatten()
                .is_some();
        let mut planning = general.then(plan_params::begin);
        let retry = planning
            .as_ref()
            .is_some_and(plan_params::Planning::probing)
            .then(|| ins.clone());
        // A catalog relation is read-only (introspection.md §5): a DML target naming one is 42809,
        // checked by NAME before qualifier validation (the built-in resolves in every database).
        check_catalog_rel_write(&ins.table)?;
        // A write to a READ-ONLY host attachment is 25006 before any I/O — checked BEFORE the qualifier
        // existence gate so a read-only attachment refuses the write deterministically (§4).
        self.check_attachment_writable(ins.db.as_deref())?;
        // A write through an updatable view inserts into its base table (views.md §15); a view that
        // is not updatable is 55000. The rewritten statement takes the general path.
        let vw = self.rewrite_insert_target(&mut ins)?;
        self.host_literal_slots(&mut ins);
        // Slice 2 caches only a plain VALUES disposition. Writable-CTE children reach this method
        // without a cache slot; SELECT and ON CONFLICT retain the existing general path.
        if vw.is_none()
            && matches!(&ins.source, InsertSource::Values(_))
            && ins.on_conflict.is_none()
        {
            return self.execute_insert_values_cached(
                &ins,
                params,
                ctx,
                insert_cache,
                allow_cache_fill,
            );
        }
        let Insert {
            table,
            table_pos,
            db,
            alias,
            columns: col_list,
            column_pos,
            overriding,
            source,
            on_conflict,
            returning,
        } = ins;

        // Validate an optional database qualifier on the target (attached-databases.md §3).
        self.check_table_qualifier(db.as_deref(), &table)
            .map_err(|e| e.at_target(table_pos.0))?;
        // ON CONFLICT into a host attachment is a deferred narrowing this slice (attached-databases.md
        // §8): the conflict path resolves index stores UNSCOPED. A clean 0A000 before any planning.
        if on_conflict.is_some() && is_attachment_scope(db.as_deref()) {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "ON CONFLICT on an attached-database table is not supported yet",
            ));
        }

        let tdef = self.table_scoped(db.as_deref(), &table).ok_or_else(|| {
            EngineError::new(
                SqlState::UndefinedTable,
                format!("table does not exist: {table}"),
            )
            .at_target(table_pos.0)
        })?;
        // An INSERT through a view fills its columns from the view column defaults first
        // (views.md §16.1).
        let defaulted;
        let tdef = match vw.as_ref().filter(|v| !v.default_overrides.is_empty()) {
            Some(v) => {
                defaulted = self.table_with_view_defaults(tdef, v, overriding)?;
                &defaulted
            }
            None => tdef,
        };

        // Snapshot the catalog data each row is validated against, ending the `tdef`
        // borrow so phase 1 can read the store (dup-key check) and phase 2 can mutate it.
        let table_name = tdef.name.clone();
        let columns: Vec<Column> = tdef.columns.clone();
        // Refuse the write if any of this table's collated keys are version-skewed (slice 2d): a
        // maintained B-tree would mix two orderings (collation.md §12, XX002).
        self.ensure_collations_writable(&columns)?;
        // The key members in key order — one for a single-column PK, several for a
        // composite (constraints.md §3), empty for a no-PK (rowid) table. The full `Type` is
        // captured (not just a scalar) so a range PK member carries its element subtype into the
        // range-aware key codec (encoding.md §2.11).
        let pk: Vec<(usize, Type)> = tdef
            .pk_indices()
            .iter()
            .map(|&i| (i, tdef.columns[i].ty.clone()))
            .collect();
        // The CHECK constraints, resolved once per statement in evaluation (name) order;
        // `insert_rows` evaluates them per candidate row (constraints.md §4.4).
        let checks = self.resolve_checks(tdef)?;
        // The check-option checks of a write through a view (views.md §15.6), nearest the table
        // first; `insert_rows` evaluates them per candidate row after its UNIQUE checks.
        let mut view_checks = self.resolve_view_checks(tdef, vw.as_ref())?;
        // The columns' resolved `ColType`s (a scalar, or a composite resolved to its field tree),
        // for composite-aware materialization + store-coercion (spec/design/composite.md §4).
        let col_types: Vec<ColType> = self
            .store_scoped(db.as_deref(), &table)
            .col_types()
            .to_vec();
        let stmt_rng = self.session.statement_rng();

        // Resolve the optional column list once. `provided[i] = Some(p)` means table column i
        // takes value position `p` in each row; `None` means column i is omitted (its default,
        // else NULL). With no list it is the identity over all columns. `arity` is how many
        // values each row must carry (for a SELECT source, how many columns it must project).
        let n = columns.len();
        let has_list = col_list.is_some();
        let (mut provided, arity): (Vec<Option<usize>>, usize) = match &col_list {
            Some(names) => {
                let mut provided = vec![None; n];
                for (p, name) in names.iter().enumerate() {
                    let idx = columns
                        .iter()
                        .position(|c| c.name == *name)
                        .ok_or_else(|| {
                            EngineError::new(
                                SqlState::UndefinedColumn,
                                format!("column {name} of relation {table_name} does not exist"),
                            )
                            .with_position(column_pos.get(p).map_or(0, |pos| pos.0))
                        })?;
                    if provided[idx].is_some() {
                        return Err(EngineError::new(
                            SqlState::DuplicateColumn,
                            format!("column {} specified more than once", columns[idx].name),
                        ));
                    }
                    provided[idx] = Some(p);
                }
                (provided, names.len())
            }
            None => ((0..n).map(Some).collect(), n),
        };

        // IDENTITY column handling (spec/design/sequences.md §13). `OVERRIDING USER VALUE` discards
        // any supplied value for every identity column and uses its sequence instead — modeled by
        // treating the column as omitted (its `nextval` default applies). Apply it before the
        // GENERATED ALWAYS gate below so a User-overridden ALWAYS column needs no further check.
        if overriding == Some(Overriding::User) {
            for (i, col) in columns.iter().enumerate() {
                if col.identity.is_some() {
                    provided[i] = None;
                }
            }
        }
        // The EXPRESSION default of each column this INSERT can default, resolved once per
        // statement (constraints.md §2); applied per omitted column / `DEFAULT` slot, sharing one
        // per-statement `StmtRng`. A default the statement cannot apply is not resolved, so its host
        // function need not be registered (spec/design/extensibility.md §7.1.1).
        let value_rows = match &source {
            InsertSource::Values(rows) => rows.as_slice(),
            InsertSource::Query(_) => &[],
        };
        let default_exprs = self.resolve_default_exprs_for(
            tdef,
            Some(&insert_default_needs(&provided, value_rows)),
            &mut ParamTypes::default(),
        )?;
        // The GENERATED ALWAYS columns still explicitly targeted (and not OVERRIDING SYSTEM VALUE):
        // supplying a non-DEFAULT value to one is `428C9`. Collected as (column ordinal, value
        // position) so the source branches can enforce it (VALUES per-row, SELECT up-front).
        // A stored generated column joins them whatever the OVERRIDING clause
        // (generated-columns.md §3.1); the list is in column order, PostgreSQL's rewrite order.
        let always_targeted: Vec<(usize, usize)> = columns
            .iter()
            .enumerate()
            .filter_map(|(i, col)| match (col.identity, provided[i]) {
                (_, Some(p)) if col.generated.is_some() => Some((i, p)),
                (Some(IdentityKind::Always), Some(p)) if overriding != Some(Overriding::System) => {
                    Some((i, p))
                }
                _ => None,
            })
            .collect();

        match source {
            InsertSource::Values(rows_in) => {
                // A `$N` in a VALUES slot is typed as its TARGET COLUMN's type. Collect those
                // types across every row (a `$N` reused under two columns unifies; api.md §5),
                // checking each row's arity (42601) as it is visited, then bind the supplied
                // values up front so a bad bind fails before any store.
                let mut ptypes = ParamTypes::default();
                let mut value_exprs: ValueExprs = Vec::with_capacity(rows_in.len());
                for values in &rows_in {
                    if values.len() != arity {
                        return Err(EngineError::new(
                            SqlState::SyntaxError,
                            format!(
                                "INSERT row has {} values but {} {} expected for table {}",
                                values.len(),
                                arity,
                                if has_list {
                                    "target columns are"
                                } else {
                                    "columns are"
                                },
                                table_name,
                            ),
                        ));
                    }
                    for (i, col) in columns.iter().enumerate() {
                        if let Some(p) = provided[i] {
                            // A top-level `$N` takes its column's type, a scalar or a container
                            // (api.md §5).
                            if let Some(InsertValue::Param(nn)) = values.get(p) {
                                let ct = self.read_snap().resolve_col_type(&col.ty);
                                ptypes.note_col((*nn as usize) - 1, Some(ct))?;
                            }
                        }
                    }
                    value_exprs.push(self.resolve_insert_row_exprs(
                        values,
                        &columns,
                        &provided,
                        ctx.bindings,
                        &mut ptypes,
                    )?);
                }
                // GENERATED ALWAYS gate (sequences.md §13.3): an explicit (non-`DEFAULT`) value
                // targeting an ALWAYS identity column without `OVERRIDING SYSTEM VALUE` is `428C9`.
                // Statement-level — fires before any row is materialized; an all-`DEFAULT` column is
                // fine. Arity is validated above, so `values[p]` is in range.
                for &(i, p) in &always_targeted {
                    if rows_in
                        .iter()
                        .any(|values| !matches!(values[p], InsertValue::Default))
                    {
                        return Err(insert_targeted_error(&columns[i]));
                    }
                }
                // Resolve the RETURNING projection after the source (PostgreSQL's analysis
                // order) and before binding/execution — a 42703 here beats a would-be 23505
                // (grammar.md §32).
                let ret = match &returning {
                    Some(items) => Some(self.resolve_returning(
                        db.as_deref(),
                        &table,
                        items,
                        ReturningKind::insert(on_conflict.as_ref()),
                        ctx.bindings,
                        &mut ptypes,
                        vw.as_ref(),
                        alias.as_deref(),
                    )?),
                    None => None,
                };
                // Resolve the ON CONFLICT clause (its DO UPDATE SET/WHERE share this statement's
                // ptypes so a `$N` unifies) before binding (spec/design/upsert.md §2/§5).
                let mut conflict_plan = match &on_conflict {
                    Some(oc) => Some(self.resolve_on_conflict(
                        db.as_deref(),
                        &table,
                        oc,
                        alias.as_deref(),
                        vw.as_ref(),
                        &mut ptypes,
                    )?),
                    None => None,
                };
                let bound = plan_params::bind_part_params(params, ptypes, &self.input_zone())?;
                if planning.as_mut().is_some_and(|p| p.bind(&bound)) {
                    let retry = retry.expect("a probing boundary keeps its statement");
                    return plan_params::restart(&bound, || {
                        self.execute_insert_cached(retry, params, ctx, None, false)
                    });
                }

                // INSERT ... VALUES reads no rows; with only literal values and constant
                // defaults it evaluates no expression tree (leaves), so a plain fully-inline
                // insert still costs zero. An EXPRESSION default (`DEFAULT uuidv7()`) evaluates a
                // tree per application — `operator_eval` per node — the documented exception
                // (constraints.md §2, like CHECK). Other metered work: the disposition plan's
                // compression attempts for over-RECORD_MAX rows (value_compress) and the
                // RETURNING projection. The meter is created here (before materialization) so a
                // `DEFAULT`-keyword expression default charges it too.
                let mut meter = self.session.new_meter();
                // Uncorrelated subqueries in VALUES expression slots fold once, before any row is
                // materialized (cost.md §3) — a VALUES slot has no outer row to correlate with.
                self.fold_value_exprs(&mut value_exprs, &bound, ctx, &mut meter)?;

                // Materialize each row into its value-position-indexed candidates (length
                // `arity`, checked above), resolving each slot: a literal, a bound `$N`, or a
                // `DEFAULT` keyword → that column's default (a constant, or its expression
                // evaluated for this row through the shared `stmt_rng`). The shared `insert_rows`
                // then builds the declaration-order row, applies any OMITTED defaults, and
                // validates it.
                let use_single =
                    single_values_insert_eligible(rows_in.len(), conflict_plan.is_some());
                let mut single_values: Option<Vec<Value>> = None;
                let mut rows: Vec<Vec<Value>> =
                    Vec::with_capacity(if use_single { 0 } else { rows_in.len() });
                for (r, values) in rows_in.iter().enumerate() {
                    let mut rv = vec![Value::Null; arity];
                    for (i, col) in columns.iter().enumerate() {
                        if let Some(p) = provided[i] {
                            rv[p] = match &values[p] {
                                // DEFAULT at the top level → the column's default (constant or
                                // per-row expression). A `ROW(…)` / literal / `$N` slot is
                                // materialized against the column's resolved type (composite-aware).
                                InsertValue::Default => self.eval_default(
                                    col,
                                    default_exprs[i].as_ref(),
                                    &stmt_rng,
                                    &mut meter,
                                )?,
                                // A general expression → its resolved tree, evaluated for this row
                                // (metered); `insert_rows` then store-coerces the value.
                                InsertValue::Expr(_) => self.eval_value_expr(
                                    &value_exprs[r][p],
                                    &bound,
                                    &stmt_rng,
                                    ctx,
                                    &mut meter,
                                )?,
                                // A date-special string in a VALUES slot is LITERAL adaptation
                                // (date.md §6): 'epoch' is the constant 1970-01-01, and a
                                // clock-relative word ('today'/'now'/…) names the statement-clock
                                // day in the session zone, computed here through the shared
                                // stmt_rng — never a stored constant. An ordinary date string
                                // takes the normal materialize path (parse to a value);
                                // non-literal text DATA (INSERT … SELECT, a $N bind) stays strict —
                                // the specials are literal/cast syntax, not an assignment coercion.
                                InsertValue::Lit(Literal::Text(s), _) if matches!(&col_types[i], ColType::Host(u) if u.entry.clock_special(s)) =>
                                {
                                    let (offset_days, epoch) = crate::date::date_clock_special(s)
                                        .expect("guard matched a special");
                                    if epoch {
                                        Value::Date(0)
                                    } else {
                                        date_clock_value(self, &stmt_rng, &mut meter, offset_days)?
                                    }
                                }
                                other => materialize_insert_value(
                                    other,
                                    &col_types[i],
                                    &bound,
                                    &self.input_zone(),
                                )
                                .map_err(|e| locate_lit(other, assignment_hint(e)))?,
                            };
                        }
                    }
                    if use_single {
                        debug_assert!(single_values.is_none());
                        single_values = Some(rv);
                    } else {
                        rows.push(rv);
                    }
                }
                let mut ret_nodes = ret;
                if let Some((nodes, _, _)) = &mut ret_nodes {
                    // Uncorrelated subqueries in the RETURNING list fold once (cost.md §3),
                    // reading the pre-statement snapshot (grammar.md §32). They see the statement's
                    // CTE bindings (writable-cte.md) via `ctx`.
                    for node in nodes {
                        self.fold_uncorrelated_in_rexpr(node, &bound, ctx, &mut meter.accrued)?;
                    }
                }
                self.fold_conflict_plan(&mut conflict_plan, &bound, &mut meter.accrued)?;
                // A check option's uncorrelated subqueries fold once too (views.md §15.6).
                for (_, check) in &mut view_checks {
                    self.fold_uncorrelated_in_rexpr(check, &bound, ctx, &mut meter.accrued)?;
                }
                let returning_nodes = ret_nodes.as_ref().map(|(nodes, _, _)| nodes.as_slice());
                let (affected, returned) = match single_values {
                    Some(values) => (1, {
                        // The target's resolved indexes and per-column collations, as the cached
                        // VALUES plan and `run_insert_rows` resolve them.
                        let rindexes = match self.table_scoped(db.as_deref(), &table) {
                            Some(t) => self.resolve_table_indexes(t)?,
                            None => Vec::new(),
                        };
                        let colls = self.column_collations(&columns);
                        self.insert_one(
                            &table,
                            db.as_deref(),
                            &columns,
                            &pk,
                            &checks,
                            &view_checks,
                            &default_exprs,
                            &rindexes,
                            &colls,
                            &col_types,
                            &stmt_rng,
                            &provided,
                            values,
                            returning_nodes,
                            &bound,
                            ctx,
                            &mut meter,
                        )
                        .map_err(|e| locate_value_slot(&rows_in, e))?
                    }),
                    None => self
                        .run_insert_rows(
                            &table,
                            db.as_deref(),
                            &columns,
                            &pk,
                            &checks,
                            &view_checks,
                            &default_exprs,
                            &stmt_rng,
                            &provided,
                            rows,
                            conflict_plan.as_ref(),
                            returning_nodes,
                            &bound,
                            ctx,
                            &mut meter,
                        )
                        .map_err(|e| locate_value_slot(&rows_in, e))?,
                };
                if affected > 0 {
                    self.mark_estimator_mutation(db.as_deref(), &table);
                }
                Ok(match (ret_nodes, returned) {
                    (Some((_, names, types)), Some(rows)) => Outcome::Query {
                        column_names: names,
                        column_types: types,
                        rows,
                        cost: meter.accrued,
                    },
                    _ => Outcome::Statement {
                        cost: meter.accrued,
                        rows_affected: Some(affected),
                    },
                })
            }
            InsertSource::Query(source) => {
                // GENERATED ALWAYS gate (sequences.md §13.3): a SELECT projection always supplies an
                // explicit value, so targeting an ALWAYS identity column without `OVERRIDING SYSTEM
                // VALUE` is `428C9` — raised up front (PG raises it at rewrite), firing even over a
                // zero-row source.
                if let Some(&(i, _)) = always_targeted.first() {
                    return Err(insert_targeted_error(&columns[i]));
                }
                // Plan the source query, then resolve the RETURNING projection (PostgreSQL's
                // analysis order — both precede any execution), threading ONE ParamTypes so a
                // `$N` shared by the source and the RETURNING list unifies statement-wide
                // (api.md §5). The source returns OWNED rows, so the `&mut self` borrow ends
                // before phase 2 mutates the store (a self-insert reads the pre-insert
                // snapshot — §24).
                let mut ptypes = ParamTypes::default();
                // The source query (and the RETURNING sublinks) see the statement's CTE bindings
                // (writable-cte.md) — the move-rows idiom INSERTs a SELECT over a CTE buffer.
                // A set-operation source is planned by the same set-op planner as a top-level query
                // (grammar.md §24/§25); its unified column types are what the assignability gate
                // below sees.
                self.note_insert_source_params(
                    &source,
                    &columns,
                    &provided,
                    arity,
                    ctx.bindings,
                    &mut ptypes,
                )?;
                let mut plan = self.plan_query(&source, None, ctx.bindings, &mut ptypes)?;
                let items = WrittenItems::planned(&source, &plan);
                // A bare string literal that adapts to its string-native target column converts
                // when the statement is analyzed, as PostgreSQL's does: a malformed one raises its
                // input error at the literal before the source runs, even over a zero-row source
                // (grammar.md §24).
                for (i, col) in columns.iter().enumerate() {
                    if let Type::Host(h) = &col.ty {
                        // A host column reads the literal by its type's input now, as a built-in
                        // string-native column does (layout-classes.md §13.1).
                        if let Some(e) = h.entry.as_ref().filter(|e| e.unavailable.is_none())
                            && e.select_literal_adapts()
                            && let Some((text, loc)) =
                                provided[i].and_then(|p| items.string_literal(p))
                        {
                            store_host(
                                Value::Text(text.to_string()),
                                e,
                                false,
                                &col.name,
                                Some(&self.input_zone()),
                            )
                            .map_err(|e| e.with_position(loc))?;
                        }
                        continue;
                    }
                    let Type::Scalar(st) = col.ty else { continue };
                    if !super::string_literal_adapts_to(st) {
                        continue;
                    }
                    if let Some((text, loc)) = provided[i].and_then(|p| items.string_literal(p)) {
                        store_value(
                            Value::Text(text.to_string()),
                            st,
                            Typmod::of_column(col),
                            false,
                            &col.name,
                            &self.input_zone(),
                        )
                        .map_err(|e| e.with_position(loc))?;
                    }
                }
                let ret = match &returning {
                    Some(items) => Some(self.resolve_returning(
                        db.as_deref(),
                        &table,
                        items,
                        ReturningKind::insert(on_conflict.as_ref()),
                        ctx.bindings,
                        &mut ptypes,
                        vw.as_ref(),
                        alias.as_deref(),
                    )?),
                    None => None,
                };
                let mut conflict_plan = match &on_conflict {
                    Some(oc) => Some(self.resolve_on_conflict(
                        db.as_deref(),
                        &table,
                        oc,
                        alias.as_deref(),
                        vw.as_ref(),
                        &mut ptypes,
                    )?),
                    None => None,
                };
                let bound = plan_params::bind_part_params(params, ptypes, &self.input_zone())?;
                if planning.as_mut().is_some_and(|p| p.bind(&bound)) {
                    let retry = retry.expect("a probing boundary keeps its statement");
                    return plan_params::restart(&bound, || {
                        self.execute_insert_cached(retry, params, ctx, None, false)
                    });
                }
                let mut meter = self.session.new_meter();
                self.fold_uncorrelated_in_plan(&mut plan, &bound, ctx, &mut meter.accrued)?;
                self.fold_conflict_plan(&mut conflict_plan, &bound, &mut meter.accrued)?;
                let mut ret_nodes = ret;
                if let Some((nodes, _, _)) = &mut ret_nodes {
                    for node in nodes {
                        self.fold_uncorrelated_in_rexpr(node, &bound, ctx, &mut meter.accrued)?;
                    }
                }
                for (_, check) in &mut view_checks {
                    self.fold_uncorrelated_in_rexpr(check, &bound, ctx, &mut meter.accrued)?;
                }
                let mut q = self.exec_query_plan(&plan, &[], &bound, ctx)?;

                // Arity: the SELECT's output column count must match the target — checked before
                // any row is produced, so it fires even when the source returns zero rows.
                if q.column_names.len() != arity {
                    return Err(EngineError::new(
                        SqlState::SyntaxError,
                        format!(
                            "INSERT into table {} has {} target {} but SELECT produces {}",
                            table_name,
                            arity,
                            if arity == 1 { "column" } else { "columns" },
                            q.column_names.len(),
                        ),
                    ));
                }

                // Type-assignability, the up-front PostgreSQL gate (§24): each projected
                // column's TYPE must be assignable to its target column. Fires even at zero rows
                // (this is the difference from per-row checking). The per-row `store_value` in
                // `insert_rows` then still range-checks values (22003) and enforces NOT NULL.
                let items = WrittenItems::planned(&source, &plan);
                let mut store_casts = Vec::new();
                for (i, col) in columns.iter().enumerate() {
                    if let Some(p) = provided[i] {
                        match &col.ty {
                            Type::Scalar(s) => {
                                // A host source stores through a registered assignment (or
                                // implicit) cast (host-types.md §5.2), applied per row below; the
                                // store then coerces it to the column's type modifier.
                                if let Some(c) = host_store_cast(
                                    self.host_registry(),
                                    &q.column_types[p],
                                    &resolved_type_of(*s),
                                ) {
                                    store_casts.push((p, c));
                                    continue;
                                }
                                let literal_adapts =
                                    matches!(q.column_types[p], ResolvedType::Text)
                                        && super::string_literal_adapts_to(*s)
                                        && items.is_string_literal(p);
                                if !q.column_types[p].assignable_to(*s) && !literal_adapts {
                                    return Err(assignment_error(format!(
                                        "column {} is of type {} but expression is of type {}",
                                        col.name,
                                        col.ty.canonical_name(),
                                        q.column_types[p].type_name(),
                                    ))
                                    .with_position(items.location(p).0));
                                }
                            }
                            // A container column takes a source column of exactly its own type, or an
                            // untyped NULL — the container assignment rule UPDATE and an INSERT VALUES
                            // expression share (array.md §4, ranges.md §4, composite.md §12). An
                            // anonymous record column (a projected ROW(…)) is a source column, not
                            // a constructor whose fields could coerce — PostgreSQL's "cannot cast
                            // type record to addr" (42846).
                            // An enum column also takes a bare string literal, read by `enum_in`
                            // per row (spec/design/enum.md §2).
                            Type::Enum(_) | Type::Host(_) => {
                                let src = &q.column_types[p];
                                // A host source of another type stores through a registered
                                // assignment (or implicit) cast (host-types.md §5.2), applied per
                                // row below.
                                if let Some(c) = host_store_cast(
                                    self.host_registry(),
                                    src,
                                    &resolved_type_of_col(&col.ty, self),
                                ) {
                                    store_casts.push((p, c));
                                    continue;
                                }
                                // An inline built-in (json, jsonb, jsonpath) takes a bare literal
                                // as text, 42804, as its scalar did (grammar.md §24).
                                let literal = matches!(src, ResolvedType::Text)
                                    && !matches!(&col.ty, Type::Host(h)
                                        if h.entry.as_ref().is_some_and(|e| !e.select_literal_adapts()))
                                    && items.is_string_literal(p);
                                let col_rt = resolved_type_of_col(&col.ty, self);
                                if !matches!(src, ResolvedType::Null)
                                    && !literal
                                    && *src != col_rt
                                    && !super::host_resolve::inline_assignable(src, &col_rt)
                                {
                                    let err = assignment_error(format!(
                                        "column {} is of type {} but expression is of type {}",
                                        col.name,
                                        col.ty.canonical_name(),
                                        src.type_name(),
                                    ));
                                    if col.ty.is_host() {
                                        // Located at the source column, as a built-in column's
                                        // mismatch is (layout-classes.md §13.1).
                                        return Err(err.with_position(items.location(p).0));
                                    }
                                    return Err(err);
                                }
                            }
                            Type::Composite(_)
                            | Type::Array(_)
                            | Type::Range(_)
                            | Type::Record(_) => {
                                let src = &q.column_types[p];
                                if matches!(src, ResolvedType::Composite(c) if c.name.is_none()) {
                                    return Err(record_cast_error(&col.ty.canonical_name(), "")
                                        .with_position(items.location(p).0));
                                }
                                // A numeric array assigns element by element
                                // (container_assignable).
                                let col_rt = resolved_type_of_col(&col.ty, self);
                                if !matches!(src, ResolvedType::Null)
                                    && *src != col_rt
                                    && !(matches!(col.ty, Type::Array(_))
                                        && super::eval_ops::container_assignable(src, &col_rt))
                                {
                                    return Err(assignment_error(format!(
                                        "column {} is of type {} but expression is of type {}",
                                        col.name,
                                        col.ty.canonical_name(),
                                        src.type_name(),
                                    )));
                                }
                            }
                        }
                    }
                }

                // Cost = the embedded SELECT's accrued cost (§24) plus the disposition plan's
                // compression attempts for over-RECORD_MAX rows (value_compress, cost.md §3)
                // plus the RETURNING projection; storing the rows themselves stays unmetered.
                // One meter keeps one ceiling over the whole statement.
                meter.charge_nested(q.cost);
                apply_host_store_casts(self, &store_casts, &mut q.rows, &mut meter)?;
                let (affected, returned) = self.run_insert_rows(
                    &table,
                    db.as_deref(),
                    &columns,
                    &pk,
                    &checks,
                    &view_checks,
                    &default_exprs,
                    &stmt_rng,
                    &provided,
                    q.rows,
                    conflict_plan.as_ref(),
                    ret_nodes.as_ref().map(|(nodes, _, _)| nodes.as_slice()),
                    &bound,
                    ctx,
                    &mut meter,
                )?;
                if affected > 0 {
                    self.mark_estimator_mutation(db.as_deref(), &table);
                }
                Ok(match (ret_nodes, returned) {
                    (Some((_, names, types)), Some(rows)) => Outcome::Query {
                        column_names: names,
                        column_types: types,
                        rows,
                        cost: meter.accrued,
                    },
                    _ => Outcome::Statement {
                        cost: meter.accrued,
                        rows_affected: Some(affected),
                    },
                })
            }
        }
    }

    /// Make each literal slot of a `VALUES` row that targets a host-type column, other than a string
    /// literal (the type's input reads it) or NULL, a general-expression slot when the registry
    /// stores a non-host value into that type: the literal then types as it does in any expression
    /// and stores through a registered assignment or implicit cast, as the same value from
    /// `INSERT … SELECT` does (host-types.md §5.2). Without such a cast the slot stays a literal,
    /// stored as a built-in column stores one (layout-classes.md §13.1). Idempotent.
    fn host_literal_slots(&self, ins: &mut Insert) {
        let Some(table) = self.table_scoped(ins.db.as_deref(), &ins.table) else {
            return;
        };
        let InsertSource::Values(rows) = &mut ins.source else {
            return;
        };
        // Only a host column whose type some registered assignment or implicit cast stores a
        // non-host value into; without one the slot stays a literal, stored as a built-in column
        // stores one (layout-classes.md §13.1).
        let hosts = &self.host_registry().hosts;
        let converts = |c: &Column| match &c.ty {
            Type::Host(h) => h
                .entry
                .as_ref()
                .is_some_and(|e| hosts.stores_non_host_into(e)),
            _ => false,
        };
        let host_at: Vec<bool> = match &ins.columns {
            Some(names) => names
                .iter()
                .map(|n| {
                    table
                        .columns
                        .iter()
                        .find(|c| c.name == *n)
                        .is_some_and(converts)
                })
                .collect(),
            None => table.columns.iter().map(converts).collect(),
        };
        if !host_at.contains(&true) {
            return;
        }
        for row in rows.iter_mut() {
            for (p, v) in row.iter_mut().enumerate() {
                if !host_at.get(p).copied().unwrap_or(false) {
                    continue;
                }
                if let InsertValue::Lit(lit, pos) = v
                    && !matches!(lit, Literal::Null | Literal::Text(_))
                {
                    *v = InsertValue::Expr(Box::new(Expr::Literal(lit.clone(), *pos)));
                }
            }
        }
    }

    /// Resolve one `VALUES` row's general-expression slots (spec/design/grammar.md §16), in value
    /// position order, against a column-less scope that admits subqueries and sees the statement's
    /// CTE bindings. Each expression takes its target column's type as the literal hint and must
    /// be storable there: a scalar column requires an assignable type (42804, the INSERT … SELECT
    /// gate); a range/array/composite column shares UPDATE's container rule (a `ROW(…)` coerces
    /// field-by-field to a composite column's type — composite.md §12). A slot discarded by
    /// `OVERRIDING USER VALUE` is not resolved. Returns an empty vec
    /// for a row with no expression slot.
    fn resolve_insert_row_exprs(
        &self,
        values: &[InsertValue],
        columns: &[Column],
        provided: &[Option<usize>],
        ctes: &[&CteBinding],
        ptypes: &mut ParamTypes,
    ) -> Result<Vec<Option<RExpr>>> {
        if !values.iter().any(|v| matches!(v, InsertValue::Expr(_))) {
            return Ok(Vec::new());
        }
        let mut scope = Scope::empty(self);
        scope.allow_subquery = true;
        scope.ctes = ctes;
        let mut column_at: Vec<Option<usize>> = vec![None; values.len()];
        for (i, p) in provided.iter().enumerate() {
            if let Some(p) = p {
                column_at[*p] = Some(i);
            }
        }
        let mut out: Vec<Option<RExpr>> = (0..values.len()).map(|_| None).collect();
        for (p, value) in values.iter().enumerate() {
            let (InsertValue::Expr(e), Some(i)) = (value, column_at[p]) else {
                continue;
            };
            let col = &columns[i];
            let node = match &col.ty {
                Type::Scalar(target) => {
                    let (node, ty) =
                        resolve(&scope, e, Some(*target), &mut AggCtx::Forbidden, ptypes)?;
                    let (node, ty) = narrow_assigned_const(node, ty, *target, e)?;
                    // A host value stores through a registered assignment or implicit cast
                    // (host-types.md §5.2).
                    let (node, ty) =
                        host_assign_to_scalar(&scope, node, ty, *target, Some(&mut *ptypes));
                    if !ty.assignable_to(*target) {
                        return Err(assignment_error(format!(
                            "column {} is of type {} but expression is of type {}",
                            col.name,
                            col.ty.canonical_name(),
                            ty.type_name(),
                        ))
                        .with_position(e.location().0));
                    }
                    // A VALUES slot folds like any other expression (planner.md §3.7).
                    let mut node = node;
                    fold::fold_constants(self, &mut node);
                    node
                }
                Type::Range(_)
                | Type::Array(_)
                | Type::Composite(_)
                | Type::Record(_)
                | Type::Enum(_)
                | Type::Host(_) => {
                    resolve_container_assign(&scope, col, e, &mut AggCtx::Forbidden, ptypes)?
                }
            };
            out[p] = Some(node);
        }
        Ok(out)
    }

    /// Fold the uncorrelated subqueries of every resolved `VALUES` expression once, in row-major
    /// value-position order (cost.md §3). A VALUES slot has no outer row, so every subquery folds.
    fn fold_value_exprs(
        &self,
        value_exprs: &mut ValueExprs,
        bound: &[Value],
        ctx: CteCtx,
        meter: &mut Meter,
    ) -> Result<()> {
        for node in value_exprs.iter_mut().flatten().flatten() {
            self.fold_uncorrelated_in_rexpr(node, bound, ctx, &mut meter.accrued)?;
        }
        Ok(())
    }

    /// Evaluate one resolved `VALUES` expression slot for its row: a ceiling guard, then the
    /// metered tree over the empty row (cost.md §3, like an expression default).
    fn eval_value_expr(
        &self,
        node: &Option<RExpr>,
        params: &[Value],
        rng: &crate::seam::StmtRng,
        ctes: CteCtx,
        meter: &mut Meter,
    ) -> Result<Value> {
        let node = node
            .as_ref()
            .expect("every VALUES expression slot is resolved before materialization");
        meter.checkpoint()?;
        let env = EvalEnv {
            exec: self,
            params,
            outer: &[],
            rng,
            ctes,
            host_batch: None,
        };
        node.eval(&[], &env, meter)
    }

    fn execute_insert_values_cached(
        &mut self,
        ins: &Insert,
        params: &[Value],
        ctx: CteCtx,
        insert_cache: Option<&std::cell::RefCell<Option<CachedInsert>>>,
        allow_cache_fill: bool,
    ) -> Result<Outcome> {
        check_catalog_rel_write(&ins.table)?;
        self.check_attachment_writable(ins.db.as_deref())?;
        self.check_table_qualifier(ins.db.as_deref(), &ins.table)
            .map_err(|e| e.at_target(ins.table_pos.0))?;

        if let Some(cell) = insert_cache {
            let hit = {
                let cached = cell.borrow();
                cached
                    .as_ref()
                    .filter(|cached| {
                        self.insert_target_signature_matches(ins.db.as_deref(), &cached.signature)
                    })
                    .map(|cached| std::rc::Rc::clone(&cached.plan))
            };
            if let Some(plan) = hit {
                self.ensure_collations_writable(&plan.table.columns)?;
                return self.execute_insert_values_plan(ins, params, ctx, &plan);
            }
        }

        // A value slot's subquery is planned during resolution, so a miss opens a plan→bind
        // boundary (estimator.md §6.1): a probe that read a parameter's value restarts the statement
        // with the values visible. A plan with no subquery is cacheable and reads no value, so it
        // leaves the boundary before executing.
        let mut planning = plan_params::begin();
        let plan = self.resolve_insert_values_plan(ins, ctx)?;
        if !plan.cacheable {
            let bound = self.bind_insert_values_params(params, &plan)?;
            if planning.bind(&bound) {
                return plan_params::restart(&bound, || {
                    self.execute_insert_values_cached(ins, params, ctx, None, false)
                });
            }
            return self.execute_insert_values_uncached(ins, bound, ctx, plan);
        }
        drop(planning);
        let signature = self.insert_target_signature(ins.db.as_deref(), &ins.table);
        let committed_signature =
            self.committed_insert_target_signature(ins.db.as_deref(), &ins.table);
        let out = self.execute_insert_values_plan(ins, params, ctx, &plan)?;
        if let (Some(cell), Some(signature), Some(committed_signature)) =
            (insert_cache, signature, committed_signature)
        {
            let schema_is_committed = {
                let core_matches = match (&signature.core, &committed_signature.core) {
                    (Some(a), Some(b)) => std::sync::Weak::ptr_eq(a, b),
                    (None, None) => true,
                    _ => false,
                };
                core_matches
                    && std::sync::Arc::ptr_eq(&signature.database, &committed_signature.database)
                    && signature.cat_gen == committed_signature.cat_gen
                    && signature.table == committed_signature.table
            };
            if allow_cache_fill && plan.cacheable && schema_is_committed {
                cell.borrow_mut().replace(CachedInsert {
                    signature: committed_signature,
                    plan: std::rc::Rc::new(plan),
                });
            }
        }
        Ok(out)
    }

    fn resolve_insert_values_plan(&self, ins: &Insert, ctx: CteCtx) -> Result<InsertValuesPlan> {
        let tdef = self
            .table_scoped(ins.db.as_deref(), &ins.table)
            .ok_or_else(|| {
                EngineError::new(
                    SqlState::UndefinedTable,
                    format!("table does not exist: {}", ins.table),
                )
                .at_target(ins.table_pos.0)
            })?;
        let table = tdef.clone();
        self.ensure_collations_writable(&table.columns)?;
        let col_types = self
            .store_scoped(ins.db.as_deref(), &ins.table)
            .col_types()
            .to_vec();
        let mut ptypes = ParamTypes::default();
        let checks = self.resolve_checks_with_params(&table, &mut ptypes)?;
        let colls = self.column_collations(&table.columns);
        let pk = table
            .pk_indices()
            .iter()
            .map(|&i| (i, table.columns[i].ty.clone()))
            .collect();

        let n = table.columns.len();
        let has_list = ins.columns.is_some();
        let (mut provided, arity): (Vec<Option<usize>>, usize) = match &ins.columns {
            Some(names) => {
                let mut provided = vec![None; n];
                for (p, name) in names.iter().enumerate() {
                    let idx = table
                        .columns
                        .iter()
                        .position(|c| c.name == *name)
                        .ok_or_else(|| {
                            EngineError::new(
                                SqlState::UndefinedColumn,
                                format!("column {name} of relation {} does not exist", table.name),
                            )
                            .with_position(ins.column_pos.get(p).map_or(0, |pos| pos.0))
                        })?;
                    if provided[idx].is_some() {
                        return Err(EngineError::new(
                            SqlState::DuplicateColumn,
                            format!(
                                "column {} specified more than once",
                                table.columns[idx].name
                            ),
                        ));
                    }
                    provided[idx] = Some(p);
                }
                (provided, names.len())
            }
            None => ((0..n).map(Some).collect(), n),
        };
        if ins.overriding == Some(Overriding::User) {
            for (i, col) in table.columns.iter().enumerate() {
                if col.identity.is_some() {
                    provided[i] = None;
                }
            }
        }
        let InsertSource::Values(rows) = &ins.source else {
            unreachable!("plain VALUES cache called for a SELECT source")
        };
        // Only the defaults this INSERT can apply (spec/design/extensibility.md §7.1.1), then the
        // indexes — the same check → default → index resolution order the general path follows.
        let default_exprs = self.resolve_default_exprs_for(
            &table,
            Some(&insert_default_needs(&provided, rows)),
            &mut ptypes,
        )?;
        let rindexes = self.resolve_table_indexes_with_params(&table, &mut ptypes)?;
        let always_targeted: Vec<InsertAlwaysTarget> = table
            .columns
            .iter()
            .enumerate()
            .filter_map(|(i, col)| match (col.identity, provided[i]) {
                (_, Some(p)) if col.generated.is_some() => {
                    Some(InsertAlwaysTarget { col: i, pos: p })
                }
                (Some(IdentityKind::Always), Some(p))
                    if ins.overriding != Some(Overriding::System) =>
                {
                    Some(InsertAlwaysTarget { col: i, pos: p })
                }
                _ => None,
            })
            .collect();
        let mut value_exprs: ValueExprs = Vec::with_capacity(rows.len());
        for values in rows {
            if values.len() != arity {
                return Err(EngineError::new(
                    SqlState::SyntaxError,
                    format!(
                        "INSERT row has {} values but {} {} expected for table {}",
                        values.len(),
                        arity,
                        if has_list {
                            "target columns are"
                        } else {
                            "columns are"
                        },
                        table.name,
                    ),
                ));
            }
            for (i, col) in table.columns.iter().enumerate() {
                if let Some(p) = provided[i] {
                    // A top-level `$N` takes its column's type, a scalar or a container (api.md §5).
                    if let Some(InsertValue::Param(nn)) = values.get(p) {
                        let ct = self.read_snap().resolve_col_type(&col.ty);
                        ptypes.note_col((*nn as usize) - 1, Some(ct))?;
                    }
                }
            }
            value_exprs.push(self.resolve_insert_row_exprs(
                values,
                &table.columns,
                &provided,
                ctx.bindings,
                &mut ptypes,
            )?);
        }
        for target in &always_targeted {
            if rows
                .iter()
                .any(|values| !matches!(values[target.pos], InsertValue::Default))
            {
                return Err(insert_targeted_error(&table.columns[target.col]));
            }
        }
        let returning = match &ins.returning {
            Some(items) => Some(self.resolve_returning(
                ins.db.as_deref(),
                &ins.table,
                items,
                ReturningKind::insert(ins.on_conflict.as_ref()),
                ctx.bindings,
                &mut ptypes,
                None,
                ins.alias.as_deref(),
            )?),
            None => None,
        };
        let cacheable = !ptypes.uncacheable;
        let (param_types, part_types) = if plan_params::part_params_active() {
            (Vec::new(), Some(std::mem::take(&mut ptypes.types)))
        } else {
            (ptypes.finalize()?, None)
        };
        Ok(InsertValuesPlan {
            table,
            col_types,
            pk,
            checks,
            default_exprs,
            rindexes,
            colls,
            provided,
            arity,
            value_exprs,
            returning,
            param_types,
            part_types,
            cacheable,
        })
    }

    /// Binds a VALUES plan's parameters — through the statement-wide state for a WITH part.
    fn bind_insert_values_params(
        &self,
        params: &[Value],
        plan: &InsertValuesPlan,
    ) -> Result<Vec<Value>> {
        if let Some(types) = &plan.part_types {
            let ptypes = ParamTypes {
                types: types.clone(),
                uncacheable: !plan.cacheable,
                ..ParamTypes::default()
            };
            if let Some(r) = plan_params::take_part_params(&ptypes) {
                return r;
            }
        }
        bind_params(params, &plan.param_types, &self.input_zone())
    }

    fn execute_insert_values_uncached(
        &mut self,
        ins: &Insert,
        bound: Vec<Value>,
        ctx: CteCtx,
        mut plan: InsertValuesPlan,
    ) -> Result<Outcome> {
        let mut meter = self.session.new_meter();
        self.fold_value_exprs(&mut plan.value_exprs, &bound, ctx, &mut meter)?;
        // The RETURNING sublinks fold after the rows materialize (below), so a VALUES evaluation
        // error precedes a RETURNING subquery's — the general path's (and PostgreSQL's) order.
        let returning = plan
            .returning
            .as_mut()
            .map(|(nodes, _, _)| std::mem::take(nodes));
        self.execute_insert_values_plan_with_bound(ins, &bound, ctx, &plan, meter, returning)
    }

    fn execute_insert_values_plan(
        &mut self,
        ins: &Insert,
        params: &[Value],
        ctx: CteCtx,
        plan: &InsertValuesPlan,
    ) -> Result<Outcome> {
        let bound = self.bind_insert_values_params(params, &plan)?;
        let meter = self.session.new_meter();
        self.execute_insert_values_plan_with_bound(ins, &bound, ctx, plan, meter, None)
    }

    fn execute_insert_values_plan_with_bound(
        &mut self,
        ins: &Insert,
        bound: &[Value],
        ctx: CteCtx,
        plan: &InsertValuesPlan,
        mut meter: Meter,
        unfolded_returning: Option<Vec<RExpr>>,
    ) -> Result<Outcome> {
        let InsertSource::Values(rows_in) = &ins.source else {
            unreachable!("plain VALUES cache called for a SELECT source")
        };
        let stmt_rng = self.session.statement_rng();
        let use_single = rows_in.len() == 1;
        let mut single_values: Option<Vec<Value>> = None;
        let mut rows: Vec<Vec<Value>> =
            Vec::with_capacity(if use_single { 0 } else { rows_in.len() });
        for (r, values) in rows_in.iter().enumerate() {
            let mut rv = vec![Value::Null; plan.arity];
            for (i, col) in plan.table.columns.iter().enumerate() {
                if let Some(p) = plan.provided[i] {
                    rv[p] = match &values[p] {
                        InsertValue::Default => self.eval_default(
                            col,
                            plan.default_exprs[i].as_ref(),
                            &stmt_rng,
                            &mut meter,
                        )?,
                        InsertValue::Expr(_) => self.eval_value_expr(
                            &plan.value_exprs[r][p],
                            bound,
                            &stmt_rng,
                            ctx,
                            &mut meter,
                        )?,
                        InsertValue::Lit(Literal::Text(s), _) if matches!(&plan.col_types[i], ColType::Host(u) if u.entry.clock_special(s)) =>
                        {
                            let (offset_days, epoch) = crate::date::date_clock_special(s)
                                .expect("guard matched a special");
                            if epoch {
                                Value::Date(0)
                            } else {
                                date_clock_value(self, &stmt_rng, &mut meter, offset_days)?
                            }
                        }
                        other => materialize_insert_value(
                            other,
                            &plan.col_types[i],
                            bound,
                            &self.input_zone(),
                        )
                        .map_err(|e| locate_lit(other, assignment_hint(e)))?,
                    };
                }
            }
            if use_single {
                single_values = Some(rv);
            } else {
                rows.push(rv);
            }
        }
        // An uncached plan's RETURNING nodes arrive unfolded: their uncorrelated subqueries fold
        // once here, after every row materialized. A cached plan's RETURNING has no subquery.
        let mut late_returning = unfolded_returning;
        if let Some(nodes) = &mut late_returning {
            for node in nodes {
                self.fold_uncorrelated_in_rexpr(node, bound, ctx, &mut meter.accrued)?;
            }
        }
        let returning = match &late_returning {
            Some(nodes) => Some(nodes.as_slice()),
            None => plan
                .returning
                .as_ref()
                .map(|(nodes, _, _)| nodes.as_slice()),
        };
        let (affected, returned) = match single_values {
            Some(values) => (
                1,
                self.insert_one(
                    &plan.table.name,
                    ins.db.as_deref(),
                    &plan.table.columns,
                    &plan.pk,
                    &plan.checks,
                    &[],
                    &plan.default_exprs,
                    &plan.rindexes,
                    &plan.colls,
                    &plan.col_types,
                    &stmt_rng,
                    &plan.provided,
                    values,
                    returning,
                    bound,
                    ctx,
                    &mut meter,
                )
                .map_err(|e| locate_value_slot(rows_in, e))?,
            ),
            None => {
                let returned = self
                    .insert_rows(
                        &plan.table.name,
                        ins.db.as_deref(),
                        &plan.table.columns,
                        &plan.pk,
                        &plan.checks,
                        &[],
                        &plan.default_exprs,
                        &plan.rindexes,
                        &plan.colls,
                        &plan.col_types,
                        &stmt_rng,
                        &plan.provided,
                        rows,
                        returning,
                        bound,
                        ctx,
                        &mut meter,
                    )
                    .map_err(|e| locate_value_slot(rows_in, e))?;
                (rows_in.len() as i64, returned)
            }
        };
        if affected > 0 {
            self.mark_estimator_mutation(ins.db.as_deref(), &ins.table);
        }
        Ok(match (&plan.returning, returned) {
            (Some((_, names, types)), Some(rows)) => Outcome::Query {
                column_names: names.clone(),
                column_types: types.clone(),
                rows,
                cost: meter.accrued,
            },
            _ => Outcome::Statement {
                cost: meter.accrued,
                rows_affected: Some(affected),
            },
        })
    }

    /// Phase 1 + phase 2 of an INSERT, shared by the `VALUES` and `SELECT` sources. Each element
    /// of `rows` is one row's candidate values indexed by VALUE POSITION `p` (length `arity`);
    /// the declaration-order stored row is built via `provided` (an omitted column takes its
    /// default else NULL) and each value is type-coerced + range-checked by `store_value`
    /// (23502 / 22003 / 22P02 / 42804). The storage key is computed and checked for a duplicate
    /// (23505 — within this batch via `seen_keys` AND against the store) BEFORE any row is
    /// written; only once every row validates are they all inserted (phase 2), allocating a
    /// fresh monotonic rowid in row order for a table with no primary key. All-or-nothing: a
    /// failure leaves the store untouched and burns no rowids.
    ///
    /// The argument list mirrors the statement-resolved inputs phase 1 validates against,
    /// one-for-one with the Go/TS cores — grouping them would only add indirection.
    ///
    /// `returning` is the resolved RETURNING projection (grammar.md §32), evaluated over the
    /// validated rows after every check passes and BEFORE phase 2 writes — so its subqueries
    /// observe the pre-statement snapshot and a ceiling abort stays all-or-nothing; `params`
    /// feeds its `$N`s. Returns the projected output rows, `None` without a clause.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn insert_rows(
        &mut self,
        table: &str,
        db_scope: Option<&str>,
        columns: &[Column],
        pk: &[(usize, Type)],
        checks: &[(String, RExpr)],
        view_checks: &[(String, RExpr)],
        default_exprs: &[Option<RExpr>],
        rindexes: &[ResolvedIndex],
        colls: &[Option<std::sync::Arc<Collation>>],
        col_types: &[ColType],
        rng: &crate::seam::StmtRng,
        provided: &[Option<usize>],
        rows: Vec<Vec<Value>>,
        returning: Option<&[RExpr]>,
        params: &[Value],
        ctes: CteCtx,
        meter: &mut Meter,
    ) -> Result<Option<Vec<Vec<Value>>>> {
        // The canonical relation name for the 23514 message (the `table` argument is the
        // name as the statement spelled it), and the index definitions phase 2 maintains
        // (spec/design/indexes.md §4). Scope-aware so an
        // attachment table's indexes are found (its table lives only in its own snapshot, §3).
        let (relation, indexes) = self
            .table_scoped(db_scope, table)
            .map(|t| (t.name.clone(), t.indexes.clone()))
            .unwrap_or_else(|| (table.to_string(), Vec::new()));
        let mut prepared: Vec<(Option<Vec<u8>>, Row)> = Vec::with_capacity(rows.len());
        // Per prepared row, the secondary-index entry keys WITHOUT the storage-key suffix — one
        // sub-vec per index (rindexes order), computed with the eval env in phase 1 (so expression
        // eval errors abort before any write). Phase 2 appends the row's final storage key (the
        // rowid, allocated there) to each — `entry = prefix ‖ key` is byte-identical to building it
        // with the key directly (the suffix is always the tail — indexes.md §3).
        let mut entry_prefixes: Vec<Vec<Vec<Vec<u8>>>> = Vec::with_capacity(rows.len());
        let mut seen_keys: HashSet<Vec<u8>> = HashSet::new();
        // Per UNIQUE index (catalog/name order), the prefixes earlier rows of this batch
        // claimed — an in-batch duplicate traps 23505 like a stored one (indexes.md §8).
        let uniq: Vec<&ResolvedIndex> = rindexes.iter().filter(|d| d.unique).collect();
        let mut seen_prefixes: Vec<HashSet<Vec<u8>>> = vec![HashSet::new(); uniq.len()];
        let mut cunits: i64 = 0;
        // The eval env for phase-1 index-expression / CHECK evaluation (index eval is unmetered;
        // params/CTEs are empty — an index expression cannot reference them). Scoped so its `&self`
        // borrow is released before phase 2's `&mut self` writes.
        let env = EvalEnv {
            exec: self,
            params: &[],
            outer: &[],
            rng,
            ctes: CteCtx::empty(),
            host_batch: None,
        };
        for (r, mut values) in rows.into_iter().enumerate() {
            let row = self
                .build_insert_row_owned(
                    columns,
                    col_types,
                    provided,
                    &mut values,
                    default_exprs,
                    rng,
                    meter,
                    &relation,
                )
                .map_err(|e| e.at_row(r))?;

            // CHECK constraints, in name order, on the fully-coerced candidate row — after
            // NOT NULL (`build_insert_row` above), before the key/duplicate check (PG's per-row
            // order, constraints.md §4.4). TRUE and NULL pass; the first FALSE aborts the
            // whole statement (two-phase — nothing has been written). Evaluation is metered
            // expression work (operator_eval), so guard the ceiling per checked row. The
            // per-statement `rng` is shared with the default evaluation above (one `StmtRng`).
            if !checks.is_empty() {
                meter.checkpoint()?;
                for (name, rexpr) in checks {
                    if matches!(rexpr.eval(&row, &env, meter)?, Value::Bool(false)) {
                        return Err(EngineError::check_violation(&relation, name)
                            .with_detail(self.failing_row_detail(&relation, &row)));
                    }
                }
            }

            let key = if pk.is_empty() {
                None
            } else {
                // The composite key is the concatenation of the members' bare encodings in
                // key order (encoding.md §2.3 — `encode_pk_key`); a single-column key is the
                // one-member case of the same rule.
                let k = encode_pk_key(pk, col_types, colls, &row)?;
                if seen_keys.contains(&k) || self.store_scoped(db_scope, table).get(&k)?.is_some() {
                    // The PK's 23505 reports PostgreSQL's derived auto-name for the PK
                    // index, `<table>_pkey` — jed persists/reserves no such relation
                    // (constraints.md §5.4).
                    let pk_ords: Vec<usize> = pk.iter().map(|(o, _)| *o).collect();
                    return Err(
                        EngineError::unique_violation(&relation, pkey_name(&relation)).with_detail(
                            self.pk_detail(&relation, columns, &pk_ords, &row, EXISTS),
                        ),
                    );
                }
                seen_keys.insert(k.clone());
                Some(k)
            };
            // UNIQUE-index probes (indexes.md §8), AFTER the primary-key duplicate check
            // (PG reports the PK first when both are violated — probed): per unique index
            // in catalog (name) order, a fully-non-NULL key tuple (its slot prefix) must
            // match no existing entry and no earlier row of this batch. Unmetered
            // validation, like the PK duplicate check (cost.md §3).
            for (u, rindex) in uniq.iter().enumerate() {
                let Some(prefix) = index_prefix_key(col_types, colls, rindex, &row, &env)? else {
                    continue;
                };
                let istore = self
                    .relation_snap(db_scope, table)
                    .index_store(&rindex.name);
                let stored = !istore
                    .range_entries(&unique_probe_bound(&prefix))?
                    .is_empty();
                if stored || !seen_prefixes[u].insert(prefix) {
                    return Err(EngineError::unique_violation(&relation, &rindex.name)
                        .with_detail(self.index_detail_by_name(
                            db_scope, &relation, rindex, &row, &env, EXISTS,
                        )));
                }
            }
            // Meter the row's disposition-plan compression attempts (value_compress, cost.md
            // §3). For a no-PK table the synthetic rowid is allocated in phase 2; only the key
            // LENGTH feeds the plan, so an 8-byte placeholder stands in deterministically.
            {
                let store = self.store_scoped(db_scope, table);
                let placeholder = [0u8; 8];
                let kb: &[u8] = key.as_deref().unwrap_or(&placeholder);
                cunits += store.write_compress_units(kb, &row, self.compress_memo()) as i64;
            }
            // Compute this row's per-index entry keys WITHOUT the suffix (phase 1 — evaluates every
            // expression key, so an eval error aborts here before any write; unmetered). Phase 2
            // appends the final storage key.
            let mut row_prefixes: Vec<Vec<Vec<u8>>> = Vec::with_capacity(rindexes.len());
            for rindex in rindexes {
                row_prefixes.push(index_entry_keys(
                    columns,
                    col_types,
                    colls,
                    rindex,
                    &[],
                    &row,
                    &env,
                )?);
            }
            // The check option (views.md §15.6), after the row's own NOT NULL / CHECK / PK / UNIQUE
            // checks and its index keys, before the batch EXCLUDE and FOREIGN KEY passes.
            eval_view_checks(view_checks, &row, &env, meter)?;
            entry_prefixes.push(row_prefixes);
            meter.charge(COSTS.row_write);
            meter.checkpoint()?;
            prepared.push((key, row));
        }

        // EXCLUDE constraints (spec/design/gist.md §7), before FK existence (PostgreSQL checks an
        // exclusion constraint as each row is inserted, a foreign key at the end of the statement,
        // so 23P01 wins over 23503; constraints.md §7) — a batch pass over the statement's END
        // STATE: each new row must conflict with no STORED row (probe the backing GiST tree, whose
        // leaf recheck is the full `(expr_i op_i)` conjunction) and no OTHER new row of this batch
        // (pairwise — the resident tree holds only stored rows). The NULL rule / empty-range exempt
        // a row, as does a partial constraint's not-TRUE predicate (§7.1); a btree exclusion probes
        // its ordered index for an equal key (§7.2). Unmetered validation, before any write.
        {
            let rows: Vec<&Row> = prepared.iter().map(|(_, r)| r).collect();
            self.validate_exclusions(db_scope, table, &relation, &rows, &HashSet::new())?;
        }

        // FOREIGN KEY existence (constraints.md §6.4) — after all candidate rows are prepared, so
        // the check sees the statement's batch END STATE (a later row may supply an earlier row's
        // parent key; a self-reference resolves within the batch — PG's end-of-statement
        // semantics). Unmetered validation, like the PK/UNIQUE probes, and before any write
        // (all-or-nothing). MATCH SIMPLE: a row with any NULL local column is exempt; MATCH FULL
        // exempts only an all-NULL tuple and rejects a partly-NULL one (§6.3).
        let (fks, fk_temp) = self.target_foreign_keys(db_scope, table);
        for fk in &fks {
            // The parent exists (validated at CREATE TABLE; DROP TABLE refuses to drop a
            // referenced table — §6.10), so a consistent catalog always finds it, in the FK's own
            // domain (temp-tables.md §8).
            let Some(parent) = self.fk_snap(fk_temp).table(&fk.ref_table) else {
                continue;
            };
            // The probe must match the parent's stored key, so a collated parent key column uses
            // the PARENT's collation (§2.12).
            let parent_colls = self.column_collations(&parent.columns);
            // Only a self-reference can satisfy against this statement's batch (a different parent
            // table is unchanged by this INSERT). Collect the parent keys the batch supplies.
            let batch: HashSet<Vec<u8>> = if fk.ref_table == relation {
                let mut s = HashSet::new();
                for (_, r) in &prepared {
                    if let Some(p) = fk_probe(fk, parent, &parent_colls, r, &fk.ref_columns)? {
                        s.insert(p.bytes().to_vec());
                    }
                }
                s
            } else {
                HashSet::new()
            };
            for (_, row) in &prepared {
                let Some(probe) = fk_probe(fk, parent, &parent_colls, row, &fk.columns)? else {
                    // A NULL local column → exempt (MATCH SIMPLE); MATCH FULL exempts only all-NULL.
                    if fk_match_full_violated(fk, row) {
                        self.fk_child_check(&relation, columns, fk, None, row, fk_temp)?;
                    }
                    continue;
                };
                if batch.contains(probe.bytes()) {
                    continue;
                }
                self.fk_child_check(&relation, columns, fk, Some(probe), row, fk_temp)?;
            }
        }

        // Charge + enforce the ceiling BEFORE phase 2 writes anything (all-or-nothing).
        meter.charge(COSTS.value_compress * cunits);
        meter.checkpoint()?;

        // The RETURNING projection (grammar.md §32, cost.md §3): evaluate over the validated
        // rows — every check has passed, nothing is written yet, so subqueries in the list
        // read the pre-statement snapshot and a 54P01 here leaves the store untouched.
        let returned = match returning {
            Some(nodes) => {
                let prows: Vec<&Row> = prepared.iter().map(|(_, r)| r).collect();
                Some(self.project_returning(nodes, &prows, None, params, ctes, meter)?)
            }
            None => None,
        };

        // Phase 2 — every row validated, so each insert is guaranteed to succeed. A synthetic
        // rowid is allocated here, in row order, so a failed validation pass burns none
        // (spec/fileformat/format.md, spec/design/grammar.md §12). Each stored row's
        // secondary-index entries are computed against its final key (the rowid included)
        // and written after the rows. A GiST edit can still trip a limit and
        // abort the statement with its private writes (gist.md §4.1).
        let store = self.store_mut_scoped(db_scope, table);
        let mut index_inserts: Vec<Vec<(Vec<u8>, usize)>> = vec![Vec::new(); indexes.len()];
        for (ri, (key, row)) in prepared.into_iter().enumerate() {
            let key = key.unwrap_or_else(|| encode_int(ScalarType::Int64, store.alloc_rowid()));
            // Append the final storage key to each phase-1 entry prefix (byte-identical to
            // building the entry with the key directly — indexes.md §3/§4).
            for (k, prefixes) in entry_prefixes[ri].iter().enumerate() {
                for p in prefixes {
                    let mut ek = p.clone();
                    ek.extend_from_slice(&key);
                    index_inserts[k].push((ek, key.len()));
                }
            }
            if !store.insert(key, row)? {
                // A collision here can only happen under the writable-CTE read pin
                // (writable-cte.md §7): an EARLIER data-modifying sub-statement of the same `WITH`
                // staged this key, which phase 1 (reading the pin) did not see. Matches
                // PostgreSQL's unique violation; the whole statement aborts all-or-nothing. For a
                // single statement, phase 1 already caught every duplicate, so this is never reached.
                return Err(EngineError::unique_violation(
                    &relation,
                    pkey_name(&relation),
                ));
            }
        }
        for (k, def) in indexes.iter().enumerate() {
            let istore = self.index_store_mut_scoped(db_scope, table, &def.name);
            if def.kind == IndexKind::Gin && index_inserts[k].len() >= GIN_MIN_BATCH {
                if !gin_insert_batch(istore, &mut index_inserts[k], meter)? {
                    return Err(EngineError::unique_violation(&relation, &def.name));
                }
                continue;
            }
            for (ek, skey_len) in index_inserts[k].drain(..) {
                if !index_entry_insert(istore, def.kind, ek, skey_len, meter)? {
                    // A cross-sub-statement unique-index collision under the read pin (as above).
                    return Err(EngineError::unique_violation(&relation, &def.name));
                }
            }
        }
        self.sync_pending_writes(meter)?;
        Ok(returned)
    }

    /// Plain one-candidate `INSERT ... VALUES` specialization. It is deliberately separate from
    /// `insert_rows`: the batch path retains its within-statement sets and end-state loops, while
    /// this path keeps the one row/key/index-prefix set in local values. The validation and write
    /// order is identical to `insert_rows` (constraints.md §7).
    #[allow(clippy::too_many_arguments)]
    fn insert_one(
        &mut self,
        table: &str,
        db_scope: Option<&str>,
        columns: &[Column],
        pk: &[(usize, Type)],
        checks: &[(String, RExpr)],
        view_checks: &[(String, RExpr)],
        default_exprs: &[Option<RExpr>],
        rindexes: &[ResolvedIndex],
        colls: &[Option<std::sync::Arc<Collation>>],
        col_types: &[ColType],
        rng: &crate::seam::StmtRng,
        provided: &[Option<usize>],
        values: Vec<Value>,
        returning: Option<&[RExpr]>,
        params: &[Value],
        ctes: CteCtx,
        meter: &mut Meter,
    ) -> Result<Option<Vec<Vec<Value>>>> {
        let (relation, indexes) = self
            .table_scoped(db_scope, table)
            .map(|t| (t.name.clone(), t.indexes.clone()))
            .unwrap_or_else(|| (table.to_string(), Vec::new()));
        let row = self.build_insert_row(
            columns,
            col_types,
            provided,
            &values,
            default_exprs,
            rng,
            meter,
            &relation,
        )?;

        self.eval_checks(checks, &row, rng, &relation, meter)?;

        let env = EvalEnv {
            exec: self,
            params: &[],
            outer: &[],
            rng,
            ctes: CteCtx::empty(),
            host_batch: None,
        };

        let key = if pk.is_empty() {
            None
        } else {
            let key = encode_pk_key(pk, col_types, colls, &row)?;
            if self.store_scoped(db_scope, table).get(&key)?.is_some() {
                let pk_ords: Vec<usize> = pk.iter().map(|(o, _)| *o).collect();
                return Err(
                    EngineError::unique_violation(&relation, pkey_name(&relation))
                        .with_detail(self.pk_detail(&relation, columns, &pk_ords, &row, EXISTS)),
                );
            }
            Some(key)
        };

        for rindex in rindexes.iter().filter(|d| d.unique) {
            let Some(prefix) = index_prefix_key(col_types, colls, rindex, &row, &env)? else {
                continue;
            };
            let stored = !self
                .relation_snap(db_scope, table)
                .index_store(&rindex.name)
                .range_entries(&unique_probe_bound(&prefix))?
                .is_empty();
            if stored {
                return Err(
                    EngineError::unique_violation(&relation, &rindex.name).with_detail(
                        self.index_detail_by_name(db_scope, &relation, rindex, &row, &env, EXISTS),
                    ),
                );
            }
        }

        let placeholder = [0u8; 8];
        let kb = key.as_deref().unwrap_or(&placeholder);
        let cunits =
            self.store_scoped(db_scope, table)
                .write_compress_units(kb, &row, self.compress_memo()) as i64;

        // One group per index is still required because a GIN entry can have several keys, but the
        // batch-only outer row dimension and the later per-index drain buffers are absent.
        let mut index_entries: Vec<Vec<Vec<u8>>> = Vec::with_capacity(rindexes.len());
        for rindex in rindexes {
            index_entries.push(index_entry_keys(
                columns,
                col_types,
                colls,
                rindex,
                &[],
                &row,
                &env,
            )?);
        }
        eval_view_checks(view_checks, &row, &env, meter)?;

        // EXCLUDE before FOREIGN KEY, as the batch path (constraints.md §7).
        self.validate_exclusions(db_scope, table, &relation, &[&row], &HashSet::new())?;

        let (fks, fk_temp) = self.target_foreign_keys(db_scope, table);
        for fk in fks {
            let Some(parent) = self.fk_snap(fk_temp).table(&fk.ref_table) else {
                continue;
            };
            let parent_colls = self.column_collations(&parent.columns);
            let supplied = if fk.ref_table == relation {
                fk_probe(&fk, parent, &parent_colls, &row, &fk.ref_columns)?
                    .map(|p| p.bytes().to_vec())
            } else {
                None
            };
            let Some(probe) = fk_probe(&fk, parent, &parent_colls, &row, &fk.columns)? else {
                // A NULL local column → exempt (MATCH SIMPLE); MATCH FULL exempts only all-NULL.
                if fk_match_full_violated(&fk, &row) {
                    self.fk_child_check(&relation, columns, &fk, None, &row, fk_temp)?;
                }
                continue;
            };
            if supplied.as_deref() == Some(probe.bytes()) {
                continue;
            }
            self.fk_child_check(&relation, columns, &fk, Some(probe), &row, fk_temp)?;
        }

        meter.charge(COSTS.row_write + COSTS.value_compress * cunits);
        meter.checkpoint()?;

        let returned = match returning {
            Some(nodes) => {
                Some(self.project_returning(nodes, &[&row], None, params, ctes, meter)?)
            }
            None => None,
        };

        let key = match key {
            Some(key) => key,
            None => {
                let rowid = self.store_mut_scoped(db_scope, table).alloc_rowid();
                encode_int(ScalarType::Int64, rowid)
            }
        };
        for entries in &mut index_entries {
            for entry in entries {
                entry.extend_from_slice(&key);
            }
        }
        let key_len = key.len();
        if !self.store_mut_scoped(db_scope, table).insert(key, row)? {
            return Err(EngineError::unique_violation(
                &relation,
                pkey_name(&relation),
            ));
        }
        let skey_len = key_len;
        for (def, entries) in indexes.iter().zip(index_entries) {
            let istore = self.index_store_mut_scoped(db_scope, table, &def.name);
            for entry in entries {
                if !index_entry_insert(istore, def.kind, entry, skey_len, meter)? {
                    return Err(EngineError::unique_violation(&relation, &def.name));
                }
            }
        }
        self.sync_pending_writes(meter)?;
        Ok(returned)
    }

    /// Resolve an `ON CONFLICT` clause (spec/design/upsert.md §2/§5) into a `ConflictPlan`: the
    /// arbiter constraint, plus — for `DO UPDATE` — the resolved `SET` assignment plans and the
    /// optional `WHERE` filter, both resolved against the `[existing | excluded]` scope. Threads
    /// the statement `ptypes` so a `$N` in a `SET`/`WHERE` unifies with the rest of the INSERT.
    /// For an INSERT through an updatable view (`vw`, views.md §15.7) the target maps through the
    /// view and the scope exposes the view's columns, on the existing row and on `excluded`; the
    /// `SET` columns were already retargeted at the base table.
    pub(crate) fn resolve_on_conflict(
        &self,
        db_scope: Option<&str>,
        table: &str,
        oc: &OnConflict,
        alias: Option<&str>,
        vw: Option<&ViewWrite>,
        ptypes: &mut ParamTypes,
    ) -> Result<ConflictPlan> {
        let tdef = self.table_scoped(db_scope, table).ok_or_else(|| {
            EngineError::new(
                SqlState::UndefinedTable,
                format!("table does not exist: {table}"),
            )
        })?;
        // The arbiters (upsert.md §2): the target's elements in order (ASC/DESC 42P10, the column
        // 42703 or the expression's own errors, collation / operator class 42704), then the `WHERE
        // index_predicate`, which resolves like a partial-index predicate (subquery 0A000, `$N`
        // 42P02, aggregate 42803, window 42P20; no type or mutability check — PostgreSQL's), and
        // only then the index search (42P10). Through a view both are written in its columns
        // (views.md §15.7).
        let arbiters = resolve_arbiters(
            self,
            tdef,
            vw,
            oc.target.as_ref(),
            oc.index_predicate.as_ref(),
        )?;
        let action = match &oc.action {
            ConflictAction::DoNothing => ConflictActionPlan::DoNothing,
            ConflictAction::DoUpdate {
                assignments,
                filter,
            } => {
                // DO UPDATE requires a target (spec/design/upsert.md §2) — PostgreSQL's message.
                if arbiters.is_empty() {
                    return Err(EngineError::new(
                        SqlState::SyntaxError,
                        "ON CONFLICT DO UPDATE requires inference specification or constraint name",
                    ));
                }
                // An exclusion constraint arbitrates DO NOTHING only (PostgreSQL's
                // infer_arbiter_indexes).
                if matches!(arbiters.first(), Some(Arbiter::Exclusion(_))) {
                    return Err(EngineError::new(
                        SqlState::WrongObjectType,
                        "ON CONFLICT DO UPDATE not supported with exclusion constraints",
                    ));
                }
                let scope = Scope::on_conflict_excluded(self, tdef, vw, alias);
                // SET col = DEFAULT resolves the assigned-DEFAULT columns' expression defaults once,
                // exactly as standalone UPDATE does (constraints.md §2): a constant/no default
                // becomes a constant node (free), an expression default is evaluated per updated
                // row through the statement meter and RNG. An unknown column is left to the
                // per-assignment 42703 below.
                let mut default_exprs = if assignments.iter().any(|a| a.is_default) {
                    let mut need = vec![false; tdef.columns.len()];
                    for a in assignments.iter().filter(|a| a.is_default) {
                        if let Some(idx) = tdef.column_index(&a.column) {
                            need[idx] = true;
                        }
                    }
                    self.resolve_default_exprs_for(tdef, Some(&need), &mut ParamTypes::default())?
                } else {
                    Vec::new()
                };
                let mut plans: Vec<AssignPlan> = Vec::with_capacity(assignments.len());
                let mut generated_defaults: Vec<usize> = Vec::new();
                for a in assignments {
                    let idx = assigned_column(tdef, a)?;
                    // A GENERATED ALWAYS identity column can only be set to DEFAULT (sequences.md
                    // §13.4): an ordinary assignment is 428C9; the DEFAULT
                    // form advances the owned sequence through its expression default.
                    if tdef.columns[idx].identity == Some(IdentityKind::Always) && !a.is_default {
                        return Err(EngineError::generated_always_update(&a.column));
                    }
                    // A stored generated column takes only DEFAULT, which assigns nothing
                    // (generated-columns.md §3.2).
                    if tdef.columns[idx].generated.is_some() && !a.is_default {
                        return Err(generated_update_error(&a.column));
                    }
                    // Assigning a PRIMARY KEY member re-keys the existing row (upsert.md §5), the
                    // standalone UPDATE rule carried onto the conflict path.
                    if plans.iter().any(|p| p.idx == idx) || generated_defaults.contains(&idx) {
                        return Err(EngineError::new(
                            SqlState::DuplicateColumn,
                            format!("column {} assigned more than once", a.column),
                        ));
                    }
                    if tdef.columns[idx].generated.is_some() {
                        generated_defaults.push(idx);
                        continue;
                    }
                    let col = &tdef.columns[idx];
                    // A container (composite / range / array) column takes the standalone UPDATE
                    // container rule (resolve_container_assign) and is stored through
                    // coerce_for_store (carried as col_type); a scalar column takes the scalar
                    // assignability gate.
                    let (target, col_type) = match &col.ty {
                        Type::Scalar(target_scalar) => (*target_scalar, None),
                        Type::Composite(_)
                        | Type::Range(_)
                        | Type::Array(_)
                        | Type::Record(_)
                        | Type::Enum(_)
                        | Type::Host(_) => (
                            ScalarType::Int32, // unused (col_type drives the check)
                            Some(self.read_snap().resolve_col_type(&col.ty)),
                        ),
                    };
                    let source = if a.is_default {
                        default_exprs[idx].take().unwrap_or_else(|| {
                            value_to_rexpr(col.default.as_ref().unwrap_or(&Value::Null))
                        })
                    } else if col_type.is_some() {
                        resolve_container_update(
                            &scope,
                            col,
                            &a.value,
                            &mut AggCtx::Forbidden,
                            ptypes,
                        )?
                    } else {
                        resolve_scalar_assign(&scope, &a.value, target, &a.column, ptypes)?
                    };
                    plans.push(AssignPlan {
                        idx,
                        name: col.name.clone(),
                        target,
                        typmod: Typmod::of_column(col),
                        not_null: col.not_null,
                        source,
                        col_type,
                        domain: scope.catalog.column_domain_plan(col)?,
                    });
                }
                let filter = match filter {
                    Some(p) => Some(resolve_boolean_filter(&scope, p, ptypes)?),
                    None => None,
                };
                let set_targets: Vec<bool> = (0..tdef.columns.len())
                    .map(|i| plans.iter().any(|p| p.idx == i))
                    .collect();
                let generated = match generated_recompute_set(tdef, &set_targets) {
                    Some(need) => self.resolve_generated_exprs(tdef, Some(&need), ptypes)?,
                    None => Vec::new(),
                };
                let visibility = self.resolve_conflict_visibility(tdef, vw)?;
                ConflictActionPlan::DoUpdate {
                    assignments: plans,
                    filter,
                    generated,
                    visibility,
                }
            }
        };
        Ok(ConflictPlan { arbiters, action })
    }

    /// Look up the EXISTING (committed) conflicting row for an arbiter key `ak`
    /// (spec/design/upsert.md §3): the row is always a committed one (an in-batch row sharing
    /// the arbiter key was caught earlier by the proposed-arbiter set). Returns `(storage_key,
    /// row)`, or `None` when no committed row carries that arbiter key. The row's large values stay
    /// deferred, so an expression reads one through the evaluator's demand fault (unmetered) and DO
    /// UPDATE carries an unwritten one over in its stored form (large-values.md §15.2).
    pub(crate) fn arbiter_existing(
        snap: &Snapshot,
        arb: &Arbiter,
        table: &str,
        indexes: &[IndexDef],
        ak: &[u8],
    ) -> Result<Option<(Vec<u8>, Row)>> {
        let fetched = match arb {
            // PK arbiter: the arbiter key IS the storage key.
            Arbiter::PrimaryKey => snap.store(table).get(ak)?.map(|row| (ak.to_vec(), row)),
            // Unique-index arbiter: probe the index for the prefix → its entry's storage-key
            // suffix → fetch the row (indexes.md §8).
            Arbiter::Exclusion(_) => unreachable!("an exclusion arbiter has no existing-row probe"),
            Arbiter::Index(i) => {
                let def = &indexes[*i];
                let istore = snap.index_store(&def.name);
                match istore.range_entries(&unique_probe_bound(ak))?.first() {
                    None => None,
                    Some((ekey, _)) => {
                        let suffix = ekey[ak.len()..].to_vec();
                        let row = snap.store(table).get(&suffix)?.ok_or_else(|| {
                            crate::error::EngineError::data_corrupted(
                                "a unique-index entry points at a live row",
                            )
                        })?;
                        Some((suffix, row))
                    }
                }
            }
        };
        match fetched {
            Some((key, mut row)) => {
                // Only the inline-deferred values are resolved: a large value stays deferred
                // (large-values.md §15.2).
                snap.store(table).resolve_inline_columns(&mut row)?;
                Ok(Some((key, row)))
            }
            None => Ok(None),
        }
    }

    /// Phase 1 + phase 2 of an `INSERT ... ON CONFLICT` (spec/design/upsert.md §3), the UPSERT
    /// analogue of `insert_rows`. Phase 1 walks the candidate rows in source order, classifying
    /// each as a planned INSERT, a planned UPDATE of an existing row, or a SKIP; the planned
    /// inserts + updates are then validated against the statement END STATE (PK / unique / CHECK
    /// / FK) before phase 2 writes anything (all-or-nothing). `returning` projects the AFFECTED
    /// rows (inserts with an all-NULL old side, updates with their pre-update existing row).
    /// `view_checks` are the check-option checks of an INSERT through a view (views.md §15.6/§15.7),
    /// evaluated on each row inserted or updated, as phase 1 decides it.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn insert_rows_on_conflict(
        &mut self,
        table: &str,
        db_scope: Option<&str>,
        columns: &[Column],
        pk: &[(usize, Type)],
        checks: &[(String, RExpr)],
        view_checks: &[(String, RExpr)],
        default_exprs: &[Option<RExpr>],
        rng: &crate::seam::StmtRng,
        provided: &[Option<usize>],
        rows: Vec<Vec<Value>>,
        plan: &ConflictPlan,
        returning: Option<&[RExpr]>,
        params: &[Value],
        ctes: CteCtx,
        meter: &mut Meter,
    ) -> Result<(i64, Option<Vec<Vec<Value>>>)> {
        let n = columns.len();
        let snap = self.relation_snap(db_scope, table);
        let (relation, indexes) = snap
            .table(table)
            .map(|t| (t.name.clone(), t.indexes.clone()))
            .unwrap_or_else(|| (table.to_string(), Vec::new()));
        // Resolve the indexes once (column ordinals + resolved expression keys — indexes.md §4),
        // parallel to `indexes`; every uniqueness probe / entry build below evaluates any
        // expression key through it (unmetered, via the `self.index_prefix`/`index_entries` helpers).
        let rindexes: Vec<ResolvedIndex> = match snap.table(table) {
            Some(t) => self.resolve_table_indexes(t)?,
            None => Vec::new(),
        };
        let col_types: Vec<ColType> = snap.store(table).col_types().to_vec();
        // Per-column frozen collations for the collated text key form (§2.12), resolved before any
        // mutation; `None` everywhere for a C-only / non-text table (the fast path).
        let colls = self.column_collations(columns);
        let uniq_idx: Vec<usize> = indexes
            .iter()
            .enumerate()
            .filter(|(_, d)| d.unique)
            .map(|(i, _)| i)
            .collect();
        // The exclusion constraints (gist.md §7), parallel to the table's `exclusions` list — the
        // no-target DO NOTHING arbiter skips on any of them, an `ON CONSTRAINT` exclusion arbiter on
        // its own (upsert.md §2).
        let exc_checks: Vec<ExclusionCheck> = match snap.table(table) {
            Some(t) => self.exclusion_checks(t)?,
            None => Vec::new(),
        };

        // Phase 1 — sequential classification.
        let mut inserts: Vec<Row> = Vec::new();
        // Planned updates: (old storage key, new storage key, new row, old row). The keys differ
        // when the DO UPDATE assigned a primary-key column (a re-key — upsert.md §5).
        let mut updates: Vec<(Vec<u8>, Vec<u8>, Row, Row)> = Vec::new();
        // The overlay (upsert.md §3): per arbiter, the arbiter keys of rows this statement inserted
        // or updated (an update's NEW key — the §4 second-affect rule), and the storage keys of the
        // committed rows it updated (their committed arbiter entry no longer describes them).
        let mut affected_arbiter: Vec<HashSet<Vec<u8>>> = vec![HashSet::new(); plan.arbiters.len()];
        let mut affected_stored: HashSet<Vec<u8>> = HashSet::new();
        let pk_assigned = match &plan.action {
            ConflictActionPlan::DoUpdate {
                assignments,
                generated,
                ..
            } => pk.iter().any(|(o, _)| {
                assignments.iter().any(|a| a.idx == *o)
                    || generated.get(*o).is_some_and(Option::is_some)
            }),
            ConflictActionPlan::DoNothing => false,
        };
        // For the no-target DO NOTHING path: the planned inserts' keys/prefixes, so an in-batch
        // duplicate is skipped (the arbiter path uses `proposed_arbiter` instead).
        let mut ins_pk: HashSet<Vec<u8>> = HashSet::new();
        let mut ins_prefixes: Vec<HashSet<Vec<u8>>> = vec![HashSet::new(); uniq_idx.len()];
        // The check option of an INSERT through a view (views.md §15.7): each row phase 1 decides to
        // insert, and each updated row, right after its CHECK constraints and the conflict decision.
        // A row DO NOTHING skips, or that a DO UPDATE WHERE leaves alone, is not checked. (A view's
        // WHERE reads no parameter or statement CTE, as in `insert_rows`.)
        let view_check = |row: &Row, meter: &mut Meter| -> Result<()> {
            let env = EvalEnv {
                exec: self,
                params: &[],
                outer: &[],
                rng,
                ctes: CteCtx::empty(),
                host_batch: None,
            };
            eval_view_checks(view_checks, row, &env, meter)
        };

        for (r, mut values) in rows.into_iter().enumerate() {
            // Build + coerce the candidate row, then CHECK — the INSERT per-row order
            // (NOT NULL before CHECK before conflict; constraints.md §4.4).
            let row = self
                .build_insert_row_owned(
                    columns,
                    &col_types,
                    provided,
                    &mut values,
                    default_exprs,
                    rng,
                    meter,
                    &relation,
                )
                .map_err(|e| e.at_row(r))?;
            self.eval_checks(checks, &row, rng, &relation, meter)?;

            match plan.arbiters.as_slice() {
                // No-target DO NOTHING: skip on ANY uniqueness conflict (committed OR an
                // earlier planned insert); else insert (upsert.md §2/§3).
                [] => {
                    let pkk = (!pk.is_empty())
                        .then(|| encode_pk_key(pk, &col_types, &colls, &row))
                        .transpose()?;
                    let committed = self.row_conflicts_committed(
                        snap, table, &col_types, &colls, pk, &rindexes, &row,
                    )?;
                    let mut in_batch = pkk.as_ref().is_some_and(|k| ins_pk.contains(k));
                    for (u, &ix) in uniq_idx.iter().enumerate() {
                        if !in_batch
                            && let Some(p) =
                                self.index_prefix(&col_types, &colls, &rindexes[ix], &row)?
                        {
                            in_batch = ins_prefixes[u].contains(&p);
                        }
                    }
                    if committed || in_batch {
                        continue; // skip
                    }
                    // An exclusion conflict is a conflict too (PostgreSQL arbitrates every
                    // exclusion constraint for a no-target DO NOTHING).
                    let mut excluded = false;
                    for chk in &exc_checks {
                        if self.exclusion_conflicts_planned(
                            snap, chk, columns, &col_types, &colls, &row, &inserts,
                        )? {
                            excluded = true;
                            break;
                        }
                    }
                    if excluded {
                        continue; // skip
                    }
                    if let Some(k) = pkk {
                        ins_pk.insert(k);
                    }
                    for (u, &ix) in uniq_idx.iter().enumerate() {
                        if let Some(p) =
                            self.index_prefix(&col_types, &colls, &rindexes[ix], &row)?
                        {
                            ins_prefixes[u].insert(p);
                        }
                    }
                    view_check(&row, meter)?;
                    inserts.push(row);
                }
                // An `ON CONSTRAINT` exclusion arbiter (DO NOTHING only — resolve rejects DO UPDATE
                // with 42809): skip a row this constraint excludes against a stored row or an
                // earlier planned insert; any other conflict is caught by the end-state validation.
                [Arbiter::Exclusion(e)] => {
                    if self.exclusion_conflicts_planned(
                        snap,
                        &exc_checks[*e],
                        columns,
                        &col_types,
                        &colls,
                        &row,
                        &inserts,
                    )? {
                        continue; // skip
                    }
                    view_check(&row, meter)?;
                    inserts.push(row);
                }
                // Arbiters present (DO UPDATE always; DO NOTHING with a target).
                arbs => {
                    // §3 step 1: the row's key on each arbiter (`None` when NULL-bearing, or
                    // outside a partial arbiter's predicate — it never conflicts there).
                    let mut keys: Vec<Option<Vec<u8>>> = Vec::with_capacity(arbs.len());
                    for arb in arbs {
                        keys.push(
                            self.arbiter_probe_key(arb, pk, &col_types, &colls, &rindexes, &row)?,
                        );
                    }
                    // §3 steps 2–3, arbiter by arbiter in order: the first arbiter on which the row
                    // meets an UNAFFECTED committed row decides a conflict with it; the first on
                    // which it meets a row this statement already inserted or updated decides a
                    // second affect (§4). A committed row this statement already updated is found,
                    // if at all, by its new key.
                    let mut existing = None;
                    let mut second_affect = false;
                    for (a, arb) in arbs.iter().enumerate() {
                        let Some(ak) = &keys[a] else {
                            continue;
                        };
                        match Self::arbiter_existing(snap, arb, table, &indexes, ak)? {
                            Some((ekey, _)) if affected_stored.contains(&ekey) => {}
                            Some(found) => {
                                existing = Some(found);
                                break;
                            }
                            None => {}
                        }
                        if affected_arbiter[a].contains(ak) {
                            second_affect = true;
                            break;
                        }
                    }
                    match existing {
                        None => {
                            if second_affect {
                                match &plan.action {
                                    ConflictActionPlan::DoNothing => continue, // skip
                                    ConflictActionPlan::DoUpdate { .. } => {
                                        return Err(EngineError::new(
                                            SqlState::CardinalityViolation,
                                            "ON CONFLICT DO UPDATE command cannot affect row a second time",
                                        ));
                                    }
                                }
                            }
                            // No conflict on any arbiter → insert (a non-arbiter conflict is
                            // caught by the end-state validation below).
                            for (a, k) in keys.into_iter().enumerate() {
                                if let Some(k) = k {
                                    affected_arbiter[a].insert(k);
                                }
                            }
                            view_check(&row, meter)?;
                            inserts.push(row);
                        }
                        Some((ekey, erow)) => match &plan.action {
                            ConflictActionPlan::DoNothing => continue, // skip
                            ConflictActionPlan::DoUpdate {
                                assignments,
                                filter,
                                generated,
                                visibility,
                            } => {
                                // The combined eval row [existing | proposed] the §5 scope resolves
                                // against (bare/qualified = existing, `excluded.col` = proposed).
                                let mut combined = erow.clone();
                                combined.extend_from_slice(&row);
                                let env = EvalEnv {
                                    exec: self,
                                    params,
                                    outer: &[],
                                    rng,
                                    ctes: CteCtx::empty(),
                                    host_batch: None,
                                };
                                // Through a view, the existing row must be visible through every
                                // view in the chain before anything else of the DO UPDATE runs
                                // (views.md §15.7, 55000). A view's WHERE reads no parameter.
                                if !visibility.is_empty() {
                                    let venv = EvalEnv {
                                        exec: self,
                                        params: &[],
                                        outer: &[],
                                        rng,
                                        ctes: CteCtx::empty(),
                                        host_batch: None,
                                    };
                                    eval_conflict_visibility(visibility, &erow, &venv, meter)?;
                                }
                                // An optional WHERE that is not TRUE skips the update (existing row
                                // unchanged, not returned, and still unaffected — a later proposal
                                // may conflict with it again, upsert.md §4).
                                if let Some(f) = filter
                                    && !f.eval_filter(&combined, &env, meter)?
                                {
                                    continue;
                                }
                                let mut new_row = erow.clone();
                                let mut null_col: Option<usize> = None;
                                for ap in assignments {
                                    let raw = ap.source.eval(&combined, &env, meter)?;
                                    // NOT NULL over the complete new row (error-fields.md §9.5).
                                    if ap.not_null && matches!(raw, Value::Null) {
                                        if let Some(p) = &ap.domain {
                                            self.apply_domain_plan(p, &Value::Null, &env, meter)?;
                                        }
                                        null_col.get_or_insert(ap.idx);
                                        new_row[ap.idx] = Value::Null;
                                        continue;
                                    }
                                    new_row[ap.idx] = self
                                        .metered_store(meter, |iz| ap.check(raw, iz))
                                        .map_err(|e| e.with_table(&relation))?;
                                    if let Some(p) = &ap.domain {
                                        self.apply_domain_plan(p, &new_row[ap.idx], &env, meter)?;
                                    }
                                }
                                // Recompute generated columns reading a SET target, before NOT
                                // NULL (generated-columns.md §3.2).
                                if !generated.is_empty() {
                                    self.compute_generated(
                                        columns,
                                        &col_types,
                                        generated,
                                        &mut new_row,
                                        rng,
                                        meter,
                                        &relation,
                                        &mut null_col,
                                    )?;
                                }
                                if let Some(ci) = null_col {
                                    return Err(self.not_null_row_violation(
                                        &relation,
                                        &columns[ci].name,
                                        &new_row,
                                    ));
                                }
                                self.eval_checks(checks, &new_row, rng, &relation, meter)?;
                                view_check(&new_row, meter)?;
                                // A key member is resolved, as an UPDATE's is.
                                for (m, _) in pk {
                                    if let Value::Unfetched(u) = &new_row[*m] {
                                        new_row[*m] = snap.store(table).resolve_value(*m, u)?;
                                    }
                                }
                                // Assigning a key member re-keys the row (upsert.md §5).
                                let new_key = if pk_assigned {
                                    encode_pk_key(pk, &col_types, &colls, &new_row)?
                                } else {
                                    ekey.clone()
                                };
                                // An unwritten large value carried from the existing row stays
                                // deferred where the new row's plan stores it in its stored form,
                                // as an UPDATE's does (large-values.md §15.2).
                                snap.store(table).settle_carried(
                                    &new_key,
                                    &mut new_row,
                                    self.compress_memo(),
                                )?;
                                for (a, arb) in arbs.iter().enumerate() {
                                    if let Some(nak) = self.arbiter_probe_key(
                                        arb, pk, &col_types, &colls, &rindexes, &new_row,
                                    )? {
                                        affected_arbiter[a].insert(nak);
                                    }
                                }
                                affected_stored.insert(ekey.clone());
                                updates.push((ekey, new_key, new_row, erow));
                            }
                        },
                    }
                }
            }
        }

        // End-state validation (upsert.md §3), before any write. PRIMARY KEY: each insert's key —
        // and, once an update re-keys its row, each updated row's new key — must be distinct from
        // the others and free in the committed store, where an updated row's old key counts as
        // vacated. A collision is 23505 on `<table>_pkey` (inserts checked first, then updates,
        // each in phase-1 order). Without a re-key an update keeps its key, so only the inserts
        // are probed.
        let rekeyed = updates.iter().any(|(old, new, _, _)| old != new);
        if !pk.is_empty() && (!inserts.is_empty() || rekeyed) {
            let rewritten: HashSet<&[u8]> = if rekeyed {
                updates.iter().map(|(k, _, _, _)| k.as_slice()).collect()
            } else {
                HashSet::new()
            };
            let mut seen: HashSet<Vec<u8>> = HashSet::new();
            let mut keyed: Vec<(Vec<u8>, &Row)> = Vec::with_capacity(inserts.len());
            for row in &inserts {
                keyed.push((encode_pk_key(pk, &col_types, &colls, row)?, row));
            }
            if rekeyed {
                keyed.extend(updates.iter().map(|(_, k, nr, _)| (k.clone(), nr)));
            }
            for (k, row) in keyed {
                let taken =
                    snap.store(table).get(&k)?.is_some() && !rewritten.contains(k.as_slice());
                if taken || !seen.insert(k) {
                    let pk_ords: Vec<usize> = pk.iter().map(|(o, _)| *o).collect();
                    return Err(
                        EngineError::unique_violation(&relation, pkey_name(&relation))
                            .with_detail(self.pk_detail(&relation, columns, &pk_ords, row, EXISTS)),
                    );
                }
            }
        }

        // UNIQUE indexes: validate the END STATE over the updated NEW rows + the inserted rows
        // (indexes.md §8 — the same end-state model as UPDATE). New prefixes must not collide
        // with each other, nor with an existing entry whose suffix is NOT a rewritten row's key.
        if !uniq_idx.is_empty() && (!inserts.is_empty() || !updates.is_empty()) {
            let rewritten: HashSet<&[u8]> =
                updates.iter().map(|(k, _, _, _)| k.as_slice()).collect();
            for &ix in &uniq_idx {
                let rindex = &rindexes[ix];
                let istore = snap.index_store(&rindex.name);
                let mut batch: HashSet<Vec<u8>> = HashSet::new();
                for new_row in updates.iter().map(|(_, _, nr, _)| nr).chain(inserts.iter()) {
                    let Some(prefix) = self.index_prefix(&col_types, &colls, rindex, new_row)?
                    else {
                        continue;
                    };
                    let conflict = !batch.insert(prefix.clone())
                        || istore
                            .range_entries(&unique_probe_bound(&prefix))?
                            .iter()
                            .any(|(ekey, _)| !rewritten.contains(&ekey[prefix.len()..]));
                    if conflict {
                        let env = EvalEnv {
                            exec: self,
                            params: &[],
                            outer: &[],
                            rng,
                            ctes: CteCtx::empty(),
                            host_batch: None,
                        };
                        return Err(EngineError::unique_violation(&relation, &rindex.name)
                            .with_detail(self.index_detail_by_name(
                                None, &relation, rindex, new_row, &env, EXISTS,
                            )));
                    }
                }
            }
        }

        // EXCLUDE (gist.md §7) over the END STATE, before FOREIGN KEY as INSERT and UPDATE: each
        // inserted row and each updated NEW row must conflict with no stored row the statement keeps
        // (an updated row's old version is vacated) and with no other new row. A conflict a DO
        // NOTHING arbiter covers was skipped in phase 1, so what remains is a non-arbiter conflict
        // — 23P01.
        {
            let rewritten: HashSet<&[u8]> =
                updates.iter().map(|(k, _, _, _)| k.as_slice()).collect();
            let rows: Vec<&Row> = updates
                .iter()
                .map(|(_, _, nr, _)| nr)
                .chain(inserts.iter())
                .collect();
            self.validate_exclusions(db_scope, table, &relation, &rows, &rewritten)?;
        }

        // FOREIGN KEY child-side (constraints.md §6.4): each inserted row, and each updated row
        // that assigned an FK local column, must reference an existing parent key — the committed
        // parent state plus (for a self-reference) the statement's end state.
        let assigned: HashSet<usize> = match &plan.action {
            ConflictActionPlan::DoUpdate {
                assignments,
                generated,
                ..
            } => assignments
                .iter()
                .map(|a| a.idx)
                .chain((0..generated.len()).filter(|&i| generated[i].is_some()))
                .collect(),
            ConflictActionPlan::DoNothing => HashSet::new(),
        };
        let (fks, fk_temp) = self.target_foreign_keys(db_scope, table);
        for fk in &fks {
            let Some(parent) = self.fk_snap(fk_temp).table(&fk.ref_table) else {
                continue;
            };
            // The probe matches the parent's stored key, so a collated parent key column uses the
            // PARENT's collation (§2.12).
            let parent_colls = self.column_collations(&parent.columns);
            let check_updates = fk.columns.iter().any(|c| assigned.contains(c));
            // End-state referenced keys this statement supplies, for a self-reference: from the
            // inserted rows and the updated NEW rows.
            let batch: HashSet<Vec<u8>> = if fk.ref_table == relation {
                let mut s = HashSet::new();
                for r in inserts.iter().chain(updates.iter().map(|(_, _, nr, _)| nr)) {
                    if let Some(p) = fk_probe(fk, parent, &parent_colls, r, &fk.ref_columns)? {
                        s.insert(p.bytes().to_vec());
                    }
                }
                s
            } else {
                HashSet::new()
            };
            let to_check = inserts.iter().chain(
                updates
                    .iter()
                    .filter(|_| check_updates)
                    .map(|(_, _, nr, _)| nr),
            );
            for row in to_check {
                let Some(probe) = fk_probe(fk, parent, &parent_colls, row, &fk.columns)? else {
                    // A NULL local column → exempt (MATCH SIMPLE); MATCH FULL exempts only all-NULL.
                    if fk_match_full_violated(fk, row) {
                        self.fk_child_check(&relation, columns, fk, None, row, fk_temp)?;
                    }
                    continue;
                };
                if batch.contains(probe.bytes()) {
                    continue;
                }
                self.fk_child_check(&relation, columns, fk, Some(probe), row, fk_temp)?;
            }
        }

        // Parent-side validation/actions for DO UPDATE run after phase 2, like ordinary UPDATE.
        let fk_parent = self
            .table_scoped(db_scope, table)
            .expect("insert target exists")
            .clone();
        // (old key, new key, new row, old row) — a re-keyed row's parent-side references follow
        // its key change exactly as a re-keying UPDATE's do (constraints.md §6.5).
        let fk_updates: Vec<(Vec<u8>, Vec<u8>, Row, Row)> = updates.clone();

        // Meter the disposition-plan compression attempts (value_compress, cost.md §3) for the
        // inserted + updated rows, and enforce the ceiling BEFORE phase 2 writes (all-or-nothing).
        // Only the key LENGTH feeds the plan, so an 8-byte placeholder stands in for a yet-to-be
        // allocated rowid deterministically (as in `insert_rows`).
        {
            let store = snap.store(table);
            let memo = self.compress_memo();
            let mut cunits: i64 = 0;
            let placeholder = [0u8; 8];
            for row in &inserts {
                let kb: Vec<u8> = if pk.is_empty() {
                    placeholder.to_vec()
                } else {
                    encode_pk_key(pk, &col_types, &colls, row)?
                };
                cunits += store.write_compress_units(&kb, row, memo) as i64;
            }
            for (_, key, row, _) in &updates {
                cunits += store.write_compress_units(key, row, memo) as i64;
            }
            meter.charge(
                COSTS.row_write * (inserts.len() + updates.len()) as i64
                    + COSTS.value_compress * cunits,
            );
            meter.checkpoint()?;
        }

        // RETURNING (grammar.md §32): project the affected rows — inserts (old side all-NULL) then
        // updates (old side the pre-update existing row) — after all validation, before any write.
        let returned = match returning {
            Some(nodes) => {
                let null_row: Row = vec![Value::Null; n];
                let mut prows: Vec<&Row> = Vec::with_capacity(inserts.len() + updates.len());
                let mut olds: Vec<&Row> = Vec::with_capacity(inserts.len() + updates.len());
                for r in &inserts {
                    prows.push(r);
                    olds.push(&null_row);
                }
                for (_, _, nr, or) in &updates {
                    prows.push(nr);
                    olds.push(or);
                }
                Some(self.project_returning(nodes, &prows, Some(&olds), params, ctes, meter)?)
            }
            None => None,
        };

        let affected = (inserts.len() + updates.len()) as i64;

        // Precompute all secondary-index entries in a `&self` pass BEFORE the `&mut` writes
        // (evaluating every expression key — an error aborts before any write): each inserted
        // row's entry PREFIXES (empty suffix; phase 2 appends its storage key — the rowid is
        // allocated there) and each updated row's old/new entry sets (keys already known).
        let mut insert_prefixes: Vec<Vec<Vec<Vec<u8>>>> = Vec::with_capacity(inserts.len());
        for row in &inserts {
            let mut rp = Vec::with_capacity(rindexes.len());
            for rindex in &rindexes {
                rp.push(self.index_entries(columns, &col_types, &colls, rindex, &[], row)?);
            }
            insert_prefixes.push(rp);
        }
        let mut index_moves: Vec<IndexMoves> = vec![Vec::new(); indexes.len()];
        for (old_key, new_key, new_row, old_row) in &updates {
            for (k, rindex) in rindexes.iter().enumerate() {
                // A re-keyed row moves EVERY entry (the storage-key suffix changed); otherwise only
                // the entries whose indexed values changed move.
                let old_eks =
                    self.index_entries(columns, &col_types, &colls, rindex, old_key, old_row)?;
                let new_eks =
                    self.index_entries(columns, &col_types, &colls, rindex, new_key, new_row)?;
                let removals: Vec<(Vec<u8>, usize)> = old_eks
                    .iter()
                    .filter(|e| !new_eks.contains(*e))
                    .map(|e| (e.clone(), old_key.len()))
                    .collect();
                let insertions: Vec<(Vec<u8>, usize)> = new_eks
                    .iter()
                    .filter(|e| !old_eks.contains(*e))
                    .map(|e| (e.clone(), new_key.len()))
                    .collect();
                if !removals.is_empty() || !insertions.is_empty() {
                    index_moves[k].push((removals, insertions));
                }
            }
        }
        // Phase 2 — every row validated. Insert the new rows (rowid alloc for a no-PK table;
        // append each row's storage key to its precomputed entry prefixes), then replace the
        // updated rows (index entries moved). When an update re-keys its row (upsert.md §3/§5),
        // every updated row's OLD key is vacated first and its new key placed after the inserts —
        // the re-keying UPDATE's two-pass, since an insert or a moved row may land on a key another
        // moved row vacates; each index likewise removes every moved entry before adding any.
        let store = self.store_mut_scoped(db_scope, table);
        if rekeyed {
            for (old_key, _, _, _) in &updates {
                store.remove(old_key)?;
            }
        }
        let mut index_adds: Vec<Vec<(Vec<u8>, usize)>> = vec![Vec::new(); indexes.len()];
        for (ri, row) in inserts.into_iter().enumerate() {
            let key = if pk.is_empty() {
                encode_int(ScalarType::Int64, store.alloc_rowid())
            } else {
                encode_pk_key(pk, &col_types, &colls, &row)?
            };
            for (k, prefixes) in insert_prefixes[ri].iter().enumerate() {
                for p in prefixes {
                    let mut ek = p.clone();
                    ek.extend_from_slice(&key);
                    index_adds[k].push((ek, key.len()));
                }
            }
            if !store.insert(key, row)? {
                // Reachable only under the writable-CTE read pin (writable-cte.md §7), as for
                // INSERT: phase 1's end-state check caught every in-statement duplicate.
                return Err(EngineError::unique_violation(
                    &relation,
                    pkey_name(&relation),
                ));
            }
        }
        if rekeyed {
            for (_, new_key, new_row, _) in updates {
                if !store.insert(new_key, new_row)? {
                    // A cross-sub-statement collision under the read pin (as above).
                    return Err(EngineError::unique_violation(
                        &relation,
                        pkey_name(&relation),
                    ));
                }
            }
        } else {
            for (key, _, new_row, _) in updates {
                store.replace(&key, new_row)?;
            }
        }
        for (k, def) in indexes.iter().enumerate() {
            let istore = self.index_store_mut_scoped(db_scope, table, &def.name);
            if rekeyed {
                for (removals, _) in &index_moves[k] {
                    for (old_ek, skey_len) in removals {
                        index_entry_remove(istore, def.kind, old_ek, *skey_len, meter)?;
                    }
                }
            }
            for (ek, skey_len) in index_adds[k].drain(..) {
                if !index_entry_insert(istore, def.kind, ek, skey_len, meter)? {
                    if rekeyed {
                        return Err(EngineError::unique_violation(&relation, &def.name));
                    }
                    return Err(crate::error::EngineError::data_corrupted(
                        "index entry keys are unique (storage-key suffix)",
                    ));
                }
            }
            for (removals, insertions) in index_moves[k].drain(..) {
                if !rekeyed {
                    for (old_ek, skey_len) in removals {
                        index_entry_remove(istore, def.kind, &old_ek, skey_len, meter)?;
                    }
                }
                for (new_ek, skey_len) in insertions {
                    if !index_entry_insert(istore, def.kind, new_ek, skey_len, meter)? {
                        if rekeyed {
                            return Err(EngineError::unique_violation(&relation, &def.name));
                        }
                        return Err(crate::error::EngineError::data_corrupted(
                            "index entry keys are unique (storage-key suffix)",
                        ));
                    }
                }
            }
        }
        self.sync_pending_writes(meter)?;
        self.apply_fk_update_actions(
            &fk_parent,
            &fk_updates,
            meter,
            self.fk_domain(db_scope, table),
        )?;
        Ok((affected, returned))
    }

    /// Resolve a table's `EXCLUDE` constraints for one statement (spec/design/gist.md §7): each
    /// constraint with its backing index resolved — the partial predicate (§7.1) and, for a btree
    /// exclusion (§7.2), the ordered key. A backing index whose stored predicate did not parse is
    /// `XX003` (unparsable-definitions.md §3.4): such a constraint cannot be enforced.
    pub(crate) fn exclusion_checks(&self, table: &Table) -> Result<Vec<ExclusionCheck>> {
        let mut out = Vec::with_capacity(table.exclusions.len());
        for exc in &table.exclusions {
            let def = table
                .indexes
                .iter()
                .find(|i| i.name == exc.index)
                .ok_or_else(|| {
                    EngineError::data_corrupted("an exclusion constraint has its backing index")
                })?;
            let rindex = self.resolve_index(table, def)?;
            out.push(self.new_exclusion_check(table, exc, def, rindex)?);
        }
        Ok(out)
    }

    /// Resolve one exclusion constraint for a statement over its resolved backing index (gist.md
    /// §7). A host operator element resolves its operator over (type, type) from the current
    /// registry (a missing one is resolution's `42883`) and verifies its function against the
    /// backing index's recorded dependency (`XX002` when its component or version changed: the
    /// constraint refuses writes until REINDEX re-records it; builtin-registration.md §7 step 7d).
    pub(crate) fn new_exclusion_check(
        &self,
        table: &Table,
        exc: &ExclusionConstraint,
        def: &IndexDef,
        rindex: ResolvedIndex,
    ) -> Result<ExclusionCheck> {
        let mut recheck: Vec<Option<RExpr>> = Vec::new();
        if exc.elements.iter().any(|el| el.is_host()) {
            // The operator resolves as `col SYMBOL right` against the table plus one synthetic
            // column of the element's type (`right`, at ordinal ncols), so one evaluation compares
            // two rows' values.
            for el in &exc.elements {
                recheck.push(if el.is_host() {
                    Some(self.exclusion_recheck(table, def, &exc.name, el)?)
                } else {
                    None
                });
            }
        }
        Ok(ExclusionCheck {
            exc: exc.clone(),
            rindex,
            table: table.name.clone(),
            ncols: table.columns.len(),
            recheck,
        })
    }

    /// Resolve a host exclusion element's operator as `col SYMBOL right` over `table`'s columns and
    /// a synthetic `right` column (ordinal `ncols`) of the column's type.
    fn exclusion_recheck(
        &self,
        table: &Table,
        def: &IndexDef,
        name: &str,
        el: &ExclusionElement,
    ) -> Result<RExpr> {
        let mut wide = table.clone();
        let mut right = table.columns[el.column].clone();
        right.name = "right".to_string();
        while wide.columns.iter().any(|c| c.name == right.name) {
            right.name.push('_');
        }
        let text = format!(
            "{} {} {}",
            crate::parser::quote_identifier(&table.columns[el.column].name),
            el.symbol(),
            crate::parser::quote_identifier(&right.name)
        );
        wide.columns.push(right);
        let ast = crate::parser::parse_expression(&text)?;
        let bindings = self.host_registry().for_bindings(&def.host_deps)?;
        let scope = Scope::index(self, &wide).with_bindings(&bindings);
        let node = resolve_boolean_filter_unfolded(&scope, &ast, &mut ParamTypes::default())?;
        let reg = self.host_registry();
        if let Some(stale) = super::ddl::first_stale_host_call(&node, reg, &def.host_deps) {
            return Err(EngineError::new(
                SqlState::CollationVersionMismatch,
                format!(
                    "exclusion constraint {name} depends on host function {stale} whose registered \
                     component/version no longer matches the file; the constraint refuses writes \
                     until its index is rebuilt"
                ),
            ));
        }
        Ok(node)
    }

    /// Whether `row` participates in an exclusion constraint at all: always, unless the constraint
    /// is partial and its predicate is not TRUE for the row (gist.md §7.1 — PostgreSQL's partial
    /// exclusion; the predicate eval is unmetered, like a partial index's).
    pub(crate) fn exclusion_participates(&self, chk: &ExclusionCheck, row: &Row) -> Result<bool> {
        let rng = self.session.statement_rng();
        let env = EvalEnv {
            exec: self,
            params: &[],
            outer: &[],
            rng: &rng,
            ctes: CteCtx::empty(),
            host_batch: None,
        };
        index_row_qualifies(&chk.rindex, row, &env)
    }

    /// A row's exclusion probe key (gist.md §7), or `None` when the row can never conflict: its
    /// predicate is not TRUE (§7.1), an excluded column is NULL (the NULL rule), or a `&&` column
    /// holds the empty range. A btree exclusion's key (§7.2) is the backing ordered index's slot
    /// prefix — two participating rows conflict iff their prefixes are equal, exactly UNIQUE's
    /// rule — and a GiST exclusion's the conjunction query.
    pub(crate) fn exclusion_key(
        &self,
        chk: &ExclusionCheck,
        columns: &[Column],
        col_types: &[ColType],
        colls: &[Option<std::sync::Arc<Collation>>],
        row: &Row,
    ) -> Result<Option<ExclusionKey>> {
        if chk.rindex.kind == IndexKind::Btree {
            // `index_prefix` applies the predicate and the NULL rule.
            return Ok(self
                .index_prefix(col_types, colls, &chk.rindex, row)?
                .map(ExclusionKey::Btree));
        }
        if !self.exclusion_participates(chk, row)? {
            return Ok(None);
        }
        // A host operator's recheck needs the probing row (builtin-registration.md §7 step 7d).
        let probe_row = (!chk.recheck.is_empty()).then(|| row.clone());
        Ok(exclusion_probe_query(columns, &chk.exc, row)?
            .map(|(q, s)| ExclusionKey::Gist(q, s, probe_row)))
    }

    /// The stored row a participating new row conflicts with under one exclusion constraint
    /// (gist.md §7), skipping the rows this statement rewrites (`rewritten` storage keys — an
    /// UPDATE's vacated old rows; empty for INSERT). Returns the conflicting stored row with the
    /// least storage key (a deterministic `Detail` — error-fields.md §9.2), or `None`. The backing
    /// index holds only participating rows (a partial index), so every hit participates.
    pub(crate) fn exclusion_stored_conflict(
        &self,
        snap: &Snapshot,
        chk: &ExclusionCheck,
        key: &ExclusionKey,
        rewritten: &HashSet<&[u8]>,
    ) -> Result<Option<Row>> {
        let Some(hit) = self.exclusion_conflict_key(snap, chk, key, rewritten)? else {
            return Ok(None);
        };
        // A matched entry always names a stored row; one that does not is a corrupt index.
        let row = snap.store(&chk.table).get(&hit)?.ok_or_else(|| {
            EngineError::data_corrupted("an exclusion index entry references a stored row")
        })?;
        Ok(Some(row))
    }

    /// The least storage key of a stored row outside `rewritten` that a participating row with
    /// probe key `key` conflicts with under one exclusion constraint (gist.md §7), found through
    /// the backing index as the write path probes it. The integrity check passes the row's own
    /// storage key as `rewritten` (spec/design/integrity-check.md §3.4).
    pub(crate) fn exclusion_conflict_key(
        &self,
        snap: &Snapshot,
        chk: &ExclusionCheck,
        key: &ExclusionKey,
        rewritten: &HashSet<&[u8]>,
    ) -> Result<Option<Vec<u8>>> {
        Ok(match key {
            ExclusionKey::Btree(prefix) => {
                // Entries sharing the prefix sit adjacent in storage-key order (indexes.md §8).
                let istore = snap.index_store(&chk.rindex.name);
                istore
                    .range_entries(&unique_probe_bound(prefix))?
                    .into_iter()
                    .map(|(ekey, _)| ekey[prefix.len()..].to_vec())
                    .find(|suffix| !rewritten.contains(suffix.as_slice()))
            }
            ExclusionKey::Gist(query, strats, probe_row) => {
                let Some(tree) = snap.gist_tree(&chk.rindex.name) else {
                    return Ok(None);
                };
                let hits = tree.search(query, strats, None)?.0;
                let Some(probe_row) = probe_row.as_ref().filter(|_| !chk.recheck.is_empty()) else {
                    return Ok(hits
                        .into_iter()
                        .filter(|h| !rewritten.contains(h.as_slice()))
                        .min());
                };
                // A host operator's consistent may admit too much: the least candidate the
                // operator confirms is the conflict (builtin-registration.md §7 step 7d).
                let mut hits: Vec<Vec<u8>> = hits
                    .into_iter()
                    .filter(|h| !rewritten.contains(h.as_slice()))
                    .collect();
                hits.sort();
                let store = snap.store(&chk.table);
                for hit in hits {
                    let other = store.get(&hit)?.ok_or_else(|| {
                        EngineError::data_corrupted(
                            "an exclusion index entry references a stored row",
                        )
                    })?;
                    if exclusion_row_conflicts(self, chk, &other, probe_row)? {
                        return Ok(Some(hit));
                    }
                }
                None
            }
        })
    }

    /// Whether a proposed `ON CONFLICT DO NOTHING` row conflicts under one exclusion constraint with
    /// a stored row or with an insert this statement already planned (`planned`) — the row-at-a-time
    /// visibility upsert.md §3 reproduces (gist.md §7).
    #[allow(clippy::too_many_arguments)]
    fn exclusion_conflicts_planned(
        &self,
        snap: &Snapshot,
        chk: &ExclusionCheck,
        columns: &[Column],
        col_types: &[ColType],
        colls: &[Option<std::sync::Arc<Collation>>],
        row: &Row,
        planned: &[Row],
    ) -> Result<bool> {
        let Some(key) = self.exclusion_key(chk, columns, col_types, colls, row)? else {
            return Ok(false);
        };
        if self
            .exclusion_stored_conflict(snap, chk, &key, &HashSet::new())?
            .is_some()
        {
            return Ok(true);
        }
        for p in planned {
            if let Some(pk) = self.exclusion_key(chk, columns, col_types, colls, p)?
                && exclusion_keys_conflict(self, columns, chk, &key, row, &pk, p)?
            {
                return Ok(true);
            }
        }
        Ok(false)
    }

    /// Validate the participating rows `rows` of one statement against a table's exclusion
    /// constraints (gist.md §7), in constraint (name) order: each must conflict with no stored row
    /// outside `rewritten` and with no earlier row of `rows` (pairwise — the backing index holds only
    /// stored rows). The first conflict traps `23P01` with PostgreSQL's "conflicts with existing key"
    /// `Detail`. Unmetered validation, before any write.
    pub(crate) fn validate_exclusions(
        &self,
        db_scope: Option<&str>,
        table: &str,
        relation: &str,
        rows: &[&Row],
        rewritten: &HashSet<&[u8]>,
    ) -> Result<()> {
        let snap = self.relation_snap(db_scope, table);
        let Some(tdef) = snap.table(table) else {
            return Ok(());
        };
        if tdef.exclusions.is_empty() || rows.is_empty() {
            return Ok(());
        }
        let tcols = tdef.columns.clone();
        let checks = self.exclusion_checks(tdef)?;
        let col_types: Vec<ColType> = snap.store(table).col_types().to_vec();
        let colls = self.column_collations(&tcols);
        for chk in &checks {
            let mut keys: Vec<Option<ExclusionKey>> = Vec::with_capacity(rows.len());
            for row in rows {
                keys.push(self.exclusion_key(chk, &tcols, &col_types, &colls, row)?);
            }
            for (i, row) in rows.iter().enumerate() {
                let Some(key) = &keys[i] else { continue };
                if let Some(other) = self.exclusion_stored_conflict(snap, chk, key, rewritten)? {
                    return Err(EngineError::exclusion_violation(relation, &chk.exc.name)
                        .with_detail(
                            self.exclusion_detail(relation, &tcols, &chk.exc, row, &other, true),
                        ));
                }
            }
            for i in 0..rows.len() {
                let Some(ki) = &keys[i] else { continue };
                for j in 0..i {
                    let Some(kj) = &keys[j] else { continue };
                    if exclusion_keys_conflict(self, &tcols, chk, ki, rows[i], kj, rows[j])? {
                        return Err(EngineError::exclusion_violation(relation, &chk.exc.name)
                            .with_detail(self.exclusion_detail(
                                relation, &tcols, &chk.exc, rows[i], rows[j], true,
                            )));
                    }
                }
            }
        }
        Ok(())
    }

    /// Evaluate the table's CHECK constraints on one candidate row (constraints.md §4.4): TRUE
    /// and NULL pass, the first FALSE traps 23514. Shared by the ON CONFLICT insert + DO UPDATE
    /// paths. Metered expression work (operator_eval); the per-statement `rng` is shared.
    pub(crate) fn eval_checks(
        &self,
        checks: &[(String, RExpr)],
        row: &Row,
        rng: &crate::seam::StmtRng,
        relation: &str,
        meter: &mut Meter,
    ) -> Result<()> {
        if checks.is_empty() {
            return Ok(());
        }
        meter.checkpoint()?;
        let env = EvalEnv {
            exec: self,
            params: &[],
            outer: &[],
            rng,
            ctes: CteCtx::empty(),
            host_batch: None,
        };
        for (name, rexpr) in checks {
            if matches!(rexpr.eval(row, &env, meter)?, Value::Bool(false)) {
                return Err(EngineError::check_violation(relation, name)
                    .with_detail(self.failing_row_detail(relation, row)));
            }
        }
        Ok(())
    }

    /// Build + coerce one INSERT candidate row in column order (constraints.md §7 step 1): an
    /// omitted column takes its default — a constant, or its expression evaluated for this row
    /// through the shared per-statement seam/clock (constraints.md §2; `eval_default` charges
    /// `operator_eval` for an expression default). NOT NULL is enforced over the COMPLETE row, so a
    /// later column's coercion/default error wins over an earlier NULL, and the 23502 can carry the
    /// whole failing row (PostgreSQL's order — error-fields.md §9.5). A column-store failure
    /// (23502/22003/22001) is stamped with the target relation, which is in scope here, not inside
    /// the coercion (error-fields.md §4).
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn build_insert_row(
        &self,
        columns: &[Column],
        col_types: &[ColType],
        provided: &[Option<usize>],
        values: &[Value],
        default_exprs: &[Option<RExpr>],
        rng: &crate::seam::StmtRng,
        meter: &mut Meter,
        relation: &str,
    ) -> Result<Row> {
        self.build_insert_row_from(
            columns,
            col_types,
            provided,
            |p| values[p].clone(),
            default_exprs,
            rng,
            meter,
            relation,
        )
    }

    /// [`Self::build_insert_row`] over a source row the caller no longer needs: each provided value
    /// moves out of `values` instead of being cloned (a column list names each source slot once).
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn build_insert_row_owned(
        &self,
        columns: &[Column],
        col_types: &[ColType],
        provided: &[Option<usize>],
        values: &mut [Value],
        default_exprs: &[Option<RExpr>],
        rng: &crate::seam::StmtRng,
        meter: &mut Meter,
        relation: &str,
    ) -> Result<Row> {
        self.build_insert_row_from(
            columns,
            col_types,
            provided,
            |p| std::mem::replace(&mut values[p], Value::Null),
            default_exprs,
            rng,
            meter,
            relation,
        )
    }

    #[allow(clippy::too_many_arguments)]
    fn build_insert_row_from(
        &self,
        columns: &[Column],
        col_types: &[ColType],
        provided: &[Option<usize>],
        mut value: impl FnMut(usize) -> Value,
        default_exprs: &[Option<RExpr>],
        rng: &crate::seam::StmtRng,
        meter: &mut Meter,
        relation: &str,
    ) -> Result<Row> {
        let mut row = Vec::with_capacity(columns.len());
        let mut null_col: Option<usize> = None;
        let mut has_generated = false;
        for (i, col) in columns.iter().enumerate() {
            // A stored generated column's slot is a placeholder until the base row is built
            // (generated-columns.md §3.1); `default_exprs[i]` holds its resolved expression.
            if col.generated.is_some() {
                if let Some(p) = provided[i] {
                    let _ = value(p); // an all-DEFAULT VALUES slot (anything else was 428C9)
                }
                has_generated = true;
                row.push(Value::Null);
                continue;
            }
            let candidate = match provided[i] {
                Some(p) => value(p),
                None => self.eval_default(col, default_exprs[i].as_ref(), rng, meter)?,
            };
            if col.not_null && matches!(candidate, Value::Null) {
                // The domain check is part of the value's assignment, before the column's own
                // NOT NULL (domain.md §4).
                self.enforce_column_domain(col, &Value::Null, rng, meter)?;
                null_col.get_or_insert(i);
                row.push(Value::Null);
                continue;
            }
            let v = self
                .metered_store(meter, |iz| {
                    coerce_for_store(
                        candidate,
                        &col_types[i],
                        Typmod::of_column(col),
                        col.not_null,
                        &col.name,
                        iz,
                    )
                })
                .map_err(|e| {
                    let e = assignment_hint(e.with_table(relation));
                    match provided[i] {
                        Some(p) => e.at_slot(p),
                        None => e,
                    }
                })?;
            self.enforce_column_domain(col, &v, rng, meter)?;
            row.push(v);
        }
        if has_generated {
            self.compute_generated(
                columns,
                col_types,
                default_exprs,
                &mut row,
                rng,
                meter,
                relation,
                &mut null_col,
            )?;
        }
        if let Some(i) = null_col {
            return Err(self.not_null_row_violation(relation, &columns[i].name, &row));
        }
        Ok(row)
    }

    /// 23502 for a NULL in NOT NULL `column` of the complete candidate `row` (error-fields.md §9.5).
    pub(crate) fn not_null_row_violation(
        &self,
        relation: &str,
        column: &str,
        row: &Row,
    ) -> EngineError {
        EngineError::not_null_violation(column)
            .with_table(relation)
            .with_detail(self.failing_row_detail(relation, row))
    }

    /// Whether a candidate row conflicts with a COMMITTED row on the primary key or any unique
    /// index (the no-target `DO NOTHING` skip test — spec/design/upsert.md §2). NULLS DISTINCT:
    /// a unique tuple with any NULL component never conflicts.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn row_conflicts_committed(
        &self,
        snap: &Snapshot,
        table: &str,
        col_types: &[ColType],
        colls: &[Option<std::sync::Arc<Collation>>],
        pk: &[(usize, Type)],
        rindexes: &[ResolvedIndex],
        row: &Row,
    ) -> Result<bool> {
        if !pk.is_empty()
            && snap
                .store(table)
                .get(&encode_pk_key(pk, col_types, colls, row)?)?
                .is_some()
        {
            return Ok(true);
        }
        for rindex in rindexes.iter().filter(|d| d.unique) {
            let Some(prefix) = self.index_prefix(col_types, colls, rindex, row)? else {
                continue;
            };
            if !snap
                .index_store(&rindex.name)
                .range_entries(&unique_probe_bound(&prefix))?
                .is_empty()
            {
                return Ok(true);
            }
        }
        Ok(false)
    }

    /// Fold globally-uncorrelated subqueries in a DO UPDATE's SET/WHERE once (their cost is added
    /// a single time — cost.md §3), exactly as UPDATE folds its assignment/filter subqueries.
    pub(crate) fn fold_conflict_plan(
        &self,
        plan: &mut Option<ConflictPlan>,
        bound: &[Value],
        accrued: &mut i64,
    ) -> Result<()> {
        if let Some(ConflictPlan {
            action:
                ConflictActionPlan::DoUpdate {
                    assignments,
                    filter,
                    visibility,
                    ..
                },
            ..
        }) = plan
        {
            for (_, q) in visibility {
                self.fold_uncorrelated_in_rexpr(q, bound, CteCtx::empty(), accrued)?;
            }
            for ap in assignments {
                self.fold_uncorrelated_in_rexpr(&mut ap.source, bound, CteCtx::empty(), accrued)?;
            }
            if let Some(f) = filter {
                self.fold_uncorrelated_in_rexpr(f, bound, CteCtx::empty(), accrued)?;
            }
        }
        Ok(())
    }

    /// Dispatch the validated candidate rows to the plain or the ON CONFLICT insert path, shared
    /// by both INSERT sources. Returns `(rows affected, RETURNING rows)`: a plain insert affects
    /// every candidate row; an ON CONFLICT may insert, update, or skip (spec/design/upsert.md §3).
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn run_insert_rows(
        &mut self,
        table: &str,
        db_scope: Option<&str>,
        columns: &[Column],
        pk: &[(usize, Type)],
        checks: &[(String, RExpr)],
        view_checks: &[(String, RExpr)],
        default_exprs: &[Option<RExpr>],
        rng: &crate::seam::StmtRng,
        provided: &[Option<usize>],
        rows: Vec<Vec<Value>>,
        conflict: Option<&ConflictPlan>,
        returning: Option<&[RExpr]>,
        params: &[Value],
        ctes: CteCtx,
        meter: &mut Meter,
    ) -> Result<(i64, Option<Vec<Vec<Value>>>)> {
        match conflict {
            // ON CONFLICT is reached only for a reserved scope (an attachment target is 0A000 in
            // `execute_insert`). Keep `db_scope` so generated parent-side FK actions retain main
            // versus temp.
            Some(plan) => self.insert_rows_on_conflict(
                table,
                db_scope,
                columns,
                pk,
                checks,
                view_checks,
                default_exprs,
                rng,
                provided,
                rows,
                plan,
                returning,
                params,
                ctes,
                meter,
            ),
            None => {
                let inserted = rows.len() as i64;
                let rindexes = match self.table_scoped(db_scope, table) {
                    Some(t) => self.resolve_table_indexes(t)?,
                    None => Vec::new(),
                };
                let colls = self.column_collations(columns);
                let col_types = self.store_scoped(db_scope, table).col_types().to_vec();
                let returned = self.insert_rows(
                    table,
                    db_scope,
                    columns,
                    pk,
                    checks,
                    view_checks,
                    default_exprs,
                    &rindexes,
                    &colls,
                    &col_types,
                    rng,
                    provided,
                    rows,
                    returning,
                    params,
                    ctes,
                    meter,
                )?;
                Ok((inserted, returned))
            }
        }
    }

    /// Resolve a RETURNING item list against the target table's RETURNING scope
    /// (grammar.md §32; `Scope::returning` — the table at offset 0 plus the `old`/`new`
    /// qualifier-only pseudo-relations over the `[base | other]` projection row): aggregates are 42803 (`Forbidden`), subqueries
    /// resolve (and may correlate against either row version), output names follow §8.
    /// Returns the projection nodes and names; the item types have no consumer. The INSERT
    /// path uses this (its target borrow ends early); UPDATE/DELETE resolve inline. `alias` is an
    /// INSERT's `AS alias` (upsert.md §5), which replaces the target's label; `db` is the target's
    /// database qualifier (attached-databases.md §3), so an attachment's table resolves in its own
    /// database.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn resolve_returning(
        &self,
        db: Option<&str>,
        table: &str,
        returning: &ReturningClause,
        kind: ReturningKind,
        ctes: &[&CteBinding],
        ptypes: &mut ParamTypes,
        vw: Option<&ViewWrite>,
        alias: Option<&str>,
    ) -> Result<(Vec<RExpr>, Vec<String>, Vec<String>)> {
        let tdef = self
            .table_scoped(db, table)
            .expect("INSERT target resolved above");
        let mut scope = Scope::returning(self, tdef, kind, returning, vw, alias)?;
        scope.ctes = ctes;
        let (mut nodes, names, types, _, _) =
            resolve_projections(&scope, &returning.items, &mut AggCtx::Forbidden, ptypes)?;
        // A RETURNING list folds like a select list (planner.md §3.7).
        for n in &mut nodes {
            fold::fold_constants(self, n);
        }
        Ok((nodes, names, type_names(&types)))
    }

    /// Evaluate a resolved RETURNING projection over the affected rows (grammar.md §32,
    /// cost.md §3): per returned row, guard the ceiling, charge one `row_produced`, then
    /// evaluate each item — metered expression work, exactly a SELECT's projection (a
    /// correlated subquery re-runs here, its outer reference reading the row being
    /// returned). The evaluation row is the concatenation `[base | other]` the RETURNING
    /// scope resolved against: `others[i]` is the row's opposite version (UPDATE's old
    /// rows), `None` the all-NULL row (INSERT's old side, DELETE's new side). Callers run
    /// this after all validation and BEFORE any write.
    pub(crate) fn project_returning(
        &self,
        nodes: &[RExpr],
        rows: &[&Row],
        others: Option<&[&Row]>,
        params: &[Value],
        ctes: CteCtx,
        meter: &mut Meter,
    ) -> Result<Vec<Vec<Value>>> {
        let stmt_rng = self.session.statement_rng();
        // The written rows are in hand, so the items' host calls prefetch over a window of their
        // `[base | other]` rows (extensibility.md §4.2.1 "in-hand mutation sites").
        let batch = HostBatch::for_exprs(nodes, self.host_registry());
        let mut window = RowWindow::new();
        let env = EvalEnv {
            exec: self,
            params,
            outer: &[],
            rng: &stmt_rng,
            ctes,
            host_batch: batch.as_ref(),
        };
        let combine = |i: usize| -> Row {
            let row = rows[i];
            let mut combined = Vec::with_capacity(2 * row.len());
            combined.extend_from_slice(row);
            match others {
                Some(olds) => combined.extend_from_slice(olds[i]),
                None => combined.resize(2 * row.len(), Value::Null),
            }
            combined
        };
        let mut out = Vec::with_capacity(rows.len());
        for i in 0..rows.len() {
            meter.checkpoint()?;
            meter.charge(COSTS.row_produced);
            let owned;
            let combined: &Row = match &batch {
                Some(b) => window.set_row(b, i, rows.len(), combine, &env, meter),
                None => {
                    owned = combine(i);
                    &owned
                }
            };
            let mut vals = Vec::with_capacity(nodes.len());
            for node in nodes {
                vals.push(node.eval(combined, &env, meter)?);
            }
            meter.admit_row(&vals)?; // a RETURNING result row (memory.md §5.1)
            out.push(vals);
        }
        Ok(out)
    }

    /// Run one generated referential-action UPDATE with the remaining originating-statement cost
    /// ceiling. The nested meter live-charges the shared lifetime budget; its accrued total is then
    /// folded into the caller's statement meter without charging lifetime a second time.
    fn run_fk_action_update(
        &mut self,
        update: Update,
        params: Vec<Value>,
        meter: &mut Meter,
    ) -> Result<()> {
        meter.checkpoint()?;
        if self.session.fk_action_depth >= MAX_FK_ACTION_DEPTH {
            return Err(EngineError::new(
                SqlState::StatementTooComplex,
                format!("referential action depth exceeds the maximum of {MAX_FK_ACTION_DEPTH}"),
            ));
        }
        let saved_limit = self.session.max_cost;
        self.session.max_cost = if saved_limit > 0 {
            saved_limit.saturating_sub(meter.accrued)
        } else {
            0
        };
        self.session.fk_action_depth += 1;
        let result = self.execute_update(update, &params, CteCtx::empty());
        self.session.fk_action_depth -= 1;
        self.session.max_cost = saved_limit;
        let out = result?;
        meter.accrued = meter.accrued.saturating_add(out.cost());
        meter.checkpoint()
    }

    /// DELETE sibling of [`run_fk_action_update`].
    fn run_fk_action_delete(
        &mut self,
        delete: Delete,
        params: Vec<Value>,
        meter: &mut Meter,
    ) -> Result<()> {
        meter.checkpoint()?;
        if self.session.fk_action_depth >= MAX_FK_ACTION_DEPTH {
            return Err(EngineError::new(
                SqlState::StatementTooComplex,
                format!("referential action depth exceeds the maximum of {MAX_FK_ACTION_DEPTH}"),
            ));
        }
        let saved_limit = self.session.max_cost;
        self.session.max_cost = if saved_limit > 0 {
            saved_limit.saturating_sub(meter.accrued)
        } else {
            0
        };
        self.session.fk_action_depth += 1;
        let result = self.execute_delete(delete, &params, CteCtx::empty());
        self.session.fk_action_depth -= 1;
        self.session.max_cost = saved_limit;
        let out = result?;
        meter.accrued = meter.accrued.saturating_add(out.cost());
        meter.checkpoint()
    }

    /// Apply one inbound FK's generated DELETE-side action to `old_tuples`. `temp` is the FK's
    /// domain.
    fn run_fk_delete_action(
        &mut self,
        parent: &Table,
        child: &Table,
        fk: &ForeignKeyConstraint,
        old_tuples: &[Vec<Value>],
        temp: bool,
        meter: &mut Meter,
    ) -> Result<()> {
        if old_tuples.is_empty() {
            return Ok(());
        }
        let target = FkTarget(std::sync::Arc::new(
            self.new_fk_keyed_target(parent, fk, old_tuples, None, temp)?,
        ));
        // The generated statement names the child in the FK's own domain (temp-tables.md §8).
        let db = Some(if temp { "temp" } else { "main" }.to_string());
        match fk.on_delete {
            FkAction::Cascade => self.run_fk_action_delete(
                Delete {
                    table: child.name.clone(),
                    table_pos: SrcPos::NONE,
                    db,
                    alias: None,
                    filter: None,
                    returning: None,
                    fk_target: Some(target),
                },
                Vec::new(),
                meter,
            ),
            FkAction::SetNull | FkAction::SetDefault => {
                let assignments = fk
                    .columns
                    .iter()
                    .map(|&column| crate::ast::Assignment {
                        column: child.columns[column].name.clone(),
                        pos: SrcPos::NONE,
                        field: None,
                        is_default: fk.on_delete == FkAction::SetDefault,
                        value: Expr::Literal(Literal::Null, SrcPos::NONE),
                    })
                    .collect();
                self.run_fk_action_update(
                    Update {
                        table: child.name.clone(),
                        table_pos: SrcPos::NONE,
                        db,
                        alias: None,
                        assignments,
                        filter: None,
                        returning: None,
                        fk_target: Some(target),
                    },
                    Vec::new(),
                    meter,
                )
            }
            FkAction::NoAction | FkAction::Restrict => Ok(()),
        }
    }

    /// Apply one inbound FK's generated UPDATE-side action. `transitions` is the parent batch's
    /// positional old/new referenced values, already filtered to rows whose tuple changed. `temp`
    /// is the FK's domain.
    fn run_fk_update_action(
        &mut self,
        parent: &Table,
        child: &Table,
        fk: &ForeignKeyConstraint,
        transitions: &[(Vec<Value>, Vec<Value>)],
        temp: bool,
        meter: &mut Meter,
    ) -> Result<()> {
        if transitions.is_empty() {
            return Ok(());
        }
        let old_tuples: Vec<Vec<Value>> = transitions.iter().map(|x| x.0.clone()).collect();
        let new_tuples: Option<Vec<Vec<Value>>> = (fk.on_update == FkAction::Cascade)
            .then(|| transitions.iter().map(|x| x.1.clone()).collect());
        let assignments = match fk.on_update {
            // Each assignment is a placeholder self-reference; execute_update substitutes the
            // row's mapped new value before coercion and validation (constraints.md §6.6
            // "Keyed target").
            FkAction::Cascade => fk
                .columns
                .iter()
                .map(|&column| crate::ast::Assignment {
                    column: child.columns[column].name.clone(),
                    pos: SrcPos::NONE,
                    field: None,
                    is_default: false,
                    value: Expr::Column(child.columns[column].name.clone(), SrcPos::NONE),
                })
                .collect(),
            FkAction::SetNull | FkAction::SetDefault => fk
                .columns
                .iter()
                .map(|&column| crate::ast::Assignment {
                    column: child.columns[column].name.clone(),
                    pos: SrcPos::NONE,
                    field: None,
                    is_default: fk.on_update == FkAction::SetDefault,
                    value: Expr::Literal(Literal::Null, SrcPos::NONE),
                })
                .collect(),
            FkAction::NoAction | FkAction::Restrict => return Ok(()),
        };
        let target = FkTarget(std::sync::Arc::new(self.new_fk_keyed_target(
            parent,
            fk,
            &old_tuples,
            new_tuples.as_deref(),
            temp,
        )?));
        self.run_fk_action_update(
            Update {
                table: child.name.clone(),
                table_pos: SrcPos::NONE,
                db: Some(if temp { "temp" } else { "main" }.to_string()),
                alias: None,
                assignments,
                filter: None,
                returning: None,
                fk_target: Some(target),
            },
            Vec::new(),
            meter,
        )
    }

    /// Validate every deferred check after the recursive write closure reaches a fixed point (or,
    /// inside a data-modifying `WITH`, after the whole statement — writable-cte.md §7), in queue
    /// order. Taking the queue avoids borrowing session state while probing the final snapshot.
    pub(crate) fn flush_fk_deferred_checks(&mut self, meter: &mut Meter) -> Result<()> {
        let checks = std::mem::take(&mut *self.session.fk_deferred_checks.borrow_mut());
        for check in checks {
            match check {
                FkDeferredCheck::Child {
                    relation,
                    columns,
                    fk,
                    probe,
                    row,
                    temp,
                } => self.fk_child_verdict(&relation, &columns, &fk, probe.as_ref(), &row, temp)?,
                FkDeferredCheck::Parent {
                    parent,
                    child_table,
                    fk,
                    probe,
                    values,
                    update,
                    temp,
                } => {
                    if update && self.fk_probe_hits(&probe, &parent.name, temp)? {
                        continue;
                    }
                    if self.fk_child_references(
                        &child_table,
                        &fk,
                        &parent,
                        &values,
                        probe.bytes(),
                        temp,
                        meter,
                    )? {
                        return Err(EngineError::fk_violation_delete(
                            &parent.name,
                            &fk.name,
                            &child_table,
                        )
                        .with_detail(self.fk_parent_detail(
                            &parent,
                            &fk,
                            &child_table,
                            &values,
                        )));
                    }
                }
            }
        }
        Ok(())
    }

    /// Settle one child row's foreign-key check (constraints.md §6.4) once the caller has handled
    /// this statement's own batch: `probe` is the row's parent probe, or `None` when MATCH FULL
    /// rejects a partly-NULL tuple (§6.3). Inside a data-modifying `WITH` the check is queued for
    /// the end of the whole statement instead, so a parent a LATER sub-statement writes satisfies it
    /// (writable-cte.md §7).
    pub(crate) fn fk_child_check(
        &self,
        relation: &str,
        columns: &[Column],
        fk: &ForeignKeyConstraint,
        probe: Option<FkProbe>,
        row: &Row,
        temp: bool,
    ) -> Result<()> {
        if self.session.fk_statement_defer {
            self.session
                .fk_deferred_checks
                .borrow_mut()
                .push(FkDeferredCheck::Child {
                    relation: relation.to_string(),
                    columns: columns.to_vec(),
                    fk: fk.clone(),
                    probe,
                    row: row.clone(),
                    temp,
                });
            return Ok(());
        }
        self.fk_child_verdict(relation, columns, fk, probe.as_ref(), row, temp)
    }

    /// The immediate child-side verdict behind [`fk_child_check`](Engine::fk_child_check).
    fn fk_child_verdict(
        &self,
        relation: &str,
        columns: &[Column],
        fk: &ForeignKeyConstraint,
        probe: Option<&FkProbe>,
        row: &Row,
        temp: bool,
    ) -> Result<()> {
        let Some(probe) = probe else {
            return Err(EngineError::fk_violation_match_full(relation, &fk.name));
        };
        if !self.fk_probe_hits(probe, &fk.ref_table, temp)? {
            return Err(EngineError::fk_violation_insert(relation, &fk.name)
                .with_detail(self.fk_child_detail(relation, columns, fk, row)));
        }
        Ok(())
    }

    /// A DML target's foreign keys and their domain (temp-tables.md §8): the table's own FKs read
    /// from its domain snapshot, so an explicit `main`/`temp` qualifier survives a same-named
    /// table of the other domain. An attached-database table has none.
    pub(crate) fn target_foreign_keys(
        &self,
        scope: Option<&str>,
        table: &str,
    ) -> (Vec<ForeignKeyConstraint>, bool) {
        match self.fk_domain(scope, table) {
            None => (Vec::new(), false),
            Some(temp) => (
                self.fk_snap(temp)
                    .table(table)
                    .map(|t| t.foreign_keys.clone())
                    .unwrap_or_default(),
                temp,
            ),
        }
    }

    /// Parent DELETE action closure. Write actions run first for every inbound FK; NO ACTION /
    /// RESTRICT then inspect the resulting state. The writable-CTE read pin is temporarily removed
    /// so generated DML sees the parent and earlier generated writes in the transaction working set.
    pub(crate) fn apply_fk_delete_actions(
        &mut self,
        parent: &Table,
        rows: &[(Vec<u8>, Row)],
        meter: &mut Meter,
        domain: Option<bool>,
    ) -> Result<()> {
        if rows.is_empty() {
            return Ok(());
        }
        // An attached-database table has no foreign keys (attached-databases.md §8).
        let Some(temp) = domain else {
            return Ok(());
        };
        // Inside a data-modifying WITH the checks wait for the end of the whole statement
        // (writable-cte.md §7); otherwise the outermost closure settles them.
        let root = self.session.fk_action_depth == 0 && !self.session.fk_statement_defer;
        if root {
            assert!(
                self.session.fk_deferred_checks.borrow().is_empty(),
                "foreign-key deferred-check queue leaked across statements"
            );
        }
        let saved_pin = self.session.read_pin.take();
        let mut result = (|| {
            let referencers = self.fk_referencers(&parent.name, temp);
            let parent_colls = self.column_collations(&parent.columns);
            for (child_name, fk) in &referencers {
                if matches!(fk.on_delete, FkAction::NoAction | FkAction::Restrict) {
                    continue;
                }
                let child = self
                    .fk_snap(temp)
                    .table(child_name)
                    .ok_or_else(|| {
                        crate::error::EngineError::data_corrupted("foreign-key child exists")
                    })?
                    .clone();
                let mut old_tuples = Vec::new();
                for (_, row) in rows {
                    if fk_probe(fk, parent, &parent_colls, row, &fk.ref_columns)?.is_some() {
                        old_tuples.push(fk.ref_columns.iter().map(|&i| row[i].clone()).collect());
                    }
                }
                self.run_fk_delete_action(parent, &child, fk, &old_tuples, temp, meter)?;
            }
            for (child_name, fk) in &referencers {
                if !matches!(fk.on_delete, FkAction::NoAction | FkAction::Restrict) {
                    continue;
                }
                for (_, row) in rows {
                    let Some(probe) = fk_probe(fk, parent, &parent_colls, row, &fk.ref_columns)?
                    else {
                        continue;
                    };
                    self.session
                        .fk_deferred_checks
                        .borrow_mut()
                        .push(FkDeferredCheck::Parent {
                            parent: parent.clone(),
                            child_table: child_name.clone(),
                            fk: fk.clone(),
                            probe,
                            values: fk.ref_columns.iter().map(|&i| row[i].clone()).collect(),
                            update: false,
                            temp,
                        });
                }
            }
            Ok(())
        })();
        if result.is_ok() && root {
            result = self.flush_fk_deferred_checks(meter);
        }
        self.session.read_pin = saved_pin;
        if root {
            self.session.fk_deferred_checks.borrow_mut().clear();
        }
        result
    }

    /// Parent UPDATE action closure, parallel to [`apply_fk_delete_actions`].
    pub(crate) fn apply_fk_update_actions(
        &mut self,
        parent: &Table,
        updates: &[(Vec<u8>, Vec<u8>, Row, Row)],
        meter: &mut Meter,
        domain: Option<bool>,
    ) -> Result<()> {
        if updates.is_empty() {
            return Ok(());
        }
        // An attached-database table has no foreign keys (attached-databases.md §8).
        let Some(temp) = domain else {
            return Ok(());
        };
        // Inside a data-modifying WITH the checks wait for the end of the whole statement
        // (writable-cte.md §7); otherwise the outermost closure settles them.
        let root = self.session.fk_action_depth == 0 && !self.session.fk_statement_defer;
        if root {
            assert!(
                self.session.fk_deferred_checks.borrow().is_empty(),
                "foreign-key deferred-check queue leaked across statements"
            );
        }
        let saved_pin = self.session.read_pin.take();
        let mut result = (|| {
            let referencers = self.fk_referencers(&parent.name, temp);
            let parent_colls = self.column_collations(&parent.columns);
            for (child_name, fk) in &referencers {
                if matches!(fk.on_update, FkAction::NoAction | FkAction::Restrict) {
                    continue;
                }
                let child = self
                    .fk_snap(temp)
                    .table(child_name)
                    .ok_or_else(|| {
                        crate::error::EngineError::data_corrupted("foreign-key child exists")
                    })?
                    .clone();
                let mut transitions = Vec::new();
                for (_, _, new_row, old_row) in updates {
                    let Some(old_probe) =
                        fk_probe(fk, parent, &parent_colls, old_row, &fk.ref_columns)?
                    else {
                        continue;
                    };
                    let new_probe = fk_probe(fk, parent, &parent_colls, new_row, &fk.ref_columns)?;
                    if new_probe
                        .as_ref()
                        .is_some_and(|p| p.bytes() == old_probe.bytes())
                    {
                        continue;
                    }
                    transitions.push((
                        fk.ref_columns.iter().map(|&i| old_row[i].clone()).collect(),
                        fk.ref_columns.iter().map(|&i| new_row[i].clone()).collect(),
                    ));
                }
                self.run_fk_update_action(parent, &child, fk, &transitions, temp, meter)?;
            }
            for (child_name, fk) in &referencers {
                if !matches!(fk.on_update, FkAction::NoAction | FkAction::Restrict) {
                    continue;
                }
                for (_, _, new_row, old_row) in updates {
                    let Some(old_probe) =
                        fk_probe(fk, parent, &parent_colls, old_row, &fk.ref_columns)?
                    else {
                        continue;
                    };
                    let new_probe = fk_probe(fk, parent, &parent_colls, new_row, &fk.ref_columns)?;
                    if new_probe
                        .as_ref()
                        .is_some_and(|p| p.bytes() == old_probe.bytes())
                    {
                        continue;
                    }
                    self.session
                        .fk_deferred_checks
                        .borrow_mut()
                        .push(FkDeferredCheck::Parent {
                            parent: parent.clone(),
                            child_table: child_name.clone(),
                            fk: fk.clone(),
                            probe: old_probe,
                            values: fk.ref_columns.iter().map(|&i| old_row[i].clone()).collect(),
                            update: true,
                            temp,
                        });
                }
            }
            Ok(())
        })();
        if result.is_ok() && root {
            result = self.flush_fk_deferred_checks(meter);
        }
        self.session.read_pin = saved_pin;
        if root {
            self.session.fk_deferred_checks.borrow_mut().clear();
        }
        result
    }

    /// Analyze and run a DELETE: resolve the table and optional predicate, collect
    /// the keys of matching rows (only a TRUE predicate matches — Kleene), then
    /// remove them. No WHERE deletes every row. Keys are collected before mutating
    /// so the map is not modified while iterating.
    pub(crate) fn execute_delete(
        &mut self,
        del: Delete,
        params: &[Value],
        ctx: CteCtx,
    ) -> Result<Outcome> {
        // The error names the target's database (spec/design/error-fields.md §12).
        let db = del.db.clone();
        self.execute_delete_target(del, params, ctx)
            .map_err(|e| self.stamp_database(db.as_deref(), e))
    }

    fn execute_delete_target(
        &mut self,
        mut del: Delete,
        params: &[Value],
        ctx: CteCtx,
    ) -> Result<Outcome> {
        // The statement resolves before its values are bound; a subquery plan that read one
        // restarts the statement with the values visible (estimator.md §6.1).
        let mut planning = plan_params::begin();
        let retry = planning.probing().then(|| del.clone());
        // A catalog relation is read-only (introspection.md §5): a DML target naming one is 42809,
        // checked by NAME before qualifier validation (the built-in resolves in every database).
        check_catalog_rel_write(&del.table)?;
        // A write to a READ-ONLY host attachment is 25006 before any I/O — BEFORE the existence gate (§4).
        self.check_attachment_writable(del.db.as_deref())?;
        // A write through an updatable view deletes from its base table (views.md §15); a view
        // that is not updatable is 55000.
        let vw = self.rewrite_delete_target(&mut del)?;
        // Validate an optional database qualifier on the target (attached-databases.md §3).
        self.check_table_qualifier(del.db.as_deref(), &del.table)
            .map_err(|e| e.at_target(del.table_pos.0))?;
        let table = self
            .table_scoped(del.db.as_deref(), &del.table)
            .ok_or_else(|| {
                EngineError::new(
                    SqlState::UndefinedTable,
                    format!("table does not exist: {}", del.table),
                )
                .at_target(del.table_pos.0)
            })?;
        let fk_parent = table.clone();
        // Refuse the write if any collated key is version-skewed (slice 2d, collation.md §12, XX002):
        // a DELETE must locate + remove a stored key, which a skewed encoding cannot match.
        self.ensure_collations_writable(&table.columns)?;
        // The index definitions (and the columns their entry keys read) feed phase 2's maintenance
        // (indexes.md §4).
        let ncols = table.columns.len();
        let indexes = table.indexes.clone();
        let tcolumns: Vec<Column> = if indexes.is_empty() {
            Vec::new()
        } else {
            table.columns.clone()
        };
        // The resolved column types parallel to `tcolumns` — the vehicle a composite index column's
        // key encoder needs (encoding.md §2.15); empty when there is nothing to maintain.
        let tcol_types: Vec<ColType> = if indexes.is_empty() {
            Vec::new()
        } else {
            self.store_scoped(del.db.as_deref(), &del.table)
                .col_types()
                .to_vec()
        };
        // Per-column frozen collations (over the FULL table columns, so it indexes both the FK
        // parent-side probe and the index-entry path) for the collated text key form (§2.12).
        let colls = self.column_collations(&table.columns);
        // DELETE is single-table; resolve its WHERE against a one-relation scope. The
        // RETURNING projection resolves after it (PostgreSQL's analysis order), against the
        // same scope (grammar.md §32). The statement's CTE bindings (writable-cte.md) are visible
        // so a WHERE / RETURNING sublink may reference an earlier CTE.
        let mut scope = Scope::write_target(self, table, vw.as_ref(), del.alias.as_deref());
        scope.ctes = ctx.bindings;
        let mut ptypes = ParamTypes::default();
        let mut filter = self.resolve_write_filter(
            &scope,
            table,
            vw.as_ref(),
            del.filter.as_ref(),
            &mut ptypes,
        )?;
        // RETURNING resolves against its own scope: DELETE's base row IS the old row
        // (bare = `old.` = the deleted values; `new.` is the all-NULL side — grammar.md §32).
        let mut ret = match &del.returning {
            Some(returning) => {
                let mut rscope = Scope::returning(
                    self,
                    table,
                    ReturningKind::Delete,
                    returning,
                    vw.as_ref(),
                    del.alias.as_deref(),
                )?;
                rscope.ctes = ctx.bindings;
                let (mut nodes, names, types, _, _) = resolve_projections(
                    &rscope,
                    &returning.items,
                    &mut AggCtx::Forbidden,
                    &mut ptypes,
                )?;
                // A RETURNING list folds like a select list (planner.md §3.7).
                for n in &mut nodes {
                    fold::fold_constants(self, n);
                }
                Some((nodes, names, type_names(&types)))
            }
            None => None,
        };
        let bound = plan_params::bind_part_params(params, ptypes, &self.input_zone())?;
        // From here the target scan is planned with the bound values (the custom plan).
        if planning.bind(&bound) {
            let retry = retry.expect("a probing boundary keeps its statement");
            return plan_params::restart(&bound, || self.execute_delete(retry, params, ctx));
        }

        // Fold globally-uncorrelated subqueries (in the WHERE or the RETURNING list) once
        // (their cost is added a single time — spec/design/grammar.md §26, cost.md §3); a
        // correlated one stays and re-runs per row via the per-row outer environment below.
        // The uncorrelated execution reads the pre-DELETE snapshot (we collect keys before
        // mutating), matching PostgreSQL.
        let mut meter = self.session.new_meter();
        // The stage-2 contradiction proof (planner.md §3.1) reads the resolved WHERE before folding,
        // as SELECT's plan-time proof and DML EXPLAIN do: a folded subquery value never feeds it.
        let contradiction = where_contradicts(filter.as_ref());
        if let Some(f) = &mut filter {
            self.fold_uncorrelated_in_filter(f, &bound, ctx, &mut meter.accrued)?;
        }
        if let Some((nodes, _, _)) = &mut ret {
            for node in nodes {
                self.fold_uncorrelated_in_rexpr(node, &bound, ctx, &mut meter.accrued)?;
            }
        }

        // Collect matching (key, row) pairs before mutating (so the map is not modified
        // mid-scan; the rows feed phase 2's index-entry removal — indexed columns are
        // fixed-width and always resident). A WHERE arithmetic can trap (22003/22012), so
        // this is an explicit loop that propagates the error rather than a `.filter`
        // closure. Each scanned row and each filter evaluation accrues cost (CLAUDE.md §13;
        // spec/design/cost.md §3).
        let mut matched: Vec<(Vec<u8>, Row)> = Vec::new();
        // A correlated subquery in the WHERE re-runs per row: the eval environment pushes the
        // current row, so `target.col` (an `OuterColumn`) reads it. `outer` starts empty (DELETE
        // is the top-level statement — no enclosing query).
        let stmt_rng = self.session.statement_rng();
        let env = EvalEnv {
            exec: self,
            params: &bound,
            outer: &[],
            rng: &stmt_rng,
            ctes: ctx,
            host_batch: None,
        };
        // DELETE's touched set (cost.md §3): the filter's columns plus the RETURNING items'
        // OLD-side references — a returned old value is a logical read of the dropped row,
        // while a `new.col` is the constant NULL row and reads nothing. The RETURNING mask
        // spans the [base | other] projection row (2 x ncols); only the base (old) half maps
        // back to storage. A bare DELETE still charges no chain/decompress units at all.
        let mut mask = vec![false; ncols];
        if let Some(f) = &filter {
            collect_touched(f, 0, &mut mask);
        }
        if let Some((nodes, _, _)) = &ret {
            let mut ret_mask = vec![false; 2 * ncols];
            for node in nodes {
                collect_touched(node, 0, &mut ret_mask);
            }
            for (i, m) in mask.iter_mut().enumerate() {
                *m |= ret_mask[i];
            }
        }
        // A generated action's keyed target reads the FK columns for its membership test (§6.11).
        if let Some(target) = &del.fk_target {
            for &column in &target.0.fk.columns {
                mask[column] = true;
            }
        }
        // Select and execute the target scan through the shared mutation access-path seam. Planning
        // happens after uncorrelated folding, matching the old inline detector timing. A generated
        // action gathers its keyed target instead (constraints.md §6.6).
        let mut rows = self.target_rows(
            del.db.as_deref(),
            table,
            del.fk_target.as_ref(),
            filter.as_ref(),
            contradiction,
            false,
            &env,
            &mut meter,
            &mask,
        )?;
        let store = self.store_scoped(del.db.as_deref(), &del.table);
        while let Some((k, mut row)) = rows.next(&mut meter)? {
            // Materialize the filter's columns if the lazy load left them unfetched — exactly
            // the touched set the block above charged (large-values.md §14).
            store.resolve_columns(&mut row, &mask)?;
            let mut keep = rows.matches(filter.as_ref(), &row, &env, &mut meter)?;
            if let Some(target) = &del.fk_target {
                keep = target.0.match_row(&row)?.is_some();
            }
            if keep {
                // The FK parent-side probe + index-entry removal below read this row's key/index
                // columns directly; resolve its inline-deferred values (lazy-record.md §5b — a key
                // column is always inline, so cost-free) so those paths see resident values.
                store.resolve_inline_columns(&mut row)?;
                matched.push((k, row));
            }
        }
        rows.finish(self, &del.table, filter.is_some(), matched.len());

        // Parent-side FK checks/actions run after phase 2 against the statement's action-closure
        // end state (§6.6). Keep the pre-mutation catalog + referenced values for that pass.
        // The RETURNING projection (grammar.md §32, cost.md §3): evaluate over the matched
        // rows' OLD values before anything is removed — subqueries in the list read the
        // pre-statement snapshot, and a 54P01 here deletes nothing (all-or-nothing).
        let returned = match &ret {
            Some((nodes, _, _)) => {
                let prows: Vec<&Row> = matched.iter().map(|(_, r)| r).collect();
                Some(self.project_returning(nodes, &prows, None, &bound, ctx, &mut meter)?)
            }
            None => None,
        };

        // Precompute the entries to remove for each index in a `&self` pass (evaluating any
        // expression key against the stored row), BEFORE the `&mut` removals below. Resolve the
        // table's indexes once. `to_remove[k]` is index k's entries (rindexes order = indexes order).
        let rindexes: Vec<ResolvedIndex> = match self.table_scoped(del.db.as_deref(), &del.table) {
            Some(t) => self.resolve_table_indexes(t)?,
            None => Vec::new(),
        };
        let mut to_remove: Vec<Vec<(Vec<u8>, usize)>> = vec![Vec::new(); rindexes.len()];
        for (kx, rindex) in rindexes.iter().enumerate() {
            for (k, row) in &matched {
                to_remove[kx].extend(
                    self.index_entries(&tcolumns, &tcol_types, &colls, rindex, k, row)?
                        .into_iter()
                        .map(|ek| (ek, k.len())),
                );
            }
        }
        // Phase 2: remove the rows, then their secondary-index entries (indexes.md §4).
        let store = self.store_mut_scoped(del.db.as_deref(), &del.table);
        meter.charge(COSTS.row_write * matched.len() as i64);
        meter.checkpoint()?;
        store.remove_keys(&matched, &mut meter)?;
        for (kx, def) in indexes.iter().enumerate() {
            let istore = self.index_store_mut_scoped(del.db.as_deref(), &del.table, &def.name);
            if def.kind == IndexKind::Btree {
                istore.remove_keys(&to_remove[kx], &mut meter)?;
                continue;
            }
            if def.kind == IndexKind::Gin && to_remove[kx].len() >= GIN_MIN_BATCH {
                gin_remove_batch(istore, &mut to_remove[kx], &meter)?;
                continue;
            }
            for (ek, skey_len) in &to_remove[kx] {
                index_entry_remove(istore, def.kind, ek, *skey_len, &mut meter)?;
            }
        }
        self.sync_pending_writes(&mut meter)?;
        if !matched.is_empty() {
            self.mark_estimator_mutation(del.db.as_deref(), &del.table);
        }
        self.apply_fk_delete_actions(
            &fk_parent,
            &matched,
            &mut meter,
            self.fk_domain(del.db.as_deref(), &del.table),
        )?;
        Ok(match (ret, returned) {
            (Some((_, names, types)), Some(rows)) => Outcome::Query {
                column_names: names,
                column_types: types,
                rows,
                cost: meter.accrued,
            },
            _ => Outcome::Statement {
                cost: meter.accrued,
                rows_affected: Some(matched.len() as i64),
            },
        })
    }

    /// Analyze and run an UPDATE. Two-phase / all-or-nothing: phase 1 builds and
    /// type-checks every matching row's new values (assignments evaluate against the
    /// *old* row, so `SET a = b, b = a` swaps); a `22003`/`23502` aborts with no
    /// writes. Phase 2 applies. Assigning a PRIMARY KEY column **re-keys** the row (its
    /// storage key is recomputed and the row moves, §11 step 6); the new keys are
    /// validated against the statement's end state — a collision with another row's key
    /// traps `23505` (`<table>_pkey`). A duplicate target column traps `42701`. No WHERE
    /// updates every row.
    pub(crate) fn execute_update(
        &mut self,
        upd: Update,
        params: &[Value],
        ctx: CteCtx,
    ) -> Result<Outcome> {
        // The error names the target's database (spec/design/error-fields.md §12).
        let db = upd.db.clone();
        self.execute_update_target(upd, params, ctx)
            .map_err(|e| self.stamp_database(db.as_deref(), e))
    }

    fn execute_update_target(
        &mut self,
        mut upd: Update,
        params: &[Value],
        ctx: CteCtx,
    ) -> Result<Outcome> {
        // As DELETE: resolve probing, then plan the target scan with the bound values.
        let mut planning = plan_params::begin();
        let retry = planning.probing().then(|| upd.clone());
        // A catalog relation is read-only (introspection.md §5): a DML target naming one is 42809,
        // checked by NAME before qualifier validation (the built-in resolves in every database).
        check_catalog_rel_write(&upd.table)?;
        // A write to a READ-ONLY host attachment is 25006 before any I/O — BEFORE the existence gate (§4).
        self.check_attachment_writable(upd.db.as_deref())?;
        // A write through an updatable view updates its base table (views.md §15); a view that is
        // not updatable is 55000.
        let vw = self.rewrite_update_target(&mut upd)?;
        // Validate an optional database qualifier on the target (attached-databases.md §3).
        self.check_table_qualifier(upd.db.as_deref(), &upd.table)
            .map_err(|e| e.at_target(upd.table_pos.0))?;
        let table = self
            .table_scoped(upd.db.as_deref(), &upd.table)
            .ok_or_else(|| {
                EngineError::new(
                    SqlState::UndefinedTable,
                    format!("table does not exist: {}", upd.table),
                )
                .at_target(upd.table_pos.0)
            })?;
        let fk_parent = table.clone();
        // Refuse the write if any collated key is version-skewed (slice 2d, collation.md §12, XX002):
        // an UPDATE re-encodes + re-places keys, which a skewed encoding would corrupt.
        self.ensure_collations_writable(&table.columns)?;
        // UPDATE is single-table; the RHS / WHERE resolve against a one-relation scope so the
        // shared resolver serves it too (a qualified `WHERE t.a` against the sole table is fine).
        // The statement's CTE bindings (writable-cte.md) are visible so a SET / WHERE / RETURNING
        // sublink may reference an earlier CTE.
        let mut scope = Scope::write_target(self, table, vw.as_ref(), upd.alias.as_deref());
        scope.ctes = ctx.bindings;

        // Resolve assignments up front (fail fast, deterministic). Assigning a key member is
        // allowed and re-keys the row — the storage key is derived from the PK (constraints.md
        // §3), so a new key is recomputed and the row is moved in phase 2.
        let pk_members = table.pk_indices();
        // The PK members as (index, type) in key order, captured by value before the `table`
        // borrow ends (the mutate path takes `&mut self`), so a re-keying UPDATE can re-encode
        // each row's new storage key (`encode_pk_key`); empty for a no-PK (rowid) table.
        let pk_typed: Vec<(usize, Type)> = pk_members
            .iter()
            .map(|&i| (i, table.columns[i].ty.clone()))
            .collect();
        let ncols = table.columns.len();
        // The index definitions (and the columns their entry keys read) feed phase 2's
        // maintenance (indexes.md §4): an entry moves only when its key actually changed.
        let indexes = table.indexes.clone();
        // Resolve the indexes once (column ordinals + resolved expression keys — indexes.md §4),
        // parallel to `indexes`; the unique end-state validation and the entry-move computation
        // below evaluate any expression key through it (unmetered).
        let rindexes: Vec<ResolvedIndex> = self.resolve_table_indexes(table)?;
        let tcolumns: Vec<Column> = if indexes.is_empty() {
            Vec::new()
        } else {
            table.columns.clone()
        };
        // The resolved column types (parallel to the full table columns) — the vehicle a composite
        // PK/index key encoder needs (encoding.md §2.15). Held for the whole statement (the re-key
        // `encode_pk_key` and the index-move `index_entries`/`index_prefix` both consult it).
        let col_types: Vec<ColType> = self
            .store_scoped(upd.db.as_deref(), &upd.table)
            .col_types()
            .to_vec();
        // Per-column frozen collations (over the FULL table columns) for the collated text key form
        // (§2.12) — indexes both the FK probe and the index-entry move path.
        let colls = self.column_collations(&table.columns);
        // UPDATE SET col = DEFAULT reuses INSERT's once-per-statement resolution of expression
        // defaults. Constant/no defaults become constant RExpr nodes below, so applying them is
        // free; expression defaults are evaluated once per matched row through the UPDATE meter
        // and statement RNG (constraints.md §2). Only the assigned-DEFAULT columns resolve
        // (spec/design/extensibility.md §7.1.1); an unknown column name is left to the
        // per-assignment 42703 below.
        let mut default_exprs = if upd.assignments.iter().any(|a| a.is_default) {
            let mut need = vec![false; table.columns.len()];
            for a in upd.assignments.iter().filter(|a| a.is_default) {
                if let Some(idx) = table.column_index(&a.column) {
                    need[idx] = true;
                }
            }
            self.resolve_default_exprs_for(table, Some(&need), &mut ParamTypes::default())?
        } else {
            Vec::new()
        };
        let mut ptypes = ParamTypes::default();
        let mut plans: Vec<AssignPlan> = Vec::with_capacity(upd.assignments.len());
        // `SET g = DEFAULT` on a stored generated column assigns nothing (generated-columns.md
        // §3.2); its ordinals are kept only for the repeated-assignment check.
        let mut generated_defaults: Vec<usize> = Vec::new();
        for a in &upd.assignments {
            let idx = assigned_column(table, a)?;
            // A GENERATED ALWAYS identity column can only be set to DEFAULT (sequences.md §13.4).
            // An ordinary assignment is 428C9; the DEFAULT form below is allowed and advances the
            // owned sequence through its expression default.
            if table.columns[idx].identity == Some(IdentityKind::Always) && !a.is_default {
                return Err(EngineError::generated_always_update(&a.column));
            }
            // A stored generated column likewise takes only DEFAULT (generated-columns.md §3.2).
            if table.columns[idx].generated.is_some() && !a.is_default {
                return Err(generated_update_error(&a.column));
            }
            if plans.iter().any(|p| p.idx == idx) || generated_defaults.contains(&idx) {
                return Err(EngineError::new(
                    SqlState::DuplicateColumn,
                    format!("column {} assigned more than once", a.column),
                ));
            }
            if table.columns[idx].generated.is_some() {
                generated_defaults.push(idx);
                continue;
            }
            let col = &table.columns[idx];
            if a.is_default {
                let source = default_exprs[idx].take().unwrap_or_else(|| {
                    value_to_rexpr(col.default.as_ref().unwrap_or(&Value::Null))
                });
                let (target, col_type) = match &col.ty {
                    Type::Scalar(target) => (*target, None),
                    Type::Composite(_)
                    | Type::Range(_)
                    | Type::Array(_)
                    | Type::Record(_)
                    | Type::Enum(_)
                    | Type::Host(_) => (
                        ScalarType::Int32,
                        Some(scope.catalog.read_snap().resolve_col_type(&col.ty)),
                    ),
                };
                plans.push(AssignPlan {
                    idx,
                    name: col.name.clone(),
                    target,
                    typmod: Typmod::of_column(col),
                    not_null: col.not_null,
                    source,
                    col_type,
                    domain: scope.catalog.column_domain_plan(col)?,
                });
                continue;
            }
            match &col.ty {
                Type::Scalar(target_scalar) => {
                    let target_scalar = *target_scalar;
                    // The RHS is a general expression evaluated against the *old* row; a literal
                    // operand adapts to the target column's type. The result must be assignable to
                    // the column's family (integer/decimal/text or NULL; never boolean; decimal→int
                    // is explicit-CAST only) — spec/design/decimal.md §6.
                    let source = resolve_scalar_assign(
                        &scope,
                        &a.value,
                        target_scalar,
                        &a.column,
                        &mut ptypes,
                    )?;
                    plans.push(AssignPlan {
                        idx,
                        name: col.name.clone(),
                        target: target_scalar,
                        typmod: Typmod::of_column(col),
                        not_null: col.not_null,
                        source,
                        col_type: None,
                        domain: scope.catalog.column_domain_plan(col)?,
                    });
                }
                Type::Composite(_)
                | Type::Range(_)
                | Type::Array(_)
                | Type::Record(_)
                | Type::Enum(_)
                | Type::Host(_) => {
                    // A composite, range, array, or enum column: the RHS adapts (a bare string literal
                    // via record_in/range_in/array_in, a bare NULL to the typed NULL) or must
                    // resolve to the SAME container type; an anonymous ROW(…) expression is 0A000
                    // (composite.md §12). Stored through coerce_for_store (carried as col_type).
                    let source = resolve_container_update(
                        &scope,
                        col,
                        &a.value,
                        &mut AggCtx::Forbidden,
                        &mut ptypes,
                    )?;
                    let ct = scope.catalog.read_snap().resolve_col_type(&col.ty);
                    plans.push(AssignPlan {
                        idx,
                        name: col.name.clone(),
                        target: ScalarType::Int32, // unused (col_type drives check)
                        typmod: Typmod::of_column(col),
                        not_null: col.not_null,
                        source,
                        col_type: Some(ct),
                        domain: scope.catalog.column_domain_plan(col)?,
                    });
                }
            }
        }
        // The stored generated columns this UPDATE recomputes — those whose expression references a
        // SET target (generated-columns.md §3.2) — resolved once against the table's columns. A
        // recomputed column counts as written below (key, foreign key, carried-value handling).
        let set_targets: Vec<bool> = (0..table.columns.len())
            .map(|i| plans.iter().any(|p| p.idx == i))
            .collect();
        let generated = match generated_recompute_set(table, &set_targets) {
            Some(need) => self.resolve_generated_exprs(table, Some(&need), &mut ptypes)?,
            None => Vec::new(),
        };
        let written: Vec<bool> = (0..table.columns.len())
            .map(|i| set_targets[i] || generated.get(i).is_some_and(Option::is_some))
            .collect();
        // A re-keying UPDATE assigns at least one key member: each matched row's storage key is
        // recomputed (phase 1) and the row is moved (phase 2). An UPDATE that touches no key
        // member keeps every storage key in place — the in-place fast path (`store.replace`).
        let pk_changed = !pk_members.is_empty() && pk_members.iter().any(|&m| written[m]);

        let mut filter = self.resolve_write_filter(
            &scope,
            table,
            vw.as_ref(),
            upd.filter.as_ref(),
            &mut ptypes,
        )?;
        // The RETURNING projection resolves last (PostgreSQL's analysis order), against its
        // own scope: UPDATE's base row is the NEW row (bare = `new.` = post-assignment), and
        // `old.` reads the pre-update half of [base | other] (grammar.md §32).
        let mut ret = match &upd.returning {
            Some(returning) => {
                let mut rscope = Scope::returning(
                    self,
                    table,
                    ReturningKind::Update,
                    returning,
                    vw.as_ref(),
                    upd.alias.as_deref(),
                )?;
                rscope.ctes = ctx.bindings;
                let (mut nodes, names, types, _, _) = resolve_projections(
                    &rscope,
                    &returning.items,
                    &mut AggCtx::Forbidden,
                    &mut ptypes,
                )?;
                // A RETURNING list folds like a select list (planner.md §3.7).
                for n in &mut nodes {
                    fold::fold_constants(self, n);
                }
                Some((nodes, names, type_names(&types)))
            }
            None => None,
        };
        // The CHECK constraints, resolved once per statement in evaluation (name) order;
        // phase 1 evaluates them on each post-assignment row (constraints.md §4.4).
        let checks = self.resolve_checks(table)?;
        // The check-option checks of an UPDATE through a view (views.md §15.6), evaluated on the
        // new rows after the end-state key checks.
        let mut view_checks = self.resolve_view_checks(table, vw.as_ref())?;
        let relation = table.name.clone();
        // All assignment RHSs + the WHERE + the RETURNING are resolved: finalize + bind
        // before any scan.
        let bound = plan_params::bind_part_params(params, ptypes, &self.input_zone())?;
        if planning.bind(&bound) {
            let retry = retry.expect("a probing boundary keeps its statement");
            return plan_params::restart(&bound, || self.execute_update(retry, params, ctx));
        }

        // Fold globally-uncorrelated subqueries (in any assignment RHS or the WHERE) once — their
        // cost is added a single time (grammar.md §26, cost.md §3); a correlated one stays and
        // re-runs per row via the outer environment. The uncorrelated execution reads the
        // pre-UPDATE snapshot (phase 1 only reads; phase 2 writes), matching PostgreSQL.
        let mut meter = self.session.new_meter();
        // The stage-2 contradiction proof (planner.md §3.1) reads the resolved WHERE before folding.
        let contradiction = where_contradicts(filter.as_ref());
        for plan in &mut plans {
            self.fold_uncorrelated_in_rexpr(&mut plan.source, &bound, ctx, &mut meter.accrued)?;
        }
        if let Some(f) = &mut filter {
            self.fold_uncorrelated_in_filter(f, &bound, ctx, &mut meter.accrued)?;
        }
        if let Some((nodes, _, _)) = &mut ret {
            for node in nodes {
                self.fold_uncorrelated_in_rexpr(node, &bound, ctx, &mut meter.accrued)?;
            }
        }
        for (_, check) in &mut view_checks {
            self.fold_uncorrelated_in_rexpr(check, &bound, ctx, &mut meter.accrued)?;
        }

        // Phase 1: build + validate every matching row's new values; no writes yet. Each
        // scanned row, the filter, and each assignment RHS accrue cost (the phase-2 writes
        // do not — they evaluate nothing; spec/design/cost.md §3). Each entry is
        // (old key, NEW key, new row, OLD row) — the old row feeds the index maintenance and
        // the new key the re-keying; for a non-PK UPDATE the new key equals the old key.
        let mut updates: Vec<(Vec<u8>, Vec<u8>, Row, Row)> = Vec::new();
        // A correlated subquery (in an RHS or the WHERE) re-runs per row: the eval environment
        // pushes the current (old) row, so `target.col` (an `OuterColumn`) reads it. `outer`
        // starts empty (UPDATE is the top-level statement — no enclosing query).
        let stmt_rng = self.session.statement_rng();
        let env = EvalEnv {
            exec: self,
            params: &bound,
            outer: &[],
            rng: &stmt_rng,
            ctes: ctx,
            host_batch: None,
        };
        // UPDATE's touched set (cost.md §3): the filter's columns, every assignment SOURCE's,
        // and the RETURNING items' — the NEW side minus the assigned columns (an assigned
        // column's returned value is the freshly computed one, not a storage read), plus the
        // OLD side unconditionally (`old.col` is always a storage read, assigned or not; the
        // RETURNING mask spans the [base | other] projection row, new at 0, old at ncols).
        // The rewrite re-stores an untouched spilled value without logically re-reading it
        // (large-values.md §14).
        let mut mask = vec![false; ncols];
        if let Some(f) = &filter {
            collect_touched(f, 0, &mut mask);
        }
        for plan in &plans {
            collect_touched(&plan.source, 0, &mut mask);
        }
        // A recomputed generated column reads the columns its expression references; an assigned
        // one's value is the freshly computed one, not a storage read.
        for g in generated.iter().flatten() {
            let mut gmask = vec![false; ncols];
            collect_touched(g, 0, &mut gmask);
            for (i, m) in mask.iter_mut().enumerate() {
                *m |= gmask[i] && !set_targets[i];
            }
        }
        // The columns RETURNING reads from the old side, which the retained old row keeps resolved.
        let mut old_returned: Option<Vec<bool>> = None;
        if let Some((nodes, _, _)) = &ret {
            let mut ret_mask = vec![false; 2 * ncols];
            for node in nodes {
                collect_touched(node, 0, &mut ret_mask);
            }
            for (i, m) in mask.iter_mut().enumerate() {
                *m |= ret_mask[i] && !written[i]; // new side
                *m |= ret_mask[ncols + i]; // old side — always a storage read
            }
            old_returned = Some(ret_mask[ncols..].to_vec());
        }
        // A generated action's keyed target reads the FK columns for its membership test (§6.11).
        if let Some(target) = &upd.fk_target {
            for &column in &target.0.fk.columns {
                mask[column] = true;
            }
        }
        // Select and execute the target scan through the shared mutation access-path seam. The
        // keyed batch is over the pre-update state and feeds the unchanged two-phase rewrite. A
        // generated action gathers its keyed target instead (constraints.md §6.6).
        let store = self.store_scoped(upd.db.as_deref(), &upd.table);
        let assigned: Vec<bool> = written.clone();
        // The SET expressions' host calls prefetch over the scanned rows, which are in hand
        // (extensibility.md §4.2.1 "in-hand mutation sites"): a chunk is gathered at the first row
        // that reaches the assignments, from the stored rows — a column the lazy load left unfetched
        // is not read, and its row is answered alone at replay.
        let set_batch =
            HostBatch::for_expr_iter(plans.iter().map(|p| &p.source), self.host_registry());
        let mut rows = self.target_rows(
            upd.db.as_deref(),
            table,
            upd.fk_target.as_ref(),
            filter.as_ref(),
            contradiction,
            set_batch.is_some(),
            &env,
            &mut meter,
            &mask,
        )?;
        let set_env = EvalEnv {
            host_batch: set_batch.as_ref(),
            ..env
        };
        while let Some((key, mut row)) = rows.next(&mut meter)? {
            // The stored large values the new row may carry over (large-values.md §15), captured
            // before the touched set resolves them: an unassigned column keeps its stored form and
            // its chain even when the statement reads it.
            let stored = row
                .iter()
                .any(|v| matches!(v, Value::Unfetched(u) if u.is_large_form()))
                .then(|| row.clone());
            // Materialize the filter's + assignment sources' columns if the lazy load left them
            // unfetched — exactly the touched set the block above charged (large-values.md §14).
            store.resolve_columns(&mut row, &mask)?;
            if !rows.matches(filter.as_ref(), &row, &env, &mut meter)? {
                continue;
            }
            // A generated action's keyed target: the row must reference a batch tuple, and an ON
            // UPDATE CASCADE substitutes that tuple's new values for its placeholder assignments
            // (§6.6).
            let mut mapped: Option<&[Value]> = None;
            if let Some(target) = &upd.fk_target {
                let Some(i) = target.0.match_row(&row)? else {
                    continue;
                };
                if let Some(next) = &target.0.next {
                    mapped = Some(&next[i]);
                }
            }
            // The OLD row is retained for index-entry removal (its key/index columns are read
            // directly below); resolve its inline-deferred values (lazy-record.md §5b — a key
            // column is always inline, so cost-free) so that maintenance sees resident values.
            store.resolve_inline_columns(&mut row)?;
            // The new row starts as the old one, except that an assigned column (always written
            // below) holds a placeholder and a carried large value its stored form, so neither is
            // copied from its resolved old value only to be replaced.
            let mut new_row: Row = row
                .iter()
                .enumerate()
                .map(|(i, v)| match stored.as_ref().map(|s| &s[i]) {
                    _ if assigned[i] => Value::Null,
                    Some(Value::Unfetched(u)) if !pk_members.contains(&i) && u.is_large_form() => {
                        Value::Unfetched(u.clone())
                    }
                    _ => v.clone(),
                })
                .collect();
            let mut null_col: Option<usize> = None;
            if let Some(b) = &set_batch {
                let ei = rows.candidates - 1;
                b.set_row_with(
                    ei,
                    rows.entries.len(),
                    &|k| if k == ei { &row } else { &rows.entries[k].1 },
                    &set_env,
                    &meter,
                );
            }
            for plan in &plans {
                let mut raw = plan.source.eval(&row, &set_env, &mut meter)?;
                if let (Some(mapped), Some(target)) = (mapped, &upd.fk_target) {
                    let slot = target
                        .0
                        .fk
                        .columns
                        .iter()
                        .position(|&c| c == plan.idx)
                        .expect("a CASCADE assignment is one of the FK's local columns");
                    raw = fk_cascade_value(mapped[slot].clone(), plan.target)?;
                }
                // NOT NULL over the complete new row, after every assignment (error-fields.md §9.5).
                if plan.not_null && matches!(raw, Value::Null) {
                    if let Some(p) = &plan.domain {
                        self.apply_domain_plan(p, &Value::Null, &env, &mut meter)?;
                    }
                    null_col.get_or_insert(plan.idx);
                    new_row[plan.idx] = Value::Null;
                    continue;
                }
                new_row[plan.idx] = self
                    .metered_store(&mut meter, |iz| plan.check(raw, iz))
                    .map_err(|e| e.with_table(&relation))?;
                if let Some(p) = &plan.domain {
                    self.apply_domain_plan(p, &new_row[plan.idx], &env, &mut meter)?;
                }
            }
            // Recompute the generated columns over the assigned row, before NOT NULL
            // (generated-columns.md §3.1 step 2); a NULL into NOT NULL joins the row-wide check.
            if !generated.is_empty() {
                self.compute_generated(
                    &table.columns,
                    &col_types,
                    &generated,
                    &mut new_row,
                    &stmt_rng,
                    &mut meter,
                    &relation,
                    &mut null_col,
                )?;
            }
            if let Some(ci) = null_col {
                return Err(self.not_null_row_violation(
                    &relation,
                    &table.columns[ci].name,
                    &new_row,
                ));
            }
            // An unassigned non-key column carries its stored large value over deferred, so the
            // rewrite neither re-reads nor recompresses it and the commit keeps its chain
            // (large-values.md §15); every other deferred value is resolved — unmetered, part of
            // the rewrite like commit work (§14). CHECK and RETURNING read a carried value through
            // the evaluator's demand fault, also unmetered.
            for (i, v) in new_row.iter_mut().enumerate() {
                let carried = !assigned[i] && !pk_members.contains(&i);
                match stored.as_ref().map(|s| &s[i]) {
                    Some(Value::Unfetched(u)) if carried && u.is_large_form() => {
                        *v = Value::Unfetched(u.clone());
                    }
                    _ => {
                        if let Value::Unfetched(u) = v
                            && !(carried && u.is_large_form())
                        {
                            *v = store.resolve_value(i, u)?;
                        }
                    }
                }
            }
            // CHECK constraints, in name order, on the post-assignment row — after the
            // assignments coerced (22003 in `plan.check`, then 23502 over the whole row, above),
            // with carried large values faulted on demand (constraints.md §4.4). Every check evaluates (not only those mentioning
            // assigned columns); TRUE and NULL pass, the first FALSE aborts the statement
            // (phase 1 — nothing has been written).
            for (name, rexpr) in &checks {
                if matches!(rexpr.eval(&new_row, &env, &mut meter)?, Value::Bool(false)) {
                    return Err(EngineError::check_violation(&relation, name)
                        .with_detail(self.failing_row_detail(&relation, &new_row)));
                }
            }
            // The row's NEW storage key: recomputed from the post-assignment row when a key
            // member was assigned (re-keying), else the unchanged old key.
            let new_key = if pk_changed {
                encode_pk_key(&pk_typed, &col_types, &colls, &new_row)?
            } else {
                key.clone()
            };
            // A carried value stays deferred only where the new row's plan stores it in its
            // stored form; the rest are resolved, so the stored row plans exactly as a resident
            // one would (large-values.md §15).
            store.settle_carried(&new_key, &mut new_row, self.compress_memo())?;
            // The old row is kept only for maintenance; its large values return to their stored
            // forms unless RETURNING reads them from the old side.
            let old_row = crate::storage::TableStore::retained_old_row(
                row,
                stored.as_ref(),
                old_returned.as_deref(),
            );
            updates.push((key, new_key, new_row, old_row));
        }
        rows.finish(self, &upd.table, filter.is_some(), updates.len());

        // PRIMARY KEY end-state validation for a re-keying UPDATE (the storage key changed):
        // like UNIQUE (indexes.md §8) this is an END-STATE check — the new keys must be
        // distinct from each other (in-batch) and from every NON-rewritten stored key (a
        // rewritten row's old key is vacated by this statement, so a row landing on it is
        // fine). A collision traps 23505 on the PK's derived `<table>_pkey` name, reported
        // BEFORE the secondary UNIQUE probes (PG reports the PK first). Unmetered, phase 1.
        if pk_changed {
            let rewritten: HashSet<&[u8]> =
                updates.iter().map(|(k, _, _, _)| k.as_slice()).collect();
            let store = self.store_scoped(upd.db.as_deref(), &upd.table);
            let mut batch: HashSet<&[u8]> = HashSet::new();
            for (_, new_key, new_row, _) in &updates {
                let collides = !batch.insert(new_key.as_slice())
                    || (store.get(new_key)?.is_some() && !rewritten.contains(new_key.as_slice()));
                if collides {
                    let pk_ords: Vec<usize> = pk_typed.iter().map(|(o, _)| *o).collect();
                    let columns = self.relation_columns(upd.db.as_deref(), &upd.table);
                    return Err(
                        EngineError::unique_violation(&relation, pkey_name(&relation)).with_detail(
                            self.pk_detail(&relation, &columns, &pk_ords, new_row, EXISTS),
                        ),
                    );
                }
            }
        }

        // UNIQUE validation against the statement's END STATE (indexes.md §8 — a
        // documented PG divergence: PG checks per-row in heap order, so a transient
        // collision like `SET v = v + 1` fails there and succeeds here). Per unique index
        // in catalog (name) order, over the rewritten rows in scan (storage-key) order:
        // the new prefixes must not collide with each other (in-batch), nor with an
        // existing entry whose suffix is NOT a rewritten row's key (a rewritten row's old
        // entry is being replaced, so it cannot conflict). Unmetered validation, phase 1.
        if indexes.iter().any(|d| d.unique) && !updates.is_empty() {
            let rewritten: HashSet<&[u8]> =
                updates.iter().map(|(k, _, _, _)| k.as_slice()).collect();
            for rindex in rindexes.iter().filter(|d| d.unique) {
                let istore = self
                    .relation_snap(upd.db.as_deref(), &upd.table)
                    .index_store(&rindex.name);
                let mut batch: HashSet<Vec<u8>> = HashSet::new();
                for (_, _, new_row, _) in &updates {
                    let Some(prefix) = self.index_prefix(&col_types, &colls, rindex, new_row)?
                    else {
                        continue;
                    };
                    let conflict = !batch.insert(prefix.clone())
                        || istore
                            .range_entries(&unique_probe_bound(&prefix))?
                            .iter()
                            .any(|(ekey, _)| !rewritten.contains(&ekey[prefix.len()..]));
                    if conflict {
                        return Err(EngineError::unique_violation(&relation, &rindex.name)
                            .with_detail(self.index_detail_by_name(
                                upd.db.as_deref(),
                                &relation,
                                rindex,
                                new_row,
                                &env,
                                EXISTS,
                            )));
                    }
                }
            }
        }

        // The check option (views.md §15.6): each new row, in scan order, after the end-state PK and
        // UNIQUE checks and before EXCLUDE and FOREIGN KEY.
        for (_, _, new_row, _) in &updates {
            eval_view_checks(&view_checks, new_row, &env, &mut meter)?;
        }

        // EXCLUDE end-state validation (spec/design/gist.md §7), mirroring UNIQUE's: each updated
        // NEW row must conflict with no OTHER row in the statement's END STATE — neither a STORED
        // row that is NOT being updated (probe the backing GiST tree, drop a hit whose storage key
        // is a rewritten OLD key — that row is vacated by this statement) nor another updated NEW
        // row (pairwise). The NULL rule / empty-range exempt a row. An end-state-valid swap thus
        // succeeds where PG fails the per-row transient (the documented UNIQUE end-state divergence,
        // constraints.md §6.5). A partial constraint's not-TRUE predicate exempts a row (§7.1); a
        // btree exclusion probes its ordered index (§7.2). Unmetered, phase 1, before any write.
        if !updates.is_empty() {
            let rewritten: HashSet<&[u8]> =
                updates.iter().map(|(k, _, _, _)| k.as_slice()).collect();
            let rows: Vec<&Row> = updates.iter().map(|(_, _, r, _)| r).collect();
            self.validate_exclusions(upd.db.as_deref(), &upd.table, &relation, &rows, &rewritten)?;
        }

        // FOREIGN KEY child-side (constraints.md §6.4): re-validate an FK only when the statement
        // assigns one of its local columns (an unchanged value stays valid). Each updated NEW row
        // must reference an existing parent key — committed parent state, plus (for a
        // self-reference) the updated rows' new referenced values, so a row may reference a value
        // another updated row now supplies. Unmetered, phase 1, before any write.
        let assigned: HashSet<usize> = (0..ncols).filter(|&i| written[i]).collect();
        let (fks, fk_temp) = self.target_foreign_keys(upd.db.as_deref(), &upd.table);
        for fk in &fks {
            if !fk.columns.iter().any(|c| assigned.contains(c)) {
                continue; // this FK's local columns were not assigned
            }
            let Some(parent) = self.fk_snap(fk_temp).table(&fk.ref_table) else {
                continue;
            };
            // The probe matches the parent's stored key, so a collated parent key column uses the
            // PARENT's collation (§2.12).
            let parent_colls = self.column_collations(&parent.columns);
            let batch: HashSet<Vec<u8>> = if fk.ref_table == relation {
                let mut s = HashSet::new();
                for (_, _, new_row, _) in &updates {
                    if let Some(p) = fk_probe(fk, parent, &parent_colls, new_row, &fk.ref_columns)?
                    {
                        s.insert(p.bytes().to_vec());
                    }
                }
                s
            } else {
                HashSet::new()
            };
            for (_, _, new_row, _) in &updates {
                let Some(probe) = fk_probe(fk, parent, &parent_colls, new_row, &fk.columns)? else {
                    // A NULL local column → exempt (MATCH SIMPLE); MATCH FULL exempts only all-NULL.
                    if fk_match_full_violated(fk, new_row) {
                        let columns = self.relation_columns(upd.db.as_deref(), &upd.table);
                        self.fk_child_check(&relation, &columns, fk, None, new_row, fk_temp)?;
                    }
                    continue;
                };
                if batch.contains(probe.bytes()) {
                    continue;
                }
                // The column list is built only when it can be needed (a queued check or a miss).
                if self.session.fk_statement_defer
                    || !self.fk_probe_hits(&probe, &fk.ref_table, fk_temp)?
                {
                    let columns = self.relation_columns(upd.db.as_deref(), &upd.table);
                    self.fk_child_check(&relation, &columns, fk, Some(probe), new_row, fk_temp)?;
                }
            }
        }

        // Parent-side checks and generated referential actions run after the target rows have
        // reached their new statement state. Keep the catalog snapshot that defines the old/new
        // transition; generated child writes recursively use the ordinary DML pipeline.
        // Each rewritten row's disposition plan may attempt compression (a record over
        // RECORD_MAX) — meter the attempts (value_compress, cost.md §3) and enforce the
        // ceiling BEFORE phase 2 writes anything, preserving all-or-nothing.
        let store = self.store_scoped(upd.db.as_deref(), &upd.table);
        let mut cunits: i64 = 0;
        for (_, new_key, row, _) in &updates {
            cunits += store.write_compress_units(new_key, row, self.compress_memo()) as i64;
        }
        meter.charge(COSTS.row_write * updates.len() as i64 + COSTS.value_compress * cunits);
        meter.checkpoint()?;

        // The RETURNING projection (grammar.md §32, cost.md §3): evaluate over the matched
        // rows' NEW (post-assignment, fully resident) values — all validation has passed,
        // nothing is written yet, so subqueries in the list read the pre-statement snapshot
        // and a 54P01 here writes nothing (all-or-nothing).
        let returned = match &ret {
            Some((nodes, _, _)) => {
                let prows: Vec<&Row> = updates.iter().map(|(_, _, new_row, _)| new_row).collect();
                let olds: Vec<&Row> = updates.iter().map(|(_, _, _, old_row)| old_row).collect();
                Some(self.project_returning(nodes, &prows, Some(&olds), &bound, ctx, &mut meter)?)
            }
            None => None,
        };

        // Index maintenance (indexes.md §4): an entry moves only when its key CHANGED —
        // equal old/new keys leave the index tree untouched (part of the contract: it keeps
        // the copy-on-write dirty set, and so the commit's written pages, byte-identical
        // across cores). An entry key is `indexed-cols || storage-key`, so a re-keyed row
        // moves EVERY one of its entries (the suffix changed); a non-PK UPDATE keeps the
        // suffix and moves only entries whose indexed columns changed. Computed before the
        // rewrite consumes the rows.
        let mut index_moves: Vec<IndexMoves> = vec![Vec::new(); indexes.len()];
        for (old_key, new_key, new_row, old_row) in &updates {
            for (k, rindex) in rindexes.iter().enumerate() {
                // The row's old and new entry SETS (one entry for an ordered index, one per term
                // for GIN — gin.md §5). Remove old−new, insert new−old: a shared entry (an ordered
                // key that did not change, or a GIN term present in both) is left untouched,
                // keeping the copy-on-write dirty set byte-identical across cores. Computed via a
                // `&self` pass (evaluating any expression key), before the phase-2 writes.
                let old_eks =
                    self.index_entries(&tcolumns, &col_types, &colls, rindex, old_key, old_row)?;
                let new_eks =
                    self.index_entries(&tcolumns, &col_types, &colls, rindex, new_key, new_row)?;
                // Both entry sets are sorted. Walk them together so a
                // large array change needs no quadratic membership scans.
                let mut old = old_eks.into_iter().peekable();
                let mut new = new_eks.into_iter().peekable();
                let mut removals = Vec::new();
                let mut insertions = Vec::new();
                while let (Some(a), Some(b)) = (old.peek(), new.peek()) {
                    match a.cmp(b) {
                        std::cmp::Ordering::Less => {
                            removals.push((old.next().unwrap(), old_key.len()));
                        }
                        std::cmp::Ordering::Greater => {
                            insertions.push((new.next().unwrap(), new_key.len()));
                        }
                        std::cmp::Ordering::Equal => {
                            old.next();
                            new.next();
                        }
                    }
                }
                removals.extend(old.map(|e| (e, old_key.len())));
                insertions.extend(new.map(|e| (e, new_key.len())));
                if !removals.is_empty() || !insertions.is_empty() {
                    index_moves[k].push((removals, insertions));
                }
            }
        }

        // Phase 2: write the validated rows, then move the changed index entries.
        // A non-PK UPDATE replaces each row in place (the fast path). A re-keying
        // UPDATE vacates every OLD key first and then places each row at its NEW key — a two-pass
        // so a chain or swap of keys among the updated rows never transiently collides (the end
        // state is collision-free, validated above). The index entries move the same way (all
        // removals across rows, then all insertions), since a moved row's new entry can equal
        // another moved row's not-yet-removed old entry.
        let updated = updates.len() as i64;
        // After the writes only the generated foreign-key actions read a new row (its referenced
        // columns); with no foreign key referencing this table, each new row moves into the store.
        let fk_reads_new_rows = self
            .fk_domain(upd.db.as_deref(), &upd.table)
            .is_some_and(|temp| !self.fk_referencers(&fk_parent.name, temp).is_empty());
        let take_row = |row: &mut Row| {
            if fk_reads_new_rows {
                row.clone()
            } else {
                std::mem::take(row)
            }
        };
        let store = self.store_mut_scoped(upd.db.as_deref(), &upd.table);
        if pk_changed {
            let relation_lc = relation.to_string();
            for (old_key, _, _, _) in &updates {
                store.remove(old_key)?;
            }
            for (_, new_key, row, _) in &mut updates {
                if !store.insert(new_key.clone(), take_row(row))? {
                    // Reachable only under the writable-CTE read pin (writable-cte.md §7): an
                    // earlier sub-statement staged this key, unseen by phase 1. Aborts
                    // all-or-nothing, matching INSERT. For a single statement, phase 1's
                    // end-state check already caught every duplicate.
                    return Err(EngineError::unique_violation(
                        &relation,
                        pkey_name(&relation_lc),
                    ));
                }
            }
        } else {
            for (key, _, row, _) in &mut updates {
                store.replace(key, take_row(row))?;
            }
        }
        for (k, def) in indexes.iter().enumerate() {
            let istore = self.index_store_mut_scoped(upd.db.as_deref(), &upd.table, &def.name);
            if def.kind == IndexKind::Gin && gin_should_batch_update(&index_moves[k]) {
                if !gin_update_batch(istore, &mut index_moves[k], &meter)? {
                    if pk_changed {
                        return Err(EngineError::unique_violation(&relation, &def.name));
                    }
                    return Err(EngineError::data_corrupted(
                        "index entry keys are unique (storage-key suffix)",
                    ));
                }
            } else if pk_changed {
                for (removals, _) in &index_moves[k] {
                    for (old_ek, skey_len) in removals {
                        index_entry_remove(istore, def.kind, old_ek, *skey_len, &mut meter)?;
                    }
                }
                for (_, insertions) in &index_moves[k] {
                    for (new_ek, skey_len) in insertions {
                        if !index_entry_insert(
                            istore,
                            def.kind,
                            new_ek.clone(),
                            *skey_len,
                            &mut meter,
                        )? {
                            // A cross-sub-statement collision under the read pin (as above).
                            return Err(EngineError::unique_violation(&relation, &def.name));
                        }
                    }
                }
            } else {
                for (removals, insertions) in index_moves[k].drain(..) {
                    for (old_ek, skey_len) in removals {
                        index_entry_remove(istore, def.kind, &old_ek, skey_len, &mut meter)?;
                    }
                    for (new_ek, skey_len) in insertions {
                        if !index_entry_insert(istore, def.kind, new_ek, skey_len, &mut meter)? {
                            return Err(crate::error::EngineError::data_corrupted(
                                "index entry keys are unique (storage-key suffix)",
                            ));
                        }
                    }
                }
            }
        }
        self.sync_pending_writes(&mut meter)?;
        if !updates.is_empty() {
            self.mark_estimator_mutation(upd.db.as_deref(), &upd.table);
        }
        self.apply_fk_update_actions(
            &fk_parent,
            &updates,
            &mut meter,
            self.fk_domain(upd.db.as_deref(), &upd.table),
        )?;
        Ok(match (ret, returned) {
            (Some((_, names, types)), Some(rows)) => Outcome::Query {
                column_names: names,
                column_types: types,
                rows,
                cost: meter.accrued,
            },
            _ => Outcome::Statement {
                cost: meter.accrued,
                rows_affected: Some(updated),
            },
        })
    }
}

/// Which columns an INSERT can apply a default to (spec/design/extensibility.md §7.1.1): every omitted
/// column (`provided[i] == None` — including `DEFAULT VALUES` and `OVERRIDING USER VALUE` identity
/// columns) and every column a VALUES row fills with a top-level `DEFAULT`. `rows` is empty for a
/// SELECT source, whose projection never yields `DEFAULT`. A row of the wrong arity is skipped here;
/// the caller reports it.
/// Point an INSERT VALUES store error at the literal of the slot it came from (spec/design/
/// error-fields.md §10.2): see [`locate_lit`]. An error from an expression slot, a default, or a
/// non-VALUES source passes through.
pub(crate) fn locate_value_slot(rows: &[Vec<InsertValue>], e: EngineError) -> EngineError {
    match e
        .0
        .slot
        .and_then(|(r, p)| rows.get(r).and_then(|row| row.get(p)))
    {
        Some(iv) => locate_lit(iv, e),
        None => e,
    }
}

/// PostgreSQL coerces a VALUES literal to its column at parse time, so a type mismatch and a
/// string's input error point at the literal; a length check (22001) and a number's range check
/// run later and carry no position (spec/design/error-fields.md §10.2).
pub(crate) fn locate_lit(iv: &InsertValue, e: EngineError) -> EngineError {
    let InsertValue::Lit(lit, pos) = iv else {
        return e;
    };
    let positioned = e.state() == SqlState::DatatypeMismatch
        || (matches!(lit, Literal::Text(_))
            && e.code().starts_with("22")
            && e.state() != SqlState::StringDataRightTruncation);
    if positioned {
        e.with_position(pos.0)
    } else {
        e
    }
}

pub(crate) fn insert_default_needs(
    provided: &[Option<usize>],
    rows: &[Vec<InsertValue>],
) -> Vec<bool> {
    provided
        .iter()
        .map(|p| match p {
            None => true,
            Some(p) => rows
                .iter()
                .any(|values| matches!(values.get(*p), Some(InsertValue::Default))),
        })
        .collect()
}
