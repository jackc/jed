//! The kernel registry (spec/design/builtin-registration.md D12 item 1, step D12a): an environment
//! registers KERNELS — code with a contract and facts — under component-qualified names, and a
//! database binds SQL signatures to them with `CREATE FUNCTION … LANGUAGE internal AS 'kernel'`
//! (executor/funcdef.rs). jed's engine kernels (kernels.toml, engine_kernel.rs) are the same catalog
//! under the reserved component, named without a qualifier. A kernel is code, so it lives on the
//! environment and is never written to a file; a definition records its name and version. Mirrors
//! impl/go/kernel_registry.go.

use crate::error::{EngineError, Result, SqlState};
use crate::executor::{GenSlot, GenSlotKind};
use crate::extension::{
    ExtensionRegistry, HostBatchKernel, HostKernel, HostLaneKernel, HostPrepare, HostSetKernel,
    HostWindowKernel, Kernel as Code, PrepareCode, Volatility,
};
use crate::host_type::DeclaredType;
use crate::layout_gen::{LAYOUT_CLASSES, LayoutClass};
use std::sync::Arc;

/// What one slot of a kernel's contract admits.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub(crate) enum KernelSlotKind {
    /// A type spelling a host function accepts: one type (a built-in or host scalar, an array or
    /// range of one), a family, a polymorphic pseudo-type or `"any"`.
    Type,
    /// Every type of one layout class, built-in or host.
    Class,
    /// An enum type with exactly the declared labels, in order.
    Enum,
    /// A composite type with exactly the declared fields, by name and type, in order.
    Composite,
    /// A domain whose base type is the declared one.
    Domain,
}

/// One slot of a kernel's contract: what an argument or the result of a SQL definition naming the
/// kernel may be. Build one with [`KernelSlot::of_type`], [`KernelSlot::class`],
/// [`KernelSlot::enum_labels`], [`KernelSlot::composite`] or [`KernelSlot::domain`].
#[derive(Clone, Debug)]
pub struct KernelSlot {
    kind: KernelSlotKind,
    spelling: String,
    labels: Vec<String>,
    fields: Vec<KernelField>,
}

/// One field of a composite shape ([`KernelSlot::composite`]): its name and its type, spelled as a
/// host function names a type.
#[derive(Clone, Debug)]
pub struct KernelField {
    /// Field name.
    pub name: String,
    /// SQL type name.
    pub type_name: String,
}

impl KernelField {
    /// The field `name` of type `type_name`.
    pub fn new(name: impl Into<String>, type_name: impl Into<String>) -> Self {
        KernelField {
            name: name.into(),
            type_name: type_name.into(),
        }
    }
}

impl KernelSlot {
    fn of_kind(kind: KernelSlotKind, spelling: String) -> Self {
        KernelSlot {
            kind,
            spelling,
            labels: Vec::new(),
            fields: Vec::new(),
        }
    }

    /// A slot admitting the types `spelling` names, in the vocabulary of a host function's
    /// signature ([`HostFunction::new`](crate::HostFunction::new)): one type such as `"text"`,
    /// `"int8"`, `"uuid"`, a host type's name or `"int8[]"`; a family `"family:integer"`, admitting
    /// each member; a polymorphic pseudo-type `"anyelement"`, `"anyarray"`, `"anycompatible"`,
    /// `"anycompatiblearray"`, `"anyrange"` or `"anyenum"`, admitting that pseudo-type or a type it
    /// could bind; or `"any"`, admitting every type.
    pub fn of_type(spelling: impl Into<String>) -> Self {
        KernelSlot::of_kind(KernelSlotKind::Type, spelling.into())
    }

    /// A slot admitting every type of the layout class named `class` (`"int64"`, `"varbytes"`, …;
    /// layout-classes.md), built-in or host: the slot an engine kernel's contract uses.
    pub fn class(class: impl Into<String>) -> Self {
        KernelSlot::of_kind(KernelSlotKind::Class, class.into())
    }

    /// A slot admitting an enum type whose labels are exactly `labels`, in this order: the shape a
    /// kernel that knows every label of a database's enum declares.
    pub fn enum_labels<S: Into<String>>(labels: impl IntoIterator<Item = S>) -> Self {
        KernelSlot {
            labels: labels.into_iter().map(Into::into).collect(),
            ..KernelSlot::of_kind(KernelSlotKind::Enum, String::new())
        }
    }

    /// A slot admitting a composite type whose fields are exactly `fields`, by name and type, in
    /// this order.
    pub fn composite(fields: Vec<KernelField>) -> Self {
        KernelSlot {
            fields,
            ..KernelSlot::of_kind(KernelSlotKind::Composite, String::new())
        }
    }

    /// A slot admitting a domain over the type `base` (spelled as [`KernelSlot::of_type`] spells
    /// one type).
    pub fn domain(base: impl Into<String>) -> Self {
        KernelSlot::of_kind(KernelSlotKind::Domain, base.into())
    }
}

/// Host code a database may bind SQL functions to by name: `CREATE FUNCTION f(…) RETURNS …
/// LANGUAGE internal AS 'myapp.f'`. Create one with [`Kernel::new`], [`Kernel::batched`] or
/// [`Kernel::lanes`], adjust it with the setters, and register it with
/// [`EnvironmentBuilder::register_kernel`](crate::EnvironmentBuilder::register_kernel).
///
/// A kernel carries a contract — the types each argument and the result of a definition naming it
/// may have — and its facts: volatility, strictness, whether it may raise an error, whether it
/// preserves equality, and its cost. A definition's facts are its kernel's: `CREATE FUNCTION` may
/// restate them (`IMMUTABLE`, `STRICT`, `LEAKPROOF`, `COST n`) but a restated fact that differs
/// fails with SQLSTATE `22023`. The defaults are a host function's: volatile, strict, cost 1, may
/// raise, does not preserve equality, version 0.
pub struct Kernel {
    name: String,
    args: Vec<KernelSlot>,
    result: KernelSlot,
    version: u32,
    volatility: Volatility,
    strict: bool,
    traps: bool,
    preserves_equality: bool,
    keeps_inputs: bool,
    cost: i64,
    per_byte: i64,
    code: Code,
    prepare: Option<PrepareCode>,
    /// A set-returning kernel's row estimate ([`rows`](Self::rows); `rows_declared` when set).
    rows: i64,
    rows_declared: bool,
    /// A window kernel's declared frame sensitivity ([`frame_sensitive`](Self::frame_sensitive);
    /// `frame_declared` when set).
    frame_sensitive: bool,
    frame_declared: bool,
}

impl Kernel {
    fn with_code(name: String, args: Vec<KernelSlot>, result: KernelSlot, code: Code) -> Self {
        Kernel {
            name,
            args,
            result,
            version: 0,
            volatility: Volatility::Volatile,
            strict: true,
            traps: true,
            preserves_equality: false,
            keeps_inputs: false,
            cost: 1,
            per_byte: 0,
            code,
            prepare: None,
            rows: crate::estimator_constants::DEFAULT_SRF_ROWS,
            rows_declared: false,
            frame_sensitive: false,
            frame_declared: false,
        }
    }

    /// Like [`Kernel::new`] for a set-returning kernel, as
    /// [`HostFunction::set_returning`](crate::HostFunction::set_returning) is for a host function:
    /// `kernel` starts each call's row stream. Its result is what a definition naming it returns a
    /// set of — [`KernelSlot::of_type`]`(t)` for `RETURNS SETOF t`,
    /// [`KernelSlot::composite`]`(fields)` for `RETURNS TABLE(…)` with exactly those column names
    /// and types, or `KernelSlot::of_type("record")` for `RETURNS SETOF record`. Its cost is charged
    /// per row, and its row estimate (`ROWS`) starts at 1000 ([`rows`](Self::rows)).
    pub fn set_returning(
        name: impl Into<String>,
        args: Vec<KernelSlot>,
        result: KernelSlot,
        kernel: HostSetKernel,
    ) -> Self {
        Kernel::with_code(name.into(), args, result, Code::Set(Arc::from(kernel)))
    }

    /// Like [`Kernel::new`] for a window kernel, as
    /// [`HostFunction::window`](crate::HostFunction::window) is for a host function: `CREATE
    /// FUNCTION f(…) RETURNS t WINDOW LANGUAGE internal AS 'name'` binds it, and a definition
    /// without WINDOW does not (SQLSTATE `22023`), nor does WINDOW bind any other kernel.
    pub fn window(
        name: impl Into<String>,
        args: Vec<KernelSlot>,
        result: KernelSlot,
        kernel: HostWindowKernel,
    ) -> Self {
        Kernel::with_code(name.into(), args, result, Code::Window(Arc::from(kernel)))
    }

    /// Set a set-returning kernel's row estimate, PostgreSQL's `ROWS` (default 1000): a definition
    /// naming the kernel takes it, and may restate it. It must be positive, and only a set kernel
    /// declares it (SQLSTATE `22023` at registration).
    pub fn rows(mut self, n: i64) -> Self {
        self.rows = n;
        self.rows_declared = true;
        self
    }

    /// Declare whether a window kernel's value depends on the current row's frame (default
    /// `false`), as [`HostFunction::frame_sensitive`](crate::HostFunction::frame_sensitive). It has
    /// no SQL spelling: a definition's facts are its kernel's.
    pub fn frame_sensitive(mut self, sensitive: bool) -> Self {
        self.frame_sensitive = sensitive;
        self.frame_declared = true;
        self
    }

    /// A kernel named `name` — component-qualified, `"myapp.status_label"` — whose contract takes
    /// arguments `args` and returns `result`, computing each row with `kernel`. A function bound to
    /// it receives its arguments as [`HostFunction::new`](crate::HostFunction::new)'s kernel does,
    /// and reads the types its definition bound through its context
    /// ([`HostContext::arg_type`](crate::HostContext::arg_type)).
    pub fn new(
        name: impl Into<String>,
        args: Vec<KernelSlot>,
        result: KernelSlot,
        kernel: HostKernel,
    ) -> Self {
        Kernel::with_code(name.into(), args, result, Code::Row(Arc::from(kernel)))
    }

    /// Like [`Kernel::new`] but with a batch kernel, as
    /// [`HostFunction::batched`](crate::HostFunction::batched) takes.
    pub fn batched(
        name: impl Into<String>,
        args: Vec<KernelSlot>,
        result: KernelSlot,
        kernel: HostBatchKernel,
    ) -> Self {
        Kernel::with_code(name.into(), args, result, Code::Batch(Arc::from(kernel)))
    }

    /// Like [`Kernel::new`] but with a lane kernel, as
    /// [`HostFunction::lanes`](crate::HostFunction::lanes) takes. A definition naming it must bind
    /// types with a lane form (SQLSTATE `22023` at `CREATE FUNCTION` otherwise).
    pub fn lanes(
        name: impl Into<String>,
        args: Vec<KernelSlot>,
        result: KernelSlot,
        kernel: HostLaneKernel,
    ) -> Self {
        Kernel::with_code(name.into(), args, result, Code::Lane(Arc::from(kernel)))
    }

    /// Set the kernel's volatility (default `Volatile`).
    pub fn volatility(mut self, v: Volatility) -> Self {
        self.volatility = v;
        self
    }

    /// Set whether the kernel is strict (default `true`), as
    /// [`HostFunction::strict`](crate::HostFunction::strict).
    pub fn strict(mut self, strict: bool) -> Self {
        self.strict = strict;
        self
    }

    /// Declare whether the kernel may raise an error (default `true`), as
    /// [`HostFunction::traps`](crate::HostFunction::traps). SQL spells `traps(false)` `LEAKPROOF`.
    pub fn traps(mut self, traps: bool) -> Self {
        self.traps = traps;
        self
    }

    /// Declare whether equal arguments give equal results (default `false`), as
    /// [`HostFunction::preserves_equality`](crate::HostFunction::preserves_equality). It has no SQL
    /// spelling.
    pub fn preserves_equality(mut self, preserves: bool) -> Self {
        self.preserves_equality = preserves;
        self
    }

    /// Declare whether, as an aggregate's transition function (`CREATE AGGREGATE … SFUNC` naming a
    /// function bound to the kernel), the state the kernel returns retains the row's arguments
    /// (default `false`). The aggregate then charges each added row's arguments to query memory, as
    /// `array_agg`'s retained inputs are. The fact has no SQL spelling: a definition's facts are its
    /// kernel's (builtin-registration.md D12 sub-question c, §3.4 item 3).
    pub fn keeps_inputs(mut self, keeps: bool) -> Self {
        self.keeps_inputs = keeps;
        self
    }

    /// Set the cost charged per call (default 1). A negative cost fails registration with
    /// SQLSTATE `22023`.
    pub fn cost(mut self, cost: i64) -> Self {
        self.cost = cost;
        self
    }

    /// Declare a cost per byte of the arguments, as
    /// [`HostFunction::size_cost`](crate::HostFunction::size_cost).
    pub fn size_cost(mut self, per_byte: i64) -> Self {
        self.per_byte = per_byte;
        self
    }

    /// Give the kernel a prepare hook, as [`HostFunction::prepare`](crate::HostFunction::prepare).
    pub fn prepare(mut self, hook: HostPrepare) -> Self {
        self.prepare = Some(Arc::from(hook));
        self
    }

    /// Set the kernel's semantic version (default 0). A function definition records the version
    /// of the kernel it names; a database opened where the kernel is registered at another version
    /// cannot call the function (SQLSTATE `XX002`) until it is re-created.
    pub fn version(mut self, v: u32) -> Self {
        self.version = v;
        self
    }
}

/// A [`KernelSlot`] resolved at registration.
#[derive(Clone)]
pub(crate) struct ContractSlot {
    pub(crate) kind: KernelSlotKind,
    /// `Type`; `Domain`: the base type.
    pub(crate) slot: GenSlot,
    pub(crate) class: LayoutClass,
    pub(crate) labels: Vec<String>,
    /// `Composite`: each field's name and type.
    pub(crate) fields: Vec<(String, GenSlot)>,
}

/// A registered kernel ([`ExtensionRegistry::register_kernel`]).
pub(crate) struct KernelEntry {
    pub(crate) name: String,
    pub(crate) component: String,
    pub(crate) version: u32,
    pub(crate) args: Vec<ContractSlot>,
    pub(crate) result: ContractSlot,
    pub(crate) volatility: Volatility,
    pub(crate) strict: bool,
    pub(crate) traps: bool,
    pub(crate) preserves_equality: bool,
    pub(crate) keeps_inputs: bool,
    pub(crate) cost: i64,
    pub(crate) per_byte: i64,
    pub(crate) code: Code,
    pub(crate) prepare: Option<PrepareCode>,
    /// A set-returning kernel's row estimate, and whether it returns SETOF record (its `result` is
    /// then unset; executor/host_srf.rs).
    pub(crate) rows: i64,
    pub(crate) set_record: bool,
    /// A window kernel's frame sensitivity (executor/host_window.rs).
    pub(crate) frame_sensitive: bool,
}

impl KernelEntry {
    /// Whether the kernel is set-returning.
    pub(crate) fn is_set(&self) -> bool {
        matches!(self.code, Code::Set(_))
    }

    /// Whether the kernel is a window kernel.
    pub(crate) fn is_window(&self) -> bool {
        matches!(self.code, Code::Window(_))
    }
}

/// The component of a kernel name: `"myapp.status_label"` is component `"myapp"`. An unqualified
/// name is the reserved component's (jed's engine kernels), `""`.
pub(crate) fn kernel_component(name: &str) -> &str {
    match name.rfind('.') {
        Some(i) => &name[..i],
        None => "",
    }
}

/// The layout class named `name` (`"int64"`, `"varbytes"`, …).
fn layout_class_by_name(name: &str) -> Option<LayoutClass> {
    LAYOUT_CLASSES
        .iter()
        .find(|c| c.name == name)
        .map(|c| c.class)
}

impl ExtensionRegistry {
    /// Register kernel `k` (`EnvironmentBuilder::register_kernel`): 22023 for a name that is not
    /// component-qualified or a negative cost, 42710 for a duplicate name, 42704 for an unknown
    /// type, family or layout class, 42P13 for an `"any"` result or a polymorphic result with no
    /// polymorphic argument, 22023 for an enum label listed twice or a domain shape whose base is
    /// not one type.
    pub(crate) fn register_kernel(&mut self, k: Kernel) -> Result<()> {
        let fail = |msg: &str| {
            EngineError::new(
                SqlState::InvalidParameterValue,
                format!("kernel {}: {msg}", k.name),
            )
        };
        let i = match k.name.rfind('.') {
            Some(i) if i > 0 && i + 1 < k.name.len() => i,
            _ => {
                return Err(fail(
                    "a host kernel's name is component-qualified (component.name)",
                ));
            }
        };
        if k.cost < 0 || k.per_byte < 0 {
            return Err(fail("cost must be non-negative"));
        }
        crate::executor::check_window_kernel(
            &k.name,
            matches!(k.code, Code::Window(_)),
            k.frame_declared,
            k.prepare.is_some(),
            k.per_byte,
        )?;
        let set = matches!(k.code, Code::Set(_));
        if !set && k.rows_declared {
            return Err(fail(
                "ROWS is not applicable when kernel does not return a set",
            ));
        }
        if set && k.rows < 1 {
            return Err(fail("ROWS must be positive"));
        }
        if self.kernels.iter().any(|e| e.name == k.name) {
            return Err(EngineError::new(
                SqlState::DuplicateObject,
                format!("kernel {} already registered", k.name),
            ));
        }
        let mut args = Vec::with_capacity(k.args.len());
        let mut slots: Vec<GenSlot> = Vec::new();
        for s in &k.args {
            let cs = self.resolve_kernel_slot(&k.name, s)?;
            if cs.kind == KernelSlotKind::Type {
                slots.push(cs.slot.clone());
            }
            args.push(cs);
        }
        let record = k.result.kind == KernelSlotKind::Type && k.result.spelling == "record";
        if record && !set {
            return Err(EngineError::new(
                SqlState::InvalidFunctionDefinition,
                format!(
                    "kernel {}: only a set-returning kernel returns record",
                    k.name
                ),
            ));
        }
        // SETOF record: a call's column-definition list gives the row (executor/host_srf.rs).
        let result = if record {
            ContractSlot {
                kind: KernelSlotKind::Type,
                slot: GenSlot::of_kind(GenSlotKind::Any),
                class: LayoutClass::Int64,
                labels: Vec::new(),
                fields: Vec::new(),
            }
        } else {
            self.resolve_kernel_slot(&k.name, &k.result)?
        };
        if !record && result.kind == KernelSlotKind::Type && result.slot.kind == GenSlotKind::Any {
            return Err(EngineError::new(
                SqlState::InvalidFunctionDefinition,
                format!("kernel {}: \"any\" is not a result type", k.name),
            ));
        }
        if !record && result.kind == KernelSlotKind::Type && result.slot.polymorphic() {
            // A polymorphic result reads its type from a polymorphic argument, as PostgreSQL
            // requires.
            crate::executor::parse_host_result(
                &self.hosts,
                &k.name,
                &DeclaredType::Named(result.slot.name()),
                &slots,
            )?;
        }
        let component = k.name[..i].to_string();
        self.kernels.push(Arc::new(KernelEntry {
            name: k.name,
            component,
            version: k.version,
            args,
            result,
            volatility: k.volatility,
            strict: k.strict,
            traps: k.traps,
            preserves_equality: k.preserves_equality,
            keeps_inputs: k.keeps_inputs,
            cost: k.cost,
            per_byte: k.per_byte,
            code: k.code,
            prepare: k.prepare,
            rows: k.rows,
            set_record: record,
            frame_sensitive: k.frame_sensitive,
        }));
        self.hosts.note_component();
        Ok(())
    }

    /// Resolve one contract slot's type names against the registry (42704 unknown).
    fn resolve_kernel_slot(&self, kernel: &str, s: &KernelSlot) -> Result<ContractSlot> {
        let unknown = |what: String| {
            EngineError::new(
                SqlState::UndefinedObject,
                format!("kernel {kernel}: unknown {what}"),
            )
        };
        let mut out = ContractSlot {
            kind: s.kind,
            slot: GenSlot::of_kind(GenSlotKind::Any),
            class: LayoutClass::Int64,
            labels: Vec::new(),
            fields: Vec::new(),
        };
        match s.kind {
            KernelSlotKind::Type | KernelSlotKind::Domain => {
                let sl = crate::executor::parse_host_slot(
                    &self.hosts,
                    &DeclaredType::Named(s.spelling.clone()),
                )
                .map_err(|_| unknown(format!("type {}", s.spelling)))?;
                if s.kind == KernelSlotKind::Domain && sl.kind != GenSlotKind::Exact {
                    return Err(EngineError::new(
                        SqlState::InvalidParameterValue,
                        format!("kernel {kernel}: a domain's base is one type"),
                    ));
                }
                out.slot = sl;
            }
            KernelSlotKind::Class => {
                out.class = layout_class_by_name(&s.spelling)
                    .ok_or_else(|| unknown(format!("layout class {}", s.spelling)))?;
            }
            KernelSlotKind::Enum => {
                for (j, l) in s.labels.iter().enumerate() {
                    if s.labels[..j].contains(l) {
                        return Err(EngineError::new(
                            SqlState::InvalidParameterValue,
                            format!("kernel {kernel}: enum label {l:?} is listed twice"),
                        ));
                    }
                }
                out.labels = s.labels.clone();
            }
            KernelSlotKind::Composite => {
                for f in &s.fields {
                    let sl = crate::executor::parse_host_slot(
                        &self.hosts,
                        &DeclaredType::Named(f.type_name.clone()),
                    );
                    match sl {
                        Ok(sl) if sl.kind == GenSlotKind::Exact => {
                            out.fields.push((f.name.clone(), sl));
                        }
                        _ => return Err(unknown(format!("type {}", f.type_name))),
                    }
                }
            }
        }
        Ok(out)
    }

    /// The kernel registered under `name`.
    pub(crate) fn kernel(&self, name: &str) -> Option<&Arc<KernelEntry>> {
        self.kernels.iter().find(|k| k.name == name)
    }
}

impl ContractSlot {
    /// The slot's contract for a message.
    pub(crate) fn describe(&self) -> String {
        match self.kind {
            KernelSlotKind::Class => format!(
                "a type of class {}",
                crate::layout::class_info(self.class).name
            ),
            KernelSlotKind::Enum => format!("an enum with labels ({})", self.labels.join(", ")),
            KernelSlotKind::Composite => {
                let parts: Vec<String> = self
                    .fields
                    .iter()
                    .map(|(n, s)| format!("{n} {}", s.name()))
                    .collect();
                format!("a composite type ({})", parts.join(", "))
            }
            KernelSlotKind::Domain => format!("a domain over {}", self.slot.name()),
            KernelSlotKind::Type => self.slot.name(),
        }
    }
}

impl std::fmt::Debug for Kernel {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Kernel")
            .field("name", &self.name)
            .finish_non_exhaustive()
    }
}
