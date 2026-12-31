//! Bounded integer expressions over columns and typed callback outputs.
//! Operations run over selected rows, ahead of any accumulator changes.
//! A checked fault leaves the entire window to the ordered SQL evaluator.
use super::*;
use pipeline::IntegerInput;

pub(super) const ROWS: usize = 256;
pub(super) const SLOTS: usize = 64;

#[derive(Clone, Copy, PartialEq)]
enum Op {
    Column(usize, ScalarType),
    Call(usize),
    Constant(Option<i64>),
    Cast(usize, ScalarType),
    Binary(ArithOp, usize, usize, ScalarType),
}

struct Output {
    slot: usize,
    units: i64,
    // Only a non-trapping bound value is eligible as a default. Its
    // conversion still costs work only where the first argument is NULL.
    otherwise: Option<(Option<i64>, i64)>,
}

pub(in crate::executor) struct Program {
    ops: Vec<Op>,
    slots: Vec<Vec<Option<i64>>>,
    outputs: Vec<Output>,
    group_units: Option<i64>,
    pub(super) selected: usize,
    pub(in crate::executor) bound: i64,
}

struct Binder<'a> {
    types: &'a [ColType],
    params: &'a [Value],
    remaining: usize,
    units: i64,
    ops: Vec<Op>,
    calls: Option<(&'a HostBatch, &'a Engine)>,
}

impl Binder<'_> {
    fn intern(&mut self, op: Op) -> usize {
        // Identical trees, including each intermediate width, may share
        // the work. The price of each occurrence is already included.
        if let Some(i) = self.ops.iter().position(|&o| o == op) {
            return i;
        }
        self.ops.push(op);
        self.ops.len() - 1
    }

    fn bind(&mut self, e: &RExpr) -> Option<usize> {
        self.remaining = self.remaining.checked_sub(1)?;
        let op = match e {
            RExpr::HostFunc { .. } => {
                let (batch, db) = self.calls?;
                let (id, ty) = batch.numeric_input(e, db, &mut self.units)?;
                if !ty.is_integer() {
                    return None;
                }
                // The call site, not its argument list, identifies
                // this input even when another call shares the gather.
                Op::Call(id)
            }
            RExpr::Arith {
                op,
                lhs,
                rhs,
                result,
                ..
            } if result.is_integer() => {
                self.units = self.units.checked_add(operator_cost(op.op_name()))?;
                Op::Binary(*op, self.bind(lhs)?, self.bind(rhs)?, *result)
            }
            RExpr::Neg {
                operand, result, ..
            } if result.is_integer() => {
                self.units = self.units.checked_add(operator_cost("neg"))?;
                Op::Binary(
                    ArithOp::Sub,
                    self.intern(Op::Constant(Some(0))),
                    self.bind(operand)?,
                    *result,
                )
            }
            RExpr::Cast {
                inner,
                target,
                to_entry: None,
                ..
            } if target.is_integer() => {
                self.units = self.units.checked_add(COSTS.operator_eval)?;
                let source = self.bind(inner)?;
                if let Op::Constant(value) = self.ops[source] {
                    if value.is_some_and(|n| !target.in_range(n)) {
                        return None;
                    }
                    return Some(source);
                }
                Op::Cast(source, *target)
            }
            RExpr::ConstNull => Op::Constant(None),
            RExpr::Param(i) => Op::Constant(match self.params.get(*i)? {
                Value::Null => None,
                Value::Int(x) => Some(*x),
                // A nominal parameter can escape via MIN/MAX or COALESCE.
                // Retain its original value with the general evaluator.
                _ => return None,
            }),
            _ => match IntegerInput::bind(e, self.types)? {
                IntegerInput::Column(c, ty) => Op::Column(c, ty),
                IntegerInput::Literal(x) => Op::Constant(Some(x)),
            },
        };
        Some(self.intern(op))
    }

    fn operand(&mut self, e: &RExpr) -> Option<Output> {
        self.units = 0;
        if let RExpr::Coalesce {
            args,
            coerce_decimal: false,
        } = e
        {
            let [first, other] = args.as_slice() else {
                return None;
            };
            self.remaining = self.remaining.checked_sub(1)?;
            let slot = self.bind(first)?;
            let units = self.units;
            let alt = self.bind(other)?;
            let Op::Constant(x) = self.ops[alt] else {
                return None;
            };
            let otherwise = Some((x, self.units - units));
            return Some(Output {
                slot,
                units: units.checked_add(COSTS.operator_eval)?,
                otherwise,
            });
        }
        let slot = self.bind(e)?;
        Some(Output {
            slot,
            units: self.units,
            otherwise: None,
        })
    }
}

impl Program {
    pub(in crate::executor::exec_scan) fn bind(
        specs: &[AggSpec],
        types: &[ColType],
        params: &[Value],
        grouped: bool,
        calls: Option<(&HostBatch, &Engine)>,
    ) -> Option<Self> {
        if specs.len() > SLOTS
            || calls.is_none()
                && !specs.iter().any(|s| {
                    matches!(
                        s.operand,
                        Some(
                            RExpr::Arith { .. }
                                | RExpr::Neg { .. }
                                | RExpr::Cast { .. }
                                | RExpr::Coalesce { .. }
                        )
                    )
                })
        {
            return None;
        }
        Self::compile(specs, types, params, grouped, calls)
    }

    /// Mixed windows may need a single column in its own selection.
    pub(super) fn compile(
        specs: &[AggSpec],
        types: &[ColType],
        params: &[Value],
        grouped: bool,
        calls: Option<(&HostBatch, &Engine)>,
    ) -> Option<Self> {
        let mut b = Binder {
            types,
            params,
            remaining: SLOTS,
            units: 0,
            ops: vec![],
            calls,
        };
        let mut outputs = Vec::new();
        let mut bound = if grouped { COSTS.state_entry } else { 0 };
        let mut group_units = grouped.then_some(0i64);
        for s in specs {
            let output = b.operand(s.operand.as_ref()?)?;
            bound = bound
                .checked_add(output.units)?
                .checked_add(output.otherwise.map_or(0, |x| x.1))?;
            if matches!(s.plan, AggPlan::SumDecimal | AggPlan::Avg) {
                bound = bound.checked_add(9 * COSTS.decimal_work)?;
            }
            // A checked SUM may stop mid-row. Conditional alternatives
            // also need the actual positions reached by that operand.
            if matches!(s.plan, AggPlan::SumInt) || output.otherwise.is_some() {
                group_units = None;
            } else if let Some(total) = &mut group_units {
                *total += output.units;
            }
            outputs.push(output);
        }
        Self::finish(b, outputs, group_units, bound)
    }

    // A computed input slot is independent of any particular aggregate.
    // It must have a fixed price, even for a strict NULL argument.
    pub(in crate::executor) fn computed(
        expr: &RExpr,
        types: &[ColType],
        params: &[Value],
    ) -> Option<Self> {
        let mut b = Binder {
            types,
            params,
            remaining: SLOTS,
            units: 0,
            ops: Vec::new(),
            calls: None,
        };
        let slot = b.bind(expr)?;
        let units = b.units;
        Self::finish(
            b,
            vec![Output {
                slot,
                units,
                otherwise: None,
            }],
            None,
            units,
        )
    }

    fn finish(
        b: Binder,
        outputs: Vec<Output>,
        group_units: Option<i64>,
        bound: i64,
    ) -> Option<Self> {
        if b.ops.len() > SLOTS {
            return None;
        }
        let slots = b
            .ops
            .iter()
            .map(|op| match op {
                Op::Constant(x) => vec![*x; ROWS],
                _ => vec![None; ROWS],
            })
            .collect();
        Some(Self {
            ops: b.ops,
            slots,
            outputs,
            group_units,
            selected: 0,
            bound,
        })
    }

    pub(in crate::executor) fn slots(&self) -> usize {
        self.ops.len()
    }

    pub(in crate::executor::exec_scan) fn prepare(
        &mut self,
        node: &Node,
        span: std::ops::Range<usize>,
        keep: Option<&[bool]>,
        log: Option<&paths::PathLog>,
        calls: Option<(&HostBatch, &Engine)>,
    ) -> std::result::Result<(), ()> {
        let mut scratch = [0; ROWS];
        self.evaluate(span.len(), keep, calls, |c, ty, rows, dst| {
            let pos = |i| rows.map_or(i, |r| r[i] as usize);
            if let Some(p) = &node.packed
                && pipeline::selection::decode(p, c, span.clone(), &mut scratch[..span.len()], log)
            {
                let wide = ty.class_body_width() == 8;
                for (j, x) in dst.iter_mut().enumerate() {
                    let k = pos(j);
                    let v = scratch[k];
                    *x = (v != i64::MAX || wide && !node.col_is_null(span.start + k, c))
                        .then_some(v);
                }
            } else {
                for (j, x) in dst.iter_mut().enumerate() {
                    *x = node.integer_at(span.start + pos(j), c, ty);
                }
            }
        })
    }

    pub(in crate::executor) fn prepare_projected(
        &mut self,
        input: pipeline::BoundColumns<'_>,
        keep: Option<&[bool]>,
        calls: Option<(&HostBatch, &Engine)>,
    ) -> std::result::Result<(), ()> {
        self.evaluate(input.rows.len(), keep, calls, |c, _, rows, dst| {
            for (i, x) in dst.iter_mut().enumerate() {
                *x = input.get(c, rows.map_or(i, |r| r[i] as usize));
            }
        })
    }

    // A joined projection can supply columns directly from positions,
    // without a temporary row or a second program for composed arithmetic.
    pub(in crate::executor) fn project(
        &mut self,
        len: usize,
        mut read: impl FnMut(usize, usize) -> Option<i64>,
    ) -> std::result::Result<&[Option<i64>], ()> {
        self.evaluate(len, None, None, |c, _, _, dst| {
            for (i, x) in dst.iter_mut().enumerate() {
                *x = read(c, i);
            }
        })?;
        Ok(&self.slots[self.outputs[0].slot][..len])
    }

    fn evaluate(
        &mut self,
        len: usize,
        keep: Option<&[bool]>,
        calls: Option<(&HostBatch, &Engine)>,
        mut read: impl FnMut(usize, ScalarType, Option<&[u8]>, &mut [Option<i64>]),
    ) -> std::result::Result<(), ()> {
        // Dense arithmetic over compact positions avoids evaluating rejected
        // expressions and revisiting the mask at every operation.
        let mut rows = [0u8; ROWS];
        let n = if let Some(bits) = keep {
            let mut n = 0;
            for (j, &bit) in bits.iter().enumerate() {
                rows[n] = j as u8;
                n += usize::from(bit);
            }
            n
        } else {
            len
        };
        self.selected = n;
        for (i, &op) in self.ops.iter().enumerate() {
            let (args, out) = self.slots.split_at_mut(i);
            let dst = &mut out[0][..n];
            match op {
                Op::Constant(_) => (),
                Op::Call(id) => {
                    let (batch, db) = calls.ok_or(())?;
                    batch.read_numeric(id, db, keep.map(|_| &rows[..n]), dst)?;
                }
                Op::Column(c, ty) => read(c, ty, keep.map(|_| &rows[..n]), dst),
                Op::Cast(a, ty) => {
                    dst.copy_from_slice(&args[a][..n]);
                    if dst.iter().flatten().any(|&v| !ty.in_range(v)) {
                        return Err(());
                    }
                }
                Op::Binary(op, a, b, ty) => {
                    let lhs = &args[a][..n];
                    let rhs = &args[b][..n];
                    for ((x, &l), &r) in dst.iter_mut().zip(lhs).zip(rhs) {
                        *x = match (l, r) {
                            (Some(l), Some(r)) => Some(pipeline::checked_integer(op, ty, l, r)?),
                            _ => None,
                        };
                    }
                }
            }
        }
        Ok(())
    }

    // The complete input expressions have succeeded. A checked i64 SUM
    // still needs row order for possible errors. All other admitted
    // accumulators can consume one compact lane at a time.
    pub(super) fn reduce(&self, whole: &mut [Acc], tags: &[Option<HostEntry>]) -> Result<i64> {
        let mut work = 0;
        let mut compact = [0i64; ROWS];
        for (si, (acc, out)) in whole.iter_mut().zip(&self.outputs).enumerate() {
            work += self.selected as i64 * out.units;
            let input = &self.slots[out.slot][..self.selected];
            if let Acc::Count(count) = acc {
                let present = input.iter().filter(|v| v.is_some()).count();
                *count += present as i64;
                if let Some((fallback, charge)) = out.otherwise {
                    let missing = (self.selected - present) as i64;
                    work += missing * charge;
                    if fallback.is_some() {
                        *count += missing;
                    }
                }
                continue;
            }
            let mut n = 0;
            for &value in input {
                if let Some(x) = value.or_else(|| {
                    let (fallback, charge) = out.otherwise?;
                    work += charge;
                    fallback
                }) {
                    compact[n] = x;
                    n += 1;
                }
            }
            if n == 0 {
                continue;
            }
            let values = compact[..n].iter().copied();
            if let Acc::MinMax { is_min, .. } = acc {
                let x = if *is_min { values.min() } else { values.max() };
                transition(acc, x.unwrap(), &mut work, None, tags, si)?;
            } else {
                work += host_batch::integers(acc, values)?;
            }
        }
        Ok(work)
    }

    #[inline]
    pub(super) fn group_values(
        &self,
        row: usize,
        work: &mut i64,
    ) -> Option<impl Iterator<Item = Option<i64>> + '_> {
        *work += self.group_units?;
        Some(
            self.outputs
                .iter()
                .map(move |out| self.slots[out.slot][row]),
        )
    }

    #[inline]
    pub(in crate::executor) fn read(&self, si: usize, j: usize, work: &mut i64) -> Option<i64> {
        let o = &self.outputs[si];
        *work += o.units;
        self.slots[o.slot][j].or_else(|| {
            let (v, price) = o.otherwise?;
            *work += price;
            v
        })
    }
}

// FILTER and CASE both select the TRUE positions of a comparison.
// Compute either side only on positions surviving the outer selection.
pub(super) struct Comparison {
    left: Program,
    right: Program,
    op: CmpOp,
    pub(super) cost: i64,
}

impl Comparison {
    pub(super) fn bind(e: &RExpr, types: &[ColType], params: &[Value]) -> Option<Self> {
        let RExpr::Compare {
            lhs,
            rhs,
            op,
            collation: None,
            kreg: None,
            ..
        } = e
        else {
            return None;
        };
        let left = Program::computed(lhs, types, params)?;
        let right = Program::computed(rhs, types, params)?;
        let cost = left.bound + right.bound + operator_cost(op.op_name());
        Some(Self {
            left,
            right,
            op: *op,
            cost,
        })
    }

    pub(super) fn slots(&self) -> usize {
        self.left.slots() + self.right.slots()
    }

    pub(super) fn select(
        &mut self,
        cols: pipeline::BoundColumns<'_>,
        keep: Option<&[bool]>,
        bits: &mut [bool],
    ) -> std::result::Result<(), ()> {
        self.left.prepare_projected(cols, keep, None)?;
        self.right.prepare_projected(cols, keep, None)?;
        let mut pos = 0;
        for (i, pass) in bits.iter_mut().enumerate() {
            if keep.is_some_and(|k| !k[i]) {
                *pass = false;
                continue;
            }
            *pass = self.right.read(0, pos, &mut 0).is_some_and(|rhs| {
                pipeline::IntegerPredicate::new(self.op, rhs).passes(self.left.read(0, pos, &mut 0))
            });
            pos += 1;
        }
        Ok(())
    }
}

// CASE is a pair of independent selections. Evaluate the branch programs
// only on the positions chosen by the predicate, preserving checked errors
// and charging each selected arm separately.
pub(super) struct Case {
    condition: Comparison,
    arms: [Program; 2],
    chosen: Vec<(usize, usize)>,
    pub(super) bound: i64,
}

impl Case {
    pub(super) fn bind(e: &RExpr, types: &[ColType], params: &[Value]) -> Option<Self> {
        let RExpr::Case {
            arms,
            els,
            coerce_decimal: false,
        } = e
        else {
            return None;
        };
        let [(predicate, yes)] = arms.as_slice() else {
            return None;
        };
        let condition = Comparison::bind(predicate, types, params)?;
        let arms = [
            Program::computed(els, types, params)?,
            Program::computed(yes, types, params)?,
        ];
        let bound = COSTS.operator_eval + condition.cost + arms[0].bound.max(arms[1].bound);
        Some(Self {
            condition,
            arms,
            chosen: Vec::with_capacity(ROWS),
            bound,
        })
    }

    pub(super) fn slots(&self) -> usize {
        self.arms[0].slots() + self.arms[1].slots() + self.condition.slots()
    }

    pub(super) fn prepare(
        &mut self,
        cols: pipeline::BoundColumns<'_>,
        keep: Option<&[bool]>,
    ) -> std::result::Result<(), ()> {
        let mut selections = [[false; ROWS]; 2];
        let mut counts = [0; 2];
        let n = cols.rows.len();
        self.condition.select(cols, keep, &mut selections[1][..n])?;
        self.chosen.resize(n, (0, 0));
        for (i, choice) in self.chosen.iter_mut().enumerate() {
            if keep.is_some_and(|bits| !bits[i]) {
                continue;
            }
            let arm = usize::from(selections[1][i]);
            *choice = (arm, counts[arm]);
            counts[arm] += 1;
            selections[0][i] = arm == 0;
        }
        for (arm, bits) in self.arms.iter_mut().zip(&selections) {
            arm.prepare_projected(cols, Some(&bits[..n]), None)?;
        }
        Ok(())
    }

    pub(super) fn read(&self, offset: usize, work: &mut i64) -> Option<i64> {
        let (arm, i) = self.chosen[offset];
        *work += COSTS.operator_eval + self.condition.cost;
        self.arms[arm].read(0, i, work)
    }
}
