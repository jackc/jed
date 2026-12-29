//! `WITH` analysis: the shape and validity of a recursive CTE (recursive-cte.md), the walks
//! that count references to a CTE name (which decide inlining and self-reference rules), and
//! the synthetic table a CTE's output is resolved against.

use super::*;

// === WITH RECURSIVE analysis (spec/design/recursive-cte.md) ==========================
//
// A `WITH RECURSIVE` CTE is *recursive* iff its body references its own name (anywhere, deep). A
// recursive CTE must take the well-formed shape `non_recursive_term UNION [ALL] recursive_term`
// with the self-reference appearing exactly once, as a direct FROM/JOIN relation of the recursive
// term. These structural checks mirror PostgreSQL's `checkWellFormedRecursion`, run on the parsed
// AST before planning; the error surface is recursive-cte.md §6.

/// The recursiveness of a CTE in a `WITH RECURSIVE` list. `NonRecursive` = the body does not
/// reference the CTE (an ordinary CTE, even under `RECURSIVE`). `Recursive` = the validated
/// fixpoint shape, carrying the `UNION ALL` flag.
pub(crate) enum CteShape {
    NonRecursive,
    Recursive { union_all: bool },
}

/// Classify a CTE body for `WITH RECURSIVE` (recursive-cte.md §6). Returns `NonRecursive` when the
/// body does not reference `name`; otherwise validates the recursive shape and returns
/// `Recursive { union_all }`, or an error (`42P19` for a malformed recursion, `0A000` for a
/// deferred shape). With a `SEARCH` / `CYCLE` clause (`search_cycle`) each side of the `UNION` must
/// be a single SELECT (recursive-cte.md §9).
pub(crate) fn analyze_recursive_cte(
    name: &str,
    body: &QueryExpr,
    search_cycle: bool,
    hosts: &crate::extension::ExtensionRegistry,
) -> Result<CteShape> {
    if count_self_refs_query(body, name) == 0 {
        return Ok(CteShape::NonRecursive);
    }
    // The body must be a top-level UNION / UNION ALL.
    let so = match body {
        QueryExpr::SetOp(so) if so.op == SetOpKind::Union => so,
        _ => {
            return Err(EngineError::new(
                SqlState::InvalidRecursion,
                format!(
                    "recursive query \"{name}\" does not have the form non-recursive-term UNION [ALL] recursive-term"
                ),
            ));
        }
    };
    // ORDER BY / LIMIT / OFFSET on a recursive query is not implemented (matching PostgreSQL).
    if !so.order_by.is_empty() {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "ORDER BY in a recursive query is not implemented".to_string(),
        ));
    }
    if so.limit.is_some() || so.offset.is_some() {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "LIMIT in a recursive query is not implemented".to_string(),
        ));
    }
    // The non-recursive (anchor) term — the UNION's left — must not reference the CTE; the
    // recursive term must reference it exactly once, in a valid position (PostgreSQL's
    // checkWellFormedRecursion, one context-carrying walk per term — recursive-cte.md §6).
    RecursionWalk {
        name,
        hosts,
        refs: 0,
        aggregate_level: false,
    }
    .query(&so.lhs, RecursionContext::NonRecursiveTerm, &[])?;
    // SEARCH / CYCLE need each side of the UNION to be one SELECT (PostgreSQL's messages and codes).
    if search_cycle {
        if matches!(so.lhs, QueryExpr::SetOp(_)) {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "with a SEARCH or CYCLE clause, the left side of the UNION must be a SELECT",
            ));
        }
        if matches!(so.rhs, QueryExpr::SetOp(_)) {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "with a SEARCH or CYCLE clause, the right side of the UNION must be a SELECT",
            ));
        }
    }
    let mut walk = RecursionWalk {
        name,
        hosts,
        refs: 0,
        aggregate_level: false,
    };
    walk.query(&so.rhs, RecursionContext::Ok, &[])?;
    // An aggregate in the query level that reads the self-reference directly is rejected after the
    // structural walk (PostgreSQL's parse-analysis check, which follows it).
    if walk.aggregate_level {
        return Err(EngineError::new(
            SqlState::InvalidRecursion,
            "aggregate functions are not allowed in a recursive query's recursive term".to_string(),
        ));
    }
    // SEARCH / CYCLE carry their columns through the self-reference, which must therefore be a
    // relation of the right-hand SELECT's own FROM (PostgreSQL's rewriter check, after analysis).
    if search_cycle && search_cycle_select(&so.rhs, name).is_none() {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            format!(
                "with a SEARCH or CYCLE clause, the recursive reference to WITH query \"{name}\" must be at the top level of its right-hand SELECT"
            ),
        ));
    }
    Ok(CteShape::Recursive { union_all: so.all })
}

/// The SELECT whose own FROM / JOIN list holds the self-reference to `name` in a SEARCH / CYCLE
/// recursive term (recursive-cte.md §9): the term itself, or the body of a WITH wrapping it whose
/// list does not shadow `name`. `None` when the reference sits anywhere deeper.
fn search_cycle_select<'a>(term: &'a QueryExpr, name: &str) -> Option<&'a Select> {
    match term {
        QueryExpr::Select(s) => from_relations(s)
            .any(|t| is_plain_relation(t) && t.name == name)
            .then_some(&**s),
        QueryExpr::With(we) if !we.ctes.iter().any(|c| c.name == name) => {
            search_cycle_select(&we.body, name)
        }
        _ => None,
    }
}

/// Where a recursive self-reference sits during [`RecursionWalk`] — PostgreSQL's
/// `RecursionContext`. Only `Ok` admits it; each other context is its own `42P19` message.
#[derive(Clone, Copy, PartialEq, Eq)]
enum RecursionContext {
    Ok,
    NonRecursiveTerm,
    Sublink,
    OuterJoin,
    Intersect,
    Except,
}

/// One walk of a recursive CTE's term for self-references (PostgreSQL's
/// `checkWellFormedRecursionWalker`, recursive-cte.md §6). A reference in a disallowed context is
/// that context's `42P19`; a second reference in an allowed one is *must not appear more than once*.
/// The walk visits a SELECT's parts in PostgreSQL's order — the select list, then the FROM items
/// (each join's right operand followed by its `ON`), then `WHERE`, `GROUP BY`, `HAVING` — so the
/// first offending reference is the one PostgreSQL reports.
struct RecursionWalk<'a> {
    name: &'a str,
    /// The environment's host registry, so a host aggregate counts as an aggregate.
    hosts: &'a crate::extension::ExtensionRegistry,
    refs: usize,
    /// Whether the SELECT that reads the self-reference directly has an aggregate.
    aggregate_level: bool,
}

impl RecursionWalk<'_> {
    fn reference_error(&self, ctx: RecursionContext) -> EngineError {
        let name = self.name;
        let msg = match ctx {
            RecursionContext::NonRecursiveTerm => {
                format!(
                    "recursive reference to query \"{name}\" must not appear within its non-recursive term"
                )
            }
            RecursionContext::Sublink => {
                format!("recursive reference to query \"{name}\" must not appear within a subquery")
            }
            RecursionContext::OuterJoin => {
                format!(
                    "recursive reference to query \"{name}\" must not appear within an outer join"
                )
            }
            RecursionContext::Intersect => {
                format!("recursive reference to query \"{name}\" must not appear within INTERSECT")
            }
            RecursionContext::Except => {
                format!("recursive reference to query \"{name}\" must not appear within EXCEPT")
            }
            RecursionContext::Ok => {
                format!("recursive reference to query \"{name}\" must not appear more than once")
            }
        };
        EngineError::new(SqlState::InvalidRecursion, msg)
    }

    fn query(&mut self, qe: &QueryExpr, ctx: RecursionContext, shadowed: &[&str]) -> Result<()> {
        match qe {
            QueryExpr::Select(s) => self.select(s, ctx, shadowed),
            QueryExpr::SetOp(so) => {
                // Under a disallowed context the operands inherit it; in an allowed one, INTERSECT
                // ALL and EXCEPT ALL disallow both operands, and EXCEPT always disallows its right.
                let (lhs, rhs) = match (ctx, so.op) {
                    (RecursionContext::Ok, SetOpKind::Intersect) if so.all => {
                        (RecursionContext::Intersect, RecursionContext::Intersect)
                    }
                    (RecursionContext::Ok, SetOpKind::Except) if so.all => {
                        (RecursionContext::Except, RecursionContext::Except)
                    }
                    (RecursionContext::Ok, SetOpKind::Except) => {
                        (RecursionContext::Ok, RecursionContext::Except)
                    }
                    _ => (ctx, ctx),
                };
                self.query(&so.lhs, lhs, shadowed)?;
                self.query(&so.rhs, rhs, shadowed)
            }
            QueryExpr::With(we) => {
                // An inner WITH's names shadow the CTE: a RECURSIVE list's for every body, a plain
                // list's for the bodies after each and the main query (cte.md §7).
                let mut inner: Vec<&str> = shadowed.to_vec();
                if we.recursive {
                    inner.extend(we.ctes.iter().map(|c| c.name.as_str()));
                }
                for cte in &we.ctes {
                    match cte.body.as_query() {
                        Some(q) => self.query(q, ctx, &inner)?,
                        None => {
                            if cte_refs_dml(&cte.body, &inner, &mut |r| usize::from(r == self.name))
                                > 0
                            {
                                return Err(self.reference_error(RecursionContext::Sublink));
                            }
                        }
                    }
                    if !we.recursive {
                        inner.push(cte.name.as_str());
                    }
                }
                self.query(&we.body, ctx, &inner)
            }
        }
    }

    fn select(&mut self, s: &Select, ctx: RecursionContext, shadowed: &[&str]) -> Result<()> {
        if cte_refs_order_keys(&s.distinct_on, shadowed, &mut |r| {
            usize::from(r == self.name)
        }) > 0
        {
            return Err(self.reference_error(RecursionContext::Sublink));
        }
        if let SelectItems::Items(items) = &s.items {
            for it in items {
                self.expr(&it.expr, shadowed)?;
            }
        }
        // A LEFT join makes its right operand nullable, a RIGHT join everything to its left, a FULL
        // join both — the left-deep chain's outer-join contexts.
        let rels: Vec<&TableRef> = from_relations(s).collect();
        let mut nullable = vec![false; rels.len()];
        for (j, jc) in s.joins.iter().enumerate() {
            let right = j + 1;
            match jc.kind {
                JoinKind::Left => nullable[right] = true,
                JoinKind::Right => nullable.iter_mut().take(right).for_each(|n| *n = true),
                JoinKind::Full => nullable.iter_mut().take(right + 1).for_each(|n| *n = true),
                JoinKind::Inner | JoinKind::Cross => {}
            }
        }
        let rel_ctx = |i: usize| {
            if ctx == RecursionContext::Ok && nullable[i] {
                RecursionContext::OuterJoin
            } else {
                ctx
            }
        };
        for (i, tref) in rels.iter().enumerate() {
            self.table_ref(tref, rel_ctx(i), shadowed, s)?;
            if i > 0
                && let Some(on) = &s.joins[i - 1].on
            {
                self.expr(on, shadowed)?;
            }
        }
        if let Some(f) = &s.filter {
            self.expr(f, shadowed)?;
        }
        for item in &s.group_by {
            let mut exprs: Vec<&Expr> = Vec::new();
            item.for_each_expr(&mut |e| exprs.push(e));
            for e in exprs {
                self.expr(e, shadowed)?;
            }
        }
        if let Some(h) = &s.having {
            self.expr(h, shadowed)?;
        }
        for (_, w) in &s.windows {
            if cte_refs_window(w, shadowed, &mut |r| usize::from(r == self.name)) > 0 {
                return Err(self.reference_error(RecursionContext::Sublink));
            }
        }
        if cte_refs_order_keys(&s.order_by, shadowed, &mut |r| usize::from(r == self.name)) > 0 {
            return Err(self.reference_error(RecursionContext::Sublink));
        }
        Ok(())
    }

    fn table_ref(
        &mut self,
        tref: &TableRef,
        ctx: RecursionContext,
        shadowed: &[&str],
        owner: &Select,
    ) -> Result<()> {
        if is_plain_relation(tref) {
            if tref.name != self.name || shadowed.contains(&tref.name.as_str()) {
                return Ok(());
            }
            if ctx != RecursionContext::Ok {
                return Err(self.reference_error(ctx));
            }
            self.refs += 1;
            if self.refs > 1 {
                return Err(self.reference_error(RecursionContext::Ok));
            }
            self.aggregate_level = items_have_aggregate(&owner.items, self.hosts)
                || owner
                    .having
                    .as_ref()
                    .is_some_and(|h| expr_has_aggregate(h, self.hosts));
            return Ok(());
        }
        // A derived table shares the item's context. Every other source reaches the CTE
        // only through a sublink in an input expression.
        if let Some(sub) = &tref.subquery {
            return self.query(sub, ctx, shadowed);
        }
        if cte_refs_tableref(tref, shadowed, &mut |r| usize::from(r == self.name)) > 0 {
            return Err(self.reference_error(RecursionContext::Sublink));
        }
        Ok(())
    }

    /// An expression reaches the CTE only through a sublink, whose query is independent: any
    /// reference there is *within a subquery*, whatever the enclosing context.
    fn expr(&mut self, e: &Expr, shadowed: &[&str]) -> Result<()> {
        if cte_refs_expr(e, shadowed, &mut |r| usize::from(r == self.name)) > 0 {
            return Err(self.reference_error(RecursionContext::Sublink));
        }
        Ok(())
    }
}

/// The order a `WITH RECURSIVE` list is planned in (recursive-cte.md §3): PostgreSQL's topological
/// sort, so a CTE may read one declared after it. Each CTE depends on every other CTE of the list
/// its body names (a self-reference is recursion, not a dependency). Position by position, the first
/// remaining CTE with no unplanned dependency is swapped into place; when none is left, the list has
/// a cycle — mutual recursion, `0A000` as in PostgreSQL. A list without forward references keeps its
/// order.
pub(crate) fn recursive_cte_order(ctes: &[Cte]) -> Result<Vec<usize>> {
    let names: Vec<&str> = ctes.iter().map(|c| c.name.as_str()).collect();
    let mut deps: Vec<BTreeSet<usize>> = ctes
        .iter()
        .enumerate()
        .map(|(i, cte)| {
            let mut set = BTreeSet::new();
            cte_refs_dml(&cte.body, &[], &mut |r| {
                if let Some(j) = names.iter().position(|n| *n == r)
                    && j != i
                {
                    set.insert(j);
                }
                0
            });
            set
        })
        .collect();
    let mut order: Vec<usize> = (0..ctes.len()).collect();
    for i in 0..order.len() {
        let Some(j) = (i..order.len()).find(|&j| deps[order[j]].is_empty()) else {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "mutual recursion between WITH items is not implemented",
            ));
        };
        order.swap(i, j);
        let done = order[i];
        for &k in &order[i + 1..] {
            deps[k].remove(&done);
        }
    }
    Ok(order)
}

impl Engine {
    /// Check a recursive CTE's column types (recursive-cte.md §2): the output types are FIXED by
    /// the non-recursive (anchor) term, and the recursive term's columns must be assignable to them
    /// — a literal adapts, an equal type passes, a WIDER type is `42804` (matching PostgreSQL).
    /// Mechanically each column of the two terms (`anchor_ast` and `recursive_ast`) unifies exactly
    /// as a UNION of them would ([`Engine::unify_setop_arms`], so a bare string literal of the
    /// recursive term adapts as at any common-type site, types.md §5, and a host type unifies by
    /// host-types.md §5.3), and the result must EQUAL the anchor type; any widening of the anchor
    /// is the error. It returns the recursive term's per-column conversion to the anchor type
    /// (`None` when no column converts), applied to each iteration's rows. An arity mismatch is
    /// `42601`, like a plain UNION. A `UNION` (not `UNION ALL`) recursive CTE dedups its rows, so
    /// each column also needs an equality operator (42883 for json/jsonpath). `carried` is the
    /// number of hidden trailing outputs a SEARCH / CYCLE recursive term carries (recursive-cte.md
    /// §9), which are not compared.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn check_recursive_column_types<'a>(
        &'a self,
        anchor_ast: &QueryExpr,
        recursive_ast: &QueryExpr,
        anchor: &QueryPlan,
        recursive: &QueryPlan,
        name: &str,
        union_all: bool,
        carried: usize,
        parent: Option<&Scope<'a>>,
        ptypes: &mut ParamTypes,
    ) -> Result<Option<Vec<SetopConvert>>> {
        let a = anchor.column_types();
        let all = recursive.column_types();
        let r = &all[..all.len() - carried];
        if a.len() != r.len() {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "each UNION query must have the same number of columns".to_string(),
            ));
        }
        let arms = [
            WrittenItems::planned(anchor_ast, anchor),
            WrittenItems::planned(recursive_ast, recursive),
        ];
        let mut convert: Option<Vec<SetopConvert>> = None;
        for (i, (at, rt)) in a.iter().zip(r.iter()).enumerate() {
            // PostgreSQL reports a column the recursive term changes at the non-recursive term's column.
            let at_col = arms[0].location(i).0;
            let (unified, _, rc) =
                self.unify_setop_arms(SetOpKind::Union, arms, i, at, rt, parent, ptypes)?;
            // An anchor column converted to the common type (a bare literal beside a typed recursive
            // column) changed its type, so it is the error below.
            if &unified != at {
                return Err(EngineError::new(
                    SqlState::DatatypeMismatch,
                    format!(
                        "recursive query \"{name}\" column {} has type {} in non-recursive term but type {} overall",
                        i + 1,
                        at.type_name(),
                        unified.type_name(),
                    ),
                )
                .hinted(error_hint::RECURSIVE_TERM_TYPE)
                .with_position(at_col));
            }
            if !matches!(rc, SetopConvert::None) {
                convert
                    .get_or_insert_with(|| (0..all.len()).map(|_| SetopConvert::None).collect())
                    [i] = rc;
            }
            // The non-recursive term also fixed the column's typmod, so the overall common typmod must
            // equal it (PostgreSQL compares type and typmod — create-table-as.md §2).
            let at_mod = anchor.column_decls()[i].typmod;
            let overall_mod = common_typmod([at_mod, recursive.column_decls()[i].typmod]);
            if overall_mod != at_mod {
                return Err(EngineError::new(
                    SqlState::DatatypeMismatch,
                    format!(
                        "recursive query \"{name}\" column {} has type {} in non-recursive term but type {} overall",
                        i + 1,
                        typmod_type_name(at, at_mod),
                        typmod_type_name(at, overall_mod),
                    ),
                )
                .hinted(error_hint::RECURSIVE_TERM_TYPE)
                .with_position(at_col));
            }
            if !union_all {
                require_setop_equality(at)?;
            }
            // The non-recursive term fixed the relation's collation, so the UNION's overall common
            // collation must equal it (PostgreSQL's recursive-CTE check, spec/design/collation.md §1):
            // a recursive term cannot re-collate a column. Mismatch is 42P21.
            if at.collatable() {
                let ad = &anchor.column_derivs()[i];
                let overall = common_collation(
                    &[ad.clone(), recursive.column_derivs()[i].clone()],
                    union_all,
                )?;
                let (non_rec, all) = (collation_identity(ad), collation_identity(&overall));
                if non_rec != all {
                    return Err(EngineError::new(
                        SqlState::CollationMismatch,
                        format!(
                            "recursive query \"{name}\" column {} has collation \"{non_rec}\" in non-recursive term but collation \"{all}\" overall",
                            i + 1,
                        ),
                    )
                    .hinted(error_hint::RECURSIVE_TERM_COLLATION)
                    .with_position(at_col));
                }
            }
        }
        Ok(convert)
    }
}

/// A resolved type's name with its typmod applied (`decimal(10,2)`, `varchar(5)`), as a column of it
/// would be declared.
pub(crate) fn typmod_type_name(ty: &ResolvedType, typmod: Typmod) -> String {
    if let ResolvedType::Array(elem) = ty {
        return format!("{}[]", typmod_type_name(elem, typmod));
    }
    match (ty, typmod.decimal, typmod.varchar_len) {
        (ResolvedType::Decimal, Some(d), _) => format!("decimal({},{})", d.precision, d.scale),
        (ResolvedType::Text, _, Some(n)) => format!("varchar({n})"),
        (ResolvedType::Bpchar, _, Some(n)) => format!("bpchar({n})"),
        (ResolvedType::Host(h), _, _) if typmod.host.is_some() => host_typmod_name(h, typmod.host),
        _ => ty.type_name(),
    }
}

/// The collation a derivation settles to, named as PostgreSQL reports it (the recursive-CTE check,
/// spec/design/collation.md §1): a collation's name, `default` for no collation (PG's default
/// collation — a literal's), `(null)` for a conflicted / indeterminate one (PG's InvalidOid).
pub(crate) fn collation_identity(d: &Deriv) -> &str {
    match d {
        Deriv::Implicit(n, _) | Deriv::Explicit(n, _) => n,
        Deriv::None => "default",
        Deriv::Indeterminate(_) | Deriv::Conflicted => "(null)",
    }
}

/// Total self-references to `name` anywhere in a query expression (deep — FROM relations at every
/// nesting level plus expression sublinks).
pub(crate) fn cte_refs_query(
    qe: &QueryExpr,
    shadowed: &[&str],
    visit: &mut CteRefVisitor,
) -> usize {
    match qe {
        QueryExpr::Select(s) => cte_refs_select(s, shadowed, visit),
        QueryExpr::SetOp(so) => {
            cte_refs_query(&so.lhs, shadowed, visit) + cte_refs_query(&so.rhs, shadowed, visit)
        }
        QueryExpr::With(we) => {
            // A nested WITH shadows inherited names for later bodies and its main query.
            // A RECURSIVE list shadows them throughout, including forward references.
            let mut n = 0;
            let mut inner: Vec<&str> = shadowed.to_vec();
            if we.recursive {
                inner.extend(we.ctes.iter().map(|c| c.name.as_str()));
            }
            for cte in &we.ctes {
                n += cte_refs_dml(&cte.body, &inner, visit);
                if !we.recursive {
                    inner.push(cte.name.as_str());
                }
            }
            n += cte_refs_query(&we.body, &inner, visit);
            n
        }
    }
}

/// Total self-references in a SELECT: its FROM relations (deep) plus all of its expressions' sublinks.
pub(crate) fn cte_refs_select(s: &Select, shadowed: &[&str], visit: &mut CteRefVisitor) -> usize {
    let mut n = 0;
    for tref in from_relations(s) {
        n += cte_refs_tableref(tref, shadowed, visit);
    }
    for e in select_exprs(s) {
        n += cte_refs_expr(e, shadowed, visit);
    }
    n += cte_refs_order_keys(&s.distinct_on, shadowed, visit);
    n += cte_refs_order_keys(&s.order_by, shadowed, visit);
    for (_, w) in &s.windows {
        n += cte_refs_window(w, shadowed, visit);
    }
    n
}

fn cte_refs_order_keys(keys: &[OrderKey], shadowed: &[&str], visit: &mut CteRefVisitor) -> usize {
    keys.iter()
        .filter_map(|k| k.expr.as_ref())
        .map(|e| cte_refs_expr(e, shadowed, visit))
        .sum()
}

fn cte_refs_window(w: &WindowDef, shadowed: &[&str], visit: &mut CteRefVisitor) -> usize {
    let mut n = 0;
    for e in &w.partition {
        n += cte_refs_expr(e, shadowed, visit);
    }
    for k in &w.order {
        n += cte_refs_expr(&k.expr, shadowed, visit);
    }
    if let Some(f) = &w.frame {
        for e in frame_offsets(f) {
            n += cte_refs_expr(e, shadowed, visit);
        }
    }
    n
}

/// Self-references reachable through one FROM relation: a plain table reference with the matching
/// name (+1), a derived-table subquery (recurse), or a table-function's / VALUES' argument exprs.
pub(crate) fn cte_refs_tableref(
    tref: &TableRef,
    shadowed: &[&str],
    visit: &mut CteRefVisitor,
) -> usize {
    if is_plain_relation(tref) {
        if shadowed.contains(&tref.name.as_str()) {
            return 0;
        }
        return visit(&tref.name);
    }
    let mut n = 0;
    if let Some(sub) = &tref.subquery {
        n += cte_refs_query(sub, shadowed, visit);
    }
    if let Some(jt) = &tref.json_table {
        n += cte_refs_expr(&jt.ctx, shadowed, visit) + cte_refs_expr(&jt.path, shadowed, visit);
        for p in &jt.passing {
            n += cte_refs_expr(&p.expr, shadowed, visit);
        }
    }
    if let Some(args) = &tref.args {
        for a in args {
            n += cte_refs_expr(a, shadowed, visit);
        }
    }
    if let Some(rows) = &tref.values {
        for row in rows {
            for e in row {
                n += cte_refs_expr(e, shadowed, visit);
            }
        }
    }
    n
}

/// Self-references inside an expression — only reachable through a sublink (a subquery is an
/// independent query whose own FROM may reference the CTE). Walks every Expr variant to find the
/// sublinks, then recurses into each sublink's query. The walk is exhaustive (like
/// `expr_has_aggregate`) so a new Expr variant is a compile error here, not a silent miss.
pub(crate) fn cte_refs_expr(e: &Expr, shadowed: &[&str], visit: &mut CteRefVisitor) -> usize {
    let mut sub = |x: &Expr| cte_refs_expr(x, shadowed, visit);
    match e {
        Expr::ScalarSubquery(q, _) | Expr::ArraySubquery(q, _) | Expr::Exists(q, _) => {
            cte_refs_query(q, shadowed, visit)
        }
        Expr::InSubquery { lhs, query, .. } | Expr::QuantifiedSubquery { lhs, query, .. } => {
            sub(lhs) + cte_refs_query(query, shadowed, visit)
        }
        Expr::Column(_, _)
        | Expr::QualifiedColumn { .. }
        | Expr::Literal(_, _)
        | Expr::TypedLiteral { .. }
        | Expr::Param(_, _) => 0,
        Expr::Row(items, _) | Expr::Array(items, _) => items.iter().map(&mut sub).sum(),
        Expr::FieldAccess { base, .. } | Expr::FieldStar { base, .. } => sub(base),
        // `t.*` is a leaf (a relation name, no sub-expression) — no sublink to recurse into.
        Expr::Star(_) | Expr::QualifiedStar { .. } => 0,
        Expr::Subscript { base, subscripts } => {
            sub(base)
                + subscripts
                    .iter()
                    .flat_map(subscript_spec_exprs)
                    .map(&mut sub)
                    .sum::<usize>()
        }
        Expr::Cast { inner, .. }
        | Expr::Collate { inner, .. }
        | Expr::Extract { source: inner, .. } => sub(inner),
        Expr::Unary { operand, .. }
        | Expr::IsNull { operand, .. }
        | Expr::IsJson { operand, .. }
        | Expr::IsBoolean { operand, .. }
        | Expr::JsonCtor { operand, .. } => sub(operand),
        Expr::JsonExists {
            ctx, path, passing, ..
        }
        | Expr::JsonValue {
            ctx, path, passing, ..
        }
        | Expr::JsonQuery {
            ctx, path, passing, ..
        } => sub(ctx) + sub(path) + passing.iter().map(|p| sub(&p.expr)).sum::<usize>(),
        Expr::Binary { lhs, rhs, .. }
        | Expr::IsDistinctFrom { lhs, rhs, .. }
        | Expr::Like { lhs, rhs, .. }
        | Expr::Regex { lhs, rhs, .. } => sub(lhs) + sub(rhs),
        Expr::Operator { lhs, rhs, .. } => lhs.as_deref().map_or(0, &mut sub) + sub(rhs),
        Expr::In { lhs, list, .. } => sub(lhs) + list.iter().map(&mut sub).sum::<usize>(),
        Expr::Quantified { lhs, array, .. } => sub(lhs) + sub(array),
        Expr::Between { lhs, lo, hi, .. } => sub(lhs) + sub(lo) + sub(hi),
        Expr::Case {
            operand,
            whens,
            els,
            ..
        } => {
            operand.as_deref().map_or(0, &mut sub)
                + whens.iter().map(|(c, r)| sub(c) + sub(r)).sum::<usize>()
                + els.as_deref().map_or(0, &mut sub)
        }
        Expr::Coalesce(args, _) => args.iter().map(&mut sub).sum(),
        Expr::GreatestLeast { args, .. } | Expr::NullIf { args, .. } => {
            args.iter().map(&mut sub).sum()
        }
        Expr::FuncCall {
            args,
            filter,
            within_group,
            agg_order,
            over,
            ..
        } => {
            let mut n = args.iter().map(&mut sub).sum::<usize>();
            if let Some(f) = filter {
                n += sub(f);
            }
            if let Some(keys) = within_group {
                n += cte_refs_order_keys(keys, shadowed, visit);
            }
            if let Some(keys) = agg_order {
                n += cte_refs_order_keys(keys, shadowed, visit);
            }
            if let Some(w) = over {
                n += cte_refs_window(w, shadowed, visit);
            }
            n
        }
    }
}

/// Whether a `WITH` statement contains any data-modifying part — a data-modifying CTE body or a
/// data-modifying primary (spec/design/writable-cte.md). Such a statement runs through the
/// writable-CTE orchestrator (the read pin + lexical-order, all-or-nothing execution); a pure-query
/// `WITH` keeps the [`Engine::run_with`] path.
pub(crate) fn with_has_dml(wq: &WithQuery) -> bool {
    wq.body.is_data_modifying() || wq.ctes.iter().any(|c| c.body.is_data_modifying())
}

/// Each CTE binding's evaluation mode (spec/design/cte.md §3, writable-cte.md §3): a RECURSIVE or
/// data-modifying CTE is ALWAYS materialized; otherwise a `MATERIALIZED` hint or ≥2 references →
/// Materialize, else Inline.
pub(crate) fn cte_modes(bindings: &mut [CteBinding]) -> Vec<CteMode> {
    bindings
        .iter_mut()
        .map(|b| {
            if b.recursive.is_some() || matches!(b.source, CteSource::Dml(_)) {
                return CteMode::Materialize;
            }
            // A body planned at its reference is inlined there (planner.md §3.4), even if the
            // static count missed a reference the planner then resolved.
            if b.expanded.get() {
                return CteMode::Inline;
            }
            if !b.hint.unwrap_or(b.refs.get() >= 2) {
                return CteMode::Inline;
            }
            // A write planned after this decision must keep the filter on the buffer scan.
            b.at_reference = false;
            CteMode::Materialize
        })
        .collect()
}

/// Add `extra` cost to an outcome (the writable-CTE orchestrator folds the materialization cost of
/// the data-modifying / query CTEs into the primary's result — spec/design/writable-cte.md §8).
pub(crate) fn add_outcome_cost(outcome: Outcome, extra: i64) -> Outcome {
    match outcome {
        Outcome::Query {
            column_names,
            column_types,
            rows,
            cost,
        } => Outcome::Query {
            column_names,
            column_types,
            rows,
            cost: cost + extra,
        },
        Outcome::Statement {
            cost,
            rows_affected,
        } => Outcome::Statement {
            cost: cost + extra,
            rows_affected,
        },
    }
}

/// References to CTE `name` reachable through a `cte_body`'s inner queries — the writable-CTE
/// analogue of [`count_self_refs_query`] (spec/design/writable-cte.md §3). A query body delegates to
/// the query counter; a data-modifying body counts the references in its source query / `WHERE` /
/// `SET` RHSs / `ON CONFLICT` / `RETURNING` sublinks. Used by the orchestrator to count the
/// references a NON-planned data-modifying part contributes to the inline-vs-materialize decision.
pub(crate) fn cte_refs_dml(body: &CteBody, shadowed: &[&str], visit: &mut CteRefVisitor) -> usize {
    match body {
        CteBody::Query(q) => cte_refs_query(q, shadowed, visit),
        CteBody::Insert(ins) => {
            let mut n = match &ins.source {
                InsertSource::Query(q) => cte_refs_query(q, shadowed, visit),
                // A VALUES expression slot may hold a sublink (grammar.md §16).
                InsertSource::Values(rows) => rows
                    .iter()
                    .flatten()
                    .map(|v| match v {
                        InsertValue::Expr(e) => cte_refs_expr(e, shadowed, visit),
                        _ => 0,
                    })
                    .sum(),
            };
            if let Some(oc) = &ins.on_conflict
                && let ConflictAction::DoUpdate {
                    assignments,
                    filter,
                } = &oc.action
            {
                for a in assignments {
                    n += cte_refs_expr(&a.value, shadowed, visit);
                }
                if let Some(f) = filter {
                    n += cte_refs_expr(f, shadowed, visit);
                }
            }
            n + cte_refs_returning(&ins.returning, shadowed, visit)
        }
        CteBody::Update(upd) => {
            let mut n = 0;
            for a in &upd.assignments {
                n += cte_refs_expr(&a.value, shadowed, visit);
            }
            if let Some(f) = &upd.filter {
                n += cte_refs_expr(f, shadowed, visit);
            }
            n + cte_refs_returning(&upd.returning, shadowed, visit)
        }
        CteBody::Delete(del) => {
            let mut n = 0;
            if let Some(f) = &del.filter {
                n += cte_refs_expr(f, shadowed, visit);
            }
            n + cte_refs_returning(&del.returning, shadowed, visit)
        }
        CteBody::Merge(m) => {
            use crate::ast::{MergeAction, MergeValue};
            let mut n =
                cte_refs_query(&m.source, shadowed, visit) + cte_refs_expr(&m.on, shadowed, visit);
            for c in &m.clauses {
                if let Some(cond) = &c.condition {
                    n += cte_refs_expr(cond, shadowed, visit);
                }
                match &c.action {
                    MergeAction::Update(assigns) => {
                        for a in assigns {
                            n += cte_refs_expr(&a.value, shadowed, visit);
                        }
                    }
                    MergeAction::Insert { values, .. } => {
                        for v in values {
                            if let MergeValue::Expr(e) = v {
                                n += cte_refs_expr(e, shadowed, visit);
                            }
                        }
                    }
                    MergeAction::Delete | MergeAction::DoNothing => {}
                }
            }
            n + cte_refs_returning(&m.returning, shadowed, visit)
        }
    }
}

/// References to CTE `name` in a `RETURNING` item list's sublinks.
pub(crate) fn cte_refs_returning(
    returning: &Option<ReturningClause>,
    shadowed: &[&str],
    visit: &mut CteRefVisitor,
) -> usize {
    match returning {
        Some(ReturningClause {
            items: SelectItems::Items(items),
            ..
        }) => items
            .iter()
            .map(|it| cte_refs_expr(&it.expr, shadowed, visit))
            .sum(),
        _ => 0,
    }
}

/// Only an unqualified table name can resolve to a CTE.
pub(crate) fn is_plain_relation(tref: &TableRef) -> bool {
    tref.db.is_none()
        && tref.subquery.is_none()
        && tref.args.is_none()
        && tref.values.is_none()
        && tref.json_table.is_none()
}

/// The FROM relations of a SELECT in left-deep order: `from` (if present) then each join's table.
pub(crate) fn from_relations(s: &Select) -> impl Iterator<Item = &TableRef> {
    s.from.iter().chain(s.joins.iter().map(|j| &j.table))
}

/// Collect items, WHERE, GROUP BY, HAVING and JOIN conditions. The reference walker handles
/// DISTINCT ON, ORDER BY and named windows separately.
pub(crate) fn select_exprs(s: &Select) -> Vec<&Expr> {
    let mut v: Vec<&Expr> = Vec::new();
    if let SelectItems::Items(items) = &s.items {
        v.extend(items.iter().map(|it| &it.expr));
    }
    v.extend(s.filter.iter());
    for item in &s.group_by {
        item.for_each_expr(&mut |e| v.push(e));
    }
    v.extend(s.having.iter());
    v.extend(s.joins.iter().filter_map(|j| j.on.as_ref()));
    v
}

/// Build the synthetic relation a CTE reference resolves against (spec/design/cte.md §2): one
/// column per body output, named by the rename list (a count mismatch is 42P10) or the body's own
/// output names, typed from the planned body. The relation has no primary key / constraints — it is
/// read-only and its rows come from the CTE context, never a store. Each column carries its body
/// output's collation derivation (spec/design/collation.md §1 "Derived relations").
pub(crate) fn cte_synthetic_table(
    name: &str,
    plan: &QueryPlan,
    rename: Option<&[String]>,
) -> Result<Box<Table>> {
    cte_synthetic_table_cols(
        name,
        plan.column_names(),
        plan.column_types(),
        Some(plan.column_derivs()),
        Some(plan.column_decls()),
        rename,
    )
}

/// The shared core of [`cte_synthetic_table`], over explicit body column names + types + collation
/// derivations + typmods (`None` = none for every column) — so a data-modifying CTE (whose "body
/// output" is its `RETURNING` projection, not a `QueryPlan`) builds its synthetic relation the same
/// way (spec/design/writable-cte.md §1). Each column records its body output's typmod, so a
/// reference to it keeps the typmod (spec/design/create-table-as.md §2).
pub(crate) fn cte_synthetic_table_cols(
    name: &str,
    body_names: &[String],
    body_types: &[ResolvedType],
    body_derivs: Option<&[Deriv]>,
    body_typmods: Option<&[OutputDecl]>,
    rename: Option<&[String]>,
) -> Result<Box<Table>> {
    let col_names: Vec<String> = match rename {
        // PostgreSQL allows FEWER aliases than the body has columns — the first `cols.len()` columns
        // take the aliases, the rest keep their body output names (a partial rename). Only MORE
        // aliases than columns is an error (42P10).
        Some(cols) => {
            if cols.len() > body_types.len() {
                return Err(EngineError::new(
                    SqlState::InvalidColumnReference,
                    format!(
                        "WITH query \"{name}\" has {} columns available but {} columns specified",
                        body_types.len(),
                        cols.len()
                    ),
                ));
            }
            (0..body_types.len())
                .map(|i| {
                    cols.get(i)
                        .cloned()
                        .unwrap_or_else(|| body_names[i].clone())
                })
                .collect()
        }
        None => body_names.to_vec(),
    };
    let columns = col_names
        .iter()
        .zip(body_types.iter())
        .enumerate()
        .map(|(i, (n, t))| {
            let mut col = Column {
                name: n.clone(),
                ty: type_from_resolved(t)?,
                decimal: None,
                varchar_len: None,
                temporal: None,
                primary_key: false,
                not_null: false,
                default: None,
                default_expr: None,
                identity: None,
                collation: None,
                no_collation: false,
                collation_conflict: false,
                domain: None,
                generated: None,
                generated_virtual: false,
            };
            let d = body_derivs.map_or(&Deriv::None, |ds| &ds[i]);
            set_synthetic_collation(&mut col, d);
            col.domain = body_typmods.and_then(|ts| ts[i].domain.clone());
            let t = body_typmods.map_or(Typmod::NONE, |ts| ts[i].typmod);
            col.decimal = t.decimal;
            col.varchar_len = t.varchar_len;
            col.temporal = t.temporal;
            col.ty = with_host_typmod(col.ty, t.host);
            Ok(col)
        })
        .collect::<Result<Vec<_>>>()?;
    Ok(Box::new(Table {
        name: name.to_string(),
        columns,
        pk: Vec::new(),
        checks: Vec::new(),
        indexes: Vec::new(),
        foreign_keys: Vec::new(),
        exclusions: Vec::new(),
        on_commit: crate::catalog::OnCommit::PreserveRows,
        scalar_func: false,
    }))
}

/// Record a body output's collation derivation on its synthetic column (spec/design/collation.md §1
/// "Derived relations", PostgreSQL's rule): an implicit OR explicit body collation becomes the
/// column's IMPLICIT collation (an outer reference is a plain column reference); any other body
/// output has no collation and takes a neighbour's (PG's default). An indeterminate or conflicted
/// body output has none either (PG's InvalidOid) — it still yields to a neighbour, but consuming it
/// alone is 42P22.
pub(crate) fn set_synthetic_collation(col: &mut Column, d: &Deriv) {
    match d {
        Deriv::Implicit(name, _) | Deriv::Explicit(name, _) => {
            if name != "C" {
                col.collation = Some(name.clone());
            }
        }
        Deriv::None => col.no_collation = true,
        Deriv::Indeterminate(_) | Deriv::Conflicted => col.collation_conflict = true,
    }
}

/// The catalog `Type` whose `resolved_type_of_col` round-trips to `rt` — used to give a CTE's
/// synthetic columns a `Type` (spec/design/cte.md). An untyped NULL column maps to `text`
/// (PostgreSQL's unknown -> text rule). A decimal's per-column typmod is irrelevant for a read-only
/// CTE column (values flow through unchanged), so it is dropped. An anonymous `ROW(...)` composite
/// becomes a `Type::Record` carrying its field list (spec/design/composite.md §1).
pub(crate) fn type_from_resolved(rt: &ResolvedType) -> Result<Type> {
    Ok(match rt {
        ResolvedType::Int(s) | ResolvedType::Float(s) => Type::Scalar(*s),
        ResolvedType::Bool => Type::Scalar(ScalarType::Bool),
        ResolvedType::Text | ResolvedType::Null => Type::Scalar(ScalarType::Text),
        ResolvedType::Bpchar => Type::Scalar(ScalarType::Bpchar),
        ResolvedType::Decimal => Type::Scalar(ScalarType::Decimal),
        ResolvedType::Composite(r) => match &r.name {
            Some(n) => Type::Composite(crate::types::CompositeRef { name: n.clone() }),
            // An anonymous `ROW(…)` column carries its shape inline (composite.md §1).
            None => Type::Record(
                r.fields
                    .iter()
                    .map(|(name, ty)| Ok((name.clone(), type_from_resolved(ty)?)))
                    .collect::<Result<_>>()?,
            ),
        },
        ResolvedType::Array(elem) => Type::Array(Box::new(type_from_resolved(elem)?)),
        ResolvedType::Range(elem) => Type::Range(Box::new(type_from_resolved(elem)?)),
        ResolvedType::Enum(e) => Type::Enum(crate::types::EnumRef {
            name: e.name.clone(),
        }),
        ResolvedType::Host(h) => Type::of_entry(h),
    })
}

/// Computed keys use the same equality carriers as stored keys (memory.md §5.4).
pub(crate) fn group_lane_result(t: &ResolvedType) -> bool {
    match t {
        ResolvedType::Bool
        | ResolvedType::Float(_)
        | ResolvedType::Text
        | ResolvedType::Decimal => true,
        ResolvedType::Int(s) => s.class_integer(),
        ResolvedType::Host(h) => h.is_int() && (!h.preloaded() || h.value_kind.is_some()),
        _ => false,
    }
}
