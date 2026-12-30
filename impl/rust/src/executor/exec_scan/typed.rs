//! Ordered integer transitions over a bounded expression window. Group
//! entries live in the ordinary table, including at a mid-window spill.
mod expressions;
mod floats;
mod mixed;
pub(super) use floats::FloatWindow;
pub(super) use mixed::MixedWindow;
pub(in crate::executor) use mixed::ProjectedFold;

use super::*;
use crate::pmap::Node;
pub(in crate::executor) use expressions::Program;
use host_batch::{ArithmeticFold, FoldWindow};
use pipeline::IntegerSum;

// Cache only ordinals. The representative in the table remains authoritative.
// The separate NULL entry leaves every signed word available as a key.
const BUCKETS: usize = 256;

struct CachedKey {
    col: usize,
    ty: ScalarType,
    words: Vec<i64>,
    decoded: bool,
    recent: Box<[(i64, usize)]>,
    null: Option<usize>,
    scratch: Row,
}

// The resident table already owns canonical tuple equality and the
// original typed representatives. A single integer additionally benefits
// from direct-mapped hits. Other fixed-width keys share ordinary lookup.
enum Keys {
    Integer(CachedKey),
    Tuple { columns: Vec<usize>, scratch: Row },
}

impl Keys {
    fn bind(key_cols: &[usize], types: &[ColType]) -> Option<Option<Self>> {
        Self::bind_source(key_cols, types, false)
    }

    fn bind_source(key_cols: &[usize], types: &[ColType], sealed: bool) -> Option<Option<Self>> {
        Some(match key_cols {
            [] => None,
            [c] if let Some(ty) = pipeline::integer_slot(types.get(*c)?) => {
                Some(Self::Integer(CachedKey {
                    col: *c,
                    ty,
                    words: vec![0; expressions::ROWS],
                    decoded: false,
                    recent: vec![(0, usize::MAX); BUCKETS].into_boxed_slice(),
                    null: None,
                    scratch: Row::new(),
                }))
            }
            cols if cols.len() <= expressions::SLOTS
                && cols.iter().all(|&c| {
                    types.get(c).is_some_and(|t| {
                        pipeline::word_carrier(t).is_some()
                            || (sealed && (stored_byte_key(t).is_some()
                                || matches!(t, ColType::Scalar(s) if s.is_text() || s.is_decimal())))
                    })
                }) =>
            {
                Some(Self::Tuple {
                    columns: cols.to_vec(),
                    scratch: Row::with_capacity(cols.len()),
                })
            }
            _ => return None,
        })
    }

    fn decode(&mut self, node: &Node, span: std::ops::Range<usize>, table: &GroupTable) {
        if let Self::Integer(key) = self {
            key.decode(node, span, table);
        }
    }

    #[inline]
    fn group(
        &mut self,
        table: &mut GroupTable,
        node: &Node,
        i: usize,
        offset: usize,
        meter: &mut Meter,
        rejected: &mut bool,
    ) -> Result<usize> {
        let read = |c| node.col_at(i, c);
        match self {
            Self::Integer(key) => {
                let value = key.read(node, i, offset);
                key.cached(table, value, meter, rejected, read)
            }
            Self::Tuple { columns, scratch } => {
                scratch.clear();
                for &c in columns.iter() {
                    scratch.push(read(c)?);
                }
                table.group(scratch, meter, rejected)
            }
        }
    }

    #[inline]
    fn projected(
        &mut self,
        table: &mut GroupTable,
        cols: pipeline::BoundColumns<'_>,
        expressions: &[Program],
        i: usize,
        meter: &mut Meter,
        rejected: &mut bool,
    ) -> Result<usize> {
        let computed = |c: usize| expressions[c - cols.types.len()].read(0, i, &mut 0);
        let value = |c: usize| {
            if c < cols.types.len() {
                cols.value(c, i)
            } else {
                Ok(computed(c).map_or(Value::Null, Value::Int))
            }
        };
        match self {
            Self::Integer(key) => {
                let word = if key.col < cols.types.len() {
                    cols.get(key.col, i)
                } else {
                    computed(key.col)
                };
                key.cached(table, word, meter, rejected, value)
            }
            Self::Tuple { columns, scratch } => {
                scratch.clear();
                for &c in columns.iter() {
                    scratch.push(value(c)?);
                }
                charge_hash_keys(meter, scratch.iter())?;
                table.group(scratch, meter, rejected)
            }
        }
    }
}

impl CachedKey {
    fn decode(&mut self, node: &Node, span: std::ops::Range<usize>, table: &GroupTable) {
        self.decoded = node.packed.as_ref().is_some_and(|packed| {
            let len = span.len();
            pipeline::selection::decode(
                packed,
                self.col,
                span,
                &mut self.words[..len],
                table.db.paths.as_deref(),
            )
        });
    }

    #[inline]
    fn read(&self, node: &Node, i: usize, offset: usize) -> Option<i64> {
        if self.decoded {
            let x = self.words[offset];
            (x != i64::MAX || self.ty.class_body_width() == 8 && !node.col_is_null(i, self.col))
                .then_some(x)
        } else {
            node.integer_at(i, self.col, self.ty)
        }
    }

    #[inline]
    fn cached(
        &mut self,
        table: &mut GroupTable,
        key: Option<i64>,
        meter: &mut Meter,
        rejected: &mut bool,
        representative: impl FnOnce(usize) -> Result<Value>,
    ) -> Result<usize> {
        if let Some(x) = key {
            let (word, g) = self.recent[pipeline::integer_bucket(x, BUCKETS)];
            if word == x && g != usize::MAX {
                return Ok(g);
            }
        } else if let Some(g) = self.null {
            return Ok(g);
        }
        self.lookup(table, representative(self.col)?, key, meter, rejected)
    }

    #[inline(never)]
    fn lookup(
        &mut self,
        table: &mut GroupTable,
        representative: Value,
        key: Option<i64>,
        meter: &mut Meter,
        rejected: &mut bool,
    ) -> Result<usize> {
        // A stored integer key has zero hash payload. Only a miss
        // needs the original typed representative and the ordinary map.
        self.scratch.clear();
        self.scratch.push(representative);
        let g = table.group(&mut self.scratch, meter, rejected)?;
        if let Some(x) = key {
            self.recent[pipeline::integer_bucket(x, BUCKETS)] = (x, g);
        } else {
            self.null = Some(g);
        }
        Ok(g)
    }
}

pub(super) struct IntegerWindow<'a> {
    arithmetic: &'a [Option<ArithmeticFold<'a>>],
    keys: Option<Keys>,
    // Only a winning extremum leaves this window as a typed SQL value.
    tags: Vec<Option<HostEntry>>,
    whole_sums: Vec<Option<IntegerSum>>,
    budget: i64,
}

#[derive(Default)]
pub(super) struct Progress {
    pub read: usize,
    pub kept: usize,
    pub work: i64,
    pub skipped: i64,
}

impl<'a> IntegerWindow<'a> {
    pub fn bind(
        plan: &SelectPlan,
        key_cols: &[usize],
        types: &[ColType],
        arithmetic: Option<&'a [Option<ArithmeticFold<'a>>]>,
        work_mem: usize,
    ) -> Option<Self> {
        if !plan.agg_specs.iter().all(|s| match s.plan {
            AggPlan::Count | AggPlan::SumInt | AggPlan::SumDecimal | AggPlan::Avg => true,
            // A bare lane's carrier can also represent a date or a
            // nominal host value. Only a declared SQL integer may
            // escape as Value::Int. Registered expressions keep their
            // declared result tag and ordering checks below.
            AggPlan::Min | AggPlan::Max => {
                arithmetic.is_none()
                    || match &s.operand {
                        Some(RExpr::HostFunc {
                            result: SigType::Scalar(t),
                            generic: None,
                            ..
                        }) => t.is_integer(),
                        Some(RExpr::Arith { result, .. } | RExpr::Neg { result, .. }) => {
                            result.is_integer()
                        }
                        _ => false,
                    }
            }
            _ => false,
        }) {
            return None;
        }
        let keys = Keys::bind(key_cols, types)?;
        let mut tags = Vec::new();
        for (i, spec) in plan.agg_specs.iter().enumerate() {
            if matches!(spec.plan, AggPlan::Min | AggPlan::Max)
                && let Some(tag) = pipeline::integer_tag(spec.operand.as_ref()?, types)
            {
                if !tag.comparable() || tag.custom_key() {
                    return None;
                }
                tags.resize(i + 1, None);
                tags[i] = Some(tag.clone());
            }
        }
        Some(Self {
            arithmetic: arithmetic.unwrap_or_default(),
            tags,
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
        program: Option<&Program>,
        node: &Node,
        span: std::ops::Range<usize>,
        keep: Option<&[bool]>,
        mut table: Option<&mut GroupTable>,
        whole: &mut [Acc],
        meter: &mut Meter,
        progress: &mut Progress,
    ) -> Result<()> {
        if let Some(program) = program
            && table.is_none()
            && !whole.iter().any(|acc| matches!(acc, Acc::SumInt { .. }))
        {
            progress.read = span.len();
            progress.kept = program.selected;
            progress.work = program.reduce(whole, &self.tags)?;
            return Ok(());
        }
        // A whole-table numerator can stay in integer form until the
        // next checkpoint. Resume lazily from the ordinary accumulator
        // on the first present value, including after a fallback row.
        self.whole_sums.resize_with(whole.len(), || None);
        if let Some(groups) = table.as_deref() {
            self.keys
                .as_mut()
                .unwrap()
                .decode(node, span.clone(), groups);
        }
        let read = |si, i, offset, meter: &mut Meter, work: &mut i64| {
            if let Some(program) = program {
                Ok(program.read(si, offset, work))
            } else {
                window.integer(si, self.arithmetic, node, i, offset, meter, work)
            }
        };
        for (offset, i) in span.enumerate() {
            progress.read += 1;
            if keep.is_some_and(|mask| !mask[offset]) {
                continue;
            }
            // Raw callback outcomes retain original offsets. Bound
            // expression slots from either source are compact.
            let input = if program.is_some() {
                progress.kept
            } else {
                offset
            };
            progress.kept += 1;
            let work = &mut progress.work;
            if let Some(groups) = table.as_deref_mut() {
                let mut rejected = false;
                let g = self.keys.as_mut().unwrap().group(
                    groups,
                    node,
                    i,
                    offset,
                    meter,
                    &mut rejected,
                )?;
                let n = groups.plan.agg_specs.len();
                let mut step = |si: usize, x, work: &mut i64| -> Result<()> {
                    let delta =
                        transition(&mut groups.groups[g].1[si], x, work, None, &self.tags, si)?;
                    if groups.bounded && delta != 0 {
                        groups.resize(delta, &mut rejected);
                    }
                    Ok(())
                };
                if let Some(values) = program.and_then(|p| p.group_values(input, work)) {
                    for (si, value) in values.enumerate() {
                        if let Some(x) = value {
                            step(si, x, work)?;
                        }
                    }
                } else {
                    for si in 0..n {
                        if let Some(x) = read(si, i, input, meter, work)? {
                            step(si, x, work)?;
                        }
                    }
                }
                if groups.bounded && (rejected || groups.resident > self.budget) {
                    groups.handover()?;
                    break;
                }
            } else {
                for (si, acc) in whole.iter_mut().enumerate() {
                    if let Some(x) = read(si, i, input, meter, work)? {
                        transition(acc, x, work, Some(&mut self.whole_sums[si]), &self.tags, si)?;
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
    tags: &[Option<HostEntry>],
    si: usize,
) -> Result<i64> {
    let (sum, present) = match acc {
        Acc::Count(n) => {
            *n += 1;
            return Ok(0);
        }
        Acc::MinMax { cur, is_min, .. } => {
            if cur
                .as_ref()
                .and_then(engine_kernel::kernel_int_arg)
                .is_none_or(|old| if *is_min { x < old } else { x > old })
            {
                *cur = Some(match tags.get(si) {
                    Some(Some(tag)) => crate::host_type::host_int_value_of(tag, x),
                    _ => Value::Int(x),
                });
            }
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
    Ok(IntegerSum::add_grouped(sum, x, work))
}
