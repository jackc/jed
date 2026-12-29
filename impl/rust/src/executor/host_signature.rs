//! Host function signatures beyond one concrete scalar type per slot
//! (spec/design/builtin-registration.md §3.1 items 1–2; extensibility.md §4.2.6): a FAMILY slot
//! admitting every member of a scalars.toml family at no conversion cost, as a catalog row's slot
//! does; PostgreSQL's POLYMORPHIC slots (anyelement, anyarray, anycompatible, anycompatiblearray,
//! anyrange, anyenum) with its binding rule; CONTAINER fixed slots (an array or range type); and
//! RESULT RULES (a fixed type, promoted, same_as_input, or a polymorphic result read back from the
//! binding). A function whose signature uses none of these keeps the concrete path unchanged:
//! `HostFunction::generic` is `None`. Mirrors impl/go/host_signature.go.

use super::*;
use crate::extension::{ExtensionRegistry, HostFunction};
use crate::host_type::CastContext;
use crate::host_type::{DeclaredType, HostCastEntry, HostIdent, HostTypeRegistry};

/// What one declared argument slot of a generic host function admits.
#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum GenSlotKind {
    /// One concrete type: `sig` (a scalar or host type) when `ctype` is `None`, else `ctype` (an
    /// array or range type).
    Exact,
    /// Every member type of `family` at no cost (a multi-member family: integer, float — a
    /// one-member family is canonicalized to `Exact` of its type).
    Family,
    AnyElement,
    AnyArray,
    AnyCompatible,
    AnyCompatibleArray,
    AnyRange,
    AnyEnum,
    /// PostgreSQL's `"any"` (extensibility.md §4.2.8): one argument of any type, passed as it is,
    /// bound to nothing; as a VARIADIC parameter, any number of them, each its own argument.
    Any,
}

/// A family slot's spelling: `family:integer`. The family names are scalars.toml's; the prefix
/// keeps them apart from the type names they share (`integer` is i32, `float` is f64).
const FAMILY_SLOT_PREFIX: &str = "family:";

/// The result rule "the type of argument n" (1-based): `same_as_input` is argument 1,
/// `same_as_input:N` argument N.
const SAME_AS_INPUT_RULE: &str = "same_as_input";

/// One declared argument slot of a generic host function.
#[derive(Clone, PartialEq, Eq)]
pub(crate) struct GenSlot {
    pub(crate) kind: GenSlotKind,
    /// `Exact` with no `ctype`: the scalar or host type; the placeholder ([`no_sig`]) otherwise.
    pub(crate) sig: SigType,
    /// `Exact`: an array or range type.
    pub(crate) ctype: Option<ResolvedType>,
    /// `Family`: the scalars.toml family name.
    pub(crate) family: &'static str,
}

impl std::fmt::Debug for GenSlot {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(&self.name())
    }
}

impl GenSlot {
    pub(crate) fn exact(sig: SigType) -> GenSlot {
        GenSlot {
            kind: GenSlotKind::Exact,
            sig,
            ctype: None,
            family: "",
        }
    }

    /// The exact signature slot for a resolved scalar, container or database type.
    pub(crate) fn of_resolved(t: &ResolvedType) -> GenSlot {
        if let Some(sig) = sig_of_resolved(t) {
            return Self::exact(sig);
        }
        GenSlot {
            ctype: Some(t.clone()),
            ..Self::of_kind(GenSlotKind::Exact)
        }
    }

    pub(crate) fn of_kind(kind: GenSlotKind) -> GenSlot {
        GenSlot {
            kind,
            sig: no_sig(),
            ctype: None,
            family: "",
        }
    }

    /// A polymorphic slot.
    pub(crate) fn polymorphic(&self) -> bool {
        !matches!(self.kind, GenSlotKind::Exact | GenSlotKind::Family)
    }

    /// A slot of PostgreSQL's first polymorphic family (one type variable bound exactly).
    fn family1(&self) -> bool {
        matches!(
            self.kind,
            GenSlotKind::AnyElement
                | GenSlotKind::AnyArray
                | GenSlotKind::AnyRange
                | GenSlotKind::AnyEnum
        )
    }

    /// A slot of the anycompatible family (one type variable bound to a common type).
    fn family2(&self) -> bool {
        matches!(
            self.kind,
            GenSlotKind::AnyCompatible | GenSlotKind::AnyCompatibleArray
        )
    }

    /// A slot naming one scalar or host type (no container, family or polymorphism).
    pub(crate) fn concrete_scalar(&self) -> bool {
        self.kind == GenSlotKind::Exact && self.ctype.is_none()
    }

    /// An environment operator can name a fixed scalar or array slot. Its
    /// full type is known at registration, including the array's element.
    pub(crate) fn operator_type(&self) -> bool {
        self.kind == GenSlotKind::Exact && matches!(self.ctype, None | Some(ResolvedType::Array(_)))
    }

    /// The slot's canonical spelling, for messages and the duplicate-signature check.
    pub(crate) fn name(&self) -> String {
        match self.kind {
            GenSlotKind::Exact => match &self.ctype {
                Some(t) => t.type_name(),
                None => self.sig.canonical_name(),
            },
            GenSlotKind::Family => format!("{FAMILY_SLOT_PREFIX}{}", self.family),
            k => polymorphic_slot_name(k).to_string(),
        }
    }
}

/// A polymorphic slot kind's PostgreSQL pseudo-type name.
pub(crate) fn polymorphic_slot_name(k: GenSlotKind) -> &'static str {
    match k {
        GenSlotKind::AnyElement => "anyelement",
        GenSlotKind::AnyArray => "anyarray",
        GenSlotKind::AnyCompatible => "anycompatible",
        GenSlotKind::AnyCompatibleArray => "anycompatiblearray",
        GenSlotKind::AnyRange => "anyrange",
        GenSlotKind::AnyEnum => "anyenum",
        GenSlotKind::Any => "any",
        GenSlotKind::Exact | GenSlotKind::Family => "",
    }
}

/// The polymorphic slot kind a pseudo-type name spells; `None` for any other name.
pub(crate) fn polymorphic_slot_kind(name: &str) -> Option<GenSlotKind> {
    Some(match name {
        "anyelement" => GenSlotKind::AnyElement,
        "anyarray" => GenSlotKind::AnyArray,
        "anycompatible" => GenSlotKind::AnyCompatible,
        "anycompatiblearray" => GenSlotKind::AnyCompatibleArray,
        "anyrange" => GenSlotKind::AnyRange,
        "anyenum" => GenSlotKind::AnyEnum,
        "any" => GenSlotKind::Any,
        _ => return None,
    })
}

/// Whether `name` is a PostgreSQL polymorphic pseudo-type name a host signature reads as a
/// polymorphic slot, so no host type may take it.
pub(crate) fn is_polymorphic_type_name(name: &str) -> bool {
    polymorphic_slot_kind(name).is_some()
}

/// The role types of a role group (integer, float, or a role type's own), in scalar order, with the
/// group's name; empty for a name that is no role group.
pub(crate) fn family_members(family: &str) -> (Vec<SigType>, &'static str) {
    let mut out = Vec::new();
    let mut name = "";
    for st in ScalarType::all() {
        if let Some(f) = arg_family(&resolved_type_of(st))
            && f == family
        {
            out.push(SigType::Scalar(st));
            name = f;
        }
    }
    (out, name)
}

/// The types a catalog slot admits as written: a role group's members, or the one non-role type the
/// slot names (builtin-registration.md §7 step 6c item 6b).
#[cfg(test)]
pub(crate) fn slot_members(slot: &str) -> Vec<SigType> {
    if let Some(e) = crate::host_type::type_slot_entry(slot) {
        return vec![SigType::of_entry(e)];
    }
    family_members(slot).0
}

/// How a generic host function's result type is decided.
#[derive(Clone)]
pub(crate) enum GenResultRule {
    /// One declared type: the slot's `sig`, or its `ctype` (an array or range).
    Fixed(GenSlot),
    /// The common type of the family-slot arguments (functions.md §2's `promoted`).
    Promoted,
    /// The type of argument `n` (0-based).
    SameAs(usize),
    /// The polymorphic type the binding reads back (PostgreSQL's
    /// `enforce_generic_type_consistency` result rules).
    Poly(GenSlotKind),
}

/// A generic host function's signature (extensibility.md §4.2.6): its slots and result rule.
#[derive(Clone)]
pub(crate) struct GenericSig {
    pub(crate) slots: Vec<GenSlot>,
    pub(crate) rule: GenResultRule,
    /// The engine aggregate kernel a host aggregate's registration names, whose polymorphic result
    /// (and state) the kernel decides over the call ([`generic_result`]); `None` otherwise.
    pub(crate) aggregate_kernel: Option<&'static crate::kernels_gen::EngineKernelRow>,
}

impl GenResultRule {
    /// A result rule's canonical spelling, the form a persisted dependency records
    /// (builtin-registration.md §7 step 7b): `promoted`, `same_as_input` (argument 1) or
    /// `same_as_input:N`, a polymorphic pseudo-type, or a fixed slot's name.
    pub(crate) fn spelling(&self) -> String {
        match self {
            GenResultRule::Promoted => "promoted".to_string(),
            GenResultRule::SameAs(0) => SAME_AS_INPUT_RULE.to_string(),
            GenResultRule::SameAs(n) => format!("{SAME_AS_INPUT_RULE}:{}", n + 1),
            GenResultRule::Poly(k) => polymorphic_slot_name(*k).to_string(),
            GenResultRule::Fixed(sl) => sl.name(),
        }
    }
}

impl GenericSig {
    /// A generic function's persisted signature spellings (format v85): per argument `""` for a
    /// concrete scalar slot (recorded as a type reference), else the slot's canonical name; and the
    /// result rule's spelling, `""` for a concrete scalar result.
    pub(crate) fn dep_spellings(&self) -> (Vec<String>, String) {
        let args = self
            .slots
            .iter()
            .map(|sl| {
                if sl.concrete_scalar() {
                    String::new()
                } else {
                    sl.name()
                }
            })
            .collect();
        let result = match &self.rule {
            GenResultRule::Fixed(sl) if sl.concrete_scalar() => String::new(),
            r => r.spelling(),
        };
        (args, result)
    }
}

/// A dependency's argument `i` as the list sorts it (format.md v31, v74, v85): a type reference's
/// type name, or a slot's spelling.
pub(crate) fn dep_arg_name(d: &crate::catalog::HostFuncDep, i: usize) -> String {
    match d.arg_spellings.get(i).filter(|sp| !sp.is_empty()) {
        Some(sp) => sp.clone(),
        None => d.arg_types[i].canonical_name(),
    }
}

/// A SQL definition's identity stays meaningful even if its kernel is unavailable.
pub(crate) fn dep_names_definition(dep: &HostFuncDep, def: &FuncDef) -> bool {
    dep.file
        && dep.name == def.name
        && dep
            .arg_spellings
            .iter()
            .eq(def.params.iter().map(|p| &p.ty))
}

/// Whether a dependency names `f`'s signature: its name, and per argument the same type (a concrete
/// slot) or the same slot spelling (builtin-registration.md §7 step 7b).
pub(crate) fn dep_sig_matches(d: &crate::catalog::HostFuncDep, f: &HostFunction) -> bool {
    if let Some(def) = &f.def {
        return dep_names_definition(d, def);
    }
    if d.file || d.name != f.name || d.arg_types.len() != f.arg_types.len() {
        return false;
    }
    let slots = f.generic.as_ref().map(|g| &g.slots);
    for i in 0..d.arg_types.len() {
        let want = match slots {
            Some(sl) if !sl[i].concrete_scalar() => Some(sl[i].name()),
            _ => None,
        };
        let have = d.arg_spellings.get(i).filter(|sp| !sp.is_empty());
        match (want, have) {
            (None, None) => {
                if d.arg_types[i] != f.arg_types[i] {
                    return false;
                }
            }
            (Some(w), Some(h)) if w == *h => {}
            _ => return false,
        }
    }
    true
}

/// The placeholder type identity of [`no_sig`]: a host identity no registered type has (a host type
/// name is never empty).
static NO_SIG: LazyLock<std::sync::Arc<HostIdent>> = LazyLock::new(|| {
    std::sync::Arc::new(HostIdent {
        name: String::new(),
        component_id: String::new(),
        version: 0,
        layout: crate::host_type::HostLayout::of_class(crate::layout_gen::LayoutClass::Int64, 0),
        preloaded: false,
    })
});

/// The placeholder argument or result type of a generic function's non-scalar position: no
/// argument's type equals it (so the exact-signature match never selects a generic function with
/// one), and a value is never converted for it.
pub(crate) fn no_sig() -> SigType {
    SigType::Host(std::sync::Arc::clone(&NO_SIG))
}

/// A signature type as a resolved type over the host registry being built.
pub(crate) fn hosts_resolved(hosts: &HostTypeRegistry, t: &SigType) -> ResolvedType {
    match t {
        SigType::Scalar(s) => resolved_type_of(*s),
        SigType::Host(h) => {
            ResolvedType::Host(hosts.sig_host(h).cloned().expect("a registered host type"))
        }
    }
}

/// Read one declared argument type of a host function: a type name (a built-in or host scalar, an
/// array `T[]` of one, a built-in range type), a family slot (`family:integer`), or a polymorphic
/// pseudo-type. An unknown name is 42704.
pub(crate) fn parse_host_slot(hosts: &HostTypeRegistry, d: &DeclaredType) -> Result<GenSlot> {
    let name = match d {
        DeclaredType::Scalar(s) => return Ok(GenSlot::exact(SigType::Scalar(*s))),
        DeclaredType::Named(n) => n.as_str(),
    };
    if let Some(fam) = name.strip_prefix(FAMILY_SLOT_PREFIX) {
        if let Some(e) = crate::host_type::type_slot_entry(fam) {
            // A non-role type's family is the type alone (builtin-registration.md §7 step 6c item
            // 6b): the slot is that type's.
            return Ok(GenSlot::exact(SigType::of_entry(e)));
        }
        let (members, fname) = family_members(fam);
        return match members.len() {
            0 => Err(EngineError::new(
                SqlState::UndefinedObject,
                format!("type family \"{fam}\" does not exist"),
            )),
            // A one-member family admits exactly its type: the slot is that type's.
            1 => Ok(GenSlot::exact(members[0].clone())),
            _ => Ok(GenSlot {
                family: fname,
                ..GenSlot::of_kind(GenSlotKind::Family)
            }),
        };
    }
    if let Some(k) = polymorphic_slot_kind(name) {
        return Ok(GenSlot::of_kind(k));
    }
    if let Some(ct) = container_type(hosts, name)? {
        return Ok(GenSlot {
            ctype: Some(ct),
            ..GenSlot::of_kind(GenSlotKind::Exact)
        });
    }
    Ok(GenSlot::exact(hosts.sig_type(name)?))
}

/// Read an array (`T[]`, any number of `[]` pairs naming one array type, as in PostgreSQL) of a
/// built-in or host scalar or a built-in range, or a built-in range type; `None` for a name that is
/// neither. An array of an unknown element type is 42704.
pub(crate) fn container_type(hosts: &HostTypeRegistry, name: &str) -> Result<Option<ResolvedType>> {
    let (mut base, array) = match name.strip_suffix("[]") {
        Some(b) => (b, true),
        None => (name, false),
    };
    while let Some(b) = base.strip_suffix("[]") {
        base = b;
    }
    if let Some(r) = crate::range::range_by_name(base) {
        let rt = ResolvedType::Range(Box::new(crate::range::RangeElem::of(r).resolved().clone()));
        return Ok(Some(if array {
            ResolvedType::Array(Box::new(rt))
        } else {
            rt
        }));
    }
    if !array {
        return Ok(None);
    }
    let sig = hosts.sig_type(base).map_err(|_| {
        EngineError::new(
            SqlState::UndefinedObject,
            format!("type \"{name}\" does not exist"),
        )
    })?;
    Ok(Some(ResolvedType::Array(Box::new(hosts_resolved(
        hosts, &sig,
    )))))
}

/// Read a host function's declared result against its slots: a fixed type, `promoted`,
/// `same_as_input[:N]`, or a polymorphic pseudo-type. A rule the slots cannot decide is 42P13, as
/// PostgreSQL's CREATE FUNCTION rejects a polymorphic result with no polymorphic argument.
pub(crate) fn parse_host_result(
    hosts: &HostTypeRegistry,
    func: &str,
    d: &DeclaredType,
    slots: &[GenSlot],
) -> Result<GenResultRule> {
    let invalid = |detail: String| {
        EngineError::new(
            SqlState::InvalidFunctionDefinition,
            format!("host function {func}: cannot determine result data type: {detail}"),
        )
    };
    let name = match d {
        DeclaredType::Scalar(s) => {
            return Ok(GenResultRule::Fixed(GenSlot::exact(SigType::Scalar(*s))));
        }
        DeclaredType::Named(n) => n.as_str(),
    };
    if name == "promoted" {
        let mut family = "";
        for sl in slots.iter().filter(|s| s.kind == GenSlotKind::Family) {
            if !family.is_empty() && sl.family != family {
                return Err(invalid(
                    "a promoted result takes its family slots from one family".into(),
                ));
            }
            family = sl.family;
        }
        if family.is_empty() {
            return Err(invalid(
                "a promoted result requires at least one family slot".into(),
            ));
        }
        return Ok(GenResultRule::Promoted);
    }
    if name == SAME_AS_INPUT_RULE || name.starts_with("same_as_input:") {
        let mut n: i64 = 1;
        if let Some(rest) = name.strip_prefix("same_as_input:") {
            match rest.parse::<i64>() {
                Ok(v) if v.to_string() == rest => n = v,
                _ => return Err(invalid(format!("\"{name}\" names no argument"))),
            }
        }
        if n < 1 || n > slots.len() as i64 {
            return Err(invalid(format!(
                "{name} names argument {n} of {}",
                slots.len()
            )));
        }
        return Ok(GenResultRule::SameAs((n - 1) as usize));
    }
    if name.starts_with(FAMILY_SLOT_PREFIX) {
        return Err(invalid(
            "a family is not a result type; declare promoted or same_as_input".into(),
        ));
    }
    if name == "any" {
        return Err(invalid(
            "\"any\" is not a result type; declare same_as_input to return an \"any\" argument's type"
                .into(),
        ));
    }
    if let Some(k) = polymorphic_slot_kind(name) {
        let has = |pred: &dyn Fn(&GenSlot) -> bool| slots.iter().any(pred);
        match k {
            GenSlotKind::AnyRange => {
                if !has(&|s| s.kind == GenSlotKind::AnyRange) {
                    return Err(invalid(
                        "a result of type anyrange requires at least one input of type anyrange"
                            .into(),
                    ));
                }
            }
            GenSlotKind::AnyCompatible | GenSlotKind::AnyCompatibleArray => {
                if !has(&GenSlot::family2) {
                    return Err(invalid(format!(
                        "a result of type {name} requires at least one input of type anycompatible or anycompatiblearray"
                    )));
                }
            }
            _ => {
                if !has(&GenSlot::family1) {
                    return Err(invalid(format!(
                        "a result of type {name} requires at least one input of type anyelement, anyarray, anyenum or anyrange"
                    )));
                }
            }
        }
        return Ok(GenResultRule::Poly(k));
    }
    Ok(GenResultRule::Fixed(parse_host_slot(hosts, d)?))
}

/// A declared type's name, for a registration message.
pub(crate) fn declared_name(d: &DeclaredType) -> String {
    match d {
        DeclaredType::Scalar(s) => s.canonical_name().to_string(),
        DeclaredType::Named(n) => n.clone(),
    }
}

/// The resolved signature of a host function (`register_function`): its argument types and result
/// (the placeholder [`no_sig`] at a non-scalar position) and, for a generic function, its slots and
/// result rule — `None` when every slot is one concrete scalar or host type and the result one fixed
/// one, so such a function keeps the concrete path exactly. `fixed_kernel` names a lane kernel, which
/// takes concrete scalar types only, or an engine kernel, which takes concrete scalar or family slots
/// and a concrete scalar, promoted or same_as_input result (22023 otherwise).
pub(crate) fn resolve_host_signature(
    hosts: &HostTypeRegistry,
    func: &str,
    declared_args: &[DeclaredType],
    declared_result: &DeclaredType,
    fixed_kernel: Option<FixedKernel>,
) -> Result<(Vec<SigType>, SigType, Option<Box<GenericSig>>)> {
    let mut slots = Vec::with_capacity(declared_args.len());
    let mut generic = false;
    for d in declared_args {
        let sl = parse_host_slot(hosts, d).map_err(|_| {
            EngineError::new(
                SqlState::UndefinedObject,
                format!(
                    "host function {func}: unknown argument type {}",
                    declared_name(d)
                ),
            )
        })?;
        generic = generic || !sl.concrete_scalar();
        slots.push(sl);
    }
    let rule = parse_host_result(hosts, func, declared_result, &slots).map_err(|e| {
        if e.state() == SqlState::UndefinedObject {
            EngineError::new(
                SqlState::UndefinedObject,
                format!(
                    "host function {func}: unknown result type {}",
                    declared_name(declared_result)
                ),
            )
        } else {
            e
        }
    })?;
    let fixed_scalar = match &rule {
        GenResultRule::Fixed(sl) if sl.concrete_scalar() => Some(sl.sig.clone()),
        _ => None,
    };
    generic = generic || fixed_scalar.is_none();
    let arg_types = slots
        .iter()
        .map(|sl| {
            if sl.concrete_scalar() {
                sl.sig.clone()
            } else {
                no_sig()
            }
        })
        .collect();
    let result = fixed_scalar.unwrap_or_else(no_sig);
    if !generic {
        return Ok((arg_types, result, None));
    }
    match fixed_kernel {
        Some(FixedKernel::Lane) => {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!(
                    "host function {func}: a lane kernel takes concrete scalar argument and result types, not a family, polymorphic or container signature"
                ),
            ));
        }
        // An engine kernel's contract slots name layout classes and built-in types, so a family
        // slot meets one when every member does (builtin-registration.md §7 step 6c item 3); a
        // polymorphic or container slot meets none a registration may name.
        Some(k @ (FixedKernel::Engine | FixedKernel::EngineSeeding))
            if !engine_kernel_signature(&slots, &rule, k == FixedKernel::EngineSeeding) =>
        {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!(
                    "host function {func}: an engine kernel takes concrete scalar or family argument types and a concrete scalar, promoted or same_as_input result, not a polymorphic or container signature"
                ),
            ));
        }
        _ => {}
    }
    Ok((
        arg_types,
        result,
        Some(Box::new(GenericSig {
            slots,
            rule,
            aggregate_kernel: None,
        })),
    ))
}

/// The kernel kinds whose signatures are restricted ([`resolve_host_signature`]).
#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum FixedKernel {
    Lane,
    Engine,
    /// An engine kernel named by one of jed's own registrations while the reserved tier seeds,
    /// which may take polymorphic slots and a polymorphic result ([`engine_kernel_signature`]).
    EngineSeeding,
}

/// Whether a generic signature is one an engine kernel may take: concrete scalar and family slots,
/// and a concrete scalar, promoted or same_as_input result. While jed's own registrations seed
/// (`reserved`: the polymorphic operator rows' functions, `array_cat`, `range_union`, …), a
/// polymorphic slot and result are also taken, each meeting only the contract slot of the same
/// pseudo-type, and a fixed container slot or result (`jsonb_set`'s `text[]` path,
/// `string_to_array` → `text[]`), meeting the contract slot naming that type
/// (`resolve_engine_kernel`); a host's function naming a kernel may not take one yet.
fn engine_kernel_signature(slots: &[GenSlot], rule: &GenResultRule, reserved: bool) -> bool {
    slots.iter().all(|sl| {
        sl.concrete_scalar()
            || sl.kind == GenSlotKind::Family
            || (reserved && (sl.polymorphic() || sl.ctype.is_some()))
    }) && match rule {
        GenResultRule::Promoted | GenResultRule::SameAs(_) => true,
        GenResultRule::Fixed(sl) => {
            sl.concrete_scalar() || (reserved && sl.kind == GenSlotKind::Exact)
        }
        GenResultRule::Poly(_) => reserved,
    }
}

/// The types slot `sl` admits at no conversion, for an engine kernel's contract check: its one type,
/// or every member of its family.
pub(crate) fn slot_sig_types(sl: &GenSlot) -> Vec<SigType> {
    if sl.kind == GenSlotKind::Family {
        return family_members(sl.family).0;
    }
    vec![sl.sig.clone()]
}

/// A host function's signature as slot names: its declared slots when generic, else one per
/// concrete argument type (the duplicate-signature check, after canonicalization).
pub(crate) fn signature_slot_names(f: &HostFunction) -> Vec<String> {
    match &f.generic {
        Some(g) => g.slots.iter().map(GenSlot::name).collect(),
        None => f.arg_types.iter().map(SigType::canonical_name).collect(),
    }
}

/// Whether a host function's result may be of a collatable type: a declared text result, or a
/// generic one that may be text (a fixed text type, a same-as or polymorphic element rule over a
/// slot that admits text). Collation is derived over the parse tree, before resolution decides a
/// generic call's result (collation.md §1).
pub(crate) fn result_may_collate(f: &HostFunction) -> bool {
    let Some(g) = &f.generic else {
        return f.result.collatable();
    };
    match &g.rule {
        GenResultRule::Fixed(sl) => sl.concrete_scalar() && sl.sig.collatable(),
        GenResultRule::SameAs(i) => {
            let sl = &g.slots[*i];
            matches!(
                sl.kind,
                GenSlotKind::AnyElement | GenSlotKind::AnyCompatible | GenSlotKind::Any
            ) || (sl.concrete_scalar() && sl.sig.collatable())
        }
        GenResultRule::Poly(k) => matches!(k, GenSlotKind::AnyElement | GenSlotKind::AnyCompatible),
        GenResultRule::Promoted => false,
    }
}

// ---- binding a generic candidate to a call (scoring) ----------------------------------------------

/// One call argument as the binding reads it.
pub(crate) struct GenCallArg {
    src: ArgSource,
    ty: ResolvedType,
    /// A bare string literal.
    literal: bool,
}

impl GenCallArg {
    /// A bare integer or decimal constant, which adapts to its context's type.
    fn numeric_literal(&self) -> bool {
        matches!(
            self.src,
            ArgSource::IntLiteral(_) | ArgSource::DecimalLiteral
        )
    }
}

/// The type generic signature `sig`'s rule decides for a call whose arguments are of the types
/// `ctys` (a generic aggregate's state type, bound per call); `None` when they do not bind.
pub(crate) fn generic_type_for(
    reg: &ExtensionRegistry,
    func: &str,
    sig: &GenericSig,
    ctys: &[ResolvedType],
) -> Option<Result<ResolvedType>> {
    let args: Vec<GenCallArg> = ctys
        .iter()
        .map(|t| GenCallArg {
            src: match t {
                ResolvedType::Null => ArgSource::Unknown,
                ResolvedType::Host(h) => ArgSource::Host(SigType::of_entry(h)),
                _ => ArgSource::Typed(resolved_to_scalar(t)),
            },
            ty: t.clone(),
            literal: false,
        })
        .collect();
    let b = bind_generic(reg, sig, &args, false)?;
    Some(generic_result(reg, func, sig, &b, ctys))
}

/// The call's arguments as a generic binding reads them.
pub(crate) fn gen_call_args(args: &[Expr], tys: &[ResolvedType]) -> Vec<GenCallArg> {
    std::iter::zip(args, tys)
        .map(|(e, t)| GenCallArg {
            src: arg_source(e, t),
            ty: t.clone(),
            literal: matches!(e, Expr::Literal(Literal::Text(_), _)),
        })
        .collect()
}

/// A generic host candidate bound to one call's arguments: its score, each position's binding, and
/// the polymorphic type variables.
pub(crate) struct GenericBinding {
    pub(crate) score: u32,
    /// Each position's binding, in one allocation.
    pos: Vec<BindPos>,
    /// The positions an argument fills with its own type, a polymorphic slot never counting
    /// (PostgreSQL's `func_select_candidate` "most exact matches").
    pub(crate) exact: usize,
    /// The family-1 type variable (anyelement / anyarray / anyrange / anyenum); `rng` the range
    /// type an anyrange argument bound; `compat` the family-2 common type. `None` when undetermined.
    elem: Option<ResolvedType>,
    rng: Option<ResolvedType>,
    compat: Option<ResolvedType>,
}

/// One position of a [`GenericBinding`].
#[derive(Default)]
struct BindPos {
    /// The type after conversion; `None` for an unknown argument in a polymorphic slot, whose
    /// target the binding decides at adoption.
    target: Option<ResolvedType>,
    /// A registered implicit host cast converting the argument.
    cast: Option<HostCastEntry>,
    /// The argument is unknown-typed for this candidate (a bare NULL or `$N`, a bare string literal
    /// in a polymorphic slot, or any bare literal in the literal retry).
    unknown: bool,
}

/// The most arguments [`bind_generic`] binds over the stack before allocating.
const BIND_STACK_ARGS: usize = 4;

/// A [`GenericBinding`] while [`bind_generic`] binds it, its positions in a caller's buffer: a
/// candidate it rejects allocates nothing.
struct Binder<'p> {
    score: u32,
    pos: &'p mut [BindPos],
    exact: usize,
    elem: Option<ResolvedType>,
    rng: Option<ResolvedType>,
    compat: Option<ResolvedType>,
}

/// Bind generic host function `sig` to the call's arguments (arg-coercion.md §4 extended,
/// extensibility.md §4.2.6): `None` when it is not a candidate — a typed argument no slot conversion
/// admits, or an inconsistent polymorphic binding (PostgreSQL's `check_generic_type_consistency`).
/// When `retry` is set (the bare-string-literal retry, functions.md §9.1), every bare literal is
/// unknown and a typed argument must fill its slot exactly.
#[inline(never)]
pub(crate) fn bind_generic(
    reg: &ExtensionRegistry,
    sig: &GenericSig,
    args: &[GenCallArg],
    retry: bool,
) -> Option<Box<GenericBinding>> {
    let n = args.len();
    // The positions bind over the stack (a heap buffer past BIND_STACK_ARGS arguments), so a
    // candidate they reject allocates nothing; an admitted one's move into one allocation.
    let mut stack: [BindPos; BIND_STACK_ARGS] = Default::default();
    let mut heap: Vec<BindPos> = Vec::new();
    let pos: &mut [BindPos] = if n <= BIND_STACK_ARGS {
        &mut stack[..n]
    } else {
        heap.resize_with(n, BindPos::default);
        &mut heap
    };
    let mut b = Binder {
        score: 0,
        pos,
        exact: 0,
        elem: None,
        rng: None,
        compat: None,
    };
    if !b.bind(reg, sig, args, retry) {
        return None;
    }
    let Binder {
        score,
        exact,
        elem,
        rng,
        compat,
        ..
    } = b;
    let pos = if n <= BIND_STACK_ARGS {
        stack.into_iter().take(n).collect()
    } else {
        heap
    };
    Some(Box::new(GenericBinding {
        score,
        pos,
        exact,
        elem,
        rng,
        compat,
    }))
}

impl Binder<'_> {
    /// [`bind_generic`]'s binding: false when the candidate does not admit the call.
    fn bind(
        &mut self,
        reg: &ExtensionRegistry,
        sig: &GenericSig,
        args: &[GenCallArg],
        retry: bool,
    ) -> bool {
        for (i, a) in args.iter().enumerate() {
            let sl = &sig.slots[i];
            // A bare string literal is text to an "any" slot, as to jed's own concat
            // (functions.md §9.1): unknown only in the literal retry.
            self.pos[i].unknown = matches!(a.src, ArgSource::Unknown)
                || (a.literal && (retry || (sl.polymorphic() && sl.kind != GenSlotKind::Any)));
        }
        // Concrete and family slots, position by position.
        for (i, a) in args.iter().enumerate() {
            let sl = &sig.slots[i];
            if sl.kind == GenSlotKind::Any && !self.pos[i].unknown {
                // "any" takes the argument as it is, at no cost, and never counts as an exact
                // match.
                self.pos[i].target = Some(a.ty.clone());
                continue;
            }
            if sl.polymorphic() {
                continue;
            }
            if self.pos[i].unknown {
                if a.literal && !literal_fits(sl) {
                    return false;
                }
                continue;
            }
            let Some((cost, target, cast, exact)) = slot_conversion(reg, sl, a) else {
                return false;
            };
            if retry && cost != 0 {
                return false;
            }
            self.score += cost;
            self.pos[i].target = Some(target);
            self.pos[i].cast = cast;
            if exact {
                self.exact += 1;
            }
        }
        self.bind_family1(&sig.slots, args) && self.bind_family2(reg, &sig.slots, args, retry)
    }
}

/// Whether a bare string literal may be read as a value of a non-polymorphic slot in the literal
/// retry (functions.md §9.1): a host or non-role built-in type's input, text's, or an array or range
/// slot's input — `'{a,b}'` into `text[]`, `'[1,5)'` into `int8range`, as PostgreSQL coerces an
/// unknown literal to its slot's type (builtin-registration.md §3.1 item 5). A family slot (integer,
/// float) reads none.
fn literal_fits(sl: &GenSlot) -> bool {
    if sl.kind == GenSlotKind::Family {
        return false;
    }
    if sl.ctype.is_some() {
        return true;
    }
    if sl.sig.is_host() {
        return true;
    }
    sig_catalog_slot(&sl.sig).is_some_and(literal_adapts)
}

/// Price a typed argument into a concrete, container or family slot: the cost, the type it takes,
/// the registered implicit host cast converting it, and whether it fills the slot with its own type;
/// `None` when nothing admits it. The costs are arg-coercion.md §3's, as for a built-in family slot
/// (a member type at 0) and a host exact slot (a registered implicit cast at its coercion cost).
fn slot_conversion(
    reg: &ExtensionRegistry,
    sl: &GenSlot,
    a: &GenCallArg,
) -> Option<(u32, ResolvedType, Option<HostCastEntry>, bool)> {
    if sl.kind == GenSlotKind::Family {
        if family_matches(sl.family, &a.ty) {
            return Some((0, a.ty.clone(), None, true));
        }
        if let (ArgSource::Host(s), ResolvedType::Host(h)) = (&a.src, &a.ty)
            && s.is_host()
        {
            let hc = host_slot_cast(reg, h, sl.family)?;
            return Some((hc.cost, hc.target_type(reg), Some(hc.clone()), false));
        }
        let (c, to) = cheapest_coercion(&a.src, |to| {
            arg_family(&resolved_type_of(to)) == Some(sl.family)
        })?;
        return Some((c, resolved_type_of(to), None, false));
    }
    if let Some(ct) = &sl.ctype {
        let ct = fresh_type(reg, ct);
        if a.ty == ct {
            return Some((0, a.ty.clone(), None, true));
        }
        if let Some(hc) = reg.hosts.catalog_cast(&a.ty, &ct, CastContext::Implicit) {
            return Some((hc.cost, ct.clone(), Some(hc.clone()), false));
        }
        // An array whose elements widen implicitly fills an array slot (PostgreSQL's implicit
        // array coercion over the element's implicit cast), at the element conversion's cost.
        if let (ResolvedType::Array(ae), ResolvedType::Array(se)) = (&a.ty, &ct) {
            let st = resolved_to_scalar(ae)?;
            let to = resolved_to_scalar(se)?;
            let (c, _) = cheapest_coercion(&ArgSource::Typed(Some(st)), |t| t == to)?;
            return Some((c, ct.clone(), None, false));
        }
        return None;
    }
    let own = a.src.sig();
    if own.as_ref() == Some(&sl.sig) {
        return Some((0, sig_resolved(reg, &sl.sig), None, true));
    }
    if own.is_none() && matches!(a.src, ArgSource::Typed(None)) {
        // A built-in type with no scalar (json, jsonb, jsonpath) fills its own slot exactly, as in
        // the concrete coercion pass.
        if sig_of_resolved(&a.ty).as_ref() == Some(&sl.sig) {
            return Some((0, sig_resolved(reg, &sl.sig), None, true));
        }
        // A catalog type's value reaches a slot only through a database's implicit catalog cast
        // (builtin-registration.md D12b).
        let to = sig_resolved(reg, &sl.sig);
        let hc = reg.hosts.catalog_cast(&a.ty, &to, CastContext::Implicit)?;
        return Some((hc.cost, to, Some(hc.clone()), false));
    }
    if sl.sig.is_host() || matches!(a.src, ArgSource::Host(_)) {
        let hc = reg.hosts.implicit_cast(own.as_ref()?, &sl.sig)?;
        return Some((hc.cost, sig_resolved(reg, &sl.sig), Some(hc.clone()), false));
    }
    // A built-in with no scalar member (date, timestamp, …) is no coercion target: a value of its
    // class's carrier is not one of its values (builtin-registration.md §3.6 item 5).
    let SigType::Scalar(target) = sl.sig else {
        return None;
    };
    let (c, _) = cheapest_coercion(&a.src, |to| to == target)?;
    Some((c, sig_resolved(reg, &sl.sig), None, false))
}

/// `t` with every host type entry it holds replaced by the registry's current one (a type gains a
/// GiST opclass after the functions over it are registered, host-types.md §7).
pub(crate) fn fresh_type(reg: &ExtensionRegistry, t: &ResolvedType) -> ResolvedType {
    match t {
        ResolvedType::Host(h) => match reg.hosts.host_type(&h.name) {
            Some(e) => ResolvedType::Host(e.clone()),
            None => t.clone(),
        },
        ResolvedType::Array(e) => ResolvedType::Array(Box::new(fresh_type(reg, e))),
        _ => t.clone(),
    }
}

impl GenericBinding {
    /// A reserved registration's binding (its family slots) as the per-position conversions the
    /// coercion pass adopts for it (builtin-registration.md §7 step 6c item 3): the type a typed
    /// argument converts to where it is not its own, and the registered implicit cast converting a
    /// host argument.
    pub(crate) fn reserved_coercions(
        self,
        tys: &[ResolvedType],
    ) -> (Vec<Option<ScalarType>>, Vec<Option<HostCastEntry>>) {
        let targets = (0..tys.len())
            .map(|i| {
                let p = &self.pos[i];
                if p.cast.is_some() || p.unknown {
                    return None;
                }
                match &p.target {
                    Some(t) if *t != tys[i] => resolved_to_scalar(t),
                    _ => None,
                }
            })
            .collect();
        (targets, self.pos.into_iter().map(|p| p.cast).collect())
    }
}

impl Binder<'_> {
    /// Bind the type variable to `t`, or check `t` agrees with its binding.
    fn bind_elem(&mut self, t: &ResolvedType) -> bool {
        match &self.elem {
            None => {
                self.elem = Some(t.clone());
                true
            }
            Some(e) => e == t,
        }
    }

    /// Bind the anyelement / anyarray / anyrange / anyenum type variable (PostgreSQL's
    /// `check_generic_type_consistency`): every typed argument there must agree exactly — an
    /// anyarray argument by its element type, an anyrange one by its subtype — and an anyenum's type
    /// must be an enum. A bare numeric constant in an element slot adapts to the type the others
    /// bound (a literal is an untyped constant, types.md §6), at its arg-coercion cost; with none
    /// bound it binds its own type.
    fn bind_family1(&mut self, slots: &[GenSlot], args: &[GenCallArg]) -> bool {
        let mut is_enum = false;
        for (i, sl) in slots.iter().enumerate() {
            if !sl.family1() || self.pos[i].unknown {
                is_enum = is_enum || sl.kind == GenSlotKind::AnyEnum;
                continue;
            }
            let a = &args[i];
            match sl.kind {
                GenSlotKind::AnyArray => {
                    let ResolvedType::Array(e) = &a.ty else {
                        return false;
                    };
                    if !self.bind_elem(e) {
                        return false;
                    }
                    self.pos[i].target = Some(a.ty.clone());
                }
                GenSlotKind::AnyRange => {
                    let ResolvedType::Range(e) = &a.ty else {
                        return false;
                    };
                    if !self.bind_elem(e) {
                        return false;
                    }
                    if self.rng.as_ref().is_some_and(|r| *r != a.ty) {
                        return false;
                    }
                    self.rng = Some(a.ty.clone());
                    self.pos[i].target = Some(a.ty.clone());
                }
                _ => {
                    // anyelement, anyenum
                    is_enum = is_enum || sl.kind == GenSlotKind::AnyEnum;
                    if a.numeric_literal() {
                        continue; // adapts below, once the typed arguments have bound
                    }
                    if !self.bind_elem(&a.ty) {
                        return false;
                    }
                    self.pos[i].target = Some(a.ty.clone());
                }
            }
        }
        for (i, sl) in slots.iter().enumerate() {
            if !matches!(sl.kind, GenSlotKind::AnyElement | GenSlotKind::AnyEnum)
                || self.pos[i].unknown
                || !args[i].numeric_literal()
            {
                continue;
            }
            let Some(cost) = adapt_literal(&mut self.elem, &args[i]) else {
                return false;
            };
            self.score += cost;
            self.pos[i].target = self.elem.clone();
        }
        !is_enum || !matches!(&self.elem, Some(e) if !matches!(e, ResolvedType::Enum(_)))
    }

    /// Bind the anycompatible type variable to the common type of its typed arguments (an
    /// anycompatiblearray argument by its element type) — jed's common-type rule (`common_type`,
    /// grammar.md §25), PostgreSQL's `select_common_type` over implicit casts when a
    /// host-registered type is among them (host-types.md §5.3) — then fit the bare numeric constants
    /// as `bind_family1` does, widening the common type to one the constant needs (an integer with
    /// 2.5 is decimal). Each position costs the conversion of its argument to the common type. With
    /// every argument unknown the variable stays unbound (text at adoption).
    fn bind_family2(
        &mut self,
        reg: &ExtensionRegistry,
        slots: &[GenSlot],
        args: &[GenCallArg],
        retry: bool,
    ) -> bool {
        let mut types: Vec<ResolvedType> = Vec::new();
        let mut literal_at: Vec<usize> = Vec::new();
        for (i, sl) in slots.iter().enumerate() {
            if !sl.family2() || self.pos[i].unknown {
                continue;
            }
            let a = &args[i];
            if sl.kind == GenSlotKind::AnyCompatibleArray {
                let ResolvedType::Array(e) = &a.ty else {
                    return false;
                };
                types.push((**e).clone());
            } else if a.numeric_literal() {
                literal_at.push(i);
            } else {
                types.push(a.ty.clone());
            }
        }
        let mut common: Option<ResolvedType> = None;
        if !types.is_empty() {
            let Some(c) = compatible_common(reg, &types) else {
                return false;
            };
            common = Some(c);
        }
        for i in literal_at {
            if adapt_literal(&mut common, &args[i]).is_some() {
                continue;
            }
            let Some(c) = common.as_ref().and_then(|c| common_type(c, &args[i].ty)) else {
                return false;
            };
            common = Some(c);
        }
        let Some(common) = common else {
            return true;
        };
        for (i, sl) in slots.iter().enumerate() {
            if !sl.family2() || self.pos[i].unknown {
                continue;
            }
            let a = &args[i];
            let from = match (&a.ty, sl.kind) {
                (ResolvedType::Array(e), GenSlotKind::AnyCompatibleArray) => &**e,
                _ => &a.ty,
            };
            let Some(cost) = compatible_cost(reg, a, from, &common) else {
                return false;
            };
            if retry && cost != 0 {
                return false;
            }
            self.score += cost;
            self.pos[i].target = Some(if sl.kind == GenSlotKind::AnyCompatibleArray {
                ResolvedType::Array(Box::new(common.clone()))
            } else {
                common.clone()
            });
        }
        self.compat = Some(common);
        true
    }
}

/// Fit a bare numeric constant into the type variable `v`: its own type binds an unbound variable;
/// a bound one takes the literal when it is the literal's own type or one of the types the literal
/// adapts to (arg-coercion.md §3's literal and value rows), at that row's cost.
fn adapt_literal(v: &mut Option<ResolvedType>, a: &GenCallArg) -> Option<u32> {
    let Some(t) = v else {
        *v = Some(a.ty.clone());
        return Some(0);
    };
    if *t == a.ty {
        return Some(0);
    }
    let to = resolved_to_scalar(t)?;
    cheapest_coercion(&a.src, |x| x == to).map(|(c, _)| c)
}

/// The common type of `types`: PostgreSQL's `select_common_type` over implicit casts when a
/// host-registered type (or an array of one) is among them, else jed's built-in rule folded left to
/// right. `None` when there is none.
fn compatible_common(reg: &ExtensionRegistry, types: &[ResolvedType]) -> Option<ResolvedType> {
    if host_unify_applies(types, None) {
        return select_host_common_type(reg, types, None, &common_type).ok();
    }
    let mut common = types[0].clone();
    for t in &types[1..] {
        common = common_type(&common, t)?;
    }
    Some(common)
}

/// The cost of converting an argument of type `from` (an anycompatible argument, or an
/// anycompatiblearray argument's element type) to the common type `to`: 0 when equal, the
/// arg-coercion row's cost when one converts it (a literal by its literal rows), the cast's
/// coercion cost through a registered implicit cast, and 0 for the remaining conversions the common-type rule
/// admits (bpchar and text). `None` when nothing converts it.
fn compatible_cost(
    reg: &ExtensionRegistry,
    a: &GenCallArg,
    from: &ResolvedType,
    to: &ResolvedType,
) -> Option<u32> {
    if from == to {
        return Some(0);
    }
    if is_host_registered(from) || is_host_registered(to) {
        return host_implicit_cast(reg, from, to).map(|hc| hc.cost);
    }
    if let (Some(st), Some(tt)) = (resolved_to_scalar(from), resolved_to_scalar(to)) {
        let src = if *from == a.ty {
            a.src.clone()
        } else {
            ArgSource::Typed(Some(st))
        };
        if let Some((c, _)) = cheapest_coercion(&src, |t| t == tt) {
            return Some(c);
        }
    }
    Some(0)
}

/// A host candidate's (category, preferred) pair per slot for the unknown-position narrowing
/// (host-types.md §6.2, PostgreSQL's `func_select_candidate`): a concrete type's own pair, a family
/// slot its parameter type's, an array or range slot its category (`A`, `R`), and a polymorphic slot
/// PostgreSQL's pseudo-type category `P`.
pub(crate) fn slot_pairs(reg: &ExtensionRegistry, slots: &[GenSlot]) -> Vec<(u8, bool)> {
    slots
        .iter()
        .map(|sl| {
            if sl.polymorphic() {
                (b'P', false)
            } else if sl.kind == GenSlotKind::Family {
                family_param_type(sl.family).map_or((b'U', false), |t| type_category(&t))
            } else if let Some(ct) = &sl.ctype {
                type_category(ct)
            } else {
                sig_category(reg, &sl.sig)
            }
        })
        .collect()
}

// ---- adoption: the chosen candidate's conversions and result ---------------------------------------

/// A chosen generic candidate's per-call types (extensibility.md §4.2.6): the types its arguments
/// convert to (the placeholder where a value is not converted) and the result type its rule decided,
/// against which the kernel's result is checked. Carried on the call node.
#[derive(Clone, PartialEq, Eq)]
pub(crate) struct GenericCall {
    pub(crate) args: Vec<SigType>,
    /// Each argument's type after conversion, as the kernel receives it (its context's
    /// `arg_type`, extensibility.md §4.2.8).
    pub(crate) ctys: Vec<ResolvedType>,
    pub(crate) result: ResolvedType,
}

/// Apply the chosen generic candidate's binding to the call (PostgreSQL's
/// `enforce_generic_type_consistency`): settle an undetermined type variable (anycompatible takes
/// text; anyelement and its family are 42804), convert or re-resolve each argument into its target
/// (a registered implicit cast, an array's element conversion, a numeric constant re-resolved in its
/// type, an unknown argument adopting the type its slot binds), and return the argument types after
/// conversion and the per-call types and result.
#[inline(never)]
#[allow(clippy::too_many_arguments)]
pub(crate) fn adopt_generic(
    scope: &Scope,
    name: &str,
    exprs: &[Expr],
    sig: &GenericSig,
    mut b: Box<GenericBinding>,
    args: &[GenCallArg],
    rargs: &mut [RExpr],
    tys: &[ResolvedType],
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(Vec<ResolvedType>, GenericCall)> {
    let reg = host_registry(scope);
    let has_family1 = sig.slots.iter().any(GenSlot::family1);
    let has_family2 = sig.slots.iter().any(GenSlot::family2);
    if has_family1 && b.elem.is_none() {
        return Err(EngineError::new(
            SqlState::DatatypeMismatch,
            "could not determine polymorphic type because input has type unknown",
        ));
    }
    if has_family2 && b.compat.is_none() {
        b.compat = Some(ResolvedType::Text);
    }
    let mut ctys = tys.to_vec();
    for (i, sl) in sig.slots.iter().enumerate() {
        let a = &args[i];
        let target = match b.pos[i].target.take() {
            Some(t) => t,
            // An unknown argument in a polymorphic slot: the type its slot binds.
            None => match sl.kind {
                GenSlotKind::AnyElement | GenSlotKind::AnyEnum => {
                    b.elem.clone().expect("bound above")
                }
                GenSlotKind::AnyArray => array_of_type(b.elem.as_ref().expect("bound above"))?,
                GenSlotKind::AnyRange => b.rng.clone().ok_or_else(|| {
                    EngineError::new(
                        SqlState::DatatypeMismatch,
                        "could not determine polymorphic type anyrange because input has type unknown",
                    )
                })?,
                GenSlotKind::AnyCompatible => b.compat.clone().expect("settled above"),
                GenSlotKind::AnyCompatibleArray => {
                    array_of_type(b.compat.as_ref().expect("settled above"))?
                }
                // An unknown argument in an "any" slot: a bare NULL (or string literal, in the
                // literal retry) is text, as jed's own concat reads one; a bare $N stays
                // undetermined, 42P18 when the statement's parameter types are settled, as
                // PostgreSQL leaves it.
                GenSlotKind::Any => {
                    if matches!(exprs[i], Expr::Param(..)) {
                        continue;
                    }
                    ResolvedType::Text
                }
                // An unknown argument in a concrete or family slot takes the slot's type, a family
                // its parameter type (functions.md §9.1).
                GenSlotKind::Family => {
                    family_param_type(sl.family).expect("a family slot")
                }
                GenSlotKind::Exact => match &sl.ctype {
                    Some(ct) => fresh_type(reg, ct),
                    None => sig_resolved(reg, &sl.sig),
                },
            },
        };
        if b.pos[i].unknown {
            ctys[i] = adopt_unknown_to(
                scope,
                &exprs[i],
                a.literal,
                &target,
                &mut rargs[i],
                agg,
                params,
            )?;
            continue;
        }
        let cast = &b.pos[i].cast;
        if cast.is_none()
            && a.numeric_literal()
            && a.ty != target
            && target != ResolvedType::Decimal
        {
            // A bare numeric constant is re-resolved in its target type (literal adaptation).
            let Some(st) = resolved_to_scalar(&target) else {
                return Err(no_func_overload(name));
            };
            let (r, t) = resolve(scope, &exprs[i], Some(st), agg, params)?;
            rargs[i] = r;
            ctys[i] = t;
            continue;
        }
        // A bare literal converted or taken as written is first its own constant
        // (resolve_matched_args held it unresolved).
        materialize_literal(exprs, rargs, i);
        if let Some(hc) = cast {
            let arg = std::mem::replace(&mut rargs[i], RExpr::ConstNull);
            rargs[i] = host_cast_node(reg, hc, arg);
            ctys[i] = hc.target_type(reg);
            note_host_call(params, reg, hc.func);
        } else if a.ty == target {
            ctys[i] = target;
        } else if a.ty == ResolvedType::Bpchar && target == ResolvedType::Text {
            // bpchar → text strips the trailing spaces (bpchar.md §7), as a common type's
            // conversion.
            let arg = std::mem::replace(&mut rargs[i], RExpr::ConstNull);
            rargs[i] = bpchar_to_text(arg);
            ctys[i] = target;
        } else if matches!(
            (&a.ty, &target),
            (ResolvedType::Array(_), ResolvedType::Array(_))
        ) || is_host_registered(&a.ty)
            || is_host_registered(&target)
        {
            // An array's elements convert to the target's element type: a registered implicit cast
            // per element (a host element), or the built-in element conversion, which charges
            // nothing; a host value through its registered implicit cast.
            convert_to_common(reg, &mut rargs[i], &a.ty, &target);
            ctys[i] = target;
        } else {
            // A value converting inside the call (an integer to a wider integer or to decimal, an
            // f32 to f64), as a concrete host slot converts it (arg-coercion.md §4 "Adoption").
            ctys[i] = target;
        }
    }
    let sigs = ctys
        .iter()
        .map(|t| match sig_of_resolved(t) {
            Some(s) if *t != ResolvedType::Null => s,
            _ => no_sig(),
        })
        .collect();
    let result = generic_result(reg, name, sig, &b, &ctys)?;
    Ok((
        ctys.clone(),
        GenericCall {
            args: sigs,
            ctys,
            result,
        },
    ))
}

/// The array type over element type `t`. An array has no array type of its own (an array value
/// carries its dimensions), so an array element is PostgreSQL's 42704.
pub(crate) fn array_of_type(t: &ResolvedType) -> Result<ResolvedType> {
    if matches!(t, ResolvedType::Array(_)) {
        return Err(EngineError::new(
            SqlState::UndefinedObject,
            format!("could not find array type for data type {}", t.type_name()),
        ));
    }
    Ok(ResolvedType::Array(Box::new(t.clone())))
}

/// The result type generic function `func`'s rule decides for a call whose arguments converted to
/// `ctys`.
fn generic_result(
    reg: &ExtensionRegistry,
    func: &str,
    sig: &GenericSig,
    b: &GenericBinding,
    ctys: &[ResolvedType],
) -> Result<ResolvedType> {
    let unknown = || {
        EngineError::new(
            SqlState::DatatypeMismatch,
            "could not determine polymorphic type because input has type unknown",
        )
    };
    if let Some(k) = sig.aggregate_kernel
        && !k.result.polymorphic.is_empty()
    {
        // An engine aggregate kernel's polymorphic result is the kernel's over the call's first
        // argument (array_agg stacks an array argument one dimension deeper, as PostgreSQL's
        // array_agg(anyarray) does).
        let t = ctys.first().unwrap_or(&ResolvedType::Null);
        return Ok(AggregateKernel::new(k).bind(t).1);
    }
    match &sig.rule {
        GenResultRule::Fixed(sl) => Ok(match &sl.ctype {
            Some(ct) => fresh_type(reg, ct),
            None => sig_resolved(reg, &sl.sig),
        }),
        GenResultRule::SameAs(i) => Ok(ctys[*i].clone()),
        GenResultRule::Promoted => {
            let mut common: Option<ResolvedType> = None;
            for (i, sl) in sig.slots.iter().enumerate() {
                if sl.kind != GenSlotKind::Family {
                    continue;
                }
                common = Some(match common {
                    None => ctys[i].clone(),
                    Some(c) => common_type(&c, &ctys[i]).ok_or_else(|| {
                        EngineError::new(
                            SqlState::DatatypeMismatch,
                            format!(
                                "host function {func}: its family arguments have no common type"
                            ),
                        )
                    })?,
                });
            }
            common.ok_or_else(unknown)
        }
        GenResultRule::Poly(k) => match k {
            GenSlotKind::AnyElement | GenSlotKind::AnyEnum => b.elem.clone().ok_or_else(unknown),
            GenSlotKind::AnyArray => array_of_type(b.elem.as_ref().ok_or_else(unknown)?),
            GenSlotKind::AnyRange => b.rng.clone().ok_or_else(unknown),
            GenSlotKind::AnyCompatible => b.compat.clone().ok_or_else(unknown),
            _ => array_of_type(b.compat.as_ref().ok_or_else(unknown)?),
        },
    }
}

/// The result type of a generic function matched in the exact step: one whose argument slots are
/// all concrete scalars, so its rule is a fixed (container) type or the type of one of them.
pub(crate) fn exact_generic_result(reg: &ExtensionRegistry, f: &HostFunction) -> ResolvedType {
    let g = f.generic.as_ref().expect("a generic function");
    match &g.rule {
        GenResultRule::SameAs(i) => sig_resolved(reg, &f.arg_types[*i]),
        GenResultRule::Fixed(sl) => match &sl.ctype {
            Some(ct) => fresh_type(reg, ct),
            None => sig_resolved(reg, &sl.sig),
        },
        // Unreachable: a promoted or polymorphic rule needs a family or polymorphic slot.
        _ => ResolvedType::Null,
    }
}

/// Type an unknown-typed argument as `t` (functions.md §9.1, PostgreSQL's polymorphic unknown rule):
/// a bare string literal (`literal`) is read by `t`'s input — a scalar's, a host type's, an array's,
/// a range's or an enum's — a bare `$N` records the type, and a bare NULL becomes the NULL of `t`. A
/// literal no input reads (an anonymous record) is 42804.
pub(crate) fn adopt_unknown_to(
    scope: &Scope,
    arg: &Expr,
    literal: bool,
    t: &ResolvedType,
    r: &mut RExpr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<ResolvedType> {
    if literal {
        if let Some(st) = scalar_of_resolved(t) {
            let (node, rt) = resolve(scope, arg, Some(st), agg, params)?;
            *r = node;
            return Ok(rt);
        }
        let Expr::Literal(Literal::Text(s), pos) = arg else {
            unreachable!("a literal argument is a bare string literal")
        };
        let Some((node, rt)) = adapt_string_literal_to_container(scope, s, *pos, t, params)? else {
            return Err(EngineError::new(
                SqlState::DatatypeMismatch,
                format!("cannot read an untyped literal as type {}", t.type_name()),
            ));
        };
        *r = node;
        return Ok(rt);
    }
    let ct = match t {
        ResolvedType::Host(h) => ColType::Host(HostUse::of(h.clone())),
        _ => {
            if let Some(st) = scalar_of_resolved(t) {
                ColType::of_scalar(st)
            } else if let Some(c) = container_param_type(scope, t) {
                c
            } else {
                if let Expr::Param(n, _) = arg {
                    return Err(EngineError::new(
                        SqlState::IndeterminateDatatype,
                        format!("could not determine data type of parameter ${n}"),
                    ));
                }
                return Ok(t.clone());
            }
        }
    };
    if !matches!(arg, Expr::Param(..)) {
        return Ok(t.clone());
    }
    adopt_unknown_arg(scope, arg, ct, r, params)
}

/// The built-in scalar of a resolved type, the json types included; `None` for a host-registered
/// type, a container, an enum or NULL.
pub(crate) fn scalar_of_resolved(t: &ResolvedType) -> Option<ScalarType> {
    resolved_to_scalar(t)
}

/// The call node of generic host function `id` (extensibility.md §4.2.6) for one call: `call`
/// holds the per-call types its arguments convert to and the type its rule decided, which the
/// kernel's result is checked against.
pub(crate) fn generic_host_call_node(
    registry: &ExtensionRegistry,
    id: usize,
    label: &str,
    args: Vec<RExpr>,
    call: GenericCall,
    role: HostCallRole,
) -> (RExpr, ResolvedType) {
    let f = registry.function(id);
    if f.ekernel.is_some() {
        // A generic function naming an engine kernel (family slots, builtin-registration.md §7
        // step 6c item 3) is the built-in node running the kernel at the call's types.
        return generic_engine_kernel_node(registry, id, label, args, call, role);
    }
    let result = call.result.clone();
    // The call's types as its kernel reads them (extensibility.md §4.2.8), described once here.
    let info = HostCallInfo {
        types: std::sync::Arc::new(HostCallTypes::of(&call.ctys, &result)),
        variadic: false,
        prep: None,
    };
    (
        RExpr::HostFunc {
            id,
            name: label.into(),
            args,
            result: sig_of_resolved(&result).unwrap_or_else(no_sig),
            op: (role == HostCallRole::Operator).then(|| host_operator_entry(registry, label, id)),
            volatile: f.volatility == crate::extension::Volatility::Volatile,
            cost: f.cost,
            trap: host_trap_class(f),
            strict: f.strict || role == HostCallRole::Cast,
            cast: role == HostCallRole::Cast,
            coll: None,
            generic: Some(Box::new(call)),
            call_sigs: None,
            info: Some(Box::new(info)),
            def: f
                .def
                .as_ref()
                .map(|_| std::sync::Arc::clone(registry.function_arc(id))),
        },
        result,
    )
}

// ---- the checked result of a generic call ----------------------------------------------------------

/// Check a generic call's kernel result against the type its rule decided for the call
/// (extensibility.md §4.2 "A checked result"), recursively through an array's elements, a range's
/// bounds and a composite's fields: a value of another kind is 22000, an integer outside its width
/// 22003, a json or jsonpath text is read through its type's input, a host value is bound to its
/// type's entry and an enum label to its type's. NULL is always valid.
pub(crate) fn check_generic_result(
    f: &HostFunction,
    out: Value,
    t: &ResolvedType,
) -> Result<Value> {
    match check_value_of(out, t)? {
        Some(v) => Ok(v),
        None => Err(EngineError::new(
            SqlState::DataException,
            format!(
                "host function {} returned a value not matching its result type {}",
                f.name,
                t.type_name()
            ),
        )),
    }
}

/// [`check_generic_result`]'s walk: the value to keep (rewritten when the check rebinds it: a host
/// value bound, an enum label made its type's, a jsonpath canonicalized, or a container holding
/// one), or `None` for a value not of type `t`.
pub(crate) fn check_value_of(v: Value, t: &ResolvedType) -> Result<Option<Value>> {
    if matches!(v, Value::Null) {
        return Ok(Some(v));
    }
    match t {
        ResolvedType::Array(et) => {
            let Value::Array(a) = v else {
                return Ok(None);
            };
            a.check_shape()?;
            let mut elements = Vec::with_capacity(a.elements.len());
            for el in a.elements {
                match check_value_of(el, et)? {
                    Some(c) => elements.push(c),
                    None => return Ok(None),
                }
            }
            Ok(Some(Value::Array(ArrayVal {
                dims: a.dims,
                lbounds: a.lbounds,
                elements,
            })))
        }
        ResolvedType::Range(et) => {
            let Value::Range(r) = v else {
                return Ok(None);
            };
            // A range's bounds are of a built-in subtype, which no check rewrites.
            for bound in [&r.lower, &r.upper].into_iter().flatten() {
                if check_value_of((**bound).clone(), et)?.is_none() {
                    return Ok(None);
                }
            }
            Ok(Some(Value::Range(r)))
        }
        ResolvedType::Composite(ct) => {
            let Value::Composite(fields) = v else {
                return Ok(None);
            };
            if fields.len() != ct.fields.len() {
                return Ok(None);
            }
            let mut out = Vec::with_capacity(fields.len());
            for (f, (_, ft)) in fields.into_iter().zip(&ct.fields) {
                match check_value_of(f, ft)? {
                    Some(c) => out.push(c),
                    None => return Ok(None),
                }
            }
            Ok(Some(Value::Composite(out)))
        }
        ResolvedType::Enum(et) => {
            let Value::Enum(e) = v else {
                return Ok(None);
            };
            Ok(et.by_label(&e.label).map(|l| Value::Enum(l.clone())))
        }
        ResolvedType::Host(h) if !h.preloaded() => {
            if !matches!(&v, Value::Host(hv) if hv.type_name() == h.name) {
                return Ok(None);
            }
            crate::host_type::bind_host(v, h).map(Some)
        }
        _ => {
            let Some(sig) = sig_of_resolved(t) else {
                return Ok(None);
            };
            if !crate::extension::value_matches_result(&v, &sig) {
                return Ok(None);
            }
            if let (Value::Int(x), SigType::Scalar(st)) = (&v, &sig)
                && !st.in_range(*x)
            {
                return Err(overflow(*st));
            }
            read_host_json_value(v, None).map(Some)
        }
    }
}
