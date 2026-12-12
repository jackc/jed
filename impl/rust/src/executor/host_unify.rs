//! Unifying a host type with other types (spec/design/host-types.md §5.3) and a host argument in a
//! built-in function's slot (§5.2). Where a host-registered type is among the inputs of `CASE`,
//! `COALESCE`, `GREATEST`/`LEAST`, `ARRAY[…]`, a `VALUES` column or a set-operation column,
//! PostgreSQL's `select_common_type` over categories (§2.4) and implicit casts replaces jed's built-in
//! rule. Two array types of different element types among the inputs take the same scan, with the
//! built-in rule over their element types (types.md §4). With neither among the inputs the built-in
//! rule runs unchanged. Mirrors impl/go host_unify.go.

use super::*;
use crate::extension::ExtensionRegistry;
use crate::host_type::{CastContext, HostCastEntry};

/// A scope's memos of the host conversions into built-in slots (`Scope::host_probes`, host-types.md
/// §5.2), each keyed by an AST node's location and checked against the node itself (an AST node may
/// be cloned, and a temporary's address reused).
#[derive(Default)]
pub(crate) struct HostProbes {
    /// Plain infix `~` overload decisions, keyed by token location and verified
    /// against the original expression. True selects the host predicate.
    pub(crate) infix_tildes: std::collections::BTreeMap<u32, Vec<(Expr, bool)>>,
    /// The type of each built-in call's argument or built-in operator's operand probed
    /// ([`probe_host_arg`]), `None` when it did not resolve.
    pub(crate) args: std::collections::BTreeMap<u32, Vec<(Expr, Option<ResolvedType>)>>,
    /// Each built-in operator node or resolver-routed function call resolved through
    /// `host_operand_step` whose operands as written declined: whether extensibility.md §4.2.2's
    /// step 3 then resolved it. Keyed by the first operand's location; an entry is the node's form
    /// and its operands.
    pub(crate) operand_steps: std::collections::BTreeMap<
        u32,
        Vec<(super::host_resolve::OperandStepForm, Vec<Expr>, bool)>,
    >,
}

/// A form's built-in pairwise rule (`common_type`, or the array-element rule), which answers "an
/// implicit cast reaches Y from X" for two built-in types.
pub(crate) type BuiltinUnify = fn(&ResolvedType, &ResolvedType) -> Option<ResolvedType>;

/// The `ARRAY[…]` constructor's built-in rule over one pair.
pub(crate) fn array_element_pair(a: &ResolvedType, b: &ResolvedType) -> Option<ResolvedType> {
    unify_array_element_types(&[a.clone(), b.clone()]).ok()
}

/// Whether `t` is a host-registered type (not a preloaded one, which is a built-in type).
pub(crate) fn is_host_registered(t: &ResolvedType) -> bool {
    matches!(t, ResolvedType::Host(h) if !h.preloaded())
}

/// Whether `t` is an array whose element type is host-registered, which counts as a host type
/// among a common-type site's inputs (§5.3 "Arrays of host types").
pub(crate) fn is_host_array(t: &ResolvedType) -> bool {
    matches!(t, ResolvedType::Array(e) if is_host_registered(e))
}

/// A type's PostgreSQL category and preferred flag (host-types.md §2.4): a host type's registration,
/// a built-in scalar's scalars.toml pair, `A` for an array, `C` for a composite or record, `E` for an
/// enum, `R` for a range, and `X` (unknown) for a bare NULL. A domain is erased to its base by
/// resolution, so it answers as its base, as PostgreSQL's `select_common_type` reads a domain. Read
/// only where a host type takes part (§5.3, §6.2).
pub(crate) fn type_category(t: &ResolvedType) -> (u8, bool) {
    match t {
        ResolvedType::Null => (b'X', false),
        ResolvedType::Host(h) => (h.category, h.preferred),
        ResolvedType::Array(_) => (b'A', false),
        ResolvedType::Composite(_) => (b'C', false),
        ResolvedType::Enum(_) => (b'E', false),
        ResolvedType::Range(_) => (b'R', false),
        _ => resolved_to_scalar(t).map_or((b'U', false), scalar_category),
    }
}

/// A built-in scalar's (category, preferred) pair from its layout row.
pub(crate) fn scalar_category(st: ScalarType) -> (u8, bool) {
    let row = st.layout();
    (row.category, row.preferred)
}

/// A host signature type's (category, preferred) pair: a host type's registration (`U` when the
/// registry does not hold it), a built-in scalar's layout row.
pub(crate) fn sig_category(registry: &ExtensionRegistry, t: &SigType) -> (u8, bool) {
    match t {
        SigType::Scalar(s) => scalar_category(*s),
        SigType::Host(h) => registry
            .hosts
            .sig_host(h)
            .map_or((b'U', false), |e| (e.category, e.preferred)),
    }
}

/// The built-in rule over two array types (types.md §4): their element types unify by `common_type`,
/// the result being the unified element type's array.
pub(crate) fn common_array_type(a: &ResolvedType, b: &ResolvedType) -> Option<ResolvedType> {
    let (ResolvedType::Array(ae), ResolvedType::Array(be)) = (a, b) else {
        return None;
    };
    common_type(ae, be).map(|e| ResolvedType::Array(Box::new(e)))
}

/// A form's built-in pairwise rule `builtin` with two array types unified by `common_array_type`.
pub(crate) fn with_array_rule(
    builtin: BuiltinUnify,
) -> impl Fn(&ResolvedType, &ResolvedType) -> Option<ResolvedType> {
    move |a, b| {
        if matches!(a, ResolvedType::Array(_)) && matches!(b, ResolvedType::Array(_)) {
            return common_array_type(a, b);
        }
        builtin(a, b)
    }
}

/// Whether two array types of different element types are among the inputs `types` that are not
/// bare string literals (`literal`, `None` for none): they unify by PostgreSQL's scan, where both
/// are of category A and an input whose elements do not convert is 42846 (types.md §4). An array of
/// anonymous records takes no part: it keeps the record rule and its 42804 (grammar.md §25).
pub(crate) fn arrays_differ(types: &[ResolvedType], literal: Option<&[bool]>) -> bool {
    let mut first: Option<&ResolvedType> = None;
    for (i, t) in types.iter().enumerate() {
        if literal.is_some_and(|l| l[i]) {
            continue;
        }
        let ResolvedType::Array(e) = t else {
            continue;
        };
        if matches!(&**e, ResolvedType::Composite(c) if c.name.is_none()) {
            continue;
        }
        match first {
            None => first = Some(t),
            Some(f) if f != t => return true,
            Some(_) => {}
        }
    }
    false
}

/// Whether PostgreSQL's `select_common_type` scan (`select_host_common_type`) decides the common
/// type of the inputs `types`: §5.3 applies, or two array types differ.
pub(crate) fn select_common_applies(types: &[ResolvedType], literal: Option<&[bool]>) -> bool {
    host_unify_applies(types, literal) || arrays_differ(types, literal)
}

/// Whether §5.3 decides the common type of the inputs `types`: a host-registered type or an array of
/// one is among the inputs that are neither a bare NULL nor a bare string literal (`literal` marks
/// those, `None` for none), and they are not all one type or a literal is to adapt.
pub(crate) fn host_unify_applies(types: &[ResolvedType], literal: Option<&[bool]>) -> bool {
    let (mut host, mut mixed, mut lit) = (false, false, false);
    let mut first: Option<&ResolvedType> = None;
    for (i, t) in types.iter().enumerate() {
        if literal.is_some_and(|l| l[i]) {
            lit = true;
            continue;
        }
        if matches!(t, ResolvedType::Null) {
            continue;
        }
        host = host || is_host_registered(t) || is_host_array(t);
        match first {
            None => first = Some(t),
            Some(f) if f != t => mixed = true,
            Some(_) => {}
        }
    }
    host && (mixed || lit)
}

/// Whether an implicit cast reaches `y` from `x` (§5.3): `x` is `y`, a registered implicit cast
/// `x → y`, or, for two built-in types, the form's built-in rule unifying them as `y`. Two arrays,
/// one of a host-registered element type, are reached as their element types are (PostgreSQL's
/// array coercion, §5.3 "Arrays of host types").
fn host_reaches(
    registry: &ExtensionRegistry,
    x: &ResolvedType,
    y: &ResolvedType,
    builtin: &dyn Fn(&ResolvedType, &ResolvedType) -> Option<ResolvedType>,
) -> bool {
    if x == y {
        return true;
    }
    if let Some(c) = host_array_elem_cast(registry, x, y) {
        return c.is_some() || array_elems_equal(x, y);
    }
    if !is_host_registered(x) && !is_host_registered(y) {
        if builtin(x, y).is_some_and(|u| &u == y) {
            return true;
        }
        return builtin(y, x).is_some_and(|u| &u == y);
    }
    host_implicit_cast(registry, x, y).is_some()
}

/// The registered implicit cast from `x` to `y`, if any.
pub(crate) fn host_implicit_cast<'r>(
    registry: &'r ExtensionRegistry,
    x: &ResolvedType,
    y: &ResolvedType,
) -> Option<&'r HostCastEntry> {
    let xs = sig_of_resolved(x)?;
    let ys = sig_of_resolved(y)?;
    registry.hosts.implicit_cast(&xs, &ys)
}

/// The registered implicit cast converting the elements of an array of type `x` to those of type
/// `y`, when both are arrays and either's element type is host-registered (`Some`; the inner cast
/// `None` when none is registered, or the elements are already of one type). `None` otherwise.
pub(crate) fn host_array_elem_cast<'r>(
    registry: &'r ExtensionRegistry,
    x: &ResolvedType,
    y: &ResolvedType,
) -> Option<Option<&'r HostCastEntry>> {
    let (ResolvedType::Array(xe), ResolvedType::Array(ye)) = (x, y) else {
        return None;
    };
    if !is_host_array(x) && !is_host_array(y) {
        return None;
    }
    if xe == ye {
        return Some(None);
    }
    Some(host_implicit_cast(registry, xe, ye))
}

/// Whether `x` and `y` are arrays of one element type.
fn array_elems_equal(x: &ResolvedType, y: &ResolvedType) -> bool {
    matches!((x, y), (ResolvedType::Array(xe), ResolvedType::Array(ye)) if xe == ye)
}

/// Where §5.3 failed: the input at index `at`, either of another category than the candidate's
/// (`category`, 42804) or with no implicit cast to the common type (42846). `from` and `to` name the
/// two types for the message.
pub(crate) struct HostUnifyFailure {
    pub(crate) at: usize,
    category: bool,
    from: ResolvedType,
    to: ResolvedType,
}

impl HostUnifyFailure {
    /// The failure's error: a category mismatch is the form's own 42804 (`mismatch`, given the
    /// candidate type and the input's), an input with no implicit cast to the common type
    /// PostgreSQL's 42846 "FORM could not convert type X to Y" (`coerce_to_common_type`).
    pub(crate) fn err(
        &self,
        form: &str,
        mismatch: &dyn Fn(&ResolvedType, &ResolvedType) -> EngineError,
    ) -> EngineError {
        if self.category {
            return mismatch(&self.from, &self.to);
        }
        EngineError::new(
            SqlState::CannotCoerce,
            format!(
                "{form} could not convert type {} to {}",
                self.from.type_name(),
                self.to.type_name()
            ),
        )
    }
}

/// §5.3's `select_common_type` over `types` in PostgreSQL's scan order, a bare NULL and (`literal`)
/// a bare string literal taking no part.
pub(crate) fn select_host_common_type(
    registry: &ExtensionRegistry,
    types: &[ResolvedType],
    literal: Option<&[bool]>,
    builtin: &dyn Fn(&ResolvedType, &ResolvedType) -> Option<ResolvedType>,
) -> std::result::Result<ResolvedType, HostUnifyFailure> {
    let skip = |i: usize| matches!(types[i], ResolvedType::Null) || literal.is_some_and(|l| l[i]);
    let mut cand: Option<usize> = None;
    let (mut cat, mut pref) = (0u8, false);
    for (i, t) in types.iter().enumerate() {
        if skip(i) {
            continue;
        }
        let Some(c) = cand else {
            cand = Some(i);
            (cat, pref) = type_category(t);
            continue;
        };
        if *t == types[c] {
            continue;
        }
        let (ncat, npref) = type_category(t);
        if ncat != cat {
            return Err(HostUnifyFailure {
                at: i,
                category: true,
                from: types[c].clone(),
                to: t.clone(),
            });
        }
        if !pref
            && host_reaches(registry, &types[c], t, builtin)
            && !host_reaches(registry, t, &types[c], builtin)
        {
            cand = Some(i);
            (cat, pref) = (ncat, npref);
        }
    }
    let common = types[cand.expect("a host-registered input")].clone();
    for (i, t) in types.iter().enumerate() {
        if !skip(i) && !host_reaches(registry, t, &common, builtin) {
            return Err(HostUnifyFailure {
                at: i,
                category: false,
                from: t.clone(),
                to: common,
            });
        }
    }
    Ok(common)
}

/// A form's category-mismatch 42804 whose message names no type.
pub(crate) fn fixed_mismatch(
    msg: &str,
) -> impl Fn(&ResolvedType, &ResolvedType) -> EngineError + '_ {
    move |_, _| type_error(msg.to_string())
}

/// Convert `node`, an input of type `from`, to the common type `to` (§5.3 "Conversion"): wrapped in
/// the registered implicit cast when either is host-registered, or in the element-wise array cast
/// through it when either is an array of a host-registered type (a call of the cast's function per
/// element, §5.2); an array of built-in elements whose values change converts element-wise by the
/// built-in element cast (`builtin_array_convert`); a bpchar to text is stripped. Any other built-in
/// pair is converted by the form itself (an integer to decimal, an f32 to f64), so `node` is left
/// unchanged. Returns (changed, a host cast was applied).
pub(crate) fn convert_to_common(
    registry: &ExtensionRegistry,
    node: &mut RExpr,
    from: &ResolvedType,
    to: &ResolvedType,
) -> (bool, bool) {
    if from == to || matches!(from, ResolvedType::Null) {
        return (false, false);
    }
    if let Some(c) = host_array_elem_cast(registry, from, to) {
        let Some(c) = c else {
            return (false, false);
        };
        let arg = std::mem::replace(node, RExpr::ConstNull);
        *node = RExpr::ArrayCast {
            inner: Box::new(arg),
            to_elem: Some(sig_col_type(registry, &c.target)),
            typmod: None,
            host: Some(HostElemCast::Call(c.func)),
            unify: true,
        };
        return (true, true);
    }
    if let (ResolvedType::Array(fe), ResolvedType::Array(te)) = (from, to) {
        return (builtin_array_convert(node, fe, te), false);
    }
    if is_host_registered(from) || is_host_registered(to) {
        if let Some(c) = host_implicit_cast(registry, from, to) {
            let arg = std::mem::replace(node, RExpr::ConstNull);
            *node = host_cast_node(registry, c, arg);
            return (true, true);
        }
        return (false, false);
    }
    if *from == ResolvedType::Bpchar && *to == ResolvedType::Text {
        let arg = std::mem::replace(node, RExpr::ConstNull);
        *node = bpchar_to_text(arg);
        return (true, false);
    }
    (false, false)
}

/// Convert `node`, an array of element type `from`, to an array of the common element type `to`
/// (types.md §4): when the elements' values change (`unify_widens` — an integer to decimal, an f32
/// to f64, bpchar and text), `node` is wrapped in the element-wise array cast to the unconstrained
/// element type, a unifying cast that charges nothing (no `operator_eval`, as the scalar conversions
/// to a common type charge none); a NULL array stays NULL and a NULL element NULL, and the
/// dimensions and bounds are kept. Integer widths and an anonymous record's integer fields change no
/// value, so `node` is left unchanged. Returns whether `node` was wrapped.
pub(crate) fn builtin_array_convert(
    node: &mut RExpr,
    from: &ResolvedType,
    to: &ResolvedType,
) -> bool {
    if !unify_widens(from, to) {
        return false;
    }
    let st = resolved_to_scalar(to).expect("a widened element type is a scalar");
    let arg = std::mem::replace(node, RExpr::ConstNull);
    *node = RExpr::ArrayCast {
        inner: Box::new(arg),
        to_elem: Some(ColType::Scalar(st)),
        typmod: None,
        host: None,
        unify: true,
    };
    true
}

/// Whether a value of type `from` changes on its conversion to the common type `to`: an integer to
/// decimal, an f32 to f64, an integer or decimal to a float (float.md §6), or bpchar and text either
/// way (grammar.md §25, bpchar.md §5).
pub(crate) fn unify_widens(from: &ResolvedType, to: &ResolvedType) -> bool {
    matches!(
        (from, to),
        (ResolvedType::Int(_), ResolvedType::Decimal)
            | (
                ResolvedType::Float(ScalarType::Float32),
                ResolvedType::Float(ScalarType::Float64)
            )
            | (
                ResolvedType::Int(_) | ResolvedType::Decimal,
                ResolvedType::Float(_)
            )
            | (ResolvedType::Text, ResolvedType::Bpchar)
            | (ResolvedType::Bpchar, ResolvedType::Text)
    )
}

/// Read a bare string literal as the common type: a host type's input, an enum's, array's or
/// range's input, or the literal resolved in that type's context.
pub(crate) fn adapt_literal_to_common(
    scope: &Scope,
    e: &Expr,
    to: &ResolvedType,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    match to {
        ResolvedType::Host(h) => Ok((host_literal_const(scope, h, e, Some(params))?, to.clone())),
        ResolvedType::Text => {
            let Expr::Literal(Literal::Text(s), _) = e else {
                unreachable!("a literal input is a bare string literal")
            };
            Ok((RExpr::ConstText(s.clone()), ResolvedType::Text))
        }
        ResolvedType::Enum(_) | ResolvedType::Array(_) | ResolvedType::Range(_) => {
            let Expr::Literal(Literal::Text(s), pos) = e else {
                unreachable!("a literal input is a bare string literal")
            };
            match adapt_string_literal_to_container(scope, s, *pos, to, params)? {
                Some(out) => Ok(out),
                None => Err(EngineError::new(
                    SqlState::CannotCoerce,
                    format!("could not convert type text to {}", to.type_name()),
                )),
            }
        }
        _ => {
            let (node, t) = resolve(scope, e, ctx_of(to), agg, params)?;
            if t != *to {
                return Err(EngineError::new(
                    SqlState::CannotCoerce,
                    format!(
                        "could not convert type {} to {}",
                        t.type_name(),
                        to.type_name()
                    ),
                ));
            }
            Ok((node, t))
        }
    }
}

/// The bare string literals among `exprs`, or `None` when there are none.
pub(crate) fn literal_mask(exprs: &[&Expr]) -> Option<Vec<bool>> {
    let marks: Vec<bool> = exprs
        .iter()
        .map(|e| matches!(e, Expr::Literal(Literal::Text(_), _)))
        .collect();
    marks.contains(&true).then_some(marks)
}

/// Whether a bare string literal at a common-type site is read as the common type `t` (types.md
/// §5): a string-native type (category `U`, `D` or `T`), an enum, an array or a range. A numeric or
/// boolean common type keeps the literal text (the site's 42804), and text and bpchar unify by their
/// own rule.
pub(crate) fn literal_adapts_to(t: &ResolvedType) -> bool {
    matches!(type_category(t).0, b'U' | b'D' | b'T' | b'E' | b'A' | b'R')
}

/// The type the bare string literals among a site's inputs are read as when no host-registered type
/// is among them (types.md §5; host-types.md §5.3 step 1): the form's built-in rule folded over the
/// other inputs, a bare NULL taking no part, when `literal_adapts_to` it. `None` when there is no
/// literal, no other typed input, the others do not unify (the form's own rule then reports it) or
/// the common type keeps the literal text.
pub(crate) fn builtin_literal_common(
    types: &[ResolvedType],
    literal: Option<&[bool]>,
    builtin: BuiltinUnify,
) -> Option<ResolvedType> {
    let literal = literal?;
    let mut common: Option<ResolvedType> = None;
    for (i, t) in types.iter().enumerate() {
        if literal[i] || matches!(t, ResolvedType::Null) {
            continue;
        }
        common = Some(match common {
            None => t.clone(),
            Some(c) => builtin(&c, t)?,
        });
    }
    common.filter(literal_adapts_to)
}

/// §5.3 for a form whose inputs are resolved nodes (`CASE`, `COALESCE`, `GREATEST`/`LEAST`,
/// `ARRAY[…]`, a `VALUES` column): `exprs`, `nodes` and `types` are parallel and in PostgreSQL's scan
/// order. `Ok(None)` when neither §5.3 applies nor two array types differ (`select_common_applies`),
/// the form's built-in rule then deciding: each bare string literal is first read in place as the
/// built-in common type of the other inputs when that type takes one (`builtin_literal_common`),
/// `types` updated. Otherwise each input not of the common type is converted in place (a literal
/// read as the common type, a host value wrapped in its implicit cast, an array converted
/// element-wise) and `types` updated; a failure is located at its input.
#[allow(clippy::too_many_arguments)]
pub(crate) fn unify_host_inputs(
    scope: &Scope,
    exprs: &[&Expr],
    nodes: &mut [&mut RExpr],
    types: &mut [ResolvedType],
    builtin: BuiltinUnify,
    form: &str,
    mismatch: &dyn Fn(&ResolvedType, &ResolvedType) -> EngineError,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<Option<ResolvedType>> {
    let literal = literal_mask(exprs);
    if !select_common_applies(types, literal.as_deref()) {
        let Some(common) = builtin_literal_common(types, literal.as_deref(), builtin) else {
            return Ok(None);
        };
        let literal = literal.expect("a literal input");
        for i in 0..types.len() {
            if !literal[i] || types[i] == common {
                continue;
            }
            let (node, t) = adapt_literal_to_common(scope, exprs[i], &common, agg, params)
                .map_err(|e| e.with_position(exprs[i].location().0))?;
            *nodes[i] = node;
            types[i] = t;
        }
        return Ok(None);
    }
    let registry = host_registry(scope);
    let common = select_host_common_type(
        registry,
        types,
        literal.as_deref(),
        &with_array_rule(builtin),
    )
    .map_err(|f| {
        f.err(form, mismatch)
            .with_position(exprs[f.at].location().0)
    })?;
    for i in 0..types.len() {
        if literal.as_ref().is_some_and(|l| l[i]) {
            if types[i] == common {
                continue;
            }
            let (node, t) = adapt_literal_to_common(scope, exprs[i], &common, agg, params)
                .map_err(|e| e.with_position(exprs[i].location().0))?;
            *nodes[i] = node;
            types[i] = t;
            continue;
        }
        let (changed, cast) = convert_to_common(registry, nodes[i], &types[i], &common);
        if changed {
            types[i] = common.clone();
        }
        if cast {
            params.attempt_unsafe = true;
        }
    }
    Ok(Some(common))
}

/// Bring each host-registered argument of a built-in function call into its slot through a
/// registered implicit cast (host-types.md §5.2) ahead of the function's own resolver, many of which
/// take the argument's type as given (upper, the string and array functions): an argument no catalog
/// row of the call's name and arity accepts as it is, and whose implicit casts reach the slot's
/// family in those rows by exactly one cast, is read through that cast. A call with host functions
/// of its name and arity is left to the argument-coercion pass, which scores the same conversion
/// against them (arg-coercion.md §4.2), or, for a name a dedicated resolver owns, to
/// [`resolve_host_overloaded_call`], which converts after the host functions decline
/// ([`host_slot_convert`]). `None` when nothing converts; otherwise the arguments with the
/// converted ones wrapped in a cast.
pub(crate) fn host_slot_args(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    star: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Option<Vec<Expr>> {
    if host_registry(scope).takes_call(name, args.len()) {
        return None;
    }
    host_slot_convert(scope, name, args, star, agg, params)
}

/// [`host_slot_args`] whether or not the call's name has host functions.
pub(crate) fn host_slot_convert(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    star: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Option<Vec<Expr>> {
    let registry = host_registry(scope);
    if !casts_host_to_builtin(registry) || args.is_empty() || star {
        return None;
    }
    let builtins = registry.reserved_tier();
    let rows: Vec<&'static OperatorDesc> = builtins
        .function_rows(name)
        .iter()
        .copied()
        .filter(|o| !o.variadic && o.arg_families.len() == args.len())
        .collect();
    if rows.is_empty() {
        return None;
    }
    let mut out: Option<Vec<Expr>> = None;
    for (i, a) in args.iter().enumerate() {
        if is_adaptable_operand(a) || matches!(a, Expr::Literal(Literal::Null, _)) {
            continue;
        }
        // A call of a built-in scalar function returns a built-in type: no probe (which would
        // resolve nested calls once per level).
        if let Expr::FuncCall {
            name: fname,
            args: fargs,
            ..
        } = a
            && builtins.is_scalar_func(fname)
            && !builtins.is_aggregate_name(fname)
            && !registry.takes_call(fname, fargs.len())
        {
            continue;
        }
        // A probe of the argument's type: the function's resolver resolves it again (and reports
        // any error, perhaps with a type hint the probe lacks), so what the probe collected is
        // dropped.
        let Some(t) = probe_host_arg(scope, a, agg, params) else {
            continue;
        };
        let ResolvedType::Host(h) = &t else {
            continue;
        };
        if h.preloaded() {
            continue;
        }
        let mut cast: Option<&HostCastEntry> = None;
        let mut usable = true;
        for o in &rows {
            let fam = o.arg_families[i];
            if slot_matches(fam, &t) {
                usable = false; // a row takes the host value as it is
                break;
            }
            if let Some(c) = host_slot_cast(registry, h, fam) {
                if cast.is_some_and(|prev| !std::ptr::eq(prev, c)) {
                    usable = false;
                    break;
                }
                cast = Some(c);
            }
        }
        let (true, Some(cast)) = (usable, cast) else {
            continue;
        };
        let out = out.get_or_insert_with(|| args.to_vec());
        out[i] = host_cast_expr(a, cast);
    }
    out
}

/// `a` written as a `CAST` through the registered cast `cast`, positioned at `a`: a conversion into a
/// built-in slot or operand resolves through the existing host-cast resolution.
pub(crate) fn host_cast_expr(a: &Expr, cast: &HostCastEntry) -> Expr {
    let at = a.location();
    Expr::Cast {
        inner: Box::new(a.clone()),
        type_name: cast.target.canonical_name(),
        type_mod: None,
        pos: at,
        cast_pos: at,
        type_pos: at,
        noop: Default::default(),
    }
}

/// The type of a built-in call's argument or a built-in operator's operand `a`, resolved once per
/// scope (`Scope::host_probes`) to learn whether it is of a host type; `None` when it does not
/// resolve. The resolver of the call or operator resolves `a` again, so what the probe collected is
/// dropped.
pub(crate) fn probe_host_arg(
    scope: &Scope,
    a: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Option<ResolvedType> {
    let key = a.location().0;
    if let Some(bucket) = scope.host_probes.borrow().args.get(&key)
        && let Some((_, t)) = bucket.iter().find(|(e, _)| e == a)
    {
        return t.clone();
    }
    let m = mark_probe(agg, params);
    let r = resolve(scope, a, None, agg, params);
    rewind_probe(agg, params, &m);
    let t = r.ok().map(|(_, t)| t);
    scope
        .host_probes
        .borrow_mut()
        .args
        .entry(key)
        .or_default()
        .push((a.clone(), t.clone()));
    t
}

/// Whether a registered implicit cast goes from a host-registered type to a built-in one, the only
/// conversion `host_slot_args` and `host_operand_step` apply.
pub(crate) fn casts_host_to_builtin(registry: &ExtensionRegistry) -> bool {
    registry
        .hosts
        .casts
        .iter()
        .any(|c| c.context == CastContext::Implicit && c.source.is_host() && !c.target.is_host())
}

/// The registered implicit cast bringing host type `h` into a built-in function slot of family
/// `slot` (host-types.md §5.2): the one implicit cast from `h` whose target is a member type of the
/// family. `None` when none does, or when casts reach two member types (neither is chosen).
pub(crate) fn host_slot_cast<'r>(
    registry: &'r ExtensionRegistry,
    h: &HostEntry,
    slot: &str,
) -> Option<&'r HostCastEntry> {
    let src = SigType::of_entry(h);
    let mut found: Option<&HostCastEntry> = None;
    for c in &registry.hosts.casts {
        if c.context != CastContext::Implicit
            || c.source != src
            || c.target.is_host()
            || !slot_matches(slot, &builtin_sig_resolved(&c.target))
        {
            continue;
        }
        if found.is_some() {
            return None;
        }
        found = Some(c);
    }
    found
}
