//! Set-returning host functions (spec/design/builtin-registration.md §3.4 item 1; extensibility.md
//! §4.2.9): a host function whose kernel returns a ROW STREAM, which the executor pulls one row at a
//! time — never a materialized result (CLAUDE.md §9). Such a function is a FROM-clause row source,
//! as jed's built-in set-returning functions are (functions.md §10): implicitly LATERAL, with
//! PostgreSQL's output column naming, an optional column-alias list, and, for a function returning
//! record, a column-definition list at the call. Its output is SETOF t (one column), TABLE(name t,
//! …) or record. A strict function called with a NULL argument returns no rows without a call (the
//! empty_on_null discipline). Each row charges generated_row plus the function's declared cost (the
//! cost of one row, as PostgreSQL's COST is for a set-returning function), and the call's declared
//! row estimate (ROWS, default_srf_rows by default) is the planner's cardinality. Mirrors
//! impl/go/host_srf.go.

use super::*;
use crate::extension::{ExtensionRegistry, HostFunction, Kernel, coerce_sig_arg};
use crate::host_type::{DeclaredType, HostTypeRegistry};
use std::sync::Arc;

/// The row stream a set-returning host function's kernel returns
/// ([`HostSetKernel`](crate::HostSetKernel)). The engine calls [`next`](Self::next) for one row at a
/// time, only as far as the query needs: a LIMIT, or a consumer that stops reading, stops the calls.
/// `next` returns the row's values, one per output column in order, or `None` when the stream is
/// done. `ctx` is the call's context, valid during the call. The engine calls
/// [`close`](Self::close) exactly once when it is done with the stream — exhausted, stopped early, or
/// failed — and never calls `next` after it. A closure `FnMut(&mut HostContext) ->
/// Result<Option<Vec<Value>>>` is a `HostRows` whose `close` does nothing.
pub trait HostRows: Send {
    /// The stream's next row, or `None` when it is done.
    fn next(&mut self, ctx: &mut HostContext<'_>) -> Result<Option<Vec<Value>>>;

    /// Release the stream (called once; the default does nothing).
    fn close(&mut self) {}
}

impl<F> HostRows for F
where
    F: FnMut(&mut HostContext<'_>) -> Result<Option<Vec<Value>>> + Send,
{
    fn next(&mut self, ctx: &mut HostContext<'_>) -> Result<Option<Vec<Value>>> {
        self(ctx)
    }
}

/// One output column of a TABLE function ([`HostFunction::table_returning`]): its name and its type,
/// spelled as a host function's argument types are.
#[derive(Clone)]
pub struct HostColumn {
    pub name: String,
    pub type_name: DeclaredType,
}

impl HostColumn {
    /// The column `name` of type `type_name`.
    pub fn new(name: impl Into<String>, type_name: impl Into<DeclaredType>) -> Self {
        HostColumn {
            name: name.into(),
            type_name: type_name.into(),
        }
    }
}

/// The shape of a set-returning function's output.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub(crate) enum HostSetForm {
    /// SETOF t: one column of the call's result type (the function's result or rule).
    SetOf,
    /// TABLE(name type, …): the columns of `row`.
    Table,
    /// SETOF record: the columns a call's column-definition list declares.
    Record,
}

/// A set-returning function's declared output (its kernel is the function's [`Kernel::Set`]).
#[derive(Clone)]
pub(crate) struct HostSetInfo {
    pub(crate) form: HostSetForm,
    /// The declared row estimate (ROWS).
    pub(crate) rows: i64,
    /// A TABLE function's columns as an anonymous composite (names and types in order).
    pub(crate) row: Option<ResolvedType>,
}

/// Whether a declared result is `record`.
fn is_record(d: &DeclaredType) -> bool {
    matches!(d, DeclaredType::Named(n) if n == "record")
}

/// The result `resolve_host_signature` reads for `f`: a TABLE or record function has no one result
/// type, so its arguments resolve against a placeholder result ([`resolve_host_set`] then clears
/// it).
pub(crate) fn set_signature_result(f: &HostFunction) -> DeclaredType {
    if matches!(f.kernel, Kernel::Set(_))
        && (f.set_columns.is_some() || is_record(&f.declared_result))
    {
        return DeclaredType::Scalar(ScalarType::Bool);
    }
    f.declared_result.clone()
}

/// The result type a set function's shared call types describe when it has no one result type: a
/// TABLE function's row, or nothing yet for a record function (a call's column-definition list
/// describes it, [`note_set_result`]). `None` for every other function.
pub(crate) fn set_static_result(f: &HostFunction) -> Option<ResolvedType> {
    let set = f.set.as_ref()?;
    match set.form {
        HostSetForm::SetOf => None,
        HostSetForm::Table => set.row.clone(),
        HostSetForm::Record => Some(ResolvedType::Null),
    }
}

/// Complete a host function's registration with its set-returning output (`register_function`'s
/// step after the call notation): ROWS on a scalar function or below 1 is 22023, a TABLE column
/// list 42P13 when empty or with an empty or repeated name, 42704 for an unknown column type and
/// 0A000 for a column of a family or polymorphic type.
pub(crate) fn resolve_host_set(hosts: &HostTypeRegistry, f: &mut HostFunction) -> Result<()> {
    let name = f.name.clone();
    let fail = |state: SqlState, msg: String| {
        EngineError::new(state, format!("host function {name}: {msg}"))
    };
    if !matches!(f.kernel, Kernel::Set(_)) {
        if f.rows_declared {
            return Err(fail(
                SqlState::InvalidParameterValue,
                "ROWS is not applicable when function does not return a set".to_string(),
            ));
        }
        return Ok(());
    }
    if f.rows < 1 {
        return Err(fail(
            SqlState::InvalidParameterValue,
            "ROWS must be positive".to_string(),
        ));
    }
    let mut info = HostSetInfo {
        form: HostSetForm::SetOf,
        rows: f.rows,
        row: None,
    };
    if let Some(cols) = f.set_columns.take() {
        if cols.is_empty() {
            return Err(fail(
                SqlState::InvalidFunctionDefinition,
                "a TABLE function returns at least one column".to_string(),
            ));
        }
        let mut fields = Vec::with_capacity(cols.len());
        for (i, c) in cols.iter().enumerate() {
            if c.name.is_empty() {
                return Err(fail(
                    SqlState::InvalidFunctionDefinition,
                    format!("TABLE column {} has no name", i + 1),
                ));
            }
            if cols[..i].iter().any(|p| p.name == c.name) {
                return Err(fail(
                    SqlState::InvalidFunctionDefinition,
                    format!("parameter name \"{}\" used more than once", c.name),
                ));
            }
            let what = declared_name(&c.type_name);
            let sl = parse_host_slot(hosts, &c.type_name).map_err(|_| {
                fail(
                    SqlState::UndefinedObject,
                    format!("unknown column type {what}"),
                )
            })?;
            if sl.kind != GenSlotKind::Exact {
                return Err(fail(
                    SqlState::FeatureNotSupported,
                    format!(
                        "a TABLE column of type {what} is not supported: a column has one concrete type"
                    ),
                ));
            }
            fields.push((c.name.clone(), slot_type(hosts, &sl)));
        }
        info.form = HostSetForm::Table;
        info.row = Some(ResolvedType::Composite(Box::new(CompositeRType {
            name: None,
            fields,
        })));
    } else if is_record(&f.declared_result) {
        info.form = HostSetForm::Record;
    }
    if info.form != HostSetForm::SetOf {
        // No one result type: the placeholder `set_signature_result` gave is cleared.
        f.result = no_sig();
        if let Some(g) = &mut f.generic {
            g.rule = GenResultRule::Fixed(GenSlot::exact(no_sig()));
        }
    }
    f.set = Some(Box::new(info));
    Ok(())
}

/// Describe a set-returning call's row type as its result ([`HostContext::result_type`]), before
/// its prepare hook runs: a TABLE function's columns, or a record function's column-definition list
/// (`record_row`). A SETOF t call's result is t, described already.
pub(crate) fn note_set_result(f: &HostFunction, r: &mut RExpr, record_row: Option<&ResolvedType>) {
    let RExpr::HostFunc { info, .. } = r else {
        return;
    };
    let Some(set) = &f.set else {
        return;
    };
    let row = match set.form {
        HostSetForm::SetOf => None,
        HostSetForm::Table => set.row.as_ref(),
        HostSetForm::Record => record_row,
    };
    let Some(row) = row else {
        return;
    };
    let mut call = match info.take() {
        Some(i) => *i,
        None => match &f.static_types {
            Some(t) => HostCallInfo {
                types: Arc::clone(t),
                variadic: false,
                prep: None,
            },
            None => return,
        },
    };
    call.types = Arc::new(HostCallTypes {
        args: call.types.args.clone(),
        result: super::host_typeinfo::describe_type(row),
    });
    *info = Some(Box::new(call));
}

/// A resolved set-returning host call's columns and row estimate (the `SrfPlan`'s `host`).
#[derive(Clone)]
pub(crate) struct HostSrf {
    /// The columns' types: each row is checked against them.
    pub(crate) cols: Vec<ResolvedType>,
    /// The declared row estimate (ROWS).
    pub(crate) rows: i64,
}

/// The resolved relation of a FROM-clause host set-returning call: its table, its arguments (the
/// one call node), its kind and its columns.
pub(crate) type HostSrfResolved = (Box<Table>, Vec<RExpr>, SrfKind, Option<Box<HostSrf>>);

/// A column of a set-returning call's relation.
fn srf_column(name: &str, ty: Type) -> Column {
    Column {
        name: name.to_string(),
        ty,
        decimal: None,
        varchar_len: None,
        temporal: None,
        primary_key: false,
        not_null: false,
        default: None,
        default_expr: None,
        identity: None,
        collation: None,
        no_collation: false,
        collation_conflict: false,
        domain: None,
        generated: None,
        generated_virtual: false,
    }
}

/// The relation of a set-returning call: `name` and its columns.
fn srf_relation(name: &str, columns: Vec<Column>, scalar_func: bool) -> Box<Table> {
    Box::new(Table {
        name: name.to_string(),
        columns,
        pk: Vec::new(),
        checks: Vec::new(),
        indexes: Vec::new(),
        foreign_keys: Vec::new(),
        exclusions: Vec::new(),
        on_commit: crate::catalog::OnCommit::PreserveRows,
        scalar_func,
    })
}

/// The 42601 of a column-definition list on a function that does not return record.
fn not_record() -> EngineError {
    EngineError::new(
        SqlState::SyntaxError,
        "a column definition list is only allowed for functions returning \"record\"",
    )
}

impl Engine {
    /// Resolve a FROM-clause call of a set-returning host function or function definition
    /// (functions.md §10, extensibility.md §4.2.9): the call matches the set functions of its name
    /// as a scalar call matches the scalar ones (exact signature, argument coercion, the
    /// bare-literal retry, named notation and defaults), and its relation is built from the chosen
    /// function's output — SETOF t one column named by the alias or the function, TABLE(…) its
    /// named columns (a one-column TABLE's column keeps its name under an alias), record the call's
    /// column-definition list. A column-definition list on any other function, or none on a record
    /// function, is 42601.
    #[inline(never)]
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn resolve_host_srf(
        &self,
        name: &str,
        args: &[Expr],
        arg_names: Option<&[Option<String>]>,
        alias: Option<&str>,
        column_defs: Option<&[TypeFieldDef]>,
        arg_scope: &Scope,
        ptypes: &mut ParamTypes,
    ) -> Result<HostSrfResolved> {
        check_named_call(arg_names, false)?;
        // A column-definition list is the record call's row type, which its context describes.
        let mut def_cols = Vec::new();
        let mut record_row = None;
        if let Some(defs) = column_defs {
            super::srf::check_coldef_names(defs)?;
            let mut fields = Vec::with_capacity(defs.len());
            for d in defs {
                let ty = self.resolve_coldef_type(d)?;
                fields.push((d.name.clone(), resolved_type_of_col(&ty, self)));
                def_cols.push(srf_column(&d.name, ty));
            }
            record_row = Some(ResolvedType::Composite(Box::new(CompositeRType {
                name: None,
                fields,
            })));
        }
        let reg = host_registry(arg_scope);
        let Some((mut r, t)) = resolve_host_set_call(arg_scope, name, args, arg_names, ptypes)?
        else {
            if named_call(arg_names) {
                return Err(named_call_no_match(reg, name, arg_names));
            }
            return Err(no_func_overload(name));
        };
        let f = Arc::clone(host_func_arc(reg, &r));
        note_set_result(&f, &mut r, record_row.as_ref());
        // The call's input collation, then its prepare hook (extensibility.md §4.2.8).
        complete_host_call(arg_scope, ptypes, &mut r, args.iter())?;
        let set = f.set.as_ref().expect("a set-returning function");
        let (table, cols) = match set.form {
            HostSetForm::SetOf => {
                if column_defs.is_some() {
                    return Err(not_record());
                }
                let col_ty = type_from_resolved(&t)?;
                let mut table = self.srf_table(name, alias, col_ty);
                // The column carries the call's input collation as an implicit one, as a built-in
                // set-returning function's does (collation.md §1).
                if t.collatable() {
                    let d = combine_derivs(arg_scope, args)?;
                    set_synthetic_collation(&mut table.columns[0], &d);
                }
                (table, vec![t])
            }
            HostSetForm::Table => {
                if column_defs.is_some() {
                    return Err(not_record());
                }
                let Some(ResolvedType::Composite(row)) = &set.row else {
                    unreachable!("a TABLE function's row is a composite")
                };
                let mut cols = Vec::with_capacity(row.fields.len());
                let mut columns = Vec::with_capacity(row.fields.len());
                for (n, ty) in &row.fields {
                    columns.push(srf_column(n, type_from_resolved(ty)?));
                    cols.push(ty.clone());
                }
                let table = if columns.len() == 1 {
                    // PostgreSQL's one-column TABLE: an OUT parameter's name, kept under an alias,
                    // and a scalar function's relation (its label is a whole-row reference to the
                    // column).
                    srf_relation(name, columns, true)
                } else {
                    srf_relation(alias.unwrap_or(name), columns, false)
                };
                (table, cols)
            }
            HostSetForm::Record => {
                let Some(ResolvedType::Composite(row)) = &record_row else {
                    return Err(EngineError::new(
                        SqlState::SyntaxError,
                        "a column definition list is required for functions returning \"record\"",
                    ));
                };
                let cols = row.fields.iter().map(|(_, ty)| ty.clone()).collect();
                (srf_relation(alias.unwrap_or(name), def_cols, false), cols)
            }
        };
        let host = HostSrf {
            cols,
            rows: set.rows,
        };
        Ok((table, vec![r], SrfKind::Host, Some(Box::new(host))))
    }

    // ---- execution: the row stream ------------------------------------------------------------

    /// Start a set-returning call (`sp`'s call node): the statement's cancellation is checked, the
    /// arguments evaluated, and a strict function given a NULL argument yields no rows without a
    /// call (empty_on_null); otherwise the size-scaled cost and the prepare's are charged, and the
    /// kernel starts the stream.
    pub(crate) fn open_host_set(
        &self,
        sp: &SrfPlan,
        env: &EvalEnv,
        m: &mut Meter,
    ) -> Result<HostSetRun> {
        let e = &sp.args[0];
        let RExpr::HostFunc {
            args,
            strict,
            coll,
            generic,
            info,
            ..
        } = e
        else {
            unreachable!("a host set-returning relation's argument is its call node")
        };
        let f = Arc::clone(host_func_arc(env.exec.session.env.functions(), e));
        let mut run = HostSetRun {
            f,
            rows: None,
            done: false,
        };
        m.checkpoint()?;
        let mut vals = Vec::with_capacity(args.len());
        let mut any_null = false;
        for a in args {
            let v = a.eval(&[], env, m)?;
            any_null |= matches!(v, Value::Null);
            vals.push(v);
        }
        if any_null && *strict {
            run.done = true;
            return Ok(run);
        }
        let f = Arc::clone(&run.f);
        f.charge_size(m, &vals)?;
        if let Some(p) = info.as_deref().and_then(|i| i.prep.as_deref()) {
            p.settle(m)?;
        }
        let arg_types = generic
            .as_deref()
            .map_or(f.arg_types.as_slice(), |g| &g.args);
        let vals: Vec<Value> = vals
            .into_iter()
            .enumerate()
            .map(|(i, v)| match arg_types.get(i) {
                Some(t) => coerce_sig_arg(t, v),
                None => v,
            })
            .collect();
        let Kernel::Set(kernel) = &f.kernel else {
            unreachable!("a set-returning function's kernel")
        };
        let started = {
            let call = HostCallView::of(&f, info.as_deref());
            let mut ctx = HostContext::for_func(
                &f,
                Some(env.exec),
                Some(env.rng),
                Some(m),
                coll.as_deref(),
                call,
            );
            let out = kernel(&mut ctx, &vals);
            match (out, ctx.unreported()) {
                (Ok(rows), Some(e)) => {
                    if let Some(mut rows) = rows {
                        rows.close();
                    }
                    Err(e)
                }
                (out, _) => out,
            }
        };
        match started? {
            None => run.done = true,
            Some(rows) => {
                run.rows = Some(rows);
                if let Err(e) = m.poll() {
                    run.close();
                    return Err(e);
                }
            }
        }
        Ok(run)
    }

    /// A set-returning call's every row, for a plan that buffers its relations (a join, a sort, an
    /// aggregate): each row is admitted to the query's memory as it is pulled (memory.md §5.1).
    pub(crate) fn host_set_rows(
        &self,
        sp: &SrfPlan,
        env: &EvalEnv,
        m: &mut Meter,
        mask: &[bool],
    ) -> Result<Vec<Row>> {
        let mut run = self.open_host_set(sp, env, m)?;
        let mut out = Vec::new();
        while let Some(row) = run.next(sp, env, m)? {
            m.admit_row_masked(&row, mask)?;
            out.push(row);
        }
        Ok(out)
    }

    /// Start a plan's streamed set-returning host call ([`host_set_stream_eligible`]) and return an
    /// emitter that pulls its rows lazily (streaming.md §4): each pulled row is filtered and, past
    /// the OFFSET, emitted — charged row_produced and projected by the emitter's drive — so a LIMIT,
    /// or a Query consumer that stops, never asks the kernel for a row it does not use. Under full
    /// drain the rows and the cost are the buffered path's (`materialize_rel_rows`), which a join or
    /// sort over the call takes.
    pub(crate) fn exec_host_set_stream(
        &self,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Emitter> {
        let start = meter.accrued;
        let srf = plan.rels[0].srf.as_ref().expect("a set-returning relation");
        let run = self.open_host_set(srf, env, meter)?;
        let stream = HostSetStream {
            run,
            offset: plan.offset.unwrap_or(0),
            skipped: 0,
            gen_work: meter.accrued - start,
            filter_work: 0,
            closed: false,
        };
        let remaining = match plan.limit {
            Some(l) => l.max(0) as usize,
            None => usize::MAX,
        };
        Ok(Emitter::HostSet {
            stream: Box::new(stream),
            remaining,
        })
    }
}

impl Engine {
    /// Drain a streamed set-returning call's emission eagerly (the materialized drive): up to
    /// `remaining` rows, each charged `row_produced` and projected, as the lazy drive emits them
    /// (streaming.md §6). An eligible host call in the projection reads the stream ahead into a
    /// window and replays it row by row (extensibility.md §4.2.1).
    pub(crate) fn drain_host_set(
        &self,
        stream: &mut HostSetStream,
        remaining: usize,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Vec<Row>> {
        let mut ahead = ReadAhead::for_site(None, &plan.projections, self.host_registry());
        let mut out = Vec::new();
        let mut k = 0usize;
        while k < remaining {
            let pulled;
            let (row, at): (&Row, Option<(&ReadAhead, usize)>) = match &mut ahead {
                Some(ra) => {
                    let cap =
                        read_ahead_cap(meter, COSTS.row_produced, Some(window_left(remaining, k)));
                    let Some(i) = ra.next_owned(|| cap, || stream.next(plan, env, meter))? else {
                        break;
                    };
                    let ra: &ReadAhead = ra;
                    (&ra.rows[i], Some((ra, i)))
                }
                None => {
                    let Some(r) = stream.next(plan, env, meter)? else {
                        break;
                    };
                    pulled = r;
                    (&pulled, None)
                }
            };
            k += 1;
            meter.checkpoint()?; // enforce the cost ceiling per produced row (CLAUDE.md §13)
            meter.charge(COSTS.row_produced);
            let penv = match at {
                Some((ra, i)) => {
                    if let Some(b) = &ra.project {
                        ra.set_row(b, i, env, meter);
                    }
                    EvalEnv {
                        host_batch: ra.project.as_ref(),
                        ..*env
                    }
                }
                None => EvalEnv { ..*env },
            };
            let mut o = Vec::with_capacity(plan.projections.len());
            for p in &plan.projections {
                o.push(p.eval(row, &penv, meter)?);
            }
            meter.admit_row(&o)?; // the buffered result collector (memory.md §5.1)
            out.push(o);
        }
        Ok(out)
    }
}

/// The rows a streamed emission may still emit, as a read-ahead window's bound.
pub(crate) fn window_left(remaining: usize, emitted: usize) -> i64 {
    (remaining - emitted).min(i64::MAX as usize) as i64
}

/// The function a host call node calls, as its shared entry: a definition's own, or the registry's.
fn host_func_arc<'a>(reg: &'a ExtensionRegistry, e: &'a RExpr) -> &'a Arc<HostFunction> {
    match e {
        RExpr::HostFunc { def: Some(d), .. } => d,
        RExpr::HostFunc { id, .. } => reg.function_arc(*id),
        _ => unreachable!("a host call node"),
    }
}

/// [`resolve_host_function_call`] over the set-returning functions of the call's name; `None` when
/// none takes the call.
#[inline(never)]
fn resolve_host_set_call(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    params: &mut ParamTypes,
) -> Result<Option<(RExpr, ResolvedType)>> {
    let registry = host_registry(scope);
    let forms = call_forms_of(
        registry,
        name,
        args.len(),
        arg_names,
        false,
        FuncKind::SetReturning,
    );
    if forms.is_empty() {
        return Ok(None);
    }
    let agg = &mut AggCtx::Forbidden;
    let mut rargs = Vec::with_capacity(args.len());
    let mut tys = Vec::with_capacity(args.len());
    for a in args {
        let (r, t) = resolve_arg(scope, a, None, agg, params)?;
        rargs.push(r);
        tys.push(t);
    }
    let sig_of = |k: usize| forms[k].arg_types.as_ref();
    if let Some(k) = host_exact_sig_match(&sig_of, &form_indexes(&forms), &tys) {
        return finish_host_call(scope, name, &forms[k], rargs, None, false, params).map(Some);
    }
    if let Some(r) = resolve_coerced_call_with(
        scope, name, args, &forms, false, false, &mut rargs, &tys, agg, params,
    )? {
        return Ok(Some(r));
    }
    if let Some(literals) = bare_string_literals(args) {
        return resolve_host_literal_call(
            scope, name, args, &forms, rargs, &tys, &literals, false, agg, params,
        );
    }
    Ok(None)
}

/// One call of a set-returning host function: its kernel's row stream, pulled a row at a time under
/// the call's context. Dropping it closes the stream.
pub(crate) struct HostSetRun {
    f: Arc<HostFunction>,
    rows: Option<Box<dyn HostRows>>,
    done: bool,
}

impl HostSetRun {
    /// Pull the stream's next row: the statement's cancellation and ceilings are checked before the
    /// kernel is asked for it, the row charges generated_row and the function's declared cost
    /// (guarded), and its values are checked against the columns (22000 for a wrong count or type,
    /// 22003 for an integer outside its column's width). The stream is closed when it ends or fails.
    pub(crate) fn next(
        &mut self,
        sp: &SrfPlan,
        env: &EvalEnv,
        m: &mut Meter,
    ) -> Result<Option<Row>> {
        if self.done {
            return Ok(None);
        }
        let out = self.pull(sp, env, m);
        if !matches!(out, Ok(Some(_))) {
            self.close();
        }
        out
    }

    fn pull(&mut self, sp: &SrfPlan, env: &EvalEnv, m: &mut Meter) -> Result<Option<Row>> {
        m.checkpoint()?;
        let RExpr::HostFunc { coll, info, .. } = &sp.args[0] else {
            unreachable!("a host set-returning relation's argument is its call node")
        };
        let f: &HostFunction = &self.f;
        let rows = self.rows.as_mut().expect("an open stream");
        let vals = {
            let call = HostCallView::of(f, info.as_deref());
            let mut ctx = HostContext::for_func(
                f,
                Some(env.exec),
                Some(env.rng),
                Some(m),
                coll.as_deref(),
                call,
            );
            let out = rows.next(&mut ctx);
            match (out, ctx.unreported()) {
                (Ok(_), Some(e)) => Err(e),
                (out, _) => out,
            }
        }?;
        let Some(vals) = vals else {
            return Ok(None);
        };
        m.charge(COSTS.generated_row.saturating_add(f.cost));
        m.guard()?;
        let cols = &sp
            .host
            .as_ref()
            .expect("a host set-returning relation")
            .cols;
        if vals.len() != cols.len() {
            return Err(EngineError::new(
                SqlState::DataException,
                format!(
                    "host function {} returned a row of {} values; its result has {} columns",
                    f.name,
                    vals.len(),
                    cols.len()
                ),
            ));
        }
        let mut row = Vec::with_capacity(vals.len());
        for (v, t) in vals.into_iter().zip(cols) {
            row.push(check_generic_result(f, v, t)?);
        }
        Ok(Some(row))
    }

    /// Close the kernel's stream, once.
    pub(crate) fn close(&mut self) {
        self.done = true;
        if let Some(mut rows) = self.rows.take() {
            rows.close();
        }
    }
}

impl Drop for HostSetRun {
    fn drop(&mut self) {
        self.close();
    }
}

/// Whether a plan streams its set-returning host call ([`Engine::exec_host_set_stream`]): one
/// relation, the call, and nothing that needs all its rows — no join, aggregate, window, ORDER BY
/// or DISTINCT. A LIMIT then stops pulling the kernel once it is filled.
pub(crate) fn host_set_stream_eligible(plan: &SelectPlan) -> bool {
    plan.rels.len() == 1
        && plan.rels[0]
            .srf
            .as_ref()
            .is_some_and(|s| s.kind == SrfKind::Host)
        && plan.joins.is_empty()
        && !plan.is_agg
        && !plan.has_window
        && plan.order.is_empty()
        && plan.order_exprs.is_empty()
        && !plan.distinct
        && plan.distinct_on == 0
}

/// [`Engine::exec_host_set_stream`]'s pull iterator: the call's rows through the WHERE and past the
/// OFFSET.
pub(crate) struct HostSetStream {
    run: HostSetRun,
    offset: i64,
    skipped: i64,
    /// The call's and the WHERE's work, which EXPLAIN ANALYZE attributes to the SRF and Filter nodes
    /// when the stream closes.
    gen_work: i64,
    filter_work: i64,
    closed: bool,
}

impl HostSetStream {
    /// The next row that passes the WHERE past the OFFSET, `None` when the call is done.
    pub(crate) fn next(
        &mut self,
        plan: &SelectPlan,
        env: &EvalEnv,
        m: &mut Meter,
    ) -> Result<Option<Row>> {
        let srf = plan.rels[0].srf.as_ref().expect("a set-returning relation");
        loop {
            let before = m.accrued;
            let row = self.run.next(srf, env, m);
            self.gen_work += m.accrued - before;
            let Some(row) = row? else {
                return Ok(None);
            };
            if let Some(filter) = plan.filter.get() {
                let before = m.accrued;
                let keep = filter.eval_filter(&row, env, m);
                self.filter_work += m.accrued - before;
                match keep {
                    Err(e) => {
                        self.run.close();
                        return Err(e);
                    }
                    Ok(false) => continue,
                    Ok(true) => {}
                }
            }
            if self.skipped < self.offset {
                self.skipped += 1;
                continue;
            }
            return Ok(Some(row));
        }
    }

    /// Close the stream, recording its work on the running EXPLAIN ANALYZE profile (once).
    pub(crate) fn close(&mut self, db: &Engine, plan: &SelectPlan) {
        self.run.close();
        if self.closed {
            return;
        }
        self.closed = true;
        let mut actual = db.explain_actual.borrow_mut();
        let Some(profile) = actual.as_mut() else {
            return;
        };
        let root = super::explain_exec::select_actual_root_node(plan);
        let node = super::explain_exec::select_actual_rel_node(&plan.rels[0]);
        if root != node {
            profile.record(node, self.gen_work);
        }
        if plan.filter.get().is_some() && root != "Filter" {
            profile.record_parent("Filter".to_string(), self.gen_work + self.filter_work);
        }
    }
}
