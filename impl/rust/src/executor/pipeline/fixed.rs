//! Exact, bounded decimal expressions in an inline chain. Each stage writes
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

// Keep the operand program separate from every other short-circuit
// branch and the projection, which may be skipped by WHERE or OFFSET.
pub(super) struct Comparison {
    range: std::ops::Range<usize>,
    op: CmpOp,
    a: Slot,
    b: Slot,
    fx: i128,
    fy: i128,
    base: i64,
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

pub(super) fn payload(x: i128) -> usize {
    digits(x).div_ceil(4) as usize * MEMORY_DECIMAL_GROUP as usize
}

impl Slot {
    pub fn value(self, coefficient: Option<i128>) -> Value {
        coefficient.map_or(Value::Null, |x| {
            Value::Decimal(Decimal::from_unscaled_i128(x, self.scale as i32))
        })
    }
}

fn work(d: u32) -> u32 {
    d.div_ceil(4).max(1)
}

fn alignment(a: Slot, b: Slot) -> Option<(u32, i128, i128)> {
    let s = a.scale.max(b.scale);
    Some((
        s,
        10_i128.checked_pow(s - a.scale)?,
        10_i128.checked_pow(s - b.scale)?,
    ))
}

fn aligned_work(a: Slot, b: Slot, x: i128, y: i128) -> u32 {
    let scale = a.scale.max(b.scale);
    work((digits(x) + scale - a.scale).max(digits(y) + scale - b.scale))
}

impl Program {
    pub fn comparison(
        &mut self,
        op: CmpOp,
        lhs: &RExpr,
        rhs: &RExpr,
        types: &[ColType],
    ) -> Option<Comparison> {
        let start = self.ops.len();
        let mut bindings = Bindings::default();
        let a = self.bind(lhs, types, &mut bindings)?;
        let b = self.bind(rhs, types, &mut bindings)?;
        // Two integer operands never owe decimal work.
        if matches!(self.ops[a.index], Op::Integer(_))
            && matches!(self.ops[b.index], Op::Integer(_))
        {
            return None;
        }
        let (_, fx, fy) = alignment(a, b)?;
        Some(Comparison {
            range: start..self.ops.len(),
            op,
            a,
            b,
            fx,
            fy,
            base: bindings.base + operator_cost(op.op_name()),
        })
    }

    pub fn passes(
        &mut self,
        c: &Comparison,
        row: Source<'_>,
        pending: &mut i64,
    ) -> std::result::Result<bool, ()> {
        *pending += c.base;
        self.eval(c.range.clone(), row, pending)?;
        let (Some(x), Some(y)) = (self.values[c.a.index], self.values[c.b.index]) else {
            return Ok(false);
        };
        *pending += i64::from(aligned_work(c.a, c.b, x, y) - 1) * COSTS.decimal_work;
        let x = x.checked_mul(c.fx).ok_or(())?;
        let y = y.checked_mul(c.fy).ok_or(())?;
        Ok(match c.op {
            CmpOp::Eq => x == y,
            CmpOp::Ne => x != y,
            CmpOp::Lt => x < y,
            CmpOp::Gt => x > y,
            CmpOp::Le => x <= y,
            CmpOp::Ge => x >= y,
        })
    }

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
                    ArithOp::Add | ArithOp::Sub => alignment(a, b)?,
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
        slot.value(self.values[slot.index])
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
                        let w = aligned_work(a, b, x, y);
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

// Decimal storage and work depend on groups of four digits. Avoid a
// full integer logarithm for the common small coefficients.
#[inline]
fn coefficient_groups(x: i128) -> u32 {
    match x.unsigned_abs() {
        0 => 0,
        1..=9_999 => 1,
        10_000..=99_999_999 => 2,
        100_000_000..=999_999_999_999 => 3,
        _ => digits(x).div_ceil(4),
    }
}

impl Total {
    #[inline]
    pub fn add(&mut self, x: i128, slot: Slot) -> std::result::Result<(), ()> {
        self.before = self.groups;
        let old = if self.count == 0 {
            work(slot.scale)
        } else {
            self.groups
        };
        self.charge = i64::from(old.max(coefficient_groups(x).max(1)) - 1) * COSTS.decimal_work;
        self.sum = self.sum.checked_add(x).ok_or(())?;
        self.count += 1;
        self.groups = coefficient_groups(self.sum);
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
