//! Fixed-width projection windows shared by inline folds, sealed readers and
//! materialization. Positions always refer to the input window. Forward
//! an alias by its slot, even through a permutation or duplicate output.
use super::*;
use crate::pmap::Node;
use std::ops::Range;
use std::rc::Rc;

const MAX_SLOTS: usize = 64;

#[derive(Clone, Copy)]
enum ValueRef {
    Column(usize, ScalarType),
    Literal(i64),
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
    read_scratch: bool,
    aliases: Option<Vec<Option<ValueRef>>>,
    inputs: Vec<(usize, usize)>,
    slots: usize,
    program: Program,
}

impl<'a> Bind<'a> {
    fn new(types: &'a [ColType], read_scratch: bool) -> Self {
        Self {
            types,
            read_scratch,
            aliases: None,
            inputs: Vec::new(),
            slots: 0,
            program: Program::default(),
        }
    }

    fn resolve(&self, c: usize) -> Option<ValueRef> {
        match &self.aliases {
            Some(aliases) => *aliases.get(c)?,
            None => Some(ValueRef::Column(c, word_carrier(self.types.get(c)?)?)),
        }
    }

    fn input(&self, input: IntegerInput) -> Option<ValueRef> {
        match input {
            IntegerInput::Column(c, _) => self.resolve(c),
            IntegerInput::Literal(n) => Some(ValueRef::Literal(n)),
        }
    }

    fn push(&mut self, op: Operation, fill: Option<i64>) -> Option<usize> {
        if self.slots == MAX_SLOTS {
            return None;
        }
        let slot = self.slots;
        self.slots += 1;
        // Sealed input slots borrow their columns. A bare writer decodes
        // straight into its final storage. Neither needs a second buffer.
        let scratch = if !self.read_scratch && matches!(op, Operation::Read(..)) {
            Vec::new()
        } else {
            vec![fill; INTEGER_BATCH]
        };
        self.program.steps.push(Step::Column(op, scratch));
        Some(slot)
    }

    fn slot(&mut self, value: ValueRef) -> Option<usize> {
        match value {
            ValueRef::Slot(i) => Some(i),
            ValueRef::Literal(n) => self.push(Operation::Literal, Some(n)),
            ValueRef::Column(c, ty) => {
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
    Block(&'a owned::Block, Option<(&'a Mixed, usize)>),
}

struct Window<'a> {
    columns: [&'a [Option<i64>]; MAX_SLOTS],
    rows: [u8; INTEGER_BATCH],
    count: usize,
    pending: i64,
}

impl Program {
    // A filtered column is already decoded. Reuse it for both transient
    // expressions and retained output, including on a split destination.
    #[inline]
    fn decoded<'a>(
        selection: Option<&'a selection::Selection>,
        node: &Node,
        c: usize,
        span: Range<usize>,
        scratch: &'a mut [i64; INTEGER_BATCH],
        log: Option<&paths::PathLog>,
    ) -> Option<&'a [i64]> {
        if let Some(values) = selection.and_then(|s| s.values(c)) {
            return Some(values);
        }
        let out = &mut scratch[..span.len()];
        selection::decode(node.packed.as_ref()?, c, span, out, log).then_some(out)
    }

    // A column's stored width governs the read, regardless of its
    // consumers. Read floats as bits (including signed zero and NaNs).
    // The same gather feeds transient projections and owned CTE blocks.
    #[inline]
    fn gather(
        selection: Option<&selection::Selection>,
        node: &Node,
        c: usize,
        ty: ScalarType,
        span: Range<usize>,
        rows: &[u8],
        scratch: &mut [i64; INTEGER_BATCH],
        log: Option<&paths::PathLog>,
        mut write: impl FnMut(usize, Option<i64>),
    ) -> std::result::Result<(), ()> {
        let start = span.start;
        if ty.is_float() {
            let column = node.packed.as_ref().and_then(|p| p.float_column(c));
            for &j in rows {
                let j = usize::from(j);
                let x = if let Some(col) = &column {
                    col.bits(start + j)
                } else {
                    node.float_bits_at(start + j, c)?
                };
                write(j, x);
            }
        } else if ty.is_bool() {
            for &j in rows {
                let j = usize::from(j);
                let x = match node.col_at(start + j, c).map_err(|_| ())? {
                    Value::Bool(b) => Some(i64::from(b)),
                    Value::Null => None,
                    _ => return Err(()),
                };
                write(j, x);
            }
        } else if let Some(xs) = Self::decoded(selection, node, c, span, scratch, log) {
            let wide = ty.class_body_width() == 8;
            for &j in rows {
                let j = usize::from(j);
                write(j, integer_groups::decoded(xs[j], node, start + j, c, wide));
            }
        } else {
            for &j in rows {
                let j = usize::from(j);
                write(j, node.integer_at(start + j, c, ty));
            }
        }
        Ok(())
    }

    fn run<'a>(
        &'a mut self,
        source: SourceWindow<'a>,
        stages: &mut [Project],
        residual: &mut i64,
        log: Option<&paths::PathLog>,
        mut prices: Option<&mut [i64]>,
        mut payload: Option<&mut mixed::ReaderPayload>,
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
            let (count, cost) = selection
                .evaluate_priced(node, span.clone(), log, prices.as_deref_mut())
                .ok_or(())?;
            window.rows[..count].copy_from_slice(&selection.rows[..count]);
            window.count = count;
            window.pending = cost;
            if let Some(first) = stages.first_mut() {
                first.filtered += cost;
            }
        } else {
            window.count = match &source {
                SourceWindow::Leaf(_, span, _) => span.len(),
                SourceWindow::Block(cols, _) => cols[0].len(),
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
                    if let Some(prices) = prices.as_deref_mut() {
                        for &row in &window.rows[..window.count] {
                            prices[row as usize] += predicate.unit;
                        }
                    }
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
                    if let (Some(p), SourceWindow::Block(block, _)) = (&mut payload, &source) {
                        p.matches(block, &window.rows[..window.count]);
                    }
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
                    if let (Some(p), SourceWindow::Block(block, _)) = (&mut payload, &source) {
                        p.project(block, &window.rows[..window.count]);
                    }
                    if let Some(prices) = prices.as_deref_mut() {
                        for &row in &window.rows[..window.count] {
                            prices[row as usize] += stage.unit;
                        }
                    }
                    let cost = window.count as i64 * stage.unit;
                    stage.projected += cost;
                    window.pending += cost;
                }
                Step::Column(op, values) => {
                    let rows = &window.rows[..window.count];
                    window.columns[next] = match *op {
                        Operation::Read(c, ty) => match &source {
                            SourceWindow::Block(cols, _) => &cols[c],
                            SourceWindow::Leaf(node, span, _) => {
                                Self::gather(
                                    self.selection.as_ref(),
                                    node,
                                    c,
                                    ty,
                                    span.clone(),
                                    rows,
                                    &mut scratch,
                                    log,
                                    |j, x| values[j] = x,
                                )?;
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
        if let (Some(p), SourceWindow::Block(block, _)) = (payload, &source) {
            p.filter(block, &window.rows[..window.count]);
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

impl<'a> Bind<'a> {
    fn stages(
        fold: &Chain,
        plans: &[&SelectPlan],
        types: &'a [ColType],
        leaf: bool,
    ) -> Option<(Self, Vec<Option<usize>>)> {
        if !fold.text_cols.is_empty() || !fold.floats.is_empty() || fold.stages.len() > MAX_SLOTS {
            return None;
        }
        let mut bind = Bind::new(types, leaf);
        if leaf && let Some(filter) = plans[0].filter.get() {
            bind.program.selection = selection::Selection::bind(filter, types, &[]);
        }
        let mut exact_slots = vec![None; fold.totals.len()];
        for (i, stage) in fold.stages.iter().enumerate() {
            let terminal = i == plans.len();
            if !stage.branches.is_empty()
                || (leaf && !stage.bytes.is_empty())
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
            for (c, expr) in stage.exprs.iter().enumerate() {
                aliases.push(match expr {
                    Some(p) => Some(bind.project(p)?),
                    None if !terminal => {
                        // A forwarded word needs no producer work. Computed
                        // projections may trap, even when nobody reads them.
                        let RExpr::Column(source) = plans[i].projections[c] else {
                            return None;
                        };
                        bind.resolve(source)
                    }
                    None => None,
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
        Some((bind, exact_slots))
    }
}

impl Reduction {
    pub(super) fn bind(
        fold: &Chain,
        plans: &[&SelectPlan],
        types: &[ColType],
        leaf: bool,
    ) -> Option<Self> {
        let (mut bind, exact_slots) = Bind::stages(fold, plans, types, leaf)?;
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
        let window = self.program.run(
            source,
            &mut fold.stages,
            &mut fold.filter_cost,
            log,
            None,
            None,
        )?;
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
            let new_group = id == groups;
            if new_group {
                Chain::create(&mut fold.folds, &mut fold.totals, &mut fold.floats);
                groups += 1;
            }
            ids[i] = id;
            if !self.exact.is_empty() {
                // The map and key spool can only reach a new peak on
                // group creation or a change in a retained coefficient.
                let mut resized = new_group;
                for t in &self.exact {
                    if let Some(x) = window.columns[t.input][j] {
                        let total = &mut fold.totals[t.total][id];
                        if t.first {
                            total.add(i128::from(x), 0)?;
                        }
                        cost += total.charge;
                        let (old, new) = total.payload();
                        if old != new {
                            if !fold.budget.replace(meter, old, new) {
                                return Err(());
                            }
                            resized = true;
                        }
                    }
                }
                if resized && let Some(work) = fold.budget.work {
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
    bare: bool,
    outputs: Vec<usize>,
    aliases: Rc<[usize]>,
    rows: [u8; INTEGER_BATCH],
}

impl Writer {
    pub fn bind(plan: &SelectPlan, types: &[ColType]) -> Option<Self> {
        let bare = plan
            .projections
            .iter()
            .all(|p| matches!(p, RExpr::Column(_)));
        let mut bind = Bind::new(types, !bare);
        if let Some(filter) = plan.filter.get() {
            bind.program.selection = Some(selection::Selection::bind(filter, types, &[])?);
        }
        let mut outputs = Vec::new();
        let mut aliases = Vec::with_capacity(plan.projections.len());
        for p in &plan.projections {
            let x = if let RExpr::Column(c) = p {
                bind.resolve(*c)?
            } else {
                bind.project(&IntegerProjection::bind(p, types)?)?
            };
            let slot = bind.slot(x)?;
            let physical = outputs.iter().position(|&s| s == slot).unwrap_or_else(|| {
                outputs.push(slot);
                outputs.len() - 1
            });
            aliases.push(physical);
        }
        Some(Self {
            program: bind.program,
            bare,
            outputs,
            aliases: aliases.into(),
            rows: std::array::from_fn(|i| i as u8),
        })
    }

    pub fn project(
        &mut self,
        node: &Node,
        span: Range<usize>,
        reverse: bool,
        log: Option<&paths::PathLog>,
    ) -> std::result::Result<usize, ()> {
        // Plain reads cannot trap. Determine the surviving positions now,
        // then decode directly into the owned columns after admission.
        if self.bare {
            let n = if let Some(s) = &mut self.program.selection {
                let (n, _) = s.evaluate(node, span, log).ok_or(())?;
                self.rows[..n].copy_from_slice(&s.rows[..n]);
                n
            } else {
                if reverse {
                    self.rows = std::array::from_fn(|i| i as u8);
                }
                span.len()
            };
            if reverse {
                self.rows[..n].reverse();
            }
            return Ok(n);
        }
        let window = self.program.run(
            SourceWindow::Leaf(node, span, reverse),
            &mut [],
            &mut 0,
            log,
            None,
            None,
        )?;
        self.rows[..window.count].copy_from_slice(&window.rows[..window.count]);
        Ok(window.count)
    }

    pub fn append(
        &self,
        blocks: &mut Vec<owned::Block>,
        n: usize,
        node: &Node,
        span: Range<usize>,
        log: Option<&paths::PathLog>,
    ) -> std::result::Result<(), ()> {
        let mut scratch = [0; INTEGER_BATCH];
        let mut status = Ok(());
        owned::Block::append(
            blocks,
            &self.aliases,
            self.outputs.len(),
            n,
            |i, here, there| {
                // A writer has only column steps, in slot order. Grouping
                // readers can additionally have filters and windows.
                let Step::Column(op, values) = &self.program.steps[self.outputs[i]] else {
                    unreachable!()
                };
                let (first, second) = self.rows[..n].split_at(here.len());
                if self.bare
                    && let Operation::Read(c, ty) = *op
                {
                    let mut out = here.iter_mut().chain(there);
                    let read = Program::gather(
                        self.program.selection.as_ref(),
                        node,
                        c,
                        ty,
                        span.clone(),
                        &self.rows[..n],
                        &mut scratch,
                        log,
                        |_, x| *out.next().unwrap() = x,
                    );
                    status = status.and(read);
                } else if self.rows[0] as usize + n - 1 == self.rows[n - 1] as usize {
                    // Selections are strictly ordered. An ascending run
                    // can cross a block boundary without a scalar gather.
                    let start = self.rows[0] as usize;
                    let (head, tail) = values[start..start + n].split_at(here.len());
                    here.copy_from_slice(head);
                    there.copy_from_slice(tail);
                } else {
                    for (rows, out) in [(first, here), (second, there)] {
                        for (&j, v) in rows.iter().zip(out) {
                            *v = values[j as usize];
                        }
                    }
                }
            },
        );
        status
    }
}

/// Products of a bounded projection can feed the scan aggregate
/// consumer directly, without an eager terminal operand projection.
pub(super) struct Projected<'a> {
    program: Program,
    slots: Vec<Option<BoundSlot>>,
    types: Vec<ColType>,
    pub consumer: exec_scan::ProjectedFold<'a>,
    // A spilling map commits a new entry only after its first row.
    committed: i64,
    // A single stage with a fixed predicate needs only the number of
    // source rows and survivor rows. Chains need a price per position.
    prices: Option<Box<[i64]>>,
}

impl<'a> Projected<'a> {
    pub fn bind(
        fold: &Chain,
        plan: &'a SelectPlan,
        plans: &[&SelectPlan],
        types: &[ColType],
        leaf: bool,
        env: &EvalEnv<'a>,
        meter: &Meter,
    ) -> Option<Self> {
        let (mut bind, _) = Bind::stages(fold, plans, types, leaf)?;
        // Once an aggregate callback is submitted, the producer cannot
        // restart. Only total producer operations can run ahead. Checked
        // aggregate expressions use the ordinary ordered suffix instead.
        if bind.program.steps.iter().any(|step| {
            matches!(
                step,
                Step::Column(
                    Operation::Arithmetic(_, ArithOp::Add | ArithOp::Mul | ArithOp::Sub, ..),
                    _
                )
            )
        }) {
            return None;
        }
        let types = match plans.last() {
            Some(p) => projected_types(p)?,
            None => types.to_vec(),
        };
        // Preserve producer ordinals, but bind physical slots only for
        // columns demanded by the aggregate, its keys and predicates.
        let slots = (0..types.len())
            .map(|c| {
                if !plan.rel_masks[0][c] {
                    return Some(None);
                }
                if fold.budget.payload.is_some()
                    && matches!(&types[c], ColType::Host(h) if h.class() == crate::layout_gen::LayoutClass::Varbytes)
                {
                    let source = match plans.last() {
                        Some(p) => match p.projections[c] {
                            RExpr::Column(source) => source,
                            _ => return None,
                        },
                        None => c,
                    };
                    return Some(Some(BoundSlot::Body(source)));
                }
                Some(Some(BoundSlot::Word(bind.column(c)?)))
            })
            .collect::<Option<_>>()?;
        let detailed = leaf
            && (fold.stages.len() != 1
                || fold.test.is_some()
                || !matches!(fold.stages[0].test, None | Some(Test::Integer(..))));
        Some(Self {
            program: bind.program,
            slots,
            prices: detailed.then(|| vec![0; INTEGER_BATCH].into_boxed_slice()),
            consumer: exec_scan::ProjectedFold::bind(plan, &types, env, meter, !leaf)?,
            committed: i64::from(plan.group_keys.is_empty()),
            types,
        })
    }

    fn produce<'b>(
        program: &'b mut Program,
        fold: &mut Chain,
        source: SourceWindow<'b>,
        env: &EvalEnv,
        prices: Option<&mut [i64]>,
    ) -> Result<Window<'b>> {
        let w = program
            .run(
                source,
                &mut fold.stages,
                &mut fold.filter_cost,
                env.exec.paths.as_deref(),
                prices,
                fold.budget.payload.as_deref_mut(),
            )
            .map_err(|()| {
                EngineError::new(SqlState::NumericValueOutOfRange, "integer out of range")
            })?;
        fold.done = fold.stages.iter().any(|s| s.left == 0);
        fold.kept += w.count as i64;
        Ok(w)
    }

    fn batch(
        &mut self,
        fold: &mut Chain,
        source: SourceWindow,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<()> {
        let (n, reverse, owned) = match &source {
            SourceWindow::Leaf(_, span, reverse) => (span.len(), *reverse, None),
            SourceWindow::Block(block, mixed) => (0, false, mixed.map(|(m, b)| (m, *block, b))),
        };
        let mut prices = self.prices.as_deref_mut();
        if let Some(p) = &mut prices {
            p[..n].fill(0);
        }
        let w = Self::produce(&mut self.program, fold, source, env, prices.as_deref_mut())?;
        let input = BoundColumns {
            owned,
            columns: &w.columns,
            slots: &self.slots,
            rows: &w.rows[..w.count],
            types: &self.types,
        };
        // A sealed producer finishes before the first operand. An inline
        // producer stops at the input whose operand failed. Settle that
        // range on demand without charging or revisiting a later position.
        let pending = if n == 0 {
            meter.charge(w.pending);
            0
        } else {
            w.pending + n as i64 * COSTS.storage_row_read
        };
        let through = |start: usize, end: usize| {
            let stop = |i: usize| {
                if i == 0 {
                    if reverse { n } else { 0 }
                } else {
                    input.rows[i - 1] as usize + usize::from(!reverse)
                }
            };
            let (a, b) = if reverse {
                (stop(end), stop(start))
            } else {
                (stop(start), stop(end))
            };
            let read = (b - a) as i64;
            let work = if let Some(p) = &prices {
                p[a..b].iter().sum()
            } else {
                let first = &fold.stages[0];
                let test = match &first.test {
                    Some(Test::Integer(_, _, unit)) => *unit,
                    _ => 0,
                };
                read * test + (end - start) as i64 * first.unit
            };
            read * COSTS.storage_row_read + work
        };
        let budget = &mut fold.budget;
        self.consumer.consume(
            input,
            env,
            meter,
            pending,
            through,
            |groups, bytes, key_payload| {
                if budget.reference != 0 {
                    self.committed = groups as i64;
                    budget.key_payload = key_payload;
                    budget.variable = bytes - self.committed * budget.state - key_payload;
                    budget.reader_state(self.committed);
                }
            },
        )
    }

    pub fn leaf(
        &mut self,
        fold: &mut Chain,
        node: &Node,
        mut span: Range<usize>,
        reverse: bool,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<bool> {
        // Trim before every finite producer LIMIT. If predicates reduce
        // this span, the next slice resumes at the next unread position.
        while !span.is_empty() {
            let n = fold
                .stages
                .iter()
                .fold(span.len(), |n, s| n.min(s.left as usize));
            let part = if reverse {
                span.end -= n;
                span.end..span.end + n
            } else {
                span.start += n;
                span.start - n..span.start
            };
            let scan = COSTS.storage_row_read * n as i64;
            fold.scanned += n;
            fold.scan_cost += scan;
            self.batch(fold, SourceWindow::Leaf(node, part, reverse), env, meter)?;
            if fold.done {
                return Ok(false);
            }
        }
        Ok(true)
    }

    pub fn observe(&self, env: &EvalEnv, plan: &SelectPlan, scanned: usize) {
        let grouped = !plan.group_keys.is_empty();
        if self.consumer.ordered > 0 {
            env.exec.observe_row_fold(grouped, self.consumer.ordered);
        }
        if scanned > self.consumer.ordered {
            env.exec.observe_path(
                if grouped {
                    "group/typed"
                } else {
                    "aggregate/typed"
                },
                (scanned - self.consumer.ordered) as i64,
                0,
                -1,
            );
        }
    }

    pub fn sealed(
        mut self,
        mut fold: Chain,
        plan: &SelectPlan,
        stages: &[&SelectPlan],
        data: &owned::IntegerBlocks,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Option<Emitter>> {
        let budget = &fold.budget;
        let groups = if plan.group_keys.is_empty() {
            1
        } else {
            data.len
        };
        if !budget.resident_reader_fits(meter, data.len, groups, plan.agg_specs.len()) {
            return Ok(None);
        }
        let scan = COSTS.cte_scan_row * data.len as i64;
        fold.scanned = data.len;
        if !fold.budget.admit(meter, fold.budget.original) {
            return Ok(None);
        }
        self.consumer.start(meter)?;
        meter.charge(scan);
        let mut blocks = data
            .blocks
            .iter()
            .enumerate()
            .map(|(b, block)| SourceWindow::Block(block, data.mixed.as_ref().map(|m| (m, b))));
        while let Some(block) = blocks.next() {
            meter.checkpoint()?;
            if let Err(error) = self.batch(&mut fold, block, env, meter) {
                if matches!(
                    error.state(),
                    SqlState::CostLimitExceeded
                        | SqlState::SessionCostLimitExceeded
                        | SqlState::QueryCanceled
                ) {
                    return Err(error);
                }
                // A sealed reader logically finishes its input before the
                // first operand. Complete only the unvisited, total producer
                // work. No aggregate or host call runs in this suffix.
                if stages.is_empty() && fold.test.is_none() && fold.budget.payload.is_none() {
                    fold.kept = data.len as i64;
                } else {
                    for block in blocks {
                        meter.checkpoint()?;
                        let w = Self::produce(&mut self.program, &mut fold, block, env, None)?;
                        meter.charge(w.pending);
                    }
                }
                // The creation-order key spool already contains a new key
                // on a failing row. Its packed state has not been put yet.
                // A nonspilling map reserves the entry before the operand.
                let reached = self.consumer.groups();
                if !plan.group_keys.is_empty() {
                    // Success settles these at finalization.
                    meter.charge(reached * COSTS.state_entry);
                }
                let b = &mut fold.budget;
                let charged = if b.work.is_some() {
                    let map = self.committed * b.state + b.variable + b.key_payload;
                    b.peak_map_and_keys = b
                        .peak_map_and_keys
                        .max(map + reached * b.key_row + self.consumer.key_payload());
                    self.committed
                } else {
                    b.key_payload = self.consumer.key_payload();
                    reached
                };
                fold.admit_resident_reader(meter, charged, 0)?;
                return Err(error);
            }
            fold.budget.key_payload = self.consumer.key_payload();
            fold.admit_resident_reader(meter, self.consumer.groups(), 0)?;
        }
        fold.record(env, plan, stages, scan);
        self.observe(env, plan, data.len);
        let groups = self.consumer.groups();
        let result = self.consumer.finish(meter)?;
        if let exec_scan::LaneGroups::Columns(ref output, _) = result {
            fold.admit_resident_reader(meter, groups, output.row_bytes())?;
        }
        meter.release_query(fold.budget.held);
        env.exec
            .emit_lane_groups(plan, result, env, meter)
            .map(Some)
    }
}

impl Budget {
    // Check the worst case without reserving it. Every input could
    // introduce a group. Integer sums need at most ten base-10000
    // groups, with room for the fractional digits of a finalized AVG.
    fn resident_reader_fits(&self, meter: &Meter, n: usize, groups: usize, columns: usize) -> bool {
        let groups = groups as i128;
        let digits = 20 * i128::from(crate::costs::MEMORY_DECIMAL_GROUP) * columns as i128;
        let key_payload = self.payload.as_ref().map_or(0, |p| i128::from(p.max_keys));
        let projection = self
            .payload
            .as_ref()
            .map_or(0, |p| i128::from(p.max_projection));
        let input = n as i128 * i128::from(self.input_width) + projection;
        let state = groups * (i128::from(self.state) + digits) + key_payload;
        let keys = groups * i128::from(self.key_row) + key_payload;
        let output = keys + groups * (digits + i128::from(MEMORY_VALUE) * columns as i128);
        let original = i128::from(self.original);
        let peak = (original + input)
            .max(input * 2)
            .max(input + state + keys + output);
        self.work
            .is_none_or(|w| input.max(state).max(output).max(original) <= i128::from(w))
            && (!meter.query.active()
                || peak <= i128::from(meter.query.limit - meter.query.used.get()))
    }
}

impl Chain {
    // Keep the ordinary logical peak. Even after a conservative admission
    // check, a rejected reservation must never cause a callback retry.
    fn admit_resident_reader(&mut self, meter: &Meter, groups: i64, output: i64) -> Result<()> {
        if self
            .budget
            .reader(meter, self.stages.first(), self.kept, groups, output)
        {
            return Ok(());
        }
        meter.guard()?;
        Err(EngineError::new(
            SqlState::QueryMemoryLimitExceeded,
            format!(
                "query memory exceeded the limit of {} bytes",
                meter.query.limit
            ),
        ))
    }
}
