//! Row ordering and window-frame evaluation (mirrors impl/go window.go): the ORDER BY sorters
//! (sort_rows/sort_rows_collated and the decorated/collated row comparators), FrameCtx and its
//! ROWS/GROUPS/RANGE frame-bound arithmetic, apply_window_stage (the per-partition window driver), and
//! the value ordering primitives (key_cmp/value_cmp/family_rank).

use super::*;

/// Sort `rows` by the ORDER BY `order` keys (spec/design/grammar.md §10). The all-`C` fast path is a
/// stable `sort_by` over the value comparator; if ANY key carries a collation, the collation-aware
/// `sort_rows_collated` decorate-sorter runs instead (it can fail — an unmapped code point is 0A000).
/// A collated sort's decorations are transient operator state charged to `acct` (memory.md §6.8);
/// a rejected reservation is returned for the caller's cost-first check.
pub(crate) fn sort_rows(
    rows: &mut Vec<Row>,
    order: &[SortKey],
    acct: &crate::cost::QueryAccount,
    meter: &mut Meter,
) -> Result<()> {
    if order.iter().any(|SortKey { collation: c, .. }| c.is_some()) {
        return sort_rows_collated(rows, order, acct, meter);
    }
    // Every row the sort receives charges its keys (cost.md §3 "sort_key / hash_key").
    for row in rows.iter() {
        charge_sort_keys(meter, row, order)?;
    }
    rows.sort_by(|a, b| cmp_rows_by_order(a, b, order));
    Ok(())
}

/// Materialize the general-expression ORDER BY keys before the sort (spec/design/grammar.md §10): for
/// each row evaluate every `order_exprs[k]` and append the value, so its sort slot `final_width + k`
/// reads the appended column and the slot-based comparator stays unchanged — the exact mechanism a
/// non-column window key uses (window.md §5.1, `apply_window_stage`). Runs over every pre-sort row
/// (before `LIMIT`, since the sort needs them all); the per-row evaluation is metered like a
/// projection (an `operator_eval` per node, charged inside `eval`). A no-op — and zero added cost —
/// when `order_exprs` is empty (a column/ordinal-only ORDER BY, byte-identical to before).
pub(crate) fn materialize_order_exprs(
    rows: &mut [Row],
    order_exprs: &[RExpr],
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<()> {
    if order_exprs.is_empty() {
        return Ok(());
    }
    for row in rows.iter_mut() {
        let mut vals = Vec::with_capacity(order_exprs.len());
        for oe in order_exprs {
            let v = oe.eval(row, env, meter)?;
            meter.admit_value(&v)?; // an appended slot grows the buffered row (memory.md §5.1)
            vals.push(v);
        }
        row.extend(vals);
    }
    Ok(())
}

/// The integer count of a `ROWS`/`GROUPS` offset bound (widened to `i128` so the index arithmetic
/// cannot overflow). The offset is `Value::Int` by construction (resolve_int_bound).
pub(crate) fn offset_count(v: &Value) -> i128 {
    match v {
        Value::Int(k) => *k as i128,
        _ => unreachable!("ROWS/GROUPS offset is an integer count"),
    }
}

/// The sign of `v − (cur ∓ off)` for a `RANGE` value offset (window.md §6), computed in a wide
/// enough type to avoid overflow: integer keys compute the bound in `i128`; decimal keys use exact
/// decimal arithmetic; **float** keys widen to `f64` and compute the bound with the in-contract
/// correctly-rounded `+`/`-` kernel (float.md §5 — bit-identical cross-core), then compare with the
/// PG float total order (`total_cmp_f64`). The total order reproduces PG's `in_range` NaN handling
/// for free: a NaN current key makes the bound NaN (NaN ∓ finite = NaN), so a NaN row equals it and
/// any non-NaN row is below it, while a NaN row against a non-NaN bound sorts above — exactly PG's
/// "NaN sorts after non-NaN" rule. The offset is always finite (an int offset, or a decimal one that
/// would otherwise overflow already trapped at resolve), so `cur ∓ off` never produces NaN itself.
/// `subtract` chooses `cur − off` vs `cur + off`.
pub(crate) fn range_v_vs_bound(
    v: &Value,
    cur: &Value,
    off: &Value,
    subtract: bool,
) -> Result<std::cmp::Ordering> {
    match (cur, off) {
        (Value::Int(c), Value::Int(o)) => {
            let b = if subtract {
                *c as i128 - *o as i128
            } else {
                *c as i128 + *o as i128
            };
            let x = match v {
                Value::Int(x) => *x as i128,
                _ => unreachable!("RANGE integer-key value is Int"),
            };
            Ok(x.cmp(&b))
        }
        (Value::Decimal(c), Value::Decimal(o)) => {
            let b = if subtract { c.sub(o)? } else { c.add(o)? };
            Ok(value_cmp(v, &Value::Decimal(b)))
        }
        // Float key: widen to f64 (PG computes `in_range_float*_float8`'s sum in float8 even for an
        // f32 key) and compare in the float total order.
        (Value::Float32(_) | Value::Float64(_), Value::Float64(o)) => {
            let c = match cur {
                Value::Float32(c) => *c as f64,
                Value::Float64(c) => *c,
                _ => unreachable!(),
            };
            let x = match v {
                Value::Float32(x) => *x as f64,
                Value::Float64(x) => *x,
                _ => unreachable!("RANGE float-key value is a float"),
            };
            let b = if subtract { c - *o } else { c + *o };
            Ok(crate::value::total_cmp_f64(x, b))
        }
        _ => unreachable!("RANGE offset resolved to a matching numeric type"),
    }
}

/// The rows of one frame that `EXCLUDE` keeps ([`FrameCtx::kept_rows`]).
struct KeptRows {
    lo: usize,
    /// The excluded runs `[start, end)` inside the frame, in order; an empty one has `start >= end`.
    excluded: [(usize, usize); 2],
    count: usize,
}

impl KeptRows {
    /// The sorted position of the `n`th (from 1) kept row. The frame is not walked.
    fn at(&self, n: i64) -> Option<usize> {
        if n < 1 || n > self.count as i64 {
            return None;
        }
        let mut k = self.lo + (n as usize - 1);
        for (start, end) in self.excluded {
            if start < end && start <= k {
                k += end - start;
            }
        }
        Some(k)
    }
}

/// One partition's peer-group structure (window.md §3/§6), shared across every row's frame lookup.
/// Peers are rows equal on the window ORDER BY keys; `peer_start`/`peer_end` bracket each row's peer
/// group, `group_of` is its peer-group ordinal, and `group_spans` lists every group's `[start, end)`.
pub(crate) struct FrameCtx<'a> {
    ordered: &'a [usize],
    rows: &'a [Row],
    order: &'a [SortKey],
    np: usize,
    pub(crate) peer_start: Vec<usize>,
    pub(crate) peer_end: Vec<usize>,
    pub(crate) group_of: Vec<usize>,
    group_spans: Vec<(usize, usize)>,
}

impl<'a> FrameCtx<'a> {
    pub(crate) fn new(
        ordered: &'a [usize],
        rows: &'a [Row],
        order: &'a [SortKey],
        coll_keys: &'a [Vec<Option<Vec<u8>>>],
    ) -> Self {
        let np = ordered.len();
        let mut group_spans: Vec<(usize, usize)> = Vec::new();
        let mut s = 0usize;
        for pos in 1..np {
            if cmp_window_rows(ordered[pos], ordered[s], rows, order, coll_keys)
                != std::cmp::Ordering::Equal
            {
                group_spans.push((s, pos));
                s = pos;
            }
        }
        if np > 0 {
            group_spans.push((s, np));
        }
        let mut peer_start = vec![0usize; np];
        let mut peer_end = vec![0usize; np];
        let mut group_of = vec![0usize; np];
        for (gi, &(a, b)) in group_spans.iter().enumerate() {
            for p in a..b {
                peer_start[p] = a;
                peer_end[p] = b;
                group_of[p] = gi;
            }
        }
        FrameCtx {
            ordered,
            rows,
            order,
            np,
            peer_start,
            peer_end,
            group_of,
            group_spans,
        }
    }

    /// The `[lo, hi)` frame for the row at sorted position `pos` (window.md §6). `None` ⇒ the
    /// default frame (RANGE UNBOUNDED PRECEDING TO CURRENT ROW = `[0, peer_end)`).
    pub(crate) fn bounds(
        &self,
        pos: usize,
        frame: &Option<ResolvedFrame>,
    ) -> Result<(usize, usize)> {
        use crate::ast::FrameMode;
        match frame {
            None => Ok((0, self.peer_end[pos])),
            Some(f) => match f.mode {
                FrameMode::Rows => Ok(self.rows_bounds(pos, f)),
                FrameMode::Groups => Ok(self.groups_bounds(pos, f)),
                FrameMode::Range => self.range_bounds(pos, f),
            },
        }
    }

    /// Whether sorted position `k` is dropped from the current row `pos`'s frame by `EXCLUDE`
    /// (window.md §6): `CURRENT ROW` drops the row itself, `GROUP` its whole peer group, `TIES` the
    /// peers but not the row, `NO OTHERS` nothing. Exclusion removes only rows already in `[lo, hi)`.
    pub(crate) fn is_excluded(
        &self,
        pos: usize,
        k: usize,
        exclude: crate::ast::FrameExclusion,
    ) -> bool {
        use crate::ast::FrameExclusion;
        match exclude {
            FrameExclusion::NoOthers => false,
            FrameExclusion::CurrentRow => k == pos,
            FrameExclusion::Group => self.peer_start[pos] <= k && k < self.peer_end[pos],
            FrameExclusion::Ties => k != pos && self.peer_start[pos] <= k && k < self.peer_end[pos],
        }
    }

    /// The rows of `[lo, hi)` that `EXCLUDE` keeps for the row at `pos`.
    fn kept_rows(
        &self,
        pos: usize,
        (lo, hi): (usize, usize),
        exclude: crate::ast::FrameExclusion,
    ) -> KeptRows {
        use crate::ast::FrameExclusion;
        let (start, end) = (self.peer_start[pos], self.peer_end[pos]);
        let excluded = match exclude {
            FrameExclusion::NoOthers => [(0, 0), (0, 0)],
            FrameExclusion::CurrentRow => [(pos, pos + 1), (0, 0)],
            FrameExclusion::Group => [(start, end), (0, 0)],
            FrameExclusion::Ties => [(start, pos), (pos + 1, end)],
        };
        let excluded = excluded.map(|(start, end)| (start.max(lo), end.min(hi)));
        let gone: usize = excluded
            .iter()
            .map(|(start, end)| end.saturating_sub(*start))
            .sum();
        KeptRows {
            lo,
            excluded,
            count: hi.saturating_sub(lo) - gone,
        }
    }

    /// ROWS: physical row offsets in the partition sequence; bounds clamp to `[0, np]`.
    pub(crate) fn rows_bounds(&self, pos: usize, f: &ResolvedFrame) -> (usize, usize) {
        let p = pos as i128;
        let n = self.np as i128;
        let lo = match &f.start {
            ResolvedBound::UnboundedPreceding => 0,
            ResolvedBound::Preceding(k) => p - offset_count(k),
            ResolvedBound::CurrentRow => p,
            ResolvedBound::Following(k) => p + offset_count(k),
            ResolvedBound::UnboundedFollowing => n,
        };
        let hi = match &f.end {
            ResolvedBound::UnboundedPreceding => 0,
            ResolvedBound::Preceding(k) => p - offset_count(k) + 1,
            ResolvedBound::CurrentRow => p + 1,
            ResolvedBound::Following(k) => p + offset_count(k) + 1,
            ResolvedBound::UnboundedFollowing => n,
        };
        let lo = lo.clamp(0, n) as usize;
        let hi = hi.clamp(0, n) as usize;
        (lo, hi.max(lo))
    }

    /// GROUPS: peer-group offsets — a bound `g PRECEDING`/`FOLLOWING` lands on the `cg ∓ g`-th peer
    /// group's start (a start bound) or end (an end bound); a group index below 0 clamps to the
    /// partition start, at or above the group count to the partition end.
    pub(crate) fn groups_bounds(&self, pos: usize, f: &ResolvedFrame) -> (usize, usize) {
        let cg = self.group_of[pos] as i128;
        let g = self.group_spans.len() as i128;
        let np = self.np;
        let start_at = |j: i128| -> usize {
            if j < 0 {
                0
            } else if j >= g {
                np
            } else {
                self.group_spans[j as usize].0
            }
        };
        let end_at = |j: i128| -> usize {
            if j < 0 {
                0
            } else if j >= g {
                np
            } else {
                self.group_spans[j as usize].1
            }
        };
        let lo = match &f.start {
            ResolvedBound::UnboundedPreceding => 0,
            ResolvedBound::Preceding(k) => start_at(cg - offset_count(k)),
            ResolvedBound::CurrentRow => start_at(cg),
            ResolvedBound::Following(k) => start_at(cg + offset_count(k)),
            ResolvedBound::UnboundedFollowing => np,
        };
        let hi = match &f.end {
            ResolvedBound::UnboundedPreceding => 0,
            ResolvedBound::Preceding(k) => end_at(cg - offset_count(k)),
            ResolvedBound::CurrentRow => end_at(cg),
            ResolvedBound::Following(k) => end_at(cg + offset_count(k)),
            ResolvedBound::UnboundedFollowing => np,
        };
        (lo, hi.max(lo))
    }

    /// RANGE: logical offsets on the single ordering-key value (window.md §6). A bound with no
    /// offset (UNBOUNDED / CURRENT ROW) is peer/edge based and needs no key arithmetic. With a
    /// value offset, the frame spans the rows whose key is within the offset of the current key;
    /// a NULL current key has only its NULL peers (offset bounds collapse to the peer group, the
    /// PG rule), while UNBOUNDED bounds still reach the partition edge.
    pub(crate) fn range_bounds(&self, pos: usize, f: &ResolvedFrame) -> Result<(usize, usize)> {
        let np = self.np;
        let start_off = matches!(
            f.start,
            ResolvedBound::Preceding(_) | ResolvedBound::Following(_)
        );
        let end_off = matches!(
            f.end,
            ResolvedBound::Preceding(_) | ResolvedBound::Following(_)
        );
        if !start_off && !end_off {
            // Only UNBOUNDED / CURRENT ROW — peer/edge based (any number of ORDER BY keys).
            let lo = match &f.start {
                ResolvedBound::UnboundedPreceding => 0,
                _ => self.peer_start[pos], // CurrentRow
            };
            let hi = match &f.end {
                ResolvedBound::UnboundedFollowing => np,
                _ => self.peer_end[pos], // CurrentRow
            };
            return Ok((lo, hi.max(lo)));
        }
        // Offset present ⇒ exactly one ORDER BY key (validated at resolve).
        let SortKey {
            col,
            descending: desc,
            nulls_first,
            ..
        } = self.order[0];
        let cur = &self.rows[self.ordered[pos]][col];
        if matches!(cur, Value::Null) {
            let lo = match &f.start {
                ResolvedBound::UnboundedPreceding => 0,
                _ => self.peer_start[pos],
            };
            let hi = match &f.end {
                ResolvedBound::UnboundedFollowing => np,
                _ => self.peer_end[pos],
            };
            return Ok((lo, hi.max(lo)));
        }
        let lo = match &f.start {
            ResolvedBound::UnboundedPreceding => 0,
            ResolvedBound::CurrentRow => self.peer_start[pos],
            ResolvedBound::Preceding(off) => {
                self.range_start(col, cur, off, true, desc, nulls_first)?
            }
            ResolvedBound::Following(off) => {
                self.range_start(col, cur, off, false, desc, nulls_first)?
            }
            ResolvedBound::UnboundedFollowing => np,
        };
        let hi = match &f.end {
            ResolvedBound::UnboundedFollowing => np,
            ResolvedBound::CurrentRow => self.peer_end[pos],
            ResolvedBound::Preceding(off) => {
                self.range_end(col, cur, off, true, desc, nulls_first, lo)?
            }
            ResolvedBound::Following(off) => {
                self.range_end(col, cur, off, false, desc, nulls_first, lo)?
            }
            ResolvedBound::UnboundedPreceding => 0,
        };
        Ok((lo, hi.max(lo)))
    }

    /// The first sorted position whose key satisfies a RANGE start bound for a non-NULL current
    /// row — PostgreSQL's `update_frameheadpos` (nodeWindowAgg.c), window.md §6. A NULL key never
    /// satisfies the value test; its position is fixed by NULL placement instead: with NULLS FIRST
    /// the leading NULLs sort BEFORE every bound (the head skips them), with NULLS LAST the trailing
    /// NULLs sort AFTER every bound, so a start that overshoots every non-NULL key stops AT the
    /// first NULL row (not the partition end — an UNBOUNDED FOLLOWING end then still frames the
    /// NULLs). `subtract = is_preceding XOR descending` chooses the bound side.
    pub(crate) fn range_start(
        &self,
        col: usize,
        cur: &Value,
        off: &Value,
        is_preceding: bool,
        desc: bool,
        nulls_first: bool,
    ) -> Result<usize> {
        let subtract = is_preceding != desc;
        for i in 0..self.np {
            let v = &self.rows[self.ordered[i]][col];
            if matches!(v, Value::Null) {
                if nulls_first {
                    continue;
                }
                return Ok(i);
            }
            let ord = range_v_vs_bound(v, cur, off, subtract)?;
            // ascending frame: v ≥ bound; descending frame: v ≤ bound.
            let include = if desc {
                ord != std::cmp::Ordering::Greater
            } else {
                ord != std::cmp::Ordering::Less
            };
            if include {
                return Ok(i);
            }
        }
        Ok(self.np)
    }

    /// The exclusive end of a RANGE end bound for a non-NULL current row, scanning forward from
    /// `lo` while the key stays in frame (the in-frame keys form a contiguous run over the sorted
    /// partition) — PostgreSQL's `update_frametailpos`. NULL placement decides a NULL key: leading
    /// NULLs (NULLS FIRST) are within every end bound, trailing NULLs (NULLS LAST) are beyond every
    /// one.
    pub(crate) fn range_end(
        &self,
        col: usize,
        cur: &Value,
        off: &Value,
        is_preceding: bool,
        desc: bool,
        nulls_first: bool,
        lo: usize,
    ) -> Result<usize> {
        let subtract = is_preceding != desc;
        let mut hi = lo;
        for i in lo..self.np {
            let v = &self.rows[self.ordered[i]][col];
            if matches!(v, Value::Null) {
                if nulls_first {
                    hi = i + 1;
                    continue;
                }
                break;
            }
            let ord = range_v_vs_bound(v, cur, off, subtract)?;
            // ascending frame: v ≤ bound; descending frame: v ≥ bound.
            let include = if desc {
                ord != std::cmp::Ordering::Less
            } else {
                ord != std::cmp::Ordering::Greater
            };
            if include {
                hi = i + 1;
            } else {
                break;
            }
        }
        Ok(hi)
    }
}

/// Group window specs that share an identical PARTITION BY + ORDER BY (column slots + direction /
/// NULLS / collation), returning the spec indices per group. One partition + per-partition sort
/// then serves every spec in a group (window.md §5.2 — the shared partition/sort pass). Grouping is
/// stable and the per-spec slot mapping is preserved (each spec still writes its result column in
/// spec order), so the optimization is purely a wall-clock win — the cost is unchanged (§8).
pub(crate) fn group_window_specs(specs: &[WindowSpec]) -> Vec<Vec<usize>> {
    let mut groups: Vec<Vec<usize>> = Vec::new();
    'spec: for (i, spec) in specs.iter().enumerate() {
        for g in groups.iter_mut() {
            let rep = &specs[g[0]];
            if rep.partition == spec.partition && rep.order == spec.order {
                g.push(i);
                continue 'spec;
            }
        }
        groups.push(vec![i]);
    }
    groups
}

/// Precompute each row's collated UCA sort-key bytes for `order`'s collated slots (window.md §3/§5),
/// indexed in parallel with `rows`, so the partition sort AND peer determination (ranking, frame
/// peer groups) honor the collation identically. Built once per group (the decorate pattern); an
/// unmapped code point fails 0A000 at this deterministic per-row point. Empty when no key is
/// collated, and the comparator stays on raw bytes.
///
/// Each row's keys are transient operator state (memory.md §6.8): reserved on `charge` as they are
/// built and held until the window stage completes.
pub(crate) fn window_coll_keys(
    rows: &[Row],
    order: &[SortKey],
    charge: &mut crate::cost::StateCharge,
    meter: &mut Meter,
) -> Result<Vec<Vec<Option<Vec<u8>>>>> {
    if !order.iter().any(|SortKey { collation: c, .. }| c.is_some()) {
        for row in rows.iter() {
            charge_sort_keys(meter, row, order)?;
        }
        return Ok(Vec::new());
    }
    let mut all = Vec::with_capacity(rows.len());
    for row in rows.iter() {
        let mut keys = Vec::new();
        for SortKey {
            col: idx,
            collation: coll,
            ..
        } in order
        {
            // Each key is charged as the sort receives the row, just before its decoration.
            charge_sort_key(meter, &row[*idx], coll.as_deref())?;
            if let Some(c) = coll {
                // NULL (a collated slot is text / text[]) is `None` — handled by NULL placement.
                keys.push(collation_sort_key(c, &row[*idx])?);
            }
        }
        if charge.active() {
            charge.reserve(meter, crate::memsize::sort_key_bytes(&keys))?;
        }
        all.push(keys);
    }
    Ok(all)
}

/// The WINDOW stage (spec/design/window.md §5.2): for each window function, partition the rows,
/// sort each partition by the window ORDER BY (stable → PK tie-break, as `rows` arrives in PK scan
/// order), compute the per-row result, and APPEND it to every row (so window result `i` lands at
/// flat slot `input_width + i`, where the projection reads it). The partition + sort are unmetered
/// (like ORDER BY / GROUP BY); each computed result charges `window_result` and guards the ceiling.
/// S0: `row_number()` only; partitions bucket value-canonically via an insertion-ordered list, so
/// no hash-map iteration order leaks (CLAUDE.md §8/§10).
///
/// The frame-sensitive plans (aggregate windows, first/last/nth_value) use a `FrameCtx`, which
/// precomputes the partition's peer-group structure once and maps each row to its `[lo, hi)` frame.
/// spec/design/window.md §6.
pub(crate) fn apply_window_stage(
    rows: &mut [Row],
    specs: &[WindowSpec],
    window_keys: &[RExpr],
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<()> {
    let n = rows.len();
    if n == 0 {
        return Ok(());
    }
    // Materialize the non-column PARTITION BY / ORDER BY key expressions (window.md §5.1): evaluate
    // each against the row and append it, so a materialized key's slot `input_width + k` reads the
    // appended column and the partition / sort / frame machinery below (all slot-based) is unchanged.
    // The window results are appended AFTER these, so a result slot is `input_width + window_keys.len()
    // + w` (the rebased projection slot). Empty for a column-only window — no appended columns, the
    // result slot stays `input_width + w`, byte-identical to before. The key evaluation is metered
    // like any expression (operator_eval per node): new, deterministic, cross-core-identical work that
    // exists only for an expression key (a bare-column key is not in `window_keys`).
    if !window_keys.is_empty() {
        for row in rows.iter_mut() {
            let mut kv = Vec::with_capacity(window_keys.len());
            for ke in window_keys {
                let v = ke.eval(row, env, meter)?;
                meter.admit_value(&v)?; // an appended slot grows the buffered row (memory.md §5.1)
                kv.push(v);
            }
            row.extend(kv);
        }
    }
    // The shared partition/sort pass (window.md §5.2): specs that share an identical PARTITION BY +
    // ORDER BY are partitioned and sorted ONCE (the expensive step), then each computes its own
    // results over the shared sorted partitions. Each group charges every row's partition keys, then
    // every row's order keys (cost.md §3 "sort_key / hash_key"); the probes and comparisons are
    // unmetered, so sharing saves those charges and wall-clock without changing the rows.
    let groups = group_window_specs(specs);
    let mut spec_group = vec![0usize; specs.len()];
    let mut group_cache: Vec<(Vec<Vec<usize>>, Vec<Vec<Option<Vec<u8>>>>)> =
        Vec::with_capacity(groups.len());
    // The partition tables are operator state (memory.md §6.2): one entry per partition, held until
    // the window stage completes.
    let mut part_charge = meter.state_charge();
    for (gi, group) in groups.iter().enumerate() {
        let rep = &specs[group[0]];
        for &si in group {
            spec_group[si] = gi;
        }
        // Partition the row indices by the partition-key values. The index holds partition
        // positions and compares a row's key slots in place against the partition's first row; it
        // is never iterated, so output comes from the insertion-ordered `partitions` (no hash-order
        // leak).
        let mut index = RowIndex::default();
        let mut partitions: Vec<Vec<usize>> = Vec::new();
        for (i, row) in rows.iter().enumerate() {
            let key = || rep.partition.iter().map(|&p| &row[p]);
            charge_hash_keys(meter, key())?;
            let hash = index.hash(key());
            let found = index.find(hash, |at| {
                let first = &rows[partitions[at][0]];
                rep.partition.iter().all(|&p| first[p] == row[p])
            });
            let pi = match found {
                Some(p) => p,
                None => {
                    if part_charge.active() {
                        part_charge
                            .reserve(meter, crate::memsize::entry_bytes_at(row, &rep.partition))?;
                    }
                    let p = partitions.len();
                    index.insert(hash, p);
                    partitions.push(Vec::new());
                    p
                }
            };
            partitions[pi].push(i);
        }
        // Collated UCA sort-key bytes for the shared order's collated slots (window.md §3/§5), built
        // once per group; an unmapped code point fails 0A000 here. Empty when no key is collated.
        let coll_keys = window_coll_keys(rows, &rep.order, &mut part_charge, meter)?;
        // Sort each partition by the shared window ORDER BY. `slice::sort_by` is stable, so a full
        // tie keeps ascending original index = PK scan order (the §3 PK tie-break).
        for part in &mut partitions {
            if !rep.order.is_empty() {
                part.sort_by(|&a, &b| cmp_window_rows(a, b, rows, &rep.order, &coll_keys));
            }
        }
        group_cache.push((partitions, coll_keys));
    }
    for (si, spec) in specs.iter().enumerate() {
        // Reuse this spec's group's shared sorted partitions + collation keys (computed once above).
        // `ordered` is cloned per partition (a cheap index vector; the costly sort is shared) and
        // `coll_keys` per spec, so the per-plan computation below reads them by value, unchanged.
        let (sorted_partitions, coll_keys) = &group_cache[spec_group[si]];
        let coll_keys = coll_keys.clone();
        let mut results: Vec<Value> = vec![Value::Null; n];
        for ordered in sorted_partitions.iter().cloned() {
            match spec.plan {
                // A host window function (host_window.rs): its kernel, once per row, reads the
                // partition through its window accessor.
                WindowPlan::HostWindow => {
                    run_host_window(spec, rows, &ordered, &coll_keys, &mut results, env, meter)?;
                }
                WindowPlan::RowNumber => {
                    for (pos, &ri) in ordered.iter().enumerate() {
                        meter.checkpoint()?; // enforce the cost ceiling per result (CLAUDE.md §13)
                        meter.charge(COSTS.window_result);
                        results[ri] = Value::Int(pos as i64 + 1);
                    }
                }
                // Peer-aware ranking (window.md §3/§4): peers are rows EQUAL on the window ORDER BY
                // keys only (the PK tie-break sequences peers but does not split a peer group). A
                // single pass identifies peer-group spans [start, end) over the sorted partition; an
                // empty ORDER BY makes the whole partition one peer group. From each row's span:
                // rank = start+1, dense_rank = group ordinal, percent_rank = start/(N-1) (0 if N=1),
                // cume_dist = end/N. The ratios are f64 (PG's float8, window.md §4): one IEEE
                // correctly-rounded division of small integers that convert exactly to binary64, so
                // the value is bit-identical across cores and to PG (the in-contract kernel, float.md §5).
                WindowPlan::Rank
                | WindowPlan::DenseRank
                | WindowPlan::PercentRank
                | WindowPlan::CumeDist => {
                    let np = ordered.len();
                    let mut groups: Vec<(usize, usize)> = Vec::new(); // peer-group spans [start, end)
                    let mut s = 0usize;
                    for pos in 1..np {
                        if cmp_window_rows(ordered[pos], ordered[s], rows, &spec.order, &coll_keys)
                            != std::cmp::Ordering::Equal
                        {
                            groups.push((s, pos));
                            s = pos;
                        }
                    }
                    if np > 0 {
                        groups.push((s, np));
                    }
                    for (gi, &(start, end)) in groups.iter().enumerate() {
                        for &ri in &ordered[start..end] {
                            meter.checkpoint()?;
                            meter.charge(COSTS.window_result);
                            results[ri] = match spec.plan {
                                WindowPlan::Rank => Value::Int(start as i64 + 1),
                                WindowPlan::DenseRank => Value::Int(gi as i64 + 1),
                                WindowPlan::PercentRank => {
                                    if np <= 1 {
                                        Value::Float64(0.0)
                                    } else {
                                        Value::Float64(start as f64 / (np - 1) as f64)
                                    }
                                }
                                // cume_dist: rows through the current peer group / N.
                                _ => Value::Float64(end as f64 / np as f64),
                            };
                        }
                    }
                }
                // ntile(n): distribute the partition into n ranked buckets, larger buckets first
                // (window.md §4). n is evaluated once (the first sorted row); NULL n → NULL for all;
                // n ≤ 0 → 22014. Position-based: bucket boundaries are by sorted position, not peers.
                WindowPlan::Ntile => {
                    let np = ordered.len();
                    match spec.args[0].eval(&rows[ordered[0]], env, meter)? {
                        // NULL bucket count → NULL for every row (PG).
                        Value::Null => {
                            for &ri in &ordered {
                                meter.checkpoint()?;
                                meter.charge(COSTS.window_result);
                                results[ri] = Value::Null;
                            }
                        }
                        Value::Int(nbuckets) => {
                            if nbuckets <= 0 {
                                return Err(EngineError::new(
                                    SqlState::InvalidArgumentForNtile,
                                    "argument of ntile must be greater than zero",
                                ));
                            }
                            let nbuckets = nbuckets as usize;
                            let base = np / nbuckets; // floor rows per bucket
                            let rem = np % nbuckets; // the first `rem` buckets get one extra row
                            let big = rem * (base + 1); // rows in the larger (base+1) buckets
                            for (pos, &ri) in ordered.iter().enumerate() {
                                meter.checkpoint()?;
                                meter.charge(COSTS.window_result);
                                // Larger buckets first: positions [0, big) → (base+1)-sized buckets,
                                // the rest → base-sized buckets. `base` is 0 only when nbuckets > np,
                                // and then every pos < big so the else branch never divides by 0.
                                let bucket = if pos < big {
                                    pos / (base + 1) + 1
                                } else {
                                    rem + (pos - big) / base + 1
                                };
                                results[ri] = Value::Int(bucket as i64);
                            }
                        }
                        _ => unreachable!("ntile argument resolved to integer"),
                    }
                }
                // lag/lead (window.md §4): the value `offset` positions back (lag) / forward (lead)
                // in the partition, else the default (or NULL). Frame-insensitive — offset is by
                // sorted position. The value is evaluated for every row; the offset for each current
                // row over that row (NULL → NULL, not the default); the default for each row that
                // uses it.
                WindowPlan::Lag | WindowPlan::Lead => {
                    let np = ordered.len();
                    // The partition's operand cache is transient operator state (memory.md §6.8),
                    // released once the partition's results are computed.
                    let mut cache = meter.state_charge();
                    let mut vals: Vec<Value> = Vec::with_capacity(np);
                    for &ri in &ordered {
                        let v = spec.args[0].eval(&rows[ri], env, meter)?;
                        if cache.active() {
                            cache.reserve(meter, crate::memsize::value_bytes(&v))?;
                        }
                        vals.push(v);
                    }
                    let lead = matches!(spec.plan, WindowPlan::Lead);
                    for (pos, &ri) in ordered.iter().enumerate() {
                        meter.checkpoint()?;
                        meter.charge(COSTS.window_result);
                        let offset = match spec.args.get(1) {
                            None => Some(1),
                            Some(e) => match e.eval(&rows[ri], env, meter)? {
                                Value::Null => None,
                                Value::Int(o) => Some(o),
                                _ => unreachable!("lag/lead offset resolved to integer"),
                            },
                        };
                        results[ri] = match offset {
                            None => Value::Null,
                            Some(o) => {
                                // An offset past the i64 range of positions is out of the partition.
                                let target = if lead {
                                    (pos as i64).checked_add(o)
                                } else {
                                    (pos as i64).checked_sub(o)
                                };
                                match target {
                                    Some(t) if t >= 0 && (t as usize) < np => {
                                        vals[t as usize].clone()
                                    }
                                    _ => match spec.args.get(2) {
                                        Some(d) => d.eval(&rows[ri], env, meter)?,
                                        None => Value::Null,
                                    },
                                }
                            }
                        };
                    }
                    cache.release_all();
                }
                // An aggregate over the default frame (window.md §6): RANGE UNBOUNDED PRECEDING TO
                // CURRENT ROW with a window ORDER BY (a RUNNING aggregate — CURRENT ROW spans the
                // current peer group), or the WHOLE partition with no ORDER BY. Both reduce to the
                // same shape: fold rows in sorted order, snapshotting the running `Acc` at each
                // peer-group boundary (no ORDER BY → one peer group → one whole-partition value).
                WindowPlan::Agg(aggplan) => {
                    let np = ordered.len();
                    let has_operand = !spec.args.is_empty(); // COUNT(*) has no operand
                    let opval = |k: usize, m: &mut Meter| -> Result<Value> {
                        if has_operand {
                            spec.args[0].eval(&rows[ordered[k]], env, m)
                        } else {
                            Ok(Value::Null)
                        }
                    };
                    // FILTER (WHERE cond): a frame row whose filter is not TRUE does not fold into the
                    // window aggregate (aggregates.md §20). Evaluated per visited frame row (charging
                    // its operator_evals); `None` keeps every row. A FILTER forces the naive re-fold
                    // path for explicit frames (a filtered row cannot be cleanly un-folded).
                    let filter_pass = |k: usize, m: &mut Meter| -> Result<bool> {
                        match &spec.filter {
                            Some(f) => Ok(f.eval(&rows[ordered[k]], env, m)?.is_true()),
                            None => Ok(true),
                        }
                    };
                    // A host aggregate's context reads the statement's session (Go's
                    // `bindHostSession`).
                    let sess = Some(AggSession {
                        exec: env.exec,
                        rng: env.rng,
                    });
                    if spec.frame.is_none() {
                        // DEFAULT frame: a single running pass, snapshotting the accumulator at each
                        // peer-group boundary (window.md §6) — O(n).
                        let mut groups: Vec<(usize, usize)> = Vec::new();
                        let mut s = 0usize;
                        for pos in 1..np {
                            if cmp_window_rows(
                                ordered[pos],
                                ordered[s],
                                rows,
                                &spec.order,
                                &coll_keys,
                            ) != std::cmp::Ordering::Equal
                            {
                                groups.push((s, pos));
                                s = pos;
                            }
                        }
                        if np > 0 {
                            groups.push((s, np));
                        }
                        let mut acc = Acc::with_context(
                            aggplan,
                            spec.agg_collation.clone(),
                            &spec.agg_json_tys,
                            spec.agg_host.as_ref(),
                            &env.exec.session.time_zone,
                        );
                        // What the running accumulator retains (memory.md §6.3), returned at the end
                        // of the partition's pass.
                        let mut acc_charge = 0i64;
                        for &(start, end) in &groups {
                            for k in start..end {
                                meter.charge(COSTS.window_frame_step);
                                if !filter_pass(k, meter)? {
                                    continue; // FILTER excludes this row from the running fold
                                }
                                let v = opval(k, meter)?;
                                acc.fold_charged_in(v, meter, &mut acc_charge, sess)?;
                            }
                            let out = acc.clone().finalize_in(Some(&mut *meter), sess)?;
                            for &ri in &ordered[start..end] {
                                meter.checkpoint()?;
                                meter.charge(COSTS.window_result);
                                results[ri] = out.clone();
                            }
                        }
                        meter.release_query(acc_charge);
                    } else {
                        // EXPLICIT frame (window.md §5.2/§6). The sorted partition makes the frame
                        // bounds [lo, hi) monotonic non-decreasing in `pos`, so a NO-EXCLUDE
                        // aggregate CARRIES one accumulator across rows rather than re-folding each
                        // frame from scratch (the sliding-window optimization):
                        //   • an EXPANDING frame (start UNBOUNDED PRECEDING ⇒ lo ≡ 0) folds each
                        //     entering row once as `hi` advances — byte-identical for EVERY
                        //     aggregate, since the fold order is the sorted-prefix order the naive
                        //     path uses (overflow traps / canonical float fold / decimal scale all
                        //     match) — O(n);
                        //   • a MOVING frame additionally UN-folds the rows leaving on the left, but
                        //     only for the exactly-invertible COUNT / COUNT(*) — O(n);
                        //   • a MOVING frame over SUM/AVG/MIN/MAX/float (not safely invertible) and
                        //     ANY frame with EXCLUDE re-fold from scratch (the naive O(partition²)).
                        // `window_frame_step` is charged per folded AND per un-folded row, so it only
                        // LOWERS; each row's operand is evaluated at most once (cached in `vals`), so
                        // `operator_eval` never rises.
                        let ctx = FrameCtx::new(&ordered, rows, &spec.order, &coll_keys);
                        let exclude = spec
                            .frame
                            .as_ref()
                            .map_or(crate::ast::FrameExclusion::NoOthers, |f| f.exclude);
                        let mut vals: Vec<Option<Value>> = vec![None; np];
                        // The cached operands are transient operator state (memory.md §6.8): each
                        // reserves its value_bytes when first cached, all released at the end of the
                        // partition.
                        let mut cache = meter.state_charge();
                        let mut eval_at = |k: usize,
                                           m: &mut Meter,
                                           vals: &mut Vec<Option<Value>>|
                         -> Result<Value> {
                            if !has_operand {
                                return Ok(Value::Null);
                            }
                            if vals[k].is_none() {
                                let v = spec.args[0].eval(&rows[ordered[k]], env, m)?;
                                if cache.active() {
                                    cache.reserve(m, crate::memsize::value_bytes(&v))?;
                                }
                                vals[k] = Some(v);
                            }
                            Ok(vals[k].as_ref().unwrap().clone())
                        };
                        if exclude != crate::ast::FrameExclusion::NoOthers || spec.filter.is_some()
                        {
                            // EXCLUDE or FILTER breaks the clean add/remove model → naive per-row
                            // re-fold (the dropped rows are neither metered nor counted), over the
                            // cached operand. A FILTER additionally skips a non-TRUE frame row.
                            for pos in 0..np {
                                let (lo, hi) = ctx.bounds(pos, &spec.frame)?;
                                let mut acc = Acc::with_context(
                                    aggplan,
                                    spec.agg_collation.clone(),
                                    &spec.agg_json_tys,
                                    spec.agg_host.as_ref(),
                                    &env.exec.session.time_zone,
                                );
                                let mut acc_charge = 0i64;
                                for k in lo..hi {
                                    if ctx.is_excluded(pos, k, exclude) {
                                        continue;
                                    }
                                    meter.charge(COSTS.window_frame_step);
                                    if !filter_pass(k, meter)? {
                                        continue;
                                    }
                                    let v = eval_at(k, meter, &mut vals)?;
                                    acc.fold_charged_in(v, meter, &mut acc_charge, sess)?;
                                }
                                meter.checkpoint()?;
                                meter.charge(COSTS.window_result);
                                results[ordered[pos]] = acc.finalize_in(Some(&mut *meter), sess)?;
                                meter.release_query(acc_charge);
                            }
                        } else {
                            // SLIDING (monotone carry). `removable` aggregates un-fold the left edge;
                            // the rest rebuild when `lo` advances (an expanding frame never advances
                            // `lo`, so it only ever adds — the universal byte-identical case).
                            // A host aggregate's moving implementation removes a leaving row
                            // with its inverse transition (resolve_agg.rs `moving_safe` picked it).
                            let host_moving = aggplan == AggPlan::Host
                                && spec.agg_host.as_ref().is_some_and(|h| h.agg.is_moving);
                            let removable = matches!(aggplan, AggPlan::CountStar | AggPlan::Count)
                                || host_moving;
                            let mut acc = Acc::with_context(
                                aggplan,
                                spec.agg_collation.clone(),
                                &spec.agg_json_tys,
                                spec.agg_host.as_ref(),
                                &env.exec.session.time_zone,
                            );
                            let mut acc_charge = 0i64;
                            let mut cur_lo = 0usize;
                            let mut cur_hi = 0usize;
                            for pos in 0..np {
                                let (lo, hi) = ctx.bounds(pos, &spec.frame)?;
                                // Left edge advanced over a non-invertible aggregate ⇒ rebuild.
                                // The carry assumes monotone bounds (window.md §6); a frame that
                                // moved backwards on either edge is rebuilt rather than carried, so
                                // a stale accumulator can never leak into a result.
                                let mut rebuild =
                                    (!removable && lo > cur_lo) || lo < cur_lo || hi < cur_hi;
                                if !rebuild {
                                    // Un-fold rows leaving on the left (invertible only; empty when
                                    // `lo == cur_lo`) …
                                    let rem_hi = lo.min(cur_hi);
                                    for k in cur_lo..rem_hi {
                                        meter.charge(COSTS.window_frame_step);
                                        let v = eval_at(k, meter, &mut vals)?;
                                        if !host_moving {
                                            acc.unfold(v, meter)?;
                                            continue;
                                        }
                                        if !acc.unfold_host(v, meter, &mut acc_charge, sess)? {
                                            // The inverse could not remove the row (it returned
                                            // NULL): refold the frame, as PostgreSQL restarts the
                                            // aggregate.
                                            rebuild = true;
                                            break;
                                        }
                                    }
                                }
                                if rebuild {
                                    acc = Acc::with_context(
                                        aggplan,
                                        spec.agg_collation.clone(),
                                        &spec.agg_json_tys,
                                        spec.agg_host.as_ref(),
                                        &env.exec.session.time_zone,
                                    );
                                    meter.release_query(acc_charge);
                                    acc_charge = 0;
                                    for k in lo..hi {
                                        meter.charge(COSTS.window_frame_step);
                                        let v = eval_at(k, meter, &mut vals)?;
                                        acc.fold_charged_in(v, meter, &mut acc_charge, sess)?;
                                    }
                                } else {
                                    // … and fold rows entering on the right.
                                    let add_lo = cur_hi.max(lo);
                                    for k in add_lo..hi {
                                        meter.charge(COSTS.window_frame_step);
                                        let v = eval_at(k, meter, &mut vals)?;
                                        acc.fold_charged_in(v, meter, &mut acc_charge, sess)?;
                                    }
                                }
                                cur_lo = lo;
                                cur_hi = hi;
                                meter.checkpoint()?;
                                meter.charge(COSTS.window_result);
                                results[ordered[pos]] =
                                    acc.clone().finalize_in(Some(&mut *meter), sess)?;
                            }
                            meter.release_query(acc_charge);
                        }
                        drop(eval_at);
                        cache.release_all();
                    }
                }
                // Frame-sensitive value pickers (S4, window.md §4): first/last/nth row of the frame.
                WindowPlan::FirstValue | WindowPlan::LastValue | WindowPlan::NthValue => {
                    let np = ordered.len();
                    // The value expression, evaluated once per row (sorted order) — the partition's
                    // operand cache, transient operator state (memory.md §6.8).
                    let mut cache = meter.state_charge();
                    let mut vals: Vec<Value> = Vec::with_capacity(np);
                    for &ri in &ordered {
                        let v = spec.args[0].eval(&rows[ri], env, meter)?;
                        if cache.active() {
                            cache.reserve(meter, crate::memsize::value_bytes(&v))?;
                        }
                        vals.push(v);
                    }
                    let ctx = FrameCtx::new(&ordered, rows, &spec.order, &coll_keys);
                    let exclude = spec
                        .frame
                        .as_ref()
                        .map_or(crate::ast::FrameExclusion::NoOthers, |f| f.exclude);
                    for pos in 0..np {
                        meter.checkpoint()?;
                        meter.charge(COSTS.window_result);
                        // nth_value's position, evaluated over the current row: NULL → NULL; < 1 →
                        // 22016.
                        let nth = if matches!(spec.plan, WindowPlan::NthValue) {
                            match spec.args[1].eval(&rows[ordered[pos]], env, meter)? {
                                Value::Null => None,
                                Value::Int(n) if n >= 1 => Some(n),
                                Value::Int(_) => {
                                    return Err(EngineError::new(
                                        SqlState::InvalidArgumentForNthValue,
                                        "argument of nth_value must be greater than zero",
                                    ));
                                }
                                _ => unreachable!("nth_value position resolved to integer"),
                            }
                        } else {
                            None
                        };
                        let (lo, hi) = ctx.bounds(pos, &spec.frame)?;
                        // first/last/nth pick over the frame's NON-excluded rows (window.md §6), found
                        // by position: NULL if fewer than n survive (or a NULL n).
                        let kept = ctx.kept_rows(pos, (lo, hi), exclude);
                        let nth = match spec.plan {
                            WindowPlan::FirstValue => Some(1),
                            WindowPlan::LastValue => Some(kept.count as i64),
                            _ => nth,
                        };
                        results[ordered[pos]] = nth
                            .and_then(|n| kept.at(n))
                            .map_or(Value::Null, |k| vals[k].clone());
                    }
                    cache.release_all();
                }
            }
        }
        for (i, row) in rows.iter_mut().enumerate() {
            let v = std::mem::replace(&mut results[i], Value::Null);
            meter.admit_value(&v)?; // each appended window result (memory.md §5.1)
            row.push(v);
        }
    }
    part_charge.release_all();
    Ok(())
}

/// Compare two rows by the (all-`C`) ORDER BY keys — the first non-equal key decides; a full tie is
/// Equal (the stable sort then keeps input order). Only used when no key is collated.
/// `DISTINCT ON` (spec/design/grammar.md §11.1): keep the first row of each run of sorted rows whose
/// leading dedup `keys` compare equal — NULL-safe sort equality; every jed collation is deterministic,
/// so collation-equal text is identical text and the value comparator decides. Unmetered, like the
/// sort it follows. `dropped` sees each discarded row, so its query-memory charge can be released.
pub(crate) fn dedup_sorted_runs(
    rows: Vec<Row>,
    keys: &[SortKey],
    mut dropped: impl FnMut(&Row),
) -> Vec<Row> {
    let mut out: Vec<Row> = Vec::with_capacity(rows.len());
    for row in rows {
        if let Some(prev) = out.last()
            && cmp_rows_by_order(prev, &row, keys) == std::cmp::Ordering::Equal
        {
            dropped(&row);
            continue;
        }
        out.push(row);
    }
    out
}

/// A streaming scan's dedup state: the `DISTINCT` set of projected rows, and `DISTINCT ON`'s last
/// kept key over an input that already arrives in its sort order (planner.md §4).
pub(crate) struct StreamDedup {
    pub(crate) seen: crate::spill_buffer::SeenRows,
    on_prev: Option<Vec<Value>>,
}

impl StreamDedup {
    pub(crate) fn new(seen: crate::spill_buffer::SeenRows) -> Self {
        Self {
            seen,
            on_prev: None,
        }
    }

    /// Whether `row` starts a new run of the `DISTINCT ON` key `keys` — the compare
    /// [`dedup_sorted_runs`] makes after the sort, against the previous kept row's key. A new run's
    /// key is kept for the next row.
    pub(crate) fn on_new_run(&mut self, row: &[Value], keys: &[SortKey]) -> bool {
        if let Some(prev) = &self.on_prev
            && keys.iter().zip(prev).all(|(k, p)| {
                key_cmp(p, &row[k.col], k.descending, k.nulls_first) == std::cmp::Ordering::Equal
            })
        {
            return false;
        }
        self.on_prev = Some(keys.iter().map(|k| row[k.col].clone()).collect());
        true
    }

    pub(crate) fn release(&mut self) {
        self.seen.release();
    }
}

pub(crate) fn cmp_rows_by_order(a: &Row, b: &Row, order: &[SortKey]) -> std::cmp::Ordering {
    for SortKey {
        col: idx,
        descending,
        nulls_first,
        ..
    } in order
    {
        let ord = key_cmp(&a[*idx], &b[*idx], *descending, *nulls_first);
        if ord != std::cmp::Ordering::Equal {
            return ord;
        }
    }
    std::cmp::Ordering::Equal
}

/// Compare two rows of the window buffer (by their index `a`/`b` into the full row slice) by the
/// window ORDER BY keys, honoring collation. A collated slot compares the precomputed UCA sort-key
/// bytes in `coll_keys` (indexed in parallel with the rows; NULL placement + the descending flip
/// applied here, mirroring `cmp_decorated`); a non-collated slot compares the row values via
/// `key_cmp`. This one comparator drives the partition sort AND every peer determination (ranking,
/// the aggregate default frame, `FrameCtx`'s peer groups), so a collated window orders, ranks, and
/// frames identically (window.md §3/§5). With no collated key, `coll_keys` is unused and this is
/// `cmp_rows_by_order` by index.
pub(crate) fn cmp_window_rows(
    a: usize,
    b: usize,
    rows: &[Row],
    order: &[SortKey],
    coll_keys: &[Vec<Option<Vec<u8>>>],
) -> std::cmp::Ordering {
    use std::cmp::Ordering;
    let mut ci = 0usize; // advances once per collated slot (keys stored in slot order)
    for SortKey {
        col: idx,
        descending,
        nulls_first,
        collation: coll,
    } in order
    {
        let ord = if coll.is_some() {
            let ak = &coll_keys[a][ci];
            let bk = &coll_keys[b][ci];
            ci += 1;
            match (ak, bk) {
                (None, None) => Ordering::Equal,
                (None, Some(_)) => {
                    if *nulls_first {
                        Ordering::Less
                    } else {
                        Ordering::Greater
                    }
                }
                (Some(_), None) => {
                    if *nulls_first {
                        Ordering::Greater
                    } else {
                        Ordering::Less
                    }
                }
                (Some(x), Some(y)) => {
                    let base = x.cmp(y);
                    if *descending { base.reverse() } else { base }
                }
            }
        } else {
            key_cmp(&rows[a][*idx], &rows[b][*idx], *descending, *nulls_first)
        };
        if ord != Ordering::Equal {
            return ord;
        }
    }
    Ordering::Equal
}

/// Sort `rows` when at least one ORDER BY key is collated (spec/design/collation.md §6/§8).
/// Decorate-sort-undecorate: each collated key's UCA sort key is built ONCE per row up front
/// (propagating a `sort_key` failure — e.g. 0A000 for an unmapped code point — at this deterministic
/// per-row point, not inside the comparator), then the rows are sorted by the precomputed key bytes
/// for collated slots and the value comparator for the rest. The comparisons are unmetered like every
/// sort's (cost.md §3); each row's keys charge as they are decorated (§ "sort_key / hash_key"). A
/// collated ORDER BY is in-memory only this slice, so this never spills (collated keys are slice 1e).
/// Each row's decoration reserves its [`crate::memsize::sort_key_bytes`] as it is built; all are
/// released once the rows are undecorated (memory.md §6.8).
pub(crate) fn sort_rows_collated(
    rows: &mut Vec<Row>,
    order: &[SortKey],
    acct: &crate::cost::QueryAccount,
    meter: &mut Meter,
) -> Result<()> {
    let mut charge = crate::cost::StateCharge::new(acct.clone());
    let mut decorated: Vec<(Vec<Option<Vec<u8>>>, Row)> = Vec::with_capacity(rows.len());
    for row in rows.drain(..) {
        let keys = collation_keys_for_row(&row, order, meter)?;
        if charge.active() {
            charge.reserve_direct(crate::memsize::sort_key_bytes(&keys))?;
        }
        decorated.push((keys, row));
    }
    decorated.sort_by(|a, b| cmp_decorated(a, b, order));
    rows.extend(decorated.into_iter().map(|(_, row)| row));
    charge.release_all();
    Ok(())
}

/// Compare two decorated rows (precomputed collated-key bytes + the row) by the ORDER BY keys. A
/// collated slot compares its precomputed sort-key bytes (NULL placement + the descending flip
/// applied here, mirroring `key_cmp`); a non-collated slot compares the row values via `key_cmp`.
pub(crate) fn cmp_decorated(
    a: &(Vec<Option<Vec<u8>>>, Row),
    b: &(Vec<Option<Vec<u8>>>, Row),
    order: &[SortKey],
) -> std::cmp::Ordering {
    cmp_decorated_parts(&a.0, &a.1, &b.0, &b.1, order)
}

fn cmp_decorated_parts(
    akeys: &[Option<Vec<u8>>],
    arow: &Row,
    bkeys: &[Option<Vec<u8>>],
    brow: &Row,
    order: &[SortKey],
) -> std::cmp::Ordering {
    use std::cmp::Ordering;
    let mut ci = 0usize; // advances once per collated slot (keys stored in slot order)
    for SortKey {
        col: idx,
        descending,
        nulls_first,
        collation: coll,
    } in order
    {
        let ord = if coll.is_some() {
            let ak = &akeys[ci];
            let bk = &bkeys[ci];
            ci += 1;
            match (ak, bk) {
                (None, None) => Ordering::Equal,
                (None, Some(_)) => {
                    if *nulls_first {
                        Ordering::Less
                    } else {
                        Ordering::Greater
                    }
                }
                (Some(_), None) => {
                    if *nulls_first {
                        Ordering::Greater
                    } else {
                        Ordering::Less
                    }
                }
                (Some(x), Some(y)) => {
                    let base = x.cmp(y);
                    if *descending { base.reverse() } else { base }
                }
            }
        } else {
            key_cmp(&arow[*idx], &brow[*idx], *descending, *nulls_first)
        };
        if ord != Ordering::Equal {
            return ord;
        }
    }
    Ordering::Equal
}

fn collation_keys_for_row(
    row: &Row,
    order: &[SortKey],
    meter: &mut Meter,
) -> Result<Vec<Option<Vec<u8>>>> {
    let mut keys = Vec::new();
    for SortKey {
        col: idx,
        collation: coll,
        ..
    } in order
    {
        // Every key of the row is charged as the sort receives it, each just before its decoration
        // (cost.md §3 "sort_key / hash_key").
        charge_sort_key(meter, &row[*idx], coll.as_deref())?;
        if let Some(c) = coll {
            keys.push(collation_sort_key(c, &row[*idx])?);
        }
    }
    Ok(keys)
}

struct TopKItem {
    keys: Vec<Option<Vec<u8>>>,
    row: Row,
    pos: usize,
}

/// A bounded max-heap whose root is the worst retained row. Input position completes the exact
/// ORDER BY comparator, preserving stable full-sort ties even though heap layout is unstable.
pub(crate) struct TopKKeeper {
    k: usize,
    next_pos: usize,
    collated: bool,
    order: Vec<SortKey>,
    items: Vec<TopKItem>,
    /// The retained rows' query-memory charge when the heap is sort state (the streaming-sort lane,
    /// memory.md §6.4); inert for the eager top-k selection, whose rows are Q1 buffer rows.
    charge: crate::cost::StateCharge,
    /// The retained items' collation decorations (memory.md §6.8), when the heap is collated: each
    /// retained item reserves its sort keys with its row, released when it is evicted or the heap is
    /// finished.
    decorations: crate::cost::StateCharge,
}

impl TopKKeeper {
    pub(crate) fn new(k: i64, order: &[SortKey], collated: bool) -> Self {
        Self {
            k: usize::try_from(k).unwrap_or(usize::MAX),
            next_pos: 0,
            collated,
            order: order.to_vec(),
            items: Vec::new(),
            charge: crate::cost::StateCharge::default(),
            decorations: crate::cost::StateCharge::default(),
        }
    }

    /// Charge the retained items' collation decorations to `acct` (memory.md §6.8). A rejected
    /// reservation returns `54P05` from `push` for the caller's cost-first check.
    pub(crate) fn with_decorations(mut self, acct: &crate::cost::QueryAccount) -> Self {
        if self.collated {
            self.decorations = crate::cost::StateCharge::new(acct.clone());
        }
        self
    }

    /// Charge the retained rows to `charge` (memory.md §6.4): a retained row reserves its `row_bytes`,
    /// an evicted row is released after its replacement is reserved. A rejected reservation returns
    /// `54P05` from `push` for the caller's [`crate::cost::Meter::cost_first`].
    pub(crate) fn with_charge(mut self, charge: crate::cost::StateCharge) -> Self {
        self.charge = charge;
        self
    }

    /// Only an oversized winner needs a handoff. A later tie loses.
    pub(super) fn competitive(&self, row: &Row) -> bool {
        self.items.len() < self.k
            || (self.k != 0 && cmp_rows_by_order(row, &self.items[0].row, &self.order).is_lt())
    }

    pub(super) fn rejects_integer(&self, x: i64) -> bool {
        if self.items.len() != self.k || self.k == 0 {
            return false;
        }
        let lead = &self.order[0];
        let Value::Int(worst) = self.items[0].row[lead.col] else {
            return false;
        };
        if lead.descending {
            x < worst
        } else {
            x > worst
        }
    }

    fn cmp(&self, a: &TopKItem, b: &TopKItem) -> std::cmp::Ordering {
        let by_key = if self.collated {
            cmp_decorated_parts(&a.keys, &a.row, &b.keys, &b.row, &self.order)
        } else {
            cmp_rows_by_order(&a.row, &b.row, &self.order)
        };
        by_key.then_with(|| a.pos.cmp(&b.pos))
    }

    /// Push one row. `meter` charges its sort keys (cost.md §3 "sort_key / hash_key"), whether the
    /// heap keeps the row or not.
    pub(crate) fn push(&mut self, row: Row, meter: &mut Meter) -> Result<()> {
        let keys = if self.collated {
            collation_keys_for_row(&row, &self.order, meter)?
        } else {
            charge_sort_keys(meter, &row, &self.order)?;
            Vec::new()
        };
        let item = TopKItem {
            keys,
            row,
            pos: self.next_pos,
        };
        self.next_pos += 1;
        // Collated LIMIT 0 still decorates every row so its deterministic failure point is unchanged.
        if self.k == 0 {
            return Ok(());
        }
        if self.items.len() < self.k {
            if self.charge.active() {
                self.charge
                    .reserve_direct(crate::memsize::row_bytes(&item.row))?;
            }
            if self.decorations.active() {
                self.decorations
                    .reserve_direct(crate::memsize::sort_key_bytes(&item.keys))?;
            }
            self.items.push(item);
            self.sift_up(self.items.len() - 1);
        } else if self.cmp(&item, &self.items[0]).is_lt() {
            if self.charge.active() {
                self.charge
                    .reserve_direct(crate::memsize::row_bytes(&item.row))?;
                let evicted = crate::memsize::row_bytes(&self.items[0].row);
                self.charge.release(evicted);
            }
            if self.decorations.active() {
                self.decorations
                    .reserve_direct(crate::memsize::sort_key_bytes(&item.keys))?;
                let evicted = crate::memsize::sort_key_bytes(&self.items[0].keys);
                self.decorations.release(evicted);
            }
            self.items[0] = item;
            self.sift_down(0);
        }
        Ok(())
    }

    /// [`push`](Self::push) for a caller that reuses its row: the heap takes `row` (leaving it empty)
    /// only when it retains it, and a row it rejects stays with the caller. Charges and the retained
    /// set are exactly `push`'s.
    pub(crate) fn offer(&mut self, row: &mut Row, meter: &mut Meter) -> Result<()> {
        if self.collated || self.k == 0 || self.items.len() < self.k {
            return self.push(std::mem::take(row), meter);
        }
        charge_sort_keys(meter, row, &self.order)?;
        self.next_pos += 1;
        // A full heap keeps the newcomer only when it sorts strictly before the root; an equal key
        // loses to the root's earlier input position.
        if !cmp_rows_by_order(row, &self.items[0].row, &self.order).is_lt() {
            return Ok(());
        }
        if self.charge.active() {
            self.charge.reserve_direct(crate::memsize::row_bytes(row))?;
            let evicted = crate::memsize::row_bytes(&self.items[0].row);
            self.charge.release(evicted);
        }
        self.items[0] = TopKItem {
            keys: Vec::new(),
            row: std::mem::take(row),
            pos: self.next_pos - 1,
        };
        self.sift_down(0);
        Ok(())
    }

    fn sift_up(&mut self, mut child: usize) {
        while child > 0 {
            let parent = (child - 1) / 2;
            if !self.cmp(&self.items[child], &self.items[parent]).is_gt() {
                break;
            }
            self.items.swap(child, parent);
            child = parent;
        }
    }

    fn sift_down(&mut self, mut parent: usize) {
        loop {
            let left = parent * 2 + 1;
            if left >= self.items.len() {
                break;
            }
            let right = left + 1;
            let mut worst = left;
            if right < self.items.len() && self.cmp(&self.items[right], &self.items[left]).is_gt() {
                worst = right;
            }
            if !self.cmp(&self.items[worst], &self.items[parent]).is_gt() {
                break;
            }
            self.items.swap(parent, worst);
            parent = worst;
        }
    }

    pub(crate) fn finish(self) -> Vec<Row> {
        self.finish_charged().0
    }

    /// [`finish`](Self::finish), handing back the retained rows' charge with them.
    pub(crate) fn finish_charged(mut self) -> (Vec<Row>, crate::cost::StateCharge) {
        let charge = std::mem::take(&mut self.charge);
        let collated = self.collated;
        let order = self.order;
        self.items.sort_by(|a, b| {
            let by_key = if collated {
                cmp_decorated_parts(&a.keys, &a.row, &b.keys, &b.row, &order)
            } else {
                cmp_rows_by_order(&a.row, &b.row, &order)
            };
            by_key.then_with(|| a.pos.cmp(&b.pos))
        });
        // Undecorated: the decorations go (memory.md §6.8).
        self.decorations.release_all();
        (
            self.items.into_iter().map(|item| item.row).collect(),
            charge,
        )
    }
}

pub(crate) fn top_k_rows(
    rows: Vec<Row>,
    order: &[SortKey],
    k: i64,
    acct: &crate::cost::QueryAccount,
    meter: &mut Meter,
) -> Result<Vec<Row>> {
    let collated = order.iter().any(|key| key.collation.is_some());
    let mut keeper = TopKKeeper::new(k, order, collated).with_decorations(acct);
    for row in rows {
        keeper.push(row, meter)?;
    }
    Ok(keeper.finish())
}

/// One ORDER BY key's total-order comparison. NULL placement is governed by `nulls_first`
/// and applied INDEPENDENTLY of the value-direction flip (`descending`), so an explicit
/// `NULLS FIRST|LAST` overrides the direction default (spec/design/grammar.md §10). The
/// physical key order ratifies NULL as the largest value (the PostgreSQL model), which
/// surfaces as the parse-time default `nulls_first = descending` (ASC → last, DESC → first).
pub(crate) fn key_cmp(
    a: &Value,
    b: &Value,
    descending: bool,
    nulls_first: bool,
) -> std::cmp::Ordering {
    use std::cmp::Ordering;
    match (a, b) {
        (Value::Null, Value::Null) => Ordering::Equal,
        (Value::Null, _) => {
            if nulls_first {
                Ordering::Less
            } else {
                Ordering::Greater
            }
        }
        (_, Value::Null) => {
            if nulls_first {
                Ordering::Greater
            } else {
                Ordering::Less
            }
        }
        _ => {
            let base = value_cmp(a, b);
            if descending { base.reverse() } else { base }
        }
    }
}

/// Total order over NON-NULL values: signed-integer ascending, text by the `C`
/// collation — raw UTF-8 bytes, which for UTF-8 equals code-point order
/// (spec/design/types.md §11) — and boolean by value, false < true (types.md §9). The
/// cross-family arms (a fixed `bool < int < text` order) are kept only for totality —
/// ORDER BY is over a single typed column, so they are unreachable from SELECT. NULLs are
/// handled by `key_cmp` before this is reached.
pub(crate) fn value_cmp(a: &Value, b: &Value) -> std::cmp::Ordering {
    use std::cmp::Ordering;
    match (a, b) {
        (Value::Int(x), Value::Int(y)) => x.cmp(y),
        (Value::Decimal(x), Value::Decimal(y)) => x.cmp_value(y),
        (Value::Text(x), Value::Text(y)) => x.as_bytes().cmp(y.as_bytes()),
        // bpchar orders by its stripped value, and meets text as text (bpchar.md §4/§5).
        (Value::Bpchar(_) | Value::Text(_), Value::Bpchar(_) | Value::Text(_)) => {
            crate::value::string_view(a)
                .as_bytes()
                .cmp(crate::value::string_view(b).as_bytes())
        }
        (Value::Bool(x), Value::Bool(y)) => x.cmp(y),
        // Floats order by the PG total order (NaN largest, -0 = +0; spec/design/float.md §3).
        (Value::Float32(x), Value::Float32(y)) => crate::value::total_cmp_f32(*x, *y),
        (Value::Float64(x), Value::Float64(y)) => crate::value::total_cmp_f64(*x, *y),
        (Value::Bytea(x), Value::Bytea(y)) => x.cmp(y),
        (Value::Uuid(x), Value::Uuid(y)) => x.cmp(y),
        // Timestamps order by the i64 instant (-infinity < finite < infinity).
        (Value::Timestamp(x), Value::Timestamp(y)) => x.cmp(y),
        (Value::Timestamptz(x), Value::Timestamptz(y)) => x.cmp(y),
        (Value::Date(x), Value::Date(y)) => x.cmp(y),
        (Value::Time(x), Value::Time(y)) => x.cmp(y),
        // Intervals order by the canonical 128-bit span (spec/design/interval.md §2).
        (Value::Interval(x), Value::Interval(y)) => x.cmp(y),
        // A composite sorts lexicographically, NULLs-last per field (the composite sort key —
        // spec/design/composite.md §5): the first non-equal field decides, recursing through
        // `key_cmp` so per-field NULL placement and nested composites are handled uniformly. The
        // caller's `descending` flip in `key_cmp` reverses the whole tuple. A row-size tie-break
        // keeps it total (same-type rows have equal arity, so it is only reached for safety).
        (Value::Composite(x), Value::Composite(y)) => {
            for (xf, yf) in x.iter().zip(y.iter()) {
                let c = key_cmp(xf, yf, false, false);
                if c != Ordering::Equal {
                    return c;
                }
            }
            x.len().cmp(&y.len())
        }
        // An array sorts by the PG `array_cmp` total order (spec/design/array.md §5): element-wise
        // over the flattened elements (NULLs-last per element, recursing through `key_cmp`), then
        // fewer elements first, then smaller ndim, then per dimension (length, then lower bound).
        (Value::Array(x), Value::Array(y)) => {
            for (xe, ye) in x.elements.iter().zip(y.elements.iter()) {
                let c = key_cmp(xe, ye, false, false);
                if c != Ordering::Equal {
                    return c;
                }
            }
            let mut c = x.elements.len().cmp(&y.elements.len());
            if c != Ordering::Equal {
                return c;
            }
            c = x.dims.len().cmp(&y.dims.len());
            if c != Ordering::Equal {
                return c;
            }
            for d in 0..x.dims.len() {
                c = x.dims[d]
                    .cmp(&y.dims[d])
                    .then(x.lbounds[d].cmp(&y.lbounds[d]));
                if c != Ordering::Equal {
                    return c;
                }
            }
            Ordering::Equal
        }
        // A range sorts by the PG `range_cmp` total order (spec/design/ranges.md §6): `empty` below
        // every non-empty, then lower bound, then upper bound (accounting for infinity/inclusivity).
        // Kept identical to `value::lt3`/`gt3`'s range arm so `<` and `ORDER BY` never disagree.
        (Value::Range(x), Value::Range(y)) => crate::range::range_total_cmp(x, y),
        // jsonb sorts by PG's total btree order (spec/design/json.md §5); kept identical to
        // `value::lt3`/`gt3`'s jsonb arm so `<` and `ORDER BY` never disagree. (json never sorts —
        // the resolver rejects it 42883.)
        (Value::Jsonb(x), Value::Jsonb(y)) => x.cmp(y),
        // An enum sorts by its label's sort key (spec/design/enum.md §3).
        (Value::Enum(x), Value::Enum(y)) => x.sort_key.cmp(&y.sort_key),
        // A host value orders by its body's bytes (host-types.md §1).
        (Value::Host(x), Value::Host(y)) => x.class_cmp(y),
        (Value::Null, Value::Null) => Ordering::Equal,
        // Cross-family arms exist only for totality — ORDER BY is over a single typed column,
        // so a mixed pair is unreachable. A fixed family order keeps the comparator total.
        _ => family_rank(a).cmp(&family_rank(b)),
    }
}

/// A fixed total order across value families, used only to keep `value_cmp` total for the
/// unreachable cross-family case (ORDER BY is single-column-typed).
pub(crate) fn family_rank(v: &Value) -> u8 {
    match v {
        Value::Null => 0,
        Value::Bool(_) => 1,
        Value::Int(_) => 2,
        Value::Decimal(_) => 3,
        Value::Text(_) => 4,
        Value::Bytea(_) => 5,
        Value::Uuid(_) => 6,
        Value::Timestamp(_) => 6,
        Value::Timestamptz(_) => 7,
        Value::Interval(_) => 8,
        Value::Float32(_) => 9,
        Value::Float64(_) => 10,
        Value::Date(_) => 13,
        // A composite sorts only against composites of its own type (ORDER BY is single-typed), so
        // this cross-family rank is only for totality; it sits after the scalar families.
        Value::Composite(_) => 11,
        // An array sorts only against arrays of its own element type (ORDER BY is single-typed), so
        // this cross-family rank is only for totality; it sits after composite.
        Value::Array(_) => 12,
        // A range sorts only against ranges of its own element type (ORDER BY is single-typed), so
        // this cross-family rank is only for totality; it sits after array.
        Value::Range(_) => 14,
        // json never sorts (42883 at resolve); jsonb sorts only against jsonb. Cross-family ranks
        // for totality only — they sit after the scalar/container families.
        Value::Json(_) => 15,
        Value::Jsonb(_) => 16,
        Value::JsonPath(_) => 17,
        Value::Enum(_) => 18,
        Value::Host(_) => 21,
        Value::Bpchar(_) => 19,
        Value::Time(_) => 20,
        // Poisoned (large-values.md §14): ORDER BY slots are in the touched set, so a sort
        // key is always resolved before it reaches the comparator.
        Value::Unfetched(_) => panic!("BUG: unfetched large value escaped the storage layer"),
    }
}

#[cfg(test)]
mod registry_tests {
    use super::*;

    // The function registry (extensibility.md §5) is data-driven over the generated catalog
    // tables, but a scalar function row's engine kernel binding and the result-code / plan
    // interpreters stay hand-written per core. This guards against drift — a catalog row added
    // without a kernel at every type tuple, or with a result code no interpreter handles, fails
    // here, not silently at some query's resolve.
    #[test]
    pub(crate) fn registry_covers_catalog() {
        let tier = builtin_tier();
        for o in tier.operators.iter().filter(|o| o.kind == "function") {
            if matches!(o.name, "enum_first" | "enum_last" | "enum_range") {
                // An enum support function (enum.md §6): its kernels (enum_first_label, …) bind the
                // `RExpr::EnumFunc` node at the bound enum.
                assert!(
                    o.result == "anyenum" || o.result == "anyarray",
                    "enum function {} has unhandled result code {}",
                    o.name,
                    o.result
                );
                continue;
            }
            if matches!(
                o.name,
                "to_json" | "to_jsonb" | "array_to_json" | "json_scalar"
            ) {
                // A JSON-image function (json-sql-functions.md §2.2): no kernel id — the kernel is the
                // `RExpr::JsonImage` eval, reached from `resolve_json_image`. Its result is json/jsonb.
                assert!(
                    o.result == "json" || o.result == "jsonb",
                    "JSON-image function {} has unhandled result code {}",
                    o.name,
                    o.result
                );
                continue;
            }
            if o.name == "string_to_array" {
                // The non-polymorphic array builder (array-functions.md §15), resolver-routed to its
                // ArrayFunc kernel; its result is the concrete text[].
                let _ = array_func_id(o.name);
                assert_eq!(o.result, "text[]", "string_to_array result code");
                continue;
            }
            if tier.is_array_func(o.name) {
                // A polymorphic array function (array-functions.md §2): its kernel id comes from
                // `array_func_id` and its result is a reserved poly code or a scalar id.
                let _ = array_func_id(o.name);
                let concrete_array = o
                    .result
                    .strip_suffix("[]")
                    .is_some_and(|base| crate::host_type::SigType::builtin_named(base).is_some());
                assert!(
                    o.result == "anyarray"
                        || o.result == "anycompatiblearray"
                        || o.result == "anyelement"
                        || concrete_array
                        || crate::host_type::SigType::builtin_named(o.result).is_some(),
                    "array function {} has unhandled result code {}",
                    o.name,
                    o.result
                );
                continue;
            }
            if tier.is_range_func(o.name) {
                // range_merge is the SET range function (range-functions.md §4): result `anyrange`,
                // its kernel binding a RangeSetOp node, evaluated by `eval_range_set_op`, so it
                // skips the accessor result check.
                if o.name == "range_merge" {
                    assert_eq!(o.result, "anyrange", "range_merge result code");
                    continue;
                }
                // A polymorphic range accessor (range-functions.md §1): its kernel is
                // range_<name> (kernels.toml; verify.rb check 27) and its result is `anyelement`
                // (the bound value) or `boolean`.
                assert!(
                    o.result == "anyelement"
                        || crate::host_type::SigType::builtin_named(o.result).is_some(),
                    "range function {} has unhandled result code {}",
                    o.name,
                    o.result
                );
                continue;
            }
            if tier.is_variadic_func(o.name) && json_build_classify(o.name).is_some() {
                // A json builder (json[b]_build_array/_object, array-functions.md §12), typed by its
                // resolver hook (resolve_json_build): its result is a concrete scalar id.
                assert!(
                    crate::host_type::SigType::builtin_named(o.result).is_some(),
                    "variadic function {} has unhandled result code {}",
                    o.name,
                    o.result
                );
                continue;
            }
            if matches!(
                o.name,
                "regexp_replace"
                    | "regexp_match"
                    | "regexp_like"
                    | "regexp_count"
                    | "regexp_substr"
                    | "regexp_instr"
                    | "regexp_split_to_array"
            ) {
                // A regex scalar function (regex.md §8 / §8b): its kernels (regexp_replace, …) bind
                // the `RExpr::RegexFunc` node. Its result is a scalar (text / boolean / i32) or a
                // concrete text[] code.
                let concrete_array = o
                    .result
                    .strip_suffix("[]")
                    .is_some_and(|b| crate::host_type::SigType::builtin_named(b).is_some());
                assert!(
                    crate::host_type::SigType::builtin_named(o.result).is_some() || concrete_array,
                    "regex function {} has unhandled result code {}",
                    o.name,
                    o.result
                );
                continue;
            }
            // Every tuple of the row's member types binds an engine kernel (kernels.toml builtin),
            // unless a resolver hook types the row's name.
            let mut tuples: Vec<Vec<SigType>> = if tier.scalar_hook(o.name).is_some() {
                Vec::new()
            } else {
                vec![Vec::new()]
            };
            for fam in o.arg_families {
                let members = slot_members(fam);
                tuples = tuples
                    .iter()
                    .flat_map(|tu| {
                        members.iter().map(move |st| {
                            let mut next = tu.clone();
                            next.push(st.clone());
                            next
                        })
                    })
                    .collect();
            }
            for tu in &tuples {
                let tys: Vec<ResolvedType> = tu.iter().map(builtin_sig_resolved).collect();
                assert!(
                    tier.kernel_at(o, &tys).is_some(),
                    "function {} {:?} has no engine kernel at {tu:?}",
                    o.name,
                    o.arg_families
                );
            }
            // Every function result code is one the interpreter understands: "promoted", a literal
            // scalar-type id, or a range constructor's range id (range-functions.md §2).
            assert!(
                o.result == "promoted"
                    || crate::host_type::SigType::builtin_named(o.result).is_some()
                    || (is_range_ctor_name(o.name)
                        && crate::range::range_by_name(o.result).is_some()),
                "function {} has unhandled result code {}",
                o.name,
                o.result
            );
        }
        for a in tier.aggregates.iter() {
            assert!(
                matches!(
                    a.result,
                    "i64"
                        | "decimal"
                        | "sum_widen"
                        | "same_as_input"
                        | "jsonb"
                        | "json"
                        | "boolean"
                        | "array_of_input"
                        | "text"
                        | "bytea"
                        | "f64"
                ),
                "aggregate {} has unhandled result code {}",
                a.name,
                a.result
            );
            // Every row registers as a reserved aggregate (RESERVED_AGGREGATE_ROWS) of its arity.
            let lname = a.surface.to_ascii_lowercase();
            assert!(
                !tier
                    .aggregate_entries(&lname, a.arg_families.len())
                    .is_empty(),
                "aggregate {}({:?}) has no reserved registration",
                a.surface,
                a.arg_families
            );
        }
    }

    /// The evaluator's per-operator cost base (functions.md §8): `operator_cost` returns each
    /// operator's catalog `cost` if authored, else the uniform `operator_eval`. Cross-checking
    /// against the reserved tier's operator rows proves the lookup is data-driven — authoring a
    /// `cost` in catalog.toml is automatically honored, with no evaluator change. (The corpus
    /// cannot observe this while every weight is the uniform default — CLAUDE.md §10.)
    #[test]
    pub(crate) fn operator_cost_reflects_catalog() {
        for o in &builtin_tier().operators {
            let want = if o.cost == 0 {
                COSTS.operator_eval
            } else {
                o.cost
            };
            assert_eq!(operator_cost(o.name), want, "operator_cost({:?})", o.name);
        }
        // An unknown name falls back to the uniform operator_eval.
        assert_eq!(
            operator_cost("definitely_not_an_operator"),
            COSTS.operator_eval
        );
    }

    /// Every operator-enum → catalog-name mapping the evaluator charges through must resolve to a
    /// real catalog operator, so a typo in `op_name` / a wired literal is caught here, not silently
    /// masked by the uniform-weight fallback.
    #[test]
    pub(crate) fn wired_operator_names_exist_in_catalog() {
        let names = [
            CmpOp::Eq.op_name(),
            CmpOp::Ne.op_name(),
            CmpOp::Lt.op_name(),
            CmpOp::Gt.op_name(),
            CmpOp::Le.op_name(),
            CmpOp::Ge.op_name(),
            ArithOp::Add.op_name(),
            ArithOp::Sub.op_name(),
            ArithOp::Mul.op_name(),
            ArithOp::Div.op_name(),
            ArithOp::Mod.op_name(),
            "neg",
            "not",
            "and",
            "or",
        ];
        for name in names {
            assert!(
                !builtin_tier().named_rows(name).is_empty(),
                "wired operator name {name:?} is not in the catalog"
            );
        }
    }
}

#[cfg(test)]
mod skew_tests {
    // The slice-2d collation version-skew verdict (spec/design/collation.md §12/§14): the open-time
    // comparison + the read-only write-block. Skew has NO PostgreSQL analog (PG's collversion is the
    // opposite, host-OS-drift, §15), so it is a documented PG divergence verified by per-core unit
    // tests, not the oracle corpus (CLAUDE.md §10). White-box (it injects a file-pin/loaded-version
    // mismatch a public API cannot manufacture — a fresh file pins the loaded version). Mirrored by
    // impl/go/collation_host_test.go and impl/ts/tests/collation_host.test.ts.
    use super::*;
    use std::sync::Arc;

    /// An environment that loaded the production Unicode bundle.
    pub(crate) fn unicode_env() -> crate::Environment {
        let path = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../spec/collation/fixtures/unicode.jucd");
        let bytes = std::fs::read(&path).unwrap_or_else(|e| panic!("read unicode.jucd: {e}"));
        crate::Environment::builder()
            .load_unicode_data(&bytes)
            .expect("load unicode.jucd")
            .build()
    }

    /// A fresh in-memory engine over [`unicode_env`].
    fn unicode_engine() -> Engine {
        let mut db = Engine::new();
        db.set_environment(unicode_env());
        db
    }

    /// The pure verdict (`Environment::version_skew`) — the cross-core contract (every core computes
    /// the identical result): same version as the loaded bundle ⇒ `None` (Full); a different pin ⇒
    /// `Some(loaded versions)` (Skewed); an unloaded name ⇒ `None` (the absent case is refused at
    /// open, not a skew verdict).
    #[test]
    pub(crate) fn version_skew_pure_verdict() {
        let env = unicode_env();
        let loaded = env.collation("unicode").expect("unicode loaded");
        assert_eq!(
            env.version_skew("unicode", &loaded.unicode_version, &loaded.cldr_version),
            None,
            "same version is Full"
        );
        assert_eq!(
            env.version_skew("unicode", "0.0.0", "0"),
            Some((loaded.unicode_version.clone(), loaded.cldr_version.clone())),
            "a different pin is Skewed and reports the loaded version"
        );
        assert_eq!(
            env.version_skew("zz-not-loaded", "1", "1"),
            None,
            "an unloaded name yields no skew verdict (absent ⇒ refused at open)"
        );
    }

    /// A `unicode`-collated PK table is read-write while Full; once its `unicode` reference is pinned
    /// to a different version than the loaded bundle (the open-time state of a file built under an
    /// older bundle), the table degrades to **read-only**: reads still return the rows (the heap-scan
    /// fallback recomputes against the loaded table), every write raises `XX002`, and the skew is
    /// legible via `db.collations()`.
    #[test]
    pub(crate) fn skewed_collation_blocks_writes_reads_ok() {
        let mut db = unicode_engine();
        crate::execute(
            &mut db,
            "CREATE TABLE t (x text COLLATE \"unicode\" PRIMARY KEY)",
        )
        .unwrap();
        crate::execute(&mut db, "INSERT INTO t VALUES ('b'), ('a')").unwrap();
        crate::execute(&mut db, "ANALYZE t (x)").unwrap();
        assert!(db.committed.column_statistics("t", 0).is_some());
        // Full so far: a write succeeds and every referenced collation reports Full.
        crate::execute(&mut db, "INSERT INTO t VALUES ('c')").unwrap();
        assert!(
            db.collations()
                .iter()
                .all(|c| c.verdict == CollationVerdict::Full),
            "all Full before skew injection"
        );

        // Inject skew: the file pinned `unicode` to an older version than the loaded bundle. This is
        // exactly the catalog state `Engine::open` produces for a file built under a prior bundle —
        // a catalog-local collation whose pin differs from the loaded set (collation.md §5/§12).
        let loaded = db.session.env.collation("unicode").unwrap();
        let mut skewed = (*loaded).clone();
        skewed.unicode_version = "0.0.0".to_string();
        db.committed.put_collation(Arc::new(skewed));
        // Persist and reopen the exact old-file/new-bundle state. Statistics values remain
        // structurally valid even though their old comparison ordering cannot be checked with the
        // loaded bundle; opening must succeed, and the estimator must not consume the facts.
        let image = db.to_image(8192, 1).expect("serialize skewed statistics");
        db = Engine::from_image_in(&image, &db.session.env).expect("open skewed statistics");
        assert!(db.committed.column_statistics("t", 0).is_some());
        assert!(db.column_statistics_scoped(None, "t", 0).is_none());

        // The verdict is now Skewed and visible via introspection (the file's pin is reported).
        let info = db.collations();
        let uni = info
            .iter()
            .find(|c| c.name == "unicode")
            .expect("unicode referenced");
        assert_eq!(uni.verdict, CollationVerdict::Skewed);
        assert_eq!(uni.unicode_version, "0.0.0");

        // Reads still work — all three rows come back (values are version-independent §4.1).
        match crate::execute(&mut db, "SELECT x FROM t ORDER BY x COLLATE \"unicode\"").unwrap() {
            Outcome::Query { rows, .. } => assert_eq!(rows.len(), 3),
            other => panic!("expected rows, got {other:?}"),
        }

        // Every write is refused with XX002.
        for sql in [
            "INSERT INTO t VALUES ('d')",
            "UPDATE t SET x = 'z' WHERE x = 'a'",
            "DELETE FROM t WHERE x = 'a'",
            "CREATE INDEX t_x ON t (x)",
        ] {
            let err = crate::execute(&mut db, sql).expect_err(sql);
            assert_eq!(err.code(), "XX002", "{sql} must be XX002");
        }
    }

    /// The COLLATION UPGRADE migration (`db.upgrade_collations`, collation.md §12) clears the skew:
    /// after it the collation's pin is the loaded version, `db.collations()` reports Full, and the
    /// table is read-write again. Asserts the internal state the shared corpus
    /// (`suites/collation/collation_upgrade.test`) cannot read — the verdict-flip + the re-pin count —
    /// plus idempotence (a second upgrade re-pins nothing). The skew injection mirrors the test above.
    #[test]
    pub(crate) fn upgrade_clears_skew() {
        let mut db = unicode_engine();
        crate::execute(
            &mut db,
            "CREATE TABLE t (x text COLLATE \"unicode\" PRIMARY KEY)",
        )
        .unwrap();
        crate::execute(&mut db, "INSERT INTO t VALUES ('b'), ('a')").unwrap();
        crate::execute(&mut db, "ANALYZE t (x)").unwrap();
        assert!(db.committed.column_statistics("t", 0).is_some());
        // Inject skew (a file built under a prior bundle), as in the test above.
        let loaded = db.session.env.collation("unicode").unwrap();
        let mut skewed = (*loaded).clone();
        skewed.unicode_version = "0.0.0".to_string();
        db.committed.put_collation(Arc::new(skewed));
        assert_eq!(
            db.collations()
                .iter()
                .find(|c| c.name == "unicode")
                .unwrap()
                .verdict,
            CollationVerdict::Skewed,
            "skewed before upgrade"
        );

        // The migration re-pins the one skewed collation and rebuilds its (collated PK) table.
        assert_eq!(
            db.upgrade_collations().unwrap(),
            1,
            "one collation re-pinned"
        );

        // The verdict is now Full, the pin advanced to the loaded version, and writes succeed again.
        let uni = db
            .collations()
            .into_iter()
            .find(|c| c.name == "unicode")
            .expect("unicode referenced");
        assert_eq!(uni.verdict, CollationVerdict::Full, "Full after upgrade");
        assert_eq!(uni.unicode_version, loaded.unicode_version);
        assert!(
            db.committed.column_statistics("t", 0).is_none(),
            "upgrade clears facts ordered under the old collation"
        );
        crate::execute(&mut db, "INSERT INTO t VALUES ('c')").expect("writable after upgrade");

        // Idempotent: nothing is skewed now, so a second upgrade re-pins zero collations.
        assert_eq!(db.upgrade_collations().unwrap(), 0, "idempotent no-op");
    }
}
