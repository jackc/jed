//! Integer projection windows shared by inline folds, sealed readers and
//! materialization. Positions always refer to the input window. Forward
//! an alias by its slot, even through a permutation or duplicate output.
use super::*;
use crate::pmap::Node;
use std::ops::Range;

const MAX_SLOTS: usize = 64;

#[derive(Clone, Copy)]
enum ValueRef {
    Source(IntegerInput),
    Slot(usize),
}

struct Predicate {
    input: usize,
    test: IntegerPredicate,
    unit: i64,
}

enum Operation {
    Read(usize, ScalarType),
    Literal,
    Arithmetic(usize, ArithOp, usize, ScalarType),
}

enum Step {
    Column(Operation, Vec<Option<i64>>),
    Filter(Predicate, Option<usize>),
    Window(usize),
}

#[derive(Default)]
struct Program {
    selection: Option<selection::Selection>,
    steps: Vec<Step>,
}

// Bare inputs are loaded only when a predicate, expression or output
// needs them. Computations are scheduled in their original stage even
// when the following stage does not use their result.
struct Bind<'a> {
    types: &'a [ColType],
    aliases: Option<Vec<Option<ValueRef>>>,
    inputs: Vec<(usize, usize)>,
    slots: usize,
    program: Program,
}

impl<'a> Bind<'a> {
    fn new(types: &'a [ColType]) -> Self {
        Self {
            types,
            aliases: None,
            inputs: Vec::new(),
            slots: 0,
            program: Program::default(),
        }
    }

    fn resolve(&self, c: usize) -> Option<ValueRef> {
        match &self.aliases {
            Some(aliases) => *aliases.get(c)?,
            None => Some(ValueRef::Source(IntegerInput::Column(
                c,
                integer_slot(self.types.get(c)?)?,
            ))),
        }
    }

    fn input(&self, input: IntegerInput) -> Option<ValueRef> {
        match input {
            IntegerInput::Column(c, _) => self.resolve(c),
            IntegerInput::Literal(_) => Some(ValueRef::Source(input)),
        }
    }

    fn push(&mut self, op: Operation, fill: Option<i64>) -> Option<usize> {
        if self.slots == MAX_SLOTS {
            return None;
        }
        let slot = self.slots;
        self.slots += 1;
        self.program
            .steps
            .push(Step::Column(op, vec![fill; INTEGER_BATCH]));
        Some(slot)
    }

    fn slot(&mut self, value: ValueRef) -> Option<usize> {
        match value {
            ValueRef::Slot(i) => Some(i),
            ValueRef::Source(IntegerInput::Literal(n)) => self.push(Operation::Literal, Some(n)),
            ValueRef::Source(IntegerInput::Column(c, ty)) => {
                if let Some(&(_, slot)) = self.inputs.iter().find(|(column, _)| *column == c) {
                    return Some(slot);
                }
                let slot = self.push(Operation::Read(c, ty), None)?;
                self.inputs.push((c, slot));
                Some(slot)
            }
        }
    }

    fn column(&mut self, c: usize) -> Option<usize> {
        self.slot(self.resolve(c)?)
    }

    fn binary(
        &mut self,
        lhs: ValueRef,
        op: ArithOp,
        rhs: IntegerInput,
        ty: ScalarType,
    ) -> Option<ValueRef> {
        let a = self.slot(lhs)?;
        let b = self.slot(self.input(rhs)?)?;
        self.push(Operation::Arithmetic(a, op, b, ty), None)
            .map(ValueRef::Slot)
    }

    fn project(&mut self, expr: &IntegerProjection) -> Option<ValueRef> {
        let lhs = self.input(expr.left)?;
        match expr.arithmetic {
            None => Some(lhs),
            Some((op, rhs, ty)) => self.binary(lhs, op, rhs, ty),
        }
    }

    fn filter(&mut self, test: &Test, stage: Option<usize>) -> Option<()> {
        let Test::Integer(expr, test, unit) = test else {
            return None;
        };
        let value = self.project(expr)?;
        let input = self.slot(value)?;
        self.program.steps.push(Step::Filter(
            Predicate {
                input,
                test: *test,
                unit: *unit,
            },
            stage,
        ));
        Some(())
    }
}

pub(super) enum SourceWindow<'a> {
    Leaf(&'a Node, Range<usize>, bool),
    Block(&'a [Vec<Option<i64>>]),
}

struct Window<'a> {
    columns: [&'a [Option<i64>]; MAX_SLOTS],
    rows: [u8; INTEGER_BATCH],
    count: usize,
    pending: i64,
}

impl Program {
    fn run<'a>(
        &'a mut self,
        source: SourceWindow<'a>,
        stages: &mut [Project],
        residual: &mut i64,
        log: Option<&paths::PathLog>,
    ) -> std::result::Result<Window<'a>, ()> {
        let mut window = Window {
            columns: [&[]; MAX_SLOTS],
            rows: [0; INTEGER_BATCH],
            count: 0,
            pending: 0,
        };
        if let SourceWindow::Leaf(node, span, _) = &source
            && let Some(selection) = &mut self.selection
        {
            let (count, cost) = selection.evaluate(node, span.clone(), log).ok_or(())?;
            window.rows[..count].copy_from_slice(&selection.rows[..count]);
            window.count = count;
            window.pending = cost;
            if let Some(first) = stages.first_mut() {
                first.filtered += cost;
            }
        } else {
            window.count = match &source {
                SourceWindow::Leaf(_, span, _) => span.len(),
                SourceWindow::Block(cols) => cols[0].len(),
            };
            window.rows = std::array::from_fn(|i| i as u8);
        }
        if matches!(source, SourceWindow::Leaf(_, _, true)) {
            window.rows[..window.count].reverse();
        }
        let mut next = 0;
        let mut scratch = [0; INTEGER_BATCH];
        for step in &mut self.steps {
            if window.count == 0 {
                break;
            }
            match step {
                Step::Filter(predicate, stage) => {
                    let cost = window.count as i64 * predicate.unit;
                    if let Some(i) = stage {
                        stages[*i].filtered += cost;
                    } else {
                        *residual += cost;
                    }
                    window.pending += cost;
                    let values = window.columns[predicate.input];
                    let mut kept = 0;
                    for i in 0..window.count {
                        let j = window.rows[i];
                        if predicate.test.passes(values[j as usize]) {
                            window.rows[kept] = j;
                            kept += 1;
                        }
                    }
                    window.count = kept;
                }
                Step::Window(i) => {
                    let stage = &mut stages[*i];
                    stage.matches += window.count as i64;
                    let skip = stage.skip.min(window.count as i64) as usize;
                    stage.skip -= skip as i64;
                    window.count = ((window.count - skip) as i64).min(stage.left) as usize;
                    if skip > 0 {
                        window.rows.copy_within(skip..skip + window.count, 0);
                    }
                    stage.left -= window.count as i64;
                    stage.count += window.count as i64;
                    let cost = window.count as i64 * stage.unit;
                    stage.projected += cost;
                    window.pending += cost;
                }
                Step::Column(op, values) => {
                    let rows = &window.rows[..window.count];
                    window.columns[next] = match *op {
                        Operation::Read(c, ty) => match &source {
                            SourceWindow::Block(cols) => &cols[c],
                            SourceWindow::Leaf(node, span, _) => {
                                let decoded =
                                    self.selection.as_ref().and_then(|s| s.values(c)).or_else(
                                        || {
                                            selection::decode(
                                                node.packed.as_ref()?,
                                                c,
                                                span.clone(),
                                                &mut scratch[..span.len()],
                                                log,
                                            )
                                            .then_some(scratch.as_slice())
                                        },
                                    );
                                if let Some(xs) = decoded {
                                    let wide = ty.class_body_width() == 8;
                                    for &j in rows {
                                        let j = j as usize;
                                        values[j] = integer_groups::decoded(
                                            xs[j],
                                            node,
                                            span.start + j,
                                            c,
                                            wide,
                                        );
                                    }
                                } else {
                                    for &j in rows {
                                        let j = j as usize;
                                        values[j] = node.integer_at(span.start + j, c, ty);
                                    }
                                }
                                values
                            }
                        },
                        Operation::Literal => values,
                        Operation::Arithmetic(a, op, b, ty) => {
                            let (lhs, rhs) = (window.columns[a], window.columns[b]);
                            for &j in rows {
                                let j = j as usize;
                                values[j] = match (lhs[j], rhs[j]) {
                                    (Some(x), Some(y)) => {
                                        Some(fixed::checked_integer(op, ty, x, y)?)
                                    }
                                    _ => None,
                                };
                            }
                            values
                        }
                    };
                    next += 1;
                }
            }
        }
        Ok(window)
    }
}

// Exact transitions stay in aggregate order: two occurrences can share
// the arithmetic, but each one owns its own payload reservation.
struct Transition {
    input: usize,
    total: usize,
    first: bool,
}

pub(super) struct Reduction {
    program: Program,
    key: Option<usize>,
    exact: Vec<Transition>,
    integers: Vec<(usize, Option<usize>)>,
}

impl Reduction {
    pub(super) fn bind(
        fold: &Chain,
        plans: &[&SelectPlan],
        types: &[ColType],
        leaf: bool,
    ) -> Option<Self> {
        if !fold.text_cols.is_empty() || !fold.floats.is_empty() || fold.stages.len() > MAX_SLOTS {
            return None;
        }
        let mut bind = Bind::new(types);
        if leaf && let Some(filter) = plans[0].filter.get() {
            bind.program.selection = selection::Selection::bind(filter, types, &[]);
        }
        let mut exact_slots = vec![None; fold.totals.len()];
        for (i, stage) in fold.stages.iter().enumerate() {
            let terminal = i == plans.len();
            if !stage.words.is_empty()
                || !stage.branches.is_empty()
                || !stage.bytes.is_empty()
                || (!terminal && !stage.decimal_ops.is_empty())
                || stage.exprs.len() > MAX_SLOTS
            {
                return None;
            }
            if let Some(test) = &stage.test
                && (i > 0 || bind.program.selection.is_none())
            {
                bind.filter(test, Some(i))?;
            }
            bind.program.steps.push(Step::Window(i));
            let mut aliases = Vec::with_capacity(stage.exprs.len());
            for expr in &stage.exprs {
                aliases.push(match expr {
                    Some(p) => Some(bind.project(p)?),
                    None if terminal => None,
                    _ => return None,
                });
            }
            // A private terminal projection can bind a checked series over
            // the previous aliases. Complete it before replacing that map.
            if terminal {
                for op in &fold.folds {
                    if let Fold::Decimal {
                        input: ExactInput::Decimal(slot),
                        index,
                        first: true,
                        ..
                    } = op
                    {
                        let series = fold.fixed.series(*slot)?;
                        let mut x = bind.input(series.first)?;
                        for (op, rhs, ty) in series.steps {
                            x = bind.binary(x, op, rhs, ty)?;
                        }
                        exact_slots[*index] = Some(bind.slot(x)?);
                    }
                }
            }
            bind.aliases = Some(aliases);
        }
        if let Some(test) = &fold.test {
            bind.filter(test, None)?;
        }
        let key = match fold.groups {
            Groups::Whole => None,
            Groups::Integer(c, _) => Some(bind.column(c)?),
            _ => return None,
        };
        let mut exact = Vec::new();
        let mut integers = Vec::new();
        for (i, op) in fold.folds.iter().enumerate() {
            match op {
                Fold::Integer(kind, _) => {
                    let column = match *kind {
                        IntegerFold::Star => None,
                        IntegerFold::Count(c)
                        | IntegerFold::Sum(c)
                        | IntegerFold::Min(c)
                        | IntegerFold::Max(c) => Some(bind.column(c)?),
                        _ => return None,
                    };
                    integers.push((i, column));
                }
                Fold::Decimal {
                    input,
                    index,
                    first,
                    ..
                } => {
                    let input = match input {
                        ExactInput::Integer(c) => bind.column(*c)?,
                        ExactInput::Decimal(_) => exact_slots[*index]?,
                    };
                    exact.push(Transition {
                        input,
                        total: *index,
                        first: *first,
                    });
                }
                _ => return None,
            }
        }
        Some(Self {
            program: bind.program,
            key,
            exact,
            integers,
        })
    }

    pub(super) fn batch(
        &mut self,
        fold: &mut Chain,
        source: SourceWindow<'_>,
        meter: &Meter,
        log: Option<&paths::PathLog>,
    ) -> std::result::Result<i64, ()> {
        let window = self
            .program
            .run(source, &mut fold.stages, &mut fold.filter_cost, log)?;
        fold.done = fold.stages.iter().any(|s| s.left == 0);
        let n = window.count;
        if n == 0 {
            return Ok(window.pending);
        }
        fold.kept += n as i64;
        let rows = &window.rows[..n];
        let mut cost =
            window.pending + n as i64 * fold.folds.len() as i64 * COSTS.aggregate_accumulate;
        let mut ids = [0; INTEGER_BATCH];
        let keys = self.key.map(|c| window.columns[c]);
        let mut groups = fold.groups.len();
        for (i, &row) in rows.iter().enumerate() {
            let j = row as usize;
            let id = if let Some(values) = keys
                && let Groups::Integer(_, index) = &mut fold.groups
            {
                let recent = fold.recent.get_or_insert_with(integer_groups::recent);
                integer_groups::ordinal(values[j], recent, index, &mut fold.budget, meter)?
            } else {
                0
            };
            if id == groups {
                Chain::create(&mut fold.folds, &mut fold.totals, &mut fold.floats);
                groups += 1;
            }
            ids[i] = id;
            if !self.exact.is_empty() {
                for t in &self.exact {
                    if let Some(x) = window.columns[t.input][j] {
                        let total = &mut fold.totals[t.total][id];
                        if t.first {
                            total.add(i128::from(x), 0)?;
                        }
                        cost += total.charge;
                        let (old, new) = total.payload();
                        if old != new && !fold.budget.replace(meter, old, new) {
                            return Err(());
                        }
                    }
                }
                if let Some(work) = fold.budget.work {
                    if fold.budget.reference != 0 {
                        fold.budget.reader_state(groups as i64);
                    } else if fold.budget.held > work {
                        return Err(());
                    }
                }
            }
        }
        // Integer transitions have fixed state. Dispatch once per column
        // after assigning the group ordinals in scan order.
        for &(i, slot) in &self.integers {
            let Fold::Integer(kind, totals) = &mut fold.folds[i] else {
                unreachable!()
            };
            let Some(slot) = slot else {
                for &id in &ids[..n] {
                    totals[id] = Some(totals[id].unwrap() + 1);
                }
                continue;
            };
            let values = window.columns[slot];
            for (&row, &id) in rows.iter().zip(&ids) {
                let Some(x) = values[row as usize] else {
                    continue;
                };
                let v = &mut totals[id];
                *v = Some(match kind {
                    IntegerFold::Count(_) => v.unwrap() + 1,
                    IntegerFold::Sum(_) => v.unwrap_or(0).checked_add(x).ok_or(())?,
                    IntegerFold::Min(_) => v.unwrap_or(x).min(x),
                    IntegerFold::Max(_) => v.unwrap_or(x).max(x),
                    _ => unreachable!(),
                });
            }
        }
        Ok(cost)
    }
}

// Sealing an owned block uses the same decoder and checked operations.
// The caller admits the output before copying any retained column.
pub(in crate::executor::pipeline) struct Writer {
    program: Program,
    outputs: Vec<usize>,
}

pub(in crate::executor::pipeline) struct Output<'a> {
    window: Window<'a>,
    outputs: &'a [usize],
}

impl Writer {
    pub fn bind(plan: &SelectPlan, exprs: &[IntegerProjection], types: &[ColType]) -> Option<Self> {
        if exprs.len() > MAX_SLOTS {
            return None;
        }
        let mut bind = Bind::new(types);
        if let Some(filter) = plan.filter.get() {
            bind.program.selection = Some(selection::Selection::bind(filter, types, &[])?);
        }
        let mut outputs = Vec::with_capacity(exprs.len());
        for p in exprs {
            let x = bind.project(p)?;
            outputs.push(bind.slot(x)?);
        }
        Some(Self {
            program: bind.program,
            outputs,
        })
    }

    pub fn project<'a>(
        &'a mut self,
        node: &'a Node,
        span: Range<usize>,
        reverse: bool,
        log: Option<&paths::PathLog>,
    ) -> std::result::Result<Output<'a>, ()> {
        let window = self.program.run(
            SourceWindow::Leaf(node, span, reverse),
            &mut [],
            &mut 0,
            log,
        )?;
        Ok(Output {
            window,
            outputs: &self.outputs,
        })
    }
}

impl Output<'_> {
    pub fn len(&self) -> usize {
        self.window.count
    }

    pub fn copy(&self) -> Vec<Vec<Option<i64>>> {
        let rows = &self.window.rows[..self.window.count];
        self.outputs
            .iter()
            .map(|&c| {
                let values = self.window.columns[c];
                let mut out = Vec::with_capacity(rows.len());
                let mut i = 0;
                while i < rows.len() {
                    let start = rows[i] as usize;
                    let mut end = i + 1;
                    while end < rows.len() && rows[end] as usize == start + end - i {
                        end += 1;
                    }
                    out.extend_from_slice(&values[start..start + end - i]);
                    i = end;
                }
                out
            })
            .collect()
    }
}
