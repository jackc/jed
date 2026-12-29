//! One scan-order running total per floating operand. COUNT and extrema
//! can use its non-NULL count. Reserve logical states for all outputs.
use super::*;

pub(super) enum Output {
    Count,
    Sum,
    Average,
    Min,
    Max,
}

pub(super) struct Input {
    pub column: usize,
    pub ty: Word,
    pub sum: Option<ScalarType>,
    pub totals: Vec<FloatTotal>,
    pub min: Option<Vec<i64>>,
    pub max: Option<Vec<i64>>,
}

impl Input {
    pub fn new(column: usize, ty: Word) -> Self {
        Self {
            column,
            ty,
            sum: None,
            totals: vec![],
            min: None,
            max: None,
        }
    }

    pub fn output(&mut self, plan: &AggPlan) -> Option<Output> {
        Some(match *plan {
            AggPlan::SumFloat(t) | AggPlan::AvgFloat(t)
                if Word::bind(&ColType::Scalar(t))? == self.ty =>
            {
                self.sum = Some(t);
                if matches!(plan, AggPlan::SumFloat(_)) {
                    Output::Sum
                } else {
                    Output::Average
                }
            }
            AggPlan::Count => Output::Count,
            AggPlan::Min => {
                self.min.get_or_insert_default();
                Output::Min
            }
            AggPlan::Max => {
                self.max.get_or_insert_default();
                Output::Max
            }
            _ => return None,
        })
    }

    pub fn resize(&mut self, n: usize) {
        self.totals.resize(n, FloatTotal::default());
        if let Some(lo) = &mut self.min {
            lo.resize(n, 0);
        }
        if let Some(hi) = &mut self.max {
            hi.resize(n, 0);
        }
    }

    #[inline]
    pub fn add(&mut self, at: usize, bits: i64) {
        let ty = self.ty;
        let total = &mut self.totals[at];
        if let Some(lo) = &mut self.min
            && (total.count == 0 || ty.compare(bits, lo[at]).is_lt())
        {
            lo[at] = bits;
        }
        if let Some(hi) = &mut self.max
            && (total.count == 0 || ty.compare(bits, hi[at]).is_gt())
        {
            hi[at] = bits;
        }
        if let Some(width) = self.sum {
            total.add(width, ty.float(bits));
        } else {
            total.count += 1;
        }
    }

    // Group ids follow the selection in scan order, including repeated
    // keys within a window. No partial sums or reassociation.
    pub fn scatter(
        &mut self,
        node: &crate::pmap::Node,
        expr: &WordProjection,
        start: usize,
        ids: &[usize],
        selected: Option<&[u8; INTEGER_BATCH]>,
    ) -> std::result::Result<(), ()> {
        let row = |j: usize| start + selected.map_or(j, |rows| usize::from(rows[j]));
        if let Some(col) = expr.column()
            && let Some(xs) = node.packed.as_ref().and_then(|p| p.float_column(col))
        {
            for (j, &id) in ids.iter().enumerate() {
                if let Some(bits) = xs.bits(row(j)) {
                    self.add(id, bits);
                }
            }
        } else {
            let mut values = [None; INTEGER_BATCH];
            let values = &mut values[..ids.len()];
            expr.window(
                node,
                start,
                selected.map(|rows| &rows[..ids.len()]),
                values,
                |_, _| Err(()),
            )?;
            for (&id, &bits) in ids.iter().zip(values.iter()) {
                if let Some(bits) = bits {
                    self.add(id, bits);
                }
            }
        }
        Ok(())
    }
}

// The direct projection already aliases identical expressions while
// retaining all logical costs. Evaluate each once and feed its existing
// scan-order state without walking the projection chain for every row.
pub(super) struct Whole<'a> {
    filter: Option<selection::Selection>,
    positions: Vec<usize>,
    log: Option<&'a paths::PathLog>,
}

impl<'a> Whole<'a> {
    pub fn bind(
        plan: &SelectPlan,
        types: &[ColType],
        fold: &Chain,
        log: Option<&'a paths::PathLog>,
    ) -> Option<Self> {
        if !fold.folds.iter().all(|f| matches!(f, Fold::Float { .. })) {
            return None;
        }
        let stage = &fold.stages[0];
        let positions = fold
            .floats
            .iter()
            .map(|input| stage.words.iter().position(|(c, _)| *c == input.column))
            .collect::<Option<_>>()?;
        let filter = if let Some(e) = plan.filter.get() {
            Some(selection::Selection::bind(e, types, &[])?)
        } else {
            None
        };
        Some(Self {
            filter,
            positions,
            log,
        })
    }

    pub fn batch(
        &mut self,
        fold: &mut Chain,
        node: &crate::pmap::Node,
        span: std::ops::Range<usize>,
    ) -> std::result::Result<i64, ()> {
        let stage = &mut fold.stages[0];
        let (n, cost, rows) = if let Some(filter) = &mut self.filter {
            let (n, cost) = filter.evaluate(node, span.clone(), self.log).ok_or(())?;
            (n, cost, Some(&filter.rows[..n]))
        } else {
            (span.len(), 0, None)
        };
        let mut values = [None; INTEGER_BATCH];
        let values = &mut values[..n];
        for (input, &pos) in fold.floats.iter_mut().zip(&self.positions) {
            let expr = &stage.words[pos].1;
            expr.window(node, span.start, rows, values, |_, _| Err(()))?;
            if input.min.is_some() || input.max.is_some() {
                for &bits in values.iter().flatten() {
                    input.add(0, bits);
                }
            } else if let Some(width) = input.sum {
                let total = &mut input.totals[0];
                for &bits in values.iter().flatten() {
                    total.add(width, input.ty.float(bits));
                }
            } else {
                input.totals[0].count += values.iter().filter(|v| v.is_some()).count() as i64;
            }
        }
        let projected = n as i64 * stage.unit;
        stage.projected += projected;
        stage.filtered += cost;
        fold.kept += n as i64;
        Ok(cost + projected + n as i64 * fold.folds.len() as i64 * COSTS.aggregate_accumulate)
    }
}
