//! Resolver hooks (builtin-registration.md §3.1 item 7, §7 step 6b; mirrors impl/go
//! resolver_hooks.go): the engine kernels that type a built-in call the signature language does not
//! yet state. kernels.toml's `[[resolver_hook]]` table ([`RESOLVER_HOOK_ROWS`], generated) names
//! each hook and the reserved component's function names it is registered with;
//! [`register_resolver_hooks`] registers them into the reserved tier, which every statement's
//! registry reads, so the registry alone answers what owns a call. The binding of a hook name to the
//! resolver it runs is hand-written below ([`ResolverHook`], [`run_scalar_hook`],
//! [`Engine::run_set_hook`]), as an engine kernel's binding to its evaluation arm is; registering the
//! tier checks the two agree. Every hook is provisional: it retires once its names register as plain
//! signatures (the `retires` field of its row). A hook is run by a match on its id, a direct call.

use super::*;
use crate::kernels_gen::RESOLVER_HOOK_ROWS;

/// A resolver hook's hand-written resolver: one variant per kernels.toml `[[resolver_hook]]` row.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub(crate) enum ResolverHook {
    VariadicAny,
    MakeInterval,
    MakeDatetime,
    LowerUpper,
    Timezone,
    DateTrunc,
    JsonbSet,
    JsonImage,
    JsonObject,
    Jsonpath,
    EnumSupport,
    ArrayText,
    Array,
    Range,
    RangeConstructor,
    Regexp,
    Div,
    GcdLcm,
    WidthBucket,
    Mod,
    // The FROM hooks.
    JsonToRecord,
    JsonPopulate,
    Unnest,
    GenerateSeries,
    RegexpSet,
    JsonEach,
    JsonElements,
    JsonpathSet,
}

impl ResolverHook {
    /// Every hook, in kernels.toml order.
    const ALL: [ResolverHook; 28] = [
        Self::VariadicAny,
        Self::MakeInterval,
        Self::MakeDatetime,
        Self::LowerUpper,
        Self::Timezone,
        Self::DateTrunc,
        Self::JsonbSet,
        Self::JsonImage,
        Self::JsonObject,
        Self::Jsonpath,
        Self::EnumSupport,
        Self::ArrayText,
        Self::Array,
        Self::Range,
        Self::RangeConstructor,
        Self::Regexp,
        Self::Div,
        Self::GcdLcm,
        Self::WidthBucket,
        Self::Mod,
        Self::JsonToRecord,
        Self::JsonPopulate,
        Self::Unnest,
        Self::GenerateSeries,
        Self::RegexpSet,
        Self::JsonEach,
        Self::JsonElements,
        Self::JsonpathSet,
    ];

    /// The hook's kernels.toml name.
    fn name(self) -> &'static str {
        match self {
            Self::VariadicAny => "resolve_variadic_any",
            Self::MakeInterval => "resolve_make_interval",
            Self::MakeDatetime => "resolve_make_datetime",
            Self::LowerUpper => "resolve_lower_upper",
            Self::Timezone => "resolve_timezone",
            Self::DateTrunc => "resolve_date_trunc",
            Self::JsonbSet => "resolve_jsonb_set",
            Self::JsonImage => "resolve_json_image",
            Self::JsonObject => "resolve_json_object",
            Self::Jsonpath => "resolve_jsonpath",
            Self::EnumSupport => "resolve_enum_support",
            Self::ArrayText => "resolve_array_text",
            Self::Array => "resolve_array",
            Self::Range => "resolve_range",
            Self::RangeConstructor => "resolve_range_constructor",
            Self::Regexp => "resolve_regexp",
            Self::Div => "resolve_div",
            Self::GcdLcm => "resolve_gcd_lcm",
            Self::WidthBucket => "resolve_width_bucket",
            Self::Mod => "resolve_mod",
            Self::JsonToRecord => "resolve_json_to_record",
            Self::JsonPopulate => "resolve_json_populate",
            Self::Unnest => "resolve_unnest",
            Self::GenerateSeries => "resolve_generate_series",
            Self::RegexpSet => "resolve_regexp_set",
            Self::JsonEach => "resolve_json_each",
            Self::JsonElements => "resolve_json_elements",
            Self::JsonpathSet => "resolve_jsonpath_set",
        }
    }

    /// Whether the hook types a set-returning call in FROM (else a call in an expression).
    fn is_set(self) -> bool {
        matches!(
            self,
            Self::JsonToRecord
                | Self::JsonPopulate
                | Self::Unnest
                | Self::GenerateSeries
                | Self::RegexpSet
                | Self::JsonEach
                | Self::JsonElements
                | Self::JsonpathSet
        )
    }
}

// kernels.toml has one row per hook (a compile-time check; registering checks the names).
const _: () = assert!(RESOLVER_HOOK_ROWS.len() == ResolverHook::ALL.len());

/// Register every resolver hook of kernels.toml under the reserved component: each function name the
/// hook's row lists, and for the range-constructor hook every range type's name and alias, mapped to
/// the hook. A name has at most one hook of each call position (verify.rb). A row with no binder, a
/// binder with no row, or a row whose call position is not its binder's is a bug.
pub(crate) fn register_resolver_hooks(t: &mut ReservedTier) {
    let mut bound = [false; ResolverHook::ALL.len()];
    for row in RESOLVER_HOOK_ROWS {
        let Some(i) = ResolverHook::ALL.iter().position(|h| h.name() == row.name) else {
            panic!("BUG: resolver hook {} has no binder", row.name);
        };
        let hook = ResolverHook::ALL[i];
        assert!(
            !bound[i] && hook.is_set() == row.from,
            "BUG: resolver hook {} has no binder of its call position",
            row.name
        );
        bound[i] = true;
        for &name in row.functions {
            t.register_resolver_hook(name, hook, row.from);
        }
        if row.range_constructors {
            for r in crate::ranges_gen::RANGES {
                t.register_resolver_hook(r.id, hook, row.from);
                for &alias in r.aliases {
                    t.register_resolver_hook(alias, hook, row.from);
                }
            }
        }
    }
    assert!(
        bound.iter().all(|b| *b),
        "BUG: the resolver hooks of kernels.toml and their binders differ"
    );
}

// --- the scalar hooks -------------------------------------------------------------------------

/// The 42601 for `name(*)` on a function other than count.
fn star_argument() -> EngineError {
    EngineError::new(
        SqlState::SyntaxError,
        "* is only valid as the argument of COUNT",
    )
}

/// The hooks' common prologue: named notation is 42883 (the name declares no parameter names) and
/// `*` is 42601.
fn no_named_no_star(name: &str, arg_names: Option<&[Option<String>]>, star: bool) -> Result<()> {
    reject_named(name, arg_names)?;
    if star {
        return Err(star_argument());
    }
    Ok(())
}

/// Run scalar hook `hook` over a call of `name` in an expression: its node and result type, or `None`
/// to decline the call (an arity the hook does not take), which leaves it to the catalog's generic
/// rows and the host functions. A frame of its own, never inlined: the dispatch is on the recursive
/// path of every nested call, which should pay for one hook arm only when a hook runs (cost.md
/// §7.1).
#[inline(never)]
#[allow(clippy::too_many_arguments)]
pub(crate) fn run_scalar_hook(
    hook: ResolverHook,
    scope: &Scope,
    name: &str,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    star: bool,
    variadic: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Option<Result<(RExpr, ResolvedType)>> {
    Some(match hook {
        // The VARIADIC "any" functions (concat, format, num_nulls, the json builders;
        // array-functions.md §12).
        ResolverHook::VariadicAny => reject_named(name, arg_names)
            .and_then(|()| resolve_variadic_func(scope, name, args, star, variadic, agg, params)),
        // make_interval is the one named/defaulted function (functions.md §11).
        ResolverHook::MakeInterval => {
            resolve_make_interval(scope, args, arg_names, star, agg, params)
        }
        // make_timestamp / make_timestamptz / make_date / make_time are its named (un-defaulted)
        // siblings (§11); make_timestamptz is overloaded on arity (a session-zone 6-argument form
        // and an explicit-zone 7-argument form). Their resolver picks the overload and normalizes
        // named notation.
        ResolverHook::MakeDatetime => {
            resolve_make_timestamp(scope, name, args, arg_names, star, agg, params)
        }
        // lower / upper, overloaded across the range accessors (range → element) and the text
        // casing functions (text → text, collation.md §16): the one argument resolves once and its
        // type picks the overload (functions.md §9).
        ResolverHook::LowerUpper => no_named_no_star(name, arg_names, star)
            .and_then(|()| resolve_lower_upper(scope, name, args, agg, params)),
        // timezone(zone, value), the desugar of `value AT TIME ZONE zone` (grammar.md §49,
        // timezones.md §6) and a callable function, overloaded on the value's family.
        ResolverHook::Timezone => no_named_no_star(name, arg_names, star)
            .and_then(|()| resolve_timezone(scope, args, agg, params)),
        // date_trunc(unit, value[, zone]) (timezones.md §9.1): the result type is the value's, and
        // the zone argument is taken only over a timestamptz.
        ResolverHook::DateTrunc => no_named_no_star(name, arg_names, star)
            .and_then(|()| resolve_date_trunc(scope, args, agg, params)),
        ResolverHook::JsonbSet => hook_jsonb_set(scope, name, args, arg_names, star, agg, params),
        ResolverHook::JsonImage => hook_json_image(scope, name, args, arg_names, star, agg, params),
        // json_object / jsonb_object (json-sql-functions.md §2): an object from one text[] of
        // alternating keys and values, or two text[] (keys, values).
        ResolverHook::JsonObject => no_named_no_star(name, arg_names, star).and_then(|()| {
            resolve_json_object(scope, name, name == "json_object", args, agg, params)
        }),
        ResolverHook::Jsonpath => hook_jsonpath(scope, name, args, arg_names, star, agg, params),
        // The enum support functions (enum.md §6): anyenum slots, the argument supplying only its
        // enum type.
        ResolverHook::EnumSupport => no_named_no_star(name, arg_names, star)
            .and_then(|()| resolve_enum_func(scope, name, args, agg, params)),
        // The array <-> text conversions (array-functions.md §15): array_to_string's anyarray slot
        // binds no result type and string_to_array's text[] result is not scalar.
        ResolverHook::ArrayText => no_named_no_star(name, arg_names, star)
            .and_then(|()| resolve_array_text_func(scope, name, args, agg, params)),
        // The polymorphic array functions (array-functions.md §2), whose anyarray / anyelement
        // slots need §2's unification.
        ResolverHook::Array => no_named_no_star(name, arg_names, star)
            .and_then(|()| resolve_array_func(scope, name, args, agg, params)),
        // The polymorphic range functions (range-functions.md §1, §4).
        ResolverHook::Range => no_named_no_star(name, arg_names, star)
            .and_then(|()| resolve_range_func(scope, name, args, agg, params)),
        // A range constructor (range-functions.md §2): a call whose name is a range type's name or
        // alias, with a concrete range result and its bounds coerced to the element.
        ResolverHook::RangeConstructor => no_named_no_star(name, arg_names, star)
            .and_then(|()| resolve_range_ctor(scope, name, args, agg, params)),
        // The regex scalar functions (regex.md §8, §8b), which run on the RegexFunc node.
        ResolverHook::Regexp => no_named_no_star(name, arg_names, star)
            .and_then(|()| resolve_regex_func(scope, name, args, agg, params)),
        // `div(a, b)`, the truncated (toward zero) integer quotient of two numerics at scale 0
        // (PostgreSQL's div(numeric, numeric)). Two arguments only.
        ResolverHook::Div => {
            if args.len() != 2 {
                return None;
            }
            no_named_no_star(name, arg_names, star)
                .and_then(|()| resolve_div(scope, args, agg, params))
        }
        // `gcd(a, b)` / `lcm(a, b)` with the integer promotion the arithmetic operators do (an
        // integer pair → the promoted integer, a decimal operand → numeric). Two arguments only.
        ResolverHook::GcdLcm => {
            if args.len() != 2 {
                return None;
            }
            no_named_no_star(name, arg_names, star)
                .and_then(|()| resolve_gcd_lcm(scope, name, args, agg, params))
        }
        // Both width_bucket forms: `width_bucket(op, low, high, count)` and `width_bucket(operand,
        // thresholds)`, the array-threshold form (array-functions.md §14). Any other arity is
        // declined.
        ResolverHook::WidthBucket => match args.len() {
            4 => no_named_no_star(name, arg_names, star)
                .and_then(|()| resolve_width_bucket(scope, args, agg, params)),
            2 => no_named_no_star(name, arg_names, star)
                .and_then(|()| resolve_width_bucket_array(scope, &args[0], &args[1], agg, params)),
            _ => return None,
        },
        // `mod(a, b)`, the function spelling of the `%` operator, through the same arithmetic
        // machinery so mod() and % are observably identical (promotion, the integer / decimal /
        // float kernels, 22012 / 22003). Two arguments only.
        ResolverHook::Mod => {
            if args.len() != 2 {
                return None;
            }
            no_named_no_star(name, arg_names, star).and_then(|()| {
                resolve_binary(scope, BinaryOp::Mod, &args[0], &args[1], agg, params)
            })
        }
        ResolverHook::JsonToRecord
        | ResolverHook::JsonPopulate
        | ResolverHook::Unnest
        | ResolverHook::GenerateSeries
        | ResolverHook::RegexpSet
        | ResolverHook::JsonEach
        | ResolverHook::JsonElements
        | ResolverHook::JsonpathSet => unreachable!("BUG: no scalar resolver hook {hook:?}"),
    })
}

/// jsonb_set / jsonb_set_lax / jsonb_insert (json-sql-functions.md §2): a jsonb target, a text[]
/// path (a bare `'{a,b}'` literal adapts, like `#>`), a jsonb new value, an optional boolean flag
/// and (jsonb_set_lax) an optional null_value_treatment text, with PostgreSQL's parameter names, so
/// named notation works.
fn hook_jsonb_set(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    star: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    if star {
        return Err(star_argument());
    }
    let mode = if name == "jsonb_insert" {
        json::PathSetMode::Insert
    } else {
        json::PathSetMode::Set
    };
    let lax = name == "jsonb_set_lax";
    resolve_jsonb_set_insert(scope, name, mode, lax, args, arg_names, agg, params)
}

/// The JSON-image functions (json-sql-functions.md §2.2), which carry their argument's static type to
/// evaluation (a composite's field names key its members): row_to_json takes any composite;
/// `JSON_SCALAR(expr)` is PostgreSQL's JSCTOR_JSON_SCALAR, the same conversion as to_json.
fn hook_json_image(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    star: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    no_named_no_star(name, arg_names, star)?;
    let func = match name {
        "to_json" => JsonImageFunc::ToJson,
        "to_jsonb" => JsonImageFunc::ToJsonb,
        "array_to_json" => JsonImageFunc::ArrayToJson,
        "row_to_json" => JsonImageFunc::RowToJson,
        "json_scalar" => JsonImageFunc::JsonScalar,
        _ => unreachable!("BUG: resolve_json_image registered for {name}"),
    };
    resolve_json_image(scope, func, args, agg, params)
}

/// The scalar jsonpath query functions (jsonpath.md §5): `(target jsonb, path jsonpath [, vars jsonb
/// [, silent boolean]])` and their `_tz` forms.
fn hook_jsonpath(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    star: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    if star {
        return Err(star_argument());
    }
    let base = name.strip_suffix("_tz").unwrap_or(name);
    let kind = match base {
        "jsonb_path_exists" => JsonPathFnKind::Exists,
        "jsonb_path_query_first" => JsonPathFnKind::QueryFirst,
        "jsonb_path_match" => JsonPathFnKind::Match,
        "jsonb_path_query_array" => JsonPathFnKind::QueryArray,
        _ => unreachable!("BUG: resolve_jsonpath registered for {name}"),
    };
    let tz = base.len() != name.len();
    resolve_jsonpath_fn(scope, name, kind, tz, args, arg_names, agg, params)
}

// --- the set-returning hooks ------------------------------------------------------------------

/// The 42601 for a column-definition list on a function that does not return record (PostgreSQL's
/// rule).
pub(crate) fn no_column_definitions(
    name: &str,
    column_defs: Option<&[TypeFieldDef]>,
) -> Result<()> {
    if column_defs.is_some() {
        return Err(EngineError::new(
            SqlState::SyntaxError,
            format!(
                "a column definition list is only allowed for a record-returning function, not {name}"
            ),
        ));
    }
    Ok(())
}

/// The set hooks' common prologue: named notation is 42883, then a column-definition list 42601.
pub(crate) fn no_named_no_column_definitions(
    name: &str,
    arg_names: Option<&[Option<String>]>,
    column_defs: Option<&[TypeFieldDef]>,
) -> Result<()> {
    reject_named(name, arg_names)?;
    no_column_definitions(name, column_defs)
}

impl Engine {
    /// Run FROM hook `hook` over a set-returning call of `name` (several functions share a hook):
    /// its synthetic relation, resolved arguments and generator. `arg_scope` is the arguments'
    /// scope.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn run_set_hook<'a>(
        &'a self,
        hook: ResolverHook,
        name: &str,
        args: &[Expr],
        arg_names: Option<&[Option<String>]>,
        alias: Option<&str>,
        column_defs: Option<&[TypeFieldDef]>,
        arg_scope: &Scope<'a>,
        ptypes: &mut ParamTypes,
    ) -> Result<(Box<Table>, Vec<RExpr>, SrfKind)> {
        match hook {
            // The record-returning json[b]_to_record → one record row and json[b]_to_recordset →
            // SETOF record (json-table.md §2), whose column shape is the column-definition list
            // `AS t(col type, …)`.
            ResolverHook::JsonToRecord => {
                reject_named(name, arg_names)?;
                let jsonb = name.starts_with("jsonb");
                let set = name.ends_with("set");
                self.resolve_json_record(
                    name,
                    jsonb,
                    set,
                    args,
                    alias,
                    column_defs,
                    arg_scope,
                    ptypes,
                )
            }
            // json[b]_populate_record(set) (json-table.md §2): like json[b]_to_record(set) but the
            // column shape is the composite type of the (typically NULL) first argument, so a
            // column-definition list is 42601.
            ResolverHook::JsonPopulate => {
                no_named_no_column_definitions(name, arg_names, column_defs)?;
                let jsonb = name.starts_with("jsonb");
                let set = name.ends_with("set");
                self.resolve_json_populate(name, jsonb, set, args, alias, arg_scope, ptypes)
            }
            // unnest takes a column-definition list exactly when its array's element is an
            // anonymous record (composite.md §13), so it resolves its argument before that check.
            ResolverHook::Unnest => {
                reject_named(name, arg_names)?;
                self.resolve_unnest(args, alias, column_defs, arg_scope, ptypes)
            }
            // generate_series (functions.md §10).
            ResolverHook::GenerateSeries => {
                no_named_no_column_definitions(name, arg_names, column_defs)?;
                self.resolve_generate_series(args, alias, arg_scope, ptypes)
            }
            // regexp_matches and regexp_split_to_table (regex.md §8c).
            ResolverHook::RegexpSet => {
                no_named_no_column_definitions(name, arg_names, column_defs)?;
                self.resolve_regex_srf(name, args, alias, arg_scope, ptypes)
            }
            // The json / jsonb two-column set-returning functions (json-sql-functions.md §3):
            // json[b]_each → (key text, value json[b]), json[b]_each_text → (key text, value text).
            // The json variants return each member's verbatim sub-text (json.md §4).
            ResolverHook::JsonEach => {
                no_named_no_column_definitions(name, arg_names, column_defs)?;
                let (kind, col_ty, jsonb) = match name {
                    "jsonb_each" => (SrfKind::JsonbEach, ScalarType::Jsonb, true),
                    "jsonb_each_text" => (SrfKind::JsonbEachText, ScalarType::Text, true),
                    "json_each" => (SrfKind::JsonEach, ScalarType::Json, false),
                    "json_each_text" => (SrfKind::JsonEachText, ScalarType::Text, false),
                    _ => unreachable!("BUG: resolve_json_each registered for {name}"),
                };
                self.resolve_json_each(
                    name,
                    kind,
                    Type::Scalar(col_ty),
                    jsonb,
                    args,
                    alias,
                    arg_scope,
                    ptypes,
                )
            }
            // The json / jsonb single-column set-returning functions (json-sql-functions.md §3). The
            // json array_elements variants return each element's verbatim sub-text (json.md §4).
            ResolverHook::JsonElements => {
                no_named_no_column_definitions(name, arg_names, column_defs)?;
                let (kind, col_ty, jsonb) = match name {
                    "jsonb_array_elements" => {
                        (SrfKind::JsonbArrayElements, ScalarType::Jsonb, true)
                    }
                    "jsonb_array_elements_text" => {
                        (SrfKind::JsonbArrayElementsText, ScalarType::Text, true)
                    }
                    "jsonb_object_keys" => (SrfKind::JsonbObjectKeys, ScalarType::Text, true),
                    "json_object_keys" => (SrfKind::JsonObjectKeys, ScalarType::Text, false),
                    "json_array_elements" => (SrfKind::JsonArrayElements, ScalarType::Json, false),
                    "json_array_elements_text" => {
                        (SrfKind::JsonArrayElementsText, ScalarType::Text, false)
                    }
                    _ => unreachable!("BUG: resolve_json_elements registered for {name}"),
                };
                self.resolve_json_srf(
                    name,
                    kind,
                    Type::Scalar(col_ty),
                    jsonb,
                    args,
                    alias,
                    arg_scope,
                    ptypes,
                )
            }
            // jsonb_path_query(target jsonb, path jsonpath [, vars jsonb [, silent boolean]])
            // (jsonpath.md §5.2): one jsonb row per item of the path's evaluation sequence over the
            // context document, a bare string literal adapting (the context to jsonb, the path to a
            // compiled jsonpath). Its parameters are PostgreSQL's names, so named notation works.
            // jsonb_path_query_tz is PostgreSQL's stable twin (jsonpath.md §5.1); it reads no time
            // zone, since jed has no datetime items (§3.1).
            ResolverHook::JsonpathSet => {
                no_column_definitions(name, column_defs)?;
                let rargs = resolve_jsonpath_args(
                    arg_scope,
                    name,
                    args,
                    arg_names,
                    &mut AggCtx::Forbidden,
                    ptypes,
                )?;
                if name == "jsonb_path_query_tz" {
                    ptypes.nonimmutable = true;
                }
                let table = self.srf_table(name, alias, Type::Scalar(ScalarType::Jsonb));
                Ok((table, rargs, SrfKind::JsonbPathQuery))
            }
            _ => unreachable!("BUG: no FROM resolver hook {hook:?}"),
        }
    }
}
