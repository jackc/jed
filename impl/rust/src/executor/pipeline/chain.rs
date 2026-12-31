//! Fold a packed scan or owned integer blocks through transient SELECT slots.
mod floats;
mod index;
mod integer_groups;
mod integer_windows;
pub(in crate::executor) use index::indexed;
pub(super) use integer_windows::{Joined, Writer};
use integer_windows::{Projected, Reduction, SourceWindow};
mod mixed;
mod output;
pub(super) use mixed::{Mixed, mixed_cte};
mod render;
mod scalar;
mod tuple;
use super::predicate::{Test, compare_charge};
use super::*;
use crate::costs::{MEMORY_ENTRY, MEMORY_ROW, MEMORY_VALUE};
use crate::host_type::{HostEntry, host_int_value_of};
pub(crate) use output::GroupOutput;
use render::Render;
use scalar::Branch;
pub(in crate::executor) use scalar::{Word, WordProjection};
use std::collections::{HashMap, hash_map::Entry};
use tuple::TupleIndex;

#[derive(Clone, Copy)]
pub(super) enum Source<'a> {
    Leaf(&'a crate::pmap::Node, usize),
    Block(&'a owned::Block, usize),
    Slots(&'a [Option<i64>]),
}
impl Source<'_> {
    #[inline]
    pub(super) fn read(self, input: IntegerInput) -> Option<i64> {
        let c = match input {
            IntegerInput::Column(c, _) => c,
            IntegerInput::Literal(n) => return Some(n),
        };
        match self {
            Self::Leaf(node, i) => input.read(node, i),
            Self::Block(cols, i) => cols[c][i],
            Self::Slots(slots) => slots[c],
        }
    }
}

// Bind against the current stage so a projected ordinal can never
// address the underlying scan. Widen real exactly for mixed comparisons.
pub(super) struct FloatTest {
    lhs: WordProjection,
    rhs: f64,
    op: CmpOp,
    unit: i64,
}

impl FloatTest {
    pub(super) fn bind(op: CmpOp, lhs: &RExpr, rhs: &RExpr, types: &[ColType]) -> Option<Self> {
        let rhs = match rhs {
            RExpr::ConstFloat32(x) => f64::from(*x),
            RExpr::ConstFloat64(x) => *x,
            _ => return None,
        };
        let lhs = WordProjection::bind(lhs, types)?;
        if lhs.ty == Word::Boolean {
            return None;
        }
        let unit = operator_cost(op.op_name()) + lhs.cost();
        Some(Self { lhs, rhs, op, unit })
    }

    pub(super) fn passes(&self, row: Source, pending: &mut i64) -> std::result::Result<bool, ()> {
        *pending += self.unit;
        let Some(bits) = self.lhs.eval(row)? else {
            return Ok(false);
        };
        let ord = crate::value::total_cmp_f64(self.lhs.ty.float(bits), self.rhs);
        Ok(match self.op {
            CmpOp::Eq => ord.is_eq(),
            CmpOp::Ne => !ord.is_eq(),
            CmpOp::Lt => ord.is_lt(),
            CmpOp::Le => ord.is_le(),
            CmpOp::Gt => ord.is_gt(),
            CmpOp::Ge => ord.is_ge(),
        })
    }
}

// Only touched text columns need a borrowed slot. Every alias of a
// column keeps this index, even across multiple projection stages.
fn text_inputs(types: &[ColType], mask: &[bool]) -> (Vec<usize>, Vec<Option<usize>>) {
    let mut cols = Vec::new();
    let mut slots = vec![None; types.len()];
    for (c, ty) in types.iter().enumerate() {
        if matches!(ty, ColType::Scalar(t) if t.is_text()) && mask[c] {
            slots[c] = Some(cols.len());
            cols.push(c);
        }
    }
    (cols, slots)
}

// Trace demand from the aggregate back through each permutation. A bare
// alias does no work. Every predicate and computed expression still needs
// all of its inputs, even if nobody consumes the result. These physical
// masks never replace the logical touched sets used to price the scan.
fn column_demands(producers: &[&SelectPlan], plan: &SelectPlan) -> Vec<Vec<bool>> {
    if producers.is_empty() {
        return Vec::new();
    }
    let mut masks = vec![plan.rel_masks[0].clone()];
    for p in producers.iter().rev() {
        let mut input = vec![false; p.rel_masks[0].len()];
        if let Some(filter) = p.filter.get() {
            collect_touched(filter, 0, &mut input);
        }
        for (expr, &needed) in p.projections.iter().zip(masks.last().unwrap()) {
            if needed || !matches!(expr, RExpr::Column(_)) {
                collect_touched(expr, 0, &mut input);
            }
        }
        masks.push(input);
    }
    masks.reverse();
    masks
}

pub(super) fn projected_types(plan: &SelectPlan) -> Option<Vec<ColType>> {
    plan.column_types
        .iter()
        .map(|t| match t {
            ResolvedType::Int(t) | ResolvedType::Float(t) => Some(ColType::Scalar(*t)),
            ResolvedType::Bool => Some(ColType::Scalar(ScalarType::Bool)),
            ResolvedType::Host(h)
                if !h.preloaded() && h.stored_range.is_none() && h.stored_valid.is_none() =>
            {
                Some(ColType::Host(crate::host_type::HostUse::of(h.clone())))
            }
            ResolvedType::Decimal => Some(ColType::Scalar(ScalarType::Decimal)),
            ResolvedType::Text => Some(ColType::Scalar(ScalarType::Text)),
            _ => None,
        })
        .collect()
}

struct ByteInput {
    slot: usize,
    column: usize,
    ty: crate::host_type::HostUse,
}

struct Project {
    filtered: i64,
    projected: i64,
    test: Option<Test>,
    skip: i64,
    left: i64,
    matches: i64,
    count: i64,
    unit: i64,
    decimal_ops: std::ops::Range<usize>,
    words: Vec<(usize, WordProjection)>,
    bytes: Vec<ByteInput>,
    branches: Vec<(usize, Branch)>,
    exprs: Vec<Option<IntegerProjection>>,
    slots: Vec<Option<i64>>,
}

fn decimal_operand(expr: &RExpr, types: &[ColType]) -> bool {
    match expr {
        RExpr::Column(i) => {
            matches!(types.get(*i), Some(ColType::FixedDecimal { .. }))
                || matches!(types.get(*i), Some(ColType::Scalar(t)) if t.is_decimal())
        }
        RExpr::Arith { result, .. } => result.is_decimal(),
        RExpr::ConstDecimal(_) => true,
        _ => false,
    }
}

// Carriers stay unboxed until a key or extremum escapes the fold. CASE
// and COALESCE preserve their arms' common type, including through NULLs.
pub(in crate::executor) fn integer_tag<'a>(
    expr: &'a RExpr,
    types: &'a [ColType],
) -> Option<&'a HostEntry> {
    match expr {
        RExpr::Column(c) => match types.get(*c)? {
            ColType::Host(h) if h.is_int() => Some(&h.entry),
            _ => None,
        },
        RExpr::ConstHost(Value::Host(h)) if h.ty.is_int() => Some(&h.ty),
        RExpr::Case { arms, els, .. } => arms
            .iter()
            .find_map(|(_, result)| integer_tag(result, types))
            .or_else(|| integer_tag(els, types)),
        RExpr::Coalesce { args, .. } => args.iter().find_map(|e| integer_tag(e, types)),
        _ => expr.kreg()?.host_result.as_ref().filter(|h| h.is_int()),
    }
}

fn typed_whole(plan: &SelectPlan, types: &[ColType]) -> bool {
    // The packed reduction consumes direct filter columns. A computed
    // comparison can instead run over the typed aggregate's input slots.
    if let Some((lhs, _)) = plan.filter.get().and_then(IntegerPredicate::comparison)
        && IntegerProjection::operation(lhs).is_some()
    {
        return true;
    }
    plan.agg_specs.iter().any(|spec| match spec.plan {
        AggPlan::SumFloat(_) | AggPlan::AvgFloat(_) => true,
        AggPlan::Count => spec
            .operand
            .as_ref()
            .is_some_and(|e| matches!(e, RExpr::Arith { result, .. } if result.is_float())),
        AggPlan::SumDecimal | AggPlan::Avg => matches!(
            &spec.operand, Some(RExpr::Arith { result, .. }) if result.is_integer()
        ),
        AggPlan::Min | AggPlan::Max => spec.operand.as_ref().is_some_and(|e| {
            decimal_operand(e, types)
                || WordProjection::bind(e, types).is_some_and(|p| p.ty != Word::Boolean)
        }),
        _ => false,
    })
}

struct SubstringKey {
    source: usize,
    window: SubstringWindow,
}

#[derive(Default)]
struct TextKeys {
    substrings: Vec<SubstringKey>,
    rendered: Vec<(usize, Render)>,
}

impl SubstringKey {
    fn bind<'a>(expr: &'a RExpr, text: &[Option<usize>]) -> Option<(Self, &'a RExpr)> {
        let RExpr::ScalarFunc {
            func: ScalarFunc::Substr,
            args,
            ..
        } = expr
        else {
            return None;
        };
        let [
            input @ RExpr::Column(c),
            RExpr::ConstInt(start, _),
            length @ ..,
        ] = args.as_slice()
        else {
            return None;
        };
        let count = match length {
            [] => None,
            [RExpr::ConstInt(n, _)] => Some(*n),
            _ => return None,
        };
        let source = text[*c]?;
        let window = SubstringWindow::new(*start, count)?;
        Some((Self { source, window }, input))
    }
}

impl Project {
    fn word(&self, i: usize) -> Option<Word> {
        self.words.iter().find(|(c, _)| *c == i).map(|(_, p)| p.ty)
    }
    // Grouping keys occupy the leading slots in grouping order. The
    // operands follow, reusing bare keys and bound decimal operations.
    fn aggregate(
        plan: &SelectPlan,
        types: &[ColType],
        text: &mut Vec<Option<usize>>,
        fixed: &mut fixed::Program,
        leaf: bool,
        text_inputs: usize,
        text_keys: &mut TextKeys,
        db: &Engine,
    ) -> Option<(Self, Vec<Option<usize>>)> {
        let mut fields = Vec::new();
        let mut columns = HashMap::new();
        let mut sliced = Vec::new();
        let mut render_cost = 0;
        let bare: Vec<_> = plan.group_keys.iter().copied().map(RExpr::Column).collect();
        for (&c, column) in plan.group_keys.iter().zip(&bare) {
            let key = if c < types.len() {
                column
            } else {
                plan.group_exprs.get(c - types.len())?
            };
            // Bind the source as a text alias. Give each derived key
            // its own slot, even if another field needs the original.
            if let Some((slice, input)) = SubstringKey::bind(key, text) {
                sliced.push(fields.len());
                text_keys.substrings.push(slice);
                fields.push((input, false));
                continue;
            }
            if let Some((render, inner, unit)) = Render::bind(key, types, db) {
                text_keys.rendered.push((fields.len(), render));
                fields.push((inner, false));
                render_cost += unit;
                continue;
            }
            let exact = decimal_operand(key, types);
            if let RExpr::Column(i) = key {
                columns.insert((*i, exact), fields.len());
            }
            fields.push((key, exact));
        }
        let mut operands = Vec::with_capacity(plan.agg_specs.len());
        for spec in &plan.agg_specs {
            let Some(e) = &spec.operand else {
                operands.push(None);
                continue;
            };
            // The decimal program shares arithmetic slots after binding
            // each occurrence for its logical cost.
            let exact = matches!(spec.plan, AggPlan::SumDecimal | AggPlan::Avg)
                || decimal_operand(e, types);
            let index = if let RExpr::Column(i) = e {
                *columns.entry((*i, exact)).or_insert_with(|| {
                    fields.push((e, exact));
                    fields.len() - 1
                })
            } else {
                fields.push((e, exact));
                fields.len() - 1
            };
            operands.push(Some(index));
        }
        let mut stage = Self::bind(plan, types, text, fixed, leaf, Some(&fields), None, false)?;
        stage.unit += render_cost;
        // Bind each occurrence for its charge before sharing the
        // projection. The ordered program includes widths and literal
        // bits. Never merge or renumber a grouping key.
        if stage.words.len() > 1 {
            let mut by_expr = HashMap::new();
            let mut aliases = HashMap::new();
            for (dest, expr) in &stage.words {
                if *dest >= plan.group_keys.len() && expr.column().is_none() {
                    let first = *by_expr.entry(expr).or_insert(*dest);
                    if first != *dest {
                        aliases.insert(*dest, first);
                    }
                }
            }
            if !aliases.is_empty() {
                for slot in operands.iter_mut().flatten() {
                    if let Some(&first) = aliases.get(slot) {
                        *slot = first;
                    }
                }
                stage.words.retain(|(slot, _)| !aliases.contains_key(slot));
            }
        }
        for (i, c) in sliced.into_iter().enumerate() {
            text[c] = Some(text_inputs + i);
            stage.unit += COSTS.operator_eval;
        }
        Some((stage, operands))
    }

    fn bind(
        plan: &SelectPlan,
        types: &[ColType],
        text: &mut Vec<Option<usize>>,
        fixed: &mut fixed::Program,
        leaf: bool,
        direct: Option<&[(&RExpr, bool)]>,
        demand: Option<&[bool]>,
        owned: bool,
    ) -> Option<Self> {
        let test = Test::bind(plan, types, text, leaf, fixed)?;
        let width = direct.map_or(plan.projections.len(), <[_]>::len);
        let mut words = vec![];
        let mut bytes = Vec::new();
        let mut branches = vec![];
        let mut exprs = Vec::with_capacity(width);
        // Renaming or duplicating a text column just forwards its leaf slot.
        let start = fixed.values.len();
        let mut bindings = fixed::Bindings::default();
        let mut decimal = vec![None; width];
        let mut aliases = vec![None; width];
        for c in 0..width {
            let (expr, exact) = match direct {
                Some(fields) => fields[c],
                None => (
                    &plan.projections[c],
                    matches!(plan.column_types[c], ResolvedType::Decimal),
                ),
            };
            if demand.is_some_and(|needed| !needed[c]) && matches!(expr, RExpr::Column(_)) {
                exprs.push(None);
                continue;
            }
            if direct.is_none()
                && matches!(&plan.column_types[c], ResolvedType::Host(h) if !h.is_int())
            {
                let RExpr::Column(i) = expr else { return None };
                let ColType::Host(ty) = &types[*i] else {
                    return None;
                };
                if !owned || ty.class() != crate::layout_gen::LayoutClass::Varbytes {
                    return None;
                }
                bytes.push(ByteInput {
                    slot: c,
                    column: *i,
                    ty: ty.clone(),
                });
                exprs.push(None);
                continue;
            }
            if exact {
                decimal[c] = Some(if direct.is_some() {
                    fixed.bind_group(expr, types, &mut bindings)?
                } else {
                    fixed.bind(expr, types, &mut bindings)?
                });
                exprs.push(None);
            } else if let RExpr::Column(i) = expr
                && let Some(slot) = text[*i]
            {
                aliases[c] = Some(slot);
                exprs.push(None);
            } else if leaf
                && direct.is_some()
                && c < plan.group_keys.len()
                && let RExpr::Column(i) = expr
                && let Some(ty) = stored_byte_key(&types[*i])
            {
                bytes.push(ByteInput {
                    slot: c,
                    column: *i,
                    ty: ty.clone(),
                });
                exprs.push(None);
            } else {
                if let Some(p) = IntegerProjection::bind(expr, types) {
                    exprs.push(Some(p))
                } else if let Some(p) = WordProjection::bind(expr, types) {
                    words.push((c, p));
                    exprs.push(None);
                } else {
                    branches.push((c, Branch::bind(expr, types)?));
                    exprs.push(None)
                }
            }
        }
        *text = aliases;
        fixed.columns = decimal;
        // Direct slots feed the fold without emitting an intermediate row.
        let (skip, left, emit) = if direct.is_some() {
            (0, i64::MAX, 0)
        } else {
            (
                plan.offset.unwrap_or_default(),
                plan.limit.unwrap_or(i64::MAX),
                COSTS.row_produced,
            )
        };
        Some(Self {
            filtered: 0,
            projected: 0,
            test,
            skip,
            left,
            matches: 0,
            count: 0,
            unit: emit
                + bindings.base
                + words.iter().map(|(_, p)| p.cost()).sum::<i64>()
                + exprs
                    .iter()
                    .flatten()
                    .map(IntegerProjection::cost)
                    .sum::<i64>(),
            slots: vec![None; width],
            words,
            bytes,
            branches,
            decimal_ops: start..fixed.values.len(),
            exprs,
        })
    }

    #[inline]
    fn project_slots(
        &mut self,
        row: Source<'_>,
        fixed: &mut fixed::Program,
        pending: &mut i64,
    ) -> std::result::Result<(), ()> {
        *pending += self.unit;
        for (slot, expr) in self.slots.iter_mut().zip(&self.exprs) {
            if let Some(p) = expr {
                *slot = p.eval(|x| row.read(x))?;
            }
        }
        for (dest, p) in &self.words {
            self.slots[*dest] = p.eval(row)?;
        }
        for (dest, branch) in &self.branches {
            self.slots[*dest] = branch.eval(row, pending)?
        }
        if !self.decimal_ops.is_empty() {
            fixed.eval(self.decimal_ops.clone(), row, pending)?;
        }
        Ok(())
    }
}

// A terminal window borrows one position at a time. Reuse the projection
// binder and slots, but publish no window changes until the input is safe.
pub(super) struct Window {
    output_types: Vec<ColType>,
    fixed: fixed::Program,
    text_cols: Vec<usize>,
    aliases: Vec<Option<usize>>,
    stages: Vec<Project>,
    done: bool,
}

pub(super) enum Pull {
    Emit(Row),
    End,
    Retry,
}

impl Window {
    pub(super) fn bind(
        inputs: &[Producer<'_>],
        plan: &SelectPlan,
        types: &[ColType],
    ) -> Option<Self> {
        let mut stages = Vec::with_capacity(inputs.len() + 1);
        let mut schema = None;
        let (text_cols, mut text) = text_inputs(types, &inputs[0].plan.rel_masks[0]);
        let mut fixed = fixed::Program::default();
        for p in inputs.iter().map(|i| i.plan).chain(std::iter::once(plan)) {
            let output = projected_types(p)?;
            stages.push(Project::bind(
                p,
                schema.as_deref().unwrap_or(types),
                &mut text,
                &mut fixed,
                schema.is_none(),
                None,
                None,
                false,
            )?);
            schema = Some(output);
        }
        let done = stages.iter().any(|s| s.left == 0);
        Some(Self {
            output_types: schema?,
            fixed,
            text_cols,
            aliases: text,
            stages,
            done,
        })
    }

    fn project<'a>(
        &'a mut self,
        mut row: Source<'a>,
        text: &[Option<&str>],
        pending: &mut i64,
    ) -> std::result::Result<(usize, bool), ()> {
        let width = self.stages.len();
        for (i, stage) in self.stages.iter_mut().enumerate() {
            let start = *pending;
            let pass = match &stage.test {
                Some(test) => test.passes(row, text, pending, &mut self.fixed)?,
                None => true,
            };
            stage.filtered = *pending - start;
            if !pass {
                return Ok((i, false));
            }
            if stage.skip > 0 {
                return Ok((i, true));
            }
            stage.project_slots(row, &mut self.fixed, pending)?;
            stage.projected = *pending - start - stage.filtered;
            row = Source::Slots(&stage.slots);
        }
        Ok((width, false))
    }

    fn output(&self, text: &[Option<&str>]) -> Row {
        let stage = self.stages.last().unwrap();
        stage
            .slots
            .iter()
            .enumerate()
            .map(|(i, value)| {
                if let Some(c) = self.aliases[i] {
                    text[c].map_or(Value::Null, |s| Value::Text(s.to_owned()))
                } else if let Some(slot) = self.fixed.columns[i] {
                    self.fixed.output(slot)
                } else if let Some(ty) = stage.word(i) {
                    value.map_or(Value::Null, |v| ty.value(v))
                } else if let ColType::Host(h) = &self.output_types[i] {
                    value.map_or(Value::Null, |v| host_int_value_of(&h.entry, v))
                } else {
                    value.map_or(Value::Null, Value::Int)
                }
            })
            .collect()
    }

    pub(super) fn next(&mut self, pipeline: &mut Pipeline, meter: &mut Meter) -> Result<Pull> {
        let Pipeline {
            stages,
            scan,
            filter_cost,
            scan_cost,
            producer_cost,
            consumer_filter,
            consumer_kept,
            ..
        } = pipeline;
        let scan = scan.as_mut().expect("a typed window has a store scan");
        while !self.done {
            let mut declined = false;
            let mut output = None;
            let taken = scan.try_slot(|node, i| {
                meter.checkpoint()?;
                let mut pending = COSTS.storage_row_read;
                // The borrowed strings cannot escape this visit. Keep common
                // narrow inputs on the stack, independent of alias count.
                let mut inline = [None; 4];
                let mut wide;
                let n = self.text_cols.len();
                let text = if n <= inline.len() {
                    &mut inline[..n]
                } else {
                    wide = vec![None; n];
                    wide.as_mut_slice()
                };
                for (slot, &c) in text.iter_mut().zip(&self.text_cols) {
                    let Ok(value) = node.text_at(i, c) else {
                        declined = true;
                        return Ok(false);
                    };
                    *slot = value;
                }
                let Ok((reached, skip)) = self.project(Source::Leaf(node, i), text, &mut pending)
                else {
                    declined = true;
                    return Ok(false);
                };
                meter.charge(pending);
                // Publish only after every reached expression accepted this position.
                *scan_cost += COSTS.storage_row_read;
                *producer_cost += COSTS.storage_row_read;
                for (i, stage) in self.stages.iter().take(reached + 1).enumerate() {
                    let project = if i < reached { stage.projected } else { 0 };
                    let kept = usize::from(i < reached || skip);
                    if let Some(s) = stages.get_mut(i) {
                        s.scanned += 1;
                        s.kept += kept;
                        s.emitted += usize::from(i < reached);
                    } else {
                        *consumer_kept += kept;
                    }
                    if i == 0 {
                        *filter_cost += stage.filtered;
                        *producer_cost += stage.filtered + project;
                    } else if let Some(s) = stages.get_mut(i) {
                        s.filter_cost += stage.filtered;
                        s.cost += project;
                    } else {
                        *consumer_filter += stage.filtered;
                    }
                }
                for stage in &mut self.stages[..reached] {
                    stage.left -= 1;
                    self.done |= stage.left == 0;
                }
                if skip {
                    self.stages[reached].skip -= 1;
                }
                if reached == self.stages.len() {
                    meter.guard()?;
                    output = Some(self.output(text));
                }
                Ok(true)
            })?;
            if declined {
                return Ok(Pull::Retry);
            }
            if !taken {
                self.done = true;
            }
            if let Some(row) = output {
                return Ok(Pull::Emit(row));
            }
        }
        Ok(Pull::End)
    }

    pub(super) fn resume(&self, stages: &mut [Stage], skip: &mut i64, left: &mut i64) {
        for (stage, committed) in stages.iter_mut().zip(&self.stages) {
            stage.skip = committed.skip;
            if stage.left.is_some() {
                stage.left = Some(committed.left);
            }
        }
        let last = self.stages.last().unwrap();
        *skip = last.skip;
        *left = last.left;
    }
}

enum IntegerFold {
    Star,
    Count(usize),
    Sum(usize),
    Min(usize),
    Max(usize),
    CountText(usize),
    CountBytes(usize),
    CountDecimal(usize),
    Word(usize, Word, bool),
}

// An alias keeps its integer column even when SUM or AVG needs an exact
// coefficient. A decimal expression slot and an integer column with the
// same ordinal belong to different inputs, and cannot share a total.
#[derive(Clone, Copy, PartialEq, Eq)]
enum ExactInput {
    Integer(usize),
    Decimal(fixed::Slot),
}

impl ExactInput {
    fn scale(self) -> u32 {
        match self {
            Self::Integer(_) => 0,
            Self::Decimal(slot) => slot.scale,
        }
    }
}

// Each result has one column indexed by group creation order. SUM
// and AVG reference a shared total column by index.
enum Fold {
    Integer(IntegerFold, Vec<Option<i64>>),
    Float {
        index: usize,
        output: floats::Output,
    },
    Text(usize, bool, Vec<Option<Winner>>),
    Extremum {
        slot: fixed::Slot,
        min: bool,
        values: Vec<Option<i128>>,
    },
    Decimal {
        input: ExactInput,
        index: usize,
        first: bool,
        avg: bool,
    },
}
impl Fold {
    fn bind(
        spec: &AggSpec,
        operand: Option<usize>,
        text: &[Option<usize>],
        fixed: &fixed::Program,
        totals: &mut Vec<ExactInput>,
        floats: &mut Vec<floats::Input>,
        word: Option<Word>,
    ) -> Option<Self> {
        let integer = |op| Some(Self::Integer(op, Vec::new()));
        if !vectorized_spec_eligible(spec) {
            return None;
        }
        if let Some(c) = operand
            && let Some(ty) = word
        {
            if ty != Word::Boolean {
                let index = floats
                    .iter()
                    .position(|f| f.column == c)
                    .unwrap_or_else(|| {
                        floats.push(floats::Input::new(c, ty));
                        floats.len() - 1
                    });
                return Some(Self::Float {
                    index,
                    output: floats[index].output(&spec.plan)?,
                });
            }
            if matches!(spec.plan, AggPlan::Min | AggPlan::Max) {
                return integer(IntegerFold::Word(c, ty, matches!(spec.plan, AggPlan::Min)));
            }
        }
        if let Some(c) = operand
            && let Some(slot) = text[c]
        {
            return match spec.plan {
                AggPlan::Count => integer(IntegerFold::CountText(slot)),
                AggPlan::Min | AggPlan::Max if spec.collation.is_none() => Some(Self::Text(
                    slot,
                    matches!(spec.plan, AggPlan::Min),
                    Vec::new(),
                )),
                _ => None,
            };
        }
        let slot = operand.and_then(|c| fixed.columns.get(c).copied().flatten());
        if let Some(c) = operand
            && matches!(spec.plan, AggPlan::SumDecimal | AggPlan::Avg)
        {
            let input = slot.map_or(ExactInput::Integer(c), ExactInput::Decimal);
            let prev = totals.iter().position(|&other| other == input);
            let index = prev.unwrap_or_else(|| {
                totals.push(input);
                totals.len() - 1
            });
            return Some(Self::Decimal {
                input,
                index,
                first: prev.is_none(),
                avg: matches!(spec.plan, AggPlan::Avg),
            });
        }
        if let Some(slot) = slot {
            if matches!(spec.plan, AggPlan::Count) {
                return integer(IntegerFold::CountDecimal(slot.index));
            }
            if matches!(spec.plan, AggPlan::Min | AggPlan::Max) && spec.collation.is_none() {
                return Some(Self::Extremum {
                    slot,
                    min: matches!(spec.plan, AggPlan::Min),
                    values: Vec::new(),
                });
            }
            return None;
        }
        match (&spec.plan, operand) {
            (AggPlan::CountStar, None) => integer(IntegerFold::Star),
            (AggPlan::Count, Some(c)) => integer(IntegerFold::Count(c)),
            (AggPlan::SumInt, Some(c)) => integer(IntegerFold::Sum(c)),
            (AggPlan::Min, Some(c)) => integer(IntegerFold::Min(c)),
            (AggPlan::Max, Some(c)) => integer(IntegerFold::Max(c)),
            _ => None,
        }
    }
}

struct Winner {
    value: String,
    chars: usize,
}

fn update_winner(
    winner: &mut Option<Winner>,
    v: &str,
    min: bool,
    pending: &mut i64,
    budget: &mut Budget,
    meter: &Meter,
) -> std::result::Result<(), ()> {
    let chars = v.chars().count();
    if let Some(w) = winner {
        *pending += compare_charge(chars, w.chars);
        let order = v.cmp(w.value.as_str());
        if !(min && order.is_lt() || !min && order.is_gt()) {
            return Ok(());
        }
    }
    if !budget.replace(meter, winner.as_ref().map_or(0, |w| w.value.len()), v.len()) {
        return Err(());
    }
    *winner = Some(Winner {
        value: v.to_owned(),
        chars,
    });
    Ok(())
}

// Logical resident phases. An owned reader has an eager input and, when
// bounded, separate filtered, creation-order and output spools (memory.md §6).
struct Budget {
    work: Option<i64>,
    payload: Option<Box<mixed::ReaderPayload>>,
    reference: i64,
    eager: bool,
    original: i64,
    input_width: i64,
    decoration_width: i64,
    decoration_payload: i64,
    state: i64,
    variable: i64,
    key_payload: i64,
    key_row: i64,
    peak_state: i64,
    peak_map_and_keys: i64,
    membership: i64,
    held: i64,
}
impl Budget {
    fn new(
        plan: &SelectPlan,
        db: &Engine,
        columns: usize,
        row: i64,
        n: usize,
        payload: Option<Box<mixed::ReaderPayload>>,
    ) -> Self {
        let width = plan.group_keys.len();
        let work = ((width != 0 || row != 0) && db.blocking_spill_eligible(plan))
            .then_some(db.session.work_mem as i64);
        let state = if work.is_some() {
            blocking_spill::lane_group_base_bytes(&plan.agg_specs, &db.session.time_zone, width)
        } else {
            MEMORY_ENTRY + width as i64 * MEMORY_VALUE
        };
        Self {
            work,
            state,
            variable: 0,
            key_payload: 0,
            key_row: MEMORY_ROW + width as i64 * MEMORY_VALUE,
            held: 0,
            eager: false,
            reference: row,
            original: row * n as i64 + payload.as_ref().map_or(0, |p| p.original),
            payload,
            input_width: MEMORY_ROW + columns as i64 * MEMORY_VALUE,
            decoration_width: plan.group_exprs.len() as i64 * MEMORY_VALUE,
            decoration_payload: 0,
            peak_state: 0,
            peak_map_and_keys: 0,
            membership: 0,
        }
    }

    fn admit(&mut self, meter: &Meter, bytes: i64) -> bool {
        if bytes <= self.held {
            return true;
        }
        if !meter.query.try_reserve(bytes - self.held) {
            return false;
        }
        self.held = bytes;
        true
    }
    fn groups(&mut self, meter: &Meter, n: i64, payload: i64) -> bool {
        self.key_payload += payload;
        let state = if self.reference == 0 && !self.eager {
            self.held + self.state + payload
        } else {
            n * self.state + self.key_payload + self.variable
        };
        if self.work.is_some_and(|w| state > w) {
            return false;
        }
        self.admit(meter, state)
    }
    // A bounded inline map owns the current payload of each winner. A
    // shorter replacement gives back its bytes before the next aggregate.
    fn replace(&mut self, meter: &Meter, old: usize, new: usize) -> bool {
        if self.work.is_none() {
            return true;
        }
        if self.reference != 0 {
            self.variable += new as i64 - old as i64;
            return true;
        }
        if new >= old {
            return self.admit(meter, self.held + (new - old) as i64);
        }
        let released = (old - new) as i64;
        meter.query.release(released);
        self.held -= released;
        true
    }
    fn membership_width(&self) -> i64 {
        MEMORY_ENTRY + if self.work.is_some() { 3 } else { 1 } * MEMORY_VALUE
    }

    // A sealed reader's map commits one packed replacement per row.
    // A later cancellation in SUM may shrink it before the block ends.
    fn reader_state(&mut self, n: i64) {
        let state = n * self.state + self.key_payload + self.variable;
        self.peak_state = self.peak_state.max(state);
        let keys = n * self.key_row + self.key_payload;
        self.peak_map_and_keys = self.peak_map_and_keys.max(state + keys + self.membership);
    }
    fn reader(
        &mut self,
        meter: &Meter,
        stage: Option<&Project>,
        kept: i64,
        n: i64,
        output: i64,
    ) -> bool {
        let input = match stage {
            Some(s) => {
                let size = s.count * self.input_width;
                let transient = self.payload.as_ref().map_or(0, |p| p.matched + p.emitted);
                if !self.admit(meter, s.matches * self.reference + size + transient) {
                    return false;
                }
                size + self.payload.as_ref().map_or(0, |p| p.admitted)
            }
            None => self.original,
        };
        let filtered = kept * self.input_width + self.payload.as_ref().map_or(0, |p| p.filtered);
        let decorated = filtered + kept * self.decoration_width + self.decoration_payload;
        let state = n * self.state + self.key_payload + self.variable;
        if let Some(w) = self.work {
            // The ordinary key pass keeps the filtered spool until
            // the last decorated row is admitted. Only the decorated
            // input remains while the map and output are built. DISTINCT
            // membership overlaps the map and its output only, never the
            // earlier reference and filter spools.
            let keys = n * self.key_row + self.key_payload;
            input <= w
                && decorated <= w
                && output <= w
                && state.max(self.peak_state) <= w
                && keys <= w
                && self.membership <= w
                && self.admit(meter, input + filtered)
                && (self.decoration_width == 0 || self.admit(meter, filtered + decorated))
                && self.admit(
                    meter,
                    decorated
                        + self
                            .peak_map_and_keys
                            .max(state + keys + output + self.membership),
                )
        } else {
            // The eager fold replaces one fixed-size entry at a time.
            self.admit(meter, decorated + (state + self.membership).max(output))
        }
    }
}

// The map contains only ordinals. Transfer the keys to group output in
// first-appearance order without converting them back to SQL values.
#[derive(Default)]
struct GroupIndex<K> {
    positions: HashMap<Option<K>, usize>,
    keys: Vec<Option<K>>,
}

impl GroupIndex<i64> {
    // A consecutive run in creation order already indexes itself. The
    // exact check keeps the prefix usable even after a gap, NULL or
    // arbitrary later keys have started the ordinary map.
    #[inline]
    fn integer(
        &mut self,
        key: Option<i64>,
        budget: &mut Budget,
        meter: &Meter,
    ) -> std::result::Result<usize, ()> {
        if let Some(x) = key {
            let base = self.keys.first().copied().flatten().unwrap_or(x);
            let i = x.wrapping_sub(base) as u64;
            if i < self.keys.len() as u64 && self.keys[i as usize] == key {
                return Ok(i as usize);
            }
            if i == self.keys.len() as u64 && self.positions.is_empty() {
                if !budget.groups(meter, i as i64 + 1, 0) {
                    return Err(());
                }
                self.keys.push(key);
                return Ok(i as usize);
            }
        }
        self.probe(key, 0, budget, meter)
    }
}

impl<K: Copy + Eq + std::hash::Hash> GroupIndex<K> {
    fn probe(
        &mut self,
        key: Option<K>,
        payload: i64,
        budget: &mut Budget,
        meter: &Meter,
    ) -> std::result::Result<usize, ()> {
        match self.positions.entry(key) {
            Entry::Occupied(e) => Ok(*e.get()),
            Entry::Vacant(e) => {
                let at = self.keys.len();
                if !budget.groups(meter, at as i64 + 1, payload) {
                    return Err(());
                }
                self.keys.push(key);
                e.insert(at);
                Ok(at)
            }
        }
    }
}

enum Groups {
    Whole,
    Integer(usize, GroupIndex<i64>),
    Decimal(fixed::Slot, GroupIndex<i128>),
    Tuple(TupleIndex),
}
impl Groups {
    fn len(&self) -> usize {
        match self {
            Self::Whole => 1,
            Self::Integer(_, index) => index.keys.len(),
            Self::Decimal(_, index) => index.keys.len(),
            Self::Tuple(index) => index.len,
        }
    }
}

struct Chain {
    scanned: usize,
    scan_cost: i64,
    filter_cost: i64,
    fixed: fixed::Program,
    text_cols: Vec<usize>,
    substrings: Vec<SubstringKey>,
    stages: Vec<Project>,
    test: Option<Test>,
    groups: Groups,
    integer_tags: Vec<(usize, HostEntry)>,
    recent: Option<Box<integer_groups::Recent>>,
    folds: Vec<Fold>,
    totals: Vec<Vec<fixed::Total>>,
    floats: Vec<floats::Input>,
    budget: Budget,
    kept: i64,
    done: bool,
}

impl Chain {
    fn record(&self, env: &EvalEnv, plan: &SelectPlan, stages: &[&SelectPlan], initial: i64) {
        if let Some(p) = env.exec.explain_actual.borrow_mut().as_mut() {
            let mut total = initial + self.scan_cost;
            let mut scanned = self.scanned;
            for _ in stages {
                p.begin_frame();
            }
            for (stage, body) in self.stages.iter().zip(stages) {
                let input = total;
                total += stage.filtered + stage.projected;
                p.block(
                    body,
                    input,
                    stage.filtered,
                    total,
                    (scanned, stage.matches as usize, stage.count as usize),
                );
                scanned = stage.count as usize;
                p.end_frame();
            }
            p.record(select_actual_rel_node(&plan.rels[0]), total)
                .scan(scanned);
            if plan.has_post_join_filter() {
                p.record_parent(
                    "Filter".into(),
                    total
                        + self.filter_cost
                        + self.stages.get(stages.len()).map_or(0, |s| s.filtered),
                )
                .rows(scanned, self.kept as usize);
            }
        }
    }

    fn bind(
        plan: &SelectPlan,
        producers: &[&SelectPlan],
        types: &[ColType],
        db: &Engine,
        data: Option<&owned::IntegerBlocks>,
        shared: bool,
    ) -> Option<Self> {
        let direct = producers.is_empty() && data.is_none();
        if plan.agg_specs.is_empty() {
            return None;
        }
        let demand = column_demands(producers, plan);
        let inputs = demand.first().unwrap_or(&plan.rel_masks[0]);
        let (text_cols, mut text) = text_inputs(types, inputs);
        // A forwarded alias may be charged as a touched column without
        // ever entering the pipeline. Only a consumed payload requires
        // the mixed reader in an otherwise narrow inline reduction.
        let shared = shared
            || (!direct
                && data.is_none()
                && types
                    .iter()
                    .zip(inputs)
                    .any(|(ty, &used)| used && word_carrier(ty).is_none())
                && plan.agg_specs.iter().any(|s| {
                    s.filter.is_some()
                        || s.operand
                            .as_ref()
                            .is_some_and(|e| !matches!(e, RExpr::Column(_)))
                }));
        let mut fixed = data
            .and_then(|d| d.mixed.as_ref())
            .map(|m| fixed::Program::from_inputs(&m.slots, m.width))
            .unwrap_or_default();
        let mut stages = Vec::new();
        let mut projected = None;
        for (i, p) in producers.iter().enumerate() {
            stages.push(Project::bind(
                p,
                projected.as_deref().unwrap_or(types),
                &mut text,
                &mut fixed,
                data.is_none() && projected.is_none(),
                None,
                Some(&demand[i + 1]),
                data.is_some() || shared,
            )?);
            projected = Some(projected_types(p)?);
        }
        let schema = projected.as_deref().unwrap_or(types);
        // Bare inline operands already have slots. An expression needs
        // one final projection after the consumer's residual WHERE.
        // A FILTER or callback binds against the final producer, never
        // an eager terminal projection of every aggregate argument.
        let payload = data.and_then(|d| {
            let m = d.mixed.as_ref()?;
            let stage = producers.first().copied();
            (m.variable() && !m.plain_reduction(stage, plan, d.len))
                .then(|| Box::new(mixed::ReaderPayload::bind(m, stage, plan)))
        });
        let mixed = shared
            || payload.is_some()
            || !direct
                && plan.agg_specs.iter().any(|s| {
                    !vectorized_spec_eligible(s)
                        || matches!(s.operand, Some(RExpr::Neg { .. } | RExpr::Cast { .. }))
                });
        if mixed {
            for stage in &mut stages {
                for (_, branch) in &stage.branches {
                    if let Branch::Arithmetic(_, unit) = branch {
                        stage.unit += unit;
                    }
                }
            }
        }
        let computed = !direct
            && !mixed
            && (!plan.group_exprs.is_empty()
                || plan.agg_specs.iter().any(|s| {
                    matches!(
                        s.operand,
                        Some(RExpr::Arith { .. } | RExpr::ConstDecimal(_))
                    )
                }));
        // A fixed-width reader separately measures payload added by
        // computed text keys. Variable source columns need the general
        // decoration and spool measurements.
        if computed
            && let Some(d) = data
            && (d.mixed.as_ref().is_some_and(Mixed::variable)
                || !plan.group_exprs.iter().all(discard_safe)
                || !plan
                    .group_expr_types
                    .iter()
                    .all(|t| matches!(t, ResolvedType::Int(_) | ResolvedType::Text)))
        {
            return None;
        }
        let mut text_keys = TextKeys::default();
        let (test, operands) = if mixed {
            (
                Test::bind(plan, schema, &text, direct, &mut fixed)?,
                Vec::new(),
            )
        } else if direct || computed {
            let (stage, operands) = Project::aggregate(
                plan,
                schema,
                &mut text,
                &mut fixed,
                direct,
                text_cols.len(),
                &mut text_keys,
                db,
            )?;
            stages.push(stage);
            (None, operands)
        } else {
            let mut operands = Vec::with_capacity(plan.agg_specs.len());
            for spec in &plan.agg_specs {
                operands.push(match spec.operand {
                    Some(RExpr::Column(c)) => Some(c),
                    None => None,
                    _ => return None,
                });
            }
            (
                Test::bind(plan, schema, &text, false, &mut fixed)?,
                operands,
            )
        };
        let word = |i: usize| match stages.last() {
            Some(s) => s.word(i),
            None => Word::bind(&types[i]),
        };
        let mut totals = Vec::new();
        let mut floats = Vec::new();
        let bytes = stages
            .last()
            .map_or(&[][..], |stage| stage.bytes.as_slice());
        let folds = plan
            .agg_specs
            .iter()
            .zip(operands)
            .map(|(spec, operand)| {
                if let Some(c) = operand
                    && let Some(slot) = bytes.iter().position(|input| input.slot == c)
                {
                    return matches!(spec.plan, AggPlan::Count)
                        .then(|| Fold::Integer(IntegerFold::CountBytes(slot), Vec::new()));
                }
                Fold::bind(
                    spec,
                    operand,
                    &text,
                    &fixed,
                    &mut totals,
                    &mut floats,
                    operand.and_then(word),
                )
            })
            .collect::<Option<Vec<_>>>()?;
        if computed
            && data.is_some()
            && !folds.iter().all(|f| {
                matches!(
                    f,
                    Fold::Integer(..) | Fold::Float { .. } | Fold::Decimal { .. }
                )
            })
        {
            return None;
        }
        let width = plan.group_keys.len();
        let mut integer_tags = Vec::new();
        for (i, &c) in plan.group_keys.iter().enumerate() {
            let tag = match schema.get(c) {
                Some(ColType::Host(h)) if h.is_int() => &h.entry,
                None if let ResolvedType::Host(h) = &plan.group_expr_types[c - schema.len()]
                    && h.is_int() =>
                {
                    h
                }
                _ => continue,
            };
            integer_tags.push((i, tag.clone()));
        }
        for (i, spec) in plan.agg_specs.iter().enumerate() {
            if matches!(spec.plan, AggPlan::Min | AggPlan::Max)
                && let Some(tag) = integer_tag(spec.operand.as_ref()?, schema)
            {
                integer_tags.push((width + i, tag.clone()));
            }
        }
        let key = |i: usize| {
            if direct || computed {
                i
            } else {
                plan.group_keys[i]
            }
        };
        let groups = match width {
            _ if mixed => Groups::Whole,
            0 => Groups::Whole,
            1 if bytes.is_empty()
                && text_keys.rendered.is_empty()
                && word(key(0)).is_none()
                && text[key(0)].is_none() =>
            {
                match fixed.columns.get(key(0)).copied().flatten() {
                    Some(slot) => Groups::Decimal(slot, GroupIndex::default()),
                    None => Groups::Integer(key(0), GroupIndex::default()),
                }
            }
            _ => Groups::Tuple(TupleIndex::bind(
                (0..width).map(key),
                &text,
                bytes,
                &fixed,
                word,
                text_keys.rendered,
            )),
        };
        let row = data.map_or(0, |d| d.row_bytes);
        let budget = Budget::new(
            plan,
            db,
            schema.len(),
            row,
            data.map_or(0, |d| d.len),
            payload,
        );
        Some(Self {
            scanned: 0,
            scan_cost: 0,
            filter_cost: 0,
            fixed,
            text_cols,
            substrings: text_keys.substrings,
            stages,
            test,
            groups,
            integer_tags,
            recent: None,
            folds,
            totals: totals.into_iter().map(|_| Vec::new()).collect(),
            floats,
            budget,
            kept: 0,
            done: false,
        })
    }

    // A whole-table fold owns one group even if WHERE rejects every row.
    fn start(&mut self, meter: &Meter) -> bool {
        if matches!(self.groups, Groups::Whole) {
            if !self.budget.groups(meter, 1, 0) {
                return false;
            }
            Self::create(&mut self.folds, &mut self.totals, &mut self.floats);
        }
        true
    }

    fn create(folds: &mut [Fold], totals: &mut [Vec<fixed::Total>], floats: &mut [floats::Input]) {
        for input in floats {
            input.resize(input.totals.len() + 1);
        }
        for column in totals {
            column.push(fixed::Total::default());
        }
        for op in folds {
            match op {
                Fold::Integer(op, values) => values.push(match op {
                    IntegerFold::Star
                    | IntegerFold::Count(_)
                    | IntegerFold::CountText(_)
                    | IntegerFold::CountBytes(_)
                    | IntegerFold::CountDecimal(_) => Some(0),
                    _ => None,
                }),
                Fold::Extremum { values, .. } => values.push(None),
                Fold::Text(_, _, winners) => winners.push(None),
                Fold::Decimal { .. } | Fold::Float { .. } => {}
            }
        }
    }

    #[inline]
    fn push<'a>(
        &'a mut self,
        mut row: Source<'a>,
        text: &mut [Option<&str>],
        bytes: &[Option<&[u8]>],
        pending: &mut i64,
        meter: &Meter,
    ) -> std::result::Result<(), ()> {
        // A materialized reader must still filter after its LIMIT is filled.
        for stage in &mut self.stages {
            if let Some(f) = &stage.test {
                let start = *pending;
                let pass = f.passes(row, text, pending, &mut self.fixed)?;
                stage.filtered += *pending - start;
                if !pass {
                    return Ok(());
                }
            }
            stage.matches += 1;
            if stage.skip > 0 {
                stage.skip -= 1;
                return Ok(());
            }
            if stage.left == 0 {
                return Ok(());
            }
            stage.left -= 1;
            self.done |= stage.left == 0;
            stage.count += 1;
            let start = *pending;
            stage.project_slots(row, &mut self.fixed, pending)?;
            stage.projected += *pending - start;
            row = Source::Slots(&stage.slots);
        }
        if let Some(test) = &self.test {
            let start = *pending;
            let pass = test.passes(row, text, pending, &mut self.fixed)?;
            self.filter_cost += *pending - start;
            if !pass {
                return Ok(());
            }
        }
        self.kept += 1;
        let get = |c: usize| match row {
            Source::Slots(cols) => cols[c],
            Source::Block(cols, i) => cols[c][i],
            Source::Leaf(..) => unreachable!(),
        };
        let n = self.groups.len();
        for (i, slice) in self.substrings.iter().enumerate() {
            text[self.text_cols.len() + i] = text[slice.source].map(|s| slice.window.select(s));
        }
        let at = match &mut self.groups {
            Groups::Whole => 0,
            Groups::Tuple(index) => index.probe(
                get,
                text,
                bytes,
                &self.fixed,
                pending,
                &mut self.budget,
                meter,
            )?,
            Groups::Integer(c, index) => {
                let key = get(*c);
                // Short readers and consecutive keys need no lookup table.
                if self.kept <= INTEGER_BATCH as i64 || index.positions.is_empty() {
                    index.integer(key, &mut self.budget, meter)?
                } else {
                    let recent = self.recent.get_or_insert_with(integer_groups::recent);
                    integer_groups::ordinal(key, recent, index, &mut self.budget, meter)?
                }
            }
            Groups::Decimal(slot, index) => {
                let key = self.fixed.values[slot.index];
                let payload = key.map_or(0, fixed::payload) as i64;
                *pending += crate::executor::key_meter::hash_work(payload) * COSTS.hash_key;
                index.probe(key, payload, &mut self.budget, meter)?
            }
        };
        if at == n {
            Self::create(&mut self.folds, &mut self.totals, &mut self.floats);
        }
        *pending += self.folds.len() as i64 * COSTS.aggregate_accumulate;
        for input in &mut self.floats {
            if let Some(bits) = get(input.column) {
                input.add(at, bits);
            }
        }
        for op in &mut self.folds {
            match *op {
                Fold::Float { .. } => {}
                Fold::Text(c, min, ref mut winners) => {
                    let winner = &mut winners[at];
                    if let Some(v) = text[c] {
                        update_winner(winner, v, min, pending, &mut self.budget, meter)?;
                    }
                }
                Fold::Extremum {
                    slot,
                    min,
                    ref mut values,
                } => {
                    let Some(x) = self.fixed.values[slot.index] else {
                        continue;
                    };
                    let winner = &mut values[at];
                    if winner.is_some_and(|old| if min { x >= old } else { x <= old }) {
                        continue;
                    }
                    if self.budget.work.is_some()
                        && !self.budget.replace(
                            meter,
                            winner.map_or(0, fixed::payload),
                            fixed::payload(x),
                        )
                    {
                        return Err(());
                    }
                    *winner = Some(x);
                }
                Fold::Decimal {
                    input,
                    index,
                    first,
                    ..
                } => {
                    let coefficient = match input {
                        ExactInput::Integer(c) => get(c).map(i128::from),
                        ExactInput::Decimal(slot) => self.fixed.values[slot.index],
                    };
                    if let Some(x) = coefficient {
                        let t = &mut self.totals[index][at];
                        if first {
                            t.add(x, input.scale())?;
                        }
                        *pending += t.charge;
                        let (old, new) = t.payload();
                        if old != new && !self.budget.replace(meter, old, new) {
                            return Err(());
                        }
                    }
                }
                Fold::Integer(ref op, ref mut values) => {
                    let state = &mut values[at];
                    match *op {
                        IntegerFold::CountDecimal(i) => {
                            *state =
                                Some(state.unwrap() + i64::from(self.fixed.values[i].is_some()))
                        }
                        IntegerFold::CountText(c) => {
                            *state = Some(state.unwrap() + i64::from(text[c].is_some()))
                        }
                        IntegerFold::CountBytes(c) => {
                            *state = Some(state.unwrap() + i64::from(bytes[c].is_some()))
                        }
                        IntegerFold::Star => *state = Some(state.unwrap() + 1),
                        IntegerFold::Count(c) => {
                            *state = Some(state.unwrap() + i64::from(get(c).is_some()))
                        }
                        IntegerFold::Sum(c) => {
                            if let Some(v) = get(c) {
                                *state = Some(state.unwrap_or(0).checked_add(v).ok_or(())?)
                            }
                        }
                        IntegerFold::Word(c, ty, min) => {
                            if let Some(x) = get(c)
                                && state.is_none_or(|old| {
                                    if min {
                                        ty.compare(x, old).is_lt()
                                    } else {
                                        ty.compare(x, old).is_gt()
                                    }
                                })
                            {
                                *state = Some(x)
                            }
                        }
                        IntegerFold::Min(c) => {
                            if let Some(v) = get(c) {
                                *state = Some(state.unwrap_or(v).min(v))
                            }
                        }
                        IntegerFold::Max(c) => {
                            if let Some(v) = get(c) {
                                *state = Some(state.unwrap_or(v).max(v))
                            }
                        }
                    }
                }
            }
        }
        if self
            .budget
            .work
            .is_some_and(|w| self.budget.reference == 0 && self.budget.held > w)
        {
            return Err(());
        }
        Ok(())
    }

    fn finalize(&mut self, plan: &SelectPlan, meter: &mut Meter) -> Result<Option<GroupOutput>> {
        output::finalize(
            std::mem::replace(&mut self.groups, Groups::Whole),
            std::mem::take(&mut self.folds),
            std::mem::take(&mut self.totals),
            std::mem::take(&mut self.floats),
            std::mem::take(&mut self.integer_tags),
            plan,
            meter,
        )
    }
}

// The original pull cursor is untouched until we know that the entire pure
// fold fits. A declined attempt resumes there, including the ordinary handover.
pub(super) fn inline(
    plan: &SelectPlan,
    inputs: &[Producer],
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<Option<Emitter>> {
    let base = inputs[0].plan;
    if base.phys.rel_bounds[0].is_some() || inputs.iter().any(|p| p.plan.limit == Some(0)) {
        return Ok(None);
    }
    let rel = &base.rels[0];
    let store = env.exec.store_scoped(rel.db.as_deref(), &rel.table_name);
    // Leave the single integer producer to its dedicated SUM/COUNT fold.
    if inputs.len() == 1
        && plan.group_keys.is_empty()
        && plan.agg_specs.iter().all(vectorized_spec_eligible)
        && base.projections.len() == 1
        && base.limit.is_none()
        && base.offset.is_none()
        && !base.phys.pk_reverse
        && plan.agg_specs.iter().all(|s| {
            matches!(
                (&s.plan, &s.operand),
                (AggPlan::CountStar, None)
                    | (AggPlan::Count | AggPlan::SumInt, Some(RExpr::Column(0)))
            )
        })
        && !store
            .col_types()
            .iter()
            .zip(&base.rel_masks[0])
            .any(|(ty, &used)| {
                used && (matches!(ty,ColType::Scalar(t) if t.is_text() || t.is_float())
                    || matches!(ty, ColType::FixedDecimal { .. }))
            })
    {
        return Ok(None);
    }
    let plans: Vec<_> = inputs.iter().map(|p| p.plan).collect();
    let Some(mut fold) = Chain::bind(plan, &plans, store.col_types(), env.exec, None, false) else {
        return Ok(None);
    };
    if fold.folds.is_empty() {
        let Some(mut reader) =
            Projected::bind(&fold, plan, &plans, store.col_types(), true, env, meter)
        else {
            return Ok(None);
        };
        let initial = meter.accrued;
        reader.consumer.start(meter)?;
        scan_leaves(
            &mut fold,
            store,
            KeyBound::unbounded(),
            base.phys.pk_reverse,
            None,
            None,
            Some(Batch::Consumer(&mut reader, env)),
            meter,
        )?;
        fold.record(env, plan, &plans, initial);
        reader.observe(env, plan, fold.scanned);
        let groups = reader.consumer.finish(meter)?;
        return env
            .exec
            .emit_lane_groups(plan, groups, env, meter)
            .map(Some);
    }
    let batch = Reduction::bind(&fold, &plans, store.col_types(), true)
        .map(|r| Batch::Projected(r, env.exec.paths.as_deref()));
    let initial = meter.accrued;
    let mark = meter.mark();
    if scan_leaves(
        &mut fold,
        store,
        KeyBound::unbounded(),
        base.phys.pk_reverse,
        None,
        None,
        batch,
        meter,
    )?
    .is_none()
    {
        meter.rewind(mark);
        return Ok(None);
    }
    meter.release_query(fold.budget.held);
    let Some(output) = fold.finalize(plan, meter)? else {
        meter.rewind(mark);
        return Ok(None);
    };
    env.exec.observe_path(
        if plan.group_keys.is_empty() {
            "aggregate/typed"
        } else {
            "group/typed"
        },
        fold.scanned as i64,
        0,
        -1,
    );
    fold.record(env, plan, &plans, initial);
    output.emit(fold.budget.work, plan, env, meter).map(Some)
}

enum Batch<'a, 'p> {
    Consumer(&'a mut Projected<'p>, &'a EvalEnv<'a>),
    Group(integer_groups::IntegerGroups<'a>),
    Float(floats::Whole<'a>),
    Projected(Reduction, Option<&'a paths::PathLog>),
}

// Return the eager survivor reservation, or decline without committing
// any group. Inline scans have already charged their page block.
fn scan_leaves(
    fold: &mut Chain,
    store: &TableStore,
    bound: KeyBound,
    reverse: bool,
    variable: Option<&[bool]>,
    eager: Option<&[bool]>,
    mut batch: Option<Batch<'_, '_>>,
    meter: &mut Meter,
) -> Result<Option<i64>> {
    if !matches!(batch, Some(Batch::Consumer(..))) && !fold.start(meter) {
        return Ok(None);
    }
    // The leaf readers check every borrowed span, including filtered
    // rows. Plain packed spans cannot add chain or decompression units.
    let byte_inputs = fold
        .stages
        .first_mut()
        .map_or_else(Vec::new, |s| std::mem::take(&mut s.bytes));
    let check_units = variable.is_some_and(|mask| {
        store.col_types().iter().enumerate().any(|(c, ty)| {
            mask[c]
                && crate::format::is_spillable(ty)
                && !fold.text_cols.contains(&c)
                && !byte_inputs.iter().any(|input| input.column == c)
        })
    });
    let mut scan = store.store_scan(bound, reverse);
    let mut eager_input = 0;
    let mut survivors = 0;
    let mut declined = false;
    let mut visit = |node: &crate::pmap::Node, span: std::ops::Range<usize>| {
        meter.checkpoint()?;
        // A final, partially consumed span needs the exact stop position.
        // The scalar slot loop and a projected batch use the same state.
        if let Some(batch) = &mut batch
            && (!matches!(batch, Batch::Projected(..))
                || fold.stages.iter().all(|s| s.left >= span.len() as i64))
        {
            let n = span.len();
            let scan = COSTS.storage_row_read * n as i64;
            let result = match batch {
                Batch::Consumer(reader, env) => {
                    return reader.leaf(fold, node, span, reverse, env, meter);
                }
                Batch::Group(groups) => groups.batch(fold, node, span, meter),
                Batch::Float(whole) => whole.batch(fold, node, span),
                Batch::Projected(rows, log) => {
                    rows.batch(fold, SourceWindow::Leaf(node, span, reverse), meter, *log)
                }
            };
            let Ok(pending) = result else {
                declined = true;
                return Ok(false);
            };
            fold.scan_cost += scan;
            fold.scanned += n;
            meter.charge(pending + scan);
            return Ok(!fold.done);
        }
        let mut scanned = 0;
        let mut pending = 0;
        let mut units = crate::format::ScanUnits {
            pages: 0,
            decompress: 0,
        };
        let mut text = vec![None; fold.text_cols.len() + fold.substrings.len()];
        let mut bytes = vec![None; byte_inputs.len()];
        for j in 0..span.len() {
            let i = if reverse {
                span.end - 1 - j
            } else {
                span.start + j
            };
            scanned += 1;
            if let Some(mask) = variable
                && (check_units || node.packed.is_none())
            {
                let u = node.record_scan_units(i, store.shape(), store.cap(), mask);
                units.pages += u.pages;
                units.decompress += u.decompress;
            }
            let before = fold.kept;
            for (v, &c) in text.iter_mut().zip(&fold.text_cols) {
                let Ok(s) = node.text_at(i, c) else {
                    declined = true;
                    return Ok(false);
                };
                *v = s;
            }
            for (v, input) in bytes.iter_mut().zip(&byte_inputs) {
                let Ok(body) = node.bytes_at(i, input.column, input.ty.bytes_width().is_some())
                else {
                    declined = true;
                    return Ok(false);
                };
                *v = body;
            }
            if fold
                .push(
                    Source::Leaf(node, i),
                    &mut text,
                    &bytes,
                    &mut pending,
                    meter,
                )
                .is_err()
            {
                declined = true;
                return Ok(false);
            }
            if let Some(mask) = eager {
                let size = crate::memsize::row_bytes_masked(&node.vals[i], mask);
                eager_input += size;
                if fold.kept > before {
                    survivors += size;
                }
            }
            if fold.done {
                break;
            }
        }
        if eager.is_some()
            && !fold.budget.admit(
                meter,
                eager_input.max(
                    survivors
                        + fold.groups.len() as i64 * fold.budget.state
                        + fold.budget.key_payload,
                ),
            )
        {
            declined = true;
            return Ok(false);
        }
        let scan = COSTS.storage_row_read * scanned
            + COSTS.page_read * units.pages as i64
            + COSTS.value_decompress * units.decompress as i64;
        fold.scan_cost += scan;
        fold.scanned += scanned as usize;
        meter.charge(pending + scan);
        Ok(!fold.done)
    };
    // A partial leaf can straddle a global cost checkpoint. Split the
    // span before evaluating the first expression of the next batch.
    let mut prefix = 0;
    scan.fold_prefix(INTEGER_BATCH, &mut |node, span| {
        let room = INTEGER_BATCH - prefix;
        prefix = (prefix + span.len()) % INTEGER_BATCH;
        if span.len() <= room {
            return visit(node, span);
        }
        if reverse {
            let mid = span.end - room;
            Ok(visit(node, mid..span.end)? && visit(node, span.start..mid)?)
        } else {
            let mid = span.start + room;
            Ok(visit(node, span.start..mid)? && visit(node, mid..span.end)?)
        }
    })?;
    if !declined && let Some(Batch::Group(groups)) = batch {
        groups.finish(&mut fold.folds);
    }
    Ok((!declined).then_some(survivors))
}

// Bind a stored window to the same consumer as a projection.
pub(crate) fn common(
    plan: &SelectPlan,
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<Option<Emitter>> {
    let rel = &plan.rels[0];
    let store = env.exec.store_scoped(rel.db.as_deref(), &rel.table_name);
    if !store.is_file_backed() || plan.where_contradiction() {
        return Ok(None);
    }
    let types = store.col_types();
    let payload = types
        .iter()
        .zip(&plan.rel_masks[0])
        .any(|(t, &used)| used && word_carrier(t).is_none());
    let calls = plan
        .agg_specs
        .iter()
        .any(|s| s.operand.as_ref().is_some_and(rexpr_calls_host_callback));
    // Preserve the narrower leaf reductions when the scan requires
    // neither a computed input nor a mix of physical layout classes.
    if !(payload
        || calls
            && (plan
                .filter
                .get()
                .is_some_and(|e| matches!(e, RExpr::And(..)))
                || !plan.group_exprs.is_empty()
                || plan
                    .agg_specs
                    .iter()
                    .any(|s| s.operand.as_ref().is_some_and(computed_argument))))
    {
        return Ok(None);
    }
    let bound = match &plan.phys.rel_bounds[0] {
        None => KeyBound::unbounded(),
        Some(ScanBound::Pk(bp)) => {
            let Some(b) = build_key_bound(bp, env.params, env.outer, &[]) else {
                return Ok(None);
            };
            b
        }
        _ => return Ok(None),
    };
    let Some(mut fold) = Chain::bind(plan, &[], types, env.exec, None, true) else {
        return Ok(None);
    };
    let Some(mut reader) = Projected::bind(&fold, plan, &[], types, true, env, meter) else {
        return Ok(None);
    };
    let (pages, slabs) = store.overlap_scan_units(&bound, &plan.rel_masks[0])?;
    meter.charge_fetch_block(pages, slabs, store.point_fetches(&bound));
    let initial = meter.accrued;
    reader.consumer.start(meter)?;
    scan_leaves(
        &mut fold,
        store,
        bound,
        false,
        None,
        None,
        Some(Batch::Consumer(&mut reader, env)),
        meter,
    )?;
    fold.record(env, plan, &[], initial);
    env.exec
        .observe_path("scan/column", fold.scanned as i64, 0, -1);
    reader.observe(env, plan, fold.scanned);
    let groups = reader.consumer.finish(meter)?;
    env.exec
        .emit_lane_groups(plan, groups, env, meter)
        .map(Some)
}

fn computed_argument(e: &RExpr) -> bool {
    match e {
        RExpr::HostFunc { args, .. } => args.iter().any(|a| {
            matches!(
                a,
                RExpr::Arith { .. } | RExpr::Neg { .. } | RExpr::Cast { .. }
            )
        }),
        RExpr::Arith { lhs, rhs, .. } => computed_argument(lhs) || computed_argument(rhs),
        RExpr::Neg { operand, .. } | RExpr::Cast { inner: operand, .. } => {
            computed_argument(operand)
        }
        _ => false,
    }
}

pub(crate) fn direct(
    plan: &SelectPlan,
    store: &TableStore,
    bound: &KeyBound,
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<Option<exec_scan::LaneGroups>> {
    if plan
        .filter
        .get()
        .is_some_and(|e| rexpr_calls_host_callback(e) || rexpr_calls_host_def(e))
    {
        return Ok(None);
    }
    // Preserve the existing whole-table kernels for other operands.
    if plan.group_keys.is_empty() && !typed_whole(plan, store.col_types()) {
        return Ok(None);
    }
    let Some(mut fold) = Chain::bind(plan, &[], store.col_types(), env.exec, None, false) else {
        return Ok(None);
    };
    let mask = plan.rel_masks[0].as_slice();
    let eager = !store.is_file_backed() && meter.query_memory_active();
    fold.budget.eager = eager;
    let variable = crate::format::any_spillable_masked(store.col_types(), mask);
    let mark = meter.mark();
    meter.charge_fetch_block(
        store.overlap_node_count(bound),
        0,
        store.point_fetches(bound),
    );
    let initial = meter.accrued;
    let batch = if variable || eager {
        None
    } else if plan.group_keys.is_empty() {
        floats::Whole::bind(plan, store.col_types(), &fold, env.exec.paths.as_deref())
            .map(Batch::Float)
    } else {
        integer_groups::IntegerGroups::bind(
            plan,
            store.col_types(),
            &fold,
            env.exec.paths.as_deref(),
        )
        .map(Batch::Group)
    };
    let packed = batch.is_some();
    let Some(survivors) = scan_leaves(
        &mut fold,
        store,
        bound.clone(),
        false,
        variable.then_some(mask),
        eager.then_some(mask),
        batch,
        meter,
    )?
    else {
        meter.rewind(mark);
        return Ok(None);
    };
    let path = if plan.group_keys.is_empty() {
        "aggregate/typed"
    } else if packed {
        "group/packed"
    } else {
        "group/typed"
    };
    let scan = initial + fold.scan_cost;
    let Some(output) = fold.finalize(plan, meter)? else {
        meter.rewind(mark);
        return Ok(None);
    };
    meter.release_query(fold.budget.held);
    if eager && !output.try_overlap(survivors, meter) {
        meter.rewind(mark);
        return Ok(None);
    }
    env.exec.observe_path(path, fold.scanned as i64, 0, -1);
    if let Some(p) = env.exec.explain_actual.borrow_mut().as_mut() {
        p.record(select_actual_rel_node(&plan.rels[0]), scan)
            .scan(fold.scanned);
        if plan.has_post_join_filter() {
            p.record_parent(
                "Filter".into(),
                scan + fold.filter_cost + fold.stages.first().map_or(0, |s| s.filtered),
            )
            .rows(fold.scanned, fold.kept as usize);
        }
    }
    Ok(Some(exec_scan::LaneGroups::Columns(
        output,
        fold.budget.work,
    )))
}

pub(super) fn materialized(
    plan: &SelectPlan,
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<Option<Emitter>> {
    let rel = &plan.rels[0];
    if rel.cte.is_none() && rel.derived.is_none() {
        return Ok(None);
    }
    let stage = if rel.derived.is_some() {
        let Some(p) = pipeline_child(plan, env.ctes) else {
            return Ok(None);
        };
        if !p.order.is_empty() || p.pushed_filter(0).is_some() {
            return Ok(None);
        }
        Some(p)
    } else {
        None
    };
    let Some(ci) = stage.unwrap_or(plan).rels[0].cte else {
        return Ok(None);
    };
    let CteBuffer::Integers(data) = env.ctes.buffers[ci] else {
        return Ok(None);
    };
    if !simple(plan)
        || plan.pushed_filter(0).is_some()
        || plan.group_sets.len() != 1
        || plan.group_sets[0].key_cols != plan.group_keys
        || !plan.group_sets[0]
            .slot_src
            .iter()
            .copied()
            .eq((0..plan.group_keys.len()).map(Some))
        || !plan.grouping_specs.is_empty()
    {
        return Ok(None);
    }
    let Some(mut fold) = Chain::bind(
        plan,
        stage.as_slice(),
        &data.types,
        env.exec,
        Some(data),
        false,
    ) else {
        return Ok(None);
    };
    if fold.folds.is_empty() {
        let Some(reader) = Projected::bind(
            &fold,
            plan,
            stage.as_slice(),
            &data.types,
            false,
            env,
            meter,
        ) else {
            return Ok(None);
        };
        return reader.sealed(fold, plan, stage.as_slice(), data, None, env, meter);
    }
    let mark = meter.mark();
    let scan = COSTS.cte_scan_row * data.len as i64;
    fold.scanned = data.len;
    if !fold.budget.admit(meter, fold.budget.original) || !fold.start(meter) {
        meter.rewind(mark);
        return Ok(None);
    }
    meter.charge(scan);
    if let Some(m) = data.mixed.as_ref().filter(|m| m.variable()) {
        return mixed::consume(m, data, fold, plan, env, meter).map(|result| {
            if result.is_none() {
                meter.rewind(mark)
            }
            result
        });
    }
    let mut windows = Reduction::bind(&fold, stage.as_slice(), &data.types, false);
    for block in &data.blocks {
        meter.checkpoint()?;
        let mut pending = 0;
        if let Some(windows) = &mut windows {
            let Ok(cost) = windows.batch(&mut fold, SourceWindow::Block(block, None), meter, None)
            else {
                meter.rewind(mark);
                return Ok(None);
            };
            pending = cost;
        } else {
            for i in 0..block[0].len() {
                if fold
                    .push(Source::Block(block, i), &mut [], &[], &mut pending, meter)
                    .is_err()
                {
                    meter.rewind(mark);
                    return Ok(None);
                }
                if !fold.totals.is_empty() && fold.budget.work.is_some() {
                    fold.budget.reader_state(fold.groups.len() as i64);
                }
            }
        }
        if !fold.budget.reader(
            meter,
            // Only a derived relation emits an intermediate result.
            // The final computed-key projection is private scratch.
            stage.and_then(|_| fold.stages.first()),
            fold.kept,
            fold.groups.len() as i64,
            0,
        ) {
            meter.rewind(mark);
            return Ok(None);
        }
        meter.charge(pending);
    }
    let n = fold.groups.len() as i64;
    let Some(output) = fold.finalize(plan, meter)? else {
        meter.rewind(mark);
        return Ok(None);
    };
    // AVG can finish at a different scale than its running sum. Admit
    // the finalized sizes while the input, map and key spool still overlap.
    if !fold.budget.reader(
        meter,
        stage.and_then(|_| fold.stages.first()),
        fold.kept,
        n,
        output.row_bytes(),
    ) {
        meter.rewind(mark);
        return Ok(None);
    }
    meter.release_query(fold.budget.held);
    env.exec.observe_path(
        if plan.group_keys.is_empty() {
            "aggregate/typed"
        } else {
            "group/typed"
        },
        data.len as i64,
        0,
        -1,
    );
    fold.record(env, plan, stage.as_slice(), scan);
    output.emit(fold.budget.work, plan, env, meter).map(Some)
}
