//! The host kernel call context (spec/design/builtin-registration.md §3.2 item 1, D4;
//! extensibility.md §4.2.4): one [`HostContext`] is passed as the first parameter of every host
//! kernel — a host function's row, batch and lane kernels (and so a host operator's and a registered
//! cast's), and a host aggregate's row step, lane step and final. It reaches the inputs jed's own
//! kernels read: the statement's deterministic meter and scalar-byte allowance, the cancellation
//! check, and, gated by the registration's declared volatility, the session time zone, the call's
//! input collation, the transaction clock and the environment's random source. It offers no catalog
//! access.
//!
//! A context is built on the caller's stack for each kernel call, from references the evaluation
//! already holds, so a call allocates nothing for it (no `Box`, no `Vec`). Mirrors impl/go
//! host_context.go.

use super::*;
use crate::extension::{HostFunction, LaneCols, Volatility};
use crate::seam::StmtRng;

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
    /// A call the batch prefetch makes ahead of replay (extensibility.md §4.2.1): a charge, a
    /// reservation, a time-zone read (which charges), a first transaction-clock read, a random draw
    /// or a failure would happen at a different point than in the one-row evaluation, so it
    /// abandons the prefetch instead, and the engine calls the kernel row by row at replay.
    speculative: bool,
    abandoned: bool,
    /// The first error a method returned, which fails the call even when the kernel returns a
    /// result.
    failed: Option<EngineError>,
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
    Agg(&'a str),
}

/// A host call's input collation (PostgreSQL's `fncollation`, collation.md §1), derived at resolve
/// from the call's collatable arguments: a collation name, or indeterminate (two implicit
/// collations met), which is `42P22` when the kernel reads it.
#[derive(Clone, Debug, PartialEq, Eq)]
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
    /// loop), reading the session through `exec` and `rng`, with input collation `coll`.
    pub(crate) fn for_func(
        f: &'a HostFunction,
        exec: Option<&'a Engine>,
        rng: Option<&'a StmtRng>,
        meter: Option<&'a mut Meter>,
        coll: Option<&'a HostInputColl>,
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
            speculative: false,
            abandoned: false,
            failed: None,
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
            speculative: true,
            abandoned: false,
            failed: None,
        }
    }

    /// The context of one step or final call of host aggregate `name` under `meter`. An aggregate
    /// declares no volatility, so it reads no session input.
    pub(crate) fn for_aggregate(name: &'a str, meter: Option<&'a mut Meter>) -> Self {
        HostContext {
            meter: match meter {
                Some(m) => CtxMeter::Owned(m),
                None => CtxMeter::None,
            },
            exec: None,
            rng: None,
            who: Who::Agg(name),
            coll: None,
            lanes: &[],
            speculative: false,
            abandoned: false,
            failed: None,
        }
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
            speculative: self.speculative,
            abandoned: false,
            failed: None,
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

    /// The session inputs the registration may read: none (an immutable function, and every
    /// aggregate, which declares no volatility), stable (the time zone, the input collation and the
    /// transaction clock) or volatile (the random source too).
    fn level(&self) -> u8 {
        match self.who {
            Who::Func(f) => match f.volatility {
                Volatility::Stable => READS_STABLE,
                Volatility::Volatile => READS_VOLATILE,
                Volatility::Immutable => READS_NONE,
            },
            _ => READS_NONE,
        }
    }

    /// Names the registration in messages ("host function f").
    fn who(&self) -> String {
        match self.who {
            Who::Func(f) => format!("host function {}", f.name),
            Who::Agg(name) => format!("host aggregate {name}"),
            Who::None => "host kernel".to_string(),
        }
    }

    /// Record `e` as the call's failure and return it. A failure in a speculative call abandons it
    /// too: replay then calls the kernel row by row, and the error surfaces at its own row.
    fn fail(&mut self, e: EngineError) -> EngineError {
        if self.speculative {
            self.abandoned = true;
        }
        if self.failed.is_none() {
            self.failed = Some(e.clone());
        }
        e
    }

    /// Mark a speculative call abandoned (see `speculative`).
    fn abandon(&mut self) -> EngineError {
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
        if let CtxMeter::Owned(m) = &mut self.meter {
            m.charge(units);
            if let Err(e) = m.guard() {
                return Err(self.fail(e));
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

    /// The session time zone's offset from UTC, in seconds east, at the instant `micros`
    /// (microseconds since 1970-01-01 00:00:00 UTC, a `timestamptz`'s value), as jed reads it to
    /// render a `timestamptz`. It charges one `timezone` unit, as a built-in's session-zone lookup
    /// does. Only a STABLE or VOLATILE function may read it: from any other registration it fails
    /// with SQLSTATE `38004`.
    pub fn time_zone_offset(&mut self, micros: i64) -> Result<i32> {
        self.needs(READS_STABLE, "the session time zone")?;
        self.charge(COSTS.timezone)?;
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
    /// derive, `"C"` when they derive none, and `""` when no argument is collatable. Arguments of
    /// two different implicit collations fail with SQLSTATE `42P22`, as a comparison of them does.
    /// Only a STABLE or VOLATILE function may read it: from any other registration it fails with
    /// SQLSTATE `38004`.
    pub fn collation(&mut self) -> Result<String> {
        self.needs(READS_STABLE, "the input collation")?;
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
    /// VOLATILE function may read it: from any other registration it fails with SQLSTATE `38004`.
    pub fn transaction_time(&mut self) -> Result<i64> {
        self.needs(READS_STABLE, "the transaction clock")?;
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
