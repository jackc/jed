//! Binding a host registration that names an engine kernel (spec/design/builtin-registration.md §2,
//! §3.2 item 5, D3; extensibility.md §4.2.5) to the built-in node that runs the kernel. The catalog
//! and the registration check are crate::engine_kernel's; the binding of each kernel name to its
//! built-in node kind and evaluation arm is this file's.
//!
//! A registration naming a kernel resolves to the built-in's own node (`RExpr::Arith` for
//! `int64_add`, `RExpr::Casing` for `text_lower`, …), so it is evaluated, charged, folded, planned
//! and estimated exactly as the built-in call is: it pays no callback path. What the registration
//! adds rides on the node's `kreg`: its identity (a persisted expression's dependency, EXPLAIN's
//! label) and a host result type (an integer kernel over a host type of its class). Its facts are
//! the kernel's, so the built-in node's own facts are the registration's (builtin-registration.md
//! D12).

use super::*;
use crate::extension::ExtensionRegistry;
use crate::kernels_gen::EngineKernelRow;
use std::sync::OnceLock;

/// What a host registration naming an engine kernel adds to the built-in node it binds to (the
/// node's `kreg`).
#[derive(Clone, Debug)]
pub(crate) struct KernelBinding {
    /// The host function's id in the frozen registry: a persisted expression records it as a
    /// dependency, and the index, CHECK and generation-expression rules read its declarations.
    pub(crate) func: usize,
    /// The call's spelling — the function name or an operator's symbol — which EXPLAIN
    /// renders as it renders a callback's call.
    pub(crate) label: String,
    pub(crate) role: HostCallRole,
    /// The declared result type when it is a host type: the node computes at the class's carrier
    /// and binds the value to it, with the type's own out-of-range error.
    pub(crate) host_result: Option<HostEntry>,
    /// Whether this registration is a SQL function definition (executor/funcdef.rs).
    pub(crate) def: bool,
}

/// The built-in node shape a kernel binds to.
#[derive(Clone, Copy)]
pub(crate) enum Binder {
    /// An integer operator at the class carrier.
    Arith(ArithOp),
    /// Integer negation at the class carrier.
    Neg,
    /// A scalar function evaluated by one `RExpr::ScalarFunc` arm; `Some(t)` its fixed result type,
    /// `None` the call's (a registration's class carrier, a catalog row's result type).
    Scalar(ScalarFunc, Option<ScalarType>),
    /// `upper` (`true`) or `lower`.
    Casing(bool),
    /// An integer conversion (`int16_to_int32` …): a cast node at the target class's carrier, whose
    /// kernel binding makes it a lane-value conversion ([`eval_kernel_int_convert`]).
    IntConvert,
    /// A regular-expression substring kernel, on the `RExpr::RegexFunc` node, which owns the
    /// pattern's precompilation and the regex cost units (regex.md §8d, §8f.3). Bound only by its
    /// catalog rows: no registration may name it (kernels.toml `host = false`).
    Regex(RegexFunc),
    // The binders below are the catalog operator rows' (builtin-registration.md §7 step 6c item 1
    // (b)), each the node its operator has always built; none is offered to a registration.
    /// A comparison (`<family>_eq` …): `RExpr::Compare`, whose collation is the call's.
    Compare(CmpOp),
    /// `IS DISTINCT FROM` (`false`) or `IS NOT DISTINCT FROM` (`true`): `RExpr::Distinct`.
    Distinct(bool),
    /// `AND`.
    And,
    /// `OR`.
    Or,
    /// `NOT`.
    Not,
    /// `IS NULL` (`false`) or `IS NOT NULL` (`true`).
    IsNull(bool),
    /// `LIKE` (`false`) or `ILIKE` (`true`); `NOT LIKE` negates the bound node.
    Like(bool),
    /// `~` (`false`) or `~*` (`true`), on the `RExpr::Regex` node, which precompiles a constant
    /// pattern ([`regex_match_node`]); `!~` negates the bound node.
    RegexMatch(bool),
    /// An array operator (`||`'s array rows, `@>`, `<@`, `&&`): `RExpr::ArrayFunc`.
    ArrayOp(ArrayFunc),
    /// A range containment or positional operator: `RExpr::RangeOp` over the call's range element.
    RangeOp(RangeOp),
    /// A range set operator (`+ - *` over ranges): `RExpr::RangeSetOp`.
    RangeSetOp(RangeSetOp),
    // The binders below are the kernels of the function rows whose resolver hooks retired
    // (builtin-registration.md §7 step 6c item 4), each the node its hook built; bound only by the
    // reserved registrations of their rows (a polymorphic slot or a container result, which no host
    // registration takes).
    /// A range accessor (`lower(anyrange)`, `isempty`, …): `RExpr::RangeFunc`.
    RangeFunc(RangeFunc),
    /// An enum support function: `RExpr::EnumFunc` at the call's bound enum (enum.md §6).
    EnumFn(EnumFunc),
    /// An array function's call (`array_length(xs, 1)`): `RExpr::ArrayFunc` over every argument,
    /// an immutable call when the kernel is.
    ArrayCall(ArrayFunc),
    /// A `regexp_*` function: `RExpr::RegexFunc`, its flags at the argument given (none: no flags
    /// argument); a constant pattern compiles once at resolve (regex.md §5).
    RegexFn(RegexFunc, Option<usize>),
    /// A VARIADIC `"any"` function (concat, concat_ws, format, num_nulls, num_nonnulls;
    /// array-functions.md §12): `RExpr::Variadic` over the fixed arguments and then each spread
    /// argument, or the array the VARIADIC keyword passed.
    Variadic(VariadicFunc),
    /// `jsonb_set` / `jsonb_set_lax` (`true`) / `jsonb_insert`: `RExpr::JsonSetInsert` over the
    /// declared parameters, the defaults filled (json-sql-functions.md §2).
    JsonSet(json::PathSetMode, bool),
    /// `json_object` (`true`) / `jsonb_object`: `RExpr::JsonObjectFromArrays`.
    JsonObject(bool),
    /// A scalar jsonpath query function (jsonpath.md §5): `RExpr::JsonPathFn` over target, path,
    /// vars and silent, `true` its `_tz` form.
    JsonPathFn(JsonPathFnKind, bool),
    /// A range constructor of the range type named (range-functions.md §2): `RExpr::RangeCtor` over
    /// its element, which coerces each bound assignment-style and parses the flags.
    RangeCtor(&'static str),
}

/// Every kernel of kernels.toml, bound by name. A test checks the two agree. The entries after
/// `text_substr` are the kernels of the catalog's scalar function rows (kernels.toml's row kernels,
/// builtin-registration.md §7 step 6c item 1 (a)), each evaluated by one `RExpr::ScalarFunc` arm
/// at the call's result type, but for the two regular-expression substrings.
const ENGINE_KERNEL_BINDERS: &[(&str, Binder)] = &[
    ("int16_add", Binder::Arith(ArithOp::Add)),
    ("int16_sub", Binder::Arith(ArithOp::Sub)),
    ("int16_mul", Binder::Arith(ArithOp::Mul)),
    ("int16_div", Binder::Arith(ArithOp::Div)),
    ("int16_mod", Binder::Arith(ArithOp::Mod)),
    ("int16_neg", Binder::Neg),
    ("int16_abs", Binder::Scalar(ScalarFunc::Abs, None)),
    (
        "int16_and",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::And), None),
    ),
    (
        "int16_or",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::Or), None),
    ),
    (
        "int16_xor",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::Xor), None),
    ),
    (
        "int16_not",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::Not), None),
    ),
    (
        "int16_shl",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::Shl), None),
    ),
    (
        "int16_shr",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::Shr), None),
    ),
    (
        "int32_and",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::And), None),
    ),
    (
        "int32_or",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::Or), None),
    ),
    (
        "int32_xor",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::Xor), None),
    ),
    (
        "int32_not",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::Not), None),
    ),
    (
        "int32_shl",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::Shl), None),
    ),
    (
        "int32_shr",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::Shr), None),
    ),
    (
        "int64_and",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::And), None),
    ),
    (
        "int64_or",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::Or), None),
    ),
    (
        "int64_xor",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::Xor), None),
    ),
    (
        "int64_not",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::Not), None),
    ),
    (
        "int64_shl",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::Shl), None),
    ),
    (
        "int64_shr",
        Binder::Scalar(ScalarFunc::Bitwise(BitwiseOp::Shr), None),
    ),
    ("int16_to_int32", Binder::IntConvert),
    ("int16_to_int64", Binder::IntConvert),
    ("int32_add", Binder::Arith(ArithOp::Add)),
    ("int32_sub", Binder::Arith(ArithOp::Sub)),
    ("int32_mul", Binder::Arith(ArithOp::Mul)),
    ("int32_div", Binder::Arith(ArithOp::Div)),
    ("int32_mod", Binder::Arith(ArithOp::Mod)),
    ("int32_neg", Binder::Neg),
    ("int32_abs", Binder::Scalar(ScalarFunc::Abs, None)),
    ("int32_to_int16", Binder::IntConvert),
    ("int32_to_int64", Binder::IntConvert),
    ("int64_add", Binder::Arith(ArithOp::Add)),
    ("int64_sub", Binder::Arith(ArithOp::Sub)),
    ("int64_mul", Binder::Arith(ArithOp::Mul)),
    ("int64_div", Binder::Arith(ArithOp::Div)),
    ("int64_mod", Binder::Arith(ArithOp::Mod)),
    ("int64_neg", Binder::Neg),
    ("int64_abs", Binder::Scalar(ScalarFunc::Abs, None)),
    ("int64_to_int16", Binder::IntConvert),
    ("int64_to_int32", Binder::IntConvert),
    ("text_lower", Binder::Casing(false)),
    ("text_upper", Binder::Casing(true)),
    (
        "text_length",
        Binder::Scalar(ScalarFunc::Length, Some(ScalarType::Int32)),
    ),
    (
        "text_concat",
        Binder::Scalar(ScalarFunc::TextConcat, Some(ScalarType::Text)),
    ),
    (
        "text_btrim",
        Binder::Scalar(ScalarFunc::Btrim, Some(ScalarType::Text)),
    ),
    (
        "text_ltrim",
        Binder::Scalar(ScalarFunc::Ltrim, Some(ScalarType::Text)),
    ),
    (
        "text_rtrim",
        Binder::Scalar(ScalarFunc::Rtrim, Some(ScalarType::Text)),
    ),
    (
        "text_substr",
        Binder::Scalar(ScalarFunc::Substr, Some(ScalarType::Text)),
    ),
    ("text_substring_regex", Binder::Regex(RegexFunc::Substring)),
    (
        "text_substring_similar",
        Binder::Regex(RegexFunc::SimilarSubstring),
    ),
    // The regexp_* functions (builtin-registration.md §7 step 6c item 4), one kernel per catalog
    // row.
    ("regexp_replace", Binder::RegexFn(RegexFunc::Replace, None)),
    (
        "regexp_replace_flags",
        Binder::RegexFn(RegexFunc::Replace, Some(3)),
    ),
    ("regexp_like", Binder::RegexFn(RegexFunc::Like, None)),
    (
        "regexp_like_flags",
        Binder::RegexFn(RegexFunc::Like, Some(2)),
    ),
    ("regexp_count", Binder::RegexFn(RegexFunc::Count, None)),
    (
        "regexp_count_start",
        Binder::RegexFn(RegexFunc::Count, None),
    ),
    (
        "regexp_count_flags",
        Binder::RegexFn(RegexFunc::Count, Some(3)),
    ),
    ("regexp_substr", Binder::RegexFn(RegexFunc::Substr, None)),
    (
        "regexp_substr_start",
        Binder::RegexFn(RegexFunc::Substr, None),
    ),
    ("regexp_substr_n", Binder::RegexFn(RegexFunc::Substr, None)),
    (
        "regexp_substr_flags",
        Binder::RegexFn(RegexFunc::Substr, Some(4)),
    ),
    (
        "regexp_substr_subexpr",
        Binder::RegexFn(RegexFunc::Substr, Some(4)),
    ),
    ("regexp_instr", Binder::RegexFn(RegexFunc::Instr, None)),
    (
        "regexp_instr_start",
        Binder::RegexFn(RegexFunc::Instr, None),
    ),
    ("regexp_instr_n", Binder::RegexFn(RegexFunc::Instr, None)),
    (
        "regexp_instr_endoption",
        Binder::RegexFn(RegexFunc::Instr, None),
    ),
    (
        "regexp_instr_flags",
        Binder::RegexFn(RegexFunc::Instr, Some(5)),
    ),
    (
        "regexp_instr_subexpr",
        Binder::RegexFn(RegexFunc::Instr, Some(5)),
    ),
    ("regexp_match", Binder::RegexFn(RegexFunc::Match, None)),
    (
        "regexp_match_flags",
        Binder::RegexFn(RegexFunc::Match, Some(2)),
    ),
    (
        "regexp_split_to_array",
        Binder::RegexFn(RegexFunc::SplitToArray, None),
    ),
    (
        "regexp_split_to_array_flags",
        Binder::RegexFn(RegexFunc::SplitToArray, Some(2)),
    ),
    // The VARIADIC "any" functions, the json functions with a text[] slot or defaults, the scalar
    // jsonpath functions and the range constructors (§7 step 6c item 4).
    ("any_concat", Binder::Variadic(VariadicFunc::Concat)),
    ("any_concat_ws", Binder::Variadic(VariadicFunc::ConcatWs)),
    ("any_format", Binder::Variadic(VariadicFunc::Format)),
    ("text_format", Binder::Variadic(VariadicFunc::Format)),
    ("any_num_nulls", Binder::Variadic(VariadicFunc::NumNulls)),
    (
        "any_num_nonnulls",
        Binder::Variadic(VariadicFunc::NumNonnulls),
    ),
    ("jsonb_set", Binder::JsonSet(json::PathSetMode::Set, false)),
    (
        "jsonb_set_lax",
        Binder::JsonSet(json::PathSetMode::Set, true),
    ),
    (
        "jsonb_insert",
        Binder::JsonSet(json::PathSetMode::Insert, false),
    ),
    ("json_object", Binder::JsonObject(true)),
    ("json_object_pairs", Binder::JsonObject(true)),
    ("jsonb_object", Binder::JsonObject(false)),
    ("jsonb_object_pairs", Binder::JsonObject(false)),
    (
        "jsonb_path_exists",
        Binder::JsonPathFn(JsonPathFnKind::Exists, false),
    ),
    (
        "jsonb_path_exists_tz",
        Binder::JsonPathFn(JsonPathFnKind::Exists, true),
    ),
    (
        "jsonb_path_match",
        Binder::JsonPathFn(JsonPathFnKind::Match, false),
    ),
    (
        "jsonb_path_match_tz",
        Binder::JsonPathFn(JsonPathFnKind::Match, true),
    ),
    (
        "jsonb_path_query_array",
        Binder::JsonPathFn(JsonPathFnKind::QueryArray, false),
    ),
    (
        "jsonb_path_query_array_tz",
        Binder::JsonPathFn(JsonPathFnKind::QueryArray, true),
    ),
    (
        "jsonb_path_query_first",
        Binder::JsonPathFn(JsonPathFnKind::QueryFirst, false),
    ),
    (
        "jsonb_path_query_first_tz",
        Binder::JsonPathFn(JsonPathFnKind::QueryFirst, true),
    ),
    ("i32range_ctor", Binder::RangeCtor("i32range")),
    ("i32range_ctor_flags", Binder::RangeCtor("i32range")),
    ("i64range_ctor", Binder::RangeCtor("i64range")),
    ("i64range_ctor_flags", Binder::RangeCtor("i64range")),
    ("numrange_ctor", Binder::RangeCtor("numrange")),
    ("numrange_ctor_flags", Binder::RangeCtor("numrange")),
    ("tsrange_ctor", Binder::RangeCtor("tsrange")),
    ("tsrange_ctor_flags", Binder::RangeCtor("tsrange")),
    ("tstzrange_ctor", Binder::RangeCtor("tstzrange")),
    ("tstzrange_ctor_flags", Binder::RangeCtor("tstzrange")),
    ("daterange_ctor", Binder::RangeCtor("daterange")),
    ("daterange_ctor_flags", Binder::RangeCtor("daterange")),
    ("decimal_abs", Binder::Scalar(ScalarFunc::Abs, None)),
    ("decimal_round", Binder::Scalar(ScalarFunc::Round, None)),
    ("decimal_round_to", Binder::Scalar(ScalarFunc::Round, None)),
    ("decimal_ceil", Binder::Scalar(ScalarFunc::Ceil, None)),
    ("decimal_floor", Binder::Scalar(ScalarFunc::Floor, None)),
    ("decimal_trunc", Binder::Scalar(ScalarFunc::Trunc, None)),
    ("decimal_trunc_to", Binder::Scalar(ScalarFunc::Trunc, None)),
    ("decimal_sqrt", Binder::Scalar(ScalarFunc::Sqrt, None)),
    ("decimal_exp", Binder::Scalar(ScalarFunc::Exp, None)),
    ("decimal_ln", Binder::Scalar(ScalarFunc::Ln, None)),
    ("decimal_log", Binder::Scalar(ScalarFunc::Log, None)),
    ("decimal_log10", Binder::Scalar(ScalarFunc::Log10, None)),
    ("decimal_log_base", Binder::Scalar(ScalarFunc::Log, None)),
    ("decimal_power", Binder::Scalar(ScalarFunc::Pow, None)),
    ("decimal_sign", Binder::Scalar(ScalarFunc::Sign, None)),
    ("decimal_scale", Binder::Scalar(ScalarFunc::Scale, None)),
    (
        "decimal_min_scale",
        Binder::Scalar(ScalarFunc::MinScale, None),
    ),
    (
        "decimal_trim_scale",
        Binder::Scalar(ScalarFunc::TrimScale, None),
    ),
    (
        "integer_factorial",
        Binder::Scalar(ScalarFunc::Factorial, None),
    ),
    // div (builtin-registration.md §7 step 6c item 4): an integer argument converts inside the arm.
    (
        "decimal_div_trunc",
        Binder::Scalar(ScalarFunc::Div, Some(ScalarType::Decimal)),
    ),
    // make_date / make_time / make_timestamp (§7 step 6c item 4).
    ("make_date", Binder::Scalar(ScalarFunc::MakeDate, None)),
    ("make_time", Binder::Scalar(ScalarFunc::MakeTime, None)),
    (
        "make_timestamp",
        Binder::Scalar(ScalarFunc::MakeTimestamp, None),
    ),
    // The range accessors (§7 step 6c item 4).
    ("range_lower", Binder::RangeFunc(RangeFunc::Lower)),
    ("range_upper", Binder::RangeFunc(RangeFunc::Upper)),
    ("range_isempty", Binder::RangeFunc(RangeFunc::IsEmpty)),
    ("range_lower_inc", Binder::RangeFunc(RangeFunc::LowerInc)),
    ("range_upper_inc", Binder::RangeFunc(RangeFunc::UpperInc)),
    ("range_lower_inf", Binder::RangeFunc(RangeFunc::LowerInf)),
    ("range_upper_inf", Binder::RangeFunc(RangeFunc::UpperInf)),
    ("range_merge", Binder::RangeSetOp(RangeSetOp::Merge)),
    // The enum support functions (enum.md §6), at the call's bound enum.
    ("enum_first_label", Binder::EnumFn(EnumFunc::First)),
    ("enum_last_label", Binder::EnumFn(EnumFunc::Last)),
    ("enum_range_all", Binder::EnumFn(EnumFunc::Range)),
    ("enum_range_between", Binder::EnumFn(EnumFunc::RangeBetween)),
    // The array functions (array-functions.md), each the node of its function.
    ("array_ndims", Binder::ArrayCall(ArrayFunc::ArrayNdims)),
    ("array_length", Binder::ArrayCall(ArrayFunc::ArrayLength)),
    ("array_lower", Binder::ArrayCall(ArrayFunc::ArrayLower)),
    ("array_upper", Binder::ArrayCall(ArrayFunc::ArrayUpper)),
    (
        "array_cardinality",
        Binder::ArrayCall(ArrayFunc::Cardinality),
    ),
    ("array_dims", Binder::ArrayCall(ArrayFunc::ArrayDims)),
    ("array_remove", Binder::ArrayCall(ArrayFunc::ArrayRemove)),
    ("array_replace", Binder::ArrayCall(ArrayFunc::ArrayReplace)),
    (
        "array_position",
        Binder::ArrayCall(ArrayFunc::ArrayPosition),
    ),
    (
        "array_position_from",
        Binder::ArrayCall(ArrayFunc::ArrayPosition),
    ),
    (
        "array_positions",
        Binder::ArrayCall(ArrayFunc::ArrayPositions),
    ),
    (
        "array_to_string",
        Binder::ArrayCall(ArrayFunc::ArrayToString),
    ),
    (
        "array_to_string_null",
        Binder::ArrayCall(ArrayFunc::ArrayToString),
    ),
    (
        "string_to_array",
        Binder::ArrayCall(ArrayFunc::StringToArray),
    ),
    (
        "string_to_array_null",
        Binder::ArrayCall(ArrayFunc::StringToArray),
    ),
    ("float_abs", Binder::Scalar(ScalarFunc::Abs, None)),
    ("float_ceil", Binder::Scalar(ScalarFunc::Ceil, None)),
    ("float_floor", Binder::Scalar(ScalarFunc::Floor, None)),
    ("float_trunc", Binder::Scalar(ScalarFunc::Trunc, None)),
    ("float_round", Binder::Scalar(ScalarFunc::Round, None)),
    ("float_round_to", Binder::Scalar(ScalarFunc::Round, None)),
    ("float_sqrt", Binder::Scalar(ScalarFunc::Sqrt, None)),
    ("float_exp", Binder::Scalar(ScalarFunc::Exp, None)),
    ("float_ln", Binder::Scalar(ScalarFunc::Ln, None)),
    ("float_log10", Binder::Scalar(ScalarFunc::Log10, None)),
    ("float_sin", Binder::Scalar(ScalarFunc::Sin, None)),
    ("float_cos", Binder::Scalar(ScalarFunc::Cos, None)),
    ("float_tan", Binder::Scalar(ScalarFunc::Tan, None)),
    ("float_cbrt", Binder::Scalar(ScalarFunc::Cbrt, None)),
    ("float_radians", Binder::Scalar(ScalarFunc::Radians, None)),
    ("float_degrees", Binder::Scalar(ScalarFunc::Degrees, None)),
    ("float_asin", Binder::Scalar(ScalarFunc::Asin, None)),
    ("float_acos", Binder::Scalar(ScalarFunc::Acos, None)),
    ("float_atan", Binder::Scalar(ScalarFunc::Atan, None)),
    ("float_cot", Binder::Scalar(ScalarFunc::Cot, None)),
    ("float_sinh", Binder::Scalar(ScalarFunc::Sinh, None)),
    ("float_cosh", Binder::Scalar(ScalarFunc::Cosh, None)),
    ("float_tanh", Binder::Scalar(ScalarFunc::Tanh, None)),
    ("float_asinh", Binder::Scalar(ScalarFunc::Asinh, None)),
    ("float_acosh", Binder::Scalar(ScalarFunc::Acosh, None)),
    ("float_atanh", Binder::Scalar(ScalarFunc::Atanh, None)),
    ("float_sign", Binder::Scalar(ScalarFunc::Sign, None)),
    ("float_power", Binder::Scalar(ScalarFunc::Pow, None)),
    ("float_atan2", Binder::Scalar(ScalarFunc::Atan2, None)),
    ("float_pi", Binder::Scalar(ScalarFunc::Pi, None)),
    (
        "interval_justify_hours",
        Binder::Scalar(ScalarFunc::JustifyHours, None),
    ),
    (
        "interval_justify_days",
        Binder::Scalar(ScalarFunc::JustifyDays, None),
    ),
    (
        "interval_justify",
        Binder::Scalar(ScalarFunc::JustifyInterval, None),
    ),
    ("timestamp_age", Binder::Scalar(ScalarFunc::Age, None)),
    ("timestamptz_age", Binder::Scalar(ScalarFunc::Age, None)),
    ("timestamp_age_today", Binder::Scalar(ScalarFunc::Age, None)),
    (
        "timestamptz_age_today",
        Binder::Scalar(ScalarFunc::Age, None),
    ),
    (
        "date_current",
        Binder::Scalar(ScalarFunc::CurrentDate, None),
    ),
    ("time_local", Binder::Scalar(ScalarFunc::LocalTime, None)),
    (
        "timestamp_local",
        Binder::Scalar(ScalarFunc::LocalTimestamp, None),
    ),
    ("timestamptz_now", Binder::Scalar(ScalarFunc::Now, None)),
    (
        "timestamptz_clock",
        Binder::Scalar(ScalarFunc::ClockTimestamp, None),
    ),
    ("date_part", Binder::Scalar(ScalarFunc::DatePart, None)),
    ("timestamp_part", Binder::Scalar(ScalarFunc::DatePart, None)),
    (
        "timestamptz_part",
        Binder::Scalar(ScalarFunc::DatePart, None),
    ),
    ("interval_part", Binder::Scalar(ScalarFunc::DatePart, None)),
    ("time_part", Binder::Scalar(ScalarFunc::DatePart, None)),
    (
        "timestamp_to_char",
        Binder::Scalar(ScalarFunc::ToChar, None),
    ),
    (
        "timestamptz_to_char",
        Binder::Scalar(ScalarFunc::ToChar, None),
    ),
    ("interval_to_char", Binder::Scalar(ScalarFunc::ToChar, None)),
    ("int32_to_char", Binder::Scalar(ScalarFunc::ToChar, None)),
    (
        "int64_to_char",
        Binder::Scalar(ScalarFunc::ToCharInt8, None),
    ),
    ("decimal_to_char", Binder::Scalar(ScalarFunc::ToChar, None)),
    ("float32_to_char", Binder::Scalar(ScalarFunc::ToChar, None)),
    ("float64_to_char", Binder::Scalar(ScalarFunc::ToChar, None)),
    (
        "text_to_timestamp",
        Binder::Scalar(ScalarFunc::ToTimestamp, None),
    ),
    ("text_to_date", Binder::Scalar(ScalarFunc::ToDate, None)),
    ("text_to_number", Binder::Scalar(ScalarFunc::ToNumber, None)),
    (
        "float_to_timestamp",
        Binder::Scalar(ScalarFunc::ToTimestamp, None),
    ),
    (
        "uuid_extract_version",
        Binder::Scalar(ScalarFunc::UuidExtractVersion, None),
    ),
    (
        "uuid_extract_timestamp",
        Binder::Scalar(ScalarFunc::UuidExtractTimestamp, None),
    ),
    ("uuid_v4", Binder::Scalar(ScalarFunc::Uuidv4, None)),
    ("uuid_v7", Binder::Scalar(ScalarFunc::Uuidv7, None)),
    ("uuid_v7_shifted", Binder::Scalar(ScalarFunc::Uuidv7, None)),
    (
        "sequence_nextval",
        Binder::Scalar(ScalarFunc::Nextval, None),
    ),
    (
        "sequence_currval",
        Binder::Scalar(ScalarFunc::Currval, None),
    ),
    ("sequence_setval", Binder::Scalar(ScalarFunc::Setval, None)),
    (
        "sequence_setval_called",
        Binder::Scalar(ScalarFunc::Setval, None),
    ),
    (
        "sequence_lastval",
        Binder::Scalar(ScalarFunc::Lastval, None),
    ),
    ("bytea_length", Binder::Scalar(ScalarFunc::Length, None)),
    ("bpchar_length", Binder::Scalar(ScalarFunc::Length, None)),
    (
        "text_octet_length",
        Binder::Scalar(ScalarFunc::OctetLength, None),
    ),
    (
        "bytea_octet_length",
        Binder::Scalar(ScalarFunc::OctetLength, None),
    ),
    (
        "bpchar_octet_length",
        Binder::Scalar(ScalarFunc::OctetLength, None),
    ),
    (
        "text_bit_length",
        Binder::Scalar(ScalarFunc::BitLength, None),
    ),
    (
        "bytea_bit_length",
        Binder::Scalar(ScalarFunc::BitLength, None),
    ),
    ("text_substr_from", Binder::Scalar(ScalarFunc::Substr, None)),
    (
        "bytea_substr_from",
        Binder::Scalar(ScalarFunc::Substr, None),
    ),
    ("bytea_substr", Binder::Scalar(ScalarFunc::Substr, None)),
    ("text_overlay", Binder::Scalar(ScalarFunc::Overlay, None)),
    (
        "text_overlay_for",
        Binder::Scalar(ScalarFunc::Overlay, None),
    ),
    ("bytea_overlay", Binder::Scalar(ScalarFunc::Overlay, None)),
    (
        "bytea_overlay_for",
        Binder::Scalar(ScalarFunc::Overlay, None),
    ),
    ("text_left", Binder::Scalar(ScalarFunc::Left, None)),
    ("text_right", Binder::Scalar(ScalarFunc::Right, None)),
    ("text_lpad", Binder::Scalar(ScalarFunc::Lpad, None)),
    ("text_lpad_fill", Binder::Scalar(ScalarFunc::Lpad, None)),
    ("text_rpad", Binder::Scalar(ScalarFunc::Rpad, None)),
    ("text_rpad_fill", Binder::Scalar(ScalarFunc::Rpad, None)),
    ("text_btrim_chars", Binder::Scalar(ScalarFunc::Btrim, None)),
    ("text_ltrim_chars", Binder::Scalar(ScalarFunc::Ltrim, None)),
    ("text_rtrim_chars", Binder::Scalar(ScalarFunc::Rtrim, None)),
    ("bytea_btrim", Binder::Scalar(ScalarFunc::Btrim, None)),
    ("bytea_ltrim", Binder::Scalar(ScalarFunc::Ltrim, None)),
    ("bytea_rtrim", Binder::Scalar(ScalarFunc::Rtrim, None)),
    ("text_replace", Binder::Scalar(ScalarFunc::Replace, None)),
    (
        "text_translate",
        Binder::Scalar(ScalarFunc::Translate, None),
    ),
    ("text_repeat", Binder::Scalar(ScalarFunc::Repeat, None)),
    ("text_reverse", Binder::Scalar(ScalarFunc::Reverse, None)),
    ("text_strpos", Binder::Scalar(ScalarFunc::Strpos, None)),
    ("bytea_position", Binder::Scalar(ScalarFunc::Strpos, None)),
    (
        "text_split_part",
        Binder::Scalar(ScalarFunc::SplitPart, None),
    ),
    (
        "text_starts_with",
        Binder::Scalar(ScalarFunc::StartsWith, None),
    ),
    ("text_ascii", Binder::Scalar(ScalarFunc::Ascii, None)),
    ("integer_chr", Binder::Scalar(ScalarFunc::Chr, None)),
    ("text_initcap", Binder::Scalar(ScalarFunc::Initcap, None)),
    ("integer_to_hex", Binder::Scalar(ScalarFunc::ToHex, None)),
    ("bytea_encode", Binder::Scalar(ScalarFunc::Encode, None)),
    ("text_decode", Binder::Scalar(ScalarFunc::Decode, None)),
    ("bytea_get_byte", Binder::Scalar(ScalarFunc::GetByte, None)),
    ("bytea_set_byte", Binder::Scalar(ScalarFunc::SetByte, None)),
    ("bytea_get_bit", Binder::Scalar(ScalarFunc::GetBit, None)),
    ("bytea_set_bit", Binder::Scalar(ScalarFunc::SetBit, None)),
    ("text_md5", Binder::Scalar(ScalarFunc::Md5, None)),
    ("bytea_md5", Binder::Scalar(ScalarFunc::Md5, None)),
    ("bytea_sha224", Binder::Scalar(ScalarFunc::Sha224, None)),
    ("bytea_sha256", Binder::Scalar(ScalarFunc::Sha256, None)),
    ("bytea_sha384", Binder::Scalar(ScalarFunc::Sha384, None)),
    ("bytea_sha512", Binder::Scalar(ScalarFunc::Sha512, None)),
    (
        "text_quote_literal",
        Binder::Scalar(ScalarFunc::QuoteLiteral, None),
    ),
    (
        "text_quote_ident",
        Binder::Scalar(ScalarFunc::QuoteIdent, None),
    ),
    (
        "text_quote_nullable",
        Binder::Scalar(ScalarFunc::QuoteNullable, None),
    ),
    (
        "text_like_escape",
        Binder::Scalar(ScalarFunc::LikeEscape, None),
    ),
    (
        "text_similar_escape",
        Binder::Scalar(ScalarFunc::SimilarToEscape, None),
    ),
    (
        "text_similar_escape_with",
        Binder::Scalar(ScalarFunc::SimilarToEscape, None),
    ),
    (
        "jsonb_typeof",
        Binder::Scalar(ScalarFunc::JsonbTypeof, None),
    ),
    ("json_typeof", Binder::Scalar(ScalarFunc::JsonTypeof, None)),
    (
        "jsonb_array_length",
        Binder::Scalar(ScalarFunc::JsonbArrayLength, None),
    ),
    (
        "json_array_length",
        Binder::Scalar(ScalarFunc::JsonArrayLength, None),
    ),
    (
        "jsonb_strip_nulls",
        Binder::Scalar(ScalarFunc::JsonbStripNulls, None),
    ),
    (
        "json_strip_nulls",
        Binder::Scalar(ScalarFunc::JsonStripNulls, None),
    ),
    (
        "jsonb_pretty",
        Binder::Scalar(ScalarFunc::JsonbPretty, None),
    ),
    (
        "json_serialize",
        Binder::Scalar(ScalarFunc::JsonSerialize, None),
    ),
    (
        "jsonb_serialize",
        Binder::Scalar(ScalarFunc::JsonSerialize, None),
    ),
];

/// The binder of the kernel named `name` (every kernels.toml kernel has one): a kernel of
/// [`ENGINE_KERNEL_BINDERS`], or an operator row's ([`operator_row_binder`]).
pub(crate) fn kernel_binder(name: &str) -> Option<Binder> {
    static BY_NAME: OnceLock<HashMap<&'static str, Binder>> = OnceLock::new();
    BY_NAME
        .get_or_init(|| {
            let mut m: HashMap<&'static str, Binder> =
                ENGINE_KERNEL_BINDERS.iter().copied().collect();
            for k in crate::kernels_gen::ENGINE_KERNEL_ROWS {
                if !m.contains_key(k.name)
                    && let Some(b) = operator_row_binder(k.name)
                {
                    m.insert(k.name, b);
                }
            }
            m
        })
        .get(name)
        .copied()
}

/// The binder of a kernel of the catalog's operator rows (kernels.toml's row kernels,
/// builtin-registration.md §7 step 6c item 1 (b)), by name: the node each operator has always built
/// — the connectives, the null tests, `LIKE` and the regular-expression matches, the concatenations,
/// the array and range operators, the comparisons per family and the arithmetic of the families
/// beyond the integers (whose kernels are [`ENGINE_KERNEL_BINDERS`]'), at the call's result type.
fn operator_row_binder(name: &str) -> Option<Binder> {
    Some(match name {
        "boolean_and" => Binder::And,
        "boolean_or" => Binder::Or,
        "boolean_not" => Binder::Not,
        "text_like" => Binder::Like(false),
        "text_ilike" => Binder::Like(true),
        "text_regex_match" => Binder::RegexMatch(false),
        "text_regex_imatch" => Binder::RegexMatch(true),
        "any_is_null" => Binder::IsNull(false),
        "any_is_not_null" => Binder::IsNull(true),
        "bytea_concat" => {
            Binder::Scalar(ScalarFunc::ByteaConcat, Some(ScalarType::CarrierVarbytes))
        }
        "array_cat" => Binder::ArrayOp(ArrayFunc::ArrayCat),
        "array_append" => Binder::ArrayOp(ArrayFunc::ArrayAppend),
        "array_prepend" => Binder::ArrayOp(ArrayFunc::ArrayPrepend),
        "array_contains" => Binder::ArrayOp(ArrayFunc::Contains),
        "array_contained_by" => Binder::ArrayOp(ArrayFunc::ContainedBy),
        "array_overlaps" => Binder::ArrayOp(ArrayFunc::Overlaps),
        "range_contains" => Binder::RangeOp(RangeOp::Contains),
        "range_contains_elem" => Binder::RangeOp(RangeOp::ContainsElem),
        "range_contained_by" => Binder::RangeOp(RangeOp::ContainedBy),
        "range_elem_contained_by" => Binder::RangeOp(RangeOp::ElemContainedBy),
        "range_overlaps" => Binder::RangeOp(RangeOp::Overlaps),
        "range_strictly_left" => Binder::RangeOp(RangeOp::Before),
        "range_strictly_right" => Binder::RangeOp(RangeOp::After),
        "range_not_extend_right" => Binder::RangeOp(RangeOp::Overleft),
        "range_not_extend_left" => Binder::RangeOp(RangeOp::Overright),
        "range_adjacent" => Binder::RangeOp(RangeOp::Adjacent),
        "range_union" => Binder::RangeSetOp(RangeSetOp::Union),
        "range_difference" => Binder::RangeSetOp(RangeSetOp::Difference),
        "range_intersect" => Binder::RangeSetOp(RangeSetOp::Intersect),
        "interval_neg" => Binder::Neg,
        "interval_add"
        | "timestamp_add_interval"
        | "interval_add_timestamp"
        | "timestamptz_add_interval"
        | "interval_add_timestamptz"
        | "date_add_integer"
        | "integer_add_date"
        | "date_add_interval"
        | "interval_add_date"
        | "time_add_interval"
        | "interval_add_time"
        | "date_add_time"
        | "time_add_date" => Binder::Arith(ArithOp::Add),
        "interval_sub"
        | "timestamp_sub_interval"
        | "timestamptz_sub_interval"
        | "timestamp_sub"
        | "timestamptz_sub"
        | "date_sub_integer"
        | "date_sub"
        | "date_sub_interval"
        | "time_sub"
        | "time_sub_interval" => Binder::Arith(ArithOp::Sub),
        "interval_mul" | "mul_d_interval" => Binder::Arith(ArithOp::Mul),
        "interval_div" => Binder::Arith(ArithOp::Div),
        _ => return family_operator_binder(name),
    })
}

/// [`operator_row_binder`] for a family's comparison (`<family>_eq` …) or, for decimal and float,
/// arithmetic (`decimal_add` …).
fn family_operator_binder(name: &str) -> Option<Binder> {
    let (family, op) = name.split_once('_')?;
    let compares = matches!(
        family,
        "integer"
            | "text"
            | "boolean"
            | "decimal"
            | "bytea"
            | "uuid"
            | "timestamp"
            | "timestamptz"
            | "interval"
            | "float"
    );
    let computes = matches!(family, "decimal" | "float");
    Some(match op {
        "eq" if compares => Binder::Compare(CmpOp::Eq),
        "ne" if compares => Binder::Compare(CmpOp::Ne),
        "lt" if compares => Binder::Compare(CmpOp::Lt),
        "gt" if compares => Binder::Compare(CmpOp::Gt),
        "le" if compares => Binder::Compare(CmpOp::Le),
        "ge" if compares => Binder::Compare(CmpOp::Ge),
        "is_distinct_from" if compares => Binder::Distinct(false),
        "is_not_distinct_from" if compares => Binder::Distinct(true),
        "add" if computes => Binder::Arith(ArithOp::Add),
        "sub" if computes => Binder::Arith(ArithOp::Sub),
        "mul" if computes => Binder::Arith(ArithOp::Mul),
        "div" if computes => Binder::Arith(ArithOp::Div),
        "mod" if computes => Binder::Arith(ArithOp::Mod),
        "neg" if computes => Binder::Neg,
        _ => return None,
    })
}

/// Build the built-in node that runs kernel `k` (bound by `binder`) over the resolved arguments.
/// `result` is the call's result type: the integer scalar an integer kernel computes and
/// range-checks at (its class's carrier), or a catalog row's result type; a kernel whose result is
/// a built-in type of its own ignores it (`None` for a polymorphic or container result, which no
/// binder reading it has). `tys` are the arguments' types for a catalog row's call
/// (`None` for a registration's, whose arguments are already its slots' types): a scalar function
/// computing at f64 then takes an f32 argument through the implicit f32 → f64 cast (float.md §2,
/// cost.md "Mixed-width floats"); abs keeps its operand's width. `kreg` is a registration's binding.
fn bind(
    binder: Binder,
    k: &EngineKernelRow,
    args: Vec<RExpr>,
    tys: Option<&[ResolvedType]>,
    result: Option<ScalarType>,
    kreg: Option<Box<KernelBinding>>,
) -> RExpr {
    let mut args = args.into_iter();
    let mut next = || Box::new(args.next().expect("the kernel's arity"));
    match binder {
        Binder::Arith(op) => RExpr::Arith {
            op,
            lhs: next(),
            rhs: next(),
            result: result.expect("an arithmetic kernel's result type"),
            kreg,
        },
        Binder::Neg => RExpr::Neg {
            operand: next(),
            result: result.expect("a negation's result type"),
            kreg,
        },
        Binder::Casing(upper) => RExpr::Casing {
            upper,
            arg: next(),
            kreg,
        },
        Binder::Scalar(func, fixed) => {
            let result = fixed.or(result).expect("a scalar kernel's result type");
            let args: Vec<RExpr> = match tys {
                Some(tys) if result == ScalarType::Float64 && func != ScalarFunc::Abs => args
                    .zip(tys)
                    .map(|(r, t)| widen_float_to_f64(r, t))
                    .collect(),
                _ => args.collect(),
            };
            RExpr::ScalarFunc {
                func,
                args,
                result,
                immutable: k.volatility == "immutable",
                volatile: k.volatility == "volatile",
                kreg,
            }
        }
        Binder::IntConvert => RExpr::Cast {
            inner: next(),
            target: result.expect("a conversion's result type"),
            typmod: None,
            varchar_len: None,
            trap: TrapClass::May,
            temporal: None,
            kreg,
            to_entry: None,
        },
        Binder::Regex(_) | Binder::RegexFn(..) => {
            unreachable!("a regex kernel is bound only by its catalog rows")
        }
        Binder::Variadic(_)
        | Binder::JsonSet(..)
        | Binder::JsonObject(_)
        | Binder::JsonPathFn(..)
        | Binder::RangeCtor(_) => {
            unreachable!("kernel {} is bound only by its catalog rows", k.name)
        }
        Binder::RangeFunc(func) => RExpr::RangeFunc {
            func,
            args: args.collect(),
        },
        Binder::EnumFn(func) => {
            let ty = tys
                .and_then(|tys| {
                    tys.iter().find_map(|t| match t {
                        ResolvedType::Enum(e) => Some(e.clone()),
                        _ => None,
                    })
                })
                .expect("an enum support function's call binds an enum");
            RExpr::EnumFunc {
                func,
                ty,
                args: args.collect(),
            }
        }
        Binder::ArrayCall(func) => RExpr::ArrayFunc {
            func,
            args: args.collect(),
            immutable: k.volatility == "immutable",
            kreg,
        },
        // An operator row's kernel named by a registration (offered once its rows resolve through
        // the public path, builtin-registration.md §7 step 6c item 3): the operator's own node. The
        // node kinds below carry no registration binding, so the call renders and records as the
        // operator does.
        Binder::Not | Binder::IsNull(_) => bind_unary_binder(binder, k, *next(), result, kreg),
        _ => {
            let lhs = *next();
            let rhs = *next();
            bind_binary_binder(binder, k, lhs, rhs, result, None, kreg)
        }
    }
}

/// Bind binary operator row kernel `rk` over its resolved operands, as a registration naming the
/// kernel would be bound: the operator's own node (builtin-registration.md §7 step 6c item 1 (b)).
/// `result` is the call's result type, which an arithmetic node computes at (`None` for a node
/// carrying none); `elem` a range operator's element type. A comparison's collation and a negated
/// form's flag (NOT LIKE) are the call's, set by its resolver on the bound node. Its own
/// never-inlined frame, off the resolver's recursion.
#[inline(never)]
pub(crate) fn bind_binary_operator(
    rk: &RowKernel,
    lhs: RExpr,
    rhs: RExpr,
    result: Option<ScalarType>,
    elem: Option<crate::range::RangeElem>,
) -> RExpr {
    bind_binary_binder(rk.bind, rk.kernel, lhs, rhs, result, elem, None)
}

/// [`bind_binary_operator`] by the kernel `kernel` and its binder `bind`: a reserved operator
/// registration's kernel (builtin-registration.md §7 step 6c item 3) or a row's; `kreg` is a host
/// registration's binding (`None` for jed's own operator).
pub(crate) fn bind_binary_binder(
    bind: Binder,
    kernel: &EngineKernelRow,
    lhs: RExpr,
    rhs: RExpr,
    result: Option<ScalarType>,
    elem: Option<crate::range::RangeElem>,
    kreg: Option<Box<KernelBinding>>,
) -> RExpr {
    match bind {
        Binder::Arith(op) => RExpr::Arith {
            op,
            lhs: Box::new(lhs),
            rhs: Box::new(rhs),
            result: result.expect("an arithmetic operator's result type"),
            kreg,
        },
        Binder::Compare(op) => RExpr::Compare {
            op,
            lhs: Box::new(lhs),
            rhs: Box::new(rhs),
            collation: None,
            kreg,
        },
        Binder::Distinct(negated) => RExpr::Distinct {
            lhs: Box::new(lhs),
            rhs: Box::new(rhs),
            negated,
            kreg,
        },
        Binder::And => RExpr::And(Box::new(lhs), Box::new(rhs), kreg),
        Binder::Or => RExpr::Or(Box::new(lhs), Box::new(rhs), kreg),
        Binder::Like(insensitive) => RExpr::Like {
            lhs: Box::new(lhs),
            rhs: Box::new(rhs),
            negated: false,
            insensitive,
            kreg,
        },
        Binder::Scalar(func, fixed) => RExpr::ScalarFunc {
            func,
            args: vec![lhs, rhs],
            result: fixed.or(result).expect("a scalar operator's result type"),
            immutable: kernel.volatility == "immutable",
            volatile: kernel.volatility == "volatile",
            kreg,
        },
        Binder::ArrayOp(func) => RExpr::ArrayFunc {
            func,
            args: vec![lhs, rhs],
            immutable: false,
            kreg,
        },
        Binder::RangeOp(op) => RExpr::RangeOp {
            op,
            args: vec![lhs, rhs],
            elem: elem.expect("a range operator's element type"),
        },
        Binder::RangeSetOp(op) => RExpr::RangeSetOp {
            op,
            args: vec![lhs, rhs],
            kreg,
        },
        _ => unreachable!("kernel {} is not a binary operator's", kernel.name),
    }
}

/// Bind unary operator row kernel `rk` over its resolved operand ([`bind_binary_operator`]'s unary
/// form): `result` is a negation's result type.
#[inline(never)]
pub(crate) fn bind_unary_operator(
    rk: &RowKernel,
    operand: RExpr,
    result: Option<ScalarType>,
) -> RExpr {
    bind_unary_binder(rk.bind, rk.kernel, operand, result, None)
}

/// [`bind_unary_operator`] by the kernel `kernel` and its binder `bind`.
pub(crate) fn bind_unary_binder(
    bind: Binder,
    kernel: &EngineKernelRow,
    operand: RExpr,
    result: Option<ScalarType>,
    kreg: Option<Box<KernelBinding>>,
) -> RExpr {
    match bind {
        Binder::Neg => RExpr::Neg {
            operand: Box::new(operand),
            result: result.expect("a negation's result type"),
            kreg,
        },
        Binder::Not => RExpr::Not(Box::new(operand), kreg),
        Binder::IsNull(negated) => RExpr::IsNull {
            operand: Box::new(operand),
            negated,
            kreg,
        },
        Binder::Scalar(func, fixed) => RExpr::ScalarFunc {
            func,
            args: vec![operand],
            result: fixed.or(result).expect("a scalar operator's result type"),
            immutable: kernel.volatility == "immutable",
            volatile: kernel.volatility == "volatile",
            kreg,
        },
        _ => unreachable!("kernel {} is not a unary operator's", kernel.name),
    }
}

/// Bind regular-expression match row kernel `rk` (`~`, `~*`) over its resolved operands: the match
/// node, its constant pattern precompiled ([`regex_match_node`]).
#[inline(never)]
pub(crate) fn bind_regex_operator(
    scope: &Scope,
    rk: &RowKernel,
    lhs: RExpr,
    rhs: RExpr,
    params: &mut ParamTypes,
) -> Result<RExpr> {
    match rk.bind {
        Binder::RegexMatch(insensitive) => {
            regex_match_node(scope, lhs, rhs, insensitive, false, params)
        }
        _ => unreachable!(
            "kernel {} is not a regular-expression match",
            rk.kernel.name
        ),
    }
}

/// Bind a call of one of jed's own scalar function registrations, which names engine kernel `k`
/// (builtin-registration.md §7 step 6c item 3), at the call's argument types `tys` and result type
/// `result` (the registration's rule over `tys`; `None` for a polymorphic or container result,
/// whose node does not read it): the node the kernel's catalog row has always built, with no
/// registration's binding. `variadic` is a call passing its VARIADIC parameter's array with the
/// VARIADIC keyword. Its own never-inlined frame, off the resolver's recursion.
#[inline(never)]
pub(crate) fn bind_reserved_kernel(
    scope: &Scope,
    k: &'static EngineKernelRow,
    rargs: Vec<RExpr>,
    tys: &[ResolvedType],
    result: Option<ScalarType>,
    variadic: bool,
    params: &mut ParamTypes,
) -> Result<RExpr> {
    match kernel_binder(k.name).expect("every catalog kernel has a binder") {
        Binder::Variadic(func) => Ok(RExpr::Variadic {
            func,
            args: rargs,
            array_form: variadic,
            immutable: k.volatility == "immutable",
        }),
        Binder::JsonSet(mode, lax) => Ok(RExpr::JsonSetInsert {
            mode,
            lax,
            args: rargs,
        }),
        Binder::JsonObject(json) => Ok(RExpr::JsonObjectFromArrays { json, args: rargs }),
        Binder::JsonPathFn(kind, tz) => Ok(RExpr::JsonPathFn {
            kind,
            tz,
            args: rargs,
        }),
        Binder::RangeCtor(id) => {
            let desc = crate::range::range_by_name(id).expect("a range constructor's range type");
            Ok(RExpr::RangeCtor {
                elem: crate::range::RangeElem::of(desc),
                args: rargs,
            })
        }
        Binder::Regex(func) => regex_func_node(scope, func, None, rargs, params).map(|(n, _)| n),
        Binder::RegexFn(func, flags) => {
            regex_func_node(scope, func, flags, rargs, params).map(|(n, _)| n)
        }
        // array_append / array_prepend / array_cat reached as a function call: an immutable call
        // (the `||` operator's node is as it was).
        Binder::ArrayOp(func) => Ok(bind(
            Binder::ArrayCall(func),
            k,
            rargs,
            Some(tys),
            result,
            None,
        )),
        b => Ok(bind(b, k, rargs, Some(tys), result, None)),
    }
}

/// An engine kernel implementing a catalog row (kernels.toml builtin, builtin-registration.md §7
/// step 6c item 1): at the argument types `types`, or at every type tuple of the row when `whole`.
/// Attached to the row once, when the process-wide reserved tier is built.
pub(crate) struct RowKernel {
    pub(crate) kernel: &'static EngineKernelRow,
    pub(crate) bind: Binder,
    /// The argument types, each a built-in type's signature type (a scalar member's, or a
    /// scalarless built-in's entry: builtin-registration.md §3.6 item 5).
    pub(crate) types: Box<[SigType]>,
    pub(crate) whole: bool,
}

/// The signature type of the built-in type kernels.toml's kernel `kernel` names by `name`.
pub(crate) fn kernel_type_named(kernel: &str, name: &str) -> SigType {
    SigType::builtin_named(name)
        .unwrap_or_else(|| panic!("BUG: kernels.toml {kernel} names unknown type {name}"))
}

/// Whether an argument of resolved type `t` is of built-in signature type `st`.
pub(crate) fn kernel_type_is(st: &SigType, t: &ResolvedType) -> bool {
    match st {
        SigType::Scalar(s) => resolved_to_scalar(t) == Some(*s),
        SigType::Host(_) => sig_of_resolved(t).as_ref() == Some(st),
    }
}

impl RowKernel {
    /// Whether the kernel implements its row at argument types `tys`.
    pub(crate) fn implements(&self, tys: &[ResolvedType]) -> bool {
        self.whole
            || (self.types.len() == tys.len()
                && self
                    .types
                    .iter()
                    .zip(tys)
                    .all(|(st, t)| kernel_type_is(st, t)))
    }
}

/// Each window kernel (kernels.toml `window = true`, the arms of the catalog's `[[window]]` rows,
/// builtin-registration.md §7 step 6c item 1 (c)) bound to the window plan the window stage computes
/// it by. A test checks that these and the node binders together bind exactly the catalog's kernels.
pub(crate) const WINDOW_KERNEL_PLANS: &[(&str, WindowPlan)] = &[
    ("window_row_number", WindowPlan::RowNumber),
    ("window_rank", WindowPlan::Rank),
    ("window_dense_rank", WindowPlan::DenseRank),
    ("window_percent_rank", WindowPlan::PercentRank),
    ("window_cume_dist", WindowPlan::CumeDist),
    ("window_ntile", WindowPlan::Ntile),
    ("window_lag", WindowPlan::Lag),
    ("window_lag_with_offset", WindowPlan::Lag),
    ("window_lag_with_offset_and_default", WindowPlan::Lag),
    ("window_lead", WindowPlan::Lead),
    ("window_lead_with_offset", WindowPlan::Lead),
    ("window_lead_with_offset_and_default", WindowPlan::Lead),
    ("window_first_value", WindowPlan::FirstValue),
    ("window_last_value", WindowPlan::LastValue),
    ("window_nth_value", WindowPlan::NthValue),
];

/// The window plan of the window kernel named `name`.
pub(crate) fn window_kernel_plan(name: &str) -> Option<WindowPlan> {
    WINDOW_KERNEL_PLANS
        .iter()
        .find(|(n, _)| *n == name)
        .map(|(_, p)| *p)
}

/// The window kernel implementing one call form of a `[[window]]` row, by its arity (kernels.toml
/// builtin; builtin-registration.md §7 step 6c item 1 (c)): the plan the window stage runs it by and,
/// unless the kernel's result is polymorphic (its value argument's type), the result type it fixes.
/// Attached to the row once, when the process-wide reserved tier is built.
pub(crate) struct WindowKernel {
    #[cfg_attr(not(test), allow(dead_code))] // read by the tier's tests
    pub(crate) kernel: &'static EngineKernelRow,
    pub(crate) arity: usize,
    pub(crate) plan: WindowPlan,
    /// The fixed result type; `None` when the result is the value argument's type.
    pub(crate) result: Option<ResolvedType>,
}

impl WindowKernel {
    /// The window plan and result type of a call of the kernel whose value argument has type
    /// `value` (ignored unless the result is polymorphic), as a registration naming the kernel would
    /// bind it: the window stage's own plan, with no callback.
    pub(crate) fn bind(&self, value: ResolvedType) -> (WindowPlan, ResolvedType) {
        match &self.result {
            Some(r) => (self.plan, r.clone()),
            None => (self.plan, value),
        }
    }
}

/// Each aggregate kernel (kernels.toml `aggregate = true`, the arms of the catalog's `[[aggregate]]`
/// rows and the hand-resolved aggregates', builtin-registration.md §7 step 6c item 1 (c), §8 item 12
/// (a)) bound to the accumulator plan the aggregation and window stages fold it by. A test checks
/// that these, the window plans and the node binders together bind exactly the catalog's kernels.
pub(crate) const AGGREGATE_KERNEL_PLANS: &[(&str, AggPlan)] = &[
    ("star_count", AggPlan::CountStar),
    ("any_count", AggPlan::Count),
    ("int16_sum", AggPlan::SumInt),
    ("int32_sum", AggPlan::SumInt),
    ("int64_sum", AggPlan::SumDecimal),
    ("decimal_sum", AggPlan::SumDecimal),
    ("float32_sum", AggPlan::SumFloat(ScalarType::Float32)),
    ("float64_sum", AggPlan::SumFloat(ScalarType::Float64)),
    ("integer_avg", AggPlan::Avg),
    ("decimal_avg", AggPlan::Avg),
    ("float32_avg", AggPlan::AvgFloat(ScalarType::Float32)),
    ("float64_avg", AggPlan::AvgFloat(ScalarType::Float64)),
    ("any_min", AggPlan::Min),
    ("any_max", AggPlan::Max),
    ("boolean_bool_and", AggPlan::BoolAnd),
    ("boolean_bool_or", AggPlan::BoolOr),
    ("int16_bit_and", AggPlan::Bit(BitOp::And)),
    ("int32_bit_and", AggPlan::Bit(BitOp::And)),
    ("int64_bit_and", AggPlan::Bit(BitOp::And)),
    ("int16_bit_or", AggPlan::Bit(BitOp::Or)),
    ("int32_bit_or", AggPlan::Bit(BitOp::Or)),
    ("int64_bit_or", AggPlan::Bit(BitOp::Or)),
    ("int16_bit_xor", AggPlan::Bit(BitOp::Xor)),
    ("int32_bit_xor", AggPlan::Bit(BitOp::Xor)),
    ("int64_bit_xor", AggPlan::Bit(BitOp::Xor)),
    ("text_string_agg", AggPlan::StringAgg),
    ("bytea_string_agg", AggPlan::StringAgg),
    ("integer_var_pop", moment(MomentStat::VarPop, false)),
    ("decimal_var_pop", moment(MomentStat::VarPop, false)),
    ("float_var_pop", moment(MomentStat::VarPop, true)),
    ("integer_var_samp", moment(MomentStat::VarSamp, false)),
    ("decimal_var_samp", moment(MomentStat::VarSamp, false)),
    ("float_var_samp", moment(MomentStat::VarSamp, true)),
    ("integer_stddev_pop", moment(MomentStat::StddevPop, false)),
    ("decimal_stddev_pop", moment(MomentStat::StddevPop, false)),
    ("float_stddev_pop", moment(MomentStat::StddevPop, true)),
    ("integer_stddev_samp", moment(MomentStat::StddevSamp, false)),
    ("decimal_stddev_samp", moment(MomentStat::StddevSamp, false)),
    ("float_stddev_samp", moment(MomentStat::StddevSamp, true)),
    ("numeric_covar_pop", pair(PairStat::CovarPop)),
    ("numeric_covar_samp", pair(PairStat::CovarSamp)),
    ("numeric_corr", pair(PairStat::Corr)),
    ("numeric_regr_count", AggPlan::RegrCount),
    ("numeric_regr_avgx", pair(PairStat::RegrAvgx)),
    ("numeric_regr_avgy", pair(PairStat::RegrAvgy)),
    ("numeric_regr_sxx", pair(PairStat::RegrSxx)),
    ("numeric_regr_syy", pair(PairStat::RegrSyy)),
    ("numeric_regr_sxy", pair(PairStat::RegrSxy)),
    ("numeric_regr_slope", pair(PairStat::RegrSlope)),
    ("numeric_regr_intercept", pair(PairStat::RegrIntercept)),
    ("numeric_regr_r2", pair(PairStat::RegrR2)),
    ("any_array_agg", AggPlan::ArrayAgg { nested: false }),
    ("any_jsonb_agg", json_agg(false, false)),
    ("any_json_agg", json_agg(true, false)),
    ("any_jsonb_agg_strict", json_agg(false, true)),
    ("any_json_agg_strict", json_agg(true, true)),
    // The hand-resolved aggregates (no [[aggregate]] row).
    ("any_mode", AggPlan::OrderedSetMode),
    ("any_percentile_disc", AggPlan::OrderedSetDisc),
    ("any_percentile_disc_multi", AggPlan::OrderedSetDisc),
    ("numeric_percentile_cont", AggPlan::OrderedSetCont),
    ("numeric_percentile_cont_multi", AggPlan::OrderedSetCont),
    ("interval_percentile_cont", AggPlan::OrderedSetContInterval),
    (
        "interval_percentile_cont_multi",
        AggPlan::OrderedSetContInterval,
    ),
    ("any_hypothetical_rank", AggPlan::HypoRank),
    ("any_hypothetical_dense_rank", AggPlan::HypoDenseRank),
    ("any_hypothetical_percent_rank", AggPlan::HypoPercentRank),
    ("any_hypothetical_cume_dist", AggPlan::HypoCumeDist),
    ("any_json_object_agg", object_agg(true, false)),
    ("any_jsonb_object_agg", object_agg(false, false)),
    ("any_json_object_agg_unique", object_agg(true, true)),
    ("any_jsonb_object_agg_unique", object_agg(false, true)),
];

/// A one-argument statistical aggregate's plan: exact over integer/decimal, `float` over float.
const fn moment(stat: MomentStat, float: bool) -> AggPlan {
    AggPlan::Moment { stat, float }
}

/// A two-argument statistical aggregate's plan.
const fn pair(stat: PairStat) -> AggPlan {
    AggPlan::Pair { stat }
}

/// A JSON array aggregate's plan: the `json` (`compact`) or `jsonb` render, skipping a NULL input
/// when `strict`.
const fn json_agg(compact: bool, strict: bool) -> AggPlan {
    AggPlan::JsonAgg { compact, strict }
}

/// A JSON object aggregate's plan: the `json` or `jsonb` render, `22030` on a duplicate key when
/// `unique`.
const fn object_agg(json: bool, unique: bool) -> AggPlan {
    AggPlan::JsonObjectAgg { json, unique }
}

/// The accumulator plan of the aggregate kernel named `name`.
pub(crate) fn aggregate_kernel_plan(name: &str) -> Option<AggPlan> {
    AGGREGATE_KERNEL_PLANS
        .iter()
        .find(|(n, _)| *n == name)
        .map(|(_, p)| *p)
}

/// The aggregate kernel implementing an `[[aggregate]]` row, whole or at the exact argument type its
/// builtin entry names, or one of a hand-resolved aggregate's kernels (kernels.toml builtin;
/// builtin-registration.md §7 step 6c item 1 (c)): the accumulator plan it is folded by and, unless
/// the kernel's result is polymorphic, the result type it fixes. Its state is the engine's (§8 item
/// 12 (a)). Attached once, when the process-wide reserved tier is built.
pub(crate) struct AggregateKernel {
    pub(crate) kernel: &'static EngineKernelRow,
    /// The exact argument types an `args` builtin entry names; `None` for a whole-row kernel (and a
    /// hand-resolved aggregate's).
    pub(crate) types: Option<Box<[SigType]>>,
    pub(crate) plan: AggPlan,
    /// The fixed result type; `None` when the result is polymorphic (the kernel's pseudo-type).
    pub(crate) result: Option<ResolvedType>,
    /// A hand-resolved aggregate's kernel's argument slots, which a call is matched against
    /// ([`admits`](Self::admits)); empty on a row's kernel.
    pub(crate) slots: Box<[KernelArgSlot]>,
}

/// An aggregate kernel's argument slot as a hand-resolved aggregate's call is matched against it: a
/// pseudo-type (`poly`), or the built-in types it lists, each an array of the type when `array`.
pub(crate) struct KernelArgSlot {
    poly: &'static str,
    types: Box<[SigType]>,
    array: bool,
}

impl KernelArgSlot {
    /// Kernel `kernel`'s argument slot `s` (kernels.toml: a pseudo-type, or types each a scalar id
    /// or, all of them, an array of one, `"f64[]"`).
    pub(crate) fn new(kernel: &str, s: &crate::kernels_gen::EngineKernelSlot) -> KernelArgSlot {
        let mut array = false;
        let types = s
            .builtins
            .iter()
            .map(|b| {
                let name = match b.strip_suffix("[]") {
                    Some(elem) => {
                        array = true;
                        elem
                    }
                    None => b,
                };
                kernel_type_named(kernel, name)
            })
            .collect();
        KernelArgSlot {
            poly: s.polymorphic,
            types,
            array,
        }
    }

    /// Whether an argument of type `t` meets the slot: any type an `"any"` or anyelement slot, an
    /// array an anyarray slot, and otherwise one of the listed types (or an array of one).
    fn admits(&self, t: &ResolvedType) -> bool {
        match self.poly {
            "any" | "anyelement" => return true,
            "anyarray" => return matches!(t, ResolvedType::Array(_)),
            _ => {}
        }
        let t = match (self.array, t) {
            (true, ResolvedType::Array(elem)) => &**elem,
            (true, _) | (false, ResolvedType::Array(_)) => return false,
            (false, t) => t,
        };
        let want = match t {
            ResolvedType::Int(s) | ResolvedType::Float(s) => SigType::Scalar(*s),
            ResolvedType::Decimal => SigType::Scalar(ScalarType::Decimal),
            // A built-in with no scalar member (interval): its entry (builtin-registration.md §3.6
            // item 5).
            ResolvedType::Host(h) if h.preloaded() => SigType::of_entry(h),
            _ => return false,
        };
        self.types.contains(&want)
    }
}

/// The type a kernels.toml slot of kernel `kernel` names by `name`: a scalar id, or an array of one
/// (`"f64[]"`).
fn kernel_slot_type_named(kernel: &str, name: &str) -> ResolvedType {
    let (elem, array) = match name.strip_suffix("[]") {
        Some(elem) => (elem, true),
        None => (name, false),
    };
    let t = builtin_sig_resolved(&kernel_type_named(kernel, elem));
    if array {
        ResolvedType::Array(Box::new(t))
    } else {
        t
    }
}

impl AggregateKernel {
    /// Aggregate kernel `k` as a call binds it, whole (no exact argument types, no slots): its
    /// accumulator plan and its result, a fixed type or the polymorphic pseudo-type its call
    /// decides.
    pub(crate) fn new(k: &'static EngineKernelRow) -> AggregateKernel {
        let plan = aggregate_kernel_plan(k.name)
            .unwrap_or_else(|| panic!("BUG: aggregate kernel {} has no accumulator plan", k.name));
        let result = k
            .result
            .polymorphic
            .is_empty()
            .then(|| kernel_slot_type_named(k.name, k.result.builtins[0]));
        AggregateKernel {
            kernel: k,
            types: None,
            plan,
            result,
            slots: Box::new([]),
        }
    }

    /// Whether a hand-resolved aggregate's kernel takes a call of argument types `args` (an
    /// ordered-set aggregate's direct arguments, then its aggregated ones): one per slot, or, for a
    /// VARIADIC "any" hypothetical-set kernel, as many direct arguments as aggregated, at least one
    /// each.
    pub(crate) fn admits(&self, args: &[ResolvedType]) -> bool {
        if self.kernel.variadic {
            if args.is_empty() || !args.len().is_multiple_of(2) {
                return false;
            }
            let half = args.len() / 2;
            return args
                .iter()
                .enumerate()
                .all(|(i, t)| self.slots[usize::from(i >= half)].admits(t));
        }
        args.len() == self.slots.len()
            && std::iter::zip(&*self.slots, args).all(|(s, t)| s.admits(t))
    }

    /// The accumulator plan and result type of a call of the kernel whose (first) argument has type
    /// `t`, as a registration naming the kernel would bind it: the engine's own accumulator, with no
    /// callback. An anyelement result is `t`; an anyarray one (array_agg's) is the array of `t`, or
    /// `t` itself over an array input, which the array form's accumulator stacks one dimension
    /// deeper (PostgreSQL's `array_agg(anyarray)`, arrays being dimension-agnostic, array.md).
    pub(crate) fn bind(&self, t: &ResolvedType) -> (AggPlan, ResolvedType) {
        if let Some(r) = &self.result {
            return (self.plan, r.clone());
        }
        if self.kernel.result.polymorphic != "anyarray" {
            return (self.plan, t.clone());
        }
        match (self.plan, t) {
            (AggPlan::ArrayAgg { .. }, ResolvedType::Array(_)) => {
                (AggPlan::ArrayAgg { nested: true }, t.clone())
            }
            _ => (self.plan, ResolvedType::Array(Box::new(t.clone()))),
        }
    }
}

/// Bind a call of host function `id`, which names an engine kernel, to the built-in node that runs
/// the kernel ([`host_call_node`]'s form for such a function). Its own never-inlined frame: a host
/// call node is built on the recursive path of an operator chain (spec/design/cost.md §7.1).
#[inline(never)]
pub(crate) fn engine_kernel_call_node(
    registry: &ExtensionRegistry,
    id: usize,
    label: &str,
    args: Vec<RExpr>,
    role: HostCallRole,
) -> (RExpr, ResolvedType) {
    let f = registry.function(id);
    // A host-registered result binds the kernel's value to its entry; a built-in one (a scalarless
    // built-in's included: uuid, bytea) is the kernel's own value, computed at its class carrier.
    let host_result = if f.result.is_host() {
        registry.sig_entry(&f.result)
    } else {
        None
    };
    (
        engine_kernel_node_of(f, id, label, host_result, args, role),
        sig_resolved(registry, &f.result),
    )
}

/// The built-in node running engine kernel function `f` (function `id`, its result's host entry
/// `host_result`, if any) over `args` ([`engine_kernel_call_node`]'s node).
pub(crate) fn engine_kernel_node_of(
    f: &crate::extension::HostFunction,
    id: usize,
    label: &str,
    host_result: Option<HostEntry>,
    args: Vec<RExpr>,
    role: HostCallRole,
) -> RExpr {
    let k = f.ekernel.expect("a function naming an engine kernel");
    let carrier = match &host_result {
        Some(e) => e.carrier(),
        None => f.result.scalar(),
    };
    let kreg = Box::new(KernelBinding {
        func: id,
        label: label.to_string(),
        role,
        host_result,
        def: f.def.is_some(),
    });
    let binder = kernel_binder(k.name).expect("every catalog kernel has a binder");
    bind(binder, k, args, None, Some(carrier), Some(kreg))
}

/// Bind a call of generic host function `id` (family slots and a `promoted` or `same_as_input`
/// result, builtin-registration.md §7 step 6c item 3), which names an engine kernel, to the
/// built-in node running the kernel at the call's argument types and the result type its rule
/// decided. Its own never-inlined frame, as [`engine_kernel_call_node`]'s.
#[inline(never)]
pub(crate) fn generic_engine_kernel_node(
    registry: &ExtensionRegistry,
    id: usize,
    label: &str,
    args: Vec<RExpr>,
    call: GenericCall,
    role: HostCallRole,
) -> (RExpr, ResolvedType) {
    let f = registry.function(id);
    let k = f.ekernel.expect("a function naming an engine kernel");
    let (host_result, carrier) = match &call.result {
        ResolvedType::Host(h) if !h.preloaded() => (Some(h.clone()), h.carrier()),
        t => (
            None,
            kernel_result_scalar(t).expect("an engine kernel's result is a scalar type"),
        ),
    };
    let kreg = Box::new(KernelBinding {
        func: id,
        label: label.to_string(),
        role,
        host_result,
        def: f.def.is_some(),
    });
    let binder = kernel_binder(k.name).expect("every catalog kernel has a binder");
    (
        bind(binder, k, args, Some(&call.ctys), Some(carrier), Some(kreg)),
        call.result,
    )
}

impl KernelBinding {
    /// An integer kernel's result as the node's declared type: `n` bound to the host result type,
    /// whose own out-of-range error replaces the class carrier's (22003), as the type's class check
    /// reports it (host-types.md §2.1). `self.host_result` is set.
    #[inline(never)]
    pub(crate) fn int_result(&self, r: Result<i64>) -> Result<Value> {
        let e = self.host_result.as_ref().expect("a host result");
        match r {
            Ok(n) => Ok(crate::host_type::host_int_value_of(e, n)),
            Err(err) if err.state == SqlState::NumericValueOutOfRange => Err(e.out_of_range()),
            Err(err) => Err(err),
        }
    }
}

/// The integer a kernel argument holds: a built-in integer's, or an integer-class host value's
/// (the kernel computes over the class carrier).
pub(crate) fn kernel_int_arg(v: &Value) -> Option<i64> {
    match v {
        Value::Int(n) => Some(*n),
        Value::Host(h) => h.as_int(),
        _ => None,
    }
}

impl KernelBinding {
    /// An integer kernel's outcome as the node's declared type: a built-in integer's `Value::Int`,
    /// or a host result's [`int_result`](Self::int_result).
    fn finish_int(&self, r: Result<i64>) -> Result<Value> {
        if self.host_result.is_some() {
            self.int_result(r)
        } else {
            r.map(Value::Int)
        }
    }
}

/// An integer conversion kernel's evaluation (`int16_to_int32` …, an `RExpr::Cast` bound from a
/// registration) over a non-NULL value: the source's lane value, checked against the target class's
/// carrier `result` (22003, the host result type's own error over one), bound to the declared
/// result.
#[inline(never)]
pub(crate) fn eval_kernel_int_convert(
    k: &KernelBinding,
    v: &Value,
    result: ScalarType,
) -> Result<Value> {
    let n = kernel_int_arg(v).expect("an integer conversion kernel's operand");
    k.finish_int(
        Some(n)
            .filter(|x| result.in_range(*x))
            .ok_or_else(|| overflow(result)),
    )
}

/// `-v` for an integer kernel (`int*_neg`): computed and range-checked at the class carrier
/// `result`, exactly as `RExpr::Neg` over an integer, then bound to the declared result type.
#[inline(never)]
pub(crate) fn eval_kernel_neg(k: &KernelBinding, v: Value, result: ScalarType) -> Result<Value> {
    if matches!(v, Value::Null) {
        return Ok(Value::Null);
    }
    let n = kernel_int_arg(&v).expect("an integer kernel's operand");
    k.finish_int(
        n.checked_neg()
            .filter(|x| result.in_range(*x))
            .ok_or_else(|| overflow(result)),
    )
}

/// `a op b` for an integer kernel (`int*_add`, …): the operands' integers, computed and
/// range-checked at the class carrier `result` exactly as `RExpr::Arith` over integers, then bound
/// to the declared result type. Neither operand is NULL.
#[inline(never)]
pub(crate) fn eval_kernel_arith(
    k: &KernelBinding,
    op: ArithOp,
    a: &Value,
    b: &Value,
    result: ScalarType,
) -> Result<Value> {
    let x = kernel_int_arg(a).expect("an integer kernel's operand");
    let y = kernel_int_arg(b).expect("an integer kernel's operand");
    k.finish_int(eval_arith(op, x, y, result).map(|v| match v {
        Value::Int(n) => n,
        _ => unreachable!("integer arithmetic yields an integer"),
    }))
}

/// A scalar function kernel's call over its evaluated, non-NULL arguments: an integer-class host
/// argument is read as its integer (the kernel computes over the class carrier), and `abs`
/// (`int*_abs`) is computed here, range-checked at the class carrier `result` exactly as the
/// built-in's, then bound to the declared result type. `None` for every other function and a
/// float's `abs`, which the built-in arm then runs over the converted arguments.
#[inline(never)]
pub(crate) fn eval_kernel_scalar(
    k: &KernelBinding,
    func: ScalarFunc,
    vals: &mut [Value],
    result: ScalarType,
) -> Option<Result<Value>> {
    for v in vals.iter_mut() {
        if let Value::Host(h) = v
            && let Some(n) = h.as_int()
        {
            *v = Value::Int(n);
        }
    }
    if !matches!(func, ScalarFunc::Abs) {
        return None;
    }
    // A float's abs (float_abs) is the built-in arm's.
    let n = kernel_int_arg(&vals[0])?;
    Some(
        k.finish_int(
            n.checked_abs()
                .filter(|x| result.in_range(*x))
                .ok_or_else(|| overflow(result)),
        ),
    )
}

impl RExpr {
    /// The engine-kernel registration this built-in node was bound from, if any.
    pub(crate) fn kreg(&self) -> Option<&KernelBinding> {
        match self {
            RExpr::Arith { kreg, .. }
            | RExpr::Neg { kreg, .. }
            | RExpr::ScalarFunc { kreg, .. }
            | RExpr::Casing { kreg, .. }
            | RExpr::Cast { kreg, .. }
            | RExpr::Compare { kreg, .. }
            | RExpr::Distinct { kreg, .. }
            | RExpr::Like { kreg, .. }
            | RExpr::IsNull { kreg, .. }
            | RExpr::ArrayFunc { kreg, .. }
            | RExpr::RangeSetOp { kreg, .. }
            | RExpr::And(_, _, kreg)
            | RExpr::Or(_, _, kreg)
            | RExpr::Not(_, kreg) => kreg.as_deref(),
            _ => None,
        }
    }
}

/// An index key also distinguishes a named call, a cast and each operator symbol
/// that uses the same registration (indexes.md §5.1).
pub(crate) fn kreg_equal(a: &RExpr, b: &RExpr, index_key: bool) -> bool {
    match (a.kreg(), b.kreg()) {
        (None, None) => true,
        (Some(x), Some(y)) => {
            x.func == y.func && (!index_key || x.role == y.role && x.label == y.label)
        }
        _ => false,
    }
}

/// A kernel-bound node's arguments in call order: an operator node's operands, a unary node's
/// operand, a function node's arguments.
pub(crate) fn kernel_args(e: &RExpr) -> Vec<&RExpr> {
    match e {
        RExpr::Arith { lhs, rhs, .. } => vec![lhs, rhs],
        RExpr::Neg { operand, .. } => vec![operand],
        RExpr::Casing { arg, .. } => vec![arg],
        RExpr::Cast { inner, .. } => vec![inner],
        RExpr::ScalarFunc { args, .. }
        | RExpr::ArrayFunc { args, .. }
        | RExpr::RangeSetOp { args, .. } => args.iter().collect(),
        RExpr::Compare { lhs, rhs, .. }
        | RExpr::Distinct { lhs, rhs, .. }
        | RExpr::Like { lhs, rhs, .. }
        | RExpr::And(lhs, rhs, _)
        | RExpr::Or(lhs, rhs, _) => vec![lhs, rhs],
        RExpr::IsNull { operand, .. } | RExpr::Not(operand, _) => vec![operand],
        _ => Vec::new(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    // The hand-written binders bind exactly the kernels the shared catalog lists: the listed ones
    // and the operator rows' by name, a window kernel by its window plan, an aggregate kernel by
    // its accumulator plan and a set-returning kernel by its row source, all disjoint.
    #[test]
    fn engine_kernel_binders_match_catalog() {
        let mut catalog: Vec<&str> = crate::kernels_gen::ENGINE_KERNEL_ROWS
            .iter()
            .map(|k| k.name)
            .collect();
        for k in crate::kernels_gen::ENGINE_KERNEL_ROWS {
            let node = kernel_binder(k.name).is_some();
            let window = window_kernel_plan(k.name).is_some();
            let agg = aggregate_kernel_plan(k.name).is_some();
            let set = set_kernel_binder(k.name).is_some();
            assert!(
                [node, window, agg, set].iter().filter(|b| **b).count() == 1
                    && window == k.window
                    && agg == k.aggregate
                    && set == k.set_returning,
                "kernel {}: node binder {node}, window plan {window}, accumulator plan {agg}, \
                 row source {set}, window kernel {}, aggregate kernel {}, set kernel {}",
                k.name,
                k.window,
                k.aggregate,
                k.set_returning
            );
        }
        let mut bound: Vec<&str> = ENGINE_KERNEL_BINDERS.iter().map(|(n, _)| *n).collect();
        for n in &bound {
            assert!(
                operator_row_binder(n).is_none(),
                "kernel {n} has two binders"
            );
        }
        bound.extend(
            catalog
                .iter()
                .copied()
                .filter(|n| operator_row_binder(n).is_some()),
        );
        bound.extend(WINDOW_KERNEL_PLANS.iter().map(|(n, _)| *n));
        bound.extend(AGGREGATE_KERNEL_PLANS.iter().map(|(n, _)| *n));
        bound.extend(SET_KERNEL_BINDERS.iter().map(|(n, _)| *n));
        catalog.sort_unstable();
        bound.sort_unstable();
        assert_eq!(bound, catalog);
    }
}

/// Run function `f` (id `id`), which names an engine kernel, over evaluated values: a cast's function
/// (executor/host_batch.rs), called per value outside a call node. It computes and charges exactly what the kernel's built-in node does over column
/// references (no argument charges a thing): the node's own weight, then its arm over the values.
/// `host_result` is the entry of its host result type, if any; `prop` the environment's casing
/// table, which a casing kernel reads.
pub(crate) fn engine_kernel_values(
    f: &crate::extension::HostFunction,
    id: usize,
    host_result: Option<HostEntry>,
    mut vals: Vec<Value>,
    prop: Option<&crate::collation::PropertyTable>,
    m: &mut Meter,
) -> Result<Value> {
    let k = f.ekernel.expect("a function naming an engine kernel");
    let carrier = match &host_result {
        Some(e) => e.carrier(),
        None => f.result.scalar(),
    };
    let kb = KernelBinding {
        func: id,
        label: f.name.clone(),
        role: HostCallRole::Named,
        host_result,
        def: f.def.is_some(),
    };
    let binder = kernel_binder(k.name).expect("every catalog kernel has a binder");
    let any_null = vals.iter().any(|v| matches!(v, Value::Null));
    match binder {
        Binder::Arith(op) => {
            m.charge(operator_cost(op.op_name()));
            if any_null {
                return Ok(Value::Null);
            }
            eval_kernel_arith(&kb, op, &vals[0], &vals[1], carrier)
        }
        Binder::Neg => {
            m.charge(operator_cost("neg"));
            let v = std::mem::replace(&mut vals[0], Value::Null);
            eval_kernel_neg(&kb, v, carrier)
        }
        Binder::Casing(upper) => {
            m.charge(COSTS.operator_eval);
            match &vals[0] {
                Value::Null => Ok(Value::Null),
                Value::Text(s) => Ok(Value::Text(crate::collation::fold_case(s, upper, prop))),
                _ => unreachable!("a casing kernel takes text"),
            }
        }
        Binder::IntConvert => {
            m.charge(COSTS.operator_eval);
            if any_null {
                return Ok(Value::Null);
            }
            eval_kernel_int_convert(&kb, &vals[0], carrier)
        }
        Binder::Regex(_) | Binder::RegexFn(..) => {
            unreachable!("a regex kernel is bound only by its catalog rows")
        }
        Binder::Variadic(_)
        | Binder::JsonSet(..)
        | Binder::JsonObject(_)
        | Binder::JsonPathFn(..)
        | Binder::RangeCtor(_) => {
            unreachable!("kernel {} is bound only by its catalog rows", k.name)
        }
        Binder::RangeFunc(_) | Binder::EnumFn(_) | Binder::ArrayCall(_) => {
            unreachable!("a polymorphic function row's kernel takes no host registration")
        }
        Binder::Compare(_)
        | Binder::Distinct(_)
        | Binder::And
        | Binder::Or
        | Binder::Not
        | Binder::IsNull(_)
        | Binder::Like(_)
        | Binder::RegexMatch(_)
        | Binder::ArrayOp(_)
        | Binder::RangeOp(_)
        | Binder::RangeSetOp(_) => {
            unreachable!("an operator row's kernel is not offered to a registration")
        }
        Binder::Scalar(func, result) => {
            m.charge(COSTS.operator_eval);
            if any_null {
                return Ok(Value::Null);
            }
            let result = result.unwrap_or(carrier);
            if let Some(r) = eval_kernel_scalar(&kb, func, &mut vals, result) {
                return r;
            }
            kernel_scalar_values(func, &vals, m)
        }
    }
}

/// A text kernel's built-in function over its non-NULL values (the arms `RExpr::ScalarFunc`
/// evaluates for the kernels kernels.toml binds), its arguments never constant.
fn kernel_scalar_values(func: ScalarFunc, vals: &[Value], m: &mut Meter) -> Result<Value> {
    let trim = |left: bool, right: bool| -> Result<Value> {
        if let (Value::Bytea(b), Some(Value::Bytea(set))) = (&vals[0], vals.get(1)) {
            return Ok(Value::Bytea(trim_bytes(b, set, left, right)));
        }
        let s = match &vals[0] {
            Value::Text(s) => s,
            _ => unreachable!("a trim kernel takes text or bytea"),
        };
        let set = match vals.get(1) {
            Some(Value::Text(c)) => c.as_str(),
            Some(_) => unreachable!("a trim kernel's set is text"),
            None => " ",
        };
        Ok(Value::Text(trim_chars(s, set, left, right)))
    };
    match func {
        ScalarFunc::Length => match &vals[0] {
            Value::Text(s) => Ok(Value::Int(s.chars().count() as i64)),
            Value::Bpchar(s) => Ok(Value::Int(
                crate::value::bpchar_trim(s).chars().count() as i64
            )),
            Value::Bytea(b) => Ok(Value::Int(b.len() as i64)),
            _ => unreachable!("a length kernel takes text or bytea"),
        },
        ScalarFunc::Substr => {
            let start = int_value(&vals[1]);
            let count = vals.get(2).map(int_value);
            match &vals[0] {
                Value::Text(s) => Ok(Value::Text(substr_chars(s, start, count)?)),
                Value::Bytea(b) => Ok(Value::Bytea(substr_bytes(b, start, count)?)),
                _ => unreachable!("a substr kernel takes text or bytea"),
            }
        }
        ScalarFunc::Btrim => trim(true, true),
        ScalarFunc::Ltrim => trim(true, false),
        ScalarFunc::Rtrim => trim(false, true),
        ScalarFunc::TextConcat => {
            let out = match (&vals[0], &vals[1]) {
                (Value::Text(a), Value::Text(b)) => {
                    let mut out = String::with_capacity(a.len() + b.len());
                    out.push_str(a);
                    out.push_str(b);
                    Value::Text(out)
                }
                _ => unreachable!("a concatenation kernel takes (text, text)"),
            };
            charge_output(m, &out)?;
            Ok(out)
        }
        _ => unreachable!("kernels.toml binds no other scalar function"),
    }
}
