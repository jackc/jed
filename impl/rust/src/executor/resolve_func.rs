//! Function-call overload resolution (mirrors part of impl/go resolve_func.go): resolve_func_call and
//! the per-family resolvers (scalar, variadic, and the overload lookup/arg-family machinery), plus the
//! ParamTypes/PrivReq helpers that fall in this range.

use super::*;
use crate::ast::{FrameBound, SavepointOp, WindowFrame};

/// Resolve a function call: an aggregate (COUNT/SUM/MIN/MAX/AVG), a scalar function
/// (abs/round/…, spec/design/functions.md §9), the named/defaulted `make_interval` (§11), or
/// 42883 (undefined_function) for any other name. Aggregates and scalar functions share the call
/// syntax (grammar.md §17); they are distinguished here, at resolve. Named notation (`name =>
/// value`) is valid only for a function that declares parameter names (make_interval); on every
/// other function it is rejected 42883 (PG's "function ... has no parameter named X").
pub(crate) fn resolve_func_call(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    star: bool,
    distinct: bool,
    filter: Option<&Expr>,
    agg_order: Option<&[OrderKey]>,
    variadic: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let lname = name.to_string();
    // A host aggregate's name is an aggregate's here too (extensibility.md §4.2.3).
    let is_agg = is_aggregate_call(&lname, host_registry(scope));
    // DISTINCT is an aggregate-only modifier: `abs(DISTINCT x)` is 42809 (PG's wrong_object_type,
    // "DISTINCT specified, but <fn> is not an aggregate function" — aggregates.md §5). Checked
    // before the per-kind dispatch so it covers every non-aggregate path (scalar, array, …).
    if distinct && !is_agg {
        return Err(EngineError::new(
            SqlState::WrongObjectType,
            format!("DISTINCT specified, but {lname} is not an aggregate function"),
        ));
    }
    // An in-aggregate ORDER BY is aggregate-only too: `abs(x ORDER BY x)` is 42809 (PG's
    // wrong_object_type, "ORDER BY specified, but <fn> is not an aggregate function" — aggregates.md
    // §22). PG checks it between DISTINCT and FILTER.
    if agg_order.is_some() && !is_agg {
        return Err(EngineError::new(
            SqlState::WrongObjectType,
            format!("ORDER BY specified, but {lname} is not an aggregate function"),
        ));
    }
    // FILTER is likewise aggregate-only: `abs(x) FILTER (WHERE …)` is 42809 (PG's wrong_object_type,
    // "FILTER specified, but <fn> is not an aggregate function" — aggregates.md §11). Same placement
    // as DISTINCT, so it covers every non-aggregate path before the per-kind dispatch.
    if filter.is_some() && !is_agg {
        return Err(EngineError::new(
            SqlState::WrongObjectType,
            format!("FILTER specified, but {lname} is not an aggregate function"),
        ));
    }
    // The VARIADIC keyword is only valid on a VARIADIC function (array-functions.md §12). It
    // cannot decorate make_interval / an aggregate / an ordinary scalar function (PG: "VARIADIC
    // argument must be an array" arises only on a variadic function; a non-variadic function with
    // VARIADIC is 42883 — no such overload). Caught here before the per-kind dispatch.
    // A host function marked VARIADIC (extensibility.md §4.2.7) takes the keyword too.
    if variadic
        && !reserved_of(scope).is_variadic_func(&lname)
        && !host_registry(scope).has_variadic(&lname)
    {
        return Err(no_func_overload(&lname));
    }
    // A host-registered argument reaches a built-in function's slot through a registered implicit
    // cast (host-types.md §5.2).
    let slot_args = if is_agg {
        None
    } else {
        host_slot_args(scope, &lname, args, star, agg, params)
    };
    let args = slot_args.as_deref().unwrap_or(args);
    // A resolver-routed function converts a host argument by a retry once its resolution as
    // written declines (host-types.md §5.2 "A resolver-routed function's argument").
    // The as-written attempt tries the host functions of the name once its resolver declines; the
    // converted retry is the resolver's alone.
    if !is_agg
        && reserved_of(scope).is_hand_resolved(&lname)
        && casts_host_to_builtin(host_registry(scope))
    {
        return resolve_hand_routed_call(
            scope,
            &lname,
            args,
            &|conv, agg, params| match conv {
                None if host_registry(scope).has_function(name) => resolve_host_overloaded_call(
                    scope, name, args, arg_names, star, distinct, filter, agg_order, variadic, agg,
                    params,
                ),
                _ => resolve_func_call_dispatch(
                    scope,
                    name,
                    conv.unwrap_or(args),
                    arg_names,
                    star,
                    distinct,
                    filter,
                    agg_order,
                    variadic,
                    is_agg,
                    agg,
                    params,
                    None,
                ),
            },
            agg,
            params,
        );
    }
    if !is_agg && host_registry(scope).has_function(&lname) {
        return resolve_host_overloaded_call(
            scope, name, args, arg_names, star, distinct, filter, agg_order, variadic, agg, params,
        );
    }
    resolve_func_call_dispatch(
        scope, name, args, arg_names, star, distinct, filter, agg_order, variadic, is_agg, agg,
        params, None,
    )
}

/// A scalar call of a name with host functions: a name a dedicated resolver owns tries that
/// resolver first, over the arguments as written, as jed's registrations precede a host's
/// (builtin-registration.md D1); when it declines the call (an operator mismatch: `42883`, `42804`
/// or `42725`), the host functions of the name are matched as any host function is
/// ([`resolve_host_function_call`]); when none matches, the resolver runs once more over the host
/// arguments converted into its catalog rows' slots ([`host_slot_convert`], which
/// [`host_slot_args`] skipped because the name has host functions); and failing that the
/// resolver's first error stands — a built-in operator's steps (extensibility.md §4.2 "A name a
/// dedicated resolver owns", §4.2.2). A hand-routed name leaves the conversion to
/// [`resolve_hand_routed_call`]'s retry. A name no dedicated resolver owns resolves as before
/// ([`resolve_scalar_func`] tries the built-in catalog, then the host functions). Its own
/// never-inlined frame, off the recursive path of a call of a name with no host functions.
#[inline(never)]
#[allow(clippy::too_many_arguments)]
pub(crate) fn resolve_host_overloaded_call(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    star: bool,
    distinct: bool,
    filter: Option<&Expr>,
    agg_order: Option<&[OrderKey]>,
    variadic: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    // The VARIADIC keyword on a name with no built-in variadic function reaches the host variadic
    // functions alone (extensibility.md §4.2.7).
    if variadic && !reserved_of(scope).is_variadic_func(name) {
        return resolve_host_only_call(scope, name, args, arg_names, star, variadic, agg, params);
    }
    let m = mark_probe(agg, params);
    let generic = std::cell::Cell::new(false);
    let first = resolve_func_call_dispatch(
        scope,
        name,
        args,
        arg_names,
        star,
        distinct,
        filter,
        agg_order,
        variadic,
        false,
        agg,
        params,
        Some(&generic),
    );
    if generic.get() {
        // No dedicated resolver owns the call: the built-in scalar rows, then the host functions. A
        // built-in scalar row has no parameter names (those that do have dedicated resolvers), so a
        // call in named notation reaches the host functions of the name alone (extensibility.md
        // §4.2.7).
        if named_call(arg_names) {
            return resolve_host_only_call(
                scope, name, args, arg_names, star, variadic, agg, params,
            );
        }
        reject_named(name, arg_names)?;
        return resolve_scalar_func(scope, name, args, star, agg, params);
    }
    let err = match first {
        Err(err) if is_operator_mismatch(&err) => err,
        r => return r,
    };
    rewind_probe(agg, params, &m);
    if let Some(r) =
        resolve_host_function_call(scope, name, args, arg_names, star, variadic, agg, params)?
    {
        return Ok(r);
    }
    rewind_probe(agg, params, &m);
    if !reserved_of(scope).is_hand_resolved(name)
        && let Some(conv) = host_slot_convert(scope, name, args, star, agg, params)
    {
        if let Ok(r) = resolve_func_call_dispatch(
            scope, name, &conv, arg_names, star, distinct, filter, agg_order, variadic, false, agg,
            params, None,
        ) {
            return Ok(r);
        }
        rewind_probe(agg, params, &m);
    }
    Err(err)
}

/// `div(a, b)` past [`resolve_func_call_dispatch`]'s checks, in its own frame off the recursive path
/// (cost.md §7.1).
#[inline(never)]
fn resolve_div(
    scope: &Scope,
    args: &[Expr],
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let (rl, lt, rr, rt) = resolve_operand_pair(scope, &args[0], &args[1], agg, params)?;
    if !decimal_argument(&lt) || !decimal_argument(&rt) {
        return Err(no_func_overload("div"));
    }
    Ok((
        RExpr::ScalarFunc {
            func: ScalarFunc::Div,
            args: vec![rl, rr],
            result: ScalarType::Decimal,
            immutable: true,
            volatile: false,
            kreg: None,
        },
        resolved_type_of(ScalarType::Decimal),
    ))
}

/// `gcd(a, b)` / `lcm(a, b)` past [`resolve_func_call_dispatch`]'s checks, in its own frame.
#[inline(never)]
fn resolve_gcd_lcm(
    scope: &Scope,
    lname: &str,
    args: &[Expr],
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let (rl, rr, result) =
        resolve_int_or_decimal_pair(scope, lname, &args[0], &args[1], agg, params)?;
    let func = if lname == "gcd" {
        ScalarFunc::Gcd
    } else {
        ScalarFunc::Lcm
    };
    Ok((
        RExpr::ScalarFunc {
            func,
            args: vec![rl, rr],
            result,
            immutable: true,
            volatile: false,
            kreg: None,
        },
        resolved_type_of(result),
    ))
}

/// `width_bucket(op, low, high, count)` past [`resolve_func_call_dispatch`]'s checks, in its own
/// frame.
#[inline(never)]
fn resolve_width_bucket(
    scope: &Scope,
    args: &[Expr],
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let mut rargs = Vec::with_capacity(4);
    let mut tys = Vec::with_capacity(4);
    for a in args {
        let (r, t) = resolve(scope, a, None, agg, params)?;
        rargs.push(r);
        tys.push(t);
    }
    // count (4th) is integer (a NULL adapts and propagates).
    if !matches!(tys[3], ResolvedType::Int(_) | ResolvedType::Null) {
        return Err(no_func_overload("width_bucket"));
    }
    // The value trio is EITHER all float (+NULL) → the float kernel, OR all integer/decimal
    // (+NULL) → the numeric kernel; a float mixed with a decimal/integer VALUE is 42883, while a
    // numeric literal beside a float operand adapts to f64 (functions.md §9.2).
    let any_float = tys[..3].iter().any(|t| matches!(t, ResolvedType::Float(_)));
    for i in 0..3 {
        if any_float {
            if matches!(tys[i], ResolvedType::Float(_) | ResolvedType::Null) {
                continue;
            }
            let Some((_, target)) =
                cheapest_coercion(&arg_source(&args[i], &tys[i]), |to| to.is_float())
            else {
                continue;
            };
            let (r, t) = resolve(scope, &args[i], Some(target), agg, params)?;
            rargs[i] = r;
            tys[i] = t;
        } else if !decimal_argument(&tys[i]) {
            return Err(no_func_overload("width_bucket"));
        }
    }
    if any_float
        && !tys[..3]
            .iter()
            .all(|t| matches!(t, ResolvedType::Float(_) | ResolvedType::Null))
    {
        return Err(no_func_overload("width_bucket"));
    }
    Ok((
        RExpr::ScalarFunc {
            func: ScalarFunc::WidthBucket,
            args: rargs,
            result: ScalarType::Int32,
            immutable: true,
            volatile: false,
            kreg: None,
        },
        resolved_type_of(ScalarType::Int32),
    ))
}

/// [`resolve_func_call`] past its aggregate-only modifier checks and the host slot conversion: the
/// per-name dispatch to the dedicated resolvers (and the aggregates), then the generic scalar path.
/// With `generic` set, a call no dedicated resolver owns is not resolved: `generic` is set to `true`
/// and the (placeholder) error is the caller's to discard ([`resolve_host_overloaded_call`]).
#[allow(clippy::too_many_arguments)]
fn resolve_func_call_dispatch(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    star: bool,
    distinct: bool,
    filter: Option<&Expr>,
    agg_order: Option<&[OrderKey]>,
    variadic: bool,
    is_agg: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
    generic: Option<&std::cell::Cell<bool>>,
) -> Result<(RExpr, ResolvedType)> {
    let lname = name.to_string();
    // `merge_action()` reads the action slot of a MERGE's RETURNING scope — here, or an enclosing
    // level for a sublink in the list (spec/design/merge.md §7); anywhere else it is 42601.
    if lname == "merge_action" && args.is_empty() && !star {
        let mut level = 0;
        let mut at = Some(scope);
        while let Some(s) = at {
            if let Some(slot) = s.merge_action {
                let node = if level == 0 {
                    RExpr::Column(slot)
                } else {
                    RExpr::OuterColumn { level, index: slot }
                };
                return Ok((node, ResolvedType::Text));
            }
            level += 1;
            at = s.parent;
        }
        return Err(EngineError::new(
            SqlState::SyntaxError,
            "MERGE_ACTION() can only be used in the RETURNING list of a MERGE command",
        ));
    }
    if reserved_of(scope).is_variadic_func(&lname) {
        reject_named(&lname, arg_names)?;
        return resolve_variadic_func(scope, &lname, args, star, variadic, agg, params);
    }
    // make_interval is the one named/defaulted function — it keeps its own resolver (§11).
    if lname == "make_interval" {
        return resolve_make_interval(scope, args, arg_names, star, agg, params);
    }
    // make_timestamp / make_timestamptz are its named (un-defaulted) siblings (§11); make_timestamptz
    // is overloaded on arity (a session-zone 6-arg form + an explicit-zone 7-arg form). Their own
    // resolver picks the overload and normalizes named notation.
    if lname == "make_timestamp"
        || lname == "make_timestamptz"
        || lname == "make_date"
        || lname == "make_time"
    {
        return resolve_make_timestamp(scope, &lname, args, arg_names, star, agg, params);
    }
    // lower/upper are overloaded across TWO families: the range accessors (range → element,
    // range-functions.md §1) and the text casing functions (text → text, collation.md §16). Resolve
    // the single argument once and branch on its type, BEFORE the by-name kind dispatch (which would
    // force the range path for both). (functions.md §9)
    if lname == "lower" || lname == "upper" {
        reject_named(&lname, arg_names)?;
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        return resolve_lower_upper(scope, &lname, args, agg, params);
    }
    // `timezone(zone, value)` is the desugar of `value AT TIME ZONE zone` (grammar.md §49,
    // timezones.md §6) and a callable function in its own right. It is overloaded on the value's
    // family (timestamptz → timestamp, timestamp → timestamptz), so it resolves before the generic
    // by-name dispatch (which has no such polymorphism). (functions.md §9)
    if lname == "timezone" {
        reject_named(&lname, arg_names)?;
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        return resolve_timezone(scope, args, agg, params);
    }
    // `date_trunc(unit, value[, zone])` (timezones.md §9.1) — polymorphic on the value family (the
    // result type is the value type) + an optional 3rd zone arg only on a timestamptz, so it resolves
    // before the generic by-name dispatch (which has no such polymorphism).
    if lname == "date_trunc" {
        reject_named(&lname, arg_names)?;
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        return resolve_date_trunc(scope, args, agg, params);
    }
    // GROUPING(c1, …, ck) — the grouping-sets membership function (spec/design/aggregates.md §12).
    // It is not an aggregate (no DISTINCT/FILTER — those already errored 42809 above) and only
    // resolves inside a grouped query, so it is intercepted before the by-name dispatch.
    if lname == "grouping" {
        reject_named(&lname, arg_names)?;
        return resolve_grouping(scope, args, star, agg, params);
    }
    // `jsonb_set` / `jsonb_set_lax` / `jsonb_insert` (json-sql-functions.md §2) take a jsonb target,
    // a text[] path (a bare `'{a,b}'` literal adapts, like `#>`), a jsonb new value, an optional
    // boolean flag, and (jsonb_set_lax) an optional null_value_treatment text. Hand-resolved (like the
    // accessor operators) — the text[] + adapting-literal + text-default signature is outside the
    // catalog family mold — but with PostgreSQL's parameter names, so named notation works.
    if lname == "jsonb_set" || lname == "jsonb_set_lax" || lname == "jsonb_insert" {
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        let mode = if lname == "jsonb_insert" {
            json::PathSetMode::Insert
        } else {
            json::PathSetMode::Set
        };
        let lax = lname == "jsonb_set_lax";
        return resolve_jsonb_set_insert(scope, &lname, mode, lax, args, arg_names, agg, params);
    }
    // `json_object` / `jsonb_object` (json-sql-functions.md §2) build an object from one text[] of
    // alternating keys/values, or two text[] (keys, values). Hand-resolved (the text[] arg + adapting
    // literal are outside the catalog family mold), like jsonb_set.
    // The JSON-image functions (json-sql-functions.md §2.2) carry their argument's static type to
    // eval (a composite's field names key its members), so they are hand-resolved: `row_to_json`
    // takes any composite (the catalog has no `record` family); `to_json` / `to_jsonb` /
    // `array_to_json` / `json_scalar` keep their catalog rows as data. `JSON_SCALAR(expr)` is
    // PostgreSQL's JSCTOR_JSON_SCALAR, the same conversion as `to_json`.
    let image = match lname.as_str() {
        "to_json" => Some(JsonImageFunc::ToJson),
        "to_jsonb" => Some(JsonImageFunc::ToJsonb),
        "array_to_json" => Some(JsonImageFunc::ArrayToJson),
        "row_to_json" => Some(JsonImageFunc::RowToJson),
        "json_scalar" => Some(JsonImageFunc::JsonScalar),
        _ => None,
    };
    if let Some(func) = image {
        reject_named(&lname, arg_names)?;
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        return resolve_json_image(scope, func, args, agg, params);
    }
    if lname == "json_object" || lname == "jsonb_object" {
        reject_named(&lname, arg_names)?;
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        return resolve_json_object(scope, &lname, lname == "json_object", args, agg, params);
    }
    // The scalar jsonpath query functions (P2, jsonpath.md §5): `(target jsonb, path jsonpath
    // [, vars jsonb [, silent boolean]])` and their `_tz` forms. Hand-resolved (the jsonpath arg +
    // adapting-literal are outside the catalog family mold).
    let base = lname.strip_suffix("_tz").unwrap_or(&lname);
    if let Some(kind) = match base {
        "jsonb_path_exists" => Some(JsonPathFnKind::Exists),
        "jsonb_path_query_first" => Some(JsonPathFnKind::QueryFirst),
        "jsonb_path_query_array" => Some(JsonPathFnKind::QueryArray),
        "jsonb_path_match" => Some(JsonPathFnKind::Match),
        _ => None,
    } {
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        let tz = base.len() != lname.len();
        return resolve_jsonpath_fn(scope, &lname, kind, tz, args, arg_names, agg, params);
    }
    // The enum support functions (enum.md §6): `anyenum` slots, resolved by hand (the argument
    // supplies only its enum type).
    if matches!(lname.as_str(), "enum_first" | "enum_last" | "enum_range") {
        reject_named(&lname, arg_names)?;
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        return resolve_enum_func(scope, &lname, args, agg, params);
    }
    // Otherwise the registry (the catalog descriptor tables) decides whether the name is an
    // aggregate, a scalar function, or undefined — no hand-written name lists (extensibility.md §5).
    if is_agg {
        reject_named(&lname, arg_names)?;
        let before = collected_agg_count(agg);
        let out = resolve_aggregate(
            scope, &lname, args, star, distinct, filter, agg_order, agg, params,
        )?;
        reject_outer_level_aggregate(agg, before)?;
        return Ok(out);
    }
    // The array <-> text conversions (array-functions.md §15): array_to_string's anyarray slot binds
    // no result type and string_to_array's text[] result is not scalar, so both have their own
    // resolver (ahead of the generic polymorphic path, which cannot adapt their text slots).
    if lname == "array_to_string" || lname == "string_to_array" {
        reject_named(&lname, arg_names)?;
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        return resolve_array_text_func(scope, &lname, args, agg, params);
    }
    // The polymorphic array functions (array-functions.md §2) are also kind="function", so they
    // must be intercepted BEFORE the generic scalar path — their `anyarray`/`anyelement` slots need
    // §2 unification, which `lookup_scalar_overload`'s exact-family match cannot do.
    if reserved_of(scope).is_array_func(&lname) {
        reject_named(&lname, arg_names)?;
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        return resolve_array_func(scope, &lname, args, agg, params);
    }
    if reserved_of(scope).is_range_func(&lname) {
        reject_named(&lname, arg_names)?;
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        return resolve_range_func(scope, &lname, args, agg, params);
    }
    // A range CONSTRUCTOR (range-functions.md §2): a call whose name is a range type name/alias.
    // Like the array/range functions it is kind="function", so it must be intercepted BEFORE the
    // generic scalar path (its concrete-range result + element coercion are not the family-matched
    // scalar mold).
    if is_range_ctor_name(&lname) {
        reject_named(&lname, arg_names)?;
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        return resolve_range_ctor(scope, &lname, args, agg, params);
    }
    // The regex scalar functions (regex.md §8) are kind="function" too, but return text / text[] via
    // a dedicated RegexFunc node — the scalar-result path cannot carry the array result — so they are
    // intercepted before it, like the array/range functions above.
    if matches!(
        lname.as_str(),
        "regexp_replace"
            | "regexp_match"
            | "regexp_like"
            | "regexp_count"
            | "regexp_substr"
            | "regexp_instr"
            | "regexp_split_to_array"
    ) {
        reject_named(&lname, arg_names)?;
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        return resolve_regex_func(scope, &lname, args, agg, params);
    }
    // `div(a, b)` — the truncated (toward zero) integer quotient of two numerics, at scale 0 (PG
    // div(numeric, numeric)). Resolver-routed because the catalog name "div" already belongs to the
    // `/` operator (verify.rb keys uniqueness on [name, arg_families], so a function row would clash
    // with the `/` decimal row). Accepts integer + decimal operands (integers promote to numeric, as
    // PG does); a float/other operand → 42883. Two-arg only; else fall through to 42883.
    if lname == "div" && args.len() == 2 {
        reject_named(&lname, arg_names)?;
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        return resolve_div(scope, args, agg, params);
    }
    // `gcd(a, b)` / `lcm(a, b)` — resolver-routed for the same integer-promotion the arithmetic
    // operators do (a function row's "promoted" result would take only the first operand's width).
    // EXACT/in-contract; integer → promoted integer, a decimal operand → numeric.
    if (lname == "gcd" || lname == "lcm") && args.len() == 2 {
        reject_named(&lname, arg_names)?;
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        return resolve_gcd_lcm(scope, &lname, args, agg, params);
    }
    // `width_bucket(op, low, high, count)` — resolver-routed so the three value operands reconcile
    // across the integer/decimal families PG's implicit casts span (all-integer or mixed
    // integer/decimal → numeric; all-float → float, a numeric literal adapting to a float operand).
    // count must be integer. result int4.
    if lname == "width_bucket" && args.len() == 4 {
        reject_named(&lname, arg_names)?;
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        return resolve_width_bucket(scope, args, agg, params);
    }
    // `width_bucket(operand, thresholds)` — the array-threshold variant (array-functions.md §14):
    // a binary search over a sorted thresholds array, its operand paired with the array's element
    // type like a quantified comparison.
    if lname == "width_bucket" && args.len() == 2 {
        reject_named(&lname, arg_names)?;
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        return resolve_width_bucket_array(scope, &args[0], &args[1], agg, params);
    }
    // `mod(a, b)` is the function spelling of the `%` (mod) operator (catalog name "mod") — route it
    // to the SAME arithmetic machinery so mod() and % are observably identical (promotion, the
    // integer/decimal/float kernels, 22012/22003). PG's mod() is integer/numeric only; jed
    // additionally accepts mod(float), the `%`-over-float extension (oracle_overrides.toml). Only the
    // two-arg form is mod(); any other arity falls through to 42883.
    if lname == "mod" && args.len() == 2 {
        reject_named(&lname, arg_names)?;
        if star {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "* is only valid as the argument of COUNT",
            ));
        }
        return resolve_binary(scope, BinaryOp::Mod, &args[0], &args[1], agg, params);
    }
    if let Some(g) = generic {
        g.set(true);
        return Err(no_func_overload(name));
    }
    // A built-in scalar function OR a host-registered one (extensibility.md §4.2 — a host-only name
    // routes here too; `resolve_scalar_func` tries the built-in catalog first, then the host
    // registry). A built-in scalar row has no parameter names, so a call in named notation reaches
    // the host functions of the name alone (extensibility.md §4.2.7).
    if reserved_of(scope).is_scalar_func(&lname)
        || scope.catalog.host_registry().has_function(&lname)
    {
        if named_call(arg_names) && scope.catalog.host_registry().has_function(&lname) {
            return resolve_host_only_call(
                scope, &lname, args, arg_names, star, variadic, agg, params,
            );
        }
        reject_named(&lname, arg_names)?;
        return resolve_scalar_func(scope, &lname, args, star, agg, params);
    }
    Err(EngineError::new(
        SqlState::UndefinedFunction,
        format!("function does not exist: {name}"),
    )
    .hinted(error_hint::FUNCTION_NO_MATCH))
}

/// Resolve `regexp_replace`/`regexp_match` (regex.md §8) and the Oracle-compat `regexp_like`/
/// `regexp_count`/`regexp_substr`/`regexp_instr` (regex.md §8b) → a [`RExpr::RegexFunc`] whose result
/// type lives in the surrounding [`ResolvedType`]. All are STRICT (NULL arg propagates). The text
/// slots (source, pattern, flags) require text-or-null; the numeric slots (start/N/endoption/subexpr)
/// require integer-or-null (a non-integer is 42883, jed's strict-typing stance). A constant pattern
/// is precompiled once here (the precompilation contract, regex.md §5) — but only when the
/// case-insensitive `i` flag is statically known (the flags arg absent or a constant).
pub(crate) fn resolve_regex_func(
    scope: &Scope,
    name: &str, // the exact (folded) name
    args: &[Expr],
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    // (func, flags arg index, the integer-typed argument positions) per name + arity. Source(0) and
    // pattern(1) are always text; everything else is an integer except the flags slot (regex.md §8b).
    let (func, flags_idx, int_positions): (RegexFunc, Option<usize>, &[usize]) =
        match (name, args.len()) {
            ("regexp_replace", 3) => (RegexFunc::Replace, None, &[]),
            ("regexp_replace", 4) => (RegexFunc::Replace, Some(3), &[]),
            ("regexp_match", 2) => (RegexFunc::Match, None, &[]),
            ("regexp_match", 3) => (RegexFunc::Match, Some(2), &[]),
            ("regexp_like", 2) => (RegexFunc::Like, None, &[]),
            ("regexp_like", 3) => (RegexFunc::Like, Some(2), &[]),
            ("regexp_count", 2) => (RegexFunc::Count, None, &[]),
            ("regexp_count", 3) => (RegexFunc::Count, None, &[2]),
            ("regexp_count", 4) => (RegexFunc::Count, Some(3), &[2]),
            ("regexp_substr", 2) => (RegexFunc::Substr, None, &[]),
            ("regexp_substr", 3) => (RegexFunc::Substr, None, &[2]),
            ("regexp_substr", 4) => (RegexFunc::Substr, None, &[2, 3]),
            ("regexp_substr", 5) => (RegexFunc::Substr, Some(4), &[2, 3]),
            ("regexp_substr", 6) => (RegexFunc::Substr, Some(4), &[2, 3, 5]),
            ("regexp_instr", 2) => (RegexFunc::Instr, None, &[]),
            ("regexp_instr", 3) => (RegexFunc::Instr, None, &[2]),
            ("regexp_instr", 4) => (RegexFunc::Instr, None, &[2, 3]),
            ("regexp_instr", 5) => (RegexFunc::Instr, None, &[2, 3, 4]),
            ("regexp_instr", 6) => (RegexFunc::Instr, Some(5), &[2, 3, 4]),
            ("regexp_instr", 7) => (RegexFunc::Instr, Some(5), &[2, 3, 4, 6]),
            ("regexp_split_to_array", 2) => (RegexFunc::SplitToArray, None, &[]),
            ("regexp_split_to_array", 3) => (RegexFunc::SplitToArray, Some(2), &[]),
            // The set-returning forms (regex.md §8c), reached from `resolve_srf` only.
            ("regexp_matches", 2) => (RegexFunc::Matches, None, &[]),
            ("regexp_matches", 3) => (RegexFunc::Matches, Some(2), &[]),
            ("regexp_split_to_table", 2) => (RegexFunc::SplitToTable, None, &[]),
            ("regexp_split_to_table", 3) => (RegexFunc::SplitToTable, Some(2), &[]),
            _ => return Err(no_func_overload(name)),
        };
    let mut rargs = Vec::with_capacity(args.len());
    for (i, a) in args.iter().enumerate() {
        if int_positions.contains(&i) {
            let (r, t) = resolve(scope, a, Some(ScalarType::Int64), agg, params)?;
            require_int_or_null(&t, name)?;
            rargs.push(r);
        } else {
            let (r, t) = text_operand(resolve(scope, a, Some(ScalarType::Text), agg, params)?);
            require_text_or_null(&t)?;
            rargs.push(r);
        }
    }
    regex_func_node(scope, func, flags_idx, rargs, params)
}

/// Build the [`RExpr::RegexFunc`] node over resolved arguments (source and pattern at 0 and 1, the
/// flags at `flags_idx`): precompile a constant pattern and pick the result type. Shared by the
/// regexp_* functions and the regex `substring(text, text)` overload (regex.md §8d).
pub(crate) fn regex_func_node(
    scope: &Scope,
    func: RegexFunc,
    flags_idx: Option<usize>,
    rargs: Vec<RExpr>,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    // Precompile a constant pattern (rargs[1]) once, folding it for a statically-constant `i` flag.
    let insensitive = match flags_idx.map(|i| &rargs[i]) {
        Some(RExpr::ConstText(f)) => Some(f.contains('i')),
        None => Some(false),
        Some(_) => None, // non-constant flags: defer compilation (and the `i` decision) to eval.
    };
    // The SIMILAR substring precompiles its matcher from a constant pattern and escape (§8f.3).
    // A NULL constant subject makes the call NULL without translating, as PostgreSQL's strict SQL
    // function folds before it inlines.
    let similar = match (func, &rargs[0], &rargs[1], rargs.get(2)) {
        (RegexFunc::SimilarSubstring, RExpr::ConstNull, _, _) => None,
        (RegexFunc::SimilarSubstring, _, RExpr::ConstText(pat), Some(RExpr::ConstText(esc))) => {
            Some(crate::regex::SimilarMatcher::compile(pat, esc)?)
        }
        _ => None,
    };
    let program = match (&rargs[1], insensitive) {
        _ if func == RegexFunc::SimilarSubstring => None,
        (RExpr::ConstText(pat), Some(insensitive)) => {
            let pat = if insensitive {
                let prop = scope.catalog.session.env.property();
                crate::regex::fold_pattern(pat, prop)
            } else {
                pat.clone()
            };
            Some(crate::regex::compile(&pat)?)
        }
        _ => None,
    };
    // A precompiled program carries the one-shot `compile_charged` cost flag mutated on first eval, so
    // a reused plan would under-charge the 2nd+ execute — never cache such a plan.
    if program.is_some() || similar.is_some() {
        params.uncacheable = true;
        params.attempt_unsafe = true;
    }
    let result = match func {
        RegexFunc::Replace
        | RegexFunc::Substr
        | RegexFunc::Substring
        | RegexFunc::SimilarSubstring => ResolvedType::Text,
        RegexFunc::Match | RegexFunc::SplitToArray | RegexFunc::SplitToTable => {
            ResolvedType::Array(Box::new(ResolvedType::Text))
        }
        // The SRF transport: an array of the per-match text[] captures (the SRF types its column).
        RegexFunc::Matches => {
            ResolvedType::Array(Box::new(ResolvedType::Array(Box::new(ResolvedType::Text))))
        }
        RegexFunc::Like => ResolvedType::Bool,
        RegexFunc::Count | RegexFunc::Instr => ResolvedType::Int(ScalarType::Int32),
    };
    Ok((
        RExpr::RegexFunc {
            func,
            args: rargs,
            program: program.map(Box::new),
            similar: similar.map(Box::new),
            compile_charged: std::cell::Cell::new(false),
        },
        result,
    ))
}

/// The 42804 PostgreSQL raises when array_to_string's anyarray operand is untyped.
fn untyped_array_operand() -> EngineError {
    EngineError::new(
        SqlState::DatatypeMismatch,
        "could not determine polymorphic type because input has type unknown",
    )
}

/// Resolve `array_to_string(anyarray, text [, text])` / `string_to_array(text, text [, text])`
/// (array-functions.md §15). The text slots take a `text` hint, so a bare string literal, an untyped
/// NULL, or a bare `$N` adapts to text; any other type is 42883. array_to_string's first argument
/// must be an array: an untyped operand there leaves the polymorphic type undetermined (42804,
/// PostgreSQL), and a non-array is 42883.
pub(crate) fn resolve_array_text_func(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    if args.len() != 2 && args.len() != 3 {
        return Err(no_func_overload(name));
    }
    let to_string = name == "array_to_string";
    let mut rargs = Vec::with_capacity(args.len());
    for (i, a) in args.iter().enumerate() {
        if i == 0 && to_string {
            // An untyped operand (a bare string literal or `$N`) cannot bind the polymorphic type.
            if matches!(a, Expr::Literal(Literal::Text(_), _) | Expr::Param(_, _)) {
                return Err(untyped_array_operand());
            }
            let (r, t) = resolve(scope, a, None, agg, params)?;
            match t {
                ResolvedType::Array(_) => {}
                ResolvedType::Null => return Err(untyped_array_operand()),
                _ => return Err(no_func_overload(name)),
            }
            rargs.push(r);
            continue;
        }
        let (r, t) = text_operand(resolve(scope, a, Some(ScalarType::Text), agg, params)?);
        if !matches!(t, ResolvedType::Text | ResolvedType::Null) {
            return Err(no_func_overload(name));
        }
        rargs.push(r);
    }
    let result = if to_string {
        ResolvedType::Text
    } else {
        ResolvedType::Array(Box::new(ResolvedType::Text))
    };
    // The overload's catalog volatility: array_to_string is stable (a timestamptz element renders
    // in the session zone, as in PostgreSQL), so it neither folds nor enters an index;
    // string_to_array is immutable.
    let immutable = reserved_of(scope)
        .scalar_func_desc_arity(name, args.len())
        .is_some_and(|d| d.volatility == "immutable");
    params.nonimmutable |= !immutable;
    Ok((
        RExpr::ArrayFunc {
            func: array_func_id(name),
            args: rargs,
            immutable,
        },
        result,
    ))
}

/// A numeric regexp_* argument (start/N/endoption/subexpr, regex.md §8b) must be an integer type, or
/// a bare NULL literal (which short-circuits the whole call to NULL at eval). A non-integer operand
/// is 42883 — jed's strict-typing stance rather than PG's implicit text→int cast.
pub(crate) fn require_int_or_null(ty: &ResolvedType, name: &str) -> Result<()> {
    match ty {
        ResolvedType::Int(_) | ResolvedType::Null => Ok(()),
        _ => Err(no_func_overload(name)),
    }
}

/// Named notation is only valid for a function that declares parameter names. Reject it on any
/// other function — PG's "function ... has no parameter named X" (42883).
/// Resolve `enum_first` / `enum_last` / `enum_range` (spec/design/enum.md §6, the catalog's
/// `anyenum` rows). Every argument must be of one enum type — an untyped NULL leaves its slot to the
/// other argument, and a bare string literal beside an enum argument reads as that enum (PostgreSQL's
/// unknown); an argument of no enum type at all (an untyped literal alone included) is `42883`. The
/// node is stable and never folded: it reads the label table of the statement's catalog.
fn resolve_enum_func(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let func = match (name, args.len()) {
        ("enum_first", 1) => EnumFunc::First,
        ("enum_last", 1) => EnumFunc::Last,
        ("enum_range", 1) => EnumFunc::Range,
        ("enum_range", 2) => EnumFunc::RangeBetween,
        _ => return Err(no_func_overload(name)),
    };
    let mut nodes = Vec::with_capacity(args.len());
    let mut types = Vec::with_capacity(args.len());
    for a in args {
        let (n, t) = resolve(scope, a, None, agg, params)?;
        nodes.push(n);
        types.push(t);
    }
    let Some(et) = types.iter().find_map(|t| match t {
        ResolvedType::Enum(e) => Some(e.clone()),
        _ => None,
    }) else {
        return Err(no_func_overload(name));
    };
    for (i, a) in args.iter().enumerate() {
        match (&types[i], a) {
            (ResolvedType::Enum(e), _) if e.name == et.name => {}
            (ResolvedType::Null, _) => {}
            (ResolvedType::Text, Expr::Literal(Literal::Text(s), pos)) => {
                nodes[i] = RExpr::ConstEnum(et.parse(s).map_err(|e| e.with_position(pos.0))?);
            }
            _ => return Err(no_func_overload(name)),
        }
    }
    let result = match func {
        EnumFunc::First | EnumFunc::Last => ResolvedType::Enum(et.clone()),
        EnumFunc::Range | EnumFunc::RangeBetween => {
            ResolvedType::Array(Box::new(ResolvedType::Enum(et.clone())))
        }
    };
    params.nonimmutable = true;
    Ok((
        RExpr::EnumFunc {
            func,
            ty: et,
            args: nodes,
        },
        result,
    ))
}

pub(crate) fn reject_named(name: &str, arg_names: Option<&[Option<String>]>) -> Result<()> {
    if let Some(names) = arg_names
        && let Some(Some(pn)) = names.iter().find(|n| n.is_some())
    {
        return Err(EngineError::new(
            SqlState::UndefinedFunction,
            format!("function {name} has no parameter named \"{pn}\""),
        )
        .hinted(error_hint::FUNCTION_NO_MATCH));
    }
    Ok(())
}

impl ReservedTier {
    /// The lone scalar-function catalog row of this `name` (e.g. make_interval). Reads the
    /// named/default/family metadata for named-notation resolution (functions.md §11) from the
    /// registry's reserved tier (CLAUDE.md §5) rather than re-hardcoding it.
    pub(crate) fn scalar_func_desc(&self, name: &str) -> Option<&'static OperatorDesc> {
        self.function_row(name, None)
    }

    /// The scalar-function catalog row of this `name` with the given `arity` — for a named function
    /// overloaded on arity (make_timestamptz: a 6-arg session-zone form + a 7-arg explicit-zone
    /// form), so named-notation resolution reads the right slot list (functions.md §11).
    pub(crate) fn scalar_func_desc_arity(
        &self,
        name: &str,
        arity: usize,
    ) -> Option<&'static OperatorDesc> {
        self.function_row(name, Some(arity))
    }
}

/// The type context offered to an untyped literal in a function-argument slot of `family`, so it
/// adapts (functions.md §11): an integer slot offers i64, a float slot offers f64 (so a
/// bare `0`/`1.5` becomes f64 for `secs`), a text slot offers text (so a bare `'UTC'` adapts to the
/// `make_timestamptz` `timezone` slot). Other families offer no hint (the literal keeps its default
/// family, and the slot type-check catches a mismatch).
pub(crate) fn family_hint(family: &str) -> Option<ScalarType> {
    match family {
        "integer" => Some(ScalarType::Int64),
        "float" => Some(ScalarType::Float64),
        "text" => Some(ScalarType::Text),
        _ => None,
    }
}

/// Materialize a catalog DEFAULT (an integer-literal string, verify.rb-checked) as an `Expr` so
/// an omitted trailing argument resolves through the normal literal path — adapting to its slot's
/// family (e.g. "0" → f64 for `secs`). functions.md §11.
pub(crate) fn default_expr(lit: &str) -> Expr {
    let n: i64 = lit
        .parse()
        .expect("catalog arg_defaults are integer literals (verify.rb)");
    Expr::Literal(Literal::Int(n), SrcPos::NONE)
}

/// Place a call's positional + named arguments into a function's parameter slots by PostgreSQL's
/// named-notation rules (functions.md §11): positional args fill their index in order; each named
/// arg goes to its `param_names` slot (matched byte-exactly on the folded name). An unfilled slot is
/// `None` — the caller fills it from a default or rejects it. Errors: 42601 a positional arg after a
/// named one (also caught at parse) or a duplicated name; 42883 an unknown parameter name or too many
/// arguments (no matching overload). Shared by the catalog path (`normalize_named_args`) and the
/// hand-resolved named functions (`jsonb_set` / `jsonb_set_lax` / `jsonb_insert`).
pub(crate) fn place_named_args(
    fname: &str,
    param_names: &[&str],
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
) -> Result<Vec<Option<Expr>>> {
    let arity = param_names.len();
    let mut slots: Vec<Option<Expr>> = vec![None; arity];
    let mut seen_named = false;
    for (i, a) in args.iter().enumerate() {
        match arg_names.and_then(|ns| ns[i].as_ref()) {
            None => {
                if seen_named {
                    return Err(EngineError::new(
                        SqlState::SyntaxError,
                        "positional argument cannot follow named argument",
                    ));
                }
                if i >= arity {
                    return Err(no_func_overload(fname)); // too many positional arguments
                }
                slots[i] = Some(a.clone());
            }
            Some(pn) => {
                seen_named = true;
                let idx = param_names.iter().position(|p| p == pn).ok_or_else(|| {
                    EngineError::new(
                        SqlState::UndefinedFunction,
                        format!("function {fname} has no parameter named \"{pn}\""),
                    )
                    .hinted(error_hint::FUNCTION_NO_MATCH)
                })?;
                if slots[idx].is_some() {
                    return Err(EngineError::new(
                        SqlState::SyntaxError,
                        format!("argument name \"{pn}\" used more than once"),
                    ));
                }
                slots[idx] = Some(a.clone());
            }
        }
    }
    Ok(slots)
}

/// Map a call's positional + named arguments onto a function's positional parameter slots,
/// filling omitted trailing slots from `desc.arg_defaults` (PostgreSQL named notation + DEFAULTs,
/// functions.md §11). Returns the positional `Expr` vector of length `desc.arity`. Errors: those of
/// [`place_named_args`], plus 42883 for a missing non-defaulted slot (no matching overload).
pub(crate) fn normalize_named_args(
    desc: &OperatorDesc,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
) -> Result<Vec<Expr>> {
    let arity = desc.arity as usize;
    debug_assert_eq!(desc.arg_names.len(), arity);
    let slots = place_named_args(desc.name, desc.arg_names, args, arg_names)?;
    let first_defaulted = arity - desc.arg_defaults.len();
    let mut out = Vec::with_capacity(arity);
    for (i, slot) in slots.into_iter().enumerate() {
        match slot {
            Some(e) => out.push(e),
            None if i >= first_defaulted => {
                out.push(default_expr(desc.arg_defaults[i - first_defaulted]))
            }
            None => return Err(no_func_overload(desc.name)), // missing required argument
        }
    }
    Ok(out)
}

/// Resolve `make_interval(years, months, weeks, days, hours, mins, secs)` — the engine's first
/// named + defaulted function (functions.md §11). Normalize named/positional args + defaults onto
/// the seven slots, resolve each with its declared family as the type hint (so a bare numeric
/// literal adapts to the `f64` `secs` slot), and emit a `MakeInterval` node. The arguments
/// keep their families (no promotion); a wrong family in a slot is 42883.
pub(crate) fn resolve_make_interval(
    scope: &Scope,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    star: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    if star {
        return Err(EngineError::new(
            SqlState::SyntaxError,
            "* is only valid as the argument of COUNT",
        ));
    }
    let desc = reserved_of(scope)
        .scalar_func_desc("make_interval")
        .expect("make_interval is in the catalog");
    let positional = normalize_named_args(desc, args, arg_names)?;
    let mut rargs = Vec::with_capacity(positional.len());
    for (i, e) in positional.iter().enumerate() {
        let fam = desc.arg_families[i];
        let (r, t) = resolve(scope, e, family_hint(fam), agg, params)?;
        // Type-check the resolved arg against its declared family. A NULL adapts (NULL
        // propagates). A f32 `secs` is read at its own width and widened losslessly to f64
        // at eval (no Cast node — so the cost matches the f64 case and the Go/TS cores).
        let ok = matches!(t, ResolvedType::Null)
            || (fam == "integer" && matches!(t, ResolvedType::Int(_)))
            || (fam == "float" && matches!(t, ResolvedType::Float(_)));
        if !ok {
            return Err(no_func_overload("make_interval"));
        }
        rargs.push(r);
    }
    Ok((
        RExpr::ScalarFunc {
            func: ScalarFunc::MakeInterval,
            args: rargs,
            result: ScalarType::Interval,
            immutable: desc.volatility == "immutable",
            volatile: desc.volatility == "volatile",
            kreg: None,
        },
        ResolvedType::Interval,
    ))
}

/// Resolve `make_timestamp(year, month, mday, hour, min, sec)` /
/// `make_timestamptz(…[, timezone])` — the named (but un-defaulted) make_interval siblings
/// (functions.md §11). `make_timestamptz` is overloaded on arity: a 6-arg form (interpret in the
/// session zone) and a 7-arg form (an explicit `timezone` text). The right overload is chosen by
/// whether the call supplies a 7th positional argument or names the `timezone` parameter; the
/// chosen catalog row then drives named-notation normalization (unknown name / too many / missing
/// required → 42883, a positional-after-named or duplicate → 42601). Each slot resolves with its
/// declared family as the type hint (a bare numeric literal adapts to the `f64` `sec` slot, a bare
/// string to the `text` `timezone` slot); a wrong family in a slot is 42883.
pub(crate) fn resolve_make_timestamp(
    scope: &Scope,
    name: &str, // "make_timestamp" | "make_timestamptz" | "make_date" | "make_time"
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    star: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    if star {
        return Err(EngineError::new(
            SqlState::SyntaxError,
            "* is only valid as the argument of COUNT",
        ));
    }
    let is_tz = name == "make_timestamptz";
    // Pick the overload: the 7-arg explicit-zone form is selected by a 7th positional argument or a
    // named `timezone`; otherwise the 6-arg form. make_timestamp has only the 6-arg form and
    // make_date only its 3-arg (year, month, day) form.
    let arity = if name == "make_date" || name == "make_time" {
        3
    } else if is_tz {
        let positional = args
            .iter()
            .enumerate()
            .filter(|(i, _)| arg_names.and_then(|ns| ns[*i].as_ref()).is_none())
            .count();
        let names_timezone =
            arg_names.is_some_and(|ns| ns.iter().flatten().any(|n| n == "timezone"));
        if positional > 6 || names_timezone {
            7
        } else {
            6
        }
    } else {
        6
    };
    let desc = reserved_of(scope)
        .scalar_func_desc_arity(name, arity)
        .ok_or_else(|| no_func_overload(name))?;
    let positional = normalize_named_args(desc, args, arg_names)?;
    let mut rargs = Vec::with_capacity(positional.len());
    for (i, e) in positional.iter().enumerate() {
        let fam = desc.arg_families[i];
        let (r, t) = resolve(scope, e, family_hint(fam), agg, params)?;
        // Type-check the resolved arg against its declared family. A NULL adapts (propagates). A
        // f32 `sec` is read at its own width and widened losslessly to f64 at eval (no Cast node, so
        // the cost matches the f64 case and the Go/TS cores).
        let ok = matches!(t, ResolvedType::Null)
            || (fam == "integer" && matches!(t, ResolvedType::Int(_)))
            || (fam == "float" && matches!(t, ResolvedType::Float(_)))
            || (fam == "text" && matches!(t, ResolvedType::Text));
        if !ok {
            return Err(no_func_overload(name));
        }
        rargs.push(r);
    }
    if is_tz {
        if rargs.len() == 7 {
            params.note_index_zone(&rargs[6], &scope.catalog.session.env)?;
        } else {
            params.nonimmutable = true;
        }
    } else {
        params.nonimmutable |= desc.volatility != "immutable";
        params.attempt_unsafe |= desc.volatility == "volatile";
    }
    let (func, result) = if name == "make_date" {
        (ScalarFunc::MakeDate, ScalarType::Date)
    } else if name == "make_time" {
        (ScalarFunc::MakeTime, ScalarType::Time)
    } else if is_tz {
        (ScalarFunc::MakeTimestamptz, ScalarType::Timestamptz)
    } else {
        (ScalarFunc::MakeTimestamp, ScalarType::Timestamp)
    };
    Ok((
        RExpr::ScalarFunc {
            func,
            args: rargs,
            result,
            immutable: !is_tz && desc.volatility == "immutable",
            volatile: false,
            kreg: None,
        },
        resolved_type_of(result),
    ))
}

/// Convert `make_interval`'s `secs` (double precision) to a microsecond count: one correctly-
/// rounded multiply, rounded half-away-from-zero to i64 (the engine's one mode — interval.md /
/// float.md §6). A non-finite or out-of-i64-range product traps 22008 (interval out of range),
/// matching PG. The result stays in-contract (the multiply + round are deterministic).
pub(crate) fn f64_to_micros(secs: f64) -> Result<i64> {
    let p = (secs * 1_000_000.0_f64).round(); // round-half-away-from-zero (f64::round)
    // 2^63 = 9_223_372_036_854_775_808.0 is the first f64 strictly above i64::MAX.
    if !p.is_finite() || !(-9_223_372_036_854_775_808.0..9_223_372_036_854_775_808.0).contains(&p) {
        return Err(EngineError::new(
            SqlState::DatetimeFieldOverflow,
            "interval out of range",
        ));
    }
    Ok(p as i64)
}

/// Resolve a scalar-function call (abs/round) into a per-row `ScalarFunc` node. Unlike an
/// aggregate it is legal in any context, so its arguments resolve in the SAME `agg` context
/// (a nested aggregate is still collected in a projection and 42803 in WHERE). The overload is
/// picked by the argument families; no match is 42883. spec/design/functions.md §9.
pub(crate) fn resolve_scalar_func(
    scope: &Scope,
    name: &str, // the exact (folded) name
    args: &[Expr],
    star: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    if star {
        return Err(EngineError::new(
            SqlState::SyntaxError,
            "* is only valid as the argument of COUNT",
        ));
    }
    // A view body depends on the sequence a constant sequence-function argument names
    // (spec/design/views.md §6).
    if matches!(name, "nextval" | "currval" | "setval")
        && let Some(Expr::Literal(Literal::Text(text), _)) = args.first()
    {
        scope.catalog.trace_sequence(text)?;
    }
    let (rargs, tys) = resolve_args_unhinted(scope, args, agg, params)?;
    resolve_scalar_func_over(scope, name, args, rargs, tys, agg, params)
}

/// Resolve each argument with no hint ([`resolve_arg`]), in a small frame: it is on the recursive
/// path of nested function calls (cost.md §7.1).
#[inline(never)]
fn resolve_args_unhinted(
    scope: &Scope,
    args: &[Expr],
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(Vec<RExpr>, Vec<ResolvedType>)> {
    let mut rargs = Vec::with_capacity(args.len());
    let mut tys = Vec::with_capacity(args.len());
    for a in args {
        let (r, t) = resolve_arg(scope, a, None, agg, params)?;
        rargs.push(r);
        tys.push(t);
    }
    Ok((rargs, tys))
}

/// [`resolve_scalar_func`] over its resolved arguments: the overload and the node.
#[inline(never)]
fn resolve_scalar_func_over(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    mut rargs: Vec<RExpr>,
    tys: Vec<ResolvedType>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    // Pick the overload by argument families, its result type by the catalog `result` code, and
    // its kernel id by name (extensibility.md §5) — replacing the old hand-written (name,
    // arg-types) result match + name→variant match. abs's "promoted" gives the operand's own type
    // (its boundary range-checks for integers; its width for floats, the only `promoted` float fn);
    // round's decimal/integer overloads return numeric, its float overloads f64; the remaining
    // float functions return f64; the uuid extractors/generators return their catalog scalar id.
    // A built-in overload wins over any host overload of the same signature (extensibility.md §4.2),
    // so the built-in catalog is consulted first; a host function is reached only when no built-in
    // matches (a host-only name, or a host overload over a signature the built-in name does not
    // accept).
    if let Some(desc) = reserved_of(scope).select_scalar_overload(name, &tys)? {
        return adopt_scalar_overload(scope, name, args, desc, rargs, tys, None, agg, params);
    }
    // Host-registered scalar function (extensibility.md §4.2): exact signature, no implicit
    // promotion. `id` indexes the frozen registry; the kernel is reached by id at eval. A function
    // with defaults or a variadic parameter takes the call in the form its notation gives it
    // (extensibility.md §4.2.7).
    let registry = scope.catalog.host_registry();
    let forms = call_forms(registry, name, tys.len(), None, false);
    let sig_of = |k: usize| forms[k].arg_types.as_ref();
    if let Some(k) = host_exact_sig_match(&sig_of, &form_indexes(&forms), &tys) {
        return finish_host_call(scope, name, &forms[k], rargs, None, false, params);
    }
    // No signature matches as written: the cheapest implicit argument coercions select among the
    // built-in and host overloads (arg-coercion.md §4) — sqrt(2) takes sqrt(decimal), sin(1)
    // sin(float), a host f(i64) an i32 argument.
    if let Some(r) = resolve_coerced_call_with(
        scope, name, args, &forms, true, false, &mut rargs, &tys, agg, params,
    )? {
        return Ok(r);
    }
    // No overload takes the bare string literals as text, so retry with them unknown-typed, as
    // PostgreSQL types them (functions.md §9.1): sha256('abc') reads 'abc' as bytea input. The
    // built-in overloads are tried first, then the host-registered functions.
    if let Some(literals) = bare_string_literals(args) {
        if let Some(desc) =
            reserved_of(scope).select_unknown_overload(name, &tys, Some(&literals))?
        {
            return adopt_scalar_overload(
                scope,
                name,
                args,
                desc,
                rargs,
                tys,
                Some(&literals),
                agg,
                params,
            );
        }
        if let Some(r) = resolve_host_literal_call(
            scope, name, args, &forms, rargs, &tys, &literals, false, agg, params,
        )? {
            return Ok(r);
        }
    }
    Err(no_func_overload(name))
}

/// The host half of the bare-string-literal retry (functions.md §9.1): the host functions of the
/// call's name and arity whose declared type matches every typed argument exactly, an untyped
/// `NULL` / `$N` matching any slot and a bare string literal any slot whose family it can be read as.
/// Among several, the host unknown-position rule (categories and preferred types, host-types.md §6.2)
/// picks one (42725 otherwise). The selected function's
/// unknown arguments then adopt their slots' types. `Ok(None)` when no host function matches.
#[allow(clippy::too_many_arguments)]
pub(crate) fn resolve_host_literal_call(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    forms: &[HostCallForm],
    mut rargs: Vec<RExpr>,
    tys: &[ResolvedType],
    literals: &[bool],
    op: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<Option<(RExpr, ResolvedType)>> {
    let sig_of = |k: usize| forms[k].arg_types.as_ref();
    let gen_of = |k: usize| forms[k].generic.as_deref();
    let tf = |k: usize| forms[k].tier;
    let tier_of: Option<&dyn Fn(usize) -> usize> = forms_tiered(forms).then_some(&tf);
    let Some((k, call)) = match_host_literal(
        scope,
        name,
        args,
        &form_indexes(forms),
        &sig_of,
        &gen_of,
        &mut rargs,
        tys,
        literals,
        op,
        agg,
        params,
        tier_of,
    )?
    else {
        return Ok(None);
    };
    finish_host_call(scope, name, &forms[k], rargs, call, op, params).map(Some)
}

/// [`match_host_literal`] over candidates of more than one tier (builtin-registration.md D1 item 3,
/// D12 item 4): the earliest component with a candidate decides a call with unknown arguments
/// alone, 42725 included; a later one, a database's definitions last, is tried only when every
/// earlier one has none.
#[allow(clippy::too_many_arguments)]
#[inline(never)]
fn match_host_literal_tiered<'r>(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    cands: &[usize],
    sig_of: &dyn Fn(usize) -> &'r [SigType],
    gen_of: &dyn Fn(usize) -> Option<&'r GenericSig>,
    rargs: &mut [RExpr],
    tys: &[ResolvedType],
    literals: &[bool],
    op: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
    tier_of: &dyn Fn(usize) -> usize,
) -> Result<Option<(usize, Option<GenericCall>)>> {
    let mut tiers: Vec<usize> = cands.iter().map(|&id| tier_of(id)).collect();
    tiers.sort_unstable();
    tiers.dedup();
    for t in tiers {
        let within: Vec<usize> = cands
            .iter()
            .copied()
            .filter(|&id| tier_of(id) == t)
            .collect();
        let r = match_host_literal(
            scope, name, args, &within, sig_of, gen_of, rargs, tys, literals, op, agg, params, None,
        )?;
        if r.is_some() {
            return Ok(r);
        }
    }
    Ok(None)
}

/// [`resolve_host_literal_call`]'s matching over candidates whose argument types `sig_of` reads (a
/// host call form's or a host aggregate's — extensibility.md §4.2.3, §4.2.7), and whose generic
/// signatures `gen_of` reads (none for the host aggregates): the chosen candidate, its
/// unknown arguments adopted into `rargs`, and for a generic one its per-call types
/// (extensibility.md §4.2.6). `Ok(None)` when none matches.
#[allow(clippy::too_many_arguments)]
pub(crate) fn match_host_literal<'r>(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    cands: &[usize],
    sig_of: &dyn Fn(usize) -> &'r [SigType],
    gen_of: &dyn Fn(usize) -> Option<&'r GenericSig>,
    rargs: &mut [RExpr],
    tys: &[ResolvedType],
    literals: &[bool],
    op: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
    tier_of: Option<&dyn Fn(usize) -> usize>,
) -> Result<Option<(usize, Option<GenericCall>)>> {
    if let Some(tf) = tier_of {
        return match_host_literal_tiered(
            scope, name, args, cands, sig_of, gen_of, rargs, tys, literals, op, agg, params, tf,
        );
    }
    let registry = scope.catalog.host_registry();
    let unknown: Vec<bool> = (0..args.len())
        .map(|i| literals[i] || matches!(tys[i], ResolvedType::Null))
        .collect();
    let mut ids: Vec<usize> = Vec::new();
    let mut pairs: Vec<Vec<(u8, bool)>> = Vec::new();
    let mut exact: Vec<usize> = Vec::new();
    let mut gens: Vec<(usize, Box<GenericBinding>)> = Vec::new();
    let mut cargs: Option<Vec<GenCallArg>> = None;
    for &id in cands {
        if let Some(g) = gen_of(id) {
            let cargs = cargs.get_or_insert_with(|| gen_call_args(args, tys));
            if let Some(b) = bind_generic(registry, g, cargs, true) {
                ids.push(id);
                pairs.push(slot_pairs(registry, &g.slots));
                exact.push(b.exact);
                gens.push((id, b));
            }
            continue;
        }
        let arg_types = sig_of(id);
        let matched = arg_types.iter().enumerate().all(|(i, slot)| {
            if literals[i] {
                // A literal is read by a host type's input, or a scalar family's.
                slot.is_host()
                    || arg_family(&resolved_type_of(slot.scalar())).is_some_and(literal_adapts)
            } else {
                unknown[i] || sig_of_resolved(&tys[i]).is_some_and(|t| &t == slot)
            }
        });
        if matched {
            ids.push(id);
            pairs.push(
                arg_types
                    .iter()
                    .map(|t| sig_category(registry, t))
                    .collect(),
            );
            exact.push((0..args.len()).filter(|&i| !unknown[i]).count());
        }
    }
    if ids.is_empty() {
        return Ok(None);
    }
    if !gens.is_empty() {
        (ids, pairs) = most_exact(ids, pairs, &exact);
    }
    // A host operator with every operand unknown-typed weighs the symbol's built-in operators too,
    // as PostgreSQL's candidate set holds them.
    let extra = if op && !unknown.contains(&false) {
        builtin_operator_slots(reserved_of(scope), name)
    } else {
        Vec::new()
    };
    let Some(k) = pick_host_unknown_candidate(&pairs, &unknown, &extra) else {
        return Err(ambiguous_func_overload(name));
    };
    let id = ids[k];
    if let Some(at) = gens.iter().position(|(g, _)| *g == id) {
        let (_, b) = gens.swap_remove(at);
        let sig = gen_of(id).expect("a generic candidate");
        let cargs = cargs.expect("bound above");
        let (_, call) = adopt_generic(scope, name, args, sig, b, &cargs, rargs, tys, agg, params)?;
        return Ok(Some((id, Some(call))));
    }
    for (i, slot) in sig_of(id).iter().enumerate() {
        if !unknown[i] {
            continue;
        }
        // The literal becomes the input of its slot's type (22P02 on malformed input).
        adopt_host_slot(
            scope,
            &args[i],
            literals[i],
            slot,
            &mut rargs[i],
            agg,
            params,
        )?;
    }
    Ok(Some((id, None)))
}

/// Keep the candidates with the most positions an argument fills with its own type (PostgreSQL's
/// `func_select_candidate` first step), a polymorphic slot never counting: among tied host
/// candidates of which one is generic (extensibility.md §4.2.6), a concrete `f(i32, i32)` is
/// preferred over `f(anyelement, anyelement)` for an i32 pair.
fn most_exact<T>(ids: Vec<usize>, pairs: Vec<T>, exact: &[usize]) -> (Vec<usize>, Vec<T>) {
    let best = exact.iter().copied().max().unwrap_or(0);
    std::iter::zip(ids, pairs)
        .zip(exact)
        .filter(|(_, n)| **n == best)
        .map(|(p, _)| p)
        .unzip()
}

/// PostgreSQL's `func_select_candidate` unknown-position rule over host candidates' slots as
/// (category, preferred) pairs (host-types.md §6.2; a concrete candidate's declared types, a
/// generic one's `slot_pairs`), with `extra` the slots of built-in candidates that take part too (a host
/// operator's symbol's built-in rows, when every operand is unknown): at each unknown position the
/// category is `S` when any candidate's slot there is a string type, else the one category every
/// slot there shares (a conflict is ambiguous); candidates whose slot there is of another category
/// are dropped, and when some slot there is a preferred type, so are those whose slot is not. The
/// index of the one host candidate left, or `None` when the call is ambiguous (42725) — a built-in
/// candidate left included, which jed's built-in resolution has already declined.
pub(crate) fn pick_host_unknown_candidate(
    candidates: &[Vec<(u8, bool)>],
    unknown: &[bool],
    extra: &[Vec<(u8, bool)>],
) -> Option<usize> {
    if candidates.len() == 1 && extra.is_empty() {
        return Some(0);
    }
    let mut pairs: Vec<Vec<(u8, bool)>> = candidates.to_vec();
    pairs.extend(extra.iter().cloned());
    pick_category_candidate(&pairs, unknown).filter(|&k| k < candidates.len())
}

/// `func_select_candidate`'s unknown-position narrowing over each candidate's slot (category,
/// preferred) pairs ([`pick_host_unknown_candidate`]): the index of the one candidate left.
pub(crate) fn pick_category_candidate(
    candidates: &[Vec<(u8, bool)>],
    unknown: &[bool],
) -> Option<usize> {
    let mut category = vec![0u8; unknown.len()];
    let mut preferred = vec![false; unknown.len()];
    for i in 0..unknown.len() {
        if !unknown[i] {
            continue;
        }
        let mut conflict = false;
        for (k, c) in candidates.iter().enumerate() {
            let (cat, pref) = c[i];
            if k == 0 {
                (category[i], preferred[i]) = (cat, pref);
            } else if cat == category[i] {
                preferred[i] = preferred[i] || pref;
            } else if cat == b'S' {
                // The string category always wins when a candidate offers it.
                (category[i], preferred[i]) = (cat, pref);
            } else {
                conflict = true;
            }
        }
        if conflict && category[i] != b'S' {
            return None;
        }
    }
    let mut kept = None;
    for (k, c) in candidates.iter().enumerate() {
        let keep = (0..unknown.len())
            .all(|i| !unknown[i] || (c[i].0 == category[i] && (!preferred[i] || c[i].1)));
        if keep {
            if kept.is_some() {
                return None;
            }
            kept = Some(k);
        }
    }
    kept
}

/// The slot (category, preferred) pairs of the built-in binary operators spelled `symbol`, the
/// candidates PostgreSQL weighs beside a host operator's when every operand is unknown-typed.
pub(crate) fn builtin_operator_slots(tier: &ReservedTier, symbol: &str) -> Vec<Vec<(u8, bool)>> {
    tier.symbol_rows(symbol)
        .iter()
        .filter(|o| o.arg_families.len() == 2)
        .map(|o| o.arg_families.iter().map(|f| family_category(f)).collect())
        .collect()
}

/// A catalog family's (category, preferred) pair: a polymorphic family is a pseudo-type
/// (PostgreSQL's category `P`), any other family its default member type's pair.
pub(crate) fn family_category(fam: &str) -> (u8, bool) {
    if fam.starts_with("any") {
        return (b'P', false);
    }
    family_param_type(fam).map_or((b'U', false), scalar_category)
}

/// Where one argument of a call comes from, for the argument-coercion pass (arg-coercion.md §4): a
/// typed value (`None` for a container), a bare numeric constant — which may also take the literal
/// rows of the cost table — or an unknown-typed bare `NULL` / `$N` (functions.md §9.1).
#[derive(Clone)]
pub(crate) enum ArgSource {
    Typed(Option<ScalarType>),
    /// A typed value of a host type.
    Host(SigType),
    IntLiteral(i64),
    DecimalLiteral,
    Unknown,
}

pub(crate) fn arg_source(e: &Expr, t: &ResolvedType) -> ArgSource {
    match (e, t) {
        (_, ResolvedType::Null) => ArgSource::Unknown,
        (Expr::Literal(Literal::Int(v), _), _) => ArgSource::IntLiteral(*v),
        (Expr::Literal(Literal::Decimal(_), _), _) => ArgSource::DecimalLiteral,
        (_, ResolvedType::Host(h)) => ArgSource::Host(SigType::of_entry(h)),
        _ => ArgSource::Typed(resolved_to_scalar(t)),
    }
}

/// The cheapest coercion of `src` into a type `accept` admits, from the ARG_COERCIONS cost table
/// (arg-coercion.md §3): the target type and its cost, the first row in table order on a tie.
/// A literal also takes the rows of its default type (i64, decimal); an integer constant takes a
/// narrower integer type only when its value fits. Its own type is not considered here.
pub(crate) fn cheapest_coercion(
    src: &ArgSource,
    accept: impl Fn(ScalarType) -> bool,
) -> Option<(u32, ScalarType)> {
    let (own, literal) = match src {
        ArgSource::Typed(Some(t)) => (*t, None),
        ArgSource::IntLiteral(_) => (ScalarType::Int64, Some("integer_literal")),
        ArgSource::DecimalLiteral => (ScalarType::Decimal, Some("decimal_literal")),
        ArgSource::Typed(None) | ArgSource::Host(_) | ArgSource::Unknown => return None,
    };
    let mut best: Option<(u32, ScalarType)> = None;
    for row in ARG_COERCIONS {
        if row.from != own.canonical_name() && Some(row.from) != literal {
            continue;
        }
        let Some(to) = ScalarType::from_name(row.to) else {
            continue;
        };
        if !accept(to) {
            continue;
        }
        if let ArgSource::IntLiteral(v) = src
            && matches!(to, ScalarType::Int16 | ScalarType::Int32)
            && !to.in_range(*v)
        {
            continue;
        }
        if best.is_none_or(|(c, _)| row.cost < c) {
            best = Some((row.cost, to));
        }
    }
    best
}

/// Dedicated numeric resolvers retain their NULL and result-width rules. Integer values
/// enter the decimal kernel only through the shared argument-coercion table; conversion
/// stays inside the kernel, without an extra cast node or evaluation charge.
pub(crate) fn decimal_argument(t: &ResolvedType) -> bool {
    matches!(t, ResolvedType::Decimal | ResolvedType::Null)
        || cheapest_coercion(&ArgSource::Typed(resolved_to_scalar(t)), |to| {
            to.is_decimal()
        })
        .is_some()
}

/// One overload considered by the coercion pass: a built-in catalog row or a host function (by
/// registry id), its total score, and the type each coerced position converts to.
pub(crate) struct CoercedCandidate {
    pub(crate) builtin: Option<&'static OperatorDesc>,
    pub(crate) host: Option<usize>,
    score: u32,
    targets: Vec<Option<ScalarType>>,
    /// Per position, the registered implicit host cast that converts it (host-types.md §6.2).
    casts: Vec<Option<crate::host_type::HostCastEntry>>,
    /// A generic host function's binding (extensibility.md §4.2.6), `None` otherwise; `call` is its
    /// per-call types once adopted.
    gen_bind: Option<Box<GenericBinding>>,
    pub(crate) call: Option<GenericCall>,
}

/// Score a built-in row against the call (arg-coercion.md §4): a family slot costs 0 for any member
/// type, `any`, or an unknown-typed argument, else the cheapest row into one of its member types. A
/// host-registered argument fits a slot through the one registered implicit cast into a member type,
/// at the cast's coercion cost (host-types.md §5.2). `None` when some position is not admitted.
fn score_builtin(
    registry: &crate::extension::ExtensionRegistry,
    desc: &'static OperatorDesc,
    srcs: &[ArgSource],
    tys: &[ResolvedType],
) -> Option<CoercedCandidate> {
    let mut score: u32 = 0;
    let mut targets = Vec::with_capacity(srcs.len());
    let mut casts = Vec::new();
    for (i, slot) in desc.arg_families.iter().enumerate() {
        if matches!(srcs[i], ArgSource::Unknown) || family_matches(slot, &tys[i]) {
            targets.push(None);
            continue;
        }
        if let (ArgSource::Host(sig), ResolvedType::Host(h)) = (&srcs[i], &tys[i])
            && sig.is_host()
        {
            let hc = host_slot_cast(registry, h, slot)?;
            if casts.is_empty() {
                casts = vec![None; srcs.len()];
            }
            score = score.saturating_add(hc.cost);
            casts[i] = Some(hc.clone());
            targets.push(None);
            continue;
        }
        let (cost, to) = cheapest_coercion(&srcs[i], |to| {
            arg_family(&resolved_type_of(to)) == Some(*slot)
        })?;
        score += cost;
        targets.push(Some(to));
    }
    Some(CoercedCandidate {
        builtin: Some(desc),
        host: None,
        score,
        targets,
        casts,
        gen_bind: None,
        call: None,
    })
}

impl ArgSource {
    /// A typed source's signature type; `None` for an unknown or container argument. A literal is
    /// its default type.
    pub(crate) fn sig(&self) -> Option<SigType> {
        match self {
            ArgSource::Host(h) => Some(h.clone()),
            ArgSource::Typed(t) => t.map(SigType::Scalar),
            ArgSource::IntLiteral(_) => Some(SigType::Scalar(ScalarType::Int64)),
            ArgSource::DecimalLiteral => Some(SigType::Scalar(ScalarType::Decimal)),
            ArgSource::Unknown => None,
        }
    }
}

/// Score a host function against the call: a host slot names one type, which only that type, or
/// an unknown-typed argument (functions.md §9.1), matches at 0; a registered implicit cast into it
/// costs the cast's coercion cost ([`HostCast::cost`](crate::HostCast::cost), builtin-registration.md
/// D9).
fn score_host(
    registry: &crate::extension::ExtensionRegistry,
    id: usize,
    arg_types: &[SigType],
    srcs: &[ArgSource],
    tys: &[ResolvedType],
) -> Option<CoercedCandidate> {
    let mut score: u32 = 0;
    let mut targets = Vec::with_capacity(srcs.len());
    let mut casts = Vec::with_capacity(srcs.len());
    for (i, (src, slot)) in srcs.iter().zip(arg_types).enumerate() {
        casts.push(None);
        if matches!(src, ArgSource::Unknown) {
            targets.push(None);
            continue;
        }
        let own = src.sig();
        if own.as_ref() == Some(slot) {
            targets.push(None);
            continue;
        }
        if matches!(src, ArgSource::Typed(None)) {
            // A catalog type's value reaches a slot only through a database's implicit catalog
            // cast (builtin-registration.md D12b).
            let hc = registry.hosts.catalog_cast(
                &tys[i],
                &sig_resolved(registry, slot),
                crate::host_type::CastContext::Implicit,
            )?;
            score = score.saturating_add(hc.cost);
            *casts.last_mut().expect("pushed") = Some(hc.clone());
            targets.push(None);
            continue;
        }
        if slot.is_host() || matches!(src, ArgSource::Host(_)) {
            let hc = own
                .as_ref()
                .and_then(|o| registry.hosts.implicit_cast(o, slot))?;
            score = score.saturating_add(hc.cost);
            *casts.last_mut().expect("pushed") = Some(hc.clone());
            targets.push(None);
            continue;
        }
        let (cost, to) = cheapest_coercion(src, |to| to == slot.scalar())?;
        score += cost;
        targets.push(Some(to));
    }
    Some(CoercedCandidate {
        builtin: None,
        host: Some(id),
        score,
        targets,
        casts,
        gen_bind: None,
        call: None,
    })
}

/// The argument-coercion pass (arg-coercion.md §4), reached when no built-in row and no host
/// signature matches the call as written. Every built-in row of the call's name and arity (when
/// `builtins`) and every host form (extensibility.md §4.2.7) is scored by the summed cost of its
/// coercions; the minimum wins. Among tied candidates a built-in beats a host function, the §9.1
/// unknown-position rule picks among the tied built-ins (or, with none, the host rule of
/// host-types.md §6.2 among the tied host functions), and anything still tied is 42725. Over host
/// candidates alone it is a host operator's pass (`op`, extensibility.md §4.2.2) or that of a call
/// only host functions can take. `Ok(None)` when no candidate admits the call.
#[allow(clippy::too_many_arguments)]
pub(crate) fn resolve_coerced_call_with(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    forms: &[HostCallForm],
    builtins: bool,
    op: bool,
    rargs: &mut Vec<RExpr>,
    tys: &[ResolvedType],
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<Option<(RExpr, ResolvedType)>> {
    let sig_of = |k: usize| forms[k].arg_types.as_ref();
    let gen_of = |k: usize| forms[k].generic.as_deref();
    let tf = |k: usize| forms[k].tier;
    let tier_of: Option<&dyn Fn(usize) -> usize> = forms_tiered(forms).then_some(&tf);
    let Some((chosen, tys)) = match_coerced(
        scope,
        name,
        args,
        &form_indexes(forms),
        &sig_of,
        &gen_of,
        builtins,
        op,
        rargs,
        tys,
        agg,
        params,
        tier_of,
    )?
    else {
        return Ok(None);
    };
    let rargs = std::mem::take(rargs);
    if let Some(desc) = chosen.builtin {
        return adopt_scalar_overload(scope, name, args, desc, rargs, tys, None, agg, params)
            .map(Some);
    }
    let k = chosen.host.expect("a host candidate");
    finish_host_call(scope, name, &forms[k], rargs, chosen.call, op, params).map(Some)
}

/// The coercion pass of [`resolve_coerced_call_with`] over the built-in rows (when `builtins`) and
/// the host candidates `host_ids`, whose argument types `sig_of` reads (a host call form's or a host
/// aggregate's — extensibility.md §4.2.3, §4.2.7) and whose generic signatures `gen_of` reads (bound
/// by [`bind_generic`], extensibility.md §4.2.6; none for the host aggregates): the chosen candidate
/// and the argument types after its coercions, `rargs` rewritten for them (a re-resolved literal, a
/// cast node, an unknown argument adopting its host slot). `Ok(None)` when no candidate admits the
/// call.
#[allow(clippy::too_many_arguments)]
pub(crate) fn match_coerced<'r>(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    host_ids: &[usize],
    sig_of: &dyn Fn(usize) -> &'r [SigType],
    gen_of: &dyn Fn(usize) -> Option<&'r GenericSig>,
    builtins: bool,
    op: bool,
    rargs: &mut [RExpr],
    tys: &[ResolvedType],
    agg: &mut AggCtx,
    params: &mut ParamTypes,
    tier_of: Option<&dyn Fn(usize) -> usize>,
) -> Result<Option<(CoercedCandidate, Vec<ResolvedType>)>> {
    let srcs: Vec<ArgSource> = std::iter::zip(args, tys)
        .map(|(e, t)| arg_source(e, t))
        .collect();
    let registry = scope.catalog.host_registry();
    let mut cands: Vec<CoercedCandidate> = if builtins {
        registry
            .reserved_tier()
            .function_rows(name)
            .iter()
            .filter(|o| o.arg_families.len() == args.len())
            .filter_map(|o| score_builtin(registry, o, &srcs, tys))
            .collect()
    } else {
        Vec::new()
    };
    let mut cargs: Option<Vec<GenCallArg>> = None;
    for &id in host_ids {
        if let Some(g) = gen_of(id) {
            let cargs = cargs.get_or_insert_with(|| gen_call_args(args, tys));
            if let Some(b) = bind_generic(registry, g, cargs, false) {
                cands.push(CoercedCandidate {
                    builtin: None,
                    host: Some(id),
                    score: b.score,
                    targets: Vec::new(),
                    casts: Vec::new(),
                    gen_bind: Some(b),
                    call: None,
                });
            }
            continue;
        }
        if let Some(c) = score_host(registry, id, sig_of(id), &srcs, tys) {
            cands.push(c);
        }
    }
    let Some(min) = cands.iter().map(|c| c.score).min() else {
        return Ok(None);
    };
    cands.retain(|c| c.score == min);
    if cands.iter().any(|c| c.builtin.is_some()) {
        cands.retain(|c| c.builtin.is_some());
    } else if let Some(tf) = tier_of
        && cands.len() > 1
    {
        // A tie between components goes to the earliest: a later component, a database's
        // definitions included, changes resolution only by a strictly cheaper match (D1 item 2,
        // D12 item 4).
        let tier = |c: &CoercedCandidate| tf(c.host.expect("a host candidate"));
        let earliest = cands.iter().map(tier).min().expect("a candidate");
        cands.retain(|c| tier(c) == earliest);
    }
    let unknown: Vec<bool> = srcs
        .iter()
        .map(|s| matches!(s, ArgSource::Unknown))
        .collect();
    let chosen = if cands.len() == 1 {
        cands.pop().expect("one candidate")
    } else if cands[0].builtin.is_some() {
        let descs: Vec<&'static OperatorDesc> =
            cands.iter().map(|c| c.builtin.expect("built-in")).collect();
        let pick = pick_by_unknown_positions(name, descs, &unknown)?;
        cands
            .into_iter()
            .find(|c| std::ptr::eq(c.builtin.expect("built-in"), pick))
            .expect("the picked candidate")
    } else {
        if cands.iter().any(|c| c.gen_bind.is_some()) {
            cands = most_exact_coerced(cands, sig_of, &srcs, &unknown);
        }
        let pairs: Vec<Vec<(u8, bool)>> = cands
            .iter()
            .map(|c| {
                let id = c.host.expect("a host candidate");
                match gen_of(id) {
                    Some(g) if c.gen_bind.is_some() => slot_pairs(registry, &g.slots),
                    _ => sig_of(id)
                        .iter()
                        .map(|t| sig_category(registry, t))
                        .collect(),
                }
            })
            .collect();
        let extra = if op && !unknown.contains(&false) {
            builtin_operator_slots(reserved_of(scope), name)
        } else {
            Vec::new()
        };
        let Some(k) = pick_host_unknown_candidate(&pairs, &unknown, &extra) else {
            return Err(ambiguous_func_overload(name));
        };
        cands.swap_remove(k)
    };
    if chosen.gen_bind.is_some() {
        // A generic function's binding converts its arguments and decides its result
        // (extensibility.md §4.2.6).
        return adopt_coerced_generic(
            scope, name, args, gen_of, chosen, cargs, rargs, tys, agg, params,
        )
        .map(Some);
    }
    let mut tys = tys.to_vec();
    // Adopt the coerced types. A bare numeric constant is resolved again in its slot's type (an
    // f64 or f32 float slot, a narrower host integer), as literal adaptation; an integer bound for
    // a decimal slot, and a value, stay as resolved and convert inside the call (nothing charged).
    for (i, target) in chosen.targets.iter().enumerate() {
        if let Some(Some(hc)) = chosen.casts.get(i) {
            let arg = std::mem::replace(&mut rargs[i], RExpr::ConstNull);
            rargs[i] = host_cast_node(registry, hc, arg);
            tys[i] = hc.target_type(registry);
            note_host_call(params, registry, hc.func);
            continue;
        }
        let Some(to) = *target else { continue };
        let literal = matches!(
            srcs[i],
            ArgSource::IntLiteral(_) | ArgSource::DecimalLiteral
        );
        if literal && !to.is_decimal() {
            let (r, t) = resolve(scope, &args[i], Some(to), agg, params)?;
            rargs[i] = r;
            tys[i] = t;
        } else if tys[i] == ResolvedType::Bpchar && to.is_text() {
            // bpchar → text strips the trailing spaces (bpchar.md §7), so unlike the numeric
            // coercions it is a real cast node ahead of the call (charged as a cast).
            let arg = std::mem::replace(&mut rargs[i], RExpr::ConstNull);
            rargs[i] = cast_to_text(arg, ResolvedType::Bpchar, ScalarType::Text, None, params)?;
            tys[i] = ResolvedType::Text;
        } else {
            tys[i] = resolved_type_of(to);
        }
    }
    if chosen.builtin.is_some() {
        return Ok(Some((chosen, tys)));
    }
    let id = chosen.host.expect("a host candidate");
    // An unknown-typed argument adopts its slot's declared type (functions.md §9.1).
    for (i, slot) in sig_of(id).iter().enumerate() {
        if unknown[i] {
            tys[i] = adopt_unknown_arg(
                scope,
                &args[i],
                sig_col_type(registry, slot),
                &mut rargs[i],
                params,
            )?;
        }
    }
    Ok(Some((chosen, tys)))
}

/// [`match_coerced`]'s adoption of a chosen generic candidate (extensibility.md §4.2.6): its binding
/// converts the arguments and decides the result. Its own never-inlined frame, off the recursive
/// resolve path of a concrete call (spec/design/cost.md §7.1).
#[inline(never)]
#[allow(clippy::too_many_arguments)]
fn adopt_coerced_generic<'r>(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    gen_of: &dyn Fn(usize) -> Option<&'r GenericSig>,
    mut chosen: CoercedCandidate,
    cargs: Option<Vec<GenCallArg>>,
    rargs: &mut [RExpr],
    tys: &[ResolvedType],
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(CoercedCandidate, Vec<ResolvedType>)> {
    let id = chosen.host.expect("a host candidate");
    let sig = gen_of(id).expect("a generic candidate");
    let b = chosen.gen_bind.take().expect("a generic candidate");
    let cargs = cargs.expect("bound in the pass");
    let (ctys, call) = adopt_generic(scope, name, args, sig, b, &cargs, rargs, tys, agg, params)?;
    chosen.call = Some(call);
    Ok((chosen, ctys))
}

/// [`most_exact`] over the coercion pass's tied host candidates: a concrete candidate counts the
/// typed arguments of its slots' own types, a generic one its binding's count.
fn most_exact_coerced<'r>(
    cands: Vec<CoercedCandidate>,
    sig_of: &dyn Fn(usize) -> &'r [SigType],
    srcs: &[ArgSource],
    unknown: &[bool],
) -> Vec<CoercedCandidate> {
    let counts: Vec<usize> = cands
        .iter()
        .map(|c| match &c.gen_bind {
            Some(b) => b.exact,
            None => sig_of(c.host.expect("a host candidate"))
                .iter()
                .enumerate()
                .filter(|(i, slot)| !unknown[*i] && srcs[*i].sig().as_ref() == Some(*slot))
                .count(),
        })
        .collect();
    let ids: Vec<usize> = (0..cands.len()).collect();
    most_exact(ids, cands, &counts).1
}

/// Which arguments are bare string literals (`'…'`, not a typed literal or a cast), or `None` when
/// there are none.
pub(crate) fn bare_string_literals(args: &[Expr]) -> Option<Vec<bool>> {
    let marks: Vec<bool> = args
        .iter()
        .map(|a| matches!(a, Expr::Literal(Literal::Text(_), _)))
        .collect();
    marks.contains(&true).then_some(marks)
}

/// Build the call node for a selected built-in overload. An unknown-typed argument first adopts its
/// slot's family (functions.md §9.1): a bare `$N`, or a bare string literal marked in `literals`, is
/// re-resolved with that family's type (recording a `$N`'s type, input-converting a literal); a bare
/// NULL stays a NULL node of that type.
#[allow(clippy::too_many_arguments)]
fn adopt_scalar_overload(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    desc: &'static OperatorDesc,
    mut rargs: Vec<RExpr>,
    mut tys: Vec<ResolvedType>,
    literals: Option<&[bool]>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    for (i, t) in tys.iter_mut().enumerate() {
        let literal = literals.is_some_and(|l| l[i]);
        if !matches!(t, ResolvedType::Null) && !literal {
            continue;
        }
        let Some(st) = family_param_type(desc.arg_families[i]) else {
            continue;
        };
        if literal || matches!(args[i], Expr::Param(_, _)) {
            let (r, rt) = resolve(scope, &args[i], Some(st), agg, params)?;
            rargs[i] = r;
            *t = rt;
        } else {
            *t = resolved_type_of(st);
        }
    }
    // The regex overload substring(text, text) (regex.md §8d) runs on the RegexFunc node, which owns
    // pattern precompilation and the regex cost units.
    if name == "substring" && desc.arg_families == ["text", "text"] {
        return regex_func_node(scope, RegexFunc::Substring, None, rargs, params);
    }
    // The SIMILAR overload substring(text, text, text) (regex.md §8f.3), on the same node.
    if name == "substring" && desc.arg_families == ["text", "text", "text"] {
        return regex_func_node(scope, RegexFunc::SimilarSubstring, None, rargs, params);
    }
    // Catalog volatility is executable admission data. date_part's epoch overload
    // is refined by its constant field, without erasing dependencies of either child.
    let epoch = name == "date_part"
        && matches!(rargs.first(), Some(RExpr::ConstText(f)) if f.eq_ignore_ascii_case("epoch"));
    params.nonimmutable |= desc.volatility != "immutable" && !epoch;
    params.attempt_unsafe |= desc.volatility == "volatile";
    let result = scalar_result_type(desc.result, &tys);
    let mut func = scalar_func_id(name);
    // PostgreSQL's to_char has int4 and int8 overloads (a smallint widens to int4); they differ
    // in EEEE, so the i64 overload is its own kernel.
    if func == ScalarFunc::ToChar && matches!(tys[0], ResolvedType::Int(ScalarType::Int64)) {
        func = ScalarFunc::ToCharInt8;
    }
    // Promote float arguments to f64 when the function computes at f64 (every float
    // overload except `abs(f32)`, which keeps its width). The eval then sees one width.
    let widen_args = !matches!(func, ScalarFunc::Abs);
    if widen_args && result == ScalarType::Float64 {
        rargs = rargs
            .into_iter()
            .zip(tys.iter())
            .map(|(r, t)| widen_float_to_f64(r, t))
            .collect();
    }
    Ok((
        RExpr::ScalarFunc {
            func,
            args: rargs,
            result,
            immutable: desc.volatility == "immutable",
            volatile: desc.volatility == "volatile",
            kreg: None,
        },
        resolved_type_of(result),
    ))
}

/// Whether a VARIADIC function's FIXED parameter (concat_ws's separator, format's format string)
/// admits an argument of type `t`: its family, or an untyped NULL, which is the NULL of that family
/// (functions.md §9.1).
fn fixed_slot_matches(slot: &str, t: &ResolvedType) -> bool {
    matches!(t, ResolvedType::Null) || family_matches(slot, t)
}

/// The 42804 raised when a `VARIADIC` operand is not an array (array-functions.md §12 / §7).
pub(crate) fn variadic_not_array() -> EngineError {
    EngineError::new(
        SqlState::DatatypeMismatch,
        "VARIADIC argument must be an array",
    )
}

/// Resolve a VARIADIC scalar-function call (num_nulls / num_nonnulls — array-functions.md §12).
/// The lone catalog row's last parameter is variadic; the call is EITHER a spread of trailing
/// arguments OR (with the `VARIADIC` keyword) a single array passed directly. Non-strict
/// (`null = "none"`): the resolved node carries no blanket NULL short-circuit. Builds an
/// `RExpr::Variadic` node; the result type is the catalog `result` (i32 here), independent of
/// the arguments.
pub(crate) fn resolve_variadic_func(
    scope: &Scope,
    name: &str, // the exact (folded) name
    args: &[Expr],
    star: bool,
    variadic: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    if star {
        return Err(EngineError::new(
            SqlState::SyntaxError,
            "* is only valid as the argument of COUNT",
        ));
    }
    let desc = reserved_of(scope)
        .scalar_func_desc(name)
        .expect("a variadic function is in the catalog");
    let k = desc.arity as usize; // declared parameter count (the last is variadic)
    let var_family = desc.arg_families[k - 1]; // the variadic element family (last slot)

    let mut rargs = Vec::with_capacity(args.len());
    let mut rtys = Vec::with_capacity(args.len());
    if variadic {
        // VARIADIC-array form: exactly `k` args (the fixed params + the one array). The fixed
        // params match their concrete families; the last operand MUST be an array (else 42804).
        if args.len() != k {
            return Err(no_func_overload(name));
        }
        for (i, a) in args.iter().enumerate() {
            // A fixed parameter offers its family's literal hint (format($1, …) types $1 text).
            let hint = if i + 1 < k {
                family_hint(desc.arg_families[i])
            } else {
                None
            };
            let (r, t) = resolve_arg(scope, a, hint, agg, params)?;
            let (r, t) = if i + 1 < k && desc.arg_families[i] == "text" {
                text_operand((r, t))
            } else {
                (r, t)
            };
            if i + 1 == k {
                // the variadic (array) operand
                match &t {
                    ResolvedType::Array(elem) => {
                        // "any" accepts any element type; a concrete variadic family must match.
                        if var_family != "any" && !family_matches(var_family, elem) {
                            return Err(no_func_overload(name));
                        }
                    }
                    // A non-array operand (incl. a bare untyped NULL) is 42804 — PG's exact code.
                    _ => return Err(variadic_not_array()),
                }
            } else if !fixed_slot_matches(desc.arg_families[i], &t) {
                return Err(no_func_overload(name));
            }
            rargs.push(r);
            rtys.push(t);
        }
    } else {
        // Spread form: at least `k` args (so a variadic function needs ≥1 variadic arg —
        // num_nulls() is 42883). The json builders and `format` are the exceptions: a ZERO-arg
        // spread is valid (json_build_array() → [], format('x') — PostgreSQL's one-argument
        // format(text) row), so their floor is the fixed-param count (k-1). The fixed params match
        // their concrete families; every argument from the variadic slot onward matches the
        // variadic element family ("any" ⇒ all).
        let min_args = if json_build_classify(name).is_some() || name == "format" {
            k - 1
        } else {
            k
        };
        if args.len() < min_args {
            return Err(no_func_overload(name));
        }
        for (i, a) in args.iter().enumerate() {
            let hint = if i + 1 < k {
                family_hint(desc.arg_families[i])
            } else {
                None
            };
            let slot = if i < k - 1 {
                desc.arg_families[i]
            } else {
                var_family
            };
            let (r, t) = resolve_arg(scope, a, hint, agg, params)?;
            // A text slot reads a bpchar argument stripped (bpchar.md §7); an "any" slot keeps it.
            let (r, t) = if slot == "text" {
                text_operand((r, t))
            } else {
                (r, t)
            };
            if !(if i < k - 1 {
                fixed_slot_matches(slot, &t)
            } else {
                family_matches(slot, &t)
            }) {
                return Err(no_func_overload(name));
            }
            rargs.push(r);
            rtys.push(t);
        }
    }

    let result = scalar_result_type(desc.result, &[]);
    // Catalog volatility is persisted-index admission data (concat / concat_ws / format are STABLE,
    // as in PostgreSQL — index-dependencies.md).
    params.nonimmutable |= desc.volatility != "immutable";
    params.attempt_unsafe |= desc.volatility == "volatile";
    // The json/jsonb builders share the spread/array-form validation above but their own eval node
    // and a json/jsonb result; the count functions (num_nulls/num_nonnulls) keep RExpr::Variadic.
    if let Some((kind, json)) = json_build_classify(name) {
        // A timestamptz argument renders in the session zone (json-sql-functions.md §2.2).
        params.nonimmutable |= rtys.iter().any(ResolvedType::contains_timestamptz);
        return Ok((
            RExpr::JsonBuild {
                kind,
                json,
                args: rargs,
                array_form: variadic,
                tys: rtys,
            },
            resolved_type_of(result),
        ));
    }
    Ok((
        RExpr::Variadic {
            func: variadic_func_id(name),
            args: rargs,
            array_form: variadic,
            immutable: desc.volatility == "immutable",
        },
        resolved_type_of(result),
    ))
}

/// Classify a VARIADIC json/jsonb builder name → (kind, is-json). `None` for the count functions.
pub(crate) fn json_build_classify(name: &str) -> Option<(JsonBuildKind, bool)> {
    match name {
        "jsonb_build_array" => Some((JsonBuildKind::Array, false)),
        "json_build_array" => Some((JsonBuildKind::Array, true)),
        "jsonb_build_object" => Some((JsonBuildKind::Object, false)),
        "json_build_object" => Some((JsonBuildKind::Object, true)),
        _ => None,
    }
}

/// The 42803 raised for a non-aggregated column outside an aggregate with no GROUP BY.
pub(crate) fn grouping_error_column(name: &str) -> EngineError {
    EngineError::new(
        SqlState::GroupingError,
        format!(
            "column {name} must appear in the GROUP BY clause or be used in an aggregate function"
        ),
    )
}

/// A resolved select list: the evaluable projections and, per output column, its name, type,
/// collation derivation, and typmod.
pub(crate) type Projections = (
    Vec<RExpr>,
    Vec<String>,
    Vec<ResolvedType>,
    Vec<Deriv>,
    Vec<Typmod>,
);

/// Resolve `SELECT` items against the FROM scope into evaluable projections (any result type
/// is allowed in the select list, including boolean — `SELECT a = b`), each paired with its
/// output column name (spec/design/grammar.md §8) and collation derivation (spec/design/
/// collation.md §1). `*` expands across ALL relations in FROM order, each relation's columns in
/// catalog order (§15).
pub(crate) fn resolve_projections(
    scope: &Scope,
    items: &SelectItems,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<Projections> {
    match items {
        SelectItems::All(star_pos) => {
            // `*` with nothing to expand — a FROM-less SELECT — is PostgreSQL's exact error
            // (grammar.md §34). Qualifier-only rels don't count: they are RETURNING's old/new
            // pseudo-relations, and that scope always also carries the real relation.
            if scope.rels.iter().all(|r| r.qualifier_only) {
                return Err(EngineError::new(
                    SqlState::SyntaxError,
                    "SELECT * with no tables specified is not valid",
                ));
            }
            let mut nodes = Vec::new();
            let mut names = Vec::new();
            let mut types = Vec::new();
            let mut derivs = Vec::new();
            let mut typmods = Vec::new();
            // The FROM planner fixed the `*` order (USING/NATURAL merges per join — PostgreSQL,
            // grammar.md §15); a merge's underlying copies are hidden and so absent from it.
            if let Some(star) = &scope.star {
                for &idx in star {
                    let c = scope.column_at(idx);
                    star_column_available(scope, &c.ty)?;
                    // Each expanded column obeys the grouping rule exactly as a written reference
                    // would (aggregates.md §4): in a grouped projection it must be a grouping column
                    // (else 42803) and reads its group-row slot, never the flat input index.
                    nodes.push(collect_column(scope, agg, idx, &c.name)?.0);
                    names.push(c.name.clone());
                    types.push(resolved_type_of_col(&c.ty, scope.catalog));
                    derivs.push(cat_column_deriv(c));
                    typmods.push(Typmod::of_column(c));
                    scope.trace_flat(idx);
                }
                // A written `*` in a view body is frozen into its expansion (views.md §5).
                if let Some(pos) = star_pos.0
                    && scope.catalog.view_tracing()
                {
                    let cols = star
                        .iter()
                        .map(|&idx| (scope.star_label(idx), scope.column_at(idx).name.clone()))
                        .collect();
                    scope.catalog.trace_star(pos, false, cols);
                }
                return Ok((nodes, names, types, derivs, typmods));
            }
            // The RETURNING `old`/`new` pseudo-relations are qualifier-only: `*` expands the
            // real relations' columns exactly as before (grammar.md §32).
            for (ri, rel) in scope
                .rels
                .iter()
                .enumerate()
                .filter(|(_, r)| !r.qualifier_only)
            {
                // A write through a view returns the view's columns (views.md §15.2).
                if rel.layer.is_some() {
                    push_layer_columns(
                        scope,
                        ri,
                        agg,
                        &mut nodes,
                        &mut names,
                        &mut types,
                        &mut derivs,
                        &mut typmods,
                    )?;
                    continue;
                }
                let shown = rel.table.columns.len() - star_hidden_count(rel, scope.ctes);
                for (i, c) in rel.table.columns.iter().enumerate().take(shown) {
                    let idx = rel.offset + i;
                    if scope.hidden.contains(&idx) {
                        continue;
                    }
                    star_column_available(scope, &c.ty)?;
                    // The grouping rule applies per expanded column (aggregates.md §4).
                    nodes.push(collect_column(scope, agg, idx, &c.name)?.0);
                    names.push(c.name.clone());
                    types.push(resolved_type_of_col(&c.ty, scope.catalog));
                    derivs.push(cat_column_deriv(c));
                    typmods.push(Typmod::of_column(c));
                }
            }
            Ok((nodes, names, types, derivs, typmods))
        }
        SelectItems::Items(items) => {
            let mut nodes = Vec::new();
            let mut names = Vec::new();
            let mut types = Vec::new();
            let mut derivs = Vec::new();
            let mut typmods = Vec::new();
            for it in items {
                // `t.*` expands the FROM relation labeled `qualifier` into one output column per
                // column, in catalog order (grammar.md §15) — like bare `*` but for one named
                // relation and mixable with other items. Resolved against the LOCAL scope only
                // (like bare `*`); an unknown label is 42P01, exactly as a qualified column ref.
                if let Expr::QualifiedStar { qualifier, pos } = &it.expr {
                    let want = qualifier.to_string();
                    // `v.*` (or `old.*` / `new.*`) over a write through a view (views.md §15.2).
                    if let Some(ri) = scope
                        .rels
                        .iter()
                        .position(|r| r.label == want && r.layer.is_some())
                    {
                        push_layer_columns(
                            scope,
                            ri,
                            agg,
                            &mut nodes,
                            &mut names,
                            &mut types,
                            &mut derivs,
                            &mut typmods,
                        )?;
                        continue;
                    }
                    // A label naming both a relation and an inner join relation is ambiguous
                    // (42P09), as for a qualified column (resolve_qualified).
                    if scope.rels.iter().any(|r| r.label == want)
                        && scope.sub_rels.iter().any(|sr| sr.label == want)
                    {
                        return Err(EngineError::new(
                            SqlState::AmbiguousAlias,
                            format!("table reference {want} is ambiguous"),
                        ));
                    }
                    let (table, slots): (&Table, Vec<usize>) =
                        match scope.rels.iter().find(|r| r.label == want) {
                            Some(rel) => (
                                rel.table,
                                (0..rel.table.columns.len() - star_hidden_count(rel, scope.ctes))
                                    .map(|c| rel.offset + c)
                                    .collect(),
                            ),
                            // An inner label of an unaliased parenthesized join expands to its own
                            // columns (§15).
                            None => {
                                let sr = scope
                                    .sub_rels
                                    .iter()
                                    .find(|sr| sr.label == want)
                                    .ok_or_else(|| missing_from_entry(qualifier))?;
                                (sr.table, sr.slots.clone())
                            }
                        };
                    for (i, c) in table.columns.iter().enumerate().take(slots.len()) {
                        star_column_available(scope, &c.ty)?;
                        // The grouping rule applies per expanded column, as for bare `*`
                        // (aggregates.md §4).
                        nodes.push(collect_column(scope, agg, slots[i], &c.name)?.0);
                        names.push(c.name.clone());
                        types.push(resolved_type_of_col(&c.ty, scope.catalog));
                        derivs.push(cat_column_deriv(c));
                        typmods.push(Typmod::of_column(c));
                        scope.trace_flat(slots[i]);
                    }
                    // A written `rel.*` in a view body is frozen into `"rel" . "col"` references
                    // (views.md §5).
                    if let Some(pos) = pos.0
                        && scope.catalog.view_tracing()
                    {
                        let cols = table
                            .columns
                            .iter()
                            .take(slots.len())
                            .map(|c| (Some(want.clone()), c.name.clone()))
                            .collect();
                        scope.catalog.trace_star(pos, true, cols);
                    }
                    continue;
                }
                // `(expr).*` expands a composite base into one output column per field, in
                // declaration order (spec/design/composite.md §S4). The base AST is re-resolved
                // per field (Expr is Clone, RExpr is not) — deterministic, since resolution is
                // pure. An explicit alias on `(c).*` is rejected by PG; we ignore it here (the
                // parser does not attach one to a star item in practice).
                if let Expr::FieldStar { base } = &it.expr {
                    let (_, base_ty) = resolve(scope, base, None, agg, params)?;
                    // Each field keeps its declared typmod (PostgreSQL's FieldSelect).
                    let field_typmods: Vec<Typmod> = composite_of_expr(scope, base)
                        .map(|def| def.fields.iter().map(Typmod::of_field).collect())
                        .unwrap_or_default();
                    let fields = match base_ty {
                        ResolvedType::Composite(c) => c.fields,
                        other => {
                            return Err(EngineError::new(
                                SqlState::WrongObjectType,
                                format!(
                                    "column notation .* applied to type {}, which is not a composite type",
                                    other.type_name()
                                ),
                            ));
                        }
                    };
                    for (i, (fname, fty)) in fields.into_iter().enumerate() {
                        let (bn, _) = resolve(scope, base, None, agg, params)?;
                        nodes.push(RExpr::Field {
                            base: Box::new(bn),
                            index: i,
                        });
                        names.push(fname);
                        types.push(fty);
                        derivs.push(Deriv::None);
                        typmods.push(field_typmods.get(i).copied().unwrap_or_default());
                    }
                    continue;
                }
                let (node, ty) = resolve(scope, &it.expr, None, agg, params)?;
                names.push(match &it.alias {
                    Some(a) => a.clone(),
                    None => output_name(scope, &it.expr),
                });
                // The output column's collation derivation (spec/design/collation.md §1 "Derived
                // relations"), which a derived table / CTE over this body carries into its synthetic
                // column.
                let d = if ty.collatable() {
                    derive_collation(scope, &it.expr)?
                } else {
                    Deriv::None
                };
                derivs.push(d);
                typmods.push(derive_typmod(scope, &it.expr));
                nodes.push(node);
                types.push(ty);
            }
            Ok((nodes, names, types, derivs, typmods))
        }
    }
}

/// Expand a layered relation's `*` (a write through a view, views.md §15.2): each of the view's
/// columns, by name, resolved through the layer.
#[allow(clippy::too_many_arguments)]
fn push_layer_columns(
    scope: &Scope,
    rel: usize,
    agg: &mut AggCtx,
    nodes: &mut Vec<RExpr>,
    names: &mut Vec<String>,
    types: &mut Vec<ResolvedType>,
    derivs: &mut Vec<Deriv>,
    typmods: &mut Vec<Typmod>,
) -> Result<()> {
    let layer = scope.rels[rel].layer.expect("a layered relation");
    for (col, c) in layer.columns.iter().enumerate() {
        let r = Resolved::Layer { level: 0, rel, col };
        let (node, ty) = resolve_column_ref(scope, agg, r, &c.name)?;
        nodes.push(node);
        names.push(c.name.clone());
        types.push(ty);
        derivs.push(cat_column_deriv(c));
        typmods.push(Typmod::of_column(c));
    }
    Ok(())
}

/// The output column name of an un-aliased select item (spec/design/grammar.md §8/§15): a
/// bare or qualified column reference takes the catalog's canonical name (the `CREATE TABLE`
/// spelling, not the SELECT spelling, and never the qualifier — so casing/qualifier never
/// leaks); every other expression takes the fixed `?column?`. The column is known to exist —
/// `resolve` validated it.
pub(crate) fn output_name(scope: &Scope, e: &Expr) -> String {
    match e {
        // A bare/qualified column takes the catalog's canonical name, whether it resolves to a
        // local relation or (correlated) an enclosing one — `column_of` handles both.
        // A whole-row reference to a scalar function relation (no column of the name) is named by
        // the reference itself (PG).
        Expr::Column(name, _) => match scope.resolve_bare_column(name) {
            Ok(r) => scope.column_of(r).name.clone(),
            Err(_) => name.clone(),
        },
        Expr::QualifiedColumn {
            qualifier, name, ..
        } => match scope.resolve_qualified(qualifier, name) {
            Ok(r) => scope.column_of(r).name.clone(),
            Err(_) => name.clone(),
        },
        // An un-aliased aggregate call is named by its exact function name (PG;
        // spec/design/grammar.md §8). A field selection takes the FIELD name (PG names the
        // output column after the selected field). Any other expression takes `?column?`.
        Expr::FuncCall { name, .. } => name.to_string(),
        // The fixed keyword lowercased (PG; grammar.md §51) — no expression printer needed.
        Expr::Coalesce(_, _) => "coalesce".to_string(),
        // The fixed keyword lowercased (PG; grammar.md §52).
        Expr::GreatestLeast { greatest, .. } => {
            if *greatest { "greatest" } else { "least" }.to_string()
        }
        // The fixed keyword lowercased (PG; grammar.md §58).
        Expr::NullIf { .. } => "nullif".to_string(),
        Expr::FieldAccess { field, .. } => field.to_string(),
        // A subscript takes the base array's name (PG names `a[1]` after `a`); a chained subscript
        // `a[1][2]` recurses to the same base name. A non-column base falls through to `?column?`.
        Expr::Subscript { base, .. } => output_name(scope, base),
        // A cast takes its operand's name when the operand has one (PG: `amount::text` is named
        // `amount`, so a trailing `ORDER BY amount` sorts the cast's output). A cast of an unnamed
        // operand keeps `?column?`, where PG uses the type's name (grammar.md §8).
        Expr::Cast { inner, .. } => output_name(scope, inner),
        _ => "?column?".to_string(),
    }
}

/// Resolve a bare `ORDER BY` name against the SELECT output columns — PostgreSQL's SQL92 rule that
/// an `ORDER BY` simple name binds an **output** column (an `AS` alias or an item's derived name —
/// grammar.md §8/§10) BEFORE an input column, the opposite of `GROUP BY`'s precedence. Returns the
/// matching select-list item's **expression** (the caller routes it exactly like the same ordinal:
/// a plain column stays on the slot fast path, a computed item is materialized), or `None` when no
/// output name matches (the caller falls back to the FROM scope, the prior behavior). Matching is
/// byte-exact (§8). Only an explicit list is scanned — with `*` the output names are the scope
/// columns, so the FROM-scope fallback already binds the same column. Two items of the same name
/// with DIFFERENT expressions are ambiguous (`42702`); the same expression twice is not
/// (`SELECT a, a … ORDER BY a`), matching PostgreSQL.
pub(crate) fn order_alias_match<'a>(
    items: &'a SelectItems,
    name: &str,
    scope: &Scope,
) -> Result<Option<&'a Expr>> {
    let SelectItems::Items(items) = items else {
        return Ok(None);
    };
    let mut found: Option<&Expr> = None;
    for it in items {
        let oname = match &it.alias {
            Some(a) => a.clone(),
            None => output_name(scope, &it.expr),
        };
        if oname != name {
            continue;
        }
        match found {
            None => found = Some(&it.expr),
            Some(prev) if *prev != it.expr => {
                return Err(EngineError::new(
                    SqlState::AmbiguousColumn,
                    format!("ORDER BY \"{name}\" is ambiguous"),
                ));
            }
            Some(_) => {}
        }
    }
    Ok(found)
}

/// Resolve a WHERE / ON expression: it must resolve to boolean (or an untyped NULL, which
/// is always unknown → no rows). An integer-valued WHERE/ON is a 42804 type error.
pub(crate) fn resolve_boolean_filter(
    scope: &Scope,
    e: &Expr,
    params: &mut ParamTypes,
) -> Result<RExpr> {
    let mut node = resolve_boolean_filter_unfolded(scope, e, params)?;
    fold::fold_constants(scope.catalog, &mut node);
    Ok(node)
}

/// [`resolve_boolean_filter`] before constant folding: a persisted predicate's host dependencies
/// are collected and verified over it, so a folded immutable host call is still recorded
/// (planner.md §3.7).
pub(crate) fn resolve_boolean_filter_unfolded(
    scope: &Scope,
    e: &Expr,
    params: &mut ParamTypes,
) -> Result<RExpr> {
    // WHERE / ON filters run before any grouping, so an aggregate here is 42803 (Forbidden).
    let mut agg = AggCtx::Forbidden;
    let (node, ty) = resolve(scope, e, None, &mut agg, params)?;
    match ty {
        ResolvedType::Bool | ResolvedType::Null => Ok(node),
        ResolvedType::Int(_)
        | ResolvedType::Text
        | ResolvedType::Bpchar
        | ResolvedType::Decimal
        | ResolvedType::Timestamp
        | ResolvedType::Timestamptz
        | ResolvedType::Date
        | ResolvedType::Time
        | ResolvedType::Interval
        | ResolvedType::Float(_)
        | ResolvedType::Json
        | ResolvedType::Jsonb
        | ResolvedType::JsonPath
        | ResolvedType::Composite(_)
        | ResolvedType::Array(_)
        | ResolvedType::Range(_)
        | ResolvedType::Enum(_)
        | ResolvedType::Host(_) => {
            Err(type_error("argument of WHERE must be boolean").with_position(e.location().0))
        }
    }
}

/// Resolve a WHERE or join ON clause and cost-order its top-level conjuncts
/// ([`order_filter_conjuncts`]).
pub(crate) fn resolve_ordered_filter(
    scope: &Scope,
    e: &Expr,
    params: &mut ParamTypes,
) -> Result<RExpr> {
    Ok(order_filter_conjuncts(resolve_boolean_filter(
        scope, e, params,
    )?))
}

/// Stable-sort a WHERE / ON / HAVING clause's top-level AND chain by estimated per-row evaluation
/// cost, PostgreSQL's `order_qual_clauses` (planner.md §3.0): a conjunct without a correlated
/// subquery before one with, then fewer estimated `operator_eval` (estimator.md §8.2) first, ties
/// in source order. An already-ordered chain is returned unchanged; a reordered one is rebuilt
/// left-deep.
pub(crate) fn order_filter_conjuncts(e: RExpr) -> RExpr {
    let mut conjuncts = Vec::new();
    estimator_flatten_boolean(&e, true, &mut conjuncts);
    let keys: Vec<(bool, i64)> = conjuncts
        .iter()
        .map(|c| {
            (
                has_correlated_subquery(c),
                estimator_operator_nodes(Some(c)),
            )
        })
        .collect();
    if keys.windows(2).all(|w| w[0] <= w[1]) {
        return e;
    }
    let mut owned = Vec::with_capacity(keys.len());
    flatten_and_owned(e, &mut owned);
    let mut order: Vec<usize> = (0..owned.len()).collect();
    order.sort_by_key(|&i| keys[i]);
    let mut slots: Vec<Option<RExpr>> = owned.into_iter().map(Some).collect();
    let mut out: Option<RExpr> = None;
    for i in order {
        let c = slots[i].take().expect("each conjunct is placed once");
        out = Some(match out {
            None => c,
            Some(prev) => RExpr::And(Box::new(prev), Box::new(c)),
        });
    }
    out.expect("a reordered chain has conjuncts")
}

/// `estimator_flatten_boolean` over AND, taking ownership of the conjuncts.
fn flatten_and_owned(e: RExpr, out: &mut Vec<RExpr>) {
    match e {
        RExpr::And(l, r) => {
            flatten_and_owned(*l, out);
            flatten_and_owned(*r, out);
        }
        e => out.push(e),
    }
}

/// Whether `e` contains a subquery that is re-run per row (one that references this query level or
/// an enclosing one, so the uncorrelated fold leaves it in place).
pub(crate) fn has_correlated_subquery(e: &RExpr) -> bool {
    if let RExpr::Subquery { plan, .. } = e
        && query_plan_references_outer(plan, 0)
    {
        return true;
    }
    if let RExpr::And(..) | RExpr::Or(..) = e {
        // A left-deep AND / OR chain (an IN list's desugar, grammar.md §20) is walked along its
        // left spine iteratively, not by recursing into each lhs, so the stack does not grow with
        // the chain (cost.md §7f).
        let is_and = matches!(e, RExpr::And(..));
        let mut node: &RExpr = e;
        loop {
            match node {
                RExpr::And(l, r) if is_and => {
                    if has_correlated_subquery(r) {
                        return true;
                    }
                    node = l;
                }
                RExpr::Or(l, r) if !is_and => {
                    if has_correlated_subquery(r) {
                        return true;
                    }
                    node = l;
                }
                _ => return has_correlated_subquery(node),
            }
        }
    }
    estimator_expression_children(e)
        .into_iter()
        .any(has_correlated_subquery)
}

/// Per-statement accumulator of bind-parameter types, inferred from context during resolve
/// (spec/design/api.md §5). `types[i]` is the inferred scalar type of `$(i+1)`; `None` marks a
/// parameter referenced before any context fixed its type. Shared across every clause of a
/// statement (so a `$1` used in both WHERE and the select list unifies), then `finalize`d.
#[derive(Default)]
pub(crate) struct ParamTypes {
    /// Each parameter's inferred type: a scalar, or a container — an array, range, or named
    /// composite (spec/design/api.md §5) — as the resolved column type the binder coerces into.
    pub(crate) types: Vec<Option<ColType>>,
    /// Set during resolution when a node is created that makes the resolved plan un-reusable across
    /// executions: an `RExpr::Subquery` (the uncorrelated-subquery fold rewrites it to a constant
    /// baking in THIS execution's bound params) or a precompiled-regex node (whose one-shot
    /// `compile_charged` cost flag mutates during eval). A prepared statement's plan cache fills only
    /// when this stayed false — flagging at the node's birth is complete regardless of where in the
    /// plan tree it lands (spec/design/api.md §2.4).
    pub(crate) uncacheable: bool,
    /// Dependencies accumulate recursively at operation resolution (index-dependencies.md).
    /// Session timezone, clock, entropy, sequences, session variables, and runtime text-to-date
    /// inputs make a persisted expression nonimmutable (42P17). This is separate from plan
    /// cacheability: ordinary queries can evaluate these operations afresh on every execution.
    pub(crate) nonimmutable: bool,
    /// Set when a node is resolved whose evaluation leaves something a discarded lane attempt
    /// cannot take back (cost.md §6.1): a volatile built-in (entropy, the per-call clock, the
    /// sequence functions), a host function, or a precompiled regex (its one-shot compile charge).
    /// `plan_subquery` scopes it per subquery so an uncorrelated one knows whether a discarded
    /// attempt may simply forget it ran (grammar.md §26).
    pub(crate) attempt_unsafe: bool,
    /// `plan_subquery`'s verdict for the subquery it just planned: true when nothing in it set
    /// `attempt_unsafe`. Read by the caller as it builds the `Subquery` node.
    pub(crate) last_subquery_attempt_safe: bool,
    pub(crate) index_context: bool,
    pub(crate) timezone_deps: TimeZoneDeps,
    /// The operands of the `CAST(x AS t)` nodes being resolved, innermost last: each `x`'s address
    /// and, once [`resolve`] has resolved it, its type — what decides whether the cast is a no-op
    /// and so where it is located (spec/design/error-fields.md §10.2).
    pub(crate) cast_operands: Vec<(usize, Option<ResolvedType>)>,
}

/// The resolution state before a probe: a speculative resolution of an operand, made only to learn
/// its type, whose result is discarded when the path it probes for does not apply
/// ([`resolve_builtin_registered_cast`], [`resolve_cast_from_host`], the binary-operand probe and
/// its attempts, the host slot arguments' probe). The path taken resolves the operand again, perhaps
/// in another context, so nothing the probe changed may survive it — the aggregates it collected, and
/// everything it noted in the parameter state: an inferred parameter type, the plan flags, a time
/// zone dependency, the type it recorded in an enclosing CAST's operand slot (the CAST's error
/// location), and the plan frame's observations. [`rewind_probe`] restores all of them, so the
/// statement resolves exactly as it would without the probe. `index_context` is the statement's.
pub(crate) struct ProbeMark {
    agg: AggMark,
    types: Vec<Option<ColType>>,
    cast_operands: Vec<(usize, Option<ResolvedType>)>,
    uncacheable: bool,
    nonimmutable: bool,
    attempt_unsafe: bool,
    last_subquery_attempt_safe: bool,
    timezone_deps: TimeZoneDeps,
    frame: Option<plan_params::FrameMark>,
}

/// The state a probe starts from ([`ProbeMark`]).
pub(crate) fn mark_probe(agg: &AggCtx, params: &ParamTypes) -> ProbeMark {
    ProbeMark {
        agg: agg.mark(),
        types: params.types.clone(),
        cast_operands: params.cast_operands.clone(),
        uncacheable: params.uncacheable,
        nonimmutable: params.nonimmutable,
        attempt_unsafe: params.attempt_unsafe,
        last_subquery_attempt_safe: params.last_subquery_attempt_safe,
        timezone_deps: params.timezone_deps.clone(),
        frame: plan_params::frame_mark(),
    }
}

/// Undo every change a probe made since `m` ([`ProbeMark`]). A mark may be rewound more than once
/// (the binary operator's attempts), restoring the same state each time.
pub(crate) fn rewind_probe(agg: &mut AggCtx, params: &mut ParamTypes, m: &ProbeMark) {
    agg.rewind(m.agg);
    params.types.clone_from(&m.types);
    params.cast_operands.clone_from(&m.cast_operands);
    params.uncacheable = m.uncacheable;
    params.nonimmutable = m.nonimmutable;
    params.attempt_unsafe = m.attempt_unsafe;
    params.last_subquery_attempt_safe = m.last_subquery_attempt_safe;
    params.timezone_deps.clone_from(&m.timezone_deps);
    if let Some(f) = &m.frame {
        plan_params::frame_rewind(f);
    }
}

/// Resolve a date-context string literal naming one of the special values beyond ±infinity
/// (date.md §6): `'epoch'` folds to the constant 1970-01-01 like any date literal, while the
/// CLOCK-RELATIVE words `'today'` / `'now'` / `'tomorrow'` / `'yesterday'` become the STABLE
/// `DateClock` node — the transaction clock's day in the session zone, computed at EVAL and never
/// folded at resolve. (PostgreSQL folds the literal at parse — the frozen-'today'
/// DEFAULT/index/prepared-statement footgun — a documented divergence; jed's node re-evaluates
/// per execution, so a cached plan tracks the clock.) The node flags the plan non-immutable,
/// exactly like the runtime text→date cast (42P17 in an index expression). `None` for an
/// ordinary date string, which takes the caller's normal parse-to-constant path.
fn date_clock_literal(s: &str, params: &mut ParamTypes) -> Option<(RExpr, ResolvedType)> {
    let (offset_days, epoch) = crate::date::date_clock_special(s)?;
    if epoch {
        return Some((RExpr::ConstDate(0), ResolvedType::Date));
    }
    params.nonimmutable = true;
    Some((RExpr::DateClock { offset_days }, ResolvedType::Date))
}

/// Run a resolve-time text-input fold (a string literal adapting to a datetime/container context) in
/// the session zone, recording on `params` whether it read the zone ([`ParamTypes::note_input_zone`]).
fn fold_in_session_zone<T>(
    scope: &Scope,
    params: &mut ParamTypes,
    fold: impl FnOnce(&InputZone) -> Result<T>,
) -> Result<T> {
    let iz = scope.catalog.input_zone();
    let out = fold(&iz)?;
    params.note_input_zone(&iz);
    Ok(out)
}

impl ParamTypes {
    /// Record a resolve-time literal fold that read an offset-less `timestamptz` in the session zone
    /// (timezones.md §9.3): the folded instant depends on the zone, so the plan must not be shared
    /// through a cache (a cached plan serves every session) and must not persist (an index expression
    /// or predicate is re-resolved per statement, in whatever zone that statement runs under — 42P17).
    pub(crate) fn note_input_zone(&mut self, iz: &InputZone) {
        if iz.consulted() {
            self.uncacheable = true;
            self.nonimmutable = true;
        }
    }

    /// Record that `$(idx0+1)` appears with context type `ty` (`None` = no context here).
    /// Unifies with any prior inference for the same index: equal types agree, two integer
    /// widths widen to the wider, an incompatible concrete pair is 42804.
    pub(crate) fn note(&mut self, idx0: usize, ty: Option<ScalarType>) -> Result<()> {
        self.note_col(idx0, ty.map(ColType::of_scalar))
    }

    /// Record that `$(idx0+1)` appears with context type `ty`, a scalar or a container (`None` = no
    /// context here). It unifies with any prior inference (`unify_param_type`).
    pub(crate) fn note_col(&mut self, idx0: usize, ty: Option<ColType>) -> Result<()> {
        if idx0 >= self.types.len() {
            self.types.resize(idx0 + 1, None);
        }
        plan_params::note_type(idx0, ty.clone());
        if let Some(new) = ty {
            self.types[idx0] = Some(match self.types[idx0].take() {
                None => new,
                Some(old) => unify_param_type(old, new, idx0)?,
            });
        }
        Ok(())
    }

    /// Finalize to the ordered parameter types. A slot referenced but never typed — including a
    /// gap in `$1..$N` — is 42P18 indeterminate_datatype.
    pub(crate) fn finalize(self) -> Result<Vec<ColType>> {
        let mut out = Vec::with_capacity(self.types.len());
        for (i, t) in self.types.into_iter().enumerate() {
            match t {
                Some(ty) => out.push(ty),
                None => {
                    return Err(EngineError::new(
                        SqlState::IndeterminateDatatype,
                        format!("could not determine data type of parameter ${}", i + 1),
                    ));
                }
            }
        }
        Ok(out)
    }
}

/// Resolve bind parameter `$n1` as type `ct` (`None` = no context here), whose resolved form is
/// `rty`, recording the inference.
pub(crate) fn resolve_param_node(
    scope: &Scope,
    n1: u32,
    ct: Option<ColType>,
    rty: ResolvedType,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    // A view body has no parameters (views.md §1.1/§4.1): 42P02 where the planner meets it, so
    // earlier resolution errors keep PostgreSQL's order.
    if scope.catalog.view_tracing() {
        return Err(EngineError::new(
            SqlState::UndefinedParameter,
            format!("there is no parameter ${n1}"),
        ));
    }
    let idx0 = (n1 as usize) - 1;
    params.note_col(idx0, ct)?;
    Ok((RExpr::Param(idx0), rty))
}

/// The resolved form of a parameter type (a scalar, an enum, or an array, range, or named
/// composite).
fn resolved_of_param_type(ct: &ColType) -> ResolvedType {
    match ct {
        ColType::Scalar(s) => resolved_type_of(*s),
        ColType::FixedDecimal { .. } => ResolvedType::Decimal,
        ColType::Enum(t) => ResolvedType::Enum(t.clone()),
        ColType::Host(h) => ResolvedType::Host(h.entry.clone()),
        ColType::Array(e) => ResolvedType::Array(Box::new(resolved_of_param_type(e))),
        ColType::Range(e) => ResolvedType::Range(Box::new(resolved_of_param_type(e))),
        ColType::Composite { name, fields } => ResolvedType::Composite(Box::new(CompositeRType {
            name: Some(name.clone()),
            fields: fields
                .iter()
                .map(|f| (f.name.clone(), resolved_of_param_type(&f.ty)))
                .collect(),
        })),
    }
}

/// Resolve a function argument whose slot offers `hint` (functions.md §9.1). A bare `$N` that an
/// earlier occurrence in resolution order already typed is typed: it keeps that type, and the hint
/// does not apply. Anything else resolves as `resolve(scope, e, hint, …)`, so an untyped `$N`
/// adopts the hint, or stays unknown-typed without one.
pub(crate) fn resolve_arg(
    scope: &Scope,
    e: &Expr,
    hint: Option<ScalarType>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    if let Expr::Param(n1, _) = e
        && let Some(Some(ct)) = params.types.get(*n1 as usize - 1)
    {
        let ct = ct.clone();
        let rty = resolved_of_param_type(&ct);
        return resolve_param_node(scope, *n1, Some(ct), rty, params)
            .map_err(|err| locate_node_error(err, e));
    }
    resolve(scope, e, hint, agg, params)
}

/// Type an unknown-typed function argument as `ct` (functions.md §9.1): a bare `$N` records the
/// type; a bare `NULL` keeps its node, now the NULL of that type. Returns the argument's new type.
pub(crate) fn adopt_unknown_arg(
    scope: &Scope,
    e: &Expr,
    ct: ColType,
    r: &mut RExpr,
    params: &mut ParamTypes,
) -> Result<ResolvedType> {
    let rty = resolved_of_param_type(&ct);
    if let Expr::Param(n1, _) = e {
        let (node, t) = resolve_param_node(scope, *n1, Some(ct), rty, params)
            .map_err(|err| locate_node_error(err, e))?;
        *r = node;
        return Ok(t);
    }
    Ok(rty)
}

/// Type `e` as the container type `other` of the operand beside it, when `e` is a bare parameter
/// facing an array, range, or named composite (spec/design/api.md §5, container-typed parameters),
/// or a bare string literal facing an array or range. The literal is PostgreSQL's `unknown`, so it
/// takes its sibling's type and folds through that type's input function (`x = '{1,2}'`,
/// `r && '[2,6)'` — types.md §5). A string literal beside a composite stays `text`: PostgreSQL reads
/// it as an anonymous record, which it rejects. `None` when neither case applies.
pub(crate) fn adopt_container_param(
    scope: &Scope,
    e: &Expr,
    other: &ResolvedType,
    params: &mut ParamTypes,
) -> Result<Option<(RExpr, ResolvedType)>> {
    if let Expr::Literal(Literal::Text(s), pos) = e {
        return adapt_string_literal_to_container(scope, s, *pos, other, params);
    }
    let Expr::Param(n1, _) = e else {
        return Ok(None);
    };
    let Some(ct) = container_param_type(scope, other) else {
        return Ok(None);
    };
    resolve_param_node(scope, *n1, Some(ct), other.clone(), params).map(Some)
}

/// Fold the bare string literal `s` as a value of the array or range type `other`, through
/// `array_in` / `range_in` (22P02 on malformed input, positioned at the literal). `None` when `other`
/// is neither.
pub(crate) fn adapt_string_literal_to_container(
    scope: &Scope,
    s: &str,
    pos: SrcPos,
    other: &ResolvedType,
    params: &mut ParamTypes,
) -> Result<Option<(RExpr, ResolvedType)>> {
    match other {
        ResolvedType::Array(elem) => {
            let Some(elem_col) = array_param_elem(scope, elem) else {
                return Ok(None);
            };
            let val =
                fold_in_session_zone(scope, params, |iz| coerce_string_to_array(s, &elem_col, iz))
                    .map_err(|e| e.with_position(pos.0))?;
            Ok(Some((value_to_rexpr(&val), other.clone())))
        }
        ResolvedType::Range(elem) => {
            let Some(desc) =
                resolved_range_element_scalar(elem).and_then(crate::range::range_for_element)
            else {
                return Ok(None);
            };
            fold_in_session_zone(scope, params, |iz| coerce_string_to_range_expr(s, desc, iz))
                .map_err(|e| e.with_position(pos.0))
                .map(Some)
        }
        // An enum reads the literal by `enum_in` (spec/design/enum.md §2).
        ResolvedType::Enum(t) => {
            let e = t.parse(s).map_err(|e| e.with_position(pos.0))?;
            Ok(Some((RExpr::ConstEnum(e), other.clone())))
        }
        // A host type reads the literal by its input (host-types.md §3).
        ResolvedType::Host(h) => {
            let v = crate::host_type::parse_host(h, s).map_err(|e| e.with_position(pos.0))?;
            Ok(Some((RExpr::ConstHost(v), other.clone())))
        }
        _ => Ok(None),
    }
}

/// The type a bare parameter takes as a `CASE` result, or a `COALESCE` / `GREATEST` / `LEAST`
/// argument: the expression's unified type when it is a scalar or an enum (api.md §5,
/// spec/design/enum.md §2), else no context.
fn unified_param_type(unified: &ResolvedType) -> Option<ColType> {
    match unified {
        ResolvedType::Enum(t) => Some(ColType::Enum(t.clone())),
        ResolvedType::Host(h) => Some(ColType::Host(HostUse::of(h.clone()))),
        other => scalar_for_param_hint(other).map(ColType::of_scalar),
    }
}

/// The parameter type of a container-typed context: an array whose element is a scalar or a named
/// composite, a range, or a named composite. `None` for anything else (a scalar, an anonymous
/// record, an untyped NULL).
pub(crate) fn container_param_type(scope: &Scope, rt: &ResolvedType) -> Option<ColType> {
    match rt {
        ResolvedType::Array(elem) => Some(ColType::Array(Box::new(array_param_elem(scope, elem)?))),
        ResolvedType::Range(elem) => Some(ColType::Range(Box::new(ColType::Scalar(
            resolved_range_element_scalar(elem)?,
        )))),
        ResolvedType::Composite(c) => {
            let name = c.name.clone()?;
            Some(
                scope
                    .catalog
                    .read_snap()
                    .resolve_col_type(&Type::Composite(crate::types::CompositeRef { name })),
            )
        }
        // An enum parameter takes a text value read by `enum_in` (spec/design/enum.md §2).
        ResolvedType::Enum(t) => Some(ColType::Enum(t.clone())),
        // A host parameter takes a host value or a text value read by the input (host-types.md §3).
        ResolvedType::Host(h) => Some(ColType::Host(HostUse::of(h.clone()))),
        _ => None,
    }
}

/// The element type an array parameter takes beside an operand of type `t`: `t` itself when it is a
/// scalar or a named composite (an array of arrays or ranges is not a jed type).
pub(crate) fn array_param_elem(scope: &Scope, t: &ResolvedType) -> Option<ColType> {
    if let Some(s) = ctx_of(t) {
        return Some(ColType::of_scalar(s));
    }
    match t {
        ResolvedType::Composite(_) | ResolvedType::Enum(_) | ResolvedType::Host(_) => {
            container_param_type(scope, t)
        }
        _ => None,
    }
}

/// Unify two inferred types for the same bind parameter: equal agrees; two integer widths
/// widen to the wider (so `$1` works against both an i16 and an i32 column); any other
/// mismatch is 42804 (spec/design/api.md §5).
pub(crate) fn unify_param_type(a: ColType, b: ColType, idx0: usize) -> Result<ColType> {
    if a == b {
        return Ok(a);
    }
    if let (ColType::Scalar(x), ColType::Scalar(y)) = (&a, &b)
        && x.is_integer()
        && y.is_integer()
    {
        return Ok(if x.rank() >= y.rank() { a } else { b });
    }
    Err(EngineError::new(
        SqlState::DatatypeMismatch,
        format!("inconsistent types inferred for parameter ${}", idx0 + 1),
    ))
}

/// Coerce each supplied bind value to its inferred parameter type, two-phase / all-or-nothing
/// like INSERT (spec/design/api.md §5): a count mismatch is 42601 and every value is validated
/// up front (22003/42804/22P02/23502 via `store_value`) before any row is touched.
pub(crate) fn bind_params(
    supplied: &[Value],
    types: &[ColType],
    iz: &InputZone,
) -> Result<Vec<Value>> {
    let labels = param_labels(types.len());
    bind_params_with_labels(supplied, types, &labels, iz)
}

pub(crate) fn param_labels(len: usize) -> Vec<String> {
    (1..=len).map(|i| format!("${i}")).collect()
}

pub(crate) fn bind_params_with_labels(
    supplied: &[Value],
    types: &[ColType],
    labels: &[String],
    iz: &InputZone,
) -> Result<Vec<Value>> {
    if supplied.len() != types.len() {
        return Err(EngineError::new(
            SqlState::SyntaxError,
            format!(
                "bind parameter count mismatch: statement expects {}, got {}",
                types.len(),
                supplied.len()
            ),
        ));
    }
    let mut bound = Vec::with_capacity(types.len());
    for (i, (v, ty)) in supplied.iter().zip(types).enumerate() {
        // A host text value is checked as PostgreSQL checks a text-format parameter's encoding: a
        // NUL byte is 22021 (types.md §11), so no such value is ever compared, stored, or rendered.
        check_host_param_text(v)?;
        // A json, jsonb or jsonpath value (at any depth) is read through its type's input, as a
        // string literal assigned to the type is (api.md §5).
        let v = read_host_json_param(v.clone(), iz.casing())?;
        // A bound parameter is coerced exactly like a literal in that position: typmod is
        // unconstrained (a comparison/insert against a column re-applies the column typmod),
        // not_null is false (NULL is a legal bound value; a NOT NULL target re-checks at store).
        // A text value bound to a timestamptz parameter reads an offset-less string in the session
        // zone, as PostgreSQL's text-format parameter input does (timezones.md §9.3).
        bound.push(match ty {
            ColType::Scalar(s) => store_value(v, *s, Typmod::NONE, false, &labels[i], iz)?,
            _ => bind_container_param(v, ty, &labels[i], iz)?,
        });
    }
    Ok(bound)
}

fn check_host_param_text(v: &Value) -> Result<()> {
    match v {
        Value::Text(s) | Value::Bpchar(s) => crate::lexer::check_text_encoding(s)?,
        Value::Array(a) => {
            for element in &a.elements {
                check_host_param_text(element)?;
            }
        }
        Value::Composite(fields) => {
            for field in fields {
                check_host_param_text(field)?;
            }
        }
        Value::Range(r) => {
            if let Some(lower) = &r.lower {
                check_host_param_text(lower)?;
            }
            if let Some(upper) = &r.upper {
                check_host_param_text(upper)?;
            }
        }
        _ => {}
    }
    Ok(())
}

/// Coerce a host value to an array, range, or composite parameter type (spec/design/api.md §5). A
/// text value is read by the type's input function, as a string literal assigned to the type is; a
/// range value is canonicalized as a range constructor's result is; every other value takes the
/// storage coercion of a column of the type.
fn bind_container_param(v: Value, ty: &ColType, label: &str, iz: &InputZone) -> Result<Value> {
    match (v, ty) {
        (Value::Text(s), ColType::Array(elem)) => coerce_string_to_array(&s, elem, iz),
        (Value::Text(s), ColType::Range(elem)) => {
            let desc = range_for_col_elem(elem);
            Ok(Value::Range(coerce_string_to_range(&s, desc, iz)?))
        }
        (Value::Text(s), ColType::Composite { name, fields }) => {
            coerce_record_text(&s, name, fields, iz)
        }
        (Value::Range(rv), ColType::Range(elem)) if !rv.empty => {
            let ColType::Scalar(es) = elem.as_ref() else {
                unreachable!("a range element is a scalar")
            };
            let bound = |b: Option<Box<Value>>| -> Result<Option<Value>> {
                b.map(|b| store_value(*b, *es, Typmod::NONE, false, label, iz))
                    .transpose()
            };
            let lower = bound(rv.lower)?;
            let upper = bound(rv.upper)?;
            let desc = range_for_col_elem(elem);
            Ok(Value::Range(crate::range::finalize(
                desc,
                lower,
                upper,
                rv.lower_inc,
                rv.upper_inc,
            )?))
        }
        (v, _) => coerce_for_store(v, ty, Typmod::NONE, false, label, iz),
    }
}

/// The range descriptor of a range parameter's element type.
fn range_for_col_elem(elem: &ColType) -> &'static crate::ranges_gen::RangeDesc {
    let ColType::Scalar(es) = elem else {
        unreachable!("a range element is a scalar")
    };
    crate::range::range_for_element(*es).expect("a range parameter's element has a range type")
}

/// A DDL statement (CREATE/DROP TABLE) has no expressions and so takes no bind parameters;
/// supplying any is a 42601 (spec/design/api.md §5).
pub(crate) fn reject_params_for_ddl(params: &[Value]) -> Result<()> {
    if params.is_empty() {
        Ok(())
    } else {
        Err(EngineError::new(
            SqlState::SyntaxError,
            "bind parameters are not allowed in a DDL statement",
        ))
    }
}

// ================================================================================================
// EXPLAIN — render the planner's chosen plan as a deterministic, cross-core-identical result set
// (spec/design/explain.md). The structural columns are always present; COSTS (the default), ANALYZE,
// and LANE append their deterministic columns:
//
//   depth  i32   the plan node's nesting level (0-based), from a pre-order DFS of the plan tree
//   node   text  the operator label (a fixed vocabulary — the §8 cross-core spelling contract)
//   detail text  the node's attributes (access path, keys, counts); "-" when it has none
//   est_rows i64 the deterministic estimated output rows for this subtree
//   est_cost i64 the deterministic cumulative estimated cost for this subtree
//
// Rows are emitted in pre-order, so the row order is deterministic by construction — the corpus
// asserts an EXPLAIN with `nosort`. Every cell is non-empty and free of leading/trailing whitespace
// (indentation is carried by `depth`, never whitespace), so an empty detail uses the "-" sentinel
// (spec/design/explain.md §2). Plain EXPLAIN renders the plan WITHOUT executing the inner statement;
// EXPLAIN ANALYZE runs it and reports the actual accrued cost + row count on an `Analyze` root (§3).
// This mirrors the Go/TS core renderers token-for-token — the shared corpus pins the byte output.
// ================================================================================================

/// Accumulates the rendered plan rows.
#[derive(Default)]
pub(crate) struct ExplainRender {
    pub(crate) rows: Vec<Vec<Value>>,
    pub(crate) frame_depths: Vec<usize>,
    pub(crate) frame_depth: usize,
    estimates: Vec<(i64, i64)>,
    pub(crate) actual: Vec<i64>,
    pub(crate) verbose: bool,
    next_estimate: usize,
}

impl ExplainRender {
    pub(crate) fn with_estimates(estimates: Vec<(i64, i64)>) -> Self {
        Self {
            rows: Vec::new(),
            frame_depths: Vec::new(),
            frame_depth: 0,
            estimates,
            actual: Vec::new(),
            verbose: false,
            next_estimate: 0,
        }
    }

    /// Append one plan row. An empty detail becomes the "-" sentinel so no cell renders blank.
    pub(crate) fn emit(&mut self, depth: i64, node: impl Into<String>, detail: impl Into<String>) {
        let mut detail = detail.into();
        if detail.is_empty() {
            detail = "-".to_string();
        }
        let (est_rows, est_cost) = self
            .estimates
            .get(self.next_estimate)
            .copied()
            .unwrap_or((0, 0));
        self.next_estimate += 1;
        let actual_cost = self
            .actual
            .get(self.next_estimate - 1)
            .copied()
            .unwrap_or(0);
        self.rows.push(vec![
            Value::Int(depth),
            Value::Text(node.into()),
            Value::Text(detail),
            Value::Int(est_rows),
            Value::Int(est_cost),
            Value::Int(actual_cost),
        ]);
        self.frame_depths.push(self.frame_depth);
    }
}

pub(crate) fn explain_actual_costs(estimates: &[(i64, i64)], total: i64) -> Vec<i64> {
    // Actual attribution is execution-only: an unexecuted metadata subtree must not inherit its
    // estimate. The statement root is exact; descendant checkpoints overwrite these zeroes.
    let mut actual = vec![0; estimates.len()];
    if let Some(root) = actual.first_mut() {
        *root = total;
    }
    actual
}

/// Render an INSERT's ON CONFLICT disposition (or "-" when there is none).
pub(crate) fn insert_detail(ins: &Insert) -> String {
    match &ins.on_conflict {
        None => "-".to_string(),
        Some(oc) => match oc.action {
            ConflictAction::DoUpdate { .. } => "on conflict do update".to_string(),
            ConflictAction::DoNothing => "on conflict do nothing".to_string(),
        },
    }
}

/// Render a CTE binding's attributes: its materialization mode (inlined vs materialized — the
/// planner's choice) and whether it is recursive.
pub(crate) fn cte_detail(b: &CteBinding, mode: CteMode) -> String {
    let mut parts = vec![cte_mode_text(mode).to_string()];
    if b.recursive.is_some() {
        parts.push("recursive".to_string());
    }
    parts.join("; ")
}

/// Label a CTE materialization mode.
pub(crate) fn cte_mode_text(m: CteMode) -> &'static str {
    match m {
        CteMode::Materialize => "materialized",
        CteMode::Inline => "inlined",
    }
}

/// Render an Aggregate node's attributes: the grouping-key count, aggregate count, the grouping-set
/// count when there is more than one set, and the HAVING conjunct count.
pub(crate) fn agg_detail(sp: &SelectPlan, verbose: bool) -> String {
    let mut parts = vec![format!(
        "groups={} aggs={}",
        sp.group_keys.len(),
        sp.agg_specs.len()
    )];
    if sp.group_sets.len() > 1 {
        parts.push(format!("sets={}", sp.group_sets.len()));
    }
    if let Some(having) = &sp.having {
        parts.push(if verbose {
            format!("having={}", render_rexpr(having))
        } else {
            format!("having:conjuncts={}", conjunct_count(having))
        });
    }
    parts.join("; ")
}

/// Render a Nested Loop node's attributes: the join kind and the ON predicate's conjunct count (a
/// CROSS join has no ON).
pub(crate) fn join_detail(kind: JoinKind, on: Option<&FilterChain<'_>>, verbose: bool) -> String {
    let kind = join_kind_text(kind);
    match on {
        None => kind.to_string(),
        Some(on) if verbose => format!("{kind}; on={}", on.render()),
        Some(on) => format!("{kind}; on:conjuncts={}", on.conjunct_count()),
    }
}

/// The label for a join kind.
pub(crate) fn join_kind_text(k: JoinKind) -> &'static str {
    match k {
        JoinKind::Inner => "inner",
        JoinKind::Cross => "cross",
        JoinKind::Left => "left",
        JoinKind::Right => "right",
        JoinKind::Full => "full",
    }
}

/// The node label for a set-operation kind.
pub(crate) fn set_op_node_name(op: SetOpKind) -> &'static str {
    match op {
        SetOpKind::Union => "Union",
        SetOpKind::Intersect => "Intersect",
        SetOpKind::Except => "Except",
    }
}

/// Render a set operation's ALL / DISTINCT disposition.
pub(crate) fn set_op_detail(all: bool) -> &'static str {
    if all { "all" } else { "distinct" }
}

/// Append an elided-ORDER-BY note to a node's detail (replacing a "-" sentinel).
pub(crate) fn with_note(detail: impl Into<String>, note: &str) -> String {
    let detail = detail.into();
    if note.is_empty() {
        return detail;
    }
    if detail.is_empty() || detail == "-" {
        return format!("ordered: {note}");
    }
    format!("{detail}; ordered: {note}")
}

/// Render a primary-key bound's terms as `col <op> <src>` conjuncts joined by " and " — e.g.
/// `id = $1`, `id >= 5 and id < 10`.
pub(crate) fn render_bound_terms(col: &str, terms: &[BoundTerm]) -> String {
    terms
        .iter()
        .map(|t| format!("{col} {} {}", bound_op_text(t.op), render_bound_src(&t.src)))
        .collect::<Vec<_>>()
        .join(" and ")
}

/// The symbol for a bound comparison operator.
pub(crate) fn bound_op_text(op: CmpOp) -> &'static str {
    match op {
        CmpOp::Eq => "=",
        CmpOp::Ne => "<>",
        CmpOp::Lt => "<",
        CmpOp::Gt => ">",
        CmpOp::Le => "<=",
        CmpOp::Ge => ">=",
    }
}

/// Render a bound's const-source operand: a bind parameter as `$N` (1-based), a correlated
/// outer-column reference as `outer`, or a literal, in its canonical spelling (a float's is its
/// PostgreSQL text, float.md §9).
pub(crate) fn render_bound_src(src: &BoundSrc) -> String {
    match src {
        BoundSrc::Param(idx) => format!("${}", idx + 1),
        BoundSrc::Outer { .. } => "outer".to_string(),
        // An index-nested-loop bound source — a column of an earlier join relation resolved per
        // outer row (cost.md §3 "JOIN"). Rendered generically (the global column index is not a
        // user-facing name, like the correlated `outer` case above).
        BoundSrc::Sibling(_) => "join".to_string(),
        BoundSrc::Int(n) => n.to_string(),
        BoundSrc::Bool(b) => (if *b { "true" } else { "false" }).to_string(),
        BoundSrc::Decimal(d) => d.render(),
        BoundSrc::Float32(v) => Value::Float32(*v).render(),
        BoundSrc::Float64(v) => Value::Float64(*v).render(),
        BoundSrc::Text(s) => quote_explain_text(s),
        BoundSrc::Timestamp(_)
        | BoundSrc::Date(_)
        | BoundSrc::Time(_)
        | BoundSrc::Host(_)
        | BoundSrc::Interval(_)
        | BoundSrc::Null => "<value>".to_string(),
    }
}

fn quote_explain_text(s: &str) -> String {
    format!(
        "'{}'",
        s.replace('\\', "\\\\")
            .replace('\'', "''")
            .replace('\n', "\\n")
            .replace('\r', "\\r")
            .replace('\t', "\\t")
    )
}

fn explain_arith_op(op: ArithOp) -> &'static str {
    match op {
        ArithOp::Add => "+",
        ArithOp::Sub => "-",
        ArithOp::Mul => "*",
        ArithOp::Div => "/",
        ArithOp::Mod => "%",
    }
}

fn explain_call(name: &str, args: &[RExpr]) -> String {
    format!(
        "{name}({})",
        args.iter().map(render_rexpr).collect::<Vec<_>>().join(", ")
    )
}

/// A scalar function's name in EXPLAIN VERBOSE text and in the trap-class table. Contract text,
/// so it is spelled out rather than derived from the variant name.
pub(crate) fn explain_scalar_func(func: ScalarFunc) -> &'static str {
    match func {
        ScalarFunc::Abs => "abs",
        ScalarFunc::Round => "round",
        ScalarFunc::Ceil => "ceil",
        ScalarFunc::Floor => "floor",
        ScalarFunc::Trunc => "trunc",
        ScalarFunc::Sqrt => "sqrt",
        ScalarFunc::Exp => "exp",
        ScalarFunc::Ln => "ln",
        ScalarFunc::Log10 => "log10",
        ScalarFunc::Pow => "pow",
        ScalarFunc::Log => "log",
        ScalarFunc::Sin => "sin",
        ScalarFunc::Cos => "cos",
        ScalarFunc::Tan => "tan",
        ScalarFunc::Cbrt => "cbrt",
        ScalarFunc::Pi => "pi",
        ScalarFunc::Radians => "radians",
        ScalarFunc::Degrees => "degrees",
        ScalarFunc::Asin => "asin",
        ScalarFunc::Acos => "acos",
        ScalarFunc::Atan => "atan",
        ScalarFunc::Atan2 => "atan2",
        ScalarFunc::Cot => "cot",
        ScalarFunc::Sinh => "sinh",
        ScalarFunc::Cosh => "cosh",
        ScalarFunc::Tanh => "tanh",
        ScalarFunc::Asinh => "asinh",
        ScalarFunc::Acosh => "acosh",
        ScalarFunc::Atanh => "atanh",
        ScalarFunc::Sign => "sign",
        ScalarFunc::Div => "div",
        ScalarFunc::Gcd => "gcd",
        ScalarFunc::Lcm => "lcm",
        ScalarFunc::Factorial => "factorial",
        ScalarFunc::WidthBucket => "width_bucket",
        ScalarFunc::Scale => "scale",
        ScalarFunc::MinScale => "min_scale",
        ScalarFunc::TrimScale => "trim_scale",
        ScalarFunc::MakeInterval => "make_interval",
        ScalarFunc::MakeTimestamp => "make_timestamp",
        ScalarFunc::MakeTimestamptz => "make_timestamptz",
        ScalarFunc::MakeDate => "make_date",
        ScalarFunc::MakeTime => "make_time",
        ScalarFunc::LocalTime => "localtime",
        ScalarFunc::LocalTimestamp => "localtimestamp",
        ScalarFunc::CurrentDate => "current_date",
        ScalarFunc::DatePart => "date_part",
        ScalarFunc::ToChar => "to_char",
        ScalarFunc::ToCharInt8 => "to_char",
        ScalarFunc::ToTimestamp => "to_timestamp",
        ScalarFunc::ToDate => "to_date",
        ScalarFunc::ToNumber => "to_number",
        ScalarFunc::JustifyHours => "justify_hours",
        ScalarFunc::JustifyDays => "justify_days",
        ScalarFunc::JustifyInterval => "justify_interval",
        ScalarFunc::Age => "age",
        ScalarFunc::UuidExtractVersion => "uuid_extract_version",
        ScalarFunc::UuidExtractTimestamp => "uuid_extract_timestamp",
        ScalarFunc::Uuidv4 => "uuidv4",
        ScalarFunc::Uuidv7 => "uuidv7",
        ScalarFunc::Now => "now",
        ScalarFunc::ClockTimestamp => "clock_timestamp",
        ScalarFunc::Nextval => "nextval",
        ScalarFunc::Currval => "currval",
        ScalarFunc::Setval => "setval",
        ScalarFunc::Lastval => "lastval",
        ScalarFunc::CurrentSetting => "current_setting",
        ScalarFunc::JsonbTypeof => "jsonb_typeof",
        ScalarFunc::JsonTypeof => "json_typeof",
        ScalarFunc::JsonbArrayLength => "jsonb_array_length",
        ScalarFunc::JsonArrayLength => "json_array_length",
        ScalarFunc::JsonbStripNulls => "jsonb_strip_nulls",
        ScalarFunc::JsonStripNulls => "json_strip_nulls",
        ScalarFunc::JsonbPretty => "jsonb_pretty",
        ScalarFunc::JsonSerialize => "json_serialize",
        ScalarFunc::Length => "length",
        ScalarFunc::OctetLength => "octet_length",
        ScalarFunc::BitLength => "bit_length",
        ScalarFunc::Substr => "substr",
        ScalarFunc::Left => "left",
        ScalarFunc::Right => "right",
        ScalarFunc::Lpad => "lpad",
        ScalarFunc::Rpad => "rpad",
        ScalarFunc::Btrim => "btrim",
        ScalarFunc::Ltrim => "ltrim",
        ScalarFunc::Rtrim => "rtrim",
        ScalarFunc::Replace => "replace",
        ScalarFunc::Translate => "translate",
        ScalarFunc::Repeat => "repeat",
        ScalarFunc::Reverse => "reverse",
        ScalarFunc::Strpos => "strpos",
        ScalarFunc::SplitPart => "split_part",
        ScalarFunc::StartsWith => "starts_with",
        ScalarFunc::Ascii => "ascii",
        ScalarFunc::Chr => "chr",
        ScalarFunc::Initcap => "initcap",
        ScalarFunc::ToHex => "to_hex",
        ScalarFunc::Encode => "encode",
        ScalarFunc::Decode => "decode",
        ScalarFunc::GetByte => "get_byte",
        ScalarFunc::SetByte => "set_byte",
        ScalarFunc::GetBit => "get_bit",
        ScalarFunc::SetBit => "set_bit",
        ScalarFunc::Md5 => "md5",
        ScalarFunc::Sha224 => "sha224",
        ScalarFunc::Sha256 => "sha256",
        ScalarFunc::Sha384 => "sha384",
        ScalarFunc::Sha512 => "sha512",
        ScalarFunc::Overlay => "overlay",
        ScalarFunc::ByteaConcat => "bytea_concat",
        ScalarFunc::TextConcat => "text_concat",
        ScalarFunc::QuoteLiteral => "quote_literal",
        ScalarFunc::QuoteIdent => "quote_ident",
        ScalarFunc::QuoteNullable => "quote_nullable",
        ScalarFunc::LikeEscape => "like_escape",
        ScalarFunc::SimilarToEscape => "similar_to_escape",
    }
}

fn explain_array_func(func: &ArrayFunc) -> &str {
    match func {
        ArrayFunc::ArrayNdims => "array_ndims",
        ArrayFunc::ArrayLength => "array_length",
        ArrayFunc::ArrayLower => "array_lower",
        ArrayFunc::ArrayUpper => "array_upper",
        ArrayFunc::Cardinality => "cardinality",
        ArrayFunc::ArrayDims => "array_dims",
        ArrayFunc::ArrayAppend => "array_append",
        ArrayFunc::ArrayPrepend => "array_prepend",
        ArrayFunc::ArrayCat => "array_cat",
        ArrayFunc::ArrayRemove => "array_remove",
        ArrayFunc::ArrayReplace => "array_replace",
        ArrayFunc::ArrayToString => "array_to_string",
        ArrayFunc::StringToArray => "string_to_array",
        ArrayFunc::ArrayPosition => "array_position",
        ArrayFunc::ArrayPositions => "array_positions",
        ArrayFunc::Contains => "contains",
        ArrayFunc::ContainedBy => "contained_by",
        ArrayFunc::Overlaps => "overlaps",
    }
}

fn explain_range_func(func: RangeFunc) -> &'static str {
    match func {
        RangeFunc::Lower => "lower",
        RangeFunc::Upper => "upper",
        RangeFunc::IsEmpty => "isempty",
        RangeFunc::LowerInc => "lower_inc",
        RangeFunc::UpperInc => "upper_inc",
        RangeFunc::LowerInf => "lower_inf",
        RangeFunc::UpperInf => "upper_inf",
    }
}

pub(crate) fn explain_regex_func(func: RegexFunc) -> &'static str {
    match func {
        RegexFunc::Replace => "regexp_replace",
        RegexFunc::Match => "regexp_match",
        RegexFunc::Like => "regexp_like",
        RegexFunc::Count => "regexp_count",
        RegexFunc::Substr => "regexp_substr",
        RegexFunc::Substring | RegexFunc::SimilarSubstring => "substring",
        RegexFunc::Instr => "regexp_instr",
        RegexFunc::SplitToArray => "regexp_split_to_array",
        RegexFunc::Matches => "regexp_matches",
        RegexFunc::SplitToTable => "regexp_split_to_table",
    }
}

fn explain_range_op(op: RangeOp) -> &'static str {
    match op {
        RangeOp::Contains => "contains",
        RangeOp::ContainsElem => "contains_elem",
        RangeOp::ContainedBy => "contained_by",
        RangeOp::ElemContainedBy => "elem_contained_by",
        RangeOp::Overlaps => "overlaps",
        RangeOp::Before => "before",
        RangeOp::After => "after",
        RangeOp::Overleft => "overleft",
        RangeOp::Overright => "overright",
        RangeOp::Adjacent => "adjacent",
    }
}

fn explain_range_set_op(op: RangeSetOp) -> &'static str {
    match op {
        RangeSetOp::Union => "union",
        RangeSetOp::Intersect => "intersect",
        RangeSetOp::Difference => "difference",
        RangeSetOp::Merge => "merge",
    }
}

fn explain_variadic_func(func: &VariadicFunc) -> &'static str {
    match func {
        VariadicFunc::NumNulls => "num_nulls",
        VariadicFunc::NumNonnulls => "num_nonnulls",
        VariadicFunc::Concat => "concat",
        VariadicFunc::ConcatWs => "concat_ws",
        VariadicFunc::Format => "format",
    }
}

fn explain_json_get(op: JsonGetOp) -> &'static str {
    match op {
        JsonGetOp::Arrow => "->",
        JsonGetOp::ArrowText => "->>",
        JsonGetOp::HashArrow => "#>",
        JsonGetOp::HashArrowText => "#>>",
    }
}

fn explain_json_has_key(kind: HasKeyKind) -> &'static str {
    match kind {
        HasKeyKind::One => "?",
        HasKeyKind::Any => "?|",
        HasKeyKind::All => "?&",
    }
}

fn explain_jsonpath_func(kind: JsonPathFnKind, tz: bool) -> String {
    let name = match kind {
        JsonPathFnKind::Exists => "jsonb_path_exists",
        JsonPathFnKind::ExistsSilent => "jsonb_path_exists_silent",
        JsonPathFnKind::QueryFirst => "jsonb_path_query_first",
        JsonPathFnKind::QueryArray => "jsonb_path_query_array",
        JsonPathFnKind::Match => "jsonb_path_match",
        JsonPathFnKind::MatchSilent => "jsonb_path_match_silent",
    };
    if tz {
        format!("{name}_tz")
    } else {
        name.to_string()
    }
}

fn explain_json_sql_func(kind: JsonSqlKind) -> &'static str {
    match kind {
        JsonSqlKind::Exists => "json_exists",
        JsonSqlKind::Value => "json_value",
        JsonSqlKind::Query => "json_query",
    }
}

#[allow(clippy::too_many_arguments)]
fn render_explain_json_sql(
    kind: JsonSqlKind,
    ctx: &RExpr,
    path: &RExpr,
    passing: &[RExpr],
    passing_names: &[String],
    returning: ScalarType,
    decimal: Option<&DecimalTypmod>,
    wrapper: JsonWrapper,
    on_empty: JsonOnBehavior,
    on_error: JsonOnBehavior,
    on_empty_default: Option<&RExpr>,
    on_error_default: Option<&RExpr>,
) -> String {
    let on_empty = explain_json_behavior(on_empty, on_empty_default);
    let on_error = explain_json_behavior(on_error, on_error_default);
    let mut out = format!(
        "{}({}, {}",
        explain_json_sql_func(kind),
        render_rexpr(ctx),
        render_rexpr(path)
    );
    for (i, (value, name)) in passing.iter().zip(passing_names).enumerate() {
        out.push_str(if i == 0 { " passing " } else { ", " });
        out.push_str(&render_rexpr(value));
        out.push_str(" as ");
        out.push_str(&crate::parser::quote_identifier(name));
    }
    match kind {
        JsonSqlKind::Exists => {
            out.push_str(&format!(" {on_error} on error"));
        }
        JsonSqlKind::Value => {
            out.push_str(&format!(
                " returning {} {on_empty} on empty {on_error} on error",
                explain_json_returning(returning, decimal),
            ));
        }
        JsonSqlKind::Query => {
            out.push_str(&format!(
                " returning {} {} keep quotes on scalar string {on_empty} on empty {on_error} on error",
                explain_json_returning(returning, decimal),
                explain_json_wrapper(wrapper),
            ));
        }
    }
    out.push(')');
    out
}

fn explain_json_returning(returning: ScalarType, decimal: Option<&DecimalTypmod>) -> String {
    if returning == ScalarType::Decimal
        && let Some(decimal) = decimal
    {
        return format!("decimal({},{})", decimal.precision, decimal.scale);
    }
    returning.canonical_name().to_string()
}

fn explain_json_wrapper(wrapper: JsonWrapper) -> &'static str {
    match wrapper {
        JsonWrapper::Without => "without array wrapper",
        JsonWrapper::Unconditional => "with unconditional array wrapper",
        JsonWrapper::Conditional => "with conditional array wrapper",
    }
}

fn explain_json_behavior(behavior: JsonOnBehavior, default: Option<&RExpr>) -> String {
    match behavior {
        JsonOnBehavior::Null => "null".to_string(),
        JsonOnBehavior::Error => "error".to_string(),
        JsonOnBehavior::True => "true".to_string(),
        JsonOnBehavior::False => "false".to_string(),
        JsonOnBehavior::Unknown => "unknown".to_string(),
        JsonOnBehavior::EmptyArray => "empty array".to_string(),
        JsonOnBehavior::EmptyObject => "empty object".to_string(),
        JsonOnBehavior::Default => format!(
            "default {}",
            render_rexpr(default.expect("a DEFAULT behavior carries its expression"))
        ),
    }
}

fn explain_json_predicate(kind: JsonPredicateKind) -> &'static str {
    match kind {
        JsonPredicateKind::Value => "",
        JsonPredicateKind::Scalar => " scalar",
        JsonPredicateKind::Array => " array",
        JsonPredicateKind::Object => " object",
    }
}

fn render_explain_value(value: &Value) -> String {
    match value {
        Value::Null
        | Value::Int(_)
        | Value::Bool(_)
        | Value::Decimal(_)
        | Value::Float32(_)
        | Value::Float64(_) => value.render(),
        _ => quote_explain_text(&value.render()),
    }
}

fn explain_subquery(kind: SubqueryKind, lhs: Option<&RExpr>, negated: bool) -> String {
    match kind {
        SubqueryKind::Scalar => "scalar(<subquery>)".to_string(),
        SubqueryKind::Exists => format!("{}exists(<subquery>)", if negated { "not " } else { "" }),
        SubqueryKind::In => format!(
            "{} {}in (<subquery>)",
            render_rexpr(lhs.expect("IN subquery has an lhs")),
            if negated { "not " } else { "" }
        ),
        SubqueryKind::Quantified { op, all, .. } => format!(
            "{} {} {}(<subquery>)",
            render_rexpr(lhs.expect("quantified subquery has an lhs")),
            bound_op_text(op),
            if all { "all" } else { "any" }
        ),
    }
}

/// EXPLAIN's canonical resolved-expression printer. Compounds are fully parenthesized and column
/// references use structural zero-based slots, so source aliases cannot perturb the spelling.
pub(crate) fn render_rexpr(e: &RExpr) -> String {
    let binary = |lhs: &RExpr, op: &str, rhs: &RExpr| {
        format!("({} {op} {})", render_rexpr(lhs), render_rexpr(rhs))
    };
    if let Some(k) = e.kreg() {
        // A host registration naming an engine kernel renders as its call is spelled, as a
        // callback's does (`RExpr::HostFunc` below): an operator infix with its symbol, a function
        // by its name.
        let args = kernel_args(e);
        if k.op && args.len() == 2 {
            return binary(args[0], &k.label, args[1]);
        }
        if k.op && args.len() == 1 {
            return format!("({} {})", k.label, render_rexpr(args[0]));
        }
        let args: Vec<String> = args.into_iter().map(render_rexpr).collect();
        return format!("{}({})", k.label, args.join(", "));
    }
    match e {
        RExpr::Column(i) => format!("#{i}"),
        RExpr::OuterColumn { level, index } => format!("outer({level},{index})"),
        RExpr::Param(i) => format!("${}", i + 1),
        RExpr::ConstInt(n) => n.to_string(),
        RExpr::ConstBool(b) => b.to_string(),
        RExpr::ConstText(s) => quote_explain_text(s),
        RExpr::ConstBpchar(s) => format!("{}::bpchar", quote_explain_text(s)),
        RExpr::ConstDecimal(d) => d.render(),
        RExpr::ConstFloat32(f) => Value::Float32(*f).render(),
        RExpr::ConstFloat64(f) => Value::Float64(*f).render(),
        RExpr::ConstEnum(e) => quote_explain_text(&e.label),
        // A host constant renders as its quoted output, as a built-in constant does (host-types.md §3).
        RExpr::ConstHost(v) => quote_explain_text(&v.render()),
        RExpr::EnumFunc { func, args, .. } => explain_call(func.name(), args),
        RExpr::ConstTimestamp(v) => quote_explain_text(&Value::Timestamp(*v).render()),
        RExpr::ConstTimestamptz(v) => quote_explain_text(&Value::Timestamptz(*v).render()),
        RExpr::ConstDate(v) => quote_explain_text(&Value::Date(*v).render()),
        RExpr::ConstTime(v) => quote_explain_text(&Value::Time(*v).render()),
        RExpr::ConstInterval(v) => quote_explain_text(&Value::Interval(*v).render()),
        RExpr::ConstJson(s) | RExpr::ConstJsonPath(s) => quote_explain_text(s),
        RExpr::ConstJsonb(v) => quote_explain_text(&Value::Jsonb((**v).clone()).render()),
        RExpr::ConstNull => "NULL".to_string(),
        RExpr::Row(fields) => explain_call("row", fields),
        RExpr::Array { elems, .. } => format!(
            "array[{}]",
            elems
                .iter()
                .map(render_rexpr)
                .collect::<Vec<_>>()
                .join(", ")
        ),
        RExpr::ConstArray(v) => quote_explain_text(&Value::Array((**v).clone()).render()),
        RExpr::ConstRange(v) => quote_explain_text(&Value::Range((**v).clone()).render()),
        RExpr::Field { base, index } => format!("{}.field{index}", render_rexpr(base)),
        RExpr::Subscript {
            base, subscripts, ..
        } => {
            let suffix = subscripts
                .iter()
                .map(|sub| match sub {
                    RSubscript::Index(index) => format!("[{}]", render_rexpr(index)),
                    RSubscript::Slice { lower, upper } => format!(
                        "[{}:{}]",
                        lower.as_deref().map(render_rexpr).unwrap_or_default(),
                        upper.as_deref().map(render_rexpr).unwrap_or_default()
                    ),
                })
                .collect::<String>();
            format!("{}{suffix}", render_rexpr(base))
        }
        RExpr::Cast { inner, target, .. } => {
            format!(
                "cast({} as {})",
                render_rexpr(inner),
                target.canonical_name()
            )
        }
        RExpr::ArrayCast { inner, .. } => format!("array_cast({})", render_rexpr(inner)),
        RExpr::CompositeCast { inner, to, .. } => {
            let target = match to {
                Some(ColType::Composite { name, .. }) => name.as_str(),
                Some(ColType::Enum(t)) => t.name.as_str(),
                Some(ColType::Host(h)) => h.entry.name.as_str(),
                _ => "text",
            };
            format!("cast({} as {target})", render_rexpr(inner))
        }
        RExpr::AssignCoerce { inner, column, .. } => {
            format!("assign({} as {column})", render_rexpr(inner))
        }
        RExpr::HostTypmod {
            inner,
            entry,
            array,
            typmod,
            ..
        } => {
            let mut target = host_typmod_name(entry, Some(*typmod));
            if *array {
                target.push_str("[]");
            }
            format!("cast({} as {target})", render_rexpr(inner))
        }
        RExpr::DomainCoerce { inner, label, .. } => match label {
            Some(l) => format!("cast({} as {l})", render_rexpr(inner)),
            None => render_rexpr(inner),
        },
        RExpr::Neg { operand, .. } => format!("(-{})", render_rexpr(operand)),
        RExpr::Not(operand) => format!("(not {})", render_rexpr(operand)),
        RExpr::Arith { op, lhs, rhs, .. } => binary(lhs, explain_arith_op(*op), rhs),
        RExpr::Compare { op, lhs, rhs, .. } => binary(lhs, bound_op_text(*op), rhs),
        RExpr::And(lhs, rhs) => binary(lhs, "and", rhs),
        RExpr::Or(lhs, rhs) => binary(lhs, "or", rhs),
        // The left-deep chain's rendering, built in one pass (cost.md §7f): every chain node's
        // opening parenthesis, then each operand closing one.
        RExpr::InList(operands) => {
            let mut text = "(".repeat(operands.len() - 1);
            text.push_str(&render_rexpr(&operands[0]));
            for operand in &operands[1..] {
                text.push_str(" or ");
                text.push_str(&render_rexpr(operand));
                text.push(')');
            }
            text
        }
        RExpr::JsonGet { op, base, arg } => binary(base, explain_json_get(*op), arg),
        RExpr::JsonContains { a, b } => binary(a, "@>", b),
        RExpr::JsonHasKey { kind, base, arg } => binary(base, explain_json_has_key(*kind), arg),
        RExpr::JsonConcat { a, b } => binary(a, "||", b),
        RExpr::JsonDelete { kind, base, arg } => binary(
            base,
            if *kind == DeleteKind::Path { "#-" } else { "-" },
            arg,
        ),
        RExpr::JsonSetInsert { mode, lax, args } => explain_call(
            if *lax {
                "jsonb_set_lax"
            } else if *mode == json::PathSetMode::Set {
                "jsonb_set"
            } else {
                "jsonb_insert"
            },
            args,
        ),
        RExpr::JsonObjectFromArrays { json, args } => {
            explain_call(if *json { "json_object" } else { "jsonb_object" }, args)
        }
        RExpr::JsonImage { func, args, .. } => explain_call(
            match func {
                JsonImageFunc::ToJson => "to_json",
                JsonImageFunc::ToJsonb => "to_jsonb",
                JsonImageFunc::ArrayToJson => "array_to_json",
                JsonImageFunc::RowToJson => "row_to_json",
                JsonImageFunc::JsonScalar => "json_scalar",
            },
            args,
        ),
        RExpr::JsonPathFn { kind, tz, args } => {
            explain_call(&explain_jsonpath_func(*kind, *tz), args)
        }
        RExpr::JsonSqlFn {
            kind,
            ctx,
            path,
            passing,
            passing_names,
            returning,
            decimal,
            wrapper,
            on_empty,
            on_error,
            on_empty_default,
            on_error_default,
        } => render_explain_json_sql(
            *kind,
            ctx,
            path,
            passing,
            passing_names,
            *returning,
            decimal.as_ref(),
            *wrapper,
            *on_empty,
            *on_error,
            on_empty_default.as_deref(),
            on_error_default.as_deref(),
        ),
        RExpr::IsNull { operand, negated } => format!(
            "({} is {}null)",
            render_rexpr(operand),
            if *negated { "not " } else { "" }
        ),
        RExpr::IsJson {
            operand,
            negated,
            kind,
            unique_keys,
        } => format!(
            "({} is {}json{}{})",
            render_rexpr(operand),
            if *negated { "not " } else { "" },
            explain_json_predicate(*kind),
            if *unique_keys {
                " with unique keys"
            } else {
                ""
            }
        ),
        RExpr::JsonCtor {
            operand,
            unique_keys,
        } => format!(
            "json({}{})",
            render_rexpr(operand),
            if *unique_keys {
                " with unique keys"
            } else {
                ""
            }
        ),
        RExpr::Distinct { lhs, rhs, negated } => binary(
            lhs,
            if *negated {
                "is not distinct from"
            } else {
                "is distinct from"
            },
            rhs,
        ),
        RExpr::Like {
            lhs,
            rhs,
            negated,
            insensitive,
        } => binary(
            lhs,
            match (*negated, *insensitive) {
                (false, false) => "like",
                (true, false) => "not like",
                (false, true) => "ilike",
                (true, true) => "not ilike",
            },
            rhs,
        ),
        RExpr::Regex {
            lhs,
            rhs,
            negated,
            insensitive,
            ..
        } => binary(
            lhs,
            match (*negated, *insensitive) {
                (false, false) => "~",
                (true, false) => "!~",
                (false, true) => "~*",
                (true, true) => "!~*",
            },
            rhs,
        ),
        RExpr::WidthBucketArray {
            operand,
            thresholds,
            ..
        } => format!(
            "width_bucket({}, {})",
            render_rexpr(operand),
            render_rexpr(thresholds)
        ),
        RExpr::Casing { upper, arg, .. } => explain_call(
            if *upper { "upper" } else { "lower" },
            std::slice::from_ref(arg),
        ),
        RExpr::AtTimeZone { zone, value, .. } => binary(value, "at time zone", zone),
        RExpr::DateTrunc {
            unit, value, zone, ..
        } => {
            let mut args = vec![render_rexpr(unit), render_rexpr(value)];
            if let Some(zone) = zone {
                args.push(render_rexpr(zone));
            }
            format!("date_trunc({})", args.join(", "))
        }
        RExpr::Extract { field, value } => format!("extract({field} from {})", render_rexpr(value)),
        RExpr::DateConvert { inner, to } => {
            format!("cast({} as {})", render_rexpr(inner), to.canonical_name())
        }
        RExpr::DateClock { offset_days } => format!("date_clock({offset_days})"),
        RExpr::Case { arms, els, .. } => {
            let arms = arms
                .iter()
                .map(|(cond, result)| {
                    format!("when {} then {}", render_rexpr(cond), render_rexpr(result))
                })
                .collect::<Vec<_>>()
                .join(" ");
            format!("(case {arms} else {} end)", render_rexpr(els))
        }
        RExpr::Coalesce { args, .. } => explain_call("coalesce", args),
        RExpr::GreatestLeast { args, greatest, .. } => {
            explain_call(if *greatest { "greatest" } else { "least" }, args)
        }
        RExpr::NullIf { args, .. } => explain_call("nullif", args),
        RExpr::ScalarFunc {
            func: ScalarFunc::ByteaConcat | ScalarFunc::TextConcat,
            args,
            ..
        } => binary(&args[0], "||", &args[1]),
        RExpr::ScalarFunc { func, args, .. } => explain_call(explain_scalar_func(*func), args),
        // A host operator renders infix with its symbol, as a built-in operator does
        // (extensibility.md §4.2.2); a host function call by its name (§5.1).
        RExpr::HostFunc {
            name,
            args,
            op: Some(_),
            ..
        } if args.len() == 2 => binary(&args[0], name, &args[1]),
        // A prefix operator (a host's or a database's) renders prefix, as unary minus does.
        RExpr::HostFunc {
            name,
            args,
            op: Some(_),
            ..
        } if args.len() == 1 => format!("({name} {})", render_rexpr(&args[0])),
        RExpr::HostFunc { name, args, .. } => explain_call(name, args),
        RExpr::ArrayFunc { func, args, .. } => explain_call(explain_array_func(func), args),
        RExpr::RangeFunc { func, args } => explain_call(explain_range_func(*func), args),
        RExpr::RegexFunc { func, args, .. } => explain_call(explain_regex_func(*func), args),
        RExpr::RangeCtor { elem, args } => explain_call(
            crate::range::range_name_for_element(*elem).unwrap_or("range"),
            args,
        ),
        RExpr::RangeOp { op, args, .. } => {
            explain_call(&format!("range_{}", explain_range_op(*op)), args)
        }
        RExpr::RangeSetOp { op, args } => {
            explain_call(&format!("range_{}", explain_range_set_op(*op)), args)
        }
        RExpr::Variadic { func, args, .. } => explain_call(explain_variadic_func(func), args),
        RExpr::JsonBuild {
            kind, json, args, ..
        } => explain_call(
            &format!(
                "{}_build_{}",
                if *json { "json" } else { "jsonb" },
                if *kind == JsonBuildKind::Array {
                    "array"
                } else {
                    "object"
                }
            ),
            args,
        ),
        RExpr::InValues {
            lhs, list, negated, ..
        } => format!(
            "{} {}in ({})",
            render_rexpr(lhs),
            if *negated { "not " } else { "" },
            list.iter()
                .map(render_explain_value)
                .collect::<Vec<_>>()
                .join(", ")
        ),
        RExpr::Quantified {
            op,
            all,
            lhs,
            array,
            ..
        } => format!(
            "{} {} {}({})",
            render_rexpr(lhs),
            bound_op_text(*op),
            if *all { "all" } else { "any" },
            render_rexpr(array)
        ),
        RExpr::Subquery {
            kind, lhs, negated, ..
        } => explain_subquery(kind.clone(), lhs.as_deref(), *negated),
        RExpr::InitPlan { slot, lhs } => {
            explain_subquery(slot.kind.clone(), lhs.as_deref(), slot.negated)
        }
    }
}

/// Count the top-level AND conjuncts of a predicate for compact, non-verbose plan text.
pub(crate) fn conjunct_count(e: &RExpr) -> i64 {
    match e {
        RExpr::And(l, r) => conjunct_count(l) + conjunct_count(r),
        _ => 1,
    }
}

/// Render a Limit node's `limit=N` / `offset=M` attributes (an absent side is omitted).
/// Resolve a `LIMIT` / `OFFSET` count to the plan's row count (spec/design/grammar.md §9). A literal
/// was checked by the parser. A parameter `$n` is typed `i64` and read from its bound value at plan
/// time (estimator.md §6.1: every execution takes its custom plan): NULL is no limit / no offset
/// (PostgreSQL's `LIMIT ALL` / `OFFSET 0`), a negative value is 2201W / 2201X. A probe plan, which
/// has no values, plans without the count; reading it makes the statement parameter-sensitive, so
/// the plan that runs is always planned with the value.
pub(crate) fn resolve_row_count(
    engine: &Engine,
    count: Option<crate::ast::RowCount>,
    is_limit: bool,
    ptypes: &mut ParamTypes,
) -> Result<Option<i64>> {
    let n1 = match count {
        None => return Ok(None),
        Some(crate::ast::RowCount::Value(v)) => return Ok(Some(v)),
        Some(crate::ast::RowCount::Param(n1)) => n1,
    };
    if engine.view_tracing() {
        return Err(EngineError::new(
            SqlState::UndefinedParameter,
            format!("there is no parameter ${n1}"),
        ));
    }
    let idx0 = (n1 as usize) - 1;
    ptypes.note(idx0, Some(ScalarType::Int64))?;
    let what = if is_limit { "LIMIT" } else { "OFFSET" };
    match plan_params::param_bound_value(idx0) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::Int(n)) if n < 0 => Err(EngineError::new(
            if is_limit {
                SqlState::InvalidRowCountInLimitClause
            } else {
                SqlState::InvalidRowCountInOffsetClause
            },
            format!("{what} must not be negative"),
        )),
        Some(Value::Int(n)) => Ok(Some(n)),
        Some(_) => Err(EngineError::new(
            SqlState::DatatypeMismatch,
            format!("argument of {what} must be type bigint"),
        )),
    }
}

pub(crate) fn limit_detail(limit: Option<i64>, offset: Option<i64>) -> String {
    let mut parts = Vec::new();
    if let Some(l) = limit {
        parts.push(format!("limit={l}"));
    }
    if let Some(o) = offset {
        parts.push(format!("offset={o}"));
    }
    if parts.is_empty() {
        "-".to_string()
    } else {
        parts.join(" ")
    }
}

/// Count the set entries in a touched-set mask.
pub(crate) fn count_true(mask: &[bool]) -> usize {
    mask.iter().filter(|&&b| b).count()
}

/// Whether a statement mutates the database (so autocommit must capture + durably persist it,
/// and a READ ONLY transaction must reject it — spec/design/transactions.md §4.1/§4.3). Reads
/// (`SELECT`, set operations) and transaction control run against the committed state / handle
/// state with no data mutation.
/// Map a `serial` pseudo-type name to its underlying integer scalar (spec/design/sequences.md §12) —
/// `serial`/`serial4` → i32, `bigserial`/`serial8` → i64, `smallserial`/`serial2` → i16. `None` for
/// any other name. Recognized **only** in a CREATE TABLE column-type position (the one caller); the
/// match is byte-exact (the parser passes the folded / quoted name).
pub(crate) fn serial_pseudo_type(name: &str) -> Option<ScalarType> {
    match name {
        "serial" | "serial4" => Some(ScalarType::Int32),
        "bigserial" | "serial8" => Some(ScalarType::Int64),
        "smallserial" | "serial2" => Some(ScalarType::Int16),
        _ => None,
    }
}

/// Resolve a parsed `SeqOptions` set into a validated `SequenceDef` (spec/design/sequences.md §1/§14),
/// shared by `CREATE SEQUENCE` and an IDENTITY column's `( seq_options )` (§13). The `AS` type (or the
/// `serial`/identity-supplied default) sets the default + validated bounds; then validates INCREMENT
/// (≠ 0), CACHE (≥ 1), explicit MIN/MAX within the type range, MINVALUE ≤ MAXVALUE, and START in
/// `[min, max]` (each `22023`). A fresh sequence starts with `last_value = start`, `is_called = false`.
/// `owned_by` carries the IDENTITY / `serial` owner link (`None` for a plain `CREATE SEQUENCE`).
pub(crate) fn build_sequence_def(
    name: &str,
    options: &SeqOptions,
    owned_by: Option<SeqOwner>,
) -> Result<SequenceDef> {
    // The value type (§14): `AS <type>` → the named type (22023 if not an integer type), else bigint.
    let dtype = match &options.data_type {
        Some(tn) => SeqDataType::from_type_name(tn).ok_or_else(|| {
            EngineError::new(
                SqlState::InvalidParameterValue,
                "sequence type must be smallint, integer, or bigint".to_string(),
            )
        })?,
        None => SeqDataType::BigInt,
    };
    let (type_min, type_max) = dtype.range();
    let increment = options.increment.unwrap_or(1);
    if increment == 0 {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            "INCREMENT must not be zero".to_string(),
        ));
    }
    let cache = options.cache.unwrap_or(1);
    if cache < 1 {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!("CACHE ({cache}) must be greater than zero"),
        ));
    }
    let (def_min, def_max) = dtype.default_bounds(increment);
    // An explicit MAXVALUE/MINVALUE outside the type range is 22023 — checked (MAX first, PG order)
    // BEFORE the MIN > MAX consistency check (§14.2).
    if let Some(Some(v)) = options.max_value
        && v > type_max
    {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!(
                "MAXVALUE ({v}) is out of range for sequence data type {}",
                dtype.pg_name()
            ),
        ));
    }
    if let Some(Some(v)) = options.min_value
        && v < type_min
    {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!(
                "MINVALUE ({v}) is out of range for sequence data type {}",
                dtype.pg_name()
            ),
        ));
    }
    // `Some(Some(v))` MINVALUE v / `Some(None)` NO MINVALUE / `None` unset → the type default.
    let min_value = match options.min_value {
        Some(Some(v)) => v,
        Some(None) | None => def_min,
    };
    let max_value = match options.max_value {
        Some(Some(v)) => v,
        Some(None) | None => def_max,
    };
    // PG requires MINVALUE strictly less than MAXVALUE (a one-value sequence is rejected); jed
    // previously allowed `==` — corrected here so CREATE and ALTER (sequences.md §15.2) agree with PG.
    if min_value >= max_value {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!("MINVALUE ({min_value}) must be less than MAXVALUE ({max_value})"),
        ));
    }
    // START defaults to MINVALUE (ascending) / MAXVALUE (descending) and must lie in [min, max].
    let start = options
        .start
        .unwrap_or(if increment < 0 { max_value } else { min_value });
    seq_bound_check_start(start, min_value, max_value)?;
    Ok(SequenceDef {
        name: name.to_string(),
        increment,
        min_value,
        max_value,
        start,
        cache,
        cycle: options.cycle.unwrap_or(false),
        last_value: start,
        is_called: false,
        owned_by,
    })
}

/// PG's START-in-bounds cross-check (`init_params`): `start ∈ [min, max]`, else 22023 with PG's
/// wording. Shared by `CREATE` (build_sequence_def) and `ALTER` (apply_seq_alter).
pub(crate) fn seq_bound_check_start(start: i64, min_value: i64, max_value: i64) -> Result<()> {
    if start < min_value {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!("START value ({start}) cannot be less than MINVALUE ({min_value})"),
        ));
    }
    if start > max_value {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!("START value ({start}) cannot be greater than MAXVALUE ({max_value})"),
        ));
    }
    Ok(())
}

/// PG's last_value (RESTART) cross-check (`init_params`): the post-edit `last_value ∈ [min, max]`,
/// else 22023. PG uses the "RESTART value …" wording even when no `RESTART` was written (§15.2).
pub(crate) fn seq_bound_check_last(last_value: i64, min_value: i64, max_value: i64) -> Result<()> {
    if last_value < min_value {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!("RESTART value ({last_value}) cannot be less than MINVALUE ({min_value})"),
        ));
    }
    if last_value > max_value {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!("RESTART value ({last_value}) cannot be greater than MAXVALUE ({max_value})"),
        ));
    }
    Ok(())
}

/// Re-edit an existing `SequenceDef` per `ALTER SEQUENCE s <options>` (spec/design/sequences.md §15.2)
/// — PG's `init_params` with `isInit = false`. Only the **written** options change; `last_value`/
/// `is_called` are preserved unless `restart` is given. `restart` is `None` (no `RESTART`),
/// `Some(None)` (bare `RESTART` → the stored `START`), or `Some(Some(n))` (`RESTART WITH n`). The
/// value type is not persisted (§14.4), so `NO MINVALUE`/`NO MAXVALUE` reset the open direction to the
/// bigint bound and an explicit bound is range-checked only by `i64` — a documented divergence for a
/// typed sequence. `data_type` must be `None` (the caller rejects `AS` as 0A000 first).
pub(crate) fn apply_seq_alter(
    existing: &SequenceDef,
    options: &SeqOptions,
    restart: Option<Option<i64>>,
    dtype: SeqDataType,
) -> Result<SequenceDef> {
    debug_assert!(
        options.data_type.is_none(),
        "ALTER ... AS is rejected 0A000 by the caller"
    );
    let mut def = existing.clone();
    if let Some(inc) = options.increment {
        if inc == 0 {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                "INCREMENT must not be zero".to_string(),
            ));
        }
        def.increment = inc;
    }
    if let Some(c) = options.cache {
        if c < 1 {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!("CACHE ({c}) must be greater than zero"),
            ));
        }
        def.cache = c;
    }
    // `NO MINVALUE`/`NO MAXVALUE` recompute the default for the (possibly new) INCREMENT sign
    // against `dtype`: bigint for `ALTER SEQUENCE`, since the value type is not persisted (§14.4),
    // the column type for an identity column's `ALTER TABLE … ALTER COLUMN … SET` (alter.md §2.8).
    // An explicit bound must lie in `dtype`'s range (MAX checked first, PG order). An unwritten
    // bound is preserved (PG keeps it even when the INCREMENT sign flips — sequences.md §15.2).
    let (def_min, def_max) = dtype.default_bounds(def.increment);
    let (type_min, type_max) = dtype.range();
    if let Some(Some(v)) = options.max_value
        && v > type_max
    {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!(
                "MAXVALUE ({v}) is out of range for sequence data type {}",
                dtype.pg_name()
            ),
        ));
    }
    if let Some(Some(v)) = options.min_value
        && v < type_min
    {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!(
                "MINVALUE ({v}) is out of range for sequence data type {}",
                dtype.pg_name()
            ),
        ));
    }
    match options.min_value {
        Some(Some(v)) => def.min_value = v,
        Some(None) => def.min_value = def_min,
        None => {}
    }
    match options.max_value {
        Some(Some(v)) => def.max_value = v,
        Some(None) => def.max_value = def_max,
        None => {}
    }
    if def.min_value >= def.max_value {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!(
                "MINVALUE ({}) must be less than MAXVALUE ({})",
                def.min_value, def.max_value
            ),
        ));
    }
    if let Some(s) = options.start {
        def.start = s;
    }
    // Cross-check 1: START ∈ [min, max].
    seq_bound_check_start(def.start, def.min_value, def.max_value)?;
    // RESTART (applied last, before the last_value cross-check).
    match restart {
        Some(Some(n)) => {
            def.last_value = n;
            def.is_called = false;
        }
        Some(None) => {
            def.last_value = def.start;
            def.is_called = false;
        }
        None => {}
    }
    // Cross-check 2: the preserved/restarted last_value ∈ [min, max].
    seq_bound_check_last(def.last_value, def.min_value, def.max_value)?;
    if let Some(c) = options.cycle {
        def.cycle = c;
    }
    Ok(def)
}

pub(crate) fn stmt_is_write(stmt: &Statement) -> bool {
    // EXPLAIN is a read: plain EXPLAIN plans without executing (even of a DML inner — it never
    // mutates). Only EXPLAIN ANALYZE runs the inner statement, so it is a write iff the inner is
    // (spec/design/explain.md §3).
    if let Statement::Explain { analyze, inner, .. } = stmt {
        return *analyze && stmt_is_write(inner);
    }
    matches!(
        stmt,
        Statement::Analyze(_)
            | Statement::CreateTable(_)
            | Statement::DropTable(_)
            | Statement::AlterTable(_)
            | Statement::CreateIndex(_)
            | Statement::DropIndex(_)
            | Statement::Reindex(_)
            | Statement::CreateType(_)
            | Statement::DropType(_)
            | Statement::AlterType(_)
            | Statement::CreateDomain(_)
            | Statement::AlterDomain(_)
            | Statement::DropDomain(_)
            | Statement::CreateFunction(_)
            | Statement::DropFunction(_)
            | Statement::AlterFunction(_)
            | Statement::CreateOperator(_)
            | Statement::DropOperator(_)
            | Statement::CreateAggregate(_)
            | Statement::DropAggregate(_)
            | Statement::CreateCast(_)
            | Statement::DropCast(_)
            | Statement::CreateSequence(_)
            | Statement::AlterSequence(_)
            | Statement::DropSequence(_)
            | Statement::CreateView(_)
            | Statement::DropView(_)
            | Statement::AlterView(_)
            | Statement::RefreshMatView(_)
            | Statement::Insert(_)
            | Statement::Update(_)
            | Statement::Delete(_)
            | Statement::Merge(_)
    )
    // A WITH statement with any data-modifying part is a write (it stages INSERT/UPDATE/DELETE
    // effects — writable-cte.md): it must take the write gate, accumulate into `working`, and commit.
    || matches!(stmt, Statement::With(wq) if with_has_dml(wq))
    // A read-shaped statement that calls a sequence-mutating function (nextval/setval) IS a write
    // (spec/design/sequences.md §4): it must take the write gate, stage the advance, and commit
    // (autocommit) — and is 25006 in a READ ONLY transaction, exactly like any other write.
    || stmt_calls_seq_mutator(stmt)
}

/// Whether `stmt`'s expression trees contain a sequence-MUTATING function call (`nextval`; in S2,
/// `setval`) anywhere — which makes an otherwise read-shaped statement a write (sequences.md §4).
/// Only the **read-shaped** statements need checking: INSERT/UPDATE/DELETE/DDL are already writes
/// (the `matches!` in [`stmt_is_write`] short-circuits before this), and an INSERT `VALUES` slot is
/// literal-only (no function call). `currval` is a pure read and is NOT counted. The `Expr` walk is
/// exhaustive (the compiler enforces it), so no expression position is missed.
pub(crate) fn stmt_calls_seq_mutator(stmt: &Statement) -> bool {
    match stmt {
        Statement::Select(s) => select_calls_seq_mutator(s),
        Statement::SetOp(so) => setop_calls_seq_mutator(so),
        Statement::With(w) => {
            w.ctes.iter().any(|c| cte_body_calls_seq_mutator(&c.body))
                || cte_body_calls_seq_mutator(&w.body)
        }
        _ => false,
    }
}

/// Whether a `cte_body` calls a sequence-mutating function. A query body delegates to the query
/// walk; a data-modifying body already makes the `WITH` a write (via [`with_has_dml`]), so this is
/// not reached for it — it is treated as a write regardless (writable-cte.md).
pub(crate) fn cte_body_calls_seq_mutator(body: &CteBody) -> bool {
    match body {
        CteBody::Query(q) => query_calls_seq_mutator(q),
        _ => true,
    }
}

pub(crate) fn query_calls_seq_mutator(qe: &QueryExpr) -> bool {
    match qe {
        QueryExpr::Select(s) => select_calls_seq_mutator(s),
        QueryExpr::SetOp(so) => setop_calls_seq_mutator(so),
        // A nested `WITH`'s CTE bodies and main body may call a sequence mutator (cte.md §7).
        QueryExpr::With(we) => {
            we.ctes.iter().any(|c| cte_body_calls_seq_mutator(&c.body))
                || query_calls_seq_mutator(&we.body)
        }
    }
}

pub(crate) fn setop_calls_seq_mutator(so: &SetOp) -> bool {
    query_calls_seq_mutator(&so.lhs)
        || query_calls_seq_mutator(&so.rhs)
        || order_keys_call_seq_mutator(&so.order_by)
}

/// Whether an ORDER BY / WITHIN GROUP / in-aggregate ORDER BY key list calls a sequence-mutating
/// function.
pub(crate) fn order_keys_call_seq_mutator(keys: &[OrderKey]) -> bool {
    keys.iter()
        .any(|k| k.expr.as_ref().is_some_and(expr_calls_seq_mutator))
}

/// Whether a window definition's PARTITION BY, ORDER BY, or frame offsets call a sequence-mutating
/// function.
pub(crate) fn window_def_calls_seq_mutator(w: &WindowDef) -> bool {
    w.partition.iter().any(expr_calls_seq_mutator)
        || w.order.iter().any(|k| expr_calls_seq_mutator(&k.expr))
        || w.frame
            .as_ref()
            .is_some_and(|f| frame_offsets(f).any(expr_calls_seq_mutator))
}

/// The offset expressions of a window frame's `n PRECEDING` / `n FOLLOWING` bounds.
pub(crate) fn frame_offsets(f: &WindowFrame) -> impl Iterator<Item = &Expr> {
    [&f.start, &f.end].into_iter().filter_map(|b| match b {
        FrameBound::Preceding(e) | FrameBound::Following(e) => Some(e.as_ref()),
        _ => None,
    })
}

pub(crate) fn select_calls_seq_mutator(s: &Select) -> bool {
    let item_calls = match &s.items {
        SelectItems::All(_) => false,
        SelectItems::Items(items) => items.iter().any(|i| expr_calls_seq_mutator(&i.expr)),
    };
    item_calls
        || s.from.as_ref().is_some_and(table_ref_calls)
        || s.joins
            .iter()
            .any(|j| table_ref_calls(&j.table) || j.on.as_ref().is_some_and(expr_calls_seq_mutator))
        || s.filter.as_ref().is_some_and(expr_calls_seq_mutator)
        || s.group_by.iter().any(|item| {
            let mut found = false;
            item.for_each_expr(&mut |e| found |= expr_calls_seq_mutator(e));
            found
        })
        || s.having.as_ref().is_some_and(expr_calls_seq_mutator)
        || s.windows
            .iter()
            .any(|(_, w)| window_def_calls_seq_mutator(w))
        || order_keys_call_seq_mutator(&s.order_by)
}

pub(crate) fn table_ref_calls(t: &TableRef) -> bool {
    t.args
        .as_ref()
        .is_some_and(|a| a.iter().any(expr_calls_seq_mutator))
        || t.subquery
            .as_ref()
            .is_some_and(|q| query_calls_seq_mutator(q))
        || t.values
            .as_ref()
            .is_some_and(|rows| rows.iter().flatten().any(expr_calls_seq_mutator))
        || t.json_table.as_ref().is_some_and(|jt| {
            expr_calls_seq_mutator(&jt.ctx)
                || expr_calls_seq_mutator(&jt.path)
                || jt.passing.iter().any(|p| expr_calls_seq_mutator(&p.expr))
        })
}

/// Exhaustive over `Expr` (the compiler enforces it): true iff the tree contains a sequence-
/// mutating call (`nextval` or `setval`).
pub(crate) fn expr_calls_seq_mutator(e: &Expr) -> bool {
    match e {
        Expr::FuncCall {
            name,
            args,
            filter,
            over,
            within_group,
            agg_order,
            ..
        } => {
            name == "nextval"
                || name == "setval"
                || args.iter().any(expr_calls_seq_mutator)
                || filter.as_deref().is_some_and(expr_calls_seq_mutator)
                || over.as_deref().is_some_and(window_def_calls_seq_mutator)
                || within_group
                    .as_deref()
                    .is_some_and(|keys| order_keys_call_seq_mutator(keys))
                || agg_order
                    .as_deref()
                    .is_some_and(|keys| order_keys_call_seq_mutator(keys))
        }
        Expr::Column(_, _)
        | Expr::QualifiedColumn { .. }
        | Expr::Literal(_, _)
        | Expr::TypedLiteral { .. }
        | Expr::Param(_, _) => false,
        Expr::Row(es, _) | Expr::Array(es, _) => es.iter().any(expr_calls_seq_mutator),
        Expr::FieldAccess { base, .. } | Expr::FieldStar { base } => expr_calls_seq_mutator(base),
        Expr::QualifiedStar { .. } => false,
        Expr::Subscript { base, subscripts } => {
            expr_calls_seq_mutator(base)
                || subscripts.iter().any(|s| match s {
                    SubscriptSpec::Index(x) => expr_calls_seq_mutator(x),
                    SubscriptSpec::Slice(lo, hi) => {
                        lo.as_ref().is_some_and(|x| expr_calls_seq_mutator(x))
                            || hi.as_ref().is_some_and(|x| expr_calls_seq_mutator(x))
                    }
                })
        }
        Expr::Cast { inner, .. }
        | Expr::Collate { inner, .. }
        | Expr::Extract { source: inner, .. }
        | Expr::Unary { operand: inner, .. } => expr_calls_seq_mutator(inner),
        Expr::IsNull { operand, .. }
        | Expr::IsJson { operand, .. }
        | Expr::JsonCtor { operand, .. } => expr_calls_seq_mutator(operand),
        Expr::JsonExists {
            ctx, path, passing, ..
        }
        | Expr::JsonValue {
            ctx, path, passing, ..
        }
        | Expr::JsonQuery {
            ctx, path, passing, ..
        } => {
            expr_calls_seq_mutator(ctx)
                || expr_calls_seq_mutator(path)
                || passing.iter().any(|p| expr_calls_seq_mutator(&p.expr))
        }
        Expr::Binary { lhs, rhs, .. }
        | Expr::IsDistinctFrom { lhs, rhs, .. }
        | Expr::Like { lhs, rhs, .. }
        | Expr::Regex { lhs, rhs, .. } => {
            expr_calls_seq_mutator(lhs) || expr_calls_seq_mutator(rhs)
        }
        Expr::Operator { lhs, rhs, .. } => {
            lhs.as_deref().is_some_and(expr_calls_seq_mutator) || expr_calls_seq_mutator(rhs)
        }
        Expr::In { lhs, list, .. } => {
            expr_calls_seq_mutator(lhs) || list.iter().any(expr_calls_seq_mutator)
        }
        Expr::Between { lhs, lo, hi, .. } => {
            expr_calls_seq_mutator(lhs) || expr_calls_seq_mutator(lo) || expr_calls_seq_mutator(hi)
        }
        Expr::Case {
            operand,
            whens,
            els,
            ..
        } => {
            operand.as_ref().is_some_and(|x| expr_calls_seq_mutator(x))
                || whens
                    .iter()
                    .any(|(c, r)| expr_calls_seq_mutator(c) || expr_calls_seq_mutator(r))
                || els.as_ref().is_some_and(|x| expr_calls_seq_mutator(x))
        }
        Expr::Coalesce(args, _) => args.iter().any(expr_calls_seq_mutator),
        Expr::GreatestLeast { args, .. } | Expr::NullIf { args, .. } => {
            args.iter().any(expr_calls_seq_mutator)
        }
        Expr::ScalarSubquery(q, _) | Expr::Exists(q, _) => query_calls_seq_mutator(q),
        Expr::InSubquery { lhs, query, .. } | Expr::QuantifiedSubquery { lhs, query, .. } => {
            expr_calls_seq_mutator(lhs) || query_calls_seq_mutator(query)
        }
        Expr::Quantified { lhs, array, .. } => {
            expr_calls_seq_mutator(lhs) || expr_calls_seq_mutator(array)
        }
    }
}

/// The privilege requirements collected from one statement (spec/design/session.md §5.3): the
/// per-table privileges, the named functions (each needs `EXECUTE`), and whether the statement is
/// DDL (gated by `allow_ddl`). Collected by an exhaustive AST walk (the `Expr` arm is compiler-
/// enforced exhaustive, mirroring [`expr_calls_seq_mutator`]).
#[derive(Default)]
pub(crate) struct PrivReq {
    /// `(table name, required privilege)` in source-walk order; deduplication is unnecessary (the
    /// check is idempotent and a fully-permissive session never reaches the walk).
    pub(crate) tables: Vec<(String, Privilege)>,
    /// `(database qualifier, name)` of every FROM relation reference that is not a CTE, in
    /// source-walk order — what a view reference may resolve to (views.md §4).
    pub(crate) relations: Vec<(Option<String>, String)>,
    /// Named functions called (each requires `EXECUTE`), in source-walk order.
    pub(crate) functions: Vec<String>,
    /// Whether the statement is DDL (CREATE / DROP / ALTER) — gated by `allow_ddl`.
    pub(crate) is_ddl: bool,
    /// Whether the DDL targets a SESSION-LOCAL temporary table (`CREATE TEMP TABLE`) — gated by
    /// `allow_temp_ddl` instead of `allow_ddl` (spec/design/temp-tables.md §5). Set for a `CREATE
    /// TEMP`; a `DROP` is classified by resolving the name in `check_privileges`.
    pub(crate) is_temp_ddl: bool,
}

impl PrivReq {
    pub(crate) fn need_table(&mut self, name: &str, p: Privilege) {
        self.tables.push((name.to_string(), p));
    }
    pub(crate) fn need_function(&mut self, name: &str) {
        self.functions.push(name.to_string());
    }
}

/// Collect the privilege requirements of `stmt` (spec/design/session.md §5.3). Transaction control
/// carries none (it is handled before dispatch); DDL just sets `is_ddl`.
pub(crate) fn collect_stmt_privs(stmt: &Statement, req: &mut PrivReq) {
    let locals = HashSet::new();
    match stmt {
        Statement::Analyze(analyze) => {
            req.is_ddl = true;
            req.need_table(&analyze.name, Privilege::Select);
        }
        // REINDEX is maintenance like ANALYZE (session.md §5.3): `allow_ddl`, plus SELECT on the
        // target table — an INDEX target's owning table is added by `check_privileges`, which can
        // resolve the index. DATABASE / SYSTEM need only `allow_ddl` (PostgreSQL's database-owner
        // check). The temp split (`allow_temp_ddl`) does not apply: it governs schema creation and
        // removal, not maintenance (spec/design/indexes.md §10).
        Statement::Reindex(rx) => {
            req.is_ddl = true;
            if rx.kind == ReindexKind::Table
                && let Some(name) = &rx.name
            {
                req.need_table(name, Privilege::Select);
            }
        }
        Statement::CreateTable(ct) => {
            req.is_ddl = true;
            // A temp table's DDL is gated by the temp-scoped split of `allow_ddl` (temp-tables.md §5):
            // `allow_temp_ddl` for a session-local temp table.
            req.is_temp_ddl = ct.temp;
            // `CREATE TABLE … AS` reads what its query reads, as PostgreSQL checks it when the query
            // runs; `WITH NO DATA` never runs the query, so it needs nothing on what the query names
            // (spec/design/create-table-as.md §4).
            if let Some(cta) = &ct.as_query
                && cta.with_data
            {
                collect_query_privs(&cta.query, req, &locals);
            }
        }
        Statement::DropTable(_)
        | Statement::CreateIndex(_)
        | Statement::DropIndex(_)
        | Statement::CreateType(_)
        | Statement::DropType(_)
        | Statement::AlterType(_)
        | Statement::CreateDomain(_)
        | Statement::AlterDomain(_)
        | Statement::DropDomain(_)
        | Statement::CreateFunction(_)
        | Statement::DropFunction(_)
        | Statement::AlterFunction(_)
        | Statement::CreateOperator(_)
        | Statement::DropOperator(_)
        | Statement::CreateAggregate(_)
        | Statement::DropAggregate(_)
        | Statement::CreateCast(_)
        | Statement::DropCast(_)
        | Statement::CreateSequence(_)
        | Statement::DropSequence(_)
        | Statement::AlterSequence(_)
        | Statement::AlterTable(_)
        | Statement::DropView(_)
        | Statement::AlterView(_) => req.is_ddl = true,
        // A materialized view's body is read with the creator's authority at every refresh, so
        // CREATE checks SELECT and EXECUTE on what it names — under WITH NO DATA too
        // (materialized-views.md §8). A plain view checks its owner privileges after planning.
        Statement::CreateView(cv) => {
            req.is_ddl = true;
            if cv.materialized
                && let Ok((body, _)) = crate::parser::parse_view_definition(&cv.body)
            {
                collect_query_privs(&body, req, &locals);
            }
        }
        // REFRESH is maintenance (`allow_ddl`); the EXECUTE on its stored body's functions is
        // added by `check_privileges`, which can read the catalog (materialized-views.md §8).
        Statement::RefreshMatView(_) => req.is_ddl = true,
        Statement::Insert(ins) => collect_insert_privs(ins, req, &locals),
        Statement::Select(sel) => collect_select_privs(sel, req, &locals),
        Statement::SetOp(so) => collect_setop_privs(so, req, &locals),
        Statement::With(wq) => collect_with_privs(wq, req, &locals),
        Statement::Update(upd) => collect_update_privs(upd, req, &locals),
        Statement::Delete(del) => collect_delete_privs(del, req, &locals),
        Statement::Merge(m) => collect_merge_privs(m, req, &locals),
        // EXPLAIN requires the inner statement's privileges (EXPLAIN INSERT needs INSERT, matching
        // PG). Plain EXPLAIN never executes, but authorization is checked on the inner regardless
        // (spec/design/explain.md §1).
        Statement::Explain { inner, .. } => collect_stmt_privs(inner, req),
        Statement::Begin { .. }
        | Statement::Commit
        | Statement::Rollback
        | Statement::Savepoint { .. } => {}
    }
}

pub(crate) fn collect_insert_privs(ins: &Insert, req: &mut PrivReq, locals: &HashSet<String>) {
    // The write target needs INSERT. A `VALUES` expression slot needs what its sublinks read and
    // the functions it calls (grammar.md §16); an `INSERT … SELECT` source needs SELECT on its tables.
    req.need_table(&ins.table, Privilege::Insert);
    // PostgreSQL's ON CONFLICT and RETURNING rules (session.md §5.3): a conflict target reads the
    // arbiter columns (SELECT), DO UPDATE also updates (UPDATE), and a RETURNING that reads a column
    // reads the target (SELECT). A target-less DO NOTHING and a column-free RETURNING read nothing.
    if let Some(oc) = &ins.on_conflict {
        if oc.target.is_some() {
            req.need_table(&ins.table, Privilege::Select);
        }
        if matches!(oc.action, ConflictAction::DoUpdate { .. }) {
            req.need_table(&ins.table, Privilege::Update);
        }
    }
    if returning_reads_columns(&ins.returning) {
        req.need_table(&ins.table, Privilege::Select);
    }
    match &ins.source {
        InsertSource::Query(q) => collect_query_privs(q, req, locals),
        InsertSource::Values(rows) => {
            for value in rows.iter().flatten() {
                if let InsertValue::Expr(e) = value {
                    collect_expr_privs(e, req, locals);
                }
            }
        }
    }
    if let Some(oc) = &ins.on_conflict
        && let ConflictAction::DoUpdate {
            assignments,
            filter,
        } = &oc.action
    {
        for a in assignments {
            collect_expr_privs(&a.value, req, locals);
        }
        if let Some(f) = filter {
            collect_expr_privs(f, req, locals);
        }
    }
    collect_returning_privs(&ins.returning, req, locals);
}

pub(crate) fn collect_update_privs(upd: &Update, req: &mut PrivReq, locals: &HashSet<String>) {
    req.need_table(&upd.table, Privilege::Update);
    // SELECT on the target if it reads any column (session.md §5.3, PostgreSQL's rule at table
    // granularity): a column/subquery-referencing WHERE, RETURNING, or assignment RHS. A constant-only
    // `SET a = 1`, `WHERE true`, or `RETURNING 1` reads nothing, so UPDATE alone suffices.
    let reads = upd.filter.as_ref().is_some_and(expr_reads_columns)
        || returning_reads_columns(&upd.returning)
        || upd.assignments.iter().any(|a| expr_reads_columns(&a.value));
    if reads {
        req.need_table(&upd.table, Privilege::Select);
    }
    for a in &upd.assignments {
        collect_expr_privs(&a.value, req, locals);
    }
    if let Some(f) = &upd.filter {
        collect_expr_privs(f, req, locals);
    }
    collect_returning_privs(&upd.returning, req, locals);
}

pub(crate) fn collect_delete_privs(del: &Delete, req: &mut PrivReq, locals: &HashSet<String>) {
    req.need_table(&del.table, Privilege::Delete);
    // DELETE reads the target's columns through a column/subquery-referencing WHERE or RETURNING
    // (session.md §5.3); `WHERE true` / `RETURNING 1` read nothing, so DELETE alone suffices.
    if del.filter.as_ref().is_some_and(expr_reads_columns)
        || returning_reads_columns(&del.returning)
    {
        req.need_table(&del.table, Privilege::Select);
    }
    if let Some(f) = &del.filter {
        collect_expr_privs(f, req, locals);
    }
    collect_returning_privs(&del.returning, req, locals);
}

/// A MERGE's privileges (spec/design/merge.md §10): SELECT on the target (its join condition
/// reads it), the write privilege of each action kind a clause names, SELECT on what the source
/// reads, and what every expression's sublinks and functions need.
pub(crate) fn collect_merge_privs(m: &Merge, req: &mut PrivReq, locals: &HashSet<String>) {
    use crate::ast::{MergeAction, MergeValue};
    req.need_table(&m.table, Privilege::Select);
    for c in &m.clauses {
        match &c.action {
            MergeAction::Update(_) => req.need_table(&m.table, Privilege::Update),
            MergeAction::Delete => req.need_table(&m.table, Privilege::Delete),
            MergeAction::Insert { .. } => req.need_table(&m.table, Privilege::Insert),
            MergeAction::DoNothing => {}
        }
    }
    collect_query_privs(&m.source, req, locals);
    collect_expr_privs(&m.on, req, locals);
    for c in &m.clauses {
        if let Some(cond) = &c.condition {
            collect_expr_privs(cond, req, locals);
        }
        match &c.action {
            MergeAction::Update(assigns) => {
                for a in assigns {
                    collect_expr_privs(&a.value, req, locals);
                }
            }
            MergeAction::Insert { values, .. } => {
                for v in values {
                    if let MergeValue::Expr(e) = v {
                        collect_expr_privs(e, req, locals);
                    }
                }
            }
            MergeAction::Delete | MergeAction::DoNothing => {}
        }
    }
    collect_returning_privs(&m.returning, req, locals);
}

pub(crate) fn collect_query_privs(qe: &QueryExpr, req: &mut PrivReq, locals: &HashSet<String>) {
    match qe {
        QueryExpr::Select(s) => collect_select_privs(s, req, locals),
        QueryExpr::SetOp(so) => collect_setop_privs(so, req, locals),
        // A nested WITH inherits the enclosing CTE names, then adds its own forward-visible names
        // (under RECURSIVE, each name is also visible inside its own body).
        QueryExpr::With(we) => {
            let mut scope = locals.clone();
            for cte in &we.ctes {
                if we.recursive {
                    scope.insert(cte.name.to_string());
                }
                collect_cte_body_privs(&cte.body, req, &scope);
                scope.insert(cte.name.to_string());
            }
            collect_query_privs(&we.body, req, &scope);
        }
    }
}

pub(crate) fn collect_setop_privs(so: &SetOp, req: &mut PrivReq, locals: &HashSet<String>) {
    collect_query_privs(&so.lhs, req, locals);
    collect_query_privs(&so.rhs, req, locals);
    collect_order_key_privs(&so.order_by, req, locals);
}

pub(crate) fn collect_with_privs(wq: &WithQuery, req: &mut PrivReq, locals: &HashSet<String>) {
    // A CTE name shadows a base table inside the WITH (a `FROM <cte>` is not a catalog object), so
    // it is added to the local scope and never privilege-checked. Forward-only visibility: each CTE
    // body sees the CTE names declared before it, and under RECURSIVE also its own name
    // (recursive-cte.md §3). A data-modifying body / primary needs the write privilege on its target
    // table (writable-cte.md).
    let mut scope = locals.clone();
    for cte in &wq.ctes {
        if wq.recursive {
            scope.insert(cte.name.to_string());
        }
        collect_cte_body_privs(&cte.body, req, &scope);
        scope.insert(cte.name.to_string());
    }
    collect_cte_body_privs(&wq.body, req, &scope);
}

/// Collect the privilege requirements of a `cte_body` — a query, or a data-modifying statement
/// (spec/design/writable-cte.md) which needs the write privilege on its target.
pub(crate) fn collect_cte_body_privs(body: &CteBody, req: &mut PrivReq, locals: &HashSet<String>) {
    match body {
        CteBody::Query(q) => collect_query_privs(q, req, locals),
        CteBody::Insert(ins) => collect_insert_privs(ins, req, locals),
        CteBody::Update(upd) => collect_update_privs(upd, req, locals),
        CteBody::Delete(del) => collect_delete_privs(del, req, locals),
        CteBody::Merge(m) => collect_merge_privs(m, req, locals),
    }
}

pub(crate) fn collect_select_privs(s: &Select, req: &mut PrivReq, locals: &HashSet<String>) {
    if let Some(from) = &s.from {
        collect_table_ref_privs(from, req, locals);
    }
    for j in &s.joins {
        collect_table_ref_privs(&j.table, req, locals);
        if let Some(on) = &j.on {
            collect_expr_privs(on, req, locals);
        }
    }
    if let SelectItems::Items(items) = &s.items {
        for it in items {
            collect_expr_privs(&it.expr, req, locals);
        }
    }
    if let Some(f) = &s.filter {
        collect_expr_privs(f, req, locals);
    }
    for item in &s.group_by {
        item.for_each_expr(&mut |g| collect_expr_privs(g, req, locals));
    }
    if let Some(h) = &s.having {
        collect_expr_privs(h, req, locals);
    }
    for (_, w) in &s.windows {
        collect_window_def_privs(w, req, locals);
    }
    collect_order_key_privs(&s.order_by, req, locals);
}

/// Walk an ORDER BY / WITHIN GROUP / in-aggregate ORDER BY key list (a bare column or ordinal key
/// has no expression).
pub(crate) fn collect_order_key_privs(
    keys: &[OrderKey],
    req: &mut PrivReq,
    locals: &HashSet<String>,
) {
    for e in keys.iter().filter_map(|k| k.expr.as_ref()) {
        collect_expr_privs(e, req, locals);
    }
}

/// Walk a window definition's PARTITION BY and ORDER BY expressions and its frame offsets
/// (window.md).
pub(crate) fn collect_window_def_privs(w: &WindowDef, req: &mut PrivReq, locals: &HashSet<String>) {
    for e in &w.partition {
        collect_expr_privs(e, req, locals);
    }
    for k in &w.order {
        collect_expr_privs(&k.expr, req, locals);
    }
    if let Some(f) = &w.frame {
        for e in frame_offsets(f) {
            collect_expr_privs(e, req, locals);
        }
    }
}

pub(crate) fn collect_table_ref_privs(t: &TableRef, req: &mut PrivReq, locals: &HashSet<String>) {
    if let Some(args) = &t.args {
        // A set-returning function used as a row source — EXECUTE on the function; its args are exprs.
        req.need_function(&t.name);
        for a in args {
            collect_expr_privs(a, req, locals);
        }
    } else if let Some(sub) = &t.subquery {
        collect_query_privs(sub, req, locals);
    } else if let Some(rows) = &t.values {
        for e in rows.iter().flatten() {
            collect_expr_privs(e, req, locals);
        }
    } else if let Some(jt) = &t.json_table {
        // JSON_TABLE is syntax, not a named function or a table: its name is only the row source's
        // label. The context item, path, and PASSING values are expressions (json-table.md).
        collect_expr_privs(&jt.ctx, req, locals);
        collect_expr_privs(&jt.path, req, locals);
        for p in &jt.passing {
            collect_expr_privs(&p.expr, req, locals);
        }
    } else if t.db.is_some() || !locals.contains(&t.name) {
        // A base-table reference (not a CTE / derived-table label) — needs SELECT. A qualified
        // name never resolves to a CTE (attached-databases.md §3), so a CTE cannot shadow it.
        req.need_table(&t.name, Privilege::Select);
        req.relations.push((t.db.clone(), t.name.clone()));
    }
}

/// Whether a RETURNING list reads the target's columns: `*` does, and so does any item that
/// references a column or holds a subquery.
pub(crate) fn returning_reads_columns(returning: &Option<ReturningClause>) -> bool {
    match returning {
        None => false,
        Some(ReturningClause {
            items: SelectItems::All(_),
            ..
        }) => true,
        Some(ReturningClause {
            items: SelectItems::Items(list),
            ..
        }) => list.iter().any(|it| expr_reads_columns(&it.expr)),
    }
}

pub(crate) fn collect_returning_privs(
    returning: &Option<ReturningClause>,
    req: &mut PrivReq,
    locals: &HashSet<String>,
) {
    if let Some(ReturningClause {
        items: SelectItems::Items(list),
        ..
    }) = returning
    {
        for it in list {
            collect_expr_privs(&it.expr, req, locals);
        }
    }
}

/// Exhaustive over `Expr` (compiler-enforced, mirroring [`expr_calls_seq_mutator`]): collect every
/// named function call (`EXECUTE`) and walk every subquery (its tables need `SELECT`).
pub(crate) fn collect_expr_privs(e: &Expr, req: &mut PrivReq, locals: &HashSet<String>) {
    match e {
        Expr::FuncCall {
            name,
            args,
            filter,
            over,
            within_group,
            agg_order,
            ..
        } => {
            req.need_function(name);
            for a in args {
                collect_expr_privs(a, req, locals);
            }
            // The positions outside the argument list run expressions too: the FILTER condition,
            // the WITHIN GROUP and in-aggregate ORDER BY keys (aggregates.md §11/§13/§22), and an
            // inline OVER definition (a named one is walked with its WINDOW clause).
            if let Some(f) = filter {
                collect_expr_privs(f, req, locals);
            }
            if let Some(keys) = within_group {
                collect_order_key_privs(keys, req, locals);
            }
            if let Some(keys) = agg_order {
                collect_order_key_privs(keys, req, locals);
            }
            if let Some(w) = over {
                collect_window_def_privs(w, req, locals);
            }
        }
        Expr::Column(_, _)
        | Expr::QualifiedColumn { .. }
        | Expr::Literal(_, _)
        | Expr::TypedLiteral { .. }
        | Expr::Param(_, _) => {}
        Expr::Row(es, _) | Expr::Array(es, _) => {
            for x in es {
                collect_expr_privs(x, req, locals);
            }
        }
        Expr::FieldAccess { base, .. } | Expr::FieldStar { base } => {
            collect_expr_privs(base, req, locals)
        }
        // `t.*` names a relation already in FROM — its SELECT privilege is required by the FROM
        // clause itself, so the star adds no new function/table privilege here.
        Expr::QualifiedStar { .. } => {}
        Expr::Subscript { base, subscripts } => {
            collect_expr_privs(base, req, locals);
            for s in subscripts {
                match s {
                    SubscriptSpec::Index(x) => collect_expr_privs(x, req, locals),
                    SubscriptSpec::Slice(lo, hi) => {
                        if let Some(x) = lo {
                            collect_expr_privs(x, req, locals);
                        }
                        if let Some(x) = hi {
                            collect_expr_privs(x, req, locals);
                        }
                    }
                }
            }
        }
        Expr::Cast { inner, .. }
        | Expr::Unary { operand: inner, .. }
        | Expr::Collate { inner, .. }
        | Expr::Extract { source: inner, .. } => collect_expr_privs(inner, req, locals),
        Expr::IsNull { operand, .. }
        | Expr::IsJson { operand, .. }
        | Expr::JsonCtor { operand, .. } => collect_expr_privs(operand, req, locals),
        Expr::JsonExists {
            ctx, path, passing, ..
        }
        | Expr::JsonValue {
            ctx, path, passing, ..
        }
        | Expr::JsonQuery {
            ctx, path, passing, ..
        } => {
            collect_expr_privs(ctx, req, locals);
            collect_expr_privs(path, req, locals);
            for p in passing {
                collect_expr_privs(&p.expr, req, locals);
            }
        }
        Expr::Binary { lhs, rhs, .. }
        | Expr::IsDistinctFrom { lhs, rhs, .. }
        | Expr::Like { lhs, rhs, .. }
        | Expr::Regex { lhs, rhs, .. } => {
            collect_expr_privs(lhs, req, locals);
            collect_expr_privs(rhs, req, locals);
        }
        Expr::Operator { lhs, rhs, .. } => {
            if let Some(lhs) = lhs {
                collect_expr_privs(lhs, req, locals);
            }
            collect_expr_privs(rhs, req, locals);
        }
        Expr::In { lhs, list, .. } => {
            collect_expr_privs(lhs, req, locals);
            for x in list {
                collect_expr_privs(x, req, locals);
            }
        }
        Expr::Between { lhs, lo, hi, .. } => {
            collect_expr_privs(lhs, req, locals);
            collect_expr_privs(lo, req, locals);
            collect_expr_privs(hi, req, locals);
        }
        Expr::Case {
            operand,
            whens,
            els,
            ..
        } => {
            if let Some(x) = operand {
                collect_expr_privs(x, req, locals);
            }
            for (c, r) in whens {
                collect_expr_privs(c, req, locals);
                collect_expr_privs(r, req, locals);
            }
            if let Some(x) = els {
                collect_expr_privs(x, req, locals);
            }
        }
        Expr::Coalesce(args, _) => {
            for a in args {
                collect_expr_privs(a, req, locals);
            }
        }
        Expr::GreatestLeast { args, .. } | Expr::NullIf { args, .. } => {
            for a in args {
                collect_expr_privs(a, req, locals);
            }
        }
        Expr::ScalarSubquery(q, _) | Expr::Exists(q, _) => collect_query_privs(q, req, locals),
        Expr::InSubquery { lhs, query, .. } | Expr::QuantifiedSubquery { lhs, query, .. } => {
            collect_expr_privs(lhs, req, locals);
            collect_query_privs(query, req, locals);
        }
        Expr::Quantified { lhs, array, .. } => {
            collect_expr_privs(lhs, req, locals);
            collect_expr_privs(array, req, locals);
        }
    }
}

/// Whether `e` reads a stored column or a subquery's rows — the trigger for an UPDATE's `SELECT`
/// requirement on its target (spec/design/session.md §5.3). A column reference (`Column` /
/// `QualifiedColumn` / a field/subscript over one) or any subquery counts; a pure constant /
/// parameter expression does not. Exhaustive over `Expr` (compiler-enforced).
pub(crate) fn expr_reads_columns(e: &Expr) -> bool {
    match e {
        Expr::Column(_, _) | Expr::QualifiedColumn { .. } => true,
        Expr::ScalarSubquery(_, _) | Expr::Exists(_, _) => true,
        Expr::Literal(_, _) | Expr::TypedLiteral { .. } | Expr::Param(_, _) => false,
        Expr::Row(es, _) | Expr::Array(es, _) => es.iter().any(expr_reads_columns),
        Expr::FieldAccess { base, .. } | Expr::FieldStar { base } => expr_reads_columns(base),
        // `t.*` reads the relation's columns (e.g. `RETURNING t.*`).
        Expr::QualifiedStar { .. } => true,
        Expr::Subscript { base, subscripts } => {
            expr_reads_columns(base)
                || subscripts.iter().any(|s| match s {
                    SubscriptSpec::Index(x) => expr_reads_columns(x),
                    SubscriptSpec::Slice(lo, hi) => {
                        lo.as_ref().is_some_and(|x| expr_reads_columns(x))
                            || hi.as_ref().is_some_and(|x| expr_reads_columns(x))
                    }
                })
        }
        Expr::Cast { inner, .. }
        | Expr::Unary { operand: inner, .. }
        | Expr::Collate { inner, .. }
        | Expr::Extract { source: inner, .. } => expr_reads_columns(inner),
        Expr::IsNull { operand, .. }
        | Expr::IsJson { operand, .. }
        | Expr::JsonCtor { operand, .. } => expr_reads_columns(operand),
        Expr::JsonExists {
            ctx, path, passing, ..
        }
        | Expr::JsonValue {
            ctx, path, passing, ..
        }
        | Expr::JsonQuery {
            ctx, path, passing, ..
        } => {
            expr_reads_columns(ctx)
                || expr_reads_columns(path)
                || passing.iter().any(|p| expr_reads_columns(&p.expr))
        }
        Expr::FuncCall { args, .. } => args.iter().any(expr_reads_columns),
        Expr::Binary { lhs, rhs, .. }
        | Expr::IsDistinctFrom { lhs, rhs, .. }
        | Expr::Like { lhs, rhs, .. }
        | Expr::Regex { lhs, rhs, .. } => expr_reads_columns(lhs) || expr_reads_columns(rhs),
        Expr::Operator { lhs, rhs, .. } => {
            lhs.as_deref().is_some_and(expr_reads_columns) || expr_reads_columns(rhs)
        }
        Expr::In { lhs, list, .. } => {
            expr_reads_columns(lhs) || list.iter().any(expr_reads_columns)
        }
        Expr::Between { lhs, lo, hi, .. } => {
            expr_reads_columns(lhs) || expr_reads_columns(lo) || expr_reads_columns(hi)
        }
        Expr::Case {
            operand,
            whens,
            els,
            ..
        } => {
            operand.as_ref().is_some_and(|x| expr_reads_columns(x))
                || whens
                    .iter()
                    .any(|(c, r)| expr_reads_columns(c) || expr_reads_columns(r))
                || els.as_ref().is_some_and(|x| expr_reads_columns(x))
        }
        Expr::Coalesce(args, _) => args.iter().any(expr_reads_columns),
        Expr::GreatestLeast { args, .. } | Expr::NullIf { args, .. } => {
            args.iter().any(expr_reads_columns)
        }
        Expr::InSubquery { .. } | Expr::QuantifiedSubquery { .. } => true,
        Expr::Quantified { lhs, array, .. } => expr_reads_columns(lhs) || expr_reads_columns(array),
    }
}

/// A short label for a statement kind, for the 25006 read-only-violation message (the message
/// text is informational — never matched; spec/design/conformance.md §2).
pub(crate) fn stmt_kind(stmt: &Statement) -> &'static str {
    match stmt {
        Statement::Analyze(_) => "ANALYZE",
        Statement::CreateTable(_) => "CREATE TABLE",
        Statement::DropTable(_) => "DROP TABLE",
        Statement::AlterTable(_) => "ALTER TABLE",
        Statement::CreateIndex(_) => "CREATE INDEX",
        Statement::DropIndex(_) => "DROP INDEX",
        Statement::Reindex(_) => "REINDEX",
        Statement::CreateType(_) => "CREATE TYPE",
        Statement::DropType(_) => "DROP TYPE",
        Statement::AlterType(_) => "ALTER TYPE",
        Statement::CreateDomain(_) => "CREATE DOMAIN",
        Statement::AlterDomain(_) => "ALTER DOMAIN",
        Statement::DropDomain(_) => "DROP DOMAIN",
        Statement::CreateFunction(_) => "CREATE FUNCTION",
        Statement::DropFunction(_) => "DROP FUNCTION",
        Statement::AlterFunction(_) => "ALTER FUNCTION",
        Statement::CreateOperator(_) => "CREATE OPERATOR",
        Statement::DropOperator(_) => "DROP OPERATOR",
        Statement::CreateAggregate(_) => "CREATE AGGREGATE",
        Statement::DropAggregate(_) => "DROP AGGREGATE",
        Statement::CreateCast(_) => "CREATE CAST",
        Statement::DropCast(_) => "DROP CAST",
        Statement::CreateSequence(_) => "CREATE SEQUENCE",
        Statement::AlterSequence(_) => "ALTER SEQUENCE",
        Statement::DropSequence(_) => "DROP SEQUENCE",
        Statement::CreateView(cv) if cv.materialized => "CREATE MATERIALIZED VIEW",
        Statement::CreateView(_) => "CREATE VIEW",
        Statement::DropView(dv) if dv.materialized => "DROP MATERIALIZED VIEW",
        Statement::DropView(_) => "DROP VIEW",
        Statement::AlterView(av) if av.materialized => "ALTER MATERIALIZED VIEW",
        Statement::AlterView(_) => "ALTER VIEW",
        Statement::RefreshMatView(_) => "REFRESH MATERIALIZED VIEW",
        Statement::Insert(_) => "INSERT",
        Statement::Update(_) => "UPDATE",
        Statement::Delete(_) => "DELETE",
        Statement::Merge(_) => "MERGE",
        Statement::Select(_) | Statement::SetOp(_) | Statement::With(_) => "SELECT",
        Statement::Explain { .. } => "EXPLAIN",
        Statement::Begin { .. } => "BEGIN",
        Statement::Commit => "COMMIT",
        Statement::Rollback => "ROLLBACK",
        Statement::Savepoint { op, .. } => match op {
            SavepointOp::Define => "SAVEPOINT",
            SavepointOp::Release => "RELEASE",
            SavepointOp::RollbackTo => "ROLLBACK",
        },
    }
}

/// The resolved (static) type of a column of (possibly composite) declared type `ty`, resolving a
/// composite reference against the database's type catalog (spec/design/composite.md §5). Recurses
/// for nested composites; the lookup always succeeds (`validate_composite_types` proved it).
pub(crate) fn resolved_type_of_col(ty: &Type, db: &Engine) -> ResolvedType {
    match ty {
        Type::Scalar(s) => resolved_type_of(*s),
        Type::Composite(r) => {
            let def = db
                .composite_type(&r.name)
                .expect("composite type reference resolved at load / CREATE TYPE");
            let fields = def
                .fields
                .iter()
                .map(|f| (f.name.clone(), resolved_type_of_col(&f.ty, db)))
                .collect();
            ResolvedType::Composite(Box::new(CompositeRType {
                name: Some(def.name.clone()),
                fields,
            }))
        }
        Type::Array(elem) => ResolvedType::Array(Box::new(resolved_type_of_col(elem, db))),
        Type::Range(elem) => ResolvedType::Range(Box::new(resolved_type_of_col(elem, db))),
        Type::Enum(r) => ResolvedType::Enum(
            db.enum_type(&r.name)
                .expect("enum type reference resolved at load / CREATE TABLE")
                .clone(),
        ),
        Type::Host(h) => ResolvedType::Host(h.entry_or_placeholder()),
        // An anonymous record round-trips to the nameless composite a `ROW(…)` resolves to.
        Type::Record(fields) => ResolvedType::Composite(Box::new(CompositeRType {
            name: None,
            fields: fields
                .iter()
                .map(|(name, ty)| (name.clone(), resolved_type_of_col(ty, db)))
                .collect(),
        })),
    }
}

/// The resolved (static) type of a column of scalar type `ty`.
pub(crate) fn resolved_type_of(ty: ScalarType) -> ResolvedType {
    if ty.is_text() {
        ResolvedType::Text
    } else if ty.is_bpchar() {
        ResolvedType::Bpchar
    } else if ty.is_bool() {
        ResolvedType::Bool
    } else if ty.is_decimal() {
        ResolvedType::Decimal
    } else if ty.is_bytea() {
        // The scalar the bytea family names is the preloaded bytea type (layout-classes.md §13.7).
        ResolvedType::bytea()
    } else if ty == ScalarType::Uuid {
        // The scalar the uuid family names is the preloaded uuid type (host-types.md §2.2).
        ResolvedType::uuid()
    } else if ty.is_timestamp() {
        ResolvedType::Timestamp
    } else if ty.is_timestamptz() {
        ResolvedType::Timestamptz
    } else if ty.is_interval() {
        ResolvedType::Interval
    } else if ty.is_date() {
        ResolvedType::Date
    } else if ty.is_time() {
        ResolvedType::Time
    } else if ty.is_json() {
        ResolvedType::Json
    } else if ty.is_jsonb() {
        ResolvedType::Jsonb
    } else if ty == ScalarType::JsonPath {
        ResolvedType::JsonPath
    } else if ty.is_float() {
        ResolvedType::Float(ty)
    } else {
        ResolvedType::Int(ty)
    }
}

/// A record whole-row reference (spec/design/grammar.md §15 "Whole-row references"): `ROW(…)` over
/// the relation's columns, typed as an anonymous record whose fields carry the column names — so
/// `row_to_json(t)` keys its members by them — and NULL where `presence` (a NOT NULL column) is NULL,
/// a NULL-extended row. `e` is the whole expression: a `GROUP BY t` key it matches reads that slot.
pub(crate) fn resolve_whole_row_record(
    scope: &Scope,
    agg: &AggCtx,
    e: &Expr,
    fields: Vec<(String, Resolved)>,
    presence: Option<Resolved>,
) -> Result<(RExpr, ResolvedType)> {
    if let Some((slot, ty)) = match_group_expr(agg, e) {
        return Ok((RExpr::Column(slot), ty));
    }
    let mut nodes = Vec::with_capacity(fields.len());
    let mut types = Vec::with_capacity(fields.len());
    for (field, r) in fields {
        let column = scope.column_of(r).name.clone();
        let (node, ty) = resolve_column_ref(scope, agg, r, &column)?;
        nodes.push(node);
        types.push((field, ty));
    }
    let ty = ResolvedType::Composite(Box::new(CompositeRType {
        name: None,
        fields: types,
    }));
    let row = RExpr::Row(nodes);
    let Some(p) = presence else {
        return Ok((row, ty));
    };
    let column = scope.column_of(p).name.clone();
    let (test, _) = resolve_column_ref(scope, agg, p, &column)?;
    Ok((
        RExpr::Case {
            arms: vec![(
                RExpr::IsNull {
                    operand: Box::new(test),
                    negated: false,
                },
                RExpr::ConstNull,
            )],
            els: Box::new(row),
            coerce_decimal: false,
        },
        ty,
    ))
}

/// Resolve one `Expr` into an `RExpr` plus its static type, against the FROM `scope`. `ctx`
/// is the type an untyped integer literal should adapt to (spec/design/types.md §6); `None`
/// defaults a bare literal to i64. A column reference resolves to a flat row index via the
/// scope — a bare name ambiguous across relations is 42702, an unknown qualifier is 42P01
/// (spec/design/grammar.md §15).
/// Turn a chain resolution into a resolved node + type. A `Local` column obeys the grouping
/// rule (a synthetic-slot reference in an aggregate projection, else 42803). An `Outer`
/// (correlated) reference is a per-outer-row CONSTANT, so it bypasses the grouping rule and
/// resolves to an `OuterColumn` reading the enclosing row at eval; its type is the ancestor
/// column's (spec/design/grammar.md §26).
pub(crate) fn resolve_column_ref(
    scope: &Scope,
    agg: &AggCtx,
    r: Resolved,
    name: &str,
) -> Result<(RExpr, ResolvedType)> {
    // A column whose type is or contains an unavailable host type cannot be read (host-types.md §9).
    if !matches!(r, Resolved::Layer { .. })
        && let Some(e) = unavailable_host(&scope.column_of(r).ty, &scope.catalog.read_snap())
    {
        return Err(e.unavailable_err());
    }
    match r {
        Resolved::Local(idx) => collect_column(scope, agg, idx, name),
        Resolved::Outer { level, index } => {
            let ty = resolved_type_of_col(&scope.column_of(r).ty, scope.catalog);
            outer_column_ref(scope, agg, level, index, ty, name)
        }
        Resolved::Layer { level, rel, col } => resolve_layer_ref(scope, agg, level, rel, col, name),
    }
}

/// Build the correlated reference to flat column `idx` of the scope `level` hops out (§26). An
/// ancestor that is GROUPED (`Scope::grouped_keys` — its projection / HAVING / ORDER BY planned this
/// subquery) hands the subquery its GROUP row, so the column must be one of its grouping keys (else
/// 42803, PostgreSQL's "subquery uses ungrouped column") and the node reads that key's slot; an
/// ungrouped ancestor hands its input row, read at the flat index. The index is thus always a slot
/// of the row the evaluator finds `level` frames out. An enclosing-query column that is itself a
/// GROUP BY key of THIS query reads this query's group slot instead (query.group_by_correlated) — so
/// a ROLLUP grand-total row sees it NULL, as in PostgreSQL.
pub(crate) fn outer_column_ref(
    scope: &Scope,
    agg: &AggCtx,
    level: usize,
    idx: usize,
    ty: ResolvedType,
    name: &str,
) -> Result<(RExpr, ResolvedType)> {
    // A virtual generated column reads as its expansion (generated-columns.md §5).
    if is_virtual_at(scope.ancestor(level), idx) {
        return resolve_virtual_column(scope, agg, level, idx, name);
    }
    let slot = match scope.ancestor(level).grouped_keys.borrow().as_deref() {
        Some(keys) => match keys.iter().position(|&k| k == idx) {
            Some(slot) => slot,
            None => {
                return Err(EngineError::new(
                    SqlState::GroupingError,
                    format!("subquery uses ungrouped column {name} from outer query"),
                ));
            }
        },
        None => idx,
    };
    if let Some((gslot, gty)) = match_group_outer(agg, level, slot) {
        return Ok((RExpr::Column(gslot), gty));
    }
    Ok((RExpr::OuterColumn { level, index: slot }, ty))
}

/// Resolve a composite field selection `base.field` (spec/design/composite.md §S4) given the
/// already-resolved `base` node and its static type: `base` must be composite — else 42809
/// (wrong_object_type, PG's "column notation applied to non-composite") — and `field` must name
/// one of its fields by exact name (PG folds the identifier), else 42703 (undefined_column).
/// Returns the `RExpr::Field` node carrying the fixed field ordinal, plus the field's static type.
pub(crate) fn resolve_field_of(
    base_node: RExpr,
    base_ty: ResolvedType,
    field: &str,
) -> Result<(RExpr, ResolvedType)> {
    let c = match base_ty {
        ResolvedType::Composite(c) => c,
        other => {
            return Err(EngineError::new(
                SqlState::WrongObjectType,
                format!(
                    "column notation .{field} applied to type {}, which is not a composite type",
                    other.type_name()
                ),
            ));
        }
    };
    match c.fields.iter().position(|(n, _)| n == field) {
        Some(idx) => {
            let fty = c.fields[idx].1.clone();
            Ok((
                RExpr::Field {
                    base: Box::new(base_node),
                    index: idx,
                },
                fty,
            ))
        }
        None => Err(undefined_column(field)),
    }
}

/// Plan a subquery operand against the scope chain (spec/design/grammar.md §26). Rejects a
/// non-SELECT context (UPDATE/DELETE/INSERT — `allow_subquery=false`) with 0A000. A `$N` inside
/// the subquery is allowed: the shared `params` table is threaded into the inner plan, so a
/// parameter typed by an inner context (`WHERE inner.col = $1`) infers statement-wide and is
/// unified with any outer use of the same `$N`. A parameter with **no** type context anywhere
/// stays uninferred and `finalize` raises 42P18 (a documented divergence from PostgreSQL, which
/// defaults such a `$N` to text — grammar.md §26). The inner query is resolved ONCE, with `scope`
/// as its parent, so correlated references become `OuterColumn` and errors fire even over an
/// empty outer.
/// Plan a ROW-VALUED subquery (grammar.md §26) whose left operand is a row constructor of `arity`
/// fields: the body must yield exactly `arity` columns (fewer / more is 42601, PostgreSQL's "subquery
/// has too few / too many columns"). Returns the plan and the anonymous composite type its rows take
/// (fields `f1…fN` over the column types, like a `ROW(…)` constructor).
pub(crate) fn plan_row_subquery(
    scope: &Scope,
    inner: &QueryExpr,
    arity: usize,
    agg: &AggCtx,
    params: &mut ParamTypes,
) -> Result<(QueryPlan, ResolvedType)> {
    let plan = plan_subquery(scope, inner, agg, params)?;
    let n = plan.column_types().len();
    if n != arity {
        let which = if n < arity { "few" } else { "many" };
        return Err(EngineError::new(
            SqlState::SyntaxError,
            format!("subquery has too {which} columns"),
        ));
    }
    let fields = plan
        .column_types()
        .iter()
        .enumerate()
        .map(|(i, ty)| (format!("f{}", i + 1), ty.clone()))
        .collect();
    let ty = ResolvedType::Composite(Box::new(CompositeRType { name: None, fields }));
    Ok((plan, ty))
}

/// Plan the body of an `IN` / `ANY` / `ALL` subquery, returning the plan, the element type each body
/// row contributes, and whether it is ROW-VALUED. A row-constructor `lhs` makes it row-valued
/// (`plan_row_subquery`); any other `lhs` needs exactly one body column (42601 otherwise).
/// The comparison collation of `lhs IN / op ANY|ALL (SELECT …)` (spec/design/collation.md §1): the
/// left operand's derivation combined with the body column's, which is implicit outside the
/// subquery. A conflict is 42P22. `None` for a non-collatable or row-valued comparison.
fn membership_collation(
    scope: &Scope,
    lhs: &Expr,
    lt: &ResolvedType,
    elem: &ResolvedType,
    row_valued: bool,
    plan: &QueryPlan,
) -> Result<Option<std::sync::Arc<Collation>>> {
    if row_valued || !lt.collatable() || !elem.collatable() {
        return Ok(None);
    }
    let d = combine_deriv(
        derive_collation(scope, lhs)?,
        subquery_output_deriv(&plan.column_derivs()[0]),
    )?;
    resolve_deriv(scope.catalog, d)
}

fn plan_membership_subquery(
    scope: &Scope,
    lhs: &Expr,
    inner: &QueryExpr,
    agg: &AggCtx,
    params: &mut ParamTypes,
) -> Result<(QueryPlan, ResolvedType, bool)> {
    if let Expr::Row(items, _) = lhs {
        let (plan, ty) = plan_row_subquery(scope, inner, items.len(), agg, params)?;
        return Ok((plan, ty, true));
    }
    let plan = plan_subquery(scope, inner, agg, params)?;
    if plan.column_types().len() != 1 {
        return Err(EngineError::new(
            SqlState::SyntaxError,
            "subquery has too many columns",
        ));
    }
    let elem = plan.column_types()[0].clone();
    Ok((plan, elem, false))
}

pub(crate) fn plan_subquery(
    scope: &Scope,
    inner: &QueryExpr,
    agg: &AggCtx,
    params: &mut ParamTypes,
) -> Result<QueryPlan> {
    if !scope.allow_subquery {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "subqueries are only supported in a SELECT statement",
        ));
    }
    // Any subquery makes the enclosing plan un-cacheable: the fold pass rewrites an uncorrelated one
    // (or an uncorrelated one nested inside a correlated one) into a constant using THIS execution's
    // bound params, so a reused plan would carry another execution's folded constants. Every subquery
    // form (scalar / EXISTS / IN / quantified) funnels through here.
    params.uncacheable = true;
    // The inner query sees whether THIS level evaluates its row grouped (`Scope::grouped_keys`): a
    // collecting context plans the subquery over the group row, any other over the input row.
    let saved = scope.grouped_keys.replace(grouped_keys_of(agg));
    let outer_unsafe = std::mem::take(&mut params.attempt_unsafe);
    let plan = scope
        .catalog
        .plan_query(inner, Some(scope), scope.ctes, params);
    scope.grouped_keys.replace(saved);
    params.last_subquery_attempt_safe = !params.attempt_unsafe;
    params.attempt_unsafe |= outer_unsafe;
    plan
}

/// The grouping keys a collecting context evaluates over (the group-row slot order), or `None` for a
/// context that reads the input row.
fn grouped_keys_of(agg: &AggCtx) -> Option<Vec<usize>> {
    match agg {
        AggCtx::Collect { group_keys, .. } | AggCtx::GroupedWindow { group_keys, .. } => {
            Some(group_keys.clone())
        }
        AggCtx::Forbidden | AggCtx::Window { .. } => None,
    }
}

/// Resolve one array-subscript bound to an integer `RExpr` (a literal adapts to int4; a non-integer
/// is 42804). A NULL-typed bound is accepted — it evaluates to a NULL subscript → NULL result.
pub(crate) fn resolve_subscript_int(
    scope: &Scope,
    e: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<RExpr> {
    let (node, ty) = resolve(scope, e, Some(ScalarType::Int32), agg, params)?;
    if !matches!(ty, ResolvedType::Int(_) | ResolvedType::Null) {
        return Err(type_error(format!(
            "array subscript must be an integer, not {}",
            ty.type_name()
        )));
    }
    Ok(node)
}

pub(crate) fn resolve(
    scope: &Scope,
    e: &Expr,
    ctx: Option<ScalarType>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let r = resolve_node(scope, e, ctx, agg, params).map_err(|err| locate_node_error(err, e))?;
    note_cast_operand(params, e, &r.1);
    Ok(r)
}

/// Record `e`'s resolved type when it is the operand of the innermost `CAST(x AS t)` being
/// resolved (spec/design/error-fields.md §10.2).
fn note_cast_operand(params: &mut ParamTypes, e: &Expr, ty: &ResolvedType) {
    if let Some((addr, slot)) = params.cast_operands.last_mut()
        && *addr == e as *const Expr as usize
    {
        *slot = Some(ty.clone());
    }
}

/// Whether `CAST(inner AS t)` — resolved to type `target_ty` with typmod `target_tm` — is a
/// **no-op**, PostgreSQL's `coerce_to_target_type` returning `inner` itself (spec/design/
/// error-fields.md §10.2): `inner`'s type is exactly the target's and its typmod equals the
/// target's. A numeric literal has PostgreSQL's literal type (an integer that fits `i32` is
/// `i32`, else `i64`; one with a point is `decimal`), a bind parameter is never a no-op, and a
/// domain-typed operand is its own type (never a no-op to a base type). `operand_ty` is
/// `inner`'s resolved type, when it was observed.
fn cast_is_noop(
    scope: &Scope,
    inner: &Expr,
    operand_ty: Option<&ResolvedType>,
    target_ty: &ResolvedType,
    target_tm: Typmod,
) -> Option<bool> {
    let inner_ty = match inner {
        Expr::Param(..) => return Some(false),
        Expr::Literal(Literal::Int(n), _) => {
            if i32::try_from(*n).is_ok() {
                ResolvedType::Int(ScalarType::Int32)
            } else {
                ResolvedType::Int(ScalarType::Int64)
            }
        }
        Expr::Literal(Literal::Decimal(_), _) => ResolvedType::Decimal,
        _ => match operand_ty {
            Some(t) => t.clone(),
            // A ROW(…) cast to a composite type casts field by field and never resolves the ROW as
            // one value (resolve_row_to_composite): an anonymous record into a named type always
            // converts.
            None if matches!(inner, Expr::Row(..)) => return Some(false),
            None => return None,
        },
    };
    if operand_domain(scope, inner).is_some() {
        return Some(false);
    }
    Some(&inner_ty == target_ty && derive_typmod(scope, inner) == target_tm)
}

/// The domain `e` is typed by syntactically: a column declared with a domain, or a cast to one
/// (spec/design/error-fields.md §10.2 — a domain is its own type for the no-op test).
fn operand_domain(scope: &Scope, e: &Expr) -> Option<String> {
    match e {
        Expr::Column(..) | Expr::QualifiedColumn { .. } => {
            let r = match e {
                Expr::Column(name, _) => scope.resolve_bare(name).ok()?,
                Expr::QualifiedColumn {
                    qualifier, name, ..
                } => scope.resolve_qualified(qualifier, name).ok()?,
                _ => return None,
            };
            scope.column_of(r).domain.as_ref().map(|d| d.type_text())
        }
        Expr::Cast { type_name, .. } if is_domain_cast_target(scope, type_name) => {
            Some(type_name.clone())
        }
        _ => None,
    }
}

/// An operand's first, hint-free resolution, kept so a second, hinted pass can reuse it
/// ([`re_resolve`]). Two-pass operand resolution (`||`, the containment operators, the polymorphic
/// array functions, …) resolves an operand once to learn its type, then again with the element type
/// its sibling fixed. Resolving the whole operand twice would resolve every nested two-pass operand
/// twice per level, so a nested chain would cost `2^depth` before any cost is metered (cost.md §7).
pub(crate) struct FirstPass {
    pub(crate) node: RExpr,
    pub(crate) ty: ResolvedType,
    /// The child results a hint passes through to, for an `ARRAY[…]`, `COLLATE`, or unary minus
    /// whose children the hint can change; `Opaque` otherwise.
    shape: Shape,
}

enum Shape {
    Opaque,
    /// An `ARRAY[…]` constructor: each item's type and shape (its node is the array's element).
    Array(Vec<(ResolvedType, Shape)>),
    /// A `COLLATE` (the node is the operand's) or unary minus: the operand's type and shape.
    Wrap(ResolvedType, Box<Shape>),
}

impl FirstPass {
    /// A first pass taken as final: a second pass resolves `e` afresh only if it is hint-sensitive.
    pub(crate) fn opaque((node, ty): (RExpr, ResolvedType)) -> FirstPass {
        FirstPass {
            node,
            ty,
            shape: Shape::Opaque,
        }
    }

    pub(crate) fn into_pair(self) -> (RExpr, ResolvedType) {
        (self.node, self.ty)
    }
}

/// Whether resolving `e` under a hint can differ from resolving it with none. The hint (`ctx`)
/// reaches only an integer, decimal, or string literal and a bind parameter, through an `ARRAY[…]`,
/// a `COLLATE`, or a unary minus. Every other node resolves its children with hints of its own, so
/// its resolution is the same under any hint: the same node, type, errors, and parameter types
/// (a repeated parameter inference is an idempotent join, `ParamTypes::note_col`).
pub(crate) fn hint_sensitive(e: &Expr) -> bool {
    match e {
        Expr::Literal(Literal::Int(_) | Literal::Decimal(_) | Literal::Text(_), _)
        | Expr::Param(_, _) => true,
        Expr::Array(items, _) => items.iter().any(hint_sensitive),
        Expr::Collate { inner, .. } => hint_sensitive(inner),
        Expr::Unary {
            op: UnaryOp::Neg,
            operand,
            ..
        } => hint_sensitive(operand),
        _ => false,
    }
}

/// Resolve `e` with no hint, as `resolve(scope, e, None, …)`, keeping what [`re_resolve`] needs.
pub(crate) fn resolve_first(
    scope: &Scope,
    e: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<FirstPass> {
    resolve_first_node(scope, e, agg, params).map_err(|err| locate_node_error(err, e))
}

fn resolve_first_node(
    scope: &Scope,
    e: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<FirstPass> {
    // A node matching a GROUP BY expression resolves to its group slot under any hint.
    if !hint_sensitive(e) || match_group_expr(agg, e).is_some() {
        let (node, ty) = resolve_node(scope, e, None, agg, params)?;
        return Ok(FirstPass {
            node,
            ty,
            shape: Shape::Opaque,
        });
    }
    match e {
        // Each arm is outlined (stack.rs): its locals would otherwise widen the frame every nested
        // call of a two-pass operand resolver pays for.
        Expr::Array(items, _) => outline(|| {
            let mut nodes = Vec::with_capacity(items.len());
            let mut elem_types = Vec::with_capacity(items.len());
            let mut shapes = Vec::with_capacity(items.len());
            for it in items {
                let first = resolve_first(scope, it, agg, params)?;
                nodes.push(first.node);
                elem_types.push(first.ty.clone());
                shapes.push((first.ty, first.shape));
            }
            let (node, ty) = array_ctor_node(scope, items, nodes, &mut elem_types, agg, params)?;
            // An item converted to a host common type (host-types.md §5.3) is kept as converted.
            for (shape, t) in shapes.iter_mut().zip(elem_types) {
                shape.0 = t;
            }
            Ok(FirstPass {
                node,
                ty,
                shape: Shape::Array(shapes),
            })
        }),
        Expr::Collate {
            inner, collation, ..
        } => outline(|| {
            let first = resolve_first(scope, inner, agg, params)?;
            let (node, ty) = collate_node(scope, collation, (first.node, first.ty.clone()))?;
            Ok(FirstPass {
                node,
                ty,
                shape: Shape::Wrap(first.ty, Box::new(first.shape)),
            })
        }),
        Expr::Unary {
            op: UnaryOp::Neg,
            operand,
            ..
        } => outline(|| {
            let m = has_prefix_minus(scope).then(|| mark_probe(agg, params));
            let first = resolve_first(scope, operand, agg, params)?;
            if let Some(m) = m.filter(|_| neg_result(&first.ty).is_err()) {
                // A host prefix operator of `-` may serve the operand: resolved whole, as a
                // converted host operand is.
                rewind_probe(agg, params, &m);
                let (node, ty) = resolve_node(scope, e, None, agg, params)?;
                return Ok(FirstPass {
                    node,
                    ty,
                    shape: Shape::Opaque,
                });
            }
            // A host operand converted through its implicit cast (neg_host_node) is resolved whole
            // again by a second pass, not re-wrapped.
            let host = super::host_unify::is_host_registered(&first.ty);
            let (node, ty) = neg_host_node(scope, params, (first.node, first.ty.clone()))?;
            let shape = if host {
                Shape::Opaque
            } else {
                Shape::Wrap(first.ty, Box::new(first.shape))
            };
            Ok(FirstPass { node, ty, shape })
        }),
        _ => {
            let (node, ty) = resolve_node(scope, e, None, agg, params)?;
            Ok(FirstPass {
                node,
                ty,
                shape: Shape::Opaque,
            })
        }
    }
}

/// Resolve `e` under the hint `ctx`, as `resolve(scope, e, ctx, …)`, given its [`resolve_first`]
/// result. Only the literals and parameters the hint reaches are resolved again; every other
/// subexpression keeps its first resolution, so each is resolved once however deeply two-pass
/// operands nest.
pub(crate) fn re_resolve(
    scope: &Scope,
    e: &Expr,
    ctx: Option<ScalarType>,
    first: FirstPass,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    if !hint_sensitive(e) {
        return Ok(first.into_pair());
    }
    re_resolve_node(scope, e, ctx, first, agg, params).map_err(|err| locate_node_error(err, e))
}

fn re_resolve_node(
    scope: &Scope,
    e: &Expr,
    ctx: Option<ScalarType>,
    first: FirstPass,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    match (e, first.shape, first.node) {
        (Expr::Array(items, _), Shape::Array(shapes), RExpr::Array { elems, .. }) => {
            let mut nodes = Vec::with_capacity(items.len());
            let mut elem_types = Vec::with_capacity(items.len());
            for ((it, node), (ty, shape)) in items.iter().zip(elems).zip(shapes) {
                let (node, ty) =
                    re_resolve(scope, it, ctx, FirstPass { node, ty, shape }, agg, params)?;
                nodes.push(node);
                elem_types.push(ty);
            }
            array_ctor_node(scope, items, nodes, &mut elem_types, agg, params)
        }
        (
            Expr::Collate {
                inner, collation, ..
            },
            Shape::Wrap(ty, shape),
            node,
        ) => {
            let first = FirstPass {
                node,
                ty,
                shape: *shape,
            };
            let inner = re_resolve(scope, inner, ctx, first, agg, params)?;
            collate_node(scope, collation, inner)
        }
        (
            Expr::Unary {
                op: UnaryOp::Neg,
                operand,
                ..
            },
            Shape::Wrap(ty, shape),
            RExpr::Neg { operand: node, .. },
        ) => {
            let first = FirstPass {
                node: *node,
                ty,
                shape: *shape,
            };
            let operand = re_resolve(scope, operand, ctx, first, agg, params)?;
            neg_node(operand)
        }
        // A literal, a parameter, or a node resolved whole the first time: resolve it afresh.
        _ => resolve_node(scope, e, ctx, agg, params),
    }
}

/// Resolve a bare `ARRAY[…]` constructor beside an operand of host type `e`, given its
/// [`resolve_first`] result: each bare string literal element is read by the type's input, every
/// other element keeps its resolution alone, and the elements unify as in any constructor
/// (array-functions.md §11.5 item 15).
pub(crate) fn host_array_ctor(
    scope: &Scope,
    array: &Expr,
    e: &crate::host_type::HostEntry,
    first: FirstPass,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let FirstPass { node, ty, shape } = first;
    match (array, shape, node) {
        (Expr::Array(items, _), Shape::Array(shapes), RExpr::Array { elems, .. })
            if !items.is_empty() =>
        {
            let mut nodes = Vec::with_capacity(items.len());
            let mut elem_types = Vec::with_capacity(items.len());
            for ((it, node), (ty, _)) in items.iter().zip(elems).zip(shapes) {
                if matches!(it, Expr::Literal(Literal::Text(_), _)) {
                    nodes.push(super::host_resolve::host_literal_const(e, it)?);
                    elem_types.push(ResolvedType::Host(e.clone()));
                } else {
                    nodes.push(node);
                    elem_types.push(ty);
                }
            }
            array_ctor_node(scope, items, nodes, &mut elem_types, agg, params)
        }
        (_, _, node) => Ok((node, ty)),
    }
}

/// Build an `ARRAY[…]` constructor from its resolved items (spec/design/array.md §1). The item types
/// unify; items that are themselves arrays make a **nested** (multidim-stacking) constructor whose
/// result is the SAME array type (dimension-agnostic, spec/design/array.md §2/§4), otherwise it is a
/// flat 1-D array of the unified element.
///
/// The elements unify as COALESCE's arguments do (types.md §4): a bpchar / text mix converts to the
/// first's type, an f32 element of an f64 array is wrapped in the ordinary f32 → f64 cast (charged,
/// as a COALESCE argument's — cost.md "Mixed-width floats"), and an integer element of a decimal
/// array converts scale-0 for nothing — a constant at resolve, any other element at eval
/// (`coerce_decimal`). A host-registered element type among others unifies by select_common_type,
/// each other element converted to it (host-types.md §5.3). `elem_types` is updated for each element
/// whose node now has the common type, so a two-pass re-resolve does not convert it twice.
fn array_ctor_node(
    scope: &Scope,
    items: &[Expr],
    mut nodes: Vec<RExpr>,
    elem_types: &mut [ResolvedType],
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let exprs: Vec<&Expr> = items.iter().collect();
    let mismatch = fixed_mismatch("array elements must all be of the same type");
    let host_unified = unify_host_inputs(
        scope,
        &exprs,
        &mut nodes.iter_mut().collect::<Vec<_>>(),
        elem_types,
        array_element_pair,
        "ARRAY",
        &mismatch,
        agg,
        params,
    )?;
    let common = match host_unified {
        Some(u) => u,
        None => {
            let order: Vec<usize> = (0..items.len()).collect();
            adapt_bpchar_arms(
                &exprs,
                &mut nodes.iter_mut().collect::<Vec<_>>(),
                elem_types,
                &order,
            )?;
            unify_array_element_types(elem_types).map_err(|e| {
                let pos = mismatch_location(elem_types, &exprs, |ts| {
                    unify_array_element_types(ts).is_ok()
                });
                e.with_position(pos.0)
            })?
        }
    };
    if let ResolvedType::Array(_) = common {
        return Ok((
            RExpr::Array {
                elems: nodes,
                nested: true,
                coerce_decimal: false,
                widen_float: false,
            },
            common,
        ));
    }
    let mut widen_ints = false;
    for (node, t) in nodes.iter_mut().zip(elem_types.iter_mut()) {
        match (&common, &*t, &*node) {
            (
                ResolvedType::Float(ScalarType::Float64),
                ResolvedType::Float(ScalarType::Float32),
                _,
            ) => {
                let n = std::mem::replace(node, RExpr::ConstNull);
                *node = widen_float_to_f64(n, t);
                *t = common.clone();
            }
            (ResolvedType::Decimal, ResolvedType::Int(_), RExpr::ConstInt(n)) => {
                *node = RExpr::ConstDecimal(Decimal::from_i64(*n));
                *t = common.clone();
            }
            (ResolvedType::Decimal, ResolvedType::Int(_), _) => widen_ints = true,
            _ => {}
        }
    }
    Ok((
        RExpr::Array {
            elems: nodes,
            nested: false,
            coerce_decimal: widen_ints,
            widen_float: false,
        },
        ResolvedType::Array(Box::new(common)),
    ))
}

/// `expr COLLATE "name"` over its resolved operand (spec/design/collation.md §1): the operand must be
/// collatable (text / text[], 42804, PG-matching) and the named collation must exist ("C" or loaded,
/// else 42704). The node is a runtime PASSTHROUGH — a collation only changes the ORDERING
/// comparisons / ORDER BY, derived from the AST at those sites — so it returns the operand unchanged.
fn collate_node(
    scope: &Scope,
    collation: &str,
    (rinner, ty): (RExpr, ResolvedType),
) -> Result<(RExpr, ResolvedType)> {
    if !ty.collatable() && ty != ResolvedType::Null {
        return Err(type_error(format!(
            "collations are not supported by type {}",
            ty.type_name()
        )));
    }
    // Validate the name resolves (surfaces 42704 for an unknown collation); the value is
    // recovered at the comparison/ORDER BY site, so it is discarded here.
    resolve_collation_name(scope.catalog, collation)?;
    Ok((rinner, ty))
}

/// A cast to an array type `…::T[]` (spec/design/array.md §7), from the cast arm of [`resolve_node`], in its own frame off the recursive path of
/// a scalar cast chain (cost.md §7.1).
#[inline(never)]
fn resolve_array_cast_target(
    scope: &Scope,
    inner: &Expr,
    type_mod: &Option<TypeMod>,
    base: &str,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let (elem_col, elem_rt, elem_ty): (ColType, ResolvedType, Type) =
        match ScalarType::from_name(base) {
            Some(s) => (
                ColType::of_scalar(s),
                resolved_type_of(s),
                Type::of_scalar(s),
            ),
            None => match scope.catalog.read_snap().user_type(base) {
                Some(cty) => {
                    scope.catalog.trace_type(base);
                    let col = scope.catalog.read_snap().resolve_col_type(&cty);
                    let rt = resolved_type_of_col(&cty, scope.catalog);
                    (col, rt, cty)
                }
                None => {
                    return Err(EngineError::new(
                        SqlState::UndefinedObject,
                        format!("type does not exist: {base}"),
                    ));
                }
            },
        };
    // The target's element typmod (`…::numeric(5,2)[]`, array.md §13), applied to
    // every element of the converted value under the explicit-cast rule.
    let etm = array_element_typmod(&elem_ty, type_mod)?;
    let typmod = (etm != Typmod::NONE).then(|| Box::new(etm));
    if let Expr::Literal(Literal::Text(s), pos) = inner {
        let val = fold_in_session_zone(scope, params, |iz| {
            cast_array_typmod(coerce_string_to_array(s, &elem_col, iz)?, etm)
        })
        .map_err(|e| e.with_position(pos.0))?;
        return Ok((value_to_rexpr(&val), ResolvedType::Array(Box::new(elem_rt))));
    }
    if let Expr::Literal(Literal::Null, _) = inner {
        return Ok((RExpr::ConstNull, ResolvedType::Array(Box::new(elem_rt))));
    }
    // A bind parameter cast to an array type takes that type (api.md §5), and a
    // typmod'd target coerces its elements.
    if let Expr::Param(n1, _) = inner {
        let (node, rt) = resolve_param_node(
            scope,
            *n1,
            Some(ColType::Array(Box::new(elem_col.clone()))),
            ResolvedType::Array(Box::new(elem_rt)),
            params,
        )?;
        if typmod.is_none() {
            return Ok((node, rt));
        }
        return Ok((
            RExpr::ArrayCast {
                inner: Box::new(node),
                to_elem: Some(elem_col),
                typmod,
                host: None,
                unify: false,
            },
            rt,
        ));
    }
    // A runtime (non-literal) operand: the two follow-on array-producing casts
    // (spec/design/array.md §7). A `text` expression coerces per row via `array_in`
    // (runtime text→T[]); an array of the SAME element type is the identity (no node);
    // an array of a DIFFERENT element type is an element-wise array→array cast (each
    // element through the scalar cast, when the element pair is castable); a non-literal
    // NULL adapts. Any other source is a 42804 datatype mismatch.
    let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
    let result_rt = ResolvedType::Array(Box::new(elem_rt.clone()));
    return match ity {
        ResolvedType::Null => Ok((rinner, result_rt)),
        ResolvedType::Text => Ok((
            RExpr::ArrayCast {
                inner: Box::new(rinner),
                to_elem: Some(elem_col),
                typmod,
                host: None,
                unify: false,
            },
            result_rt,
        )),
        // The identity cast — same element type — is no node, unless the target
        // has a typmod to apply to each element.
        ResolvedType::Array(ref src_elem) if **src_elem == elem_rt => {
            if typmod.is_none() {
                return Ok((rinner, result_rt));
            }
            Ok((
                RExpr::ArrayCast {
                    inner: Box::new(rinner),
                    to_elem: Some(elem_col),
                    typmod,
                    host: None,
                    unify: false,
                },
                result_rt,
            ))
        }
        // A host element on either side: the I/O casts and registered casts one
        // level down (host-types.md §5). A bytea element keeps the scalar
        // element casts (layout-classes.md §13.7).
        ResolvedType::Array(ref src_elem)
            if (matches!(**src_elem, ResolvedType::Host(_)) && !src_elem.is_bytea())
                || matches!(elem_col, ColType::Host(ref h) if !h.entry.is_bytea()) =>
        {
            let node = resolve_host_array_cast(
                scope, src_elem, &elem_col, &elem_rt, rinner, typmod, params,
            )?;
            Ok((node, result_rt))
        }
        // Element-wise text[] → enum[] (`enum_in` per element) and enum[] → text[]
        // (the label per element) — the enum casts one level down (enum.md §2); stable.
        // Any other pair with an enum element is 42846.
        ResolvedType::Array(ref src_elem)
            if matches!(**src_elem, ResolvedType::Enum(_))
                || matches!(elem_col, ColType::Enum(_)) =>
        {
            let ok = matches!(
                (&**src_elem, &elem_col),
                (ResolvedType::Text, ColType::Enum(_))
                    | (ResolvedType::Enum(_), ColType::Scalar(ScalarType::Text))
            );
            if !ok {
                return Err(enum_cast_error(&ity, &format!("{base}[]")));
            }
            params.nonimmutable = true;
            Ok((
                RExpr::ArrayCast {
                    inner: Box::new(rinner),
                    to_elem: Some(elem_col),
                    typmod,
                    host: None,
                    unify: false,
                },
                result_rt,
            ))
        }
        ResolvedType::Array(ref src_elem) => {
            // The element pair's entry in the cast registry (layout-classes.md
            // §13.9): a preloaded one casts each element by the scalar element
            // cast (the pairs scalar_pair_castable admits), a registered one by
            // its function.
            let entry = match (resolved_to_scalar(src_elem), &elem_col) {
                (Some(src_s), ColType::Scalar(tgt_s)) => host_registry(scope)
                    .hosts
                    .lookup_cast(&SigType::Scalar(src_s), &SigType::Scalar(*tgt_s)),
                _ => None,
            };
            if let Some(e) = entry
                && let Some(hc) = e.host
            {
                // As resolve_host_array_cast's element call, which a lane
                // attempt treats as it does the scalar cast.
                note_host_call(params, host_registry(scope), hc.func);
                return Ok((
                    RExpr::ArrayCast {
                        inner: Box::new(rinner),
                        to_elem: Some(elem_col),
                        typmod,
                        host: Some(HostElemCast::Call(hc.func)),
                        unify: false,
                    },
                    result_rt,
                ));
            }
            match (resolved_to_scalar(src_elem), &elem_col) {
                (Some(src_s), ColType::Scalar(tgt_s))
                    if entry.is_some() && scalar_pair_castable(src_s, *tgt_s) =>
                {
                    // timestamptz elements render in the session zone (STABLE).
                    params.nonimmutable |= src_s.is_timestamptz() && tgt_s.is_text();
                    Ok((
                        RExpr::ArrayCast {
                            inner: Box::new(rinner),
                            to_elem: Some(elem_col),
                            typmod,
                            host: None,
                            unify: false,
                        },
                        result_rt,
                    ))
                }
                // A composite element on either side is the composite cast surface
                // (0A000 — composite casts are deferred, composite.md §8/§12).
                (None, _) | (_, ColType::Composite { .. }) => Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "casting between composite-element arrays is not supported yet".to_string(),
                )),
                // Both elements are scalars but no cast exists between them — forbidden
                // (42804, jed's strict-matrix convention; PG reports 42846).
                _ => Err(type_error(format!(
                    "cannot cast {} to {base}[]",
                    ity.type_name()
                ))),
            }
        }
        _ => Err(type_error(format!(
            "cannot cast {} to {base}[]",
            ity.type_name()
        ))),
    };
}

/// A cast to a range type (spec/design/ranges.md §1/§5), from the cast arm of [`resolve_node`], in its own frame off the recursive path of
/// a scalar cast chain (cost.md §7.1).
#[inline(never)]
fn resolve_range_cast_target(
    scope: &Scope,
    inner: &Expr,
    type_mod: &Option<TypeMod>,
    desc: &'static crate::ranges_gen::RangeDesc,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    if type_mod.is_some() {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "a type modifier on a range type is not supported".to_string(),
        ));
    }
    let elem_rt = resolved_type_of(crate::range::element_scalar(desc));
    if let Expr::Literal(Literal::Text(s), pos) = inner {
        return fold_in_session_zone(scope, params, |iz| coerce_string_to_range_expr(s, desc, iz))
            .map_err(|e| e.with_position(pos.0));
    }
    if let Expr::Literal(Literal::Null, _) = inner {
        return Ok((RExpr::ConstNull, ResolvedType::Range(Box::new(elem_rt))));
    }
    // A bind parameter cast to a range type takes that type (api.md §5).
    if let Expr::Param(n1, _) = inner {
        let elem = ColType::Scalar(crate::range::element_scalar(desc));
        return resolve_param_node(
            scope,
            *n1,
            Some(ColType::Range(Box::new(elem))),
            ResolvedType::Range(Box::new(elem_rt)),
            params,
        );
    }
    // A runtime operand: a range of the SAME element type is the identity (no node — the
    // array branch's rule, so `ROW(int4range(1,3), 1)::rr` casts its field), and a
    // non-literal NULL adapts; every other source stays the documented 0A000 narrowing.
    let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
    let result_rt = ResolvedType::Range(Box::new(elem_rt.clone()));
    match ity {
        ResolvedType::Null => return Ok((rinner, result_rt)),
        ResolvedType::Range(ref src_elem) if **src_elem == elem_rt => {
            return Ok((rinner, result_rt));
        }
        _ => {}
    }
    return Err(EngineError::new(
        SqlState::FeatureNotSupported,
        "casting to a range type is only supported from a string literal this slice".to_string(),
    ));
}

/// A cast to an enum type (spec/design/enum.md §2), from the cast arm of [`resolve_node`], in its own frame off the recursive path of
/// a scalar cast chain (cost.md §7.1).
#[inline(never)]
fn resolve_enum_cast_target(
    scope: &Scope,
    inner: &Expr,
    type_mod: &Option<TypeMod>,
    et: &std::sync::Arc<crate::catalog::EnumType>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let et = et.clone();
    scope.catalog.trace_type(&et.name);
    if type_mod.is_some() {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "a type modifier is not supported on an enum type",
        ));
    }
    let target_rt = ResolvedType::Enum(et.clone());
    match inner {
        Expr::Literal(Literal::Text(s), pos) => {
            let e = et.parse(s).map_err(|e| e.with_position(pos.0))?;
            return Ok((RExpr::ConstEnum(e), target_rt));
        }
        Expr::Literal(Literal::Null, _) => {
            return Ok((RExpr::ConstNull, target_rt));
        }
        Expr::Param(n1, _) => {
            return resolve_param_node(
                scope,
                *n1,
                Some(ColType::Enum(et.clone())),
                target_rt,
                params,
            );
        }
        _ => {}
    }
    let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
    return match &ity {
        ResolvedType::Null => Ok((rinner, target_rt)),
        ResolvedType::Enum(src) if src.name == et.name => Ok((rinner, ity)),
        ResolvedType::Text => {
            params.nonimmutable = true;
            Ok((
                RExpr::CompositeCast {
                    inner: Box::new(rinner),
                    to: Some(ColType::Enum(et.clone())),
                    trap: TrapClass::May,
                },
                target_rt,
            ))
        }
        _ => Err(enum_cast_error(&ity, &et.name)),
    };
}

/// A cast to a composite type (spec/design/composite.md §8), from the cast arm of [`resolve_node`], in its own frame off the recursive path of
/// a scalar cast chain (cost.md §7.1).
#[inline(never)]
fn resolve_composite_cast_target(
    scope: &Scope,
    inner: &Expr,
    type_mod: &Option<TypeMod>,
    ct: &CompositeType,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    scope.catalog.trace_type(&ct.name);
    if type_mod.is_some() {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "a type modifier is not supported on a composite type",
        ));
    }
    if let Expr::Literal(Literal::Text(s), pos) = inner {
        return fold_in_session_zone(scope, params, |iz| {
            coerce_string_to_composite(s, ct, scope.catalog, iz)
        })
        .map_err(|e| e.with_position(pos.0));
    }
    // An anonymous `ROW(…)` (or bare `(a, b, …)`) constructor casts structurally: each
    // field is explicitly cast to its field type (composite.md §8, PostgreSQL's
    // record → composite coercion under the explicit context).
    if let Expr::Row(items, _) = inner {
        return resolve_row_to_composite(scope, items, ct, RowCoercion::Explicit, agg, params);
    }
    let ct_name = ct.name.clone();
    let cty = Type::Composite(crate::types::CompositeRef {
        name: ct_name.clone(),
    });
    let target_rt = resolved_type_of_col(&cty, scope.catalog);
    // A bind parameter cast to a composite type takes that type (api.md §5).
    if let Expr::Param(n1, _) = inner {
        let col = scope.catalog.read_snap().resolve_col_type(&cty);
        return resolve_param_node(scope, *n1, Some(col), target_rt, params);
    }
    let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
    return match &ity {
        ResolvedType::Null => Ok((rinner, target_rt)),
        // An identical named composite is the identity cast.
        ResolvedType::Composite(c) if c.name.as_deref() == Some(ct_name.as_str()) => {
            Ok((rinner, ity))
        }
        // A runtime text value parses through `record_in` per row (22P02 malformed, a
        // field's own input error otherwise). A timestamptz field reads an offset-less
        // string in the session zone, so the cast is then STABLE (42P17 in an index
        // expression), like the array_in cast.
        ResolvedType::Text => {
            params.nonimmutable |= target_rt.contains_timestamptz();
            Ok((
                RExpr::CompositeCast {
                    inner: Box::new(rinner),
                    to: Some(scope.catalog.read_snap().resolve_col_type(&cty)),
                    trap: TrapClass::May,
                },
                target_rt,
            ))
        }
        // An anonymous record that is not a ROW constructor (a derived column, a
        // subquery) has no field expressions to cast — PostgreSQL's "cannot cast type
        // record to addr" (42846 there).
        ResolvedType::Composite(c) if c.name.is_none() => Err(record_cast_error(&ct_name, "")),
        _ => Err(EngineError::new(
            SqlState::CannotCoerce,
            format!("cannot cast type {} to {ct_name}", ity.type_name()),
        )),
    };
}

/// Whether a host or database prefix operator of `-` is registered.
fn has_prefix_minus(scope: &Scope) -> bool {
    host_registry(scope)
        .hosts
        .prefix_operators_for("-")
        .next()
        .is_some()
}

/// Resolve unary minus over `operand` when a prefix operator of `-` is registered: the built-in one;
/// when it does not take the operand, the host prefix operators of `-` (builtin-registration.md §3.4
/// item 2), after the built-in one, as a binary operator's are (extensibility.md §4.2.2 step 2);
/// then a host operand's implicit cast ([`neg_host_node`]).
#[inline(never)]
fn neg_or_prefix_node(
    scope: &Scope,
    operand: &Expr,
    ctx: Option<ScalarType>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let m = mark_probe(agg, params);
    let (rop, ty) = resolve(scope, operand, ctx, agg, params)?;
    if neg_result(&ty).is_ok() {
        return neg_host_node(scope, params, (rop, ty));
    }
    rewind_probe(agg, params, &m);
    if let Some(r) = resolve_host_prefix_operator(scope, "-", operand, agg, params)? {
        return Ok(r);
    }
    rewind_probe(agg, params, &m);
    let resolved = resolve(scope, operand, ctx, agg, params)?;
    neg_host_node(scope, params, resolved)
}

/// Unary minus over its resolved operand, as [`neg_node`], except that an operand of a
/// host-registered type converts through its implicit cast into unary minus's family
/// (extensibility.md §4.2.2 step 3, host-types.md §5.2); the first error stands otherwise.
#[inline(never)]
fn neg_host_node(
    scope: &Scope,
    params: &mut ParamTypes,
    (rop, ty): (RExpr, ResolvedType),
) -> Result<(RExpr, ResolvedType)> {
    if !super::host_unify::is_host_registered(&ty) {
        return neg_node((rop, ty));
    }
    let registry = host_registry(scope);
    let (fams, known) = operator_families(
        registry.reserved_tier().symbol_rows("-"),
        &|o| o.kind == "arithmetic" && o.arity == 1,
        0,
    );
    if let Some(c) = host_families_cast(registry, &ty, &fams, known) {
        let target = c.target_type(registry);
        if neg_result(&target).is_ok() {
            note_host_call(params, registry, c.func);
            return neg_node((host_cast_node(registry, c, rop), target));
        }
    }
    neg_node((rop, ty))
}

/// Unary minus's result type over an operand of type `ty` (see [`neg_node`]); anything other than a
/// numeric, interval or NULL operand is 42804.
fn neg_result(ty: &ResolvedType) -> Result<ScalarType> {
    Ok(match ty {
        ResolvedType::Int(t) => *t,
        ResolvedType::Decimal => ScalarType::Decimal,
        // -float flips the sign bit (no overflow; a NaN/Inf operand passes through —
        // spec/design/float.md §5). The result keeps the operand's width.
        ResolvedType::Float(t) => *t,
        ResolvedType::Null => ScalarType::Int64, // -NULL = NULL
        ResolvedType::Interval => ScalarType::Interval, // -interval (interval.md §5)
        ResolvedType::Bool
        | ResolvedType::Text
        | ResolvedType::Bpchar
        | ResolvedType::Timestamp
        | ResolvedType::Timestamptz
        | ResolvedType::Date
        | ResolvedType::Time
        | ResolvedType::Json
        | ResolvedType::Jsonb
        | ResolvedType::JsonPath
        | ResolvedType::Composite(_)
        | ResolvedType::Array(_)
        | ResolvedType::Range(_)
        | ResolvedType::Enum(_)
        | ResolvedType::Host(_) => {
            return Err(type_error("unary minus requires a numeric operand"));
        }
    })
}

/// Whether the built-in unary minus takes an operand of type `t` (a host prefix operator of `-` over
/// such a type would never be reached, so registering one is 42723).
pub(crate) fn neg_accepts(t: &ResolvedType) -> bool {
    neg_result(t).is_ok()
}

/// Unary minus over its resolved operand: numeric (integer / decimal / float, keeping the width),
/// interval (interval.md §5), or NULL (`-NULL = NULL`); anything else is 42804.
fn neg_node((rop, ty): (RExpr, ResolvedType)) -> Result<(RExpr, ResolvedType)> {
    let result = neg_result(&ty)?;
    let rty = if result.is_decimal() {
        ResolvedType::Decimal
    } else if result.is_interval() {
        ResolvedType::Interval
    } else if result.is_float() {
        ResolvedType::Float(result)
    } else {
        ResolvedType::Int(result)
    };
    Ok((
        RExpr::Neg {
            operand: Box::new(rop),
            result,
            kreg: None,
        },
        rty,
    ))
}

/// Decide the position of an error leaving node `e`'s resolution (spec/design/error-fields.md
/// §10.2). A function call's `42883` / `42725` points at its name; an operator's `42883` / `42804`
/// (no operator for these operand types) points at the operator and carries PostgreSQL's operator
/// hint (§11.7). AND / OR / NOT name the offending operand instead, at their raise site. A string
/// literal's input error points at the literal. An error an operand raised was already decided by
/// that operand's own resolution, so the enclosing node never claims it.
#[cold]
#[inline(never)]
fn locate_node_error(err: EngineError, e: &Expr) -> EngineError {
    let operator_error = matches!(
        err.state,
        SqlState::UndefinedFunction | SqlState::DatatypeMismatch
    );
    let mut operator_hint = None;
    let pos = match e {
        Expr::FuncCall { pos, .. }
            if matches!(
                err.state,
                SqlState::UndefinedFunction | SqlState::AmbiguousFunction
            ) =>
        {
            *pos
        }
        Expr::Binary { op, lhs, rhs, pos }
            if operator_error && !matches!(op, BinaryOp::And | BinaryOp::Or) =>
        {
            operator_hint = Some(if is_unknown_literal(lhs) && is_unknown_literal(rhs) {
                error_hint::OPERATOR_AMBIGUOUS
            } else {
                error_hint::OPERATOR_NO_MATCH
            });
            *pos
        }
        Expr::Unary {
            op: UnaryOp::Neg,
            operand,
            pos,
        }
        | Expr::Operator {
            lhs: None,
            rhs: operand,
            pos,
            ..
        } if operator_error => {
            operator_hint = Some(if is_unknown_literal(operand) {
                error_hint::OPERATOR_AMBIGUOUS
            } else {
                error_hint::OPERATOR_NO_MATCH_PREFIX
            });
            *pos
        }
        Expr::Operator {
            lhs: Some(lhs),
            rhs,
            pos,
            ..
        } if operator_error => {
            operator_hint = Some(if is_unknown_literal(lhs) && is_unknown_literal(rhs) {
                error_hint::OPERATOR_AMBIGUOUS
            } else {
                error_hint::OPERATOR_NO_MATCH
            });
            *pos
        }
        Expr::IsDistinctFrom { pos, .. }
        | Expr::NullIf { pos, .. }
        | Expr::Like { pos, .. }
        | Expr::Regex { pos, .. }
        | Expr::InSubquery { pos, .. }
        | Expr::Quantified { pos, .. }
        | Expr::QuantifiedSubquery { pos, .. }
            if operator_error =>
        {
            operator_hint = Some(error_hint::OPERATOR_NO_MATCH);
            *pos
        }
        // A string literal adapting to its context (a uuid / bytea / date / json … sibling) is
        // input-converted here, like PostgreSQL's parse-time coercion of an unknown literal: any
        // input error points at the literal.
        Expr::Literal(Literal::Text(_), pos) => *pos,
        // A cast's unknown target type points at the type name; a cast with no conversion for its
        // operand type at the `::` / `CAST` token (PostgreSQL's 42846, jed's 42804).
        Expr::Cast { type_pos, .. } | Expr::TypedLiteral { type_pos, .. }
            if err.state == SqlState::UndefinedObject =>
        {
            *type_pos
        }
        Expr::Cast { cast_pos, .. } if err.state == SqlState::DatatypeMismatch => *cast_pos,
        // EXTRACT is PostgreSQL's `extract(…)` function: a source type with none is its lookup failure.
        Expr::Extract { pos, .. } if err.state == SqlState::UndefinedFunction => *pos,
        _ => SrcPos::NONE,
    };
    // The operator's own type error — not one an operand decided, nor one positioned inside a
    // subquery — is PostgreSQL's "operator does not exist" (§11.7).
    let err = match operator_hint {
        Some(hint) if !err.located && err.position.is_none() => err.default_hint(hint),
        _ => err,
    };
    err.locate(pos.0)
}

/// Whether `e` is an operand PostgreSQL types as `unknown`: a bare string literal or `NULL`. An
/// operator over only such operands that has no implementation is PostgreSQL's ambiguous-operator
/// case (spec/design/error-fields.md §11.7).
fn is_unknown_literal(e: &Expr) -> bool {
    matches!(e, Expr::Literal(Literal::Text(_) | Literal::Null, _))
}

fn resolve_node(
    scope: &Scope,
    e: &Expr,
    ctx: Option<ScalarType>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    // GROUP BY a general expression (aggregates.md §15): a non-column expression that structurally
    // matches a grouping-expression key resolves to that group's synthetic key slot — so `SELECT
    // a+b … GROUP BY a+b` projects the grouped value, like a grouping column. Columns keep their own
    // path (matched by index); an aggregate operand / FILTER resolves under `Forbidden`, so this is
    // correctly inert there (its `a+b` is a per-row value, not the group key).
    if !matches!(e, Expr::Column(_, _) | Expr::QualifiedColumn { .. })
        && let Some((slot, ty)) = match_group_expr(agg, e)
    {
        return Ok((RExpr::Column(slot), ty));
    }
    match e {
        // A `ROW(...)` constructor (spec/design/composite.md §1): resolve each field with no type
        // context (its natural type), producing an ANONYMOUS composite (`name = None`, fields named
        // `f1, f2, …` per PG). Storing it into a named composite column matches structurally
        // (assignability at the store site coerces each field to the target's declared type).
        Expr::Row(items, _) => outline(|| {
            let mut nodes = Vec::with_capacity(items.len());
            let mut fields = Vec::with_capacity(items.len());
            for (i, it) in items.iter().enumerate() {
                let (node, ty) = resolve(scope, it, None, agg, params)?;
                nodes.push(node);
                fields.push((format!("f{}", i + 1), ty));
            }
            Ok((
                RExpr::Row(nodes),
                ResolvedType::Composite(Box::new(CompositeRType { name: None, fields })),
            ))
        }),
        // An `ARRAY[…]` constructor (spec/design/array.md §1): resolve each element (natural type),
        // unify to a common element type, and build a `RExpr::Array`. A bare empty `ARRAY[]` has no
        // element type to infer — use `'{}'::T[]` instead (the cast supplies the element type).
        Expr::Array(items, _) => outline(|| {
            if items.is_empty() {
                return Err(type_error(
                    "cannot determine the element type of an empty ARRAY[]; write '{}'::T[]"
                        .to_string(),
                ));
            }
            // An element-type hint (`ctx`) flows down to the elements so an array literal adapts
            // its untyped integer/decimal literals exactly as a scalar literal does — e.g. resolving
            // `ARRAY[7,8]` with an i32 context yields `i32[]`, not the default `i64[]` (the
            // polymorphic array functions pass the bound element type here, array-functions.md §2).
            // Almost every other caller passes `None`, so the default 1-D unification is unchanged.
            let mut nodes = Vec::with_capacity(items.len());
            let mut elem_types = Vec::with_capacity(items.len());
            for it in items {
                let (node, ty) = resolve(scope, it, ctx, agg, params)?;
                nodes.push(node);
                elem_types.push(ty);
            }
            array_ctor_node(scope, items, nodes, &mut elem_types, agg, params)
        }),
        Expr::Column(name, pos) => outline(|| {
            // Resolve against the scope CHAIN (§26). Existence first (42703/42702 take priority,
            // matching PostgreSQL); a Local match then obeys the grouping rule, an Outer
            // (correlated) match is a per-outer-row constant exempt from it (see helper).
            let r = match scope.resolve_bare_at(name, *pos) {
                Err(missing) if missing.state == SqlState::UndefinedColumn => {
                    return match scope.resolve_whole_row(name) {
                        Some(Ok(WholeRow::Record { fields, presence })) => {
                            resolve_whole_row_record(scope, agg, e, fields, presence)
                        }
                        Some(Ok(WholeRow::Scalar(r))) => resolve_column_ref(scope, agg, r, name),
                        Some(Err(err)) => Err(err),
                        None => Err(missing),
                    };
                }
                r => r?,
            };
            resolve_column_ref(scope, agg, r, name)
        }),
        Expr::QualifiedColumn {
            qualifier,
            name,
            pos,
        } => outline(|| {
            // A bare `rel.col` resolves strictly against the FROM relations — `qualifier` MUST name
            // a relation (else 42P01), matching PostgreSQL. Composite field access on a column is
            // the **parens-required** `(col).field` form (spec/design/composite.md §1/§S4), an
            // `Expr::FieldAccess`, never this bare qualified-column path (PG raises 42P01 for the
            // unparenthesized `col.field` / `t.col.field` spellings).
            let r = scope.resolve_qualified_at(qualifier, name, *pos)?;
            resolve_column_ref(scope, agg, r, name)
        }),
        // `(expr).field` — composite field selection (spec/design/composite.md §S4).
        Expr::FieldAccess { base, field } => {
            let (node, ty) = resolve(scope, base, None, agg, params)?;
            resolve_field_of(node, ty, field)
        }
        // `base[..][..]` — array subscript (spec/design/array.md §6). The base must be an array
        // (else 42804). Each subscript bound is an integer (PG int4) — a literal adapts; a
        // non-integer is 42804. If any spec is a slice the result is the array type (a sub-array);
        // otherwise it is the element type (a single element). OOB / NULL → NULL is an
        // evaluation-time rule, not a resolve error.
        Expr::Subscript { base, subscripts } => outline(|| {
            let (base_node, base_ty) = resolve(scope, base, None, agg, params)?;
            let elem_ty = match &base_ty {
                ResolvedType::Array(elem) => (**elem).clone(),
                other => {
                    return Err(type_error(format!(
                        "cannot subscript a value of type {}, which is not an array",
                        other.type_name()
                    )));
                }
            };
            let is_slice = subscripts
                .iter()
                .any(|s| matches!(s, SubscriptSpec::Slice(..)));
            let mut rsubs = Vec::with_capacity(subscripts.len());
            for s in subscripts {
                match s {
                    SubscriptSpec::Index(e) => {
                        rsubs.push(RSubscript::Index(Box::new(resolve_subscript_int(
                            scope, e, agg, params,
                        )?)));
                    }
                    SubscriptSpec::Slice(lo, hi) => {
                        let lower = match lo {
                            Some(e) => {
                                Some(Box::new(resolve_subscript_int(scope, e, agg, params)?))
                            }
                            None => None,
                        };
                        let upper = match hi {
                            Some(e) => {
                                Some(Box::new(resolve_subscript_int(scope, e, agg, params)?))
                            }
                            None => None,
                        };
                        rsubs.push(RSubscript::Slice { lower, upper });
                    }
                }
            }
            // A slice yields a sub-array (the array type); all-index access yields an element.
            let result_ty = if is_slice { base_ty } else { elem_ty };
            Ok((
                RExpr::Subscript {
                    base: Box::new(base_node),
                    subscripts: rsubs,
                    is_slice,
                },
                result_ty,
            ))
        }),
        // `(expr).*` — whole-row expansion is a projection-list construct only; in a scalar
        // expression position it is unsupported (PG rejects row expansion here — 0A000).
        Expr::FieldStar { .. } => Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "row expansion (.*) is not supported in this context",
        )),
        // `t.*` is likewise projection-list only — resolve_projections expands it before ever
        // calling resolve(); reaching here means it appeared in a scalar position (`WHERE t.*`,
        // `t.* + 1`), which is a syntax error (PG rejects a bare `t.*` outside the select list).
        Expr::QualifiedStar { .. } => Err(EngineError::new(
            SqlState::SyntaxError,
            "t.* is only allowed in a select list",
        )),
        Expr::Param(n1, _) => outline(|| {
            // A bind parameter is an adaptable operand (like an integer/string literal): it
            // takes its type from `ctx` — the sibling operand, target column, or CAST target.
            // Record the inferred type (None = no context here; `finalize` 42P18s a parameter
            // that never gets one). spec/design/api.md §5.
            let rty = match ctx {
                Some(t) => resolved_type_of(t),
                None => ResolvedType::Null,
            };
            resolve_param_node(scope, *n1, ctx.map(ColType::of_scalar), rty, params)
        }),
        Expr::FuncCall {
            name,
            args,
            arg_names,
            star,
            distinct,
            filter,
            variadic,
            over,
            over_name,
            within_group,
            agg_order,
            ..
        } => outline(|| {
            // A hypothetical-set aggregate (rank/dense_rank/percent_rank/cume_dist — aggregates.md
            // §19) is one of these window-function names used WITH a WITHIN GROUP clause; that clause
            // routes it here instead of the window path. OVER + WITHIN GROUP together is 0A000.
            if is_hypothetical_set_name(name)
                && let Some(keys) = within_group.as_deref()
            {
                if over.is_some() {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!(
                            "OVER is not supported for hypothetical-set aggregate {}",
                            name
                        ),
                    ));
                }
                return resolve_hypothetical_set_aggregate(
                    scope,
                    name,
                    args,
                    keys,
                    *distinct,
                    filter.as_deref(),
                    agg,
                    params,
                );
            }
            // An ordered-set aggregate (mode/percentile_cont/percentile_disc — aggregates.md §13)
            // carries WITHIN GROUP and is resolved by its own path. OVER on one is 0A000 (PG itself
            // does not support an ordered-set aggregate as a window function); WITHOUT a WITHIN GROUP
            // it is 42883 (PG: "function mode() does not exist").
            if is_ordered_set_aggregate_name(name) {
                if over.is_some() {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!("OVER is not supported for ordered-set aggregate {}", name),
                    ));
                }
                let Some(keys) = within_group.as_deref() else {
                    return Err(no_agg_overload(name));
                };
                return resolve_ordered_set_or_host(
                    scope,
                    name,
                    args,
                    keys,
                    *star,
                    *distinct,
                    filter.as_deref(),
                    agg,
                    params,
                );
            }
            // A host ordered-set aggregate's name, or WITHIN GROUP on a host aggregate's name
            // (extensibility.md §4.2.11): PostgreSQL's ordered-set call rules, OVER and a missing
            // WITHIN GROUP included.
            if let Some(r) = route_host_ordered_set(
                scope,
                name,
                args,
                *star,
                *distinct,
                filter.as_deref(),
                within_group.as_deref().map(Vec::as_slice),
                over.is_some() || over_name.is_some(),
                agg,
                params,
            ) {
                return r;
            }
            // WITHIN GROUP on a non-ordered-set function (an ordinary aggregate or a scalar function)
            // is 42883 — PG models it as a missing overload (`sum(numeric, numeric) does not exist`).
            if within_group.is_some() {
                return Err(no_agg_overload(name));
            }
            // An `OVER name` the desugar pass did not reach (window.md §5.3) sits where a window
            // function cannot run (WHERE, HAVING, GROUP BY, a JOIN ON, …) — 42P20, PostgreSQL's
            // context check, which precedes its name lookup; in a window context it names no
            // WINDOW-clause entry — 42704.
            if let Some(wname) = over_name {
                return Err(match agg {
                    AggCtx::Window { .. } | AggCtx::GroupedWindow { .. } => EngineError::new(
                        SqlState::UndefinedObject,
                        format!("window \"{wname}\" does not exist"),
                    ),
                    _ => EngineError::new(
                        SqlState::WindowingError,
                        "window functions are not allowed here",
                    ),
                });
            }
            // A trailing OVER makes this a window-function call (spec/design/window.md §5.1).
            if let Some(wd) = over {
                // GROUPING is not a window function — `GROUPING(a) OVER ()` is a syntax error in
                // PostgreSQL (42601); match it rather than treating GROUPING as an unknown window fn.
                if name == "grouping" {
                    return Err(EngineError::new(
                        SqlState::SyntaxError,
                        "OVER is not supported for GROUPING",
                    ));
                }
                // DISTINCT is not implemented for window functions (PG 0A000 — aggregates.md §5):
                // a window aggregate folds over a frame, where per-frame de-duplication is undefined.
                if *distinct {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        "DISTINCT is not implemented for window functions",
                    ));
                }
                // Nor is an in-aggregate ORDER BY (PG 0A000 — aggregates.md §22): the window frame,
                // not an input sort, orders a window aggregate's fold.
                if agg_order.is_some() {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        "aggregate ORDER BY is not implemented for window functions",
                    ));
                }
                // FILTER over a window function (aggregates.md §20). A window AGGREGATE folds only the
                // frame rows for which the filter is TRUE; a pure (non-aggregate) window function with
                // FILTER is PG's own 0A000 ("FILTER is not implemented for non-aggregate window
                // functions"). The filter is threaded into the WindowSpec and applied in the window stage.
                if filter.is_some() && !is_aggregate_call(name, host_registry(scope)) {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        "FILTER is not implemented for non-aggregate window functions",
                    ));
                }
                return resolve_window_call(
                    scope,
                    name,
                    args,
                    arg_names.as_deref().map(Vec::as_slice),
                    *star,
                    *variadic,
                    wd,
                    filter.as_deref(),
                    agg,
                    params,
                );
            }
            // A window-only function (row_number/…) or a host window function used WITHOUT OVER is
            // 42809 (PG's wrong_object_type, not the windowing_error 42P20 it uses for a window in
            // WHERE — window.md §7, oracle-verified).
            if reserved_of(scope).is_window_only_name(name)
                || host_registry(scope).has_window_function(name)
            {
                return Err(window_requires_over(name));
            }
            let names = arg_names.as_deref().map(Vec::as_slice);
            let (mut r, t) = resolve_func_call(
                scope,
                name,
                args,
                names,
                *star,
                *distinct,
                filter.as_deref(),
                agg_order.as_deref().map(Vec::as_slice),
                *variadic,
                agg,
                params,
            )?;
            // A host call's input collation (HostContext::collation), from its arguments as
            // written, then its prepare hook (extensibility.md §4.2.8).
            complete_host_call(scope, params, &mut r, args.iter())?;
            Ok((r, t))
        }),
        Expr::Literal(Literal::Null, _) => Ok((RExpr::ConstNull, ResolvedType::Null)),
        Expr::Literal(Literal::Bool(b), _) => Ok((RExpr::ConstBool(*b), ResolvedType::Bool)),
        Expr::Literal(Literal::Int(n), _) => outline(|| {
            // An integer literal ADAPTS to a float context — decimal/int literal → float at the
            // context width (nearest, round-ties-to-even — spec/design/float.md §4). This is
            // literal adaptation, not an implicit cross-family cast (a *value* never silently
            // becomes a float). Otherwise it adapts only to an integer context, defaulting to
            // i64; a non-numeric context defers the family-mismatch check to the surroundings.
            if let Some(t) = ctx.filter(|t| t.is_float()) {
                return Ok((int_to_const_float(*n, t), ResolvedType::Float(t)));
            }
            let ty = match ctx {
                Some(t) if t.is_integer() => t,
                _ => ScalarType::Int64,
            };
            if !ty.in_range(*n) {
                return Err(overflow(ty));
            }
            Ok((RExpr::ConstInt(*n), ResolvedType::Int(ty)))
        }),
        Expr::Literal(Literal::Text(s), _) => outline(|| {
            // A string literal is text by default (collation `C`). It adapts to a BYTEA context
            // (decode the hex or escape input, 22P02), a UUID context (PG-flexible uuid input,
            // 22P02 — types.md §6/§13/§14), or a TIMESTAMP/TIMESTAMPTZ context (parse the datetime,
            // 22007/22008 — spec/design/timestamp.md). Any other context keeps it text.
            match ctx {
                // A preloaded type's context (the bytea and uuid families): its input (host-types.md
                // §2.2) — byteain's hex or escape form, uuid_in's PG-flexible form.
                Some(ScalarType::Bytea) => Ok((
                    RExpr::ConstHost(Value::Bytea(crate::host_type::byteain(s)?)),
                    ResolvedType::bytea(),
                )),
                Some(ScalarType::Uuid) => Ok((
                    RExpr::ConstHost(Value::Uuid(crate::host_type::uuid_in(s)?)),
                    ResolvedType::uuid(),
                )),
                Some(t) if t.is_timestamp() => Ok((
                    RExpr::ConstTimestamp(parse_timestamp(s)?),
                    ResolvedType::Timestamp,
                )),
                // An offset-less string reads in the SESSION zone, as PostgreSQL's timestamptz_in
                // does (timezones.md §9.3).
                Some(t) if t.is_timestamptz() => Ok((
                    RExpr::ConstTimestamptz(fold_in_session_zone(scope, params, |iz| {
                        iz.parse_timestamptz(s)
                    })?),
                    ResolvedType::Timestamptz,
                )),
                // A string adapts to a DATE context (parse the ISO date, dropping any time/offset;
                // 22007/22008 — spec/design/date.md §2), exactly like timestamp adaptation. A
                // clock-relative special ('today'/'now'/…) becomes the STABLE DateClock node
                // instead of a constant (date.md §6).
                Some(t) if t.is_date() => {
                    if let Some((node, rt)) = date_clock_literal(s, params) {
                        return Ok((node, rt));
                    }
                    Ok((RExpr::ConstDate(parse_date(s)?), ResolvedType::Date))
                }
                // A string adapts to a TIME context (spec/design/time.md §2).
                Some(t) if t.is_time() => Ok((
                    RExpr::ConstTime(crate::time::parse_time(s)?),
                    ResolvedType::Time,
                )),
                // A string adapts to an INTERVAL context (PostgreSQL's interval input,
                // 22007/22008 — spec/design/interval.md), exactly like timestamp adaptation.
                Some(t) if t.is_interval() => Ok((
                    RExpr::ConstInterval(parse_interval(s)?),
                    ResolvedType::Interval,
                )),
                // A string literal adapts to a json/jsonb context (the sibling of a jsonb column /
                // a jsonb cast), so `jsonbcol = '{"a":1}'` compares jsonb × jsonb; malformed → 22P02
                // (spec/design/json.md §2/§4). json validates + stores verbatim; jsonb canonicalizes.
                Some(t) if t.is_json() => {
                    json::validate_json(s)?;
                    Ok((RExpr::ConstJson(s.clone()), ResolvedType::Json))
                }
                Some(t) if t.is_jsonb() => Ok((
                    RExpr::ConstJsonb(Box::new(json::jsonb_in(s)?)),
                    ResolvedType::Jsonb,
                )),
                // A string literal adapts to a jsonpath context (a jsonpath function argument) — it is
                // compiled to a path at resolve (jsonpath.md §1); malformed → 42601.
                Some(ScalarType::JsonPath) => Ok((
                    RExpr::ConstJsonPath(
                        crate::jsonpath::JsonPath::compile(
                            s,
                            scope.catalog.session.env.property(),
                        )?
                        .render(),
                    ),
                    ResolvedType::JsonPath,
                )),
                // A string literal adapts to a bpchar context (a bpchar sibling — bpchar.md §5): the
                // unbounded bpchar of the string, as PostgreSQL's unknown literal becomes bpchar.
                Some(ScalarType::Bpchar) => {
                    Ok((RExpr::ConstBpchar(s.clone()), ResolvedType::Bpchar))
                }
                _ => Ok((RExpr::ConstText(s.clone()), ResolvedType::Text)),
            }
        }),
        Expr::Literal(Literal::Decimal(d), _) => outline(|| {
            // A decimal literal ADAPTS to a float context — decimal → float at the context width
            // (nearest binary value, round-ties-to-even — spec/design/float.md §4). Otherwise it
            // stays decimal (it does not adapt to other contexts, like text). Cap-check the
            // decimal value here (an over-long coefficient/scale traps 22003 at resolve —
            // spec/design/decimal.md §6).
            if let Some(t) = ctx.filter(|t| t.is_float()) {
                return Ok(match decimal_to_float(d, t)? {
                    Value::Float32(f) => (RExpr::ConstFloat32(f), ResolvedType::Float(t)),
                    Value::Float64(f) => (RExpr::ConstFloat64(f), ResolvedType::Float(t)),
                    _ => unreachable!("decimal_to_float returns a float value"),
                });
            }
            let d = d.clone().check_cap()?;
            Ok((RExpr::ConstDecimal(d), ResolvedType::Decimal))
        }),
        // A typed string literal `type '...'` (spec/design/grammar.md §36) — PostgreSQL's
        // `type 'string'`, equal to `CAST('string' AS type)` over a string-literal operand. Resolve
        // the type by name (unknown → 42704) and coerce the string to it at resolve, independent of
        // any context. No typmod rides on the literal (the parser's one-token lookahead admits none).
        // A domain-typed literal (`posint '5'`), or a composite one whose type has domain-typed
        // fields, is the equal `CAST('…' AS type)` (domain.md §4).
        Expr::TypedLiteral {
            type_name,
            text,
            pos,
            type_pos,
        } if is_domain_cast_target(scope, type_name)
            || scope
                .catalog
                .composite_type(type_name)
                .is_some_and(|ct| ct.fields.iter().any(|f| f.domain.is_some())) =>
        {
            let cast = Expr::Cast {
                inner: Box::new(Expr::Literal(Literal::Text(text.clone()), *pos)),
                type_name: type_name.clone(),
                type_mod: None,
                pos: *pos,
                cast_pos: *pos,
                type_pos: *type_pos,
                noop: Default::default(),
            };
            outline(|| resolve(scope, &cast, ctx, agg, params))
        }
        Expr::TypedLiteral {
            type_name,
            text,
            pos,
            ..
        } => outline(|| {
            // A composite type name (`addr '(Main,90210)'`) coerces the string via `record_in`
            // (spec/design/composite.md §8) — the same primitive as `'(…)'::addr`.
            if let Some(ct) = scope.catalog.composite_type(type_name) {
                scope.catalog.trace_type(&ct.name);
                return fold_in_session_zone(scope, params, |iz| {
                    coerce_string_to_composite(text, ct, scope.catalog, iz)
                })
                .map_err(|e| e.with_position(pos.0));
            }
            // A host type name (`inet '10.0.0.1'`) reads the string by the type's input
            // (host-types.md §3).
            if let Some(h) = host_registry(scope).hosts.named(type_name) {
                let v =
                    crate::host_type::parse_host(h, text).map_err(|e| e.with_position(pos.0))?;
                return Ok((RExpr::ConstHost(v), ResolvedType::Host(h.clone())));
            }
            // An enum type name (`mood 'ok'`) reads the string by `enum_in` (enum.md §2).
            if let Some(et) = scope.catalog.enum_type(type_name) {
                scope.catalog.trace_type(&et.name);
                let e = et.parse(text).map_err(|e| e.with_position(pos.0))?;
                return Ok((RExpr::ConstEnum(e), ResolvedType::Enum(et.clone())));
            }
            // A range type name (`i32range '[1,5)'`, `int4range '…'`) coerces the string via
            // `range_in` against the element type (spec/design/ranges.md §5) — the same primitive
            // as `'[1,5)'::i32range`.
            if let Some(desc) = crate::range::range_by_name(type_name) {
                return fold_in_session_zone(scope, params, |iz| {
                    coerce_string_to_range_expr(text, desc, iz)
                })
                .map_err(|e| e.with_position(pos.0));
            }
            let (target, _) = resolve_type_and_typmod(type_name, &None)?;
            // DATE 'today' / DATE 'now' / … — the clock-relative specials become the STABLE
            // DateClock node, exactly like the ctx-adaptation form (date.md §6).
            if target.is_date()
                && let Some((node, rt)) = date_clock_literal(text, params)
            {
                return Ok((node, rt));
            }
            fold_in_session_zone(scope, params, |iz| {
                coerce_string_literal(text, target, Typmod::NONE, iz)
            })
            .map_err(|e| e.with_position(pos.0))
        }),
        // A subquery in expression position (spec/design/grammar.md §26): PLANNED ONCE against the
        // scope chain here, so its column-count / type errors fire even over an empty outer.
        // `plan_subquery` rejects a non-SELECT context and a `$N` inside (both 0A000). The fold
        // pass folds an uncorrelated one to a constant; a correlated one (an OuterColumn in its
        // plan) is re-executed per outer row by the evaluator.
        Expr::ScalarSubquery(inner, _) => outline(|| {
            let plan = plan_subquery(scope, inner, agg, params)?;
            if plan.column_types().len() != 1 {
                return Err(EngineError::new(
                    SqlState::SyntaxError,
                    "subquery must return only one column",
                ));
            }
            let out_type = plan.column_types()[0].clone();
            note_subquery_deriv(
                scope,
                inner,
                &plan.column_derivs()[0],
                plan.column_typmods()[0],
            );
            Ok((
                RExpr::Subquery {
                    plan: Box::new(plan),
                    kind: SubqueryKind::Scalar,
                    lhs: None,
                    negated: false,
                    row_valued: false,
                    points: None,
                    attempt_safe: params.last_subquery_attempt_safe,
                    host_elem_cast: None,
                },
                out_type,
            ))
        }),
        Expr::Exists(inner, _) => outline(|| {
            // EXISTS ignores the select list entirely; the result is boolean, never NULL. A NOT
            // EXISTS parses as the unary `NOT` wrapping this, so `negated` here is always false.
            let plan = plan_subquery(scope, inner, agg, params)?;
            Ok((
                RExpr::Subquery {
                    plan: Box::new(plan),
                    kind: SubqueryKind::Exists,
                    lhs: None,
                    negated: false,
                    row_valued: false,
                    points: None,
                    attempt_safe: params.last_subquery_attempt_safe,
                    host_elem_cast: None,
                },
                ResolvedType::Bool,
            ))
        }),
        Expr::InSubquery {
            lhs,
            query,
            negated,
            ..
        } => outline(|| {
            // The LHS is an OUTER expression (resolved in the current scope / agg context); the
            // subquery yields the single membership column. The test is `lhs = element`, so the
            // pair must be comparable (42804), exactly like a literal IN. A row-constructor LHS
            // makes it ROW-VALUED: N body columns, each row one anonymous composite element.
            let (rlhs, lt) = resolve(scope, lhs, None, agg, params)?;
            let (plan, elem, row_valued) =
                plan_membership_subquery(scope, lhs, query, agg, params)?;
            // Different host types are reconciled by an implicit cast, as for `=` (host-types.md
            // §5.2).
            let (rlhs, lt, elem, host_elem_cast) = if row_valued {
                (rlhs, lt, elem, None)
            } else {
                reconcile_host_membership(scope, rlhs, lt, elem, params)
            };
            classify_comparable(&lt, &elem)?;
            // `=` ignores the collation at eval (byte identity, collation.md §7), but a conflict
            // between the operand and the body column is still 42P22 (PostgreSQL's texteq demands
            // one).
            membership_collation(scope, lhs, &lt, &elem, row_valued, &plan)?;
            let points = subquery_points(&lt, &elem, row_valued);
            Ok((
                RExpr::Subquery {
                    plan: Box::new(plan),
                    kind: SubqueryKind::In,
                    lhs: Some(Box::new(rlhs)),
                    negated: *negated,
                    row_valued,
                    points,
                    // The conversion runs host code when the body runs, so a discarded lane
                    // attempt cannot simply forget the run (cost.md §6.1).
                    attempt_safe: params.last_subquery_attempt_safe && host_elem_cast.is_none(),
                    host_elem_cast,
                },
                ResolvedType::Bool,
            ))
        }),
        // `expr COLLATE "name"` (spec/design/collation.md §1) — a postfix collation operator. Resolve
        // the inner expression, require a collatable (text / text[]) type (42804, PG-matching), and validate
        // the named collation exists ("C" or loaded, else 42704). The node is a runtime PASSTHROUGH:
        // a collation only changes the ORDERING comparisons / ORDER BY, derived from the AST at those
        // sites (`explicit_collation` / `OrderKey.collation`), so resolving returns the inner resolved
        // expr + type unchanged. The hint flows through (COLLATE never changes the type).
        Expr::Collate {
            inner, collation, ..
        } => outline(|| {
            let inner = resolve(scope, inner, ctx, agg, params)?;
            collate_node(scope, collation, inner)
        }),
        // `EXTRACT(field FROM source)` (timezones.md §9.2, grammar.md §50). The field is SYNTACTIC and
        // validated at RESOLVE (not per row): an unsupported field for the source type is `0A000`, an
        // unrecognized field is `22023` — surfaced by probing the kernel with a zero value of the
        // source's family. The source must be a datetime type (else `42883`); the result is `numeric`.
        Expr::Extract { field, source, .. } => outline(|| {
            use crate::datetime_fn::{ExtractSrc, extract_field};
            let (src_r, src_t) = resolve(scope, source, None, agg, params)?;
            // A NULL source has no resolvable family; the value propagates to NULL at eval (the field
            // is not validated — a documented narrow edge vs. PG, which still errors on a bad field).
            if !matches!(src_t, ResolvedType::Null) {
                let probe = match src_t {
                    ResolvedType::Timestamp => ExtractSrc::Timestamp(0),
                    ResolvedType::Timestamptz => ExtractSrc::Timestamptz {
                        instant: 0,
                        local: 0,
                        offset_secs: 0,
                    },
                    ResolvedType::Date => ExtractSrc::Date(0),
                    ResolvedType::Time => ExtractSrc::Time(0),
                    ResolvedType::Interval => ExtractSrc::Interval(crate::interval::Interval {
                        months: 0,
                        days: 0,
                        micros: 0,
                    }),
                    _ => {
                        return Err(EngineError::new(
                            SqlState::UndefinedFunction,
                            format!(
                                "function extract(text, {}) does not exist",
                                src_t.type_name()
                            ),
                        )
                        .hinted(error_hint::FUNCTION_NO_MATCH));
                    }
                };
                // Validate field-for-type (0A000 / 22023); the value is discarded.
                extract_field(field, probe)?;
            }
            params.nonimmutable |=
                matches!(src_t, ResolvedType::Timestamptz) && !field.eq_ignore_ascii_case("epoch");
            Ok((
                RExpr::Extract {
                    field: field.clone(),
                    value: Box::new(src_r),
                },
                ResolvedType::Decimal,
            ))
        }),
        Expr::Cast {
            inner,
            type_name,
            type_mod,
            noop,
            ..
        } if is_domain_cast_target(scope, type_name) => {
            let r =
                outline(|| resolve_domain_cast(scope, e, type_name, type_mod, ctx, agg, params));
            // A cast to a domain is a no-op only for an operand of that domain (§10.2).
            if r.is_ok() {
                noop.set(operand_domain(scope, inner).as_deref() == Some(type_name.as_str()));
            }
            r
        }
        Expr::Cast {
            inner,
            type_name,
            type_mod,
            pos,
            noop,
            ..
        } => {
            // A `CAST(x AS t)` of a non-literal is located by whether it is a no-op, decided from
            // `x`'s resolved type (spec/design/error-fields.md §10.2).
            let decide = pos.0 != 0
                && !matches!(
                    inner.as_ref(),
                    Expr::Literal(Literal::Text(_) | Literal::Null, _)
                );
            if decide {
                params
                    .cast_operands
                    .push((inner.as_ref() as *const Expr as usize, None));
            }
            let r = outline(|| {
                // A cast to a composite type with domain-typed fields (or an array of one) runs the
                // fields' domain plan on the converted value (spec/design/domain.md §4).
                let field_plan = composite_cast_domain_plan(scope, type_name, params)?;
                // A host element written with a typmod (`…::bounded(2)[]`, host-types.md §2.5): the
                // cast to the unmodified array, then typmod_apply on every element under the
                // explicit rule — unless the operand already has that element typmod.
                let host_elem = match type_name.strip_suffix("[]") {
                    Some(base) if type_mod.is_some() => host_registry(scope)
                        .hosts
                        .named(base)
                        .filter(|h| !h.preloaded() && h.has_typmod())
                        .cloned(),
                    _ => None,
                };
                let host_elem_typmod = match &host_elem {
                    Some(h) => host_typmod_in(h, type_mod)?,
                    None => None,
                };
                let type_mod: &Option<TypeMod> = if host_elem.is_some() { &None } else { type_mod };
                let r = (|| -> Result<(RExpr, ResolvedType)> {
                    // A host type on either side (host-types.md §5).
                    if let Some(r) =
                        resolve_host_cast(scope, inner, type_name, type_mod, agg, params)?
                    {
                        return Ok(r);
                    }
                    // An array cast target `…::T[]` (spec/design/array.md §7). v1 supports only the
                    // string-literal form `'{…}'::T[]` and a bare NULL; every other array cast (runtime
                    // text→array, array→text, element-wise array→array) is a documented 0A000 narrowing.
                    // The element is a scalar or a previously-defined composite (array-of-composite, §12 AC1).
                    if let Some(base) = type_name.strip_suffix("[]") {
                        return resolve_array_cast_target(
                            scope, inner, type_mod, base, agg, params,
                        );
                    }
                    // A range cast target (`'[1,5)'::i32range`, `…::int4range`). Like array, v1 supports the
                    // string-literal form and a bare NULL; every other range cast (runtime text→range,
                    // range→text) is a documented 0A000 narrowing (spec/design/ranges.md §1/§5).
                    if let Some(desc) = crate::range::range_by_name(type_name) {
                        return resolve_range_cast_target(
                            scope, inner, type_mod, desc, agg, params,
                        );
                    }
                    // An enum cast target (`'ok'::mood`, spec/design/enum.md §2): a string literal reads by
                    // `enum_in` now; a runtime text / varchar operand reads per row (stable, like PostgreSQL's
                    // enum_in); a bare NULL adapts; the same enum is the identity; a bind parameter takes the
                    // type (its text read by `enum_in`). Any other operand is 42846.
                    if let Some(et) = scope.catalog.enum_type(type_name) {
                        return resolve_enum_cast_target(scope, inner, type_mod, et, agg, params);
                    }
                    // A composite cast target (`'(…)'::addr`) — a CREATE TYPE name, not a built-in scalar
                    // (spec/design/composite.md §8). A STRING LITERAL operand coerces via `record_in` (the
                    // `'(…)'::addr` headline); a bare NULL adapts to the composite; a same-named composite
                    // operand is the identity. Every other operand (a runtime text expression, an anonymous
                    // `ROW(…)`) is a documented `0A000` narrowing this slice — relaxable. A type modifier on
                    // a composite is meaningless (`0A000`).
                    if let Some(ct) = scope.catalog.composite_type(type_name) {
                        return resolve_composite_cast_target(
                            scope, inner, type_mod, ct, agg, params,
                        );
                    }
                    let (target, tm) = resolve_type_and_typmod(type_name, type_mod)?;
                    let typmod = tm.decimal;
                    let varchar_len = tm.varchar_len;
                    // A `timestamp(p)` / `timestamptz(p)` / qualified-interval target rounds or cuts the
                    // converted value — PostgreSQL's `timestamp_scale` / `interval_scale` (timestamp.md §8,
                    // interval.md §6.1): a non-literal operand gets a scaling `Cast` over its conversion.
                    let scale = |node: RExpr| match tm.temporal {
                        Some(t) => RExpr::Cast {
                            inner: Box::new(node),
                            target,
                            typmod: None,
                            varchar_len: None,
                            trap: TrapClass::May,
                            temporal: Some(t),
                            kreg: None,
                        },
                        None => node,
                    };
                    // A string LITERAL operand is coerced to the target at resolve — `CAST('42' AS int)`,
                    // the same primitive as the `type 'string'` typed literal (grammar.md §36, types.md §5).
                    // This is the ONLY text→T cast admitted ahead of the general cast slice; a non-literal
                    // text operand still falls through to the deferred 0A000 below. A `varchar(n)` target
                    // truncates the literal to n code points (types.md §15).
                    if let Expr::Literal(Literal::Text(s), pos) = inner.as_ref() {
                        // 'today'::date / CAST('now' AS date) — the clock-relative specials become the
                        // STABLE DateClock node, exactly like the ctx-adaptation form (date.md §6).
                        if target.is_date()
                            && let Some((node, rt)) = date_clock_literal(s, params)
                        {
                            return Ok((node, rt));
                        }
                        // The literal's input error points at the literal (PostgreSQL coerces it at parse
                        // time — spec/design/error-fields.md §10.2).
                        return fold_in_session_zone(scope, params, |iz| {
                            coerce_string_literal(s, target, tm, iz)
                        })
                        .map_err(|e| e.with_position(pos.0));
                    }
                    // Datetime casts (timezones.md §9.3, types.md §5): a `timestamp`/`timestamptz`/`date`
                    // TARGET from another datetime family or from runtime text. A same-family cast is the
                    // identity; a cross-family or text cast becomes a `DateConvert` node (the zone-crossing
                    // ones read the session zone at eval); any other source is a forbidden pair (42804).
                    // `text`-literal operands and bind params are handled above / just below. A `NULL`
                    // operand adapts to the target.
                    if target.is_timestamp() || target.is_timestamptz() || target.is_date() {
                        if matches!(inner.as_ref(), Expr::Param(_, _)) {
                            // `$1::timestamp` declares the parameter as the target type (the cast-target
                            // parameter-typing case, api.md §5), exactly like the generic path below.
                            let (rinner, _) = resolve(scope, inner, Some(target), agg, params)?;
                            return Ok((scale(rinner), resolved_type_of(target)));
                        }
                        let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
                        let to_rt = resolved_type_of(target);
                        return match ity {
                            ResolvedType::Null => Ok((rinner, to_rt)),
                            ResolvedType::Timestamp if target.is_timestamp() => {
                                Ok((scale(rinner), ity))
                            }
                            ResolvedType::Timestamptz if target.is_timestamptz() => {
                                Ok((scale(rinner), ity))
                            }
                            ResolvedType::Date if target.is_date() => Ok((rinner, ity)),
                            ResolvedType::Timestamp
                            | ResolvedType::Timestamptz
                            | ResolvedType::Date => {
                                params.nonimmutable |= matches!(ity, ResolvedType::Timestamptz)
                                    || target.is_timestamptz();
                                Ok((
                                    scale(RExpr::DateConvert {
                                        inner: Box::new(rinner),
                                        to: target,
                                    }),
                                    to_rt,
                                ))
                            }
                            ResolvedType::Text | ResolvedType::Bpchar => {
                                // The runtime text → date / timestamp / timestamptz casts (date.md §6,
                                // types.md §5): a NON-literal text source (a string LITERAL operand was folded
                                // by `coerce_string_literal` above) parses per row via the literal's own parser
                                // (22007/22008 per row); text → timestamptz reads an offset-less string in the
                                // session zone. STABLE, not immutable — like PostgreSQL's date_in /
                                // timestamp_in / timestamptz_in — so it flags the plan non-immutable (42P17 in
                                // an index expression, as in PG).
                                params.nonimmutable = true;
                                Ok((
                                    scale(RExpr::DateConvert {
                                        inner: Box::new(rinner),
                                        to: target,
                                    }),
                                    to_rt,
                                ))
                            }
                            ResolvedType::Enum(_) => {
                                Err(enum_cast_error(&ity, target.canonical_name()))
                            }
                            _ => Err(type_error(format!(
                                "cannot cast {} to {}",
                                ity.type_name(),
                                target.canonical_name()
                            ))),
                        };
                    }
                    // The JSON cast matrix (spec/design/json.md §6.1): casting TO json/jsonb from a runtime
                    // text/json/jsonb expression (a string LITERAL operand was already coerced above by
                    // `coerce_string_literal`). text → json validates + stores verbatim; text → jsonb parses
                    // + canonicalizes; json → jsonb re-parses + canonicalizes; jsonb → json renders the
                    // canonical text; same-type is the identity. Any other source is a 42846 cast error.
                    if target.is_json() || target.is_jsonb() {
                        if matches!(inner.as_ref(), Expr::Param(_, _)) {
                            let (rinner, _) = resolve(scope, inner, Some(target), agg, params)?;
                            return Ok((rinner, resolved_type_of(target)));
                        }
                        let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
                        let to_rt = resolved_type_of(target);
                        return match ity {
                            ResolvedType::Null => Ok((rinner, to_rt)),
                            ResolvedType::Text
                            | ResolvedType::Bpchar
                            | ResolvedType::Json
                            | ResolvedType::Jsonb => Ok((
                                RExpr::Cast {
                                    inner: Box::new(rinner),
                                    target,
                                    typmod: None,
                                    varchar_len: None,
                                    trap: TrapClass::May,
                                    temporal: None,
                                    kreg: None,
                                },
                                to_rt,
                            )),
                            ResolvedType::Enum(_) => {
                                Err(enum_cast_error(&ity, target.canonical_name()))
                            }
                            _ => Err(type_error(format!(
                                "cannot cast type {} to {}",
                                ity.type_name(),
                                target.canonical_name()
                            ))),
                        };
                    }
                    // Casting TO text (casts.toml, types.md §5): every built-in scalar renders its own output
                    // form, the text a result cell shows — json verbatim, jsonb canonical, uuid lowercase,
                    // bytea `\x` hex, timestamptz in the SESSION zone (timezones.md §9.5). Explicit only —
                    // stricter than PG's assignment cast to text (a documented divergence), so `INSERT INTO
                    // text_col VALUES (1)` / `text_col = 1` stay 42804. A `varchar(n)` length truncates the
                    // rendered text (types.md §15). `$1::text` declares the parameter as text, like every
                    // other cast target (api.md §5). Composite and range sources stay 0A000.
                    // Casting TO bpchar (bpchar.md §6): text and bpchar keep their value; any scalar with a
                    // text cast renders through it; then the char(n) length pads or cuts. `$1::char(n)`
                    // declares the parameter as bpchar.
                    if target.is_bpchar() {
                        let (rinner, ity) = if matches!(inner.as_ref(), Expr::Param(_, _)) {
                            resolve(scope, inner, Some(ScalarType::Bpchar), agg, params)?
                        } else {
                            resolve(scope, inner, None, agg, params)?
                        };
                        let cast = cast_to_bpchar(rinner, ity, varchar_len, params)?;
                        return Ok((cast, ResolvedType::Bpchar));
                    }
                    if target.is_text() {
                        let (rinner, ity) = if matches!(inner.as_ref(), Expr::Param(_, _)) {
                            resolve(scope, inner, Some(ScalarType::Text), agg, params)?
                        } else {
                            resolve(scope, inner, None, agg, params)?
                        };
                        let cast = cast_to_text(rinner, ity, target, varchar_len, params)?;
                        return Ok((cast, ResolvedType::Text));
                    }
                    // A boolean target (`CAST(x AS boolean)`, `x::boolean`) is the boolean cast slice
                    // (spec/types/casts.toml, types.md §9). It needs the inner type to decide (only an i32
                    // / NULL / bool source is castable), so it is handled AFTER the inner is resolved, below
                    // — not guarded here.
                    // A bytea TARGET: runtime text → bytea decodes the per-row string with the literal's own
                    // bytea input (types.md §5/§13 — immutable, like PG's byteain), and the uuid cast slice
                    // admits uuid → bytea (the 16 raw bytes — a jed cast PG lacks; casts.toml, types.md §14).
                    // A string LITERAL was coerced above; a NULL adapts; a bytea operand is the identity. Any
                    // other source is a forbidden pair (42804).
                    if target.is_bytea() {
                        if matches!(inner.as_ref(), Expr::Param(_, _)) {
                            let (rinner, _) =
                                resolve(scope, inner, Some(ScalarType::Bytea), agg, params)?;
                            return Ok((rinner, ResolvedType::bytea()));
                        }
                        let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
                        return match ity {
                            ResolvedType::Null => Ok((rinner, ResolvedType::bytea())),
                            ResolvedType::Host(ref h) if h.is_bytea() => {
                                Ok((rinner, ResolvedType::bytea()))
                            }
                            ResolvedType::Text | ResolvedType::Bpchar => Ok((
                                RExpr::Cast {
                                    inner: Box::new(rinner),
                                    target,
                                    typmod: None,
                                    varchar_len: None,
                                    trap: TrapClass::May,
                                    temporal: None,
                                    kreg: None,
                                },
                                ResolvedType::bytea(),
                            )),
                            // uuid → bytea is jed's intrinsic cast bound to the preloaded type
                            // (host-types.md §2.2).
                            ResolvedType::Host(ref h) if h.is_uuid() => Ok((
                                RExpr::Cast {
                                    inner: Box::new(rinner),
                                    target,
                                    typmod: None,
                                    varchar_len: None,
                                    trap: TrapClass::May,
                                    temporal: None,
                                    kreg: None,
                                },
                                ResolvedType::bytea(),
                            )),
                            ResolvedType::Enum(_) => {
                                Err(enum_cast_error(&ity, target.canonical_name()))
                            }
                            _ => Err(type_error(format!(
                                "cannot cast {} to bytea",
                                ity.type_name()
                            ))),
                        };
                    }
                    // A jsonpath TARGET (casts.toml, jsonpath.md §1): a runtime text expression compiles per
                    // row through the literal's own parser (42601 malformed; `jsonpath_compile` charged per
                    // byte, §7) and yields the canonical path text, as PostgreSQL's jsonpath_in. A string
                    // LITERAL was coerced above; `$1::jsonpath` declares the param as jsonpath; a NULL adapts;
                    // a jsonpath operand is the identity. Any other source is 42846 (cannot_coerce, as
                    // PostgreSQL).
                    if target == ScalarType::JsonPath {
                        if matches!(inner.as_ref(), Expr::Param(_, _)) {
                            let (rinner, _) =
                                resolve(scope, inner, Some(ScalarType::JsonPath), agg, params)?;
                            return Ok((rinner, ResolvedType::JsonPath));
                        }
                        let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
                        return match ity {
                            ResolvedType::Null | ResolvedType::JsonPath => {
                                Ok((rinner, ResolvedType::JsonPath))
                            }
                            ResolvedType::Text | ResolvedType::Bpchar => Ok((
                                RExpr::Cast {
                                    inner: Box::new(rinner),
                                    target,
                                    typmod: None,
                                    varchar_len: None,
                                    trap: TrapClass::May,
                                    temporal: None,
                                    kreg: None,
                                },
                                ResolvedType::JsonPath,
                            )),
                            _ => Err(EngineError::new(
                                SqlState::CannotCoerce,
                                format!("cannot cast type {} to jsonpath", ity.type_name()),
                            )),
                        };
                    }
                    // An interval TARGET (interval.md §6, types.md §5): runtime text → interval parses the
                    // per-row string with the literal's own `parse_interval` (22007/22008 per row) — STABLE,
                    // like PostgreSQL's interval_in, so it flags the plan non-immutable (42P17 in an index
                    // expression). An interval operand is the identity; `$1::interval` declares the param as
                    // interval; a NULL adapts. Any other source is a forbidden pair (42804).
                    // A time TARGET (time.md §7): runtime text / bpchar parses per row (STABLE — 42P17 in
                    // an index expression, like PostgreSQL's time_in); timestamp / interval take their
                    // time of day (immutable); timestamptz does so in the session zone (stable); a time
                    // operand is the identity (a `time(p)` target rounds it). `$1::time` declares the
                    // parameter as time; a NULL adapts. Any other source is a forbidden pair (42804).
                    if target.is_time() {
                        if matches!(inner.as_ref(), Expr::Param(_, _)) {
                            let (rinner, _) =
                                resolve(scope, inner, Some(ScalarType::Time), agg, params)?;
                            return Ok((scale(rinner), ResolvedType::Time));
                        }
                        let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
                        return match ity {
                            ResolvedType::Null => Ok((rinner, ResolvedType::Time)),
                            ResolvedType::Time => Ok((scale(rinner), ResolvedType::Time)),
                            ResolvedType::Text
                            | ResolvedType::Bpchar
                            | ResolvedType::Timestamp
                            | ResolvedType::Timestamptz
                            | ResolvedType::Interval => {
                                params.nonimmutable |= matches!(
                                    ity,
                                    ResolvedType::Text
                                        | ResolvedType::Bpchar
                                        | ResolvedType::Timestamptz
                                );
                                Ok((
                                    scale(RExpr::DateConvert {
                                        inner: Box::new(rinner),
                                        to: ScalarType::Time,
                                    }),
                                    ResolvedType::Time,
                                ))
                            }
                            ResolvedType::Enum(_) => {
                                Err(enum_cast_error(&ity, target.canonical_name()))
                            }
                            _ => Err(type_error(format!(
                                "cannot cast {} to time",
                                ity.type_name()
                            ))),
                        };
                    }
                    if target.is_interval() {
                        if matches!(inner.as_ref(), Expr::Param(_, _)) {
                            let (rinner, _) =
                                resolve(scope, inner, Some(ScalarType::Interval), agg, params)?;
                            return Ok((scale(rinner), ResolvedType::Interval));
                        }
                        let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
                        return match ity {
                            ResolvedType::Null => Ok((rinner, ResolvedType::Interval)),
                            ResolvedType::Interval => Ok((scale(rinner), ResolvedType::Interval)),
                            // time → interval: the span since midnight (time.md §7), then any
                            // qualifier/precision cut.
                            ResolvedType::Time => Ok((
                                scale(RExpr::DateConvert {
                                    inner: Box::new(rinner),
                                    to: ScalarType::Interval,
                                }),
                                ResolvedType::Interval,
                            )),
                            // A qualified target cuts the parsed text (interval.md §6.1), so the one Cast
                            // both parses and scales.
                            ResolvedType::Text | ResolvedType::Bpchar => {
                                params.nonimmutable = true;
                                Ok((
                                    RExpr::Cast {
                                        inner: Box::new(rinner),
                                        target,
                                        typmod: None,
                                        varchar_len: None,
                                        trap: TrapClass::May,
                                        temporal: tm.temporal,
                                        kreg: None,
                                    },
                                    ResolvedType::Interval,
                                ))
                            }
                            ResolvedType::Enum(_) => {
                                Err(enum_cast_error(&ity, target.canonical_name()))
                            }
                            _ => Err(type_error(format!(
                                "cannot cast {} to interval",
                                ity.type_name()
                            ))),
                        };
                    }
                    // A bind-parameter operand takes the cast TARGET as its inferred type — `$1::int`
                    // (and `CAST($1 AS int)`) declares `$1` as int, the cast-target parameter-typing case
                    // (spec/design/api.md §5, grammar.md §37). Every other operand resolves with NO literal
                    // context — its value is range-checked / coerced against `target` at eval — so changing
                    // the context only for a parameter leaves all existing CAST behavior untouched.
                    let inner_ctx = if matches!(inner.as_ref(), Expr::Param(_, _)) {
                        Some(target)
                    } else if target.is_bool() {
                        // A boolean TARGET accepts only an i32 source (the boolean cast slice). An untyped
                        // integer literal operand therefore adapts to i32 — `CAST(5 AS boolean)` / `5::boolean`
                        // — matching PG (a bare `5` is int4, then int4→bool). Without this the literal would
                        // default to i64 and the i64→boolean pair is forbidden. A column/expression operand
                        // ignores this literal context and keeps its own type (an i64 column → 42804). A
                        // literal beyond i32 range then traps 22003 (PG says 42846 — a documented divergence).
                        Some(ScalarType::Int32)
                    } else {
                        None
                    };
                    let (rinner, ity) = resolve(scope, inner, inner_ctx, agg, params)?;
                    // The boolean cast slice (spec/types/casts.toml, types.md §9): PG ties boolean↔integer to
                    // i32 ONLY and makes both directions explicit. A boolean TARGET takes an i32 / NULL / bool
                    // source (the eval maps 0→false, nonzero→true); a boolean SOURCE produces an i32 (true→1,
                    // false→0). Both are handled here, ahead of the generic numeric cast logic below — the
                    // generic `result_ty` assumes an int/decimal/float target, so a boolean target must not
                    // fall through. A bool⇄i16 / bool⇄i64 pair is a forbidden 42804 (jed's datatype-mismatch
                    // convention; PG reports 42846 — a documented divergence, casts.toml).
                    if target.is_bool() {
                        return match ity {
                            // A runtime `text` source is the runtime-text-cast slice (grammar.md §36): the
                            // eval parses the per-row string via the same `parse_bool_literal` (PG boolin)
                            // the `'t'::boolean` literal uses. A string LITERAL operand was already coerced
                            // above, so a `Text` here is non-literal (a column / expression).
                            ResolvedType::Int(ScalarType::Int32)
                            | ResolvedType::Bool
                            | ResolvedType::Text
                            | ResolvedType::Bpchar
                            | ResolvedType::Null => Ok((
                                RExpr::Cast {
                                    inner: Box::new(rinner),
                                    target,
                                    trap: cast_trap_class(&ity, target, typmod.as_ref()),
                                    typmod,
                                    varchar_len: None,
                                    temporal: None,
                                    kreg: None,
                                },
                                ResolvedType::Bool,
                            )),
                            ResolvedType::Enum(_) => {
                                Err(enum_cast_error(&ity, target.canonical_name()))
                            }
                            _ => Err(type_error(format!(
                                "cannot cast {} to boolean",
                                ity.type_name()
                            ))),
                        };
                    }
                    if matches!(ity, ResolvedType::Bool) {
                        if target == ScalarType::Int32 {
                            return Ok((
                                RExpr::Cast {
                                    inner: Box::new(rinner),
                                    target,
                                    trap: cast_trap_class(&ity, target, typmod.as_ref()),
                                    typmod,
                                    varchar_len: None,
                                    temporal: None,
                                    kreg: None,
                                },
                                ResolvedType::Int(ScalarType::Int32),
                            ));
                        }
                        return Err(type_error(format!(
                            "cannot cast boolean to {}",
                            target.canonical_name()
                        )));
                    }
                    match ity {
                        // int→int (range check), int→decimal (widen), decimal→int (explicit, round),
                        // decimal→decimal (re-scale), and NULL are all castable. Floats add int↔float,
                        // decimal↔float, and float↔float (spec/design/float.md §6 — all explicit; the
                        // eval does the rounding/range-check), so a Float inner is castable too.
                        ResolvedType::Int(_)
                        | ResolvedType::Decimal
                        | ResolvedType::Float(_)
                        | ResolvedType::Null => {}
                        // A boolean source is handled above (the boolean cast slice) — unreachable here.
                        ResolvedType::Bool => unreachable!("boolean cast operand handled above"),
                        // A runtime `text` source to a numeric target is the runtime-text-cast slice
                        // (grammar.md §36): the only targets reaching this generic path are int / decimal /
                        // float (text / bytea / uuid / datetime / interval / bool / json targets all return
                        // in their own blocks above), so a `Text` here casts to a number. The eval coerces
                        // the per-row string via the same parse functions the literal form uses (22P02 /
                        // 22003 per row). A string LITERAL operand was already folded above, so this `Text`
                        // is non-literal (a column / expression). Fall through to the numeric `Cast` node.
                        // A bpchar source reads its padded string the same way (bpchar.md §6).
                        ResolvedType::Text | ResolvedType::Bpchar => {}
                        // Casting FROM a timestamp is likewise deferred (0A000).
                        ResolvedType::Timestamp | ResolvedType::Timestamptz => {
                            return Err(EngineError::new(
                                SqlState::FeatureNotSupported,
                                "casting from a timestamp type is not supported yet",
                            ));
                        }
                        // Casting FROM an interval is likewise deferred (0A000).
                        ResolvedType::Interval => {
                            return Err(EngineError::new(
                                SqlState::FeatureNotSupported,
                                "casting from an interval type is not supported yet",
                            ));
                        }
                        // Casting FROM a date is likewise deferred (0A000; date↔timestamp unblocks the
                        // cross-family comparison — spec/design/date.md §4/§6).
                        ResolvedType::Date => {
                            return Err(EngineError::new(
                                SqlState::FeatureNotSupported,
                                "casting from a date type is not supported yet",
                            ));
                        }
                        // A time casts only to text/bpchar, interval, and time (time.md §7).
                        ResolvedType::Time => {
                            return Err(type_error(format!(
                                "cannot cast time to {}",
                                target.canonical_name()
                            )));
                        }
                        // An enum casts only to text / varchar / itself (enum.md §2): 42846.
                        ResolvedType::Enum(_) => {
                            return Err(enum_cast_error(&ity, target.canonical_name()));
                        }
                        // So is casting FROM a host type (bytea and uuid among them, the preloaded ones —
                        // host-types.md §2.2) with no registered cast to the target
                        // (layout-classes.md §13.1; resolve_host_cast resolved every cast that exists).
                        ResolvedType::Host(ref h) => {
                            return Err(EngineError::new(
                                SqlState::FeatureNotSupported,
                                format!("casting from {} is not supported yet", h.name),
                            ));
                        }
                        // A composite casts only to text or a composite (composite.md §8): a numeric
                        // target is a forbidden pair (42846 cannot_coerce, as PostgreSQL).
                        ResolvedType::Composite(_) => {
                            return Err(EngineError::new(
                                SqlState::CannotCoerce,
                                format!(
                                    "cannot cast type {} to {}",
                                    ity.type_name(),
                                    target.canonical_name()
                                ),
                            ));
                        }
                        // Casting FROM an array (array→text, element-wise array→array) is deferred
                        // (spec/design/array.md §7/§12).
                        ResolvedType::Array(_) => {
                            return Err(EngineError::new(
                                SqlState::FeatureNotSupported,
                                "casting an array value is not supported yet",
                            ));
                        }
                        // Casting FROM a range (range→text, range→range) is deferred (ranges.md §5/§10);
                        // a range cast TARGET is handled above (the string-literal form).
                        ResolvedType::Range(_) => {
                            return Err(EngineError::new(
                                SqlState::FeatureNotSupported,
                                "casting a range value is not supported yet",
                            ));
                        }
                        // Casting FROM json/jsonb (json↔jsonb, json[b]→text, text→json[b]) lands in J3
                        // (spec/design/json.md §6); deferred this slice.
                        ResolvedType::Json | ResolvedType::Jsonb | ResolvedType::JsonPath => {
                            return Err(EngineError::new(
                                SqlState::FeatureNotSupported,
                                "casting a json value is not supported yet",
                            ));
                        }
                    }
                    let result_ty = if target.is_decimal() {
                        ResolvedType::Decimal
                    } else if target.is_float() {
                        ResolvedType::Float(target)
                    } else {
                        ResolvedType::Int(target)
                    };
                    Ok((
                        RExpr::Cast {
                            inner: Box::new(rinner),
                            target,
                            trap: cast_trap_class(&ity, target, typmod.as_ref()),
                            typmod,
                            varchar_len: None,
                            temporal: None,
                            kreg: None,
                        },
                        result_ty,
                    ))
                })()?;
                let r = match &host_elem {
                    Some(h) => (
                        host_typmod_node(
                            r.0,
                            h,
                            host_elem_typmod,
                            derive_typmod(scope, inner),
                            true,
                        ),
                        r.1,
                    ),
                    None => r,
                };
                Ok(match field_plan {
                    Some(plan) => (
                        RExpr::DomainCoerce {
                            inner: Box::new(r.0),
                            plan,
                            label: None,
                            base: None,
                        },
                        r.1,
                    ),
                    None => r,
                })
            });
            if decide {
                let (_, operand_ty) = params.cast_operands.pop().expect("pushed above");
                if let Ok((_, target_ty)) = &r
                    && let Some(v) = cast_is_noop(
                        scope,
                        inner,
                        operand_ty.as_ref(),
                        target_ty,
                        derive_typmod(scope, e),
                    )
                {
                    noop.set(v);
                }
            }
            r
        }
        Expr::Unary {
            op: UnaryOp::Neg,
            operand,
            ..
        } => outline(|| {
            if has_prefix_minus(scope) {
                return neg_or_prefix_node(scope, operand, ctx, agg, params);
            }
            let operand = resolve(scope, operand, ctx, agg, params)?;
            neg_host_node(scope, params, operand)
        }),
        Expr::Unary {
            op: UnaryOp::Not,
            operand,
            ..
        } => outline(|| {
            let (rop, ty) = resolve(scope, operand, None, agg, params)?;
            require_bool(&ty, "NOT requires a boolean operand")
                .map_err(|e| e.with_position(operand.location().0))?;
            Ok((RExpr::Not(Box::new(rop)), ResolvedType::Bool))
        }),
        Expr::IsNull { operand, negated } => outline(|| {
            // IS [NOT] NULL accepts any operand type and always yields a definite boolean.
            let (rop, _ty) = resolve(scope, operand, None, agg, params)?;
            Ok((
                RExpr::IsNull {
                    operand: Box::new(rop),
                    negated: *negated,
                },
                ResolvedType::Bool,
            ))
        }),
        Expr::IsJson {
            operand,
            negated,
            kind,
            unique_keys,
        } => outline(|| {
            // The operand must be a character string / json / jsonb (else 42804); a bare string
            // literal resolves as text. The predicate is always a definite boolean (NULL operand →
            // NULL at eval).
            let (rop, ty) = resolve(scope, operand, None, agg, params)?;
            match ty {
                ResolvedType::Text
                | ResolvedType::Json
                | ResolvedType::Jsonb
                | ResolvedType::JsonPath
                | ResolvedType::Null => {}
                _ => {
                    return Err(EngineError::new(
                        SqlState::DatatypeMismatch,
                        format!("cannot use type {} in IS JSON predicate", ty.type_name()),
                    ));
                }
            }
            Ok((
                RExpr::IsJson {
                    operand: Box::new(rop),
                    negated: *negated,
                    kind: *kind,
                    unique_keys: *unique_keys,
                },
                ResolvedType::Bool,
            ))
        }),
        Expr::JsonCtor {
            operand,
            unique_keys,
            ..
        } => outline(|| {
            // JSON(text) parses a character string to a `json` value (verbatim). The operand must be
            // text (a bare string literal stays text); a non-text operand → 42804.
            let (rop, ty) = text_operand(resolve(
                scope,
                operand,
                Some(ScalarType::Text),
                agg,
                params,
            )?);
            match ty {
                ResolvedType::Text | ResolvedType::Null => {}
                _ => {
                    return Err(EngineError::new(
                        SqlState::DatatypeMismatch,
                        format!("cannot use type {} as JSON() input", ty.type_name()),
                    ));
                }
            }
            Ok((
                RExpr::JsonCtor {
                    operand: Box::new(rop),
                    unique_keys: *unique_keys,
                },
                ResolvedType::Json,
            ))
        }),
        Expr::JsonExists {
            ctx,
            path,
            passing,
            on_error,
            ..
        } => resolve_json_sql_fn(
            scope,
            JsonSqlKind::Exists,
            ctx,
            path,
            passing,
            &None,
            JsonWrapper::Without,
            true,
            None,
            on_error
                .map(|kind| JsonBehavior {
                    kind,
                    default: None,
                })
                .as_ref(),
            agg,
            params,
        ),
        Expr::JsonValue {
            ctx,
            path,
            passing,
            returning,
            on_empty,
            on_error,
            ..
        } => resolve_json_sql_fn(
            scope,
            JsonSqlKind::Value,
            ctx,
            path,
            passing,
            returning,
            JsonWrapper::Without,
            true,
            on_empty.as_ref(),
            on_error.as_ref(),
            agg,
            params,
        ),
        Expr::JsonQuery {
            ctx,
            path,
            passing,
            returning,
            wrapper,
            keep_quotes,
            on_empty,
            on_error,
            ..
        } => resolve_json_sql_fn(
            scope,
            JsonSqlKind::Query,
            ctx,
            path,
            passing,
            returning,
            *wrapper,
            *keep_quotes,
            on_empty.as_ref(),
            on_error.as_ref(),
            agg,
            params,
        ),
        Expr::IsDistinctFrom {
            lhs, rhs, negated, ..
        } => outline(|| {
            // NULL-safe equality: the SAME operand contract as `=` — resolve the pair
            // (a literal adapts to its sibling; a text literal stays text), then require
            // the operands be comparable (both integer-ish or both text-ish; a mixed pair
            // is 42804). The result is always a definite boolean (functions.md §3).
            let (rl, lt, rr, rt) = resolve_operand_pair(scope, lhs, rhs, agg, params)?;
            // Different host types are reconciled by an implicit cast, as for `=` (host-types.md
            // §5.2).
            let (rl, lt, rr, rt) = reconcile_host_comparison(scope, rl, lt, rr, rt, params);
            classify_comparable(&lt, &rt)?;
            // A mixed-width float pair widens its f32 side through the implicit f32 → f64 cast,
            // exactly as `=` does (spec/design/float.md §2).
            let (rl, rr) = match (&lt, &rt) {
                (ResolvedType::Float(a), ResolvedType::Float(b)) if a != b => {
                    (widen_float_to_f64(rl, &lt), widen_float_to_f64(rr, &rt))
                }
                _ => promote_bpchar_text(rl, &lt, rr, &rt),
            };
            Ok((
                RExpr::Distinct {
                    lhs: Box::new(rl),
                    rhs: Box::new(rr),
                    negated: *negated,
                },
                ResolvedType::Bool,
            ))
        }),
        Expr::Binary { op, lhs, rhs, .. } => resolve_binary(scope, *op, lhs, rhs, agg, params),
        Expr::Operator {
            symbol, lhs, rhs, ..
        } => resolve_generic_operator(scope, symbol, lhs.as_deref(), rhs, agg, params),
        Expr::Quantified {
            op,
            all,
            lhs,
            array,
            ..
        } => resolve_quantified(scope, *op, *all, lhs, array, agg, params),
        Expr::QuantifiedSubquery {
            op,
            all,
            lhs,
            query,
            ..
        } => outline(|| {
            // The subquery spelling of the quantifier (array-functions.md §11.6) — the IN-subquery
            // pattern, with the comparison + 3VL fold of the array form. Resolve the outer `lhs`,
            // plan the body, require ONE column (42601), and require comparability — reporting
            // operator-not-found (42883) the way the array quantifier does (§11.3), not the plain
            // 42804. No 21000 cardinality limit (any row count is a list).
            let (rlhs, lt) = resolve(scope, lhs, None, agg, params)?;
            let (plan, elem, row_valued) =
                plan_membership_subquery(scope, lhs, query, agg, params)?;
            // Different host types are reconciled by an implicit cast, as for `=` (host-types.md
            // §5.2).
            let (rlhs, lt, elem, host_elem_cast) = if row_valued {
                (rlhs, lt, elem, None)
            } else {
                reconcile_host_membership(scope, rlhs, lt, elem, params)
            };
            classify_comparable(&lt, &elem).map_err(|_| {
                EngineError::new(
                    SqlState::UndefinedFunction,
                    format!(
                        "operator does not exist: {} {} {}",
                        lt.type_name(),
                        binary_op_symbol(*op),
                        elem.type_name()
                    ),
                )
            })?;
            let cop = match op {
                BinaryOp::Eq => CmpOp::Eq,
                BinaryOp::Ne => CmpOp::Ne,
                BinaryOp::Lt => CmpOp::Lt,
                BinaryOp::Gt => CmpOp::Gt,
                BinaryOp::Le => CmpOp::Le,
                BinaryOp::Ge => CmpOp::Ge,
                _ => unreachable!(
                    "the parser only builds a quantified node for a comparison operator"
                ),
            };
            let collation = membership_collation(scope, lhs, &lt, &elem, row_valued, &plan)?;
            let points = subquery_points(&lt, &elem, row_valued);
            Ok((
                RExpr::Subquery {
                    plan: Box::new(plan),
                    kind: SubqueryKind::Quantified {
                        op: cop,
                        all: *all,
                        collation,
                    },
                    lhs: Some(Box::new(rlhs)),
                    negated: false,
                    row_valued,
                    points,
                    // The conversion runs host code when the body runs (cost.md §6.1).
                    attempt_safe: params.last_subquery_attempt_safe && host_elem_cast.is_none(),
                    host_elem_cast,
                },
                ResolvedType::Bool,
            ))
        }),
        Expr::In {
            lhs,
            list,
            negated,
            pos,
        } => outline(|| {
            // An EMPTY list reaches here only from folding an IN-subquery whose result was empty
            // (grammar.md §26; the parser rejects literal `IN ()` → 42601). The value is a constant
            // — `x IN (empty)` = FALSE, `x NOT IN (empty)` = TRUE — for every x including NULL.
            // Still resolve the LHS so an undefined column / aggregate-context error fires, then
            // return the constant (a leaf — no operator_eval, cost.md §3).
            if list.is_empty() {
                let _ = resolve(scope, lhs, None, agg, params)?;
                return Ok((RExpr::ConstBool(*negated), ResolvedType::Bool));
            }
            // Desugar to the OR-chain PostgreSQL DEFINES `IN` as: `x IN (a,b,c)` ≡
            // `x = a OR x = b OR x = c`; `NOT IN` is its negation (grammar.md §20). The list
            // is non-empty (the parser rejects `IN ()` → 42601). Each `x = elem` is resolved by
            // the `=` machinery verbatim, so the per-element operand typing (a too-wide literal
            // → 22003, a cross-family element → 42804) falls out; the OR / NOT nodes are built
            // here exactly as resolve_and_or / the NOT arm build them (both operands bool — an
            // `=` always is), so the three-valued NULL semantics and cost fall out too. The chain
            // is held flat, as one `InList` node over the per-element `=` resolutions — the chain
            // in every observable, but no walk descends once per element (cost.md §7f). The LHS
            // is evaluated once per element (the OR-chain model — a documented cost consequence,
            // cost.md §3).
            // A bpchar left operand makes the list's common type bpchar (PostgreSQL resolves IN by
            // select_common_type over the operand and the list, the left operand first), so a text
            // element is read as bpchar rather than comparing as text (bpchar.md §5).
            let bpchar_lhs = !is_adaptable_operand(lhs)
                && resolve(scope, lhs, None, agg, params)?.1 == ResolvedType::Bpchar;
            let mut operands: Vec<RExpr> = Vec::with_capacity(list.len());
            for elem in list {
                let elem = if bpchar_lhs
                    && !is_adaptable_operand(elem)
                    && resolve(scope, elem, None, agg, params)?.1 == ResolvedType::Text
                {
                    Expr::Cast {
                        inner: Box::new(elem.clone()),
                        type_name: "bpchar".to_string(),
                        type_mod: None,
                        pos: SrcPos::NONE,
                        cast_pos: SrcPos::NONE,
                        type_pos: SrcPos::NONE,
                        noop: Default::default(),
                    }
                } else {
                    elem.clone()
                };
                let eq = binary_expr(BinaryOp::Eq, (**lhs).clone(), elem, *pos);
                let (req, _) = resolve(scope, &eq, None, agg, params)?;
                operands.push(req);
            }
            let mut node = if operands.len() == 1 {
                operands
                    .pop()
                    .expect("IN list is non-empty (parser guarantees ≥1)")
            } else {
                RExpr::InList(operands)
            };
            if *negated {
                node = RExpr::Not(Box::new(node));
            }
            Ok((node, ResolvedType::Bool))
        }),
        Expr::Between {
            lhs,
            lo,
            hi,
            negated,
            pos,
        } => outline(|| {
            // Desugar to `lhs >= lo AND lhs <= hi` (grammar.md §21). The Kleene AND gives the PG
            // result for a NULL bound: `5 BETWEEN 10 AND NULL` is `FALSE AND NULL` = FALSE (a
            // FALSE operand dominates), while `5 BETWEEN 1 AND NULL` is `TRUE AND NULL` = NULL.
            // `NOT BETWEEN` negates the whole conjunction. The LHS is evaluated twice (the
            // desugar model — a documented cost consequence, cost.md §3).
            let ge = binary_expr(BinaryOp::Ge, (**lhs).clone(), (**lo).clone(), *pos);
            let le = binary_expr(BinaryOp::Le, (**lhs).clone(), (**hi).clone(), *pos);
            let mut desugared = binary_expr(BinaryOp::And, ge, le, *pos);
            if *negated {
                desugared = Expr::Unary {
                    op: UnaryOp::Not,
                    operand: Box::new(desugared),
                    pos: *pos,
                };
            }
            resolve(scope, &desugared, ctx, agg, params)
        }),
        Expr::Like {
            lhs,
            rhs,
            negated,
            insensitive,
            ..
        } => outline(|| {
            // A host operand converts through its implicit cast when LIKE takes it as written in no
            // other way (extensibility.md §4.2.2 step 3, host-types.md §5.2).
            if !casts_host_to_builtin(host_registry(scope)) {
                return resolve_like(scope, lhs, rhs, *negated, *insensitive, agg, params);
            }
            let name = if *insensitive { "ilike" } else { "like" };
            host_operand_step(
                scope,
                OperandStepForm::Like {
                    insensitive: *insensitive,
                },
                &[lhs, rhs],
                &row_families(reserved_of(scope).named_rows(name), &|o| {
                    o.kind == "comparison"
                }),
                &|ops, agg, params| match ops {
                    None => resolve_like(scope, lhs, rhs, *negated, *insensitive, agg, params),
                    Some(o) => {
                        resolve_like(scope, &o[0], &o[1], *negated, *insensitive, agg, params)
                    }
                },
                agg,
                params,
            )
        }),
        Expr::Regex {
            lhs,
            rhs,
            negated,
            insensitive,
            similar,
            ..
        } => outline(|| {
            // As LIKE: a host operand converts as the operator's last step. SIMILAR TO is `~` over
            // the translated pattern.
            let rx = |l: &Expr, r: &Expr, agg: &mut AggCtx, params: &mut ParamTypes| {
                resolve_regex(scope, l, r, *negated, *insensitive, *similar, agg, params)
            };
            if !casts_host_to_builtin(host_registry(scope)) {
                return rx(lhs, rhs, agg, params);
            }
            let sym = if *insensitive { "~*" } else { "~" };
            host_operand_step(
                scope,
                OperandStepForm::Regex {
                    insensitive: *insensitive,
                    similar: *similar,
                },
                &[lhs, rhs],
                &row_families(reserved_of(scope).symbol_rows(sym), &|o| {
                    o.kind == "comparison"
                }),
                &|ops, agg, params| match ops {
                    None => rx(lhs, rhs, agg, params),
                    Some(o) => rx(&o[0], &o[1], agg, params),
                },
                agg,
                params,
            )
        }),
        Expr::Case {
            operand,
            whens,
            els,
            when_pos,
            ..
        } => outline(|| {
            // Resolve each branch's condition: searched form requires a boolean WHEN (42804
            // otherwise); simple form desugars to `operand = value` (reusing the `=` operand
            // pairing + comparability check, so the value adapts to the operand's type). The
            // operand is evaluated once per tested branch (the desugar model, like IN).
            let mut arms: Vec<(RExpr, RExpr)> = Vec::with_capacity(whens.len());
            let mut result_types: Vec<ResolvedType> = Vec::with_capacity(whens.len() + 1);
            for (i, (cond, res)) in whens.iter().enumerate() {
                let rcond = match operand {
                    Some(op) => {
                        // The comparison is reported at its WHEN keyword (error-fields.md §10.2).
                        let at = when_pos.get(i).copied().unwrap_or(SrcPos::NONE);
                        let eq = binary_expr(BinaryOp::Eq, (**op).clone(), cond.clone(), at);
                        resolve(scope, &eq, None, agg, params)?.0
                    }
                    None => {
                        let (rc, cty) = resolve(scope, cond, None, agg, params)?;
                        require_bool(&cty, "CASE WHEN condition must be boolean")
                            .map_err(|e| e.with_position(cond.location().0))?;
                        rc
                    }
                };
                let (rres, rty) = resolve(scope, res, None, agg, params)?;
                result_types.push(rty);
                arms.push((rcond, rres));
            }
            let (mut rels, ety) = match els {
                Some(e) => resolve(scope, e, None, agg, params)?,
                None => (RExpr::ConstNull, ResolvedType::Null),
            };
            result_types.push(ety);
            // A host-registered result type among others unifies by PostgreSQL's
            // select_common_type, which scans the ELSE first (host-types.md §5.3).
            let last = result_types.len() - 1;
            let host_unified = {
                let null = Expr::Literal(Literal::Null, SrcPos::NONE);
                let mut exprs: Vec<&Expr> = vec![els.as_deref().unwrap_or(&null)];
                exprs.extend(whens.iter().map(|(_, res)| res));
                let mut nodes: Vec<&mut RExpr> = vec![&mut rels];
                nodes.extend(arms.iter_mut().map(|(_, r)| r));
                let mut types: Vec<ResolvedType> = vec![result_types[last].clone()];
                types.extend_from_slice(&result_types[..last]);
                let mismatch = fixed_mismatch("CASE result types must be compatible");
                let u = unify_host_inputs(
                    scope,
                    &exprs,
                    &mut nodes,
                    &mut types,
                    common_type,
                    "CASE/WHEN",
                    &mismatch,
                    agg,
                    params,
                )?;
                // A literal read as the common type (types.md §5) is converted in place either way.
                result_types[last] = types[0].clone();
                result_types[..last].clone_from_slice(&types[1..]);
                u
            };
            // bpchar / text results unify by PostgreSQL's rule, which scans the ELSE first
            // (transformCaseExpr — bpchar.md §5).
            if host_unified.is_none() && result_types.contains(&ResolvedType::Bpchar) {
                let null = Expr::Literal(Literal::Null, SrcPos::NONE);
                let mut exprs: Vec<&Expr> = whens.iter().map(|(_, res)| res).collect();
                exprs.push(els.as_deref().unwrap_or(&null));
                let mut nodes: Vec<&mut RExpr> = arms.iter_mut().map(|(_, r)| r).collect();
                nodes.push(&mut rels);
                let order: Vec<usize> = std::iter::once(last).chain(0..last).collect();
                adapt_bpchar_arms(&exprs, &mut nodes, &mut result_types, &order)?;
            }
            // Unify the THEN/ELSE result types into the CASE's common type (the render type).
            let unified = match host_unified {
                Some(u) => u,
                None => unify_case_types(&result_types, "CASE result types must be compatible")
                    .map_err(|e| {
                        // PostgreSQL scans the ELSE result first, then the THEN results in order.
                        let mut types = vec![result_types[result_types.len() - 1].clone()];
                        types.extend_from_slice(&result_types[..result_types.len() - 1]);
                        let null = Expr::Literal(Literal::Null, SrcPos::NONE);
                        let mut exprs: Vec<&Expr> = vec![els.as_deref().unwrap_or(&null)];
                        exprs.extend(whens.iter().map(|(_, res)| res));
                        let pos = mismatch_location(&types, &exprs, |ts| {
                            unify_case_types(ts, "").is_ok()
                        });
                        e.with_position(pos.0)
                    })?,
            };
            // A mixed-width float CASE is f64: widen the f32 arms (an ordinary cast, like GREATEST).
            if unified == ResolvedType::Float(ScalarType::Float64) {
                arms = arms
                    .into_iter()
                    .zip(&result_types)
                    .map(|((c, r), ty)| (c, widen_float_to_f64(r, ty)))
                    .collect();
                rels = widen_float_to_f64(rels, &result_types[result_types.len() - 1]);
            }
            // A bare parameter in a result arm takes the unified scalar type. The first pass had no
            // result context, so it recorded the occurrence as unresolved; feed the common type back
            // before statement-wide parameter finalization (api.md §5, grammar.md §23).
            let hint = unified_param_type(&unified);
            for (_, result) in whens {
                if let Expr::Param(n, _) = result {
                    params.note_col((*n as usize) - 1, hint.clone())?;
                }
            }
            if let Some(result) = els
                && let Expr::Param(n, _) = &**result
            {
                params.note_col((*n as usize) - 1, hint)?;
            }
            Ok((
                RExpr::Case {
                    arms,
                    els: Box::new(rels),
                    coerce_decimal: unified == ResolvedType::Decimal,
                },
                unified,
            ))
        }),
        Expr::Coalesce(args, _) => outline(|| {
            // COALESCE(a, b, …) (grammar.md §51): each argument resolves in the same agg context
            // (an aggregate argument is legal wherever an aggregate is), and the argument types
            // unify to one common type exactly like CASE's result arms.
            let mut rargs: Vec<RExpr> = Vec::with_capacity(args.len());
            let mut arg_types: Vec<ResolvedType> = Vec::with_capacity(args.len());
            for a in args {
                let (ra, aty) = resolve(scope, a, None, agg, params)?;
                rargs.push(ra);
                arg_types.push(aty);
            }
            let exprs: Vec<&Expr> = args.iter().collect();
            // A host-registered argument type among others unifies by select_common_type
            // (host-types.md §5.3).
            let mismatch = fixed_mismatch("COALESCE types must be compatible");
            let host_unified = unify_host_inputs(
                scope,
                &exprs,
                &mut rargs.iter_mut().collect::<Vec<_>>(),
                &mut arg_types,
                common_type,
                "COALESCE",
                &mismatch,
                agg,
                params,
            )?;
            let unified = match host_unified {
                Some(u) => u,
                None => {
                    let order: Vec<usize> = (0..args.len()).collect();
                    adapt_bpchar_arms(
                        &exprs,
                        &mut rargs.iter_mut().collect::<Vec<_>>(),
                        &mut arg_types,
                        &order,
                    )?;
                    unify_case_types(&arg_types, "COALESCE types must be compatible").map_err(
                        |e| {
                            let pos = mismatch_location(&arg_types, &exprs, |ts| {
                                unify_case_types(ts, "").is_ok()
                            });
                            e.with_position(pos.0)
                        },
                    )?
                }
            };
            // A mixed-width float COALESCE is f64: widen the f32 arguments (as CASE).
            if unified == ResolvedType::Float(ScalarType::Float64) {
                rargs = rargs
                    .into_iter()
                    .zip(&arg_types)
                    .map(|(node, ty)| widen_float_to_f64(node, ty))
                    .collect();
            }
            // A bare parameter argument takes COALESCE's unified scalar type. Each argument was
            // initially resolved without sibling context, so record the derived type now.
            let hint = unified_param_type(&unified);
            for a in args {
                if let Expr::Param(n, _) = a {
                    params.note_col((*n as usize) - 1, hint.clone())?;
                }
            }
            Ok((
                RExpr::Coalesce {
                    args: rargs,
                    coerce_decimal: unified == ResolvedType::Decimal,
                },
                unified,
            ))
        }),
        Expr::GreatestLeast { args, greatest, .. } => outline(|| {
            // GREATEST/LEAST(a, b, …) (grammar.md §52): each argument resolves in the same agg
            // context, and the argument types unify by CASE's rule (`unify_case_types`). The
            // winner is chosen by the unified type's total order at eval, so — unlike
            // CASE/COALESCE, which never compare — the common type must also be orderable: the
            // `classify_comparable` gate below.
            let name = if *greatest { "greatest" } else { "least" };
            let mut rargs: Vec<RExpr> = Vec::with_capacity(args.len());
            let mut arg_types: Vec<ResolvedType> = Vec::with_capacity(args.len());
            for a in args {
                let (ra, aty) = resolve(scope, a, None, agg, params)?;
                rargs.push(ra);
                arg_types.push(aty);
            }
            let exprs: Vec<&Expr> = args.iter().collect();
            // A host-registered argument type among others unifies by select_common_type
            // (host-types.md §5.3).
            let form = name.to_ascii_uppercase();
            let msg = format!("{form} types must be compatible");
            let mismatch = fixed_mismatch(&msg);
            let host_unified = unify_host_inputs(
                scope,
                &exprs,
                &mut rargs.iter_mut().collect::<Vec<_>>(),
                &mut arg_types,
                common_type,
                &form,
                &mismatch,
                agg,
                params,
            )?;
            let unified = match host_unified {
                Some(u) => u,
                None => {
                    let order: Vec<usize> = (0..args.len()).collect();
                    adapt_bpchar_arms(
                        &exprs,
                        &mut rargs.iter_mut().collect::<Vec<_>>(),
                        &mut arg_types,
                        &order,
                    )?;
                    unify_case_types(&arg_types, &msg).map_err(|e| {
                        let pos = mismatch_location(&arg_types, &exprs, |ts| {
                            unify_case_types(ts, "").is_ok()
                        });
                        e.with_position(pos.0)
                    })?
                }
            };
            // The winner is chosen by the unified type's total order, so a non-orderable type
            // (json/jsonpath) or an incomparable pair is `42883`/`42804` HERE — never silently
            // mis-ordered by `value_cmp`'s cross-family totality fallback.
            classify_comparable(&unified, &unified)?;
            // A bare parameter takes the unified scalar type (like CASE/COALESCE — grammar.md §42).
            let hint = unified_param_type(&unified);
            for a in args {
                if let Expr::Param(n, _) = a {
                    params.note_col((*n as usize) - 1, hint.clone())?;
                }
            }
            // A mixed-width float set unifies to f64; widen the f32 arguments so the comparator
            // sees a single width (the float island never mixes with int/decimal — §52).
            if unified == ResolvedType::Float(ScalarType::Float64) {
                rargs = rargs
                    .into_iter()
                    .zip(&arg_types)
                    .map(|(node, ty)| widen_float_to_f64(node, ty))
                    .collect();
            }
            // Text / text[] arguments derive one comparison collation (42P21/42P22 on conflict — §52).
            let collation = if unified.collatable() {
                let mut deriv = Deriv::None;
                for a in args {
                    deriv = combine_deriv(deriv, derive_collation(scope, a)?)?;
                }
                resolve_deriv(scope.catalog, deriv)?
            } else {
                None
            };
            Ok((
                RExpr::GreatestLeast {
                    args: rargs,
                    coerce_decimal: unified == ResolvedType::Decimal,
                    greatest: *greatest,
                    collation,
                },
                unified,
            ))
        }),
        Expr::NullIf { args, .. } => outline(|| {
            // NULLIF(a, b) (grammar.md §58) is PostgreSQL's `CASE WHEN a = b THEN NULL ELSE a END`
            // with `a` evaluated once. The operands resolve exactly as an `=` pair: an adaptable
            // literal or parameter takes its type from its sibling.
            let (rl, lt, rr, rt) = resolve_operand_pair(scope, &args[0], &args[1], agg, params)?;
            // Different host types are reconciled as `=` reconciles them (host-types.md §5.2); `a`
            // cast to `b`'s type is then the result, PostgreSQL's "the first argument of the
            // implied = operator".
            let (rl, lt, rr, rt) = reconcile_host_comparison(scope, rl, lt, rr, rt, params);
            // The `=` comparability gate, exactly as for `a = b` (42883 json/jsonpath, 42804 for a
            // cross-family or structurally mismatched pair).
            classify_comparable(&lt, &rt)?;
            // A text pair derives the comparison collation like `=` does, so a conflict is 42P21
            // and an indeterminate implicit pair 42P22. Equality ignores the collation itself.
            if lt.collatable() && rt.collatable() {
                let d = combine_deriv(
                    derive_collation(scope, &args[0])?,
                    derive_collation(scope, &args[1])?,
                )?;
                resolve_deriv(scope.catalog, d)?;
            }
            // The result is `a`'s type after PostgreSQL's `=` resolution: an unknown (NULL) `a`
            // takes `b`'s type (text when both are NULL), and an integer `a` facing a decimal `b`
            // becomes decimal (there is no `int = numeric` operator). Every other comparable pair
            // keeps `a`'s type: the integer widths and `f32`/`f64` have cross-type operators.
            let (result, coerce_decimal) = match (&lt, &rt) {
                (ResolvedType::Null, ResolvedType::Null) => (ResolvedType::Text, false),
                (ResolvedType::Null, _) => (rt.clone(), false),
                (ResolvedType::Int(_), ResolvedType::Decimal) => (ResolvedType::Decimal, true),
                _ => (lt.clone(), false),
            };
            let widen_float = matches!(
                (&lt, &rt),
                (ResolvedType::Float(a), ResolvedType::Float(b)) if a != b
            );
            Ok((
                RExpr::NullIf {
                    args: vec![rl, rr],
                    coerce_decimal,
                    widen_float,
                },
                result,
            ))
        }),
    }
}

/// Resolve a collation NAME to its loaded table (spec/design/collation.md §1). `C` is the built-in
/// byte / code-point order → `None` (the unchanged fast path); any other name must be loaded
/// (`db.import_collation`), else 42704.
pub(crate) fn resolve_collation_name(
    catalog: &Engine,
    name: &str,
) -> Result<Option<std::sync::Arc<Collation>>> {
    if name == "C" {
        return Ok(None);
    }
    match catalog.read_snap().resolve_collation(name) {
        Some(c) => Ok(Some(c)),
        None => Err(EngineError::new(
            SqlState::UndefinedObject,
            format!("collation \"{name}\" does not exist"),
        )),
    }
}

/// A text expression's collation and its DERIVATION level (spec/design/collation.md §1, PostgreSQL's
/// rules). `None` ⇒ no collation (a non-text expr, or a bare literal — takes a neighbour's).
/// `Implicit(name)` ⇒ a column's frozen collation (`C` is a *distinct* implicit collation, so
/// `C`-vs-`en-US` conflicts — PG-matching). `Explicit(name)` ⇒ an explicit `COLLATE`.
/// `Indeterminate` ⇒ two different implicit collations met with no explicit override — an error only
/// when the collation is consumed (42P22, at `resolve_deriv`); it dominates an implicit neighbour.
/// Each derivation carries a location (spec/design/error-fields.md §10.2): an implicit or explicit
/// one the reference or `COLLATE` keyword it came from, an indeterminate one the input that brought
/// the second implicit collation (`SrcPos::NONE` when it reached here through a derived relation).
/// The locations are invisible to equality (`SrcPos`).
/// `Conflicted` ⇒ a collatable column whose inputs settled to NO collation (PostgreSQL's InvalidOid —
/// a UNION ALL / VALUES column over conflicting implicit collations, or a derived column over an
/// indeterminate body output): it yields to any neighbour, but consuming it alone is 42P22.
#[derive(Clone, PartialEq, Eq)]
pub(crate) enum Deriv {
    None,
    Implicit(String, SrcPos),
    Explicit(String, SrcPos),
    Indeterminate(SrcPos),
    Conflicted,
}

/// Derive the collation + derivation level of a (text) expression subtree (spec/design/collation.md
/// §1). A `COLLATE` is explicit; a column reference is implicit (its frozen collation, `C` if none);
/// `||` combines its operands. Every other text-valued node carries its inputs' collation, PostgreSQL's
/// general rule: a scalar function whose catalog result is `text` ([`function_result_collatable`]), a
/// cast to text, the `CASE` results, `COALESCE` / `GREATEST` / `LEAST`, an input-typed aggregate or
/// window function ([`agg_result_collatable`]), and a scalar subquery (its output column, implicit).
/// A host function, aggregate or operator does so by its declared result type (collation.md §1
/// "Function results"): when a host registration the call can resolve to (its name and arity, or
/// its symbol) returns a collatable type. A literal and every other shape derive `None` (no
/// collation — takes a neighbour's). A persisted index expression's scope (`storage_collation`)
/// keeps the earlier rule (column, `COLLATE`, `||`).
pub(crate) fn derive_collation(scope: &Scope, e: &Expr) -> Result<Deriv> {
    Ok(match e {
        Expr::Collate { collation, pos, .. } => Deriv::Explicit(collation.clone(), *pos),
        Expr::Column(name, pos) => column_deriv(scope, scope.resolve_bare(name).ok(), *pos),
        Expr::QualifiedColumn {
            qualifier,
            name,
            pos,
        } => column_deriv(scope, scope.resolve_qualified(qualifier, name).ok(), *pos),
        Expr::Binary { op, lhs, rhs, .. }
            if *op == BinaryOp::Concat
                || !scope.storage_collation
                    && host_registry(scope).operator_result_collatable(binary_op_symbol(*op)) =>
        {
            combine_deriv(derive_collation(scope, lhs)?, derive_collation(scope, rhs)?)?
        }
        // A generic infix operator (grammar.md §4) resolves only to host operators, by its symbol.
        Expr::Operator {
            symbol,
            lhs: Some(lhs),
            rhs,
            ..
        } if !scope.storage_collation
            && host_registry(scope).operator_result_collatable(symbol) =>
        {
            combine_deriv(derive_collation(scope, lhs)?, derive_collation(scope, rhs)?)?
        }
        Expr::FuncCall {
            name,
            args,
            star: false,
            filter: None,
            over: None,
            over_name: None,
            within_group: None,
            agg_order: None,
            ..
        } if !scope.storage_collation
            && (function_result_collatable(reserved_of(scope), name)
                || host_registry(scope).function_result_collatable(name, args.len())) =>
        {
            combine_derivs(scope, args)?
        }
        _ if scope.storage_collation => Deriv::None,
        // A cast to text / text[] keeps its operand's derivation (a non-collatable operand derives
        // none); a `varchar(n)` length coercion is a node of its own (PostgreSQL), so it combines
        // like a function and a conflicted operand yields.
        Expr::Cast {
            inner,
            type_name,
            type_mod,
            ..
        } if cast_target_collatable(type_name)
            || is_domain_cast_target(scope, type_name)
                && scope
                    .catalog
                    .read_snap()
                    .erase_decl(type_name, &None)
                    .ok()
                    .flatten()
                    .is_some_and(|er| cast_target_collatable(&er.type_name)) =>
        {
            let d = derive_collation(scope, inner)?;
            if type_mod.is_some() {
                combine_deriv(Deriv::None, d)?
            } else {
                d
            }
        }
        // CASE combines its results only — never the simple-CASE operand or a WHEN condition.
        Expr::Case { whens, els, .. } => {
            let mut d = Deriv::None;
            for (_, result) in whens {
                d = combine_deriv(d, derive_collation(scope, result)?)?;
            }
            if let Some(e) = els {
                d = combine_deriv(d, derive_collation(scope, e)?)?;
            }
            d
        }
        // `ARRAY[e1, …]` combines its elements, like a function's arguments (collation.md §1 "A
        // text[] carries its elements' collation").
        Expr::Array(items, _) => combine_derivs(scope, items)?,
        // A subscript or slice carries its array's collation (the subscripts are integers).
        Expr::Subscript { base, .. } => combine_deriv(Deriv::None, derive_collation(scope, base)?)?,
        Expr::Coalesce(args, _) | Expr::GreatestLeast { args, .. } | Expr::NullIf { args, .. } => {
            combine_derivs(scope, args)?
        }
        // An input-typed aggregate / window function (min/max, lag/lead/first_value/…): its value
        // arguments. FILTER and an in-aggregate ORDER BY contribute nothing.
        Expr::FuncCall {
            name,
            args,
            star: false,
            within_group: None,
            ..
        } if agg_result_collatable(reserved_of(scope), name)
            || host_registry(scope).aggregate_result_collatable(name, args.len()) =>
        {
            combine_derivs(scope, args)?
        }
        // An ordered-set aggregate returning its key's type (mode / percentile_disc): the one key.
        Expr::FuncCall {
            name,
            within_group: Some(keys),
            ..
        } if name == "mode" || name == "percentile_disc" => match keys.first() {
            Some(k) => combine_deriv(Deriv::None, order_key_deriv(scope, k)?)?,
            None => Deriv::None,
        },
        // A scalar subquery: its output column's collation, recorded when `resolve` planned it,
        // located at that column's expression (error-fields.md §10.2).
        Expr::ScalarSubquery(q, _) => {
            let key: *const QueryExpr = q.as_ref();
            let d = scope
                .subquery_derivs
                .borrow()
                .iter()
                .rev()
                .find(|(k, _, _)| *k == key)
                .map_or(Deriv::None, |(_, d, _)| d.clone());
            match d {
                Deriv::Implicit(n, _) => Deriv::Implicit(n, query_first_column_location(q)),
                other => other,
            }
        }
        _ => Deriv::None,
    })
}

/// Combine the derivations of a node's inputs, starting from none — so a lone conflicted input
/// yields (PostgreSQL gives such a node its default collation).
pub(crate) fn combine_derivs(scope: &Scope, args: &[Expr]) -> Result<Deriv> {
    let mut d = Deriv::None;
    for a in args {
        d = combine_deriv(d, derive_collation(scope, a)?)?;
    }
    Ok(d)
}

/// A type modifier — a column's, a cast target's, or a query output column's
/// (spec/design/create-table-as.md §2): the `numeric(p,s)` precision and scale, the `varchar(n)`
/// length, or the timestamp precision / interval qualifier and precision, that a `CREATE TABLE … AS`
/// column keeps. All `None` is no typmod. Only a decimal, text, timestamp, timestamptz, or interval
/// scalar carries one; an array's element typmod is not tracked (an array column cannot declare one —
/// array.md §12).
#[derive(Clone, Copy, PartialEq, Eq, Debug, Default)]
pub(crate) struct Typmod {
    pub(crate) decimal: Option<DecimalTypmod>,
    pub(crate) varchar_len: Option<u32>,
    pub(crate) temporal: Option<TemporalTypmod>,
    /// A host type's typmod (host-types.md §2.5) — of a host scalar, or of an array's host element.
    /// A catalog column, field or domain carries it in its type ([`HostTypeRef::typmod`]), so
    /// [`Typmod::of_column`] and [`Typmod::of_field`] read it from there.
    ///
    /// [`HostTypeRef::typmod`]: crate::host_type::HostTypeRef
    pub(crate) host: Option<i32>,
}

impl Typmod {
    pub(crate) const NONE: Typmod = Typmod {
        decimal: None,
        varchar_len: None,
        temporal: None,
        host: None,
    };

    /// A column's declared typmod (a catalog column, or a synthetic one that recorded its body's).
    pub(crate) fn of_column(col: &Column) -> Typmod {
        Typmod {
            decimal: col.decimal,
            varchar_len: col.varchar_len,
            temporal: col.temporal,
            host: host_typmod_of(&col.ty),
        }
    }

    /// The typmod of a composite field (PostgreSQL's FieldSelect keeps it).
    pub(crate) fn of_field(field: &crate::catalog::CompositeField) -> Typmod {
        Typmod {
            decimal: field.decimal,
            varchar_len: field.varchar_len,
            temporal: field.temporal,
            host: host_typmod_of(&field.ty),
        }
    }

    /// The typmod of a resolved composite field (the codec/coercion path's view of one).
    pub(crate) fn of_col_field(field: &ColField) -> Typmod {
        Typmod {
            decimal: field.typmod,
            varchar_len: field.varchar_len,
            temporal: field.temporal,
            host: field.host_typmod,
        }
    }
}

/// The common typmod of several inputs (PostgreSQL's `select_common_typmod`, and `exprTypmod` for
/// `CASE` / `COALESCE` / `GREATEST` / `LEAST`): their typmod when every input has the same one, else
/// none. Each typmod kind belongs to its own types, so equal typmods mean one type family.
pub(crate) fn common_typmod(inputs: impl IntoIterator<Item = Typmod>) -> Typmod {
    let mut it = inputs.into_iter();
    let Some(first) = it.next() else {
        return Typmod::NONE;
    };
    if it.all(|t| t == first) {
        first
    } else {
        Typmod::NONE
    }
}

/// The typmod an expression keeps (spec/design/create-table-as.md §2, PostgreSQL's `exprTypmod`): a
/// column reference keeps its column's, a cast to `numeric(p,s)` / `varchar(n)` has the cast's, a
/// `COLLATE` keeps its operand's, `CASE` (with an `ELSE`), `COALESCE`, `GREATEST`, and `LEAST` keep
/// their inputs' common typmod, a scalar subquery keeps its output column's, and a composite field
/// selection keeps the field's. Every other expression — an operator, a function, an aggregate, a
/// literal, a parameter, a cast without a typmod — has none.
pub(crate) fn derive_typmod(scope: &Scope, e: &Expr) -> Typmod {
    match e {
        Expr::Column(name, _) => scope
            .resolve_bare(name)
            .ok()
            .map_or(Typmod::NONE, |r| Typmod::of_column(scope.column_of(r))),
        Expr::QualifiedColumn {
            qualifier, name, ..
        } => scope
            .resolve_qualified(qualifier, name)
            .ok()
            .map_or(Typmod::NONE, |r| Typmod::of_column(scope.column_of(r))),
        Expr::Collate { inner, .. } => derive_typmod(scope, inner),
        // A cast to `T(m)` or `T(m)[]` has `m` (for an array, its element typmod — array.md §13).
        Expr::Cast {
            type_name,
            type_mod,
            ..
        } if type_mod.is_some() => {
            let base = type_name.strip_suffix("[]").unwrap_or(type_name);
            if let Some(h) = host_registry(scope).hosts.named(base) {
                // A host type's typmod is its typmod_in's (host-types.md §2.5).
                if h.preloaded() || !h.has_typmod() {
                    return Typmod::NONE;
                }
                return match host_typmod_in(h, type_mod) {
                    Ok(host) => Typmod {
                        host,
                        ..Typmod::NONE
                    },
                    Err(_) => Typmod::NONE,
                };
            }
            match resolve_type_and_typmod(base, type_mod) {
                Ok((_, tm)) => tm,
                Err(_) => Typmod::NONE,
            }
        }
        // An element or slice of an array keeps the array's element typmod, and `ARRAY[…]` the
        // typmod every element has (PostgreSQL's exprTypmod — array.md §13).
        Expr::Subscript { base, .. } => derive_typmod(scope, base),
        Expr::Array(elems, _) => common_typmod(elems.iter().map(|x| derive_typmod(scope, x))),
        // CASE without an ELSE can yield a NULL of no typmod (PostgreSQL returns none).
        Expr::Case {
            whens,
            els: Some(els),
            ..
        } => common_typmod(
            std::iter::once(els.as_ref())
                .chain(whens.iter().map(|(_, r)| r))
                .map(|x| derive_typmod(scope, x)),
        ),
        Expr::Coalesce(args, _) | Expr::GreatestLeast { args, .. } => {
            common_typmod(args.iter().map(|a| derive_typmod(scope, a)))
        }
        // NULLIF returns its first argument, so it keeps that argument's typmod (PostgreSQL's
        // exprTypmod); an integer `a` widened to decimal has none, as integers carry none.
        Expr::NullIf { args, .. } => derive_typmod(scope, &args[0]),
        // A scalar subquery: its output column's typmod, recorded when `resolve` planned it.
        Expr::ScalarSubquery(q, _) => {
            let key: *const QueryExpr = q.as_ref();
            scope
                .subquery_derivs
                .borrow()
                .iter()
                .rev()
                .find(|(k, _, _)| *k == key)
                .map_or(Typmod::NONE, |(_, _, t)| *t)
        }
        Expr::FieldAccess { base, field } => composite_of_expr(scope, base)
            .and_then(|def| def.fields.iter().find(|f| f.name == *field))
            .map_or(Typmod::NONE, Typmod::of_field),
        _ => Typmod::NONE,
    }
}

/// The catalog composite type of an expression whose type is statically a named composite and whose
/// fields' typmods are known: a composite column, a composite field of one, or a cast to a
/// composite. `None` for any other expression (its fields' typmods are then not tracked).
pub(crate) fn composite_of_expr<'s>(
    scope: &Scope<'s>,
    e: &Expr,
) -> Option<&'s crate::catalog::CompositeType> {
    let named = |ty: &Type| match ty {
        Type::Composite(r) => scope.catalog.composite_type(&r.name),
        _ => None,
    };
    match e {
        Expr::Column(name, _) => named(&scope.column_of(scope.resolve_bare(name).ok()?).ty),
        Expr::QualifiedColumn {
            qualifier, name, ..
        } => named(
            &scope
                .column_of(scope.resolve_qualified(qualifier, name).ok()?)
                .ty,
        ),
        Expr::FieldAccess { base, field } => {
            let def = composite_of_expr(scope, base)?;
            named(&def.fields.iter().find(|f| f.name == *field)?.ty)
        }
        Expr::Cast {
            type_name,
            type_mod: None,
            ..
        } => scope.catalog.composite_type(type_name),
        _ => None,
    }
}

/// The derivation of an ORDER BY / WITHIN GROUP key: a trailing `COLLATE` is explicit, else the key
/// expression's (or bare / qualified column's) own derivation.
pub(crate) fn order_key_deriv(scope: &Scope, key: &OrderKey) -> Result<Deriv> {
    if let Some(name) = &key.collation {
        return Ok(Deriv::Explicit(name.clone(), SrcPos::NONE));
    }
    match (&key.expr, &key.qualifier) {
        (Some(e), _) => derive_collation(scope, e),
        (None, Some(q)) => Ok(column_deriv(
            scope,
            scope.resolve_qualified(q, &key.column).ok(),
            key.pos,
        )),
        (None, None) => Ok(column_deriv(
            scope,
            scope.resolve_bare(&key.column).ok(),
            key.pos,
        )),
    }
}

/// Whether an aggregate / window function's result is its input's type, so it carries its value
/// arguments' collation (spec/design/collation.md §1 "Aggregates and window functions"): read from
/// the shared catalog — an aggregate or window-only function whose `result` is `same_as_input`. A
/// non-text argument derives nothing, so `sum`/`avg` over numbers are unaffected.
fn agg_result_collatable(tier: &ReservedTier, name: &str) -> bool {
    tier.aggregate_rows(name)
        .iter()
        .any(|a| a.result == "same_as_input")
        || tier
            .window_rows(name)
            .iter()
            .any(|w| w.result == "same_as_input")
}

/// Record a scalar subquery's output-column derivation on the scope it was resolved against
/// (`Scope::subquery_derivs`), as the subquery expression derives it (collation.md §1 "Scalar
/// subqueries"): a body collation, explicit or implicit, is implicit outside; a conflicted or
/// indeterminate body output makes the subquery indeterminate. The output column's typmod rides
/// along unchanged (create-table-as.md §2).
fn note_subquery_deriv(scope: &Scope, q: &QueryExpr, body: &Deriv, typmod: Typmod) {
    let d = subquery_output_deriv(body);
    let key: *const QueryExpr = q;
    let mut memo = scope.subquery_derivs.borrow_mut();
    memo.retain(|(k, _, _)| *k != key);
    memo.push((key, d, typmod));
}

/// A subquery output column's derivation as seen from outside it (collation.md §1): implicit for a
/// body collation, none for none, indeterminate for a conflicted or indeterminate body output.
/// Where a query's first output column is written (error-fields.md §10.2): its expression's
/// location; for a `*`-expanded column the `*`, or the qualifier of `t.*`; for a set operation, its
/// first arm's column.
fn query_first_column_location(q: &QueryExpr) -> SrcPos {
    match q {
        QueryExpr::Select(sel) => match &sel.items {
            SelectItems::All(star) => star.1,
            SelectItems::Items(items) => match items.first().map(|i| &i.expr) {
                Some(Expr::QualifiedStar { pos, .. }) => pos.1,
                Some(e) => e.location(),
                None => SrcPos::NONE,
            },
        },
        QueryExpr::SetOp(op) => query_first_column_location(&op.lhs),
        QueryExpr::With(w) => query_first_column_location(&w.body),
    }
}

fn subquery_output_deriv(body: &Deriv) -> Deriv {
    match body {
        Deriv::Implicit(n, pos) | Deriv::Explicit(n, pos) => Deriv::Implicit(n.clone(), *pos),
        Deriv::None => Deriv::None,
        Deriv::Indeterminate(_) | Deriv::Conflicted => Deriv::Indeterminate(SrcPos::NONE),
    }
}

/// The collation a sort / grouping target sorts under (collation.md §1 "A sort or grouping target
/// must not be indeterminate"): a key expression combining two different implicit collations is
/// 42P21 here, at plan time (PostgreSQL's parse-time check), while a key that only reads a
/// conflicted column stays 42P22 at `resolve_deriv`.
pub(crate) fn sort_target_collation(
    catalog: &Engine,
    d: Deriv,
) -> Result<Option<std::sync::Arc<Collation>>> {
    reject_indeterminate_target(&d)?;
    resolve_deriv(catalog, d)
}

/// 42P21 for an indeterminate sort / grouping target (see [`sort_target_collation`]).
pub(crate) fn reject_indeterminate_target(d: &Deriv) -> Result<()> {
    if let Deriv::Indeterminate(pos) = d {
        return Err(EngineError::new(
            SqlState::CollationMismatch,
            "collation mismatch between implicit collations",
        )
        .hinted(error_hint::COLLATION_IMPLICIT_MISMATCH)
        .with_position(pos.0));
    }
    Ok(())
}

/// Whether a scalar function's result carries its arguments' collation (spec/design/collation.md §1
/// "Function results"): read from the shared function catalog — any `kind = "function"` overload
/// whose `result` is `text`, `text[]`, `anyarray`, or `anycompatiblearray`. A non-collatable
/// argument derives no
/// collation, so an overload taking only non-text arguments (the range `lower`/`upper`,
/// `array_append` over `i32[]`) contributes nothing.
fn function_result_collatable(tier: &ReservedTier, name: &str) -> bool {
    tier.function_rows(name).iter().any(|o| {
        matches!(
            o.result,
            "text" | "text[]" | "anyarray" | "anycompatiblearray"
        )
    })
}

/// Whether a cast's target type name is collatable — text (any of its spellings, `varchar(n)`
/// included) or an array of text.
/// Whether a cast target names a domain or an array of one (spec/design/domain.md §4).
fn is_domain_cast_target(scope: &Scope, type_name: &str) -> bool {
    let base = type_name.strip_suffix("[]").unwrap_or(type_name);
    ScalarType::from_name(base).is_none() && scope.catalog.read_snap().domain(base).is_some()
}

/// A cast to a domain (spec/design/domain.md §4): the cast to its erased base, wrapped in the
/// domain's check plan. A domain cast is immutable when its checks are.
fn resolve_domain_cast(
    scope: &Scope,
    e: &Expr,
    type_name: &str,
    type_mod: &Option<TypeMod>,
    ctx: Option<ScalarType>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let er = scope
        .catalog
        .read_snap()
        .erase_decl(type_name, type_mod)?
        .expect("a domain cast target erases");
    scope.catalog.trace_type(&er.domain.name);
    let mut base_cast = e.clone();
    if let Expr::Cast {
        type_name,
        type_mod,
        ..
    } = &mut base_cast
    {
        *type_name = er.type_name.clone();
        *type_mod = er.type_mod.clone();
    }
    let (node, rt) = resolve(scope, &base_cast, ctx, agg, params)?;
    let plan = scope
        .catalog
        .domain_plan(&Type::Scalar(ScalarType::Int32), Some(&er.domain), params)?
        .expect("a domain use has a plan");
    Ok((
        RExpr::DomainCoerce {
            inner: Box::new(node),
            plan: std::sync::Arc::new(plan),
            label: Some(er.domain.type_text()),
            base: None,
        },
        rt,
    ))
}

/// The domain plan a cast to a composite type with domain-typed fields — or an array of one — runs
/// on the converted value (spec/design/domain.md §4), or `None`.
fn composite_cast_domain_plan(
    scope: &Scope,
    type_name: &str,
    params: &mut ParamTypes,
) -> Result<Option<std::sync::Arc<DomainPlan>>> {
    let (base, array) = match type_name.strip_suffix("[]") {
        Some(b) => (b, true),
        None => (type_name, false),
    };
    if ScalarType::from_name(base).is_some() || scope.catalog.composite_type(base).is_none() {
        return Ok(None);
    }
    let ty = Type::Composite(crate::types::CompositeRef {
        name: base.to_string(),
    });
    let ty = if array { Type::Array(Box::new(ty)) } else { ty };
    Ok(scope
        .catalog
        .domain_plan(&ty, None, params)?
        .map(std::sync::Arc::new))
}

fn cast_target_collatable(type_name: &str) -> bool {
    let base = type_name.strip_suffix("[]").unwrap_or(type_name);
    ScalarType::from_name(base).is_some_and(|t| t.is_text_like())
}

/// The common collation of one set-operation / VALUES output column (spec/design/collation.md §1
/// "Set operations", PostgreSQL's `select_common_collation`): the inputs combine like an operator's
/// operands (two different explicit collations are 42P21). Two different implicit collations — or an
/// indeterminate input — conflict: `none_ok` (UNION ALL, VALUES) settles the column to `Conflicted`,
/// otherwise it is 42P21 now. An explicit result becomes the column's IMPLICIT collation (a
/// reference to the output column is a plain column reference).
pub(crate) fn common_collation(inputs: &[Deriv], none_ok: bool) -> Result<Deriv> {
    let mut d = Deriv::None;
    for x in inputs {
        d = combine_deriv(d, x.clone())?;
    }
    Ok(match d {
        Deriv::Explicit(name, pos) => Deriv::Implicit(name, pos),
        Deriv::Indeterminate(_) if none_ok => Deriv::Conflicted,
        Deriv::Indeterminate(pos) => {
            let names: Vec<&str> = inputs
                .iter()
                .filter_map(|x| match x {
                    Deriv::Implicit(n, _) => Some(n.as_str()),
                    _ => Option::None,
                })
                .collect();
            let msg = match names.as_slice() {
                [a, b, ..] if a != b => {
                    format!("collation mismatch between implicit collations \"{a}\" and \"{b}\"")
                }
                _ => "collation mismatch between implicit collations".to_string(),
            };
            return Err(EngineError::new(SqlState::CollationMismatch, msg)
                .hinted(error_hint::COLLATION_IMPLICIT_MISMATCH)
                .with_position(pos.0));
        }
        other => other,
    })
}

/// The implicit derivation of a resolved column reference written at `pos`: a text column carries
/// `Implicit(name)` (its frozen collation, `C` if none); a non-text column or an unresolvable
/// reference is `None`.
pub(crate) fn column_deriv(scope: &Scope, r: Option<Resolved>, pos: SrcPos) -> Deriv {
    match r {
        Some(r) => match cat_column_deriv(scope.column_of(r)) {
            Deriv::Implicit(n, _) => Deriv::Implicit(n, pos),
            other => other,
        },
        None => Deriv::None,
    }
}

/// A column's derivation: implicit for a text / text[] column (its frozen collation, `C` if none), unless it
/// is a synthetic relation's column whose body output derived no collation (`Column::no_collation`)
/// or settled to none over a conflict (`Column::collation_conflict` — spec/design/collation.md §1
/// "Derived relations").
pub(crate) fn cat_column_deriv(col: &Column) -> Deriv {
    if !col.ty.is_collatable() || col.no_collation {
        return Deriv::None;
    }
    if col.collation_conflict {
        return Deriv::Conflicted;
    }
    Deriv::Implicit(
        col.collation.clone().unwrap_or_else(|| "C".to_string()),
        SrcPos::NONE,
    )
}

/// The concrete collation a sort over a bare column reference uses absent an explicit `COLLATE`:
/// the column's derivation resolved (`None` = byte order).
pub(crate) fn column_collation(
    scope: &Scope,
    r: Resolved,
) -> Result<Option<std::sync::Arc<Collation>>> {
    resolve_deriv(scope.catalog, cat_column_deriv(scope.column_of(r)))
}

/// Combine two operands' derivations (spec/design/collation.md §1/§7, PG's rules). Explicit
/// dominates; two DIFFERENT explicit collations conflict eagerly (42P21); two different implicit
/// collations yield `Indeterminate` (deferred to 42P22 on use); explicit resolves an indeterminacy.
/// `a` is the state so far and `b` the next input, PostgreSQL's `merge_collation_state`: a
/// stronger input brings its own location, an equal one keeps the state's, and two different
/// implicit collations record `b`'s location — the input that brought the second (§10.2). The
/// explicit conflict is located at `b`'s `COLLATE`.
pub(crate) fn combine_deriv(a: Deriv, b: Deriv) -> Result<Deriv> {
    use Deriv::*;
    Ok(match (a, b) {
        // A conflicted (no-collation) input yields to anything — PostgreSQL's InvalidOid strength.
        (Conflicted, x) | (x, Conflicted) => x,
        (Explicit(x, lx), Explicit(y, ly)) => {
            if x != y {
                return Err(EngineError::new(
                    SqlState::CollationMismatch,
                    format!("collation mismatch between explicit collations \"{x}\" and \"{y}\""),
                )
                .no_hint()
                .with_position(ly.0));
            }
            Explicit(x, lx)
        }
        (Explicit(x, l), _) | (_, Explicit(x, l)) => Explicit(x, l),
        (Indeterminate(l), _) | (_, Indeterminate(l)) => Indeterminate(l),
        (Implicit(x, lx), Implicit(y, ly)) => {
            if x == y {
                Implicit(x, lx)
            } else {
                Indeterminate(ly)
            }
        }
        (Implicit(x, l), None) | (None, Implicit(x, l)) => Implicit(x, l),
        (None, None) => None,
    })
}

/// Resolve a derivation to the concrete collation a comparison / ORDER BY uses (spec/design/
/// collation.md §1/§7). `None` and `C` ⇒ `None` (byte order, the fast path); a loaded name ⇒ its
/// table (42704 if it vanished); `Indeterminate` ⇒ 42P22 (the collation is required but ambiguous).
pub(crate) fn resolve_deriv(
    catalog: &Engine,
    d: Deriv,
) -> Result<Option<std::sync::Arc<Collation>>> {
    match d {
        Deriv::None => Ok(None),
        Deriv::Implicit(name, _) | Deriv::Explicit(name, _) => {
            resolve_collation_name(catalog, &name)
        }
        Deriv::Indeterminate(_) | Deriv::Conflicted => Err(EngineError::new(
            SqlState::IndeterminateCollation,
            "could not determine which collation to use for string comparison",
        )
        .hinted(error_hint::INDETERMINATE_COLLATION)),
    }
}

/// Compare two non-NULL text values under a loaded collation (spec/design/collation.md §6/§7): order
/// by the UCA sort keys, whose `memcmp` order IS the collation order. The caller charges the
/// `collate` cost and handles NULLs.
pub(crate) fn collated_cmp(coll: &Collation, a: &str, b: &str) -> Result<std::cmp::Ordering> {
    let ka = collation::sort_key(coll, a)?;
    let kb = collation::sort_key(coll, b)?;
    Ok(ka.cmp(&kb))
}

/// The array total order (`array_total_cmp`, array.md §5) over two text[] values with their text
/// elements compared under `coll` (spec/design/collation.md §1). Each walked pair of present elements
/// charges `collate` per code point of both (collation.md §11) when `meter` is `Some` — the
/// comparison operators, the array quantifier, and GREATEST/LEAST; the unmetered sort/min/max paths
/// pass `None`. A NULL element or the array shape decides without a charge.
pub(crate) fn collated_array_cmp(
    coll: &Collation,
    a: &ArrayVal,
    b: &ArrayVal,
    mut meter: Option<&mut Meter>,
) -> Result<std::cmp::Ordering> {
    use std::cmp::Ordering;
    for (x, y) in a.elements.iter().zip(b.elements.iter()) {
        let (xs, ys) = match (x, y) {
            (Value::Null, Value::Null) => continue,
            (Value::Null, _) => return Ok(Ordering::Greater), // NULL sorts last
            (_, Value::Null) => return Ok(Ordering::Less),
            _ => crate::value::string_pair(x, y)
                .expect("a collated array comparison is over text[] / bpchar[] values"),
        };
        if let Some(m) = meter.as_deref_mut() {
            m.charge(COSTS.collate * (xs.chars().count() as i64 + ys.chars().count() as i64));
            m.guard()?;
        }
        let c = collated_cmp(coll, xs, ys)?;
        if c != Ordering::Equal {
            return Ok(c);
        }
    }
    Ok(crate::value::array_shape_cmp(a, b))
}

/// A collated sort's decoration for one value (spec/design/collation.md §8): a text value's UCA sort
/// key, a text[] value's collated array key (encoding.md §2.14 — `memcmp`-ordered exactly like
/// [`collated_array_cmp`]), `None` for NULL. An unmapped code point is 0A000.
pub(crate) fn collation_sort_key(coll: &Collation, v: &Value) -> Result<Option<Vec<u8>>> {
    match v {
        Value::Text(s) => Ok(Some(collation::sort_key(coll, s)?)),
        // A bpchar sorts by its stripped value (bpchar.md §4).
        Value::Bpchar(s) => Ok(Some(collation::sort_key(
            coll,
            crate::value::bpchar_trim(s),
        )?)),
        Value::Array(a) => Ok(Some(encode_array_key(ScalarType::Text, a, Some(coll))?)),
        _ => Ok(None),
    }
}

/// Compare two non-NULL values under `coll` when it is set and they are text or text[] (unmetered),
/// else by the value order — the min/max fold and the hypothetical-set key comparison.
pub(crate) fn collated_or_value_cmp(
    coll: Option<&Collation>,
    a: &Value,
    b: &Value,
) -> Result<std::cmp::Ordering> {
    match (coll, a, b) {
        (Some(c), Value::Text(_) | Value::Bpchar(_), Value::Text(_) | Value::Bpchar(_)) => {
            let (x, y) = crate::value::string_pair(a, b).expect("text / bpchar pair");
            collated_cmp(c, x, y)
        }
        (Some(c), Value::Array(x), Value::Array(y)) => collated_array_cmp(c, x, y, None),
        _ => Ok(value_cmp(a, b)),
    }
}

/// The `42846` cannot_coerce of a cast between an enum and a type it has no cast to — every type
/// but text, varchar, and itself (spec/design/enum.md §2), as in PostgreSQL.
pub(crate) fn enum_cast_error(from: &ResolvedType, to: &str) -> EngineError {
    EngineError::new(
        SqlState::CannotCoerce,
        format!("cannot cast type {} to {to}", from.type_name()),
    )
}

/// Convert a resolved operand of type `ity` to text (casts.toml, types.md §5) — the explicit
/// `x::text` cast and the `text || anynonarray` operand rendering (string-functions.md §5) share it.
/// `target` is the text-family cast target (text, or varchar whose length `varchar_len` truncates).
/// Composite and range sources stay 0A000.
pub(crate) fn cast_to_text(
    rinner: RExpr,
    ity: ResolvedType,
    target: ScalarType,
    varchar_len: Option<u32>,
    params: &mut ParamTypes,
) -> Result<RExpr> {
    // The planner's trap classification (casts.toml, planner.md §3.5).
    let trap = cast_trap_class(&ity, ScalarType::Text, None);
    let cast = |rinner: RExpr| RExpr::Cast {
        inner: Box::new(rinner),
        target,
        typmod: None,
        varchar_len,
        trap,
        temporal: None,
        kreg: None,
    };
    match ity {
        // A NULL adapts (NULL → NULL, no truncation needed).
        ResolvedType::Null => Ok(rinner),
        // text → text: the identity, UNLESS a `varchar(n)` length is present — then it becomes a
        // real Cast node that silently truncates to n code points at eval.
        ResolvedType::Text => Ok(match varchar_len {
            Some(_) => cast(rinner),
            None => rinner,
        }),
        // bpchar → text strips the trailing spaces (bpchar.md §6).
        ResolvedType::Bpchar => Ok(cast(rinner)),
        // timestamptz → text reads the session zone, so it is STABLE (42P17 in an index
        // expression), as PG's timestamptz_out is.
        ResolvedType::Timestamptz => {
            params.nonimmutable = true;
            Ok(cast(rinner))
        }
        ResolvedType::Int(_)
        | ResolvedType::Decimal
        | ResolvedType::Float(_)
        | ResolvedType::Bool
        | ResolvedType::Timestamp
        | ResolvedType::Date
        | ResolvedType::Time
        | ResolvedType::Interval
        | ResolvedType::Json
        | ResolvedType::Jsonb
        | ResolvedType::JsonPath => Ok(cast(rinner)),
        // host → text / varchar(n) runs the type's output (host-types.md §5.1; the preloaded
        // uuid's is uuid_out, §2.2): immutable, and trap-free with equal results for equal values
        // (layout-classes.md §13.1, [`cast_trap_class`]).
        ResolvedType::Host(_) => Ok(cast(rinner)),
        // array → text (spec/design/array.md §7): `array_out` renders `{…}` per row. Explicit
        // only — like the scalar casts above. Handled by `ArrayCast`. A `timestamptz` anywhere in
        // the element type renders in the session zone, so the cast is then STABLE (timezones.md
        // §9.5).
        ResolvedType::Array(ref elem) => {
            params.nonimmutable |= elem.contains_timestamptz();
            Ok(RExpr::ArrayCast {
                inner: Box::new(rinner),
                to_elem: None,
                typmod: None,
                host: None,
                unify: false,
            })
        }
        // composite → text (spec/design/composite.md §8): `record_out` renders `(…)` per row.
        // Explicit only, like the array cast; a `timestamptz` anywhere in the type renders in the
        // session zone, so the cast is then STABLE. An anonymous `ROW(…)` renders the same way.
        ResolvedType::Composite(_) if varchar_len.is_none() => {
            params.nonimmutable |= ity.contains_timestamptz();
            Ok(RExpr::CompositeCast {
                inner: Box::new(rinner),
                to: None,
                trap: TrapClass::May,
            })
        }
        ResolvedType::Composite(_) => {
            params.nonimmutable |= ity.contains_timestamptz();
            Ok(cast(RExpr::CompositeCast {
                inner: Box::new(rinner),
                to: None,
                trap: TrapClass::May,
            }))
        }
        ResolvedType::Range(_) => Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "casting to text is not supported yet",
        )),
        // enum → text / varchar(n) renders the label (`enum_out`, spec/design/enum.md §2). Stable,
        // as PostgreSQL's enum_out, so it is not admitted in an index expression (42P17).
        ResolvedType::Enum(_) => {
            params.nonimmutable = true;
            let node = RExpr::CompositeCast {
                inner: Box::new(rinner),
                to: None,
                trap: TrapClass::May,
            };
            Ok(match varchar_len {
                Some(_) => cast(node),
                None => node,
            })
        }
    }
}

/// Convert a resolved operand of type `ity` to `bpchar` with the `char(n)` length `len` (the explicit
/// cast — spec/design/bpchar.md §6): a bpchar or text value keeps its string, any other scalar with a
/// text cast renders through [`cast_to_text`], then the length pads or cuts at eval.
pub(crate) fn cast_to_bpchar(
    rinner: RExpr,
    ity: ResolvedType,
    len: Option<u32>,
    params: &mut ParamTypes,
) -> Result<RExpr> {
    let to_bpchar = |inner: RExpr, from: &ResolvedType| RExpr::Cast {
        inner: Box::new(inner),
        target: ScalarType::Bpchar,
        typmod: None,
        varchar_len: len,
        trap: cast_trap_class(from, ScalarType::Bpchar, None),
        temporal: None,
        kreg: None,
    };
    match ity {
        ResolvedType::Null => Ok(rinner),
        ResolvedType::Bpchar if len.is_none() => Ok(rinner),
        ResolvedType::Bpchar | ResolvedType::Text => Ok(to_bpchar(rinner, &ity)),
        _ => {
            let from = ity.clone();
            let text = cast_to_text(rinner, ity, ScalarType::Text, None, params)?;
            Ok(to_bpchar(text, &from))
        }
    }
}

/// A membership subquery's point cell (cost.md §3 "OR / IN-list"): present when its single column's
/// values are points of the scalar left operand's type, exactly or after an integer/decimal
/// conversion, as for the array form. A row-valued subquery has none.
/// Whether `a` and `b` are the same host type (host-types.md §3): a comparison of them compares
/// bodies, so a value of one is a key point of the other.
pub(crate) fn same_host_type(a: &ResolvedType, b: &ResolvedType) -> bool {
    matches!((a, b), (ResolvedType::Host(x), ResolvedType::Host(y)) if x.name == y.name)
}

fn subquery_points(
    lt: &ResolvedType,
    elem: &ResolvedType,
    row_valued: bool,
) -> Option<std::sync::Arc<super::FoldedPoints>> {
    if row_valued {
        return None;
    }
    // Two values of one host type compare by body, so a value of one is a key point of the other.
    let (elem_exact, elem_promoted) = match (ctx_of(lt), ctx_of(elem)) {
        (Some(l), Some(e)) => (
            l == e,
            l != e && super::access_encode::point_promotable(l, e),
        ),
        _ => (same_host_type(lt, elem), false),
    };
    (elem_exact || elem_promoted).then(|| {
        std::sync::Arc::new(super::FoldedPoints {
            values: std::sync::OnceLock::new(),
            elem_exact,
            elem_promoted,
        })
    })
}

/// Resolve `lhs [NOT] [I]LIKE rhs` (grammar.md §22).
fn resolve_like(
    scope: &Scope,
    lhs: &Expr,
    rhs: &Expr,
    negated: bool,
    insensitive: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    // LIKE / ILIKE is text×text → boolean (grammar.md §22). Resolve the pair (a string literal
    // stays text), then require BOTH operands be text (or a bare NULL); a non-text
    // operand is 42804. We do NOT use classify_comparable here — it would wrongly accept
    // bytea×bytea, which LIKE does not define.
    let (rl, lt, rr, rt) = resolve_text_operand_pair(scope, lhs, rhs, agg, params)?;
    // A bpchar subject matches padded; a bpchar pattern is text (bpchar.md §7).
    let (rl, lt) = match_subject((rl, lt));
    let (rr, rt) = text_operand((rr, rt));
    require_text_or_null(&lt)?;
    require_text_or_null(&rt)?;
    Ok((
        RExpr::Like {
            lhs: Box::new(rl),
            rhs: Box::new(rr),
            negated: negated,
            insensitive: insensitive,
        },
        ResolvedType::Bool,
    ))
}

/// Resolve `lhs ~ rhs` and its forms, SIMILAR TO's included (grammar.md §22b, §22c).
#[allow(clippy::too_many_arguments)]
fn resolve_regex(
    scope: &Scope,
    lhs: &Expr,
    rhs: &Expr,
    negated: bool,
    insensitive: bool,
    similar: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    // ~ / ~* / !~ / !~* — text×text → boolean (grammar.md §22b, regex.md). Same operand
    // typing as LIKE: resolve the pair, require both text (or a bare NULL); non-text 42804.
    let (rl, lt, rr, rt) = resolve_text_operand_pair(scope, lhs, rhs, agg, params)?;
    let (rl, lt) = match_subject((rl, lt));
    let (mut rr, rt) = text_operand((rr, rt));
    require_text_or_null(&lt)?;
    require_text_or_null(&rt)?;
    // SIMILAR TO (regex.md §8f.2): a similar_to_escape call over constant text is translated
    // now, so the pattern precompiles below (and a translation error surfaces at resolve).
    if similar
        && let RExpr::ScalarFunc {
            func: ScalarFunc::SimilarToEscape,
            args,
            ..
        } = &rr
    {
        let consts: Option<Vec<&str>> = args
            .iter()
            .map(|a| match a {
                RExpr::ConstText(t) => Some(t.as_str()),
                _ => None,
            })
            .collect();
        if let Some(c) = consts {
            rr = RExpr::ConstText(crate::regex::similar_to_escape(c[0], c.get(1).copied())?);
        }
    }
    // Precompile a CONSTANT pattern ONCE (regex.md §5); a non-constant pattern compiles per
    // row at eval. For ~* the constant is case-folded before compiling (the ILIKE
    // mechanism); the subject is folded per row at eval. A malformed pattern surfaces 2201B
    // (and an oversized one 54001) here, at resolve, for the constant case.
    let program = if let RExpr::ConstText(pat) = &rr {
        let folded;
        let pat_ref = if insensitive {
            let prop = scope.catalog.session.env.property();
            folded = crate::regex::fold_pattern(pat, prop);
            folded.as_str()
        } else {
            pat.as_str()
        };
        Some(if similar {
            crate::regex::compile_similar(pat_ref)?
        } else {
            crate::regex::compile(pat_ref)?
        })
    } else {
        None
    };
    // A precompiled program carries the one-shot `compile_charged` cost flag mutated on first
    // eval, so a reused plan would under-charge the 2nd+ execute — never cache such a plan.
    if program.is_some() {
        params.uncacheable = true;
        params.attempt_unsafe = true;
    }
    Ok((
        RExpr::Regex {
            lhs: Box::new(rl),
            rhs: Box::new(rr),
            negated: negated,
            insensitive: insensitive,
            similar: similar,
            program: program.map(Box::new),
            compile_charged: std::cell::Cell::new(false),
        },
        ResolvedType::Bool,
    ))
}

#[cfg(test)]
mod probe_tests {
    use super::*;

    /// The parameter state and the probe frame's observations, comparable.
    type Snapshot = (
        Vec<Option<ColType>>,
        Vec<(usize, Option<ResolvedType>)>,
        [bool; 4],
        TimeZoneDeps,
        (bool, bool),
        Vec<Option<ColType>>,
    );

    /// The probe invariant ([`ProbeMark`]): a probe that does not apply leaves the parameter state
    /// exactly as it found it — every field resolution writes, the probe frame's observations
    /// included — and a mark rewound twice restores the same state both times. Mirrors impl/go
    /// TestProbeRewindRestoresResolutionState.
    #[test]
    fn probe_rewind_restores_resolution_state() {
        let planning = plan_params::begin();
        let mut p = ParamTypes::default();
        p.note_col(0, Some(ColType::of_scalar(ScalarType::Int32)))
            .unwrap();
        p.cast_operands = vec![(2, None)];
        p.timezone_deps = TimeZoneDeps {
            dynamic: false,
            zones: vec![crate::catalog::TimeZoneDep {
                name: "b".into(),
                version: String::new(),
                checksum: 0,
            }],
        };
        let snap = |p: &ParamTypes| -> Snapshot {
            (
                p.types.clone(),
                p.cast_operands.clone(),
                [
                    p.uncacheable,
                    p.nonimmutable,
                    p.attempt_unsafe,
                    p.last_subquery_attempt_safe,
                ],
                p.timezone_deps.clone(),
                planning.probe_facts(),
                planning.probe_types(),
            )
        };
        let before = snap(&p);
        let mut agg = AggCtx::Forbidden;
        let m = mark_probe(&agg, &p);
        for round in 1..=2 {
            // What a probe's resolution may write: a widened and a new parameter type, the
            // enclosing CAST's operand slot, the plan flags, a zone dependency and the frame's
            // observations.
            let i64t = ColType::of_scalar(ScalarType::Int64);
            p.note_col(0, Some(i64t.clone())).unwrap();
            p.note_col(2, Some(i64t)).unwrap();
            p.cast_operands[0].1 = Some(resolved_type_of(ScalarType::Int64));
            p.uncacheable = true;
            p.nonimmutable = true;
            p.attempt_unsafe = true;
            p.last_subquery_attempt_safe = true;
            p.timezone_deps.dynamic = true;
            p.timezone_deps.zones.insert(
                0,
                crate::catalog::TimeZoneDep {
                    name: "a".into(),
                    version: String::new(),
                    checksum: 0,
                },
            );
            let _ = plan_params::param_value(0);
            let _ = plan_params::param_is_null(0);
            assert!(
                snap(&p) != before,
                "round {round}: the probe changed nothing"
            );
            rewind_probe(&mut agg, &mut p, &m);
            assert!(
                snap(&p) == before,
                "round {round}: rewind restores the state"
            );
        }
    }
}
