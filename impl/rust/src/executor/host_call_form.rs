//! A host function's call notation (spec/design/builtin-registration.md §3.1 item 4;
//! extensibility.md §4.2.7): named parameters, defaults for trailing parameters, and a VARIADIC last
//! parameter, with PostgreSQL's rules. A call is matched against each function of its name as
//! PostgreSQL's `FuncnameGetCandidates` expands a `pg_proc` row: the function becomes a CALL FORM —
//! its parameter slots in the call's argument order, a spread variadic parameter repeated once per
//! trailing argument as its element slot, the parameters the call omits left to their defaults — and
//! the forms are scored with the built-in rows by the argument-coercion pass exactly as plain host
//! functions are (arg-coercion.md §4). The chosen form is then laid back out in declared parameter
//! order ([`finish_host_call`]): the defaults as constants, the spread arguments collected into an
//! array. Mirrors impl/go/host_call_form.go.

use super::*;
use crate::extension::{ExtensionRegistry, HostFunction};
use crate::host_type::{HostOperatorEntry, HostTypeRegistry};

/// A host function's parameter slots in declared order: its generic slots, or one exact slot per
/// concrete argument type.
pub(crate) fn signature_slots(f: &HostFunction) -> Cow<'_, [GenSlot]> {
    match &f.generic {
        Some(g) => Cow::Borrowed(g.slots.as_slice()),
        None => Cow::Owned(f.arg_types.iter().cloned().map(GenSlot::exact).collect()),
    }
}

/// The type a concrete (exact or container) slot names, over the host registry being built.
pub(crate) fn slot_type(hosts: &HostTypeRegistry, sl: &GenSlot) -> ResolvedType {
    match &sl.ctype {
        Some(t) => t.clone(),
        None => hosts_resolved(hosts, &sl.sig),
    }
}

/// Validate a host function's parameter names, defaults and VARIADIC marking at registration
/// (`register_function`), as PostgreSQL's CREATE FUNCTION does: `42P13` for a name count that is not
/// the parameter count, a name used twice, more defaults than parameters, or a VARIADIC parameter
/// that is no array (or no parameter at all); `0A000` for a default of a family or polymorphic
/// parameter; `42804` for a default that is no value of its parameter's type. Records the variadic
/// parameter's element slot and the defaults as checked.
pub(crate) fn resolve_call_notation(hosts: &HostTypeRegistry, f: &mut HostFunction) -> Result<()> {
    let name = f.name.clone();
    let invalid = |msg: String| {
        EngineError::new(
            SqlState::InvalidFunctionDefinition,
            format!("host function {name}: {msg}"),
        )
    };
    let slots: Vec<GenSlot> = signature_slots(f).into_owned();
    let arity = slots.len();
    if let Some(names) = &f.param_names {
        if names.len() != arity {
            return Err(invalid(format!(
                "{} parameter names for {arity} parameters",
                names.len()
            )));
        }
        for (i, n) in names.iter().enumerate() {
            if n.is_empty() {
                continue;
            }
            if names[..i].contains(n) {
                return Err(invalid(format!(
                    "parameter name \"{n}\" used more than once"
                )));
            }
        }
    }
    if f.variadic {
        if arity == 0 {
            return Err(invalid("a VARIADIC function needs a parameter".to_string()));
        }
        let last = &slots[arity - 1];
        let elem = match (last.kind, &last.ctype) {
            (GenSlotKind::AnyArray, _) => GenSlot::of_kind(GenSlotKind::AnyElement),
            (GenSlotKind::AnyCompatibleArray, _) => GenSlot::of_kind(GenSlotKind::AnyCompatible),
            (GenSlotKind::Any, _) => {
                // VARIADIC "any": each spread argument is its own argument, of its own type
                // (extensibility.md §4.2.8).
                if let Some(g) = &f.generic
                    && matches!(g.rule, GenResultRule::SameAs(p) if p == arity - 1)
                {
                    return Err(invalid(
                        "same_as_input cannot name a VARIADIC \"any\" parameter".to_string(),
                    ));
                }
                f.variadic_any = true;
                GenSlot::of_kind(GenSlotKind::Any)
            }
            (GenSlotKind::Exact, Some(ResolvedType::Array(e))) => match sig_of_resolved(e) {
                Some(sig) => GenSlot::exact(sig),
                None => GenSlot {
                    ctype: Some((**e).clone()),
                    ..GenSlot::of_kind(GenSlotKind::Exact)
                },
            },
            _ => return Err(invalid("VARIADIC parameter must be an array".to_string())),
        };
        f.var_elem = Some(elem);
    }
    if f.defaults.len() > arity {
        return Err(invalid(format!(
            "{} defaults for {arity} parameters",
            f.defaults.len()
        )));
    }
    let first = arity - f.defaults.len();
    let mut checked = Vec::with_capacity(f.defaults.len());
    for (i, v) in f.defaults.iter().enumerate() {
        let p = first + i;
        let sl = &slots[p];
        if sl.polymorphic() || sl.kind == GenSlotKind::Family {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!(
                    "host function {name}: a default for parameter {} of type {} is not supported (a call decides its type)",
                    p + 1,
                    sl.name()
                ),
            ));
        }
        let Some(c) = check_value_of(v.clone(), &slot_type(hosts, sl))? else {
            return Err(EngineError::new(
                SqlState::DatatypeMismatch,
                format!(
                    "host function {name}: the default for parameter {} is not a value of type {}",
                    p + 1,
                    sl.name()
                ),
            ));
        };
        checked.push(c);
    }
    f.defaults = checked;
    Ok(())
}

/// The default of parameter `p` of host function `f`, bound to the frozen registry's entry of its
/// parameter's type (a host type's entry is replaced when it gains a GiST opclass after the
/// function's registration).
fn default_value(reg: &ExtensionRegistry, f: &HostFunction, p: usize) -> Value {
    let slots = signature_slots(f);
    let sl = &slots[p];
    let first = slots.len() - f.defaults.len();
    let v = f.defaults[p - first].clone();
    let t = match &sl.ctype {
        Some(ct) => fresh_type(reg, ct),
        None => sig_resolved(reg, &sl.sig),
    };
    match check_value_of(v.clone(), &t) {
        Ok(Some(c)) => c,
        _ => v,
    }
}

/// One host function matched to a call's notation (PostgreSQL's expanded candidate): its slots in
/// the call's argument order, how the call's arguments reach its parameters, and how many parameters
/// take their defaults.
#[derive(Clone)]
pub(crate) struct HostCallForm<'a> {
    pub(crate) id: usize,
    /// The concrete slot of each call argument (the placeholder [`no_sig`] where the slot is
    /// generic, and everywhere for a spread variadic form, which is never matched exactly).
    pub(crate) arg_types: Cow<'a, [SigType]>,
    /// A generic function's signature with its slots and result rule in call order; `None` for a
    /// concrete one.
    pub(crate) generic: Option<Cow<'a, GenericSig>>,
    /// The parameter of each call argument, `None` when the k-th argument is the k-th parameter.
    params: Option<Vec<usize>>,
    /// The trailing arguments a spread variadic parameter collects (0: not spread).
    pub(crate) nvargs: usize,
    /// The parameters left to their defaults.
    ndargs: usize,
    /// The form stands for two functions whose forms the call cannot tell apart (PostgreSQL's
    /// oid-0 candidate): selecting it is 42725.
    ambiguous: bool,
    /// The call passes the variadic parameter as one array with the VARIADIC keyword
    /// (`HostContext::variadic`, extensibility.md §4.2.8).
    pub(crate) keyword: bool,
    /// The form's function's tier (builtin-registration.md D1): its component's place, or
    /// [`FILE_TIER`](crate::extension::FILE_TIER) for a database's function definition
    /// (executor/funcdef.rs); for an operator's form, the operator's own component.
    pub(crate) tier: usize,
    /// A reserved function's registration (`ReservedTier::function_forms`), whose `id` indexes the
    /// reserved tier's registrations rather than the host registry's; `None` for a host function.
    pub(crate) entry: Option<&'a HostFunction>,
}

impl HostCallForm<'static> {
    /// The form of reserved function `f`, registration `id` of the reserved tier: its arguments as
    /// declared, of the reserved tier (builtin-registration.md §7 step 6c item 3, D1).
    pub(crate) fn reserved(id: usize, f: &'static HostFunction) -> HostCallForm<'static> {
        HostCallForm {
            id,
            arg_types: Cow::Borrowed(f.arg_types.as_slice()),
            generic: f.generic.as_deref().map(Cow::Borrowed),
            params: None,
            nvargs: 0,
            ndargs: 0,
            ambiguous: false,
            keyword: false,
            tier: crate::extension::RESERVED_TIER,
            entry: Some(f),
        }
    }
}

impl<'a> HostCallForm<'a> {
    /// A form that passes the call's arguments to the parameters as written.
    pub(crate) fn identity(&self) -> bool {
        self.params.is_none() && self.nvargs == 0 && self.ndargs == 0
    }

    /// The parameter call argument `k` reaches.
    pub(crate) fn param_of(&self, k: usize) -> usize {
        match &self.params {
            Some(p) => p[k],
            None => k,
        }
    }

    /// A generic function's result rule over the form's call-order slots: same_as_input names the
    /// argument the parameter became, or, for a parameter the call omits, the parameter's declared
    /// type (a default's parameter is concrete), and for the spread variadic parameter its array
    /// slot.
    fn call_rule(&self, g: &GenericSig, nargs: usize) -> GenResultRule {
        let GenResultRule::SameAs(p) = g.rule else {
            return g.rule.clone();
        };
        let arity = g.slots.len();
        if self.nvargs > 0 && p == arity - 1 {
            let sl = &g.slots[p];
            if sl.polymorphic() {
                return GenResultRule::Poly(sl.kind);
            }
            return GenResultRule::Fixed(sl.clone());
        }
        for k in 0..nargs {
            if self.param_of(k) == p {
                return GenResultRule::SameAs(k);
            }
        }
        GenResultRule::Fixed(g.slots[p].clone())
    }

    /// The form's call-order slots spelled out, which two forms the call cannot tell apart share.
    fn key(&self) -> String {
        let mut b = String::new();
        match &self.generic {
            Some(g) => {
                for sl in &g.slots {
                    b.push_str(&sl.name());
                    b.push(',');
                }
            }
            None => {
                for t in self.arg_types.iter() {
                    b.push_str(&t.canonical_name());
                    b.push(',');
                }
            }
        }
        b
    }
}

/// The forms of host operators `ops`, their functions matched by position alone, each of its
/// operator's tier (builtin-registration.md D1: the operator's own component, not its function's).
pub(crate) fn operator_forms<'a>(
    reg: &'a ExtensionRegistry,
    ops: impl Iterator<Item = &'a HostOperatorEntry>,
) -> Vec<HostCallForm<'a>> {
    ops.map(|o| {
        let id = o.func;
        let f = reg.function(id);
        HostCallForm {
            id,
            arg_types: Cow::Borrowed(f.arg_types.as_slice()),
            generic: f.generic.as_deref().map(Cow::Borrowed),
            params: None,
            nvargs: 0,
            ndargs: 0,
            ambiguous: false,
            keyword: false,
            tier: o.tier(),
            entry: None,
        }
    })
    .collect()
}

/// Whether `forms` are of more than one tier (builtin-registration.md D1), which the matchers then
/// rank; when not, they skip the partition.
pub(crate) fn forms_tiered(forms: &[HostCallForm]) -> bool {
    forms
        .split_first()
        .is_some_and(|(f, rest)| rest.iter().any(|g| g.tier != f.tier))
}

/// `0 … forms.len()-1`, the candidate ids the matchers take over forms.
pub(crate) fn form_indexes(forms: &[HostCallForm]) -> Vec<usize> {
    (0..forms.len()).collect()
}

/// The name of call argument `k`, `None` when it is positional.
fn name_at(names: Option<&[Option<String>]>, k: usize) -> Option<&str> {
    names.and_then(|n| n.get(k)).and_then(|n| n.as_deref())
}

/// Whether a call has a named argument.
pub(crate) fn named_call(names: Option<&[Option<String>]>) -> bool {
    names.is_some_and(|n| n.iter().any(Option::is_some))
}

/// The forms in which the host functions of `name` can take a call of `nargs` arguments (`names`
/// each argument's name, `None` when positional; `variadic_kw` the VARIADIC keyword on the last), in
/// registration order — PostgreSQL's `FuncnameGetCandidates`. Positionally, a function takes its
/// parameter count, fewer down to its defaults, or (variadic, without the keyword) its count or
/// more, the trailing arguments spreading into its variadic parameter; with the keyword, only a
/// variadic function of exactly that count, passed the array. In named notation a non-variadic
/// function with parameter names takes the call when every name is one of its parameters not filled
/// by a positional argument and every parameter left unfilled has a default. Two forms whose
/// call-order slots are the same are one ambiguous form, except that a function taking the arguments
/// as declared masks a variadic one's spread (PostgreSQL prefers the non-variadic).
pub(crate) fn call_forms<'a>(
    reg: &'a ExtensionRegistry,
    name: &str,
    nargs: usize,
    names: Option<&[Option<String>]>,
    variadic_kw: bool,
) -> Vec<HostCallForm<'a>> {
    call_forms_of(reg, name, nargs, names, variadic_kw, FuncKind::Scalar)
}

/// [`call_forms`] over the functions of the name of one kind (builtin-registration.md D10): the
/// scalar ones, the set-returning ones (host_srf.rs) or the window functions (host_window.rs).
pub(crate) fn call_forms_of<'a>(
    reg: &'a ExtensionRegistry,
    name: &str,
    nargs: usize,
    names: Option<&[Option<String>]>,
    variadic_kw: bool,
    kind: FuncKind,
) -> Vec<HostCallForm<'a>> {
    let named = named_call(names);
    let mut out: Vec<HostCallForm<'a>> = Vec::new();
    for &id in reg.functions_named(name) {
        let f = reg.function(id);
        if f.func_kind() != kind {
            continue;
        }
        if let Some(mut form) = call_form(f, id, nargs, names, named, variadic_kw) {
            form.tier = reg.function_tier(id);
            add_call_form(&mut out, form);
        }
    }
    out
}

/// [`call_forms`] for one function: its form for the call, `None` when it cannot take it.
pub(crate) fn call_form<'a>(
    f: &'a HostFunction,
    id: usize,
    nargs: usize,
    names: Option<&[Option<String>]>,
    named: bool,
    variadic_kw: bool,
) -> Option<HostCallForm<'a>> {
    let arity = f.arg_types.len();
    let mut form = HostCallForm {
        id,
        arg_types: Cow::Borrowed(f.arg_types.as_slice()),
        generic: f.generic.as_deref().map(Cow::Borrowed),
        params: None,
        nvargs: 0,
        ndargs: 0,
        ambiguous: false,
        keyword: variadic_kw,
        tier: 0,
        entry: None,
    };
    // The form's slots in call order; `None` for an identity form (the declared slots).
    let eff: Option<Vec<GenSlot>> = if named {
        let pnames = f.param_names.as_ref()?;
        if f.variadic || nargs > arity || nargs + f.defaults.len() < arity {
            return None;
        }
        let mut given = vec![false; arity];
        let mut params = Vec::with_capacity(nargs);
        for k in 0..nargs {
            let Some(n) = name_at(names, k) else {
                params.push(k);
                given[k] = true;
                continue;
            };
            let p = pnames.iter().position(|pn| !pn.is_empty() && pn == n)?;
            if given[p] {
                return None;
            }
            params.push(p);
            given[p] = true;
        }
        let first_default = arity - f.defaults.len();
        for (p, g) in given.iter().enumerate() {
            if *g {
                continue;
            }
            if p < first_default {
                return None;
            }
            form.ndargs += 1;
        }
        let slots = signature_slots(f);
        let eff = params.iter().map(|&p| slots[p].clone()).collect();
        form.params = Some(params);
        Some(eff)
    } else if variadic_kw {
        if !f.variadic || nargs != arity {
            return None;
        }
        None
    } else if f.variadic && nargs >= arity {
        form.nvargs = nargs - arity + 1;
        let slots = signature_slots(f);
        let elem = f
            .var_elem
            .as_ref()
            .expect("a variadic function's element slot");
        let mut eff: Vec<GenSlot> = Vec::with_capacity(nargs);
        eff.extend(slots[..arity - 1].iter().cloned());
        for _ in arity - 1..nargs {
            eff.push(elem.clone());
        }
        Some(eff)
    } else if nargs < arity && nargs + f.defaults.len() >= arity {
        form.ndargs = arity - nargs;
        Some(signature_slots(f)[..nargs].to_vec())
    } else if nargs == arity {
        None
    } else {
        return None;
    };
    let Some(eff) = eff else {
        return Some(form);
    };
    form.arg_types = Cow::Owned(
        eff.iter()
            .map(|sl| {
                if sl.concrete_scalar() && form.nvargs == 0 {
                    sl.sig.clone()
                } else {
                    no_sig()
                }
            })
            .collect(),
    );
    form.generic = match f.generic.as_deref() {
        None => None,
        Some(g) => {
            let rule = form.call_rule(g, eff.len());
            Some(Cow::Owned(GenericSig {
                slots: eff,
                rule,
                aggregate_kernel: g.aggregate_kernel,
            }))
        }
    };
    Some(form)
}

/// Append `form` to `forms`, or, when an earlier form has the same call-order slots, keep the one
/// that passes the call as declared over a variadic spread, or else mark the earlier form ambiguous
/// and drop `form` (PostgreSQL's `FuncnameGetCandidates`).
pub(crate) fn add_call_form<'a>(forms: &mut Vec<HostCallForm<'a>>, form: HostCallForm<'a>) {
    let key = form.key();
    for earlier in forms.iter_mut() {
        if earlier.key() != key {
            continue;
        }
        if form.tier > earlier.tier {
            // a later component's form (a database's definition included) is masked by an earlier
            // one's it cannot be told apart from (builtin-registration.md D1, D12 item 4)
        } else if form.tier < earlier.tier {
            *earlier = form;
        } else if form.nvargs > 0 && earlier.nvargs == 0 {
            // the earlier non-variadic form masks the spread
        } else if form.nvargs == 0 && earlier.nvargs > 0 {
            *earlier = form;
        } else {
            earlier.ambiguous = true;
        }
        return;
    }
    forms.push(form);
}

/// Reject a named call's notation errors before any function is matched, as PostgreSQL's parser
/// does: 42601 for a positional argument after a named one (a VARIADIC argument included) or a
/// name used twice.
pub(crate) fn check_named_call(names: Option<&[Option<String>]>, variadic: bool) -> Result<()> {
    let Some(names) = names else {
        return Ok(());
    };
    let positional_after_named = || {
        EngineError::new(
            SqlState::SyntaxError,
            "positional argument cannot follow named argument",
        )
    };
    let mut seen = false;
    for (k, n) in names.iter().enumerate() {
        let Some(n) = n else {
            if seen {
                return Err(positional_after_named());
            }
            continue;
        };
        seen = true;
        if names[..k].iter().any(|m| m.as_deref() == Some(n.as_str())) {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                format!("argument name \"{n}\" used more than once"),
            ));
        }
    }
    if seen && variadic && names.last().is_some_and(Option::is_none) {
        return Err(positional_after_named());
    }
    Ok(())
}

/// The 42883 of a named call no host function takes: jed's named-notation message for a name no
/// function of the call's name has as a parameter (functions.md §11), else no overload.
pub(crate) fn named_call_no_match(
    reg: &ExtensionRegistry,
    name: &str,
    names: Option<&[Option<String>]>,
) -> EngineError {
    for n in names.unwrap_or(&[]).iter().flatten() {
        let found = reg.functions_named(name).iter().any(|&id| {
            reg.function(id)
                .param_names
                .as_ref()
                .is_some_and(|ps| ps.iter().any(|pn| !pn.is_empty() && pn == n))
        });
        if !found {
            return EngineError::new(
                SqlState::UndefinedFunction,
                format!("function {name} has no parameter named \"{n}\""),
            )
            .hinted(error_hint::FUNCTION_NO_MATCH);
        }
    }
    no_func_overload(name)
}

/// Build the call node of the chosen form: the call's arguments (`rargs`, already converted for the
/// form's slots) laid out in declared parameter order, an omitted parameter's default as a
/// constant, and the spread variadic arguments collected into one array of their bound element type
/// — or, for a VARIADIC `"any"` parameter, passed each as its own argument. `call` is a generic
/// form's per-call types (call order), `None` for a concrete form. A form standing for two
/// functions is 42725. A call through the VARIADIC keyword is marked on the node
/// (`HostContext::variadic`).
#[allow(clippy::too_many_arguments)]
pub(crate) fn finish_host_call(
    scope: &Scope,
    name: &str,
    form: &HostCallForm,
    rargs: Vec<RExpr>,
    call: Option<GenericCall>,
    op: bool,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let (mut r, t) = build_host_call(scope, name, form, rargs, call, op, params)?;
    if form.keyword
        && let RExpr::HostFunc { id, info, .. } = &mut r
    {
        // The VARIADIC keyword passed the variadic parameter's array (HostContext::variadic).
        let mut own = match info.take() {
            Some(i) => *i,
            None => HostCallInfo {
                types: host_registry(scope)
                    .function(*id)
                    .static_types
                    .clone()
                    .expect("a concrete function's types are described at registration"),
                variadic: false,
                prep: None,
            },
        };
        own.variadic = true;
        *info = Some(Box::new(own));
    }
    Ok((r, t))
}

/// [`finish_host_call`]'s node.
#[allow(clippy::too_many_arguments)]
fn build_host_call(
    scope: &Scope,
    name: &str,
    form: &HostCallForm,
    rargs: Vec<RExpr>,
    call: Option<GenericCall>,
    op: bool,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let reg = host_registry(scope);
    if form.ambiguous {
        return Err(ambiguous_func_overload(name));
    }
    let id = form.id;
    note_host_call(params, reg, id);
    let f = reg.function(id);
    if f.variadic_any && form.keyword {
        // VARIADIC "any" with the keyword: the last argument is passed as it is, and must be an
        // array (PostgreSQL's ParseFuncOrColumn), a bare NULL included.
        let is_array = call
            .as_ref()
            .and_then(|c| c.ctys.last())
            .is_some_and(|t| matches!(t, ResolvedType::Array(_)));
        if !is_array {
            return Err(variadic_not_array());
        }
    }
    if form.identity() || (f.variadic_any && form.nvargs > 0) {
        // The arguments are the parameters as declared, or a VARIADIC "any" spread, each its own
        // argument of its own type.
        let rargs = coerce_domain_arg_list(scope, f, rargs, params)?;
        return Ok(match call {
            Some(c) => {
                let (mut r, t) = generic_host_call_node(reg, id, name, rargs, c);
                if op && let RExpr::HostFunc { op: o, .. } = &mut r {
                    *o = Some(host_operator_entry(reg, name, id));
                }
                (r, t)
            }
            None => host_call_node(reg, id, name, rargs, op),
        });
    }
    let arity = f.arg_types.len();
    let mut out: Vec<Option<RExpr>> = (0..arity).map(|_| None).collect();
    let mut sigs: Vec<SigType> = match call {
        Some(_) => vec![no_sig(); arity],
        None => Vec::new(),
    };
    let mut types: Vec<ResolvedType> = match call {
        Some(_) => vec![ResolvedType::Null; arity],
        None => Vec::new(),
    };
    let fixed = if form.nvargs > 0 {
        arity - 1
    } else {
        rargs.len()
    };
    let mut rest = rargs.into_iter();
    for k in 0..fixed {
        let p = form.param_of(k);
        out[p] = rest.next();
        if let Some(c) = &call {
            sigs[p] = c.args[k].clone();
            types[p] = c.ctys[k].clone();
        }
    }
    if form.nvargs > 0 {
        // The spread arguments' elements convert to the bound element type inside the constructor,
        // as arguments convert inside a call (an integer to decimal, an f32 to f64), charging
        // nothing (extensibility.md §4.2.7).
        let elem = call.as_ref().map(|c| &c.args[fixed]);
        let coerce_decimal = matches!(elem, Some(SigType::Scalar(ScalarType::Decimal)));
        let widen_float = matches!(elem, Some(SigType::Scalar(ScalarType::Float64)));
        if let Some(c) = &call {
            // The collected array: of the bound element type (every spread argument converted to
            // it).
            let slots = signature_slots(f);
            types[arity - 1] = match &slots[arity - 1].ctype {
                Some(ct) => fresh_type(reg, ct),
                None => array_of_type(&c.ctys[fixed]).unwrap_or(ResolvedType::Null),
            };
        }
        out[arity - 1] = Some(RExpr::Array {
            elems: rest.collect(),
            nested: false,
            coerce_decimal,
            widen_float,
        });
    }
    coerce_domain_args(scope, f, &mut out, params)?;
    let first_default = arity - f.defaults.len();
    for (p, slot) in out.iter_mut().enumerate() {
        if slot.is_some() {
            continue;
        }
        *slot = Some(if f.default_exprs.is_empty() {
            value_to_rexpr(&default_value(reg, f, p))
        } else {
            // A definition's DEFAULT expression, evaluated where the call omits the argument
            // (builtin-registration.md D12 item 2): so DEFAULT now() reads the statement's clock.
            resolve_func_default(scope, f, p, &f.default_exprs[p - first_default], params)?
        });
        if call.is_some() {
            sigs[p] = f.arg_types[p].clone();
            let slots = signature_slots(f);
            types[p] = match &slots[p].ctype {
                Some(ct) => fresh_type(reg, ct),
                None => sig_resolved(reg, &slots[p].sig),
            };
        }
    }
    let out: Vec<RExpr> = out
        .into_iter()
        .map(|a| a.expect("every parameter filled"))
        .collect();
    let (mut r, t, call_sigs) = match call {
        Some(c) => {
            let call_sigs = c.args;
            let (r, t) = generic_host_call_node(
                reg,
                id,
                name,
                out,
                GenericCall {
                    args: sigs,
                    ctys: types,
                    result: c.result,
                },
            );
            (r, t, call_sigs)
        }
        None => {
            let (r, t) = host_call_node(reg, id, name, out, op);
            (r, t, form.arg_types.to_vec())
        }
    };
    // The call's input collation is derived over its arguments as written
    // (`note_host_input_collation`).
    if let RExpr::HostFunc { call_sigs: cs, .. } = &mut r {
        *cs = Some(Box::new(HostCallSigs { sigs: call_sigs }));
    }
    Ok((r, t))
}
