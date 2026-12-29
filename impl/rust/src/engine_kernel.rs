//! Engine kernels (spec/design/builtin-registration.md §2, §3.2 item 5, D2, D3; extensibility.md
//! §4.2.5): code compiled into the core that a host registration names as its kernel instead of
//! supplying a callback. The catalog — each kernel's name, contract and facts — is shared data
//! (spec/functions/kernels.toml → kernels_gen.rs); this module is its public enumeration and the
//! registration-time check of a function naming one. Binding a kernel to the built-in node that runs
//! it is the executor's (executor/engine_kernel.rs), by name.

use crate::error::{EngineError, Result, SqlState};
use crate::extension::{HostFunction, Volatility};
use crate::host_type::SigType;
use crate::kernels_gen::{ENGINE_KERNEL_ROWS, EngineKernelRow, EngineKernelSlot as SlotRow};

/// One slot of an engine kernel's contract, as [`engine_kernels`] lists it: the types an argument or
/// the result of a registration naming the kernel may have. A host type meets it when its layout
/// class is one of `classes`; a built-in type when it is one of `types`.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct EngineKernelSlot {
    /// The layout classes (`"int64"`, `"varbytes"`, …) whose host types the slot admits, empty when
    /// the kernel relies on a value invariant no class guarantees.
    pub classes: Vec<String>,
    /// The built-in types the slot admits, by canonical name (`"i64"`, `"text"`).
    pub types: Vec<String>,
    /// The pseudo-type the slot names (`"anyelement"`, `"any"`), empty for none: a registration's
    /// slot meets it by naming the same pseudo-type, and the call binds it (an aggregate kernel's,
    /// such as `any_min`'s).
    pub polymorphic: String,
}

/// One engine kernel, as [`engine_kernels`] lists it: the name a host function names it by
/// ([`HostFunction::engine_kernel`]), its contract and its facts, which a function naming it takes
/// as its defaults.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct EngineKernelInfo {
    /// The kernel's public name, such as `"int64_add"` or `"text_lower"`.
    pub name: String,
    /// One slot per argument; the kernel's arity is its length.
    pub args: Vec<EngineKernelSlot>,
    /// The result's slot.
    pub result: EngineKernelSlot,
    /// The kernel's own volatility (every kernel listed today is [`Volatility::Immutable`]).
    pub volatility: Volatility,
    /// Whether a NULL argument gives NULL without running the kernel.
    pub strict: bool,
    /// Whether the kernel may raise an error; `errors` lists the SQLSTATEs it may raise.
    pub traps: bool,
    /// SQLSTATE codes declared by the kernel.
    pub errors: Vec<String>,
    /// Whether equal arguments give equal results.
    pub preserves_equality: bool,
    /// Whether, as an aggregate's transition function, the state the kernel returns retains the
    /// row's arguments (charged to query memory per added row).
    pub keeps_inputs: bool,
    /// The units the kernel charges to the statement's cost meter per call, before its arguments
    /// (an aggregate kernel's per row it folds).
    pub cost: i64,
    /// The units per byte of a result the kernel builds (0 when none).
    pub result_byte_cost: i64,
    /// Whether the kernel is an aggregate kernel: the whole aggregate, named by
    /// [`HostAggregate::engine_kernel`](crate::HostAggregate::engine_kernel) rather than by a
    /// function.
    pub aggregate: bool,
}

/// Every engine kernel a host function may name, in a fixed order. The names, contracts and facts
/// are jed's public API: a name, once listed, is renamed or retired only as a compatibility change.
/// A kernel kernels.toml does not yet offer to a registration (a catalog row's kernel) is not
/// listed. The result is a fresh copy.
pub fn engine_kernels() -> Vec<EngineKernelInfo> {
    ENGINE_KERNEL_ROWS
        .iter()
        .filter(|k| k.host)
        .map(|k| EngineKernelInfo {
            name: k.name.to_string(),
            args: k.args.iter().map(slot_info).collect(),
            result: slot_info(&k.result),
            volatility: kernel_volatility(k),
            strict: k.strict,
            traps: k.traps,
            errors: k.errors.iter().map(|e| e.to_string()).collect(),
            preserves_equality: k.preserves_equality,
            keeps_inputs: k.keeps_inputs,
            cost: k.cost,
            result_byte_cost: k.result_byte_cost,
            aggregate: k.aggregate,
        })
        .collect()
}

fn slot_info(s: &SlotRow) -> EngineKernelSlot {
    EngineKernelSlot {
        classes: s
            .classes
            .iter()
            .map(|c| crate::layout::class_info(*c).name.to_string())
            .collect(),
        types: s.builtins.iter().map(|t| t.to_string()).collect(),
        polymorphic: s.polymorphic.to_string(),
    }
}

/// A kernel row's volatility.
pub(crate) fn kernel_volatility(k: &EngineKernelRow) -> Volatility {
    match k.volatility {
        "immutable" => Volatility::Immutable,
        "stable" => Volatility::Stable,
        _ => Volatility::Volatile,
    }
}

/// The slot's contract for a message: "a type of class int64", "text".
pub(crate) fn describe(s: &SlotRow) -> String {
    let mut parts: Vec<String> = s
        .classes
        .iter()
        .map(|c| format!("a type of class {}", crate::layout::class_info(*c).name))
        .collect();
    if s.classes.is_empty() {
        parts.extend(s.builtins.iter().map(|b| b.to_string()));
    }
    if !s.polymorphic.is_empty() {
        parts.push(s.polymorphic.to_string());
    }
    parts.join(" or ")
}

/// Whether signature type `t` meets the slot: a host type of one of its classes, or one of its
/// built-in types. A polymorphic slot admits no signature type (its kernel is not offered).
pub(crate) fn admits(s: &SlotRow, t: &SigType) -> bool {
    if !s.polymorphic.is_empty() {
        return false;
    }
    match t {
        // A scalarless built-in (uuid, bytea) is no host type: it is one of the built-in types.
        SigType::Host(h) if t.is_host() => s.classes.contains(&h.layout.class()),
        _ => {
            let name = t.canonical_name();
            s.builtins.contains(&name.as_str())
        }
    }
}

/// The `0A000` for a registration (`what`) naming engine kernel `k`, which kernels.toml does not yet
/// offer to a registration (`host = false`: a catalog row's kernel, bound only by its rows until
/// they register through the public path, builtin-registration.md §7 step 6c item 1).
pub(crate) fn not_offered(k: &EngineKernelRow, what: &str) -> EngineError {
    EngineError::new(
        SqlState::FeatureNotSupported,
        format!(
            "{what}: engine kernel {} is not offered to a registration",
            k.name
        ),
    )
}

/// The kernel catalog row named `name`, offered to a registration or not.
pub(crate) fn engine_kernel_named(name: &str) -> Option<&'static EngineKernelRow> {
    ENGINE_KERNEL_ROWS.iter().find(|k| k.name == name)
}

/// The fact bits a [`HostFunction`] records as declared, so a registration naming an engine kernel
/// takes the kernel's value for each fact it leaves undeclared.
pub(crate) const DECL_VOLATILITY: u8 = 1;
pub(crate) const DECL_TRAPS: u8 = 1 << 1;
pub(crate) const DECL_PRESERVES_EQUALITY: u8 = 1 << 2;
pub(crate) const DECL_STRICT: u8 = 1 << 3;
pub(crate) const DECL_COST: u8 = 1 << 4;
pub(crate) const DECL_SIZE_COST: u8 = 1 << 5;
pub(crate) const DECL_KEEPS_INPUTS: u8 = 1 << 6;

/// A volatility as kernels.toml spells it, for a message.
pub(crate) fn volatility_name(v: Volatility) -> &'static str {
    match v {
        Volatility::Immutable => "immutable",
        Volatility::Stable => "stable",
        Volatility::Volatile => "volatile",
    }
}

/// Check host function `f`, which names the engine kernel `kernel` and whose argument and result
/// types are resolved, against the kernel's contract and facts, and fill its facts from them
/// (builtin-registration.md D2, D3, D12): an unknown kernel is `42883`; an arity, argument or result
/// type the contract does not admit, a fact declared other than the kernel's (weaker or stronger),
/// or a declared cost is `22023`; a kernel not offered to a registration is `0A000`. A fact left undeclared is the kernel's, so the registration's
/// facts are always exactly the kernel's. Returns the kernel's row. A generic function's family slots
/// meet a contract slot when every member does, and its result rule (`promoted`, `same_as_input`)
/// when the contract's result admits every type the rule can give (builtin-registration.md §7 step
/// 6c item 3). While `seeding`, jed's own registrations (the reserved tier's) may name a kernel not
/// offered to a host.
pub(crate) fn resolve_engine_kernel(
    f: &mut HostFunction,
    kernel: &str,
    seeding: bool,
) -> Result<&'static EngineKernelRow> {
    let Some(k) = engine_kernel_named(kernel) else {
        return Err(EngineError::new(
            SqlState::UndefinedFunction,
            format!(
                "host function {}: engine kernel \"{}\" does not exist",
                f.name, kernel
            ),
        ));
    };
    if !k.host && !seeding {
        return Err(not_offered(k, &format!("host function {}", f.name)));
    }
    let fail = |detail: String| {
        EngineError::new(
            SqlState::InvalidParameterValue,
            format!(
                "host function {}: engine kernel {} {detail}",
                f.name, k.name
            ),
        )
    };
    if k.aggregate {
        return Err(fail(
            "is an aggregate kernel; an aggregate names it (HostAggregate::engine_kernel)"
                .to_string(),
        ));
    }
    // A set-returning kernel backs a set-returning registration, and only it (PostgreSQL's
    // proretset is the function's).
    if k.set_returning != f.engine_set {
        return Err(fail(if k.set_returning {
            "returns a set; a set-returning function names it".to_string()
        } else {
            "does not return a set".to_string()
        }));
    }
    if f.arg_types.len() != k.args.len() {
        return Err(fail(format!(
            "takes {} arguments, not {}",
            k.args.len(),
            f.arg_types.len()
        )));
    }
    let (args, results) = contract_types(f);
    for (i, types) in args.iter().enumerate() {
        if let Some(sl) = f.generic.as_ref().map(|g| &g.slots[i])
            && sl.polymorphic()
        {
            // A polymorphic slot (jed's own registrations only, while the reserved tier seeds)
            // meets the contract slot of the same pseudo-type.
            let name = crate::executor::polymorphic_slot_name(sl.kind);
            if k.args[i].polymorphic != name {
                return Err(fail(format!(
                    "does not accept {name} as argument {} (it takes {})",
                    i + 1,
                    describe(&k.args[i])
                )));
            }
            continue;
        }
        if let Some(sl) = f.generic.as_ref().map(|g| &g.slots[i])
            && sl.ctype.is_some()
        {
            // A fixed container slot (jed's own registrations only: jsonb_set's text[] path) meets
            // the contract slot naming that type.
            let name = sl.name();
            if !k.args[i].builtins.contains(&name.as_str()) {
                return Err(fail(format!(
                    "does not accept {name} as argument {} (it takes {})",
                    i + 1,
                    describe(&k.args[i])
                )));
            }
            continue;
        }
        for t in types {
            if !admits(&k.args[i], t) {
                return Err(fail(format!(
                    "does not accept {} as argument {} (it takes {})",
                    t.canonical_name(),
                    i + 1,
                    describe(&k.args[i])
                )));
            }
        }
    }
    if f.set_columns.is_some() || !k.columns.is_empty() {
        // A TABLE registration's columns are the kernel's output columns, name for name and each
        // type meeting its column's slot.
        let cols = f.set_columns.as_deref().unwrap_or(&[]);
        if cols.len() != k.columns.len() {
            return Err(fail(format!(
                "returns {} columns, not {}",
                k.columns.len(),
                cols.len()
            )));
        }
        for (i, (c, kc)) in cols.iter().zip(k.columns).enumerate() {
            let ty = crate::executor::declared_name(&c.type_name);
            if c.name != kc.name || !kc.slot.builtins.contains(&ty.as_str()) {
                return Err(fail(format!(
                    "does not return column {} {ty} (column {} is {} {})",
                    c.name,
                    i + 1,
                    kc.name,
                    describe(&kc.slot)
                )));
            }
        }
    } else {
        check_kernel_result(f, k, &results, &fail)?;
    }
    if f.declared & (DECL_COST | DECL_SIZE_COST) != 0 {
        return Err(fail(
            "charges its own cost; a function naming it declares none".to_string(),
        ));
    }
    let mismatch = |fact: &str, kernel: &str, declared: &str| {
        fail(format!(
            "has {fact} = {kernel}; the registration declares {fact} = {declared}"
        ))
    };
    let kv = kernel_volatility(k);
    if f.declared & DECL_VOLATILITY != 0 && f.volatility != kv {
        return Err(mismatch(
            "volatility",
            volatility_name(kv),
            volatility_name(f.volatility),
        ));
    }
    if f.declared & DECL_TRAPS != 0 && f.traps != k.traps {
        return Err(mismatch(
            "traps",
            &k.traps.to_string(),
            &f.traps.to_string(),
        ));
    }
    if f.declared & DECL_PRESERVES_EQUALITY != 0 && f.preserves_equality != k.preserves_equality {
        return Err(mismatch(
            "preserves_equality",
            &k.preserves_equality.to_string(),
            &f.preserves_equality.to_string(),
        ));
    }
    if f.declared & DECL_STRICT != 0 && f.strict != k.strict {
        return Err(mismatch(
            "strict",
            &k.strict.to_string(),
            &f.strict.to_string(),
        ));
    }
    if f.declared & DECL_KEEPS_INPUTS != 0 && f.keeps_inputs != k.keeps_inputs {
        return Err(mismatch(
            "keeps_inputs",
            &k.keeps_inputs.to_string(),
            &f.keeps_inputs.to_string(),
        ));
    }
    f.volatility = kv;
    f.traps = k.traps;
    f.preserves_equality = k.preserves_equality;
    f.keeps_inputs = k.keeps_inputs;
    f.strict = k.strict;
    f.cost = k.cost;
    f.per_byte = 0;
    Ok(k)
}

/// The check of [`resolve_engine_kernel`] that a registration's result meets kernel `k`'s result
/// slot: a polymorphic result the slot of its pseudo-type, a fixed container result the slot naming
/// its type, and every other result type it may return (`results`) the slot.
fn check_kernel_result(
    f: &HostFunction,
    k: &EngineKernelRow,
    results: &[SigType],
    fail: &dyn Fn(String) -> EngineError,
) -> Result<()> {
    match f.generic.as_ref().map(|g| &g.rule) {
        Some(crate::executor::GenResultRule::Poly(kind)) => {
            let name = crate::executor::polymorphic_slot_name(*kind);
            if k.result.polymorphic != name {
                return Err(fail(format!(
                    "does not return {name} (it returns {})",
                    describe(&k.result)
                )));
            }
        }
        // A fixed container result (jed's own registrations only, engine_kernel_signature) meets
        // the contract result naming that type.
        Some(crate::executor::GenResultRule::Fixed(sl)) if sl.ctype.is_some() => {
            let name = sl.name();
            if !k.result.builtins.contains(&name.as_str()) {
                return Err(fail(format!(
                    "does not return {name} (it returns {})",
                    describe(&k.result)
                )));
            }
        }
        _ => {}
    }
    for t in results {
        if !admits(&k.result, t) {
            return Err(fail(format!(
                "does not return {} (it returns {})",
                t.canonical_name(),
                describe(&k.result)
            )));
        }
    }
    Ok(())
}

/// The types each argument of function `f` may have at no conversion and the result types it may
/// return, which a kernel's contract must admit: a concrete function's own types; a generic one's
/// slots (a family slot every member) and the result types its rule can give — its fixed type, an
/// argument's types (`same_as_input`), or a promoted family slot's members.
fn contract_types(f: &HostFunction) -> (Vec<Vec<SigType>>, Vec<SigType>) {
    use crate::executor::{GenResultRule, GenSlotKind, slot_sig_types};
    let Some(g) = &f.generic else {
        let args = f.arg_types.iter().map(|t| vec![t.clone()]).collect();
        return (args, vec![f.result.clone()]);
    };
    let args: Vec<Vec<SigType>> = g.slots.iter().map(slot_sig_types).collect();
    let results = match &g.rule {
        GenResultRule::SameAs(i) => args[*i].clone(),
        GenResultRule::Promoted => g
            .slots
            .iter()
            .position(|sl| sl.kind == GenSlotKind::Family)
            .map_or_else(Vec::new, |i| args[i].clone()),
        // A container result is checked by its name (resolve_engine_kernel).
        GenResultRule::Fixed(sl) if sl.ctype.is_some() => Vec::new(),
        GenResultRule::Fixed(sl) => vec![sl.sig.clone()],
        GenResultRule::Poly(_) => Vec::new(),
    };
    (args, results)
}
