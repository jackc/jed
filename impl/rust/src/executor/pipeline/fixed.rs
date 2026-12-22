//! Exact, bounded decimal projections in an inline chain. Each stage writes
//! to its own range of scratch slots. Renames just forward a slot number.
use super::chain::Source;
use super::*;
use crate::costs::MEMORY_DECIMAL_GROUP;
use crate::decimal::Decimal;

#[derive(Clone, Copy)]
pub(super) struct Slot {
    pub index: usize,
    scale: u32,
}

enum Op {
    Stored(usize, i16, i128),
    Integer(IntegerInput),
    Constant(i128),
    Binary(ArithOp, Slot, Slot, i128, i128),
}

#[derive(Default)]
pub(super) struct Program {
    ops: Vec<Op>,
    pub values: Vec<Option<i128>>,
    pub columns: Vec<Option<Slot>>,
}

fn digits(x: i128) -> u32 {
    x.unsigned_abs().checked_ilog10().map_or(0, |d| d + 1)
}

fn work(d: u32) -> u32 {
    d.div_ceil(4).max(1)
}

impl Program {
    pub fn bind(&mut self, expr: &RExpr, types: &[ColType]) -> Option<Slot> {
        let (op, scale) = match expr {
            RExpr::Column(c) if self.columns.get(*c).is_some_and(Option::is_some) => {
                return self.columns[*c];
            }
            RExpr::Column(c) if let ColType::FixedDecimal { scale, .. } = types[*c] => (
                Op::Stored(
                    *c,
                    scale,
                    10_i128.checked_pow(scale.min(0).unsigned_abs().into())?,
                ),
                scale.max(0) as u32,
            ),
            RExpr::ConstDecimal(d) => (Op::Constant(d.unscaled_i128(d.scale() as i32)?), d.scale()),
            RExpr::Arith {
                op,
                lhs,
                rhs,
                result,
                kreg: None,
            } if result.is_decimal() => {
                let a = self.bind(lhs, types)?;
                let b = self.bind(rhs, types)?;
                let (s, x, y) = match op {
                    ArithOp::Add | ArithOp::Sub => {
                        let s = a.scale.max(b.scale);
                        (
                            s,
                            10_i128.checked_pow(s - a.scale)?,
                            10_i128.checked_pow(s - b.scale)?,
                        )
                    }
                    ArithOp::Mul => (a.scale + b.scale, 1, 1),
                    _ => return None,
                };
                (Op::Binary(*op, a, b, x, y), s)
            }
            _ => (Op::Integer(IntegerInput::bind(expr, types)?), 0),
        };
        if scale > 76 {
            return None;
        }
        let index = self.ops.len();
        self.ops.push(op);
        self.values.push(None);
        Some(Slot { index, scale })
    }

    pub fn eval(
        &mut self,
        range: std::ops::Range<usize>,
        row: Source<'_>,
        pending: &mut i64,
    ) -> std::result::Result<(), ()> {
        for i in range {
            self.values[i] = match self.ops[i] {
                Op::Stored(c, s, factor) => {
                    let Source::Leaf(node, j) = row else {
                        return Err(());
                    };
                    match node.decimal_at(j, c, s)? {
                        Some(x) => Some(x.checked_mul(factor).ok_or(())?),
                        None => None,
                    }
                }
                Op::Integer(input) => row.read(input).map(i128::from),
                Op::Constant(n) => Some(n),
                Op::Binary(op, a, b, fx, fy) => {
                    *pending += operator_cost(op.op_name());
                    let (Some(x), Some(y)) = (self.values[a.index], self.values[b.index]) else {
                        self.values[i] = None;
                        continue;
                    };
                    let (v, w) = if matches!(op, ArithOp::Mul) {
                        (x.checked_mul(y), work(digits(x)) * work(digits(y)))
                    } else {
                        let scale = a.scale.max(b.scale);
                        let w =
                            work((digits(x) + scale - a.scale).max(digits(y) + scale - b.scale));
                        let x = x.checked_mul(fx).ok_or(())?;
                        let y = y.checked_mul(fy).ok_or(())?;
                        (
                            if matches!(op, ArithOp::Add) {
                                x.checked_add(y)
                            } else {
                                x.checked_sub(y)
                            },
                            w,
                        )
                    };
                    *pending += i64::from(w - 1) * COSTS.decimal_work;
                    Some(v.ok_or(())?)
                }
            }
        }
        Ok(())
    }
}

// The first aggregate for a slot updates it once per row. Keep the transition
// until every logical fold has accounted for the same work and payload delta.
#[derive(Default)]
pub(super) struct Total {
    sum: i128,
    count: i64,
    groups: u32,
    before: u32,
    pub charge: i64,
}

impl Total {
    pub fn add(&mut self, x: i128, slot: Slot) -> std::result::Result<(), ()> {
        self.before = self.groups;
        let old = if self.count == 0 {
            work(slot.scale)
        } else {
            self.groups
        };
        self.charge = i64::from(old.max(work(digits(x))) - 1) * COSTS.decimal_work;
        self.sum = self.sum.checked_add(x).ok_or(())?;
        self.count += 1;
        self.groups = digits(self.sum).div_ceil(4);
        Ok(())
    }

    pub fn payload(&self) -> (usize, usize) {
        let unit = MEMORY_DECIMAL_GROUP as usize;
        (self.before as usize * unit, self.groups as usize * unit)
    }

    pub fn finish(&self, slot: Slot, avg: bool) -> Result<Value> {
        if self.count == 0 {
            return Ok(Value::Null);
        }
        let d = Decimal::from_unscaled_i128(self.sum, slot.scale as i32);
        Ok(Value::Decimal(if avg {
            d.div(&Decimal::from_i64(self.count))?
        } else {
            d.check_cap()?
        }))
    }
}
