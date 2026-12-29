// Host aggregates (spec/design/extensibility.md §4.2.3, layout-classes.md §7.5 / §13.6 step 6b): a
// host registers PostgreSQL's CREATE AGGREGATE with a strict transition function — a state type, an
// optional initial state, a step and an optional final — and SQL calls it wherever a built-in
// aggregate may be called. The state is a SQL value, so a host aggregate is one more accumulator
// (`Acc::Host`) to every aggregation lane; it is never persisted. Mirrors impl/go host_aggregate.go.

use std::sync::Arc;

use crate::cost::Meter;
use crate::error::{EngineError, Result, SqlState};
use crate::executor::{
    AggSession, FuncKind, GenResultRule, GenSlot, GenericSig, HostCallTypes, HostContext,
    HostInputColl, ResolvedType,
};
use crate::extension::{HostFunction, Lane, LaneError, LaneForm, Volatility};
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

/// An ordered-set aggregate's **final** function (extensibility.md §4.2.11): the result from the
/// final state and the call's direct arguments (see [`HostAggregate::ordered_set`]), one value per
/// declared direct argument, converted to the declared types and evaluated once per group. The
/// first parameter is the call's context, as for [`HostAggregateStep`]. A strict aggregate's final
/// is not called when the state or a direct argument is NULL: the result is then NULL, as
/// PostgreSQL calls no strict final function with a NULL argument. An error fails the statement.
/// The state and the direct arguments are the engine's, valid only during the call.
pub type HostOrderedSetFinal =
    Box<dyn Fn(&mut HostContext<'_>, &Value, &[Value]) -> Result<Value> + Send + Sync>;

/// The step a host registered; `PerCall` for a polymorphic database aggregate, whose step each call
/// builds over its bound types ([`SqlAggBind`]); `Engine` for an aggregate naming an engine
/// aggregate kernel ([`HostAggregate::engine_kernel`]), which a call folds with the engine's own
/// accumulator, never with a step.
enum Step {
    Row(HostAggregateStep),
    Lane(HostAggregateLaneStep),
    PerCall,
    Engine,
}

/// A host aggregate's moving-aggregate implementation as declared (PostgreSQL's MSTYPE, MSFUNC,
/// MINVFUNC, MFINALFUNC and MINITCOND).
struct MovingDecl {
    state: Option<DeclaredType>,
    step: Option<HostAggregateStep>,
    inverse: Option<HostAggregateStep>,
    final_fn: Option<HostAggregateFinal>,
    initial: Option<Value>,
}

/// A polymorphic database aggregate's step, final and initial state over one call's bound types.
pub(crate) struct SqlAggFns {
    pub(crate) step: HostAggregateStep,
    pub(crate) final_fn: Option<HostAggregateFinal>,
    /// An ordered-set aggregate's final, over the state and the direct arguments.
    pub(crate) os_final: Option<HostOrderedSetFinal>,
    pub(crate) initial: Option<Value>,
}

/// Build a polymorphic database aggregate's [`SqlAggFns`] over a call's argument types, state type
/// and result type (executor/opdef.rs).
pub(crate) type SqlAggBind =
    Box<dyn Fn(&[ResolvedType], &ResolvedType, &ResolvedType) -> Result<SqlAggFns> + Send + Sync>;

/// The more volatile of two volatilities.
pub(crate) fn max_volatility(a: Volatility, b: Volatility) -> Volatility {
    let rank = |v: Volatility| match v {
        Volatility::Immutable => 0,
        Volatility::Stable => 1,
        Volatility::Volatile => 2,
    };
    if rank(b) > rank(a) { b } else { a }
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
    /// The tier of the extension-level component the aggregate was registered in
    /// (builtin-registration.md D1); distinct from `component_id`.
    pub(crate) component: usize,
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
    /// [`strict`](Self::strict)`(false)` as declared.
    non_strict: bool,
    /// The session inputs the step and final may read (default immutable: none).
    pub(crate) volatility: Volatility,
    /// The state retains its inputs: each added row's arguments are charged to query memory.
    pub(crate) keeps_inputs: bool,
    moving_decl: Option<MovingDecl>,
    /// PostgreSQL's strictness of the transition and final functions: a preloaded aggregate's
    /// declared one, a database aggregate's functions' own.
    pub(crate) step_strict: bool,
    pub(crate) final_strict: bool,
    /// The moving-aggregate implementation (same arguments and result; its own state, step, final
    /// and initial state), `None` for none. On a moving entry `inverse` is the inverse transition
    /// and `inv_strict` its strictness; `is_moving` marks it (a NULL from its step is 22004).
    pub(crate) moving: Option<Arc<HostAggregate>>,
    inverse: Option<HostAggregateStep>,
    pub(crate) inv_strict: bool,
    pub(crate) is_moving: bool,
    /// A database aggregate's COMBINEFUNC: recorded and checked, never called (jed combines no
    /// partial states, memory.md §6.6.1).
    pub(crate) combine: String,
    /// A generic aggregate's signature as a function's (its slots, and the result or the state as
    /// the rule), `None` for a concrete one.
    pub(crate) gen_sig: Option<GenericSig>,
    pub(crate) gen_state: Option<GenericSig>,
    /// A polymorphic database aggregate's per-call step, final and initial state.
    sql_bind: Option<SqlAggBind>,
    /// An ordered-set aggregate ([`ordered_set`](Self::ordered_set)): its arguments' first
    /// `num_direct` are its direct arguments, the rest its aggregated (`WITHIN GROUP`) ones; the
    /// step folds the aggregated ones in the `WITHIN GROUP` order and `os_final` (`None`: the result
    /// is the state) takes the state and the direct arguments. `hypothetical` marks a
    /// hypothetical-set one (a declaration only).
    pub(crate) ordered_set: bool,
    pub(crate) num_direct: usize,
    pub(crate) hypothetical: bool,
    os_final: Option<HostOrderedSetFinal>,
    /// The engine aggregate kernel named ([`engine_kernel`](Self::engine_kernel)), `None` for a
    /// callback aggregate; `declared` marks the facts a builder method declared
    /// (crate::engine_kernel's `DECL_*` bits), which a kernel's registration must leave undeclared
    /// or restate.
    engine_kernel: Option<String>,
    declared: u8,
    /// The kernel's catalog row and the kernel as a call binds it (its accumulator plan and
    /// result), filled at registration; `None` for a callback aggregate.
    pub(crate) ekernel: Option<&'static crate::kernels_gen::EngineKernelRow>,
    pub(crate) eagg: Option<Box<crate::executor::AggregateKernel>>,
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
            component: 0,
            arg_types: Vec::new(),
            state: SigType::Scalar(ScalarType::Text),
            result: SigType::Scalar(ScalarType::Text),
            lane_args: Vec::new(),
            def: None,
            arg_rts: None,
            result_rt: None,
            non_strict: false,
            volatility: Volatility::Immutable,
            keeps_inputs: false,
            moving_decl: None,
            step_strict: true,
            final_strict: true,
            moving: None,
            inverse: None,
            inv_strict: true,
            is_moving: false,
            combine: String::new(),
            gen_sig: None,
            gen_state: None,
            sql_bind: None,
            ordered_set: false,
            num_direct: 0,
            hypothetical: false,
            os_final: None,
            engine_kernel: None,
            declared: 0,
            ekernel: None,
            eagg: None,
        }
    }

    /// A host aggregate named `name` over arguments of `arg_types`, returning `result`, computed by
    /// the engine aggregate kernel named `kernel` — one [`engine_kernels`](crate::engine_kernels)
    /// lists with `aggregate` set — instead of a step and a final (builtin-registration.md §8 item
    /// 12 (a); extensibility.md §4.2.5): `HostAggregate::engine_kernel("total", vec!["money"],
    /// "decimal", "int64_sum")` sums an int64-class host type as `sum(i64)` does, at the same cost,
    /// with the same errors. A call folds the engine's own accumulator, as a call of the built-in
    /// aggregate does — grouped, with `DISTINCT`, `FILTER` and `ORDER BY`, and as a window aggregate
    /// — and runs no host code. An aggregate over no argument types names a kernel over none
    /// (`star_count`) and is called as `name(*)`.
    ///
    /// Argument and result types are named as [`new`](Self::new)'s, and must meet the kernel's
    /// contract: a type its slot admits, or the polymorphic pseudo-type its slot names
    /// (`anyelement`, `"any"`), whose result the kernel decides per call as the built-in's
    /// (`array_agg`'s `anyarray`). The aggregate's strictness, volatility and retained inputs are
    /// the kernel's; its cost is the kernel's alone. Registering it is `42883` for an unknown
    /// kernel; `0A000` for a kernel not offered to a registration, or a host result type; and
    /// `22023` for a kernel that is not an aggregate kernel, an argument count or type, or a result
    /// type the contract does not admit, a declared fact other than the kernel's, a declared cost,
    /// or a part of a step the kernel replaces (an initial state, a final function, a moving
    /// implementation, an ordered-set declaration). The other rules are
    /// [`register_aggregate`](crate::EnvironmentBuilder::register_aggregate)'s.
    pub fn engine_kernel<A: Into<DeclaredType>>(
        name: impl Into<String>,
        arg_types: Vec<A>,
        result: impl Into<DeclaredType>,
        kernel: impl Into<String>,
    ) -> Self {
        let result = result.into();
        let mut a = HostAggregate::with_step(name, arg_types, result.clone(), result, Step::Engine);
        a.engine_kernel = Some(kernel.into());
        a
    }

    /// An ordered-set aggregate named `name`, PostgreSQL's `CREATE AGGREGATE name (direct ORDER BY
    /// aggregated)` (extensibility.md §4.2.11): SQL calls it as `name(direct…) WITHIN GROUP (ORDER
    /// BY aggregated…)`. Each group's rows are sorted by the `WITHIN GROUP` keys — each key's `ASC`
    /// or `DESC`, `NULLS FIRST` or `LAST` and collation — and folded into the state with `step` in
    /// that order (ties keep the input order), the step seeing the aggregated arguments only; the
    /// direct arguments are evaluated once per group and passed to the final function
    /// ([`ordered_set_final`](Self::ordered_set_final)). The sort buffers the group's rows as an
    /// in-aggregate `ORDER BY` does, charged to query memory and spilled with the group on a
    /// file-backed database. `aggregated` must be non-empty; `direct` may be empty. It has
    /// [`new`](Self::new)'s defaults; it takes no moving implementation (an ordered-set aggregate is
    /// never a window function), no lane step and no [`final_fn`](Self::final_fn).
    pub fn ordered_set<A: Into<DeclaredType>, B: Into<DeclaredType>>(
        name: impl Into<String>,
        direct: Vec<A>,
        aggregated: Vec<B>,
        state: impl Into<DeclaredType>,
        result: impl Into<DeclaredType>,
        step: HostAggregateStep,
    ) -> Self {
        let mut args: Vec<DeclaredType> = direct.into_iter().map(Into::into).collect();
        let num_direct = args.len();
        args.extend(aggregated.into_iter().map(Into::into));
        let mut a =
            HostAggregate::with_step(name, args, state.into(), result.into(), Step::Row(step));
        a.ordered_set = true;
        a.num_direct = num_direct;
        a
    }

    /// Set an ordered-set aggregate's final function, which turns the final state and the call's
    /// direct arguments into the result. Without one the result is the state, and the state type
    /// must be the result type.
    pub fn ordered_set_final(mut self, f: HostOrderedSetFinal) -> Self {
        self.os_final = Some(f);
        self
    }

    /// Declare an ordered-set aggregate hypothetical-set, PostgreSQL's `HYPOTHETICAL`: its last
    /// direct arguments, as many as it has aggregated ones, must be of the aggregated arguments'
    /// types, one by one (the hypothetical row). As in PostgreSQL it changes how the declaration is
    /// checked, not how the aggregate runs: the hypothetical row reaches the final function as its
    /// direct arguments and is not inserted into the sorted rows the step sees.
    pub fn hypothetical(mut self) -> Self {
        self.hypothetical = true;
        self
    }

    /// Mark a database aggregate definition's entry ordered-set (executor/opdef.rs).
    pub(crate) fn set_ordered_set(
        &mut self,
        ordered_set: bool,
        num_direct: usize,
        hypothetical: bool,
        os_final: Option<HostOrderedSetFinal>,
    ) {
        self.ordered_set = ordered_set;
        self.num_direct = num_direct;
        self.hypothetical = hypothetical;
        self.os_final = os_final;
    }

    /// The aggregate's function kind (D10): an ordered-set aggregate's, or a plain aggregate's.
    pub(crate) fn kind(&self) -> FuncKind {
        if self.ordered_set {
            FuncKind::OrderedSet
        } else {
            FuncKind::Aggregate
        }
    }

    /// Only a scalar and a plain aggregate can share a host name, and only when argument
    /// count alone distinguishes them, including calls with defaults or a variadic tail.
    pub(crate) fn conflicts_with(&self, f: &HostFunction) -> bool {
        self.ordered_set || !f.scalar() || f.takes_arg_count(self.arg_types.len())
    }

    /// How many aggregated arguments the step takes: every argument, or an ordered-set aggregate's
    /// after its direct ones.
    pub(crate) fn aggregated_count(&self) -> usize {
        self.arg_types.len() - self.num_direct
    }

    /// A polymorphic database aggregate (executor/opdef.rs): its argument slots and state and result
    /// rules make the call's types, and `bind` its step, final and initial state over them.
    pub(crate) fn for_generic_definition(
        def: Arc<crate::executor::AggDef>,
        gen_sig: GenericSig,
        gen_state: GenericSig,
        cost: i64,
        bind: SqlAggBind,
    ) -> Self {
        let mut a = HostAggregate::with_step(
            def.name.clone(),
            Vec::<DeclaredType>::new(),
            DeclaredType::Scalar(ScalarType::Text),
            DeclaredType::Scalar(ScalarType::Text),
            Step::PerCall,
        );
        a.arg_types = generic_arg_types(&gen_sig.slots);
        a.state = crate::executor::no_sig();
        a.result = crate::executor::no_sig();
        a.cost = cost;
        a.def = Some(def);
        a.gen_sig = Some(gen_sig);
        a.gen_state = Some(gen_state);
        a.sql_bind = Some(bind);
        a
    }

    /// Make this entry a moving implementation, its inverse transition `inverse` of strictness
    /// `strict`.
    pub(crate) fn set_inverse(&mut self, inverse: HostAggregateStep, strict: bool) {
        self.inverse = Some(inverse);
        self.inv_strict = strict;
        self.is_moving = true;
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

    /// Declare whether the aggregate folds as PostgreSQL's strict transition function does (the
    /// default, `true`). A non-strict aggregate's step is called for every row, with its NULL
    /// arguments and a NULL state; without an initial state the state starts NULL (no first row is
    /// adopted), and a step returning NULL leaves a NULL state the next step receives. Its final
    /// function is called for every group, a NULL state included; without one a NULL state is a
    /// NULL result. Under DISTINCT a non-strict aggregate folds one NULL argument, as array_agg
    /// does. The declaration covers the moving-aggregate implementation too (PostgreSQL requires
    /// its forward and inverse functions' strictness to match).
    pub fn strict(mut self, strict: bool) -> Self {
        self.non_strict = !strict;
        self.declared |= crate::engine_kernel::DECL_STRICT;
        self
    }

    /// Set the session inputs the step and final functions may read through their
    /// [`HostContext`] (default [`Volatility::Immutable`]: none). A stable aggregate reads the input
    /// collation (the collation its text arguments derive), the session time zone and the
    /// transaction clock; a volatile one also the random source. As in PostgreSQL, an aggregate is
    /// never evaluated at plan time, so the volatility only gates what its functions read — except
    /// that an aggregate whose arguments call a volatile function never uses its moving-aggregate
    /// implementation.
    pub fn volatility(mut self, v: Volatility) -> Self {
        self.volatility = v;
        self.declared |= crate::engine_kernel::DECL_VOLATILITY;
        self
    }

    /// Declare that the aggregate's state retains its inputs (a collection, as array_agg and
    /// string_agg keep theirs). Each row stepped into a group then reserves its arguments' size
    /// against the statement's query-memory limit, as array_agg's value does, until the group is
    /// finalized or, in a moving window frame, the row leaves the frame (memory.md §6.3). An
    /// aggregate whose state stays small declares nothing.
    pub fn keeps_inputs(mut self) -> Self {
        self.keeps_inputs = true;
        self.declared |= crate::engine_kernel::DECL_KEEPS_INPUTS;
        self
    }

    fn moving_decl(&mut self) -> &mut MovingDecl {
        self.moving_decl.get_or_insert_with(|| MovingDecl {
            state: None,
            step: None,
            inverse: None,
            final_fn: None,
            initial: None,
        })
    }

    /// Declare the aggregate's moving-aggregate implementation: PostgreSQL's MSTYPE, MSFUNC and
    /// MINVFUNC. A window aggregate over a frame whose start is not UNBOUNDED PRECEDING folds with
    /// `step` from the moving state, and as the frame's start advances, removes each row leaving it
    /// with `inverse`, which must undo exactly what `step` did for that row: the result is the one a
    /// recompute over the frame gives. `step` must not return NULL (SQLSTATE `22004`); `inverse`
    /// returns NULL to say it cannot remove that row, and the frame is then refolded with `step`.
    /// The last row of a frame is never removed with `inverse`: the moving state restarts instead.
    /// Without [`moving_final`](Self::moving_final) the moving state is the result, so `state` must
    /// then be the result type. Strictness is the aggregate's own ([`strict`](Self::strict)).
    pub fn moving(
        mut self,
        state: impl Into<DeclaredType>,
        step: HostAggregateStep,
        inverse: HostAggregateStep,
    ) -> Self {
        let m = self.moving_decl();
        m.state = Some(state.into());
        m.step = Some(step);
        m.inverse = Some(inverse);
        self
    }

    /// Set the moving implementation's initial state (PostgreSQL's MINITCOND), a non-NULL value of
    /// its state type. It needs [`moving`](Self::moving).
    pub fn moving_initial(mut self, v: Value) -> Self {
        self.moving_decl().initial = Some(v);
        self
    }

    /// Set the moving implementation's final function (PostgreSQL's MFINALFUNC), which must return
    /// the aggregate's result type. It needs [`moving`](Self::moving).
    pub fn moving_final(mut self, f: HostAggregateFinal) -> Self {
        self.moving_decl().final_fn = Some(f);
        self
    }

    /// Set the initial state, a non-NULL value of the state type. Without one, a strict
    /// aggregate's first row that passes becomes its state, so its first argument must then be of
    /// the state type; a non-strict one starts from a NULL state.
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
        self.declared |= crate::engine_kernel::DECL_COST;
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
    /// Register a host aggregate (extensibility.md §4.2.3). An aggregate of no argument types is
    /// called as `name(*)`, as `count(*)` is; argument types may be polymorphic, as a host
    /// function's are, and the state and result types then polymorphic too, read back from the
    /// call's binding. `42704` for an unknown argument, state or result type; `42P13` for a
    /// polymorphic state or result type no polymorphic argument determines; `22023` for a negative
    /// cost, a lane step over no arguments, a polymorphic argument or a type with no lane form, no
    /// final function when the state type is not the result type, no initial state for a strict
    /// aggregate when the first argument type is not the state type (or it has no arguments), an
    /// initial state that is NULL or not of the state type, an incomplete or inconsistent moving
    /// implementation, or an empty component identity (reserved for jed's own registrations);
    /// `42723` for a duplicate aggregate signature or a conflicting function kind (D10).
    pub(crate) fn register_aggregate(&mut self, mut a: HostAggregate) -> Result<()> {
        self.resolve_host_aggregate(&mut a)?;
        self.check_builtin_name_kind("host aggregate", &a.name, a.kind())?;
        for &id in self.aggregates_named(&a.name) {
            let other = &self.aggregates[id];
            if other.kind() != a.kind() {
                return Err(host_kind_conflict("host aggregate", &a.name, other.kind()));
            }
            if same_agg_sig(other, &a) {
                return Err(EngineError::new(
                    SqlState::DuplicateFunction,
                    format!(
                        "host aggregate {} already registered with this signature",
                        a.name
                    ),
                ));
            }
        }
        for &id in self.functions_named(&a.name) {
            let f = &self.functions[id];
            if a.conflicts_with(f) {
                return Err(host_kind_conflict("host aggregate", &a.name, f.func_kind()));
            }
        }
        a.component = self.hosts.note_component();
        self.push_aggregate(Arc::new(a));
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
        if let Some(kernel) = a.engine_kernel.clone() {
            return self.resolve_engine_aggregate(a, &kernel);
        }
        self.check_ordered_set_shape(a)?;
        if let Some((gen_sig, gen_state)) = self.resolve_aggregate_signature(a)? {
            return self.resolve_generic_aggregate(a, gen_sig, gen_state);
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
            if arg_types.is_empty() {
                return refuse("a lane step takes at least one argument");
            }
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
        if a.final_fn.is_none() && a.os_final.is_none() && state != result {
            return refuse("without a final function the state type must be the result type");
        }
        let strict = !a.non_strict;
        if strict && a.initial.is_none() && arg_types.get(a.num_direct) != Some(&state) {
            return refuse(&format!(
                "without an initial state a strict aggregate's first {}argument type must be the state type",
                aggregated_word(a)
            ));
        }
        a.step_strict = strict;
        a.final_strict = strict;
        a.inv_strict = strict;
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
        if let Some(mv) = a.moving_decl.take() {
            let (Some(mstate_decl), Some(step), Some(inverse)) = (mv.state, mv.step, mv.inverse)
            else {
                return refuse("a moving implementation needs moving's step and inverse");
            };
            let mstate = self.hosts.declared(&mstate_decl).map_err(|_| {
                EngineError::new(
                    SqlState::UndefinedObject,
                    format!(
                        "host aggregate {name}: unknown moving state type {}",
                        declared_name(&mstate_decl)
                    ),
                )
            })?;
            if mv.final_fn.is_none() && mstate != result {
                return refuse(
                    "without a moving final function the moving state type must be the result type",
                );
            }
            if strict && mv.initial.is_none() && arg_types.first() != Some(&mstate) {
                return refuse(
                    "without a moving initial state a strict aggregate's first argument type must be the moving state type",
                );
            }
            let mut m = HostAggregate::with_step(
                name.clone(),
                Vec::<DeclaredType>::new(),
                DeclaredType::Scalar(ScalarType::Text),
                DeclaredType::Scalar(ScalarType::Text),
                Step::Row(step),
            );
            m.final_fn = mv.final_fn;
            m.order_dependent = a.order_dependent;
            m.cost = a.cost;
            m.component_id = a.component_id.clone();
            m.step_strict = strict;
            m.final_strict = strict;
            m.volatility = a.volatility;
            m.keeps_inputs = a.keeps_inputs;
            m.set_inverse(inverse, strict);
            if let Some(v) = mv.initial {
                if matches!(v, Value::Null) {
                    return refuse("the moving initial state must not be NULL");
                }
                let entry = self.sig_entry(&mstate);
                match check_sig_value(v, &mstate, entry.as_ref(), || {
                    EngineError::new(SqlState::DataException, "a value not of the state type")
                }) {
                    Ok(v) => m.initial = Some(v),
                    Err(_) => {
                        return refuse(&format!(
                            "the moving initial state is not a value of type {}",
                            mstate.canonical_name()
                        ));
                    }
                }
            }
            m.arg_types = arg_types.clone();
            m.state = mstate;
            m.result = result.clone();
            a.moving = Some(Arc::new(m));
        }
        a.arg_types = arg_types;
        a.state = state;
        a.result = result;
        Ok(())
    }

    /// Check host aggregate `a`, which names the engine aggregate kernel `kernel`, against the
    /// kernel's contract and facts, and give it the kernel's facts and its accumulator
    /// ([`HostAggregate::engine_kernel`]; builtin-registration.md D2, D3, §8 item 12 (a)). Its
    /// types resolve as a callback aggregate's (a polymorphic signature's result read back from the
    /// call's binding), its state the result's.
    pub(crate) fn resolve_engine_aggregate(
        &self,
        a: &mut HostAggregate,
        kernel: &str,
    ) -> Result<()> {
        let name = a.name.clone();
        let subject = format!("host aggregate {name}");
        let k = engine_aggregate_kernel(&subject, kernel)?;
        let fail = |detail: String| engine_aggregate_fail(&subject, k, detail);
        if a.initial.is_some()
            || a.final_fn.is_some()
            || a.moving_decl.is_some()
            || a.os_final.is_some()
            || a.ordered_set
            || a.hypothetical
        {
            return Err(fail(
                "is the whole aggregate; a registration naming it declares no step, initial state, final function or moving implementation"
                    .to_string(),
            ));
        }
        if a.declared & crate::engine_kernel::DECL_COST != 0 {
            return Err(fail(
                "charges its own cost; an aggregate naming it declares none".to_string(),
            ));
        }
        let mismatch = |fact: &str, kernel: &str, declared: &str| {
            fail(format!(
                "has {fact} = {kernel}; the registration declares {fact} = {declared}"
            ))
        };
        let kv = crate::engine_kernel::kernel_volatility(k);
        if a.declared & crate::engine_kernel::DECL_VOLATILITY != 0 && a.volatility != kv {
            return Err(mismatch(
                "volatility",
                crate::engine_kernel::volatility_name(kv),
                crate::engine_kernel::volatility_name(a.volatility),
            ));
        }
        if a.declared & crate::engine_kernel::DECL_STRICT != 0 && a.non_strict == k.strict {
            return Err(mismatch(
                "strict",
                &k.strict.to_string(),
                &(!a.non_strict).to_string(),
            ));
        }
        if a.declared & crate::engine_kernel::DECL_KEEPS_INPUTS != 0
            && a.keeps_inputs != k.keeps_inputs
        {
            return Err(mismatch(
                "keeps_inputs",
                &k.keeps_inputs.to_string(),
                &a.keeps_inputs.to_string(),
            ));
        }
        if a.declared_args.len() != k.args.len() {
            return Err(fail(format!(
                "takes {} arguments, not {}",
                k.args.len(),
                a.declared_args.len()
            )));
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
        // Each slot: a concrete type the kernel's slot admits, or the pseudo-type its slot names.
        let mut slots = Vec::with_capacity(a.declared_args.len());
        let mut names = Vec::with_capacity(a.declared_args.len());
        for d in &a.declared_args {
            let sl = crate::executor::parse_host_slot(&self.hosts, d)
                .map_err(|_| unknown("argument", d))?;
            names.push(sl.name());
            slots.push(Some(sl));
        }
        check_engine_aggregate_args(&subject, k, &slots, &names)?;
        let rsl = crate::executor::parse_host_slot(&self.hosts, &a.declared_result)
            .map_err(|_| unknown("result", &a.declared_result))?;
        if rsl.concrete_scalar() && rsl.sig.is_host() {
            // The engine's accumulator returns the class's carrier; binding it to a host type's own
            // values is not built (a kernel whose result slot names a class: bit_and).
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!(
                    "host aggregate {name}: engine kernel {} cannot return host type {}",
                    k.name,
                    rsl.name()
                ),
            ));
        }
        if !engine_aggregate_slot_meets(&rsl, &k.result) {
            return Err(fail(format!(
                "does not return {} (it returns {})",
                rsl.name(),
                crate::engine_kernel::describe(&k.result)
            )));
        }
        // The types: concrete ones, or a polymorphic signature (the result read back from the
        // call's binding), as a callback aggregate's; the state rule is the result's, so a call's
        // binding reads it back without a transition type of its own.
        if let Some((mut gen_sig, mut gen_state)) = self.resolve_aggregate_signature(a)? {
            // The kernel decides a polymorphic result (and state) over the call (generic_result).
            gen_sig.aggregate_kernel = Some(k);
            gen_state.aggregate_kernel = Some(k);
            a.arg_types = generic_arg_types(&gen_sig.slots);
            a.state = crate::executor::no_sig();
            a.result = crate::executor::no_sig();
            a.gen_sig = Some(gen_sig);
            a.gen_state = Some(gen_state);
        } else {
            let mut arg_types = Vec::with_capacity(a.declared_args.len());
            for d in &a.declared_args {
                arg_types.push(self.hosts.declared(d).map_err(|_| unknown("argument", d))?);
            }
            let result = self
                .hosts
                .declared(&a.declared_result)
                .map_err(|_| unknown("result", &a.declared_result))?;
            a.arg_types = arg_types;
            a.state = result.clone();
            a.result = result;
        }
        a.cost = k.cost;
        a.volatility = kv;
        a.non_strict = !k.strict;
        a.step_strict = k.strict;
        a.final_strict = k.strict;
        a.inv_strict = k.strict;
        a.keeps_inputs = k.keeps_inputs;
        a.ekernel = Some(k);
        a.eagg = Some(Box::new(crate::executor::AggregateKernel::new(k)));
        Ok(())
    }

    /// Read a host aggregate's argument types as a host function's slots (extensibility.md §4.2.6):
    /// `None` when every argument, the state and the result are concrete scalar or host types, else
    /// the generic signatures whose rules give the result and the state type a call binds (42P13
    /// when no polymorphic argument determines one).
    fn resolve_aggregate_signature(
        &self,
        a: &HostAggregate,
    ) -> Result<Option<(GenericSig, GenericSig)>> {
        let name = &a.name;
        let mut slots = Vec::with_capacity(a.declared_args.len());
        let mut generic = false;
        for d in &a.declared_args {
            let sl = crate::executor::parse_host_slot(&self.hosts, d).map_err(|_| {
                EngineError::new(
                    SqlState::UndefinedObject,
                    format!(
                        "host aggregate {name}: unknown argument type {}",
                        declared_name(d)
                    ),
                )
            })?;
            generic = generic || !sl.concrete_scalar();
            slots.push(sl);
        }
        // A polymorphic, array or range state or result binds per call too (a container is not a
        // signature type).
        let container = |d: &DeclaredType| match d {
            DeclaredType::Named(n) => {
                crate::executor::polymorphic_slot_kind(n).is_some()
                    || matches!(crate::executor::container_type(&self.hosts, n), Ok(Some(_)))
            }
            DeclaredType::Scalar(_) => false,
        };
        if !generic && !container(&a.declared_state) && !container(&a.declared_result) {
            return Ok(None);
        }
        let rule = |d: &DeclaredType, what: &str| -> Result<GenResultRule> {
            let r = match crate::executor::parse_host_result(&self.hosts, name, d, &slots) {
                Ok(r) => r,
                Err(e) if e.state() == SqlState::InvalidFunctionDefinition => {
                    return Err(EngineError::new(
                        SqlState::InvalidFunctionDefinition,
                        format!("host aggregate {name}: cannot determine {what} data type"),
                    ));
                }
                Err(e) if e.state() == SqlState::UndefinedObject => {
                    return Err(EngineError::new(
                        SqlState::UndefinedObject,
                        format!(
                            "host aggregate {name}: unknown {} type {}",
                            what.strip_suffix("ition").unwrap_or(what),
                            declared_name(d)
                        ),
                    ));
                }
                Err(e) => return Err(e),
            };
            if matches!(r, GenResultRule::Promoted | GenResultRule::SameAs(_)) {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    format!(
                        "host aggregate {name}: a {what} type is a type or a polymorphic pseudo-type"
                    ),
                ));
            }
            Ok(r)
        };
        let res_rule = rule(&a.declared_result, "result")?;
        let st_rule = rule(&a.declared_state, "transition")?;
        Ok(Some((
            GenericSig {
                slots: slots.clone(),
                rule: res_rule,
                aggregate_kernel: None,
            },
            GenericSig {
                slots,
                rule: st_rule,
                aggregate_kernel: None,
            },
        )))
    }

    /// [`resolve_host_aggregate`](Self::resolve_host_aggregate)'s half for a polymorphic
    /// aggregate: what can be checked before a call binds its types (the initial state and the
    /// state-is-result rules wait for the call, [`host_agg_call`](Self::host_agg_call)).
    fn resolve_generic_aggregate(
        &self,
        a: &mut HostAggregate,
        gen_sig: GenericSig,
        gen_state: GenericSig,
    ) -> Result<()> {
        let name = a.name.clone();
        let refuse = |msg: &str| {
            Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!("host aggregate {name}: {msg}"),
            ))
        };
        if matches!(a.step, Step::Lane(_)) {
            return refuse("a lane step takes concrete argument types");
        }
        if a.moving_decl.is_some() {
            return refuse("a polymorphic aggregate has no moving implementation");
        }
        if a.final_fn.is_none()
            && a.os_final.is_none()
            && agg_rule_name(&gen_sig.rule) != agg_rule_name(&gen_state.rule)
        {
            return refuse("without a final function the state type must be the result type");
        }
        let strict = !a.non_strict;
        if strict
            && a.initial.is_none()
            && gen_sig.slots.get(a.num_direct).map(GenSlot::name)
                != Some(agg_rule_name(&gen_state.rule))
        {
            return refuse(&format!(
                "without an initial state a strict aggregate's first {}argument type must be the state type",
                aggregated_word(a)
            ));
        }
        if matches!(a.initial, Some(Value::Null)) {
            return refuse("the initial state must not be NULL");
        }
        a.step_strict = strict;
        a.final_strict = strict;
        a.inv_strict = strict;
        a.arg_types = generic_arg_types(&gen_sig.slots);
        a.state = crate::executor::no_sig();
        a.result = crate::executor::no_sig();
        a.gen_sig = Some(gen_sig);
        a.gen_state = Some(gen_state);
        Ok(())
    }

    /// What an ordered-set or hypothetical-set declaration adds (extensibility.md §4.2.11): an
    /// ordered-set aggregate takes an aggregated argument, a row step, its final through
    /// `ordered_set_final` and no moving implementation (22023); `ordered_set_final` needs an
    /// ordered-set aggregate (22023); only an ordered-set aggregate is hypothetical, and a
    /// hypothetical one's last direct arguments match its aggregated arguments type by type
    /// (PostgreSQL's 42P13s).
    fn check_ordered_set_shape(&self, a: &HostAggregate) -> Result<()> {
        let refuse = |msg: &str| {
            Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!("host aggregate {}: {msg}", a.name),
            ))
        };
        if !a.ordered_set {
            if a.hypothetical {
                return Err(EngineError::new(
                    SqlState::InvalidFunctionDefinition,
                    format!(
                        "host aggregate {}: only ordered-set aggregates can be hypothetical",
                        a.name
                    ),
                ));
            }
            if a.os_final.is_some() {
                return refuse("ordered_set_final needs an ordered-set aggregate");
            }
            return Ok(());
        }
        let nd = a.num_direct;
        let nagg = a.declared_args.len() - nd;
        if nagg < 1 {
            return refuse("an ordered-set aggregate takes at least one aggregated argument");
        }
        if a.final_fn.is_some() {
            return refuse(
                "an ordered-set aggregate's final function is set with ordered_set_final",
            );
        }
        if a.moving_decl.is_some() {
            return refuse("an ordered-set aggregate has no moving implementation");
        }
        if !matches!(a.step, Step::Row(_)) {
            return refuse("an ordered-set aggregate takes a row step");
        }
        if a.hypothetical {
            let slot = |d: &DeclaredType| crate::executor::parse_host_slot(&self.hosts, d);
            let matches = nd >= nagg
                && (0..nagg).all(|i| {
                    match (
                        slot(&a.declared_args[nd - nagg + i]),
                        slot(&a.declared_args[nd + i]),
                    ) {
                        (Ok(d), Ok(g)) => d.name() == g.name(),
                        _ => true,
                    }
                });
            if !matches {
                return Err(EngineError::new(
                    SqlState::InvalidFunctionDefinition,
                    format!(
                        "host aggregate {}: a hypothetical-set aggregate must have direct arguments matching its aggregated arguments",
                        a.name
                    ),
                ));
            }
        }
        Ok(())
    }

    /// A built-in name always keeps its kind (builtin-registration.md D10).
    pub(crate) fn check_builtin_name_kind(
        &self,
        what: &str,
        name: &str,
        want: FuncKind,
    ) -> Result<()> {
        if let Some(k) = self.reserved_tier().kind(name)
            && k != want
        {
            return Err(EngineError::new(
                SqlState::DuplicateFunction,
                format!("{what} {name}: a built-in {} has this name", k.describe()),
            ));
        }
        Ok(())
    }

    /// DDL tests the whole name, even when preloaded scalars and aggregates share it.
    #[inline]
    pub(crate) fn is_aggregate(&self, name: &str) -> bool {
        !self.aggregates_named(name).is_empty()
    }

    /// A shared name has both kinds in the environment. File definitions always follow
    /// preloaded registrations in each name index and cannot establish a shared name.
    pub(crate) fn shared_aggregate_name(&self, name: &str) -> bool {
        self.aggregates_named(name)
            .first()
            .is_some_and(|&id| self.aggregates[id].def.is_none())
            && self
                .functions_named(name)
                .first()
                .is_some_and(|&id| !self.is_file_tier(id))
    }

    /// Only a preloaded aggregate's arity can select the aggregate path on a shared name.
    pub(crate) fn is_host_aggregate_call(&self, name: &str, arity: usize) -> bool {
        let aggs = self.aggregates_named(name);
        !aggs.is_empty()
            && (!self.shared_aggregate_name(name)
                || aggs.iter().any(|&id| {
                    let a = &self.aggregates[id];
                    a.def.is_none() && a.arg_types.len() == arity
                }))
    }

    /// Whether `name` is a host ordered-set aggregate's (one kind per name, D10, so every overload
    /// of it is one).
    pub(crate) fn is_ordered_set_aggregate(&self, name: &str) -> bool {
        self.aggregates_named(name)
            .first()
            .is_some_and(|&id| self.aggregates[id].ordered_set)
    }

    /// The ids of every host aggregate with this name and arity, in registration order.
    pub(crate) fn aggregate_overloads(&self, name: &str, arity: usize) -> Vec<usize> {
        self.aggregates_named(name)
            .iter()
            .copied()
            .filter(|&id| self.aggregates[id].arg_types.len() == arity)
            .collect()
    }

    /// The registered aggregate at `id`.
    pub(crate) fn aggregate(&self, id: usize) -> &Arc<HostAggregate> {
        &self.aggregates[id]
    }

    /// Aggregate `id` bound for one call: a generic aggregate's types as the call bound them
    /// (`bound`: its arguments' types after conversion and its result type), and the call's types
    /// and input collation `coll` for its context (`HostContext::arg_type`, `collation`). Its state
    /// and result types' registered entries check each state and the result; its initial state is
    /// bound to the state type (a generic aggregate's checked against the bound state type: 22023
    /// when it is not of it, as a registration's is).
    pub(crate) fn host_agg_call(
        &self,
        id: usize,
        bound: Option<(&[ResolvedType], &ResolvedType)>,
        coll: Option<HostInputColl>,
    ) -> Result<Arc<HostAggCall>> {
        let agg = Arc::clone(&self.aggregates[id]);
        let mut call = match (&agg.gen_state, bound) {
            (Some(gen_state), Some((ctys, result))) => {
                let Some(state) =
                    crate::executor::generic_type_for(self, &agg.name, gen_state, ctys)
                else {
                    return Err(EngineError::new(
                        SqlState::UndefinedFunction,
                        format!(
                            "host aggregate {}: no transition type for these argument types",
                            agg.name
                        ),
                    ));
                };
                let state = state?;
                let mut c = HostAggCall::plain(self, Arc::clone(&agg), coll.clone());
                c.arg_rts = ctys.to_vec();
                c.result_rt = result.clone();
                c.state_check = Some(state.clone());
                c.result_check = Some(result.clone());
                if let Some(bind) = &agg.sql_bind {
                    // A polymorphic CREATE AGGREGATE: its functions' calls and its initial state
                    // over the bound types.
                    let fns = bind(ctys, &state, result)?;
                    c.initial = fns.initial.clone();
                    c.sql = Some(fns);
                } else if let Some(v) = c.initial.take() {
                    match crate::executor::check_value_of(v, &state) {
                        Ok(Some(v)) => c.initial = Some(v),
                        _ => {
                            return Err(EngineError::new(
                                SqlState::InvalidParameterValue,
                                format!(
                                    "host aggregate {}: the initial state is not a value of type {}",
                                    agg.name,
                                    state.type_name()
                                ),
                            ));
                        }
                    }
                }
                c.info = HostCallTypes::of(&c.arg_rts, &c.result_rt);
                c
            }
            _ => HostAggCall::plain(self, Arc::clone(&agg), coll.clone()),
        };
        if let Some(m) = &agg.moving {
            let mut mc = HostAggCall::plain(self, Arc::clone(m), coll);
            mc.arg_rts = call.arg_rts.clone();
            mc.result_rt = call.result_rt.clone();
            mc.info = HostCallTypes::of(&mc.arg_rts, &mc.result_rt);
            call.moving = Some(Arc::new(mc));
        }
        Ok(Arc::new(call))
    }
}

pub(crate) fn host_kind_conflict(what: &str, name: &str, kind: FuncKind) -> EngineError {
    EngineError::new(
        SqlState::DuplicateFunction,
        format!("{what} {name}: a host {} has this name", kind.describe()),
    )
}

/// Two aggregates of one signature (the duplicate-registration check): their slots when generic,
/// else their argument types.
fn same_agg_sig(a: &HostAggregate, b: &HostAggregate) -> bool {
    match (&a.gen_sig, &b.gen_sig) {
        (None, None) => a.arg_types == b.arg_types,
        (Some(x), Some(y)) => {
            x.slots.len() == y.slots.len()
                && x.slots
                    .iter()
                    .zip(&y.slots)
                    .all(|(p, q)| p.name() == q.name())
        }
        _ => false,
    }
}

/// "aggregated " for an ordered-set aggregate (whose step takes its aggregated arguments), ""
/// otherwise, for a registration message.
fn aggregated_word(a: &HostAggregate) -> &'static str {
    if a.ordered_set { "aggregated " } else { "" }
}

/// A generic aggregate's argument types: a concrete scalar slot's type, the placeholder otherwise.
pub(crate) fn generic_arg_types(slots: &[GenSlot]) -> Vec<SigType> {
    slots
        .iter()
        .map(|sl| {
            if sl.concrete_scalar() {
                sl.sig.clone()
            } else {
                crate::executor::no_sig()
            }
        })
        .collect()
}

/// A generic aggregate's result or state rule spelled (a type or a polymorphic pseudo-type).
pub(crate) fn agg_rule_name(r: &GenResultRule) -> String {
    match r {
        GenResultRule::Poly(k) => GenSlot::of_kind(*k).name(),
        GenResultRule::Fixed(sl) => sl.name(),
        GenResultRule::Promoted => "promoted".to_string(),
        GenResultRule::SameAs(_) => "same_as_input".to_string(),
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
/// accumulator checks each state and the result against, and the call's own types and input
/// collation (a generic aggregate's as the call bound them; a polymorphic database aggregate's
/// step, final and initial state over them).
pub(crate) struct HostAggCall {
    pub(crate) agg: Arc<HostAggregate>,
    state_entry: Option<HostEntry>,
    result_entry: Option<HostEntry>,
    initial: Option<Value>,
    /// The call's argument and result types.
    pub(crate) arg_rts: Vec<ResolvedType>,
    pub(crate) result_rt: ResolvedType,
    /// A generic call's bound state and result types, each state and the result checked against
    /// them; `None` for a concrete aggregate (checked against its signature types).
    state_check: Option<ResolvedType>,
    result_check: Option<ResolvedType>,
    sql: Option<SqlAggFns>,
    info: HostCallTypes,
    coll: Option<HostInputColl>,
    /// The moving-aggregate implementation's call (its own state; the call's types and input
    /// collation), `None` for none.
    pub(crate) moving: Option<Arc<HostAggCall>>,
}

/// Which of a moving implementation's functions a fold calls.
#[derive(Clone, Copy)]
enum StepFn {
    Forward,
    Inverse,
}

impl HostAggCall {
    /// A concrete aggregate's call: its registered types and entries.
    fn plain(
        reg: &crate::extension::ExtensionRegistry,
        agg: Arc<HostAggregate>,
        coll: Option<HostInputColl>,
    ) -> HostAggCall {
        let state_entry = reg.sig_entry(&agg.state);
        let result_entry = reg.sig_entry(&agg.result);
        let initial = match (&agg.initial, &state_entry) {
            (Some(Value::Host(h)), Some(e)) if !Arc::ptr_eq(&h.ty.0, &e.0) => {
                Some(crate::host_type::retag_host(h.clone(), e))
            }
            (v, _) => v.clone(),
        };
        let (arg_rts, result_rt) = if agg.gen_sig.is_some() {
            (Vec::new(), ResolvedType::Null)
        } else {
            (agg.arg_resolved(reg), agg.result_type(reg))
        };
        let info = HostCallTypes::of(&arg_rts, &result_rt);
        HostAggCall {
            agg,
            state_entry,
            result_entry,
            initial,
            arg_rts,
            result_rt,
            state_check: None,
            result_check: None,
            sql: None,
            info,
            coll,
            moving: None,
        }
    }

    /// Whether the transition is strict (a non-strict aggregate's DISTINCT folds one NULL).
    pub(crate) fn step_strict(&self) -> bool {
        self.agg.step_strict
    }

    /// A new group's state: the initial state (started); a non-strict aggregate's NULL state
    /// (started: its first row is stepped, not adopted); or none.
    pub(crate) fn fresh(&self) -> (Value, bool) {
        match &self.initial {
            Some(v) => (v.clone(), true),
            None => (Value::Null, !self.agg.step_strict),
        }
    }

    /// What one row's arguments retain in the state (memory.md §6.3): a `keeps_inputs`
    /// aggregate's argument `value_bytes`, or its arguments' `key_bytes` when it has several;
    /// nothing otherwise. Charged only for a row the fold added.
    pub(crate) fn retained_bytes(&self, v: &Value) -> i64 {
        let a = &*self.agg;
        if !a.keeps_inputs || a.aggregated_count() == 0 {
            return 0;
        }
        if a.aggregated_count() == 1 {
            return crate::memsize::value_bytes(v);
        }
        match v {
            Value::Composite(fields) => crate::memsize::key_bytes(fields),
            _ => 0,
        }
    }

    /// Fold one row's arguments (`v`: the argument, or a Row of them for several; ignored for
    /// `name(*)`) into the running state `(cur, started)`, returning whether the row was added
    /// (extensibility.md §4.2.3 "Folding"). A strict aggregate skips a row with a NULL argument;
    /// without a state yet, the first argument becomes it, uncharged; a NULL state stays NULL.
    /// Otherwise — and for every row of a non-strict aggregate — the declared cost is charged and
    /// guarded, the step is called under a context on `m` reading the session `sess`, and its
    /// result is checked against the state type; a moving implementation's step may not return
    /// NULL (22004).
    pub(crate) fn fold(
        &self,
        cur: &mut Value,
        started: &mut bool,
        v: Value,
        m: &mut Meter,
        sess: Option<AggSession<'_>>,
    ) -> Result<bool> {
        let a = &*self.agg;
        let mut none: [Value; 0] = [];
        let mut one;
        let args: &mut [Value] = match a.aggregated_count() {
            0 => &mut none,
            1 => {
                one = [v];
                &mut one
            }
            _ => match v {
                Value::Composite(fields) => {
                    one = [Value::Composite(fields)];
                    let Value::Composite(fields) = &mut one[0] else {
                        unreachable!()
                    };
                    fields.as_mut_slice()
                }
                _ => unreachable!("a multi-argument aggregate's operand is a Row"),
            },
        };
        if a.step_strict && args.iter().any(|x| matches!(x, Value::Null)) {
            return Ok(false);
        }
        for (slot, x) in a.arg_types[a.num_direct..].iter().zip(args.iter_mut()) {
            coerce_sig_arg(slot, x);
        }
        if !*started {
            *cur = std::mem::replace(&mut args[0], Value::Null);
            *started = true;
            return Ok(true);
        }
        if a.step_strict && matches!(cur, Value::Null) {
            return Ok(false);
        }
        let next = self.call_charged(StepFn::Forward, cur, args, m, sess)?;
        if a.is_moving && matches!(next, Value::Null) {
            return Err(EngineError::new(
                SqlState::NullValueNotAllowed,
                "moving-aggregate transition function must not return null",
            ));
        }
        *cur = next;
        *started = true;
        Ok(true)
    }

    /// Remove one row leaving a moving window frame from the moving state `(cur, started)` of
    /// `count` added rows, PostgreSQL's inverse transition (advance_windowaggregate_base): a strict
    /// inverse skips a row with a NULL argument, as the step skipped it; the last added row is not
    /// removed but the state restarts; otherwise the declared cost is charged and the inverse is
    /// called. `Ok(false)` when the inverse returned NULL: the frame must be refolded.
    pub(crate) fn unfold(
        &self,
        cur: &mut Value,
        started: &mut bool,
        count: &mut i64,
        v: Value,
        m: &mut Meter,
        sess: Option<AggSession<'_>>,
    ) -> Result<bool> {
        let a = &*self.agg;
        let mut args: Vec<Value> = match a.aggregated_count() {
            0 => Vec::new(),
            1 => vec![v],
            _ => match v {
                Value::Composite(fields) => fields,
                _ => unreachable!("a multi-argument aggregate's operand is a Row"),
            },
        };
        if a.inv_strict && args.iter().any(|x| matches!(x, Value::Null)) {
            return Ok(true);
        }
        if *count <= 1 {
            let (fresh, fstarted) = self.fresh();
            *cur = fresh;
            *started = fstarted;
            *count = 0;
            return Ok(true);
        }
        for (slot, x) in a.arg_types[a.num_direct..].iter().zip(args.iter_mut()) {
            coerce_sig_arg(slot, x);
        }
        let next = self.call_charged(StepFn::Inverse, cur, &args, m, sess)?;
        if matches!(next, Value::Null) {
            return Ok(false);
        }
        *cur = next;
        *count -= 1;
        Ok(true)
    }

    /// Charge the declared cost, guard, call the step (or the inverse) under a context on `m` and
    /// check the returned state against the state type (a database aggregate's function call
    /// checks its own result).
    fn call_charged(
        &self,
        which: StepFn,
        cur: &Value,
        args: &[Value],
        m: &mut Meter,
        sess: Option<AggSession<'_>>,
    ) -> Result<Value> {
        let a = &*self.agg;
        m.charge(a.cost);
        m.checkpoint()?;
        let next = {
            let mut ctx = HostContext::for_aggregate(
                &a.name,
                a.volatility,
                sess,
                Some(&mut *m),
                self.coll.as_ref(),
                Some(&self.info),
            );
            let next = match which {
                StepFn::Forward => match &self.sql {
                    Some(fns) => (fns.step)(&mut ctx, cur, args)?,
                    None => self.call_step(&mut ctx, cur, args)?,
                },
                StepFn::Inverse => {
                    let inv = a.inverse.as_ref().expect("a moving entry has its inverse");
                    inv(&mut ctx, cur, args)?
                }
            };
            if let Some(e) = ctx.unreported() {
                return Err(e);
            }
            next
        };
        m.poll()?;
        self.check_state(next)
    }

    /// Check a state a step returned against the state type: a database aggregate's step is its
    /// transition function's call, which checked it already.
    fn check_state(&self, next: Value) -> Result<Value> {
        let a = &*self.agg;
        if a.def.is_some() {
            return Ok(next);
        }
        if let Some(st) = &self.state_check {
            return match crate::executor::check_value_of(next, st)? {
                Some(v) => Ok(v),
                None => Err(EngineError::new(
                    SqlState::DataException,
                    format!(
                        "host aggregate {} returned a state not of its state type {}",
                        a.name,
                        st.type_name()
                    ),
                )),
            };
        }
        check_sig_value(next, &a.state, self.state_entry.as_ref(), || {
            EngineError::new(
                SqlState::DataException,
                format!(
                    "host aggregate {} returned a state not of its declared state type {}",
                    a.name,
                    a.state.canonical_name()
                ),
            )
        })
    }

    /// Run the step over one row: the row step, or the lane step over one-row lanes. A lane step's
    /// [`LaneError`] at row 0 raises its error; any other row breaks the run's shape (`22000`).
    fn call_step(&self, ctx: &mut HostContext<'_>, state: &Value, args: &[Value]) -> Result<Value> {
        let a = &*self.agg;
        match &a.step {
            Step::Row(step) => step(ctx, state, args),
            Step::PerCall => unreachable!("a per-call step is the call's own"),
            Step::Engine => unreachable!("an engine kernel's call folds the engine's accumulator"),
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

    /// The aggregate's result from its final state: the state without a final function; NULL for
    /// a NULL state under a strict final (no call); else final(state), called under a context on
    /// `m` (`None`: unmetered) reading the session `sess`, checked against the result type. An
    /// ordered-set aggregate's final also takes the call's direct arguments `direct`, and under a
    /// strict final a NULL one gives NULL without a call (PostgreSQL's finalize_aggregate).
    pub(crate) fn finalize(
        &self,
        state: Value,
        mut direct: Vec<Value>,
        m: Option<&mut Meter>,
        sess: Option<AggSession<'_>>,
    ) -> Result<Value> {
        let a = &*self.agg;
        let out = if a.ordered_set {
            let f = match &self.sql {
                Some(fns) => fns.os_final.as_ref(),
                None => a.os_final.as_ref(),
            };
            let Some(f) = f else {
                return Ok(state);
            };
            for (slot, x) in a.arg_types[..a.num_direct].iter().zip(direct.iter_mut()) {
                coerce_sig_arg(slot, x);
            }
            if a.final_strict
                && (matches!(state, Value::Null) || direct.iter().any(|x| matches!(x, Value::Null)))
            {
                return Ok(Value::Null);
            }
            let mut ctx = HostContext::for_aggregate(
                &a.name,
                a.volatility,
                sess,
                m,
                self.coll.as_ref(),
                Some(&self.info),
            );
            let out = f(&mut ctx, &state, &direct)?;
            if let Some(e) = ctx.unreported() {
                return Err(e);
            }
            out
        } else {
            let f = match &self.sql {
                Some(fns) => fns.final_fn.as_ref(),
                None => a.final_fn.as_ref(),
            };
            let Some(f) = f else {
                return Ok(state);
            };
            if matches!(state, Value::Null) && a.final_strict {
                return Ok(state);
            }
            let mut ctx = HostContext::for_aggregate(
                &a.name,
                a.volatility,
                sess,
                m,
                self.coll.as_ref(),
                Some(&self.info),
            );
            let out = f(&mut ctx, &state)?;
            if let Some(e) = ctx.unreported() {
                return Err(e);
            }
            out
        };
        if a.def.is_some() {
            return Ok(out); // checked by the final function's call
        }
        if let Some(rt) = &self.result_check {
            return match crate::executor::check_value_of(out, rt)? {
                Some(v) => Ok(v),
                None => Err(EngineError::new(
                    SqlState::DataException,
                    format!(
                        "host aggregate {} returned a value not matching its result type {}",
                        a.name,
                        rt.type_name()
                    ),
                )),
            };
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

/// The aggregate kernel named `name`, as the aggregate `subject` names it ("host aggregate f",
/// "aggregate f"): the lookup half of [`HostAggregate::engine_kernel`]'s and `CREATE AGGREGATE …
/// (KERNEL = …)`'s checks — 42883 for an unknown kernel, 0A000 for one not offered to a
/// registration, 22023 for one that is not an aggregate kernel.
pub(crate) fn engine_aggregate_kernel(
    subject: &str,
    name: &str,
) -> Result<&'static crate::kernels_gen::EngineKernelRow> {
    let Some(k) = crate::engine_kernel::engine_kernel_named(name) else {
        return Err(EngineError::new(
            SqlState::UndefinedFunction,
            format!("{subject}: engine kernel \"{name}\" does not exist"),
        ));
    };
    if !k.host {
        return Err(crate::engine_kernel::not_offered(k, subject));
    }
    if !k.aggregate {
        return Err(engine_aggregate_fail(
            subject,
            k,
            "is not an aggregate kernel".to_string(),
        ));
    }
    Ok(k)
}

/// A 22023 about aggregate kernel `k`, as the aggregate `subject` names it.
pub(crate) fn engine_aggregate_fail(
    subject: &str,
    k: &crate::kernels_gen::EngineKernelRow,
    detail: String,
) -> EngineError {
    EngineError::new(
        SqlState::InvalidParameterValue,
        format!("{subject}: engine kernel {} {detail}", k.name),
    )
}

/// Whether an aggregate's argument or result slot meets a kernel slot: a concrete type the kernel's
/// slot admits, a family slot whose every member it admits, or exactly the pseudo-type its slot
/// names.
fn engine_aggregate_slot_meets(sl: &GenSlot, ks: &crate::kernels_gen::EngineKernelSlot) -> bool {
    if sl.kind == crate::executor::GenSlotKind::Family {
        return ks.polymorphic.is_empty()
            && crate::executor::slot_sig_types(sl)
                .iter()
                .all(|t| crate::engine_kernel::admits(ks, t));
    }
    if sl.polymorphic() || !ks.polymorphic.is_empty() {
        return sl.polymorphic() && sl.name() == ks.polymorphic;
    }
    sl.concrete_scalar() && crate::engine_kernel::admits(ks, &sl.sig)
}

/// Check an aggregate's argument slots against aggregate kernel `k`'s contract (22023): its arity,
/// then each slot. `names` spell the slots for messages; a `None` slot (a type that is no signature
/// type: a domain, a database type, an array) meets no kernel slot.
pub(crate) fn check_engine_aggregate_args(
    subject: &str,
    k: &crate::kernels_gen::EngineKernelRow,
    slots: &[Option<GenSlot>],
    names: &[String],
) -> Result<()> {
    if slots.len() != k.args.len() {
        return Err(engine_aggregate_fail(
            subject,
            k,
            format!("takes {} arguments, not {}", k.args.len(), slots.len()),
        ));
    }
    for (i, sl) in slots.iter().enumerate() {
        if !sl
            .as_ref()
            .is_some_and(|sl| engine_aggregate_slot_meets(sl, &k.args[i]))
        {
            return Err(engine_aggregate_fail(
                subject,
                k,
                format!(
                    "does not accept {} as argument {} (it takes {})",
                    names[i],
                    i + 1,
                    crate::engine_kernel::describe(&k.args[i])
                ),
            ));
        }
    }
    Ok(())
}

/// Aggregate kernel `k`'s result as a type spelling: the pseudo-type its polymorphic result slot
/// names, or its fixed result type (a `CREATE AGGREGATE … (KERNEL = …)` definition's result, which
/// no clause declares).
pub(crate) fn engine_aggregate_result_name(k: &crate::kernels_gen::EngineKernelRow) -> String {
    if k.result.polymorphic.is_empty() {
        k.result.builtins[0].to_string()
    } else {
        k.result.polymorphic.to_string()
    }
}

impl std::fmt::Debug for HostAggregate {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("HostAggregate")
            .field("name", &self.name)
            .finish_non_exhaustive()
    }
}
