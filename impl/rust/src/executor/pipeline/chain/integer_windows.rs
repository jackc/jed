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
    Decimal(span_filter::DecimalTest, Option<usize>),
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

    fn filter(&mut self, test: &Test, stage: Option<usize>, expr: Option<&RExpr>) -> Option<()> {
        if let Test::And(l, r) = test {
            let RExpr::And(a, b, _) = expr? else {
                return None;
            };
            let start = self.program.steps.len();
            self.filter(l, stage, Some(a))?;
            let Step::Filter(t, _) = self.program.steps[start..]
                .iter_mut()
                .find(|s| matches!(s, Step::Filter(..) | Step::Decimal(..)))?
            else {
                return None;
            };
            t.unit += operator_cost("and");
            return self.filter(r, stage, Some(b));
        }
        if let Test::Decimal(..) = test {
            if self.aliases.is_some() {
                return None;
            }
            self.program.steps.push(Step::Decimal(
                span_filter::DecimalTest::bind(expr?, self.types)?,
                stage,
            ));
            return Some(());
        }
        let Test::Integer(expr, test, unit) = test else {
            return None;
        };
        // A failing qualification belongs to the ordered producer, not
        // the projection's checked arithmetic prefix.
        if matches!(
            expr.arithmetic,
            Some((ArithOp::Add | ArithOp::Sub | ArithOp::Mul, ..))
        ) {
            return None;
        }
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
    overflow: Option<usize>,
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
            overflow: None,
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
                Step::Decimal(predicate, stage) => {
                    let mut kept = 0;
                    for k in 0..window.count {
                        let j = window.rows[k] as usize;
                        let value = match &source {
                            SourceWindow::Leaf(node, span, _) => {
                                match node.col_at(span.start + j, predicate.col).map_err(|_| ())? {
                                    Value::Decimal(d) => Some(d),
                                    Value::Null => None,
                                    _ => return Err(()),
                                }
                            }
                            SourceWindow::Block(_, Some((m, b))) => m.decimal(predicate.col, *b, j),
                            _ => return Err(()),
                        };
                        let mut units = 0;
                        if predicate.passes(value, &mut units) {
                            window.rows[kept] = j as u8;
                            kept += 1;
                        }
                        if let Some(p) = prices.as_deref_mut() {
                            p[j] += units;
                        }
                        if let Some(i) = stage {
                            stages[*i].filtered += units;
                        } else {
                            *residual += units;
                        }
                        window.pending += units;
                    }
                    window.count = kept;
                }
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
                            for (k, &j) in rows.iter().enumerate() {
                                let j = j as usize;
                                values[j] = match (lhs[j], rhs[j]) {
                                    (Some(x), Some(y)) => {
                                        match fixed::checked_integer(op, ty, x, y) {
                                            Ok(v) => Some(v),
                                            Err(()) if prices.is_some() => {
                                                // The earlier positions are still valid. Later
                                                // columns may narrow this prefix further.
                                                window.overflow = Some(j);
                                                window.count = k;
                                                break;
                                            }
                                            Err(()) => return Err(()),
                                        }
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
        consumer: Option<&SelectPlan>,
    ) -> Option<(Self, Vec<Option<usize>>)> {
        if (consumer.is_none() && !fold.text_cols.is_empty() && fold.budget.payload.is_none())
            || !fold.floats.is_empty()
            || fold.stages.len() > MAX_SLOTS
        {
            return None;
        }
        let mut bind = Bind::new(types, leaf);
        if leaf && let Some(filter) = plans.first().and_then(|p| p.filter.get()) {
            bind.program.selection = selection::Selection::bind(filter, types, &[]);
        }
        let mut exact_slots = vec![None; fold.totals.len()];
        for (i, stage) in fold.stages.iter().enumerate() {
            let terminal = i == plans.len();
            if (!stage.branches.is_empty()
                && (consumer.is_none()
                    || stage
                        .branches
                        .iter()
                        .any(|(_, b)| !matches!(b, Branch::Arithmetic(..)))))
                || (consumer.is_none() && leaf && !stage.bytes.is_empty())
                || (!terminal && consumer.is_none() && !stage.decimal_ops.is_empty())
                || stage.exprs.len() > MAX_SLOTS
            {
                return None;
            }
            if let Some(test) = &stage.test
                && (i > 0 || bind.program.selection.is_none())
            {
                bind.filter(test, Some(i), plans.get(i).and_then(|p| p.filter.get()))?;
            }
            bind.program.steps.push(Step::Window(i));
            let mut aliases = Vec::with_capacity(stage.exprs.len());
            for (c, expr) in stage.exprs.iter().enumerate() {
                aliases.push(match expr {
                    Some(p) => Some(bind.project(p)?),
                    None if let Some((_, Branch::Arithmetic(series, _))) =
                        stage.branches.iter().find(|(slot, _)| *slot == c) =>
                    {
                        let mut x = bind.input(series.first)?;
                        for &(op, rhs, ty) in &series.steps {
                            x = bind.binary(x, op, rhs, ty)?;
                        }
                        Some(x)
                    }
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
            bind.filter(test, None, consumer.and_then(|p| p.filter.get()))?;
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
        let (mut bind, exact_slots) = Bind::stages(fold, plans, types, leaf, None)?;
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

    // Return the actual cost of the selection as well as the number
    // retained. Later terms of a predicate may inspect fewer positions.
    pub fn project(
        &mut self,
        node: &Node,
        span: Range<usize>,
        reverse: bool,
        log: Option<&paths::PathLog>,
    ) -> std::result::Result<(usize, i64), ()> {
        // Plain reads cannot trap. Determine the surviving positions now,
        // then decode directly into the owned columns after admission.
        if self.bare {
            let (n, cost) = if let Some(s) = &mut self.program.selection {
                let (n, cost) = s.evaluate(node, span, log).ok_or(())?;
                self.rows[..n].copy_from_slice(&s.rows[..n]);
                (n, cost)
            } else {
                if reverse {
                    self.rows = std::array::from_fn(|i| i as u8);
                }
                (span.len(), 0)
            };
            if reverse {
                self.rows[..n].reverse();
            }
            return Ok((n, cost));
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
        Ok((window.count, window.pending))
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
        let (mut bind, _) = Bind::stages(fold, plans, types, leaf, Some(plan))?;
        // A checked projection retains a valid prefix on overflow.
        // A sealed or multi-stage producer instead needs its ordinary
        // ordering across all stages before an aggregate can start.
        let checked = bind.program.steps.iter().any(|step| {
            matches!(
                step,
                Step::Column(
                    Operation::Arithmetic(_, ArithOp::Add | ArithOp::Mul | ArithOp::Sub, ..),
                    _
                )
            )
        });
        if checked && (!leaf || plans.len() > 1) {
            return None;
        }
        let mut payload: Vec<_> = types
            .iter()
            .enumerate()
            .map(|(c, t)| word_carrier(t).is_none().then_some(c))
            .collect();
        for p in plans {
            payload = p
                .projections
                .iter()
                .map(|e| match e {
                    RExpr::Column(c) => payload[*c],
                    _ => None,
                })
                .collect();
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
                if let Some(source) = if leaf {
                    payload[c]
                } else {
                    fold.budget.payload.as_ref().and_then(|p| p.sources[c])
                } {
                    return Some(Some(BoundSlot::Payload(source)));
                }
                Some(Some(BoundSlot::Word(bind.column(c)?)))
            })
            .collect::<Option<_>>()?;
        let detailed = leaf
            && (checked
                || fold.stages.len() != 1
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
        let (n, reverse, payload) = match &source {
            SourceWindow::Leaf(node, span, reverse) => (
                span.len(),
                *reverse,
                Some(PayloadSource::Leaf(node, span.start)),
            ),
            SourceWindow::Block(block, mixed) => (
                0,
                false,
                mixed.map(|(m, b)| PayloadSource::Owned(m, block, b)),
            ),
        };
        let mut prices = self.prices.as_deref_mut();
        if let Some(p) = &mut prices {
            p[..n].fill(0);
        }
        let w = Self::produce(&mut self.program, fold, source, env, prices.as_deref_mut())?;
        let input = BoundColumns {
            payload: payload.as_ref(),
            columns: &w.columns,
            slots: &self.slots,
            rows: &w.rows[..w.count],
            types: &self.types,
        };
        // A sealed producer finishes before the first operand. An inline
        // producer stops at the input whose operand failed. Settle that
        // range on demand without charging or revisiting a later position.
        let pending = if let Some(stop) = w.overflow {
            // Do not bill the unreachable suffix. The failing position
            // paid its input and predicate but produced no output.
            let reached = if reverse { stop..n } else { 0..stop + 1 };
            let units = reached.len() as i64 * COSTS.storage_row_read
                + prices.as_deref().unwrap()[reached].iter().sum::<i64>();
            units - COSTS.row_produced
        } else if n == 0 {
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
            |groups, bytes, key_payload, entries| {
                if budget.reference != 0 {
                    self.committed = groups as i64;
                    budget.key_payload = key_payload;
                    budget.variable = bytes - self.committed * budget.state - key_payload;
                    budget.membership = entries as i64 * budget.membership_width();
                    budget.reader_state(self.committed);
                }
            },
        )?;
        if w.overflow.is_some() {
            return Err(EngineError::new(
                SqlState::NumericValueOutOfRange,
                "integer out of range",
            ));
        }
        Ok(())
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
        observe_fold(env.exec, plan, scanned, self.consumer.ordered)
    }

    pub fn sealed(
        mut self,
        mut fold: Chain,
        plan: &SelectPlan,
        stages: &[&SelectPlan],
        data: &owned::IntegerBlocks,
        index_scan: Option<i64>,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Option<Emitter>> {
        let budget = &fold.budget;
        let groups = if plan.group_keys.is_empty() {
            1
        } else {
            data.len
        };
        if !budget.resident_reader_fits(meter, data.len, groups, &plan.agg_specs) {
            return Ok(None);
        }
        let scan = index_scan.unwrap_or(COSTS.cte_scan_row * data.len as i64);
        fold.scanned = data.len;
        if !fold.budget.admit(meter, fold.budget.original) {
            return Ok(None);
        }
        self.consumer.start(meter)?;
        if index_scan.is_none() {
            meter.charge(scan);
        }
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
                let charged = fold
                    .budget
                    .error_groups(plan, &self.consumer, self.committed, meter);
                fold.admit_resident_reader(meter, charged, 0)?;
                return Err(error);
            }
            fold.budget.membership =
                self.consumer.membership_entries() as i64 * fold.budget.membership_width();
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

fn observe_fold(db: &Engine, plan: &SelectPlan, scanned: usize, ordered: usize) {
    let grouped = !plan.group_keys.is_empty();
    if ordered > 0 {
        db.observe_row_fold(grouped, ordered);
    }
    if scanned > ordered {
        db.observe_path(
            if grouped {
                "group/typed"
            } else {
                "aggregate/typed"
            },
            (scanned - ordered) as i64,
            0,
            -1,
        );
    }
}

impl Budget {
    // A failed operand already placed its key on the creation-order
    // spool. The map commits its packed state only after the operand.
    // A nonspilling map reserves its entry before the operand.
    fn error_groups(
        &mut self,
        plan: &SelectPlan,
        consumer: &exec_scan::ProjectedFold,
        committed: i64,
        meter: &mut Meter,
    ) -> i64 {
        self.membership = consumer.membership_entries() as i64 * self.membership_width();
        let reached = consumer.groups();
        if !plan.group_keys.is_empty() {
            meter.charge(reached * COSTS.state_entry);
        }
        if self.work.is_some() {
            let map = committed * self.state + self.variable + self.key_payload;
            self.peak_map_and_keys = self
                .peak_map_and_keys
                .max(map + reached * self.key_row + consumer.key_payload() + self.membership);
            committed
        } else {
            self.key_payload = consumer.key_payload();
            reached
        }
    }

    // Check the worst case without reserving it. Every input could
    // introduce a group. Cover both a running exact numerator and its
    // finalized result before dispatching any callbacks.
    pub(super) fn resident_reader_fits(
        &self,
        meter: &Meter,
        n: usize,
        groups: usize,
        specs: &[AggSpec],
    ) -> bool {
        let columns = specs.len();
        let distinct = specs.iter().filter(|s| s.distinct).count() as i128;
        let seen = distinct * n as i128 * i128::from(self.membership_width());
        let groups = groups as i128;
        let digits =
            i128::from(DECIMAL_GROUP_BOUND * crate::costs::MEMORY_DECIMAL_GROUP) * columns as i128;
        let key_payload = self.payload.as_ref().map_or(0, |p| i128::from(p.max_keys));
        let projection = self
            .payload
            .as_ref()
            .map_or(0, |p| i128::from(p.max_projection));
        let input = n as i128 * i128::from(self.input_width + self.decoration_width) + projection;
        let winners = self
            .payload
            .as_ref()
            .map_or(0, |p| i128::from(p.max_winners));
        let state = groups * (i128::from(self.state) + digits) + key_payload + winners;
        let keys = groups * i128::from(self.key_row) + key_payload;
        let output =
            keys + groups * (digits + i128::from(MEMORY_VALUE) * columns as i128) + winners;
        let original = i128::from(self.original);
        let peak = (original + input)
            .max(input * 2)
            .max(input + state + keys + output + seen);
        self.work
            .is_none_or(|w| input.max(state).max(output).max(original).max(seen) <= i128::from(w))
            && (!meter.query.active()
                || peak <= i128::from(meter.query.limit - meter.query.used.get() + self.held))
    }
}

impl Chain {
    // Keep the ordinary logical peak. Even after a conservative admission
    // check, a rejected reservation must never cause a callback retry.
    fn admit_resident_reader(&mut self, meter: &Meter, groups: i64, output: i64) -> Result<()> {
        self.budget
            .admit_reader(meter, self.stages.first(), self.kept, groups, output)
    }
}

impl Budget {
    fn admit_reader(
        &mut self,
        meter: &Meter,
        stage: Option<&Project>,
        kept: i64,
        groups: i64,
        output: i64,
    ) -> Result<()> {
        if self.reader(meter, stage, kept, groups, output) {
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

// The producer already owns the filtered match spool. A join reader
// charges the same group table and decorated columns as any other
// sealed input and never duplicates the already-admitted WHERE pass.
pub(in crate::executor::pipeline) struct Joined<'a> {
    consumer: exec_scan::ProjectedFold<'a>,
    budget: Budget,
    kept: i64,
    plan: &'a SelectPlan,
}

impl<'a> Joined<'a> {
    pub fn bind(
        plan: &'a SelectPlan,
        types: &[ColType],
        env: &EvalEnv<'a>,
        m: &Meter,
    ) -> Option<Self> {
        let row = MEMORY_ROW + types.len() as i64 * MEMORY_VALUE;
        Some(Self {
            consumer: exec_scan::ProjectedFold::bind(plan, types, env, m, true)?,
            budget: Budget::new(plan, env.exec, types.len(), row, 0, None),
            kept: 0,
            plan,
        })
    }

    pub fn admit(&mut self, n: usize, held: i64, sizes: &[i64], meter: &Meter) -> bool {
        self.budget.held = held;
        self.kept = n as i64;
        if !sizes.is_empty() {
            // The filtered spool also owns keys used only in ON or WHERE.
            // Only gathered columns can become group keys or winners.
            let payload = held - self.kept * self.budget.input_width;
            self.budget.payload = Some(Box::new(mixed::ReaderPayload::joined(
                self.plan, sizes, payload,
            )));
        }
        let groups = if self.plan.group_keys.is_empty() {
            1
        } else {
            n
        };
        self.budget
            .resident_reader_fits(meter, n, groups, &self.plan.agg_specs)
    }

    pub fn start(&mut self, meter: &mut Meter) -> Result<()> {
        self.consumer.start(meter)
    }

    pub fn batch(&mut self, input: BoundColumns, env: &EvalEnv, meter: &mut Meter) -> Result<()> {
        let budget = &mut self.budget;
        let mut committed = self.consumer.groups();
        let result = self.consumer.consume(
            input,
            env,
            meter,
            0,
            |_, _| 0,
            |groups, bytes, key_payload, entries| {
                committed = groups as i64;
                budget.key_payload = key_payload;
                budget.variable = bytes - committed * budget.state - key_payload;
                budget.membership = entries as i64 * budget.membership_width();
                budget.reader_state(committed);
            },
        );
        if let Err(error) = result {
            if !matches!(
                error.state(),
                SqlState::CostLimitExceeded
                    | SqlState::SessionCostLimitExceeded
                    | SqlState::QueryCanceled
            ) {
                let groups = budget.error_groups(self.plan, &self.consumer, committed, meter);
                budget.admit_reader(meter, None, self.kept, groups, 0)?;
            }
            return Err(error);
        }
        budget.membership = self.consumer.membership_entries() as i64 * budget.membership_width();
        budget.admit_reader(meter, None, self.kept, self.consumer.groups(), 0)
    }

    pub fn finish(self, env: &EvalEnv, meter: &mut Meter) -> Result<Emitter> {
        let Self {
            consumer,
            mut budget,
            kept,
            plan,
        } = self;
        env.exec
            .observe_path("join/typed", kept, consumer.ordered as i64, -1);
        observe_fold(env.exec, plan, kept as usize, consumer.ordered);
        let groups = consumer.groups();
        let result = consumer.finish(meter)?;
        if let exec_scan::LaneGroups::Columns(ref output, _) = result {
            budget.admit_reader(meter, None, kept, groups, output.row_bytes())?;
        }
        meter.release_query(budget.held);
        env.exec.emit_lane_groups(plan, result, env, meter)
    }
}
