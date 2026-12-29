//! Ordered integer transitions over a complete callback window. Group
//! entries live in the ordinary table, including at a mid-window spill.
use super::*;
use crate::pmap::Node;
use host_batch::{ArithmeticFold, FoldWindow};
use pipeline::IntegerSum;

// Cache only ordinals. The representative in the table remains authoritative.
// The separate NULL entry leaves every signed word available as a key.
const BUCKETS: usize = 256;

struct Keys {
    col: usize,
    ty: ScalarType,
    recent: Box<[(i64, usize)]>,
    null: Option<usize>,
    scratch: Row,
}

impl Keys {
    #[inline]
    fn group(
        &mut self,
        table: &mut GroupTable,
        node: &Node,
        i: usize,
        meter: &mut Meter,
        rejected: &mut bool,
    ) -> Result<usize> {
        let key = node.integer_at(i, self.col, self.ty);
        if let Some(x) = key {
            let (word, g) = self.recent[x as usize % BUCKETS];
            if word == x && g != usize::MAX {
                return Ok(g);
            }
        } else if let Some(g) = self.null {
            return Ok(g);
        }
        // A stored integer key has zero hash payload. Only a miss
        // needs the original typed representative and the ordinary map.
        self.scratch.clear();
        self.scratch.push(node.col_at(i, self.col)?);
        let g = table.group(&mut self.scratch, meter, rejected)?;
        if let Some(x) = key {
            self.recent[x as usize % BUCKETS] = (x, g);
        } else {
            self.null = Some(g);
        }
        Ok(g)
    }
}

pub(super) struct IntegerWindow<'a> {
    arithmetic: &'a [Option<ArithmeticFold<'a>>],
    keys: Option<Keys>,
    whole_sums: Vec<Option<IntegerSum>>,
    budget: i64,
}

#[derive(Default)]
pub(super) struct Progress {
    pub read: usize,
    pub kept: usize,
    pub work: i64,
}

impl<'a> IntegerWindow<'a> {
    pub fn bind(
        plan: &SelectPlan,
        key_cols: &[usize],
        types: &[ColType],
        arithmetic: &'a [Option<ArithmeticFold<'a>>],
        work_mem: usize,
    ) -> Option<Self> {
        if !plan.agg_specs.iter().all(|s| {
            matches!(
                s.plan,
                AggPlan::Count | AggPlan::SumInt | AggPlan::SumDecimal | AggPlan::Avg
            )
        }) {
            return None;
        }
        let keys = match key_cols {
            [] => None,
            [c] => Some(Keys {
                col: *c,
                ty: pipeline::integer_slot(types.get(*c)?)?,
                recent: vec![(0, usize::MAX); BUCKETS].into_boxed_slice(),
                null: None,
                scratch: Row::new(),
            }),
            _ => return None,
        };
        Some(Self {
            arithmetic,
            keys,
            whole_sums: Vec::new(),
            budget: i64::try_from(work_mem).unwrap_or(i64::MAX),
        })
    }

    /// Never return to the ordinary consumer in the middle of a row.
    /// Even after a spill every unconsumed position still belongs to
    /// the same prefetched input, including any strict NULL holes.
    #[inline(never)]
    pub fn fold(
        &mut self,
        window: &FoldWindow,
        node: &Node,
        span: std::ops::Range<usize>,
        keep: Option<&[bool]>,
        mut table: Option<&mut GroupTable>,
        whole: &mut [Acc],
        meter: &mut Meter,
        progress: &mut Progress,
    ) -> Result<()> {
        // A whole-table numerator can stay in integer form until the
        // next checkpoint. Resume lazily from the ordinary accumulator
        // on the first present value, including after a fallback row.
        self.whole_sums.resize_with(whole.len(), || None);
        for (offset, i) in span.enumerate() {
            progress.read += 1;
            if keep.is_some_and(|mask| !mask[offset]) {
                continue;
            }
            progress.kept += 1;
            let work = &mut progress.work;
            if let Some(groups) = table.as_deref_mut() {
                let mut rejected = false;
                let g = self
                    .keys
                    .as_mut()
                    .unwrap()
                    .group(groups, node, i, meter, &mut rejected)?;
                for si in 0..groups.plan.agg_specs.len() {
                    let Some(x) =
                        window.integer(si, self.arithmetic, node, i, offset, meter, work)?
                    else {
                        continue;
                    };
                    let delta = transition(&mut groups.groups[g].1[si], x, work, None)?;
                    if groups.bounded && delta != 0 {
                        groups.resize(delta, &mut rejected);
                    }
                }
                if groups.bounded && (rejected || groups.resident > self.budget) {
                    groups.handover()?;
                    break;
                }
            } else {
                for (si, acc) in whole.iter_mut().enumerate() {
                    if let Some(x) =
                        window.integer(si, self.arithmetic, node, i, offset, meter, work)?
                    {
                        transition(acc, x, work, Some(&mut self.whole_sums[si]))?;
                    }
                }
            }
        }
        for (acc, total) in whole.iter_mut().zip(&mut self.whole_sums) {
            if let Some(total) = total.take() {
                let (Acc::SumDecimal { sum, .. } | Acc::Avg { sum, .. }) = acc else {
                    unreachable!("integer numerator")
                };
                *sum = total.decimal();
            }
        }
        Ok(())
    }
}

// The exact integer accumulator already tracks coefficient growth for
// both decimal work and spill. Never recompute precision via SQL values.
#[inline]
fn transition(
    acc: &mut Acc,
    x: i64,
    work: &mut i64,
    pending: Option<&mut Option<IntegerSum>>,
) -> Result<i64> {
    let (sum, present) = match acc {
        Acc::Count(n) => {
            *n += 1;
            return Ok(0);
        }
        Acc::SumInt { sum, seen } => {
            aggregate::add_integer(sum, seen, x)?;
            return Ok(0);
        }
        Acc::SumDecimal { sum, seen } => (sum, std::mem::replace(seen, true)),
        Acc::Avg { sum, count } => {
            let present = *count > 0;
            *count += 1;
            (sum, present)
        }
        _ => unreachable!("bound integer transition"),
    };
    let resume = || IntegerSum::resume(sum, present).expect("integer numerator");
    if let Some(slot) = pending {
        *work += slot.get_or_insert_with(resume).add(x)?;
        return Ok(0);
    }
    // A group can spill after any row. Update the resident state and
    // measure its growth before admitting another group.
    let mut total = resume();
    *work += total.add(x)?;
    *sum = total.decimal();
    Ok(total.payload_change())
}
