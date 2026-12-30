// Numeric slots can also carry the raw bits of fixed-width keys. SQL
// equality canonicalizes NaNs and zeros only at lookup time.
use super::*;

#[derive(Clone, Copy, PartialEq, Eq, Hash)]
pub(in crate::executor) enum Word {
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
    pub fn value(self, x: i64) -> Value {
        match self {
            Self::Boolean => Value::Bool(x != 0),
            Self::Single => Value::Float32(f32::from_bits(x as u32)),
            Self::Double => Value::Float64(f64::from_bits(x as u64)),
        }
    }
    pub fn float(self, x: i64) -> f64 {
        match self {
            Self::Single => f32::from_bits(x as u32) as f64,
            Self::Double => f64::from_bits(x as u64),
            Self::Boolean => unreachable!("float operand"),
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

// All fixed-width slots keep NULL separate from raw bits. A later stage
// can forward a value without boxing it or normalizing a signed zero.
#[derive(Clone, Copy, PartialEq, Eq, Hash)]
enum WordInput {
    Column(usize),
    Widen(usize),
    Literal(i64),
    // A prefetched typed outcome in a direct fold. Ordinary slot
    // projections have no reader for a host call and cannot bind one.
    Call(usize),
    WidenCall(usize),
}
impl WordInput {
    fn bind(expr: &RExpr, types: &[ColType]) -> Option<(Self, Word)> {
        match expr {
            RExpr::Column(c) => Some((Self::Column(*c), Word::bind(types.get(*c)?)?)),
            RExpr::Cast {
                inner,
                target,
                kreg: None,
                to_entry: None,
                ..
            } if target.is_float64() => {
                let RExpr::Column(c) = **inner else {
                    return None;
                };
                (Word::bind(types.get(c)?)? == Word::Single)
                    .then_some((Self::Widen(c), Word::Double))
            }
            RExpr::ConstFloat32(x) => Some((Self::Literal(x.to_bits() as i64), Word::Single)),
            RExpr::ConstFloat64(x) => Some((Self::Literal(x.to_bits() as i64), Word::Double)),
            _ => None,
        }
    }
    fn cost(self) -> i64 {
        if matches!(self, Self::Widen(_) | Self::WidenCall(_)) {
            COSTS.operator_eval
        } else {
            0
        }
    }
    #[inline]
    fn read(self, row: Source, ty: Word) -> std::result::Result<Option<i64>, ()> {
        let c = match self {
            Self::Call(_) | Self::WidenCall(_) => return Err(()),
            Self::Literal(n) => return Ok(Some(n)),
            Self::Column(c) | Self::Widen(c) => c,
        };
        let bits = match row {
            Source::Slots(slots) => slots[c],
            Source::Block(cols, i) => cols[c][i],
            Source::Leaf(node, i) if ty != Word::Boolean => node.float_bits_at(i, c)?,
            Source::Leaf(node, i) => match node.col_at(i, c).map_err(|_| ())? {
                Value::Bool(x) => Some(i64::from(x)),
                Value::Null => None,
                _ => return Err(()),
            },
        };
        // Widen only after loading the original binary32 slot. A different
        // operand can still read the same column at its stored width.
        if matches!(self, Self::Widen(_)) {
            Ok(bits.map(|x| Word::Single.float(x).to_bits() as i64))
        } else {
            Ok(bits)
        }
    }
}

#[derive(PartialEq, Eq, Hash)]
pub(in crate::executor) struct WordProjection {
    first: WordInput,
    start: Word,
    steps: Vec<(ArithOp, WordInput, Word, Word)>,
    pub ty: Word,
}
impl WordProjection {
    pub fn column(&self) -> Option<usize> {
        match self.first {
            WordInput::Column(c) if self.steps.is_empty() => Some(c),
            _ => None,
        }
    }

    pub fn bind(expr: &RExpr, types: &[ColType]) -> Option<Self> {
        Self::bind_with(expr, types, |_| None)
    }

    pub fn bind_with<'a>(
        mut expr: &'a RExpr,
        types: &[ColType],
        mut call: impl FnMut(&'a RExpr) -> Option<(usize, Word)>,
    ) -> Option<Self> {
        let mut input = |e: &'a RExpr| {
            WordInput::bind(e, types).or_else(|| {
                if let RExpr::Cast {
                    inner,
                    target,
                    kreg: None,
                    to_entry: None,
                    ..
                } = e
                    && target.is_float64()
                {
                    let (i, ty) = call(inner)?;
                    return (ty == Word::Single).then_some((WordInput::WidenCall(i), Word::Double));
                }
                let (i, ty) = call(e)?;
                Some((WordInput::Call(i), ty))
            })
        };
        let mut steps = Vec::new();
        while let RExpr::Arith {
            lhs,
            op,
            rhs,
            result,
            ..
        } = expr
        {
            if !result.is_float() {
                return None;
            }
            let (right, width) = input(rhs)?;
            if width == Word::Boolean {
                return None;
            }
            steps.push((*op, right, width, Word::bind(&ColType::Scalar(*result))?));
            expr = lhs;
        }
        let (first, start) = input(expr)?;
        if !steps.is_empty() && start == Word::Boolean {
            return None;
        }
        let ty = steps.first().map_or(start, |s| s.3);
        steps.reverse();
        Some(Self {
            first,
            start,
            steps,
            ty,
        })
    }
    pub fn nodes(&self) -> usize {
        let depth = |v| 1 + usize::from(matches!(v, WordInput::Widen(_) | WordInput::WidenCall(_)));
        self.steps
            .iter()
            .fold(depth(self.first), |n, s| n + 1 + depth(s.1))
    }
    pub fn cost(&self) -> i64 {
        self.steps.iter().fold(self.first.cost(), |n, s| {
            n + operator_cost(s.0.op_name()) + s.1.cost()
        })
    }
    // Decode each source column once per step and operate only on
    // selected positions. In particular, Widen reads the original
    // binary32 bits once before converting the window to binary64.
    #[inline]
    pub fn window(
        &self,
        node: &crate::pmap::Node,
        start: usize,
        selected: Option<&[u8]>,
        dst: &mut [Option<i64>],
        call: impl FnMut(usize, &mut [Option<i64>]) -> std::result::Result<(), ()>,
    ) -> std::result::Result<(), ()> {
        self.evaluate(dst, call, |c, values| {
            let column = node.packed.as_ref().and_then(|p| p.float_column(c));
            for (j, v) in values.iter_mut().enumerate() {
                let i = start + selected.map_or(j, |rows| usize::from(rows[j]));
                *v = if let Some(col) = &column {
                    col.bits(i)
                } else {
                    node.float_bits_at(i, c)?
                };
            }
            Ok(())
        })
    }

    pub fn projected(
        &self,
        input: BoundColumns<'_>,
        selected: Option<&[u8]>,
        dst: &mut [Option<i64>],
        call: impl FnMut(usize, &mut [Option<i64>]) -> std::result::Result<(), ()>,
    ) -> std::result::Result<(), ()> {
        self.evaluate(dst, call, |c, values| {
            for (j, v) in values.iter_mut().enumerate() {
                *v = input.get(c, selected.map_or(j, |rows| usize::from(rows[j])));
            }
            Ok(())
        })
    }

    #[inline]
    fn evaluate(
        &self,
        dst: &mut [Option<i64>],
        mut call: impl FnMut(usize, &mut [Option<i64>]) -> std::result::Result<(), ()>,
        mut read_column: impl FnMut(usize, &mut [Option<i64>]) -> std::result::Result<(), ()>,
    ) -> std::result::Result<(), ()> {
        let mut read = |source, values: &mut [Option<i64>]| {
            match source {
                WordInput::Literal(x) => values.fill(Some(x)),
                WordInput::Call(slot) | WordInput::WidenCall(slot) => call(slot, values)?,
                WordInput::Column(c) | WordInput::Widen(c) => read_column(c, values)?,
            }
            if matches!(source, WordInput::Widen(_) | WordInput::WidenCall(_)) {
                for bits in values.iter_mut().flatten() {
                    *bits = Word::Single.float(*bits).to_bits() as i64;
                }
            }
            Ok(())
        };
        read(self.first, dst)?;
        let mut scratch = [None; INTEGER_BATCH];
        let mut width = self.start;
        for &(op, source, ty, result) in &self.steps {
            let right = &mut scratch[..dst.len()];
            read(source, right)?;
            for (a, b) in dst.iter_mut().zip(right.iter()) {
                *a = match (*a, *b) {
                    (Some(x), Some(y)) => Some(apply(op, result, width, x, ty, y)?),
                    _ => None,
                };
            }
            width = result;
        }
        Ok(())
    }

    pub(super) fn eval(&self, row: Source) -> std::result::Result<Option<i64>, ()> {
        let Some(first) = self.first.read(row, self.start)? else {
            return Ok(None);
        };
        let mut bits = first;
        let mut width = self.start;
        for &(op, right, ty, result) in &self.steps {
            let rhs = if right == self.first {
                first
            } else if let Some(v) = right.read(row, ty)? {
                v
            } else {
                return Ok(None);
            };
            bits = apply(op, result, width, bits, ty, rhs)?;
            width = result;
        }
        Ok(Some(bits))
    }
}

#[inline]
fn apply(
    op: ArithOp,
    result: Word,
    lhs: Word,
    x: i64,
    rhs: Word,
    y: i64,
) -> std::result::Result<i64, ()> {
    Ok(match result {
        Word::Single => {
            checked_float32_arith(op, f32::from_bits(x as u32), f32::from_bits(y as u32))
                .map_err(|_| ())?
                .to_bits() as i64
        }
        Word::Double => checked_float64_arith(op, lhs.float(x), rhs.float(y))
            .map_err(|_| ())?
            .to_bits() as i64,
        Word::Boolean => unreachable!("float arithmetic"),
    })
}

pub(super) enum Branch {
    Arithmetic(fixed::IntegerSeries, i64),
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
            // The ordinary projection covers one operation. Keep a
            // longer chain in operand order, including intermediate
            // width checks such as the remainder in (id % m) * k.
            RExpr::Arith { .. } => {
                let mut first = expr;
                let mut steps = Vec::new();
                let mut cost = 0;
                while let Some((lhs, op, rhs, ty)) = IntegerProjection::operation(first) {
                    steps.push((op, IntegerInput::bind(rhs, types)?, ty));
                    cost += operator_cost(op.op_name());
                    first = lhs;
                }
                let first = IntegerInput::bind(first, types)?;
                steps.reverse();
                Some(Self::Arithmetic(
                    fixed::IntegerSeries { first, steps },
                    cost,
                ))
            }
            RExpr::Cast {
                inner,
                target,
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
                ..
            } if result.is_integer() => Some(Some(IntegerProjection {
                left: IntegerInput::bind(lhs, types)?,
                arithmetic: Some((ArithOp::Div, IntegerInput::bind(rhs, types)?, *result)),
            })),
            _ => IntegerProjection::bind(expr, types).map(Some),
        }
    }

    pub fn eval(&self, row: Source, pending: &mut i64) -> std::result::Result<Option<i64>, ()> {
        match self {
            Self::Arithmetic(series, cost) => {
                *pending += cost;
                let mut value = row.read(series.first);
                for &(op, rhs, ty) in &series.steps {
                    let (Some(x), Some(y)) = (value, row.read(rhs)) else {
                        return Ok(None);
                    };
                    value = Some(fixed::checked_integer(op, ty, x, y)?);
                }
                Ok(value)
            }
            Self::Cast(p, target) => {
                *pending += COSTS.operator_eval + p.cost();
                let x = p.eval(|input| row.read(input))?;
                if x.is_some_and(|v| !target.in_range(v)) {
                    return Err(());
                }
                Ok(x)
            }
            Self::Coalesce(args) => {
                *pending += COSTS.operator_eval;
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
                *pending += COSTS.operator_eval + test.cost();
                let Some(p) = (if test.passes(row.read(*col)) { yes } else { no }) else {
                    return Ok(None);
                };
                *pending += p.cost();
                p.eval(|input| row.read(input))
            }
        }
    }
}
