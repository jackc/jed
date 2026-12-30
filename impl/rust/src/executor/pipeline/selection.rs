//! Bounded WHERE batches. Every leaf reads one decoded column, while
//! active positions determine the logical work of short-circuit operators.
use super::*;
use crate::pmap::Node;
use std::ops::Range;

#[cfg(target_arch = "x86_64")]
mod avx2;
mod text;

const NULL: i64 = i64::MAX; // outside the admitted signed 16/32-bit domain
type Mask = [u64; 4];

// Record a decode only where the packed bytes are consumed. A later key
// or reduction that borrows these slots does no additional decoder work.
pub(in crate::executor) fn decode(
    packed: &crate::format::PackedLeaf,
    col: usize,
    span: Range<usize>,
    out: &mut [i64],
    log: Option<&paths::PathLog>,
) -> bool {
    let Some(bytes) = packed.decode_group_integers(col, span, out) else {
        return false;
    };
    if let Some(log) = log {
        log.record("decode/integer", out.len() as i64, 0, bytes as i64);
    }
    true
}

struct Input {
    col: usize,
    ty: ScalarType,
    values: Vec<i64>,
    text: Option<Box<text::Window>>,
    // Narrow decoded slots use the spare NULL marker. Full-width
    // comparisons and bitmap-only tests carry validity separately.
    nulls: Option<Mask>,
}
#[derive(Default, Debug, PartialEq, Eq)]
struct Truth {
    yes: Mask,
    no: Mask,
}

enum Test {
    Compare(IntegerPredicate),
    Null(bool),
}

impl Test {
    fn evaluate(&self, values: &[i64], active: Mask, nulls: Option<Mask>) -> Truth {
        #[cfg(target_arch = "x86_64")]
        if std::is_x86_feature_detected!("avx2") {
            // SAFETY: AVX2 is checked immediately before the call. All
            // lanes come from initialized, bounds-checked slices.
            return unsafe { avx2::evaluate(self, values, active, nulls) };
        }
        self.portable(values, active, nulls)
    }

    fn portable(&self, values: &[i64], active: Mask, nulls: Option<Mask>) -> Truth {
        let mut out = Truth::default();
        for (i, &word) in active.iter().enumerate() {
            if word == 0 {
                continue;
            }
            if let Some(bits) = nulls {
                let known = word & !bits[i];
                let (valid, hits) = match self {
                    Test::Null(negated) => (word, if *negated { known } else { bits[i] }),
                    Test::Compare(test) => {
                        let mut hits = 0;
                        for (j, &x) in values[64 * i..64 * i + 64].iter().enumerate() {
                            hits |= u64::from(test.passes(Some(x))) << j;
                        }
                        (known, hits)
                    }
                };
                out.yes[i] = valid & hits;
                out.no[i] = valid & !hits;
                continue;
            }
            let xs = &values[64 * i..64 * i + 64];
            let mut hits = 0;
            let mut present = 0;
            match self {
                Test::Compare(test) => {
                    let range = test.word_range();
                    let (start, span) = range.unwrap_or_default();
                    for (j, &x) in xs.iter().enumerate() {
                        let u = (x as u32) ^ 0x8000_0000;
                        present |= u64::from(x != NULL) << j;
                        hits |= u64::from(u.wrapping_sub(start) <= span) << j;
                    }
                    if range.is_none() {
                        hits = 0;
                    }
                }
                Test::Null(negated) => {
                    present = u64::MAX;
                    for (j, &x) in xs.iter().enumerate() {
                        hits |= u64::from((x == NULL) != *negated) << j;
                    }
                }
            }
            out.yes[i] = word & present & hits;
            out.no[i] = word & present & !hits;
        }
        out
    }
}

enum Op {
    Test(usize, Test),
    Text(usize, usize),
    Not(Box<Expr>),
    And(Box<Expr>, Box<Expr>),
    Or(Box<Expr>, Box<Expr>),
}
struct Expr {
    op: Op,
    unit: i64,
}

struct Columns<'a> {
    inputs: &'a [Input],
    text: &'a [text::Entry<'a>],
}

impl Expr {
    // At a WHERE conjunction only TRUE reaches the next test.
    // Nested under OR or NOT, UNKNOWN also reaches the right of AND.
    fn eval<const QUAL: bool>(
        &self,
        cols: &Columns<'_>,
        active: Mask,
        cost: &mut i64,
        prices: &mut Option<&mut [i64]>,
    ) -> Truth {
        let count = active.iter().map(|w| w.count_ones()).sum::<u32>();
        if count == 0 {
            return Truth::default();
        }
        *cost += self.unit * i64::from(count);
        if let Some(prices) = prices {
            for (i, mut bits) in active.into_iter().enumerate() {
                while bits != 0 {
                    prices[i * 64 + bits.trailing_zeros() as usize] += self.unit;
                    bits &= bits - 1;
                }
            }
        }
        let mut out = Truth::default();
        match &self.op {
            Op::Not(child) => {
                let t = child.eval::<false>(cols, active, cost, prices);
                return Truth {
                    yes: t.no,
                    no: t.yes,
                };
            }
            Op::And(a, b) if QUAL => {
                let left = a.eval::<true>(cols, active, cost, prices);
                return b.eval::<true>(cols, left.yes, cost, prices);
            }
            Op::And(a, b) | Op::Or(a, b) => {
                let l = a.eval::<false>(cols, active, cost, prices);
                let and = matches!(self.op, Op::And(..));
                let next =
                    std::array::from_fn(|i| active[i] & !if and { l.no[i] } else { l.yes[i] });
                let r = b.eval::<false>(cols, next, cost, prices);
                for i in 0..4 {
                    if and {
                        out.yes[i] = l.yes[i] & r.yes[i];
                        out.no[i] = l.no[i] | r.no[i];
                    } else {
                        out.yes[i] = l.yes[i] | r.yes[i];
                        out.no[i] = l.no[i] & r.no[i];
                    }
                }
            }
            Op::Test(slot, test) => {
                let input = &cols.inputs[*slot];
                return test.evaluate(&input.values, active, input.nulls);
            }
            Op::Text(slot, test) => {
                let input = &cols.inputs[*slot];
                return input.text.as_ref().unwrap().evaluate(
                    *test,
                    cols.text,
                    active,
                    input.nulls.unwrap(),
                    cost,
                );
            }
        }
        out
    }
}

pub(in crate::executor) struct Selection {
    root: Expr,
    inputs: Vec<Input>,
    max_unit: i64,
    pub(in crate::executor) rows: [u8; INTEGER_BATCH],
}

impl Selection {
    pub(in crate::executor) fn bind(
        expr: &RExpr,
        types: &[ColType],
        params: &[Value],
    ) -> Option<Self> {
        struct Bind<'a> {
            inputs: Vec<Input>,
            types: &'a [ColType],
            params: &'a [Value],
            left: usize,
            unit: i64,
        }
        impl Bind<'_> {
            fn slot(&mut self, c: usize, read: bool) -> Option<usize> {
                let ty = match self.types.get(c)? {
                    ColType::Scalar(t) if !read && t.is_text() => *t,
                    t => integer_slot(t)?,
                };
                let i = self
                    .inputs
                    .iter()
                    .position(|x| x.col == c)
                    .unwrap_or_else(|| {
                        self.inputs.push(Input {
                            col: c,
                            ty,
                            values: Vec::new(),
                            text: ty.is_text().then(Box::default),
                            nulls: None,
                        });
                        self.inputs.len() - 1
                    });
                if read && self.inputs[i].values.is_empty() {
                    self.inputs[i].values.resize(INTEGER_BATCH, NULL);
                }
                Some(i)
            }
            fn compile(&mut self, e: &RExpr) -> Option<Box<Expr>> {
                self.left = self.left.checked_sub(1)?;
                let (op, unit) = match e {
                    RExpr::And(a, b, _) => (
                        Op::And(self.compile(a)?, self.compile(b)?),
                        operator_cost("and"),
                    ),
                    RExpr::Or(a, b, _) => (
                        Op::Or(self.compile(a)?, self.compile(b)?),
                        operator_cost("or"),
                    ),
                    RExpr::Not(x, _) => (Op::Not(self.compile(x)?), operator_cost("not")),
                    RExpr::IsNull {
                        operand, negated, ..
                    } => {
                        let RExpr::Column(c) = **operand else {
                            return None;
                        };
                        (
                            Op::Test(self.slot(c, false)?, Test::Null(*negated)),
                            COSTS.operator_eval,
                        )
                    }
                    _ => {
                        if let Some((c, t)) = IntegerPredicate::bound_column(e, self.params) {
                            (Op::Test(self.slot(c, true)?, Test::Compare(t)), t.cost())
                        } else {
                            let (c, test, unit) = text::Predicate::bind(e, self.params)?;
                            let i = self.slot(c, false)?;
                            let window = self.inputs[i].text.as_mut()?;
                            let j = window.add(test, &mut self.unit);
                            (Op::Text(i, j), unit)
                        }
                    }
                };
                self.unit += unit;
                Some(Box::new(Expr { op, unit }))
            }
        }
        let mut bind = Bind {
            inputs: vec![],
            types,
            params,
            left: 16,
            unit: 0,
        };
        let root = *bind.compile(expr)?;
        Some(Self {
            root,
            inputs: bind.inputs,
            max_unit: bind.unit,
            rows: [0; INTEGER_BATCH],
        })
    }

    pub(in crate::executor) fn values(&self, col: usize) -> Option<&[i64]> {
        self.inputs
            .iter()
            .find(|x| x.col == col && !x.values.is_empty())
            .map(|x| x.values.as_slice())
    }

    pub(in crate::executor) fn reads_text(&self, col: usize) -> bool {
        self.inputs.iter().any(|x| x.col == col && x.text.is_some())
    }

    pub(in crate::executor) fn select(
        &mut self,
        node: &Node,
        span: Range<usize>,
        meter: &Meter,
        log: Option<&paths::PathLog>,
    ) -> Option<(usize, i64)> {
        let n = span.len();
        if meter.pending_trips(n as i64 * self.max_unit) {
            return None;
        }
        self.evaluate(node, span, log)
    }

    /// Compute the positions without pre-charging work. A consumer
    /// charging per row can also use this at a budget boundary.
    pub(in crate::executor) fn evaluate(
        &mut self,
        node: &Node,
        span: Range<usize>,
        log: Option<&paths::PathLog>,
    ) -> Option<(usize, i64)> {
        self.evaluate_priced(node, span, log, None)
    }

    // Inline integer producers can retain short-circuit work by source
    // position. A terminating operand then settles just the consumed prefix.
    pub(super) fn evaluate_priced(
        &mut self,
        node: &Node,
        span: Range<usize>,
        log: Option<&paths::PathLog>,
        mut prices: Option<&mut [i64]>,
    ) -> Option<(usize, i64)> {
        let n = span.len();
        let mut entries = Vec::new();
        for input in &mut self.inputs {
            if let Some(text) = &mut input.text {
                input.nulls = Some(text.load(node, input.col, span.clone(), &mut entries)?);
                continue;
            }
            let read = !input.values.is_empty();
            let bitmap = !read || input.ty.class_body_width() == 8;
            if let Some(p) = &node.packed
                && (!read || decode(p, input.col, span.clone(), &mut input.values[..n], log))
            {
                input.nulls = bitmap.then(|| {
                    p.fixed_nulls(input.col, span.clone())
                        .expect("integer column")
                });
                continue;
            }
            let mut bits = [0u64; 4];
            for (j, i) in span.clone().enumerate() {
                let missing = if read {
                    let value = node.integer_at(i, input.col, input.ty);
                    input.values[j] = value.unwrap_or(NULL);
                    value.is_none()
                } else {
                    node.col_is_null(i, input.col)
                };
                bits[j / 64] |= u64::from(missing) << (j % 64);
            }
            input.nulls = bitmap.then_some(bits);
        }
        let mut cost = 0;
        let cols = Columns {
            inputs: &self.inputs,
            text: &entries,
        };
        let yes = self
            .root
            .eval::<true>(&cols, prefix(n), &mut cost, &mut prices)
            .yes;
        Some((positions(yes, &mut self.rows), cost))
    }
}

pub(in crate::executor) fn prefix(n: usize) -> Mask {
    std::array::from_fn(|i| {
        let len = n.saturating_sub(i * 64).min(64);
        if len == 0 { 0 } else { u64::MAX >> (64 - len) }
    })
}

// Whole-table folds with one comparison have already decoded the predicate
// column. Reuse the same masks and output order without binding another tree.
pub(in crate::executor) fn matching_rows(
    test: &IntegerPredicate,
    values: &[i64; INTEGER_BATCH],
    n: usize,
    rows: &mut [u8; INTEGER_BATCH],
) -> usize {
    let truth = Test::Compare(*test).evaluate(values, prefix(n), None);
    positions(truth.yes, rows)
}

// Relative offsets of the set bits of a byte, in scan order. Each
// 8-byte write may include padding that the next write overwrites.
const BYTE_POSITIONS: [u64; 256] = {
    let mut table = [0; 256];
    let mut byte = 0usize;
    while byte < 256 {
        let mut indices = [0; 8];
        let mut bits = byte;
        let mut n = 0;
        while bits != 0 {
            indices[n] = bits.trailing_zeros() as u8;
            n += 1;
            bits &= bits - 1;
        }
        table[byte] = u64::from_ne_bytes(indices);
        byte += 1;
    }
    table
};

#[inline]
pub(in crate::executor) fn positions(yes: Mask, rows: &mut [u8; INTEGER_BATCH]) -> usize {
    let mut kept = 0;
    for (i, mut word) in yes.into_iter().enumerate() {
        if word.count_ones() >= 24 {
            for (j, byte) in word.to_le_bytes().into_iter().enumerate() {
                // kept never exceeds the number of positions already
                // consumed. The base is <= 248, so no byte can carry.
                let base = (64 * i + 8 * j) as u8;
                let indices = BYTE_POSITIONS[byte as usize] + u64::from_ne_bytes([base; 8]);
                rows[kept..kept + 8].copy_from_slice(&indices.to_ne_bytes());
                kept += byte.count_ones() as usize;
            }
            continue;
        }
        while word != 0 {
            rows[kept] = (64 * i + word.trailing_zeros() as usize) as u8;
            kept += 1;
            word &= word - 1;
        }
    }
    kept
}

#[cfg(test)]
mod tests {
    use super::*;

    // This compares the native and portable masks directly, including
    // inactive bits and UNKNOWNs that would be invisible in query results.
    #[test]
    fn masks_match_scalar_predicates() {
        let min = i64::from(i32::MIN);
        let max = i64::from(i32::MAX);
        let cases = [NULL, min, -32768, -1, 0, 1, 32767, max, 42];
        let values: [i64; INTEGER_BATCH] = std::array::from_fn(|i| cases[i % cases.len()]);
        let wide: [i64; INTEGER_BATCH] = std::array::from_fn(|i| match i % 5 {
            0 => i64::MIN,
            1 => i64::MAX,
            2 => 1 << 53,
            _ => values[i],
        });
        let check = |test: Test| {
            for (values, nulls) in [
                (&values, None),
                (&wide, Some([0x41_u64, 0, 1 << 63, 0x55aa])),
            ] {
                for active in [
                    [0; 4],
                    [u64::MAX; 4],
                    [0x5555_aaaa_5555_aaaa, 0, 1 << 63, 0x1f],
                    [1, 0x8000_0000_0000_0001, 0, u64::MAX],
                ] {
                    let mut expected = Truth::default();
                    for (i, &x) in values.iter().enumerate() {
                        let bit = active[i / 64] & (1 << (i % 64));
                        let missing =
                            nulls.map_or(x == NULL, |bits| bits[i / 64] & (1 << (i % 64)) != 0);
                        let pass = match &test {
                            Test::Null(negated) => missing != *negated,
                            Test::Compare(_) if missing => continue,
                            Test::Compare(t) => t.passes(Some(x)),
                        };
                        if pass {
                            expected.yes[i / 64] |= bit;
                        } else {
                            expected.no[i / 64] |= bit;
                        }
                    }
                    assert_eq!(test.portable(values, active, nulls), expected);
                    assert_eq!(test.evaluate(values, active, nulls), expected);
                }
            }
        };
        check(Test::Null(false));
        check(Test::Null(true));
        for op in [
            CmpOp::Eq,
            CmpOp::Ne,
            CmpOp::Lt,
            CmpOp::Le,
            CmpOp::Gt,
            CmpOp::Ge,
        ] {
            for rhs in [
                i64::MIN,
                min - 1,
                min,
                -32768,
                -1,
                0,
                1,
                32767,
                max,
                max + 1,
                i64::MAX,
            ] {
                check(Test::Compare(IntegerPredicate { op, rhs }));
            }
        }
    }

    #[test]
    fn offsets_preserve_order_and_exclude_padding() {
        let mut rows = [0; INTEGER_BATCH];
        for b in 0..=u8::MAX {
            for n in [1, 63, 64, 65, 127, 128, 129, 255, 256] {
                let mut mask = prefix(n);
                for word in &mut mask {
                    *word &= u64::from_ne_bytes([b; 8]);
                }
                let kept = positions(mask, &mut rows);
                let expected: Vec<_> = (0..n)
                    .filter(|i| b & (1 << (i % 8)) != 0)
                    .map(|i| i as u8)
                    .collect();
                assert_eq!(&rows[..kept], expected);
            }
        }
    }
}
