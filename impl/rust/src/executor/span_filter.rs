//! Encoded-span predicates for the columnar lanes (spec/design/packed-leaf.md §11 Track A4).
//!
//! A columnar lane (`agg_columnar` / `project_columnar`) evaluates its `WHERE` per stored record while
//! it walks the tree. [`SpanPred::compile`] turns the predicate into a tree that mirrors
//! [`RExpr::eval_filter`] exactly — each `AND` node keeps its guard + `and` charge on entry and its
//! left-then-right short-circuit — whose leaves are either a [`SpanAtom`], evaluated on the leaf page's
//! stored bytes without building a value, or a generic predicate evaluated by the ordinary evaluator
//! over a reusable masked scratch row. An atom charges exactly what the evaluator charges for its
//! subtree, and whenever its column's bytes are not available in place (a Decoded leaf, an out-of-line
//! or compressed value, a body that is not exactly well-formed) it evaluates through the ordinary
//! evaluator instead — so results, charges, and errors are the evaluator's by construction.

use super::*;
use crate::layout_gen::LayoutClass;
use crate::pmap::Node;

/// The scratch row a lane feeds the ordinary evaluator: column `c` holds record `i`'s resolved value
/// once [`ensure`](ScratchRow::ensure) filled it for the current record; a predicate is evaluated only
/// after every column it reads was filled. A stamp per column makes a fill happen at most once per
/// record however many predicates read the column.
pub(crate) struct ScratchRow {
    pub(crate) vals: Vec<Value>,
    stamp: Vec<u64>,
    generation: u64,
    filled: u64,
}

impl ScratchRow {
    pub(crate) fn new(width: usize) -> ScratchRow {
        ScratchRow {
            vals: vec![Value::Null; width],
            stamp: vec![0; width],
            generation: 1,
            filled: 0,
        }
    }

    /// Start a new record: every column's fill becomes stale.
    #[inline]
    pub(crate) fn next_record(&mut self) {
        self.generation += 1;
    }

    /// Resolve column `c` of record `i` into the scratch row, once per record — the inline decode,
    /// chain read, or decompression the row path's `resolve_columns` performs.
    #[inline]
    pub(crate) fn ensure(&mut self, node: &Node, i: usize, c: usize) -> Result<()> {
        if self.stamp[c] != self.generation {
            self.vals[c] = node.col_at_resolved(i, c)?;
            self.stamp[c] = self.generation;
            self.filled = self.generation;
        }
        Ok(())
    }

    /// A metadata consumer may see a reference. Only a full read stamps
    /// the column as resolved, so subsequent consumers still get its body.
    #[inline]
    pub(super) fn fill(&mut self, node: &Node, i: usize, c: usize, body: bool) -> Result<()> {
        if body {
            return self.ensure(node, i, c);
        }
        if self.stamp[c] != self.generation {
            self.vals[c] = node.col_at(i, c)?;
            self.filled = self.generation;
        }
        Ok(())
    }

    pub(super) fn materialized(&self) -> bool {
        self.filled == self.generation
    }

    /// Record `i`'s resolved column `c`: the value a predicate already resolved for this record, else
    /// read straight from the leaf (not stored). Callers use it only for a variable-width column read
    /// beside a predicate — where reusing the predicate's decode pays — and read the leaf directly
    /// otherwise.
    pub(crate) fn read(&self, node: &Node, i: usize, c: usize) -> Result<Value> {
        if self.stamp[c] == self.generation {
            return Ok(self.vals[c].clone());
        }
        node.col_at_resolved(i, c)
    }
}

/// A filter has its own read set. A projection or aggregate may need a
/// body only on survivors, even when the filter consumes its length.
pub(super) fn filter_reads(expr: &RExpr, types: &[ColType], mask: &[bool]) -> Vec<(usize, bool)> {
    let mut reads = vec![false; mask.len()];
    collect_touched(expr, 0, &mut reads);
    let mut bodies = vec![false; mask.len()];
    collect_body_reads(expr, 0, &mut bodies, |c, func| {
        types.get(c).is_some_and(|ty| match func {
            Some(f) => eval::stored_length(f, ty),
            None => !matches!(ty, ColType::Composite { .. }),
        })
    });
    (0..mask.len())
        .filter(|&c| reads[c] && mask[c])
        .map(|c| (c, bodies[c]))
        .collect()
}

/// A lane's compiled `WHERE`: the span evaluator when the predicate has at least one span atom, else
/// the plain filter — the columns the predicate reads resolved into the scratch row, then
/// [`RExpr::eval_filter`] — which is cheaper for a predicate the span compiler cannot help with.
/// `cols` is the predicate's own `collect_touched` set: a touched column only something else reads
/// (an aggregate operand, a projected column) is left to that reader, which reads it for survivors
/// alone.
pub(crate) enum LaneFilter<'a> {
    Span(SpanPred<'a>),
    /// The fill resolves all body reads, so a correlated subquery — which takes the scratch row
    /// as its outer row, and whose key/index bound encodes an outer value directly, bypassing the
    /// evaluator's resolve-on-touch — never sees a deferred one. Its outer reads are in `cols`
    /// (`collect_touched` follows correlated references).
    Plain {
        expr: &'a RExpr,
        cols: Vec<(usize, bool)>,
    },
}

impl<'a> LaneFilter<'a> {
    pub(crate) fn compile(
        filter: &'a RExpr,
        col_types: &[ColType],
        mask: &[bool],
        env: &EvalEnv,
    ) -> LaneFilter<'a> {
        let pred = SpanPred::compile(filter, col_types, mask, env);
        if pred.has_atom() {
            return LaneFilter::Span(pred);
        }
        LaneFilter::Plain {
            expr: filter,
            cols: filter_reads(filter, col_types, mask),
        }
    }

    /// Whether record `i` of `node` passes, starting a new scratch record.
    pub(crate) fn keep(
        &self,
        node: &Node,
        i: usize,
        scratch: &mut ScratchRow,
        env: &EvalEnv,
        m: &mut Meter,
    ) -> Result<bool> {
        scratch.next_record();
        match self {
            LaneFilter::Span(p) => p.eval_filter(node, i, scratch, env, m),
            LaneFilter::Plain { expr, cols } => {
                for &(c, body) in cols {
                    scratch.fill(node, i, c, body)?;
                }
                expr.eval_filter(&scratch.vals, env, m)
            }
        }
    }
}

// Reuse a bound decimal/constant comparison across producer and
// aggregate masks. The scale-dependent charge belongs to each reached row.
pub(super) struct DecimalTest {
    pub col: usize,
    op: CmpOp,
    rhs: Decimal,
}

impl DecimalTest {
    pub fn bind(expr: &RExpr, types: &[ColType]) -> Option<Self> {
        let RExpr::Compare {
            op,
            lhs,
            rhs,
            collation: None,
            ..
        } = expr
        else {
            return None;
        };
        let RExpr::Column(col) = **lhs else {
            return None;
        };
        if !matches!(
            types.get(col)?,
            ColType::FixedDecimal { .. } | ColType::Scalar(ScalarType::Decimal)
        ) {
            return None;
        }
        let rhs = match &**rhs {
            RExpr::ConstInt(i, _) => Decimal::from_i64(*i),
            RExpr::ConstDecimal(d) => d.clone(),
            _ => return None,
        };
        Some(Self { col, op: *op, rhs })
    }
    pub fn passes(&self, x: Option<Decimal>, cost: &mut i64) -> bool {
        *cost += operator_cost(self.op.op_name());
        let Some(x) = x else { return false };
        *cost += (crate::decimal::work_linear(&x, &self.rhs) - 1) as i64 * COSTS.decimal_work;
        match self.op {
            CmpOp::Lt => x < self.rhs,
            CmpOp::Gt => x > self.rhs,
            CmpOp::Eq => x == self.rhs,
            CmpOp::Le => x <= self.rhs,
            CmpOp::Ge => x >= self.rhs,
            CmpOp::Ne => x != self.rhs,
        }
    }
}

/// A fixed-cost, non-failing WHERE test can select a window once
/// without charging a later row early. Both the scan and every prefetch
/// use the same positions, even when the headroom shortens one batch.
pub(super) enum FoldFilter {
    Constant(bool),
    Projected(pipeline::IntegerProjection, pipeline::IntegerPredicate),
    Integer(
        Box<pipeline::selection::Selection>,
        usize,
        pipeline::IntegerPredicate,
    ),
    Boolean(usize),
    Null(usize, bool),
}

impl FoldFilter {
    pub(super) fn bind(
        filter: &LaneFilter<'_>,
        types: &[ColType],
        params: &[Value],
    ) -> Option<Self> {
        let expr = match filter {
            LaneFilter::Span(SpanPred::Atom(SpanAtom {
                col,
                kind: AtomKind::NullTest { negated },
                ..
            })) => return Some(Self::Null(*col, *negated)),
            LaneFilter::Plain { expr, .. } => *expr,
            _ => return None,
        };
        if let RExpr::Column(c) = expr
            && matches!(types.get(*c), Some(ColType::Scalar(ty)) if ty.is_bool())
        {
            return Some(Self::Boolean(*c));
        }
        match expr {
            RExpr::ConstBool(value) => return Some(Self::Constant(*value)),
            RExpr::ConstNull => return Some(Self::Constant(false)),
            _ => (),
        }
        // IntegerProjection checks the divisor at bind time. Only these
        // projections are total over all stored inputs.
        if let Some((left, test)) = pipeline::IntegerPredicate::comparison(expr)
            && matches!(
                left,
                RExpr::Arith {
                    op: ArithOp::Div | ArithOp::Mod,
                    ..
                }
            )
        {
            return Some(Self::Projected(
                pipeline::IntegerProjection::bind(left, types)?,
                test,
            ));
        }
        let (col, test) = pipeline::IntegerPredicate::bound_column(expr, params)?;
        let selection = pipeline::selection::Selection::bind(expr, types, params)?;
        Some(Self::Integer(Box::new(selection), col, test))
    }

    pub(super) fn select(
        &mut self,
        node: &crate::pmap::Node,
        rows: std::ops::Range<usize>,
        selected: &mut [bool],
        log: Option<&paths::PathLog>,
    ) -> Option<()> {
        match self {
            Self::Constant(value) => selected.fill(*value),
            Self::Projected(expr, test) => {
                for (keep, i) in selected.iter_mut().zip(rows) {
                    *keep = test.passes(expr.read(node, i).ok()?);
                }
            }
            Self::Integer(test, ..) => {
                let (n, _) = test.evaluate(node, rows, log)?;
                selected.fill(false);
                for &j in &test.rows[..n] {
                    selected[usize::from(j)] = true;
                }
            }
            Self::Boolean(c) => {
                for (keep, i) in selected.iter_mut().zip(rows) {
                    *keep = node.col_at(i, *c).ok()?.is_true();
                }
            }
            Self::Null(c, negated) => {
                for (keep, i) in selected.iter_mut().zip(rows) {
                    *keep = node.col_is_null(i, *c) != *negated;
                }
            }
        }
        Some(())
    }

    pub(super) fn select_projected(
        &self,
        input: pipeline::BoundColumns<'_>,
        selected: &mut [bool],
    ) -> Option<()> {
        for (i, keep) in selected.iter_mut().enumerate() {
            *keep = match self {
                Self::Constant(b) => *b,
                Self::Null(c, negated) => !input.present(*c, i) != *negated,
                Self::Integer(_, c, test) => test.passes(input.get(*c, i)),
                Self::Projected(expr, test) => test.passes(
                    expr.eval(|v| match v {
                        pipeline::IntegerInput::Column(c, _) => input.get(c, i),
                        pipeline::IntegerInput::Literal(x) => Some(x),
                    })
                    .ok()?,
                ),
                Self::Boolean(c) => input.get(*c, i) == Some(1),
            };
        }
        Some(())
    }

    pub(super) fn cost(&self) -> i64 {
        match self {
            Self::Constant(_) => 0,
            Self::Projected(expr, test) => expr.cost() + test.cost(),
            Self::Integer(_, _, test) => test.cost(),
            Self::Null(..) => COSTS.operator_eval,
            Self::Boolean(_) => 0,
        }
    }

    pub(super) fn charge(&self, m: &mut Meter) -> Result<()> {
        match self {
            Self::Constant(_) => m.guard(),
            Self::Projected(_, _) => m.charge_guard(self.cost()),
            Self::Integer(_, _, test) => m.charge_guard(test.cost()),
            Self::Null(..) => {
                m.guard()?;
                m.charge(COSTS.operator_eval);
                Ok(())
            }
            Self::Boolean(_) => m.guard(),
        }
    }
}

/// A compiled lane predicate (the module doc).
pub(crate) enum SpanPred<'a> {
    And(Box<SpanPred<'a>>, Box<SpanPred<'a>>),
    Atom(SpanAtom<'a>),
    /// A predicate for the ordinary evaluator, with the touched columns it reads (its
    /// `collect_touched` set — the same analysis that built the lane's mask).
    Generic(&'a RExpr, Vec<(usize, bool)>),
}

/// A predicate leaf evaluated on its column's stored bytes. `expr` is the original leaf, evaluated
/// by the ordinary evaluator when the bytes are not available in place.
pub(crate) struct SpanAtom<'a> {
    expr: &'a RExpr,
    col: usize,
    kind: AtomKind,
}

enum AtomKind {
    Length(LengthTest),
    /// `col IS [NOT] NULL` over a non-composite column.
    NullTest {
        negated: bool,
    },
    /// `col = k` / `col <> k` over `text` or `bytea`: `k` is the constant's payload bytes, `k_width`
    /// its `varlen_compare` width (code points or bytes), `base` the operator charge plus the
    /// constant operand's replayed charge.
    BytesEq {
        negated: bool,
        text: bool,
        k: Vec<u8>,
        k_width: usize,
        base: i64,
    },
    /// Array containment / overlap against a constant array: `k` holds the constant's non-NULL
    /// element bodies (encoded exactly as stored), `k_has_null` whether it has a NULL element.
    ArrayOp {
        op: ArrayOpKind,
        elem: ElemCodec,
        k: Vec<Vec<u8>>,
        k_count: i64,
        k_has_null: bool,
        base: i64,
        spans: std::cell::RefCell<Vec<(usize, usize)>>,
    },
}

/// A bound direct-column byte/bit length, shared by aggregate operands
/// and comparisons. Other expressions use the ordinary evaluator.
#[derive(Clone, Copy)]
pub(super) struct StringLength {
    pub(super) col: usize,
    func: ScalarFunc,
}

impl StringLength {
    pub(super) fn bind(expr: &RExpr, types: &[ColType], mask: &[bool]) -> Option<Self> {
        let RExpr::ScalarFunc { func, args, .. } = expr else {
            return None;
        };
        let [RExpr::Column(col)] = args.as_slice() else {
            return None;
        };
        (*mask.get(*col)? && eval::stored_length(*func, types.get(*col)?)).then_some(Self {
            col: *col,
            func: *func,
        })
    }

    pub(super) fn read(&self, node: &Node, i: usize, m: &mut Meter) -> Result<Option<i64>> {
        m.guard()?;
        m.charge(COSTS.operator_eval);
        m.guard()?;
        Ok(node
            .string_octets(i, self.col)?
            .map(|n| eval::length_from_bytes(self.func, n)))
    }
}

/// Bind thresholds once per execution. Only a successfully evaluated
/// integer constant can be commuted past the length call.
#[derive(Clone, Copy)]
struct LengthTest {
    length: StringLength,
    test: pipeline::IntegerPredicate,
    base: i64,
}

impl LengthTest {
    fn bind(expr: &RExpr, types: &[ColType], mask: &[bool], env: &EvalEnv) -> Option<Self> {
        let RExpr::Compare {
            op,
            lhs,
            rhs,
            collation: None,
            ..
        } = expr
        else {
            return None;
        };
        let (length, bound, cmp) = if let Some(length) = StringLength::bind(lhs, types, mask) {
            (length, rhs, *op)
        } else {
            (StringLength::bind(rhs, types, mask)?, lhs, flip_cmp(*op))
        };
        if !integer_operand(bound, Some(env.params)) {
            return None;
        }
        let mut meter = Meter::new();
        let Value::Int(n) = bound.eval(&[], env, &mut meter).ok()? else {
            return None;
        };
        Some(Self {
            length,
            test: pipeline::IntegerPredicate::new(cmp, n),
            base: operator_cost(op.op_name()) + meter.accrued,
        })
    }
}

/// A count filtered solely by lengths of one column. The same checked
/// span supplies all reached tests and the record's complete scan units.
pub(super) struct LengthCount {
    col: usize,
    tests: Vec<LengthTest>,
    max_cost: i64,
}

impl LengthCount {
    pub(super) fn bind(filter: &LaneFilter, mask: &[bool], specs: &[AggSpec]) -> Option<Self> {
        let LaneFilter::Span(pred) = filter else {
            return None;
        };
        if !specs
            .iter()
            .all(|s| s.plan == AggPlan::CountStar || s.counts_presence())
        {
            return None;
        }
        let mut cols = (0..mask.len()).filter(|&c| mask[c]);
        let col = cols.next()?;
        if cols.next().is_some() {
            return None;
        }
        let mut count = Self {
            col,
            tests: Vec::new(),
            max_cost: 0,
        };
        count.append(pred, 0)?;
        Some(count)
    }

    // Charge an AND on entry, with the first test of its left subtree.
    // Short-circuiting then also skips every unreached operator charge.
    fn append(&mut self, pred: &SpanPred, prefix: i64) -> Option<()> {
        match pred {
            SpanPred::And(l, r) => {
                self.append(l, prefix + operator_cost("and"))?;
                self.append(r, 0)
            }
            SpanPred::Atom(SpanAtom {
                kind: AtomKind::Length(t),
                ..
            }) if t.length.col == self.col && self.tests.len() < 8 => {
                let mut t = *t;
                t.base += prefix + COSTS.operator_eval;
                self.max_cost += t.base;
                self.tests.push(t);
                Some(())
            }
            _ => None,
        }
    }

    pub(super) fn reduce(
        &self,
        leaf: &crate::format::PackedLeaf,
        range: std::ops::Range<usize>,
        units: &mut crate::format::ScanUnits,
        meter: &mut Meter,
    ) -> Result<Option<usize>> {
        if meter.pending_trips(self.max_cost * range.len() as i64) {
            return Ok(None);
        }
        let mut cost = 0;
        let mut kept = 0;
        'rows: for i in range {
            let bytes = leaf.string_octets(self.col, i, Some(units))?;
            for t in &self.tests {
                cost += t.base;
                if !t
                    .test
                    .passes(bytes.map(|n| eval::length_from_bytes(t.length.func, n)))
                {
                    continue 'rows;
                }
            }
            kept += 1;
        }
        meter.charge(cost);
        Ok(Some(kept))
    }
}

#[derive(Clone, Copy)]
enum ArrayOpKind {
    /// `col @> k` (or `k <@ col`).
    ColContainsK,
    /// `col <@ k` (or `k @> col`).
    KContainsCol,
    /// `col && k`.
    Overlaps,
}

/// How an array element body is delimited — the element types whose value equality is byte
/// equality of their stored bodies (`strict_elem_eq` over text/bytea is byte order; integers are a
/// fixed-width bijective codec).
#[derive(Clone, Copy)]
enum ElemCodec {
    /// Varint length + UTF-8 bytes.
    Text,
    /// Varint length + bytes.
    Bytea,
    /// A fixed-width int-be-signflip body (an integer layout class).
    Fixed(usize),
}

impl ElemCodec {
    // Only layouts whose entire value domain can be checked from the body.
    // In particular a constrained integer-class element must reach its
    // stored-range validator during decoding.
    fn bind(elem: &ColType) -> Option<(Self, ScalarType)> {
        match elem {
            ColType::Scalar(s) if s.is_class(LayoutClass::Varbytes) && s.uses_class_equality() => {
                Some((if s.is_text() { Self::Text } else { Self::Bytea }, *s))
            }
            ColType::Host(h) if h.entry.is_bytea() => {
                Some((Self::Bytea, ScalarType::CarrierVarbytes))
            }
            ColType::Scalar(s) if s.class_integer() => {
                Some((Self::Fixed(s.class_body_width()), *s))
            }
            ColType::Host(h)
                if h.is_int()
                    && h.entry.stored_valid.is_none()
                    && h.entry.stored_range.is_none() =>
            {
                let s = h.carrier();
                Some((Self::Fixed(s.class_body_width()), s))
            }
            _ => None,
        }
    }
}

/// A count belongs to one input record. Reuse the filter's resolved
/// string if present, otherwise inspect the packed body directly.
#[derive(Default)]
pub(super) struct CharacterLength {
    pub(super) col: usize,
    generation: u64,
    lengths: Option<crate::format::TextLengths>,
}

impl CharacterLength {
    pub(super) fn bind(expr: &RExpr, types: &[ColType], mask: &[bool]) -> Option<Self> {
        let RExpr::ScalarFunc {
            func: ScalarFunc::Length,
            args,
            ..
        } = expr
        else {
            return None;
        };
        let [RExpr::Column(col)] = args.as_slice() else {
            return None;
        };
        (*mask.get(*col)? && matches!(types.get(*col)?, ColType::Scalar(s) if s.is_text()))
            .then_some(Self {
                col: *col,
                ..Self::default()
            })
    }

    pub(super) fn read(
        &mut self,
        node: &Node,
        i: usize,
        scratch: &mut ScratchRow,
        meter: &mut Meter,
    ) -> Result<Value> {
        meter.guard()?;
        meter.charge(COSTS.operator_eval);
        meter.guard()?;
        if self.generation != scratch.generation {
            self.lengths = if scratch.stamp[self.col] != scratch.generation
                && let Some(packed) = &node.packed
            {
                packed.text_lengths(self.col, i)?
            } else {
                scratch.ensure(node, i, self.col)?;
                match &scratch.vals[self.col] {
                    Value::Text(text) => Some(crate::format::TextLengths::from_str(text)),
                    Value::Null => None,
                    _ => unreachable!("bound character length requires plain text"),
                }
            };
            self.generation = scratch.generation;
        }
        // Each occurrence owns the full charge even when the count is shared.
        let Some(lengths) = self.lengths else {
            return Ok(Value::Null);
        };
        meter.charge(character_traversal(
            lengths.bytes,
            lengths.bytes - lengths.chars,
        ));
        Ok(Value::Int(lengths.chars as i64))
    }
}

/// One length per source column and record, shared by aggregate operands.
/// The occurrence still owns both its operator charge and the column guard.
pub(super) struct ArrayLength {
    pub(super) col: usize,
    elem: Option<ElemCodec>,
    generation: u64,
    count: Option<usize>,
}

impl ArrayLength {
    pub(super) fn new(col: usize, ty: &ColType) -> Self {
        let elem = match ty {
            ColType::Array(t) => ElemCodec::bind(t).map(|(codec, _)| codec),
            _ => None,
        };
        Self {
            col,
            elem,
            generation: 0,
            count: None,
        }
    }

    fn stored_count(&self, node: &Node, i: usize) -> Option<Option<usize>> {
        if let Some(n) = node.array_length(i, self.col) {
            return Some(n);
        }
        let elem = self.elem?;
        let Some(span) = node.col_span(i, self.col)? else {
            return Some(None);
        };
        let body = crate::format::inline_plain_body(&span)?;
        array_element_spans(body, elem, None).map(Some)
    }

    pub(super) fn read(
        &mut self,
        node: &Node,
        i: usize,
        scratch: &mut ScratchRow,
        meter: &mut Meter,
    ) -> Result<Value> {
        if self.generation != scratch.generation {
            self.count = if scratch.stamp[self.col] != scratch.generation
                && let Some(count) = self.stored_count(node, i)
            {
                count
            } else {
                scratch.ensure(node, i, self.col)?;
                match &scratch.vals[self.col] {
                    Value::Array(a) => Some(a.elements.len()),
                    Value::Null => None,
                    _ => unreachable!("cardinality requires an array"),
                }
            };
            self.generation = scratch.generation;
        }
        meter.guard()?;
        meter.charge(COSTS.operator_eval);
        meter.guard()?;
        Ok(self.count.map_or(Value::Null, |n| Value::Int(n as i64)))
    }
}

impl<'a> SpanPred<'a> {
    /// Compile `filter` for a lane over a single base relation whose column types are `col_types`
    /// and whose touched set is `mask`. Never fails: a leaf the span evaluator does not recognize
    /// stays a generic predicate.
    pub(crate) fn compile(
        filter: &'a RExpr,
        col_types: &[ColType],
        mask: &[bool],
        env: &EvalEnv,
    ) -> SpanPred<'a> {
        match filter {
            RExpr::And(l, r, _) => SpanPred::And(
                Box::new(SpanPred::compile(l, col_types, mask, env)),
                Box::new(SpanPred::compile(r, col_types, mask, env)),
            ),
            e => match compile_atom(e, col_types, mask, env) {
                Some(a) => SpanPred::Atom(a),
                None => SpanPred::Generic(e, filter_reads(e, col_types, mask)),
            },
        }
    }

    /// Whether the predicate has at least one span atom.
    fn has_atom(&self) -> bool {
        match self {
            SpanPred::And(l, r) => l.has_atom() || r.has_atom(),
            SpanPred::Atom(_) => true,
            SpanPred::Generic(..) => false,
        }
    }

    /// Whether record `i` of `node` passes — `RExpr::eval_filter` over the record's row, with
    /// identical charges.
    pub(crate) fn eval_filter(
        &self,
        node: &Node,
        i: usize,
        scratch: &mut ScratchRow,
        env: &EvalEnv,
        m: &mut Meter,
    ) -> Result<bool> {
        match self {
            SpanPred::And(l, r) => {
                m.guard()?;
                m.charge(operator_cost("and"));
                Ok(l.eval_filter(node, i, scratch, env, m)?
                    && r.eval_filter(node, i, scratch, env, m)?)
            }
            SpanPred::Atom(a) => {
                if let Some(keep) = a.eval_span(node, i, m)? {
                    return Ok(keep);
                }
                scratch.ensure(node, i, a.col)?;
                Ok(a.expr.eval(&scratch.vals, env, m)?.is_true())
            }
            SpanPred::Generic(e, cols) => {
                for &(c, body) in cols {
                    scratch.fill(node, i, c, body)?;
                }
                Ok(e.eval(&scratch.vals, env, m)?.is_true())
            }
        }
    }
}

impl SpanAtom<'_> {
    /// Evaluate on the stored bytes, charging exactly what the evaluator charges for this leaf;
    /// `None` (charging nothing) when the bytes are not available in place, so the caller evaluates
    /// the leaf through the evaluator.
    fn eval_span(&self, node: &Node, i: usize, m: &mut Meter) -> Result<Option<bool>> {
        match &self.kind {
            AtomKind::Length(t) => {
                m.guard()?;
                m.charge(t.base);
                let n = t.length.read(node, i, m)?;
                m.guard()?;
                Ok(Some(t.test.passes(n)))
            }
            AtomKind::NullTest { negated } => {
                m.guard()?;
                m.charge(COSTS.operator_eval);
                Ok(Some(node.col_is_null(i, self.col) != *negated))
            }
            AtomKind::BytesEq {
                negated,
                text,
                k,
                k_width,
                base,
            } => {
                let Some(span) = node.col_span(i, self.col) else {
                    return Ok(None);
                };
                let Some(span) = span else {
                    // A NULL operand: the comparison is NULL (not TRUE) and charges no length work.
                    m.guard()?;
                    m.charge(*base);
                    return Ok(Some(false));
                };
                // An inline string in a leaf is its tag and its content (format.md "Leaf node").
                let Some(payload) = crate::format::inline_string_payload(&span) else {
                    return Ok(None);
                };
                let width = if *text {
                    match std::str::from_utf8(payload) {
                        Ok(s) => s.chars().count(),
                        Err(_) => return Ok(None),
                    }
                } else {
                    payload.len()
                };
                m.guard()?;
                m.charge(*base);
                m.charge(COSTS.varlen_compare * (width.min(*k_width).max(1) as i64 - 1));
                m.guard()?;
                Ok(Some((payload == k.as_slice()) != *negated))
            }
            AtomKind::ArrayOp {
                op,
                elem,
                k,
                k_count,
                k_has_null,
                base,
                spans,
            } => {
                if matches!(elem, ElemCodec::Fixed(_))
                    && let Some(mut values) = node.integer_array(i, self.col)
                {
                    m.guard()?;
                    m.charge(*base + super::array_traversal(values.len() as i64, *k_count));
                    m.guard()?;
                    // Kind 4 has no NULL elements. A NULL in k never matches,
                    // so it only rules out the column containing all of k.
                    let in_k = |v| k.iter().any(|b| crate::format::be_uint(b) == v);
                    return Ok(Some(match op {
                        ArrayOpKind::ColContainsK => {
                            !*k_has_null
                                && k.iter().all(|b| {
                                    let word = crate::format::be_uint(b);
                                    values.clone().any(|v| v == word)
                                })
                        }
                        ArrayOpKind::KContainsCol => values.all(in_k),
                        ArrayOpKind::Overlaps => values.any(in_k),
                    }));
                }
                let Some(span) = node.col_span(i, self.col) else {
                    return Ok(None);
                };
                let Some(span) = span else {
                    // A NULL array operand: the operator is NULL (not TRUE).
                    m.guard()?;
                    m.charge(*base);
                    return Ok(Some(false));
                };
                let Some(body) = crate::format::inline_plain_body(&span) else {
                    return Ok(None);
                };
                let mut spans = spans.borrow_mut();
                let Some(n) = array_element_spans(body, *elem, Some(&mut spans)) else {
                    return Ok(None);
                };
                m.guard()?;
                let col_has_null = spans.len() != n;
                m.charge(*base + super::array_traversal(n as i64, *k_count));
                m.guard()?;
                let elem_at = |s: &(usize, usize)| &body[s.0..s.1];
                let in_col = |kb: &[u8]| spans.iter().any(|s| elem_at(s) == kb);
                let in_k = |s: &(usize, usize)| k.iter().any(|kb| kb.as_slice() == elem_at(s));
                let keep = match op {
                    // Every k element (a NULL one matches nothing) equals some column element.
                    ArrayOpKind::ColContainsK => !*k_has_null && k.iter().all(|kb| in_col(kb)),
                    // Every column element (a NULL one matches nothing) equals some k element.
                    ArrayOpKind::KContainsCol => !col_has_null && spans.iter().all(in_k),
                    ArrayOpKind::Overlaps => spans.iter().any(in_k),
                };
                Ok(Some(keep))
            }
        }
    }
}

/// Validate an inline array body (spec/design/array.md §4) and optionally collect non-NULL
/// element spans. Return the count including NULLs. `None` unless the body is
/// exactly well-formed — the header the decoder accepts, every element in bounds, text elements valid
/// UTF-8, and no trailing bytes — so a malformed body falls back to the decoder, which reports it.
fn array_element_spans(
    body: &[u8],
    elem: ElemCodec,
    mut spans: Option<&mut Vec<(usize, usize)>>,
) -> Option<usize> {
    if let Some(out) = &mut spans {
        out.clear();
    }
    let (&ndim, rest) = body.split_first()?;
    let (&flags, _) = rest.split_first()?;
    if flags & !0x01 != 0 {
        return None;
    }
    let mut pos = 2usize;
    if ndim == 0 {
        return (pos == body.len()).then_some(0);
    }
    if ndim > 6 {
        return None;
    }
    let mut n = 1usize;
    for _ in 0..ndim {
        let dim = body.get(pos..pos + 8)?;
        let len = u32::from_be_bytes(dim[..4].try_into().unwrap());
        let lower = i32::from_be_bytes(dim[4..].try_into().unwrap());
        i32::try_from(i64::from(lower) + i64::from(len) - 1).ok()?;
        n = n.checked_mul(len as usize)?;
        pos += 8; // length + lower bound
    }
    let has_nulls = flags & 0x01 != 0;
    if spans.is_none()
        && !has_nulls
        && let ElemCodec::Fixed(w) = elem
    {
        return (n.checked_mul(w)? == body.len() - pos).then_some(n);
    }
    let bitmap = if has_nulls {
        let b = body.get(pos..pos + n.div_ceil(8))?;
        pos += b.len();
        b
    } else {
        &[]
    };
    for e in 0..n {
        if has_nulls && bitmap[e / 8] & (0x80 >> (e % 8)) != 0 {
            continue;
        }
        let payload = match elem {
            ElemCodec::Text | ElemCodec::Bytea => crate::format::varbytes_span(body, pos)?,
            ElemCodec::Fixed(w) => pos..pos + w,
        };
        let end = payload.end;
        let bytes = body.get(payload)?;
        if matches!(elem, ElemCodec::Text) && std::str::from_utf8(bytes).is_err() {
            return None;
        }
        if let Some(out) = &mut spans {
            out.push((pos, end));
        }
        pos = end;
    }
    (pos == body.len()).then_some(n)
}

/// No expression other than a literal, binding or built-in cast of a binding.
/// Planning can check the shape before parameter values are available.
pub(super) fn integer_operand(e: &RExpr, params: Option<&[Value]>) -> bool {
    let i = match e {
        RExpr::ConstInt(..) | RExpr::ConstNull => return true,
        RExpr::Param(i) => *i,
        _ => match plain_parameter_cast(e) {
            Some((i, target)) if target.is_integer() => i,
            _ => return false,
        },
    };
    params.is_none_or(|p| matches!(p.get(i), Some(Value::Int(_) | Value::Null)))
}

/// A row-independent constant operand, evaluated once: its value and the charge the evaluator
/// accrues evaluating it (replayed per row). Only literal shapes qualify — a text / bytea / host /
/// integer / NULL literal, a folded array constant, a bind parameter, or a flat `ARRAY[...]` of those
/// and simple integer expressions. A failed cast or arithmetic operation stays on the ordinary path,
/// where it only raises if evaluation reaches it.
fn constant_operand(e: &RExpr, env: &EvalEnv) -> Option<(Value, i64)> {
    fn literal(e: &RExpr) -> bool {
        matches!(
            e,
            RExpr::ConstText(_)
                | RExpr::ConstBpchar(_)
                | RExpr::ConstHost(_)
                | RExpr::ConstInt(..)
                | RExpr::ConstNull
                | RExpr::ConstArray(_)
                | RExpr::Param(_)
        )
    }
    let integer = |e: &RExpr| integer_operand(e, Some(env.params));
    let ok = match e {
        RExpr::Array { elems, nested, .. } => {
            !*nested
                && elems.iter().all(|e| {
                    literal(e)
                        || integer(e)
                        || matches!(e, RExpr::Arith {
                            op: ArithOp::Add | ArithOp::Sub,
                            lhs, rhs, result, kreg: None,
                        } if result.is_integer() && integer(lhs) && integer(rhs))
                })
        }
        e => literal(e),
    };
    if !ok {
        return None;
    }
    let mut m = Meter::new();
    let v = e.eval(&[], env, &mut m).ok()?;
    Some((v, m.accrued))
}

fn compile_atom<'a>(
    e: &'a RExpr,
    col_types: &[ColType],
    mask: &[bool],
    env: &EvalEnv,
) -> Option<SpanAtom<'a>> {
    let column = |x: &RExpr| match x {
        RExpr::Column(c) if *c < mask.len() && mask[*c] && *c < col_types.len() => Some(*c),
        _ => None,
    };
    match e {
        RExpr::IsNull {
            operand, negated, ..
        } => {
            let col = column(operand)?;
            // A composite's IS NULL is the all-fields rule (composite.md §5) — not nullness.
            if matches!(col_types[col], ColType::Composite { .. }) {
                return None;
            }
            Some(SpanAtom {
                expr: e,
                col,
                kind: AtomKind::NullTest { negated: *negated },
            })
        }
        RExpr::Compare { op, lhs, rhs, .. } => {
            if let Some(t) = LengthTest::bind(e, col_types, mask, env) {
                return Some(SpanAtom {
                    expr: e,
                    col: t.length.col,
                    kind: AtomKind::Length(t),
                });
            }
            let negated = match op {
                CmpOp::Eq => false,
                CmpOp::Ne => true,
                _ => return None,
            };
            let (col, other) = match (column(lhs), column(rhs)) {
                (Some(c), None) => (c, rhs),
                (None, Some(c)) => (c, lhs),
                _ => return None,
            };
            // A varbytes type using its class's equality — byte identity (layout-classes.md §3):
            // text (not bpchar, whose equality is custom; not json, which has none), and bytea and
            // a host type of that class.
            let class_eq =
                |s: &ScalarType| s.is_class(LayoutClass::Varbytes) && s.uses_class_equality();
            // Only such a column, or a varbytes host column, has a byte-identity atom; any other
            // returns before the constant is evaluated or an atom built (this compiles per
            // execution).
            match &col_types[col] {
                ColType::Scalar(s) if class_eq(s) => {}
                // A custom-key type's bytes are not its equality (host-types.md §2.3). A host
                // column's stored bytes are a varbytes body only when its use stores in varbytes,
                // and its comparison is metered as varbytes only when its type is of that class
                // (layout-classes.md §13.7 7i items 3, 4): a class rule may make the two differ,
                // and then there is no atom.
                ColType::Host(t)
                    if t.class() == LayoutClass::Varbytes
                        && t.entry.class() == LayoutClass::Varbytes
                        && !t.entry.custom_key() => {}
                _ => return None,
            }
            let (k, charge) = constant_operand(other, env)?;
            let (text, k, k_width) = match (&col_types[col], k) {
                (ColType::Scalar(s), Value::Text(t)) if class_eq(s) && s.is_text() => {
                    let w = t.chars().count();
                    (true, t.into_bytes(), w)
                }
                // bytea, the preloaded varbytes type (layout-classes.md §13.7): its inline value.
                (ColType::Host(t), Value::Bytea(b)) if t.entry.is_bytea() => {
                    let w = b.len();
                    (false, b, w)
                }
                // A host body is stored as a bytea's and its equality is byte identity
                // (packed-leaf.md Track A4): the atom compares the body with the constant's body.
                (ColType::Host(t), Value::Host(h))
                    if t.entry == h.ty && h.is_varbytes() && !t.entry.custom_key() =>
                {
                    let b = h.body().to_vec();
                    let w = b.len();
                    (false, b, w)
                }
                _ => return None,
            };
            Some(SpanAtom {
                expr: e,
                col,
                kind: AtomKind::BytesEq {
                    negated,
                    text,
                    k,
                    k_width,
                    base: operator_cost(op.op_name()) + charge,
                },
            })
        }
        RExpr::ArrayFunc { func, args, .. } if args.len() == 2 => {
            let (col, other, col_first) = match (column(&args[0]), column(&args[1])) {
                (Some(c), None) => (c, &args[1], true),
                (None, Some(c)) => (c, &args[0], false),
                _ => return None,
            };
            let op = match (func, col_first) {
                (ArrayFunc::Contains, true) | (ArrayFunc::ContainedBy, false) => {
                    ArrayOpKind::ColContainsK
                }
                (ArrayFunc::Contains, false) | (ArrayFunc::ContainedBy, true) => {
                    ArrayOpKind::KContainsCol
                }
                (ArrayFunc::Overlaps, _) => ArrayOpKind::Overlaps,
                _ => return None,
            };
            let ColType::Array(elem_ty) = &col_types[col] else {
                return None;
            };
            let (elem, scalar) = ElemCodec::bind(elem_ty)?;
            let (k, charge) = constant_operand(other, env)?;
            let Value::Array(arr) = k else {
                return None;
            };
            let mut bodies = Vec::with_capacity(arr.elements.len());
            let mut k_has_null = false;
            for v in &arr.elements {
                let fits = match (elem, v) {
                    (_, Value::Null) => {
                        k_has_null = true;
                        continue;
                    }
                    (ElemCodec::Text, Value::Text(_)) | (ElemCodec::Bytea, Value::Bytea(_)) => true,
                    (ElemCodec::Fixed(_), Value::Int(n)) if scalar.is_integer() => {
                        scalar.in_range(*n)
                    }
                    // A built-in's inline element of the column's own type (a date's, a
                    // timestamptz's, builtin-registration.md §3.6 item 5): every value of it has a
                    // body.
                    (ElemCodec::Fixed(_), v)
                        if matches!(&**elem_ty, ColType::Host(h)
                            if h.entry.inline_scalarless().is_some_and(|k| k.holds(v))) =>
                    {
                        true
                    }
                    // An integer-class host element: its lane value, encoded as its class's integer.
                    (ElemCodec::Fixed(_), Value::Host(h))
                        if matches!(&**elem_ty, ColType::Host(_)) =>
                    {
                        h.as_int().is_some_and(|n| scalar.in_range(n))
                    }
                    _ => false,
                };
                if !fits {
                    return None;
                }
                bodies.push(crate::format::encode_value(elem_ty, v)[1..].to_vec());
            }
            Some(SpanAtom {
                expr: e,
                col,
                kind: AtomKind::ArrayOp {
                    op,
                    elem,
                    k_count: arr.elements.len() as i64,
                    k: bodies,
                    k_has_null,
                    base: COSTS.operator_eval + charge,
                    spans: std::cell::RefCell::new(Vec::new()),
                },
            })
        }
        _ => None,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn text_array(elems: &[Option<&str>]) -> Vec<u8> {
        let vals = elems
            .iter()
            .map(|e| e.map_or(Value::Null, |s| Value::Text(s.into())))
            .collect();
        let ty = ColType::Array(Box::new(ColType::Scalar(ScalarType::Text)));
        crate::format::encode_value(&ty, &Value::Array(ArrayVal::one_dim(vals)))[1..].to_vec()
    }

    #[test]
    fn array_element_spans_walks_well_formed_bodies() {
        let mut spans = Vec::new();
        let body = text_array(&[Some("a"), None, Some("é"), Some("")]);
        assert_eq!(
            array_element_spans(&body, ElemCodec::Text, Some(&mut spans)),
            Some(4)
        );
        assert_eq!(array_element_spans(&body, ElemCodec::Text, None), Some(4));
        let elems: Vec<&[u8]> = spans.iter().map(|s| &body[s.0..s.1]).collect();
        assert_eq!(elems, vec![&[1, b'a'][..], &[2, 0xC3, 0xA9][..], &[0][..]]);
        let empty = text_array(&[]);
        assert_eq!(
            array_element_spans(&empty, ElemCodec::Text, Some(&mut spans)),
            Some(0)
        );
        assert!(spans.is_empty());
    }

    #[test]
    fn array_element_spans_rejects_malformed_bodies() {
        let mut spans = Vec::new();
        let body = text_array(&[Some("ab"), Some("c")]);
        // Truncated, trailing bytes, a reserved flag bit, ndim over the maximum.
        assert_eq!(
            array_element_spans(&body[..body.len() - 1], ElemCodec::Text, Some(&mut spans)),
            None
        );
        let mut trailing = body.clone();
        trailing.push(0);
        assert_eq!(
            array_element_spans(&trailing, ElemCodec::Text, Some(&mut spans)),
            None
        );
        let mut flags = body.clone();
        flags[1] = 0x02;
        assert_eq!(
            array_element_spans(&flags, ElemCodec::Text, Some(&mut spans)),
            None
        );
        let mut ndim = body.clone();
        ndim[0] = 7;
        assert_eq!(
            array_element_spans(&ndim, ElemCodec::Text, Some(&mut spans)),
            None
        );
        let mut bounds = body.clone();
        bounds[6..10].copy_from_slice(&i32::MAX.to_be_bytes());
        assert_eq!(array_element_spans(&bounds, ElemCodec::Text, None), None);
        // An element that is not valid UTF-8 leaves the decoder to report it.
        let bad = text_array(&[Some("ab")]);
        let mut bad = bad.clone();
        let last = bad.len() - 1;
        bad[last] = 0xFF;
        assert_eq!(
            array_element_spans(&bad, ElemCodec::Text, Some(&mut spans)),
            None
        );
        // The same bytes are a well-formed bytea element.
        assert_eq!(
            array_element_spans(&bad, ElemCodec::Bytea, Some(&mut spans)),
            Some(1)
        );
    }
}
