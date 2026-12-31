//! Row production — the scan/stream/join execution engine (front half of SELECT execution; mirrors
//! impl/go exec_scan.go): the streaming scan/sort/join operators, index-order and window-top-N scans,
//! relation materialization, and the exec_select_plan entry — as Engine methods.

use super::explain_exec::{select_actual_rel_node, select_actual_root_node};
use super::*;
mod typed;
pub(super) use typed::{Program as IntegerProgram, ProjectedFold};
mod whole;

/// Replace each untouched slot (`!mask[i]`) with NULL, so a row entering sort or spill state holds
/// only what the plan reads and measures in full (spec/design/memory.md §6.1).
pub(crate) fn null_untouched(row: &mut [Value], mask: &[bool]) {
    for (value, touched) in row.iter_mut().zip(mask) {
        if !*touched {
            *value = Value::Null;
        }
    }
}

/// Re-measure a charged projected result that becomes relation rows under the relation's touched
/// mask (memory.md §5.2): the masked measure never exceeds the full one, so this only releases.
pub(crate) fn rebase_rows_masked(meter: &mut Meter, rows: &[Row], mask: &[bool]) {
    if meter.query_memory_active() {
        let full: i64 = rows.iter().map(|r| crate::memsize::row_bytes(r)).sum();
        let masked: i64 = rows
            .iter()
            .map(|r| crate::memsize::row_bytes_masked(r, mask))
            .sum();
        meter.release_query(full - masked);
    }
}

#[derive(Default)]
struct StreamingActual {
    visited: usize,
    unmaterialized: usize,
    kept: usize,
    filter: i64,
    distinct: i64,
    output: i64,
}

/// Recheck each posting on its table leaf. Delay reading projection
/// columns until a row survives, sharing any value the filter decoded.
/// DISTINCT keeps the ordinary streaming evaluator and its deduplication.
#[allow(clippy::too_many_arguments)]
fn stream_gin_rows(
    store: &TableStore,
    keys: Vec<access_path::PostingKey>,
    plan: &SelectPlan,
    env: &EvalEnv,
    meter: &mut Meter,
    offset: i64,
    passed: &mut i64,
    seen: &mut StreamDedup,
    out: &mut Vec<Row>,
    actual: &mut StreamingActual,
) -> Result<()> {
    let mask = &plan.rel_masks[0];
    let types = store.col_types();
    let mut slots = store.gin_slots(mask, plan.phys.pk_reverse);
    enum Read<'a> {
        Column(usize),
        Length(span_filter::ArrayLength),
        Expr(&'a RExpr),
    }
    let filter = plan
        .filter
        .get()
        .filter(|_| !plan.distinct && plan.distinct_on == 0)
        .map(|expr| LaneFilter::compile(expr, types, mask, env));
    let mut projection = Vec::with_capacity(plan.projections.len());
    let mut expr_cols = Vec::new();
    if filter.is_some() {
        let mut reads = vec![false; mask.len()];
        for expr in &plan.projections {
            projection.push(match expr {
                RExpr::Column(c) if *c < types.len() => Read::Column(*c),
                RExpr::ArrayFunc {
                    func: ArrayFunc::Cardinality,
                    args,
                    ..
                } if let [RExpr::Column(c)] = args.as_slice()
                    && *c < types.len() =>
                {
                    Read::Length(span_filter::ArrayLength::new(*c, &types[*c]))
                }
                _ => {
                    collect_touched(expr, 0, &mut reads);
                    Read::Expr(expr)
                }
            });
        }
        expr_cols.extend((0..reads.len()).filter(|&c| reads[c] && mask[c]));
    }
    let mut scratch = ScratchRow::new(mask.len());
    for key in keys {
        meter.checkpoint()?;
        let (leaf, i, pages, slabs) = slots.locate(&key)?;
        meter.charge_fetch_block(pages, slabs, 1);
        let Some(filter) = &filter else {
            let row = leaf.row_at_masked(i, mask)?;
            if !process_streaming_row(
                store, &row, plan, env, meter, offset, passed, seen, out, actual, true, None,
            )? {
                break;
            }
            continue;
        };
        actual.visited += 1;
        meter.charge(COSTS.storage_row_read);
        let before = meter.accrued;
        let keep = filter.keep(leaf, i, &mut scratch, env, meter)?;
        actual.filter += meter.accrued - before;
        if keep {
            actual.kept += 1;
            *passed += 1;
            if *passed > offset {
                let before = meter.accrued;
                meter.charge(COSTS.row_produced);
                for &c in &expr_cols {
                    scratch.fill(leaf, i, c, plan.body_mask()[c])?;
                }
                let mut row = Vec::with_capacity(projection.len());
                for read in &mut projection {
                    row.push(match read {
                        Read::Column(c) => {
                            meter.guard()?;
                            scratch.read(leaf, i, *c)?
                        }
                        Read::Length(len) => len.read(leaf, i, &mut scratch, meter)?,
                        Read::Expr(expr) => expr.eval(&scratch.vals, env, meter)?,
                    });
                }
                actual.output += meter.accrued - before;
                meter.admit_row(&row)?;
                out.push(row);
            }
        }
        actual.unmaterialized += usize::from(!scratch.materialized());
        if plan.limit.is_some_and(|n| out.len() as i64 >= n) {
            break;
        }
    }
    Ok(())
}

/// A GIN bound proves the entire filter only for these lossless integer
/// array strategies with no other expression work (gin.md §6). A single
/// projected integer primary key is then the posting suffix itself. Planning
/// assumes scalar bindings fit their integer context, execution checks them.
pub(super) fn gin_integer_cover(
    plan: &SelectPlan,
    table: &Table,
    gb: &GinBound,
    operand: &RExpr,
    params: Option<&[Value]>,
) -> Option<ScalarType> {
    let pk = table.primary_key_index()?;
    let Type::Scalar(ty) = table.columns[pk].ty else {
        return None;
    };
    if plan.distinct
        || plan.distinct_on != 0
        || !matches!(plan.projections.as_slice(), [RExpr::Column(c)] if *c == pk)
        || !ty.is_integer()
        || !gb.or_arms.is_empty()
        || !gb.and_cols.is_empty()
        || gb.opclass != GinOpclass::Array
        || !table.columns[gb.col_global]
            .ty
            .array_element()
            .is_some_and(Type::is_integer)
    {
        return None;
    }
    let integer = |expr: &RExpr| span_filter::integer_operand(expr, params);
    let exact = match (gb.strategy, plan.filter.get()?) {
        (GinStrategy::Member, RExpr::Quantified { .. }) => integer(operand),
        (GinStrategy::Contains | GinStrategy::Overlaps, RExpr::ArrayFunc { .. }) => match operand {
            RExpr::ConstArray(_) | RExpr::Param(_) => true,
            RExpr::Array { elems, nested, .. } => !*nested && elems.iter().all(integer),
            _ => false,
        },
        _ => false,
    };
    exact.then_some(ty)
}

#[allow(clippy::too_many_arguments)]
fn process_streaming_row(
    store: &TableStore,
    row: &Row,
    plan: &SelectPlan,
    env: &EvalEnv,
    meter: &mut Meter,
    offset: i64,
    passed: &mut i64,
    seen: &mut StreamDedup,
    out: &mut Vec<Vec<Value>>,
    actual: &mut StreamingActual,
    guarded: bool,
    ahead: Option<(&ReadAhead, usize)>,
) -> Result<bool> {
    actual.visited += 1;
    if !guarded {
        meter.checkpoint()?;
    }
    meter.charge(COSTS.storage_row_read);
    let resolved;
    let row = if TableStore::needs_resolution(row, plan.body_mask()) {
        let mut r = row.clone();
        store.resolve_columns(&mut r, plan.body_mask())?;
        resolved = r;
        &resolved
    } else {
        row
    };
    // A read-ahead window's prefetches (extensibility.md §4.2.1): the filter's at every row, the
    // projection's at each row that reaches it — each made current just before its evaluation.
    let filter_env;
    let project_env;
    let (fenv, penv) = match ahead {
        Some((ra, _)) => {
            filter_env = EvalEnv {
                host_batch: ra.filter.as_ref(),
                ..*env
            };
            project_env = EvalEnv {
                host_batch: ra.project.as_ref(),
                ..*env
            };
            (&filter_env, &project_env)
        }
        None => (env, env),
    };
    let set_project_row = |meter: &Meter| {
        if let Some((ra, i)) = ahead
            && let Some(b) = &ra.project
        {
            ra.set_row(b, i, env, meter);
        }
    };
    if let Some(filter) = plan.filter.get() {
        if let Some((ra, i)) = ahead
            && let Some(b) = &ra.filter
        {
            ra.set_row(b, i, env, meter);
        }
        let before = meter.accrued;
        let keep = filter.eval_filter(row, fenv, meter)?;
        actual.filter += meter.accrued - before;
        if !keep {
            return Ok(true);
        }
    }
    actual.kept += 1;
    // DISTINCT ON over a scan that already yields its sort order (planner.md §4): a row whose key
    // equals the previous kept row's is dropped unprojected, as `dedup_sorted_runs` drops it after the
    // sort (grammar.md §11.1).
    if plan.distinct_on > 0 && !seen.on_new_run(row, &plan.order[..plan.distinct_on]) {
        return Ok(true);
    }
    if plan.distinct {
        let before = meter.accrued;
        set_project_row(meter);
        let mut projected = Vec::with_capacity(plan.projections.len());
        for p in &plan.projections {
            projected.push(p.eval(row, penv, meter)?);
        }
        let charged = charge_hash_keys(meter, &projected);
        actual.distinct += meter.accrued - before;
        charged?;
        let inserted = seen.seen.insert(&projected);
        if !meter.cost_first(inserted)? {
            return Ok(true);
        }
        *passed += 1;
        if *passed <= offset {
            return Ok(true);
        }
        meter.charge(COSTS.row_produced);
        actual.output += COSTS.row_produced;
        meter.admit_row(&projected)?; // the buffered result collector (memory.md §5.1)
        out.push(projected);
    } else {
        *passed += 1;
        if *passed <= offset {
            return Ok(true);
        }
        let before = meter.accrued;
        meter.charge(COSTS.row_produced);
        set_project_row(meter);
        let mut projected = Vec::with_capacity(plan.projections.len());
        for p in &plan.projections {
            projected.push(p.eval(row, penv, meter)?);
        }
        actual.output += meter.accrued - before;
        meter.admit_row(&projected)?; // the buffered result collector (memory.md §5.1)
        out.push(projected);
    }
    Ok(plan.limit.is_none_or(|limit| (out.len() as i64) < limit))
}

#[allow(clippy::too_many_arguments)]
fn scan_stream_table_interval(
    store: &TableStore,
    bound: &KeyBound,
    reverse: bool,
    plan: &SelectPlan,
    env: &EvalEnv,
    meter: &mut Meter,
    offset: i64,
    passed: &mut i64,
    seen: &mut StreamDedup,
    out: &mut Vec<Vec<Value>>,
    actual: &mut StreamingActual,
    can_pull: bool,
    ahead: &mut Option<ReadAhead>,
) -> Result<bool> {
    let (overlap, slabs) = store.overlap_scan_units(bound, &plan.rel_masks[0])?;
    meter.charge_fetch_block(overlap, slabs, store.point_fetches(bound));
    if !can_pull {
        return Ok(false);
    }
    // A host call in the WHERE or projection reads the interval ahead into a window and replays it
    // row by row (extensibility.md §4.2.1 "In-hand and pulled sites"): the pull charges nothing, and
    // a storage error is deferred to the row at which the per-row pull would have met it.
    if let Some(ra) = ahead {
        ra.restart();
        let mut scan = store.store_scan(bound.clone(), reverse);
        loop {
            let remaining = plan.limit.map(|l| offset.saturating_add(l) - *passed);
            let cap = || read_ahead_cap(meter, COSTS.storage_row_read, remaining);
            let Some(i) = ra.next(cap, |out| scan.next_row_into(out))? else {
                return Ok(true);
            };
            let ra: &ReadAhead = ra;
            if !process_streaming_row(
                store,
                &ra.rows[i],
                plan,
                env,
                meter,
                offset,
                passed,
                seen,
                out,
                actual,
                false,
                Some((ra, i)),
            )? {
                return Ok(false);
            }
        }
    }
    let mut more = true;
    let mut visit = |_key: &[u8], row: &Row| -> Result<bool> {
        more = process_streaming_row(
            store, row, plan, env, meter, offset, passed, seen, out, actual, false, None,
        )?;
        Ok(more)
    };
    if reverse {
        store.scan_range_rev(bound, &mut visit)?;
    } else {
        store.scan_range(bound, &mut visit)?;
    }
    Ok(more)
}

impl IntegerCover {
    /// The scratch row is only borrowed by a streaming consumer. A gather
    /// transfers ownership of surviving rows to its buffer.
    fn read_hit(
        &self,
        key: &[u8],
        touched: &[bool],
        row: &mut Row,
        meter: &mut Meter,
    ) -> Result<()> {
        self.decode(key, touched, row)
            .ok_or_else(|| EngineError::data_corrupted("invalid covering index entry"))?;
        meter.charge(COSTS.index_cover);
        Ok(())
    }
}

impl Engine {
    /// The bounded streaming scan path (spec/design/cost.md §3): full/contiguous PK scans,
    /// canonical PK/index interval sets, and compatible ordered-index scans stop at the
    /// LIMIT/OFFSET window. GIN/GiST complete their candidate gather, then stop table point-lookups
    /// at that window. Only started interval blocks are charged; an opclass gather is charged in full.
    #[inline(never)]
    pub(crate) fn exec_streaming_scan(
        &self,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
        params: &[Value],
    ) -> Result<SelectResult> {
        let snap = self.relation_snap(plan.rels[0].db.as_deref(), &plan.rels[0].table_name);
        let store = snap.store(&plan.rels[0].table_name);
        let offset = plan.offset.unwrap_or(0);
        let mut out: Vec<Vec<Value>> = Vec::new();
        let mut passed = 0i64;
        let mut seen = StreamDedup::new(crate::spill_buffer::SeenRows::new(
            self.session.work_mem,
            self.spill.clone(),
            meter.state_charge(),
        ));
        let can_pull = plan.limit != Some(0);
        let profile_start = meter.accrued;
        let mut actual = StreamingActual::default();
        let mut gin_covering = false;
        let mut btree_covering = false;
        let mut ahead =
            ReadAhead::for_site(plan.filter.get(), &plan.projections, self.host_registry());

        // A backward secondary-index walk (indexes.md §11.1) over a compatible index bound.
        let reverse_index = plan.phys.index_order.as_ref().is_some_and(|io| io.reverse);
        match &plan.phys.rel_bounds[0] {
            None => {
                scan_stream_table_interval(
                    store,
                    &KeyBound::unbounded(),
                    plan.phys.pk_reverse,
                    plan,
                    env,
                    meter,
                    offset,
                    &mut passed,
                    &mut seen,
                    &mut out,
                    &mut actual,
                    can_pull,
                    &mut ahead,
                )?;
            }
            Some(ScanBound::Pk(bp)) => {
                if let Some(bound) = build_key_bound(bp, params, env.outer, &[]) {
                    scan_stream_table_interval(
                        store,
                        &bound,
                        plan.phys.pk_reverse,
                        plan,
                        env,
                        meter,
                        offset,
                        &mut passed,
                        &mut seen,
                        &mut out,
                        &mut actual,
                        can_pull,
                        &mut ahead,
                    )?;
                }
            }
            Some(ScanBound::PkSet(ks)) => {
                if can_pull {
                    let intervals = ks.intervals(params, env.outer, &[]);
                    if plan.phys.pk_reverse {
                        for bound in intervals.iter().rev() {
                            if !scan_stream_table_interval(
                                store,
                                bound,
                                true,
                                plan,
                                env,
                                meter,
                                offset,
                                &mut passed,
                                &mut seen,
                                &mut out,
                                &mut actual,
                                can_pull,
                                &mut ahead,
                            )? {
                                break;
                            }
                        }
                    } else {
                        for bound in &intervals {
                            if !scan_stream_table_interval(
                                store,
                                bound,
                                false,
                                plan,
                                env,
                                meter,
                                offset,
                                &mut passed,
                                &mut seen,
                                &mut out,
                                &mut actual,
                                can_pull,
                                &mut ahead,
                            )? {
                                break;
                            }
                        }
                    }
                }
            }
            Some(ScanBound::Index(ib)) => {
                let mask = &plan.rel_masks[0];
                let cover = snap
                    .table(&plan.rels[0].table_name)
                    .and_then(|t| IntegerCover::new(t, &ib.name_key, mask));
                btree_covering = cover.is_some();
                if let Some((bound, prefix_len)) = build_index_bound(ib, params, env.outer, &[]) {
                    let istore = snap.index_store(&ib.name_key);
                    let (overlap, slabs) = istore.overlap_scan_units(&bound, &[])?;
                    meter.charge_block(overlap, slabs);
                    if can_pull {
                        let mut row = Row::new();
                        let mut slots = store.index_slots();
                        let spillable = cover.is_none() && store.any_spillable_touched(mask);
                        let height = store.height();
                        let mut visit = |entry_key: &[u8], _row: &Row| -> Result<bool> {
                            meter.checkpoint()?;
                            if let Some(cover) = &cover {
                                cover.read_hit(entry_key, mask, &mut row, meter)?;
                            } else {
                                // Nearby PKs can share a leaf. The consumer borrows
                                // this row for one visit, so reuse its inline slots.
                                let pk =
                                    ib.gather_key(entry_key, prefix_len, store.shape().key_len);
                                let (leaf, slot) = slots.locate(pk)?;
                                if spillable {
                                    let units = leaf.record_scan_units(
                                        slot,
                                        store.shape(),
                                        store.cap(),
                                        mask,
                                    );
                                    row = leaf.row_at_masked(slot, mask)?;
                                    meter.charge_fetch_block(
                                        height + units.pages,
                                        units.decompress,
                                        1,
                                    );
                                } else {
                                    row.resize(mask.len(), Value::Null);
                                    for (c, &want) in mask.iter().enumerate() {
                                        if want {
                                            row[c] = leaf.col_at_resolved(slot, c)?;
                                        }
                                    }
                                    meter.charge_fetch_block(height, 0, 1);
                                }
                            }
                            process_streaming_row(
                                store,
                                &row,
                                plan,
                                env,
                                meter,
                                offset,
                                &mut passed,
                                &mut seen,
                                &mut out,
                                &mut actual,
                                true,
                                None,
                            )
                        };
                        if reverse_index {
                            let suffix = &ib.suffix;
                            walk_index_reverse_grouped(
                                istore,
                                &bound,
                                &|k: &[u8]| {
                                    k.len() - index_entry_row_key(k, prefix_len, suffix).len()
                                },
                                &mut visit,
                            )?;
                        } else {
                            istore.scan_range(&bound, &mut visit)?;
                        }
                    }
                }
            }
            Some(ScanBound::IndexSet(ks)) => {
                if can_pull {
                    let mut probes = ks.probes(params, env.outer, &[]);
                    // A backward walk takes the probes (emitted in physical byte order) high to low.
                    if reverse_index {
                        probes.reverse();
                    }
                    for probe in probes {
                        let (physical, prefix_len, suffix) =
                            (probe.bound, probe.prefix_len, probe.suffix);
                        let istore = snap.index_store(&ks.name_key);
                        let (overlap, slabs) = istore.overlap_scan_units(&physical, &[])?;
                        meter.charge_block(overlap, slabs);
                        let mut more = true;
                        let mut visit = |entry_key: &[u8], _row: &Row| -> Result<bool> {
                            meter.checkpoint()?;
                            let row_key = index_entry_row_key(entry_key, prefix_len, &suffix);
                            let (row, pages, slabs) =
                                store.get_with_units_touched(row_key, &plan.rel_masks[0])?;
                            let row = row.ok_or_else(|| {
                                crate::error::EngineError::data_corrupted(
                                    "an index entry references a stored row",
                                )
                            })?;
                            meter.charge_fetch_block(pages, slabs, 1);
                            more = process_streaming_row(
                                store,
                                &row,
                                plan,
                                env,
                                meter,
                                offset,
                                &mut passed,
                                &mut seen,
                                &mut out,
                                &mut actual,
                                true,
                                None,
                            )?;
                            Ok(more)
                        };
                        if reverse_index {
                            let suffix = &suffix;
                            walk_index_reverse_grouped(
                                istore,
                                &physical,
                                &|k: &[u8]| {
                                    k.len() - index_entry_row_key(k, prefix_len, suffix).len()
                                },
                                &mut visit,
                            )?;
                        } else {
                            istore.scan_range(&physical, &mut visit)?;
                        }
                        if !more {
                            break;
                        }
                    }
                }
            }
            Some(ScanBound::Gin(gb)) => {
                let query = plan
                    .filter
                    .get()
                    .and_then(|filter| gin_bound_query(filter, gb));
                let name = &plan.rels[0].table_name;
                let postings = snap.gin_postings(name, gb, query, &[], env, meter)?;
                let mut visit = |row: &Row, meter: &mut Meter, guarded| {
                    process_streaming_row(
                        store,
                        row,
                        plan,
                        env,
                        meter,
                        offset,
                        &mut passed,
                        &mut seen,
                        &mut out,
                        &mut actual,
                        guarded,
                        None,
                    )
                };
                if let Some((mut keys, pages)) = postings {
                    meter.charge_block(pages, 0);
                    let cover = query.and_then(|operand| {
                        gin_integer_cover(plan, snap.table(name)?, gb, operand, Some(params))
                    });
                    gin_covering = cover.is_some() && !keys.is_empty();
                    if can_pull && plan.phys.pk_reverse {
                        keys.reverse();
                    }
                    if can_pull && let Some(ty) = cover {
                        for key in keys {
                            meter.checkpoint()?;
                            if key.len() != ty.width_bytes() {
                                return Err(EngineError::data_corrupted(
                                    "a GIN posting run is malformed",
                                ));
                            }
                            meter.charge(COSTS.storage_row_read);
                            actual.visited += 1;
                            actual.kept += 1;
                            passed += 1;
                            if passed <= offset {
                                continue;
                            }
                            meter.charge(COSTS.row_produced);
                            actual.output += COSTS.row_produced;
                            meter.guard()?; // bare column evaluation
                            let projected = vec![Value::Int(crate::encoding::decode_int(ty, &key))];
                            meter.admit_row(&projected)?;
                            out.push(projected);
                            if plan.limit.is_some_and(|n| out.len() as i64 >= n) {
                                break;
                            }
                        }
                    } else if can_pull && !keys.is_empty() {
                        stream_gin_rows(
                            store,
                            keys,
                            plan,
                            env,
                            meter,
                            offset,
                            &mut passed,
                            &mut seen,
                            &mut out,
                            &mut actual,
                        )?;
                    }
                } else {
                    // Empty containment and similar full-scan fallbacks
                    // must still evaluate the original predicate.
                    let (mut rows, pages, slabs) = store.scan_with_units(&plan.rel_masks[0])?;
                    meter.charge_block(pages, slabs);
                    if can_pull {
                        if plan.phys.pk_reverse {
                            rows.reverse();
                        }
                        for (_, row) in rows {
                            if !visit(&row, meter, false)? {
                                break;
                            }
                        }
                    }
                }
            }
            Some(ScanBound::Gist(gb)) => {
                let queries = match plan.filter.get() {
                    Some(filter) => gist_query_operands(filter, gb),
                    None => Vec::new(),
                };
                let (mut candidates, (pages, slabs, _)) = snap.gist_bound_rows(
                    &plan.rels[0].table_name,
                    gb,
                    &queries,
                    &[],
                    env,
                    meter,
                    &plan.rel_masks[0],
                    true,
                )?;
                meter.charge_block(pages, slabs);
                if can_pull {
                    if plan.phys.pk_reverse {
                        candidates.reverse();
                    }
                    for (key, candidate) in candidates {
                        meter.checkpoint()?;
                        let row = if candidate.is_empty() {
                            let (row, pages, slabs) =
                                store.get_with_units_touched(&key, &plan.rel_masks[0])?;
                            meter.charge_fetch_block(pages, slabs, 1);
                            row.ok_or_else(|| {
                                crate::error::EngineError::data_corrupted(
                                    "a GiST entry references a stored row",
                                )
                            })?
                        } else {
                            candidate
                        };
                        if !process_streaming_row(
                            store,
                            &row,
                            plan,
                            env,
                            meter,
                            offset,
                            &mut passed,
                            &mut seen,
                            &mut out,
                            &mut actual,
                            true,
                            None,
                        )? {
                            break;
                        }
                    }
                }
            }
        }
        seen.release(); // the scan ended (memory.md §6.2)
        if let Some(log) = &self.paths {
            let label = match &plan.phys.rel_bounds[0] {
                None => "scan/stream",
                Some(ScanBound::Pk(_) | ScanBound::PkSet(_)) => "scan/range",
                Some(_) if gin_covering || btree_covering => "scan/covering",
                Some(_) => "scan/index",
            };
            let materialized = if gin_covering {
                0
            } else {
                (actual.visited - actual.unmaterialized) as i64
            };
            log.record(label, actual.visited as i64, materialized, -1);
        }
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            let total = meter.accrued - profile_start;
            let scan = total - actual.filter - actual.distinct - actual.output;
            let scan_node = format!("Scan {}", plan.rels[0].table_name);
            let root = select_actual_root_node(plan);
            if root != scan_node {
                profile.record(scan_node, scan).scan(actual.visited);
            }
            let through_filter = scan + actual.filter;
            if plan.filter.is_some() && root != "Filter" {
                profile
                    .record_parent("Filter".to_string(), through_filter)
                    .rows(actual.visited, actual.kept);
            }
            if (plan.distinct || plan.distinct_on > 0) && root != "Distinct" {
                profile
                    .record_parent("Distinct".to_string(), through_filter + actual.distinct)
                    .emitted(passed as usize);
            }
        }
        Ok(SelectResult {
            column_names: plan.column_names.clone(),
            column_types: plan.column_types.clone(),
            rows: out,
            cost: meter.accrued,
        })
    }

    /// Whether a plain (non-grouped) window query can serve its LIMIT with a TOP-N over the primary-key
    /// scan — reading only the first OFFSET+LIMIT rows instead of the whole table (spec/design/window.md
    /// §5.2 "windowed top-N", cost.md §3). It is the window analog of the streaming-scan LIMIT
    /// short-circuit ([`streaming_scan_eligible`]), sound only when every window value at scan position
    /// `k` depends solely on rows at positions `<= k` (a "backward" window over the scan order): then
    /// the first OFFSET+LIMIT scan rows determine the first OFFSET+LIMIT output rows exactly.
    ///
    /// The gate (all must hold): a single base-table full/PK-bounded scan (no join/SRF/CTE/derived, no
    /// index/GIN/GiST bound — those read the full admitted set), a plain window (`has_window &&
    /// !is_agg`), not DISTINCT, a LIMIT present, and an outer ORDER BY the PK scan already satisfies
    /// (`pk_ordered`, so the scan order IS the output order and no post-window sort reorders rows). No
    /// compound (materialized) window key (`window_keys`) and no general-expression ORDER BY
    /// (`order_exprs`) — those append synthetic columns; a bare PK-column window is the shape that
    /// streams. Finally EVERY window spec must be prefix-safe ([`Engine::window_spec_prefix_safe`]).
    /// Rows are byte-identical to the eager path; only the accrued cost drops (fewer rows scanned/
    /// folded), the deliberate cost change (like the streaming LIMIT short-circuit — cross-core
    /// identical because every core caps at the same OFFSET+LIMIT).
    pub(crate) fn window_top_n_eligible(&self, plan: &SelectPlan) -> bool {
        if !plan.has_window
            || plan.is_agg
            || plan.distinct
            || plan.limit.is_none()
            || !plan.phys.pk_ordered
        {
            return false;
        }
        if plan.rels.len() != 1 || !plan.joins.is_empty() {
            return false;
        }
        let rel = &plan.rels[0];
        if rel.srf.is_some() || rel.cte.is_some() || rel.derived.is_some() {
            return false;
        }
        if matches!(
            plan.phys.rel_bounds[0],
            Some(ScanBound::Index(_))
                | Some(ScanBound::Gin(_))
                | Some(ScanBound::Gist(_))
                | Some(ScanBound::PkSet(_))
                | Some(ScanBound::IndexSet(_))
        ) {
            return false;
        }
        if !plan.window_keys.is_empty() || !plan.order_exprs.is_empty() {
            return false;
        }
        let Some(table) = self.table_scoped(rel.db.as_deref(), &rel.table_name) else {
            return false;
        };
        plan.window_specs
            .iter()
            .all(|spec| self.window_spec_prefix_safe(spec, plan, table, rel.offset))
    }

    /// Whether one window function's value at scan position `k` depends solely on rows at positions
    /// `<= k`, so truncating the input to the first OFFSET+LIMIT rows is exact (spec/design/window.md
    /// §5.2). It requires: no PARTITION BY (the whole scan is one partition, so scan order = partition
    /// order); a window ORDER BY the PRIMARY KEY satisfies in the SAME direction as the outer
    /// `pk_ordered` scan (so the window's "preceding" is the scan's preceding — the sort is a no-op);
    /// and a backward plan/frame:
    ///
    ///   - `row_number` / `rank` / `dense_rank` → backward (position or earlier-peer count); never
    ///     depend on later rows or the total partition size.
    ///   - `lag` → backward when its offset is absent or a non-negative (or NULL) constant; an offset
    ///     read from the row, or a negative one, may look forward.
    ///   - an aggregate / `first_value` / `last_value` / `nth_value` window → backward iff its FRAME
    ///     does not look forward ([`frame_backward_safe`]).
    ///   - `percent_rank` / `cume_dist` / `ntile` depend on the total partition size N; `lead` looks
    ///     FORWARD — all rejected.
    pub(crate) fn window_spec_prefix_safe(
        &self,
        spec: &WindowSpec,
        plan: &SelectPlan,
        table: &Table,
        offset: usize,
    ) -> bool {
        if !spec.partition.is_empty() || spec.order.is_empty() {
            return false;
        }
        match order_satisfied_by_pk(table, offset, &spec.order, self) {
            Some(rev) if rev == plan.phys.pk_reverse => {}
            _ => return false,
        }
        // The order covers the full (unique) PK ⇒ singleton peer groups (needed for a RANGE/GROUPS
        // CURRENT-ROW frame end, which otherwise spans forward peers).
        let unique = spec.order.len() >= table.pk_indices().len();
        match spec.plan {
            WindowPlan::RowNumber | WindowPlan::Rank | WindowPlan::DenseRank => true,
            WindowPlan::Lag => match spec.args.get(1) {
                None | Some(RExpr::ConstNull) => true,
                Some(RExpr::ConstInt(n, _)) => *n >= 0,
                Some(_) => false,
            },
            WindowPlan::Agg(_)
            | WindowPlan::FirstValue
            | WindowPlan::LastValue
            | WindowPlan::NthValue => frame_backward_safe(&spec.frame, unique),
            // PercentRank / CumeDist / Ntile need the total partition size N; Lead looks forward.
            _ => false,
        }
    }

    /// A windowed top-N (spec/design/window.md §5.2, cost.md §3): a plain window query whose LIMIT is
    /// answerable from the first OFFSET+LIMIT primary-key-scan rows (the gate is
    /// [`Engine::window_top_n_eligible`]). It streams the PK scan, applies WHERE, and collects
    /// survivors until it has OFFSET+LIMIT of them — then runs the ordinary window stage over that
    /// PREFIX and emits the OFFSET..OFFSET+LIMIT slice. Because every window value at scan position `k`
    /// depends only on rows at positions `<= k` (`window_spec_prefix_safe`), and the outer ORDER BY is
    /// the PK scan order (`pk_ordered`) so no sort reorders rows, the rows are byte-identical to the
    /// eager whole-table path; only the accrued cost is lower (fewer rows scanned, filtered, and
    /// folded) — the deliberate short-circuit, mirroring [`Engine::exec_streaming_scan`]'s LIMIT stop.
    /// page_read is the full block up front (only per-row work short-circuits, like the streaming scan).
    #[inline(never)]
    pub(crate) fn exec_window_top_n(
        &self,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
        params: &[Value],
    ) -> Result<Emitter> {
        let profile_start = meter.accrued;
        let mut filter_work = 0i64;
        let store = self.store_scoped(plan.rels[0].db.as_deref(), &plan.rels[0].table_name);
        let reverse = plan.phys.pk_reverse;

        let (bound, empty) = match &plan.phys.rel_bounds[0] {
            Some(ScanBound::Pk(bp)) => match build_key_bound(bp, params, env.outer, &[]) {
                Some(b) => (b, false),
                None => (KeyBound::unbounded(), true),
            },
            Some(ScanBound::Index(_))
            | Some(ScanBound::Gin(_))
            | Some(ScanBound::Gist(_))
            | Some(ScanBound::PkSet(_))
            | Some(ScanBound::IndexSet(_)) => {
                unreachable!("the windowed top-N path is gated to PK/full scans")
            }
            None => (KeyBound::unbounded(), false),
        };
        let (overlap, slabs, fetches) = if empty {
            (0, 0, 0)
        } else {
            let (overlap, slabs) = store.overlap_scan_units(&bound, &plan.rel_masks[0])?;
            (overlap, slabs, store.point_fetches(&bound))
        };
        meter.charge_fetch_block(overlap, slabs, fetches);

        let limit = plan.limit.expect("window_top_n_eligible requires a LIMIT");
        let offset = plan.offset.unwrap_or(0);
        let cap = offset.saturating_add(limit); // OFFSET+LIMIT survivors suffice (backward window)

        // Collect the first `cap` surviving rows in PK scan order (respecting `pk_reverse`), charging
        // storage_row_read per scanned row and the WHERE operator_evals — the streaming-scan feed,
        // minus the projection (the window stage runs before projection). Stop the instant `cap`
        // survivors are in hand: a genuine early-out, so the window fold sees only the prefix it needs.
        let mem_mask = plan.memory_mask(meter);
        let mut rows: Vec<Row> = Vec::new();
        let mut visited = 0;
        if !empty && limit > 0 {
            let mut visit = |_key: &[u8], row: &Row| -> Result<bool> {
                visited += 1;
                meter.checkpoint()?; // enforce the cost ceiling per scanned row (CLAUDE.md §13)
                meter.charge(COSTS.storage_row_read);
                let resolved;
                let row = if TableStore::needs_resolution(row, &plan.rel_masks[0]) {
                    let mut r = row.clone();
                    store.resolve_columns(&mut r, &plan.rel_masks[0])?;
                    resolved = r;
                    &resolved
                } else {
                    row
                };
                let keep = match plan.filter.get() {
                    Some(f) => {
                        let before = meter.accrued;
                        let keep = f.eval_filter(row, env, meter)?;
                        filter_work += meter.accrued - before;
                        keep
                    }
                    None => true,
                };
                if !keep {
                    return Ok(true);
                }
                meter.admit_row_masked(row, &mem_mask)?; // a row buffer (memory.md §5.1)
                rows.push(row.clone());
                Ok((rows.len() as i64) < cap) // stop once the OFFSET+LIMIT window is filled
            };
            if reverse {
                store.scan_range_rev(&bound, &mut visit)?;
            } else {
                store.scan_range(&bound, &mut visit)?;
            }
        }

        // The window stage over the collected prefix — identical to the eager path (§5.2), just fewer
        // rows.
        let before_window = meter.accrued;
        apply_window_stage(&mut rows, &plan.window_specs, &plan.window_keys, env, meter)?;
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            let scan_and_filter = before_window - profile_start;
            let scan_work = scan_and_filter - filter_work;
            let scan_node = select_actual_rel_node(&plan.rels[0]);
            let root = select_actual_root_node(plan);
            if root != scan_node {
                profile.record(scan_node, scan_work).scan(visited);
            }
            if plan.filter.is_some() && root != "Filter" {
                profile
                    .record_parent("Filter".to_string(), scan_and_filter)
                    .rows(visited, rows.len());
            }
            if root != "Window" {
                profile
                    .record_parent("Window".to_string(), meter.accrued - profile_start)
                    .emitted(rows.len());
            }
        }

        // The prefix is already in outer ORDER BY order (`pk_ordered`), so the sort is elided. Slice
        // the OFFSET..OFFSET+LIMIT window and project on emission — only an emitted row charges
        // row_produced + projection cost (the eager non-DISTINCT window path's Project, streaming.md §4).
        let len = rows.len() as i64;
        let start = offset.min(len) as usize;
        let end = if limit < len - start as i64 {
            start + limit as usize
        } else {
            len as usize
        };
        Ok(Emitter::Buffer {
            rows,
            start,
            end,
            mode: EmitMode::Project,
        })
    }

    /// Build a frozen read-snapshot [`Engine`] for a streaming cursor (spec/design/streaming.md §5):
    /// the VISIBLE main / session-temp snapshots captured **by value** (copy-on-write
    /// `Arc` clones, so this pins the roots cheaply and they stay stable for the cursor's whole life,
    /// isolated from later writes on the live handle) with **no open transaction** — so the owned
    /// engine's reads see exactly the captured frozen state — plus the session envelope the per-row
    /// eval / the cost meter read: the cost ceilings + the **shared** lifetime gauge (`Rc` clone — so
    /// streaming cost still counts against `lifetime_max_cost`), the cancel poll (so mid-drain
    /// cancellation lands), the handle's environment (so `uuidv7()`/`now()` draw from the same
    /// sources as the eager path), session bindings, the time zone, and the
    /// `currval`/`lastval` session state. The cursor evaluates its filter/projection against this
    /// owned engine, so the streaming `Rows` is self-contained (`'static`) and never borrows the live
    /// handle (so it survives `Database::query`'s transient session, streaming.md §5).
    pub(crate) fn snapshot_engine(&self) -> Engine {
        let mut e = Engine::from_snapshot(self.read_snap().clone());
        e.page_size = self.page_size;
        e.paging = self.paging.clone();
        e.path = self.path.clone();
        e.spill = self.spill.clone();
        e.read_only = self.read_only;
        let src = &self.session;
        let dst = &mut e.session;
        dst.max_cost = src.max_cost;
        dst.capture_plan = src.capture_plan;
        if src.capture_paths {
            e.paths = Some(Box::default());
        }
        dst.max_scalar_bytes = src.max_scalar_bytes;
        dst.scalar_bytes = src.scalar_bytes.clone();
        dst.max_query_memory_bytes = src.max_query_memory_bytes;
        dst.query_bytes = src.query_bytes.clone();
        dst.query_floor = src.query_floor.clone();
        dst.stmt_rng = src.stmt_rng.clone(); // the statement's one StmtRng (entropy.md §5)
        dst.tx_clock = src.tx_clock.clone(); // and its transaction's clock cell (entropy.md §1)
        dst.lifetime_max_cost = src.lifetime_max_cost;
        dst.lifetime_total = src.lifetime_total.clone(); // shared gauge — streaming cost counts (§5)
        dst.cancel = src.cancel.clone();
        dst.work_mem = src.work_mem;
        dst.env = src.env.clone(); // the handle's environment — the same sources and host functions
        dst.bindings = src.bindings.clone();
        dst.time_zone = src.time_zone.clone();
        dst.session_seq = src.session_seq.clone(); // currval/lastval reads stay faithful
        dst.session_last_name = src.session_last_name.clone();
        dst.temp_committed = self.temp_read_snap().clone();
        // The frozen read engine carries the same pinned attachment view so a streaming read of an
        // attached database (attached-databases.md §5) resolves through it; it never commits
        // (read-only), so it needs no core back-ref (`core` stays `None`).
        e.attached_committed = self.attach_read_view();
        e
    }

    /// Serve `ast` as a lazy **streaming** or **buffered** query (spec/design/streaming.md §3/§4),
    /// planning it EXACTLY ONCE and classifying streaming-vs-buffered from that single plan — the
    /// plan-once replacement for the old `try_streaming_query` + `try_buffered_query` pair, each of
    /// which re-planned the same statement. Returns `Some(Rows)` for a top-level read `SELECT`; `None`
    /// for a shape no scan lane covers (a non-`SELECT`, a write — incl. a `nextval`/`setval` SELECT,
    /// [`stmt_is_write`] — or a top-level set-op / VALUES / `WITH`), so the caller falls through to the
    /// deferred / materialized paths. When `cache` is `Some` (a prepared statement) a repeated execute
    /// over unchanged estimator inputs reuses the cached plan and skips planning + the fold; the ad-hoc
    /// `query()` passes `None` and still plans exactly once. The conformance corpus drives the
    /// materialized `execute()` path, so this lane stays invisible to it (per-core unit-tested to yield
    /// identical rows + total cost under full drain, streaming.md §6).
    pub(crate) fn try_scan_query(
        &self,
        ast: &Statement,
        params: &[Value],
        cache: Option<&PreparedCache>,
    ) -> Result<Option<Rows>> {
        let read = if self.session.capture_plan {
            let previous = self
                .explain_actual
                .replace(Some(ActualCostProfile::default()));
            let read = self.open_scan(ast, params, cache);
            self.explain_actual.replace(previous);
            read?
        } else {
            self.open_scan(ast, params, cache)?
        };
        // A view can change write classification on refresh. Strict requests
        // must never fall through to deferred execution or a materialized write.
        if read.is_none() && cache.is_some_and(|c| !c.request.is_empty()) {
            return Err(unsupported_plan_request());
        }
        Ok(read)
    }

    fn open_scan(
        &self,
        ast: &Statement,
        params: &[Value],
        cache: Option<&PreparedCache>,
    ) -> Result<Option<Rows>> {
        // Only a bare top-level SELECT is a scan lane: a set operation / WITH / VALUES / DML is
        // blocking or not a scan; a write-classified SELECT (a sequence mutator) buffers too.
        let Statement::Select(sel) = ast else {
            return Ok(None);
        };
        if self.query_is_write(ast, cache) {
            return Ok(None);
        }
        let request = cache.map_or(&[][..], |c| c.request.as_ref());
        let plan_root = |ptypes: &mut ParamTypes| {
            self.plan_select_pushed(sel, None, &[], ptypes, Vec::new(), request)
        };
        let cache = cache.map(|c| &c.scan);
        let from_committed = {
            let snap = self.read_snap();
            std::ptr::eq(snap, &self.committed)
        };
        // Cache HIT: the statement still belongs to the same shared database and every ordered base
        // relation has the same exact identity/generation/name/revision tuple. Resolving those tuples
        // also rejects a temp shadow or a missing/replaced attachment. Reuse the finalized param
        // types — no param-type walk — and, for a value-blind statement, the resolved plan: no
        // `plan_query`, no fold. A cached plan carries no subquery to fold, so the shared
        // `Rc` plan is never mutated; params are still bound per
        // execute. A parameter-sensitive statement (estimator.md §6.1) takes its custom plan: from
        // the memo for an exact or proven equivalent binding, else planned with the values.
        if let (Some(cell), Some(core)) = (cache, &self.core) {
            let hit = {
                let cached = cell.borrow();
                match cached.as_ref().filter(|cp| {
                    // The cached Weak keeps the allocation identity alive.
                    // Comparing addresses needs no strong or weak count update.
                    std::ptr::eq(cp.core.as_ptr(), std::sync::Arc::as_ptr(core))
                        && self.estimator_inputs_match(&cp.inputs)
                }) {
                    None => None,
                    Some(cp) => {
                        let bound = bind_params_with_labels(
                            params,
                            &cp.param_types,
                            &cp.param_labels,
                            &self.input_zone(),
                        )?;
                        let has_null = bound.iter().any(|v| matches!(v, Value::Null));
                        let plan = if !cp.sensitive && !(cp.null_read && has_null) {
                            Some(std::rc::Rc::clone(&cp.plan))
                        } else if cp.sensitive {
                            let key = plan_params::memo_key(&bound);
                            cp.memo
                                .borrow()
                                .iter()
                                .find(|e| {
                                    e.key == key
                                        || e.reuse.as_ref().is_some_and(|r| r.matches(&bound))
                                })
                                .map(|e| std::rc::Rc::clone(&e.plan))
                        } else {
                            None
                        };
                        let captured = if self.session.capture_plan && !cp.sensitive && !has_null {
                            cp.captured.clone()
                        } else {
                            None
                        };
                        let resolved = if plan.is_none() && request.is_empty() {
                            cp.plan.resolved_scan()
                        } else {
                            None
                        };
                        Some((
                            plan,
                            bound,
                            cp.metadata.clone(),
                            cp.sensitive,
                            captured,
                            resolved,
                        ))
                    }
                }
            };
            if let Some((plan, bound_params, metadata, sensitive, mut captured, resolved)) = hit {
                let (plan, subquery_cost) = match plan {
                    Some(plan) => {
                        if self.session.capture_plan && captured.is_none() {
                            captured = plan_params::with_values(&bound_params, || {
                                self.capture_select(&plan)
                            });
                        }
                        (plan, 0)
                    }
                    None => {
                        let mut ptypes = ParamTypes::default();
                        let (planned, reuse) = plan_params::plan_for_memo(&bound_params, || {
                            resolved
                                .and_then(|input| self.replan_resolved_scan(input))
                                .unwrap_or_else(|| plan_root(&mut ptypes))
                        });
                        let mut sp = planned?;
                        if self.session.capture_plan {
                            captured = plan_params::with_values(&bound_params, || {
                                self.capture_select(&sp)
                            });
                        }
                        let reusable = from_committed
                            && sensitive
                            && !ptypes.uncacheable
                            && self.plan_cacheable(&sp);
                        let mut subquery_cost: i64 = 0;
                        self.fold_uncorrelated_in_select(
                            &mut sp,
                            &bound_params,
                            CteCtx::empty(),
                            &mut subquery_cost,
                        )?;
                        let plan = std::rc::Rc::new(*sp);
                        if reusable && let Some(cp) = cell.borrow().as_ref() {
                            let mut memo = cp.memo.borrow_mut();
                            if memo.len() == plan_params::MEMO_CAPACITY {
                                memo.remove(0);
                            }
                            memo.push(MemoPlan {
                                key: plan_params::memo_key(&bound_params),
                                plan: std::rc::Rc::clone(&plan),
                                reuse,
                            });
                        }
                        (plan, subquery_cost)
                    }
                };
                return self.open_planned_scan(
                    plan,
                    bound_params,
                    subquery_cost,
                    metadata,
                    captured,
                );
            }
        }
        // MISS: plan in a probe frame, bind, and plan again with the values when the probe read one
        // (estimator.md §6.1).
        let mut planning = plan_params::begin();
        let mut ptypes = ParamTypes {
            probe_subqueries: (cache.is_some() && params.is_empty()).then_some(0),
            ..ParamTypes::default()
        };
        let probe = plan_root(&mut ptypes)?;
        let subqueries = ptypes.probe_subqueries.unwrap_or_default();
        let uncacheable = ptypes.uncacheable;
        let ptys = ptypes.finalize()?;
        let labels = param_labels(ptys.len());
        let bound_params = bind_params_with_labels(params, &ptys, &labels, &self.input_zone())?;
        let (sensitive, null_read) = planning.probe_facts();
        let custom = if planning.bind(&bound_params) {
            let mut ptypes = ParamTypes::default();
            let sp = plan_root(&mut ptypes)?;
            Some((sp, ptypes.uncacheable))
        } else {
            None
        };
        drop(planning);
        // Probe estimate sensitivity independently. Only reuse estimates that did
        // not consult a bound value, and only for non-NULL bindings.
        let mut reusable_plan = None;
        let captured = if self.session.capture_plan {
            if cache.is_some()
                && custom.is_none()
                && !bound_params.iter().any(|v| matches!(v, Value::Null))
            {
                let probe_frame = plan_params::begin();
                let snapshot = self.capture_select(&probe);
                if !probe_frame.probe_facts().0 {
                    reusable_plan = snapshot;
                }
            }
            reusable_plan.clone().or_else(|| {
                plan_params::with_values(&bound_params, || {
                    self.capture_select(custom.as_ref().map_or(&probe, |(sp, _)| sp))
                })
            })
        } else {
            None
        };
        // Fill only from committed state, so a working transaction can consume an entry whose exact
        // signature matches but can never publish its working revision into the committed cache slot.
        // Also require a reusable plan and a core identity (a bare/transient engine never fills).
        let inputs = if cache.is_some()
            && self.core.is_some()
            && from_committed
            && !uncacheable
            && self.plan_cacheable(&probe)
        {
            self.prepared_scan_inputs(&probe, subqueries)
        } else {
            None
        };
        // The fold's own cost was already charged to the shared lifetime gauge by its
        // sub-executions and is added to the cursor's reported cost below. On a cacheable
        // plan this is a no-op: any subqueries are correlated, with no nested folds.
        let mut subquery_cost: i64 = 0;
        let (probe, plan, memo) = match custom {
            None => {
                let mut probe = probe;
                self.fold_uncorrelated_in_select(
                    &mut probe,
                    &bound_params,
                    CteCtx::empty(),
                    &mut subquery_cost,
                )?;
                let probe = std::rc::Rc::new(*probe);
                (std::rc::Rc::clone(&probe), probe, Vec::new())
            }
            Some((mut sp, custom_uncacheable)) => {
                let reusable = inputs.is_some()
                    && sensitive
                    && !custom_uncacheable
                    && self.plan_cacheable(&sp);
                self.fold_uncorrelated_in_select(
                    &mut sp,
                    &bound_params,
                    CteCtx::empty(),
                    &mut subquery_cost,
                )?;
                let plan = std::rc::Rc::new(*sp);
                let memo = if reusable {
                    vec![MemoPlan {
                        key: plan_params::memo_key(&bound_params),
                        plan: std::rc::Rc::clone(&plan),
                        reuse: None,
                    }]
                } else {
                    Vec::new()
                };
                (std::rc::Rc::new(*probe), plan, memo)
            }
        };
        let metadata = ResultMetadata::from_plan(&plan);
        if let (Some(cell), Some(inputs), Some(core)) = (cache, inputs, &self.core) {
            *cell.borrow_mut() = Some(CachedPlan {
                captured: reusable_plan,
                core: std::sync::Arc::downgrade(core),
                inputs,
                plan: probe,
                param_types: ptys,
                param_labels: labels,
                metadata: metadata.clone(),
                sensitive,
                null_read,
                memo: std::cell::RefCell::new(memo),
            });
        }
        self.open_planned_scan(plan, bound_params, subquery_cost, metadata, captured)
    }

    fn open_planned_scan(
        &self,
        plan: std::rc::Rc<SelectPlan>,
        bound_params: Vec<Value>,
        subquery_cost: i64,
        metadata: ResultMetadata,
        captured: Option<std::rc::Rc<[crate::PlanNode]>>,
    ) -> Result<Option<Rows>> {
        let choices = if self.session.capture_plan {
            plan.plan_choices()
        } else {
            Vec::new()
        };
        let mut result = self.build_scan_rows(plan, bound_params, subquery_cost, metadata)?;
        if let Some(rows) = &mut result {
            rows.plan = captured;
            rows.plan_choices = choices;
        }
        Ok(result)
    }

    fn capture_select(&self, sp: &SelectPlan) -> Option<std::rc::Rc<[crate::PlanNode]>> {
        Self::capture_nodes(self.estimate_select_plan(sp, None), |r| {
            r.frame_depth = 1;
            self.render_select_plan(r, sp, 0)
        })
    }

    pub(super) fn capture_with(&self, wp: &WithPlan) -> Option<std::rc::Rc<[crate::PlanNode]>> {
        Self::capture_nodes(self.estimate_with_plan(wp, None, true), |r| {
            self.render_with_plan(r, wp, 0)
        })
    }

    pub(super) fn capture_nodes(
        estimate: crate::estimator::EstimatedPlan,
        emit: impl FnOnce(&mut ExplainRender) -> Result<()>,
    ) -> Option<std::rc::Rc<[crate::PlanNode]>> {
        let estimates = estimate
            .nodes
            .into_iter()
            .map(|e| (e.rows, e.cost()))
            .collect::<Vec<_>>();
        let plan = Vec::with_capacity(estimates.len());
        let mut render = ExplainRender::with_estimates(estimates);
        render.plan = Some(plan);
        emit(&mut render).ok()?;
        render.plan.map(Into::into)
    }

    /// Classify a resolved plan (already folded + params bound) as direct-pull or buffered and build
    /// the matching lazy cursor. The direct branch handles full/contiguous-PK scans; generalized
    /// bounded streams run through the buffered cursor on first pull. `plan` is
    /// shared (`Rc`) — a cache hit hands the SAME allocation here without re-planning. Returns `None`
    /// only in the (unreachable, defensive) case that an eligible plan carries a non-PK scan bound, so
    /// the caller falls through. Under full drain the rows + total cost are byte-identical to the
    /// eager path.
    pub(crate) fn build_scan_rows(
        &self,
        plan: std::rc::Rc<SelectPlan>,
        bound_params: Vec<Value>,
        subquery_cost: i64,
        metadata: ResultMetadata,
    ) -> Result<Option<Rows>> {
        if pull_streaming_scan_eligible(&plan) {
            // Resolve the scan bound (the PK pushdown, if any) and the up-front cost block — identical
            // to `exec_streaming_scan`. An empty bound (e.g. `pk = NULL`) admits no row.
            let reverse = plan.phys.pk_reverse;
            // A WHERE contradiction (planner.md §3.1) admits no row: no page, no row, no charge —
            // the lane is kept and simply produces nothing (the empty point feed below).
            let point = match &plan.phys.rel_bounds[0] {
                _ if plan.where_contradiction() => CompletePkPoint::Empty,
                Some(ScanBound::Pk(bp)) => build_complete_pk_point(bp, &bound_params, &[], &[]),
                _ => CompletePkPoint::NotPoint,
            };
            let (bound, empty) = match (&plan.phys.rel_bounds[0], &point) {
                (_, CompletePkPoint::Empty) => (KeyBound::unbounded(), true),
                (Some(ScanBound::Pk(bp)), CompletePkPoint::NotPoint) => {
                    match build_key_bound(bp, &bound_params, &[], &[]) {
                        Some(b) => (b, false),
                        None => (KeyBound::unbounded(), true),
                    }
                }
                (Some(ScanBound::Pk(_)), CompletePkPoint::Key(_)) => (KeyBound::unbounded(), false),
                // Eligibility already excludes index/GIN/GiST bounds; this is defensive.
                (Some(_), _) => return Ok(None),
                (None, _) => (KeyBound::unbounded(), false),
            };
            let snap = self.snapshot_engine();
            let store = snap.store_scoped(plan.rels[0].db.as_deref(), &plan.rels[0].table_name);
            let (overlap, slabs, fetches, scan) = match point {
                CompletePkPoint::Key(key) if store.any_spillable_touched(&plan.rel_masks[0]) => {
                    // The old up-front slab block already reconstructed spillable point rows here.
                    // Keep that error/cost timing, but retain the row for first pull instead of
                    // descending and reconstructing it again.
                    let (row, pages, slabs) =
                        store.get_with_units_touched(&key, &plan.rel_masks[0])?;
                    (
                        pages,
                        slabs,
                        store.descent_fetches(), // a whole-key descent (cost.md §3 "index_fetch")
                        StreamingFeed::Point(store.point_scan_prefetched(row)),
                    )
                }
                CompletePkPoint::Key(key) => (
                    store.point_node_count(),
                    0,
                    store.descent_fetches(), // a whole-key descent (cost.md §3 "index_fetch")
                    StreamingFeed::Point(store.point_scan_deferred(key)),
                ),
                CompletePkPoint::Empty => (
                    0,
                    0,
                    0,
                    StreamingFeed::Point(store.point_scan_prefetched(None)),
                ),
                CompletePkPoint::NotPoint => {
                    let (pages, slabs, fetches) = if empty {
                        (0, 0, 0)
                    } else {
                        let (pages, slabs) =
                            store.overlap_scan_units(&bound, &plan.rel_masks[0])?;
                        (pages, slabs, store.point_fetches(&bound))
                    };
                    (
                        pages,
                        slabs,
                        fetches,
                        StreamingFeed::Range(store.store_scan(bound, reverse)),
                    )
                }
            };
            let mut meter = snap.session.new_meter();
            meter.accrued = subquery_cost; // the folded constant cost (lifetime already charged)
            meter.charge_fetch_block(overlap, slabs, fetches);

            let limit = plan.limit;
            let offset = plan.offset.unwrap_or(0);
            let distinct = plan.distinct;
            let done = empty || limit == Some(0);
            let seen_charge = meter.state_charge();
            let ahead =
                ReadAhead::for_site(plan.filter.get(), &plan.projections, self.host_registry());
            // The cursor keeps its statement's one StmtRng across fetches (entropy.md §5): a later
            // statement on the live session mints its own and never moves this one's clock.
            let rng = snap.session.statement_rng();
            let stream = StreamingScan {
                rejected: 0,
                duplicates: 0,
                access_cost: meter.accrued - subquery_cost,
                filter_cost: self
                    .explain_actual
                    .borrow()
                    .as_ref()
                    .and_then(|p| {
                        p.folded.get(&ActualCostKey {
                            frame: 1,
                            node: "Filter".into(),
                        })
                    })
                    .map_or(0, |v| v.iter().sum()),
                engine: snap,
                plan,
                params: bound_params,
                rng,
                scan,
                meter,
                offset,
                limit,
                distinct,
                seen: StreamDedup::new(crate::spill_buffer::SeenRows::new(
                    self.session.work_mem,
                    self.spill.clone(),
                    seen_charge,
                )),
                passed: 0,
                produced: 0,
                done,
                ahead,
            };
            return Ok(Some(Rows::from_streaming(
                metadata.column_names,
                metadata.column_types,
                Box::new(stream),
            )));
        }

        // Blocking (buffered) shape: buffers its input but yields the output one row at a time.
        let snap = self.snapshot_engine();
        let mut meter = snap.session.new_meter();
        meter.accrued = subquery_cost; // the folded constant cost (lifetime already charged)
        let rng = snap.session.statement_rng();
        if self.session.capture_plan {
            let mut profile = self.explain_actual.take().unwrap_or_default();
            profile.cursor_base = subquery_cost;
            profile.begin_frame();
            snap.explain_actual.replace(Some(profile));
        }
        let stream = BufferedScan {
            engine: snap,
            plan,
            params: bound_params,
            rng,
            meter,
            state: BufState::Pending,
        };
        Ok(Some(Rows::from_streaming(
            metadata.column_names,
            metadata.column_types,
            Box::new(stream),
        )))
    }

    /// Whether a resolved scan plan may be memoized on a prepared statement (spec/design/api.md §2.4).
    /// Subqueries and precompiled regexes are tracked separately during resolution.
    /// Here the relations are vetted: a set-returning / CTE / derived
    /// relation carries a nested plan or generator we do not vet for reuse, and a temp table has no
    /// persistent database identity/revision tuple — so a plan referencing any of those
    /// is never cached (a point lookup / plain join over persistent base tables has none).
    pub(crate) fn plan_cacheable(&self, sp: &SelectPlan) -> bool {
        sp.rels
            .iter()
            .all(|r| r.srf.is_none() && r.cte.is_none() && r.derived.is_none())
            && !self.plan_touches_temp(sp)
    }

    /// Whether any of the plan's relations currently resolves to a SESSION-LOCAL temporary table in
    /// THIS session's visible temp domain. Checked at cache fill (a temp plan is never cached) and
    /// re-checked on every cache HIT: a statement is shared across sessions, and a plan cached where
    /// a name was persistent must not be served on a session whose temp table shadows that name — the
    /// temp domain is session-local and intentionally has no cache signature.
    /// Cheap: one map lookup per relation, against a usually-empty temp catalog.
    pub(crate) fn plan_touches_temp(&self, sp: &SelectPlan) -> bool {
        sp.rels.iter().any(|r| match r.db.as_deref() {
            Some(scope) => scope == "temp",
            None => self.is_temp_table(&r.table_name),
        })
    }

    /// Resolve one base relation's exact estimator-input tuple against the currently visible pinned
    /// database/attachment snapshot. Temp and synthetic/catalog relations stay uncacheable.
    pub(crate) fn estimator_input(&self, rel: &PlanRel) -> Option<EstimatorInputSignature> {
        let snap = match rel.db.as_deref() {
            None => {
                if self.is_temp_table(&rel.table_name) {
                    return None;
                }
                self.read_snap()
            }
            Some("temp") => return None,
            Some("main") => self.read_snap(),
            Some(scope) => self.attach_read_snap(scope)?,
        };
        let table = rel.table_name.to_string();
        let def = snap.table(&table)?;
        // A dynamic timezone set can change independently of the catalog generation.
        if def.indexes.iter().any(|ix| ix.timezone_deps.dynamic) {
            return None;
        }
        Some(EstimatorInputSignature {
            scope: rel.db.clone(),
            database: snap.estimator_identity.clone(),
            cat_gen: snap.cat_gen,
            table: table.clone(),
            revision: snap.estimator_revision(&table),
        })
    }

    pub(crate) fn estimator_inputs(&self, sp: &SelectPlan) -> Option<Vec<EstimatorInputSignature>> {
        sp.rels
            .iter()
            .map(|rel| self.estimator_input(rel))
            .collect()
    }

    /// Reuse only stateless index probes in direct WHERE conjuncts (api.md §2.4).
    /// A nested subquery, one in the select list, or a probe we cannot prove safe
    /// leaves a resolution-time count unmatched and prevents the entire fill.
    fn prepared_scan_inputs(
        &self,
        sp: &SelectPlan,
        mut remaining: usize,
    ) -> Option<Vec<EstimatorInputSignature>> {
        let mut inputs = self.estimator_inputs(sp)?;
        if remaining == 0 {
            return Some(inputs);
        }
        let mut terms = vec![sp.filter.get()?];
        while let Some(term) = terms.pop() {
            let term = match term {
                RExpr::And(l, r, _) => {
                    terms.push(r);
                    terms.push(l);
                    continue;
                }
                RExpr::Not(inner, _) => inner.as_ref(),
                _ => term,
            };
            let operands = match term {
                RExpr::Compare { lhs, rhs, .. } => [Some(lhs.as_ref()), Some(rhs.as_ref())],
                _ => [Some(term), None],
            };
            for expr in operands.into_iter().flatten() {
                let RExpr::Subquery { plan, kind, .. } = expr else {
                    continue;
                };
                let QueryPlan::Select(inner) = plan.as_ref() else {
                    return None;
                };
                let indexed = match kind {
                    SubqueryKind::Exists => inner.phys.existence.as_ref()?.is_indexed(),
                    SubqueryKind::Scalar => matches!(
                        inner.phys.rel_bounds.as_slice(),
                        [Some(ScanBound::Index(ib))] if ib.count_only
                    ),
                    _ => false,
                };
                if !indexed || !query_plan_references_outer(plan, 0) || !self.plan_cacheable(inner)
                {
                    return None;
                }
                for rel in &inner.rels {
                    inputs.push(self.estimator_input(rel)?);
                }
                remaining = remaining.checked_sub(1)?;
            }
        }
        (remaining == 0).then_some(inputs)
    }

    fn estimator_inputs_match(&self, want: &[EstimatorInputSignature]) -> bool {
        want.iter().all(|want| {
            let snap = match want.scope.as_deref() {
                None => {
                    if self.temp_read_snap().table_by_key(&want.table).is_some() {
                        return false;
                    }
                    self.read_snap()
                }
                Some("temp") => return false,
                Some("main") => self.read_snap(),
                Some(scope) => match self.attach_read_snap(scope) {
                    Some(snap) => snap,
                    None => return false,
                },
            };
            snap.table_by_key(&want.table).is_some()
                && std::sync::Arc::ptr_eq(&snap.estimator_identity, &want.database)
                && snap.cat_gen == want.cat_gen
                && std::sync::Arc::ptr_eq(
                    snap.estimator_revision_by_key(&want.table),
                    &want.revision,
                )
        })
    }

    /// Try to serve `ast` as a lazy **deferred** query (spec/design/streaming.md §4/§7) — the
    /// `query()` path for a top-level **set operation** (`UNION`/`INTERSECT`/`EXCEPT`) or a
    /// **pure-query `WITH`**. These are blocking shapes whose output is already projected AND charged
    /// (no per-row top-level projection to defer), so the only streaming win is **lazy-yield**
    /// (streaming.md §7): the cursor defers the whole `run_set_op` / `run_with` to its FIRST pull — so a
    /// `54P01` cost abort, a `54P02` lifetime abort, a `57014` cancellation, or an arithmetic trap
    /// surfaces *during iteration*, not at `query()` (§6) — then yields the buffered result one row at a
    /// time over a frozen snapshot (§5). Returns `None` for any non-set-op/WITH statement, or a
    /// write-classified one (a data-modifying `WITH`, or a `nextval`/`setval` call — [`stmt_is_write`]),
    /// which falls back to the materialized `dispatch` path. Under **full drain** the rows + total cost
    /// are byte-identical to the eager `execute()` path (it drives the SAME `run_set_op` / `run_with`,
    /// §6), so the corpus — which drives `execute()` — stays green by construction; per-core unit tests
    /// pin `query()` == `execute()`.
    pub(crate) fn try_deferred_query(
        &self,
        ast: &Statement,
        params: &[Value],
        cache: Option<&PreparedCache>,
    ) -> Result<Option<Rows>> {
        // A write-classified statement (a data-modifying WITH, a sequence mutator) must take the write
        // gate and never streams (streaming.md §7 / sequences.md §4).
        if self.query_is_write(ast, cache) {
            return Ok(None);
        }
        let query = match ast {
            Statement::SetOp(so) => DeferredQuery::SetOp(so.clone()),
            Statement::With(wq) => {
                if let (Some(slot), Some(core), true) = (cache, &self.core, params.is_empty()) {
                    let hit = slot.with.borrow().clone().filter(|c| {
                        std::ptr::eq(c.core.as_ptr(), std::sync::Arc::as_ptr(core))
                            && self.estimator_inputs_match(&c.inputs)
                    });
                    if let Some(hit) = hit {
                        DeferredQuery::CachedWith(hit)
                    } else {
                        let fill =
                            std::ptr::eq(self.read_snap(), &self.committed).then(|| WithFill {
                                slot: slot.with.clone(),
                                core: std::sync::Arc::downgrade(core),
                            });
                        DeferredQuery::With(wq.clone(), fill)
                    }
                } else {
                    DeferredQuery::With(wq.clone(), None)
                }
            }
            _ => return Ok(None),
        };
        // Resolve the output column names up front (the `Rows` cursor exposes them before the first
        // pull). Planning is unmetered + deterministic, so the names read here are the IDENTICAL names
        // the deferred run produces (the run on first pull reuses `run_set_op`/`run_with` verbatim, so
        // there is no rows/cost drift). A planning error (42P01/42804/…) surfaces at `query()`,
        // matching the eager path.
        let (column_names, column_types) = match &query {
            DeferredQuery::CachedWith(hit) => (
                hit.plan.body.column_names().to_vec(),
                type_names(hit.plan.body.column_types()),
            ),
            _ => self.deferred_column_names(ast)?,
        };
        let stream = DeferredResult {
            captured: None,
            engine: {
                let snap = self.snapshot_engine();
                if self.session.capture_plan {
                    snap.explain_actual
                        .replace(Some(ActualCostProfile::default()));
                }
                snap
            },
            query: Some(query),
            params: params.to_vec(),
            state: DeferredState::Pending,
            cost: 0,
        };
        Ok(Some(Rows::from_streaming(
            column_names,
            column_types,
            Box::new(stream),
        )))
    }

    /// The output column names of a top-level set operation / pure-query `WITH`, resolved by planning
    /// only (no execution) — fills a [`DeferredResult`] cursor's metadata before its first pull
    /// ([`try_deferred_query`]). Mirrors the planning prefix of `run_set_op` / `run_with` exactly so the
    /// names match the deferred run's. Bound params are not needed: column names never depend on bound
    /// values.
    pub(crate) fn deferred_column_names(
        &self,
        ast: &Statement,
    ) -> Result<(Vec<String>, Vec<String>)> {
        let mut ptypes = ParamTypes {
            metadata_only: true,
            ..Default::default()
        };
        let plan = match ast {
            Statement::SetOp(so) => self.plan_query(
                &QueryExpr::SetOp(Box::new(so.clone())),
                None,
                &[],
                &mut ptypes,
            )?,
            Statement::With(wq) => {
                // The planning prefix of `run_with` (cte.md): plan the CTE bindings, then the body with
                // them visible. The body's column names/types are the WITH's output names/types.
                let bindings = self.plan_cte_bindings(
                    &wq.ctes,
                    wq.recursive,
                    &[],
                    None,
                    &mut ptypes,
                    CtePrimary::Body(&wq.body),
                )?;
                let body_q = wq
                    .body
                    .as_query()
                    .expect("a pure-query WITH (DML excluded by stmt_is_write)");
                let visible: Vec<&CteBinding> = bindings.iter().collect();
                self.plan_query(body_q, None, &visible, &mut ptypes)?
            }
            _ => unreachable!("try_deferred_query only calls this for SetOp / With"),
        };
        Ok((
            plan.column_names().to_vec(),
            type_names(plan.column_types()),
        ))
    }

    /// An order-only secondary-index walk charges the full index page
    /// block, then decodes or fetches only the hits the window needs.
    /// A backward walk still preserves ascending PK order within ties.
    #[inline(never)]
    pub(crate) fn exec_index_order_scan(
        &self,
        plan: &SelectPlan,
        io: &IndexOrder,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<SelectResult> {
        let profile_start = meter.accrued;
        let mut filter_work = 0i64;
        let mut output_work = 0i64;
        let snap = self.relation_snap(plan.rels[0].db.as_deref(), &plan.rels[0].table_name);
        let store = snap.store(&plan.rels[0].table_name);
        let istore = snap.index_store(&io.name_key);
        let mask = &plan.rel_masks[0];
        let cover = snap
            .table(&plan.rels[0].table_name)
            .and_then(|t| IntegerCover::new(t, &io.name_key, mask));
        // Up-front index-tree page_read (the full block; the index store has no payload, so no slabs).
        meter.charge(COSTS.page_read * istore.node_count() as i64);

        let limit = plan.limit;
        let offset = plan.offset.unwrap_or(0);
        let mut out: Vec<Vec<Value>> = Vec::new();
        let (mut visited, mut kept, mut passed) = (0usize, 0usize, 0i64);
        if limit != Some(0) {
            let mut seen = StreamDedup::new(crate::spill_buffer::SeenRows::new(
                self.session.work_mem,
                self.spill.clone(),
                meter.state_charge(),
            ));
            let mut row = Row::new();
            let mut visit = |ekey: &[u8], _erow: &Row| -> Result<bool> {
                meter.checkpoint()?;
                if let Some(cover) = &cover {
                    cover.read_hit(ekey, mask, &mut row, meter)?;
                    meter.charge(COSTS.storage_row_read);
                } else {
                    // The ordering proof guarantees a fixed-width storage key.
                    let row_key = ekey
                        .len()
                        .checked_sub(io.pk_width)
                        .map_or(&[][..], |at| &ekey[at..]);
                    let (hit, pages, slabs) = store.get_with_units_touched(row_key, mask)?;
                    row = hit.ok_or_else(|| {
                        EngineError::data_corrupted("an index entry references a stored row")
                    })?;
                    meter.charge(
                        crate::cost::fetch_block_cost(pages, slabs, 1) + COSTS.storage_row_read,
                    );
                    if TableStore::needs_resolution(&row, plan.body_mask()) {
                        store.resolve_columns(&mut row, plan.body_mask())?;
                    }
                }
                let keep = match plan.filter.get() {
                    Some(f) => {
                        let before = meter.accrued;
                        let keep = f.eval_filter(&row, env, meter)?;
                        filter_work += meter.accrued - before;
                        keep
                    }
                    None => true,
                };
                visited += 1;
                kept += usize::from(keep);
                if !keep
                    || (plan.distinct_on > 0
                        && !seen.on_new_run(&row, &plan.order[..plan.distinct_on]))
                {
                    return Ok(true);
                }
                passed += 1;
                if passed <= offset {
                    return Ok(true);
                }
                let before = meter.accrued;
                meter.charge(COSTS.row_produced);
                let mut projected = Vec::with_capacity(plan.projections.len());
                for p in &plan.projections {
                    projected.push(p.eval(&row, env, meter)?);
                }
                output_work += meter.accrued - before;
                meter.admit_row(&projected)?; // the buffered result collector (memory.md §5.1)
                out.push(projected);
                // Stop once a LIMIT window is filled (a top-N over the index order).
                Ok(match limit {
                    Some(l) => (out.len() as i64) < l,
                    None => true,
                })
            };
            // An index store has no payload columns, so its rows carry nothing to mask — whole-row scan.
            if io.reverse {
                let pk_width = io.pk_width;
                walk_index_reverse_grouped(
                    istore,
                    &KeyBound::unbounded(),
                    &|ekey: &[u8]| ekey.len().saturating_sub(pk_width),
                    &mut visit,
                )?;
            } else {
                istore.scan_range(&KeyBound::unbounded(), &mut visit)?;
            }
        }
        let path = if cover.is_some() {
            "scan/covering"
        } else {
            "scan/index"
        };
        self.observe_path(path, visited as i64, visited as i64, -1);
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            let total_work = meter.accrued - profile_start;
            let scan_work = total_work - filter_work - output_work;
            let scan_node = select_actual_rel_node(&plan.rels[0]);
            let root = select_actual_root_node(plan);
            if root != scan_node {
                profile.record(scan_node, scan_work).scan(visited);
            }
            if plan.filter.is_some() && root != "Filter" {
                profile
                    .record_parent("Filter".to_string(), scan_work + filter_work)
                    .rows(visited, kept);
            }
            if plan.distinct_on > 0 {
                profile
                    .record_parent("Distinct".to_string(), scan_work + filter_work)
                    .emitted(passed as usize);
            }
        }
        Ok(SelectResult {
            column_names: plan.column_names.clone(),
            column_types: plan.column_types.clone(),
            rows: out,
            cost: meter.accrued,
        })
    }

    /// Streaming external sort for a single-table `ORDER BY` (spec/design/spill.md §4/§5,
    /// streaming.md §4/§7). Streams scan→filter→[`Sorter`], so the input is never materialized in the
    /// executor heap; the sorter spills sorted runs to disk under `work_mem` (file-backed databases)
    /// and k-way-merges them at `finish`. Runs the **blocking part** (scan + sort + the `OFFSET` skip)
    /// and returns an [`Emitter::Sorted`] holding the [`SortedRows`] pull iterator positioned at the
    /// first output row — so the window's `row_produced` + projection is charged **lazily** by the
    /// caller's emitter drive, one row per pull (the §4/§7 output-laziness follow-on: the output `Vec`
    /// is never built and an early exit skips the rows it never pulls). Results + cost under full drain
    /// are byte-identical to the eager sort: the same `page_read` block, `storage_row_read` per scanned
    /// row, filter `operator_eval`, and `row_produced` per windowed row accrue — only the sort, which
    /// is unmetered (cost.md §3), now spills. Gated (by the caller) to a single table, no join,
    /// non-aggregate, non-DISTINCT, with an `ORDER BY` and no index bound.
    #[inline(never)]
    pub(crate) fn exec_streaming_sort(
        &self,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
        params: &[Value],
    ) -> Result<Emitter> {
        let profile_start = meter.accrued;
        let mut filter_work = 0i64;
        let store = self.store_scoped(plan.rels[0].db.as_deref(), &plan.rels[0].table_name);

        // Unfiltered top-k counts large values during the scan (cost.md §3).
        let (bound, empty) = match &plan.phys.rel_bounds[0] {
            Some(ScanBound::Pk(bp)) => match build_key_bound(bp, params, env.outer, &[]) {
                Some(b) => (b, false),
                None => (KeyBound::unbounded(), true),
            },
            Some(ScanBound::Index(_))
            | Some(ScanBound::Gin(_))
            | Some(ScanBound::Gist(_))
            | Some(ScanBound::PkSet(_))
            | Some(ScanBound::IndexSet(_)) => {
                unreachable!("the streaming sort path is gated to PK/full scans")
            }
            None => (KeyBound::unbounded(), false),
        };
        let collated = plan.order.iter().any(|key| key.collation.is_some());
        let count_values = !collated
            && plan.filter.get().is_none()
            && plan.phys.top_k.is_some_and(|k| k > 0)
            && store.any_spillable_touched(&plan.rel_masks[0]);
        let (overlap, slabs, fetches) = if empty {
            (0, 0, 0)
        } else if count_values {
            (
                store.overlap_node_count(&bound),
                0,
                store.point_fetches(&bound),
            )
        } else {
            let (overlap, slabs) = store.overlap_scan_units(&bound, &plan.rel_masks[0])?;
            (overlap, slabs, store.point_fetches(&bound))
        };
        meter.charge_fetch_block(overlap, slabs, fetches);

        // Build the sorted source in `ORDER BY` order, deferring the window's row_produced +
        // projection to the lazy emitter drive (the caller). Two ways to sort, both yielding a
        // `SortedRows` pull iterator over the survivors:
        //
        // A collated ORDER BY cannot use the `C`-ordered Sorter / spill (collated keys are slice
        // 1e), and collation is in-memory only this slice — so materialize the survivors and sort
        // them with the collation-aware decorate sorter (spec/design/collation.md §8), then wrap the
        // sorted `Vec` as an in-memory `SortedRows`. The metered costs (storage_row_read per scanned
        // row, row_produced per windowed output) are identical to the Sorter path; order_work applies
        // to every survivor (cost.md §3).
        let order_price = order_units(plan) * COSTS.order_work;
        let mut visited = 0;
        let (total, mut sorted, used_top_k) = if collated {
            let mut rows: Vec<Row> = Vec::new();
            // The collated survivor buffer is sort state (memory.md §6.4).
            let mut charge = meter.state_charge();
            if !empty {
                // Read-only SELECT feed: reconstruct only the touched columns (Track A1).
                store.scan_range(&bound, &mut |_key, row| {
                    visited += 1;
                    meter.checkpoint()?;
                    meter.charge(COSTS.storage_row_read);
                    let resolved = if TableStore::needs_resolution(row, &plan.rel_masks[0]) {
                        let mut r = row.clone();
                        store.resolve_columns(&mut r, &plan.rel_masks[0])?;
                        Some(r)
                    } else {
                        None
                    };
                    let row_ref = resolved.as_ref().unwrap_or(row);
                    let keep = match plan.filter.get() {
                        Some(f) => {
                            let before = meter.accrued;
                            let keep = f.eval_filter(row_ref, env, meter)?;
                            filter_work += meter.accrued - before;
                            keep
                        }
                        None => true,
                    };
                    if keep {
                        let mut owned = resolved.unwrap_or_else(|| row.clone());
                        null_untouched(&mut owned, &plan.rel_masks[0]);
                        if charge.active() {
                            charge.reserve(meter, crate::memsize::row_bytes(&owned))?;
                        }
                        meter.charge(order_price);
                        rows.push(owned);
                    }
                    Ok(true)
                })?;
            }
            let total = rows.len() as i64;
            if let Some(k) = plan.phys.top_k {
                // The selection discards rows: release the buffer, re-reserve the kept rows.
                charge.release_all();
                let acct = meter.query.clone();
                let r = top_k_rows(rows, &plan.order, k, &acct, meter);
                rows = meter.cost_first(r)?;
                if charge.active() {
                    for row in &rows {
                        charge.reserve(meter, crate::memsize::row_bytes(row))?;
                    }
                }
            } else {
                let acct = meter.query.clone();
                let r = sort_rows(&mut rows, &plan.order, &acct, meter);
                meter.cost_first(r)?;
            }
            (
                total,
                crate::spill::SortedRows::InMemory(rows.into_iter(), charge),
                plan.phys.top_k.is_some(),
            )
        } else {
            // Stream the scan → filter → sorter. ORDER BY is blocking, so the scan never
            // short-circuits: every in-range row is read (charging storage_row_read), its touched
            // columns resolved (large-values.md §14), the WHERE applied (charging operator_eval), and
            // a survivor pushed into the sorter, which spills when it exceeds the budget. Only
            // surviving rows are cloned.
            let use_top_k = plan
                .phys
                .top_k
                .is_some_and(|k| self.streaming_top_k_fits(plan, k));
            // For variable payloads try a bounded heap until the first
            // oversized winner, then transfer the stable prefix (spill.md §4.1).
            let row_limit = plan
                .phys
                .top_k
                .filter(|&k| !use_top_k && k > 0)
                .and_then(|k| {
                    let mut limit = i64::try_from(self.session.work_mem).unwrap_or(i64::MAX) / k;
                    if meter.query.active() {
                        // Account for the replacement before evicting its victim.
                        let remaining = meter.query.limit - meter.query.used.get();
                        limit = limit.min(remaining / k.checked_add(1)?);
                    }
                    usize::try_from(limit).ok()
                })
                .filter(|limit| *limit >= 8 + 40 * plan.rel_masks[0].len());
            let mut keeper = (use_top_k || row_limit.is_some()).then(|| {
                TopKKeeper::new(plan.phys.top_k.unwrap(), &plan.order, false)
                    .with_charge(meter.state_charge())
            });
            let mut sorter = (!use_top_k).then(|| self.new_sorter(&plan.order));
            let mut total = 0i64;
            if !empty {
                // Read-only SELECT feed: only the touched columns are read, each resolved straight
                // from its leaf (the columnar lanes' walk, packed-leaf.md §11 Track A5) into one
                // reused row whose untouched slots stay NULL — the form sort state holds (memory.md
                // §6.1). The sort takes the row only when it keeps it: the sorter always, the top-k
                // heap when the row enters it.
                let mask = &plan.rel_masks[0];
                let width = store.col_types().len();
                // Integer sort keys have zero variable charge. Reject only
                // strictly worse leaders before reconstructing the projection.
                let types = store.col_types();
                let native = types.iter().enumerate().all(|(c, t)| {
                    mask.get(c) == Some(&false) || matches!(t,ColType::Scalar(s) if s.is_integer())
                });
                // Ranking depends on the ORDER BY columns alone. A variable
                // projection can stay on its page for a provable loser.
                let rank_inline = !native
                    && plan.filter.get().is_none()
                    && plan
                        .order
                        .iter()
                        .all(|key| matches!(types[key.col],ColType::Scalar(s) if s.is_integer()));
                let test = plan.filter.get().and_then(pipeline::IntegerPredicate::bind);
                let early = native && (test.is_some() || plan.filter.get().is_none());
                let mut scratch: Row = Vec::new();
                let mut visit = |node: &crate::pmap::Node, i: usize| -> Result<()> {
                    meter.checkpoint()?; // enforce the cost ceiling per scanned row (CLAUDE.md §13)
                    meter.charge(COSTS.storage_row_read);
                    let inline = (count_values || rank_inline)
                        && node.packed.as_ref().is_some_and(|p| p.inline_only());
                    if count_values && !inline {
                        let u = node.record_scan_units(i, store.shape(), store.cap(), mask);
                        if u.pages != 0 || u.decompress != 0 {
                            meter.charge_fetch_block(u.pages, u.decompress, 0);
                            meter.guard()?;
                        }
                    }
                    if early || (rank_inline && keeper.is_some() && inline) {
                        let read = |c: usize| {
                            let ColType::Scalar(t) = types[c] else {
                                unreachable!()
                            };
                            node.integer_at(i, c, t)
                        };
                        if let Some((c, f)) = &test {
                            // Match the evaluator's node and first operand guards.
                            meter.guard()?;
                            filter_work += f.cost();
                            meter.charge(f.cost());
                            meter.guard()?;
                            if !f.passes(read(*c)) {
                                return Ok(());
                            }
                        }
                        if let Some(k) = &keeper
                            && read(plan.order[0].col).is_some_and(|x| k.rejects_integer(x))
                        {
                            total += 1;
                            meter.charge(order_price);
                            return Ok(());
                        }
                    }
                    if scratch.len() != width {
                        scratch = vec![Value::Null; width];
                    }
                    for (c, slot) in scratch.iter_mut().enumerate() {
                        if mask.get(c) != Some(&false) {
                            *slot = node.col_at_resolved(i, c)?;
                        }
                    }
                    let keep = match plan.filter.get().filter(|_| !early) {
                        Some(f) => {
                            let before = meter.accrued;
                            let keep = f.eval_filter(&scratch, env, meter)?;
                            filter_work += meter.accrued - before;
                            keep
                        }
                        None => true,
                    };
                    if keep {
                        total += 1;
                        meter.charge(order_price);
                        if let (Some(k), Some(limit)) = (&keeper, row_limit)
                            && crate::spill::row_bytes(&scratch) > limit
                            && k.competitive(&scratch)
                        {
                            let (prefix, mut charge) = keeper.take().unwrap().finish_charged();
                            charge.release_all();
                            for row in prefix {
                                sorter.as_mut().unwrap().push(row)?;
                            }
                        }
                        let pushed = if let Some(k) = &mut keeper {
                            k.offer(&mut scratch, meter)
                        } else {
                            // Each survivor charges its sort keys as the sorter receives it
                            // (cost.md §3 "sort_key / hash_key").
                            charge_sort_keys(meter, &scratch, &plan.order).and_then(|()| {
                                sorter.as_mut().unwrap().push(std::mem::take(&mut scratch))
                            })
                        };
                        meter.cost_first(pushed)?;
                    }
                    Ok(()) // never stop early — the sort must see every row
                };
                let (n, _, scanned) = store.fold_scan_masked(&bound, &mut visit);
                scanned?;
                visited = n;
            }
            let used_top_k = keeper.is_some();
            let sorted = if let Some(k) = keeper {
                let (rows, charge) = k.finish_charged();
                crate::spill::SortedRows::InMemory(rows.into_iter(), charge)
            } else {
                sorter.unwrap().finish()?
            };
            (total, sorted, used_top_k)
        };

        // LIMIT / OFFSET window over the sort's total row count (known without materializing the
        // output). Clamp in the i64 domain (CLAUDE.md §8). The OFFSET skip is part of the blocking
        // part (unwindowed — no row_produced), done now so `sorted` is positioned at the first output
        // row; the emitter drive then yields exactly `remaining` rows, charging row_produced +
        // projection per pull (streaming.md §4/§7).
        let start = plan.offset.unwrap_or(0).min(total);
        let end = match plan.limit {
            Some(lim) if lim < total - start => start + lim,
            _ => total,
        };
        for _ in 0..start {
            sorted.next()?; // skip the OFFSET rows (unwindowed — no row_produced)
        }
        self.observe_path(
            if used_top_k {
                "sort/top-k"
            } else {
                "sort/full"
            },
            total,
            -1,
            -1,
        );
        self.observe_path("scan/stream", visited as i64, -1, -1);
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            let blocking_work = meter.accrued - profile_start;
            let filter_end = blocking_work - total * order_price;
            let scan_work = filter_end - filter_work;
            let scan_node = select_actual_rel_node(&plan.rels[0]);
            let root = select_actual_root_node(plan);
            if root != scan_node {
                profile.record(scan_node, scan_work).scan(visited);
            }
            if plan.filter.is_some() && root != "Filter" {
                profile
                    .record_parent("Filter".to_string(), filter_end)
                    .rows(visited, total as usize);
            }
            if root != "Sort" {
                profile
                    .record_parent("Sort".to_string(), blocking_work)
                    .sorted(plan, total as usize);
            }
        }
        Ok(Emitter::Sorted {
            sorted,
            remaining: (end - start) as usize,
        })
    }

    /// Whether a file-backed all-C scan's K fixed-width rows fit the cross-core logical top-k
    /// work_mem estimate (8 bytes per row + 40 per value). In-memory / unlimited handles always
    /// use top-k. Untouched slots are nulled in the retained copy; a touched variable/open type has
    /// no static maximum and uses the runtime admission check.
    fn streaming_top_k_fits(&self, plan: &SelectPlan, k: i64) -> bool {
        if k == 0 || self.path.is_none() || self.session.work_mem == 0 {
            return true;
        }
        let Some(table) = self.table_scoped(plan.rels[0].db.as_deref(), &plan.rels[0].table_name)
        else {
            return false;
        };
        // A decimal with a declared precision has a bounded size too, so its rows are budgeted like
        // the fixed-width ones, plus its largest digit-group payload (spill.md): `p` digits, and the
        // `|s|` trailing zeros a negative scale keeps (decimal.md §2).
        let mut decimal_bytes = 0usize;
        if table.columns.iter().enumerate().any(|(i, col)| {
            if !plan.rel_masks[0][i] {
                return false;
            }
            if let (Type::Scalar(ScalarType::Decimal), Some(typmod)) = (&col.ty, &col.decimal) {
                decimal_bytes += crate::costs::MEMORY_DECIMAL_GROUP as usize
                    * (typmod.precision as usize + (-i32::from(typmod.scale)).max(0) as usize)
                        .div_ceil(4);
                return false;
            }
            // A layout class with a constant key width (layout-classes.md §3), interval included.
            col.ty.peel_width() == 0
        }) {
            return false;
        }
        let row_budget = 8usize
            .saturating_add(40usize.saturating_mul(table.columns.len()))
            .saturating_add(decimal_bytes);
        usize::try_from(k).is_ok_and(|count| count <= self.session.work_mem / row_budget)
    }

    // Share the same driver scan between the eager and spillable top-N paths.
    pub(crate) fn pulls_probe_driver(plan: &SelectPlan) -> bool {
        if plan.rels.len() != 2 || !plan.phys.join_pk_ordered {
            return false;
        }
        let outer = super::optimize::physical_rel_ordinal(plan, 0);
        let inner = super::optimize::physical_rel_ordinal(plan, 1);
        let Some(ScanBound::Pk(pk)) = &plan.phys.rel_inl_bounds[inner] else {
            return false;
        };
        if pk.eq_cols.len() != pk.member_count
            || pk.range.is_some()
            || plan.phys.rel_bounds[outer].is_some()
            || plan.pushed_local_filter(outer).is_some()
        {
            return false;
        }
        true
    }
    pub(crate) fn ordered_probe_driver(
        &self,
        plan: &SelectPlan,
        meter: &mut Meter,
    ) -> Result<Option<crate::storage::StoreScan>> {
        if !Self::pulls_probe_driver(plan) {
            return Ok(None);
        }
        let outer = super::optimize::physical_rel_ordinal(plan, 0);
        let rel = &plan.rels[outer];
        let store = self.store_scoped(rel.db.as_deref(), &rel.table_name);
        let bound = KeyBound::unbounded();
        let (pages, slabs) = store.overlap_scan_units(&bound, &plan.rel_masks[outer])?;
        meter.charge(COSTS.page_read * pages as i64 + COSTS.value_decompress * slabs as i64);
        Ok(Some(store.store_scan(bound, false)))
    }

    pub(crate) fn next_probe_driver(
        scan: &mut crate::storage::StoreScan,
        mask: &[bool],
        meter: &mut Meter,
    ) -> Result<Option<Row>> {
        let Some(mut row) = scan.next_row()? else {
            return Ok(None);
        };
        meter.checkpoint()?;
        meter.charge(COSTS.storage_row_read);
        scan.resolve_columns(&mut row, mask)?;
        Ok(Some(row))
    }

    /// Streaming two-table INNER/CROSS join whose `ORDER BY` is satisfied by the OUTER (first)
    /// relation's primary-key scan order (cost.md §3 "secondary-index order" companion — the join
    /// top-N). The physical join produces combined rows in `(outer PK, inner key)` order — which
    /// IS the requested order, since the outer drives the loop in PK order — so the blocking sort is
    /// elided, and with a `LIMIT` the loop STOPS once the window is filled. An ordinary inner is
    /// materialized once; an index-nested-loop inner is opened per outer row and later seeks are
    /// skipped when the window fills. Gated (by the caller / `plan.phys.join_pk_ordered`) to exactly
    /// two non-lateral base relations, an INNER or CROSS join, a `LIMIT`, and an `ORDER BY` the outer
    /// PK satisfies.
    #[inline(never)]
    pub(crate) fn exec_streaming_join(
        &self,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
        params: &[Value],
        outer: &[&[Value]],
        stmt_rng: &crate::seam::StmtRng,
    ) -> Result<SelectResult> {
        let profile_start = meter.accrued;
        let mut rel_work = std::collections::HashMap::<usize, i64>::new();
        let mut filter_work = 0i64;
        let mut output_work = 0i64;
        // Materialize the selected physical outer once, in primary-key order. An ordinary inner is
        // materialized once too; an INL inner is opened below per outer row. Every local row is
        // placed back into its original logical slot interval before expression evaluation.
        let outer_ordinal = super::optimize::physical_rel_ordinal(plan, 0);
        let inner_ordinal = super::optimize::physical_rel_ordinal(plan, 1);
        let mut before = meter.accrued;
        let mut driver = self.ordered_probe_driver(plan, meter)?;
        let left_rows = if driver.is_some() {
            Vec::new()
        } else {
            self.materialize_rel(
                plan,
                outer_ordinal,
                params,
                outer,
                &[],
                stmt_rng,
                env.ctes,
                meter,
            )?
        };
        rel_work.insert(outer_ordinal, meter.accrued - before);
        let right_inl = plan.phys.rel_inl_bounds[inner_ordinal].is_some();
        let right_rows = if right_inl {
            Vec::new()
        } else {
            before = meter.accrued;
            let rows = self.materialize_rel(
                plan,
                inner_ordinal,
                params,
                outer,
                &[],
                stmt_rng,
                env.ctes,
                meter,
            )?;
            rel_work.insert(inner_ordinal, meter.accrued - before);
            rows
        };
        // The residual ON after an ON pushdown (planner.md §3.3), else the complete ON.
        let on = plan.join_on(0);
        // After a pushdown only the residual WHERE remains over the joined rows (planner.md §3.2).
        let post_join_filter = plan.post_join_filter();

        let limit = plan.limit;
        let offset = plan.offset.unwrap_or(0);
        let mut out: Vec<Vec<Value>> = Vec::new();
        let mut inl_rows: Vec<Row> = Vec::new();
        let (mut probes, mut joined, mut passed) = (0usize, 0usize, 0i64);
        if limit != Some(0) {
            let hash_table = plan
                .phys
                .hash_join
                .as_ref()
                .map(|hash_plan| {
                    HashJoinTable::build(
                        hash_plan,
                        plan.rels[inner_ordinal].offset,
                        plan.rels[outer_ordinal].offset,
                        &right_rows,
                        meter,
                    )
                })
                .transpose()?;
            let mut buffered = left_rows.iter();
            'outer: loop {
                let row;
                let left = if let Some(scan) = driver.as_mut() {
                    let Some(next) =
                        Self::next_probe_driver(scan, &plan.rel_masks[outer_ordinal], meter)?
                    else {
                        break;
                    };
                    *rel_work.entry(outer_ordinal).or_default() += COSTS.storage_row_read;
                    row = next;
                    &row
                } else if let Some(left) = buffered.next() {
                    left
                } else {
                    break;
                };
                probes += 1;
                // The previous outer row's INL re-materialization is consumed (memory.md §5.3).
                meter.release_rows_masked(&inl_rows, &plan.rel_masks[inner_ordinal]);
                let hash_rows;
                let current_right = if right_inl {
                    let outer_logical =
                        super::exec_emit::place_physical_relation_row(plan, outer_ordinal, left);
                    before = meter.accrued;
                    inl_rows = self.materialize_rel(
                        plan,
                        inner_ordinal,
                        params,
                        outer,
                        &outer_logical,
                        stmt_rng,
                        env.ctes,
                        meter,
                    )?;
                    *rel_work.entry(inner_ordinal).or_default() += meter.accrued - before;
                    &inl_rows
                } else if let Some(table) = &hash_table {
                    hash_rows = table
                        .probe(plan.phys.hash_join.as_ref().unwrap(), left, meter)?
                        .into_iter()
                        .map(|ri| right_rows[ri].clone())
                        .collect();
                    &hash_rows
                } else {
                    &right_rows
                };
                for right in current_right {
                    meter.join_pair(!right_inl && hash_table.is_none())?;
                    let combined = super::exec_emit::combine_physical_relation_rows(
                        plan,
                        outer_ordinal,
                        left,
                        inner_ordinal,
                        right,
                    );
                    // INNER: keep the pair iff its ON is TRUE (3VL); CROSS: keep every pair (no ON).
                    let keep = match &on {
                        Some(pred) => pred.eval_filter(&combined, env, meter)?,
                        None => true,
                    };
                    if !keep {
                        continue;
                    }
                    joined += 1;
                    // The residual WHERE over the combined row (per surviving pair).
                    let pass = match &post_join_filter {
                        Some(f) => {
                            before = meter.accrued;
                            let pass = f.eval_filter(&combined, env, meter)?;
                            filter_work += meter.accrued - before;
                            pass
                        }
                        None => true,
                    };
                    if !pass {
                        continue;
                    }
                    passed += 1;
                    if passed <= offset {
                        continue;
                    }
                    meter.checkpoint()?; // enforce the cost ceiling per produced row (CLAUDE.md §13)
                    before = meter.accrued;
                    meter.charge(COSTS.row_produced);
                    let mut projected = Vec::with_capacity(plan.projections.len());
                    for p in &plan.projections {
                        projected.push(p.eval(&combined, env, meter)?);
                    }
                    output_work += meter.accrued - before;
                    meter.admit_row(&projected)?; // the buffered result collector (memory.md §5.1)
                    out.push(projected);
                    // Stop the whole nested loop once the LIMIT window is filled.
                    if let Some(l) = limit
                        && out.len() as i64 >= l
                    {
                        break 'outer;
                    }
                }
            }
        }
        self.observe_join(plan.phys.hash_join.is_some(), right_inl, probes);
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            let root = select_actual_root_node(plan);
            if driver.is_some() {
                profile.observe_scan(outer_ordinal, probes, probes);
            }
            for ordinal in [outer_ordinal, inner_ordinal] {
                let node = select_actual_rel_node(&plan.rels[ordinal]);
                if root != node {
                    profile.record_scan(
                        node,
                        rel_work.get(&ordinal).copied().unwrap_or(0),
                        ordinal,
                        plan,
                    );
                }
            }
            let through_join = meter.accrued - profile_start - filter_work - output_work;
            let join_node = if plan.phys.hash_join.is_some() {
                "Hash Join"
            } else {
                "Nested Loop"
            };
            if root != join_node {
                profile
                    .record_parent(join_node.to_string(), through_join)
                    .streaming_join(
                        joined,
                        plan.phys.hash_join.is_some(),
                        limit != Some(0),
                        probes,
                    );
            }
            if post_join_filter.is_some() && root != "Filter" {
                profile
                    .record_parent("Filter".to_string(), through_join + filter_work)
                    .rows(joined, passed as usize);
            }
        }
        // The join's relation buffers are consumed (memory.md §5.3).
        meter.release_rows_masked(&inl_rows, &plan.rel_masks[inner_ordinal]);
        meter.release_rows_masked(&left_rows, &plan.rel_masks[outer_ordinal]);
        meter.release_rows_masked(&right_rows, &plan.rel_masks[inner_ordinal]);
        Ok(SelectResult {
            column_names: plan.column_names.clone(),
            column_types: plan.column_types.clone(),
            rows: out,
            cost: meter.accrued,
        })
    }

    /// P8 N-way join top-N. The selected left subtree is fully materialized in driver-PK order;
    /// only the final append step streams and stops after the OFFSET/LIMIT window fills.
    #[inline(never)]
    pub(crate) fn exec_streaming_nway_join(
        &self,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
        params: &[Value],
        outer: &[&[Value]],
        stmt_rng: &crate::seam::StmtRng,
    ) -> Result<SelectResult> {
        let profile_start = meter.accrued;
        let mut filter_work = 0i64;
        let mut output_work = 0i64;
        let mut materialized = Vec::with_capacity(plan.rels.len());
        let mut rel_work = vec![0i64; plan.rels.len()];
        for (ordinal, rel) in plan.rels.iter().enumerate() {
            if rel.lateral || plan.phys.rel_inl_bounds[ordinal].is_some() {
                materialized.push(Vec::new());
            } else {
                let before = meter.accrued;
                materialized.push(self.materialize_rel(
                    plan,
                    ordinal,
                    params,
                    outer,
                    &[],
                    stmt_rng,
                    env.ctes,
                    meter,
                )?);
                rel_work[ordinal] = meter.accrued - before;
            }
        }
        let final_position = plan.rels.len() - 1;
        let running = self.exec_costed_nway_join(
            plan,
            env,
            params,
            outer,
            &materialized,
            &mut rel_work,
            final_position - 1,
            stmt_rng,
            meter,
        )?;
        let inner = plan.phys.relation_order[final_position];
        let step = &plan.phys.join_steps[final_position - 1];
        let inner_inl = plan.phys.rel_inl_bounds[inner].is_some();
        let inner_rows = &materialized[inner];
        let hash_table = step
            .hash_join
            .as_ref()
            .map(|hash| HashJoinTable::build(hash, plan.rels[inner].offset, 0, inner_rows, meter))
            .transpose()?;
        // After a pushdown only the residual WHERE remains over the joined rows (planner.md §3.2),
        // and each join evaluates only its residual ON (§3.3).
        let post_join_filter = plan.post_join_filter();
        let join_ons = plan.join_ons();

        let limit = plan.limit;
        let offset = plan.offset.unwrap_or(0);
        let mut passed = 0i64;
        let mut rows = Vec::new();
        let mut inl_rows: Vec<Row> = Vec::new();
        let (mut probes, mut joined) = (0usize, 0usize);
        if limit != Some(0) {
            'outer: for left in &running {
                probes += 1;
                // The previous left row's INL re-materialization is consumed (memory.md §5.3).
                meter.release_rows_masked(&inl_rows, &plan.rel_masks[inner]);
                let hash_rows;
                let candidates = if inner_inl {
                    let before = meter.accrued;
                    inl_rows = self.materialize_rel(
                        plan, inner, params, outer, left, stmt_rng, env.ctes, meter,
                    )?;
                    rel_work[inner] += meter.accrued - before;
                    &inl_rows
                } else if let Some(table) = &hash_table {
                    hash_rows = table
                        .probe(step.hash_join.as_ref().expect("hash step"), left, meter)?
                        .into_iter()
                        .map(|index| inner_rows[index].clone())
                        .collect();
                    &hash_rows
                } else {
                    inner_rows
                };
                for right in candidates {
                    meter.join_pair(!inner_inl && hash_table.is_none())?;
                    let mut combined = left.clone();
                    let inner_offset = plan.rels[inner].offset;
                    combined[inner_offset..inner_offset + right.len()].clone_from_slice(right);
                    let mut keep = true;
                    for &on_index in &step.on_indices {
                        let Some(predicate) = &join_ons[on_index] else {
                            continue;
                        };
                        if !predicate.eval_filter(&combined, env, meter)? {
                            keep = false;
                            break;
                        }
                    }
                    if !keep {
                        continue;
                    }
                    joined += 1;
                    let pass = match &post_join_filter {
                        Some(filter) => {
                            let before = meter.accrued;
                            let pass = filter.eval_filter(&combined, env, meter)?;
                            filter_work += meter.accrued - before;
                            pass
                        }
                        None => true,
                    };
                    if !pass {
                        continue;
                    }
                    passed += 1;
                    if passed <= offset {
                        continue;
                    }
                    meter.checkpoint()?;
                    let before = meter.accrued;
                    meter.charge(COSTS.row_produced);
                    let mut projected = Vec::with_capacity(plan.projections.len());
                    for projection in &plan.projections {
                        projected.push(projection.eval(&combined, env, meter)?);
                    }
                    output_work += meter.accrued - before;
                    meter.admit_row(&projected)?; // the buffered result collector (memory.md §5.1)
                    rows.push(projected);
                    if limit.is_some_and(|limit| rows.len() as i64 >= limit) {
                        break 'outer;
                    }
                }
            }
        }
        self.observe_join(hash_table.is_some(), inner_inl, probes);
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            for &ordinal in &plan.phys.relation_order {
                profile.record_scan(
                    select_actual_rel_node(&plan.rels[ordinal]),
                    rel_work[ordinal],
                    ordinal,
                    plan,
                );
            }
            let through_join = meter.accrued - profile_start - filter_work - output_work;
            profile
                .record_parent(
                    if step.hash_join.is_some() {
                        "Hash Join"
                    } else {
                        "Nested Loop"
                    }
                    .to_string(),
                    through_join,
                )
                .streaming_join(joined, step.hash_join.is_some(), true, probes);
            if post_join_filter.is_some() {
                profile
                    .record_parent("Filter".to_string(), through_join + filter_work)
                    .rows(joined, passed as usize);
            }
        }
        // The join's input buffers are consumed (memory.md §5.3).
        meter.release_rows_masked(&inl_rows, &plan.rel_masks[inner]);
        meter.release_rows_masked(&running, &plan.memory_mask(meter));
        for (ordinal, buffer) in materialized.iter().enumerate() {
            meter.release_rows_masked(buffer, &plan.rel_masks[ordinal]);
        }
        Ok(SelectResult {
            column_names: plan.column_names.clone(),
            column_types: plan.column_types.clone(),
            rows,
            cost: meter.accrued,
        })
    }

    /// Build a [`Sorter`](crate::spill::Sorter) for `order`, bounded by this handle's `work_mem`.
    /// Spilling is enabled only when the host supplied scratch backing. The Node/file host uses the
    /// OS temp directory, independently of the database path, so read-only filesystems remain
    /// readable; in-memory hosts have no scratch backing and never spill (spill.md §2/§4).
    pub(crate) fn new_sorter(&self, order: &[SortKey]) -> crate::spill::Sorter {
        crate::spill::Sorter::new(
            order.to_vec(),
            self.session.work_mem,
            self.spill.clone(),
            crate::cost::StateCharge::new(self.session.query_account()),
        )
    }

    /// Borrow each key while its leaf is pinned. Only the seek uses the
    /// sibling row. Pushed predicates read relation-local column offsets.
    #[allow(clippy::too_many_arguments)]
    pub(super) fn gather_index_rows(
        &self,
        plan: &SelectPlan,
        ri: usize,
        ib: &IndexBound,
        left: &[Value],
        env: &EvalEnv,
        meter: &mut Meter,
        buffer: Option<&[bool]>,
        emit: &mut dyn FnMut(Row, &mut Meter) -> Result<()>,
    ) -> Result<usize> {
        let Some((bound, prefix)) = build_index_bound(ib, env.params, env.outer, left) else {
            return Ok(0);
        };
        let rel = &plan.rels[ri];
        let snap = self.relation_snap(rel.db.as_deref(), &rel.table_name);
        let store = snap.store(&rel.table_name);
        let index = snap.index_store(&ib.name_key);
        let touched = &plan.rel_masks[ri];
        let pushed = plan.pushed_local_filter(ri);
        let cover = snap
            .table(&rel.table_name)
            .and_then(|t| IntegerCover::new(t, &ib.name_key, touched));
        let mut slots = store.index_slots();
        let spillable = store.any_spillable_touched(touched);
        let height = store.height();
        let mut examined = 0;
        let mut row = Row::new();
        meter.charge_block(index.overlap_node_count(&bound), 0);
        index.scan_range(&bound, &mut |key, _| {
            meter.checkpoint()?;
            if let Some(cover) = &cover {
                cover.read_hit(key, touched, &mut row, meter)?;
            } else {
                let mut pages = height;
                let mut slabs = 0;
                let pk = ib.gather_key(key, prefix, store.shape().key_len);
                let (leaf, slot) = slots.locate(pk)?;
                if spillable {
                    let units = leaf.record_scan_units(slot, store.shape(), store.cap(), touched);
                    pages += units.pages;
                    slabs = units.decompress;
                }
                if plan.rels.len() > 1 && buffer.is_none() {
                    // Only survivors take ownership of the masked row.
                    row.resize(touched.len(), Value::Null);
                    for (c, want) in touched.iter().enumerate() {
                        if *want {
                            row[c] = leaf.col_at_resolved(slot, c)?;
                        }
                    }
                } else {
                    row = leaf.row_at_masked(slot, touched)?;
                    store.resolve_columns_buffering(&mut row, touched, buffer)?;
                }
                meter.charge_fetch_block(pages, slabs, 1);
            }
            meter.charge(COSTS.storage_row_read);
            examined += 1;
            if let Some(filter) = pushed
                && !filter.eval_filter(&row, env, meter)?
            {
                return Ok(true);
            }
            emit(std::mem::take(&mut row), meter)?;
            Ok(true)
        })?;
        self.observe_path(
            if cover.is_some() {
                "scan/covering"
            } else {
                "scan/index"
            },
            examined as i64,
            examined as i64,
            -1,
        );
        Ok(examined)
    }

    /// Materialize one FROM relation `ri` into its rows, given the current outer-row stack `outer`
    /// (spec/design/grammar.md §15/§44). A base table is scanned (a PK/index bound may seek via
    /// `outer`); an SRF is generated; a CTE / derived table is delivered / run in place. For a
    /// CORRELATED `LATERAL` relation (§44) the caller passes `outer` EXTENDED with the combined
    /// left-hand row, so the body / SRF args read that row as their immediate outer; a non-lateral
    /// relation is passed the query's own `outer`, which is exactly the frame its body was planned
    /// against (the enclosing query's scope, §42).
    pub(crate) fn materialize_rel(
        &self,
        plan: &SelectPlan,
        ri: usize,
        params: &[Value],
        outer: &[&[Value]],
        left: &[Value],
        rng: &crate::seam::StmtRng,
        ctes: CteCtx,
        meter: &mut Meter,
    ) -> Result<Vec<Row>> {
        self.materialize_rel_buffering(plan, ri, params, outer, left, rng, ctes, meter, None)
    }

    /// [`materialize_rel`](Self::materialize_rel) keeping a base table's `buffer` columns by
    /// reference (`TableStore::resolve_columns_buffering`, spec/design/large-values.md §16);
    /// `buffer` is `None` for every caller but the eager lane.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn materialize_rel_buffering(
        &self,
        plan: &SelectPlan,
        ri: usize,
        params: &[Value],
        outer: &[&[Value]],
        left: &[Value],
        rng: &crate::seam::StmtRng,
        ctes: CteCtx,
        meter: &mut Meter,
        buffer: Option<&[bool]>,
    ) -> Result<Vec<Row>> {
        let rel = &plan.rels[ri];
        let pushed = plan.pushed_local_filter(ri);
        let computed = rel.srf.is_some() || rel.cte.is_some() || rel.derived.is_some();
        let mut candidates = None;
        let rows = self.materialize_rel_rows(
            plan,
            ri,
            params,
            outer,
            left,
            rng,
            ctes,
            meter,
            buffer,
            &mut candidates,
        )?;
        let (Some(pushed), true) = (pushed, computed) else {
            if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
                profile.observe_scan(ri, candidates.unwrap_or(rows.len()), rows.len());
            }
            return Ok(rows);
        };
        // A computed relation's scan-pushed filter (planner.md §3.2) runs over its produced rows in
        // production order; each rejected row's reservation is released before the join reads them.
        let candidates = rows.len();
        // The filter runs in its own frame, off the relation recursion above (cost.md §7.1).
        outline(|| {
            let env = EvalEnv {
                exec: self,
                params,
                outer,
                rng,
                ctes,
                host_batch: None,
            };
            let mut kept = Vec::with_capacity(rows.len());
            for row in rows {
                if pushed.eval_filter(&row, &env, meter)? {
                    kept.push(row);
                } else {
                    meter.release_row_masked(&row, &plan.rel_masks[ri]);
                }
            }
            if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
                profile.observe_scan(ri, candidates, kept.len());
            }
            Ok(kept)
        })
    }

    /// Produce relation `ri`'s rows; a base table applies its pushed filter as its access path
    /// admits each row.
    #[allow(clippy::too_many_arguments)]
    fn materialize_rel_rows(
        &self,
        plan: &SelectPlan,
        ri: usize,
        params: &[Value],
        outer: &[&[Value]],
        left: &[Value],
        rng: &crate::seam::StmtRng,
        ctes: CteCtx,
        meter: &mut Meter,
        buffer: Option<&[bool]>,
        candidates: &mut Option<usize>,
    ) -> Result<Vec<Row>> {
        let rel = &plan.rels[ri];
        // A WHERE contradiction (planner.md §3.1) reads no relation: nothing is scanned, generated,
        // or run, and nothing is charged.
        if plan.where_contradiction() {
            return Ok(Vec::new());
        }
        let env = EvalEnv {
            exec: self,
            params,
            outer,
            rng,
            ctes,
            host_batch: None,
        };
        // A set-returning relation is generated, not scanned (functions.md §10): produce its rows,
        // charging generated_row per element (its args read `outer` — implicitly lateral, §44).
        // Every relation row is a query-memory row buffer entry under the relation's touched mask
        // (memory.md §3/§5.1). The two unbounded generators admit as they produce; the remaining
        // producers are bounded by an existing input value or the catalog and admit their output.
        let mask = &plan.rel_masks[ri];
        if let Some(srf) = &rel.srf {
            return outline(|| {
                let rows = match srf.kind {
                    SrfKind::Scalar => {
                        let value = srf.args[0].eval(&[], &env, meter)?;
                        meter.checkpoint()?;
                        meter.charge(COSTS.generated_row);
                        Ok(vec![vec![value]])
                    }
                    SrfKind::GenerateSeries => {
                        return self.generate_series_rows(srf, &env, meter, mask);
                    }
                    SrfKind::GenerateTimestampSeries => {
                        return self.generate_timestamp_series_rows(srf, &env, meter, mask);
                    }
                    SrfKind::Unnest => return self.unnest_rows(srf, &env, meter, mask),
                    SrfKind::UnnestRecord => {
                        return self.unnest_record_rows(srf, &env, meter, mask);
                    }
                    SrfKind::Host => return self.host_set_rows(srf, &env, meter, mask),
                    SrfKind::JsonbArrayElements
                    | SrfKind::JsonbArrayElementsText
                    | SrfKind::JsonbObjectKeys
                    | SrfKind::JsonObjectKeys
                    | SrfKind::JsonbEach
                    | SrfKind::JsonbEachText
                    | SrfKind::JsonArrayElements
                    | SrfKind::JsonArrayElementsText
                    | SrfKind::JsonEach
                    | SrfKind::JsonEachText
                    | SrfKind::JsonRecord { .. }
                    | SrfKind::JsonbPathQuery => self.json_srf_rows(srf, &env, meter),
                    SrfKind::RegexpMatches | SrfKind::RegexpSplitToTable => {
                        self.regex_srf_rows(srf, &env, meter)
                    }
                    SrfKind::JsonTable => self.json_table_rows(srf, &env, meter),
                    SrfKind::JedTables => self.jed_tables_rows(srf, meter),
                    SrfKind::JedColumns => self.jed_columns_rows(srf, meter),
                    SrfKind::JedIndexes => self.jed_indexes_rows(srf, meter),
                    SrfKind::JedConstraints => self.jed_constraints_rows(srf, meter),
                    SrfKind::JedStatistics => self.jed_statistics_rows(srf, meter),
                    SrfKind::JedSequences => self.jed_sequences_rows(srf, meter),
                    SrfKind::JedTypes => self.jed_types_rows(srf, meter),
                    SrfKind::JedTypeFields => self.jed_type_fields_rows(srf, meter),
                    SrfKind::JedViews => self.jed_views_rows(srf, meter),
                    SrfKind::JedMatviews => self.jed_matviews_rows(srf, meter),
                    SrfKind::JedFunctions => self.jed_functions_rows(srf, meter),
                    SrfKind::JedOperators | SrfKind::JedAggregates | SrfKind::JedCasts => {
                        self.jed_definition_rows(srf, meter)
                    }
                }?;
                for row in &rows {
                    meter.admit_row_masked(row, mask)?;
                }
                Ok(rows)
            });
        }
        // A CTE reference delivers its rows from the per-statement context (cte.md §3/§5): a
        // MATERIALIZED CTE reads its buffer (charging cte_scan_row, guarded so a runaway scan aborts
        // 54P01); an INLINE CTE runs its body in place. (A CTE is never lateral.)
        if let Some(ci) = rel.cte {
            // Only the buffer copy needs its own frame. Keeping it on the inline
            // path would pay for that scratch space at every nested WITH (§7.1).
            if matches!(env.ctes.modes[ci], CteMode::Materialize) {
                return outline(|| {
                    let rows = env.ctes.buffers[ci].copy_rows(mask, meter)?;
                    self.observe_path("scan/row", rows.len() as i64, rows.len() as i64, -1);
                    Ok(rows)
                });
            }
            // Only a plain query can be inlined. Prefer the plan built for
            // this reference (planner.md §3.4), using the outer rows of the
            // WITH that declared the binding (cte.md §7).
            let body = match &rel.derived {
                Some(body) => body.as_ref(),
                None => match &env.ctes.bindings[ci].source {
                    CteSource::Query(plan) => plan,
                    CteSource::Dml(_) => {
                        unreachable!("a data-modifying CTE is always materialized")
                    }
                },
            };
            let r = self.exec_query_plan(body, env.ctes.outers[ci], params, env.ctes)?;
            meter.charge_nested(r.cost);
            rebase_rows_masked(meter, &r.rows, mask);
            return Ok(r.rows);
        }
        // A DERIVED TABLE runs its body in place (grammar.md §42), charging its intrinsic cost — no
        // cte_scan_row. Non-lateral it was planned against the enclosing scope and reads this
        // query's `outer` as its own; a LATERAL body (§44) reads the left-hand row from `outer`.
        if let Some(dp) = &rel.derived {
            // Only the first invocation owns the displayed subtree (explain.md §3).
            // Later invocations still charge their work to the wrapper and
            // contribute to its row and loop counts, without growing the profile.
            let repeated = rel.lateral
                && self
                    .explain_actual
                    .borrow()
                    .as_ref()
                    .is_some_and(|p| p.scan_totals(ri).loops > 0);
            let r = if repeated {
                outline(|| {
                    let profile = self.explain_actual.take();
                    let result = self.exec_query_plan(dp, outer, params, env.ctes);
                    self.explain_actual.replace(profile);
                    result
                })
            } else {
                if plan.rels.len() > 1
                    && let Some(profile) = self.explain_actual.borrow_mut().as_mut()
                    && let Some(parent) = profile.frames.last_mut()
                {
                    parent.pending_derived = Some(ri);
                }
                self.exec_query_plan(dp, outer, params, env.ctes)
            }?;
            meter.charge_nested(r.cost);
            rebase_rows_masked(meter, &r.rows, mask);
            return Ok(r.rows);
        }
        // The base-table scan runs in its own frame, off the derived-table recursion above
        // (spec/design/cost.md §7.1).
        outline(|| {
            // A base table: scan in primary-key order via a ScanSource (the page_read block + per-row
            // storage_row_read accrue inside next() — cost.md §3). A PK/index bound seeks/ranges instead
            // of a full walk; an empty bound reads nothing. An index-nested-loop bound (`rel_inl_bounds`)
            // takes precedence and resolves its `Sibling` source from the current left row (cost.md §3
            // "JOIN"); else the once-materialized `rel_bounds`.
            let inl = plan.phys.rel_inl_bounds[ri].is_some();
            let bound = plan.phys.rel_inl_bounds[ri]
                .as_ref()
                .or(plan.phys.rel_bounds[ri].as_ref());
            if let Some(ScanBound::Index(ib)) = bound
                && ib.endpoint.is_none()
            {
                let mut rows = Vec::new();
                *candidates = Some(self.gather_index_rows(
                    plan,
                    ri,
                    ib,
                    left,
                    &env,
                    meter,
                    buffer,
                    &mut |row, m| {
                        m.admit_row_masked(&row, mask)?;
                        rows.push(row);
                        Ok(())
                    },
                )?);
                return Ok(rows);
            }
            let snap = self.relation_snap(rel.db.as_deref(), &rel.table_name);
            let store = snap.store(&rel.table_name);
            // Only GIN and GiST resolve sibling expressions from the ON list here.
            let inl = inl && matches!(bound, Some(ScanBound::Gin(_) | ScanBound::Gist(_)));
            let (inl_filters, sibling_columns): (Vec<&RExpr>, Vec<(usize, usize)>) = if inl
                && plan.phys.join_steps.len() + 1 == plan.rels.len()
                && plan.phys.relation_order.len() == plan.rels.len()
            {
                let position = plan
                    .phys
                    .relation_order
                    .iter()
                    .position(|ordinal| *ordinal == ri)
                    .expect("an N-way INL relation is in physical order");
                let filters = plan.phys.join_steps[position - 1]
                    .on_indices
                    .iter()
                    .filter_map(|index| plan.joins[*index].on.as_ref())
                    .collect();
                let ranges = plan.phys.relation_order[..position]
                    .iter()
                    .map(|ordinal| {
                        let outer_rel = &plan.rels[*ordinal];
                        (outer_rel.offset, outer_rel.offset + outer_rel.col_count)
                    })
                    .collect();
                (filters, ranges)
            } else if inl && plan.phys.relation_order.len() == 2 {
                let outer_ordinal = super::optimize::physical_rel_ordinal(plan, 0);
                let outer_rel = &plan.rels[outer_ordinal];
                (
                    plan.joins[0].on.iter().collect(),
                    vec![(outer_rel.offset, outer_rel.offset + outer_rel.col_count)],
                )
            } else if inl {
                (
                    plan.joins[ri - 1].on.iter().collect(),
                    vec![(0, rel.offset)],
                )
            } else {
                (Vec::new(), Vec::new())
            };
            let mut point = false;
            let (mut rows, (node_count, slabs, fetches)) = match bound {
                Some(ScanBound::Pk(bp)) => match build_complete_pk_point(bp, params, outer, left) {
                    CompletePkPoint::Key(key) => {
                        // A point needs a single descent and only the touched columns.
                        // Keep the normal resolution, metering and admission below.
                        point = true;
                        let (row, pages, slabs) = store.get_with_units_touched(&key, mask)?;
                        (
                            row.into_iter().collect(),
                            (pages, slabs, store.descent_fetches()),
                        )
                    }
                    CompletePkPoint::Empty => (Vec::new(), (0, 0, 0)),
                    CompletePkPoint::NotPoint => {
                        if let Some(b) = build_key_bound(bp, params, outer, left) {
                            point = self.paths.is_some() && b.is_point();
                            let (entries, pages, slabs) = store.range_scan_with_units(&b, mask)?;
                            let rows = entries.into_iter().map(|(_, v)| v).collect();
                            (rows, (pages, slabs, store.point_fetches(&b)))
                        } else {
                            (Vec::new(), (0, 0, 0))
                        }
                    }
                },
                Some(ScanBound::Index(ib)) => snap.index_bound_rows(
                    &rel.table_name,
                    ib,
                    params,
                    outer,
                    &plan.rel_masks[ri],
                    left,
                )?,
                Some(ScanBound::Gin(gb)) => {
                    let query = if inl {
                        inl_filters
                            .iter()
                            .copied()
                            .chain(plan.filter.get())
                            .find_map(|f| {
                                gin_sibling_match(f, gb.col_global, &gb.opclass, &sibling_columns)
                                    .map(|(_, q)| q)
                            })
                    } else {
                        plan.filter.access().and_then(|f| gin_bound_query(f, gb))
                    };
                    let (pairs, units) = snap.gin_bound_rows(
                        &rel.table_name,
                        gb,
                        query,
                        left,
                        &env,
                        meter,
                        &plan.rel_masks[ri],
                        false,
                    )?;
                    // SELECT discards the storage keys (UPDATE/DELETE keep them — gin.md §6).
                    (pairs.into_iter().map(|(_, v)| v).collect(), units)
                }
                Some(ScanBound::Gist(gb)) => {
                    let queries = if inl {
                        // A sibling bound has one column or expression key (gist.md §6.1).
                        let comp = &gb.comps[0];
                        let operand = if let Some(g) = &comp.host {
                            let filter = match gb.host_on {
                                Some(i) => plan.joins[i].on.as_ref(),
                                None => plan.filter.get(),
                            };
                            filter.and_then(|f| {
                                gist_host_match(f, &comp.key, g, Some(&sibling_columns))
                            })
                        } else {
                            inl_filters
                                .iter()
                                .copied()
                                .chain(plan.filter.get())
                                .find_map(|f| match comp.strategy {
                                    crate::gist::GistStrategy::Equal => {
                                        gist_scalar_sibling_match(f, &comp.key, &sibling_columns)
                                            .map(|(_, q)| GistOperand::Native(q))
                                    }
                                    _ => gist_sibling_match(f, &comp.key, &sibling_columns)
                                        .map(|(_, q)| GistOperand::Native(q)),
                                })
                        };
                        vec![operand]
                    } else {
                        match plan.filter.access() {
                            Some(f) => gist_query_operands(f, gb),
                            None => Vec::new(),
                        }
                    };
                    let (pairs, units) = snap.gist_bound_rows(
                        &rel.table_name,
                        gb,
                        &queries,
                        left,
                        &env,
                        meter,
                        &plan.rel_masks[ri],
                        false,
                    )?;
                    // SELECT discards the storage keys (UPDATE/DELETE keep them — gist.md §5).
                    (pairs.into_iter().map(|(_, v)| v).collect(), units)
                }
                Some(ScanBound::PkSet(ks)) => {
                    // Merged PK point-set (cost.md §3 "OR / IN-list"): a union of point probes over the
                    // distinct sorted keys; the whole WHERE stays the residual filter downstream.
                    let (entries, units) =
                        self.pk_key_set_rows(store, ks, params, outer, &plan.rel_masks[ri], left)?;
                    // SELECT discards the storage keys (UPDATE/DELETE keep them).
                    (entries.into_iter().map(|(_, v)| v).collect(), units)
                }
                Some(ScanBound::IndexSet(ks)) => {
                    // Merged secondary-index point-set (cost.md §3 "OR / IN-list").
                    snap.index_key_set_rows(
                        &rel.table_name,
                        ks,
                        params,
                        outer,
                        &plan.rel_masks[ri],
                        left,
                    )?
                }
                None => {
                    // Read-only full-scan SELECT feed: reconstruct only the touched columns (Track A1).
                    let (entries, pages, slabs) = store.scan_with_units(&plan.rel_masks[ri])?;
                    let rows = entries.into_iter().map(|(_, v)| v).collect();
                    (rows, (pages, slabs, 0))
                }
            };
            // Materialize this relation's touched columns where the lazy load left unfetched references
            // (large-values.md §14) — exactly the static set the cost block charges — except the large
            // values an eager-lane buffer keeps by reference (§16).
            for row in &mut rows {
                store.resolve_columns_buffering(row, &plan.rel_masks[ri], buffer)?;
            }
            let endpoint = matches!(bound, Some(ScanBound::Index(ib)) if ib.endpoint.is_some());
            if endpoint {
                meter.charge(COSTS.index_cover * rows.len() as i64);
            } else {
                meter.charge(
                    COSTS.value_decompress * slabs as i64 + COSTS.index_fetch * fetches as i64,
                );
            }
            if let Some(log) = &self.paths {
                let path = match bound {
                    None => "scan/row",
                    Some(ScanBound::Pk(_)) if point => "scan/point",
                    Some(ScanBound::Pk(_) | ScanBound::PkSet(_)) => "scan/range",
                    Some(_) if endpoint => "scan/covering",
                    Some(_) => "scan/index",
                };
                log.record(path, rows.len() as i64, rows.len() as i64, -1);
            }
            *candidates = Some(rows.len());
            let mut src = ScanSource::new(rows, node_count as i64);
            // The relation's pushed WHERE conjuncts (planner.md §3.2) run on each admitted row, after its
            // storage_row_read and before it is admitted to the join: a failing row never enters it.
            let pushed = plan.pushed_local_filter(ri);
            let mut table_rows: Vec<Row> = Vec::new();
            while let Some(row) = src.next(meter)? {
                if let Some(f) = pushed
                    && !f.eval_filter(&row, &env, meter)?
                {
                    continue;
                }
                meter.admit_row_masked(&row, mask)?; // a materialized relation row (memory.md §5.1)
                table_rows.push(row);
            }
            Ok(table_rows)
        })
    }

    /// Execute a resolved SELECT against an outer-row environment (`outer` = the enclosing
    /// rows, innermost last; empty at top level) and the bound parameters. The execute half of
    /// the old `run_select`: materialize, nested-loop join, WHERE, then aggregate / DISTINCT /
    /// window + project. The per-row evaluator gets an `EvalEnv` carrying the engine + outer
    /// rows, so a correlated subquery in any clause re-executes against them (grammar.md §26).
    pub(crate) fn exec_select_plan(
        &self,
        plan: &SelectPlan,
        outer: &[&[Value]],
        params: &[Value],
        ctes: CteCtx,
    ) -> Result<SelectResult> {
        // Run the blocking part to an [`Emitter`], then drive the emission EAGERLY into a `Vec` (the
        // materialized `execute()` path the conformance corpus drives — byte-unchanged). The lazy
        // `query()` path drives the SAME `Emitter` row by row via `BufferedScan` (streaming.md §4);
        // both charge the identical units at the identical sites, so the totals agree (streaming.md §6).
        let stmt_rng = self.session.statement_rng();
        let mut meter = self.session.new_meter();
        let _sets = existence::ExecutionSets(plan);
        let emitter = self.exec_select_emit(plan, outer, params, ctes, &stmt_rng, &mut meter);
        // Draining the emitter runs in its own frame, off the query-nesting recursion above
        // (spec/design/cost.md §7.1).
        outline(|| {
            let out_rows = match emitter? {
                Emitter::Pipeline(mut pipe) => {
                    let env = EvalEnv {
                        exec: self,
                        params,
                        outer,
                        rng: &stmt_rng,
                        ctes,
                        host_batch: None,
                    };
                    let mut out = Vec::new();
                    while let Some(row) = pipe.next(plan, &env, &mut meter)? {
                        meter.admit_row(&row)?;
                        out.push(row);
                    }
                    if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
                        pipe.record(plan, profile);
                    }
                    out
                }
                Emitter::Spool {
                    mut rows,
                    remaining,
                    mode,
                    charged,
                } => {
                    let env = EvalEnv {
                        exec: self,
                        params,
                        outer,
                        rng: &stmt_rng,
                        ctes,
                        host_batch: None,
                    };
                    // A projecting spool with an eligible host call reads ahead into a window and
                    // replays it row by row (extensibility.md §4.2.1).
                    let mut ahead = match mode {
                        EmitMode::Project => {
                            ReadAhead::for_site(None, &plan.projections, self.host_registry())
                        }
                        EmitMode::MoveColumns | EmitMode::Identity => None,
                    };
                    let mut out = Vec::new();
                    for k in 0..remaining {
                        if let Some(ra) = &mut ahead {
                            let cap = || {
                                read_ahead_cap(
                                    &meter,
                                    COSTS.row_produced,
                                    Some((remaining - k) as i64),
                                )
                            };
                            let i = ra
                                .next_owned(cap, || rows.next())?
                                .expect("spool cardinality");
                            if !charged {
                                meter.checkpoint()?;
                                meter.charge(COSTS.row_produced);
                            }
                            let ra: &ReadAhead = ra;
                            if let Some(b) = &ra.project {
                                ra.set_row(b, i, &env, &meter);
                            }
                            let penv = EvalEnv {
                                host_batch: ra.project.as_ref(),
                                ..env
                            };
                            let o = plan
                                .projections
                                .iter()
                                .map(|p| p.eval(&ra.rows[i], &penv, &mut meter))
                                .collect::<Result<Row>>()?;
                            meter.admit_row(&o)?;
                            out.push(o);
                            continue;
                        }
                        let row = rows.next()?.expect("spool cardinality");
                        if !charged {
                            meter.checkpoint()?;
                            meter.charge(COSTS.row_produced);
                        }
                        let o = match mode {
                            EmitMode::Identity => row,
                            EmitMode::MoveColumns => {
                                meter.guard()?;
                                row
                            }
                            EmitMode::Project => plan
                                .projections
                                .iter()
                                .map(|p| p.eval(&row, &env, &mut meter))
                                .collect::<Result<Row>>()?,
                        };
                        // Spool residency is operator state; the collected result is a row buffer.
                        meter.admit_row(&o)?;
                        out.push(o);
                    }
                    rows.release(); // the emission completed (memory.md §6.6)
                    out
                }
                // Already projected + charged (the special input-streaming paths) — hand the rows out.
                Emitter::Final { rows } => rows,
                // The streaming sort's lazy output: pull every windowed row from the `SortedRows`
                // iterator, charging `row_produced` + the projection per row — exactly the eager window
                // loop `exec_streaming_sort` ran before its output went lazy (streaming.md §4/§7).
                Emitter::Sorted {
                    mut sorted,
                    remaining,
                } => {
                    let env = EvalEnv {
                        exec: self,
                        params,
                        outer,
                        rng: &stmt_rng,
                        ctes,
                        host_batch: None,
                    };
                    // An eligible host call in the projection reads the sorted output ahead into a
                    // window and replays it row by row (extensibility.md §4.2.1): the pull is unmetered
                    // and the sort's charge is returned only below, so no charge moves.
                    let mut ahead =
                        ReadAhead::for_site(None, &plan.projections, self.host_registry());
                    let mut out = Vec::with_capacity(remaining);
                    for k in 0..remaining {
                        let pulled;
                        let (row, at): (&Row, Option<(&ReadAhead, usize)>) = match &mut ahead {
                            Some(ra) => {
                                let cap = || {
                                    read_ahead_cap(
                                        &meter,
                                        COSTS.row_produced,
                                        Some((remaining - k) as i64),
                                    )
                                };
                                let i = ra
                                    .next_owned(cap, || sorted.next())?
                                    .expect("the sorter yields exactly the windowed rows");
                                let ra: &ReadAhead = ra;
                                (&ra.rows[i], Some((ra, i)))
                            }
                            None => {
                                pulled = sorted
                                    .next()?
                                    .expect("the sorter yields exactly the windowed rows");
                                (&pulled, None)
                            }
                        };
                        meter.checkpoint()?; // enforce the cost ceiling per produced row (CLAUDE.md §13)
                        meter.charge(COSTS.row_produced);
                        let penv = match at {
                            Some((ra, i)) => {
                                if let Some(b) = &ra.project {
                                    ra.set_row(b, i, &env, &meter);
                                }
                                EvalEnv {
                                    host_batch: ra.project.as_ref(),
                                    ..env
                                }
                            }
                            None => EvalEnv { ..env },
                        };
                        let mut o = Vec::with_capacity(plan.projections.len());
                        for p in &plan.projections {
                            o.push(p.eval(row, &penv, &mut meter)?);
                        }
                        meter.admit_row(&o)?; // the buffered result collector (memory.md §5.1)
                        out.push(o);
                    }
                    sorted.release(); // the emission completed (memory.md §6.4)
                    out
                }
                // A streamed set-returning host call (host_srf.rs): pull its rows through the WHERE and
                // past the OFFSET, charging `row_produced` + the projection per emitted row.
                Emitter::HostSet {
                    mut stream,
                    remaining,
                } => {
                    let env = EvalEnv {
                        exec: self,
                        params,
                        outer,
                        rng: &stmt_rng,
                        ctes,
                        host_batch: None,
                    };
                    let out = self.drain_host_set(&mut stream, remaining, plan, &env, &mut meter);
                    stream.close(self, plan);
                    out?
                }
                // The general blocking buffer: window it, charging `row_produced` per emitted row (and,
                // in `Project` mode, the projection list) — exactly the eager emission these branches ran
                // before the S4 split.
                Emitter::Buffer {
                    mut rows,
                    start,
                    end,
                    mode,
                } => match mode {
                    EmitMode::Identity => {
                        // Rows outside the LIMIT/OFFSET window are discarded; the windowed rows transfer
                        // into the result (memory.md §5.2/§5.3).
                        meter.release_rows(&rows[..start]);
                        meter.release_rows(&rows[end..]);
                        let mut out = Vec::with_capacity(end - start);
                        for row in rows.drain(start..end) {
                            meter.checkpoint()?; // enforce the cost ceiling per produced row (CLAUDE.md §13)
                            meter.charge(COSTS.row_produced);
                            out.push(row);
                        }
                        out
                    }
                    EmitMode::Project | EmitMode::MoveColumns => {
                        let base = EvalEnv {
                            exec: self,
                            params,
                            outer,
                            rng: &stmt_rng,
                            ctes,
                            host_batch: None,
                        };
                        // Host calls in the projection prefetch a chunk at a time and replay row by
                        // row (extensibility.md §4.2.1).
                        let batch = HostBatch::for_exprs(&plan.projections, self.host_registry());
                        // The projecting drive consumes its source buffer: pre-projection rows under the
                        // touched mask, or an aggregate's group rows (memory.md §5.3). Each source row is
                        // freed once projected (a host prefetch reads only rows at or after the current
                        // one); the buffer's charge is still returned only after the drive.
                        let mask = if plan.is_agg {
                            Vec::new()
                        } else {
                            plan.memory_mask(&meter)
                        };
                        let source_charge: i64 = if meter.query_memory_active() {
                            rows.iter()
                                .map(|r| crate::memsize::row_bytes_masked(r, &mask))
                                .sum()
                        } else {
                            0
                        };
                        let mut out = Vec::with_capacity(end - start);
                        for i in start..end {
                            meter.checkpoint()?; // enforce the cost ceiling per produced row (CLAUDE.md §13)
                            meter.charge(COSTS.row_produced);
                            if let Some(b) = &batch {
                                b.set_row(i, &rows, end, &base, &meter);
                            }
                            let env = EvalEnv {
                                host_batch: batch.as_ref(),
                                ..base
                            };
                            let mut o = Vec::with_capacity(plan.projections.len());
                            for p in &plan.projections {
                                o.push(p.eval(&rows[i], &env, &mut meter)?);
                            }
                            rows[i] = Vec::new();
                            meter.admit_row(&o)?; // the buffered result collector (memory.md §5.1)
                            out.push(o);
                        }
                        drop(rows);
                        meter.release_query(source_charge);
                        out
                    }
                },
                // Columnar projection (packed-leaf.md §11 Tracks A2–A4): gather each windowed output row from
                // the dense lanes — a bare-column projection with no full-width row — charging row_produced per
                // row, exactly the Project drive over a bare-column projection (whose eval is a zero-cost slot
                // read).
                Emitter::Columnar {
                    mut cols,
                    proj_cols,
                    start,
                    end,
                    mut charge,
                } => {
                    let mut out = Vec::with_capacity(end - start);
                    for j in start..end {
                        meter.checkpoint()?; // enforce the cost ceiling per produced row (CLAUDE.md §13)
                        meter.charge(COSTS.row_produced);
                        let o = take_columnar_row(&mut cols, &proj_cols, j);
                        meter.admit_row(&o)?; // the buffered result collector (memory.md §5.1)
                        out.push(o);
                    }
                    charge.release_all(); // the emission completed (memory.md §6.5)
                    out
                }
            };
            if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
                profile
                    .record_meter(select_actual_root_node(plan), meter.accrued)
                    .emitted(out_rows.len());
            }
            Ok(SelectResult {
                column_names: plan.column_names.clone(),
                column_types: plan.column_types.clone(),
                rows: out_rows,
                cost: meter.accrued,
            })
        })
    }

    /// Run the columnar projection lane for a [`vectorized_project_eligible`] plan (packed-leaf.md §11
    /// Tracks A2–A4): walk the single base relation's bound once, evaluate any `WHERE` per record as a
    /// span filter ([`LaneFilter`] — atoms on the stored bytes, generic predicates over a reusable masked
    /// scratch row), gather the projected columns of the SURVIVING records into dense per-column lanes
    /// (never a full-width [`Row`]; a non-survivor's variable-width values are never decoded), charge the
    /// identical scan cost block, and return an [`Emitter::Columnar`] that builds each output row from the
    /// lanes on emission. Returns `None` (declining to the caller's row path) for an in-memory store (its
    /// Decoded leaves share rows zero-copy, so a lane gather would only add allocation), or a projection
    /// column out of range / unmasked (a safety net, never expected — a projected column is touched,
    /// hence masked). Cost-neutral by construction: the same `page_read` (same node visits, plus each
    /// admitted record's chain pages) / `value_decompress` / `storage_row_read` (× row_count) /
    /// `operator_eval` (the filter over each scanned record) as the row path, then `row_produced` per
    /// emitted row charged by the emitter drive — exactly the `Project` drive over a bare-column
    /// projection.
    #[inline(never)]
    pub(crate) fn project_columnar(
        &self,
        plan: &SelectPlan,
        env: &EvalEnv,
        params: &[Value],
        outer: &[&[Value]],
        meter: &mut Meter,
    ) -> Result<Option<Emitter>> {
        let rel = &plan.rels[0];
        let store = self.store_scoped(rel.db.as_deref(), &rel.table_name);
        // File-backed only: an in-memory store's row path is already zero-copy.
        if !store.is_file_backed() {
            return Ok(None);
        }
        let mask = &plan.rel_masks[0];
        let col_types = store.col_types();
        // Each projected column must be a valid, masked table ordinal — else its gathered lane would be
        // empty. A projected column is always touched (hence masked), so this holds; the check also
        // declines a (never-expected) synthetic slot or non-column projection.
        let mut proj_cols = Vec::with_capacity(plan.projections.len());
        let mut gather = vec![false; mask.len()];
        for p in &plan.projections {
            let RExpr::Column(idx) = p else {
                return Ok(None);
            };
            let idx = *idx;
            if idx >= mask.len() || !mask[idx] {
                return Ok(None);
            }
            proj_cols.push(idx);
            gather[idx] = true;
        }
        let gather_cols: Vec<usize> = (0..mask.len()).filter(|&c| gather[c]).collect();
        // A variable-width projected column may already be resolved by the filter — reuse it then; any
        // other column reads straight from the leaf (a fixed-width decode is cheaper than the reuse).
        let reuse: Vec<bool> = gather_cols
            .iter()
            .map(|&c| {
                plan.filter.get().is_some()
                    && crate::format::fixed_value_width(&col_types[c]).is_none()
            })
            .collect();
        // A touched variable-width column adds each admitted record's large-value units (chain pages,
        // decompress slabs) to the scan block, read off its stored tag (Track A4).
        let spillable = crate::format::any_spillable_masked(col_types, mask);
        let cap = store.cap();

        // Determine the scan bound exactly as materialize_rel does: a PK-range bound, or the full scan. An
        // empty bound (a contradictory PK predicate) admits no rows — skip the scan entirely (0 pages/rows).
        let mut do_scan = true;
        let mut b = KeyBound::unbounded();
        if let Some(ScanBound::Pk(bp)) = &plan.phys.rel_bounds[0] {
            match build_key_bound(bp, params, outer, &[]) {
                Some(bb) => b = bb,
                None => do_scan = false,
            }
        }
        // A PK point bound is a point descent: one `index_fetch` with the block (cost.md §3).
        let fetch_cost = if do_scan {
            COSTS.index_fetch * store.point_fetches(&b) as i64
        } else {
            0
        };
        let span = plan
            .filter
            .get()
            .map(|f| LaneFilter::compile(f, col_types, mask, env));
        let mut scratch = ScratchRow::new(mask.len());
        let mut cols: Vec<Vec<Value>> = vec![Vec::new(); mask.len()];
        let mut units = crate::format::ScanUnits {
            pages: 0,
            decompress: 0,
        };
        let mut n_emit = 0usize;
        // Whether the scan stopped on a filter error (for the exact accounting below).
        let mut filter_failed = false;
        let (row_count, pages) = if do_scan {
            let mut visited = 0usize;
            let mut selection = plan
                .filter
                .get()
                .and_then(|e| pipeline::selection::Selection::bind(e, col_types, params));
            let mut retry_at = 0;
            let mut visit = |node: &crate::pmap::Node, i: usize, end: usize| -> Result<usize> {
                if visited & 255 == 0 {
                    meter.checkpoint()?;
                    let pending = COSTS.storage_row_read * visited as i64
                        + COSTS.page_read * units.pages as i64
                        + COSTS.value_decompress * units.decompress as i64;
                    if meter.pending_trips(pending) {
                        meter.charge(pending);
                        meter.guard()?;
                    }
                }
                let stop = end.min(i + 256 - (visited & 255));
                if visited >= retry_at
                    && let Some(filter) = &mut selection
                    && let Some((kept, cost)) =
                        filter.select(node, i..stop, meter, self.paths.as_deref())
                {
                    meter.charge(cost);
                    visited += stop - i;
                    if spillable {
                        for at in i..stop {
                            let u = node.record_scan_units(at, store.shape(), cap, mask);
                            units.pages += u.pages;
                            units.decompress += u.decompress;
                        }
                    }
                    for &pos in &filter.rows[..kept] {
                        for &c in &gather_cols {
                            cols[c].push(node.col_at_resolved(i + pos as usize, c)?);
                        }
                    }
                    n_emit += kept;
                    return Ok(stop - i);
                }
                // A deferred value late in the window must not force a
                // rescan of the remaining prefix on every row.
                retry_at = visited + stop - i;
                visited += 1;
                if spillable {
                    let u = node.record_scan_units(i, store.shape(), cap, mask);
                    units.pages += u.pages;
                    units.decompress += u.decompress;
                }
                if let Some(filter) = &span {
                    match filter.keep(node, i, &mut scratch, env, meter) {
                        Ok(true) => {}
                        Ok(false) => return Ok(1),
                        Err(e) => {
                            filter_failed = true;
                            return Err(e);
                        }
                    }
                }
                for (g, &c) in gather_cols.iter().enumerate() {
                    cols[c].push(if reuse[g] {
                        scratch.read(node, i, c)?
                    } else {
                        // A fixed-width slot never defers; a variable value resolves here.
                        node.col_at_resolved(i, c)?
                    });
                }
                n_emit += 1;
                Ok(1)
            };
            let (rows, pages, result) = store.fold_ranges(&b, &mut visit);
            if let Err(e) = result {
                if e.state() == SqlState::QueryCanceled {
                    // Preserve consumed work even though successful scans charge in bulk.
                    meter.charge(
                        COSTS.page_read * (pages + units.pages) as i64
                            + fetch_cost
                            + COSTS.value_decompress * units.decompress as i64
                            + COSTS.storage_row_read * visited as i64,
                    );
                } else if filter_failed && meter.can_batch_costs() {
                    // A filter error leaves what the row path would have accrued at the same error
                    // (cost.md §6.2): it scans the whole bound before it filters.
                    let (all_pages, slabs) = store.overlap_scan_units(&b, mask)?;
                    let (all_rows, _, counted) = store.fold_scan_masked(&b, &mut |_, _| Ok(()));
                    counted?;
                    meter.charge(
                        COSTS.value_decompress * slabs as i64
                            + COSTS.page_read * all_pages as i64
                            + fetch_cost
                            + COSTS.storage_row_read * all_rows as i64,
                    );
                }
                return Err(e);
            }
            (rows, pages)
        } else {
            (0, 0)
        };
        if let Some(log) = &self.paths {
            log.record(
                if b.is_point() {
                    "scan/point"
                } else {
                    "scan/column"
                },
                row_count as i64,
                0,
                -1,
            );
            log.record("project/column", row_count as i64, 0, -1);
        }
        // Charge the scan cost block identically to materialize_rel + ScanSource: page_read × (nodes +
        // chain pages), value_decompress × slabs, storage_row_read × row_count. On the unmetered lane (the
        // caller gates) this bulk charge reproduces the per-row accrual. The filter's operator_eval
        // was charged per scanned record inside the walk.
        let scan = COSTS.page_read * (pages + units.pages) as i64
            + fetch_cost
            + COSTS.value_decompress * units.decompress as i64
            + COSTS.storage_row_read * row_count as i64;
        meter.charge(scan);
        if let Some(p) = self.explain_actual.borrow_mut().as_mut() {
            let root = select_actual_root_node(plan);
            let leaf = select_actual_rel_node(&plan.rels[0]);
            if root != leaf {
                p.record(leaf, scan).scan(row_count);
            }
            if plan.filter.get().is_some() && root != "Filter" {
                p.record_meter("Filter".into(), meter.accrued)
                    .rows(row_count, n_emit);
            }
        }
        // The gathered lanes are operator state, reserved once the bulk gather completes (memory.md
        // §6.5) and returned when the emission completes.
        let mut charge = meter.state_charge();
        if charge.active() {
            let bytes = cols
                .iter()
                .map(|lane| crate::memsize::key_bytes(lane))
                .sum();
            charge.reserve(&mut *meter, bytes)?;
        }
        Ok(Some(Emitter::Columnar {
            cols,
            proj_cols,
            start: 0,
            end: n_emit,
            charge,
        }))
    }

    /// Whether `plan` is a shape [`exec_vectorized_agg`](Engine::exec_vectorized_agg) specializes: a
    /// single-base-table `SUM`/`COUNT`/`MIN`/`MAX`/`AVG` with no `DISTINCT` / window (a
    /// `HAVING` and an `ORDER BY` are allowed), over a full or primary-key-bounded scan, that is EITHER
    /// whole-table or grouped by eligible columns and expressions
    /// (memory.md §5.4). The eligibility check charges nothing.
    pub(crate) fn vectorized_agg_eligible(&self, plan: &SelectPlan) -> bool {
        if !plan.is_agg {
            return false;
        }
        // One base table, no join.
        if plan.rels.len() != 1 || !plan.joins.is_empty() {
            return false;
        }
        let rel = &plan.rels[0];
        if rel.srf.is_some() || rel.cte.is_some() || rel.derived.is_some() || rel.lateral {
            return false;
        }
        // Full scan or a primary-key bound only — an index / GIN / GiST bound changes the scan
        // mechanics and residual filter, so it keeps the scalar path.
        if matches!(
            plan.phys.rel_bounds[0],
            Some(ScanBound::Index(_))
                | Some(ScanBound::Gin(_))
                | Some(ScanBound::Gist(_))
                | Some(ScanBound::PkSet(_))
                | Some(ScanBound::IndexSet(_))
        ) {
            return false;
        }
        // One grouping set, in synthetic row order, with no GROUPING() calls.
        if plan.group_sets.len() != 1 || !plan.grouping_specs.is_empty() {
            return false;
        }
        let gset = &plan.group_sets[0];
        if plan.group_keys != gset.key_cols || gset.slot_src.len() != gset.key_cols.len() {
            return false;
        }
        if !gset.key_cols.is_empty() {
            let store = self.store_scoped(rel.db.as_deref(), &rel.table_name);
            for (i, &col) in gset.key_cols.iter().enumerate() {
                if gset.slot_src[i] != Some(i) {
                    return false;
                }
                let ord = col.wrapping_sub(rel.offset);
                if ord >= store.col_types().len() {
                    let j = ord - store.col_types().len();
                    if j >= plan.group_exprs.len()
                        || !(group_lane_result(&plan.group_expr_types[j])
                            || matches!(&plan.group_expr_types[j], ResolvedType::Host(h) if direct_host_group_key(h)))
                        || !discard_safe(&plan.group_exprs[j])
                    {
                        return false;
                    }
                } else {
                    match store.col_types().get(ord) {
                        Some(ColType::Scalar(s))
                            if s.class_integer()
                                || s.is_float()
                                || s.is_text()
                                || s.is_bool()
                                || s.is_decimal() => {}
                        Some(ColType::FixedDecimal { .. }) => {}
                        Some(ColType::Host(e)) if e.is_int() || direct_host_group_key(&e.entry) => {
                        }
                        _ => return false,
                    }
                }
            }
        }
        // No blocking / re-shaping operator beyond the fold. LIMIT/OFFSET is honored via the window
        // bounds below, so it need not bail. A `HAVING` runs over the finalized groups, as the row
        // path's stage does, and an `ORDER BY` sorts them (memory.md §5.4).
        if plan.distinct || plan.distinct_on > 0 || plan.has_window {
            return false;
        }
        if plan.agg_specs.is_empty() {
            return false;
        }
        // Only direct leaf scans have independent aggregate selections.
        // In-memory fallback keeps the ordinary row evaluator.
        plan.agg_specs.iter().all(direct_fold_spec)
            && (plan.agg_specs.iter().all(|s| s.filter.is_none())
                || self
                    .store_scoped(rel.db.as_deref(), &rel.table_name)
                    .is_file_backed())
    }

    /// Run a [`vectorized_agg_eligible`](Engine::vectorized_agg_eligible) plan. The aggregate
    /// scan accounts for its input independently of the final LIMIT/OFFSET window. Under a cost
    /// ceiling the caller runs the scan as a metered attempt (cost.md §6.1).
    #[inline(never)]
    pub(crate) fn exec_vectorized_agg(
        &self,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Emitter> {
        // Keep direct expression folds inside the same discard-safe
        // attempt as the other columnar lanes (memory.md §5.4). In
        // particular, an operand error may need ordinary input admission
        // and error ordering. Cost exhaustion never retries the scan.
        if lane_evaluates_expressions(plan)
            && let Some(em) = outline(|| pipeline::common(plan, env, meter))?
        {
            return Ok(em);
        }
        let gset = &plan.group_sets[0];

        let srows = match self.agg_columnar(plan, gset, env, meter)? {
            Some(result) => return self.emit_lane_groups(plan, result, env, meter),
            // The lane declined a grouped fold on a spill-capable host: the bounded-spill lane, never
            // the unbounded row path below.
            None if !gset.key_cols.is_empty() && self.blocking_spill_eligible(plan) => {
                return self.exec_blocking_spill(plan, env, meter);
            }
            None => {
                // Row path: scan the single base relation through the same path the eager executor
                // uses, so the page_read / value_decompress / storage_row_read block is charged
                // identically (materialize_rel), then apply the residual WHERE per scanned row through
                // the ordinary evaluator (its operator_eval charges + 3VL survivor test byte-identical
                // to the scalar WHERE loop).
                let rows = self.materialize_rel(
                    plan,
                    0,
                    env.params,
                    env.outer,
                    &[],
                    env.rng,
                    env.ctes,
                    meter,
                )?;
                // The same row-buffer accounting as the scalar aggregate branch (memory.md §5).
                let mask = &plan.rel_masks[0];
                if let Some(p) = self.explain_actual.borrow_mut().as_mut() {
                    p.record_scan(
                        select_actual_rel_node(&plan.rels[0]),
                        meter.accrued,
                        0,
                        plan,
                    );
                }
                let survivors: Vec<Row> = match plan.filter.get() {
                    None => rows,
                    Some(f) => {
                        let mut out: Vec<Row> = Vec::new();
                        for r in rows {
                            if f.eval_filter(&r, env, meter)? {
                                out.push(r);
                            } else {
                                meter.release_row_masked(&r, mask);
                            }
                        }
                        out
                    }
                };
                if plan.filter.get().is_some() {
                    self.record_actual_parent(plan, "Filter", meter.accrued, survivors.len());
                }
                let grouped = !gset.key_cols.is_empty();
                self.observe_path(
                    if grouped {
                        "fallback/group"
                    } else {
                        "fallback/aggregate"
                    },
                    -1,
                    -1,
                    -1,
                );
                self.observe_row_fold(grouped, survivors.len());
                let src = LaneSrc::Rows(&survivors);
                let srows = if gset.key_cols.is_empty() {
                    vec![fold_agg_whole(
                        &plan.agg_specs,
                        &src,
                        survivors.len(),
                        &self.session.time_zone,
                        env,
                        meter,
                    )?]
                } else {
                    let output = group_by_lane_key(
                        plan,
                        &src,
                        survivors.len(),
                        &self.session.time_zone,
                        env,
                        meter,
                    )?;
                    output.admit_overlap(meter)?;
                    meter.release_rows_masked(&survivors, mask);
                    return output.emit(None, plan, env, meter);
                };
                for r in &srows {
                    meter.admit_row(r)?;
                }
                meter.release_rows_masked(&survivors, mask);
                srows
            }
        };

        self.order_aggregate_rows(plan, srows, env, meter)
    }

    pub(crate) fn emit_lane_groups(
        &self,
        plan: &SelectPlan,
        result: LaneGroups,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Emitter> {
        match result {
            LaneGroups::Columns(output, work) => output.emit(work, plan, env, meter),
            LaneGroups::Rows(srows) => {
                // The fold's group table is operator state (memory.md §6.2); the group rows are a row buffer.
                for r in &srows {
                    meter.admit_row(r)?;
                }
                self.order_aggregate_rows(plan, srows, env, meter)
            }
            // A handed-over table or declined resident window uses the ordinary
            // bounded HAVING, ORDER BY and LIMIT/OFFSET stages.
            LaneGroups::Spool(mut rows) => {
                if plan.having.is_some() {
                    let kept = self.blocking_having(plan, rows, env, meter);
                    rows = meter.cost_first(kept)?;
                }
                self.record_actual_parent(plan, "Aggregate", meter.accrued, rows.len());
                if !plan.order.is_empty() {
                    let sorted = self.blocking_order(plan, rows, env, meter);
                    rows = meter.cost_first(sorted)?;
                    self.record_actual_parent(plan, "Sort", meter.accrued, rows.len());
                }
                let len = rows.len();
                let start = plan.offset.unwrap_or(0).min(len as i64) as usize;
                let remaining = plan
                    .limit
                    .map_or(len - start, |n| n.min((len - start) as i64) as usize);
                let mut rows = rows.into_reader()?;
                for _ in 0..start {
                    rows.next()?;
                }
                Ok(Emitter::Spool {
                    rows,
                    remaining,
                    mode: EmitMode::Project,
                    charged: false,
                })
            }
        }
    }

    pub(crate) fn order_aggregate_rows(
        &self,
        plan: &SelectPlan,
        srows: Vec<Row>,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Emitter> {
        // An ORDER BY over the groups of the unbounded form: the eager aggregate branch's own stage —
        // each order-expression value appended to its group row and admitted, then the in-place sort
        // (memory.md §5.4).
        // A HAVING first, as the row path's stage runs (memory.md §5.4): over each admitted group row
        // in creation order, once every group is finalized, releasing each dropped row.
        let mut srows = srows;
        if let Some(h) = &plan.having {
            let mut kept: Vec<Vec<Value>> = Vec::with_capacity(srows.len());
            for srow in srows {
                meter.poll()?;
                if h.eval_filter(&srow, env, meter)? {
                    kept.push(srow);
                } else {
                    meter.release_row(&srow);
                }
            }
            srows = kept;
        }
        self.record_actual_parent(plan, "Aggregate", meter.accrued, srows.len());
        if !plan.order.is_empty() {
            crate::executor::charge_order_input(meter, plan, srows.len());
            materialize_order_exprs(&mut srows, &plan.order_exprs, env, meter)?;
            let acct = meter.query.clone();
            let r = sort_rows(&mut srows, &plan.order, &acct, meter);
            meter.cost_first(r)?;
            self.record_actual_parent(plan, "Sort", meter.accrued, srows.len());
        }
        // LIMIT/OFFSET window over the synthetic rows, mirroring the scalar branch's window_bounds
        // (clamped in the i64 domain before indexing). Emit as Buffer{Project} — the drive charges
        // row_produced + the projection over each windowed synthetic row exactly as for a scalar
        // aggregate result.
        let n = srows.len();
        let start = plan.offset.unwrap_or(0).min(n as i64) as usize;
        let end = match plan.limit {
            Some(lim) if lim < (n - start) as i64 => start + lim as usize,
            _ => n,
        };
        Ok(Emitter::Buffer {
            rows: srows,
            start,
            end,
            mode: EmitMode::Project,
        })
    }

    /// Try the typed chain's resident group states over packed or decoded leaves. On decline,
    /// decoded leaves return to the caller's row path. File-backed scans use the ordinary columnar
    /// fold (packed-leaf.md §11 Tracks A2–A4), applying WHERE before accumulating each survivor.
    /// Resident groups leave as columns in first-appearance order.
    ///
    /// On a spill-capable host a grouped fold is bounded by `work_mem` (Track A5): past it the group
    /// table is handed over to the spill structures, the rest of the scan folds into those, and the
    /// result comes back as a spool ([`LaneGroups::Spool`]).
    pub(crate) fn agg_columnar(
        &self,
        plan: &SelectPlan,
        gset: &GroupSetPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Option<LaneGroups>> {
        let rel = &plan.rels[0];
        let store = self.store_scoped(rel.db.as_deref(), &rel.table_name);
        let mask = &plan.rel_masks[0];
        let col_types = store.col_types();
        // A touched variable-width column adds each admitted record's large-value units (chain pages,
        // decompress slabs) to the scan block, read off its stored tag (Track A4).
        let spillable = crate::format::any_spillable_masked(col_types, mask);
        let cap = store.cap();
        // Every column the fold reads (each aggregate operand + the group key) must be a valid, masked
        // table ordinal — else its gathered lane would be empty. This also declines a (never-expected)
        // non-zero relation offset.
        let need = |idx: usize| idx < mask.len() && mask[idx];
        for spec in &plan.agg_specs {
            if let Some(RExpr::Column(idx)) = &spec.operand
                && !need(*idx)
            {
                return Ok(None);
            }
        }
        // Resolve the union of inputs once per survivor. Synthetic key slots
        // start immediately after the stored columns.
        let mut key_reads = Vec::new();
        if !plan.group_exprs.is_empty() {
            let mut reads = vec![false; mask.len()];
            for e in &plan.group_exprs {
                collect_touched(e, 0, &mut reads);
            }
            key_reads.extend((0..reads.len()).filter(|&c| reads[c]));
        }
        if !key_reads.iter().all(|&c| need(c))
            || gset
                .key_cols
                .iter()
                .any(|&c| c < col_types.len() && !need(c))
        {
            return Ok(None);
        }
        // Determine the scan bound exactly as materialize_rel does: a PK-range bound, or the full scan.
        // An empty bound (a contradictory PK predicate) admits no rows — skip the scan entirely.
        let mut do_scan = true;
        let mut b = KeyBound::unbounded();
        if let Some(ScanBound::Pk(bp)) = &plan.phys.rel_bounds[0] {
            match build_key_bound(bp, env.params, env.outer, &[]) {
                Some(bb) => b = bb,
                None => do_scan = false,
            }
        }
        // A PK point bound is a point descent: one `index_fetch` with the block (cost.md §3).
        let fetch_cost = if do_scan {
            COSTS.index_fetch * store.point_fetches(&b) as i64
        } else {
            0
        };

        let grouped = !gset.key_cols.is_empty();
        let filtered = plan.agg_specs.iter().any(|s| s.filter.is_some());
        if do_scan
            && !filtered
            && let Some(groups) = pipeline::direct(plan, store, &b, env, meter)?
        {
            return Ok(Some(groups));
        }
        if !store.is_file_backed() {
            return Ok(None);
        }
        let host = HostBatch::for_fold(plan, env);
        let arithmetic = host
            .as_ref()
            .map(|batch| host_batch::ArithmeticFold::bind(batch, &plan.agg_specs, col_types, env));
        let fold_env = EvalEnv {
            host_batch: host.as_ref(),
            ..*env
        };
        let single_key = match (&host, gset.key_cols.as_slice()) {
            (Some(batch), [c]) if *c >= col_types.len() => {
                Some((batch, &plan.group_exprs[*c - col_types.len()]))
            }
            _ => None,
        };
        let mut keys = Row::with_capacity(gset.key_cols.len());

        // Fold each scanned row's touched columns straight into its accumulator during ONE tree walk —
        // no per-column lane is materialized, so an aggregate needs only per-group state
        // (float.md §7, packed-leaf.md §11).
        let mut whole: Vec<Acc> = if grouped {
            Vec::new()
        } else {
            plan.agg_specs
                .iter()
                .map(|s| Acc::from_spec(s, &self.session.time_zone))
                .collect()
        };
        let mut table = grouped.then(|| GroupTable::new(self, plan, meter));
        // The WHERE compiles once into span atoms over the stored bytes plus generic predicates over a
        // reusable masked scratch row (Track A4) — byte-identical survivors + operator_eval to the row
        // path's eval_filter over a masked row.
        let span = plan
            .filter
            .get()
            .map(|f| LaneFilter::compile(f, col_types, mask, env));
        let mut program = if !filtered
            && host.is_none()
            && !spillable
            && plan.group_exprs.is_empty()
            && gset.key_cols.len() <= 1
        {
            typed::Program::bind(&plan.agg_specs, col_types, env.params, grouped, None)
        } else {
            None
        };
        let mixed_operands = plan.agg_specs.iter().any(|s| {
            matches!(
                s.operand,
                Some(
                    RExpr::Arith { .. }
                        | RExpr::Neg { .. }
                        | RExpr::Cast { .. }
                        | RExpr::Coalesce { .. }
                )
            )
        });
        let mut fold_filter = if filtered || host.is_some() || program.is_some() || mixed_operands {
            span.as_ref()
                .and_then(|f| span_filter::FoldFilter::bind(f, col_types, env.params))
        } else {
            None
        };
        let charges = host
            .as_ref()
            .filter(|_| !filtered)
            .and_then(|batch| {
                host_batch::FoldWindow::bind(
                    batch,
                    arithmetic.as_deref()?,
                    plan,
                    &gset.key_cols,
                    col_types,
                    env,
                )
            })
            .or_else(|| {
                program
                    .as_ref()
                    .map(|p| host_batch::FoldWindow::fixed(p.bound))
            });
        let integer_bound = charges.is_some();
        let mut window = charges.unwrap_or_default();
        let filter_units = fold_filter
            .as_ref()
            .map_or(0, span_filter::FoldFilter::cost);
        let mut selected = [false; 256];
        let mut selection_base = None;
        let mut scratch = ScratchRow::new(mask.len());
        // How each aggregate reads its operand, decided once: COUNT(col) reads only nullness (Track A4);
        // a variable-width operand reuses the value the filter resolved, if any; any other operand
        // reads straight from the leaf (a fixed-width slot never defers).
        let mut lengths = Vec::<span_filter::ArrayLength>::new();
        let mut characters = Vec::<span_filter::CharacterLength>::new();
        let mut operands: Vec<OperandRead> = plan
            .agg_specs
            .iter()
            .enumerate()
            .map(|(si, spec)| match operand_col(spec) {
                None if let Some(length) = spec
                    .operand
                    .as_ref()
                    .and_then(|e| span_filter::StringLength::bind(e, col_types, mask)) =>
                {
                    OperandRead::Length(length)
                }
                None if let Some(count) = spec
                    .operand
                    .as_ref()
                    .and_then(|e| span_filter::CharacterLength::bind(e, col_types, mask)) =>
                {
                    let slot = characters
                        .iter()
                        .position(|s| s.col == count.col)
                        .unwrap_or_else(|| {
                            characters.push(count);
                            characters.len() - 1
                        });
                    OperandRead::Characters(slot)
                }
                None if let Some(c) = cardinality_col(spec).filter(|&c| need(c)) => {
                    let slot = lengths.iter().position(|a| a.col == c).unwrap_or_else(|| {
                        lengths.push(span_filter::ArrayLength::new(c, &col_types[c]));
                        lengths.len() - 1
                    });
                    OperandRead::Cardinality(slot)
                }
                None if spec.operand.is_some() => OperandRead::Expr(si),
                None => OperandRead::None,
                Some(c) if matches!(spec.plan, AggPlan::Count) => OperandRead::Nullness(c),
                Some(c) if crate::format::fixed_value_width(&col_types[c]).is_some() => {
                    OperandRead::Fixed(c)
                }
                Some(c) if span.is_some() => OperandRead::Reuse(c),
                Some(c) => OperandRead::Variable(c),
            })
            .collect();
        // An expression operand is evaluated over the scratch row: the columns it reads, resolved
        // once per record (shared with a filter that read them).
        let mut operand_cols: Vec<Vec<usize>> = plan
            .agg_specs
            .iter()
            .zip(&operands)
            .map(|(spec, read)| match (&spec.operand, read) {
                (Some(e), OperandRead::Expr(_) | OperandRead::Cardinality(_)) => {
                    let mut reads = vec![false; mask.len()];
                    collect_touched(e, 0, &mut reads);
                    (0..mask.len()).filter(|&c| reads[c] && mask[c]).collect()
                }
                _ => Vec::new(),
            })
            .collect();
        let filter_cols: Vec<_> = if filtered {
            plan.agg_specs
                .iter()
                .map(|s| {
                    s.filter
                        .as_ref()
                        .map(|f| span_filter::filter_reads(f, col_types, mask))
                        .unwrap_or_default()
                })
                .collect()
        } else {
            Vec::new()
        };
        let expr_ops = lane_evaluates_expressions(plan);
        // A direct operand can precede another consumer of the same
        // variable column. Resolve into this record's scratch on demand,
        // including when no predicate or computed expression runs first.
        let mut uses = vec![0usize; mask.len()];
        for &c in operand_cols
            .iter()
            .flatten()
            .chain(&key_reads)
            .chain(&gset.key_cols)
        {
            if c < mask.len() {
                uses[c] += 1;
            }
        }
        for read in &operands {
            if let OperandRead::Variable(c) | OperandRead::Reuse(c) = *read {
                uses[c] += 1;
            }
        }
        // Direct length operands can share a count. If another expression
        // or a key needs the full value, share that decoded body instead.
        for (si, read) in operands.iter_mut().enumerate() {
            let c = match *read {
                OperandRead::Length(length) => length.col,
                OperandRead::Characters(slot) => characters[slot].col,
                _ => continue,
            };
            if uses[c] != 0 && plan.body_mask()[c] {
                *read = OperandRead::Expr(si);
                operand_cols[si].push(c);
                uses[c] += 1;
            }
        }
        // Character counts and array cardinality use the generation
        // counter to share a result within each row.
        let scratch_record = filtered
            || !plan.group_exprs.is_empty()
            || !characters.is_empty()
            || operands
                .iter()
                .any(|r| matches!(r, OperandRead::Expr(_) | OperandRead::Cardinality(_)))
            || uses.iter().any(|&n| n > 1);
        for read in &mut operands {
            if let OperandRead::Variable(c) = *read
                && uses[c] > 1
            {
                *read = OperandRead::Reuse(c);
            }
        }
        let mut units = crate::format::ScanUnits {
            pages: 0,
            decompress: 0,
        };
        let mut packed_rows = 0usize;
        let mut typed_rows = 0usize;
        let mut nsurv = 0usize;
        // FILTER failures remove a single transition, never a group or scan row.
        let mut skipped = 0i64;
        let transitions = |rows: usize, skips: i64| {
            COSTS.aggregate_accumulate * (rows as i64 * plan.agg_specs.len() as i64 - skips)
        };
        // What the folds themselves have charged (decimal work, long comparisons), and whether the
        // scan stopped on a filter error — for the exact accounting of a failed statement below.
        let mut fold_live = 0i64;
        let mut filter_failed = false;
        // The group table (memory.md §6.2): the whole-table group's entry up front, a grouped entry as
        // each group is created; returned after the last group is finalized.
        let mut charge = meter.state_charge();
        if !grouped && charge.active() {
            charge.reserve(meter, crate::memsize::entry_bytes(&[]))?;
        }

        let (row_count, pages) = if do_scan {
            let mut visited = 0usize;
            let lengths_only = if !filtered && !grouped && spillable {
                span.as_ref().and_then(|filter| {
                    span_filter::LengthCount::bind(filter, mask, &plan.agg_specs)
                })
            } else {
                None
            };
            let mut batch = if !filtered && !grouped && lengths_only.is_none() {
                whole::WholeFold::bind(plan, col_types, env.params)
            } else {
                None
            };
            let direct = !filtered && !spillable && window.can_reduce(&whole);
            let mut floats = if !filtered && !spillable && !direct {
                host.as_ref().and_then(|batch| {
                    typed::FloatWindow::bind(plan, col_types, &gset.key_cols, batch, self)
                })
            } else {
                None
            };
            let mut integers = if integer_bound && !spillable && !direct && floats.is_none() {
                typed::IntegerWindow::bind(
                    plan,
                    &gset.key_cols,
                    col_types,
                    arithmetic.as_deref(),
                    self.session.work_mem,
                )
            } else {
                None
            };
            // With several grouped transitions, read each typed lane
            // once and evaluate its arithmetic on compact positions.
            // The ordinary ordered window remains available on a fault.
            let mut grouped_calls = if grouped && integers.is_some() {
                host.as_ref().and_then(|batch| {
                    typed::Program::bind(
                        &plan.agg_specs,
                        col_types,
                        env.params,
                        true,
                        Some((batch, self)),
                    )
                })
            } else {
                None
            };
            // The single-kind kernels need one survivor list shared by
            // the entire fold. Mixed or independently filtered numeric
            // operands instead bind a selection and reader per consumer.
            let mut mixed = if !spillable
                && (filtered
                    || ((host.is_some() || mixed_operands)
                        && !direct
                        && floats.is_none()
                        && integers.is_none()))
            {
                typed::MixedWindow::bind(plan, col_types, host.as_ref(), env, false)
            } else {
                None
            };
            let mut retry_at = 0;
            let mut visit = |node: &crate::pmap::Node, i: usize, end: usize| -> Result<usize> {
                if window.pending.is_some()
                    && (visited >= retry_at || table.as_ref().is_some_and(|g| g.spilled.is_some()))
                {
                    window.finish(meter);
                }
                if visited & 255 == 0 {
                    meter.checkpoint()?;
                    let pending = COSTS.storage_row_read * visited as i64
                        + COSTS.page_read * units.pages as i64
                        + COSTS.value_decompress * units.decompress as i64
                        + transitions(nsurv, skipped);
                    if meter.pending_trips(pending) {
                        meter.charge(pending);
                        meter.guard()?;
                    }
                }
                let stop = end.min(i + 256 - (visited & 255));
                if visited >= retry_at
                    && let Some(count) = &lengths_only
                    && let Some(packed) = &node.packed
                    && let Some(kept) = count
                        .reduce(packed, i..stop, &mut units, meter)
                        .inspect_err(|_| filter_failed = true)?
                {
                    // A passing length comparison implies a present value.
                    for acc in &mut whole {
                        match acc {
                            Acc::CountStar(n) | Acc::Count(n) => *n += kept as i64,
                            _ => unreachable!("bound length count"),
                        }
                    }
                    packed_rows += stop - i;
                    visited += stop - i;
                    nsurv += kept;
                    return Ok(stop - i);
                }
                if visited >= retry_at
                    && let Some(fold) = &mut batch
                    && let Some(kept) =
                        fold.reduce(node, i..stop, &mut whole, meter, self.paths.as_deref())
                {
                    packed_rows += stop - i;
                    fold_live += fold.fold_cost;
                    visited += stop - i;
                    nsurv += kept;
                    return Ok(stop - i);
                }
                if visited >= retry_at
                    && let Some(filter) = &mut fold_filter
                {
                    selection_base = filter
                        .select(
                            node,
                            i..stop,
                            &mut selected[..stop - i],
                            self.paths.as_deref(),
                        )
                        .map(|()| i);
                }
                let keep = selection_base.map(|first| &selected[i - first..stop - first]);
                if visited >= retry_at
                    && (direct || integers.is_some() || floats.is_some() || mixed.is_some())
                    && node.packed.is_some()
                    && table.as_ref().is_none_or(|t| t.spilled.is_none())
                    && (span.is_none() || keep.is_some())
                    && mixed
                        .as_ref()
                        .map(|m| &m.charges)
                        .or_else(|| floats.as_ref().map(|f| &f.charges))
                        .unwrap_or(&window)
                        .admits(stop - i, filter_units, meter)
                {
                    let n = stop - i;
                    let kept = keep.map_or(n, |bits| bits.iter().filter(|&&b| b).count());
                    let work = if kept == 0 {
                        Some(0)
                    } else {
                        let ready = if let Some(fold) = &mut mixed {
                            let covered = host.as_ref().is_none_or(|batch| {
                                batch.set_leaf_row(visited, node, i..stop, keep, env, meter, false);
                                batch.covers_window(visited, n)
                            });
                            covered
                                && fold.prepare(
                                    node,
                                    i..stop,
                                    visited,
                                    keep,
                                    host.as_ref(),
                                    env,
                                    meter,
                                )
                        } else if let Some(batch) = &host {
                            batch.set_leaf_row(
                                visited,
                                node,
                                i..stop,
                                keep,
                                env,
                                meter,
                                floats.is_some(),
                            );
                            batch.covers_window(visited, n)
                                && (direct
                                    || if let Some(fold) = &mut floats {
                                        fold.prepare(node, i, keep, kept)
                                    } else {
                                        batch.integer_window(visited, env.exec.host_registry())
                                    })
                        } else {
                            program.as_mut().is_some_and(|p| {
                                p.prepare(node, i..stop, keep, self.paths.as_deref(), None)
                                    .is_ok()
                            })
                        };
                        if !ready {
                            None
                        } else if direct {
                            window.reduce(&mut whole, kept, meter)?
                        } else {
                            let mut p = typed::Progress::default();
                            let result = if let Some(fold) = &mut mixed {
                                fold.fold(
                                    node,
                                    i..stop,
                                    keep,
                                    table.as_mut(),
                                    &mut whole,
                                    meter,
                                    &mut p,
                                )
                            } else if let Some(fold) = &mut floats {
                                fold.fold(
                                    node,
                                    i..stop,
                                    keep,
                                    kept,
                                    table.as_mut(),
                                    &mut whole,
                                    meter,
                                    &mut p,
                                )
                            } else {
                                let compact = grouped_calls.as_mut().and_then(|inputs| {
                                    inputs
                                        .prepare(
                                            node,
                                            i..stop,
                                            keep,
                                            self.paths.as_deref(),
                                            Some((host.as_ref()?, self)),
                                        )
                                        .ok()?;
                                    Some(&*inputs)
                                });
                                let result = integers.as_mut().expect("bound integer window").fold(
                                    &window,
                                    program.as_ref().or(compact),
                                    node,
                                    i..stop,
                                    keep,
                                    table.as_mut(),
                                    &mut whole,
                                    meter,
                                    &mut p,
                                );
                                #[cfg(test)]
                                if compact.is_some() {
                                    host.as_ref().unwrap().consumed_integers(p.read);
                                }
                                result
                            };
                            // Settle even a partial run before handing its
                            // suffix to spill or propagating a SQL error.
                            window.pending = Some(p.work + p.read as i64 * filter_units);
                            window.finish(meter);
                            retry_at = visited + n;
                            fold_live += p.work;
                            typed_rows += p.read;
                            visited += p.read;
                            nsurv += p.kept;
                            skipped += p.skipped;
                            result?;
                            meter.poll()?;
                            return Ok(p.read);
                        }
                    };
                    if let Some(work) = work {
                        // Moving the scan ordinal retires every slot at
                        // once. On decline the ordinary fold below still
                        // owns all prefetched outcomes, including errors.
                        meter.charge(work + n as i64 * filter_units);
                        fold_live += work;
                        typed_rows += n;
                        visited += n;
                        nsurv += kept;
                        meter.poll()?;
                        return Ok(n);
                    }
                }
                retry_at = visited + stop - i;
                visited += 1;
                if spillable {
                    let u = node.record_scan_units(i, store.shape(), cap, mask);
                    units.pages += u.pages;
                    units.decompress += u.decompress;
                }
                let passes = match (&span, &fold_filter, keep) {
                    (_, Some(filter), Some(bits)) => {
                        scratch.next_record();
                        if let Some(pending) = &mut window.pending {
                            *pending += filter_units;
                            Ok(bits[0])
                        } else {
                            filter.charge(meter).map(|()| bits[0])
                        }
                    }
                    (Some(filter), _, _) => filter.keep(node, i, &mut scratch, env, meter),
                    _ => {
                        if scratch_record {
                            scratch.next_record();
                        }
                        Ok(true)
                    }
                };
                if !passes.inspect_err(|_| filter_failed = true)? {
                    return Ok(1);
                }
                nsurv += 1;
                let fold_start = meter.accrued + window.pending.unwrap_or_default();
                if let Some(batch) = &host {
                    if window.pending.is_some() {
                        batch.advance(visited - 1);
                    } else {
                        batch.set_leaf_row(visited - 1, node, i..stop, keep, env, meter, false);
                        // A strict NULL can interrupt a run without invalidating
                        // the remaining prefetched rows. Check the live budgets
                        // again before admitting the suffix up to this checkpoint.
                        if (span.is_none() || keep.is_some())
                            && table.as_ref().is_none_or(|g| g.spilled.is_none())
                            && window.admits(stop - i, filter_units, meter)
                            && batch.covers_window(visited - 1, stop - i)
                        {
                            window.pending = Some(0);
                        }
                    }
                }
                let mut direct = |si: usize, acc: &mut Acc, meter: &mut Meter| -> Result<bool> {
                    if filtered && plan.agg_specs[si].filter.is_some() {
                        return Ok(false);
                    }
                    let Some(batch) = &host else {
                        return Ok(false);
                    };
                    let handled =
                        if let Some(Some(expr)) = arithmetic.as_ref().and_then(|v| v.get(si)) {
                            expr.fold(node, i, acc, meter, &mut window)?
                        } else if let Some(expr) = &plan.agg_specs[si].operand {
                            batch.fold_lane(expr, acc, self, meter, &mut window, si)?
                        } else {
                            false
                        };
                    if !handled {
                        window.finish(meter);
                    }
                    Ok(handled)
                };
                // A dynamic FILTER is a Boolean value. NULL AND rhs can
                // still evaluate rhs here, unlike a WHERE conjunction.
                let mut operand = |si: usize,
                                   read: OperandRead,
                                   scratch: &mut ScratchRow,
                                   meter: &mut Meter|
                 -> Result<Option<Value>> {
                    if filtered && let Some(filter) = &plan.agg_specs[si].filter {
                        for &(c, body) in &filter_cols[si] {
                            scratch.fill(node, i, c, body)?;
                        }
                        if !filter.eval(&scratch.vals, env, meter)?.is_true() {
                            skipped += 1;
                            return Ok(None);
                        }
                    }
                    let value = match read {
                        OperandRead::Cardinality(slot) => {
                            lengths[slot].read(node, i, scratch, meter)?
                        }
                        OperandRead::Characters(slot) => {
                            characters[slot].read(node, i, scratch, meter)?
                        }
                        OperandRead::Length(length) => {
                            length.read(node, i, meter)?.map_or(Value::Null, Value::Int)
                        }
                        OperandRead::Expr(si) => {
                            let expr = plan.agg_specs[si].operand.as_ref().expect("an operand");
                            // Only a filtered expression has its own callback answers.
                            // All other reads can reuse the scan's environment.
                            let selected;
                            let eval = if filtered && plan.agg_specs[si].filter.is_some() {
                                selected = EvalEnv {
                                    host_batch: mixed
                                        .as_ref()
                                        .and_then(|f| f.batch(si, visited - 1)),
                                    ..fold_env
                                };
                                &selected
                            } else {
                                &fold_env
                            };
                            if !eval.host_batch.is_some_and(|batch| batch.answered(expr)) {
                                for &c in &operand_cols[si] {
                                    scratch.fill(node, i, c, plan.body_mask()[c])?;
                                }
                            }
                            expr.eval(&scratch.vals, eval, meter)?
                        }
                        OperandRead::None => Value::Null, // COUNT(*) folds no value
                        OperandRead::Nullness(c) => {
                            if node.col_is_null(i, c) {
                                Value::Null
                            } else {
                                Value::Bool(true)
                            }
                        }
                        OperandRead::Fixed(c) => node.col_at(i, c)?,
                        OperandRead::Reuse(c) => {
                            scratch.ensure(node, i, c)?;
                            scratch.vals[c].clone()
                        }
                        OperandRead::Variable(c) => node.col_at_resolved(i, c)?,
                    };
                    Ok(Some(value))
                };
                if !grouped {
                    for (si, read) in operands.iter().enumerate() {
                        if (!filtered || plan.agg_specs[si].filter.is_none())
                            && let OperandRead::Reuse(c) = *read
                            && let Acc::MinMax {
                                cur,
                                is_min,
                                collation,
                            } = &mut whole[si]
                        {
                            scratch.ensure(node, i, c)?;
                            let value = &scratch.vals[c];
                            if super::aggregate::extreme_wins(
                                cur.as_ref(),
                                value,
                                *is_min,
                                collation.as_deref(),
                                meter,
                            )? {
                                *cur = Some(value.clone());
                            }
                            continue;
                        }
                        if direct(si, &mut whole[si], meter)? {
                            continue;
                        }
                        if let Some(v) = operand(si, *read, &mut scratch, meter)? {
                            whole[si].fold(v, meter)?;
                        }
                    }
                    fold_live += meter.accrued + window.pending.unwrap_or_default() - fold_start;
                    return Ok(1);
                }
                // Read keys in grouping order, before any operands.
                keys.clear();
                let groups = table.as_mut().unwrap();
                // An integer carrier has zero hash payload. On a hit the
                // resident group already owns its representative key.
                let hit = if let Some((batch, expr)) = single_key
                    && groups.spilled.is_none()
                {
                    batch.take_scalar(expr, self, meter, |scalar| match scalar {
                        crate::extension::LaneScalar::Integer(n) => groups.index.word(n),
                        _ => None,
                    })?
                } else {
                    None
                };
                if hit.is_none() {
                    if !host
                        .as_ref()
                        .is_some_and(|batch| plan.group_exprs.iter().all(|e| batch.answered(e)))
                    {
                        for &c in &key_reads {
                            scratch.fill(node, i, c, plan.body_mask()[c])?;
                        }
                    }
                    for &c in &gset.key_cols {
                        if c < col_types.len() {
                            if uses[c] > 1 {
                                scratch.ensure(node, i, c)?;
                            }
                            keys.push(scratch.read(node, i, c)?);
                        } else {
                            keys.push(plan.group_exprs[c - col_types.len()].eval(
                                &scratch.vals,
                                &fold_env,
                                meter,
                            )?);
                        }
                    }
                }
                groups.fold(&mut keys, hit, meter, direct, |si, m| {
                    operand(si, operands[si], &mut scratch, m)
                })?;
                fold_live += meter.accrued + window.pending.unwrap_or_default() - fold_start;
                Ok(1)
            };
            let (rows, pages, result) = store.fold_ranges(&b, &mut visit);
            window.finish(meter);
            if let Err(e) = result {
                if e.state() == SqlState::QueryCanceled {
                    // Preserve consumed work even though successful scans charge in bulk.
                    meter.charge(
                        COSTS.page_read * (pages + units.pages) as i64
                            + fetch_cost
                            + COSTS.value_decompress * units.decompress as i64
                            + COSTS.storage_row_read * visited as i64,
                    );
                    meter.charge(transitions(nsurv, skipped));
                } else if filter_failed && meter.can_batch_costs() && !expr_ops {
                    // A filter error leaves what the row path would have accrued at the same error
                    // (cost.md §6.2). The row path scans the whole bound, then filters, then folds:
                    // so the whole scan block and every row read are owed, and nothing the folds
                    // charged. (Under a ceiling, or with an expression operand, this run is an
                    // attempt the caller discards.)
                    meter.refund(fold_live);
                    let (all_pages, slabs) = store.overlap_scan_units(&b, mask)?;
                    let (all_rows, _, counted) = store.fold_scan_masked(&b, &mut |_, _| Ok(()));
                    counted?;
                    meter.charge(
                        COSTS.value_decompress * slabs as i64
                            + COSTS.page_read * all_pages as i64
                            + fetch_cost
                            + COSTS.storage_row_read * all_rows as i64,
                    );
                }
                return Err(e);
            }
            (rows, pages)
        } else {
            (0, 0)
        };

        if let Some(log) = &self.paths {
            log.record(
                if b.is_point() {
                    "scan/point"
                } else {
                    "scan/column"
                },
                row_count as i64,
                0,
                -1,
            );
            if packed_rows > 0 {
                log.record("aggregate/packed", packed_rows as i64, 0, -1);
            }
            if typed_rows > 0 {
                log.record(
                    if grouped {
                        "group/typed"
                    } else {
                        "aggregate/typed"
                    },
                    typed_rows as i64,
                    0,
                    -1,
                );
            }
            if packed_rows + typed_rows < row_count || row_count == 0 {
                let count = (row_count - packed_rows - typed_rows) as i64;
                // A shared read uses a new scratch record per input. A
                // short-circuit span predicate may populate only some.
                let scratch = match span {
                    None if scratch_record => count,
                    None => 0,
                    Some(LaneFilter::Plain { .. }) => count,
                    Some(LaneFilter::Span(_)) => -1,
                };
                log.record(
                    if grouped {
                        "group/column"
                    } else {
                        "aggregate/column"
                    },
                    count,
                    scratch,
                    -1,
                );
            }
        }
        // Charge the identical cost totals (unmetered lane — charge order is invisible): the scan block
        // (page_read × (nodes + chain pages); value_decompress × slabs; storage_row_read × row_count)
        // and aggregate_accumulate once per selected transition. WHERE
        // and aggregate predicates were charged inside the walk.
        let scan = COSTS.page_read * (pages + units.pages) as i64
            + fetch_cost
            + COSTS.value_decompress * units.decompress as i64
            + COSTS.storage_row_read * row_count as i64;
        meter.charge(scan);
        if let Some(p) = self.explain_actual.borrow_mut().as_mut() {
            p.record(select_actual_rel_node(&plan.rels[0]), scan)
                .scan(row_count);
            if plan.filter.get().is_some() {
                p.record_meter("Filter".into(), meter.accrued - fold_live)
                    .rows(row_count, nsurv);
            }
        }
        meter.charge(transitions(nsurv, skipped));

        if let Some(table) = table {
            return table.finish(meter).map(Some);
        }
        let row = whole
            .into_iter()
            .map(|a| a.finalize(None))
            .collect::<Result<Row>>()?;
        charge.release_all();
        Ok(Some(LaneGroups::Rows(vec![row])))
    }
}

// A sealed reader proves that every selected position can have a
// distinct value before starting the fold. The set belongs to that
// reader, including when a checked operation forces an ordered suffix.
#[derive(Default)]
struct DistinctWords {
    keys: std::collections::HashSet<(usize, usize, i64)>,
}

impl DistinctWords {
    fn first(&mut self, group: usize, index: usize, word: i64, meter: &mut Meter) -> bool {
        if !self.keys.insert((group, index, word)) {
            return false;
        }
        // A word has no variable payload to charge as hash work.
        meter.charge(COSTS.state_entry);
        true
    }
}

/// Shared by leaf scans and inline producers. Only the operand reader differs.
/// The table owns the group charge until finalization or hand-over.
pub(crate) struct GroupTable<'a> {
    db: &'a Engine,
    plan: &'a SelectPlan,
    groups: Vec<(Row, Vec<Acc>)>,
    index: LaneGroupIndex,
    charge: crate::cost::StateCharge,
    bounded: bool,
    base: i64,
    resident: i64,
    key_payload: i64,
    spilled: Option<super::blocking_spill::LaneGroupSpill>,
    distinct: Option<Box<DistinctWords>>,
}
impl<'a> GroupTable<'a> {
    pub(crate) fn new(db: &'a Engine, plan: &'a SelectPlan, meter: &Meter) -> Self {
        let bounded = db.blocking_spill_eligible(plan);
        let base = if bounded {
            super::blocking_spill::lane_group_base_bytes(
                &plan.agg_specs,
                &db.session.time_zone,
                plan.group_keys.len(),
            )
        } else {
            0
        };
        Self {
            db,
            plan,
            groups: Vec::new(),
            index: LaneGroupIndex::default(),
            charge: meter.state_charge(),
            bounded,
            base,
            resident: 0,
            key_payload: 0,
            distinct: None,
            spilled: None,
        }
    }
    fn group(&mut self, keys: &mut Row, meter: &mut Meter, rejected: &mut bool) -> Result<usize> {
        let plan = self.plan;
        let zone = &self.db.session.time_zone;
        Ok(match self.index.get(keys, &self.groups) {
            Ok(g) => g,
            Err(key) => {
                let payload = keys.iter().map(crate::memsize::payload_bytes).sum::<i64>();
                self.key_payload += payload;
                let entry = self.base + payload;
                if self.bounded {
                    // The bounded table reserves what it measures (memory.md §6.6).
                    *rejected |= !self.charge.try_reserve_direct(entry);
                } else if self.charge.active() {
                    self.charge
                        .reserve(meter, crate::memsize::entry_bytes(keys))?;
                }
                let g = self.groups.len();
                self.index.insert(key, g);
                self.groups.push((
                    std::mem::take(keys),
                    plan.agg_specs
                        .iter()
                        .map(|s| Acc::from_spec(s, zone))
                        .collect(),
                ));
                self.resident += entry;
                g
            }
        })
    }

    #[inline]
    fn resize(&mut self, delta: i64, rejected: &mut bool) {
        self.resident += delta;
        if delta > 0 {
            *rejected |= !self.charge.try_reserve_direct(delta);
        } else if delta < 0 {
            self.charge.release(-delta);
        }
    }

    fn handover(&mut self) -> Result<()> {
        self.charge.release_all();
        self.spilled = Some(
            self.db
                .lane_group_handover(std::mem::take(&mut self.groups))?,
        );
        self.index = LaneGroupIndex::default();
        Ok(())
    }

    pub(crate) fn fold(
        &mut self,
        keys: &mut Row,
        hit: Option<usize>,
        meter: &mut Meter,
        mut direct: impl FnMut(usize, &mut Acc, &mut Meter) -> Result<bool>,
        // None skips this transition. A selected SQL NULL is Some(Value::Null).
        mut operand: impl FnMut(usize, &mut Meter) -> Result<Option<Value>>,
    ) -> Result<()> {
        let plan = self.plan;
        let zone = &self.db.session.time_zone;
        let mut rejected = false;
        let budget = i64::try_from(self.db.session.work_mem).unwrap_or(i64::MAX);
        charge_hash_keys(meter, keys.iter())?;
        if let Some(spill) = self.spilled.as_mut() {
            let refs: Vec<_> = keys.iter().collect();
            let mut state = spill.state(&refs, &plan.agg_specs, zone)?;
            for si in 0..plan.agg_specs.len() {
                let Some(v) = operand(si, meter)? else {
                    continue;
                };
                super::blocking_spill::LaneGroupSpill::fold(
                    &mut state,
                    si,
                    &plan.agg_specs[si],
                    v,
                    zone,
                    meter,
                )?;
            }

            return spill.put(&refs, state);
        }
        let gi = match hit {
            Some(g) => g,
            None => self.group(keys, meter, &mut rejected)?,
        };
        for si in 0..plan.agg_specs.len() {
            let accs = &mut self.groups[gi].1;
            let before = (self.bounded
                && super::blocking_spill::acc_is_variable(&plan.agg_specs[si]))
            .then(|| super::blocking_spill::acc_variable_bytes(&accs[si]));
            if !direct(si, &mut accs[si], meter)?
                && let Some(v) = operand(si, meter)?
            {
                if plan.agg_specs[si].distinct {
                    let Some(word) = engine_kernel::kernel_int_arg(&v) else {
                        continue;
                    };
                    if !self.distinct.as_mut().unwrap().first(gi, si, word, meter) {
                        continue;
                    }
                }
                accs[si].fold(v, meter)?;
            }
            if let Some(before) = before {
                let delta = super::blocking_spill::acc_variable_bytes(&accs[si]) - before;
                self.resize(delta, &mut rejected);
            }
        }

        // Past `work_mem`, or once the account turns a reservation away, the table hands
        // over like any spill structure: its whole charge is returned first.
        if self.bounded && (self.resident > budget || rejected) {
            self.handover()?;
        }

        Ok(())
    }
    pub(crate) fn finish(mut self, meter: &mut Meter) -> Result<LaneGroups> {
        if let Some(spill) = self.spilled {
            return Ok(LaneGroups::Spool(self.db.lane_group_finish(
                spill,
                &self.plan.agg_specs,
                meter,
            )?));
        }
        let output = pipeline::GroupOutput::finalize(self.groups, self.plan, meter)?;
        self.charge.release_all();
        let work = self.bounded.then_some(self.db.session.work_mem as i64);
        Ok(LaneGroups::Columns(output, work))
    }
}

/// Whole-table rows, resident grouped columns, or a handed-over spool.
pub(crate) enum LaneGroups {
    Columns(pipeline::GroupOutput, Option<i64>),
    Rows(Vec<Vec<Value>>),
    Spool(crate::spill_buffer::RowSpool),
}

/// A direct array length, with no intervening cast or other expression.
fn cardinality_col(spec: &AggSpec) -> Option<usize> {
    if matches!(
        spec.plan,
        AggPlan::Count | AggPlan::SumInt | AggPlan::Min | AggPlan::Max
    ) && let Some(RExpr::ArrayFunc {
        func: ArrayFunc::Cardinality,
        args,
        ..
    }) = &spec.operand
        && let [RExpr::Column(c)] = args.as_slice()
    {
        return Some(*c);
    }
    None
}

/// How the columnar aggregate lane reads one aggregate's operand per record (packed-leaf.md §11
/// Track A4), decided once per statement.
#[derive(Clone, Copy)]
enum OperandRead {
    /// `COUNT(*)`: no operand.
    None,
    /// `cardinality(col)`: one length shared across aggregate consumers.
    Cardinality(usize),
    /// A direct byte/bit length from the uncompressed size in the record.
    Length(span_filter::StringLength),
    /// A character count from the validated body, shared within a row.
    Characters(usize),
    /// An expression: aggregate `si`'s operand, evaluated over the scratch row.
    Expr(usize),
    /// `COUNT(col)`: only the column's nullness.
    Nullness(usize),
    /// A fixed-width column: its slot, decoded in place (never deferred).
    Fixed(usize),
    /// A variable-width column shared with a filter, key or operand.
    Reuse(usize),
    /// A variable-width column with no filter: resolved straight from the leaf.
    Variable(usize),
}

/// Walk the index entries within `bound` **backward by tie group, forward within each group**
/// (indexes.md §11.1): a tie group is the run of entries whose key bytes before the storage-key
/// suffix are equal (`group_len(entry)` is that prefix's length). The groups are visited from the
/// high end of the bound, and each group's entries in ascending storage-key order — so the rows come
/// out in the inverse of the index order with ties broken PK-ascending, exactly the eager stable
/// sort's order. Memory stays O(1): the reverse cursor finds a group's high entry and runs on to the
/// first entry of the next group, and a forward range scan `[group prefix, high entry]` (which holds
/// exactly the group) then emits it. Stops (without reading further) once `visit` returns `false`.
/// The index tree's `page_read` is the caller's up-front block, so the second pass over a group's
/// entries is not metered (cost.md §3).
pub(crate) fn walk_index_reverse_grouped(
    istore: &TableStore,
    bound: &KeyBound,
    group_len: &dyn Fn(&[u8]) -> usize,
    visit: &mut dyn FnMut(&[u8], &Row) -> Result<bool>,
) -> Result<()> {
    // Emit one group: the entries extending `prefix` up to and including `high`.
    fn emit_group(
        istore: &TableStore,
        prefix: Vec<u8>,
        high: Vec<u8>,
        visit: &mut dyn FnMut(&[u8], &Row) -> Result<bool>,
    ) -> Result<bool> {
        let mut more = true;
        let group = KeyBound {
            lo: Some(prefix),
            lo_inc: true,
            hi: Some(high),
            hi_inc: true,
        };
        istore.scan_range(&group, &mut |k: &[u8], r: &Row| {
            more = visit(k, r)?;
            Ok(more)
        })?;
        Ok(more)
    }
    // The group being collected: its key prefix and its highest entry key.
    let mut current: Option<(Vec<u8>, Vec<u8>)> = None;
    let mut stopped = false;
    istore.scan_range_rev(bound, &mut |k: &[u8], _row: &Row| {
        let prefix = &k[..group_len(k).min(k.len())];
        if current
            .as_ref()
            .is_some_and(|(p, _)| p.as_slice() == prefix)
        {
            return Ok(true);
        }
        if let Some((p, high)) = current.take()
            && !emit_group(istore, p, high, visit)?
        {
            stopped = true;
            return Ok(false);
        }
        current = Some((prefix.to_vec(), k.to_vec()));
        Ok(true)
    })?;
    if !stopped && let Some((p, high)) = current {
        emit_group(istore, p, high, visit)?;
    }
    Ok(())
}
