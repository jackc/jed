// Numeric slots can also carry the raw bits of fixed-width keys. SQL
// equality canonicalizes NaNs and zeros only at lookup time.
use super::*;

#[derive(Clone, Copy)]
pub(super) enum Word {
    Boolean,
    Single,
    Double,
}
impl Word {
    pub fn bind(t: &ColType) -> Option<Self> {
        let ColType::Scalar(t) = t else { return None };
        if t.is_bool() {
            Some(Self::Boolean)
        } else if t.is_float32() {
            Some(Self::Single)
        } else if t.is_float64() {
            Some(Self::Double)
        } else {
            None
        }
    }
    pub fn canonical(self, x: i64) -> i64 {
        match self {
            Self::Boolean => x,
            Self::Single => crate::value::canon_f32_bits(f32::from_bits(x as u32)) as i64,
            Self::Double => crate::value::canon_f64_bits(f64::from_bits(x as u64)) as i64,
        }
    }
    pub fn compare(self, x: i64, y: i64) -> std::cmp::Ordering {
        match self {
            Self::Boolean => x.cmp(&y),
            Self::Single => {
                crate::value::total_cmp_f32(f32::from_bits(x as u32), f32::from_bits(y as u32))
            }
            Self::Double => {
                crate::value::total_cmp_f64(f64::from_bits(x as u64), f64::from_bits(y as u64))
            }
        }
    }
}

pub(super) enum Branch {
    Cast(IntegerProjection, ScalarType),
    Coalesce(Vec<IntegerProjection>),
    Case(
        IntegerInput,
        IntegerPredicate,
        Option<IntegerProjection>,
        Option<IntegerProjection>,
    ),
}
impl Branch {
    pub fn bind(expr: &RExpr, types: &[ColType]) -> Option<Self> {
        match expr {
            RExpr::Cast {
                inner,
                target,
                kreg: None,
                to_entry: None,
                ..
            } if target.is_integer() => {
                Some(Self::Cast(IntegerProjection::bind(inner, types)?, *target))
            }
            RExpr::Coalesce {
                args,
                coerce_decimal: false,
            } => Some(Self::Coalesce(
                args.iter()
                    .map(|e| IntegerProjection::bind(e, types))
                    .collect::<Option<_>>()?,
            )),
            RExpr::Case {
                arms,
                els,
                coerce_decimal: false,
            } => {
                let [(cond, yes)] = arms.as_slice() else {
                    return None;
                };
                let (c, test) = IntegerPredicate::bind(cond)?;
                let operand = IntegerInput::bind(&RExpr::Column(c), types)?;
                Some(Self::Case(
                    operand,
                    test,
                    Self::arm(yes, types)?,
                    Self::arm(els, types)?,
                ))
            }
            _ => None,
        }
    }

    // A NULL arm has no projection or cost. Bind division with a variable
    // denominator here because only the selected arm is evaluated.
    fn arm(expr: &RExpr, types: &[ColType]) -> Option<Option<IntegerProjection>> {
        match expr {
            RExpr::ConstNull => Some(None),
            RExpr::Arith {
                op: ArithOp::Div,
                lhs,
                rhs,
                result,
                kreg: None,
            } if result.is_integer() => Some(Some(IntegerProjection {
                left: IntegerInput::bind(lhs, types)?,
                arithmetic: Some((ArithOp::Div, IntegerInput::bind(rhs, types)?, *result)),
            })),
            _ => IntegerProjection::bind(expr, types).map(Some),
        }
    }

    pub fn eval(&self, row: Source, pending: &mut i64) -> std::result::Result<Option<i64>, ()> {
        *pending += COSTS.operator_eval;
        match self {
            Self::Cast(p, target) => {
                *pending += p.cost();
                let x = p.eval(|input| row.read(input))?;
                if x.is_some_and(|v| !target.in_range(v)) {
                    return Err(());
                }
                Ok(x)
            }
            Self::Coalesce(args) => {
                for p in args {
                    *pending += p.cost();
                    let x = p.eval(|input| row.read(input))?;
                    if x.is_some() {
                        return Ok(x);
                    }
                }
                Ok(None)
            }
            Self::Case(col, test, yes, no) => {
                *pending += test.cost();
                let Some(p) = (if test.passes(row.read(*col)) { yes } else { no }) else {
                    return Ok(None);
                };
                *pending += p.cost();
                p.eval(|input| row.read(input))
            }
        }
    }
}
