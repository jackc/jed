//! Integer expressions between prefetched callbacks and an accumulator
//! (layout-classes.md §7.4). Only the plan is shared between rows. Each
//! callback is consumed at its own position in the expression.

use super::*;
use crate::extension::{ExtensionRegistry, HostFunction, LaneScalar};
use pipeline::IntegerInput;

/// Fixed prices for one scan window (cost.md §6.1). The bound is only
/// for admission. The debit counts actual predicate, expression and
/// accumulator work, including partial windows and failed statements.
#[derive(Default)]
pub(in crate::executor) struct FoldWindow<'a> {
    pub(super) direct: Vec<Option<(&'a Slot, &'a HostFunction)>>,
    bound: Option<i64>,
    pub(in crate::executor) pending: Option<i64>,
}

impl<'a> FoldWindow<'a> {
    pub(in crate::executor) fn fixed(units: i64) -> Self {
        Self {
            bound: Some(units),
            ..Self::default()
        }
    }

    pub(in crate::executor) fn bind(
        batch: &'a HostBatch,
        arithmetic: &[Option<ArithmeticFold<'_>>],
        plan: &'a SelectPlan,
        keys: &[usize],
        types: &[ColType],
        env: &'a EvalEnv,
    ) -> Option<Self> {
        // Only stored integer keys are known here to have no live
        // expression or hash-payload charges.
        for &key in keys {
            pipeline::integer_slot(types.get(key)?)?;
        }
        let mut units = 0i64;
        let mut direct = Vec::new();
        for (i, spec) in plan.agg_specs.iter().enumerate() {
            let cost = if let Some(Some(expr)) = arithmetic.get(i) {
                expr.units?
            } else {
                let expr = spec.operand.as_ref()?;
                let slot = batch.slot(expr)?;
                let hf = expr.host_entry(env.exec.host_registry());
                if hf.lane.is_none()
                    || hf.per_byte > 0
                    || slot.info.as_ref().is_some_and(|info| info.prep.is_some())
                {
                    return None;
                }
                direct.resize(i + 1, None);
                direct[i] = Some((slot, hf));
                hf.cost
            };
            units = units.checked_add(cost)?;
            if matches!(spec.plan, AggPlan::SumDecimal | AggPlan::Avg) {
                // i64::MAX i64 inputs fit in ten base-10^4 groups.
                units = units.checked_add(9 * COSTS.decimal_work)?;
            }
        }
        Some(Self {
            bound: Some(units),
            direct,
            pending: None,
        })
    }

    pub(in crate::executor) fn admits(&self, n: usize, filter: i64, meter: &Meter) -> bool {
        self.bound
            .and_then(|units| units.checked_add(filter))
            .and_then(|units| units.checked_mul(n as i64))
            .is_some_and(|max| {
                meter.accrued.checked_add(max).is_some() && !meter.pending_trips(max)
            })
    }

    // The whole window has a single admission. Each expression consumes
    // its own position, preserving both eager evaluation and trap order.
    #[inline]
    pub(in crate::executor) fn integer(
        &self,
        si: usize,
        arithmetic: &[Option<ArithmeticFold<'_>>],
        node: &crate::pmap::Node,
        i: usize,
        offset: usize,
        meter: &mut Meter,
        work: &mut i64,
    ) -> Result<Option<i64>> {
        if let Some(Some(expr)) = arithmetic.get(si) {
            let n = expr
                .root
                .eval::<true, true>(node, i, offset, expr.registry, meter)?;
            *work += expr.units.expect("fixed expression");
            return Ok(n);
        }
        let (slot, hf) = self.direct[si].expect("bound direct call");
        *work += hf.cost;
        Ok(slot.window_integer(hf, offset))
    }

    #[inline]
    pub(in crate::executor) fn finish(&mut self, meter: &mut Meter) {
        if let Some(cost) = self.pending.take() {
            meter.charge(cost);
            #[cfg(test)]
            FOLD_DEBITS.set(FOLD_DEBITS.get() + 1);
        }
    }
}

impl HostBatch {
    // Only a complete packed gather proves that a missing position on
    // a selected row is a strict NULL, never an unavailable argument.
    pub(in crate::executor) fn integer_window(
        &self,
        first: usize,
        registry: &ExtensionRegistry,
    ) -> bool {
        use crate::extension::Lane;
        self.slots.iter().all(|s| {
            if s.base.get() != first || s.typed_rows.get().is_none() || s.error.borrow().is_some() {
                return false;
            }
            let hf = s.def.as_deref().unwrap_or_else(|| registry.function(s.id));
            let sig = hf.lane.as_ref().expect("typed slot");
            matches!(
                s.lanes.borrow().reduction_lane(sig, false),
                Some(Lane::I16(_) | Lane::I32(_) | Lane::I64(_))
            )
        })
    }
}

impl Slot {
    #[inline]
    fn window_integer(&self, hf: &HostFunction, offset: usize) -> Option<i64> {
        let j = self.positions.borrow()[offset];
        if j == usize::MAX {
            return None;
        }
        #[cfg(test)]
        FOLDED_ROWS.set(FOLDED_ROWS.get() + 1);
        let Some(LaneScalar::Integer(n)) = self.lanes.borrow().scalar(hf.lane.as_ref().unwrap(), j)
        else {
            unreachable!("validated integer lane")
        };
        Some(n)
    }
}

#[cfg(test)]
thread_local! {
    pub(super) static FOLD_DEBITS: Cell<usize> = const { Cell::new(0) };
}

pub(in crate::executor) struct ArithmeticFold<'a> {
    root: IntegerExpr<'a>,
    units: Option<i64>,
    calls: Vec<&'a Slot>,
    batch: &'a HostBatch,
    registry: &'a ExtensionRegistry,
}

enum IntegerExpr<'a> {
    Input(IntegerInput),
    Null,
    Call(&'a Slot, &'a HostFunction, i64),
    Operation {
        op: ArithOp,
        result: ScalarType,
        host: Option<&'a HostEntry>,
        cost: i64,
        prefix: i64,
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
    // Cumulative charge in evaluation order. A trap at this node
    // owes only the prefix through that point, never its siblings.
    units: Option<i64>,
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
            } if result.is_integer() => {
                let cost = operator_cost(op.op_name());
                self.units = self.units.and_then(|u| u.checked_add(cost));
                (*op, *result, cost, [self.bind(lhs)?, self.bind(rhs)?])
            }
            RExpr::Neg {
                operand, result, ..
            } if result.is_integer() => {
                let cost = operator_cost("neg");
                self.units = self.units.and_then(|u| u.checked_add(cost));
                (
                    ArithOp::Sub,
                    *result,
                    cost,
                    [
                        IntegerExpr::Input(IntegerInput::Literal(0)),
                        self.bind(operand)?,
                    ],
                )
            }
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
                let hf = e.host_entry(self.registry);
                if hf.per_byte > 0 || slot.info.as_ref().is_some_and(|info| info.prep.is_some()) {
                    // Size and first-use work need their own checks.
                    self.units = None;
                } else {
                    self.units = self.units.and_then(|u| u.checked_add(hf.cost));
                }
                self.calls.push(slot);
                return Some(IntegerExpr::Call(slot, hf, self.units.unwrap_or_default()));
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
            prefix: self.units.unwrap_or_default(),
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
                units: Some(0),
            };
            let Some(root) = binder.bind(expr) else {
                continue;
            };
            if !binder.calls.is_empty() {
                folds.resize_with(si + 1, || None);
                folds[si] = Some(Self {
                    root,
                    units: binder.units,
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
        window: &mut FoldWindow,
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
        // One admission covers the bounded tree. No host invocation,
        // contextual charge or nested execution can occur inside it.
        let value = if let Some(units) = self
            .units
            .filter(|&u| window.pending.is_some() || !meter.pending_trips(u))
        {
            meter.poll()?;
            let value = self
                .root
                .eval::<true, false>(node, i, row, self.registry, meter)?;
            if let Some(pending) = &mut window.pending {
                *pending += units;
            } else {
                meter.charge(units);
            }
            value
        } else {
            // Keep typed execution for dynamic costs and near a ceiling.
            self.root
                .eval::<false, false>(node, i, row, self.registry, meter)?
        };
        if let Some(n) = value {
            if acc.accepts_scalar() {
                acc.fold_scalar(LaneScalar::Integer(n), meter, window.pending.as_mut())?;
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
    fn eval<const FIXED: bool, const WINDOW: bool>(
        &self,
        node: &crate::pmap::Node,
        i: usize,
        row: usize,
        registry: &ExtensionRegistry,
        meter: &mut Meter,
    ) -> Result<Option<i64>> {
        match self {
            Self::Call(slot, hf, prefix) => {
                if WINDOW {
                    return Ok(slot.window_integer(hf, row));
                }
                let at = row - slot.base.get();
                let j = std::mem::replace(&mut slot.positions.borrow_mut()[at], usize::MAX);
                if !FIXED {
                    slot.settle(hf, at, meter)?;
                }
                if slot.typed_rows.get().is_some()
                    && let Some(LaneScalar::Integer(n)) =
                        slot.lanes.borrow().scalar(hf.lane.as_ref().unwrap(), j)
                {
                    #[cfg(test)]
                    FOLDED_ROWS.set(FOLDED_ROWS.get() + 1);
                    return Ok(Some(n));
                }
                let checked = slot
                    .value(hf, j)
                    .and_then(|value| eval::check_host_out(registry, hf, slot.id, None, value))
                    .inspect_err(|_| {
                        if FIXED {
                            meter.charge(*prefix);
                        }
                    })?;
                Ok(kernel_int_arg(&checked))
            }
            Self::Input(input) => Ok(input.read(node, i)),
            Self::Null => Ok(None),
            Self::Operation {
                op,
                result,
                host,
                cost,
                prefix,
                args,
            } => {
                if !FIXED {
                    meter.charge_guard(*cost)?;
                }
                let left = args[0].eval::<FIXED, WINDOW>(node, i, row, registry, meter)?;
                let right = args[1].eval::<FIXED, WINDOW>(node, i, row, registry, meter)?;
                let (Some(x), Some(y)) = (left, right) else {
                    return Ok(None);
                };
                match (host, integer_arith(*op, x, y, *result)) {
                    (Some(h), Err(err)) if err.state() == SqlState::NumericValueOutOfRange => {
                        Err(h.out_of_range())
                    }
                    (_, answer) => answer.map(Some),
                }
                .inspect_err(|_| {
                    if FIXED {
                        meter.charge(*prefix);
                    }
                })
            }
        }
    }
}
