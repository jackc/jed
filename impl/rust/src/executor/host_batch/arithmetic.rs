//! Integer expressions between prefetched callbacks and an accumulator
//! (layout-classes.md §7.4). Only the plan is shared between rows. Each
//! callback is consumed at its own position in the expression.

use super::*;
use crate::extension::{ExtensionRegistry, HostFunction, LaneScalar};
use pipeline::IntegerInput;

pub(in crate::executor) struct ArithmeticFold<'a> {
    root: IntegerExpr<'a>,
    calls: Vec<&'a Slot>,
    batch: &'a HostBatch,
    registry: &'a ExtensionRegistry,
}

enum IntegerExpr<'a> {
    Input(IntegerInput),
    Null,
    Call(&'a Slot, &'a HostFunction),
    Operation {
        op: ArithOp,
        result: ScalarType,
        host: Option<&'a HostEntry>,
        cost: i64,
        args: Box<[Self; 2]>,
    },
}

struct Binder<'a, 'b> {
    batch: &'a HostBatch,
    registry: &'a ExtensionRegistry,
    types: &'b [ColType],
    params: &'b [Value],
    calls: Vec<&'a Slot>,
    remaining: usize,
}

impl<'a> Binder<'a, '_> {
    fn bind(&mut self, e: &'a RExpr) -> Option<IntegerExpr<'a>> {
        self.remaining = self.remaining.checked_sub(1)?;
        let (op, result, cost, args) = match e {
            RExpr::Arith {
                op,
                lhs,
                rhs,
                result,
                ..
            } if result.is_integer() => (
                *op,
                *result,
                operator_cost(op.op_name()),
                [self.bind(lhs)?, self.bind(rhs)?],
            ),
            RExpr::Neg {
                operand, result, ..
            } if result.is_integer() => (
                ArithOp::Sub,
                *result,
                operator_cost("neg"),
                [
                    IntegerExpr::Input(IntegerInput::Literal(0)),
                    self.bind(operand)?,
                ],
            ),
            RExpr::HostFunc {
                result,
                generic: None,
                ..
            } => {
                let integer = match result {
                    SigType::Scalar(t) => t.is_integer(),
                    SigType::Host(h) => !h.preloaded && h.layout.is_int(),
                };
                if !integer {
                    return None;
                }
                let slot = self.batch.slot(e)?;
                self.calls.push(slot);
                return Some(IntegerExpr::Call(slot, e.host_entry(self.registry)));
            }
            RExpr::Param(i) => {
                let value = self.params.get(*i)?;
                return Some(if matches!(value, Value::Null) {
                    IntegerExpr::Null
                } else {
                    IntegerExpr::Input(IntegerInput::Literal(kernel_int_arg(value)?))
                });
            }
            RExpr::ConstNull => return Some(IntegerExpr::Null),
            _ => return IntegerInput::bind(e, self.types).map(IntegerExpr::Input),
        };
        Some(IntegerExpr::Operation {
            op,
            result,
            host: e.kreg().and_then(|k| k.host_result.as_ref()),
            cost,
            args: Box::new(args),
        })
    }
}

impl<'a> ArithmeticFold<'a> {
    pub(in crate::executor) fn bind(
        batch: &'a HostBatch,
        specs: &'a [AggSpec],
        types: &[ColType],
        env: &'a EvalEnv,
    ) -> Vec<Option<Self>> {
        let registry = env.exec.host_registry();
        // Leave the direct-call case allocation-free.
        let mut folds = Vec::new();
        for (si, s) in specs.iter().enumerate() {
            let Some(expr @ (RExpr::Arith { .. } | RExpr::Neg { .. })) = &s.operand else {
                continue;
            };
            if !matches!(
                s.plan,
                AggPlan::Count
                    | AggPlan::SumInt
                    | AggPlan::SumDecimal
                    | AggPlan::Avg
                    | AggPlan::Min
                    | AggPlan::Max
            ) {
                continue;
            }
            let mut binder = Binder {
                batch,
                registry,
                types,
                params: env.params,
                calls: Vec::new(),
                // Bound both temporary plan size and recursion depth.
                remaining: 64,
            };
            let Some(root) = binder.bind(expr) else {
                continue;
            };
            if !binder.calls.is_empty() {
                folds.resize_with(si + 1, || None);
                folds[si] = Some(Self {
                    root,
                    calls: binder.calls,
                    batch,
                    registry,
                });
            }
        }
        folds
    }

    pub(in crate::executor) fn fold(
        &self,
        node: &crate::pmap::Node,
        i: usize,
        acc: &mut Acc,
        meter: &mut Meter,
    ) -> Result<bool> {
        // Missing arguments, prefix failures and disabled slots all
        // decline BEFORE any operator charge or call consumption.
        let row = self.batch.row.get();
        if !self.calls.iter().all(|s| {
            s.offset(row)
                .is_some_and(|at| s.positions.borrow()[at] != usize::MAX)
        }) {
            return Ok(false);
        }
        if let Some(n) = self.root.eval(node, i, row, self.registry, meter)? {
            if acc.accepts_scalar() {
                acc.fold_scalar(LaneScalar::Integer(n), meter)?;
            } else {
                // MIN/MAX can retain the result beyond the window.
                let v = match self.root {
                    IntegerExpr::Operation { host: Some(h), .. } => {
                        crate::host_type::host_int_value_of(h, n)
                    }
                    _ => Value::Int(n),
                };
                acc.fold(v, meter)?;
            }
        }
        Ok(true)
    }
}

impl IntegerExpr<'_> {
    fn eval(
        &self,
        node: &crate::pmap::Node,
        i: usize,
        row: usize,
        registry: &ExtensionRegistry,
        meter: &mut Meter,
    ) -> Result<Option<i64>> {
        match self {
            Self::Call(slot, hf) => {
                let at = row - slot.base.get();
                let j = std::mem::replace(&mut slot.positions.borrow_mut()[at], usize::MAX);
                slot.settle(hf, at, meter)?;
                if slot.typed.get()
                    && let Some(LaneScalar::Integer(n)) =
                        slot.lanes.borrow().scalar(hf.lane.as_ref().unwrap(), j)
                {
                    meter.poll()?;
                    #[cfg(test)]
                    FOLDED_ROWS.set(FOLDED_ROWS.get() + 1);
                    return Ok(Some(n));
                }
                let value = slot.value(hf, j)?;
                meter.poll()?;
                let checked = eval::check_host_out(registry, hf, slot.id, None, value)?;
                Ok(kernel_int_arg(&checked))
            }
            Self::Input(input) => {
                meter.guard()?;
                Ok(input.read(node, i))
            }
            Self::Null => {
                meter.guard()?;
                Ok(None)
            }
            Self::Operation {
                op,
                result,
                host,
                cost,
                args,
            } => {
                meter.guard()?;
                meter.charge(*cost);
                let left = args[0].eval(node, i, row, registry, meter)?;
                let right = args[1].eval(node, i, row, registry, meter)?;
                let (Some(x), Some(y)) = (left, right) else {
                    return Ok(None);
                };
                match (host, integer_arith(*op, x, y, *result)) {
                    (Some(h), Err(err)) if err.state == SqlState::NumericValueOutOfRange => {
                        Err(h.out_of_range())
                    }
                    (_, answer) => answer.map(Some),
                }
            }
        }
    }
}
