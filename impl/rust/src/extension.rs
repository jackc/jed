// Host extensions (spec/design/extensibility.md §4.2 / §5.1 / §7) — the injection seam a host
// application uses to register its own **scalar functions over existing types**. This is delivery
// step 3 (extensibility.md §14): runtime host functions, resolved + evaluated through the set the
// host registers on its `Environment` (environment.md §5), frozen when the environment is built. Deliberately narrow:
//
//   * Functions ONLY (no host types, no host containers) — they touch the function catalog, not the
//     type catalog, so no `format_version` bump and no persisted-catalog change.
//   * REGISTRY-DECLARED (Model B, extensibility.md §7/§14 step 4) — a host function is declared in
//     the environment and reachable from ad-hoc queries while registered; there is NO SQL DDL for it.
//     An `immutable` function that also carries a `component_id` + `semantic_version` may back a
//     **persisted index expression** (§8.1): the file records the resolved dependency (component id +
//     signature + version) and re-checks it on reopen — a missing / different-component / bumped-version
//     function makes the dependent index unusable (skipped for reads, refused for writes), never a
//     silent stale-key read. A function that is only ever used in ad-hoc queries needs neither
//     `component_id` nor a bumped version.
//   * STRICT — a NULL argument yields NULL without running the kernel, after every argument is
//     evaluated (§4.2); the kernel never sees a NULL. Non-strict host functions are a follow-on.
//   * EXACT scalar signatures — `(name, [ScalarType]) → ScalarType`. Overload resolution matches the
//     resolved argument scalar types exactly; no implicit promotion (a promotion/family-pattern
//     signature is a follow-on). A built-in overload always wins over a host one (§4.2).
//   * BATCHED kernels (§4.2.1) — every host function runs through ONE column-in → column-out batch
//     kernel ABI. A host registers either a batch kernel ([`HostFunction::batched`]) or a single-row
//     kernel ([`HostFunction::new`]), which a batch evaluation loops over. The executor prefetches
//     a batch at the sites that hold a chunk of rows and replays the row-at-a-time evaluation against
//     it, so cost, error order, and results are identical to batch-of-one by construction.
//
// `volatility` is enforced: only `Immutable` admits plan-time constant folding (planner.md §3.7) and
// an index-backing expression. One forward-looking declaration is RECORDED but not yet enforced:
// `cross_core` (governs the determinism ledger / taint containment of §10 — jed has no runtime taint
// mechanism yet, for floats or anything else, so this is carried for the future, not enforced). `cost`
// IS enforced: a host function's declared static weight is charged per call (cost.md §6 design (a)).

use crate::error::{EngineError, Result, SqlState};
use crate::host_type::{DeclaredType, HostTypeRegistry, SigType};
use crate::types::ScalarType;
use crate::value::Value;

/// A host function's planning **volatility** (PostgreSQL's notion). Recorded on registration;
/// only `Immutable` admits plan-time constant folding (planner.md §3.7) and an index-backing
/// expression (extensibility.md §4.2 / §8.1).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Volatility {
    /// Same inputs ⇒ same output, forever (no clock/entropy/state). The only rung that backs an
    /// index expression or is constant-folded.
    Immutable,
    /// Stable within a single statement (may read committed state / settings), not across.
    Stable,
    /// May differ on every call (the safe default).
    Volatile,
}

/// A host scalar-function kernel: maps the evaluated argument values to a result value (or a raised
/// [`EngineError`]). **Strict** — never invoked with a NULL argument (the engine short-circuits
/// NULL→NULL, §4.2). `Send + Sync` so the environment rides the `Send + Sync` [`Database`](crate::Database)
/// handle across threads exactly like the rest of the shared core. The argument slice is the
/// engine's reusable storage, valid only during the call. A kernel returning a host type builds its
/// result from a [`HostTypeHandle`](crate::HostTypeHandle), which resolves nothing per value.
pub type HostKernel = Box<dyn Fn(&[Value]) -> Result<Value> + Send + Sync>;

/// A host **batch** kernel (extensibility.md §4.2.1) — the column-in → column-out ABI every host
/// function is evaluated through. `args` is column-major: `args[j][i]` is argument `j` of row `i`; every
/// column has the same length `n ≥ 1` and holds no NULL (strict — a row with a NULL argument is never
/// sent). The kernel appends one result per row, in row order, to `out` (handed in empty). On `Err`,
/// the number of results it appended is the index of the failing row — the rows before it succeeded —
/// so a batch raises for the same row a single-row call would. Must be the row-wise map of a scalar
/// function: result `i` depends only on row `i`'s arguments. A zero-argument kernel (no columns) is
/// always handed exactly one row. The columns and `out` are the engine's reusable storage, valid
/// only during the call.
pub type HostBatchKernel = Box<dyn Fn(&[Vec<Value>], &mut Vec<Value>) -> Result<()> + Send + Sync>;

/// One registered host scalar function (extensibility.md §4.2). Built with [`HostFunction::new`]
/// (safe defaults: `Volatile`, not cross-core, unit cost) and refined with the builder setters.
pub struct HostFunction {
    /// The exact function name (host-API names are verbatim — grammar.md §3).
    pub(crate) name: String,
    /// The declared argument types as the host wrote them (a scalar, or a type name — a host type's
    /// included, host-types.md §2), resolved into `arg_types` at registration.
    declared_args: Vec<DeclaredType>,
    declared_result: DeclaredType,
    /// The exact argument signature; overload resolution matches resolved arg types by equality
    /// against this (§4.2). Filled at registration.
    pub(crate) arg_types: Vec<SigType>,
    /// The declared result type. The engine checks the kernel's returned value against it.
    pub(crate) result: SigType,
    pub(crate) volatility: Volatility,
    pub(crate) cross_core: bool,
    /// The declared static cost weight (cost.md §6 design (a)), charged once per call. Non-negative.
    pub(crate) cost: i64,
    /// The **component identity** (extensibility.md §7, step 4) — a stable string the host chooses
    /// (e.g. `"com.example.geo/geo_hash"`) that identifies this function's *implementation*
    /// independently of its SQL name. `None` (the default) is fine for an ad-hoc-query-only function;
    /// it is **required** to use the function in a **persisted index expression** (§8.1), where it +
    /// [`semantic_version`](Self::semantic_version) form the resolved dependency the file records and
    /// re-checks on reopen. Two registrations of the same SQL name+signature but *different*
    /// `component_id` are different implementations (a mismatch on reopen makes a dependent index
    /// unusable, never a silent stale-key read).
    pub(crate) component_id: Option<String>,
    /// The **semantic version** (extensibility.md §7) — bump it whenever a change to the function's
    /// results would invalidate values/keys derived from it (a changed formula, a bug fix). A
    /// dependent index persists the version it was built against; a mismatch on reopen forces the
    /// index unusable (rebuild required), never a silent stale-key read. Default `0`.
    pub(crate) semantic_version: u32,
    pub(crate) kernel: Kernel,
}

/// The kernel a host registered — either shape serves every evaluation (§4.2.1): a single-row kernel
/// is looped over a batch, and a batch kernel is handed a one-row batch for a lone call.
pub(crate) enum Kernel {
    Row(HostKernel),
    Batch(HostBatchKernel),
}

/// The reusable column and result storage of a batch-of-one call to a batch kernel
/// ([`HostFunction::call_one`]; extensibility.md §4.2.1 "The call path's floor"). One per thread,
/// taken out of [`CALL_SCRATCH`] for the length of one kernel call and put back after, emptied: the
/// arguments are evaluated (any host call nested in them runs to completion) before it is taken, a
/// kernel that re-enters the engine on the same thread finds the slot empty and works in fresh
/// storage, and another thread has its own — so no two live calls ever share it, and it is never
/// on a plan node that concurrent statements share.
#[derive(Default)]
struct CallScratch {
    cols: Vec<Vec<Value>>,
    out: Vec<Value>,
}

thread_local! {
    static CALL_SCRATCH: std::cell::Cell<CallScratch> = const {
        std::cell::Cell::new(CallScratch {
            cols: Vec::new(),
            out: Vec::new(),
        })
    };
}

/// The addresses of this thread's [`CallScratch`] buffers (its argument columns, its result), so a
/// test can see that batch-of-one calls reuse them.
#[cfg(test)]
pub(crate) fn call_scratch_addresses() -> (Vec<usize>, usize) {
    CALL_SCRATCH.with(|c| {
        let sc = c.take();
        let cols = sc.cols.iter().map(|col| col.as_ptr() as usize).collect();
        let out = sc.out.as_ptr() as usize;
        c.set(sc);
        (cols, out)
    })
}

impl HostFunction {
    /// A host scalar function with a **single-row** kernel and safe defaults — `Volatile`, not
    /// cross-core-deterministic, unit cost. Refine with [`volatility`](Self::volatility) /
    /// [`cross_core`](Self::cross_core) / [`cost`](Self::cost). A batch evaluation calls it once per
    /// row (§4.2.1); use [`batched`](Self::batched) to take a whole column per call instead.
    ///
    /// An argument or result type is a [`ScalarType`] or a type name ([`DeclaredType`]) — a host
    /// type's name once that type is registered (spec/design/host-types.md §2).
    pub fn new<A: Into<DeclaredType>>(
        name: impl Into<String>,
        arg_types: Vec<A>,
        result: impl Into<DeclaredType>,
        kernel: HostKernel,
    ) -> Self {
        HostFunction::with_kernel(name, arg_types, result.into(), Kernel::Row(kernel))
    }

    /// A host scalar function with a **batch** kernel (extensibility.md §4.2.1) — one call per
    /// column of rows rather than per row, which amortizes a per-call boundary (an FFI upcall in a
    /// wrapped core). Same safe defaults as [`new`](Self::new).
    pub fn batched<A: Into<DeclaredType>>(
        name: impl Into<String>,
        arg_types: Vec<A>,
        result: impl Into<DeclaredType>,
        kernel: HostBatchKernel,
    ) -> Self {
        HostFunction::with_kernel(name, arg_types, result.into(), Kernel::Batch(kernel))
    }

    fn with_kernel<A: Into<DeclaredType>>(
        name: impl Into<String>,
        arg_types: Vec<A>,
        result: DeclaredType,
        kernel: Kernel,
    ) -> Self {
        let declared_args: Vec<DeclaredType> = arg_types.into_iter().map(Into::into).collect();
        let scalar = |d: &DeclaredType| match d {
            DeclaredType::Scalar(s) => SigType::Scalar(*s),
            DeclaredType::Named(_) => SigType::Scalar(ScalarType::Text),
        };
        HostFunction {
            name: name.into().to_string(),
            arg_types: declared_args.iter().map(scalar).collect(),
            result: scalar(&result),
            declared_args,
            declared_result: result,
            volatility: Volatility::Volatile,
            cross_core: false,
            cost: 1,
            component_id: None,
            semantic_version: 0,
            kernel,
        }
    }

    /// Declare the planning volatility (default `Volatile`).
    pub fn volatility(mut self, v: Volatility) -> Self {
        self.volatility = v;
        self
    }

    /// Declare the function's results cross-core byte-identical (default `false`). Recorded for the
    /// determinism ledger (§10); not enforced this slice.
    pub fn cross_core(mut self, yes: bool) -> Self {
        self.cross_core = yes;
        self
    }

    /// Declare the per-call static cost weight (default `1`; cost.md §6 design (a)). Must be
    /// non-negative.
    pub fn cost(mut self, weight: i64) -> Self {
        self.cost = weight;
        self
    }

    /// Declare the **component identity** (extensibility.md §7, step 4) — a stable string that names
    /// this function's implementation independently of its SQL name. Required to use the function in a
    /// persisted index expression (§8.1). Default `None`.
    pub fn component_id(mut self, id: impl Into<String>) -> Self {
        self.component_id = Some(id.into());
        self
    }

    /// Declare the **semantic version** (extensibility.md §7) — bump it when a change to the results
    /// would invalidate keys/values derived from the function. A dependent index records this and a
    /// mismatch on reopen forces a rebuild, never a silent stale-key read. Default `0`.
    pub fn semantic_version(mut self, v: u32) -> Self {
        self.semantic_version = v;
        self
    }

    /// Whether the executor may prefetch this function's results in a batch ahead of the row-at-a-time
    /// replay (§4.2.1): a batch kernel (a single-row kernel is looped per row anyway, so prefetching
    /// it would only add work and speculative calls) of any rung but `Volatile`, whose call set must
    /// stay exactly the scalar one.
    pub(crate) fn batchable(&self) -> bool {
        matches!(self.kernel, Kernel::Batch(_)) && self.volatility != Volatility::Volatile
    }

    /// Call the kernel for ONE row (`args` non-NULL, one per parameter) — the batch-of-one path of
    /// every site that does not prefetch. The arguments are converted in place and, for a batch
    /// kernel, moved into a one-row batch built in this thread's reusable call storage
    /// ([`CallScratch`]), so a call allocates nothing for its arguments, columns or result
    /// (extensibility.md §4.2.1 "The call path's floor"). A batch kernel is held to the same shape
    /// rules as [`call_batch_into`](Self::call_batch_into). `args` is left holding NULLs or the
    /// converted values.
    pub(crate) fn call_one(&self, args: &mut [Value]) -> Result<Value> {
        for (i, v) in args.iter_mut().enumerate() {
            *v = self.coerce_arg(i, std::mem::replace(v, Value::Null));
        }
        match &self.kernel {
            Kernel::Row(k) => k(args),
            Kernel::Batch(_) => {
                // Taken (not borrowed) for the call: a kernel that re-enters the engine on this
                // thread finds the slot empty and uses fresh storage, so no two live calls ever
                // share it.
                let mut sc = CALL_SCRATCH.with(std::cell::Cell::take);
                if sc.cols.len() < args.len() {
                    sc.cols.resize_with(args.len(), Vec::new);
                }
                for (col, v) in sc.cols.iter_mut().zip(args.iter_mut()) {
                    col.push(std::mem::replace(v, Value::Null));
                }
                let error = self.call_batch_into(&sc.cols[..args.len()], 1, &mut sc.out);
                let out = match error {
                    Some(e) => Err(e),
                    None => Ok(sc.out.pop().expect("a one-row batch yields one result")),
                };
                // Nothing a call stored outlives it: the buffers keep only their capacity.
                for col in &mut sc.cols {
                    col.clear();
                }
                sc.out.clear();
                CALL_SCRATCH.with(|c| c.set(sc));
                out
            }
        }
    }

    /// Run the kernel over `args` (column-major, `n ≥ 1` rows, no NULLs), appending the results of
    /// the rows it answered, in order, to `out` (the caller's reusable result storage, handed in
    /// empty): all `n`, returning `None`, or the leading rows `0..k` and the error of row `k`, every
    /// later row never computed. Enforces the ABI shape (§4.2.1, all `22000`): a successful return
    /// with too few results fails at the first unanswered row; too many results, or an error after
    /// answering every row, fails at the first row (`out` is then emptied). Results are NOT
    /// type-checked here — the replay does that per row, so a type error surfaces at its own row.
    pub(crate) fn call_batch_into(
        &self,
        args: &[Vec<Value>],
        n: usize,
        out: &mut Vec<Value>,
    ) -> Option<EngineError> {
        // A kernel learns the row count only from its columns, so a zero-argument call is always a
        // one-row batch (§4.2.1).
        debug_assert!(
            !args.is_empty() || n == 1,
            "a zero-argument batch has one row"
        );
        debug_assert!(out.is_empty(), "the result storage is handed in empty");
        let coerced;
        let args = if self.needs_coercion(args) {
            coerced = args
                .iter()
                .enumerate()
                .map(|(i, col)| col.iter().map(|v| self.coerce_arg(i, v.clone())).collect())
                .collect::<Vec<Vec<Value>>>();
            &coerced[..]
        } else {
            args
        };
        let res = match &self.kernel {
            Kernel::Batch(k) => k(args, out),
            Kernel::Row(k) => (|| {
                let mut row = Vec::with_capacity(args.len());
                for i in 0..n {
                    row.clear();
                    row.extend(args.iter().map(|col| col[i].clone()));
                    out.push(k(&row)?);
                }
                Ok(())
            })(),
        };
        let got = out.len();
        if got > n || (got == n && res.is_err()) {
            out.clear();
            return Some(self.shape_error(n, got));
        }
        if got < n {
            return Some(match res {
                Err(e) => e,
                Ok(()) => self.shape_error(n, got),
            });
        }
        None
    }

    fn shape_error(&self, n: usize, got: usize) -> EngineError {
        EngineError::new(
            SqlState::DataException,
            format!(
                "host function {} returned {got} results for a batch of {n} rows",
                self.name
            ),
        )
    }

    /// Convert an argument the coercion pass admitted to this function's declared type
    /// (spec/design/arg-coercion.md §4): an integer for a `decimal` parameter at scale 0, an `f32`
    /// for an `f64` one. Integer widths share one value form, so integer widening needs nothing.
    /// The kernel only ever sees values of its declared types.
    fn coerce_arg(&self, i: usize, v: Value) -> Value {
        match (&self.arg_types[i], v) {
            (SigType::Scalar(ScalarType::Decimal), Value::Int(n)) => {
                Value::Decimal(crate::decimal::Decimal::from_i64(n))
            }
            (SigType::Scalar(ScalarType::Float64), Value::Float32(f)) => {
                Value::Float64(f64::from(f))
            }
            (_, v) => v,
        }
    }

    /// Whether any column of a batch holds a value [`coerce_arg`](Self::coerce_arg) converts.
    fn needs_coercion(&self, args: &[Vec<Value>]) -> bool {
        args.iter()
            .enumerate()
            .any(|(i, col)| match self.arg_types[i] {
                SigType::Scalar(ScalarType::Decimal) => {
                    col.iter().any(|v| matches!(v, Value::Int(_)))
                }
                SigType::Scalar(ScalarType::Float64) => {
                    col.iter().any(|v| matches!(v, Value::Float32(_)))
                }
                _ => false,
            })
    }

    /// Whether this function's signature matches `arg_tys` exactly (arity + per-position type).
    pub(crate) fn signature_matches(&self, arg_tys: &[SigType]) -> bool {
        self.arg_types.len() == arg_tys.len()
            && std::iter::zip(&self.arg_types, arg_tys).all(|(a, b)| a == b)
    }
}

/// The host scalar functions an [`Environment`](crate::Environment) carries (extensibility.md §7,
/// environment.md §5): registered on an [`EnvironmentBuilder`](crate::EnvironmentBuilder) and frozen
/// with the built environment, so every database and session using that environment sees the same
/// functions. Each function is behind an `Arc` so deriving a builder from an environment
/// (`to_builder`) shares the registered functions by reference rather than copying them.
#[derive(Clone, Default)]
pub(crate) struct ExtensionRegistry {
    functions: Vec<std::sync::Arc<HostFunction>>,
    /// The registered entry of each function's host result type, by function id (`None` for a
    /// built-in result), so binding a kernel's host result looks nothing up (extensibility.md
    /// §4.2.1 "The call path's floor"). Rebound whenever an entry is replaced.
    result_entries: Vec<Option<crate::host_type::HostEntry>>,
    /// The host types, casts and operators (spec/design/host-types.md).
    pub(crate) hosts: HostTypeRegistry,
}

impl ExtensionRegistry {
    /// Register a host scalar function. Errors on a **negative cost** (`22023`) or a second function
    /// with an **identical `(name, arg_types)` signature** (`42723` — signature-level, not
    /// name-level: a host may overload a name across argument types, §4.2). A signature that shadows a
    /// built-in is accepted but never reached at resolve (built-ins win, §4.2).
    pub(crate) fn register_function(&mut self, mut f: HostFunction) -> Result<()> {
        if f.cost < 0 {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!("host function {}: cost must be non-negative", f.name),
            ));
        }
        // Resolve the declared type names (a host type must be registered first, host-types.md §2).
        let mut arg_types = Vec::with_capacity(f.declared_args.len());
        for d in &f.declared_args {
            arg_types.push(self.hosts.declared(d).map_err(|_| {
                EngineError::new(
                    SqlState::UndefinedObject,
                    format!(
                        "host function {}: unknown argument type {}",
                        f.name,
                        declared_name(d)
                    ),
                )
            })?);
        }
        let result = self.hosts.declared(&f.declared_result).map_err(|_| {
            EngineError::new(
                SqlState::UndefinedObject,
                format!(
                    "host function {}: unknown result type {}",
                    f.name,
                    declared_name(&f.declared_result)
                ),
            )
        })?;
        f.arg_types = arg_types;
        f.result = result;
        if self
            .functions
            .iter()
            .any(|g| g.name == f.name && g.arg_types == f.arg_types)
        {
            return Err(EngineError::new(
                SqlState::DuplicateFunction,
                format!(
                    "host function {} already registered with this signature",
                    f.name
                ),
            ));
        }
        self.result_entries.push(self.result_entry(&f.result));
        self.functions.push(std::sync::Arc::new(f));
        Ok(())
    }

    /// The registered entry of a host result type (`None` for a built-in one).
    fn result_entry(&self, result: &SigType) -> Option<crate::host_type::HostEntry> {
        match result {
            SigType::Host(h) => self.hosts.host_type(&h.name).cloned(),
            SigType::Scalar(_) => None,
        }
    }

    /// Give a registered host type its GiST opclass (host-types.md §7). The type's entry is
    /// replaced, so the result entries naming it are rebound.
    pub(crate) fn register_gist_opclass(
        &mut self,
        type_name: &str,
        op: crate::host_type::HostGistOpclass,
    ) -> Result<()> {
        self.hosts.register_gist_opclass(type_name, op)?;
        let entries: Vec<_> = self
            .functions
            .iter()
            .map(|f| self.result_entry(&f.result))
            .collect();
        self.result_entries = entries;
        Ok(())
    }

    /// Whether any registered host function has this (exact) name — the resolve-time routing
    /// gate (a host-only name is still routed to scalar-function resolution).
    pub(crate) fn has_function(&self, name: &str) -> bool {
        self.functions.iter().any(|f| f.name == name)
    }

    /// Resolve `(name, arg_types)` to a host-function **id** (a stable index into this frozen
    /// set) by exact scalar signature. `None` ⇒ no host overload (the caller falls through to
    /// `42883`).
    pub(crate) fn resolve(&self, name: &str, arg_tys: &[SigType]) -> Option<usize> {
        self.functions
            .iter()
            .position(|f| f.name == name && f.signature_matches(arg_tys))
    }

    /// Every registered function with this name and arity, with its id, in registration order —
    /// the host candidates of the argument-coercion pass (spec/design/arg-coercion.md §4.2).
    pub(crate) fn overloads<'a>(
        &'a self,
        name: &'a str,
        arity: usize,
    ) -> impl Iterator<Item = (usize, &'a HostFunction)> + 'a {
        self.functions
            .iter()
            .enumerate()
            .filter(move |(_, f)| f.name == name && f.arg_types.len() == arity)
            .map(|(id, f)| (id, f.as_ref()))
    }

    /// The registered function at `id` (an index returned by [`resolve`](Self::resolve); stable for
    /// the frozen environment's lifetime).
    pub(crate) fn function(&self, id: usize) -> &HostFunction {
        &self.functions[id]
    }
}

impl std::fmt::Debug for ExtensionRegistry {
    /// Prints the registered function names (their kernels are opaque `dyn Fn`, so the environment
    /// that carries them can still print).
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("HostFunctions")
            .field(
                "functions",
                &self.functions.iter().map(|g| &g.name).collect::<Vec<_>>(),
            )
            .finish()
    }
}

/// Whether `v` is a valid value for declared scalar result type `ty` — used to check a host
/// kernel's return against its declared `RETURNS` type, so a misbehaving host function cannot leak a
/// wrong-typed value into jed's strict type system (defense of jed's own invariants — the host owns
/// its consequences, CLAUDE.md §13, but jed's codecs/comparators must never see a type violation).
/// `NULL` is always valid (a strict function may still return NULL for non-null args).
pub(crate) fn value_matches_result(v: &Value, sig: &SigType) -> bool {
    let ty = match sig {
        SigType::Host(h) => {
            return match v {
                Value::Null => true,
                Value::Host(hv) => hv.type_name() == h.name,
                _ => false,
            };
        }
        SigType::Scalar(s) => *s,
    };
    match v {
        Value::Null => true,
        Value::Int(_) => matches!(
            ty,
            ScalarType::Int16 | ScalarType::Int32 | ScalarType::Int64
        ),
        Value::Bool(_) => ty == ScalarType::Bool,
        Value::Float32(_) => ty == ScalarType::Float32,
        Value::Float64(_) => ty == ScalarType::Float64,
        Value::Text(_) => ty == ScalarType::Text,
        Value::Bpchar(_) => ty == ScalarType::Bpchar,
        Value::Decimal(_) => ty == ScalarType::Decimal,
        Value::Bytea(_) => ty == ScalarType::Bytea,
        Value::Uuid(_) => ty == ScalarType::Uuid,
        Value::Timestamp(_) => ty == ScalarType::Timestamp,
        Value::Timestamptz(_) => ty == ScalarType::Timestamptz,
        Value::Date(_) => ty == ScalarType::Date,
        Value::Time(_) => ty == ScalarType::Time,
        Value::Interval(_) => ty == ScalarType::Interval,
        Value::Json(_) => ty == ScalarType::Json,
        Value::Jsonb(_) => ty == ScalarType::Jsonb,
        Value::JsonPath(_) => ty == ScalarType::JsonPath,
        // Host scalar functions declare a scalar result; a container/unfetched value never matches.
        Value::Composite(_)
        | Value::Array(_)
        | Value::Range(_)
        | Value::Enum(_)
        | Value::Host(_)
        | Value::Unfetched(_) => false,
    }
}

/// The `22000` of a kernel result not matching the function's declared result type.
fn result_type_error(hf: &HostFunction) -> EngineError {
    EngineError::new(
        SqlState::DataException,
        format!(
            "host function returned a value not matching its declared result type {}",
            match &hf.result {
                SigType::Scalar(s) => format!("{s:?}"),
                SigType::Host(h) => h.name.clone(),
            }
        ),
    )
}

/// A declared type's name, for a registration message.
fn declared_name(d: &DeclaredType) -> String {
    match d {
        DeclaredType::Scalar(s) => s.canonical_name().to_string(),
        DeclaredType::Named(n) => n.clone(),
    }
}

impl ExtensionRegistry {
    /// Register a cast (spec/design/host-types.md §5.2): `42704` for an unknown type, `0A000` when
    /// neither type is a host type, `42P17` when they are the same, `42883` when no function of
    /// exactly that signature is registered, and `42710` when the cast is already registered.
    pub(crate) fn register_cast(
        &mut self,
        source: &str,
        target: &str,
        function: &str,
        context: crate::host_type::CastContext,
    ) -> Result<()> {
        let src = self.hosts.sig_type(source)?;
        let dst = self.hosts.sig_type(target)?;
        if !src.is_host() && !dst.is_host() {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "a cast between two built-in types cannot be registered",
            ));
        }
        if src == dst {
            return Err(EngineError::new(
                SqlState::InvalidObjectDefinition,
                "source data type and target data type are the same",
            ));
        }
        let Some(func) = self.functions.iter().position(|f| {
            f.name == function && f.signature_matches(std::slice::from_ref(&src)) && f.result == dst
        }) else {
            return Err(EngineError::new(
                SqlState::UndefinedFunction,
                format!(
                    "function {function}({}) returning {} does not exist",
                    src.canonical_name(),
                    dst.canonical_name()
                ),
            ));
        };
        if self.hosts.cast(&src, &dst).is_some() {
            return Err(EngineError::new(
                SqlState::DuplicateObject,
                format!(
                    "cast from type {} to type {} already exists",
                    src.canonical_name(),
                    dst.canonical_name()
                ),
            ));
        }
        self.hosts.casts.push(crate::host_type::HostCastEntry {
            source: src,
            target: dst,
            func,
            context,
        });
        Ok(())
    }

    /// Register a host operator (spec/design/extensibility.md §4.2.2): `42601` for a symbol jed does
    /// not lex, `0A000` for one that cannot be overloaded, `42704` for an unknown type, `42883` when
    /// no function of exactly that signature is registered, and `42723` when the operator is already
    /// registered or a built-in operator already accepts the operand types.
    pub(crate) fn register_operator(
        &mut self,
        symbol: &str,
        function: &str,
        left: &str,
        right: &str,
    ) -> Result<()> {
        if !crate::host_type::lexed_binary_symbol(symbol) {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                format!("\"{symbol}\" is not an operator"),
            ));
        }
        if !crate::host_type::overloadable_symbol(symbol) {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!("operator {symbol} cannot be overloaded"),
            ));
        }
        let l = self.hosts.sig_type(left)?;
        let r = self.hosts.sig_type(right)?;
        let sig = [l.clone(), r.clone()];
        let Some(func) = self
            .functions
            .iter()
            .position(|f| f.name == function && f.signature_matches(&sig))
        else {
            return Err(EngineError::new(
                SqlState::UndefinedFunction,
                format!(
                    "function {function}({}, {}) does not exist",
                    l.canonical_name(),
                    r.canonical_name()
                ),
            ));
        };
        let exists = || {
            EngineError::new(
                SqlState::DuplicateFunction,
                format!(
                    "operator {symbol}({}, {}) already exists",
                    l.canonical_name(),
                    r.canonical_name()
                ),
            )
        };
        if self
            .hosts
            .operators
            .iter()
            .any(|o| o.symbol == symbol && o.left == l && o.right == r)
        {
            return Err(exists());
        }
        if crate::executor::builtin_operator_accepts(symbol, &l, &r) {
            return Err(exists());
        }
        self.hosts
            .operators
            .push(crate::host_type::HostOperatorEntry {
                symbol: symbol.to_string(),
                left: l,
                right: r,
                func,
            });
        Ok(())
    }

    /// Check host function `id`'s returned value against its declared result (the checked-result
    /// rule, extensibility.md §4.2; a host value of another type, or any non-host value for a host
    /// result, is `22000`), and bind a host result to the registered type (host-types.md §3). A
    /// value a kernel built by name or from a [`HostTypeHandle`](crate::HostTypeHandle) carries a
    /// name-only entry; re-tagging it compares the entry and the name — it looks nothing up
    /// (§4.2.1 "The call path's floor").
    pub(crate) fn checked_result(&self, id: usize, out: Value) -> Result<Value> {
        let hf = &self.functions[id];
        match (out, &self.result_entries[id]) {
            (Value::Host(h), Some(e)) => {
                if std::sync::Arc::ptr_eq(&h.ty.0, &e.0) {
                    return Ok(Value::Host(h));
                }
                if h.ty.name != e.name {
                    return Err(result_type_error(hf));
                }
                // Bind it to the declared type, checking what its class can hold (host-types.md
                // §2.1).
                crate::host_type::bind_host(Value::Host(h), e)
            }
            (out, _) => {
                if !value_matches_result(&out, &hf.result) {
                    return Err(result_type_error(hf));
                }
                Ok(out)
            }
        }
    }

    /// A signature type as a file records it: a host type's identity and layout as the type is
    /// registered now — its GiST flag included, which a type gains after the functions over it are
    /// registered (host-types.md §7, §8).
    pub(crate) fn persisted_sig(&self, t: &SigType) -> SigType {
        match t {
            SigType::Host(h) => match self.hosts.host_type(&h.name) {
                Some(e) => SigType::of_entry(e),
                None => t.clone(),
            },
            SigType::Scalar(_) => t.clone(),
        }
    }

    /// The registered entry of a host signature type (a placeholder when not registered).
    pub(crate) fn sig_entry(&self, t: &SigType) -> Option<crate::host_type::HostEntry> {
        match t {
            SigType::Host(h) => Some(match self.hosts.host_type(&h.name) {
                Some(e) => e.clone(),
                None => crate::host_type::HostTypeEntry::placeholder(
                    &h.name,
                    &h.component_id,
                    h.version,
                    h.layout,
                    "it is not registered",
                ),
            }),
            SigType::Scalar(_) => None,
        }
    }
}
