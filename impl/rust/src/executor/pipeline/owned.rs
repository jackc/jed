//! Immutable integer CTE blocks. Only a reader owns a selection or aggregate state.
use super::*;
use crate::costs::{MEMORY_ROW, MEMORY_VALUE};
use std::rc::Rc;

#[derive(Clone)]
pub(crate) enum CteBuffer {
    Rows(Vec<Row>),
    Integers(Rc<IntegerBlocks>),
}

// Mixed layouts and small ordered tails keep the producer's columns.
// Pure integer windows append to one allocation per block. The logical
// column map is immutable and shared across every block of this result.
pub(super) enum Block {
    Columns(Vec<Vec<Option<i64>>>),
    Packed {
        aliases: Rc<[usize]>,
        columns: Vec<Option<i64>>,
        len: usize,
    },
}

impl std::ops::Index<usize> for Block {
    type Output = [Option<i64>];

    fn index(&self, col: usize) -> &Self::Output {
        match self {
            Self::Columns(cols) => &cols[col],
            Self::Packed {
                aliases,
                columns,
                len,
            } => {
                let start = aliases[col] * INTEGER_BATCH;
                &columns[start..start + len]
            }
        }
    }
}

impl Block {
    pub(super) fn iter(&self) -> impl Iterator<Item = &[Option<i64>]> {
        let width = match self {
            Self::Columns(cols) => cols.len(),
            Self::Packed { aliases, .. } => aliases.len(),
        };
        (0..width).map(|c| &self[c])
    }

    // A selected window can span the current tail and at most one
    // further block. Hand both destinations to each decoder together.
    pub(super) fn append(
        blocks: &mut Vec<Block>,
        aliases: &Rc<[usize]>,
        width: usize,
        count: usize,
        mut copy: impl FnMut(usize, &mut [Option<i64>], &mut [Option<i64>]),
    ) {
        debug_assert!((1..=INTEGER_BATCH).contains(&count));
        let (tail, start, first) = match blocks.last_mut() {
            Some(Self::Packed { columns, len, .. }) => {
                let start = *len;
                let first = count.min(INTEGER_BATCH - start);
                *len += first;
                (columns.as_mut_slice(), start, first)
            }
            _ => (&mut [][..], 0, 0),
        };
        let rest = count - first;
        let mut next = if rest > 0 {
            vec![None; INTEGER_BATCH * width]
        } else {
            Vec::new()
        };
        for c in 0..width {
            let offset = c * INTEGER_BATCH;
            let here = if first != 0 {
                &mut tail[offset + start..offset + start + first]
            } else {
                &mut []
            };
            let there = if rest != 0 {
                &mut next[offset..offset + rest]
            } else {
                &mut []
            };
            copy(c, here, there);
        }
        if rest > 0 {
            blocks.push(Self::Packed {
                aliases: aliases.clone(),
                columns: next,
                len: rest,
            });
        }
    }
}

pub(crate) struct IntegerBlocks {
    pub(super) mixed: Option<chain::Mixed>,
    pub(super) blocks: Vec<Block>,
    pub(super) len: usize,
    pub(super) row_bytes: i64,
    pub(super) types: Vec<ColType>,
}

#[test]
fn packed_blocks_share_aliases_and_hide_unused_rows() {
    let aliases: Rc<[usize]> = Rc::from([1, 0, 1]);
    let value = |c, i| match (c, i % 5) {
        (0, _) => Some(i as i64),
        (1, 0) => None,
        (1, 1) => Some(i64::MAX),
        _ => Some(-(i as i64)),
    };
    let mut blocks = Vec::new();
    let mut len = 0;
    for n in [17, 250, 1, 255, 2, 200] {
        Block::append(&mut blocks, &aliases, 2, n, |c, here, there| {
            for (i, v) in here.iter_mut().chain(there).enumerate() {
                *v = value(c, len + i);
            }
        });
        len += n;
    }
    assert_eq!(blocks.len(), len.div_ceil(INTEGER_BATCH));
    for (b, block) in blocks.iter().enumerate() {
        assert!(std::ptr::eq(&block[0], &block[2]));
        let start = b * INTEGER_BATCH;
        for (col, &c) in block.iter().zip(aliases.iter()) {
            assert_eq!(col.len(), (len - start).min(INTEGER_BATCH));
            for (i, &v) in col.iter().enumerate() {
                assert_eq!(v, value(c, start + i));
            }
        }
    }
}

impl CteBuffer {
    pub(crate) fn bytes(&self, acct: &crate::cost::QueryAccount) -> i64 {
        match self {
            Self::Rows(rows) => acct.measure_rows(rows),
            Self::Integers(data) => {
                data.len as i64 * data.row_bytes + data.mixed.as_ref().map_or(0, |m| m.payload)
            }
        }
    }

    pub(crate) fn len(&self) -> usize {
        match self {
            Self::Rows(rows) => rows.len(),
            Self::Integers(b) => b.len,
        }
    }

    // The generic reader still scans the entire buffer before its first admission.
    pub(crate) fn copy_rows(&self, mask: &[bool], meter: &mut Meter) -> Result<Vec<Row>> {
        let len = self.len();
        for _ in 0..len {
            meter.checkpoint()?;
            meter.charge(COSTS.cte_scan_row);
        }
        match self {
            Self::Rows(rows) => {
                for row in rows {
                    meter.admit_row_masked(row, mask)?;
                }
                Ok(rows.clone())
            }
            Self::Integers(data) => {
                let mut rows = Vec::new();
                for (b, block) in data.blocks.iter().enumerate() {
                    meter.checkpoint()?;
                    for i in 0..block[0].len() {
                        if let Some(m) = &data.mixed {
                            let row = block
                                .iter()
                                .enumerate()
                                .map(|(c, col)| m.value(c, b, i, col))
                                .collect::<Row>();
                            meter.admit_row_masked(&row, mask)?;
                            rows.push(row);
                            continue;
                        }
                        meter.reserve_query(data.row_bytes)?;
                        rows.push(
                            block
                                .iter()
                                .map(|col| col[i].map_or(Value::Null, Value::Int))
                                .collect(),
                        );
                    }
                }
                Ok(rows)
            }
        }
    }
}

// A speculative join publishes its producer only after the match spool
// and aggregate have been admitted. Keep just the profile inputs until then.
#[derive(Default)]
pub(super) struct ProjectionSample {
    pub scan: i64,
    pub filter: i64,
    pub total: i64,
    pub counts: (usize, usize, usize),
}

impl ProjectionSample {
    pub fn record(&self, rel: &PlanRel, profile: &mut ActualCostProfile) {
        let Some(QueryPlan::Select(body)) = rel.derived.as_deref() else {
            unreachable!()
        };
        profile.begin_frame();
        profile.block(body, self.scan, self.filter, self.total, self.counts);
        profile.end_frame();
    }
}

impl Engine {
    // An init plan retains a scalar list in encounter order. Give it the
    // same reservation as the projected rows, without allocating those rows.
    pub(crate) fn integer_membership_values(
        &self,
        slot: &InitPlan,
        params: &[Value],
        ctx: CteCtx,
    ) -> Result<Option<(Vec<Value>, i64)>> {
        let QueryPlan::Select(plan) = slot.plan.as_ref() else {
            return Ok(None);
        };
        if slot.row_valued
            || !matches!(
                slot.kind,
                SubqueryKind::In | SubqueryKind::Quantified { .. }
            )
            || plan.deferred_bound_inits
            || !matches!(plan.column_types.as_slice(), [ResolvedType::Int(_)])
        {
            return Ok(None);
        }
        let Some((CteBuffer::Integers(data), cost)) =
            self.integer_cte(&slot.plan, &[], params, ctx, false)?
        else {
            return Ok(None);
        };
        let meter = self.session.new_meter();
        let mut list = Vec::with_capacity(data.len);
        for block in &data.blocks {
            meter.checkpoint()?;
            list.extend(block[0].iter().map(|v| v.map_or(Value::Null, Value::Int)));
        }
        Ok(Some((list, cost)))
    }

    pub(crate) fn integer_cte(
        &self,
        query: &QueryPlan,
        outer: &[&[Value]],
        params: &[Value],
        ctx: CteCtx,
        visible: bool,
    ) -> Result<Option<(CteBuffer, i64)>> {
        self.project_blocks(query, outer, params, ctx, visible, None)
    }

    pub(in crate::executor::pipeline) fn project_blocks(
        &self,
        query: &QueryPlan,
        outer: &[&[Value]],
        params: &[Value],
        ctx: CteCtx,
        visible: bool,
        sample: Option<&mut ProjectionSample>,
    ) -> Result<Option<(CteBuffer, i64)>> {
        let QueryPlan::Select(plan) = query else {
            return Ok(None);
        };
        if plan.rels.len() >= 2 || !plan.phys.existence_filters.is_empty() {
            let rng = self.session.statement_rng();
            let env = EvalEnv {
                exec: self,
                params,
                outer,
                rng: &rng,
                ctes: ctx,
                host_batch: None,
            };
            return resident::project_join(plan, &env, visible);
        }
        if plan.is_agg
            || !simple(plan)
            || plan.projections.is_empty()
            || (!plan.order.is_empty() && !scan_base(plan))
            || plan.limit == Some(0)
        {
            return Ok(None);
        }
        let (plan, sink, outer) = if plan.rels[0].derived.is_some() {
            let Some(child) = pipeline_child(plan, ctx) else {
                return Ok(None);
            };
            if plan.limit.is_none()
                || child.limit == Some(0)
                || (!child.order.is_empty() && !child.phys.pk_ordered)
            {
                return Ok(None);
            }
            let frame = plan.rels[0].cte.map_or(outer, |i| ctx.outers[i]);
            (child, Some(plan.as_ref()), frame)
        } else {
            (plan.as_ref(), None, outer)
        };
        let rel = &plan.rels[0];
        if rel.cte.is_some() || rel.derived.is_some() || rel.srf.is_some() || rel.lateral {
            return Ok(None);
        }
        let store = self.store_scoped(rel.db.as_deref(), &rel.table_name);
        let types = store.col_types();
        if sink.is_none()
            && (matches!(plan.filter.get(), Some(RExpr::And(..) | RExpr::Or(..)))
                || plan.column_types.iter().any(|t| {
                    matches!(
                        t,
                        ResolvedType::Decimal
                            | ResolvedType::Text
                            | ResolvedType::Float(_)
                            | ResolvedType::Bool
                            | ResolvedType::Host(_)
                    )
                }))
        {
            let bound = match &plan.phys.rel_bounds[0] {
                None => KeyBound::unbounded(),
                Some(ScanBound::Pk(bp)) => {
                    let Some(b) = build_key_bound(bp, params, outer, &[]) else {
                        return Ok(None);
                    };
                    b
                }
                _ => return Ok(None),
            };
            return chain::mixed_cte(plan, store, bound, self.session.new_meter(), self, sample);
        }
        let Some(cols) = plan
            .projections
            .iter()
            .map(|e| IntegerProjection::bind(e, types))
            .collect::<Option<Vec<_>>>()
        else {
            return Ok(None);
        };
        let source = if let Some(expr) = plan.filter.get() {
            let Some((c, test)) = IntegerPredicate::bind(expr) else {
                return Ok(None);
            };
            let Some(t) = types.get(c).and_then(integer_slot) else {
                return Ok(None);
            };
            Some((IntegerInput::Column(c, t), test))
        } else {
            None
        };
        let bound = match &plan.phys.rel_bounds[0] {
            None => KeyBound::unbounded(),
            Some(ScanBound::Pk(bp)) => {
                let Some(b) = build_key_bound(bp, params, outer, &[]) else {
                    return Ok(None);
                };
                b
            }
            _ => return Ok(None),
        };
        // Bare file projections gather each distinct source lane once, then
        // retain those lanes while emitting the projected result (memory.md §6.5).
        let (gather, eager) = if sink.is_some() || streaming_scan_eligible(plan) {
            (0, 0)
        } else if !vectorized_project_eligible(plan) || plan.pushed_local_filter(0).is_some() {
            return Ok(None);
        } else if store.is_file_backed() {
            let mut touched = vec![false; types.len()];
            for p in &cols {
                let IntegerInput::Column(c, _) = p.left else {
                    return Ok(None);
                };
                touched[c] = true;
            }
            (
                touched.iter().filter(|&&v| v).count() as i64 * MEMORY_VALUE,
                0,
            )
        } else {
            // Only integer slots are touched. Even untouched columns owe a VALUE.
            (0, MEMORY_ROW + MEMORY_VALUE * types.len() as i64)
        };
        let read = COSTS.storage_row_read + source.as_ref().map_or(0, |(_, f)| f.cost());
        let project = COSTS.row_produced + cols.iter().map(IntegerProjection::cost).sum::<i64>();
        let mut skip = plan.offset.unwrap_or(0);
        let mut left = plan.limit.unwrap_or(i64::MAX);
        let mut outer_skip = sink.and_then(|s| s.offset).unwrap_or(0);
        let mut outer_left = sink.and_then(|s| s.limit).unwrap_or(i64::MAX);
        let mut emit = 0;
        let mut test = None;
        let mut slots: Vec<Vec<Option<i64>>> = Vec::new();
        let mut width = INTEGER_BATCH;
        let output;
        let writers = if let Some(s) = sink {
            if let Some(f) = s.post_join_filter() {
                let [expr] = f.conjuncts.as_slice() else {
                    return Ok(None);
                };
                let Some(t) = IntegerPredicate::bind(expr) else {
                    return Ok(None);
                };
                test = Some(t);
            }
            let Some(types) = integer_types(plan) else {
                return Ok(None);
            };
            let Some(bound) = s
                .projections
                .iter()
                .map(|e| IntegerProjection::bind(e, &types))
                .collect::<Option<Vec<_>>>()
            else {
                return Ok(None);
            };
            output = bound;
            emit = COSTS.row_produced + output.iter().map(IntegerProjection::cost).sum::<i64>();
            // Bound scratch for wide inner projections as well as long inputs.
            width = (4096 / cols.len().max(1)).clamp(1, INTEGER_BATCH);
            slots = vec![vec![None; width]; cols.len()];
            &output
        } else {
            &cols
        };
        let project = project + test.as_ref().map_or(0, |(_, f)| f.cost());
        let row_bytes = MEMORY_ROW + MEMORY_VALUE * writers.len() as i64;
        let Some(types) = integer_types(sink.unwrap_or(plan)) else {
            return Ok(None);
        };
        let mut data = IntegerBlocks {
            mixed: None,
            types,
            blocks: Vec::new(),
            len: 0,
            row_bytes,
        };
        let mut meter = self.session.new_meter();
        let mark = meter.mark();
        let (pages, slabs) = store.overlap_scan_units(&bound, &plan.rel_masks[0])?;
        meter.charge_fetch_block(pages, slabs, store.point_fetches(&bound));
        let mut scan_cost = meter.accrued;
        let mut filter_cost = 0;
        let mut sink_filter = 0;
        let (mut visited, mut kept, mut emitted, mut sink_kept) = (0usize, 0usize, 0usize, 0usize);
        let reverse = plan.phys.pk_reverse;
        let mut scan = store.store_scan(bound, reverse);
        let mut declined = false;
        let mut held = 0;
        let mut input_bytes = 0;
        let mut keep = vec![0; INTEGER_BATCH];
        let mut windows = if sink.is_none() {
            chain::Writer::bind(plan, store.col_types())
        } else {
            None
        };
        scan.fold_prefix(width, &mut |node, span| {
            meter.checkpoint()?;
            // Count first so a refused reservation never allocates a wide block.
            let mut scanned = 0;
            let mut projected = 0;
            let mut n = 0;
            // A packed window owns only temporary slots. Reserve the final
            // block below before copying the projected values into the CTE.
            let mut output = None;
            if let Some(writer) = &mut windows
                && skip == 0
                && left >= span.len() as i64
            {
                scanned = span.len() as i64;
                let Ok((count, _)) =
                    writer.project(node, span.clone(), reverse, self.paths.as_deref())
                else {
                    declined = true;
                    return Ok(false);
                };
                n = count;
                projected = n as i64;
                left -= projected;
                kept += n;
                output = Some(writer);
            } else {
                // fold_prefix presents a physical range even when the PK
                // scan runs backwards. Apply OFFSET and LIMIT in scan order.
                for j in 0..span.len() {
                    let i = if reverse {
                        span.end - 1 - j
                    } else {
                        span.start + j
                    };
                    if left == 0 || outer_left == 0 {
                        break;
                    }
                    scanned += 1;
                    if source
                        .as_ref()
                        .is_some_and(|(input, f)| !f.passes(input.read(node, i)))
                    {
                        continue;
                    }
                    kept += 1;
                    if skip > 0 {
                        skip -= 1;
                        continue;
                    }
                    left -= 1;
                    projected += 1;
                    if sink.is_some() {
                        // Complete every inner projection before the next WHERE.
                        for (col, expr) in slots.iter_mut().zip(&cols) {
                            let Ok(x) = expr.read(node, i) else {
                                declined = true;
                                return Ok(false);
                            };
                            col[n] = x;
                        }
                        if test.as_ref().is_some_and(|(c, f)| !f.passes(slots[*c][n])) {
                            continue;
                        }
                        sink_kept += 1;
                        if outer_skip > 0 {
                            outer_skip -= 1;
                            continue;
                        }
                        outer_left -= 1;
                        keep[n] = n;
                    } else {
                        keep[n] = i;
                    }
                    n += 1;
                }
            }
            let total = read * scanned + project * projected + emit * n as i64;
            // An eager scan owns every input, then only the survivors
            // coexist with the projected result. Reserve the larger phase.
            input_bytes += eager * scanned;
            let live = (data.len + n) as i64 * (row_bytes + gather + eager);
            let peak = live.max(input_bytes);
            if !meter.query.try_reserve(peak - held) {
                declined = true;
                return Ok(false);
            }
            held = peak;
            if n > 0 {
                if let Some(writer) = output {
                    if writer
                        .append(&mut data.blocks, n, node, span, self.paths.as_deref())
                        .is_err()
                    {
                        declined = true;
                        return Ok(false);
                    }
                } else {
                    let mut block = Vec::with_capacity(writers.len());
                    for expr in writers {
                        let mut values = Vec::with_capacity(n);
                        for &i in &keep[..n] {
                            let result = if sink.is_some() {
                                expr.eval(|input| match input {
                                    IntegerInput::Literal(n) => Some(n),
                                    IntegerInput::Column(c, _) => slots[c][i],
                                })
                            } else {
                                expr.read(node, i)
                            };
                            let Ok(v) = result else {
                                declined = true;
                                return Ok(false);
                            };
                            values.push(v);
                        }
                        block.push(values);
                    }
                    data.blocks.push(Block::Columns(block));
                }
                data.len += n;
            }
            scan_cost += scanned * COSTS.storage_row_read;
            visited += scanned as usize;
            emitted += projected as usize;
            filter_cost += scanned * (read - COSTS.storage_row_read);
            sink_filter += projected * test.as_ref().map_or(0, |(_, f)| f.cost());
            meter.charge(total);
            Ok(left > 0 && outer_left > 0)
        })?;
        if declined {
            meter.rewind(mark);
            return Ok(None);
        }
        if let Some(sample) = sample {
            debug_assert!(sink.is_none());
            *sample = ProjectionSample {
                scan: scan_cost,
                filter: filter_cost,
                total: meter.accrued,
                counts: (visited, kept, emitted),
            };
        } else {
            self.observe_path("project/typed", visited as i64, 0, -1);
        }
        meter.release_query(held - row_bytes * data.len as i64);
        if visible && let Some(p) = self.explain_actual.borrow_mut().as_mut() {
            p.begin_frame();
            if sink.is_some() {
                p.begin_frame();
            }
            let inner = meter.accrued - sink_filter - emit * data.len as i64;
            p.block(
                plan,
                scan_cost,
                filter_cost,
                inner,
                (visited, kept, emitted),
            );
            p.end_frame();
            if let Some(s) = sink {
                p.block(
                    s,
                    inner,
                    sink_filter,
                    meter.accrued,
                    (emitted, sink_kept, data.len),
                );
                p.end_frame();
            }
        }
        Ok(Some((CteBuffer::Integers(Rc::new(data)), meter.accrued)))
    }

    pub(crate) fn integer_cte_aggregate(
        &self,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Option<Emitter>> {
        let [rel] = plan.rels.as_slice() else {
            return Ok(None);
        };
        if !plan.group_keys.is_empty()
            || rel.cte.is_none()
            || plan.agg_specs.iter().any(|s| {
                !vectorized_spec_eligible(s)
                    || !matches!(
                        (&s.plan, &s.operand),
                        (AggPlan::CountStar, None)
                            | (AggPlan::Count | AggPlan::SumInt, Some(RExpr::Column(_)))
                    )
            })
        {
            return chain::materialized(plan, env, meter);
        }
        let Some(ci) = rel.cte else { return Ok(None) };
        let CteBuffer::Integers(data) = env.ctes.buffers[ci] else {
            return Ok(None);
        };
        if data.mixed.is_some() {
            return chain::materialized(plan, env, meter);
        }
        if !simple(plan)
            || !plan.group_exprs.is_empty()
            || plan.group_sets.len() != 1
            || !plan.grouping_specs.is_empty()
            || plan.pushed_filter(0).is_some()
        {
            return Ok(None);
        }
        let filter = if let Some(f) = plan.post_join_filter() {
            let [expr] = f.conjuncts.as_slice() else {
                return Ok(None);
            };
            let Some(test) = IntegerPredicate::bind(expr) else {
                return Ok(None);
            };
            Some(test)
        } else {
            None
        };
        let bounded = self.blocking_spill_eligible(plan);
        let mark = meter.mark();
        let Some(group) = data.fold(plan, filter, bounded, env, meter)? else {
            meter.rewind(mark);
            return Ok(None);
        };
        if bounded {
            let mut out = self.blocking_group_spool();
            out.push(group)?;
            self.emit_lane_groups(plan, exec_scan::LaneGroups::Spool(out), env, meter)
                .map(Some)
        } else {
            self.order_aggregate_rows(plan, vec![group], env, meter)
                .map(Some)
        }
    }
}

impl IntegerBlocks {
    fn fold(
        &self,
        plan: &SelectPlan,
        filter: Option<(usize, IntegerPredicate)>,
        bounded: bool,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Option<Row>> {
        let n = self.len as i64;
        let bytes = self.row_bytes * n;
        let budget = env.exec.session.work_mem as i64;
        let zone = &env.exec.session.time_zone;
        let entry = if bounded {
            blocking_spill::lane_group_base_bytes(&plan.agg_specs, zone, 0)
        } else {
            crate::memsize::entry_bytes(&[])
        };
        if bounded && (bytes > budget || entry > budget) {
            return Ok(None);
        }
        // References scan and admit before the WHERE phase. On spill-capable
        // hosts the reference's charge transfers to an equal-size input spool.
        let scan = COSTS.cte_scan_row * n;
        if !meter.query.try_reserve(bytes) {
            return Ok(None);
        }
        meter.charge(scan);
        let unit = filter.as_ref().map_or(0, |(_, test)| test.cost());
        let mut accs: Vec<_> = plan
            .agg_specs
            .iter()
            .map(|s| Acc::from_spec(s, zone))
            .collect();
        let mut kept = 0;
        // Resolve aliases once per block. COUNT(*) only needs the size
        // of the selection, even when a predicate is present.
        let positions = plan.agg_specs.iter().any(|s| s.operand.is_some());
        let mut selection: [u8; INTEGER_BATCH] = std::array::from_fn(|i| i as u8);
        for block in &self.blocks {
            meter.checkpoint()?;
            let len = block[0].len();
            let count = match filter {
                None => len,
                Some((c, test)) if !positions => {
                    block[c].iter().filter(|&&v| test.passes(v)).count()
                }
                Some((c, test)) => {
                    let mut count = 0;
                    for (i, &v) in block[c].iter().enumerate() {
                        selection[count] = i as u8;
                        count += usize::from(test.passes(v));
                    }
                    count
                }
            };
            let pending =
                unit * len as i64 + COSTS.aggregate_accumulate * count as i64 * accs.len() as i64;
            meter.charge(pending);
            kept += count as i64;
            for (a, spec) in accs.iter_mut().zip(&plan.agg_specs) {
                let Some(RExpr::Column(c)) = spec.operand else {
                    if let Acc::CountStar(total) = a {
                        *total += count as i64
                    }
                    continue;
                };
                let col = &block[c];
                for &i in &selection[..count] {
                    let Some(v) = col[i as usize] else { continue };
                    match a {
                        Acc::Count(total) => *total += 1,
                        Acc::SumInt { sum, seen } => {
                            let Some(next) = sum.checked_add(v) else {
                                return Ok(None);
                            };
                            *sum = next;
                            *seen = true;
                        }
                        _ => unreachable!(),
                    }
                }
            }
        }
        let filtered = self.row_bytes * kept;
        if bounded {
            if !meter.query.try_reserve(filtered) {
                return Ok(None);
            }
            meter.release_query(bytes);
        } else {
            meter.release_query(bytes - filtered)
        }
        let state = entry + if bounded { MEMORY_ROW } else { 0 };
        if !meter.query.try_reserve(state) {
            return Ok(None);
        }
        let group = accs
            .into_iter()
            .map(|a| a.finalize(None))
            .collect::<Result<Row>>()?;
        let output = crate::memsize::row_bytes(&group);
        if !bounded {
            meter.release_query(state)
        }
        if !meter.query.try_reserve(output) {
            return Ok(None);
        }
        // The caller transfers this reservation to the actual output spool.
        if bounded {
            meter.release_query(output + state)
        }
        meter.release_query(filtered);
        env.exec.observe_path("aggregate/typed", n, 0, -1);
        if let Some(p) = env.exec.explain_actual.borrow_mut().as_mut() {
            p.record(select_actual_rel_node(&plan.rels[0]), scan)
                .scan(n as usize);
            if filter.is_some() {
                p.record_parent("Filter".into(), scan + unit * n)
                    .rows(n as usize, kept as usize);
            }
        }
        Ok(Some(group))
    }
}
