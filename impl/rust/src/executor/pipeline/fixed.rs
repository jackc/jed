//! Exact, bounded decimal expressions in an inline chain. Each stage writes
//! to its own range of scratch slots. Renames just forward a slot number.
use super::chain::Source;
use super::*;
use crate::costs::MEMORY_DECIMAL_GROUP;
use crate::decimal::Decimal;
use std::collections::HashMap;

// A fixed input has at most 39 coefficient digits. Even a full i64
// count adds at most 19 digits to SUM. AVG keeps the input scale or
// selects a scale for 16 significant digits (plus base-10000 rounding).
// Also cover alignment of the initial zero to the input scale.
const MAX_FIXED_SCALE: u32 = 76;
pub(in crate::executor) const DECIMAL_GROUP_BOUND: i64 = 20;
const _: () = assert!(
    DECIMAL_GROUP_BOUND * 4 >= MAX_FIXED_SCALE as i64 + 1 && DECIMAL_GROUP_BOUND * 4 >= 39 + 19
);

#[derive(Clone, Copy, PartialEq, Eq)]
pub(super) struct Slot {
    pub index: usize,
    pub scale: u32,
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
    Input,
    Stored(usize, i16, i128),
    Integer(IntegerInput),
    Checked(ArithOp, Slot, Slot, ScalarType),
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
    Checked(ArithOp, usize, usize, usize),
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

// Left-associated integer arithmetic in a projection or exact aggregate.
// Slots and packed batches check the resolved width at every step.
pub(super) struct IntegerSeries {
    pub first: IntegerInput,
    pub steps: Vec<(ArithOp, IntegerInput, ScalarType)>,
}

#[inline]
pub(in crate::executor) fn checked_integer(
    op: ArithOp,
    ty: ScalarType,
    x: i64,
    y: i64,
) -> std::result::Result<i64, ()> {
    let value = match op {
        ArithOp::Add => x.checked_add(y),
        ArithOp::Sub => x.checked_sub(y),
        ArithOp::Mul => x.checked_mul(y),
        ArithOp::Div => x.checked_div(y),
        ArithOp::Mod if y == -1 => Some(0),
        ArithOp::Mod => x.checked_rem(y),
    };
    value.filter(|&v| ty.in_range(v)).ok_or(())
}

impl Program {
    // The CTE supplies these coefficients before evaluation. Keep the
    // producer's indices reserved in both arrays, so a predicate's
    // first literal or expression cannot reuse a live input slot.
    pub fn from_inputs(columns: &[Option<Slot>], width: usize) -> Self {
        Self {
            ops: (0..width).map(|_| Op::Input).collect(),
            values: vec![None; width],
            columns: columns.to_vec(),
        }
    }

    // Only aggregate inputs admit these nodes. Other decimal
    // programs retain their own arithmetic and variable-work rules.
    pub fn bind_group(
        &mut self,
        expr: &RExpr,
        types: &[ColType],
        stage: &mut Bindings,
    ) -> Option<Slot> {
        let RExpr::Arith {
            op,
            lhs,
            rhs,
            result,
            ..
        } = expr
        else {
            return self.bind(expr, types, stage);
        };
        if !result.is_integer() {
            return self.bind(expr, types, stage);
        }
        if !matches!(op, ArithOp::Add | ArithOp::Sub | ArithOp::Mul) {
            return None;
        }
        IntegerInput::bind(rhs, types)?;
        let a = self.bind_group(lhs, types, stage)?;
        let b = self.bind(rhs, types, stage)?;
        stage.base += operator_cost(op.op_name());
        let key = Key::Checked(*op, a.index, b.index, result.class_body_width());
        let slot = *stage.slots.entry(key).or_insert_with(|| {
            let slot = Slot {
                index: self.ops.len(),
                scale: 0,
            };
            self.ops.push(Op::Checked(*op, a, b, *result));
            self.values.push(None);
            slot
        });
        Some(slot)
    }

    pub fn series(&self, mut slot: Slot) -> Option<IntegerSeries> {
        let mut steps = Vec::new();
        while let Op::Checked(op, lhs, rhs, ty) = self.ops[slot.index] {
            let Op::Integer(input) = self.ops[rhs.index] else {
                return None;
            };
            steps.push((op, input, ty));
            slot = lhs;
        }
        let Op::Integer(first) = self.ops[slot.index] else {
            return None;
        };
        steps.reverse();
        Some(IntegerSeries { first, steps })
    }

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
                ..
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
        if scale > MAX_FIXED_SCALE {
            return None;
        }
        let key = match op {
            Op::Input => unreachable!("a materialized input already has a slot"),
            Op::Stored(c, ..) | Op::Integer(IntegerInput::Column(c, _)) => Key::Column(c),
            Op::Integer(IntegerInput::Literal(n)) => Key::Integer(n),
            Op::Constant(n) => Key::Decimal(n, scale),
            Op::Binary(op, a, b, ..) => Key::Binary(op, a.index, b.index),
            Op::Checked(..) => unreachable!("only group operands bind checked integer arithmetic"),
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
                Op::Input => continue,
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
                Op::Checked(op, a, b, ty) => match (self.values[a.index], self.values[b.index]) {
                    (Some(x), Some(y)) => {
                        Some(i128::from(checked_integer(op, ty, x as i64, y as i64)?))
                    }
                    _ => None,
                },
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
    // Keep the input width and constant scale visible at each integer
    // transition, including callers that only consume the charge.
    #[inline(always)]
    pub fn add(&mut self, x: i128, scale: u32) -> std::result::Result<(), ()> {
        self.before = self.groups;
        let old = if self.count == 0 {
            work(scale)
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

    pub fn finish(&self, scale: u32, avg: bool) -> Result<Option<Decimal>> {
        if self.count == 0 {
            return Ok(None);
        }
        let d = Decimal::from_unscaled_i128(self.sum, scale as i32);
        Ok(Some(if avg {
            d.div(&Decimal::from_i64(self.count))?
        } else {
            d.check_cap()?
        }))
    }
}

/// Exact SUM over a bare integer input. At most i64::MAX i64 values
/// fit in a signed 128-bit coefficient. No scratch program is required.
#[derive(Default)]
pub(in crate::executor) struct IntegerSum(Total);

impl IntegerSum {
    /// A packed window may follow an ordinary row or a deferred value.
    /// SUM only needs to know whether any prior value was present.
    pub fn resume(sum: &Decimal, seen: bool) -> Option<Self> {
        let sum = sum.unscaled_i128(0)?;
        Some(Self(Total {
            sum,
            count: i64::from(seen),
            groups: coefficient_groups(sum),
            ..Total::default()
        }))
    }

    pub fn decimal(&self) -> Decimal {
        Decimal::from_unscaled_i128(self.0.sum, 0)
    }

    pub fn payload_change(&self) -> i64 {
        let (old, new) = self.0.payload();
        new as i64 - old as i64
    }

    pub fn add(&mut self, value: i64) -> Result<i64> {
        self.0
            .add(i128::from(value), 0)
            .map_err(|_| overflow(ScalarType::Int64))?;
        Ok(self.0.charge)
    }

    /// Resident groups may spill after any input. Keep the group's
    /// own numerator current, including on cancellation back to zero.
    #[inline]
    pub fn add_grouped(sum: &mut Decimal, value: i64, units: &mut i64) -> i64 {
        let (before, after) = sum.add_integer_input(value);
        let old = coefficient_groups(before);
        let operand = coefficient_groups(i128::from(value));
        *units += i64::from(old.max(operand).saturating_sub(1)) * COSTS.decimal_work;
        (i64::from(coefficient_groups(after)) - i64::from(old)) * MEMORY_DECIMAL_GROUP
    }

    pub fn finish(self) -> Result<Value> {
        Ok(self.0.finish(0, false)?.map_or(Value::Null, Value::Decimal))
    }
}

#[test]
fn grouped_integer_prefixes_match_ordered_cost_and_residency() {
    let mut expected = IntegerSum::default();
    let mut sum = Decimal::from_i64(0);
    for x in [
        0,
        9_999,
        1,
        -10_000,
        -99_999_999,
        -1,
        100_000_000,
        i64::MAX,
        i64::MAX,
        i64::MIN,
        i64::MIN,
        2,
        0,
    ] {
        let mut units = 0;
        let delta = IntegerSum::add_grouped(&mut sum, x, &mut units);
        assert_eq!(expected.add(x).unwrap(), units);
        assert_eq!(expected.payload_change(), delta);
        assert_eq!(expected.decimal(), sum);
    }
}
