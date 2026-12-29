//! The host kernel call context (spec/design/builtin-registration.md §3.2 item 1, D4;
//! extensibility.md §4.2.4): one [`HostContext`] is passed as the first parameter of every host
//! kernel — a host function's row, batch and lane kernels (and so a host operator's and a registered
//! cast's), and a host aggregate's row step, lane step and final. It reaches the inputs jed's own
//! kernels read: the statement's deterministic meter and scalar-byte allowance, the cancellation
//! check, and, gated by the registration's declared volatility, session bindings, the time zone, the call's
//! input collation, the transaction clock and the environment's random source. It offers no catalog
//! access.
//!
//! A context is built on the caller's stack for each kernel call, from references the evaluation
//! already holds, so a call allocates nothing for it (no `Box`, no `Vec`). Mirrors impl/go
//! host_context.go.

use super::*;
use crate::extension::{HostFunction, LaneCols, Volatility};
use crate::seam::StmtRng;
use std::any::Any;

/// The call context a host kernel receives as its first parameter. It meters the kernel's own work
/// against the statement's deterministic cost meter and scalar-byte allowance, checks cancellation,
/// and reads the session inputs the registration's volatility permits. A context is valid only
/// during the call.
///
/// Every method that fails returns an error the kernel must return (a [`LaneError`](crate::LaneError)'s
/// error for a lane kernel failing at a row), so the statement fails with it. A kernel that ignores
/// such an error and returns a result is still failed: the engine checks the context after the call.
pub struct HostContext<'a> {
    meter: CtxMeter<'a>,
    exec: Option<&'a Engine>,
    rng: Option<&'a StmtRng>,
    /// The called host function, or the host aggregate's name: they name the registration in
    /// messages and give the session inputs it may read ([`level`](Self::level)).
    who: Who<'a>,
    /// The call's input collation, recorded on the call node at resolve; `None` for none.
    coll: Option<&'a HostInputColl>,
    /// A lane kernel's argument lanes, whose NULL masks [`lane_nulls`](Self::lane_nulls) reads;
    /// empty for every other call.
    lanes: &'a [LaneCols],
    /// The call's types, VARIADIC-keyword flag and prepared state (executor/host_typeinfo.rs), from
    /// the call node or the function's registration; empty for an aggregate.
    call: HostCallView<'a>,
    /// Set while a prepare hook runs at resolve (executor/host_prepare.rs): the call's constant
    /// arguments (`None` where an argument is computed per row). `None` in a kernel call.
    consts: Option<&'a [Option<Value>]>,
    /// A call the batch prefetch makes ahead of replay (extensibility.md §4.2.1): a charge, a
    /// reservation, a time-zone read (which charges), a first transaction-clock read, a random draw
    /// or a failure would happen at a different point than in the one-row evaluation, so it
    /// abandons the prefetch instead, and the engine calls the kernel row by row at replay.
    speculative: bool,
    abandoned: bool,
    /// The first error a method returned, which fails the call even when the kernel returns a
    /// result.
    failed: Option<EngineError>,
    /// The text-input context of a host type's session-reading input (builtin-registration.md §7
    /// step 6c item 6c, C2): the session time zone it reads (`None`: no session — UTC) and where a
    /// charge with no meter is recorded for the store that drains it. `None` for every other call.
    input_zone: Option<&'a InputZone<'a>>,
    /// Whether a session-reading input read the session (its time zone, the input collation or the
    /// transaction clock): its caller then records the consult on its input zone.
    input_read: bool,
}

/// The meter a context charges: the statement's (a one-row call), a shared view a speculative call
/// only polls for cancellation, or none (an unmetered loop).
enum CtxMeter<'a> {
    None,
    Owned(&'a mut Meter),
    Shared(&'a Meter),
}

/// The registration a context's call belongs to.
#[derive(Clone, Copy)]
enum Who<'a> {
    None,
    Func(&'a HostFunction),
    /// A host aggregate's name and declared volatility (a database aggregate's: the most volatile of
    /// its functions').
    Agg(&'a str, Volatility),
    /// The name of a host type whose session-reading input is called (host-types.md §5.1): STABLE.
    Input(&'a str),
}

/// The session and statement a host aggregate's context reads its session inputs from: bound where
/// the accumulator folds within a statement's evaluation (Go's `acc.bindHostSession`), absent
/// elsewhere (an aggregate's context then reads none).
#[derive(Clone, Copy)]
pub(crate) struct AggSession<'a> {
    pub(crate) exec: &'a Engine,
    pub(crate) rng: &'a StmtRng,
}

/// A host call's input collation (PostgreSQL's `fncollation`, collation.md §1), derived at resolve
/// from the call's collatable arguments: a collation name, or indeterminate (two implicit
/// collations met), which is `42P22` when the kernel reads it.
#[derive(Clone, Debug, PartialEq, Eq, Hash)]
pub(crate) enum HostInputColl {
    Named(String),
    Indeterminate,
}

/// The session-input levels of [`HostContext::level`].
const READS_NONE: u8 = 0;
const READS_STABLE: u8 = 1;
const READS_VOLATILE: u8 = 2;

impl<'a> HostContext<'a> {
    /// The context of one call of host function `f`, charging `meter` (`None`: an unmetered
    /// loop), reading the session through `exec` and `rng`, with input collation `coll` and the
    /// call's types and prepared state `call`.
    pub(crate) fn for_func(
        f: &'a HostFunction,
        exec: Option<&'a Engine>,
        rng: Option<&'a StmtRng>,
        meter: Option<&'a mut Meter>,
        coll: Option<&'a HostInputColl>,
        call: HostCallView<'a>,
    ) -> Self {
        HostContext {
            meter: match meter {
                Some(m) => CtxMeter::Owned(m),
                None => CtxMeter::None,
            },
            exec,
            rng,
            who: Who::Func(f),
            coll,
            lanes: &[],
            call,
            consts: None,
            speculative: false,
            abandoned: false,
            failed: None,
            input_zone: None,
            input_read: false,
        }
    }

    /// The context of host function `f`'s prepare hook for one call at resolve
    /// (executor/host_prepare.rs): charging `meter`, reading the session of `exec`, with the call's
    /// input collation `coll`, its types `call` and its constant arguments `consts`.
    pub(crate) fn for_prepare(
        f: &'a HostFunction,
        exec: &'a Engine,
        meter: &'a mut Meter,
        coll: Option<&'a HostInputColl>,
        call: HostCallView<'a>,
        consts: &'a [Option<Value>],
    ) -> Self {
        HostContext {
            consts: Some(consts),
            ..HostContext::for_func(f, Some(exec), None, Some(meter), coll, call)
        }
    }

    /// The context of a speculative prefetch call of host function `f` (extensibility.md §4.2.1),
    /// whose cancellation check reads `meter`.
    pub(crate) fn speculative(
        f: &'a HostFunction,
        exec: &'a Engine,
        rng: Option<&'a StmtRng>,
        meter: Option<&'a Meter>,
        coll: Option<&'a HostInputColl>,
        call: HostCallView<'a>,
    ) -> Self {
        HostContext {
            meter: match meter {
                Some(m) => CtxMeter::Shared(m),
                None => CtxMeter::None,
            },
            exec: Some(exec),
            rng,
            who: Who::Func(f),
            coll,
            lanes: &[],
            call,
            consts: None,
            speculative: true,
            abandoned: false,
            failed: None,
            input_zone: None,
            input_read: false,
        }
    }

    /// The context of one step or final call of host aggregate `name` (of volatility `volatility`)
    /// under `meter`, reading the session `sess` (none: the aggregate reads no session input), with
    /// the call's input collation `coll` and its types `types`.
    pub(crate) fn for_aggregate(
        name: &'a str,
        volatility: Volatility,
        sess: Option<AggSession<'a>>,
        meter: Option<&'a mut Meter>,
        coll: Option<&'a HostInputColl>,
        types: Option<&'a HostCallTypes>,
    ) -> Self {
        HostContext {
            meter: match meter {
                Some(m) => CtxMeter::Owned(m),
                None => CtxMeter::None,
            },
            exec: sess.map(|s| s.exec),
            rng: sess.map(|s| s.rng),
            who: Who::Agg(name, volatility),
            coll,
            lanes: &[],
            call: HostCallView {
                types,
                variadic: false,
                prepared: None,
            },
            consts: None,
            speculative: false,
            abandoned: false,
            failed: None,
            input_zone: None,
            input_read: false,
        }
    }

    /// The context of one call of host type `type_name`'s session-reading input (host-types.md §5.1)
    /// in text-input context `iz` (`None`: no session — the input reads UTC and the `C` collation,
    /// and the transaction clock is not available), charging `meter` when given and otherwise
    /// recording its charges on `iz`.
    pub(crate) fn for_input(
        type_name: &'a str,
        iz: Option<&'a InputZone<'a>>,
        meter: Option<&'a mut Meter>,
    ) -> Self {
        static C_COLLATION: std::sync::LazyLock<HostInputColl> =
            std::sync::LazyLock::new(|| HostInputColl::Named("C".to_string()));
        HostContext {
            meter: match meter {
                Some(m) => CtxMeter::Owned(m),
                None => CtxMeter::None,
            },
            exec: iz.and_then(InputZone::exec),
            rng: None,
            who: Who::Input(type_name),
            coll: Some(&C_COLLATION),
            lanes: &[],
            call: HostCallView {
                types: None,
                variadic: false,
                prepared: None,
            },
            consts: None,
            speculative: false,
            abandoned: false,
            failed: None,
            input_zone: iz,
            input_read: false,
        }
    }

    /// Whether a session-reading input's call read the session ([`HostContext::for_input`]).
    pub(crate) fn input_read(&self) -> bool {
        self.input_read
    }

    /// This context for one lane-kernel call over `lanes`, whose NULL masks the kernel reads with
    /// [`lane_nulls`](Self::lane_nulls). Its outcome returns to this context through
    /// [`absorb`](Self::absorb).
    pub(crate) fn with_lanes<'b>(&'b mut self, lanes: &'b [LaneCols]) -> HostContext<'b> {
        HostContext {
            meter: match &mut self.meter {
                CtxMeter::None => CtxMeter::None,
                CtxMeter::Owned(m) => CtxMeter::Owned(m),
                CtxMeter::Shared(m) => CtxMeter::Shared(m),
            },
            exec: self.exec,
            rng: self.rng,
            who: self.who,
            coll: self.coll,
            lanes,
            call: self.call,
            consts: self.consts,
            speculative: self.speculative,
            abandoned: false,
            failed: None,
            input_zone: self.input_zone,
            input_read: false,
        }
    }

    /// The outcome of a lane call made through [`with_lanes`](Self::with_lanes).
    pub(crate) fn outcome(self) -> (bool, Option<EngineError>) {
        (self.abandoned, self.failed)
    }

    /// Take back the outcome of a lane call made through [`with_lanes`](Self::with_lanes).
    pub(crate) fn absorb(&mut self, outcome: (bool, Option<EngineError>)) {
        self.abandoned |= outcome.0;
        if self.failed.is_none() {
            self.failed = outcome.1;
        }
    }

    /// The statement meter this context charges, when it owns one (an aggregate's step or final,
    /// a one-row call).
    pub(crate) fn meter_mut(&mut self) -> Option<&mut Meter> {
        match &mut self.meter {
            CtxMeter::Owned(m) => Some(&mut **m),
            _ => None,
        }
    }

    /// The session parts a database aggregate's function call reads (opdef.rs): the session, the
    /// statement's random state, the aggregate call's input collation and the meter this context
    /// charges.
    #[allow(clippy::type_complexity)]
    pub(crate) fn agg_call_parts(
        &mut self,
    ) -> (
        Option<&'a Engine>,
        Option<&'a StmtRng>,
        Option<&'a HostInputColl>,
        Option<&mut Meter>,
    ) {
        let (exec, rng, coll) = (self.exec, self.rng, self.coll);
        (exec, rng, coll, self.meter_mut())
    }

    /// Whether a speculative call used its context in a way that must happen at replay's point:
    /// the prefetch is then discarded.
    pub(crate) fn abandoned(&self) -> bool {
        self.abandoned
    }

    /// The failure a one-row call raises although its kernel returned success: a context method
    /// failed and the kernel did not return the error. `None` otherwise, and for a speculative call,
    /// whose abandonment its caller handles.
    pub(crate) fn unreported(&mut self) -> Option<EngineError> {
        if self.speculative {
            return None;
        }
        self.failed.take()
    }

    /// The session inputs the registration may read: none (an immutable function or aggregate),
    /// stable (session bindings, the time zone, input collation and transaction clock) or volatile (the random
    /// source too). An aggregate's context reaches the session only where its accumulator was bound
    /// to one ([`AggSession`]); there it reads what its volatility permits.
    fn level(&self) -> u8 {
        let reads = |v: Volatility| match v {
            Volatility::Stable => READS_STABLE,
            Volatility::Volatile => READS_VOLATILE,
            Volatility::Immutable => READS_NONE,
        };
        match self.who {
            Who::Func(f) => reads(f.volatility),
            Who::Agg(_, v) if self.exec.is_some() => reads(v),
            // A type's session-reading input is STABLE (host-types.md §5.1).
            Who::Input(_) => READS_STABLE,
            _ => READS_NONE,
        }
    }

    /// Names the registration in messages ("host function f").
    fn who(&self) -> String {
        match self.who {
            Who::Func(f) => format!("host function {}", f.name),
            Who::Agg(name, _) => format!("host aggregate {name}"),
            Who::Input(name) => format!("the input of host type {name}"),
            Who::None => "host kernel".to_string(),
        }
    }

    /// Record `e` as the call's failure and return it. A failure in a speculative call abandons it
    /// too: replay then calls the kernel row by row, and the error surfaces at its own row.
    pub(crate) fn fail(&mut self, e: EngineError) -> EngineError {
        if self.speculative {
            self.abandoned = true;
        }
        if self.failed.is_none() {
            self.failed = Some(e.clone());
        }
        e
    }

    /// The error of a context method a prepare hook may not use (`0A000`): what it reads or
    /// reserves would happen at resolve instead of where the statement's evaluation reaches it.
    fn not_in_prepare(&mut self, what: &str) -> EngineError {
        let e = EngineError::new(
            SqlState::FeatureNotSupported,
            format!("{}: a prepare hook cannot {what}", self.who()),
        );
        self.fail(e)
    }

    /// Mark a speculative call abandoned (see `speculative`).
    pub(crate) fn abandon(&mut self) -> EngineError {
        self.abandoned = true;
        EngineError::new(
            SqlState::ExternalRoutineException,
            "a speculative host call used its context; it is replayed row by row",
        )
    }

    /// Add `units` to the statement's deterministic cost meter, then check the statement's cost
    /// ceiling and the session's lifetime budget, as jed's own kernels charge their work: past a
    /// ceiling it returns the meter's error (SQLSTATE `54P01` or `54P02`). Charge as the work
    /// proceeds, so a long call stops part-way. The units must be a deterministic function of the
    /// arguments, never of time or memory addresses, so every core charges the same. A negative
    /// count fails with SQLSTATE `22023`.
    pub fn charge(&mut self, units: i64) -> Result<()> {
        if units < 0 {
            let e = EngineError::new(
                SqlState::InvalidParameterValue,
                format!("{}: a charge must be non-negative", self.who()),
            );
            return Err(self.fail(e));
        }
        if self.speculative {
            return Err(self.abandon());
        }
        match &mut self.meter {
            CtxMeter::Owned(m) => {
                m.charge(units);
                if let Err(e) = m.guard() {
                    return Err(self.fail(e));
                }
            }
            // A session-reading input's charge in a store, drained into the store's meter.
            _ => {
                if let Some(iz) = self.input_zone {
                    iz.note_host_charge(units);
                }
            }
        }
        Ok(())
    }

    /// Reserve `bytes` against the statement's scalar allocation allowance (the session's
    /// `max_scalar_bytes`), as jed's amplifying kernels reserve the size of a result before
    /// building it: past the allowance it returns SQLSTATE `54P04`. Reserve before allocating. A
    /// negative count fails with SQLSTATE `22023`.
    pub fn reserve_scalar(&mut self, bytes: i64) -> Result<()> {
        if bytes < 0 {
            let e = EngineError::new(
                SqlState::InvalidParameterValue,
                format!("{}: a reservation must be non-negative", self.who()),
            );
            return Err(self.fail(e));
        }
        if self.consts.is_some() {
            return Err(self.not_in_prepare("reserve scalar bytes"));
        }
        if self.speculative {
            return Err(self.abandon());
        }
        if let CtxMeter::Owned(m) = &mut self.meter
            && let Err(e) = m.reserve_scalar(bytes)
        {
            return Err(self.fail(e));
        }
        Ok(())
    }

    /// The statement's cancellation error (SQLSTATE `57014`) once its operation has been canceled,
    /// else `Ok`. Call it in long loops, as jed's own kernels do.
    pub fn check_cancel(&mut self) -> Result<()> {
        let polled = match &self.meter {
            CtxMeter::Owned(m) => m.poll(),
            CtxMeter::Shared(m) => m.poll(),
            CtxMeter::None => Ok(()),
        };
        polled.map_err(|e| self.fail(e))
    }

    /// Refuse a session input the registration's volatility does not permit (SQLSTATE `38004`).
    fn needs(&mut self, level: u8, input: &str) -> Result<()> {
        if self.level() >= level {
            return Ok(());
        }
        let decl = if level == READS_VOLATILE {
            "VOLATILE"
        } else {
            "STABLE or VOLATILE"
        };
        let e = EngineError::new(
            SqlState::ReadingSqlDataNotPermitted,
            format!(
                "{} reads {input}, which only a {decl} registration may read",
                self.who()
            ),
        );
        Err(self.fail(e))
    }

    /// The executing session's binding store and whether lookup must defer initialization.
    pub(crate) fn session_bindings(
        &mut self,
    ) -> Result<(&'a std::cell::RefCell<crate::SessionBindings>, bool)> {
        if self.consts.is_some() {
            return Err(self.not_in_prepare("read session bindings"));
        }
        self.needs(READS_STABLE, "session bindings")?;
        let Some(exec) = self.exec.filter(|_| !matches!(self.who, Who::Input(_))) else {
            return Err(self.fail(EngineError::new(
                SqlState::FeatureNotSupported,
                format!("{} cannot read session bindings", self.who()),
            )));
        };
        Ok((&exec.session.bindings, self.speculative))
    }

    /// The session time zone's offset from UTC, in seconds east, at the instant `micros`
    /// (microseconds since 1970-01-01 00:00:00 UTC, a `timestamptz`'s value), as jed reads it to
    /// render a `timestamptz`. It charges one `timezone` unit, as a built-in's session-zone lookup
    /// does. Only a STABLE or VOLATILE function, or a type's session-reading input, may read it:
    /// from any other registration it fails with SQLSTATE `38004`.
    pub fn time_zone_offset(&mut self, micros: i64) -> Result<i32> {
        self.needs(READS_STABLE, "the session time zone")?;
        self.charge(COSTS.timezone)?;
        if let Who::Input(_) = self.who {
            // A type's input reads the zone of the session it reads in (UTC with none).
            self.input_read = true;
            let secs = micros.div_euclid(1_000_000);
            return Ok(match self.input_zone {
                Some(iz) => crate::timezone::offset_at_ref(iz.zone(), secs).utoff,
                None => 0,
            });
        }
        Ok(match self.exec {
            Some(exec) => {
                crate::timezone::offset_at_ref(
                    &exec.session.time_zone,
                    micros.div_euclid(1_000_000),
                )
                .utoff
            }
            None => 0,
        })
    }

    /// The name of the call's input collation: the collation its collatable (text) arguments
    /// derive, `"C"` when they derive none, and `""` when no argument is collatable; a type's
    /// session-reading input reads `"C"`. Arguments of two different implicit collations fail with
    /// SQLSTATE `42P22`, as a comparison of them does. Only a STABLE or VOLATILE function, or a
    /// type's session-reading input, may read it: from any other registration it fails with SQLSTATE
    /// `38004`.
    pub fn collation(&mut self) -> Result<String> {
        self.needs(READS_STABLE, "the input collation")?;
        self.input_read = true;
        match self.coll {
            None => Ok(String::new()),
            Some(HostInputColl::Named(name)) => Ok(name.clone()),
            Some(HostInputColl::Indeterminate) => {
                let e = EngineError::new(
                    SqlState::IndeterminateCollation,
                    "could not determine which collation to use for string comparison",
                )
                .hinted(super::error_hint::INDETERMINATE_COLLATION);
                Err(self.fail(e))
            }
        }
    }

    /// The transaction clock, in microseconds since 1970-01-01 00:00:00 UTC: the instant `now()`
    /// returns, read from the environment's clock source once per transaction. Only a STABLE or
    /// VOLATILE function, or a type's session-reading input, may read it: from any other
    /// registration it fails with SQLSTATE `38004`. A session-reading input read where no
    /// transaction runs (an aggregate's `INITCOND`) fails with SQLSTATE `0A000`.
    pub fn transaction_time(&mut self) -> Result<i64> {
        self.needs(READS_STABLE, "the transaction clock")?;
        if self.consts.is_some() {
            return Err(self.not_in_prepare("read the transaction clock"));
        }
        if let Who::Input(_) = self.who {
            self.input_read = true;
            if self.exec.is_none() {
                // A read with no session in scope (an aggregate's INITCOND, read once for every
                // session).
                let e = EngineError::new(
                    SqlState::FeatureNotSupported,
                    format!(
                        "{} reads the transaction clock, which is not available here",
                        self.who()
                    ),
                );
                return Err(self.fail(e));
            }
        }
        let Some(exec) = self.exec else {
            return Ok(0);
        };
        let held;
        let rng = match self.rng {
            Some(r) => r,
            None => {
                held = exec.session.statement_rng();
                &*held
            }
        };
        if self.speculative && !rng.tx_resolved() {
            return Err(self.abandon());
        }
        Ok(rng.transaction_clock_micros(&exec.session.env))
    }

    /// Fill `buf` from the environment's random source, the source `uuidv4` draws from, so a seeded
    /// source makes the call reproducible. Only a VOLATILE function may read it: from any other
    /// registration it fails with SQLSTATE `38004`.
    pub fn random_fill(&mut self, buf: &mut [u8]) -> Result<()> {
        self.needs(READS_VOLATILE, "the random source")?;
        if self.consts.is_some() {
            return Err(self.not_in_prepare("read the random source"));
        }
        if self.speculative {
            return Err(self.abandon());
        }
        if let Some(exec) = self.exec
            && let Err(e) = exec.session.env.fill(buf)
        {
            return Err(self.fail(e));
        }
        Ok(())
    }

    /// The number of arguments the kernel receives: the function's parameter count, or for a
    /// VARIADIC `"any"` function called with a spread, its fixed parameters plus the spread
    /// arguments (extensibility.md §4.2.8). In a host aggregate's step or final, the aggregate
    /// call's argument count (0 for `name(*)`).
    pub fn num_args(&self) -> usize {
        self.call.types.map_or(0, |t| t.args.len())
    }

    /// The resolved static type of argument `i` (0-based) as the kernel receives it: the declared
    /// type of a concrete parameter, and for a family, polymorphic or `"any"` parameter the type the
    /// call bound (an enum's labels, a composite's fields, an array's element type, a range's
    /// subtype, a host type's name and component) — PostgreSQL's `get_fn_expr_argtype`. It
    /// allocates nothing. In a host aggregate's step or final it describes the aggregate call's
    /// argument `i` (a polymorphic aggregate's as the call bound it). Panics when `i` is out of
    /// range, as an index expression does.
    pub fn arg_type(&self, i: usize) -> TypeInfo<'a> {
        let types = self
            .call
            .types
            .expect("jed: HostContext::arg_type: the context has no argument types");
        TypeInfo::of(&types.args[i])
    }

    /// The call's resolved result type: the declared one, or for a generic function the type its
    /// result rule decided for the call (PostgreSQL's `get_call_result_type`). The kernel's result
    /// is checked against it. In a host aggregate's step or final, the aggregate call's result type
    /// (a polymorphic aggregate's as the call bound it).
    pub fn result_type(&self) -> TypeInfo<'a> {
        match self.call.types {
            Some(t) => TypeInfo::of(&t.result),
            None => TypeInfo::default(),
        }
    }

    /// Whether the call passed its VARIADIC parameter as one array with the VARIADIC keyword —
    /// `f(VARIADIC ARRAY[1, 2])` — rather than as a spread of arguments (PostgreSQL's
    /// `get_fn_expr_variadic`). A VARIADIC `"any"` function reads it to tell
    /// `f(VARIADIC ARRAY[1, 2])`, whose one argument is the array of values, from
    /// `f(ARRAY[1, 2])`, whose one value is an array.
    pub fn variadic(&self) -> bool {
        self.call.variadic
    }

    /// The state the function's prepare hook returned for this call (see
    /// [`HostFunction::prepare`]), or `None` when it has none. The state is the call's, made once
    /// per statement execution and shared by every row of it; downcast it to the hook's type.
    pub fn prepared(&self) -> Option<&'a (dyn Any + Send + Sync)> {
        self.call.prepared
    }

    /// The value of argument `i` (0-based) when the call passes a constant there — a literal,
    /// `NULL`, or an omitted parameter's default, converted to its parameter's type — and `None`
    /// when the argument is computed per row (a column, an expression, a bind parameter). It reads
    /// the call's constants in a prepare hook (see [`HostFunction::prepare`]); in a kernel call,
    /// which receives the values, it is `None`.
    pub fn const_arg(&self, i: usize) -> Option<&'a Value> {
        self.consts.and_then(|c| c[i].as_ref())
    }

    /// Argument `j`'s NULL mask in a lane kernel's call: `None` when no row of the lane is NULL,
    /// which is always so for a strict function; for a function declared
    /// [`strict(false)`](crate::HostFunction::strict) with a NULL argument in the batch, one element
    /// per row, `true` for a NULL row, whose value in the lane is its class's zero (`0`, `false`,
    /// `0.0`, `n` zero bytes for `bytes(n)`, and an empty string for `varbytes`). `None` outside a
    /// lane kernel.
    pub fn lane_nulls(&self, j: usize) -> Option<&[bool]> {
        self.lanes.get(j).and_then(LaneCols::nulls)
    }
}

impl std::fmt::Debug for HostContext<'_> {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("HostContext").finish_non_exhaustive()
    }
}
