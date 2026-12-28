//! WHERE over typed slots and borrowed text. SQL UNKNOWN
//! rejects an AND conjunct and continues an OR chain, just like FALSE.
//! An AND inside OR would require three-valued intermediate results.
use super::chain::{FloatTest, Source};
use super::*;

pub(super) enum Test {
    Integer(IntegerProjection, IntegerPredicate, i64),
    Float(Box<FloatTest>),
    Decimal(Box<fixed::Comparison>),
    Null(usize, bool),
    Prefix(usize, String, bool),
    Text(usize, CmpOp, String, usize),
    And(Box<Test>, Box<Test>),
    Or(Box<Test>, Box<Test>),
}

impl Test {
    pub(super) fn bind(
        plan: &SelectPlan,
        types: &[ColType],
        text: &[Option<usize>],
        leaf: bool,
        fixed: &mut fixed::Program,
    ) -> Option<Option<Self>> {
        // Only the leaf evaluates the full WHERE. A higher stage may have
        // pushed some or all of its tests into its child.
        let expr = if leaf {
            let Some(expr) = plan.filter.get() else {
                return Some(None);
            };
            expr
        } else {
            let Some(filter) = plan.post_join_filter() else {
                return Some(None);
            };
            let [expr] = filter.conjuncts.as_slice() else {
                return None;
            };
            *expr
        };
        Self::compile(expr, types, text, fixed, true, 16).map(Some)
    }

    fn compile(
        expr: &RExpr,
        types: &[ColType],
        text: &[Option<usize>],
        fixed: &mut fixed::Program,
        qual: bool,
        depth: usize,
    ) -> Option<Self> {
        if depth == 0 {
            return None;
        }
        let col = |e: &RExpr| match e {
            RExpr::Column(c) => text.get(*c).copied().flatten(),
            _ => None,
        };
        let mut child =
            |e: &RExpr, q| Self::compile(e, types, text, fixed, q, depth - 1).map(Box::new);
        match expr {
            RExpr::And(l, r, None) if qual => Some(Self::And(child(l, true)?, child(r, true)?)),
            RExpr::Or(l, r, None) => Some(Self::Or(child(l, false)?, child(r, false)?)),
            RExpr::IsNull {
                operand,
                negated,
                kreg: None,
            } => Some(Self::Null(col(operand)?, *negated)),
            RExpr::Like {
                lhs,
                rhs,
                negated,
                insensitive: false,
                kreg: None,
            } => {
                let RExpr::ConstText(s) = &**rhs else {
                    return None;
                };
                let prefix = s.strip_suffix('%')?;
                if prefix.contains(['%', '_', '\\']) {
                    return None;
                }
                Some(Self::Prefix(col(lhs)?, prefix.to_owned(), *negated))
            }
            RExpr::Compare {
                op,
                lhs,
                rhs,
                collation: None,
                kreg: None,
            } if col(lhs).is_some() => {
                let RExpr::ConstText(s) = &**rhs else {
                    return None;
                };
                Some(Self::Text(col(lhs)?, *op, s.clone(), s.chars().count()))
            }
            RExpr::Compare {
                op,
                lhs,
                rhs,
                collation: None,
                kreg: None,
            } => {
                if let Some((lhs, cmp)) = IntegerPredicate::comparison(expr)
                    && let Some(p) = IntegerProjection::bind(lhs, types)
                {
                    let unit = p.cost() + cmp.cost();
                    return Some(Self::Integer(p, cmp, unit));
                }
                if let Some(test) = FloatTest::bind(*op, lhs, rhs, types) {
                    return Some(Self::Float(Box::new(test)));
                }
                fixed
                    .comparison(*op, lhs, rhs, types)
                    .map(|c| Self::Decimal(Box::new(c)))
            }
            _ => None,
        }
    }

    pub(super) fn passes(
        &self,
        row: Source,
        text: &[Option<&str>],
        pending: &mut i64,
        fixed: &mut fixed::Program,
    ) -> std::result::Result<bool, ()> {
        Ok(match self {
            Self::Integer(p, cmp, unit) => {
                *pending += unit;
                cmp.passes(p.eval(|x| row.read(x))?)
            }
            Self::Float(test) => test.passes(row, pending)?,
            Self::Decimal(c) => fixed.passes(c, row, pending)?,
            Self::And(l, r) => {
                *pending += operator_cost("and");
                l.passes(row, text, pending, fixed)? && r.passes(row, text, pending, fixed)?
            }
            Self::Or(l, r) => {
                *pending += operator_cost("or");
                l.passes(row, text, pending, fixed)? || r.passes(row, text, pending, fixed)?
            }
            Self::Null(c, neg) => {
                *pending += COSTS.operator_eval;
                text[*c].is_none() != *neg
            }
            Self::Prefix(c, prefix, neg) => {
                *pending += COSTS.operator_eval;
                text[*c].is_some_and(|s| s.starts_with(prefix) != *neg)
            }
            Self::Text(c, op, k, width) => {
                *pending += operator_cost(op.op_name());
                let Some(s) = text[*c] else { return Ok(false) };
                if *width > 1 {
                    *pending += compare_charge(s.chars().count(), *width)
                }
                match op {
                    CmpOp::Eq => s == k,
                    CmpOp::Ne => s != k,
                    CmpOp::Lt => s < k.as_str(),
                    CmpOp::Gt => s > k.as_str(),
                    CmpOp::Le => s <= k.as_str(),
                    CmpOp::Ge => s >= k.as_str(),
                }
            }
        })
    }
}

pub(super) fn compare_charge(a: usize, b: usize) -> i64 {
    COSTS.varlen_compare * a.min(b).saturating_sub(1) as i64
}
