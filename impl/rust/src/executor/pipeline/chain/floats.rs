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
            for (j, &id) in ids.iter().enumerate() {
                if let Some(bits) = expr.eval(Source::Leaf(node, row(j)))? {
                    self.add(id, bits);
                }
            }
        }
        Ok(())
    }
}
