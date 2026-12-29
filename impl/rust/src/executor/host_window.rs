//! Window functions a host registers (spec/design/builtin-registration.md §3.4 item 5;
//! extensibility.md §4.2.10): PostgreSQL's WINDOW functions, whose kernel is called once per row of
//! each window partition, in the partition's order, and reads the partition through a window
//! accessor (PostgreSQL's WindowObject): the partition's row count and the current position, an
//! argument's value at a row picked relative to the current row, the partition's head or tail, or
//! the current row's frame, the peer groups, and state kept for the partition. The window stage
//! already holds every partition's rows (window.md §5.2), so the accessor holds nothing more than
//! jed's own lag and first_value do: each argument value read is evaluated once per row and kept for
//! the rest of the partition, charged to query memory as their operand caches are.
//!
//! A window function is called only with OVER. Its strictness has no effect: the kernel reads NULL
//! arguments as values, as PostgreSQL calls a window function whatever its proisstrict. Each row
//! charges window_result plus the declared cost, guarded; each argument value the kernel reads
//! charges one window_frame_step. Mirrors impl/go/host_window.go.

use super::*;
use crate::ast::FrameExclusion;
use crate::cost::StateCharge;
use crate::extension::{HostFunction, Kernel, coerce_sig_arg};
use std::any::Any;

/// Where a [`HostWindow`] read counts its offset from: PostgreSQL's `WINDOW_SEEK_CURRENT`,
/// `WINDOW_SEEK_HEAD` and `WINDOW_SEEK_TAIL`.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
#[repr(u8)]
pub enum WindowSeek {
    /// Counts from the current row: offset -1 is the row before it.
    Current = 0,
    /// Counts from the first row (of the partition, or of the frame): offset 0 is it.
    Head = 1,
    /// Counts back from the last row (of the partition, or of the frame): offset 0 is it, -1 the
    /// row before it.
    Tail = 2,
}

/// A window function's declared frame sensitivity (its kernel is the function's
/// [`Kernel::Window`]).
#[derive(Clone, Copy, Debug)]
pub(crate) struct HostWindowInfo {
    pub(crate) frame_sensitive: bool,
}

/// Complete a host function's registration with its window facts (`register_function`'s step after
/// its set-returning output): frame sensitivity on another function is 22023; a prepare hook or a
/// size-scaled cost on a window function 0A000.
pub(crate) fn resolve_host_window(f: &mut HostFunction) -> Result<()> {
    if !matches!(f.kernel, Kernel::Window(_)) {
        if f.frame_declared {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!(
                    "host function {}: only a window function is frame-sensitive",
                    f.name
                ),
            ));
        }
        return Ok(());
    }
    if f.prepare.is_some() {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            format!(
                "host function {}: a window function cannot have a prepare hook",
                f.name
            ),
        ));
    }
    if f.per_byte != 0 {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            format!(
                "host function {}: a window function cannot have a size-scaled cost",
                f.name
            ),
        ));
    }
    f.window = Some(HostWindowInfo {
        frame_sensitive: f.frame_sensitive,
    });
    Ok(())
}

/// `register_kernel`'s window rules: frame sensitivity on another kernel is 22023; a prepare hook or
/// a size-scaled cost on a window kernel 0A000.
pub(crate) fn check_window_kernel(
    name: &str,
    window: bool,
    frame_declared: bool,
    prepare: bool,
    per_byte: i64,
) -> Result<()> {
    if !window {
        if frame_declared {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!("kernel {name}: only a window kernel is frame-sensitive"),
            ));
        }
        return Ok(());
    }
    if prepare {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            format!("kernel {name}: a window kernel cannot have a prepare hook"),
        ));
    }
    if per_byte != 0 {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            format!("kernel {name}: a window kernel cannot have a size-scaled cost"),
        ));
    }
    Ok(())
}

// ---- resolution ---------------------------------------------------------------------------------

/// Resolve a window call `f(…) OVER (…)` against the window functions of its name, as a scalar call
/// resolves against the scalar ones (exact signature, argument coercion, the bare-literal retry,
/// named notation and defaults), its arguments in `sub` (the window arguments' context, window.md
/// §5.1). PostgreSQL's `f(*)` calls a window function of no arguments. It returns the call node,
/// whose args are the arguments in parameter order (the window stage evaluates them at the rows the
/// kernel reads), or `None` when no function of the name takes the call.
#[inline(never)]
#[allow(clippy::too_many_arguments)]
pub(crate) fn resolve_host_window_call(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    star: bool,
    variadic: bool,
    sub: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<Option<(RExpr, ResolvedType)>> {
    let (args, arg_names) = if star {
        (&[][..], None)
    } else {
        (args, arg_names)
    };
    check_named_call(arg_names, variadic)?;
    let registry = host_registry(scope);
    let forms = call_forms_of(
        registry,
        name,
        args.len(),
        arg_names,
        variadic,
        FuncKind::Window,
    );
    if forms.is_empty() {
        return Ok(None);
    }
    let mut rargs = Vec::with_capacity(args.len());
    let mut tys = Vec::with_capacity(args.len());
    for a in args {
        let (r, t) = resolve_arg(scope, a, None, sub, params)?;
        rargs.push(r);
        tys.push(t);
    }
    let sig_of = |k: usize| forms[k].arg_types.as_ref();
    let found = if let Some(k) = host_exact_sig_match(&sig_of, &form_indexes(&forms), &tys) {
        Some(finish_host_call(
            scope, name, &forms[k], rargs, None, false, params,
        )?)
    } else if let Some(r) = resolve_coerced_call_with(
        scope, name, args, &forms, false, &mut rargs, &tys, sub, params,
    )? {
        Some(r)
    } else if let Some(literals) = bare_string_literals(args) {
        resolve_host_literal_call(
            scope, name, args, &forms, rargs, &tys, &literals, false, sub, params,
        )?
    } else {
        None
    };
    let Some((mut r, t)) = found else {
        return Ok(None);
    };
    // The call's input collation (HostContext::collation), from its arguments as written.
    complete_host_call(scope, params, &mut r, args.iter())?;
    Ok(Some((r, t)))
}

/// The error of a window call no window function of its name takes.
pub(crate) fn host_window_no_match(
    scope: &Scope,
    name: &str,
    arg_names: Option<&[Option<String>]>,
) -> EngineError {
    if named_call(arg_names) {
        return named_call_no_match(host_registry(scope), name, arg_names);
    }
    no_func_overload(name)
}

/// A window function called without OVER (PostgreSQL's 42809).
pub(crate) fn window_requires_over(name: &str) -> EngineError {
    EngineError::new(
        SqlState::WrongObjectType,
        format!("window function {name} requires an OVER clause"),
    )
}

// ---- execution ----------------------------------------------------------------------------------

/// One partition as a host window function's kernel reads it: its rows in the window's order, the
/// call's arguments, the peer groups and the frame, and the argument values read so far.
pub(crate) struct WinPart<'p> {
    f: &'p HostFunction,
    frame_sensitive: bool,
    rows: &'p [Row],
    ordered: &'p [usize],
    args: &'p [RExpr],
    sigs: &'p [SigType],
    env: &'p EvalEnv<'p>,
    peers: FrameCtx<'p>,
    frame: &'p Option<ResolvedFrame>,
    exclude: FrameExclusion,
    /// `vals[a][p]` is argument `a`'s value at position `p`, evaluated the first time a read reaches
    /// it; `cache` holds their query-memory charge, released when the partition is done.
    vals: Vec<Vec<Option<Value>>>,
    cache: StateCharge,
    state: Option<Box<dyn Any + Send>>,
}

/// A window function's view of its partition, PostgreSQL's WindowObject, handed to its kernel
/// ([`HostWindowKernel`](crate::HostWindowKernel)): valid only during one kernel call. Positions are
/// 0-based within the partition, in its order. A method that fails returns an error the kernel must
/// return; the call fails with it even if the kernel does not.
pub struct HostWindow<'c, 'p> {
    ctx: HostContext<'c>,
    part: &'c mut WinPart<'p>,
    pos: usize,
    /// The current row's frame `[lo, hi)`, computed at its first frame read (`framed`).
    lo: usize,
    hi: usize,
    framed: bool,
}

/// Compute host window function `spec`'s value for every row of one sorted partition (`ordered`:
/// row indices in the window's order) into `results`. Each row charges window_result plus the
/// declared cost, guarded, before its kernel call; the kernel's reads charge their own.
#[allow(clippy::too_many_arguments)]
pub(crate) fn run_host_window(
    spec: &WindowSpec,
    rows: &[Row],
    ordered: &[usize],
    coll_keys: &[Vec<Option<Vec<u8>>>],
    results: &mut [Value],
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<()> {
    let call = spec.host.as_deref().expect("a host window function's call");
    let RExpr::HostFunc {
        id,
        cost,
        coll,
        generic,
        info,
        ..
    } = call
    else {
        unreachable!("a host window function's call node")
    };
    let reg = env.exec.session.env.functions();
    let f = call.host_entry(reg);
    let Kernel::Window(kernel) = &f.kernel else {
        unreachable!("a window function's kernel")
    };
    let sigs = generic
        .as_deref()
        .map_or(f.arg_types.as_slice(), |g| &g.args);
    let mut part = WinPart {
        f,
        frame_sensitive: f.window.is_some_and(|w| w.frame_sensitive),
        rows,
        ordered,
        args: &spec.args,
        sigs,
        env,
        peers: FrameCtx::new(ordered, rows, &spec.order, coll_keys),
        frame: &spec.frame,
        exclude: spec
            .frame
            .as_ref()
            .map_or(FrameExclusion::NoOthers, |fr| fr.exclude),
        vals: vec![Vec::new(); spec.args.len()],
        cache: meter.state_charge(),
        state: None,
    };
    for pos in 0..ordered.len() {
        meter.checkpoint()?;
        meter.charge(COSTS.window_result.saturating_add(*cost));
        meter.guard()?;
        let out = {
            let view = HostCallView::of(f, info.as_deref());
            let ctx = HostContext::for_func(
                f,
                Some(env.exec),
                Some(env.rng),
                Some(&mut *meter),
                coll.as_deref(),
                view,
            );
            let mut w = HostWindow {
                ctx,
                part: &mut part,
                pos,
                lo: 0,
                hi: 0,
                framed: false,
            };
            let out = kernel(&mut w);
            match (out, w.ctx.unreported()) {
                (Ok(_), Some(e)) => Err(e),
                (out, _) => out,
            }
        }?;
        meter.poll()?;
        let out = super::eval::check_host_out(reg, f, *id, generic.as_deref(), out)?;
        results[ordered[pos]] = out;
    }
    part.cache.release_all();
    Ok(())
}

impl<'c, 'p> HostWindow<'c, 'p> {
    /// The call's context ([`HostContext`]): charge, the session inputs the volatility permits, and
    /// the argument and result types, as for a scalar function.
    pub fn context(&mut self) -> &mut HostContext<'c> {
        &mut self.ctx
    }

    /// The number of rows in the current partition (PostgreSQL's `WinGetPartitionRowCount`).
    pub fn partition_row_count(&self) -> i64 {
        self.part.ordered.len() as i64
    }

    /// The current row's position in its partition, 0 for the first row (PostgreSQL's
    /// `WinGetCurrentPosition`).
    pub fn current_position(&self) -> i64 {
        self.pos as i64
    }

    /// Argument `arg`'s value (0-based) at the current row (PostgreSQL's `WinGetFuncArgCurrent`).
    /// It charges one window_frame_step.
    pub fn arg_current(&mut self, arg: usize) -> Result<Value> {
        self.read(arg, self.pos)
    }

    /// Argument `arg`'s value (0-based) at the row `offset` rows from `seek` — the current row, the
    /// partition's first row (offset ≥ 0) or its last row (offset ≤ 0); `None` for a row outside the
    /// partition (PostgreSQL's `WinGetFuncArgInPartition` and its `isout`). A row read charges one
    /// window_frame_step. An argument out of range fails with SQLSTATE `22023`.
    pub fn arg_in_partition(
        &mut self,
        arg: usize,
        offset: i64,
        seek: WindowSeek,
    ) -> Result<Option<Value>> {
        let np = self.part.ordered.len() as i64;
        let base = match seek {
            WindowSeek::Current => self.pos as i64,
            WindowSeek::Head => 0,
            WindowSeek::Tail => np - 1,
        };
        self.check_arg(arg)?;
        if offset < -np || offset > np {
            return Ok(None);
        }
        let p = base + offset;
        if p < 0 || p >= np {
            return Ok(None);
        }
        self.read(arg, p as usize).map(Some)
    }

    /// Argument `arg`'s value (0-based) at the row `offset` rows from the start
    /// ([`WindowSeek::Head`], offset ≥ 0) or the end ([`WindowSeek::Tail`], offset ≤ 0) of the
    /// current row's frame, counting only the rows its EXCLUDE clause keeps; `None` for a row outside
    /// the frame (PostgreSQL's `WinGetFuncArgInFrame`). A row read charges one window_frame_step.
    /// Only a frame-sensitive function reads its frame (SQLSTATE `0A000` otherwise);
    /// [`WindowSeek::Current`], which PostgreSQL does not support here either, or an argument out of
    /// range is `22023`.
    pub fn arg_in_frame(
        &mut self,
        arg: usize,
        offset: i64,
        seek: WindowSeek,
    ) -> Result<Option<Value>> {
        self.need_frame()?;
        if seek == WindowSeek::Current {
            return Err(self.misuse(format!(
                "window seek {} is not supported for a frame read: use the frame's head or tail",
                seek as u8
            )));
        }
        self.check_arg(arg)?;
        let Some(p) = self.frame_row(offset, seek) else {
            return Ok(None);
        };
        self.read(arg, p).map(Some)
    }

    /// The current row's frame as partition positions `[start, end)`, before its EXCLUDE clause
    /// drops any row ([`arg_in_frame`](Self::arg_in_frame) skips those); an empty frame has `end ==
    /// start`. With no frame clause the frame is the default: through the current row's last peer
    /// with an ORDER BY, the whole partition without. Only a frame-sensitive function reads its
    /// frame (SQLSTATE `0A000` otherwise).
    pub fn frame_bounds(&mut self) -> Result<(i64, i64)> {
        self.need_frame()?;
        Ok((self.lo as i64, self.hi as i64))
    }

    /// The current row's peer group as partition positions `[start, end)`: the rows equal to it on
    /// the window's ORDER BY, the whole partition when it has none (window.md §3).
    pub fn peer_group(&self) -> (i64, i64) {
        (
            self.part.peers.peer_start[self.pos] as i64,
            self.part.peers.peer_end[self.pos] as i64,
        )
    }

    /// Whether the rows at partition positions `a` and `b` are peers — equal on the window's ORDER BY
    /// (PostgreSQL's `WinRowsArePeers`). A position outside the partition fails with SQLSTATE
    /// `22023`.
    pub fn rows_are_peers(&mut self, a: i64, b: i64) -> Result<bool> {
        let np = self.part.ordered.len() as i64;
        if a < 0 || a >= np || b < 0 || b >= np {
            return Err(self.misuse(format!(
                "position {a} or {b} is outside the partition of {np} rows"
            )));
        }
        Ok(self.part.peers.group_of[a as usize] == self.part.peers.group_of[b as usize])
    }

    /// The state [`set_partition_state`](Self::set_partition_state) last stored during the current
    /// partition, `None` at its first row (PostgreSQL's `WinGetPartitionLocalMemory`).
    pub fn partition_state(&mut self) -> Option<&mut (dyn Any + Send)> {
        self.part.state.as_deref_mut()
    }

    /// Store `v` for the kernel's later calls in the current partition; the next partition starts
    /// with none.
    pub fn set_partition_state(&mut self, v: Box<dyn Any + Send>) {
        self.part.state = Some(v);
    }

    /// A 22023 failure of a window accessor call, recorded as the call's.
    fn misuse(&mut self, msg: String) -> EngineError {
        let e = EngineError::new(
            SqlState::InvalidParameterValue,
            format!("host function {}: {msg}", self.part.f.name),
        );
        self.ctx.fail(e)
    }

    /// Refuse an argument index out of range (22023).
    fn check_arg(&mut self, arg: usize) -> Result<()> {
        let n = self.part.args.len();
        if arg >= n {
            return Err(self.misuse(format!("argument {arg} is out of range: the call has {n}")));
        }
        Ok(())
    }

    /// Refuse a frame read by a function not declared frame-sensitive (0A000), and compute the
    /// current row's frame bounds at its first frame read.
    fn need_frame(&mut self) -> Result<()> {
        if !self.part.frame_sensitive {
            let e = EngineError::new(
                SqlState::FeatureNotSupported,
                format!(
                    "host function {} reads its frame, which only a frame-sensitive window function may read",
                    self.part.f.name
                ),
            );
            return Err(self.ctx.fail(e));
        }
        if !self.framed {
            let (lo, hi) = match self.part.peers.bounds(self.pos, self.part.frame) {
                Ok(b) => b,
                Err(e) => return Err(self.ctx.fail(e)),
            };
            // An empty frame is [lo, lo), whatever bound passed the other.
            self.lo = lo;
            self.hi = hi.max(lo);
            self.framed = true;
        }
        Ok(())
    }

    /// The partition position of the frame row `offset` rows from `seek`, counting only the rows the
    /// EXCLUDE clause keeps (PostgreSQL's `WinGetFuncArgInFrame`): the excluded rows are at most two
    /// ranges of the current row's peer group, so the position is computed, not walked.
    fn frame_row(&self, offset: i64, seek: WindowSeek) -> Option<usize> {
        let (lo, hi) = (self.lo, self.hi);
        let mut ex = [(0usize, 0usize); 2];
        let mut n = 0;
        let mut add = |a: usize, b: usize| {
            let (a, b) = (a.max(lo), b.min(hi));
            if a < b {
                ex[n] = (a, b);
                n += 1;
            }
        };
        let peers = &self.part.peers;
        let (ps, pe) = (peers.peer_start[self.pos], peers.peer_end[self.pos]);
        match self.part.exclude {
            FrameExclusion::NoOthers => {}
            FrameExclusion::CurrentRow => add(self.pos, self.pos + 1),
            FrameExclusion::Group => add(ps, pe),
            FrameExclusion::Ties => {
                add(ps, self.pos);
                add(self.pos + 1, pe);
            }
        }
        let mut kept = (hi - lo) as i64;
        for &(a, b) in &ex[..n] {
            kept -= (b - a) as i64;
        }
        let mut k = offset;
        if seek == WindowSeek::Tail {
            if offset > 0 || offset < -kept {
                return None;
            }
            k = kept - 1 + offset;
        }
        if k < 0 || k >= kept {
            return None;
        }
        let mut p = lo + k as usize;
        for &(a, b) in &ex[..n] {
            if p >= a {
                p += b - a;
            }
        }
        Some(p)
    }

    /// Argument `arg`'s value at partition position `p`: evaluated against that row the first time
    /// and kept for the partition, its query memory charged as an operand cache's (memory.md §6.8),
    /// and converted to the parameter's declared type as a scalar call's argument is. Each read
    /// charges one window_frame_step, guarded.
    fn read(&mut self, arg: usize, p: usize) -> Result<Value> {
        self.check_arg(arg)?;
        let part = &mut *self.part;
        let m = self.ctx.meter_mut().expect("a window call is metered");
        m.charge(COSTS.window_frame_step);
        let got = (|| -> Result<Value> {
            m.guard()?;
            if part.vals[arg].is_empty() {
                part.vals[arg] = vec![None; part.ordered.len()];
            }
            if let Some(v) = &part.vals[arg][p] {
                return Ok(v.clone());
            }
            let mut v = part.args[arg].eval(&part.rows[part.ordered[p]], part.env, m)?;
            if let Some(t) = part.sigs.get(arg) {
                v = coerce_sig_arg(t, v);
            }
            part.cache.reserve(m, crate::memsize::value_bytes(&v))?;
            part.vals[arg][p] = Some(v.clone());
            Ok(v)
        })();
        got.map_err(|e| self.ctx.fail(e))
    }
}

impl std::fmt::Debug for HostWindow<'_, '_> {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("HostWindow").finish_non_exhaustive()
    }
}
