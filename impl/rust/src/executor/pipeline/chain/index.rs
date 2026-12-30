//! Secondary B-tree hits supply sealed integer blocks in index order.
//! The regular eager admission remains live through the last hit. Only
//! dispatch the consumer once it can finish without replaying callbacks.
use super::*;
use std::rc::Rc;

pub(in crate::executor) fn indexed(
    plan: &SelectPlan,
    ib: &IndexBound,
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<Option<Emitter>> {
    if !simple(plan)
        || ib.endpoint.is_some()
        || plan.pushed_filter(0).is_some()
        || plan.group_sets.len() != 1
        || plan.group_sets[0].key_cols != plan.group_keys
        || !plan.group_sets[0]
            .slot_src
            .iter()
            .copied()
            .eq((0..plan.group_keys.len()).map(Some))
        || !plan.grouping_specs.is_empty()
    {
        return Ok(None);
    }
    let rel = &plan.rels[0];
    if rel.lateral || rel.derived.is_some() || rel.srf.is_some() || rel.cte.is_some() {
        return Ok(None);
    }
    let Some((bound, prefix)) = build_index_bound(ib, env.params, env.outer, &[]) else {
        return Ok(None);
    };
    let snap = env.exec.relation_snap(rel.db.as_deref(), &rel.table_name);
    let table = snap.store(&rel.table_name);
    let index = snap.index_store(&ib.name_key);
    let types = table.col_types();
    let mask = &plan.rel_masks[0];
    let mut aliases = vec![0; types.len()];
    let mut slots = Vec::new();
    for (c, &read) in mask.iter().enumerate() {
        if read {
            let Some(ty) = integer_slot(&types[c]) else {
                return Ok(None);
            };
            aliases[c] = slots.len();
            slots.push((c, ty));
        }
    }
    if slots.is_empty() || slots.len() > 64 {
        return Ok(None);
    }
    let aliases = Rc::from(aliases);
    let mut data = owned::IntegerBlocks {
        mixed: None,
        blocks: Vec::new(),
        len: 0,
        row_bytes: MEMORY_ROW + types.len() as i64 * MEMORY_VALUE,
        types: types.to_vec(),
    };
    let Some(mut fold) = Chain::bind(plan, &[], types, env.exec, Some(&data), true) else {
        return Ok(None);
    };
    let Some(reader) = Projected::bind(&fold, plan, &[], types, false, env, meter) else {
        return Ok(None);
    };
    // Check the reader before the first lookup. Even a compressed
    // integer key needs space on a leaf. The table count is a second
    // independent upper bound on a single index range. Without either
    // account restrict the gather to a bounded tail of the index.
    let nodes = index.overlap_node_count(&bound);
    let upper = nodes.saturating_mul(index.cap().c);
    let hits = table.count().map_or(upper, |n| upper.min(n as usize));
    let groups = if plan.group_keys.is_empty() { 1 } else { hits };
    if !fold
        .budget
        .resident_reader_fits(meter, hits, groups, plan.agg_specs.len())
        || (fold.budget.work.is_none() && !meter.query.active() && nodes > index.height() + 1)
    {
        return Ok(None);
    }
    let cover = snap
        .table(&rel.table_name)
        .and_then(|t| IntegerCover::new(t, &ib.name_key, mask));
    let operands = cover.as_ref().map(|cover| {
        slots
            .iter()
            .map(|&(c, _)| cover.operand(c, 0))
            .collect::<Vec<_>>()
    });
    let mut lookup = table.index_slots();
    let width = table.shape().key_len;
    let minimum = prefix + ib.suffix.len() + width;
    let mut key = Vec::new();
    let unit = COSTS.storage_row_read
        + if cover.is_some() {
            COSTS.index_cover
        } else {
            COSTS.index_fetch + table.height() as i64 * COSTS.page_read
        };
    let start = meter.accrued;
    meter.charge_block(nodes, 0);
    index
        .store_scan(bound, false)
        .fold_prefix(INTEGER_BATCH, &mut |leaf, span| {
            meter.checkpoint()?;
            let n = span.len();
            let next = (data.len + n) as i64 * data.row_bytes;
            meter.reserve_query(next - fold.budget.held)?;
            fold.budget.held = next;
            let mut columns = vec![None; n * slots.len()];
            for (j, i) in span.enumerate() {
                if let Some(operands) = &operands {
                    let parts = leaf.key_parts(i);
                    for (k, input) in operands.iter().enumerate() {
                        columns[k * n + j] = input.read(parts)?;
                    }
                } else {
                    let pk = leaf
                        .packed
                        .as_ref()
                        .and_then(|p| p.index_suffix(i, width, minimum))
                        .unwrap_or_else(|| {
                            ib.gather_key(leaf.key_into(i, &mut key), prefix, width)
                        });
                    let (node, at) = lookup.locate(pk)?;
                    for (k, &(c, ty)) in slots.iter().enumerate() {
                        columns[k * n + j] = node.integer_at(at, c, ty);
                    }
                }
            }
            owned::Block::append(
                &mut data.blocks,
                &aliases,
                slots.len(),
                n,
                |c, here, there| {
                    let (head, tail) = columns[c * n..(c + 1) * n].split_at(here.len());
                    here.copy_from_slice(head);
                    there.copy_from_slice(tail);
                },
            );
            data.len += n;
            meter.charge(unit * n as i64);
            Ok(true)
        })?;
    fold.budget.original = data.row_bytes * data.len as i64;
    env.exec.observe_path(
        if cover.is_some() {
            "scan/covering"
        } else {
            "scan/index"
        },
        data.len as i64,
        0,
        -1,
    );
    let scan = meter.accrued - start;
    reader.sealed(fold, plan, &[], &data, Some(scan), env, meter)
}
