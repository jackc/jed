//! Binary-operator and operand-pair resolution (mirrors part of impl/go resolve.go): resolve_binary and
//! the operand-pair/int-or-decimal resolution helpers, the comparability classification, and the numeric
//! gcd/lcm helpers used to resolve arithmetic/comparison operators.

use super::*;

/// The built-in resolution of a binary operator ([`resolve_binary`] adds the host operators).
pub(crate) fn resolve_builtin_binary(
    scope: &Scope,
    op: BinaryOp,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    match op {
        BinaryOp::Add | BinaryOp::Sub | BinaryOp::Mul | BinaryOp::Div | BinaryOp::Mod => {
            resolve_arith(scope, op, lhs, rhs, agg, params)
        }
        BinaryOp::Eq | BinaryOp::Ne | BinaryOp::Lt | BinaryOp::Gt | BinaryOp::Le | BinaryOp::Ge => {
            resolve_comparison(scope, op, lhs, rhs, agg, params)
        }
        BinaryOp::And | BinaryOp::Or => resolve_and_or(scope, op, lhs, rhs, agg, params),
        BinaryOp::Concat => outline(|| resolve_concat(scope, lhs, rhs, agg, params)),
        // The containment/overlap operators (@>/<@/&&, shared by arrays and ranges) and the five
        // range-only positional/adjacency operators (<</>>/&</&>/-|-) all dispatch here: the operand
        // type chooses the array axis (array-functions.md §10) or the range axis (range-functions.md §3).
        BinaryOp::Contains
        | BinaryOp::ContainedBy
        | BinaryOp::Overlaps
        | BinaryOp::StrictlyLeft
        | BinaryOp::StrictlyRight
        | BinaryOp::NotExtendRight
        | BinaryOp::NotExtendLeft
        | BinaryOp::Adjacent => outline(|| resolve_set_op(scope, op, lhs, rhs, agg, params)),
        // The jsonb accessor operators (spec/design/json-sql-functions.md §1, J4).
        BinaryOp::JsonGet
        | BinaryOp::JsonGetText
        | BinaryOp::JsonGetPath
        | BinaryOp::JsonGetPathText => {
            outline(|| resolve_json_access(scope, op, lhs, rhs, agg, params))
        }
        // The jsonb key-existence operators (spec/design/json-sql-functions.md §1, J5).
        BinaryOp::JsonHasKey => {
            outline(|| resolve_json_has_key(scope, HasKeyKind::One, lhs, rhs, agg, params))
        }
        BinaryOp::JsonHasAnyKey => {
            outline(|| resolve_json_has_key(scope, HasKeyKind::Any, lhs, rhs, agg, params))
        }
        BinaryOp::JsonHasAllKeys => {
            outline(|| resolve_json_has_key(scope, HasKeyKind::All, lhs, rhs, agg, params))
        }
        // The jsonb delete-at-path operator `#-` (spec/design/json-sql-functions.md §1, J6). `||`
        // and `-` (delete) are dispatched by operand type in resolve_concat / the arithmetic arm.
        BinaryOp::JsonDeletePath => outline(|| {
            let (rbase, base_ty) = resolve(scope, lhs, Some(ScalarType::Jsonb), agg, params)?;
            match base_ty {
                ResolvedType::Jsonb | ResolvedType::Null => {}
                _ => {
                    return Err(EngineError::new(
                        SqlState::UndefinedFunction,
                        format!("operator does not exist: {} #- text[]", base_ty.type_name()),
                    ));
                }
            }
            resolve_jsonb_delete(scope, true, lhs, rhs, rbase, agg, params)
        }),
        // `jsonb @? jsonpath` = jsonb_path_exists, `jsonb @@ jsonpath` = jsonb_path_match
        // (jsonpath.md §6). Both reuse the jsonpath kernels.
        BinaryOp::JsonPathExists | BinaryOp::JsonPathMatch => outline(|| {
            let (sym, kind) = if matches!(op, BinaryOp::JsonPathExists) {
                ("@?", JsonPathFnKind::ExistsSilent)
            } else {
                ("@@", JsonPathFnKind::MatchSilent)
            };
            let (ctx, ct) = resolve(scope, lhs, Some(ScalarType::Jsonb), agg, params)?;
            if !matches!(ct, ResolvedType::Jsonb | ResolvedType::Null) {
                return Err(EngineError::new(
                    SqlState::UndefinedFunction,
                    format!("operator does not exist: {} {sym} jsonpath", ct.type_name()),
                ));
            }
            let (path, pt) = resolve(scope, rhs, Some(ScalarType::JsonPath), agg, params)?;
            if !matches!(pt, ResolvedType::JsonPath | ResolvedType::Null) {
                return Err(EngineError::new(
                    SqlState::UndefinedFunction,
                    format!("operator does not exist: jsonb {sym} (a non-jsonpath)"),
                ));
            }
            Ok((
                RExpr::JsonPathFn {
                    kind,
                    tz: false,
                    args: vec![ctx, path],
                },
                ResolvedType::Bool,
            ))
        }),
    }
}

/// Resolve an arithmetic operator `+ - * / %`. Its own never-inlined frame, with no locals: it is on
/// the recursive path of an operator chain (spec/design/cost.md §7.1), so the common shape — no
/// jsonb `-` peek, no `+` string literal — resolves in [`resolve_arith_plain`]'s small frame and only
/// the others in [`resolve_arith_peeked`]'s larger one.
#[inline(never)]
fn resolve_arith(
    scope: &Scope,
    op: BinaryOp,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    // Two untyped operands (a string literal or NULL each) match several arithmetic operators and
    // none is best: PostgreSQL's 42725 (error-fields.md §11.7).
    if is_unknown_literal(lhs) && is_unknown_literal(rhs) {
        return Err(ambiguous_operator(binary_op_symbol(op), true));
    }
    let is_str = |e: &Expr| matches!(e, Expr::Literal(Literal::Text(_), _));
    if matches!(op, BinaryOp::Sub) || (matches!(op, BinaryOp::Add) && is_str(lhs) != is_str(rhs)) {
        return resolve_arith_peeked(scope, op, lhs, rhs, agg, params);
    }
    resolve_arith_plain(scope, op, lhs, rhs, agg, params)
}

/// [`resolve_arith`] over an operand pair that needs no peek.
#[inline(never)]
fn resolve_arith_plain(
    scope: &Scope,
    op: BinaryOp,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let pair = resolve_operator_operands(scope, lhs, rhs, agg, params)?;
    arith_node(op, pair, params)
}

/// [`resolve_arith`] for jsonb `-` and a `+` string literal, which peek an operand first.
#[inline(never)]
fn resolve_arith_peeked(
    scope: &Scope,
    op: BinaryOp,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    // jsonb `-` is the delete operator (json-sql-functions.md §1, J6), NOT arithmetic — its
    // right operand is a key/index/keys, never an arithmetic value. Peek the LHS type; a
    // jsonb LHS with `-` routes to the delete resolver. (Only `-` has a jsonb meaning; `+ *
    // / %` over a jsonb operand fall through and 42804 in the numeric path.)
    //
    // A non-adaptable LHS resolves with no hint either way, so the peek's resolution is the
    // operand pair's: resolving it a second time would double the work at every level of a
    // `a - b - c …` chain (cost.md §7). An adaptable LHS (a literal / `$N`) is a leaf.
    let mut peeked = None;
    if matches!(op, BinaryOp::Sub) {
        let (rl, lt) = resolve(scope, lhs, None, agg, params)?;
        if matches!(lt, ResolvedType::Jsonb) {
            return resolve_jsonb_delete(scope, false, lhs, rhs, rl, agg, params);
        }
        if !is_adaptable_operand(lhs) {
            peeked = Some((rl, lt));
        }
    }
    // `timestamp[tz] + 'lit'` and `'lit' + timestamp[tz]` (types.md §6): the only `+` over a
    // timestamp takes an interval, so the string literal adapts to INTERVAL, as PostgreSQL
    // resolves the unknown literal (`-` keeps the sibling's type: `ts - '2023-01-01'` is a
    // timestamp difference). The non-literal side resolves first, once: a non-timestamp LHS is
    // reused as the pair's peeked LHS; a non-timestamp RHS is paired with the literal here.
    let mut pre = None;
    let is_str = |e: &Expr| matches!(e, Expr::Literal(Literal::Text(_), _));
    if matches!(op, BinaryOp::Add) && is_str(lhs) != is_str(rhs) {
        let lit_is_lhs = is_str(lhs);
        let (lit, other) = if lit_is_lhs { (lhs, rhs) } else { (rhs, lhs) };
        if !is_adaptable_operand(other) {
            let (ro, ot) = resolve(scope, other, None, agg, params)?;
            if matches!(
                ot,
                ResolvedType::Timestamp | ResolvedType::Timestamptz | ResolvedType::Time
            ) {
                let (rlit, lit_t) = resolve(scope, lit, Some(ScalarType::Interval), agg, params)?;
                pre = Some(if lit_is_lhs {
                    (rlit, lit_t, ro, ot)
                } else {
                    (ro, ot, rlit, lit_t)
                });
            } else if !lit_is_lhs {
                peeked = Some((ro, ot));
            } else {
                let (rlit, lit_t) = resolve(scope, lit, ctx_of(&ot), agg, params)?;
                pre = Some((rlit, lit_t, ro, ot));
            }
        }
    }
    // Arithmetic is overloaded across integer and decimal. Resolve the operand pair (a numeric
    // literal keeps PostgreSQL's type, resolve_operator_operands), then pick the family: both
    // integer → the integer pair's registration; at least one decimal → decimal arithmetic (the
    // integer operand widens at eval); a text/boolean operand has no operator, 42883.
    let (rl, lt, rr, rt) = match (pre, peeked) {
        (Some(p), _) => p,
        (None, Some(l)) => resolve_operator_operands_with_lhs(scope, l, rhs, agg, params)?,
        (None, None) => resolve_operator_operands(scope, lhs, rhs, agg, params)?,
    };
    arith_node(op, (rl, lt, rr, rt), params)
}

/// The arithmetic node over a resolved operand pair, in its own frame, off the recursive path
/// (cost.md §7.1).
#[inline(never)]
fn arith_node(
    op: BinaryOp,
    (rl, lt, rr, rt): (RExpr, ResolvedType, RExpr, ResolvedType),
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    // Range set operators (RF4, spec/design/range-functions.md §4): `+` union, `-`
    // difference, `*` intersection over two ranges. A range operand in any of these three is
    // the set-op axis — both operands must be ranges of a common element type, else 42883
    // (matching PG's "operator does not exist"); the numeric/temporal arithmetic below never
    // sees a range. `/` and `%` have no range meaning and fall straight through.
    if matches!(op, BinaryOp::Add | BinaryOp::Sub | BinaryOp::Mul)
        && (matches!(lt, ResolvedType::Range(_)) || matches!(rt, ResolvedType::Range(_)))
    {
        return resolve_range_set_op(op, rl, lt, rr, rt);
    }
    // Date arithmetic (spec/design/date.md §6): date ± int → date, date − date → i32
    // (days between), date ± interval → timestamp. Checked BEFORE the interval/timestamp
    // rules below: a `date ± interval` pair has an interval operand, which would otherwise
    // make `temporal_arith_result` report a 42804 (date is not one of its temporal types).
    // Any other arithmetic combination involving a date is a 42804 from `date_arith_result`.
    // Time arithmetic (spec/design/time.md §6): time − time → interval, time ± interval /
    // interval + time → time, date + time / time + date → timestamp. Checked before the date
    // rule (a `date + time` pair has a date operand). Any other combination is a 42804.
    if matches!(lt, ResolvedType::Time) || matches!(rt, ResolvedType::Time) {
        let result = time_arith_result(op, &lt, &rt)
            .map_err(|_| no_operator(binary_op_symbol(op), &lt, &rt))?;
        let aop = if matches!(op, BinaryOp::Add) {
            ArithOp::Add
        } else {
            ArithOp::Sub
        };
        return Ok((
            arith_row_node(aop, rl, rr, &lt, &rt, result),
            resolved_type_of(result),
        ));
    }
    if matches!(lt, ResolvedType::Date) || matches!(rt, ResolvedType::Date) {
        let result = date_arith_result(op, &lt, &rt)
            .map_err(|_| no_operator(binary_op_symbol(op), &lt, &rt))?;
        let aop = if matches!(op, BinaryOp::Add) {
            ArithOp::Add
        } else {
            ArithOp::Sub
        };
        return Ok((
            arith_row_node(aop, rl, rr, &lt, &rt, result),
            resolved_type_of(result),
        ));
    }
    // interval * f64, f64 * interval, interval / f64 → interval (PostgreSQL's interval_mul /
    // interval_div; spec/design/interval.md §5): an integer or decimal factor takes its implicit
    // cast to f64, an f32 widens. Checked before the ±-only temporal rule below.
    if let Some(res) = interval_scale_result(op, &lt, &rt) {
        let result = res?;
        let (rl, lt, rr, rt) = if matches!(lt, ResolvedType::Interval) {
            let (rr, rt) = float_factor(rr, rt);
            (rl, lt, rr, rt)
        } else {
            let (rl, lt) = float_factor(rl, lt);
            (rl, lt, rr, rt)
        };
        let aop = if matches!(op, BinaryOp::Mul) {
            ArithOp::Mul
        } else {
            ArithOp::Div
        };
        return Ok((
            arith_row_node(aop, rl, rr, &lt, &rt, result),
            resolved_type_of(result),
        ));
    }
    // Temporal arithmetic (spec/design/interval.md §5): interval ± interval, timestamp[tz]
    // ± interval, interval + timestamp[tz], and timestamp[tz] − timestamp[tz] → interval.
    // The eval dispatches on the value kinds; here we settle the result type. A temporal
    // operand in any other combination is a 42804.
    if let Some(res) = temporal_arith_result(op, &lt, &rt) {
        let result = res.map_err(|_| no_operator(binary_op_symbol(op), &lt, &rt))?;
        // timestamptz ± interval shifts in the session zone (interval.md §5), so it depends
        // on the session zone — nonimmutable (42P17 in an index expression) — unless the
        // interval is a constant pure time-of-day span (index-dependencies.md).
        if matches!(result, ScalarType::Timestamptz) && !zoneless_interval_shift(&rl, &rr) {
            params.nonimmutable = true;
        }
        let aop = if matches!(op, BinaryOp::Add) {
            ArithOp::Add
        } else {
            ArithOp::Sub
        };
        return Ok((
            arith_row_node(aop, rl, rr, &lt, &rt, result),
            resolved_type_of(result),
        ));
    }
    // Float arithmetic (spec/design/float.md §5): one registration per float type pair
    // (PostgreSQL's float4pl, float48pl, float84pl, float8pl), f32 ⊕ f32 → f32 and any f64
    // operand → f64, a mixed pair computed at f64 with no cast node. An integer or decimal operand
    // beside a float is cast to f64 (float_operands, the float8 operator as PostgreSQL picks it). A
    // bare NULL operand assumes the other side's float type, so `f + NULL` types as that float.
    let (rl, lt, rr, rt) = float_operands(rl, lt, rr, rt);
    if matches!(lt, ResolvedType::Float(_)) || matches!(rt, ResolvedType::Float(_)) {
        let (l, r) = (operand_or_sibling(&lt, &rt), operand_or_sibling(&rt, &lt));
        let (ResolvedType::Float(a), ResolvedType::Float(b)) = (l, r) else {
            return Err(no_operator(binary_op_symbol(op), &lt, &rt));
        };
        let result = if a.rank() >= b.rank() { *a } else { *b };
        let aop = match op {
            BinaryOp::Add => ArithOp::Add,
            BinaryOp::Sub => ArithOp::Sub,
            BinaryOp::Mul => ArithOp::Mul,
            BinaryOp::Div => ArithOp::Div,
            BinaryOp::Mod => ArithOp::Mod,
            _ => unreachable!(),
        };
        let node = arith_row_node(aop, rl, rr, l, r, result);
        return Ok((node, ResolvedType::Float(result)));
    }
    if require_numeric_operand(&lt).is_err() || require_numeric_operand(&rt).is_err() {
        return Err(no_operator(binary_op_symbol(op), &lt, &rt));
    }
    let aop = match op {
        BinaryOp::Add => ArithOp::Add,
        BinaryOp::Sub => ArithOp::Sub,
        BinaryOp::Mul => ArithOp::Mul,
        BinaryOp::Div => ArithOp::Div,
        BinaryOp::Mod => ArithOp::Mod,
        _ => unreachable!(),
    };
    if lt == ResolvedType::Decimal || rt == ResolvedType::Decimal {
        let dec = ResolvedType::Decimal;
        let node = arith_row_node(aop, rl, rr, &dec, &dec, ScalarType::Decimal);
        return Ok((node, dec));
    }
    // The integer pair's registration (int24pl …), its result the higher-ranked type; a bare NULL
    // assumes its sibling's type, two NULLs the i64 default.
    let result = promote(&lt, &rt);
    let rty = ResolvedType::Int(result);
    let (l, r) = match (operand_or_sibling(&lt, &rt), operand_or_sibling(&rt, &lt)) {
        (ResolvedType::Null, _) => (&rty, &rty),
        pair => pair,
    };
    let node = arith_row_node(aop, rl, rr, l, r, result);
    Ok((node, rty))
}

/// The node of arithmetic operator `op` over `rl` and `rr`: its catalog row's kernel at `a` and
/// `b`, the types the row runs at (the operand pair as written; a bare NULL takes the row its
/// sibling and the result select), computing at `result` (builtin-registration.md §7 step 6c
/// item 1 (b)), from the process-wide reserved tier every registry shares. The resolver admits
/// only operand types a row covers.
#[inline(never)]
fn arith_row_node(
    op: ArithOp,
    rl: RExpr,
    rr: RExpr,
    a: &ResolvedType,
    b: &ResolvedType,
    result: ScalarType,
) -> RExpr {
    let Some(rk) = builtin_tier().arith_kernel(op, a, b, result) else {
        panic!(
            "BUG: no {} row at {}, {}",
            op.op_name(),
            a.type_name(),
            b.type_name()
        )
    };
    bind_binary_operator(rk, rl, rr, Some(result), None)
}

/// A comparable operand pair's types as a comparison row runs at them — an integer or float pair as
/// written (one registration per type pair, builtin-registration.md §8 item 14), an integer beside a
/// decimal at decimal, bpchar beside text at text. A pair no catalog comparison row names (date,
/// time, enum, jsonb, arrays, composites, ranges, host types, bpchar, two bare NULLs) finds no
/// kernel at them and compares by its type's own order (D8).
pub(crate) fn comparison_operands<'a>(
    lt: &'a ResolvedType,
    rt: &'a ResolvedType,
) -> (Cow<'a, ResolvedType>, Cow<'a, ResolvedType>) {
    let both = |t: ResolvedType| (Cow::Owned(t.clone()), Cow::Owned(t));
    match (lt, rt) {
        (ResolvedType::Int(_), ResolvedType::Decimal)
        | (ResolvedType::Decimal, ResolvedType::Int(_)) => both(ResolvedType::Decimal),
        (ResolvedType::Bpchar, ResolvedType::Text) | (ResolvedType::Text, ResolvedType::Bpchar) => {
            both(ResolvedType::Text)
        }
        _ => (Cow::Borrowed(lt), Cow::Borrowed(rt)),
    }
}

/// The node of comparison `op` over `rl` and `rr` (of types `lt`, `rt`) under `collation`: the
/// comparison row's kernel (builtin-registration.md §7 step 6c item 1 (b)); a type no catalog
/// comparison row names compares by its own order (D8). Its own frame, off the recursive path
/// (cost.md §7.1).
#[inline(never)]
fn compare_row_node(
    scope: &Scope,
    op: CmpOp,
    (rl, lt, rr, rt): (RExpr, &ResolvedType, RExpr, &ResolvedType),
    collation: Option<std::sync::Arc<Collation>>,
) -> RExpr {
    let (ca, cb) = comparison_operands(lt, rt);
    let mut node = match reserved_of(scope).compare_kernel(op, &ca, &cb) {
        Some(rk) => bind_binary_operator(rk, rl, rr, None, None),
        None => RExpr::Compare {
            op,
            lhs: Box::new(rl),
            rhs: Box::new(rr),
            collation: None,
        },
    };
    if let RExpr::Compare { collation: c, .. } = &mut node {
        *c = collation;
    }
    node
}

/// Resolve a comparison operator `= <> < > <= >=`. Its own never-inlined frame: it is on the recursive path of an operator chain
/// (spec/design/cost.md §7.1).
#[inline(never)]
fn resolve_comparison(
    scope: &Scope,
    op: BinaryOp,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    // Comparison is overloaded across families: integer×integer or text×text.
    // Resolve the operands (a literal adapts to its sibling; text literals stay
    // text), then require they be comparable — a mixed integer/text pair is 42804.
    // The runtime comparison (eq3/lt3/gt3) dispatches on the value variants.
    // `ROW(a, b) op (SELECT x, y …)` — a row constructor compared with a subquery is a
    // ROW-VALUED subquery (grammar.md §26): the body must have exactly as many columns as the
    // row, and its single row compares as an anonymous composite. Only this direction — a
    // subquery on the left stays a scalar subquery (42601 for >1 column), like PostgreSQL.
    let (rl, lt, rr, rt) = match (lhs, rhs) {
        (Expr::Row(items, _), Expr::ScalarSubquery(q, _)) => outline(|| {
            let (rl, lt) = resolve(scope, lhs, None, agg, params)?;
            let (plan, rt) = plan_row_subquery(scope, q, items.len(), agg, params)?;
            let rr = RExpr::Subquery {
                plan: Box::new(plan),
                kind: SubqueryKind::Scalar,
                lhs: None,
                negated: false,
                row_valued: true,
                points: None,
                attempt_safe: params.last_subquery_attempt_safe,
                elem_cast: None,
            };
            Ok(float_operands(rl, lt, rr, rt))
        })?,
        _ => {
            let (rl, lt, rr, rt) = resolve_operator_operands(scope, lhs, rhs, agg, params)?;
            let (rl, lt, rr, rt) = reconcile_host_comparison(scope, rl, lt, rr, rt, params);
            // An integer or decimal beside a float is cast to f64 (the float8 operator).
            float_operands(rl, lt, rr, rt)
        }
    };
    // The rest of the arm runs in its own frame, off the recursive path (cost.md §7.1).
    outline(|| {
        classify_comparable(&lt, &rt)
            .map_err(|e| comparison_operator_error(e, binary_op_symbol(op), &lt, &rt))?;
        // A mixed-width float pair is its own registration (float48eq), compared at f64 in one
        // node; an exactly-f32 constant beside an f32 operand narrows so a key keeps its bounds.
        let (rl, lt, rr, rt) = narrow_exact_float_constant(rl, lt, rr, rt);
        let (rl, rr) = promote_bpchar_text(rl, &lt, rr, &rt);
        let cop = match op {
            BinaryOp::Eq => CmpOp::Eq,
            BinaryOp::Ne => CmpOp::Ne,
            BinaryOp::Lt => CmpOp::Lt,
            BinaryOp::Gt => CmpOp::Gt,
            BinaryOp::Le => CmpOp::Le,
            BinaryOp::Ge => CmpOp::Ge,
            _ => unreachable!(),
        };
        // Derive the comparison's collation (spec/design/collation.md §1/§7). Only a text×text or
        // text[]×text[] comparison is collatable; for any other operand family collation is
        // irrelevant (and a COLLATE on a non-collatable operand was already rejected 42804 at the
        // Collate node). Each
        // operand's derivation (explicit COLLATE / implicit column collation / none) is combined
        // per PG's rules: two different EXPLICIT collations conflict (42P21); two different
        // IMPLICIT collations are indeterminate (42P22 when consumed here). The derivation runs
        // for ALL comparison ops including `=`/`<>` (PG raises the conflict regardless), even
        // though `=`/`<>` ignore the collation at eval (byte equality, §7).
        let collation = if lt.collatable() && rt.collatable() {
            let d = combine_deriv(derive_collation(scope, lhs)?, derive_collation(scope, rhs)?)?;
            resolve_deriv(scope.catalog, d)?
        } else {
            None
        };
        Ok((
            compare_row_node(scope, cop, (rl, &lt, rr, &rt), collation),
            ResolvedType::Bool,
        ))
    })
}

/// Resolve `AND` / `OR`. Its own never-inlined frame: it is on the recursive path of an operator chain
/// (spec/design/cost.md §7.1).
#[inline(never)]
fn resolve_and_or(
    scope: &Scope,
    op: BinaryOp,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let (rl, lt) = resolve(scope, lhs, None, agg, params)?;
    let (rr, rt) = resolve(scope, rhs, None, agg, params)?;
    // A non-boolean operand is located at that operand (PostgreSQL's coerce_to_boolean).
    require_bool(&lt, "AND/OR requires boolean operands")
        .map_err(|e| e.with_position(lhs.location().0))?;
    require_bool(&rt, "AND/OR requires boolean operands")
        .map_err(|e| e.with_position(rhs.location().0))?;
    Ok((and_or_node(scope, op, rl, rr), ResolvedType::Bool))
}

/// The node of `AND` / `OR` over resolved boolean operands: its row's kernel
/// (builtin-registration.md §7 step 6c item 1 (b)). Its own frame, off the recursive path.
#[inline(never)]
fn and_or_node(scope: &Scope, op: BinaryOp, rl: RExpr, rr: RExpr) -> RExpr {
    let name = if matches!(op, BinaryOp::And) {
        "and"
    } else {
        "or"
    };
    bind_binary_operator(reserved_of(scope).sole_kernel(name), rl, rr, None, None)
}

/// `NOT` over a resolved boolean operand: the not row's kernel (builtin-registration.md §7 step 6c
/// item 1 (b)).
#[inline(never)]
pub(crate) fn not_node(scope: &Scope, operand: RExpr) -> RExpr {
    bind_unary_operator(reserved_of(scope).sole_kernel("not"), operand, None)
}

/// Resolve a json/jsonb accessor operator (`-> ->> #> #>>`, spec/design/json-sql-functions.md §1).
/// The base must be `jsonb` or `json` (any other base is 42883); a `json` base navigates its verbatim
/// text (json.md §4). For `->`/`->>` the argument is a key (`text`) or an array index (`integer`);
/// for `#>`/`#>>` it is a `text[]` path (a bare string literal `'{a,b}'` adapts via `array_in`).
/// The result is the base's document type (`-> #>`) or `text` (`->> #>>`); a missing access yields
/// SQL NULL at eval.
pub(crate) fn resolve_json_access(
    scope: &Scope,
    op: BinaryOp,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let (rbase, base_ty) = resolve(scope, lhs, None, agg, params)?;
    // The base must be jsonb or json (a json base returns verbatim sub-text — json.md §4); any
    // other base type has no such operator (42883). The document result keeps the base's type.
    let doc_ty = match base_ty {
        ResolvedType::Jsonb => ResolvedType::Jsonb,
        ResolvedType::Json => ResolvedType::Json,
        ResolvedType::Null => ResolvedType::Jsonb, // a NULL base propagates (the access is NULL)
        _ => {
            return Err(EngineError::new(
                SqlState::UndefinedFunction,
                format!(
                    "operator does not exist: {} {} ...",
                    base_ty.type_name(),
                    json_op_symbol(op)
                ),
            ));
        }
    };
    let (jop, result, path) = match op {
        BinaryOp::JsonGet => (JsonGetOp::Arrow, doc_ty, false),
        BinaryOp::JsonGetText => (JsonGetOp::ArrowText, ResolvedType::Text, false),
        BinaryOp::JsonGetPath => (JsonGetOp::HashArrow, doc_ty, true),
        BinaryOp::JsonGetPathText => (JsonGetOp::HashArrowText, ResolvedType::Text, true),
        _ => unreachable!("resolve_json_access only handles the four accessor operators"),
    };
    let rarg = if path {
        // `#>` / `#>>` take a text[] path. A bare string literal `'{a,b}'` adapts via array_in;
        // otherwise the resolved argument must be a text[] (else 42883).
        if let Expr::Literal(Literal::Text(s), _) = rhs {
            let val = coerce_string_to_array(
                s,
                &ColType::Scalar(ScalarType::Text),
                &scope.catalog.input_zone(),
            )?;
            value_to_rexpr(&val)
        } else {
            let (rarg, arg_ty) = resolve(scope, rhs, None, agg, params)?;
            match arg_ty {
                ResolvedType::Array(elem) if matches!(*elem, ResolvedType::Text) => {}
                ResolvedType::Null => {}
                _ => {
                    return Err(EngineError::new(
                        SqlState::UndefinedFunction,
                        "the #> / #>> path argument must be text[]",
                    ));
                }
            }
            rarg
        }
    } else {
        // `->` / `->>` take a key (text) or an array index (integer). A string literal stays text;
        // an integer literal stays integer; no adaptation is needed.
        let (rarg, arg_ty) = resolve(scope, rhs, None, agg, params)?;
        match arg_ty {
            ResolvedType::Text | ResolvedType::Int(_) | ResolvedType::Null => {}
            _ => {
                return Err(EngineError::new(
                    SqlState::UndefinedFunction,
                    format!(
                        "operator does not exist: {} {} {}",
                        if matches!(base_ty, ResolvedType::Json) {
                            "json"
                        } else {
                            "jsonb"
                        },
                        json_op_symbol(op),
                        arg_ty.type_name()
                    ),
                ));
            }
        }
        rarg
    };
    Ok((
        RExpr::JsonGet {
            op: jop,
            base: Box::new(rbase),
            arg: Box::new(rarg),
        },
        result,
    ))
}

/// The node tree of a json/jsonb function argument: a `jsonb` value IS the canonical node; a `json`
/// value is parsed from its verbatim text on demand, preserving key order + duplicates (json.md §4).
pub(crate) fn json_arg_node(v: &Value) -> Result<JsonNode> {
    match v {
        Value::Jsonb(n) => Ok(n.clone()),
        Value::Json(s) => json::parse_preserving(s),
        _ => unreachable!("resolver restricts a json/jsonb function argument to json/jsonb"),
    }
}

/// [`json_arg_node`] for a function that never reads string contents (`json_typeof`,
/// `json_array_length`): a `json` value is only lexed, as PostgreSQL does without `need_escapes`, so
/// a `\u0000` or an unpaired surrogate inside it does not raise (json.md §4.2).
pub(crate) fn json_arg_shape(v: &Value) -> Result<JsonNode> {
    match v {
        Value::Jsonb(n) => Ok(n.clone()),
        Value::Json(s) => json::parse_shape(s),
        _ => unreachable!("resolver restricts a json/jsonb function argument to json/jsonb"),
    }
}

/// Whether a parsed JSON node matches an `IS JSON [kind]` predicate's kind (json-sql-functions.md §5).
pub(crate) fn json_pred_kind_matches(node: &JsonNode, kind: JsonPredicateKind) -> bool {
    match kind {
        JsonPredicateKind::Value => true,
        JsonPredicateKind::Scalar => !matches!(node, JsonNode::Object(_) | JsonNode::Array(_)),
        JsonPredicateKind::Array => matches!(node, JsonNode::Array(_)),
        JsonPredicateKind::Object => matches!(node, JsonNode::Object(_)),
    }
}

/// The `22004` raised when a `json_object` / `jsonb_object` key element is NULL.
pub(crate) fn object_key_null() -> EngineError {
    EngineError::new(
        SqlState::NullValueNotAllowed,
        "null value not allowed for object key",
    )
}

/// The display symbol for a jsonb accessor operator, for error messages.
pub(crate) fn json_op_symbol(op: BinaryOp) -> &'static str {
    match op {
        BinaryOp::JsonGet => "->",
        BinaryOp::JsonGetText => "->>",
        BinaryOp::JsonGetPath => "#>",
        BinaryOp::JsonGetPathText => "#>>",
        _ => "?",
    }
}

/// The "operator does not exist" error (42883) for a containment/positional operator whose operands
/// are neither arrays of a common element type nor ranges of a common element type (matches PG).
pub(crate) fn no_set_op_overload() -> EngineError {
    EngineError::new(
        SqlState::UndefinedFunction,
        "operator does not exist: the operands are not arrays or ranges of a common element type",
    )
}

/// Resolve a containment / overlap / positional operator (`@>` `<@` `&&` `<<` `>>` `&<` `&>` `-|-`),
/// choosing the axis by operand type: an array operand → the array containment surface
/// (array-functions.md §10, only `@>`/`<@`/`&&`); a range operand → the range boolean surface
/// (range-functions.md §3). The result is always boolean (strict — a NULL operand short-circuits to
/// NULL at eval). A non-array / non-range pair, or a positional operator on arrays, is 42883.
pub(crate) fn resolve_set_op(
    scope: &Scope,
    op: BinaryOp,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    // Pass 1: resolve both operands with no hint.
    let mut fl = resolve_first(scope, lhs, agg, params)?;
    let mut fr = resolve_first(scope, rhs, agg, params)?;
    // A bare parameter facing an array or range takes its type (api.md §5): `tags @> $1` binds an
    // array, `during && $1` a range. A range's element needs a cast (`during @> $1::i32`).
    let array_or_range =
        |t: &ResolvedType| matches!(t, ResolvedType::Array(_) | ResolvedType::Range(_));
    let (mut adopted_l, mut adopted_r) = (false, false);
    if array_or_range(&fl.ty)
        && let Some(adopted) = adopt_container_param(scope, rhs, &fl.ty, params)?
    {
        fr = FirstPass::opaque(adopted);
        adopted_r = true;
    }
    if !adopted_r
        && array_or_range(&fr.ty)
        && let Some(adopted) = adopt_container_param(scope, lhs, &fr.ty, params)?
    {
        fl = FirstPass::opaque(adopted);
        adopted_l = true;
    }
    let (lt, rt) = (fl.ty.clone(), fr.ty.clone());
    // RANGE axis if either operand is a range. (The five positional operators are range-only; on a
    // non-range pair they fall through to the array branch below, which rejects them as 42883.)
    if matches!(lt, ResolvedType::Range(_)) || matches!(rt, ResolvedType::Range(_)) {
        return resolve_range_op(scope, op, lhs, rhs, fl, fr, agg, params);
    }

    // JSONB axis: only @>/<@ have a jsonb overload (json-sql-functions.md §1, J5). A jsonb operand
    // (or a string literal adapting to one) routes here; `&&`/the positional operators have no jsonb
    // overload and fall through to the array branch (42883). A json operand has no @> opclass (42883).
    if (matches!(op, BinaryOp::Contains | BinaryOp::ContainedBy))
        && (matches!(lt, ResolvedType::Jsonb) || matches!(rt, ResolvedType::Jsonb))
    {
        return resolve_jsonb_contains(scope, op, lhs, rhs, fl, fr, agg, params);
    }

    // ARRAY axis: only @>/<@/&& have an array overload (array-functions.md §10); a
    // positional/adjacency operator on non-range operands has none.
    if !matches!(
        op,
        BinaryOp::Contains | BinaryOp::ContainedBy | BinaryOp::Overlaps
    ) {
        return Err(no_set_op_overload());
    }
    // The element hint comes from the FIRST operand that is an array (array-functions.md §5 #8).
    // Both slots are strict anyarray, so an integer or decimal element takes no hint: an integer
    // literal keeps its own type (types.md §6), and `i64[] @> ARRAY[1]` is i64[] @> i32[], 42883,
    // as in PostgreSQL (array-functions.md §10.2).
    let hint = match (&lt, &rt) {
        (ResolvedType::Array(e), _) => elem_scalar_hint(e),
        (_, ResolvedType::Array(e)) => elem_scalar_hint(e),
        _ => None,
    }
    .filter(|h| !h.is_integer() && !h.is_decimal());
    // Pass 2: re-resolve the NON-NULL operands with the hint. A bare NULL (pass-1 type `Null`) is
    // left untyped — it defers in the anyarray slot and the boolean result is unaffected.
    let (rl, lt) = match hint {
        Some(s) if !matches!(lt, ResolvedType::Null) && !adopted_l => {
            re_resolve(scope, lhs, Some(s), fl, agg, params)?
        }
        _ => fl.into_pair(),
    };
    let (rr, rt) = match hint {
        Some(s) if !matches!(rt, ResolvedType::Null) && !adopted_r => {
            re_resolve(scope, rhs, Some(s), fr, agg, params)?
        }
        _ => fr.into_pair(),
    };

    // Both slots are `anyarray`: the element types must unify (a non-array / mismatch is 42883).
    let tys = [lt, rt];
    match_poly(&["anyarray", "anyarray"], &tys).ok_or_else(no_set_op_overload)?;
    // Element equality ignores the collation (byte identity, collation.md §7), but two text[]
    // operands still combine their derivations, so two different implicit collations are 42P22
    // (PostgreSQL's element texteq demands one).
    if tys[0].collatable() && tys[1].collatable() {
        let d = combine_deriv(derive_collation(scope, lhs)?, derive_collation(scope, rhs)?)?;
        resolve_deriv(scope.catalog, d)?;
    }
    // The row's kernel (array_contains, array_contained_by, array_overlaps; builtin-registration.md
    // §7 step 6c item 1 (b)).
    let rk = reserved_of(scope).poly_kernel(containment_name(op), &["anyarray", "anyarray"]);
    Ok((
        bind_binary_operator(rk, rl, rr, None, None),
        ResolvedType::Bool,
    ))
}

/// Resolve a jsonb containment operator `@>` / `<@` (json-sql-functions.md §1, J5). Both operands
/// must be `jsonb` (a bare string literal adapts via `jsonb_in`); a `json` operand has no @>
/// operator class (42883). `<@` resolves to `JsonContains` with the operands swapped (`a <@ b` is
/// `b @> a`). The result is boolean; the operator is strict (a NULL operand yields SQL NULL).
#[allow(clippy::too_many_arguments)]
pub(crate) fn resolve_jsonb_contains(
    scope: &Scope,
    op: BinaryOp,
    lhs: &Expr,
    rhs: &Expr,
    fl: FirstPass,
    fr: FirstPass,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    // Resolve each operand with a jsonb context, so a bare `'{"a":1}'` string literal adapts.
    let resolve_jsonb =
        |e: &Expr, first, agg: &mut AggCtx, params: &mut ParamTypes| -> Result<RExpr> {
            let (r, t) = re_resolve(scope, e, Some(ScalarType::Jsonb), first, agg, params)?;
            match t {
                ResolvedType::Jsonb | ResolvedType::Null => Ok(r),
                _ => Err(EngineError::new(
                    SqlState::UndefinedFunction,
                    format!(
                        "operator does not exist: {} {} {}",
                        t.type_name(),
                        binary_op_symbol(op),
                        "jsonb"
                    ),
                )),
            }
        };
    let rl = resolve_jsonb(lhs, fl, agg, params)?;
    let rr = resolve_jsonb(rhs, fr, agg, params)?;
    // `a @> b` keeps the order; `a <@ b` is `b @> a`.
    let (a, b) = match op {
        BinaryOp::Contains => (rl, rr),
        BinaryOp::ContainedBy => (rr, rl),
        _ => unreachable!("resolve_jsonb_contains only handles @> / <@"),
    };
    Ok((
        RExpr::JsonContains {
            a: Box::new(a),
            b: Box::new(b),
        },
        ResolvedType::Bool,
    ))
}

/// Resolve a jsonb key-existence operator `?` / `?|` / `?&` (json-sql-functions.md §1, J5). The base
/// must be `jsonb` (a json base is 42883 — no operator). `?` takes a `text` key; `?|`/`?&` take a
/// `text[]` (a bare `'{a,b}'` string literal adapts). The result is boolean; the operator is strict.
pub(crate) fn resolve_json_has_key(
    scope: &Scope,
    kind: HasKeyKind,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let (rbase, base_ty) = resolve(scope, lhs, Some(ScalarType::Jsonb), agg, params)?;
    match base_ty {
        ResolvedType::Jsonb | ResolvedType::Null => {}
        _ => {
            return Err(EngineError::new(
                SqlState::UndefinedFunction,
                format!(
                    "operator does not exist: {} {}",
                    base_ty.type_name(),
                    has_key_symbol(kind)
                ),
            ));
        }
    }
    let rarg = match kind {
        HasKeyKind::One => {
            // `?` takes a single text key.
            let (r, t) = text_operand(resolve(scope, rhs, Some(ScalarType::Text), agg, params)?);
            match t {
                ResolvedType::Text | ResolvedType::Null => r,
                _ => {
                    return Err(EngineError::new(
                        SqlState::UndefinedFunction,
                        "the ? operator's right argument must be text",
                    ));
                }
            }
        }
        HasKeyKind::Any | HasKeyKind::All => {
            // `?|` / `?&` take a text[] (a bare string literal adapts via array_in).
            if let Expr::Literal(Literal::Text(s), _) = rhs {
                let val = coerce_string_to_array(
                    s,
                    &ColType::Scalar(ScalarType::Text),
                    &scope.catalog.input_zone(),
                )?;
                value_to_rexpr(&val)
            } else {
                let (r, t) = resolve(scope, rhs, None, agg, params)?;
                match t {
                    ResolvedType::Array(elem) if matches!(*elem, ResolvedType::Text) => r,
                    ResolvedType::Null => r,
                    _ => {
                        return Err(EngineError::new(
                            SqlState::UndefinedFunction,
                            "the ?| / ?& operator's right argument must be text[]",
                        ));
                    }
                }
            }
        }
    };
    Ok((
        RExpr::JsonHasKey {
            kind,
            base: Box::new(rbase),
            arg: Box::new(rarg),
        },
        ResolvedType::Bool,
    ))
}

/// The display symbol for a key-existence operator, for error messages.
pub(crate) fn has_key_symbol(kind: HasKeyKind) -> &'static str {
    match kind {
        HasKeyKind::One => "?",
        HasKeyKind::Any => "?|",
        HasKeyKind::All => "?&",
    }
}

/// Resolve a jsonb `||` concatenation/merge (json-sql-functions.md §1, J6). Both operands must be
/// jsonb (a string literal adapts via `jsonb_in`). Result jsonb; strict.
pub(crate) fn resolve_jsonb_concat(
    scope: &Scope,
    lhs: &Expr,
    rhs: &Expr,
    fl: FirstPass,
    fr: FirstPass,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let resolve_jsonb =
        |e: &Expr, first, agg: &mut AggCtx, params: &mut ParamTypes| -> Result<RExpr> {
            let (r, t) = re_resolve(scope, e, Some(ScalarType::Jsonb), first, agg, params)?;
            match t {
                ResolvedType::Jsonb | ResolvedType::Null => Ok(r),
                _ => Err(EngineError::new(
                    SqlState::UndefinedFunction,
                    format!("operator does not exist: {} || jsonb", t.type_name()),
                )),
            }
        };
    let a = resolve_jsonb(lhs, fl, agg, params)?;
    let b = resolve_jsonb(rhs, fr, agg, params)?;
    Ok((
        RExpr::JsonConcat {
            a: Box::new(a),
            b: Box::new(b),
        },
        ResolvedType::Jsonb,
    ))
}

/// Resolve `bytea || bytea` (string-functions.md §4): each operand is re-resolved with a bytea hint,
/// so a bare string literal decodes as bytea input and an untyped NULL stays NULL (the strict
/// kernel then yields NULL). Any other operand type is 42883.
pub(crate) fn resolve_bytea_concat(
    scope: &Scope,
    lhs: &Expr,
    rhs: &Expr,
    fl: FirstPass,
    fr: FirstPass,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let (a, at) = re_resolve(scope, lhs, Some(ScalarType::Bytea), fl, agg, params)?;
    let (b, bt) = re_resolve(scope, rhs, Some(ScalarType::Bytea), fr, agg, params)?;
    let ok = |t: &ResolvedType| t.is_bytea() || matches!(t, ResolvedType::Null);
    if !ok(&at) || !ok(&bt) {
        return Err(EngineError::new(
            SqlState::UndefinedFunction,
            format!(
                "operator does not exist: {} || {}",
                at.type_name(),
                bt.type_name()
            ),
        ));
    }
    // The bytea || bytea row's kernel (builtin-registration.md §7 step 6c item 1 (b)).
    let bytea = ResolvedType::bytea();
    let rk = reserved_of(scope)
        .operator_kernel("concat", &bytea, Some(&bytea), None)
        .expect("the bytea || bytea row's kernel");
    Ok((
        bind_binary_operator(rk, a, b, Some(ScalarType::Bytea), None),
        bytea,
    ))
}

/// Resolve `text || text` and PG's `text || anynonarray` / `anynonarray || text`
/// (string-functions.md §5). `l` and `r` are the operands' hint-free resolutions. At least one operand
/// must be text-like: text, a bare string literal, or an untyped NULL / parameter (re-resolved with a
/// text hint, so a parameter is declared text). The other non-text operand converts through the
/// explicit text cast (`cast_to_text`), so a timestamptz operand makes the expression STABLE and a
/// composite or range operand is 0A000. Neither operand text-like is 42883.
fn resolve_text_concat(
    scope: &Scope,
    lhs: &Expr,
    rhs: &Expr,
    l: FirstPass,
    r: FirstPass,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let text_like = |t: &ResolvedType| {
        matches!(
            t,
            ResolvedType::Text | ResolvedType::Bpchar | ResolvedType::Null
        )
    };
    if !text_like(&l.ty) && !text_like(&r.ty) {
        return Err(EngineError::new(
            SqlState::UndefinedFunction,
            format!(
                "operator does not exist: {} || {}",
                l.ty.type_name(),
                r.ty.type_name()
            ),
        ));
    }
    let mut operand = |e: &Expr, first: FirstPass| -> Result<RExpr> {
        if matches!(first.ty, ResolvedType::Null) {
            return Ok(re_resolve(scope, e, Some(ScalarType::Text), first, agg, params)?.0);
        }
        cast_to_text(first.node, first.ty, ScalarType::Text, None, params)
    };
    let both_text = text_like(&l.ty) && text_like(&r.ty);
    let a = operand(lhs, l)?;
    let b = operand(rhs, r)?;
    // Two text-like operands are the text || text row, bound through its kernel
    // (builtin-registration.md §7 step 6c item 1 (b)); PostgreSQL's anynonarray || text forms have
    // no jed row and build the same node over the converted operand.
    if both_text {
        let text = ResolvedType::Text;
        let rk = reserved_of(scope)
            .operator_kernel("concat", &text, Some(&text), None)
            .expect("the text || text row's kernel");
        return Ok((
            bind_binary_operator(rk, a, b, Some(ScalarType::Text), None),
            text,
        ));
    }
    Ok((
        RExpr::ScalarFunc {
            func: ScalarFunc::TextConcat,
            args: vec![a, b],
            result: ScalarType::Text,
            immutable: true,
            volatile: false,
            kreg: None,
        },
        ResolvedType::Text,
    ))
}

/// Whether `e` is a bare string literal — PostgreSQL's `unknown`-typed constant, which adapts to its
/// context rather than being text.
fn is_string_literal(e: &Expr) -> bool {
    matches!(e, Expr::Literal(Literal::Text(_), _))
}

/// Resolve a jsonb delete operator: `-` (key `text` / index `int` / keys `text[]`) or `#-` (path
/// `text[]`) — json-sql-functions.md §1, J6. The base must be jsonb (a json base is 42883). The
/// form is chosen by the argument type; a bare `'{a,b}'` string literal adapts to `text[]`. Result
/// jsonb; strict.
pub(crate) fn resolve_jsonb_delete(
    scope: &Scope,
    is_path: bool,
    lhs: &Expr,
    rhs: &Expr,
    rbase: RExpr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let sym = if is_path { "#-" } else { "-" };
    let _ = lhs;
    // `#-` always takes a text[] path; `-` takes text / int / text[].
    let (kind, rarg) = if is_path {
        (
            DeleteKind::Path,
            resolve_text_array_arg(scope, rhs, sym, agg, params)?,
        )
    } else if let Expr::Literal(Literal::Text(_), _) = rhs {
        // A bare string literal is a text key (`jsonb - 'a'`), NOT a text[].
        let (r, _) = resolve(scope, rhs, Some(ScalarType::Text), agg, params)?;
        (DeleteKind::Key, r)
    } else {
        let (r, t) = resolve(scope, rhs, None, agg, params)?;
        match t {
            ResolvedType::Text | ResolvedType::Null => (DeleteKind::Key, r),
            ResolvedType::Int(_) => (DeleteKind::Index, r),
            ResolvedType::Array(elem) if matches!(*elem, ResolvedType::Text) => {
                (DeleteKind::Keys, r)
            }
            _ => {
                return Err(EngineError::new(
                    SqlState::UndefinedFunction,
                    format!(
                        "operator does not exist: jsonb - {} (expected text, integer, or text[])",
                        t.type_name()
                    ),
                ));
            }
        }
    };
    Ok((
        RExpr::JsonDelete {
            kind,
            base: Box::new(rbase),
            arg: Box::new(rarg),
        },
        ResolvedType::Jsonb,
    ))
}

/// Resolve a `text[]` operator argument (the `#-` path / the `?|`/`?&` style): a bare string literal
/// `'{a,b}'` adapts via `array_in`; otherwise the resolved type must be `text[]` (or NULL). `sym` is
/// the operator symbol for the error message.
pub(crate) fn resolve_text_array_arg(
    scope: &Scope,
    rhs: &Expr,
    sym: &str,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<RExpr> {
    if let Expr::Literal(Literal::Text(s), _) = rhs {
        let val = coerce_string_to_array(
            s,
            &ColType::Scalar(ScalarType::Text),
            &scope.catalog.input_zone(),
        )?;
        return Ok(value_to_rexpr(&val));
    }
    let (r, t) = resolve(scope, rhs, None, agg, params)?;
    text_array_operand(r, t, sym)
}

/// The text[] check of [`resolve_text_array_arg`] over a resolved operand.
fn text_array_operand(r: RExpr, t: ResolvedType, sym: &str) -> Result<RExpr> {
    match t {
        ResolvedType::Array(elem) if matches!(*elem, ResolvedType::Text) => Ok(r),
        ResolvedType::Null => Ok(r),
        _ => Err(EngineError::new(
            SqlState::UndefinedFunction,
            format!("the {sym} operator's right argument must be text[]"),
        )),
    }
}

/// [`resolve_text_array_arg`] for a function's text[] argument (functions.md §9.1): a bare `$N` an
/// earlier occurrence typed keeps that type, and an untyped one is a text[].
fn resolve_text_array_fn_arg(
    scope: &Scope,
    e: &Expr,
    name: &str,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<RExpr> {
    if !matches!(e, Expr::Param(_, _)) {
        return resolve_text_array_arg(scope, e, name, agg, params);
    }
    let (mut r, mut t) = resolve_arg(scope, e, None, agg, params)?;
    if matches!(t, ResolvedType::Null) {
        let text_array = ColType::Array(Box::new(ColType::Scalar(ScalarType::Text)));
        t = adopt_unknown_arg(scope, e, text_array, &mut r, params)?;
    }
    text_array_operand(r, t, name)
}

/// Resolve `jsonb_set` / `jsonb_set_lax` / `jsonb_insert` (json-sql-functions.md §2): `(jsonb_in
/// jsonb, path text[], replacement jsonb [, flag boolean [, null_value_treatment text]])` → jsonb,
/// in positional or named notation (PostgreSQL's parameter names, functions.md §11). A bare
/// `'{a,b}'` path literal adapts to text[] and a bare string `replacement` literal adapts to jsonb.
/// The flag defaults to `true` for jsonb_set / jsonb_set_lax (create_if_missing) and `false` for
/// jsonb_insert (insert_after); jsonb_set_lax's null_value_treatment defaults to `'use_json_null'`.
#[allow(clippy::too_many_arguments)]
pub(crate) fn resolve_jsonb_set_insert(
    scope: &Scope,
    name: &str,
    mode: json::PathSetMode,
    lax: bool,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let flag_name = if mode == json::PathSetMode::Set {
        "create_if_missing"
    } else {
        "insert_after"
    };
    let mut param_names = vec!["jsonb_in", "path", "replacement", flag_name];
    if lax {
        param_names.push("null_value_treatment");
    }
    let slots = place_named_args(name, &param_names, args, arg_names)?;
    // The first three parameters have no DEFAULT.
    let required = |i: usize| slots[i].as_ref().ok_or_else(|| no_func_overload(name));
    let (target, t0) = resolve_arg(scope, required(0)?, Some(ScalarType::Jsonb), agg, params)?;
    if !matches!(t0, ResolvedType::Jsonb | ResolvedType::Null) {
        return Err(no_func_overload(name));
    }
    let path = resolve_text_array_fn_arg(scope, required(1)?, name, agg, params)?;
    let (value, t2) = resolve_arg(scope, required(2)?, Some(ScalarType::Jsonb), agg, params)?;
    if !matches!(t2, ResolvedType::Jsonb | ResolvedType::Null) {
        return Err(no_func_overload(name));
    }
    let flag = match &slots[3] {
        Some(e) => {
            let (f, tf) = resolve_arg(scope, e, Some(ScalarType::Bool), agg, params)?;
            if !matches!(tf, ResolvedType::Bool | ResolvedType::Null) {
                return Err(no_func_overload(name));
            }
            f
        }
        // Default: create_if_missing = true; insert_after = false.
        None => value_to_rexpr(&Value::Bool(mode == json::PathSetMode::Set)),
    };
    let mut rargs = vec![target, path, value, flag];
    if lax {
        let treatment = match &slots[4] {
            Some(e) => {
                let (t, tt) =
                    text_operand(resolve_arg(scope, e, Some(ScalarType::Text), agg, params)?);
                if !matches!(tt, ResolvedType::Text | ResolvedType::Null) {
                    return Err(no_func_overload(name));
                }
                t
            }
            None => value_to_rexpr(&Value::Text("use_json_null".to_string())),
        };
        rargs.push(treatment);
    }
    Ok((
        RExpr::JsonSetInsert {
            mode,
            lax,
            args: rargs,
        },
        ResolvedType::Jsonb,
    ))
}

/// Resolve `json_object` / `jsonb_object` (json-sql-functions.md §2): one `text[]` of alternating
/// keys/values, or two `text[]` (keys, values). A bare `'{…}'` literal adapts to text[]. STRICT (the
/// eval propagates a NULL whole-array argument).
pub(crate) fn resolve_json_object(
    scope: &Scope,
    name: &str,
    json: bool,
    args: &[Expr],
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    if args.is_empty() || args.len() > 2 {
        return Err(no_func_overload(name));
    }
    let mut rargs = Vec::with_capacity(args.len());
    for a in args {
        rargs.push(resolve_text_array_fn_arg(scope, a, name, agg, params)?);
    }
    let result = if json {
        ResolvedType::Json
    } else {
        ResolvedType::Jsonb
    };
    Ok((RExpr::JsonObjectFromArrays { json, args: rargs }, result))
}

/// Resolve a JSON-image function (json-sql-functions.md §2.2) → json (`to_jsonb`: jsonb):
/// `to_json(anyelement)` / `to_jsonb(anyelement)` / `JSON_SCALAR(expr)` take any value (JSON_SCALAR
/// reads a bare string literal as `text`, PG's coerce_to_specific_type); `array_to_json(anyarray [, pretty])`
/// an array; `row_to_json(record [, pretty])` any composite (named or an anonymous `ROW(…)`). An
/// untyped NULL is accepted (STRICT → NULL). For `row_to_json` a bare string literal is PG's anonymous
/// `record`, which has no input function (0A000); any other wrong type is 42883. The optional flag is a
/// boolean (a bare string literal adapts). A `timestamptz` anywhere in the value's type renders in the
/// session zone, which makes the call nonimmutable (42P17 in an index expression).
pub(crate) fn resolve_json_image(
    scope: &Scope,
    func: JsonImageFunc,
    args: &[Expr],
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let name = match func {
        JsonImageFunc::ToJson => "to_json",
        JsonImageFunc::ToJsonb => "to_jsonb",
        JsonImageFunc::ArrayToJson => "array_to_json",
        JsonImageFunc::RowToJson => "row_to_json",
        JsonImageFunc::JsonScalar => "json_scalar",
    };
    let takes_flag = matches!(func, JsonImageFunc::ArrayToJson | JsonImageFunc::RowToJson);
    if args.is_empty() || args.len() > if takes_flag { 2 } else { 1 } {
        return Err(no_func_overload(name));
    }
    if func == JsonImageFunc::RowToJson && is_string_literal(&args[0]) {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "input of anonymous composite types is not implemented",
        ));
    }
    let hint = if func == JsonImageFunc::JsonScalar && is_string_literal(&args[0]) {
        Some(ScalarType::Text)
    } else {
        None
    };
    let (value, ty) = resolve(scope, &args[0], hint, agg, params)?;
    let admitted = match func {
        JsonImageFunc::ToJson | JsonImageFunc::ToJsonb | JsonImageFunc::JsonScalar => true,
        JsonImageFunc::ArrayToJson => matches!(ty, ResolvedType::Array(_) | ResolvedType::Null),
        JsonImageFunc::RowToJson => matches!(ty, ResolvedType::Composite(_) | ResolvedType::Null),
    };
    if !admitted {
        return Err(no_func_overload(name));
    }
    let mut rargs = vec![value];
    if let Some(flag) = args.get(1) {
        // A bare string literal adapts to the boolean through PG's boolin (22P02 if malformed).
        let f = if let Expr::Literal(Literal::Text(s), _) = flag {
            RExpr::ConstBool(parse_bool_literal(s)?)
        } else {
            let (f, tf) = resolve(scope, flag, Some(ScalarType::Bool), agg, params)?;
            if !matches!(tf, ResolvedType::Bool | ResolvedType::Null) {
                return Err(no_func_overload(name));
            }
            f
        };
        rargs.push(f);
    }
    params.nonimmutable |= ty.contains_timestamptz();
    let result = if func == JsonImageFunc::ToJsonb {
        ResolvedType::Jsonb
    } else {
        ResolvedType::Json
    };
    Ok((
        RExpr::JsonImage {
            func,
            args: rargs,
            ty,
        },
        result,
    ))
}

/// Resolve a scalar jsonpath query function (P2, jsonpath.md §5): `(target jsonb, path jsonpath
/// [, vars jsonb [, silent boolean]])`, positionally or in named notation, the omitted trailing
/// arguments filled with PostgreSQL's DEFAULTs (`'{}'`, `false`). A bare string literal adapts.
/// STRICT. A `_tz` form (`tz`) is PostgreSQL's STABLE twin, so it is nonimmutable (42P17 in an
/// index expression).
#[allow(clippy::too_many_arguments)]
pub(crate) fn resolve_jsonpath_fn(
    scope: &Scope,
    name: &str,
    kind: JsonPathFnKind,
    tz: bool,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let args = resolve_jsonpath_args(scope, name, args, arg_names, agg, params)?;
    if tz {
        params.nonimmutable = true;
    }
    let result = match kind {
        JsonPathFnKind::Exists
        | JsonPathFnKind::ExistsSilent
        | JsonPathFnKind::Match
        | JsonPathFnKind::MatchSilent => ResolvedType::Bool,
        JsonPathFnKind::QueryFirst | JsonPathFnKind::QueryArray => ResolvedType::Jsonb,
    };
    Ok((RExpr::JsonPathFn { kind, tz, args }, result))
}

/// Resolve the `(target jsonb, path jsonpath [, vars jsonb [, silent boolean]])` arguments shared by
/// the jsonpath query functions (the SRF and the scalar forms) → the four argument expressions, an
/// omitted `vars` the empty object and an omitted `silent` false (PostgreSQL's DEFAULTs). Named
/// notation uses PostgreSQL's parameter names. A bare string literal adapts: the target and vars to
/// jsonb, the path to a compiled `jsonpath`, silent to a boolean.
pub(crate) fn resolve_jsonpath_args(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<Vec<RExpr>> {
    let slots = place_named_args(name, &["target", "path", "vars", "silent"], args, arg_names)?;
    let required = |i: usize| slots[i].as_ref().ok_or_else(|| no_func_overload(name));
    let (ctx, ct) = resolve(scope, required(0)?, Some(ScalarType::Jsonb), agg, params)?;
    if !matches!(ct, ResolvedType::Jsonb | ResolvedType::Null) {
        return Err(no_func_overload(name));
    }
    let (path, pt) = resolve(scope, required(1)?, Some(ScalarType::JsonPath), agg, params)?;
    if !matches!(pt, ResolvedType::JsonPath | ResolvedType::Null) {
        return Err(no_func_overload(name));
    }
    let vars = match &slots[2] {
        Some(e) => {
            let (v, vt) = resolve(scope, e, Some(ScalarType::Jsonb), agg, params)?;
            if !matches!(vt, ResolvedType::Jsonb | ResolvedType::Null) {
                return Err(no_func_overload(name));
            }
            v
        }
        None => value_to_rexpr(&Value::Jsonb(JsonNode::Object(Vec::new()))),
    };
    let silent = match &slots[3] {
        Some(e) => {
            let (v, vt) = resolve(scope, e, Some(ScalarType::Bool), agg, params)?;
            if !matches!(vt, ResolvedType::Bool | ResolvedType::Null) {
                return Err(no_func_overload(name));
            }
            v
        }
        None => RExpr::ConstBool(false),
    };
    Ok(vec![ctx, path, vars, silent])
}

/// The context node and compiled path of a jsonpath call (the shared front of the jsonpath query
/// functions). A NULL context or path yields `None` (→ SQL NULL). A `jsonb` context is borrowed and
/// a `json` one converted to `jsonb` (PostgreSQL casts it: keys canonical, duplicates last-wins —
/// jsonpath.md §5); recompiling the path's canonical text charges `jsonpath_compile`
/// (jsonpath.md §7). The caller evaluates with [`crate::jsonpath::eval`].
pub(crate) fn jsonpath_operands<'v>(
    ctx: &'v Value,
    path: &Value,
    casing: Option<&crate::collation::PropertyTable>,
    m: &mut Meter,
) -> Result<Option<(Cow<'v, JsonNode>, crate::jsonpath::JsonPath)>> {
    // A `text` context item (admitted with or without FORMAT JSON — json-sql-functions.md §5.1) is
    // parsed as jsonb like a `json` one: malformed text is 22P02, raised by the context's
    // conversion, outside ON ERROR (json.md §4.2), as in PostgreSQL.
    let node = match ctx {
        Value::Null => return Ok(None),
        Value::Jsonb(n) => Cow::Borrowed(n),
        Value::Json(s) | Value::Text(s) => Cow::Owned(json::jsonb_in(s)?),
        _ => unreachable!("resolver restricts a jsonpath context item to json/jsonb/text"),
    };
    let text = match path {
        Value::Null => return Ok(None),
        Value::JsonPath(s) => s,
        _ => unreachable!("resolver restricts a jsonpath argument to jsonpath"),
    };
    Ok(Some((
        node,
        crate::jsonpath::compile_metered(text, casing, m)?,
    )))
}

/// Extract a `text[]` value into `Vec<Option<String>>`, preserving NULL elements — `None` if the
/// value is not an array. Used by `json_object` (a NULL value → JSON null; a NULL key → 22004).
pub(crate) fn value_to_opt_text_array(v: &Value) -> Option<Vec<Option<String>>> {
    match v {
        Value::Array(arr) => Some(
            arr.elements
                .iter()
                .map(|e| match e {
                    Value::Text(s) => Some(s.clone()),
                    _ => None,
                })
                .collect(),
        ),
        _ => None,
    }
}

/// Extract a jsonb mutator's `text[]` path / key-list argument into `Vec<Option<String>>`, keeping
/// NULL elements (each kernel decides what one means: `jsonb_set` / `jsonb_insert` / `#-` raise
/// `22004` when the walk reaches it, `- text[]` skips it). A multidimensional array is `2202E`
/// ("wrong number of array subscripts"), checked before anything else about the target (PG).
pub(crate) fn json_text_path_arg(v: &Value) -> Result<Vec<Option<String>>> {
    match v {
        Value::Array(arr) => {
            if arr.dims.len() > 1 {
                return Err(EngineError::new(
                    SqlState::ArraySubscriptError,
                    "wrong number of array subscripts",
                ));
            }
            Ok(arr
                .elements
                .iter()
                .map(|e| match e {
                    Value::Text(s) => Some(s.clone()),
                    _ => None,
                })
                .collect())
        }
        _ => unreachable!("resolver guarantees a text[] path argument"),
    }
}

/// The catalog row name (catalog.toml) of a containment/positional `BinaryOp`.
pub(crate) fn containment_name(op: BinaryOp) -> &'static str {
    match op {
        BinaryOp::Contains => "contains",
        BinaryOp::ContainedBy => "contained_by",
        BinaryOp::Overlaps => "overlaps",
        BinaryOp::StrictlyLeft => "strictly_left",
        BinaryOp::StrictlyRight => "strictly_right",
        BinaryOp::NotExtendRight => "not_extend_right",
        BinaryOp::NotExtendLeft => "not_extend_left",
        BinaryOp::Adjacent => "adjacent",
        _ => unreachable!("containment_name is only called for the eight set/positional operators"),
    }
}

/// The node of range operator `op` over the row with argument families `fams` (range × range, or
/// one of `@>` / `<@`'s element overloads): the row's kernel, over a range of `elem`
/// (builtin-registration.md §7 step 6c item 1 (b)).
fn range_op_node(
    scope: &Scope,
    op: BinaryOp,
    fams: &[&str; 2],
    rl: RExpr,
    rr: RExpr,
    elem: ScalarType,
) -> RExpr {
    let rk = reserved_of(scope).poly_kernel(containment_name(op), fams);
    bind_binary_operator(rk, rl, rr, None, Some(elem))
}

/// Resolve the RANGE axis of a containment/positional operator (range-functions.md §3), with both
/// operands already resolved (pass 1). The overload is chosen by the operand types: range×range (the
/// elements must match, else 42883) for every operator; the bare element overloads `range @> element`
/// and `element <@ range` re-resolve the element operand with the range's element type as the hint and
/// type-check assignability. A bare untyped `NULL` on one side is treated as a NULL range (the
/// range×range overload; eval yields NULL). Anything else is 42883.
#[allow(clippy::too_many_arguments)]
/// The argument families of a range × range operator row.
const RANGE_RANGE: [&str; 2] = ["anyrange", "anyrange"];

pub(crate) fn resolve_range_op(
    scope: &Scope,
    op: BinaryOp,
    lhs: &Expr,
    rhs: &Expr,
    fl: FirstPass,
    fr: FirstPass,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let (lt, rt) = (fl.ty.clone(), fr.ty.clone());
    match (&lt, &rt) {
        // range × range (or a bare NULL on one side, taken as a NULL range): the elements must match.
        (ResolvedType::Range(le), ResolvedType::Range(re)) => {
            if resolved_range_element_scalar(le) != resolved_range_element_scalar(re) {
                return Err(no_set_op_overload());
            }
            let elem = resolved_range_element_scalar(le).expect("a range element is scalar");
            Ok((
                range_op_node(scope, op, &RANGE_RANGE, fl.node, fr.node, elem),
                ResolvedType::Bool,
            ))
        }
        (ResolvedType::Range(le), ResolvedType::Null) => {
            let elem = resolved_range_element_scalar(le).expect("a range element is scalar");
            Ok((
                range_op_node(scope, op, &RANGE_RANGE, fl.node, fr.node, elem),
                ResolvedType::Bool,
            ))
        }
        (ResolvedType::Null, ResolvedType::Range(re)) => {
            let elem = resolved_range_element_scalar(re).expect("a range element is scalar");
            Ok((
                range_op_node(scope, op, &RANGE_RANGE, fl.node, fr.node, elem),
                ResolvedType::Bool,
            ))
        }
        // `range @> element` — the element overload of `@>` (the only operator with one). Re-resolve
        // the right operand with the range's element as the hint, then check it is assignable.
        (ResolvedType::Range(le), _) if op == BinaryOp::Contains => {
            let elem = resolved_range_element_scalar(le).expect("a range element is scalar");
            let (re_node, re_ty) = re_resolve(scope, rhs, Some(elem), fr, agg, params)?;
            if !range_bound_assignable(&re_ty, elem) {
                return Err(no_set_op_overload());
            }
            Ok((
                range_op_node(
                    scope,
                    op,
                    &["anyrange", "anyelement"],
                    fl.node,
                    re_node,
                    elem,
                ),
                ResolvedType::Bool,
            ))
        }
        // `element <@ range` — the element overload of `<@`.
        (_, ResolvedType::Range(re)) if op == BinaryOp::ContainedBy => {
            let elem = resolved_range_element_scalar(re).expect("a range element is scalar");
            let (le_node, le_ty) = re_resolve(scope, lhs, Some(elem), fl, agg, params)?;
            if !range_bound_assignable(&le_ty, elem) {
                return Err(no_set_op_overload());
            }
            Ok((
                range_op_node(
                    scope,
                    op,
                    &["anyelement", "anyrange"],
                    le_node,
                    fr.node,
                    elem,
                ),
                ResolvedType::Bool,
            ))
        }
        _ => Err(no_set_op_overload()),
    }
}

/// Resolve a range SET operator (`+` union, `-` difference, `*` intersection — range-functions.md §4),
/// reached from [`resolve_binary`] when a `+`/`-`/`*` has a range operand (the operands are already
/// resolved). Both must be ranges over the SAME element type — a range × non-range, or a cross-element
/// pair, is `42883` (PG's "operator does not exist"); a bare untyped `NULL` beside a range is taken as
/// a NULL range (the range×range overload; eval → NULL, strict). The result is a range over that
/// element type. `range_merge` does NOT come through here (it is a function call — see
/// [`resolve_range_func`]); it shares the [`RExpr::RangeSetOp`] node with `op = Merge`.
pub(crate) fn resolve_range_set_op(
    op: BinaryOp,
    rl: RExpr,
    lt: ResolvedType,
    rr: RExpr,
    rt: ResolvedType,
) -> Result<(RExpr, ResolvedType)> {
    let elem = match (&lt, &rt) {
        (ResolvedType::Range(le), ResolvedType::Range(re)) => {
            let le = resolved_range_element_scalar(le).expect("a range element is scalar");
            let re = resolved_range_element_scalar(re).expect("a range element is scalar");
            if le != re {
                return Err(no_set_op_overload());
            }
            le
        }
        (ResolvedType::Range(le), ResolvedType::Null) => {
            resolved_range_element_scalar(le).expect("a range element is scalar")
        }
        (ResolvedType::Null, ResolvedType::Range(re)) => {
            resolved_range_element_scalar(re).expect("a range element is scalar")
        }
        // A range paired with a non-range (or any other combination) — no such operator.
        _ => return Err(no_set_op_overload()),
    };
    // The row's kernel (range_union, range_difference, range_intersect; builtin-registration.md §7
    // step 6c item 1 (b)), from the process-wide reserved tier every registry shares.
    let name = match op {
        BinaryOp::Add => "range_union",
        BinaryOp::Sub => "range_difference",
        BinaryOp::Mul => "range_intersect",
        _ => unreachable!("resolve_range_set_op is only called for +, -, *"),
    };
    let rk = builtin_tier().poly_kernel(name, &RANGE_RANGE);
    Ok((
        bind_binary_operator(rk, rl, rr, None, Some(elem)),
        ResolvedType::Range(Box::new(resolved_type_of(elem))),
    ))
}

/// Resolve a scalar operand `x` against an array operand with the comparison operators' literal
/// adaptation (array-functions.md §11.3) — shared by the quantified comparisons and the
/// `width_bucket(operand, thresholds)` array variant (§14). Both resolve with no hint first; then a
/// bare `ARRAY[…]` constructor adapts its elements to a CONCRETE `x`'s type, or a bare-literal `x`
/// adapts (with a range check) to the array's element type.
pub(crate) fn resolve_scalar_array_operands(
    scope: &Scope,
    lhs: &Expr,
    array: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType, RExpr, ResolvedType)> {
    // Pass 1: resolve both operands with no hint.
    let (mut rl, mut lt) = resolve(scope, lhs, None, agg, params)?;
    let fa = resolve_first(scope, array, agg, params)?;
    // A bare parameter array operand takes the array of `x`'s type (api.md §5): `id = ANY($1)`
    // binds a list of ids.
    if let Expr::Param(n1, _) = array
        && let Some(elem) = array_param_elem(scope, &lt)
    {
        let arr_rt = ResolvedType::Array(Box::new(lt.clone()));
        let (ra, at) = resolve_param_node(
            scope,
            *n1,
            Some(ColType::Array(Box::new(elem))),
            arr_rt,
            params,
        )?;
        return Ok((rl, lt, ra, at));
    }
    // A bare string literal array operand is PostgreSQL's `unknown`: it reads through `array_in` as
    // the array of `x`'s type (`id = ANY('{1,5}')`).
    if matches!(array, Expr::Literal(Literal::Text(_), _)) {
        let arr_rt = ResolvedType::Array(Box::new(lt.clone()));
        if let Some((ra, at)) = adopt_container_param(scope, array, &arr_rt, params)? {
            return Ok((rl, lt, ra, at));
        }
    }
    // If `x` is a CONCRETE scalar (not itself an adaptable bare literal) and the array operand is a
    // bare `ARRAY[…]` constructor, re-resolve the array with `x`'s type as the element hint so the
    // constructor adapts (`c = ANY(ARRAY[1,2])` over an i32 column → i32[]). Harmless for a
    // column / cast operand (it ignores the hint).
    let (ra, at) = match (ctx_of(&lt), &lt) {
        (Some(s), _) if !is_adaptable_operand(lhs) => {
            re_resolve(scope, array, Some(s), fa, agg, params)?
        }
        // A host type has no scalar context, so its string literals are read by the type's input
        // here, as a scalar context adapts them for a built-in (array-functions.md §11.5 item 15).
        (None, ResolvedType::Host(h))
            if !is_adaptable_operand(lhs) && matches!(array, Expr::Array(..)) =>
        {
            host_array_ctor(scope, array, h, fa, agg, params)?
        }
        _ => fa.into_pair(),
    };
    // If the array resolved to `E[]` and `x` is an adaptable bare literal, resolve `x` beside `E`
    // exactly as `=` pairs its operands (resolve_operator_operand): a numeric literal keeps
    // PostgreSQL's type (`100000 = ANY(i16[]_col)` is int4 = int2, `0.1 = ANY(f32[]_col)` f64 =
    // f32), anything else adapts to `E`.
    if let ResolvedType::Array(e) = &at
        && is_adaptable_operand(lhs)
        && let Some(s) = elem_scalar_hint(e)
    {
        let hint = if matches!(**e, ResolvedType::Int(_) | ResolvedType::Float(_)) {
            operator_operand_hint(lhs, e)
        } else {
            Some(s)
        };
        (rl, lt) = resolve(scope, lhs, hint, agg, params)?;
    }
    // A bare string literal or parameter `x` beside an enum array takes the element's enum type
    // (`'sad' = ANY(moods)`, enum.md §2).
    if let ResolvedType::Array(e) = &at
        && matches!(**e, ResolvedType::Enum(_) | ResolvedType::Host(_))
        && let Some((r, t)) = adopt_container_param(scope, lhs, e, params)?
    {
        (rl, lt) = (r, t);
    }
    Ok((rl, lt, ra, at))
}

/// Resolve a quantified array comparison `x op ANY/SOME/ALL(arr)` (array-functions.md §11): the
/// array spelling of `IN`. `x` (`lhs`) and the array operand resolve with the SAME literal
/// adaptation the comparison operators use — a bare-literal `x` adapts to the array's element type,
/// a bare `ARRAY[…]` operand adapts its elements to `x`'s type. The right operand must be an array
/// (a non-array side is `42809`; a bare untyped `NULL` is `42P18`); `x` and the element type must
/// be comparable (else `42883`, PG's operator-not-found). The result is always `boolean`; the 3VL
/// fold over the flattened elements reuses the `eq3`/`lt3`/`gt3` kernels at eval (the `IN`-list
/// membership machinery, generalized to all five operators and both quantifiers).
pub(crate) fn resolve_quantified(
    scope: &Scope,
    op: BinaryOp,
    all: bool,
    lhs: &Expr,
    array: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let (rl, lt, ra, at) = resolve_scalar_array_operands(scope, lhs, array, agg, params)?;
    // Different host types are reconciled by an implicit cast against the element type, as for `=`
    // (host-types.md §5.2).
    let (rl, lt, ra, at) = reconcile_host_array_comparison(scope, rl, lt, ra, at, params);
    let (rl, lt, ra, at) = float_array_operands(rl, lt, ra, at);
    // The right operand must be an array.
    let elem = match &at {
        ResolvedType::Array(e) => (**e).clone(),
        // A bare untyped NULL leaves the array type undeterminable — jed's polymorphic posture
        // (§11; the `unnest(NULL)` / §5 #6 precedent), a documented degenerate divergence from PG.
        ResolvedType::Null => {
            return Err(EngineError::new(
                SqlState::IndeterminateDatatype,
                "could not determine the array element type of a NULL ANY/ALL operand",
            ));
        }
        _ => {
            return Err(EngineError::new(
                SqlState::WrongObjectType,
                "op ANY/ALL (array) requires array on right side",
            ));
        }
    };
    // A row against an array of rows compares as records, which PostgreSQL's record comparison
    // rejects when a field pairs an integer or decimal with a float (no field cast there).
    dissimilar_float_fields(&lt, &elem)?;
    // `x` and the element type must be comparable; PG reports operator-not-found (42883) here, NOT
    // the bare 42804 a plain `int = text` raises — matching AF4's element-mismatch posture (§10.2).
    classify_comparable(&lt, &elem).map_err(|_| {
        EngineError::new(
            SqlState::UndefinedFunction,
            format!(
                "operator does not exist: {} {} {}",
                lt.type_name(),
                binary_op_symbol(op),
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
        _ => unreachable!("the parser only builds a Quantified node for a comparison operator"),
    };
    // A text quantifier compares under the left operand's derivation combined with the array's
    // (spec/design/collation.md §1); a conflict is 42P22.
    let collation = if lt == ResolvedType::Text && elem == ResolvedType::Text {
        let d = combine_deriv(
            derive_collation(scope, lhs)?,
            derive_collation(scope, array)?,
        )?;
        resolve_deriv(scope.catalog, d)?
    } else {
        None
    };
    let (elem_exact, elem_promoted) = match (ctx_of(&lt), ctx_of(&elem)) {
        (Some(l), Some(e)) => (l == e, l != e && array_point_promotable(l, e)),
        // Two values of one host type compare by body, so each element is a key point of the other.
        _ => (same_host_type(&lt, &elem), false),
    };
    Ok((
        RExpr::Quantified {
            op: cop,
            all,
            lhs: Box::new(rl),
            array: Box::new(ra),
            row_wise: false,
            elem_exact,
            elem_promoted,
            collation,
        },
        ResolvedType::Bool,
    ))
}

/// Resolve `width_bucket(operand, thresholds)` — the array-threshold variant (array-functions.md
/// §14), PostgreSQL's `width_bucket(anycompatible, anycompatiblearray)`. The two arguments pair with
/// the quantified comparisons' literal adaptation (`resolve_scalar_array_operands`), and the operand
/// must be COMPARABLE with the element type under jed's comparison matrix — jed's spelling of PG's
/// anycompatible unification (int × decimal promote; int or decimal × float meet at f64; date is a
/// strict island, the documented date.md §4 divergence). A non-array second argument or an incomparable
/// pair is 42883 (PG's function-does-not-exist); two bare untyped NULLs are 42P18 (jed's
/// polymorphic posture). A text pair compares under the combined collation (collation.md §1).
pub(crate) fn resolve_width_bucket_array(
    scope: &Scope,
    operand: &Expr,
    thresholds: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let (ro, ot, rt, tt) = resolve_scalar_array_operands(scope, operand, thresholds, agg, params)?;
    let elem = match &tt {
        ResolvedType::Array(e) => (**e).clone(),
        // A bare untyped NULL array takes its type from the operand (ELEM := the operand's type);
        // with a bare NULL operand too, ELEM is undeterminable.
        ResolvedType::Null => {
            if ot == ResolvedType::Null {
                return Err(EngineError::new(
                    SqlState::IndeterminateDatatype,
                    "could not determine the polymorphic type of width_bucket's arguments",
                ));
            }
            ot.clone()
        }
        _ => return Err(no_func_overload("width_bucket")),
    };
    // An integer or decimal beside float thresholds (or the reverse) meets at f64, the common type
    // (float.md §6).
    let (ro, ot, rt, elem) = if matches!(tt, ResolvedType::Array(_)) {
        let (ro, ot, rt, tt) = float_array_operands(ro, ot, rt, tt);
        let ResolvedType::Array(e) = tt else {
            unreachable!("float_array_operands keeps an array an array")
        };
        (ro, ot, rt, *e)
    } else {
        (ro, ot, rt, elem)
    };
    if matches!(ot, ResolvedType::Array(_)) || classify_comparable(&ot, &elem).is_err() {
        return Err(no_func_overload("width_bucket"));
    }
    let collation = if ot == ResolvedType::Text && elem == ResolvedType::Text {
        let d = combine_deriv(
            derive_collation(scope, operand)?,
            derive_collation(scope, thresholds)?,
        )?;
        resolve_deriv(scope.catalog, d)?
    } else {
        None
    };
    Ok((
        RExpr::WidthBucketArray {
            operand: Box::new(ro),
            thresholds: Box::new(rt),
            collation,
            immutable: true,
        },
        resolved_type_of(ScalarType::Int32),
    ))
}

/// PostgreSQL's "operator does not exist" (42883) for the binary operator `sym` over an operand
/// pair it has no implementation for (spec/design/error-fields.md §10.2): the error every operator
/// type mismatch reports, as PostgreSQL's operator lookup does.
pub(crate) fn no_operator(sym: &str, lt: &ResolvedType, rt: &ResolvedType) -> EngineError {
    EngineError::new(
        SqlState::UndefinedFunction,
        format!(
            "operator does not exist: {} {} {}",
            lt.type_name(),
            sym,
            rt.type_name()
        ),
    )
}

/// `no_operator` for a prefix operator.
pub(crate) fn no_prefix_operator(sym: &str, t: &ResolvedType) -> EngineError {
    EngineError::new(
        SqlState::UndefinedFunction,
        format!("operator does not exist: {} {}", sym, t.type_name()),
    )
}

/// The operator error for a pair `classify_comparable` rejected: its type mismatch is the
/// operator's 42883 (`no_operator`). An error the check decided otherwise — a row comparison of
/// unequal sizes (no hint), a non-comparable type's own 42883 — passes through.
pub(crate) fn comparison_operator_error(
    err: EngineError,
    sym: &str,
    lt: &ResolvedType,
    rt: &ResolvedType,
) -> EngineError {
    if err.state == SqlState::DatatypeMismatch && !err.hint_decided {
        no_operator(sym, lt, rt)
    } else {
        err
    }
}

/// PostgreSQL's operator name for a LIKE form: `~~`, `~~*`, `!~~`, `!~~*`.
pub(crate) fn like_operator_symbol(negated: bool, insensitive: bool) -> &'static str {
    match (negated, insensitive) {
        (false, false) => "~~",
        (false, true) => "~~*",
        (true, false) => "!~~",
        (true, true) => "!~~*",
    }
}

/// A regular-expression match's operator name: `~`, `~*`, `!~`, `!~*` (SIMILAR TO is `~` over the
/// translated pattern, as in PostgreSQL).
pub(crate) fn regex_operator_symbol(negated: bool, insensitive: bool) -> &'static str {
    match (negated, insensitive) {
        (false, false) => "~",
        (false, true) => "~*",
        (true, false) => "!~",
        (true, true) => "!~*",
    }
}

/// The infix symbol for a comparison/arithmetic `BinaryOp`, for an `operator does not exist`
/// message.
pub(crate) fn binary_op_symbol(op: BinaryOp) -> &'static str {
    match op {
        BinaryOp::Eq => "=",
        BinaryOp::Ne => "<>",
        BinaryOp::Lt => "<",
        BinaryOp::Gt => ">",
        BinaryOp::Le => "<=",
        BinaryOp::Ge => ">=",
        BinaryOp::Add => "+",
        BinaryOp::Sub => "-",
        BinaryOp::Mul => "*",
        BinaryOp::Div => "/",
        BinaryOp::Mod => "%",
        BinaryOp::And => "AND",
        BinaryOp::Or => "OR",
        BinaryOp::Concat => "||",
        BinaryOp::Contains => "@>",
        BinaryOp::ContainedBy => "<@",
        BinaryOp::Overlaps => "&&",
        BinaryOp::StrictlyLeft => "<<",
        BinaryOp::StrictlyRight => ">>",
        BinaryOp::NotExtendRight => "&<",
        BinaryOp::NotExtendLeft => "&>",
        BinaryOp::Adjacent => "-|-",
        BinaryOp::JsonGet => "->",
        BinaryOp::JsonGetText => "->>",
        BinaryOp::JsonGetPath => "#>",
        BinaryOp::JsonGetPathText => "#>>",
        BinaryOp::JsonHasKey => "?",
        BinaryOp::JsonHasAnyKey => "?|",
        BinaryOp::JsonHasAllKeys => "?&",
        BinaryOp::JsonDeletePath => "#-",
        BinaryOp::JsonPathExists => "@?",
        BinaryOp::JsonPathMatch => "@@",
    }
}

/// Resolve the `||` operator. A jsonb, bytea, or (with no array operand) text operand routes to its
/// own concatenation first (json-sql-functions.md §1; string-functions.md §4/§5); the array form
/// (array-functions.md §8) is overload resolution over the three anyarray `concat` catalog rows —
/// `(anyarray,anyarray)` [array_cat], `(anyarray,anyelement)` [array_append],
/// `(anyelement,anyarray)` [array_prepend] — tried IN CATALOG ORDER, first match wins. It is the operator spelling of the AF1 builders and reuses their kernels.
///
/// Two passes like `resolve_array_func`, with one deliberate difference: a **bare untyped NULL**
/// operand is left un-adapted. `match_poly` defers a bare NULL in an `anyarray` slot, so cat-first
/// makes `arr || NULL` / `NULL || arr` resolve to array_cat (the NULL array = identity), matching
/// PostgreSQL; adapting the bare NULL to a typed element would wrongly steer it into array_append.
pub(crate) fn resolve_concat(
    scope: &Scope,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let no_overload = || {
        EngineError::new(
            SqlState::UndefinedFunction,
            "operator does not exist: the || operands are not an array and a compatible element/array",
        )
    };

    // Pass 1: resolve both operands with no hint.
    let mut fl = resolve_first(scope, lhs, agg, params)?;
    let mut fr = resolve_first(scope, rhs, agg, params)?;
    // A bare parameter beside an array takes the array's type (array || array, api.md §5); an
    // element needs a cast, as in PostgreSQL.
    let (mut adopted_l, mut adopted_r) = (false, false);
    if matches!(fl.ty, ResolvedType::Array(_)) {
        if let Some(adopted) = adopt_container_param(scope, rhs, &fl.ty, params)? {
            fr = FirstPass::opaque(adopted);
            adopted_r = true;
        }
    } else if matches!(fr.ty, ResolvedType::Array(_))
        && let Some(adopted) = adopt_container_param(scope, lhs, &fr.ty, params)?
    {
        fl = FirstPass::opaque(adopted);
        adopted_l = true;
    }
    let (lt, rt) = (fl.ty.clone(), fr.ty.clone());
    // A TYPED text operand (not a bare string literal, which is PostgreSQL's `unknown` and adapts)
    // takes a jsonb or bytea `||` to text concatenation: PG resolves `jsonb || text` and
    // `bytea || text` to its `anynonarray || text` overloads (string-functions.md §5).
    let typed_text =
        |t: &ResolvedType, e: &Expr| matches!(t, ResolvedType::Text) && !is_string_literal(e);
    let any_typed_text = typed_text(&lt, lhs) || typed_text(&rt, rhs);
    // JSONB axis: a jsonb operand routes `||` to jsonb concat/merge (json-sql-functions.md §1, J6).
    if (matches!(lt, ResolvedType::Jsonb) || matches!(rt, ResolvedType::Jsonb)) && !any_typed_text {
        return resolve_jsonb_concat(scope, lhs, rhs, fl, fr, agg, params);
    }
    // BYTEA axis: a bytea operand with no array operand routes `||` to bytea concatenation
    // (string-functions.md §4). A bytea[] operand stays on the array overloads below.
    let is_bytea = |t: &ResolvedType| t.is_bytea();
    let is_array = |t: &ResolvedType| matches!(t, ResolvedType::Array(_));
    if (is_bytea(&lt) || is_bytea(&rt)) && !is_array(&lt) && !is_array(&rt) && !any_typed_text {
        return resolve_bytea_concat(scope, lhs, rhs, fl, fr, agg, params);
    }
    // TEXT axis: with no array operand, `||` is text concatenation when either operand is text, a
    // bare string literal, or an untyped NULL / parameter (string-functions.md §5). The other operand
    // renders through its text output (PG's anynonarray || text). Neither text-like (`1 || 2`) is
    // 42883.
    if !is_array(&lt) && !is_array(&rt) {
        return resolve_text_concat(scope, lhs, rhs, fl, fr, agg, params);
    }
    // The element hint comes from the FIRST operand that is an array (array-functions.md §5 #8).
    let hint = match (&lt, &rt) {
        (ResolvedType::Array(e), _) => elem_scalar_hint(e),
        (_, ResolvedType::Array(e)) => elem_scalar_hint(e),
        _ => None,
    };
    // Pass 2: re-resolve the NON-NULL operands with the hint so a bare literal element / untyped
    // `ARRAY[…]` adapts to the array's element type. A bare NULL (pass-1 type `Null`) is skipped —
    // it must stay untyped so the cat-first overload order matches PG (see the doc comment).
    let (mut rl, lt) = match hint {
        Some(s) if !matches!(lt, ResolvedType::Null) && !adopted_l => {
            re_resolve(scope, lhs, Some(s), fl, agg, params)?
        }
        _ => fl.into_pair(),
    };
    let (mut rr, rt) = match hint {
        Some(s) if !matches!(rt, ResolvedType::Null) && !adopted_r => {
            re_resolve(scope, rhs, Some(s), fr, agg, params)?
        }
        _ => fr.into_pair(),
    };

    // Try the three concat overloads in catalog order; the first whose slots unify wins.
    let tys = [lt, rt];
    // Only the polymorphic (anyarray-result) rows: `match_poly` ignores a concrete slot, so the
    // bytea row (routed above) must not take part.
    let overload = reserved_of(scope)
        .kind_rows("concat")
        .iter()
        .filter(|o| o.result == "anycompatiblearray")
        .find_map(|o| match_poly(o.arg_families, &tys).map(|elem| (o, elem)));
    let (desc, elem) = overload.ok_or_else(no_overload)?;
    let result = poly_result_type(desc.result, &elem)?;
    // An operand whose values must change to reach the common element type is cast (§2.1).
    if let Some(e) = &elem {
        let [lslot, rslot] = desc.arg_families else {
            unreachable!("a concat overload is binary")
        };
        rl = coerce_compatible_arg(rl, &tys[0], lslot, e);
        rr = coerce_compatible_arg(rr, &tys[1], rslot, e);
    }
    // The matched row's kernel (array_cat, array_append, array_prepend; builtin-registration.md §7
    // step 6c item 1 (b)); the operands stay in source order (array_prepend reads the element
    // first).
    let rk = reserved_of(scope).whole_kernel(desc);
    Ok((bind_binary_operator(rk, rl, rr, None, None), result))
}

/// Resolve the two operands of a binary operator, giving each adaptable literal the other
/// operand's type as context: a bare *integer* literal adopts the sibling's integer type (so
/// `small + 1` types `1` as i16, and `small + 100000` traps 22003 at resolve), and a
/// *string* literal adapts to a bytea sibling (decoding its hex or escape input — types.md §6/§13),
/// otherwise staying text. When the sibling offers no usable context, the literal defaults to
/// its own family and the caller's family check reports the mismatch. This does NOT enforce a
/// family — `resolve_int_pair`/arithmetic and `classify_comparable` (comparison) layer that on top.
/// Resolve a two-numeric scalar function (gcd/lcm) by reusing the arithmetic operand-pair
/// resolution (literal adaptation), then settling the result type. Both operands must be integer
/// or decimal (a float/other operand → 42883); the result is the promoted integer type when both
/// are integer, else `decimal` (an integer operand promotes, as PG does). The kernel reads the
/// result type to range-check an integer result (gcd's i64::MIN abs / lcm overflow).
pub(crate) fn resolve_int_or_decimal_pair(
    scope: &Scope,
    name: &str,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, RExpr, ScalarType)> {
    let (rl, lt, rr, rt) = resolve_operand_pair(scope, lhs, rhs, agg, params)?;
    if !decimal_argument(&lt) || !decimal_argument(&rt) {
        return Err(no_func_overload(name));
    }
    let result = if matches!(lt, ResolvedType::Decimal) || matches!(rt, ResolvedType::Decimal) {
        ScalarType::Decimal
    } else {
        promote(&lt, &rt)
    };
    Ok((rl, rr, result))
}

/// A non-NULL integer/decimal value as a `Decimal` (the integer→decimal promotion gcd/lcm/div use).
pub(crate) fn value_to_decimal(v: &Value) -> Decimal {
    match v {
        Value::Int(n) => Decimal::from_i64(*n),
        Value::Decimal(d) => d.clone(),
        _ => unreachable!("expected an integer or decimal value"),
    }
}

/// gcd of two i64 by the Euclidean algorithm, returning the NON-NEGATIVE result. `None` iff the
/// magnitude is `i64::MIN` (its abs overflows i64) — the caller maps that to 22003, like PG. The
/// `b == -1` guard avoids the `i64::MIN % -1` overflow (the remainder is always 0).
pub(crate) fn gcd_i64(mut a: i64, mut b: i64) -> Option<i64> {
    while b != 0 {
        let t = if b == -1 { 0 } else { a % b };
        a = b;
        b = t;
    }
    a.checked_abs()
}

/// gcd of two decimals by the Euclidean algorithm over `rem`, result NON-NEGATIVE at scale
/// max(sₐ, s_b) (PG numeric gcd). The values share a fixed scale through the chain, so it reduces
/// to an integer gcd on the coefficients and always terminates. The final pad to the target scale
/// is exact (the value's natural scale never exceeds it).
pub(crate) fn gcd_decimal(a: &Decimal, b: &Decimal) -> Result<Decimal> {
    let target = a.scale().max(b.scale());
    let (mut x, mut y) = (a.clone(), b.clone());
    while !y.is_zero() {
        let r = x.rem(&y)?;
        x = y;
        y = r;
    }
    Ok(x.abs().round_to_scale(target))
}

/// lcm of two i64, NON-NEGATIVE: |a/gcd · b|, with checked arithmetic. `None` on i64 overflow
/// (the product, or the final abs) — the caller maps that (or an out-of-result-type magnitude) to
/// 22003, like PG. lcm(_, 0) = 0 (no division by the gcd, which would be 0).
pub(crate) fn lcm_i64(a: i64, b: i64) -> Option<i64> {
    if a == 0 || b == 0 {
        return Some(0);
    }
    let g = gcd_i64(a, b)?; // ≥ 1 for nonzero operands
    let prod = (a / g).checked_mul(b)?;
    prod.checked_abs()
}

/// lcm of two decimals, NON-NEGATIVE at scale max(sₐ, s_b): |a/gcd · b| (the a/gcd division is
/// exact). lcm(_, 0) = 0. A magnitude over the decimal value cap traps 22003 via the mul.
pub(crate) fn lcm_decimal(a: &Decimal, b: &Decimal) -> Result<Decimal> {
    let target = a.scale().max(b.scale());
    if a.is_zero() || b.is_zero() {
        return Ok(Decimal::zero(target));
    }
    let g = gcd_decimal(a, b)?;
    let prod = a.div(&g)?.mul(b)?;
    Ok(prod.abs().round_to_scale(target))
}

/// The 2201G raised by width_bucket for a bad count / equal-or-nonfinite bounds.
pub(crate) fn width_bucket_err(detail: &str) -> EngineError {
    EngineError::new(SqlState::InvalidArgumentForWidthBucketFunction, detail)
}

/// The MINIMUM scale that represents `d` exactly — its display scale minus trailing fractional zeros
/// (decimal.md, the shared engine of min_scale/trim_scale). Reduces the scale one step at a time:
/// round_to_scale(t-1) equals the value iff the digit at scale t is zero (otherwise it rounds,
/// changing the value), so the loop stops at the first non-zero fractional digit. Zero → 0.
pub(crate) fn min_scale_of(d: &Decimal) -> u32 {
    if d.is_zero() {
        return 0;
    }
    let mut t = d.scale();
    while t > 0 && d.round_to_scale(t - 1).cmp_value(d) == std::cmp::Ordering::Equal {
        t -= 1;
    }
    t
}

/// width_bucket over numerics (spec/functions/catalog.toml): floor((operand−low)·count/(high−low))
/// + 1, with 0 below low / count+1 at-or-above high, and the reversed (low > high) range. The bucket
/// is an EXACT truncated decimal quotient (all-positive in range, so trunc == floor). Returns the raw
/// index (the caller range-checks it to int4). `count > 0` is checked by the caller.
pub(crate) fn width_bucket_numeric(
    op: &Decimal,
    low: &Decimal,
    high: &Decimal,
    count: i64,
) -> Result<i64> {
    use std::cmp::Ordering;
    let cmp_bounds = low.cmp_value(high);
    if cmp_bounds == Ordering::Equal {
        return Err(width_bucket_err("lower bound cannot equal upper bound"));
    }
    let count_dec = Decimal::from_i64(count);
    // floor((hi_num − lo_num)·count / (hi_den − lo_den)), all operands ≥ 0 in range (trunc == floor).
    let bucket =
        |hi_num: &Decimal, lo_num: &Decimal, hi_den: &Decimal, lo_den: &Decimal| -> Result<i64> {
            // Only the bucket index is a result value. The differences and scaled
            // numerator may exceed numeric's value cap even for valid inputs.
            let num = hi_num.add_uncapped(&lo_num.neg()).mul_exact(&count_dec);
            let den = hi_den.add_uncapped(&lo_den.neg());
            // The quotient lies in [0, count). Search it with exact products:
            // this avoids long division over a near-limit decimal denominator.
            let (mut left, mut right) = (0, count);
            while right - left > 1 {
                let mid = left + (right - left) / 2;
                if den.mul_exact(&Decimal::from_i64(mid)).cmp_value(&num) != Ordering::Greater {
                    left = mid;
                } else {
                    right = mid;
                }
            }
            Ok(left + 1)
        };
    if cmp_bounds == Ordering::Less {
        // ascending low < high
        if op.cmp_value(low) == Ordering::Less {
            Ok(0)
        } else if op.cmp_value(high) != Ordering::Less {
            Ok(count.saturating_add(1))
        } else {
            bucket(op, low, high, low)
        }
    } else {
        // descending low > high
        if op.cmp_value(low) == Ordering::Greater {
            Ok(0)
        } else if op.cmp_value(high) != Ordering::Greater {
            Ok(count.saturating_add(1))
        } else {
            bucket(low, op, low, high)
        }
    }
}

/// width_bucket over f64 (spec/functions/catalog.toml): the same index in binary64 (a single
/// correctly-rounded chain, so cross-core identical). A NaN operand/bound → 2201G; a non-finite
/// bound → 2201G (the operand may be ±Inf, handled by the comparisons). Returns the raw index.
pub(crate) fn width_bucket_float(op: f64, low: f64, high: f64, count: i64) -> Result<i64> {
    if op.is_nan() || low.is_nan() || high.is_nan() {
        return Err(width_bucket_err(
            "operand, lower bound, and upper bound cannot be NaN",
        ));
    }
    if !low.is_finite() || !high.is_finite() {
        return Err(width_bucket_err("lower and upper bounds must be finite"));
    }
    if low == high {
        return Err(width_bucket_err("lower bound cannot equal upper bound"));
    }
    let cf = count as f64;
    // The interior bucket (PG width_bucket_float8): floor(fraction · count) + 1, where the
    // fraction is (op − lo) / (hi − lo) for the near bound lo. When hi − lo overflows to ±Infinity
    // (bounds of opposite sign near the f64 limit) the halves are used instead — (op/2 − lo/2) /
    // (hi/2 − lo/2) — which cannot overflow; and a fraction that rounds up to 1.0 is clamped back
    // to `count` (it would otherwise claim the past-the-end bucket for an operand inside the range).
    let interior = |lo: f64, hi: f64| -> i64 {
        let frac = if (hi - lo).is_infinite() {
            (op / 2.0 - lo / 2.0) / (hi / 2.0 - lo / 2.0)
        } else {
            (op - lo) / (hi - lo)
        };
        let r = ((frac * cf).floor() as i64).saturating_add(1);
        r.min(count)
    };
    let idx = if low < high {
        if op < low {
            0
        } else if op >= high {
            count.saturating_add(1)
        } else {
            interior(low, high)
        }
    } else if op > low {
        0
    } else if op <= high {
        count.saturating_add(1)
    } else {
        interior(low, high)
    };
    Ok(idx)
}

pub(crate) fn resolve_operand_pair(
    scope: &Scope,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType, RExpr, ResolvedType)> {
    let lhs_lit = is_adaptable_operand(lhs);
    let rhs_lit = is_adaptable_operand(rhs);
    // Few temporaries on purpose: this frame is on the recursive path of every operator chain
    // (spec/design/cost.md §7.1).
    if lhs_lit && !rhs_lit {
        // The adaptable LHS takes its context from the RHS, so the RHS resolves first.
        let (rr, rt) = resolve(scope, rhs, None, agg, params)?;
        let (rl, lt) = resolve_adapted(scope, lhs, &rt, agg, params)?;
        return Ok((rl, lt, rr, rt));
    }
    // Two bare adaptable operands have no column context: each numeric literal keeps its own type
    // (types.md §6), a bind parameter its literal sibling's (else i64); a string literal stays text
    // (no bytea context).
    let lhs_ctx = if lhs_lit {
        Some(literal_pair_hint(lhs, rhs))
    } else {
        None
    };
    let (rl, lt) = resolve(scope, lhs, lhs_ctx, agg, params)?;
    let (rr, rt) = if rhs_lit && !lhs_lit {
        resolve_adapted(scope, rhs, &lt, agg, params)?
    } else if lhs_lit {
        resolve(scope, rhs, Some(literal_pair_hint(rhs, lhs)), agg, params)?
    } else {
        resolve(scope, rhs, None, agg, params)?
    };
    Ok((rl, lt, rr, rt))
}

/// Resolve the operand pair of an arithmetic or comparison operator (`+ - * / %`, `= <> < <= > >=`,
/// IS [NOT] DISTINCT FROM and the forms built on `=`) as PostgreSQL types it
/// (builtin-registration.md §8 item 14): a numeric literal keeps its own type rather than its
/// sibling's width — an integer literal is i32, or i64 when it does not fit (PostgreSQL's int4 and
/// int8), a decimal literal decimal — and the operator's per-pair registration runs at the pair as
/// written (`i16col + 1` is int2 + int4, an i32). A numeric literal beside a float enters the float
/// island as f64, the cheaper of its two literal rows (compare.toml), so `f32col = 1.1` is f32 = f64
/// as PostgreSQL's float48eq is. An unknown operand (a bind parameter, a string literal) assumes the
/// other operand's type, a parameter beside a numeric literal that literal's type.
pub(crate) fn resolve_operator_operands(
    scope: &Scope,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType, RExpr, ResolvedType)> {
    // Few temporaries on purpose: this frame is on the recursive path of every operator chain
    // (spec/design/cost.md §7.1).
    if !is_adaptable_operand(lhs) {
        let l = resolve(scope, lhs, None, agg, params)?;
        return resolve_operator_operands_with_lhs(scope, l, rhs, agg, params);
    }
    if !is_adaptable_operand(rhs) {
        let (rr, rt) = resolve(scope, rhs, None, agg, params)?;
        let (rl, lt) = resolve_operator_operand(scope, lhs, &rt, agg, params)?;
        return Ok((rl, lt, rr, rt));
    }
    // Two adaptable operands: each numeric literal takes its own type, and a parameter the other
    // operand's literal type; a parameter beside a parameter or a string literal keeps the i64
    // default.
    let (rl, lt) = resolve(scope, lhs, Some(literal_pair_hint(lhs, rhs)), agg, params)?;
    let (rr, rt) = resolve(scope, rhs, Some(literal_pair_hint(rhs, lhs)), agg, params)?;
    Ok((rl, lt, rr, rt))
}

/// [`resolve_operator_operands`] for a non-adaptable LHS already resolved (with no hint) to
/// `(rl, lt)`.
#[inline(never)]
pub(crate) fn resolve_operator_operands_with_lhs(
    scope: &Scope,
    (rl, lt): (RExpr, ResolvedType),
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType, RExpr, ResolvedType)> {
    let (rr, rt) = if is_adaptable_operand(rhs) {
        resolve_operator_operand(scope, rhs, &lt, agg, params)?
    } else {
        resolve(scope, rhs, None, agg, params)?
    };
    Ok((rl, lt, rr, rt))
}

/// Resolve an adaptable operand `e` of an arithmetic or comparison operator whose other operand has
/// type `other` ([`resolve_operator_operands`]): a bare parameter facing a container takes the
/// container's type (api.md §5); otherwise `e` resolves with [`operator_operand_hint`]'s type.
#[inline(never)]
fn resolve_operator_operand(
    scope: &Scope,
    e: &Expr,
    other: &ResolvedType,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    match adopt_container_param(scope, e, other, params)? {
        Some(adopted) => Ok(adopted),
        None => resolve(scope, e, operator_operand_hint(e, other), agg, params),
    }
}

/// The type an adaptable operand `e` of an arithmetic or comparison operator takes beside an operand
/// of type `other` ([`resolve_operator_operands`]): an integer literal beside an integer or a NULL is
/// i32 or i64 by its value, a numeric literal beside a float f64; anything else assumes the other
/// operand's type ([`ctx_of`]).
pub(crate) fn operator_operand_hint(e: &Expr, other: &ResolvedType) -> Option<ScalarType> {
    match (e, other) {
        (Expr::Literal(Literal::Int(_) | Literal::Decimal(_), _), ResolvedType::Float(_)) => {
            Some(ScalarType::Float64)
        }
        (Expr::Literal(Literal::Int(v), _), ResolvedType::Int(_) | ResolvedType::Null) => {
            Some(integer_literal_type(*v))
        }
        _ => ctx_of(other),
    }
}

/// The type adaptable operand `e` takes beside the adaptable operand `other`
/// ([`resolve_operator_operands`]): an integer literal its own type; a parameter an integer or
/// decimal literal sibling's type; anything else the i64 default (a decimal or string literal
/// ignores it).
fn literal_pair_hint(e: &Expr, other: &Expr) -> ScalarType {
    match (e, other) {
        (Expr::Literal(Literal::Int(v), _), _) => integer_literal_type(*v),
        (Expr::Param(_, _), Expr::Literal(Literal::Int(v), _)) => integer_literal_type(*v),
        (Expr::Param(_, _), Expr::Literal(Literal::Decimal(_), _)) => ScalarType::Decimal,
        _ => ScalarType::Int64,
    }
}

/// The type PostgreSQL gives an integer literal of value `v`: int4 when it fits, else int8 (a
/// magnitude beyond i64 never lexes, grammar.md §4).
pub(crate) fn integer_literal_type(v: i64) -> ScalarType {
    if ScalarType::Int32.in_range(v) {
        ScalarType::Int32
    } else {
        ScalarType::Int64
    }
}

/// Resolve the adaptable operand `e` against its sibling's type `sibling`: a bare parameter facing
/// a container takes the container's type (api.md §5); otherwise `e` adapts to `ctx_of(sibling)`.
#[inline(never)]
fn resolve_adapted(
    scope: &Scope,
    e: &Expr,
    sibling: &ResolvedType,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    match adopt_container_param(scope, e, sibling, params)? {
        Some(adopted) => Ok(adopted),
        None => resolve(scope, e, ctx_of(sibling), agg, params),
    }
}

/// Resolve the operand pair of a text-only operator (LIKE/ILIKE, the regex matches): as
/// [`resolve_operand_pair`], except a bind parameter operand adopts `text`, the only operand type
/// the operator declares, whatever its sibling (`'x%' LIKE $1`, `$1 LIKE $2` — api.md §5).
pub(crate) fn resolve_text_operand_pair(
    scope: &Scope,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType, RExpr, ResolvedType)> {
    let lhs_param = matches!(lhs, Expr::Param(_, _));
    let rhs_param = matches!(rhs, Expr::Param(_, _));
    if !lhs_param && !rhs_param {
        let (rl, lt, rr, rt) = resolve_operand_pair(scope, lhs, rhs, agg, params)?;
        // A string literal beside a bpchar operand stays text: the pattern of a bpchar LIKE /
        // regex is text, PostgreSQL's bpcharlike(bpchar, text) (bpchar.md §7).
        let as_text = |e: &Expr, node: RExpr, t: ResolvedType| match e {
            Expr::Literal(Literal::Text(s), _) if t == ResolvedType::Bpchar => {
                (RExpr::ConstText(s.clone()), ResolvedType::Text)
            }
            _ => (node, t),
        };
        let (rl, lt) = as_text(lhs, rl, lt);
        let (rr, rt) = as_text(rhs, rr, rt);
        return Ok((rl, lt, rr, rt));
    }
    let text = Some(ScalarType::Text);
    let (rl, lt) = resolve(scope, lhs, if lhs_param { text } else { None }, agg, params)?;
    let (rr, rt) = resolve(scope, rhs, if rhs_param { text } else { None }, agg, params)?;
    Ok((rl, lt, rr, rt))
}

/// Whether `e` is an *adaptable operand* — one that takes its type from its sibling: an integer
/// or string literal, or a bind parameter `$N` (spec/design/api.md §5). NULL, boolean, and
/// decimal literals do not take a sibling's context here.
pub(crate) fn is_adaptable_operand(e: &Expr) -> bool {
    matches!(
        e,
        Expr::Literal(Literal::Int(_), _)
            | Expr::Literal(Literal::Decimal(_), _)
            | Expr::Literal(Literal::Text(_), _)
            | Expr::Param(_, _)
    )
}

/// The context type a sibling operand offers an adaptable operand. For an integer literal this
/// is the integer width it adopts; for a string literal, `bytea`/`text` (so it can decode the hex
/// input; a host sibling, the preloaded uuid among them, reads a literal by its input on the host
/// path instead — host-types.md §2.2); a bind parameter additionally adopts a `decimal`/`boolean` sibling (a
/// literal ignores those — its arm keeps i64/text — so widening the mapping is safe). Only a
/// bare NULL offers no context.
pub(crate) fn ctx_of(ty: &ResolvedType) -> Option<ScalarType> {
    match ty {
        ResolvedType::Int(t) => Some(*t),
        ResolvedType::Text => Some(ScalarType::Text),
        // A bpchar sibling adapts a string literal (and a parameter) to bpchar (bpchar.md §5).
        ResolvedType::Bpchar => Some(ScalarType::Bpchar),
        ResolvedType::Bool => Some(ScalarType::Bool),
        ResolvedType::Decimal => Some(ScalarType::Decimal),
        // A json/jsonb sibling offers its type so a string literal parses as that type.
        ResolvedType::Json => Some(ScalarType::Json),
        ResolvedType::JsonPath => Some(ScalarType::JsonPath),
        ResolvedType::Jsonb => Some(ScalarType::Jsonb),
        ResolvedType::Null => None,
        // A composite/array/range sibling offers no scalar adaptation context.
        // An enum sibling adapts a string literal through `adopt_container_param` instead.
        ResolvedType::Composite(_)
        | ResolvedType::Array(_)
        | ResolvedType::Range(_)
        | ResolvedType::Enum(_) => None,
        // A preloaded type offers the scalar its family names (uuid, bytea), so a sibling literal or
        // ARRAY[…] adapts to it as to a built-in type (host-types.md §2.2); a registered host type
        // offers none.
        ResolvedType::Host(h) => h.family_scalar(),
        // A datetime sibling offers its type so a string literal parses as that datetime.
        ResolvedType::Timestamp => Some(ScalarType::Timestamp),
        ResolvedType::Timestamptz => Some(ScalarType::Timestamptz),
        // A date sibling offers its type so a string literal parses as a date.
        ResolvedType::Date => Some(ScalarType::Date),
        // A time sibling offers its type so a string literal parses as a time (time.md §5).
        ResolvedType::Time => Some(ScalarType::Time),
        // An interval sibling offers its type so a string literal parses as an interval.
        ResolvedType::Interval => Some(ScalarType::Interval),
        // A float sibling offers its width so an integer/decimal literal ADAPTS to a float
        // context (decimal/int → float at the sibling's width — spec/design/float.md §4). A bare
        // string literal does NOT adapt to a float sibling (its Literal::Text arm keeps it text),
        // so widening the mapping is safe.
        ResolvedType::Float(st) => Some(*st),
    }
}

/// Require that an arithmetic operand is numeric (integer or decimal, or NULL); a boolean,
/// text, or bytea operand is a 42804 type error.
/// The result type of a temporal `+`/`-` (spec/design/interval.md §5), or `None` when neither
/// operand is temporal (interval / timestamp / timestamptz) — then arithmetic falls through to
/// the numeric path. `Some(Err)` is a temporal operand in an unsupported combination (42804). A
/// NULL operand adopts the other side's temporal type (so `timestamp ± NULL` types as timestamp
/// and evaluates to NULL).
pub(crate) fn temporal_arith_result(
    op: BinaryOp,
    lt: &ResolvedType,
    rt: &ResolvedType,
) -> Option<Result<ScalarType>> {
    use ResolvedType as R;
    let temporal = |t: &R| matches!(t, R::Interval | R::Timestamp | R::Timestamptz);
    if !temporal(lt) && !temporal(rt) {
        return None;
    }
    let l = if matches!(lt, R::Null) { rt } else { lt };
    let r = if matches!(rt, R::Null) { lt } else { rt };
    use BinaryOp::{Add, Sub};
    let st = match (op, l, r) {
        (Add | Sub, R::Interval, R::Interval) => ScalarType::Interval,
        (Add, R::Timestamp, R::Interval)
        | (Add, R::Interval, R::Timestamp)
        | (Sub, R::Timestamp, R::Interval) => ScalarType::Timestamp,
        (Add, R::Timestamptz, R::Interval)
        | (Add, R::Interval, R::Timestamptz)
        | (Sub, R::Timestamptz, R::Interval) => ScalarType::Timestamptz,
        (Sub, R::Timestamp, R::Timestamp) | (Sub, R::Timestamptz, R::Timestamptz) => {
            ScalarType::Interval
        }
        _ => {
            return Some(Err(type_error(
                "unsupported operand types for temporal arithmetic",
            )));
        }
    };
    Some(Ok(st))
}

/// Whether a `timestamptz ± interval` pair (either order) never consults the session zone: its
/// interval operand is a constant with zero months and days (a pure microsecond shift on the
/// instant), so the expression depends on its arguments only (index-dependencies.md). A constant
/// with a calendar field, or any non-constant interval, consults the session zone at eval
/// (interval.md §5).
pub(crate) fn zoneless_interval_shift(rl: &RExpr, rr: &RExpr) -> bool {
    [rl, rr]
        .iter()
        .any(|e| matches!(e, RExpr::ConstInterval(iv) if iv.months == 0 && iv.days == 0))
}

/// The result type of a `date` arithmetic operator (spec/design/date.md §6): `date ± integer →
/// date`, `integer + date → date` (Add commutes; an integer of any width — the family matches
/// i16/i32/i64), `date − date → i32` (the count of days between, PG's int4), and `date ± interval
/// → timestamp` (the date widens to midnight, then the timestamp ± interval calendar shift — PG:
/// `date + interval` is a `timestamp`, not a date). `interval + date` commutes (Add only); there
/// is no `integer − date` nor `interval − date`. Any other combination involving a date is a
/// 42804 (PG reports "operator does not exist"; jed uses the datatype-mismatch code its other
/// arithmetic type errors use). A bare untyped NULL partner is NOT adopted — `date ± NULL` is a
/// 42804 (PG rejects the ambiguous form too); a typed NULL keeps its family and resolves here.
pub(crate) fn date_arith_result(
    op: BinaryOp,
    lt: &ResolvedType,
    rt: &ResolvedType,
) -> Result<ScalarType> {
    use BinaryOp::{Add, Sub};
    use ResolvedType as R;
    let st = match (op, lt, rt) {
        (Add, R::Date, R::Int(_)) | (Add, R::Int(_), R::Date) | (Sub, R::Date, R::Int(_)) => {
            ScalarType::Date
        }
        (Sub, R::Date, R::Date) => ScalarType::Int32,
        (Add, R::Date, R::Interval) | (Add, R::Interval, R::Date) | (Sub, R::Date, R::Interval) => {
            ScalarType::Timestamp
        }
        _ => return Err(type_error("unsupported operand types for date arithmetic")),
    };
    Ok(st)
}

/// The result type of a `time` arithmetic operator (spec/design/time.md §6). A bare NULL partner
/// takes the type PostgreSQL's unknown-literal resolution picks: `time + NULL` / `NULL + time` is
/// `time ± interval` (→ time), `time − NULL` / `NULL − time` is `time − time` (→ interval).
pub(crate) fn time_arith_result(
    op: BinaryOp,
    lt: &ResolvedType,
    rt: &ResolvedType,
) -> Result<ScalarType> {
    use BinaryOp::{Add, Sub};
    use ResolvedType as R;
    let st = match (op, lt, rt) {
        (Sub, R::Time, R::Time | R::Null) | (Sub, R::Null, R::Time) => ScalarType::Interval,
        (Add, R::Time, R::Interval | R::Null)
        | (Add, R::Interval | R::Null, R::Time)
        | (Sub, R::Time, R::Interval) => ScalarType::Time,
        (Add, R::Date, R::Time) | (Add, R::Time, R::Date) => ScalarType::Timestamp,
        _ => return Err(type_error("unsupported operand types for time arithmetic")),
    };
    Ok(st)
}

/// The result type of an interval `×÷` number (spec/design/interval.md §5): PostgreSQL's single
/// `interval * float8`, `float8 * interval` and `interval / float8`, which an integer or decimal
/// factor reaches by its implicit cast to f64 (and an f32 by widening). `None` when no interval is
/// involved (or the op is not `*`/`/`). A NULL operand counts as a numeric partner (propagates).
/// `number / interval` and `interval × interval` return `None` here and fall to the ±-only
/// temporal rule, which reports the 42804.
pub(crate) fn interval_scale_result(
    op: BinaryOp,
    lt: &ResolvedType,
    rt: &ResolvedType,
) -> Option<Result<ScalarType>> {
    use ResolvedType as R;
    let l_iv = matches!(lt, R::Interval);
    let r_iv = matches!(rt, R::Interval);
    if !l_iv && !r_iv {
        return None;
    }
    let numeric = |t: &R| matches!(t, R::Int(_) | R::Decimal | R::Float(_) | R::Null);
    match op {
        BinaryOp::Mul if (l_iv && numeric(rt)) || (r_iv && numeric(lt)) => {
            Some(Ok(ScalarType::Interval))
        }
        BinaryOp::Div if l_iv && numeric(rt) => Some(Ok(ScalarType::Interval)),
        _ => None,
    }
}

pub(crate) fn require_numeric_operand(ty: &ResolvedType) -> Result<()> {
    match ty {
        ResolvedType::Int(_) | ResolvedType::Decimal | ResolvedType::Null => Ok(()),
        // Float never reaches here as an operand of an arithmetic pair (a float pair, or an
        // integer or decimal cast to f64 beside one, is routed before this).
        ResolvedType::Bool
        | ResolvedType::Text
        | ResolvedType::Bpchar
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
        | ResolvedType::Host(_) => Err(type_error("arithmetic operators require numeric operands")),
    }
}

/// Require that a comparison operand pair is comparable (spec/types/compare.toml): both
/// numeric (integer and/or decimal — the integer promotes to decimal), both text, both
/// boolean, or both bytea (NULL counts as any). A cross-family pair (numeric/text,
/// boolean/non-boolean, bytea/non-bytea, …) is a 42804 type error — comparison is overloaded
/// across these families but never compares across them.
pub(crate) fn classify_comparable(lt: &ResolvedType, rt: &ResolvedType) -> Result<()> {
    use ResolvedType::{
        Array, Bool, Composite, Date, Decimal, Float, Int, Interval, Jsonb, Null, Range, Text,
        Timestamp, Timestamptz,
    };
    match (lt, rt) {
        // json is NOT comparable: PostgreSQL ships no btree/hash operator class for `json`, so jed
        // matches it (spec/design/json.md §5). ANY json comparison — even json × json, json × jsonb,
        // or json × a bare NULL — is `42883` (operator does not exist), distinct from the
        // cross-family `42804` other types use. Must precede the jsonb arms so json × jsonb is 42883.
        // jsonpath (jsonpath.md §1) and a host type registered not comparable (host-types.md §2.3)
        // answer the same way: the rule is the type's `equality = "none"` (layout-classes.md §13.3).
        _ if !lt.equatable() || !rt.equatable() => {
            let t = if lt.equatable() { rt } else { lt };
            Err(EngineError::new(
                SqlState::UndefinedFunction,
                format!(
                    "operator does not exist: {} is not comparable",
                    t.type_name()
                ),
            ))
        }
        // An enum compares only with a value of its own enum type (or a bare NULL), by sort key.
        // Another enum type or any typed non-enum operand is `42883` — PostgreSQL's "operator does
        // not exist: mood = text" (spec/design/enum.md §6), not jed's cross-family 42804.
        (ResolvedType::Enum(a), ResolvedType::Enum(b)) if a.name == b.name => Ok(()),
        (ResolvedType::Enum(_), Null) | (Null, ResolvedType::Enum(_)) => Ok(()),
        (ResolvedType::Enum(_), _) | (_, ResolvedType::Enum(_)) => Err(EngineError::new(
            SqlState::UndefinedFunction,
            format!(
                "operator does not exist: {} = {}",
                lt.type_name(),
                rt.type_name()
            ),
        )),
        // jsonb IS comparable — PostgreSQL's total btree order (spec/design/json.md §5) — but only
        // with another jsonb (or a bare NULL). jsonb vs any other family is `42804` (jed's
        // cross-family convention, like uuid/bytea/range; a documented divergence from PG's 42883).
        (Jsonb, Jsonb) | (Jsonb, Null) | (Null, Jsonb) => Ok(()),
        (Jsonb, _) | (_, Jsonb) => Err(type_error(
            "cannot compare a jsonb value with a value of a different type",
        )),
        // Range comparison is the PG `range_cmp` total order (spec/design/ranges.md §6). Two ranges
        // are comparable iff they are over the **same element type** — `i32range × i32range` only,
        // never `i32range × i64range` or `i32range × i32` (no implicit cross-element range
        // comparison this slice; stricter than the int↔bigint scalar case, so the element
        // `ResolvedType`s must be *equal*, not merely comparable). A bare NULL is always comparable.
        (Range(_), Null) | (Null, Range(_)) => Ok(()),
        (Range(a), Range(b)) if a == b => Ok(()),
        (Range(_), Range(_)) => Err(type_error(
            "cannot compare ranges of different element types",
        )),
        (Range(_), _) | (_, Range(_)) => Err(type_error(
            "cannot compare a range value with a value of a different type",
        )),
        // Array comparison is element-wise (spec/design/array.md §5): two arrays are comparable iff
        // they share the SAME element type. Any other pair (i32[] × i64[], f32[] × f64[], i32[] ×
        // decimal[]) is 42883, even where the scalar pair is comparable — PostgreSQL has no
        // cross-element-type array operator. The element pair is still classified, so a json[]
        // stays 42883. A bare NULL is always comparable; an array vs any non-array is 42804.
        (Array(_), Null) | (Null, Array(_)) => Ok(()),
        (Array(a), Array(b)) if a == b => classify_comparable(a, b),
        (Array(_), Array(_)) => Err(type_error(
            "cannot compare arrays of different element types",
        )),
        (Array(_), _) | (_, Array(_)) => Err(type_error(
            "cannot compare an array value with a value of a different type",
        )),
        // Composite comparison is element-wise row comparison (spec/design/composite.md §5): two
        // composites are comparable iff they have the SAME field count and each corresponding
        // field pair is itself comparable (recursively — a nested composite recurses here, an
        // anonymous `ROW(…)` compares against a same-shape named type). A bare NULL is always
        // comparable (the comparison is unknown). A composite vs any non-composite, or a row-size
        // mismatch, or an incomparable field pair, is 42804.
        (Composite(_), Null) | (Null, Composite(_)) => Ok(()),
        (Composite(a), Composite(b)) => {
            if a.fields.len() != b.fields.len() {
                // PostgreSQL's row comparison of unequal sizes is a different error (42601), with
                // no operator hint (spec/design/error-fields.md §11.7).
                return Err(type_error("cannot compare rows of different sizes").no_hint());
            }
            for ((_, fa), (_, fb)) in a.fields.iter().zip(b.fields.iter()) {
                classify_comparable(fa, fb)?;
            }
            Ok(())
        }
        (Composite(_), _) | (_, Composite(_)) => Err(type_error(
            "cannot compare a composite value with a value of a different type",
        )),
        // Float compares with float (either width — a mixed-width pair promotes to f64 first,
        // compare.toml `max-rank`), with an integer or decimal (its implicit cast to f64 —
        // spec/design/float.md §6; a resolved operator casts first, a row or record field compares
        // by value), or with a bare NULL; float vs any other family is a 42804.
        (Float(_), Float(_)) => Ok(()),
        (Float(_), Int(_) | Decimal) | (Int(_) | Decimal, Float(_)) => Ok(()),
        (Float(_), Null) | (Null, Float(_)) => Ok(()),
        (Float(_), _) | (_, Float(_)) => Err(type_error(
            "cannot compare a float value with a value of a different type",
        )),
        // interval compares only within its own family (or with a bare NULL), by the canonical
        // span (spec/design/interval.md §2). interval vs any other family is a 42804.
        (Interval, Interval) => Ok(()),
        (Interval, Null) | (Null, Interval) => Ok(()),
        (Interval, _) | (_, Interval) => Err(type_error(
            "cannot compare an interval value with a value of a different type",
        )),
        // timestamp / timestamptz compare only within their own family (or with a bare NULL).
        // A mixed timestamp × timestamptz pair — or a datetime vs any other family — would need
        // a zone, so it is a 42804 type error (spec/design/timestamp.md §5).
        (Timestamp, Timestamp) | (Timestamptz, Timestamptz) => Ok(()),
        (Timestamp, Null) | (Null, Timestamp) | (Timestamptz, Null) | (Null, Timestamptz) => Ok(()),
        (Timestamp, _) | (_, Timestamp) | (Timestamptz, _) | (_, Timestamptz) => Err(type_error(
            "cannot compare a timestamp value with a value of a different type",
        )),
        // date compares only within its own family (or with a bare NULL), by the i32 day count
        // (spec/design/date.md §4). date vs any other family — including timestamp, which would
        // need a cast (a documented divergence from PG) — is a 42804.
        (Date, Date) => Ok(()),
        (Date, Null) | (Null, Date) => Ok(()),
        (Date, _) | (_, Date) => Err(type_error(
            "cannot compare a date value with a value of a different type",
        )),
        // time compares only within its own family (or with a bare NULL), by the µs count
        // (spec/design/time.md §5). time vs any other family is a 42804.
        (ResolvedType::Time, ResolvedType::Time | Null) | (Null, ResolvedType::Time) => Ok(()),
        (ResolvedType::Time, _) | (_, ResolvedType::Time) => Err(type_error(
            "cannot compare a time value with a value of a different type",
        )),
        // bpchar compares with bpchar (trailing spaces stripped) and with text (the bpchar side
        // promoted to text — compare.toml `promote-to-text`, bpchar.md §5), or a bare NULL. Any
        // other family is a 42804.
        (ResolvedType::Bpchar, ResolvedType::Bpchar | Text | Null)
        | (Text | Null, ResolvedType::Bpchar) => Ok(()),
        (ResolvedType::Bpchar, _) | (_, ResolvedType::Bpchar) => Err(type_error(
            "cannot compare a bpchar value with a value of a different type",
        )),
        // Boolean compares only with boolean (or NULL); boolean with a number/text/bytea is a mismatch.
        (Bool, Int(_))
        | (Int(_), Bool)
        | (Bool, Text)
        | (Text, Bool)
        | (Bool, Decimal)
        | (Decimal, Bool)
        | (Bool, ResolvedType::Host(_))
        | (ResolvedType::Host(_), Bool) => Err(type_error(
            "cannot compare a boolean value with a non-boolean value",
        )),
        (Int(_), Text) | (Text, Int(_)) | (Decimal, Text) | (Text, Decimal) => Err(type_error(
            "cannot compare a text value with a numeric value",
        )),
        // bytea (the preloaded type, layout-classes.md §13.7) compares only with bytea (or NULL);
        // bytea with a number, text, or another host type (uuid among them) is a mismatch, reported
        // before the host-type check below. Every other family is caught above.
        (l, r) if l.is_bytea() != r.is_bytea() && *l != Null && *r != Null => Err(type_error(
            "cannot compare a bytea value with a non-bytea value",
        )),
        // A host type (bytea and uuid among them, the preloaded ones — host-types.md §2.2) is an
        // island (layout-classes.md §13.1): it compares only with its own type (an implicit cast
        // reconciles two host types before this check, host-types.md §5.2) or a bare NULL;
        // anything else is jed's cross-family 42804 (the families above report their own message),
        // naming the preloaded operand of a pair if there is one, else the left.
        (ResolvedType::Host(a), ResolvedType::Host(b)) if a.name == b.name => Ok(()),
        (ResolvedType::Host(_), Null) | (Null, ResolvedType::Host(_)) => Ok(()),
        (ResolvedType::Host(a), ResolvedType::Host(b)) if b.preloaded() && !a.preloaded() => {
            Err(type_error(format!(
                "cannot compare a {} value with a non-{} value",
                b.name, b.name
            )))
        }
        (ResolvedType::Host(h), _) | (_, ResolvedType::Host(h)) => Err(type_error(format!(
            "cannot compare a {} value with a non-{} value",
            h.name, h.name
        ))),
        // Same-family pairs (numeric/numeric incl. int↔decimal, text/text, bool/bool,
        // bytea/bytea) and any pairing with a bare NULL literal are comparable.
        _ => Ok(()),
    }
}

/// A `bpchar × text` comparison compares as text (spec/design/bpchar.md §5, compare.toml
/// `promote-to-text`): the bpchar operand takes the implicit bpchar → text cast, which strips its
/// trailing spaces. Any other pair is returned unchanged.
pub(crate) fn promote_bpchar_text(
    rl: RExpr,
    lt: &ResolvedType,
    rr: RExpr,
    rt: &ResolvedType,
) -> (RExpr, RExpr) {
    let to_text = |e: RExpr| RExpr::Cast {
        inner: Box::new(e),
        target: ScalarType::Text,
        typmod: None,
        varchar_len: None,
        trap: cast_trap_class(&ResolvedType::Bpchar, ScalarType::Text, None),
        temporal: None,
        kreg: None,
    };
    match (lt, rt) {
        (ResolvedType::Bpchar, ResolvedType::Text) => (to_text(rl), rr),
        (ResolvedType::Text, ResolvedType::Bpchar) => (rl, to_text(rr)),
        _ => (rl, rr),
    }
}

/// The implicit bpchar → text cast over a resolved bpchar operand (bpchar.md §6): a text-only
/// operator or function reads the value with its trailing spaces stripped.
pub(crate) fn bpchar_to_text(e: RExpr) -> RExpr {
    RExpr::Cast {
        inner: Box::new(e),
        target: ScalarType::Text,
        typmod: None,
        varchar_len: None,
        trap: cast_trap_class(&ResolvedType::Bpchar, ScalarType::Text, None),
        temporal: None,
        kreg: None,
    }
}

/// A resolved operand of a text-only operator or function as text: a bpchar operand through
/// [`bpchar_to_text`], anything else unchanged.
pub(crate) fn text_operand((e, t): (RExpr, ResolvedType)) -> (RExpr, ResolvedType) {
    if t == ResolvedType::Bpchar {
        (bpchar_to_text(e), ResolvedType::Text)
    } else {
        (e, t)
    }
}

/// The subject of LIKE / ILIKE / SIMILAR TO / a regex match over a bpchar value (bpchar.md §7): the
/// PADDED value is matched, so the node passes it through an identity bpchar cast classified as
/// lossy — the match can separate equal bpchar values ('a' = 'a  '), so the planner must not push
/// the predicate into a body that matches rows (planner.md §3.2). Any other subject is unchanged.
pub(crate) fn match_subject((e, t): (RExpr, ResolvedType)) -> (RExpr, ResolvedType) {
    if t != ResolvedType::Bpchar {
        return (e, t);
    }
    let node = RExpr::Cast {
        inner: Box::new(e),
        target: ScalarType::Bpchar,
        typmod: None,
        varchar_len: None,
        trap: TrapClass::NoneLossy,
        temporal: None,
        kreg: None,
    };
    (node, ResolvedType::Text)
}

/// The `ScalarType` of an integer-typed resolved expression, or `None` for a NULL
/// literal or a non-integer type (used to pick a sibling literal's context).
pub(crate) fn int_type(ty: &ResolvedType) -> Option<ScalarType> {
    match ty {
        ResolvedType::Int(t) => Some(*t),
        _ => None,
    }
}

/// Wrap a `f32`-typed operand in an implicit `CAST(... AS f64)` so a mixed-width float
/// pair (compare or arith) computes at one width (spec/design/float.md §2/§5). A f64 or
/// non-float operand is returned unchanged; the caller decides when widening is needed.
pub(crate) fn widen_float_to_f64(node: RExpr, ty: &ResolvedType) -> RExpr {
    if matches!(ty, ResolvedType::Float(ScalarType::Float32)) {
        RExpr::Cast {
            inner: Box::new(node),
            target: ScalarType::Float64,
            typmod: None,
            varchar_len: None,
            trap: TrapClass::May,
            temporal: None,
            kreg: None,
        }
    } else {
        node
    }
}

/// An interval-scaling factor (interval.md §5) as the f64 PostgreSQL's float8 operators take: an
/// integer, decimal or f32 node cast to f64, a NULL left as it is.
pub(crate) fn float_factor(node: RExpr, ty: ResolvedType) -> (RExpr, ResolvedType) {
    if matches!(ty, ResolvedType::Null) {
        return (node, ty);
    }
    (
        cast_to_float(node, &ty, ScalarType::Float64),
        ResolvedType::Float(ScalarType::Float64),
    )
}

/// Wrap an integer- or decimal-typed node in its implicit cast to the float type `to` (casts.toml;
/// builtin-registration.md §8 item 19): the nearest binary64 / binary32, 22003 where a decimal
/// overflows or underflows it, as PostgreSQL's int → float and numeric → float casts. An ordinary
/// cast node, charged like one; a constant operand folds. An f32 node widens to f64 as
/// [`widen_float_to_f64`]; any other node (an f64, a NULL) is returned unchanged.
pub(crate) fn cast_to_float(node: RExpr, ty: &ResolvedType, to: ScalarType) -> RExpr {
    match ty {
        ResolvedType::Int(_) | ResolvedType::Decimal => RExpr::Cast {
            inner: Box::new(node),
            target: to,
            typmod: None,
            varchar_len: None,
            trap: TrapClass::May,
            temporal: None,
            kreg: None,
        },
        _ if to == ScalarType::Float64 => widen_float_to_f64(node, ty),
        _ => node,
    }
}

/// The float scalar of a common type `t` that is a float, `None` otherwise.
pub(crate) fn float_common_type(t: &ResolvedType) -> Option<ScalarType> {
    match t {
        ResolvedType::Float(st) => Some(*st),
        _ => None,
    }
}

/// An integer- or decimal-typed value: what an implicit cast brings to a float (casts.toml).
pub(crate) fn is_int_or_decimal(t: &ResolvedType) -> bool {
    matches!(t, ResolvedType::Int(_) | ResolvedType::Decimal)
}

/// PostgreSQL's operator choice for an integer or decimal operand beside a float
/// (builtin-registration.md §8 item 19): the float8 operator, the integer or decimal operand cast
/// to f64 — beside an f32 too, PostgreSQL's float84eq / float84pl, the cast reaching its preferred
/// float8 — and the float operand as it is. Two composites whose fields pair an integer or decimal
/// with a float convert those fields ([`row_float_convs`]). Any other pair is returned unchanged.
pub(crate) fn float_operands(
    rl: RExpr,
    lt: ResolvedType,
    rr: RExpr,
    rt: ResolvedType,
) -> (RExpr, ResolvedType, RExpr, ResolvedType) {
    let f64t = ResolvedType::Float(ScalarType::Float64);
    if matches!(lt, ResolvedType::Float(_)) && is_int_or_decimal(&rt) {
        let rr = cast_to_float(rr, &rt, ScalarType::Float64);
        return (rl, lt, rr, f64t);
    }
    if is_int_or_decimal(&lt) && matches!(rt, ResolvedType::Float(_)) {
        let rl = cast_to_float(rl, &lt, ScalarType::Float64);
        return (rl, f64t, rr, rt);
    }
    if matches!(lt, ResolvedType::Composite(_)) && matches!(rt, ResolvedType::Composite(_)) {
        let (lc, rc, lt, rt) = row_float_convs(lt, rt);
        return (with_float_conv(rl, lc), lt, with_float_conv(rr, rc), rt);
    }
    (rl, lt, rr, rt)
}

/// Pair the fields of two composite types for a comparison (composite.md §5): a field pair of an
/// integer or decimal and a float converts the integer or decimal side to f64, as PostgreSQL's row
/// comparison casts it for the float8 operator; nested composites recurse. Returns each side's
/// conversion (`None` for none) and its type after it (an anonymous row with those fields f64). Any
/// other pair is returned unchanged.
pub(crate) fn row_float_convs(
    lt: ResolvedType,
    rt: ResolvedType,
) -> (
    Option<FloatConv>,
    Option<FloatConv>,
    ResolvedType,
    ResolvedType,
) {
    let (ResolvedType::Composite(lc), ResolvedType::Composite(rc)) = (&lt, &rt) else {
        return (None, None, lt, rt);
    };
    if lc.fields.len() != rc.fields.len() {
        return (None, None, lt, rt);
    }
    let n = lc.fields.len();
    let mut lconvs: Vec<Option<FloatConv>> = vec![None; n];
    let mut rconvs: Vec<Option<FloatConv>> = vec![None; n];
    let mut ltys = lc.fields.clone();
    let mut rtys = rc.fields.clone();
    let f64t = ResolvedType::Float(ScalarType::Float64);
    for i in 0..n {
        let (a, b) = (ltys[i].1.clone(), rtys[i].1.clone());
        if is_int_or_decimal(&a) && matches!(b, ResolvedType::Float(_)) {
            lconvs[i] = Some(FloatConv::ToF64);
            ltys[i].1 = f64t.clone();
        } else if matches!(a, ResolvedType::Float(_)) && is_int_or_decimal(&b) {
            rconvs[i] = Some(FloatConv::ToF64);
            rtys[i].1 = f64t.clone();
        } else if matches!(a, ResolvedType::Composite(_)) && matches!(b, ResolvedType::Composite(_))
        {
            let (lc, rc, a2, b2) = row_float_convs(a, b);
            if lc.is_some() {
                lconvs[i] = lc;
                ltys[i].1 = a2;
            }
            if rc.is_some() {
                rconvs[i] = rc;
                rtys[i].1 = b2;
            }
        }
    }
    let side = |convs: Vec<Option<FloatConv>>, fields, ty: ResolvedType| {
        if convs.iter().all(Option::is_none) {
            (None, ty)
        } else {
            (
                Some(FloatConv::Fields(convs)),
                ResolvedType::Composite(Box::new(CompositeRType { name: None, fields })),
            )
        }
    };
    let (lconv, lt) = side(lconvs, ltys, lt);
    let (rconv, rt) = side(rconvs, rtys, rt);
    (lconv, rconv, lt, rt)
}

/// Wrap `node` in its composite field conversion ([`RExpr::RowFloat`]); `node` itself for none.
pub(crate) fn with_float_conv(node: RExpr, conv: Option<FloatConv>) -> RExpr {
    match conv {
        None => node,
        Some(conv) => RExpr::RowFloat {
            inner: Box::new(node),
            conv: Box::new(conv),
        },
    }
}

/// PostgreSQL's 42804 for two record types compared field by field without a cast (record_eq /
/// record_lt): a field pairing an integer or decimal with a float, at the top level or nested, has no
/// comparison there. `Ok` for any other pair.
pub(crate) fn dissimilar_float_fields(lt: &ResolvedType, rt: &ResolvedType) -> Result<()> {
    let (ResolvedType::Composite(lc), ResolvedType::Composite(rc)) = (lt, rt) else {
        return Ok(());
    };
    if lc.fields.len() != rc.fields.len() {
        return Ok(());
    }
    for (i, ((_, a), (_, b))) in lc.fields.iter().zip(rc.fields.iter()).enumerate() {
        if (is_int_or_decimal(a) && matches!(b, ResolvedType::Float(_)))
            || (matches!(a, ResolvedType::Float(_)) && is_int_or_decimal(b))
        {
            return Err(EngineError::new(
                SqlState::DatatypeMismatch,
                format!(
                    "cannot compare dissimilar column types {} and {} at record column {}",
                    a.type_name(),
                    b.type_name(),
                    i + 1
                ),
            ));
        }
        dissimilar_float_fields(a, b)?;
    }
    Ok(())
}

/// [`float_operands`] for `x op ANY/ALL (array)` (builtin-registration.md §8 item 19): an integer or
/// decimal `x` beside a float element is cast to f64; a float `x` beside an integer or decimal
/// element converts the array to f64[] (PostgreSQL's array coercion to the float8 operator's right
/// type), each element by the implicit cast, charged nothing as a unifying array cast.
pub(crate) fn float_array_operands(
    rl: RExpr,
    lt: ResolvedType,
    mut ra: RExpr,
    at: ResolvedType,
) -> (RExpr, ResolvedType, RExpr, ResolvedType) {
    let ResolvedType::Array(elem) = &at else {
        return (rl, lt, ra, at);
    };
    let f64t = ResolvedType::Float(ScalarType::Float64);
    if is_int_or_decimal(&lt) && matches!(**elem, ResolvedType::Float(_)) {
        let rl = cast_to_float(rl, &lt, ScalarType::Float64);
        return (rl, f64t, ra, at);
    }
    if matches!(lt, ResolvedType::Float(_)) && is_int_or_decimal(elem) {
        builtin_array_convert(&mut ra, elem, &f64t);
        return (rl, lt, ra, ResolvedType::Array(Box::new(f64t)));
    }
    (rl, lt, ra, at)
}

/// [`float_operands`] for a membership subquery whose body column is `elem`: an integer or decimal
/// left operand beside a float column is cast to f64; beside an integer or decimal column, a float
/// left operand compares with each value the body produces converted to f64 (the returned
/// conversion, `ElemCast::Float`, inside the node, charged nothing — as the f32 / f64 widening
/// there). A row left operand and a row-valued body pair their fields so ([`row_float_convs`]).
pub(crate) fn float_membership_operands(
    rl: RExpr,
    lt: ResolvedType,
    elem: ResolvedType,
) -> (RExpr, ResolvedType, ResolvedType, Option<FloatConv>) {
    let f64t = ResolvedType::Float(ScalarType::Float64);
    if is_int_or_decimal(&lt) && matches!(elem, ResolvedType::Float(_)) {
        return (
            cast_to_float(rl, &lt, ScalarType::Float64),
            f64t,
            elem,
            None,
        );
    }
    if matches!(lt, ResolvedType::Float(_)) && is_int_or_decimal(&elem) {
        return (rl, lt, f64t, Some(FloatConv::ToF64));
    }
    if matches!(lt, ResolvedType::Composite(_)) && matches!(elem, ResolvedType::Composite(_)) {
        let (lc, rc, lt, elem) = row_float_convs(lt, elem);
        return (with_float_conv(rl, lc), lt, elem, rc);
    }
    (rl, lt, elem, None)
}

/// The comparisons' (and IS [NOT] DISTINCT FROM's) rewrite of an f32 operand compared with an f64
/// constant that is exactly an f32 value (`f32col = 2.5`, PostgreSQL's float48eq) to the f32
/// comparison with that constant: the same comparison, since widening f32 to f64 is exact and
/// order-preserving, so a float key keeps its bounds (builtin-registration.md §8 item 14). Any other
/// pair is returned unchanged.
pub(crate) fn narrow_exact_float_constant(
    rl: RExpr,
    lt: ResolvedType,
    rr: RExpr,
    rt: ResolvedType,
) -> (RExpr, ResolvedType, RExpr, ResolvedType) {
    let exact = |c: &RExpr| match c {
        RExpr::ConstFloat64(f) if f64::from(*f as f32) == *f => Some(*f as f32),
        _ => None,
    };
    let f32t = ResolvedType::Float(ScalarType::Float32);
    match (&lt, &rt) {
        (ResolvedType::Float(ScalarType::Float32), ResolvedType::Float(ScalarType::Float64)) => {
            if let Some(n) = exact(&rr) {
                return (rl, lt, RExpr::ConstFloat32(n), f32t);
            }
        }
        (ResolvedType::Float(ScalarType::Float64), ResolvedType::Float(ScalarType::Float32)) => {
            if let Some(n) = exact(&rl) {
                return (RExpr::ConstFloat32(n), f32t, rr, rt);
            }
        }
        _ => {}
    }
    (rl, lt, rr, rt)
}

/// An operator operand's type, or for a bare NULL its sibling's: PostgreSQL's unknown operand
/// assumes the other operand's type.
pub(crate) fn operand_or_sibling<'a>(
    t: &'a ResolvedType,
    sibling: &'a ResolvedType,
) -> &'a ResolvedType {
    if matches!(t, ResolvedType::Null) {
        sibling
    } else {
        t
    }
}

/// The promotion-tower result type of two arithmetic operands: the higher-ranked
/// integer type, or i64 when both are untyped NULLs.
pub(crate) fn promote(a: &ResolvedType, b: &ResolvedType) -> ScalarType {
    match (int_type(a), int_type(b)) {
        (Some(x), Some(y)) => {
            if x.rank() >= y.rank() {
                x
            } else {
                y
            }
        }
        (Some(x), None) => x,
        (None, Some(y)) => y,
        (None, None) => ScalarType::Int64,
    }
}

/// LIKE requires both operands be `text` (or a bare NULL literal, which is comparable with
/// anything and makes the result NULL at eval). A non-text operand is a 42804 type error
/// (spec/design/grammar.md §22).
pub(crate) fn require_text_or_null(ty: &ResolvedType) -> Result<()> {
    match ty {
        ResolvedType::Text | ResolvedType::Null => Ok(()),
        _ => Err(type_error("LIKE requires text operands")),
    }
}

/// Unify the element types of an `ARRAY[…]` constructor into one element type (spec/design/array.md
/// §1) by the rule every common-type site folds (`common_type`, types.md §4), COALESCE's included:
/// all-NULL → text (the PG unknown rule); integers promote to the widest; an integer beside a
/// decimal is decimal, an f32 beside an f64 is f64 and an integer or decimal beside a float is the
/// float (the caller converts those elements — `array_ctor_node`); bpchar and text unify as the first (the caller converts the others —
/// `adapt_bpchar_arms`); all arrays (the nested form) → the two-array rule (`common_array_type`, the
/// caller converting the sub-arrays). Any other pair — two different enum, range or composite
/// types, an array beside a non-array — is 42804.
pub(crate) fn unify_array_element_types(types: &[ResolvedType]) -> Result<ResolvedType> {
    let mut acc: Option<ResolvedType> = None;
    for t in types.iter().filter(|t| **t != ResolvedType::Null) {
        acc = Some(match acc {
            None => t.clone(),
            Some(u) => {
                let unified = match (&u, t) {
                    (ResolvedType::Array(_), ResolvedType::Array(_)) => common_array_type(&u, t),
                    (ResolvedType::Array(_), _) | (_, ResolvedType::Array(_)) => None,
                    _ => common_type(&u, t),
                };
                unified.ok_or_else(|| {
                    type_error("array elements must all be of the same type".to_string())
                })?
            }
        });
    }
    Ok(acc.unwrap_or(ResolvedType::Text))
}

/// A `2202E` array-subscript error (spec/design/array.md §11).
pub(crate) fn array_subscript_err(detail: &str) -> EngineError {
    EngineError::new(SqlState::ArraySubscriptError, detail.to_string())
}

/// Stack the evaluated elements of a **nested** `ARRAY[…]` constructor into a value of one higher
/// dimension (spec/design/array.md §4). The resolver guarantees every item resolved to an array; a
/// NULL sub-array or a sub-array of differing shape is a `2202E` ("multidimensional arrays must
/// have array expressions with matching dimensions"). Stacking empty sub-arrays yields the empty
/// array (PG: `ARRAY['{}'::int[]]` → `{}`).
pub(crate) fn build_nested_array(subs: Vec<Value>) -> Result<Value> {
    const MISMATCH: &str =
        "multidimensional arrays must have array expressions with matching dimensions";
    let mut arrs = Vec::with_capacity(subs.len());
    for s in subs {
        match s {
            Value::Array(a) => arrs.push(a),
            Value::Null => return Err(array_subscript_err(MISMATCH)),
            other => unreachable!("nested array constructor over a non-array: {other:?}"),
        }
    }
    let dims0 = arrs[0].dims.clone();
    let lbounds0 = arrs[0].lbounds.clone();
    for a in &arrs[1..] {
        if a.dims != dims0 || a.lbounds != lbounds0 {
            return Err(array_subscript_err(MISMATCH));
        }
    }
    if dims0.is_empty() {
        return Ok(Value::Array(ArrayVal::empty())); // all sub-arrays empty → empty array
    }
    let mut dims = vec![arrs.len()];
    dims.extend(dims0);
    let mut lbounds = vec![1i32];
    lbounds.extend(lbounds0);
    let mut elements = Vec::new();
    for a in arrs {
        elements.extend(a.elements);
    }
    Ok(Value::Array(ArrayVal {
        dims,
        lbounds,
        elements,
    }))
}

/// An evaluated slice bound: omitted (defer to the array's own bound), a NULL bound, or an integer.
#[derive(Clone, Copy)]
pub(crate) enum Bound {
    Omitted,
    Null,
    Val(i64),
}
