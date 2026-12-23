//! Exact, bounded decimal projections in an inline chain. Each stage writes
//! to its own range of scratch slots. Renames just forward a slot number.
use super::chain::Source;
use super::*;
use crate::costs::MEMORY_DECIMAL_GROUP;
use crate::decimal::Decimal;
use std::collections::HashMap;

#[derive(Clone, Copy)]
pub(super) struct Slot {
    pub index: usize,
    scale: u32,
}

enum Op {
    Stored(usize, i16, i128),
    Integer(IntegerInput),
    Constant(i128),
    Binary(ArithOp, Slot, Slot, i128, i128, i64),
}

// Children are bound first, so their slot numbers identify the ordered
// operands. A column ordinal is only meaningful within this stage.
#[derive(PartialEq, Eq, Hash)]
enum Key {
    Column(usize),
    Integer(i64),
    Decimal(i128, u32),
    Binary(ArithOp, usize, usize),
}

#[derive(Default)]
pub(super) struct Bindings {
    slots: HashMap<Key, Slot>,
    pub base: i64,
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
    pub fn bind(&mut self, expr: &RExpr, types: &[ColType], stage: &mut Bindings) -> Option<Slot> {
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
                let a = self.bind(lhs, types, stage)?;
                let b = self.bind(rhs, types, stage)?;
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
                stage.base += operator_cost(op.op_name());
                (Op::Binary(*op, a, b, x, y, COSTS.decimal_work), s)
            }
            _ => (Op::Integer(IntegerInput::bind(expr, types)?), 0),
        };
        if scale > 76 {
            return None;
        }
        let key = match op {
            Op::Stored(c, ..) | Op::Integer(IntegerInput::Column(c, _)) => Key::Column(c),
            Op::Integer(IntegerInput::Literal(n)) => Key::Integer(n),
            Op::Constant(n) => Key::Decimal(n, scale),
            Op::Binary(op, a, b, ..) => Key::Binary(op, a.index, b.index),
        };
        if let Some(&slot) = stage.slots.get(&key) {
            // Each occurrence owes variable work for non-NULL inputs.
            if let Op::Binary(.., unit) = &mut self.ops[slot.index] {
                *unit += COSTS.decimal_work;
            }
            return Some(slot);
        }
        let slot = Slot {
            index: self.ops.len(),
            scale,
        };
        stage.slots.insert(key, slot);
        self.ops.push(op);
        self.values.push(None);
        Some(slot)
    }

    // Bound coefficients and scales are inside the SQL format caps.
    // Only an emitted row needs a decimal with its own display scale.
    pub fn output(&self, slot: Slot) -> Value {
        self.values[slot.index].map_or(Value::Null, |x| {
            Value::Decimal(Decimal::from_unscaled_i128(x, slot.scale as i32))
        })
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
                Op::Binary(op, a, b, fx, fy, unit) => {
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
                    *pending += i64::from(w - 1) * unit;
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

    pub fn finish(&self, slot: Slot, avg: bool) -> Result<Option<Decimal>> {
        if self.count == 0 {
            return Ok(None);
        }
        let d = Decimal::from_unscaled_i128(self.sum, slot.scale as i32);
        Ok(Some(if avg {
            d.div(&Decimal::from_i64(self.count))?
        } else {
            d.check_cap()?
        }))
    }
}
