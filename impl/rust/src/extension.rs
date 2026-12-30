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
//   * STRICT by default — a NULL argument yields NULL without running the kernel, after every
//     argument is evaluated (§4.2). A function declared `strict(false)` (PostgreSQL's CALLED ON NULL
//     INPUT) receives NULL arguments (builtin-registration.md §3.1 item 3).
//   * A CALL CONTEXT — every kernel takes a `&mut HostContext` first (executor/host_context.rs,
//     builtin-registration.md §3.2 item 1, D4).
//   * EXACT scalar signatures — `(name, [ScalarType]) → ScalarType`. Overload resolution matches the
//     resolved argument scalar types exactly; no implicit promotion (a promotion/family-pattern
//     signature is a follow-on). A built-in overload always wins over a host one (§4.2).
//   * BATCHED kernels (§4.2.1) — every host function runs through ONE column-in → column-out batch
//     kernel ABI. A host registers a batch kernel ([`HostFunction::batched`]), a lane kernel over
//     typed columns ([`HostFunction::lanes`], §4.2.1 "Lane kernels"), or a single-row kernel
//     ([`HostFunction::new`]), which a batch evaluation loops over. The executor prefetches
//     a batch at the sites that hold a chunk of rows and replays the row-at-a-time evaluation against
//     it, so cost, error order, and results are identical to batch-of-one by construction.
//
// `volatility` is read by the planner (folding, index admission, plan-time constants, batch
// prefetch); `traps` and `preserves_equality` by the safe-conjunct gate and body pushdown
// (planner.md §3.2, §3.5; builtin-registration.md §3.3 item 1). `cost` IS enforced: a host function's declared static weight is charged per call
// (cost.md §6 design (a)), plus a declared per-byte charge over the arguments' sizes (design (b),
// `size_cost`), and a kernel may charge as it works through its context (design (c)).
// extensibility.md §10's cross-core declaration and its taint are design only, not built, so the API
// has no such declaration.

use crate::error::{EngineError, Result, SqlState};
use crate::executor::{GenSlot, HostContext};
use crate::host_aggregate::host_kind_conflict;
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
/// [`EngineError`]). The first parameter is the call's context ([`HostContext`]). A function is
/// **strict** by default — never invoked with a NULL argument (the engine short-circuits NULL→NULL,
/// §4.2); one declared [`strict(false)`](HostFunction::strict) receives NULL arguments as
/// [`Value::Null`]. `Send + Sync` so the environment rides the `Send + Sync`
/// [`Database`](crate::Database) handle across threads exactly like the rest of the shared core. The
/// context and the argument slice are the engine's, valid only during the call. A kernel returning a
/// host type builds its result from a [`HostTypeHandle`](crate::HostTypeHandle), which resolves
/// nothing per value.
pub type HostKernel = Box<dyn Fn(&mut HostContext<'_>, &[Value]) -> Result<Value> + Send + Sync>;

/// A host **batch** kernel (extensibility.md §4.2.1) — the column-in → column-out ABI every host
/// function is evaluated through. The first parameter is the call's context, one for the whole batch
/// ([`HostContext`]). `args` is column-major: `args[j][i]` is argument `j` of row `i`; every column has
/// the same length `n ≥ 1`. A strict function's columns hold no NULL (a row with a NULL argument is
/// never sent); one declared [`strict(false)`](HostFunction::strict) receives its NULL arguments as
/// [`Value::Null`] in the columns. The kernel appends one result per row, in row order, to `out` (handed in empty). On `Err`,
/// the number of results it appended is the index of the failing row — the rows before it succeeded —
/// so a batch raises for the same row a single-row call would. Must be the row-wise map of a scalar
/// function: result `i` depends only on row `i`'s arguments. A zero-argument kernel (no columns) is
/// always handed exactly one row. The columns and `out` are the engine's reusable storage, valid
/// only during the call.
pub type HostBatchKernel =
    Box<dyn Fn(&mut HostContext<'_>, &[Vec<Value>], &mut Vec<Value>) -> Result<()> + Send + Sync>;

/// One argument of a [`HostLaneKernel`] (extensibility.md §4.2.1 "Lane kernels"): the argument's
/// values for every row of the call, as a typed column with no per-value boxing. The variant follows
/// the layout class of the argument's declared type, built-in or host alike:
///
/// * `bool` (boolean): [`Lane::Bool`].
/// * `int16`, `int32`, `int64`: [`Lane::I16`], [`Lane::I32`] or [`Lane::I64`], holding each value as
///   its class carries it — an integer, a `date`'s days since 1970-01-01, a `timestamp`'s or
///   `timestamptz`'s microseconds since 1970-01-01 00:00:00, a `time`'s microseconds since
///   midnight, an integer host type's value.
/// * `float32` (real), `float64` (double precision): [`Lane::F32`] or [`Lane::F64`].
/// * `bytes(n)`: [`Lane::Fixed`], every row's `n` bytes back to back with `stride` = `n`, so row `i`
///   is `bytes[i*n .. (i+1)*n]` — a `uuid`'s 16 bytes, a bytes host type's body.
/// * `varbytes`: [`Lane::Var`], every row's content back to back in `blob`, where row `i` is
///   `blob[ends[i-1] .. ends[i]]` with `ends[-1]` read as 0 — `text` and `bpchar` as UTF-8, a
///   `bytea`'s bytes, `json` and `jsonpath` as text, a varbytes host type's body.
///
/// The `interval`, `decimal` and `jsonb` classes have no lane form. A strict function's lanes hold
/// no NULL. For a function declared [`strict(false)`](HostFunction::strict), a NULL row holds its
/// class's zero and is marked in the lane's NULL mask, which the kernel reads from its context
/// ([`HostContext::lane_nulls`]). A lane borrows the engine's reusable storage, valid only during the
/// call. The `as_*` accessors read a lane of a known class
/// (an empty slice for a lane of another class), and [`row`](Lane::row) reads one row of a
/// `bytes(n)` or `varbytes` lane.
#[derive(Clone, Copy, Debug)]
pub enum Lane<'a> {
    /// Boolean values.
    Bool(&'a [bool]),
    /// Signed 16-bit values.
    I16(&'a [i16]),
    /// Signed 32-bit values.
    I32(&'a [i32]),
    /// Signed 64-bit values.
    I64(&'a [i64]),
    /// Single-precision values.
    F32(&'a [f32]),
    /// Double-precision values.
    F64(&'a [f64]),
    /// Fixed-width byte values.
    Fixed {
        /// Concatenated values.
        bytes: &'a [u8],
        /// Bytes per value.
        stride: usize,
    },
    /// Variable-length byte values.
    Var {
        /// Concatenated values.
        blob: &'a [u8],
        /// Exclusive end offsets.
        ends: &'a [u32],
    },
}

impl<'a> Lane<'a> {
    /// The lane's row count.
    pub fn len(&self) -> usize {
        match self {
            Lane::Bool(v) => v.len(),
            Lane::I16(v) => v.len(),
            Lane::I32(v) => v.len(),
            Lane::I64(v) => v.len(),
            Lane::F32(v) => v.len(),
            Lane::F64(v) => v.len(),
            Lane::Fixed { bytes, stride } => bytes.len() / (*stride).max(1),
            Lane::Var { ends, .. } => ends.len(),
        }
    }

    /// Whether the lane has no rows (never, for a lane the engine hands a kernel).
    pub fn is_empty(&self) -> bool {
        self.len() == 0
    }

    /// A `bool` lane's values; empty for another class.
    pub fn as_bool(&self) -> &'a [bool] {
        match self {
            Lane::Bool(v) => v,
            _ => &[],
        }
    }

    /// An `int16` lane's values; empty for another class.
    pub fn as_i16(&self) -> &'a [i16] {
        match self {
            Lane::I16(v) => v,
            _ => &[],
        }
    }

    /// An `int32` lane's values; empty for another class.
    pub fn as_i32(&self) -> &'a [i32] {
        match self {
            Lane::I32(v) => v,
            _ => &[],
        }
    }

    /// An `int64` lane's values; empty for another class.
    pub fn as_i64(&self) -> &'a [i64] {
        match self {
            Lane::I64(v) => v,
            _ => &[],
        }
    }

    /// A `float32` lane's values; empty for another class.
    pub fn as_f32(&self) -> &'a [f32] {
        match self {
            Lane::F32(v) => v,
            _ => &[],
        }
    }

    /// A `float64` lane's values; empty for another class.
    pub fn as_f64(&self) -> &'a [f64] {
        match self {
            Lane::F64(v) => v,
            _ => &[],
        }
    }

    /// Row `i`'s bytes of a `bytes(n)` or `varbytes` lane; empty for another class. Panics when `i`
    /// is not a row of the lane.
    pub fn row(&self, i: usize) -> &'a [u8] {
        match *self {
            Lane::Fixed { bytes, stride } => &bytes[i * stride..(i + 1) * stride],
            Lane::Var { blob, ends } => {
                let start = if i == 0 { 0 } else { ends[i - 1] as usize };
                &blob[start..ends[i] as usize]
            }
            _ => &[],
        }
    }
}

/// The output of a [`HostLaneKernel`]: room for one result per row, in the layout class of the
/// declared result type (the forms of [`Lane`]). A fixed-width class is a typed column of length
/// `n`, zeroed (`Fixed` holds `n * stride` zeroed bytes for `bytes(n)`), which the kernel fills by
/// index. `varbytes` is `n` byte strings, each empty, and the kernel sets (or extends) element `i`
/// to row `i`'s content; the engine takes each answered row's bytes after the call. Valid only
/// during the call. The `as_*` accessors reach the column of a known class (an empty slice for
/// another class).
#[derive(Debug)]
pub enum LaneOut<'a> {
    /// Boolean values.
    Bool(&'a mut [bool]),
    /// Signed 16-bit values.
    I16(&'a mut [i16]),
    /// Signed 32-bit values.
    I32(&'a mut [i32]),
    /// Signed 64-bit values.
    I64(&'a mut [i64]),
    /// Single-precision values.
    F32(&'a mut [f32]),
    /// Double-precision values.
    F64(&'a mut [f64]),
    /// Fixed-width byte values.
    Fixed {
        /// Concatenated values.
        bytes: &'a mut [u8],
        /// Bytes per value.
        stride: usize,
    },
    /// Variable-length byte values.
    Var(&'a mut [Vec<u8>]),
}

impl LaneOut<'_> {
    /// The output's row count.
    pub fn len(&self) -> usize {
        match self {
            LaneOut::Bool(v) => v.len(),
            LaneOut::I16(v) => v.len(),
            LaneOut::I32(v) => v.len(),
            LaneOut::I64(v) => v.len(),
            LaneOut::F32(v) => v.len(),
            LaneOut::F64(v) => v.len(),
            LaneOut::Fixed { bytes, stride } => bytes.len() / (*stride).max(1),
            LaneOut::Var(v) => v.len(),
        }
    }

    /// Whether the output has no rows (never, for an output the engine hands a kernel).
    pub fn is_empty(&self) -> bool {
        self.len() == 0
    }

    /// A `bool` output's column; empty for another class.
    pub fn as_bool(&mut self) -> &mut [bool] {
        match self {
            LaneOut::Bool(v) => v,
            _ => &mut [],
        }
    }

    /// An `int16` output's column; empty for another class.
    pub fn as_i16(&mut self) -> &mut [i16] {
        match self {
            LaneOut::I16(v) => v,
            _ => &mut [],
        }
    }

    /// An `int32` output's column; empty for another class.
    pub fn as_i32(&mut self) -> &mut [i32] {
        match self {
            LaneOut::I32(v) => v,
            _ => &mut [],
        }
    }

    /// An `int64` output's column; empty for another class.
    pub fn as_i64(&mut self) -> &mut [i64] {
        match self {
            LaneOut::I64(v) => v,
            _ => &mut [],
        }
    }

    /// A `float32` output's column; empty for another class.
    pub fn as_f32(&mut self) -> &mut [f32] {
        match self {
            LaneOut::F32(v) => v,
            _ => &mut [],
        }
    }

    /// A `float64` output's column; empty for another class.
    pub fn as_f64(&mut self) -> &mut [f64] {
        match self {
            LaneOut::F64(v) => v,
            _ => &mut [],
        }
    }

    /// A `bytes(n)` output's bytes (`n * stride` of them); empty for another class.
    pub fn as_fixed(&mut self) -> &mut [u8] {
        match self {
            LaneOut::Fixed { bytes, .. } => bytes,
            _ => &mut [],
        }
    }

    /// A `varbytes` output's byte strings (one per row); empty for another class.
    pub fn as_var(&mut self) -> &mut [Vec<u8>] {
        match self {
            LaneOut::Var(v) => v,
            _ => &mut [],
        }
    }
}

/// How a [`HostLaneKernel`] fails at a row: the rows before `row` stand, and the statement fails at
/// row `row` with `error`, exactly as if a one-row call had failed there. A `row` outside `[0, n)`
/// breaks the kernel's shape: `22000` at the batch's first row. An [`EngineError`] converts into a
/// `LaneError` at row 0 (so `?` in a kernel raises it at the batch's first row, the prefix rule
/// with no rows answered).
#[derive(Debug, Clone)]
pub struct LaneError {
    /// The index of the failing row, in `[0, n)`.
    pub row: usize,
    /// The row's error, raised as it is.
    pub error: EngineError,
}

impl LaneError {
    /// The failure of row `row` with `error`.
    pub fn new(row: usize, error: EngineError) -> Self {
        LaneError { row, error }
    }
}

impl From<EngineError> for LaneError {
    fn from(error: EngineError) -> Self {
        LaneError { row: 0, error }
    }
}

impl std::fmt::Display for LaneError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "row {}: {}", self.row, self.error)
    }
}

impl std::error::Error for LaneError {}

/// A host **lane** kernel (extensibility.md §4.2.1 "Lane kernels"): computes a host function's
/// results for a batch of rows in one call, as [`HostBatchKernel`] does, over typed columns instead
/// of [`Value`]s, so it can be written as a loop a compiler can optimize. The first parameter is the
/// call's context, one for the whole batch ([`HostContext`]). `args` holds one [`Lane`] per declared
/// argument, each with the same row count `n ≥ 1`. A strict function's lanes hold no NULL: a row
/// with a NULL argument gets a NULL result without being sent. A function declared
/// [`strict(false)`](HostFunction::strict) receives its NULL rows as the class's zero, marked in the
/// NULL mask [`HostContext::lane_nulls`] reads; its output has no NULL. A zero-argument function is always given exactly
/// one row. The kernel writes row `i`'s result into element `i` of `out` and returns `Ok(())`, or
/// fails at row `i` with `Err(LaneError { row: i, error })`: the rows before `i` stand and the
/// statement fails at the same row a one-row-at-a-time call would. Result `i` must depend only on
/// row `i`'s arguments.
pub type HostLaneKernel = Box<
    dyn Fn(
            &mut HostContext<'_>,
            &[Lane<'_>],
            &mut LaneOut<'_>,
        ) -> std::result::Result<(), LaneError>
        + Send
        + Sync,
>;

/// A set-returning host function's kernel ([`HostFunction::set_returning`]; extensibility.md
/// §4.2.9): it starts one call — receiving the call's context and arguments as a [`HostKernel`] does
/// — and returns the stream of the call's rows ([`HostRows`](crate::HostRows)), or `None` for an
/// empty set. The context reads as a scalar function's ([`HostContext::result_type`] describes a
/// TABLE function's columns or a record function's column-definition list), and charges the
/// statement's meter. The stream's `next` receives a context of the same call.
pub type HostSetKernel = Box<
    dyn Fn(&mut HostContext<'_>, &[Value]) -> Result<Option<Box<dyn crate::executor::HostRows>>>
        + Send
        + Sync,
>;

/// A host window function's kernel ([`HostFunction::window`]; extensibility.md §4.2.10): it
/// computes the function's value for the current row of a partition. The engine calls it once per
/// row, partition by partition, each partition's rows in the window's order (its ORDER BY, then the
/// primary key). The [`HostWindow`](crate::HostWindow) reads the partition — the arguments' values
/// at other rows, the peer groups and, for a function declared frame-sensitive, the current row's
/// frame — and gives the call's context ([`HostWindow::context`](crate::HostWindow::context)). The
/// result is checked against the function's result type as a scalar function's is. Neither may be
/// kept after the call.
pub type HostWindowKernel =
    Box<dyn Fn(&mut crate::executor::HostWindow<'_, '_>) -> Result<Value> + Send + Sync>;

/// The state a prepare hook returns ([`HostFunction::prepare`]), which every kernel call of the
/// prepared call reads through [`HostContext::prepared`] (downcast to its type).
pub type PreparedState = Box<dyn std::any::Any + Send + Sync>;

/// A host function's prepare hook ([`HostFunction::prepare`]). It runs once when a call of the
/// function is resolved, with the context describing the call: [`HostContext::num_args`],
/// [`HostContext::arg_type`] and [`HostContext::result_type`] give its types and
/// [`HostContext::const_arg`] the arguments the call passes as constants. It returns the state
/// every kernel call of this call reads through [`HostContext::prepared`] (`None`: no state). The
/// context is valid only during the hook.
pub type HostPrepare =
    Box<dyn Fn(&mut HostContext<'_>) -> Result<Option<PreparedState>> + Send + Sync>;

/// One registered host scalar function (extensibility.md §4.2). Built with [`HostFunction::new`]
/// (safe defaults: `Volatile`, unit cost) and refined with the builder setters.
pub struct HostFunction {
    /// The exact function name (host-API names are verbatim — grammar.md §3).
    pub(crate) name: String,
    /// The declared argument types as the host wrote them (a scalar, or a type name — a host type's
    /// included, host-types.md §2), resolved into `arg_types` at registration.
    pub(crate) declared_args: Vec<DeclaredType>,
    pub(crate) declared_result: DeclaredType,
    /// The exact argument signature; overload resolution matches resolved arg types by equality
    /// against this (§4.2). Filled at registration.
    pub(crate) arg_types: Vec<SigType>,
    /// The declared result type. The engine checks the kernel's returned value against it.
    pub(crate) result: SigType,
    pub(crate) volatility: Volatility,
    /// The declared static cost weight (cost.md §6 design (a)), charged once per call. Non-negative.
    pub(crate) cost: i64,
    /// `traps` (default `true`) and `preserves_equality` (default `false`) are the planner facts a
    /// built-in function's catalog row carries (functions.md §15), declared by the host and trusted
    /// as declared (builtin-registration.md D2): see [`traps`](Self::traps) /
    /// [`preserves_equality`](Self::preserves_equality).
    pub(crate) traps: bool,
    pub(crate) preserves_equality: bool,
    /// `keeps_inputs` (default `false`) declares that, as an aggregate's transition function, the
    /// state the function returns retains the row's arguments ([`keeps_inputs`](Self::keeps_inputs)).
    pub(crate) keeps_inputs: bool,
    /// `strict` (default `true`) is PostgreSQL's RETURNS NULL ON NULL INPUT: a NULL argument gives
    /// NULL without a call. `strict(false)` is CALLED ON NULL INPUT (builtin-registration.md §3.1
    /// item 3).
    pub(crate) strict: bool,
    /// The declared size-scaled cost (extensibility.md §9 design (b)): units charged per payload byte
    /// of the arguments, besides the static cost. `0` declares none.
    pub(crate) per_byte: i64,
    /// The **component identity** (extensibility.md §7, step 4) — a stable string the host chooses
    /// (e.g. `"com.example.geo/geo_hash"`) that identifies this function's *implementation*
    /// independently of its SQL name. `None` (the default) is fine for an ad-hoc-query-only function;
    /// it is **required** to use the function in a **persisted index expression** (§8.1), where it +
    /// [`semantic_version`](Self::semantic_version) form the resolved dependency the file records and
    /// re-checks on reopen. Two registrations of the same SQL name+signature but *different*
    /// `component_id` are different implementations (a mismatch on reopen makes a dependent index
    /// unusable, never a silent stale-key read).
    pub(crate) component_id: Option<String>,
    /// The tier of the extension-level component the function was registered in
    /// (builtin-registration.md D1, [`EnvironmentBuilder::component`](crate::EnvironmentBuilder::component));
    /// distinct from `component_id`. A database's definition is of the file tier by its id
    /// ([`ExtensionRegistry::function_tier`]).
    pub(crate) component: usize,
    /// The **semantic version** (extensibility.md §7) — bump it whenever a change to the function's
    /// results would invalidate values/keys derived from it (a changed formula, a bug fix). A
    /// dependent index persists the version it was built against; a mismatch on reopen forces the
    /// index unusable (rebuild required), never a silent stale-key read. Default `0`.
    pub(crate) semantic_version: u32,
    pub(crate) kernel: Kernel,
    /// A lane kernel's lane forms, fixed at registration (extensibility.md §4.2.1 "Lane kernels");
    /// `None` for the other kernel shapes.
    pub(crate) lane: Option<LaneSig>,
    /// The engine kernel the function names ([`engine_kernel`](Self::engine_kernel)), resolved at
    /// registration: its calls bind to the built-in node that runs it (executor/engine_kernel.rs),
    /// never to a callback path. `None` for a callback.
    pub(crate) ekernel: Option<&'static crate::kernels_gen::EngineKernelRow>,
    /// The unnamed entry backing a cast computed directly by an engine kernel
    /// ([`HostCast::engine_kernel`](crate::HostCast::engine_kernel)): no SQL call reaches it, and a
    /// persisted expression records no dependency on it.
    pub(crate) cast_kernel: bool,
    /// Which facts a builder setter declared (`engine_kernel::DECL_*`), so a function naming an
    /// engine kernel takes the kernel's value for the rest.
    pub(crate) declared: u8,
    /// A generic function's signature (extensibility.md §4.2.6): its family, polymorphic or
    /// container slots and result rule, resolved at registration. `None` for a function of concrete
    /// scalar types, whose `arg_types` and `result` say everything; for a generic one they hold the
    /// concrete scalar slots and a placeholder elsewhere, and a call's node carries the types its
    /// binding decided.
    pub(crate) generic: Option<Box<crate::executor::GenericSig>>,
    /// The call notation (builtin-registration.md §3.1 item 4, extensibility.md §4.2.7):
    /// [`param_names`](Self::param_names) (`None`: none), [`defaults`](Self::defaults) (the trailing
    /// parameters', validated against their types at registration) and
    /// [`variadic`](Self::variadic) (the last parameter collects trailing arguments; `var_elem` is
    /// its element slot, set at registration). Matched by executor/host_call_form.rs.
    pub(crate) param_names: Option<Vec<String>>,
    pub(crate) defaults: Vec<Value>,
    pub(crate) variadic: bool,
    pub(crate) var_elem: Option<crate::executor::GenSlot>,
    /// A VARIADIC `"any"` last parameter (extensibility.md §4.2.8): a spread passes each trailing
    /// argument as its own kernel argument, of its own type, not collected in an array. Set at
    /// registration.
    pub(crate) variadic_any: bool,
    /// The prepare hook ([`prepare`](Self::prepare)), or `None`.
    pub(crate) prepare: Option<PrepareCode>,
    /// A concrete function's declared types as its calls' kernels read them
    /// ([`HostContext::arg_type`]), shared by every call without types or prepared state of its
    /// own; `None` for a generic function. Built at registration.
    pub(crate) static_types: Option<std::sync::Arc<crate::executor::HostCallTypes>>,
    /// The database's function definition this entry binds (executor/funcdef.rs,
    /// builtin-registration.md D12), `None` for a preloaded function.
    pub(crate) def: Option<std::sync::Arc<crate::executor::FuncDef>>,
    /// A definition's trailing parameters' DEFAULT expressions, which a call omitting them
    /// evaluates (`defaults` then holds placeholders of the same count).
    pub(crate) default_exprs: Vec<crate::ast::DefaultDef>,
    /// Why a definition's kernel cannot run (not registered, another version): its kernel then
    /// fails every call with XX002 (builtin-registration.md D12 item 3).
    pub(crate) unavailable: Option<String>,
    /// A definition's host result type's entry, which a call node carrying the entry checks its
    /// kernel's result against (a preloaded function's is the registry's `result_entries`).
    pub(crate) def_result_entry: Option<crate::host_type::HostEntry>,
    /// A set-returning function's declared output (executor/host_srf.rs), `None` for any other: a
    /// set function is called only as a FROM-clause row source, never as a value. Its kernel is a
    /// [`Kernel::Set`]. Filled at registration from `set_columns`, `rows` and `rows_declared`, a
    /// TABLE function's declared columns ([`table_returning`](Self::table_returning)) and its row
    /// estimate ([`rows`](Self::rows)).
    pub(crate) set: Option<Box<crate::executor::HostSetInfo>>,
    pub(crate) set_columns: Option<Vec<crate::executor::HostColumn>>,
    pub(crate) rows: i64,
    pub(crate) rows_declared: bool,
    /// A set-returning function whose rows a set-returning engine kernel produces
    /// ([`engine_kernel_set`](Self::engine_kernel_set); jed's own registrations only,
    /// builtin-registration.md §7 step 6c item 4): its kernel is a [`Kernel::Engine`] naming it.
    pub(crate) engine_set: bool,
    /// A window function's declared frame sensitivity (executor/host_window.rs), `None` for any
    /// other: a window function is called only with OVER, never as a value. Its kernel is a
    /// [`Kernel::Window`]. `frame_sensitive` / `frame_declared` are the builder's
    /// ([`frame_sensitive`](Self::frame_sensitive)).
    pub(crate) window: Option<crate::executor::HostWindowInfo>,
    pub(crate) frame_sensitive: bool,
    pub(crate) frame_declared: bool,
}

/// A row kernel's code, shared by every function bound to it (a registered kernel serves each
/// definition naming it, builtin-registration.md D12).
pub(crate) type RowCode =
    std::sync::Arc<dyn Fn(&mut HostContext<'_>, &[Value]) -> Result<Value> + Send + Sync>;
/// A batch kernel's code, shared as [`RowCode`] is.
pub(crate) type BatchCode = std::sync::Arc<
    dyn Fn(&mut HostContext<'_>, &[Vec<Value>], &mut Vec<Value>) -> Result<()> + Send + Sync,
>;
/// A lane kernel's code, shared as [`RowCode`] is.
pub(crate) type LaneCode = std::sync::Arc<
    dyn Fn(
            &mut HostContext<'_>,
            &[Lane<'_>],
            &mut LaneOut<'_>,
        ) -> std::result::Result<(), LaneError>
        + Send
        + Sync,
>;
/// A set-returning kernel's code (executor/host_srf.rs), shared as [`RowCode`] is.
pub(crate) type SetCode = std::sync::Arc<
    dyn Fn(&mut HostContext<'_>, &[Value]) -> Result<Option<Box<dyn crate::executor::HostRows>>>
        + Send
        + Sync,
>;
/// A window kernel's code (executor/host_window.rs), shared as [`RowCode`] is.
pub(crate) type WindowCode =
    std::sync::Arc<dyn Fn(&mut crate::executor::HostWindow<'_, '_>) -> Result<Value> + Send + Sync>;
/// A prepare hook's code, shared as [`RowCode`] is.
pub(crate) type PrepareCode =
    std::sync::Arc<dyn Fn(&mut HostContext<'_>) -> Result<Option<PreparedState>> + Send + Sync>;

/// The kernel a host registered — any shape serves every evaluation (§4.2.1): a single-row kernel
/// is looped over a batch, and a batch or lane kernel is handed a one-row batch for a lone call.
pub(crate) enum Kernel {
    Row(RowCode),
    Batch(BatchCode),
    Lane(LaneCode),
    /// The name of an engine kernel ([`HostFunction::engine_kernel`]); never called through the
    /// callback path.
    Engine(String),
    /// A set-returning function's row-stream kernel ([`HostFunction::set_returning`]); called only
    /// as a FROM-clause row source (executor/host_srf.rs).
    Set(SetCode),
    /// A window function's kernel ([`HostFunction::window`]); called only by the window stage
    /// (executor/host_window.rs).
    Window(WindowCode),
}

impl Kernel {
    /// The same code, shared (a registered kernel serves every definition naming it).
    pub(crate) fn share(&self) -> Kernel {
        match self {
            Kernel::Row(k) => Kernel::Row(std::sync::Arc::clone(k)),
            Kernel::Batch(k) => Kernel::Batch(std::sync::Arc::clone(k)),
            Kernel::Lane(k) => Kernel::Lane(std::sync::Arc::clone(k)),
            Kernel::Engine(n) => Kernel::Engine(n.clone()),
            Kernel::Set(k) => Kernel::Set(std::sync::Arc::clone(k)),
            Kernel::Window(k) => Kernel::Window(std::sync::Arc::clone(k)),
        }
    }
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
    lanes: LaneScratch,
}

thread_local! {
    static CALL_SCRATCH: std::cell::Cell<CallScratch> = const {
        std::cell::Cell::new(CallScratch {
            cols: Vec::new(),
            out: Vec::new(),
            lanes: LaneScratch::new(),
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
    /// A host scalar function with a **single-row** kernel and safe defaults — `Volatile`, strict,
    /// unit cost and no size-scaled cost, possibly trapping, not preserving equality. Refine with [`volatility`](Self::volatility) / [`cost`](Self::cost). A batch evaluation calls it once per
    /// row (§4.2.1); use [`batched`](Self::batched) to take a whole column per call instead.
    ///
    /// An argument or result type is a [`ScalarType`] or a type name ([`DeclaredType`]) — a host
    /// type's name once that type is registered (spec/design/host-types.md §2).
    ///
    /// The signature may be **generic** (extensibility.md §4.2.6): an argument type may be a family
    /// (`"family:integer"`, every member at no cost), a polymorphic pseudo-type (`"anyelement"`,
    /// `"anyarray"`, `"anycompatible"`, `"anycompatiblearray"`, `"anyrange"`, `"anyenum"`, bound per
    /// call by PostgreSQL's rule) or an array or range type (`"text[]"`, `"int8range"`), and the
    /// result a fixed type (arrays and ranges too), `"promoted"`, `"same_as_input"` /
    /// `"same_as_input:N"` or a polymorphic type read back from the binding:
    /// `HostFunction::new("first", vec!["anyarray"], "anyelement", k)`. The kernel receives each
    /// argument converted to the type its call bound, and its result is checked against the type
    /// the rule decided. A result the slots cannot decide is `42P13` at registration.
    pub fn new<A: Into<DeclaredType>>(
        name: impl Into<String>,
        arg_types: impl IntoIterator<Item = A>,
        result: impl Into<DeclaredType>,
        kernel: impl Fn(&mut HostContext<'_>, &[Value]) -> Result<Value> + Send + Sync + 'static,
    ) -> Self {
        HostFunction::with_kernel(
            name,
            arg_types,
            result.into(),
            Kernel::Row(std::sync::Arc::new(kernel)),
        )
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
        HostFunction::with_kernel(
            name,
            arg_types,
            result.into(),
            Kernel::Batch(std::sync::Arc::from(kernel)),
        )
    }

    /// A host scalar function with a **lane** kernel (extensibility.md §4.2.1 "Lane kernels"),
    /// which reads its arguments and writes its results as typed columns ([`Lane`], [`LaneOut`]).
    /// Same safe defaults as [`new`](Self::new). Every argument and the result must be of a type
    /// with a lane form; registering one over an `interval`, `decimal` or `jsonb` is `22023`.
    pub fn lanes<A: Into<DeclaredType>>(
        name: impl Into<String>,
        arg_types: Vec<A>,
        result: impl Into<DeclaredType>,
        kernel: HostLaneKernel,
    ) -> Self {
        HostFunction::with_kernel(
            name,
            arg_types,
            result.into(),
            Kernel::Lane(std::sync::Arc::from(kernel)),
        )
    }

    /// A host scalar function that computes its result with the **engine kernel** named `kernel` —
    /// code compiled into jed, listed by [`engine_kernels`](crate::engine_kernels) — instead of a
    /// Rust callback (extensibility.md §4.2.5). A call is evaluated exactly as the built-in that uses
    /// the kernel: `HostFunction::engine_kernel("money_add", vec!["money", "money"], "money",
    /// "int64_add")` adds two values of an int64-class host type as `i64 + i64` adds, at the same
    /// cost, and raises money's own out-of-range error on overflow.
    ///
    /// The function's volatility, strictness and planner facts are the kernel's. The builder
    /// setters may restate one, but a declared fact that differs from the kernel's, weaker or
    /// stronger (`Stable` on an immutable kernel, `traps(false)` on one that can fail), fails
    /// registration with `22023`, as it does when an argument or the result type does not meet the
    /// kernel's contract, the argument count differs from the kernel's, or the function declares a
    /// cost ([`cost`](Self::cost), [`size_cost`](Self::size_cost)) — the
    /// kernel charges its own. An unknown kernel name fails with `42883`. A function naming a kernel
    /// may back a registered cast: its per-value calls run the kernel's node.
    pub fn engine_kernel<A: Into<DeclaredType>>(
        name: impl Into<String>,
        arg_types: Vec<A>,
        result: impl Into<DeclaredType>,
        kernel: impl Into<String>,
    ) -> Self {
        HostFunction::with_kernel(
            name,
            arg_types,
            result.into(),
            Kernel::Engine(kernel.into()),
        )
    }

    /// The entry of a database's function definition (executor/funcdef.rs): named `name`,
    /// computing with `kernel`, its signature and facts filled by the caller.
    pub(crate) fn for_definition(name: &str, kernel: Kernel) -> Self {
        HostFunction::with_kernel(
            name,
            Vec::<DeclaredType>::new(),
            DeclaredType::Scalar(ScalarType::Text),
            kernel,
        )
    }

    fn with_kernel<A: Into<DeclaredType>>(
        name: impl Into<String>,
        arg_types: impl IntoIterator<Item = A>,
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
            cost: 1,
            traps: true,
            preserves_equality: false,
            keeps_inputs: false,
            strict: true,
            per_byte: 0,
            component_id: None,
            component: 0,
            semantic_version: 0,
            kernel,
            lane: None,
            ekernel: None,
            cast_kernel: false,
            declared: 0,
            generic: None,
            param_names: None,
            defaults: Vec::new(),
            variadic: false,
            var_elem: None,
            variadic_any: false,
            prepare: None,
            static_types: None,
            def: None,
            default_exprs: Vec::new(),
            unavailable: None,
            def_result_entry: None,
            set: None,
            set_columns: None,
            rows: crate::estimator_constants::DEFAULT_SRF_ROWS,
            rows_declared: false,
            engine_set: false,
            window: None,
            frame_sensitive: false,
            frame_declared: false,
        }
    }

    /// A **set-returning** host function, PostgreSQL's `RETURNS SETOF result` (extensibility.md
    /// §4.2.9): a call is a FROM-clause row source of one column of type `result`, whose rows
    /// `kernel` streams ([`HostRows`](crate::HostRows)). The column is named by the table alias,
    /// else the function name. `result` may be a polymorphic pseudo-type, decided by the call as for
    /// [`new`](Self::new), or `"record"`: the call then declares its columns with a
    /// column-definition list, `FROM f(…) AS t(a int, b text)`, and each row holds one value per
    /// declared column (the kernel reads them from [`HostContext::result_type`]).
    ///
    /// It starts as [`new`](Self::new) does — volatile, strict, cost 1 — and with a row estimate
    /// of 1000 ([`rows`](Self::rows)). The cost is charged for every row the stream returns,
    /// besides the `generated_row` every set-returning function charges per row. A set-returning
    /// function is called only in FROM: a call in an expression fails with SQLSTATE `42883`, as a
    /// built-in set-returning function's does.
    pub fn set_returning<A: Into<DeclaredType>>(
        name: impl Into<String>,
        arg_types: Vec<A>,
        result: impl Into<DeclaredType>,
        kernel: HostSetKernel,
    ) -> Self {
        HostFunction::with_kernel(
            name,
            arg_types,
            result.into(),
            Kernel::Set(std::sync::Arc::from(kernel)),
        )
    }

    /// A set-returning host function with named output columns, PostgreSQL's `RETURNS TABLE(name
    /// type, …)`: each row holds one value per column, in order. A one-column function's column
    /// keeps its name under a table alias, as in PostgreSQL. A column's type is one concrete type
    /// (no family or polymorphic pseudo-type). Duplicate or empty column names fail registration
    /// with SQLSTATE `42P13`. Otherwise it is [`set_returning`](Self::set_returning).
    pub fn table_returning<A: Into<DeclaredType>>(
        name: impl Into<String>,
        arg_types: Vec<A>,
        columns: Vec<crate::executor::HostColumn>,
        kernel: HostSetKernel,
    ) -> Self {
        let mut f = HostFunction::set_returning(name, arg_types, "record", kernel);
        f.set_columns = Some(columns);
        f
    }

    /// [`set_returning`](Self::set_returning) whose rows the set-returning engine kernel named
    /// `kernel` produces (kernels.toml `set_returning`), as [`engine_kernel`](Self::engine_kernel) is
    /// [`new`](Self::new) naming a scalar kernel: its facts are the kernel's, checked as that
    /// registration's are. jed's own registrations only (`ReservedTier::set_registrations`,
    /// builtin-registration.md §7 step 6c item 4): no set kernel is offered to a host yet, since the
    /// regular expression ones compile their pattern at resolve.
    pub(crate) fn engine_kernel_set(
        name: &str,
        arg_types: Vec<&str>,
        result: &str,
        kernel: &str,
    ) -> Self {
        let mut f = HostFunction::engine_kernel(name, arg_types, result, kernel);
        f.engine_set = true;
        f
    }

    /// [`table_returning`](Self::table_returning) over a set-returning engine kernel with output
    /// columns (json_each's key and value), as [`engine_kernel_set`](Self::engine_kernel_set).
    pub(crate) fn engine_kernel_table(
        name: &str,
        arg_types: Vec<&str>,
        columns: Vec<crate::executor::HostColumn>,
        kernel: &str,
    ) -> Self {
        let mut f = HostFunction::engine_kernel_set(name, arg_types, "record", kernel);
        f.set_columns = Some(columns);
        f
    }

    /// Whether the function returns a set: a host set kernel's or a set-returning engine kernel's.
    pub(crate) fn returns_set(&self) -> bool {
        matches!(self.kernel, Kernel::Set(_)) || self.engine_set
    }

    /// Declare a set-returning function's row estimate, PostgreSQL's `ROWS n` (default 1000): the
    /// number of rows the planner assumes a call returns. It must be positive (SQLSTATE `22023` at
    /// registration); declaring it on a function that does not return a set fails with `22023`.
    pub fn rows(mut self, n: i64) -> Self {
        self.rows = n;
        self.rows_declared = true;
        self
    }

    /// A host **window** function, PostgreSQL's `CREATE FUNCTION … WINDOW` (extensibility.md
    /// §4.2.10): a call `f(args) OVER (…)` computes each row's value with `kernel`, which reads the
    /// arguments through its [`HostWindow`](crate::HostWindow). It is called only with OVER: without
    /// one it fails with SQLSTATE `42809`, as a built-in window function does. It starts as
    /// [`new`](Self::new) does — volatile, cost 1 — and not frame-sensitive
    /// ([`frame_sensitive`](Self::frame_sensitive)). Its strictness is recorded but has no effect,
    /// as in PostgreSQL. The cost is charged per row. Named parameters, defaults and VARIADIC work
    /// as for a scalar function; a prepare hook or a size-scaled cost fails registration with
    /// SQLSTATE `0A000`.
    pub fn window<A: Into<DeclaredType>>(
        name: impl Into<String>,
        arg_types: Vec<A>,
        result: impl Into<DeclaredType>,
        kernel: HostWindowKernel,
    ) -> Self {
        HostFunction::with_kernel(
            name,
            arg_types,
            result.into(),
            Kernel::Window(std::sync::Arc::from(kernel)),
        )
    }

    /// Declare whether a window function's value depends on the current row's frame (default
    /// `false`). Only a frame-sensitive function reads its frame
    /// ([`HostWindow::arg_in_frame`](crate::HostWindow::arg_in_frame),
    /// [`HostWindow::frame_bounds`](crate::HostWindow::frame_bounds); SQLSTATE `0A000` otherwise);
    /// for any other the frame clause is ignored, as PostgreSQL's `row_number` ignores it. Declaring
    /// it on a function that is not a window function fails registration with SQLSTATE `22023`.
    pub fn frame_sensitive(mut self, sensitive: bool) -> Self {
        self.frame_sensitive = sensitive;
        self.frame_declared = true;
        self
    }

    /// The error of a set-returning or window function reached as a value (resolution never binds
    /// one there; a defense).
    fn not_a_value(&self) -> EngineError {
        EngineError::new(
            SqlState::UndefinedFunction,
            format!("function {} is not a scalar function", self.name),
        )
    }

    /// Whether the function is a scalar function: neither set-returning nor a window function
    /// (builtin-registration.md D10's kinds).
    pub(crate) fn scalar(&self) -> bool {
        self.set.is_none() && self.window.is_none()
    }

    /// The function's kind (builtin-registration.md D10).
    pub(crate) fn func_kind(&self) -> crate::executor::FuncKind {
        if self.set.is_some() {
            crate::executor::FuncKind::SetReturning
        } else if self.window.is_some() {
            crate::executor::FuncKind::Window
        } else {
            crate::executor::FuncKind::Scalar
        }
    }

    /// Declare the planning volatility (default `Volatile`).
    pub fn volatility(mut self, v: Volatility) -> Self {
        self.volatility = v;
        self.declared |= crate::engine_kernel::DECL_VOLATILITY;
        self
    }

    /// Declare whether the function may raise an error (default `true`). `traps(false)` asserts that
    /// the kernel raises nothing for any argument values of its declared types, so the planner may
    /// evaluate a call of it on rows the query as written would not reach: a WHERE or ON conjunct
    /// over it may move into one relation's scan or into a derived table's body, as a conjunct over
    /// a built-in function that cannot fail does. A volatile function is never moved, whatever it
    /// declares. The declaration also covers the function's use as a registered cast or operator.
    /// jed trusts it: a function declared `traps(false)` that raises may raise an error the query as
    /// written avoids.
    pub fn traps(mut self, traps: bool) -> Self {
        self.traps = traps;
        self.declared |= crate::engine_kernel::DECL_TRAPS;
        self
    }

    /// Declare whether equal arguments always give equal results (default `false`). Equal means
    /// equal by the argument and result types' own equality, so a function that renders 1.5 and
    /// 1.50 differently does not preserve it. With [`traps(false)`](Self::traps), it lets a conjunct
    /// over the function move into the body of a grouped, DISTINCT, windowed or set-operation
    /// query, where a function that can separate equal values could split rows that should match;
    /// it is read only together with `traps(false)`. jed trusts it as declared.
    pub fn preserves_equality(mut self, preserves: bool) -> Self {
        self.preserves_equality = preserves;
        self.declared |= crate::engine_kernel::DECL_PRESERVES_EQUALITY;
        self
    }

    /// Declare whether, as an aggregate's transition function (`CREATE AGGREGATE … SFUNC`), the state
    /// the function returns retains the row's arguments (default `false`). An aggregate over such a
    /// transition charges each added row's arguments to query memory, as `array_agg`'s retained
    /// inputs are (builtin-registration.md §3.4 item 3). A function naming an engine kernel takes the
    /// kernel's value; declaring a different one is `22023`.
    pub fn keeps_inputs(mut self, keeps: bool) -> Self {
        self.keeps_inputs = keeps;
        self.declared |= crate::engine_kernel::DECL_KEEPS_INPUTS;
        self
    }

    /// Declare the per-call static cost weight (default `1`; cost.md §6 design (a)). Must be
    /// non-negative.
    pub fn cost(mut self, weight: i64) -> Self {
        self.cost = weight;
        self.declared |= crate::engine_kernel::DECL_COST;
        self
    }

    /// Declare a cost that scales with the size of the arguments (default `0`, none): each call also
    /// charges `per_byte` units for every byte of its arguments' values — a text's UTF-8 bytes, a
    /// bytea's or a host type's body bytes, nothing for a fixed-width value or a NULL — as jed's own
    /// kernels charge their input. The charge is made once the arguments are evaluated and is checked
    /// against the cost ceiling before the kernel runs, so a call over a large value stops without
    /// running it. Must be non-negative (`22023` at registration). A kernel can also charge as it
    /// works, through [`HostContext::charge`].
    pub fn size_cost(mut self, per_byte: i64) -> Self {
        self.per_byte = per_byte;
        self.declared |= crate::engine_kernel::DECL_SIZE_COST;
        self
    }

    /// Declare whether the function is strict (default `true`). A strict function, PostgreSQL's
    /// RETURNS NULL ON NULL INPUT, returns NULL for a NULL argument without calling its kernel.
    /// `strict(false)` is PostgreSQL's CALLED ON NULL INPUT: the kernel receives NULL arguments and
    /// decides the result. A registered cast never calls its function for a NULL value, whatever it
    /// declares: a NULL casts to NULL.
    pub fn strict(mut self, strict: bool) -> Self {
        self.strict = strict;
        self.declared |= crate::engine_kernel::DECL_STRICT;
        self
    }

    /// Name the function's parameters, one name per parameter in order. A call may then pass
    /// arguments by name in PostgreSQL's named notation, `f(a => 1, b => 2)`, or mix positional and
    /// named arguments, `f(1, b => 2)`, positional ones first. A name is matched exactly against the
    /// call's (case-folded) identifier, so a name callable unquoted is lower case. An empty name
    /// leaves its parameter unnamed: it can be passed by position only. Registering a different
    /// number of names than parameters, or one name twice, fails with SQLSTATE `42P13`.
    pub fn param_names(mut self, names: &[&str]) -> Self {
        self.param_names = Some(names.iter().map(|n| n.to_string()).collect());
        self
    }

    /// Give the last `values.len()` parameters default values: a call may omit those arguments,
    /// trailing positional ones or named ones, and the kernel receives the default in their place.
    /// `values[i]` is the default of parameter `params - values.len() + i`, so only trailing
    /// parameters have defaults, as PostgreSQL requires. A default is a constant of its parameter's
    /// type (a [`Value::Null`] is that type's NULL); one of another type fails at registration with
    /// SQLSTATE `42804`, more defaults than parameters with `42P13`, and a default for a family or
    /// polymorphic parameter, whose type only a call decides, with `0A000`. When two functions of a
    /// name both match a call through defaults, the call is ambiguous (`42725`), as in PostgreSQL.
    pub fn defaults(mut self, values: Vec<Value>) -> Self {
        self.defaults = values;
        self
    }

    /// Mark the last parameter VARIADIC, as PostgreSQL's VARIADIC: the parameter is an array
    /// (`T[]`, `anyarray` or `anycompatiblearray`), and a call passes it either as one or more
    /// trailing arguments of its element type, which the engine collects into an array of their
    /// bound element type — `f(1, 2, 3)` — or, with the VARIADIC keyword before the last argument,
    /// as an array directly — `f(VARIADIC ARRAY[1, 2, 3])`. The parameter may instead be `"any"`
    /// (VARIADIC `"any"`): a call passes one or more trailing arguments, each to the kernel as its
    /// own argument of its own type, unconverted ([`HostContext::arg_type`]), or with the keyword
    /// one array, which [`HostContext::variadic`] reports. A VARIADIC parameter that is neither, or
    /// a function with no parameter, fails at registration with SQLSTATE `42P13`. A call in named
    /// notation does not reach a variadic function.
    pub fn variadic(mut self) -> Self {
        self.variadic = true;
        self
    }

    /// Give the function a prepare hook: PostgreSQL's `fn_extra`, made deterministic. The hook runs
    /// once when a call of the function is resolved — once per statement execution — with the
    /// call's resolved types and the arguments it passes as constants ([`HostContext::const_arg`];
    /// a column, an expression or a bind parameter is absent), and the state it returns is what
    /// every kernel call of that call reads through [`HostContext::prepared`]: a pattern compiled
    /// once instead of per row, a parsed path, a resolved zone.
    ///
    /// The hook is part of the function: it must be a deterministic function of the call's types
    /// and constants. It may charge the statement's meter through its context (counted as it runs,
    /// and charged to the statement once, when the call is first evaluated; a call never evaluated
    /// charges nothing) and read the session time zone and the input collation as the function's
    /// volatility permits. It cannot reserve scalar bytes or read the transaction clock or the
    /// random source (`0A000`): those belong where the statement's evaluation reaches the call. An
    /// error it returns is not raised at resolve: it is the call's error where execution first
    /// reaches the call, so a call no row reaches raises nothing, as a constant-pattern error does
    /// in PostgreSQL. A function naming an engine kernel cannot have a prepare hook (`22023`), nor
    /// can one that backs a registered cast (`0A000`).
    pub fn prepare(mut self, hook: HostPrepare) -> Self {
        self.prepare = Some(std::sync::Arc::from(hook));
        self
    }

    /// Declare the **component identity** (extensibility.md §7, step 4) — a stable string that names
    /// this function's implementation independently of its SQL name. Required to use the function in a
    /// persisted index expression (§8.1). Default `None`. The empty identity is reserved for jed's
    /// own registrations: registering it is `22023`.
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
    /// replay (§4.2.1): a batch or lane kernel (a single-row kernel is looped per row anyway, so
    /// prefetching it would only add work and speculative calls) of any rung but `Volatile`, whose
    /// call set must stay exactly the scalar one.
    pub(crate) fn batchable(&self) -> bool {
        matches!(self.kernel, Kernel::Batch(_) | Kernel::Lane(_))
            && self.volatility != Volatility::Volatile
    }

    /// Call the kernel for ONE row (`args` one per parameter, non-NULL unless the function is
    /// non-strict) under `ctx`, built by the caller — the batch-of-one path of every site that does
    /// not prefetch. The arguments are converted in place and, for a batch or lane kernel, moved into
    /// a one-row batch built in this thread's reusable call storage ([`CallScratch`]), so a call
    /// allocates nothing for its arguments, columns or result (extensibility.md §4.2.1 "The call
    /// path's floor"). A batch or lane kernel is held to the same shape rules as
    /// [`call_batch_into`](Self::call_batch_into). A context method's failure the kernel did not
    /// return fails the call. `args` is left holding NULLs or the values converted to `arg_types`,
    /// the call's argument types (the declared ones, or a generic call's per-call types).
    pub(crate) fn call_one(
        &self,
        ctx: &mut HostContext<'_>,
        args: &mut [Value],
        arg_types: &[SigType],
    ) -> Result<Value> {
        for (v, t) in args.iter_mut().zip(arg_types) {
            *v = coerce_sig_arg(t, std::mem::replace(v, Value::Null));
        }
        match &self.kernel {
            Kernel::Row(k) => {
                let v = k(ctx, args)?;
                match ctx.unreported() {
                    Some(e) => Err(e),
                    None => Ok(v),
                }
            }
            Kernel::Batch(_) | Kernel::Lane(_) => {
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
                let error = self.call_batch_into(
                    ctx,
                    &sc.cols[..args.len()],
                    1,
                    &mut sc.out,
                    &mut sc.lanes,
                    arg_types,
                );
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
            Kernel::Engine(_) => unreachable!("an engine kernel's call binds to its built-in node"),
            Kernel::Set(_) | Kernel::Window(_) => Err(self.not_a_value()),
        }
    }

    /// Run the kernel over `args` (column-major, `n ≥ 1` rows, no NULLs for strict calls), appending the results of
    /// the rows it answered, in order, to `out` (the caller's reusable result storage, handed in
    /// empty): all `n`, returning `None`, or the leading rows `0..k` and the error of row `k`, every
    /// later row never computed. Enforces the ABI shape (§4.2.1, all `22000`): a successful return
    /// with too few results fails at the first unanswered row; too many results, or an error after
    /// answering every row, fails at the first row (`out` is then emptied). Results are NOT
    /// type-checked here — the replay does that per row, so a type error surfaces at its own row. A
    /// lane kernel runs through `lanes`, the caller's reusable lane storage
    /// ([`call_lanes`](Self::call_lanes)). The kernel runs under `ctx`, built by the caller: a
    /// speculative prefetch's when `n > 1` (whose abandonment the caller checks), a one-row call's
    /// otherwise, where a context method's failure the kernel did not return fails the row. The
    /// arguments are converted to `arg_types`, the call's argument types.
    pub(crate) fn call_batch_into(
        &self,
        ctx: &mut HostContext<'_>,
        args: &[Vec<Value>],
        n: usize,
        out: &mut Vec<Value>,
        lanes: &mut LaneScratch,
        arg_types: &[SigType],
    ) -> Option<EngineError> {
        // A kernel learns the row count only from its columns, so a zero-argument call is always a
        // one-row batch (§4.2.1).
        debug_assert!(
            !args.is_empty() || n == 1,
            "a zero-argument batch has one row"
        );
        debug_assert!(out.is_empty(), "the result storage is handed in empty");
        let coerced;
        let args = if needs_coercion(arg_types, args) {
            coerced = std::iter::zip(args, arg_types)
                .map(|(col, t)| col.iter().map(|v| coerce_sig_arg(t, v.clone())).collect())
                .collect::<Vec<Vec<Value>>>();
            &coerced[..]
        } else {
            args
        };
        let res = match &self.kernel {
            Kernel::Batch(k) => k(ctx, args, out),
            Kernel::Lane(_) => {
                let sig = self.lane.as_ref().expect("registered lane forms");
                for ((cols, form), col) in lanes.inputs(sig).zip(args) {
                    cols.fill(form, col.iter());
                }
                let (answered, failure) = self.invoke_lanes(ctx, n, lanes, None);
                for i in 0..answered {
                    match self.lane_result(lanes, i) {
                        Ok(value) => out.push(value),
                        Err(e) => return Some(e),
                    }
                }
                return failure;
            }
            Kernel::Row(k) => (|| {
                let mut row = Vec::with_capacity(args.len());
                for i in 0..n {
                    row.clear();
                    row.extend(args.iter().map(|col| col[i].clone()));
                    out.push(k(ctx, &row)?);
                }
                Ok(())
            })(),
            Kernel::Engine(_) => unreachable!("an engine kernel's call binds to its built-in node"),
            Kernel::Set(_) | Kernel::Window(_) => Err(self.not_a_value()),
        };
        self.finish_batch(ctx, n, out, res)
    }

    fn finish_batch(
        &self,
        ctx: &mut HostContext<'_>,
        n: usize,
        out: &mut Vec<Value>,
        mut res: Result<()>,
    ) -> Option<EngineError> {
        if res.is_ok()
            && let Some(failed) = ctx.unreported()
        {
            out.clear();
            res = Err(failed);
        }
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

    /// Invoke the kernel over filled inputs. The typed output remains in
    /// scratch. Only its answered prefix is valid, ending before a failed
    /// row. As for a boxed batch, malformed failures belong to row zero.
    /// A packed fold can lend the immutable arguments (including NULL
    /// masks) of a compatible call. Output and context stay private.
    pub(crate) fn invoke_lanes(
        &self,
        ctx: &mut HostContext<'_>,
        n: usize,
        ls: &mut LaneScratch,
        shared: Option<&LaneScratch>,
    ) -> (usize, Option<EngineError>) {
        let Kernel::Lane(k) = &self.kernel else {
            unreachable!("only a lane kernel has lane inputs")
        };
        let sig = self
            .lane
            .as_ref()
            .expect("a lane kernel's forms are fixed at registration");
        ls.out.prepare(sig.result, n, &mut ls.var);
        let LaneScratch {
            args: arg_cols,
            out: out_cols,
            var,
        } = ls;
        let arg_cols = shared.map_or(&*arg_cols, |inputs| &inputs.args);
        let res = {
            let mut lane_out = out_cols.output(sig.result, n, var);
            let mut lane_ctx = ctx.with_lanes(&arg_cols[..sig.args.len()]);
            let mut res = if sig.args.len() <= LANE_INLINE_ARGS {
                let mut inline = [Lane::Bool(&[]); LANE_INLINE_ARGS];
                for (j, form) in sig.args.iter().enumerate() {
                    inline[j] = arg_cols[j].lane(*form);
                }
                k(&mut lane_ctx, &inline[..sig.args.len()], &mut lane_out)
            } else {
                let lanes: Vec<Lane<'_>> = std::iter::zip(arg_cols.iter(), &sig.args)
                    .map(|(c, form)| c.lane(*form))
                    .collect();
                k(&mut lane_ctx, &lanes, &mut lane_out)
            };
            if res.is_ok()
                && let Some(failed) = lane_ctx.unreported()
            {
                res = Err(LaneError::new(0, failed));
            }
            let outcome = lane_ctx.outcome();
            ctx.absorb(outcome);
            res
        };
        match res {
            Ok(()) => (n, None),
            Err(LaneError { row, error }) if row < n => (row, Some(error)),
            Err(LaneError { row, .. }) => (
                0,
                Some(EngineError::new(
                    SqlState::DataException,
                    format!(
                        "host function {} reported a failure at row {row} of a batch of {n} rows",
                        self.name
                    ),
                )),
            ),
        }
    }

    /// Output row `i` as a value of the declared result type: the lane's typing fixes the class (an
    /// `int32` lane cannot hold an `i64`), so the value is built straight in the result type's form —
    /// a host value bound to the declared type's entry, which the replay's checked-result rule then
    /// accepts (its class check holds by construction: an integer lane is in its class's range, and
    /// a `bytes(n)` row is `n` bytes). A `varbytes` row's bytes are moved out, not copied. A text-like
    /// result (`text`, `bpchar`, `json`, `jsonpath`) is validated as `convert_from(…, 'UTF8')`
    /// validates its input: an invalid sequence or a NUL byte is `22021` at its row.
    pub(crate) fn lane_result(&self, ls: &mut LaneScratch, i: usize) -> Result<Value> {
        use crate::layout_gen::LayoutClass as C;
        let sig = self.lane.as_ref().expect("lane signature");
        let o = &ls.out;
        let var = &mut ls.var;
        let entry = sig.result_entry.as_ref();
        let n = match sig.result.class {
            C::Bool => {
                return Ok(match entry {
                    // A bool-class host result (layout-classes.md §13.7 7d).
                    Some(e) => crate::host_type::host_bool_value_of(e, o.bools[i]),
                    None => Value::Bool(o.bools[i]),
                });
            }
            C::Int16 => i64::from(o.i16s[i]),
            C::Int32 => i64::from(o.i32s[i]),
            C::Int64 => o.i64s[i],
            // A float-class host result carries its class's built-in value (builtin-registration.md
            // §7 step 6c item 6d).
            C::Float32 => {
                let v = Value::Float32(o.f32s[i]);
                return Ok(match entry {
                    Some(e) => crate::host_class_lanes::host_class_value_of(e, v),
                    None => v,
                });
            }
            C::Float64 => {
                let v = Value::Float64(o.f64s[i]);
                return Ok(match entry {
                    Some(e) => crate::host_class_lanes::host_class_value_of(e, v),
                    None => v,
                });
            }
            C::Bytes => {
                let s = sig.result.stride;
                let body = &o.bytes[i * s..(i + 1) * s];
                return Ok(match entry {
                    Some(e) => crate::host_type::host_value_of(e, body.to_vec()),
                    None => match <[u8; 16]>::try_from(body) {
                        Ok(u) => Value::Uuid(u),
                        Err(_) => unreachable!("the one built-in bytes(n) type is uuid"),
                    },
                });
            }
            _ => {
                // varbytes
                let body = std::mem::take(&mut var[i]);
                // The UTF-8 check is a property of the result type: its output is text that must be
                // UTF-8 (layout-classes.md §13.7 item 5). The other built-in varbytes type is bytea.
                if !self.result.output_is_utf8_text() {
                    return Ok(match entry {
                        Some(e) => crate::host_type::host_value_of(e, body),
                        None => Value::Bytea(body),
                    });
                }
                // Validated as convert_from(…, 'UTF8') validates its input: an invalid sequence or a
                // NUL byte is 22021 at this row (extensibility.md §4.2.1 "The output").
                let s = match String::from_utf8(body) {
                    Ok(s) if !s.contains('\0') => s,
                    Ok(s) => {
                        return Err(crate::executor::decode_utf8_text(s.as_bytes())
                            .expect_err("a NUL byte is an error"));
                    }
                    Err(e) => {
                        return Err(crate::executor::decode_utf8_text(e.as_bytes())
                            .expect_err("invalid UTF-8 is an error"));
                    }
                };
                // A string-valued type's body is its inline value (its codec's kind: text, bpchar,
                // json, jsonpath).
                let kind = match entry {
                    Some(e) => e.value_kind,
                    None => crate::host_type::preloaded_of_scalar(self.result.scalar())
                        .and_then(|e| e.value_kind),
                };
                return Ok(kind
                    .unwrap_or(crate::host_type::InlineKind::Text)
                    .string_value(s));
            }
        };
        // An integer class.
        if let Some(e) = entry {
            return Ok(crate::host_type::host_int_value_of(e, n));
        }
        Ok(Value::Int(n))
    }

    /// This function's size-scaled argument charge for one call (extensibility.md §9 design (b)):
    /// its declared units per byte times the arguments' payload bytes (memory.md §3's payload, the
    /// measure `scalar_byte` charges), saturating. A NULL argument has no payload.
    pub(crate) fn size_charge(&self, args: &[Value]) -> i64 {
        let bytes = args.iter().fold(0i64, |acc, a| {
            acc.saturating_add(crate::memsize::payload_bytes(a))
        });
        self.per_byte.saturating_mul(bytes)
    }

    /// Charge this function's size-scaled argument charge for one call and guard (a no-op for a
    /// function without one).
    pub(crate) fn charge_size(&self, m: &mut crate::cost::Meter, args: &[Value]) -> Result<()> {
        if self.per_byte == 0 {
            return Ok(());
        }
        m.charge(self.size_charge(args));
        m.guard()
    }

    /// Whether a call of `n` positional arguments may reach the function: its parameter count,
    /// fewer down to the defaults, or, for a variadic function, more (extensibility.md §4.2.7).
    pub(crate) fn takes_arg_count(&self, n: usize) -> bool {
        let arity = self.arg_types.len();
        n == arity
            || (n < arity && n + self.defaults.len() >= arity)
            || (self.variadic && n >= arity)
    }

    /// Whether this function's signature matches `arg_tys` exactly (arity + per-position type).
    pub(crate) fn signature_matches(&self, arg_tys: &[SigType]) -> bool {
        self.arg_types.len() == arg_tys.len()
            && std::iter::zip(&self.arg_types, arg_tys).all(|(a, b)| a == b)
    }
}

/// Convert an argument the coercion pass admitted to its call's type at its position, `slot`
/// (spec/design/arg-coercion.md §4): an integer for a `decimal` parameter at scale 0, an `f32` for an
/// `f64` one. Integer widths share one value form, so integer widening needs nothing. The kernel only
/// ever sees values of its call's types: a function's declared types, or for a generic function the
/// types its call's binding decided (the placeholder converts nothing).
pub(crate) fn coerce_sig_arg(slot: &SigType, v: Value) -> Value {
    match (slot, v) {
        (SigType::Scalar(ScalarType::Decimal), Value::Int(n)) => {
            Value::Decimal(crate::decimal::Decimal::from_i64(n))
        }
        (SigType::Scalar(ScalarType::Float64), Value::Float32(f)) => Value::Float64(f64::from(f)),
        (_, v) => v,
    }
}

/// Whether any column of a batch holds a value [`coerce_sig_arg`] converts to its slot.
fn needs_coercion(slots: &[SigType], args: &[Vec<Value>]) -> bool {
    std::iter::zip(args, slots).any(|(col, slot)| match slot {
        SigType::Scalar(ScalarType::Decimal) => col.iter().any(|v| matches!(v, Value::Int(_))),
        SigType::Scalar(ScalarType::Float64) => col.iter().any(|v| matches!(v, Value::Float32(_))),
        _ => false,
    })
}

// ---- lane kernels (extensibility.md §4.2.1 "Lane kernels", layout-classes.md §13.6) -------------

/// How many argument lanes a lane-kernel call builds on the stack; a call with more collects them
/// into a vector.
const LANE_INLINE_ARGS: usize = 4;

/// The lane form of one declared type of a lane kernel: its layout class and, for `bytes(n)`, the
/// stride `n`.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub(crate) struct LaneForm {
    class: crate::layout_gen::LayoutClass,
    stride: usize,
}

/// A lane kernel's argument and result forms, and the registered entry of a host result type
/// (`None` for a built-in result), fixed at registration.
pub(crate) struct LaneSig {
    pub(crate) args: Vec<LaneForm>,
    result: LaneForm,
    result_entry: Option<crate::host_type::HostEntry>,
}

/// The lane form of a declared type; `None` for a class with none (`interval`, `decimal`,
/// `jsonb`).
pub(crate) fn lane_form_of(t: &SigType, hosts: &HostTypeRegistry) -> Option<LaneForm> {
    use crate::layout_gen::LayoutClass as C;
    let (class, stride) = match t {
        SigType::Host(h) => match hosts.sig_host(h) {
            Some(e) => (e.class(), e.bytes_width().unwrap_or(0)),
            None => (h.layout.class(), h.layout.bytes_width().unwrap_or(0)),
        },
        SigType::Scalar(s) => {
            let row = s.layout();
            (row.class, row.param as usize)
        }
    };
    match class {
        C::Interval | C::Decimal | C::Jsonb => None,
        C::Bytes => Some(LaneForm { class, stride }),
        _ => Some(LaneForm { class, stride: 0 }),
    }
}

/// Typed columns of one lane — an argument's, or the output's — reused from call to call; only the
/// column of the lane's class is in use. An argument lane of a non-strict call also carries its NULL
/// mask.
#[derive(Default)]
pub(crate) struct LaneCols {
    bools: Vec<bool>,
    i16s: Vec<i16>,
    i32s: Vec<i32>,
    i64s: Vec<i64>,
    f32s: Vec<f32>,
    f64s: Vec<f64>,
    bytes: Vec<u8>,
    ends: Vec<u32>,
    /// One element per row, `true` for a NULL row, in use only when `has_nulls`.
    null_mask: Vec<bool>,
    has_nulls: bool,
}

impl LaneCols {
    const fn new() -> Self {
        LaneCols {
            bools: Vec::new(),
            i16s: Vec::new(),
            i32s: Vec::new(),
            i64s: Vec::new(),
            f32s: Vec::new(),
            f64s: Vec::new(),
            bytes: Vec::new(),
            ends: Vec::new(),
            null_mask: Vec::new(),
            has_nulls: false,
        }
    }

    /// The lane's NULL mask: `None` when no row is NULL.
    pub(crate) fn nulls(&self) -> Option<&[bool]> {
        self.has_nulls.then_some(&self.null_mask[..])
    }

    /// Already-decoded fixed-width words can be compacted without
    /// constructing SQL values or re-reading their originating leaf.
    pub(crate) fn fill_words(
        &mut self,
        form: LaneForm,
        ty: ScalarType,
        col: impl Iterator<Item = Option<i64>> + Clone,
    ) -> Option<()> {
        use crate::layout_gen::LayoutClass as C;
        let stored = ty.layout().class;
        self.set_nulls(col.clone().map(|x| x.is_none()));
        let values = col.map(Option::unwrap_or_default);
        match form.class {
            C::Int16 if stored == C::Int16 => {
                self.i16s.clear();
                self.i16s.extend(values.map(|x| x as i16));
            }
            C::Int32 if matches!(stored, C::Int16 | C::Int32) => {
                self.i32s.clear();
                self.i32s.extend(values.map(|x| x as i32));
            }
            C::Int64 if ty.class_integer() => {
                self.i64s.clear();
                self.i64s.extend(values);
            }
            C::Bool if stored == C::Bool => {
                self.bools.clear();
                self.bools.extend(values.map(|x| x != 0));
            }
            C::Float32 if stored == C::Float32 => {
                self.f32s.clear();
                self.f32s.extend(values.map(|x| f32::from_bits(x as u32)));
            }
            C::Float64 if matches!(stored, C::Float32 | C::Float64) => {
                self.f64s.clear();
                self.f64s.extend(values.map(|x| {
                    if stored == C::Float32 {
                        f64::from(f32::from_bits(x as u32))
                    } else {
                        f64::from_bits(x as u64)
                    }
                }));
            }
            _ => return None,
        }
        Some(())
    }

    /// Fill this lane with column `col` (`n ≥ 1` values of a type of `form`), each value as its class
    /// carries it: a bool-class value its boolean (a `boolean`, a bool host value), an integer-class
    /// value its integer (a date its day count, a timestamp or time its microseconds, an integer host
    /// value its value), a float its value, a `bytes(n)` or `varbytes` value its body. A NULL (a
    /// non-strict function's argument) is marked in the NULL mask and takes its class's zero: `0`,
    /// `false`, `0.0`, `n` zero bytes, or an empty string.
    pub(crate) fn fill<'a>(
        &mut self,
        form: LaneForm,
        col: impl Iterator<Item = &'a Value> + Clone,
    ) {
        use crate::layout_gen::LayoutClass as C;
        self.set_nulls(col.clone().map(|v| matches!(v, Value::Null)));
        match form.class {
            C::Bool => {
                self.bools.clear();
                self.bools.extend(col.map(|v| match v {
                    Value::Bool(b) => *b,
                    Value::Host(h) => h.as_bool() == Some(true),
                    _ => false,
                }));
            }
            C::Int16 => {
                self.i16s.clear();
                self.i16s.extend(col.map(|v| lane_int(v) as i16));
            }
            C::Int32 => {
                self.i32s.clear();
                self.i32s.extend(col.map(|v| lane_int(v) as i32));
            }
            C::Int64 => {
                self.i64s.clear();
                self.i64s.extend(col.map(lane_int));
            }
            C::Float32 => {
                self.f32s.clear();
                // A float32-class host value is read as its f32 (§7 step 6c item 6d).
                self.f32s.extend(col.map(|v| match v {
                    Value::Float32(f) => *f,
                    Value::Host(h) => match h.repr {
                        crate::host_type::HostRepr::F32(f) => f,
                        _ => 0.0,
                    },
                    _ => 0.0,
                }));
            }
            C::Float64 => {
                self.f64s.clear();
                self.f64s.extend(col.map(|v| match v {
                    Value::Float64(f) => *f,
                    Value::Float32(f) => f64::from(*f),
                    Value::Host(h) => h.as_float().unwrap_or(0.0),
                    _ => 0.0,
                }));
            }
            C::Bytes => {
                self.bytes.clear();
                for v in col {
                    match v {
                        Value::Null => self.bytes.resize(self.bytes.len() + form.stride, 0),
                        v => self.bytes.extend_from_slice(lane_body(v)),
                    }
                }
            }
            _ => {
                // varbytes
                self.bytes.clear();
                self.ends.clear();
                for v in col {
                    self.bytes.extend_from_slice(lane_body(v));
                    self.ends.push(self.bytes.len() as u32);
                }
            }
        }
    }

    fn set_nulls(&mut self, nulls: impl Iterator<Item = bool> + Clone) {
        self.has_nulls = nulls.clone().any(|b| b);
        if self.has_nulls {
            self.null_mask.clear();
            self.null_mask.extend(nulls);
        }
    }

    /// Gather selected positions using the stored width for reads and
    /// the kernel's declared form for writes (layout-classes.md §7.4).
    /// Decline before dispatch on any deferred or unchecked input.
    pub(crate) fn fill_packed(
        &mut self,
        form: LaneForm,
        leaf: &crate::format::PackedLeaf,
        c: usize,
        span: std::ops::Range<usize>,
        members: &[usize],
        strict: bool,
    ) -> Option<()> {
        use crate::layout_gen::LayoutClass as C;
        let ty = leaf.lane_carrier(c)?;
        let stored = ty.layout().class;
        let rows = members.iter().map(|&k| span.start + k);
        // Strict calls already excluded NULLs. Other calls need a mask
        // in compact order. Reuse that mask for zero placeholders instead
        // of reading the page's NULL bits again during numeric decoding.
        if strict {
            self.has_nulls = false;
        } else if span.len() <= 256
            && let Some(absent) = leaf.fixed_nulls(c, span.clone())
        {
            self.set_nulls(
                members
                    .iter()
                    .map(|&k| absent[k / 64] & (1 << (k % 64)) != 0),
            );
        } else {
            self.set_nulls(rows.clone().map(|i| leaf.is_null(c, i)));
        }
        let missing = |j: usize| self.has_nulls && self.null_mask[j];
        let integer = |(j, i)| {
            if missing(j) {
                0
            } else {
                leaf.present_integer(c, i, ty)
            }
        };
        match form.class {
            C::Bool if stored == C::Bool => {
                self.bools.clear();
                for i in rows {
                    self.bools.push(match leaf.value_span(c, i).as_deref() {
                        None | Some([0]) => false,
                        Some([1]) => true,
                        _ => return None,
                    });
                }
            }
            C::Int16 if stored == C::Int16 => {
                self.i16s.clear();
                self.i16s
                    .extend(rows.enumerate().map(|i| integer(i) as i16));
            }
            C::Int32 if matches!(stored, C::Int16 | C::Int32) => {
                self.i32s.clear();
                self.i32s
                    .extend(rows.enumerate().map(|i| integer(i) as i32));
            }
            C::Int64 if ty.class_integer() => {
                self.i64s.clear();
                self.i64s.extend(rows.enumerate().map(integer));
            }
            C::Float32 if stored == C::Float32 => {
                let col = leaf.float_column(c)?;
                self.f32s.clear();
                self.f32s.extend(rows.enumerate().map(|(j, i)| {
                    let bits = if missing(j) { 0 } else { col.present_bits(i) };
                    f32::from_bits(bits as u32)
                }));
            }
            C::Float64 if matches!(stored, C::Float32 | C::Float64) => {
                let col = leaf.float_column(c)?;
                self.f64s.clear();
                self.f64s.extend(rows.enumerate().map(|(j, i)| {
                    let bits = if missing(j) { 0 } else { col.present_bits(i) };
                    if stored == C::Float32 {
                        f64::from(f32::from_bits(bits as u32))
                    } else {
                        f64::from_bits(bits as u64)
                    }
                }));
            }
            C::Bytes | C::Varbytes if matches!(stored, C::Bytes | C::Varbytes) => {
                let utf8 = stored == C::Varbytes && !ty.is_varbytes_carrier();
                self.bytes.clear();
                self.ends.clear();
                for i in rows {
                    if let Some(span) = leaf.value_span(c, i) {
                        let body = if stored == C::Bytes {
                            &span[..]
                        } else {
                            crate::format::inline_string_payload(&span)?
                        };
                        if utf8 {
                            std::str::from_utf8(body).ok()?;
                        }
                        if form.class == C::Bytes && body.len() != form.stride {
                            return None;
                        }
                        self.bytes.extend_from_slice(body);
                    } else if form.class == C::Bytes {
                        self.bytes.resize(self.bytes.len() + form.stride, 0);
                    }
                    if form.class == C::Varbytes {
                        self.ends.push(self.bytes.len() as u32);
                    }
                }
            }
            _ => return None,
        }
        Some(())
    }

    /// Only a varbytes *value* has a payload charge, even if its column
    /// uses a fixed stride. Keep the charge at the original row.
    pub(crate) fn add_sizes(
        &self,
        form: LaneForm,
        members: &[usize],
        sizes: &mut [i64],
        rate: i64,
    ) {
        if form.class == crate::layout_gen::LayoutClass::Varbytes {
            let mut start = 0;
            for (&k, &end) in members.iter().zip(&self.ends) {
                sizes[k] = sizes[k].saturating_add(rate.saturating_mul(i64::from(end - start)));
                start = end;
            }
        }
    }

    /// This lane, filled for `form`, as the kernel reads it.
    fn lane(&self, form: LaneForm) -> Lane<'_> {
        use crate::layout_gen::LayoutClass as C;
        match form.class {
            C::Bool => Lane::Bool(&self.bools),
            C::Int16 => Lane::I16(&self.i16s),
            C::Int32 => Lane::I32(&self.i32s),
            C::Int64 => Lane::I64(&self.i64s),
            C::Float32 => Lane::F32(&self.f32s),
            C::Float64 => Lane::F64(&self.f64s),
            C::Bytes => Lane::Fixed {
                bytes: &self.bytes,
                stride: form.stride,
            },
            _ => Lane::Var {
                blob: &self.bytes,
                ends: &self.ends,
            },
        }
    }

    /// Make this the output of `n` rows of `form`: the class's column `n` zeroed elements (`n`
    /// strides for `bytes(n)`), or, for `varbytes`, `var` `n` empty byte strings.
    fn prepare(&mut self, form: LaneForm, n: usize, var: &mut Vec<Vec<u8>>) {
        use crate::layout_gen::LayoutClass as C;
        fn zeroed<T: Default + Clone>(v: &mut Vec<T>, n: usize) {
            v.clear();
            v.resize(n, T::default());
        }
        match form.class {
            C::Bool => zeroed(&mut self.bools, n),
            C::Int16 => zeroed(&mut self.i16s, n),
            C::Int32 => zeroed(&mut self.i32s, n),
            C::Int64 => zeroed(&mut self.i64s, n),
            C::Float32 => zeroed(&mut self.f32s, n),
            C::Float64 => zeroed(&mut self.f64s, n),
            C::Bytes => zeroed(&mut self.bytes, n * form.stride),
            _ => {
                // A row a kernel answered was moved out; one it did not keeps its bytes until here.
                for b in var.iter_mut() {
                    b.clear();
                }
                var.resize_with(n, Vec::new);
            }
        }
    }

    /// The output of `n` rows of `form`, prepared by [`prepare`](Self::prepare).
    fn output<'a>(&'a mut self, form: LaneForm, n: usize, var: &'a mut [Vec<u8>]) -> LaneOut<'a> {
        use crate::layout_gen::LayoutClass as C;
        match form.class {
            C::Bool => LaneOut::Bool(&mut self.bools[..n]),
            C::Int16 => LaneOut::I16(&mut self.i16s[..n]),
            C::Int32 => LaneOut::I32(&mut self.i32s[..n]),
            C::Int64 => LaneOut::I64(&mut self.i64s[..n]),
            C::Float32 => LaneOut::F32(&mut self.f32s[..n]),
            C::Float64 => LaneOut::F64(&mut self.f64s[..n]),
            C::Bytes => LaneOut::Fixed {
                bytes: &mut self.bytes[..n * form.stride],
                stride: form.stride,
            },
            _ => LaneOut::Var(&mut var[..n]),
        }
    }
}

/// An integer-class value's integer: an integer, a date's day count, a timestamp's, timestamptz's or
/// time's microseconds, an integer host value's value.
fn lane_int(v: &Value) -> i64 {
    match v {
        Value::Int(n) | Value::Timestamp(n) | Value::Timestamptz(n) | Value::Time(n) => *n,
        Value::Date(d) => i64::from(*d),
        Value::Host(h) => h.as_int().unwrap_or(0),
        // Unreachable: a resolved, coerced argument of an integer class is one of the above.
        _ => 0,
    }
}

/// A `bytes(n)` or `varbytes` value's content: a uuid's 16 bytes, text's UTF-8, a bytea's bytes,
/// json's and jsonpath's text, a host value's body.
fn lane_body(v: &Value) -> &[u8] {
    match v {
        Value::Uuid(u) => u,
        Value::Text(s) | Value::Bpchar(s) | Value::Json(s) | Value::JsonPath(s) => s.as_bytes(),
        Value::Bytea(b) => b,
        Value::Host(h) => h.body(),
        // Unreachable: a resolved argument of a bytes class is one of the above.
        _ => &[],
    }
}

/// Call `f` with `args` (one non-NULL value per argument, of the types `forms` were fixed for) as
/// one-row lanes, built in this thread's reusable call storage ([`CallScratch`]) — a host aggregate's
/// lane step over a run of one row (extensibility.md §4.2.3). The storage is taken for the call, so
/// a step that re-enters the engine works in fresh storage.
pub(crate) fn with_one_row_lanes<R>(
    forms: &[LaneForm],
    args: &[Value],
    f: impl FnOnce(&[Lane<'_>]) -> R,
) -> R {
    let mut sc = CALL_SCRATCH.with(std::cell::Cell::take);
    let ls = &mut sc.lanes;
    if ls.args.len() < args.len() {
        ls.args.resize_with(args.len(), LaneCols::default);
    }
    for ((cols, form), v) in ls.args.iter_mut().zip(forms).zip(args) {
        cols.fill(*form, std::iter::once(v));
    }
    let out = if args.len() <= LANE_INLINE_ARGS {
        let mut inline = [Lane::Bool(&[]); LANE_INLINE_ARGS];
        for (j, form) in forms.iter().enumerate() {
            inline[j] = ls.args[j].lane(*form);
        }
        f(&inline[..args.len()])
    } else {
        let lanes: Vec<Lane<'_>> = std::iter::zip(ls.args.iter(), forms)
            .map(|(c, form)| c.lane(*form))
            .collect();
        f(&lanes)
    };
    CALL_SCRATCH.with(|c| c.set(sc));
    out
}

/// A lane kernel's reusable argument and output lanes (extensibility.md §4.2.1 "The call path's
/// floor"), kept beside the value frames a batch reuses — a prefetch slot's, a value run's, the
/// batch-of-one call storage — so a call allocates only what a larger batch or a `varbytes` result
/// needs. Never shared by two live calls.
#[derive(Default)]
pub(crate) struct LaneScratch {
    args: Vec<LaneCols>,
    out: LaneCols,
    /// A `varbytes` output's byte strings, one per row.
    var: Vec<Vec<u8>>,
}

/// A fixed scalar that requires no conversion or per-value validation
/// before an aggregate consumes its carrier (layout-classes.md §7.4).
pub(crate) enum LaneScalar {
    Integer(i64),
    Float(f64),
    Bool(bool),
}

impl LaneSig {
    // Every bit pattern of either fixed-width carrier is a valid
    // answer. A domain with additional checks still needs replay.
    pub(crate) fn reusable_float(&self) -> bool {
        use crate::layout_gen::LayoutClass as C;
        matches!(self.result.class, C::Float32 | C::Float64) && !self.needs_result_check()
    }

    fn needs_result_check(&self) -> bool {
        self.result_entry.as_ref().is_some_and(|e| {
            e.stored_range.is_some() || e.stored_valid.is_some() || e.inline_scalarless().is_some()
        })
    }
}

impl LaneScratch {
    /// Keep writable scratch independent. The owner may be consumed
    /// or refilled separately if the enclosing aggregate falls back.
    pub(crate) fn copy_float_result(&mut self, sig: &LaneSig, owner: &Self) {
        use crate::layout_gen::LayoutClass as C;
        debug_assert!(sig.reusable_float());
        match sig.result.class {
            C::Float32 => self.out.f32s.clone_from(&owner.out.f32s),
            C::Float64 => self.out.f64s.clone_from(&owner.out.f64s),
            _ => unreachable!("floating-point lane"),
        }
    }

    /// A complete numeric output in compact call order. A custom
    /// comparison must never be replaced by the carrier's ordering.
    pub(crate) fn reduction_lane(&self, sig: &LaneSig, extrema: bool) -> Option<Lane<'_>> {
        if sig.needs_result_check()
            || extrema
                && sig
                    .result_entry
                    .as_ref()
                    .is_some_and(|e| e.custom_key() || !e.comparable())
        {
            return None;
        }
        match self.out.lane(sig.result) {
            Lane::Var { .. } | Lane::Fixed { .. } => None,
            values => Some(values),
        }
    }

    // Keep the carrier in registers in the per-row consumers. Returning
    // an Option<LaneScalar> out of line adds a copy for every operand.
    #[inline(always)]
    pub(crate) fn scalar(&self, sig: &LaneSig, i: usize) -> Option<LaneScalar> {
        use crate::layout_gen::LayoutClass as C;
        if sig.needs_result_check() {
            return None;
        }
        Some(match sig.result.class {
            C::Int16 => LaneScalar::Integer(i64::from(self.out.i16s[i])),
            C::Int32 => LaneScalar::Integer(i64::from(self.out.i32s[i])),
            C::Int64 => LaneScalar::Integer(self.out.i64s[i]),
            C::Float32 => LaneScalar::Float(f64::from(self.out.f32s[i])),
            C::Float64 => LaneScalar::Float(self.out.f64s[i]),
            C::Bool => LaneScalar::Bool(self.out.bools[i]),
            _ => return None,
        })
    }

    pub(crate) fn inputs<'a>(
        &'a mut self,
        sig: &'a LaneSig,
    ) -> impl Iterator<Item = (&'a mut LaneCols, LaneForm)> {
        if self.args.len() < sig.args.len() {
            self.args.resize_with(sig.args.len(), LaneCols::default);
        }
        self.args.iter_mut().zip(sig.args.iter().copied())
    }

    pub(crate) const fn new() -> Self {
        LaneScratch {
            args: Vec::new(),
            out: LaneCols::new(),
            var: Vec::new(),
        }
    }
}

/// The tier of a database's definitions (builtin-registration.md D1, D12 item 4): after every
/// host component, whose tiers are their places in the component order plus one
/// ([`HostTypeRegistry::component_order`](crate::host_type::HostTypeRegistry::component_order)).
/// jed's reserved component precedes them all, at [`RESERVED_TIER`].
pub(crate) const FILE_TIER: usize = usize::MAX;

/// The tier of jed's reserved component (builtin-registration.md D1 item 1): before every host
/// component, whose tiers count from 1 (their places in the component order, plus one).
pub(crate) const RESERVED_TIER: usize = 0;

/// The host scalar functions an [`Environment`](crate::Environment) carries (extensibility.md §7,
/// environment.md §5): registered on an [`EnvironmentBuilder`](crate::EnvironmentBuilder) and frozen
/// with the built environment, so every database and session using that environment sees the same
/// functions. Each function is behind an `Arc` so deriving a builder from an environment
/// (`to_builder`) shares the registered functions by reference rather than copying them.
#[derive(Clone, Default)]
pub(crate) struct ExtensionRegistry {
    pub(crate) functions: Vec<std::sync::Arc<HostFunction>>,
    /// The registered entry of each function's host result type, by function id (`None` for a
    /// built-in result), so binding a kernel's host result looks nothing up (extensibility.md
    /// §4.2.1 "The call path's floor"). Rebound whenever an entry is replaced.
    result_entries: Vec<Option<crate::host_type::HostEntry>>,
    /// The host types, casts and operators (spec/design/host-types.md).
    pub(crate) hosts: HostTypeRegistry,
    /// Every registered host aggregate (extensibility.md §4.2.3); an index is its id.
    pub(crate) aggregates: Vec<std::sync::Arc<crate::host_aggregate::HostAggregate>>,
    /// Every kernel registered by name (`register_kernel`, builtin-registration.md D12), in
    /// registration order.
    pub(crate) kernels: Vec<std::sync::Arc<crate::kernel_registry::KernelEntry>>,
    /// The reserved component's function and operator tier (reserved_tier.rs): the catalog rows
    /// `with_builtins` registers, the first tier resolution consults (D1). The process-wide tier,
    /// shared by every environment and every clone, never copied.
    reserved: Option<&'static crate::reserved_tier::ReservedTier>,
    /// The id of the first function definition of a database's view of the registry
    /// (executor/funcdef.rs): ids below it are the environment's preloaded functions, ids from it
    /// the file's definitions. `functions.len()` on the environment's own registry.
    pub(crate) file_base: usize,
    /// The functions and the aggregates by name (registry_index.rs), kept current with the lists.
    function_names: crate::registry_index::NameIndex,
    aggregate_names: crate::registry_index::NameIndex,
    /// Set only on the scratch registry the reserved tier registers jed's own scalar functions
    /// through ([`ReservedTier::function_registrations`](crate::reserved_tier::ReservedTier)), which
    /// may name a kernel not offered to a host (builtin-registration.md §7 step 6c item 3).
    seeding: bool,
}

impl ExtensionRegistry {
    /// A builder's fresh registry: jed's own types registered first, through the host-type
    /// registration path (builtin-registration.md §3.6), so a host type cannot reuse a built-in's
    /// name; then the catalog's functions, operators and aggregates as the reserved component's
    /// tier (§7 step 6a), built once per process, so the built-in names' kinds are fixed before a
    /// host registers one (D10).
    pub(crate) fn with_builtins() -> ExtensionRegistry {
        let mut r = ExtensionRegistry::default();
        r.hosts.register_builtins();
        r.register_reserved_tier(crate::reserved_tier::builtin_tier());
        r
    }

    /// The scratch registry the reserved tier `t` registers jed's own scalar functions through
    /// (builtin-registration.md §7 step 6c item 3): seeding, so a registration may name a kernel not
    /// offered to a host.
    pub(crate) fn seeding_reserved(
        t: &'static crate::reserved_tier::ReservedTier,
    ) -> ExtensionRegistry {
        let mut r = ExtensionRegistry {
            seeding: true,
            ..ExtensionRegistry::default()
        };
        r.hosts.register_builtins();
        r.register_reserved_tier(t);
        r
    }

    /// Register the reserved component's function and operator tier (only `with_builtins`, once).
    fn register_reserved_tier(&mut self, t: &'static crate::reserved_tier::ReservedTier) {
        assert!(
            self.reserved.is_none(),
            "BUG: the reserved tier is registered once, by with_builtins"
        );
        self.reserved = Some(t);
    }

    /// The registry's reserved tier. A registry with none (a scratch one) reads the process-wide
    /// built-in registry's (builtin-registration.md §2), which every environment shares.
    pub(crate) fn reserved_tier(&self) -> &'static crate::reserved_tier::ReservedTier {
        match self.reserved {
            Some(t) => t,
            None => crate::reserved_tier::builtin_tier(),
        }
    }

    /// Register a host scalar function. Errors on a **negative cost** or size cost, or an empty
    /// component identity (`22023`), an unknown type or family name (`42704`), a generic result the
    /// slots cannot decide (`42P13`, extensibility.md §4.2.6), a lane or engine kernel with a
    /// generic signature or a lane kernel over a type with no lane form (`22023`), a conflicting
    /// function kind (D10, `42723`), or a second function with an **identical `(name, arg_types)`
    /// signature** after canonicalization (`family:text` is `text`, `T[][]` is `T[]`; `42723` —
    /// signature-level, not name-level: a host may overload a name across argument types, a
    /// built-in function's included, §4.2). A signature that shadows a built-in is accepted but
    /// never reached at resolve (built-ins win, §4.2).
    pub(crate) fn register_function(&mut self, mut f: HostFunction) -> Result<()> {
        if f.cost < 0 {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!("host function {}: cost must be non-negative", f.name),
            ));
        }
        if f.per_byte < 0 {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!("host function {}: size cost must be non-negative", f.name),
            ));
        }
        crate::host_aggregate::check_component_id(
            "host function",
            &f.name,
            f.component_id.as_deref(),
        )?;
        // Resolve the declared type names (a host type must be registered first, host-types.md §2):
        // concrete scalar types, or a generic signature (extensibility.md §4.2.6) with family,
        // polymorphic or container slots or a result rule.
        let fixed_kernel = match f.kernel {
            Kernel::Lane(_) => Some(crate::executor::FixedKernel::Lane),
            Kernel::Engine(_) if self.seeding => Some(crate::executor::FixedKernel::EngineSeeding),
            Kernel::Engine(_) => Some(crate::executor::FixedKernel::Engine),
            _ => None,
        };
        // A TABLE or record set function has no one result type: its arguments resolve against a
        // placeholder result, which `resolve_host_set` then clears (executor/host_srf.rs).
        let declared_result = crate::executor::set_signature_result(&f);
        let (arg_types, result, generic) = crate::executor::resolve_host_signature(
            &self.hosts,
            &f.name,
            &f.declared_args,
            &declared_result,
            fixed_kernel,
        )?;
        f.generic = generic;
        if matches!(f.kernel, Kernel::Lane(_)) {
            f.lane = Some(self.lane_sig(&f.name, &arg_types, &result)?);
        }
        f.arg_types = arg_types;
        f.result = result;
        if let Kernel::Engine(kernel) = &f.kernel {
            let kernel = kernel.clone();
            f.ekernel = Some(crate::engine_kernel::resolve_engine_kernel(
                &mut f,
                &kernel,
                self.seeding,
            )?);
            if f.prepare.is_some() {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    format!(
                        "host function {}: a function naming an engine kernel cannot have a prepare hook",
                        f.name
                    ),
                ));
            }
        }
        // The call notation: names, defaults and VARIADIC (extensibility.md §4.2.7).
        crate::executor::resolve_call_notation(&self.hosts, &mut f)?;
        // A set-returning function's output (executor/host_srf.rs) and a window function's facts
        // (executor/host_window.rs).
        crate::executor::resolve_host_set(&self.hosts, &mut f)?;
        crate::executor::resolve_host_window(&mut f)?;
        self.check_builtin_name_kind("host function", &f.name, f.func_kind())?;
        for &id in self.aggregates_named(&f.name) {
            let a = &self.aggregates[id];
            if a.conflicts_with(&f) {
                return Err(host_kind_conflict("host function", &f.name, a.kind()));
            }
        }
        let slots = crate::executor::signature_slot_names(&f);
        for &id in self.functions_named(&f.name) {
            let other = &self.functions[id];
            if other.func_kind() != f.func_kind() {
                return Err(host_kind_conflict(
                    "host function",
                    &f.name,
                    other.func_kind(),
                ));
            }
            if crate::executor::signature_slot_names(other) == slots {
                return Err(EngineError::new(
                    SqlState::DuplicateFunction,
                    format!(
                        "host function {} already registered with this signature",
                        f.name
                    ),
                ));
            }
        }
        // A concrete function's types, which every call of it shares (extensibility.md §4.2.8).
        if f.generic.is_none() {
            let args: Vec<crate::executor::ResolvedType> = f
                .arg_types
                .iter()
                .map(|t| crate::executor::hosts_resolved(&self.hosts, t))
                .collect();
            let result = crate::executor::set_static_result(&f)
                .unwrap_or_else(|| crate::executor::hosts_resolved(&self.hosts, &f.result));
            f.static_types = Some(std::sync::Arc::new(crate::executor::HostCallTypes::of(
                &args, &result,
            )));
        }
        f.component = self.hosts.note_component();
        self.result_entries.push(self.result_entry(&f.result));
        self.function_names.add(&f.name, self.functions.len());
        self.functions.push(std::sync::Arc::new(f));
        self.file_base = self.functions.len();
        Ok(())
    }

    /// Whether function `id` is a database's definition, not a preloaded function (D1's tiers).
    pub(crate) fn is_file_tier(&self, id: usize) -> bool {
        id >= self.file_base
    }

    /// Host function `id`'s tier (builtin-registration.md D1): its component's place plus one (after
    /// [`RESERVED_TIER`]), or [`FILE_TIER`] for a database's definition.
    pub(crate) fn function_tier(&self, id: usize) -> usize {
        if self.is_file_tier(id) {
            return FILE_TIER;
        }
        self.functions[id].component + 1
    }

    /// Host aggregate `id`'s tier, as [`function_tier`](Self::function_tier): a database's
    /// aggregate definition (executor/opdef.rs) is of the file tier.
    pub(crate) fn aggregate_tier(&self, id: usize) -> usize {
        let a = &self.aggregates[id];
        if a.def.is_some() {
            return FILE_TIER;
        }
        a.component + 1
    }

    /// Whether host aggregates `ids` are of more than one tier, which the matchers then partition.
    pub(crate) fn aggregates_tiered(&self, ids: &[usize]) -> bool {
        match ids.split_first() {
            Some((&first, rest)) => {
                let t = self.aggregate_tier(first);
                rest.iter().any(|&id| self.aggregate_tier(id) != t)
            }
            None => false,
        }
    }

    /// A database's view of this (environment) registry: its preloaded functions followed by
    /// `defs`, the database's bound definitions in key order (executor/funcdef.rs).
    pub(crate) fn with_definitions(&self, defs: Vec<HostFunction>) -> ExtensionRegistry {
        let mut r = self.clone();
        r.functions.truncate(self.file_base);
        r.result_entries.truncate(self.file_base);
        for f in defs {
            r.result_entries.push(f.def_result_entry.clone());
            r.functions.push(std::sync::Arc::new(f));
        }
        r.function_names =
            crate::registry_index::NameIndex::of(r.functions.iter().map(|f| f.name.as_str()));
        r
    }

    /// The ids of the functions of `name` (every kind), in registration order.
    #[inline]
    pub(crate) fn functions_named(&self, name: &str) -> &[usize] {
        self.function_names.get(name)
    }

    /// The ids of the aggregates of `name`, in registration order.
    #[inline]
    pub(crate) fn aggregates_named(&self, name: &str) -> &[usize] {
        self.aggregate_names.get(name)
    }

    /// Append host aggregate `a`, recording its name.
    pub(crate) fn push_aggregate(
        &mut self,
        a: std::sync::Arc<crate::host_aggregate::HostAggregate>,
    ) {
        self.aggregate_names.add(&a.name, self.aggregates.len());
        self.aggregates.push(a);
    }

    /// Replace the aggregates with `aggs` (a database's view, executor/opdef.rs), reindexing them.
    pub(crate) fn set_aggregates(
        &mut self,
        aggs: Vec<std::sync::Arc<crate::host_aggregate::HostAggregate>>,
    ) {
        self.aggregate_names =
            crate::registry_index::NameIndex::of(aggs.iter().map(|a| a.name.as_str()));
        self.aggregates = aggs;
    }

    /// The registered function at `id` as its shared entry.
    pub(crate) fn function_arc(&self, id: usize) -> &std::sync::Arc<HostFunction> {
        &self.functions[id]
    }

    /// A lane kernel's argument and result forms: a type with no lane form is `22023`.
    pub(crate) fn lane_sig(
        &self,
        name: &str,
        args: &[SigType],
        result: &SigType,
    ) -> Result<LaneSig> {
        let form = |t: &SigType| {
            lane_form_of(t, &self.hosts).ok_or_else(|| {
                EngineError::new(
                    SqlState::InvalidParameterValue,
                    format!(
                        "host function {name}: a lane kernel cannot take type {}",
                        t.canonical_name()
                    ),
                )
            })
        };
        Ok(LaneSig {
            args: args.iter().map(form).collect::<Result<_>>()?,
            result: form(result)?,
            result_entry: self.result_entry(result),
        })
    }

    /// The registered entry of a host result type (`None` for a built-in one).
    pub(crate) fn result_entry(&self, result: &SigType) -> Option<crate::host_type::HostEntry> {
        match result {
            SigType::Host(h) => self.hosts.sig_host(h).cloned(),
            SigType::Scalar(_) => None,
        }
    }

    /// Give a registered host type its GiST opclass (host-types.md §7). The type's entry is
    /// replaced, so the result entries naming it are rebound.
    pub(crate) fn register_gist_opclass(
        &mut self,
        type_name: &str,
        op: crate::host_type::HostGistOpclass,
        named: bool,
    ) -> Result<()> {
        self.hosts
            .register_gist_opclass(type_name, op, named, &self.functions)?;
        let entries: Vec<_> = self
            .functions
            .iter()
            .map(|f| self.result_entry(&f.result))
            .collect();
        self.result_entries = entries;
        Ok(())
    }

    /// Give a registered host type its GIN opclass (builtin-registration.md §7 step 7e), rebinding
    /// the result entries as [`register_gist_opclass`](Self::register_gist_opclass) does.
    pub(crate) fn register_gin_opclass(
        &mut self,
        type_name: &str,
        op: crate::host_type::HostGinOpclass,
    ) -> Result<()> {
        self.hosts.register_gin_opclass(type_name, op)?;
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
    #[inline]
    pub(crate) fn has_function(&self, name: &str) -> bool {
        self.functions_named(name)
            .iter()
            .any(|&id| self.functions[id].scalar())
    }

    /// Whether a registered set-returning host function has this name (a FROM-clause row source,
    /// executor/host_srf.rs).
    #[inline]
    pub(crate) fn has_set_function(&self, name: &str) -> bool {
        self.functions_named(name)
            .iter()
            .any(|&id| self.functions[id].set.is_some())
    }

    /// Whether a registered host window function has this name (called only with OVER,
    /// executor/host_window.rs).
    #[inline]
    pub(crate) fn has_window_function(&self, name: &str) -> bool {
        self.functions_named(name)
            .iter()
            .any(|&id| self.functions[id].window.is_some())
    }

    /// Resolve `(name, arg_types)` to a host-function **id** (a stable index into this frozen
    /// set) by exact scalar signature. `None` ⇒ no host overload (the caller falls through to
    /// `42883`).
    pub(crate) fn resolve(&self, name: &str, arg_tys: &[SigType]) -> Option<usize> {
        self.functions_named(name).iter().copied().find(|&id| {
            let f = &self.functions[id];
            f.scalar() && f.signature_matches(arg_tys)
        })
    }

    /// The registered function a persisted dependency names: its name and signature, a generic
    /// function's slots by spelling (builtin-registration.md §7 step 7b). `None` when none is
    /// registered.
    pub(crate) fn resolve_dep(&self, dep: &crate::catalog::HostFuncDep) -> Option<usize> {
        self.functions_named(&dep.name).iter().copied().find(|&id| {
            let f = &self.functions[id];
            f.scalar() && crate::executor::dep_sig_matches(dep, f)
        })
    }

    /// Overload selection checks names. A persisted call also pins the concrete types
    /// in its signature (extensibility.md §8.0). As in persisted_sig, read the final
    /// registration for the GiST flag a type may acquire after function registration.
    pub(crate) fn binding_types_current(
        &self,
        dep: &crate::catalog::HostFuncDep,
        f: &HostFunction,
    ) -> bool {
        let current = |stored: &SigType| match stored {
            SigType::Host(h) => self.hosts.sig_host(h).is_some_and(|e| {
                e.component_id == h.component_id
                    && e.version == h.version
                    && e.recorded_layout() == h.layout
            }),
            SigType::Scalar(_) => true,
        };
        for (i, arg) in dep.arg_types.iter().enumerate() {
            if dep.arg_spellings.get(i).is_none_or(String::is_empty) && !current(arg) {
                return false;
            }
        }
        // A different declared result remains a change to the function itself.
        !dep.result_spelling.is_empty() || dep.result != f.result || current(&dep.result)
    }

    /// Verify every stored type before resolution can attempt a conversion under a new type.
    pub(crate) fn for_bindings(
        &self,
        deps: &[crate::catalog::HostFuncDep],
    ) -> Result<std::borrow::Cow<'_, Self>> {
        self.bind_signatures(deps, true)
    }

    /// Restrict name and symbol lookup while re-resolving a stored expression. Keep
    /// the original function ids: execution uses the unfiltered statement registry.
    /// Functions reached through a registered cast have a separate binding role.
    /// Rebuilds refresh type identities. Index integrity classifies them separately.
    pub(crate) fn bind_signatures(
        &self,
        deps: &[crate::catalog::HostFuncDep],
        verify_types: bool,
    ) -> Result<std::borrow::Cow<'_, Self>> {
        use std::borrow::Cow;
        if deps.is_empty() && self.functions.is_empty() {
            return Ok(Cow::Borrowed(self));
        }
        let mut functions = Vec::new();
        let mut operators = Vec::new();
        let mut casts = Vec::new();
        for dep in deps {
            let Some(id) = self.resolve_dep(dep) else {
                if self.functions_named(&dep.name).is_empty() {
                    return Err(EngineError::new(
                        SqlState::UndefinedFunction,
                        format!("function does not exist: {}", dep.name),
                    ));
                }
                return Err(EngineError::new(
                    SqlState::CollationVersionMismatch,
                    format!(
                        "stored function signature no longer matches the file: {}",
                        dep.name
                    ),
                ));
            };
            if verify_types && !self.binding_types_current(dep, self.function(id)) {
                return Err(EngineError::new(
                    SqlState::CollationVersionMismatch,
                    format!(
                        "stored function type no longer matches the file: {}",
                        dep.name
                    ),
                ));
            }
            for role in &dep.roles {
                if role == crate::catalog::CAST_ROLE {
                    casts.push(id);
                    continue;
                }
                if role.is_empty() {
                    functions.push(id);
                    continue;
                }
                let ops = self.hosts.operators_spelled(role);
                let Some(&op) = ops.iter().find(|&&i| self.hosts.operators[i].func == id) else {
                    if ops.is_empty() {
                        return Err(EngineError::new(
                            SqlState::UndefinedFunction,
                            format!("operator does not exist: {role}"),
                        ));
                    }
                    return Err(EngineError::new(
                        SqlState::CollationVersionMismatch,
                        format!("stored operator binding no longer matches the file: {role}"),
                    ));
                };
                operators.push(op);
            }
        }
        // The matcher breaks ties by registration order, not the order on disk.
        functions.sort_unstable();
        operators.sort_unstable();
        for &id in &casts {
            if !self
                .hosts
                .casts
                .iter()
                .chain(&self.hosts.catalog_casts)
                .any(|c| c.func == id)
            {
                return Err(EngineError::new(
                    SqlState::CollationVersionMismatch,
                    format!(
                        "stored cast binding no longer matches the file: {}",
                        self.functions[id].name
                    ),
                ));
            }
        }
        let mut bound = self.clone();
        // Direct engine casts have no named function dependency. Built-in
        // conversions live in the separate, shared preloaded cast registry.
        casts.sort_unstable();
        bound
            .hosts
            .retain_casts(|id| self.functions[id].cast_kernel || casts.binary_search(&id).is_ok());
        bound.function_names = crate::registry_index::NameIndex::default();
        for id in functions {
            bound.function_names.add(&self.functions[id].name, id);
        }
        bound.hosts.set_operators(
            operators
                .into_iter()
                .map(|i| self.hosts.operators[i].clone())
                .collect(),
        );
        Ok(Cow::Owned(bound))
    }

    /// Whether a registered function of this name may take a call of `n` arguments: its parameter
    /// count, or fewer down to its defaults, or more into its variadic parameter (extensibility.md
    /// §4.2.7) — a host candidate of the argument-coercion pass (spec/design/arg-coercion.md §4.2).
    #[inline]
    pub(crate) fn takes_call(&self, name: &str, n: usize) -> bool {
        self.functions_named(name).iter().any(|&id| {
            let f = &self.functions[id];
            f.scalar() && f.takes_arg_count(n)
        })
    }

    /// Whether a variadic host function of this name exists, which the VARIADIC keyword may call
    /// (extensibility.md §4.2.7).
    #[inline]
    pub(crate) fn has_variadic(&self, name: &str) -> bool {
        self.functions_named(name).iter().any(|&id| {
            let f = &self.functions[id];
            f.scalar() && f.variadic
        })
    }

    /// The registered function at `id` (an index returned by [`resolve`](Self::resolve); stable for
    /// the frozen environment's lifetime).
    pub(crate) fn function(&self, id: usize) -> &HostFunction {
        &self.functions[id]
    }

    /// Whether a host function of this name and arity declares a collatable result (collation.md
    /// §1 "Function results": its call carries its arguments' collation).
    pub(crate) fn function_result_collatable(&self, name: &str, arity: usize) -> bool {
        self.functions_named(name).iter().any(|&id| {
            let f = &self.functions[id];
            f.scalar() && f.takes_arg_count(arity) && crate::executor::result_may_collate(f)
        })
    }

    /// [`function_result_collatable`](Self::function_result_collatable) for the host aggregates.
    pub(crate) fn aggregate_result_collatable(&self, name: &str, arity: usize) -> bool {
        self.aggregates_named(name).iter().any(|&id| {
            let a = &self.aggregates[id];
            a.arg_types.len() == arity && a.result.collatable()
        })
    }

    /// [`function_result_collatable`](Self::function_result_collatable) for the host operators of
    /// a symbol.
    pub(crate) fn operator_result_collatable(&self, symbol: &str) -> bool {
        self.hosts
            .operators_for(symbol)
            .any(|o| self.function(o.func).result.collatable())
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
                // The body-held preloaded types hold their values inline (uuid, bytea), and a
                // scalarless string-valued built-in (json, jsonb, jsonpath) a value of its inline
                // kind.
                Value::Uuid(_) => h.name == crate::host_type::uuid_entry().name,
                Value::Bytea(_) => h.name == crate::host_type::bytea_entry().name,
                Value::Json(_) => h.preloaded && h.name == crate::host_type::json_entry().name,
                Value::Jsonb(_) => h.preloaded && h.name == crate::host_type::jsonb_entry().name,
                Value::JsonPath(_) => {
                    h.preloaded && h.name == crate::host_type::jsonpath_entry().name
                }
                Value::Time(_) => h.preloaded && h.name == crate::host_type::time_entry().name,
                Value::Date(_) => h.preloaded && h.name == crate::host_type::date_entry().name,
                Value::Timestamp(_) => {
                    h.preloaded && h.name == crate::host_type::timestamp_entry().name
                }
                Value::Timestamptz(_) => {
                    h.preloaded && h.name == crate::host_type::timestamptz_entry().name
                }
                Value::Interval(_) => {
                    h.preloaded && h.name == crate::host_type::interval_entry().name
                }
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
        // Host scalar functions declare a scalar result; a container/unfetched value never matches.
        Value::Composite(_)
        | Value::Array(_)
        | Value::Range(_)
        | Value::Enum(_)
        | Value::Host(_)
        | Value::Uuid(_)
        | Value::Bytea(_)
        | Value::Json(_)
        | Value::Jsonb(_)
        | Value::JsonPath(_)
        | Value::Time(_)
        | Value::Date(_)
        | Value::Timestamp(_)
        | Value::Timestamptz(_)
        | Value::Interval(_)
        | Value::Unfetched(_) => false,
    }
}

/// The engine kernel named `name` backing a cast from `src` to `dst` (`HostCast::engine_kernel`):
/// `42883` for an unknown kernel, `0A000` for one not offered to a registration, `22023` when its
/// contract does not admit the types.
fn kernel_cast_row(
    name: &str,
    src: &SigType,
    dst: &SigType,
) -> Result<&'static crate::kernels_gen::EngineKernelRow> {
    let Some(k) = crate::engine_kernel::engine_kernel_named(name) else {
        return Err(EngineError::new(
            SqlState::UndefinedFunction,
            format!("engine kernel \"{name}\" does not exist"),
        ));
    };
    if !k.host {
        return Err(crate::engine_kernel::not_offered(
            k,
            &format!(
                "cast from type {} to type {}",
                src.canonical_name(),
                dst.canonical_name()
            ),
        ));
    }
    let fail = |detail: String| {
        EngineError::new(
            SqlState::InvalidParameterValue,
            format!(
                "cast from type {} to type {}: engine kernel {} {detail}",
                src.canonical_name(),
                dst.canonical_name(),
                k.name
            ),
        )
    };
    if k.aggregate {
        return Err(fail("is an aggregate kernel".to_string()));
    }
    if k.args.len() != 1 {
        return Err(fail(format!("takes {} arguments, not 1", k.args.len())));
    }
    if !crate::engine_kernel::admits(&k.args[0], src) {
        return Err(fail(format!(
            "does not accept {} (it takes {})",
            src.canonical_name(),
            crate::engine_kernel::describe(&k.args[0])
        )));
    }
    if !crate::engine_kernel::admits(&k.result, dst) {
        return Err(fail(format!(
            "does not return {} (it returns {})",
            dst.canonical_name(),
            crate::engine_kernel::describe(&k.result)
        )));
    }
    Ok(k)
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

impl ExtensionRegistry {
    /// Register cast `c` (spec/design/host-types.md §5.2). A cast is registered by the component
    /// owning its source or its target type (builtin-registration.md D1): one of them must be a host
    /// type this registry registered, so a cast between two built-in types is refused. The checks run
    /// in this order: `42704` for an unknown type, `42501` when neither type is a registered host
    /// type, `42P17` when the types are the same, `22023` for a coercion cost declared on a cast that
    /// is not implicit or one below 1, `42883` when no function of exactly that signature (or no such
    /// engine kernel) exists, `22023` when the kernel's contract does not admit the types, `0A000`
    /// when the function has a prepare hook, and `42710` when the pair already has a registered cast.
    pub(crate) fn register_cast(&mut self, c: crate::host_type::HostCast) -> Result<()> {
        let src = self.hosts.sig_type(&c.source)?;
        let dst = self.hosts.sig_type(&c.target)?;
        if !self.owns_sig(&src) && !self.owns_sig(&dst) {
            // PostgreSQL's CREATE CAST check: "must be owner of type %s or type %s".
            return Err(EngineError::new(
                SqlState::InsufficientPrivilege,
                format!(
                    "must be owner of type {} or type {}",
                    src.canonical_name(),
                    dst.canonical_name()
                ),
            ));
        }
        if src == dst {
            return Err(EngineError::new(
                SqlState::InvalidObjectDefinition,
                "source data type and target data type are the same",
            ));
        }
        if c.cost_set && c.context != crate::host_type::CastContext::Implicit {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!(
                    "cast from type {} to type {}: only an implicit cast declares a coercion cost",
                    src.canonical_name(),
                    dst.canonical_name()
                ),
            ));
        }
        if c.cost < 1 {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!(
                    "cast from type {} to type {}: coercion cost {} must be positive",
                    src.canonical_name(),
                    dst.canonical_name(),
                    c.cost
                ),
            ));
        }
        let kernel = if c.kernel.is_empty() {
            None
        } else {
            Some(kernel_cast_row(&c.kernel, &src, &dst)?)
        };
        let mut func = None;
        if kernel.is_none() {
            // A cast binds a concrete function only (extensibility.md §4.2.6).
            let Some(id) = self
                .functions_named(&c.function)
                .iter()
                .copied()
                .find(|&id| {
                    let f = &self.functions[id];
                    f.scalar()
                        && f.generic.is_none()
                        && f.signature_matches(std::slice::from_ref(&src))
                        && f.result == dst
                })
            else {
                return Err(EngineError::new(
                    SqlState::UndefinedFunction,
                    format!(
                        "function {}({}) returning {} does not exist",
                        c.function,
                        src.canonical_name(),
                        dst.canonical_name()
                    ),
                ));
            };
            if self.functions[id].prepare.is_some() {
                // A cast is applied where no call is resolved as a call (extensibility.md §4.2.8):
                // its prepare hook would have nowhere to run.
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    format!(
                        "function {} has a prepare hook, which cannot back a registered cast",
                        c.function
                    ),
                ));
            }
            func = Some(id);
        }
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
        let component = self.hosts.note_component();
        let func = match (func, kernel) {
            (Some(id), _) => id,
            (None, Some(k)) => self.add_kernel_cast_function(k, &src, &dst, component),
            (None, None) => unreachable!("a cast names a function or a kernel"),
        };
        self.hosts.add_cast(crate::host_type::HostCastEntry {
            source: src,
            target: dst,
            func,
            context: c.context,
            cost: u32::try_from(c.cost).unwrap_or(u32::MAX),
            src_rt: None,
            dst_rt: None,
        });
        Ok(())
    }

    /// Whether `t` is a host type the current component registered: the types a cast registered
    /// in it may convert from or to (builtin-registration.md D1 item 5's ownership, by the
    /// extension-level component of [`EnvironmentBuilder::component`](crate::EnvironmentBuilder::component)).
    fn owns_sig(&self, t: &SigType) -> bool {
        match t {
            SigType::Host(h) => self
                .hosts
                .host_type(&h.name)
                .is_some_and(|e| self.hosts.owns_type(e)),
            SigType::Scalar(_) => false,
        }
    }

    /// Append the function entry backing a cast computed directly by engine kernel `k` from `src`
    /// to `dst` and return its id: an unnamed entry naming the kernel, which no SQL call reaches (no
    /// identifier is empty) and on which a persisted expression records no dependency (a kernel's
    /// behavior is public API, kernels.toml).
    fn add_kernel_cast_function(
        &mut self,
        k: &'static crate::kernels_gen::EngineKernelRow,
        src: &SigType,
        dst: &SigType,
        component: usize,
    ) -> usize {
        let mut f = HostFunction::with_kernel(
            "",
            Vec::<DeclaredType>::new(),
            DeclaredType::Scalar(ScalarType::Text),
            Kernel::Engine(k.name.to_string()),
        );
        f.arg_types = vec![src.clone()];
        f.result = dst.clone();
        f.cast_kernel = true;
        f.component = component;
        f.volatility = crate::engine_kernel::kernel_volatility(k);
        f.traps = k.traps;
        f.preserves_equality = k.preserves_equality;
        f.keeps_inputs = k.keeps_inputs;
        f.strict = k.strict;
        f.cost = k.cost;
        f.ekernel = Some(k);
        self.result_entries.push(self.result_entry(&f.result));
        self.function_names.add(&f.name, self.functions.len());
        self.functions.push(std::sync::Arc::new(f));
        self.file_base = self.functions.len();
        self.functions.len() - 1
    }

    /// Register a host operator (spec/design/extensibility.md §4.2.2) with its declared planner
    /// facts (builtin-registration.md §3.3 items 5, 6): `42601` for a symbol jed does not lex,
    /// `0A000` for one that cannot be overloaded, `42704` for an unknown type, `42883` when no
    /// function of exactly that signature is registered or the declared commutator or negator is
    /// not, `42723` when the operator is already registered or a built-in operator already accepts
    /// the operand types, and `42P13` when a declared fact contradicts itself. The commutator and
    /// negator are validated before anything is recorded, so a failed registration changes nothing
    /// (PostgreSQL's link fill-in, pg_operator.c `OperatorUpd`, without shell operators).
    pub(crate) fn register_operator(&mut self, o: crate::host_type::HostOperator) -> Result<()> {
        let symbol = o.symbol.as_str();
        if !crate::host_type::lexed_binary_symbol(symbol) {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                format!("\"{symbol}\" is not an operator"),
            ));
        }
        if o.prefix {
            return self.register_prefix_operator(o);
        }
        // The host predicate exception to D8 is infix-only. Both the reserved
        // tier and SQL CREATE OPERATOR keep their closed-symbol rule.
        let predicate =
            !self.seeding && crate::operators::HOST_PREDICATE_OPERATORS.contains(&symbol);
        let closed = !predicate && !crate::host_type::overloadable_symbol(symbol);
        if closed && !self.seeding {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!("operator {symbol} cannot be overloaded"),
            ));
        }
        let l = self.operand_slot(&o.left)?;
        let r = self.operand_slot(&o.right)?;
        let host_operand = |slot: &GenSlot| slot.concrete_scalar() && slot.sig.is_host();
        if predicate && !host_operand(&l) && !host_operand(&r) {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!("operator {symbol} cannot be overloaded"),
            ));
        }
        let Some(func) = self.operator_function(&o.function, &[l.clone(), r.clone()]) else {
            return Err(EngineError::new(
                SqlState::UndefinedFunction,
                format!(
                    "function {}({}, {}) does not exist",
                    o.function,
                    l.name(),
                    r.name()
                ),
            ));
        };
        if !self.seeding
            && (self.hosts.operator_index(symbol, &l, &r).is_some()
                || crate::executor::builtin_operator_accepts(Some(self), symbol, &l, &r))
        {
            return Err(EngineError::new(
                SqlState::DuplicateFunction,
                format!(
                    "operator {symbol}({}, {}) already exists",
                    l.name(),
                    r.name()
                ),
            ));
        }
        let invalid = |msg: String| EngineError::new(SqlState::InvalidFunctionDefinition, msg);
        let bool_result =
            |id: usize| self.functions[id].result == SigType::Scalar(ScalarType::Bool);
        if !bool_result(func) {
            if predicate {
                return Err(invalid(format!(
                    "the infix {symbol} predicate must return boolean"
                )));
            }
            if o.negator.is_some() {
                return Err(invalid("only boolean operators can have negators".into()));
            }
            if o.selectivity != crate::host_type::Selectivity::Opaque {
                return Err(invalid(
                    "only boolean operators can have restriction selectivity".into(),
                ));
            }
        }
        let mut com = None;
        if let Some(c) = &o.commutator {
            let own = c == symbol && l == r;
            if !own {
                let Some(i) = self.hosts.operator_index(c, &r, &l) else {
                    return Err(EngineError::new(
                        SqlState::UndefinedFunction,
                        format!("operator does not exist: {} {c} {}", r.name(), l.name()),
                    ));
                };
                if let Some(prior) = &self.hosts.operators[i].commutator {
                    return Err(invalid(format!(
                        "commutator operator {c} is already the commutator of operator {prior}"
                    )));
                }
                com = Some(i);
            }
        }
        let mut neg = None;
        if let Some(n) = &o.negator {
            if n == symbol {
                return Err(invalid("operator cannot be its own negator".into()));
            }
            let Some(i) = self.hosts.operator_index(n, &l, &r) else {
                return Err(EngineError::new(
                    SqlState::UndefinedFunction,
                    format!("operator does not exist: {} {n} {}", l.name(), r.name()),
                ));
            };
            if !bool_result(self.hosts.operators[i].func) {
                return Err(invalid("only boolean operators can have negators".into()));
            }
            if let Some(prior) = &self.hosts.operators[i].negator {
                return Err(invalid(format!(
                    "negator operator {n} is already the negator of operator {prior}"
                )));
            }
            neg = Some(i);
        }
        if let Some(i) = com {
            self.hosts.operators[i].commutator = Some(symbol.to_string());
        }
        if let Some(i) = neg {
            self.hosts.operators[i].negator = Some(symbol.to_string());
        }
        let component = self.operator_component();
        self.hosts
            .push_operator(crate::host_type::HostOperatorEntry {
                symbol: symbol.to_string(),
                left: l,
                right: r,
                func,
                commutator: o.commutator.clone(),
                negator: o.negator.clone(),
                selectivity: o.selectivity,
                prefix: false,
                def: None,
                component,
                reserved: self.seeding,
                closed,
            });
        Ok(())
    }

    /// Only the reserved operators can declare polymorphic operands.
    fn operand_slot(&self, name: &str) -> Result<GenSlot> {
        if self.seeding {
            return crate::executor::parse_host_slot(
                &self.hosts,
                &DeclaredType::Named(name.into()),
            );
        }
        self.hosts.operator_slot(name)
    }

    /// Match the actual declared slots, including fixed containers. The scalar
    /// signature alone represents every array argument with the same placeholder.
    fn operator_function(&self, name: &str, slots: &[GenSlot]) -> Option<usize> {
        self.functions_named(name).iter().copied().find(|&id| {
            let f = &self.functions[id];
            if !f.scalar() || crate::executor::signature_slots(f).as_ref() != slots {
                return false;
            }
            self.seeding || f.generic.as_ref().is_none_or(|g| {
                matches!(&g.rule, crate::executor::GenResultRule::Fixed(sl) if sl.operator_type())
            })
        })
    }

    /// The id of the registry's scalar function `name` whose declared argument types are spelled
    /// `names`.
    fn named_function(&self, name: &str, names: &[&str]) -> Option<usize> {
        self.functions_named(name).iter().copied().find(|&id| {
            let f = &self.functions[id];
            f.scalar()
                && f.arg_types.len() == names.len()
                && crate::executor::signature_slot_names(f)
                    .iter()
                    .zip(names)
                    .all(|(a, b)| a == b)
        })
    }

    /// The component an operator being registered belongs to: the current one placed, or none for
    /// one of jed's own (the reserved tier, `HostOperatorEntry::tier`).
    fn operator_component(&mut self) -> usize {
        if self.seeding {
            return 0;
        }
        self.hosts.note_component()
    }

    /// Register one of jed's operators while the reserved tier seeds (`RESERVED_OPERATOR_ROWS`):
    /// its function (the kernel's name at the row's types, once per distinct signature) and then the
    /// operator, through the public registrations a host makes.
    pub(crate) fn register_reserved_operator(
        &mut self,
        row: &crate::kernels_gen::ReservedOperatorRow,
    ) -> Result<()> {
        let args: Vec<&str> = if row.left.is_empty() {
            vec![row.right]
        } else {
            vec![row.left, row.right]
        };
        if self.named_function(row.kernel, &args).is_none() {
            self.register_function(HostFunction::engine_kernel(
                row.kernel,
                args.clone(),
                row.result,
                row.kernel,
            ))?;
        }
        let op = if row.left.is_empty() {
            crate::host_type::HostOperator::prefix(row.symbol, row.kernel, row.right)
        } else {
            crate::host_type::HostOperator::new(row.symbol, row.kernel, row.left, row.right)
        };
        self.register_operator(op)
    }

    /// [`register_operator`](Self::register_operator) for a prefix operator: PostgreSQL's CREATE
    /// OPERATOR without LEFTARG (builtin-registration.md §3.4 item 2). It has no commutator; a
    /// negator (the prefix operator of the symbol over the same operand) and a selectivity class
    /// need a boolean result, as for a binary operator.
    fn register_prefix_operator(&mut self, o: crate::host_type::HostOperator) -> Result<()> {
        let symbol = o.symbol.as_str();
        if !crate::host_type::prefix_symbol(symbol) {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!(
                    "a prefix operator {symbol} is not supported: the grammar parses no prefix form of {symbol}"
                ),
            ));
        }
        let r = self.operand_slot(&o.right)?;
        let Some(func) = self.operator_function(&o.function, std::slice::from_ref(&r)) else {
            return Err(EngineError::new(
                SqlState::UndefinedFunction,
                format!("function {}({}) does not exist", o.function, r.name()),
            ));
        };
        if !self.seeding
            && (self.hosts.prefix_operator_index(symbol, &r).is_some()
                || crate::host_type::builtin_prefix_accepts(
                    symbol,
                    &crate::executor::slot_type(&self.hosts, &r),
                ))
        {
            return Err(EngineError::new(
                SqlState::DuplicateFunction,
                format!("operator {symbol}(NONE, {}) already exists", r.name()),
            ));
        }
        let invalid = |msg: String| EngineError::new(SqlState::InvalidFunctionDefinition, msg);
        if o.commutator.is_some() {
            return Err(invalid("only binary operators can have commutators".into()));
        }
        let bool_result =
            |id: usize| self.functions[id].result == SigType::Scalar(ScalarType::Bool);
        if !bool_result(func) {
            if o.negator.is_some() {
                return Err(invalid("only boolean operators can have negators".into()));
            }
            if o.selectivity != crate::host_type::Selectivity::Opaque {
                return Err(invalid(
                    "only boolean operators can have restriction selectivity".into(),
                ));
            }
        }
        let mut neg = None;
        if let Some(n) = &o.negator {
            if n == symbol {
                return Err(invalid("operator cannot be its own negator".into()));
            }
            let Some(i) = self.hosts.prefix_operator_index(n, &r) else {
                return Err(EngineError::new(
                    SqlState::UndefinedFunction,
                    format!("operator does not exist: {n} {}", r.name()),
                ));
            };
            if !bool_result(self.hosts.operators[i].func) {
                return Err(invalid("only boolean operators can have negators".into()));
            }
            if let Some(prior) = &self.hosts.operators[i].negator {
                return Err(invalid(format!(
                    "negator operator {n} is already the negator of operator {prior}"
                )));
            }
            neg = Some(i);
        }
        if let Some(i) = neg {
            self.hosts.operators[i].negator = Some(symbol.to_string());
        }
        let component = self.operator_component();
        self.hosts
            .push_operator(crate::host_type::HostOperatorEntry {
                symbol: symbol.to_string(),
                left: GenSlot::exact(crate::executor::no_sig()),
                right: r,
                func,
                commutator: None,
                negator: o.negator.clone(),
                selectivity: o.selectivity,
                prefix: true,
                def: None,
                component,
                reserved: self.seeding,
                closed: false,
            });
        Ok(())
    }

    /// Check host function `id`'s returned value against its declared result (the checked-result
    /// rule, extensibility.md §4.2; a host value of another type, or any non-host value for a host
    /// result, is `22000`), read a json or jsonpath result through its type's input, and bind a host result to the registered type (host-types.md §3). A
    /// value a kernel built by name or from a [`HostTypeHandle`](crate::HostTypeHandle) carries a
    /// name-only entry; re-tagging it compares the entry and the name — it looks nothing up
    /// (§4.2.1 "The call path's floor").
    pub(crate) fn checked_result(&self, id: usize, out: Value) -> Result<Value> {
        checked_result_of(&self.functions[id], self.result_entries[id].as_ref(), out)
    }

    /// [`checked_result`](Self::checked_result) of a definition's entry a call node carries
    /// (executor/funcdef.rs), whose result entry it holds.
    pub(crate) fn checked_def_result(hf: &HostFunction, out: Value) -> Result<Value> {
        checked_result_of(hf, hf.def_result_entry.as_ref(), out)
    }

    /// A signature type as a file records it: a host type's identity and layout as the type is
    /// registered now — its GiST flag included, which a type gains after the functions over it are
    /// registered (host-types.md §7, §8).
    pub(crate) fn persisted_sig(&self, t: &SigType) -> SigType {
        match t {
            SigType::Host(h) => match self.hosts.sig_host(h) {
                Some(e) => SigType::of_entry(e),
                None => t.clone(),
            },
            SigType::Scalar(_) => t.clone(),
        }
    }

    /// The registered entry of a host signature type (a placeholder when not registered).
    pub(crate) fn sig_entry(&self, t: &SigType) -> Option<crate::host_type::HostEntry> {
        match t {
            SigType::Host(h) => Some(match self.hosts.sig_host(h) {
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

/// [`ExtensionRegistry::checked_result`] of function `hf` whose host result type's registered
/// entry is `entry`.
pub(crate) fn checked_result_of(
    hf: &HostFunction,
    entry: Option<&crate::host_type::HostEntry>,
    out: Value,
) -> Result<Value> {
    match (out, entry) {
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
            // A json or jsonpath result is read through its type's input (extensibility.md
            // §4.2): json_in checks a json text (22P02), jsonpath_in compiles a jsonpath and
            // keeps its canonical text (42601). A lane kernel's result reaches here after its
            // UTF-8 check (`lane_value`).
            crate::executor::read_host_json_value(out, None)
        }
    }
}

impl std::fmt::Debug for HostFunction {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("HostFunction")
            .field("name", &self.name)
            .finish_non_exhaustive()
    }
}
