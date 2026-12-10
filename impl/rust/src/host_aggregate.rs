// Host aggregates (spec/design/extensibility.md §4.2.3, layout-classes.md §7.5 / §13.6 step 6b): a
// host registers PostgreSQL's CREATE AGGREGATE with a strict transition function — a state type, an
// optional initial state, a step and an optional final — and SQL calls it wherever a built-in
// aggregate may be called. The state is a SQL value, so a host aggregate is one more accumulator
// (`Acc::Host`) to every aggregation lane; it is never persisted. Mirrors impl/go host_aggregate.go.

use std::sync::Arc;

use crate::cost::Meter;
use crate::error::{EngineError, Result, SqlState};
use crate::executor::{FuncKind, HostContext};
use crate::extension::{Lane, LaneError, LaneForm};
use crate::host_type::{DeclaredType, HostEntry, SigType};
use crate::types::ScalarType;
use crate::value::Value;

/// A host aggregate's **row step** (extensibility.md §4.2.3): folds one row into the state and
/// returns the new state. The first parameter is the call's context ([`HostContext`]); an aggregate
/// declares no volatility, so it may charge, reserve and check cancellation but reads no session
/// input. `state` is never NULL; `args` holds one value per declared argument,
/// already converted to the declared types and never NULL (a row with a NULL argument is skipped
/// without a call, as PostgreSQL skips it for a strict transition function). Returning NULL makes
/// the state NULL for the rest of the group: no later row is stepped. An error fails the statement.
/// The context and both slices are the engine's, valid only during the call.
pub type HostAggregateStep =
    Box<dyn Fn(&mut HostContext<'_>, &Value, &[Value]) -> Result<Value> + Send + Sync>;

/// A host aggregate's **lane step**: folds a run of rows into the state, in row order, and returns
/// the state after the last. The first parameter is the call's context, as for
/// [`HostAggregateStep`]. `args` holds one [`Lane`] per declared argument, each with the same
/// row count `n ≥ 1` and no NULL. Folding a run in one call or in several must give the same state;
/// the engine currently passes runs of one row. Returning NULL ends the fold, as a row step's NULL
/// does. To fail at row `i`, return `Err(LaneError::new(i, error))`: the statement fails at that
/// row (an [`EngineError`] converted with `?` fails at the run's first row).
pub type HostAggregateLaneStep = Box<
    dyn Fn(&mut HostContext<'_>, &Value, &[Lane<'_>]) -> std::result::Result<Value, LaneError>
        + Send
        + Sync,
>;

/// A host aggregate's **final** function: the result from the final state, which is never NULL (a
/// NULL state gives a NULL result without a call). The first parameter is the call's context, as for
/// [`HostAggregateStep`]. An error fails the statement.
pub type HostAggregateFinal =
    Box<dyn Fn(&mut HostContext<'_>, &Value) -> Result<Value> + Send + Sync>;

/// The step a host registered.
enum Step {
    Row(HostAggregateStep),
    Lane(HostAggregateLaneStep),
}

/// An aggregate function written in Rust that SQL can call, as PostgreSQL's `CREATE AGGREGATE` with
/// a strict transition function declares one (extensibility.md §4.2.3). Create one with
/// [`new`](Self::new) or [`lanes`](Self::lanes), adjust it with the builder methods, and register it
/// with [`EnvironmentBuilder::register_aggregate`](crate::EnvironmentBuilder::register_aggregate).
/// Like a host function, a host aggregate lives in the [`Environment`](crate::Environment), not in
/// the database file.
///
/// A group folds as PostgreSQL folds a strict transition function: a row with any NULL argument is
/// skipped; without an initial state, the first row that passes becomes the state without a step;
/// every later row's step replaces the state, until a step returns NULL, which keeps the state NULL
/// for the rest of the group. The result is NULL for a NULL state, otherwise the final function of
/// the state, or the state itself when there is no final function. A group with no passing row ends
/// in the initial state.
///
/// Argument, state and result types are named as a [`HostFunction`](crate::HostFunction)'s. A host
/// aggregate may share a built-in aggregate's name (`sum` over a host type); when both have the same
/// argument types, the built-in is called. It may not share any other function's name.
pub struct HostAggregate {
    pub(crate) name: String,
    declared_args: Vec<DeclaredType>,
    declared_state: DeclaredType,
    declared_result: DeclaredType,
    step: Step,
    final_fn: Option<HostAggregateFinal>,
    initial: Option<Value>,
    pub(crate) order_dependent: bool,
    pub(crate) cost: i64,
    pub(crate) component_id: Option<String>,
    /// The resolved argument, state and result types, filled at registration.
    pub(crate) arg_types: Vec<SigType>,
    pub(crate) state: SigType,
    pub(crate) result: SigType,
    /// A lane step's argument lane forms, fixed at registration; empty otherwise.
    lane_args: Vec<LaneForm>,
    /// The database's aggregate definition this entry binds (executor/opdef.rs), `None` for a
    /// preloaded one: its step and final call the functions the definition names.
    pub(crate) def: Option<Arc<crate::executor::AggDef>>,
    /// A database aggregate's argument and result types (a database type, an array or a range has
    /// no signature type: `arg_types` and `result` hold the placeholder there); `None` otherwise.
    pub(crate) arg_rts: Option<Vec<crate::executor::ResolvedType>>,
    pub(crate) result_rt: Option<crate::executor::ResolvedType>,
}

impl HostAggregate {
    /// A host aggregate named `name` over arguments of `arg_types`, keeping a state of `state` and
    /// returning `result`, folding each row with the row step `step`. It starts with no initial
    /// state, no final function, cost 1, not order-dependent and no component identity.
    pub fn new<A: Into<DeclaredType>>(
        name: impl Into<String>,
        arg_types: Vec<A>,
        state: impl Into<DeclaredType>,
        result: impl Into<DeclaredType>,
        step: HostAggregateStep,
    ) -> Self {
        HostAggregate::with_step(
            name,
            arg_types,
            state.into(),
            result.into(),
            Step::Row(step),
        )
    }

    /// Like [`new`](Self::new), with a lane step that reads its arguments as typed columns. Every
    /// argument must be of a type with a lane form ([`Lane`]); registering one over an `interval`,
    /// `decimal` or `jsonb` argument is `22023`.
    pub fn lanes<A: Into<DeclaredType>>(
        name: impl Into<String>,
        arg_types: Vec<A>,
        state: impl Into<DeclaredType>,
        result: impl Into<DeclaredType>,
        step: HostAggregateLaneStep,
    ) -> Self {
        HostAggregate::with_step(
            name,
            arg_types,
            state.into(),
            result.into(),
            Step::Lane(step),
        )
    }

    fn with_step<A: Into<DeclaredType>>(
        name: impl Into<String>,
        arg_types: Vec<A>,
        state: DeclaredType,
        result: DeclaredType,
        step: Step,
    ) -> Self {
        HostAggregate {
            name: name.into(),
            declared_args: arg_types.into_iter().map(Into::into).collect(),
            declared_state: state,
            declared_result: result,
            step,
            final_fn: None,
            initial: None,
            order_dependent: false,
            cost: 1,
            component_id: None,
            arg_types: Vec::new(),
            state: SigType::Scalar(ScalarType::Text),
            result: SigType::Scalar(ScalarType::Text),
            lane_args: Vec::new(),
            def: None,
            arg_rts: None,
            result_rt: None,
        }
    }

    /// A database's aggregate definition bound to its functions (executor/opdef.rs): its step and
    /// final call them, `cost` is charged per step, and the types are already resolved.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn for_definition(
        def: Arc<crate::executor::AggDef>,
        arg_types: Vec<SigType>,
        arg_rts: Vec<crate::executor::ResolvedType>,
        state: SigType,
        result: SigType,
        result_rt: crate::executor::ResolvedType,
        cost: i64,
        step: HostAggregateStep,
        final_fn: Option<HostAggregateFinal>,
        initial: Option<Value>,
    ) -> Self {
        let mut a = HostAggregate::with_step(
            def.name.clone(),
            Vec::<DeclaredType>::new(),
            DeclaredType::Scalar(ScalarType::Text),
            DeclaredType::Scalar(ScalarType::Text),
            Step::Row(step),
        );
        a.final_fn = final_fn;
        a.initial = initial;
        a.cost = cost;
        a.arg_types = arg_types;
        a.state = state;
        a.result = result;
        a.def = Some(def);
        a.arg_rts = Some(arg_rts);
        a.result_rt = Some(result_rt);
        a
    }

    /// The aggregate's result type.
    pub(crate) fn result_type(
        &self,
        registry: &crate::extension::ExtensionRegistry,
    ) -> crate::executor::ResolvedType {
        match &self.result_rt {
            Some(t) => t.clone(),
            None => crate::executor::sig_resolved(registry, &self.result),
        }
    }

    /// The aggregate's argument types.
    pub(crate) fn arg_resolved(
        &self,
        registry: &crate::extension::ExtensionRegistry,
    ) -> Vec<crate::executor::ResolvedType> {
        match &self.arg_rts {
            Some(t) => t.clone(),
            None => self
                .arg_types
                .iter()
                .map(|t| crate::executor::sig_resolved(registry, t))
                .collect(),
        }
    }

    /// Set the initial state, a non-NULL value of the state type. Without one, a group's first row
    /// that passes becomes its state, so the first argument must then be of the state type.
    pub fn initial(mut self, v: Value) -> Self {
        self.initial = Some(v);
        self
    }

    /// Set the final function, which turns the final state into the result. Without one, the result
    /// is the state, and the state type must be the result type.
    pub fn final_fn(mut self, f: HostAggregateFinal) -> Self {
        self.final_fn = Some(f);
        self
    }

    /// Declare that the result depends on the order rows reach the step. It is recorded, so no
    /// later engine change may reorder such an aggregate's rows; an `ORDER BY` inside the call fixes
    /// the order.
    pub fn order_dependent(mut self) -> Self {
        self.order_dependent = true;
        self
    }

    /// Set the cost charged to the statement's execution-cost meter for each row passed to the step
    /// (default 1). A negative cost is `22023` at registration.
    pub fn cost(mut self, c: i64) -> Self {
        self.cost = c;
        self
    }

    /// Set the component identity, a stable string naming the aggregate's implementation
    /// independently of its SQL name. Recorded only: an aggregate is never part of a persisted
    /// expression. The empty identity is reserved for jed's own registrations: registering it is
    /// `22023`.
    pub fn component_id(mut self, id: impl Into<String>) -> Self {
        self.component_id = Some(id.into());
        self
    }
}

impl crate::extension::ExtensionRegistry {
    /// Register a host aggregate (extensibility.md §4.2.3): `42704` for an unknown argument, state or
    /// result type; `22023` for a negative cost, no argument types, a lane step over a type with no
    /// lane form, no final function when the state type is not the result type, no initial state
    /// when the first argument type is not the state type, an initial state that is NULL or not
    /// of the state type, or an empty component identity (reserved for jed's own registrations);
    /// `42723` for a name and argument types already a host aggregate's, or a name a built-in or
    /// host function of another kind (a scalar, set-returning or window function, or an ordered-set
    /// aggregate) has.
    pub(crate) fn register_aggregate(&mut self, mut a: HostAggregate) -> Result<()> {
        self.resolve_host_aggregate(&mut a)?;
        let dup = |msg: String| Err(EngineError::new(SqlState::DuplicateFunction, msg));
        self.check_name_kind("host aggregate", &a.name, FuncKind::Aggregate)?;
        if self
            .aggregates
            .iter()
            .any(|g| g.name == a.name && g.arg_types == a.arg_types)
        {
            return dup(format!(
                "host aggregate {} already registered with this signature",
                a.name
            ));
        }
        self.aggregates.push(Arc::new(a));
        Ok(())
    }

    /// Validate a host aggregate and resolve its type names (the registration half before the name
    /// checks).
    fn resolve_host_aggregate(&self, a: &mut HostAggregate) -> Result<()> {
        let name = a.name.clone();
        let refuse = |msg: &str| {
            Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!("host aggregate {name}: {msg}"),
            ))
        };
        if a.cost < 0 {
            return refuse("cost must be non-negative");
        }
        check_component_id("host aggregate", &a.name, a.component_id.as_deref())?;
        if a.declared_args.is_empty() {
            return refuse("an aggregate takes at least one argument");
        }
        let unknown = |what: &str, d: &DeclaredType| {
            EngineError::new(
                SqlState::UndefinedObject,
                format!(
                    "host aggregate {name}: unknown {what} type {}",
                    declared_name(d)
                ),
            )
        };
        let mut arg_types = Vec::with_capacity(a.declared_args.len());
        for d in &a.declared_args {
            arg_types.push(self.hosts.declared(d).map_err(|_| unknown("argument", d))?);
        }
        let state = self
            .hosts
            .declared(&a.declared_state)
            .map_err(|_| unknown("state", &a.declared_state))?;
        let result = self
            .hosts
            .declared(&a.declared_result)
            .map_err(|_| unknown("result", &a.declared_result))?;
        if matches!(a.step, Step::Lane(_)) {
            let mut forms = Vec::with_capacity(arg_types.len());
            for t in &arg_types {
                match crate::extension::lane_form_of(t, &self.hosts) {
                    Some(f) => forms.push(f),
                    None => {
                        return refuse(&format!(
                            "a lane step cannot take type {}",
                            t.canonical_name()
                        ));
                    }
                }
            }
            a.lane_args = forms;
        }
        if a.final_fn.is_none() && state != result {
            return refuse("without a final function the state type must be the result type");
        }
        if a.initial.is_none() && arg_types[0] != state {
            return refuse(
                "without an initial state the first argument type must be the state type",
            );
        }
        if let Some(v) = a.initial.take() {
            if matches!(v, Value::Null) {
                return refuse("the initial state must not be NULL");
            }
            let entry = self.sig_entry(&state);
            match check_sig_value(v, &state, entry.as_ref(), || {
                EngineError::new(SqlState::DataException, "a value not of the state type")
            }) {
                Ok(v) => a.initial = Some(v),
                Err(_) => {
                    return refuse(&format!(
                        "the initial state is not a value of type {}",
                        state.canonical_name()
                    ));
                }
            }
        }
        a.arg_types = arg_types;
        a.state = state;
        a.result = result;
        Ok(())
    }

    /// The kind of `name` in this registry: a built-in name's (`true`), else the kind of the host
    /// registration that took it first (a host function's or a host aggregate's).
    pub(crate) fn name_kind(&self, name: &str) -> Option<(FuncKind, bool)> {
        if let Some(k) = crate::executor::builtin_func_kind(name) {
            return Some((k, true));
        }
        if self.is_aggregate(name) {
            return Some((FuncKind::Aggregate, false));
        }
        if self.has_function(name) {
            return Some((FuncKind::Scalar, false));
        }
        None
    }

    /// The one-kind-per-name rule at registration (builtin-registration.md D10): `what` (a "host
    /// function" or a "host aggregate") registers a name of kind `want`; `42723` when a built-in or
    /// an earlier host registration fixed the name as another kind.
    pub(crate) fn check_name_kind(&self, what: &str, name: &str, want: FuncKind) -> Result<()> {
        match self.name_kind(name) {
            Some((k, builtin)) if k != want => {
                let origin = if builtin { "a built-in" } else { "a host" };
                Err(EngineError::new(
                    SqlState::DuplicateFunction,
                    format!("{what} {name}: {origin} {} has this name", k.describe()),
                ))
            }
            _ => Ok(()),
        }
    }

    /// Whether a host aggregate of this name is registered — the classification gate beside the
    /// built-in aggregate names ([`is_aggregate_call`](crate::executor::is_aggregate_call)). Free
    /// when none is registered.
    pub(crate) fn is_aggregate(&self, name: &str) -> bool {
        self.aggregates.iter().any(|a| a.name == name)
    }

    /// The ids of every host aggregate with this name and arity, in registration order.
    pub(crate) fn aggregate_overloads(&self, name: &str, arity: usize) -> Vec<usize> {
        self.aggregates
            .iter()
            .enumerate()
            .filter(|(_, a)| a.name == name && a.arg_types.len() == arity)
            .map(|(id, _)| id)
            .collect()
    }

    /// The registered aggregate at `id`.
    pub(crate) fn aggregate(&self, id: usize) -> &Arc<HostAggregate> {
        &self.aggregates[id]
    }

    /// Aggregate `id` bound for one statement: its state and result types' registered entries, and
    /// its initial state bound to the state type's entry.
    pub(crate) fn host_agg_call(&self, id: usize) -> Arc<HostAggCall> {
        let agg = self.aggregates[id].clone();
        let state_entry = self.sig_entry(&agg.state);
        let result_entry = self.sig_entry(&agg.result);
        let initial = match (&agg.initial, &state_entry) {
            (Some(Value::Host(h)), Some(e)) if !Arc::ptr_eq(&h.ty.0, &e.0) => {
                Some(crate::host_type::retag_host(h.clone(), e))
            }
            (v, _) => v.clone(),
        };
        Arc::new(HostAggCall {
            agg,
            state_entry,
            result_entry,
            initial,
        })
    }
}

/// A declared type's name, for a registration message.
fn declared_name(d: &DeclaredType) -> String {
    match d {
        DeclaredType::Scalar(s) => s.canonical_name().to_string(),
        DeclaredType::Named(n) => n.clone(),
    }
}

/// A resolved call's host aggregate (extensibility.md §4.2.3): the registered aggregate with its
/// state and result types' entries as the statement's environment registers them, which the
/// accumulator checks each state and the result against.
pub(crate) struct HostAggCall {
    pub(crate) agg: Arc<HostAggregate>,
    state_entry: Option<HostEntry>,
    result_entry: Option<HostEntry>,
    initial: Option<Value>,
}

impl HostAggCall {
    /// A new group's state: the initial state (started), or none.
    pub(crate) fn fresh(&self) -> (Value, bool) {
        match &self.initial {
            Some(v) => (v.clone(), true),
            None => (Value::Null, false),
        }
    }

    /// Fold one row's arguments (`v`: the argument, or a Row of them for several) into the running
    /// state `(cur, started)` (extensibility.md §4.2.3 "Folding"): a row with a NULL argument is
    /// skipped; without a state yet, the first argument becomes it, uncharged; a NULL state stays
    /// NULL; otherwise the declared cost is charged and guarded, the step is called under a context
    /// on `m`, and its result is checked against the state type.
    pub(crate) fn fold(
        &self,
        cur: &mut Value,
        started: &mut bool,
        v: Value,
        m: &mut Meter,
    ) -> Result<()> {
        let a = &*self.agg;
        let mut one;
        let args: &mut [Value] = if a.arg_types.len() == 1 {
            one = [v];
            &mut one
        } else {
            match v {
                Value::Composite(fields) => {
                    one = [Value::Composite(fields)];
                    let Value::Composite(fields) = &mut one[0] else {
                        unreachable!()
                    };
                    fields.as_mut_slice()
                }
                _ => unreachable!("a multi-argument aggregate's operand is a Row"),
            }
        };
        if args.iter().any(|x| matches!(x, Value::Null)) {
            return Ok(());
        }
        for (slot, x) in a.arg_types.iter().zip(args.iter_mut()) {
            coerce_sig_arg(slot, x);
        }
        if !*started {
            *cur = std::mem::replace(&mut args[0], Value::Null);
            *started = true;
            return Ok(());
        }
        if matches!(cur, Value::Null) {
            return Ok(());
        }
        m.charge(a.cost);
        m.checkpoint()?;
        let next = {
            let mut ctx = HostContext::for_aggregate(&a.name, Some(&mut *m));
            let next = self.call_step(&mut ctx, cur, args)?;
            if let Some(e) = ctx.unreported() {
                return Err(e);
            }
            next
        };
        m.poll()?;
        if a.def.is_some() {
            // A database aggregate's step is its transition function's call, whose result is
            // checked against the function's type, the state type.
            *cur = next;
            return Ok(());
        }
        *cur = check_sig_value(next, &a.state, self.state_entry.as_ref(), || {
            EngineError::new(
                SqlState::DataException,
                format!(
                    "host aggregate {} returned a state not of its declared state type {}",
                    a.name,
                    a.state.canonical_name()
                ),
            )
        })?;
        Ok(())
    }

    /// Run the step over one row: the row step, or the lane step over one-row lanes. A lane step's
    /// [`LaneError`] at row 0 raises its error; any other row breaks the run's shape (`22000`).
    fn call_step(&self, ctx: &mut HostContext<'_>, state: &Value, args: &[Value]) -> Result<Value> {
        let a = &*self.agg;
        match &a.step {
            Step::Row(step) => step(ctx, state, args),
            Step::Lane(step) => crate::extension::with_one_row_lanes(&a.lane_args, args, |lanes| {
                step(ctx, state, lanes)
            })
            .map_err(|LaneError { row, error }| {
                if row == 0 {
                    error
                } else {
                    EngineError::new(
                        SqlState::DataException,
                        format!(
                            "host aggregate {} reported a failure at row {row} of a run of 1 row",
                            a.name
                        ),
                    )
                }
            }),
        }
    }

    /// The aggregate's result from its final state: NULL for a NULL state (no call), else
    /// final(state), called under a context on `m` (`None`: unmetered), checked against the result
    /// type, or the state.
    pub(crate) fn finalize(&self, state: Value, m: Option<&mut Meter>) -> Result<Value> {
        let a = &*self.agg;
        let Some(f) = &a.final_fn else {
            return Ok(state);
        };
        if matches!(state, Value::Null) {
            return Ok(state);
        }
        let mut ctx = HostContext::for_aggregate(&a.name, m);
        let out = f(&mut ctx, &state)?;
        if let Some(e) = ctx.unreported() {
            return Err(e);
        }
        if a.def.is_some() {
            return Ok(out); // checked by the final function's call
        }
        check_sig_value(out, &a.result, self.result_entry.as_ref(), || {
            EngineError::new(
                SqlState::DataException,
                format!(
                    "host aggregate {} returned a value not matching its declared result type {}",
                    a.name,
                    a.result.canonical_name()
                ),
            )
        })
    }
}

/// Convert an argument the coercion pass admitted to its declared type (arg-coercion.md §4), as a
/// host function's argument is: an integer for a `decimal` slot at scale 0, an `f32` for an `f64`
/// one.
fn coerce_sig_arg(slot: &SigType, v: &mut Value) {
    match (slot, &*v) {
        (SigType::Scalar(ScalarType::Decimal), Value::Int(n)) => {
            *v = Value::Decimal(crate::decimal::Decimal::from_i64(*n));
        }
        (SigType::Scalar(ScalarType::Float64), Value::Float32(f)) => {
            *v = Value::Float64(f64::from(*f));
        }
        _ => {}
    }
}

/// Check a value a host kernel returned against declared type `t`, as a host function's result is
/// checked (extensibility.md §4.2): NULL passes; a value of another kind is `mismatch`'s error; an
/// integer outside `t`'s width is `22003`; a host value is bound to `t`'s entry `entry`, which
/// applies its class check.
pub(crate) fn check_sig_value(
    v: Value,
    t: &SigType,
    entry: Option<&HostEntry>,
    mismatch: impl FnOnce() -> EngineError,
) -> Result<Value> {
    match v {
        Value::Null => Ok(v),
        Value::Host(h) => {
            let Some(e) = entry else {
                return Err(mismatch());
            };
            if Arc::ptr_eq(&h.ty.0, &e.0) {
                return Ok(Value::Host(h));
            }
            if h.ty.name != e.name {
                return Err(mismatch());
            }
            crate::host_type::bind_host(Value::Host(h), e)
        }
        v => {
            if !crate::extension::value_matches_result(&v, t) {
                return Err(mismatch());
            }
            if let (Value::Int(x), SigType::Scalar(s)) = (&v, t)
                && !s.in_range(*x)
            {
                return Err(crate::executor::overflow(*s));
            }
            // A json or jsonpath state or result is read through its type's input, as a host
            // function's result is (extensibility.md §4.2).
            crate::executor::read_host_json_value(v, None)
        }
    }
}

/// Reject the reserved empty component identity (builtin-registration.md D5, §3.6 item 3): it is
/// jed's own registrations', so a host's must name one (`22023`, as for a host type).
pub(crate) fn check_component_id(what: &str, name: &str, id: Option<&str>) -> Result<()> {
    if id == Some("") {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!("{what} {name}: component identity must not be empty"),
        ));
    }
    Ok(())
}
