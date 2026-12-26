//! The output columns a select list expands to (spec/design/grammar.md §8). A position or an output
//! name in ORDER BY, GROUP BY and DISTINCT ON counts and matches these, never the written items.

use super::*;

/// One output column, as a sort or grouping key names it.
pub(crate) enum OutputCol<'a> {
    /// A select item that is no star.
    Item(&'a crate::ast::SelectItem),
    /// A column of `*`, `t.*` or `(t).*` over a relation `t`.
    Column(Resolved),
    /// A field of `(c).*`: the field selection it stands for.
    Field(Expr),
}

/// What a sort key at an output column sorts by.
pub(crate) enum ColTarget<'a> {
    Slot(Resolved),
    Expr(&'a Expr),
}

/// The expanded output columns of a select list, in order.
pub(crate) struct OutputCols<'a> {
    cols: Vec<OutputCol<'a>>,
}

impl<'a> OutputCols<'a> {
    #[inline(never)]
    pub(crate) fn new(
        scope: &Scope,
        items: &'a SelectItems,
        params: &mut ParamTypes,
    ) -> Result<OutputCols<'a>> {
        let mut cols = Vec::new();
        let items = match items {
            SelectItems::All(_) => {
                push_star_slots(scope, &mut cols)?;
                return Ok(OutputCols { cols });
            }
            SelectItems::Items(items) => items,
        };
        for it in items {
            match &it.expr {
                Expr::Star(_) => push_star_slots(scope, &mut cols)?,
                Expr::QualifiedStar { qualifier, .. } => {
                    let columns = qualified_star(scope, qualifier)?;
                    cols.extend(columns.into_iter().map(OutputCol::Column));
                }
                Expr::FieldStar { base, .. } => push_field_star(scope, base, &mut cols, params)?,
                _ => cols.push(OutputCol::Item(it)),
            }
        }
        Ok(OutputCols { cols })
    }

    /// The columns of a query with no key to name one.
    pub(crate) fn none() -> OutputCols<'a> {
        OutputCols { cols: Vec::new() }
    }

    pub(crate) fn len(&self) -> usize {
        self.cols.len()
    }

    /// The 0-based column of the 1-based position `n`, or 42P10 naming `clause`.
    pub(crate) fn at_position(&self, n: i64, clause: &str) -> Result<usize> {
        if n < 1 || n > self.len() as i64 {
            return Err(EngineError::new(
                SqlState::InvalidColumnReference,
                format!("{clause} position {n} is not in select list"),
            ));
        }
        Ok((n - 1) as usize)
    }

    pub(crate) fn col(&self, i: usize) -> &OutputCol<'a> {
        &self.cols[i]
    }

    pub(crate) fn iter(&self) -> impl Iterator<Item = &OutputCol<'a>> {
        self.cols.iter()
    }

    /// Whether a select item is the input column `r`, however either is written, so a sort key naming
    /// it under the trailing `COLLATE` `coll` has its value in the output row (grammar.md §11). An item
    /// written with a `COLLATE` matches a key written with the same one.
    pub(crate) fn has_column(&self, r: Resolved, coll: Option<&str>, scope: &Scope) -> bool {
        let names = |e: &Expr| matches!(scope.column_ref(e), Some(Ok(c)) if c == r);
        self.cols.iter().any(|c| match c {
            OutputCol::Column(c) => *c == r,
            OutputCol::Field(e) => names(e),
            OutputCol::Item(it) => match &it.expr {
                Expr::Collate {
                    inner, collation, ..
                } => coll == Some(collation.as_str()) && names(inner),
                e => names(e),
            },
        })
    }

    /// What a sort key at column `i` sorts by: a plain column its slot, anything else the value.
    pub(crate) fn target(&self, i: usize, scope: &Scope) -> Result<ColTarget<'_>> {
        Ok(match &self.cols[i] {
            OutputCol::Column(r) => ColTarget::Slot(*r),
            OutputCol::Field(e) => expr_target(scope, e)?,
            OutputCol::Item(it) => match &it.expr {
                Expr::Column(name, _) => ColTarget::Slot(scope.resolve_bare(name)?),
                Expr::QualifiedColumn {
                    qualifier, name, ..
                } => ColTarget::Slot(scope.resolve_qualified(qualifier, name)?),
                e => expr_target(scope, e)?,
            },
        })
    }

    /// Resolve a bare key name against the output columns — PostgreSQL's SQL92 rule that an
    /// `ORDER BY` simple name binds an **output** column (an `AS` alias or a derived name —
    /// grammar.md §8/§10) before an input column, the opposite of `GROUP BY`'s precedence. `None`
    /// when no output name matches (the caller falls back to the FROM scope). Matching is
    /// byte-exact (§8). Two columns of the name are ambiguous (`42702`) unless they are the same
    /// input column or the same expression.
    pub(crate) fn named(&self, name: &str, scope: &Scope) -> Result<Option<usize>> {
        let mut found: Option<usize> = None;
        for (i, c) in self.cols.iter().enumerate() {
            let hit = match c {
                OutputCol::Item(it) => match &it.alias {
                    Some(a) => a == name,
                    None => output_name(scope, &it.expr) == name,
                },
                OutputCol::Column(r) => scope.column_of(*r).name == name,
                OutputCol::Field(e) => {
                    matches!(e, Expr::FieldAccess { field, .. } if field == name)
                }
            };
            if !hit {
                continue;
            }
            match found {
                None => found = Some(i),
                Some(prev) if !self.same_value(prev, i, scope) => {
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

    /// Whether output columns `a` and `b` are the same input column or the same expression.
    fn same_value(&self, a: usize, b: usize, scope: &Scope) -> bool {
        match (self.target(a, scope), self.target(b, scope)) {
            (Ok(ColTarget::Slot(x)), Ok(ColTarget::Slot(y))) => x == y,
            (Ok(ColTarget::Expr(x)), Ok(ColTarget::Expr(y))) => x == y,
            // A whole-row reference is a name that resolves to no column.
            (Err(_), Err(_)) => match (&self.cols[a], &self.cols[b]) {
                (OutputCol::Item(x), OutputCol::Item(y)) => x.expr == y.expr,
                _ => false,
            },
            _ => false,
        }
    }
}

/// What a sort key written as the general expression `e` sorts by: a field of a whole-row reference
/// is its column (spec/design/grammar.md §15).
pub(crate) fn expr_target<'e>(scope: &Scope, e: &'e Expr) -> Result<ColTarget<'e>> {
    if let Expr::FieldAccess { base, field } = e
        && let Some(r) = scope.whole_row_field(base, field)
    {
        return Ok(ColTarget::Slot(r?));
    }
    Ok(ColTarget::Expr(e))
}

/// The flat slots a bare `*` expands to, in output order: the FROM planner's order when it fixed one
/// (USING / NATURAL merges, grammar.md §15), else each relation's shown columns.
pub(crate) fn star_slots(scope: &Scope) -> Vec<usize> {
    if let Some(star) = &scope.star {
        return star.clone();
    }
    let mut out = Vec::new();
    for rel in scope.rels.iter().filter(|r| !r.qualifier_only) {
        let shown = rel.table.columns.len() - star_hidden_count(rel, scope.ctes);
        out.extend((rel.offset..rel.offset + shown).filter(|idx| !scope.hidden.contains(idx)));
    }
    out
}

fn push_star_slots(scope: &Scope, cols: &mut Vec<OutputCol>) -> Result<()> {
    star_has_table(scope)?;
    cols.extend(
        star_slots(scope)
            .into_iter()
            .map(|s| OutputCol::Column(Resolved::Local(s))),
    );
    Ok(())
}

/// `*` with nothing to expand — a FROM-less SELECT — is PostgreSQL's exact error (grammar.md §34).
/// Qualifier-only rels don't count: they are RETURNING's old/new pseudo-relations, and that scope
/// always also carries the real relation.
pub(crate) fn star_has_table(scope: &Scope) -> Result<()> {
    if scope.rels.iter().all(|r| r.qualifier_only) {
        return Err(EngineError::new(
            SqlState::SyntaxError,
            "SELECT * with no tables specified is not valid",
        ));
    }
    Ok(())
}

/// The columns `qualifier.*` expands to, in catalog order (grammar.md §15): those of a FROM relation, or
/// of an inner label of an unaliased parenthesized join, in the nearest scope outward that has the
/// label. An unknown label is 42P01, one naming both is 42P09 (as for a qualified column,
/// `resolve_qualified`).
pub(crate) fn qualified_star(scope: &Scope, qualifier: &str) -> Result<Vec<Resolved>> {
    let rel = scope.rels.iter().position(|r| r.label == qualifier);
    let sub = scope.sub_rels.iter().find(|sr| sr.label == qualifier);
    if rel.is_some() && sub.is_some() {
        return Err(EngineError::new(
            SqlState::AmbiguousAlias,
            format!("table reference {qualifier} is ambiguous"),
        ));
    }
    if rel.is_none() && sub.is_none() {
        let Some(parent) = scope.parent else {
            return Err(missing_from_entry(qualifier));
        };
        let columns = qualified_star(parent, qualifier)?;
        return Ok(columns.into_iter().map(outer_of).collect());
    }
    scope.hit(qualifier)?;
    let Some(ri) = rel else {
        let slots = &sub.expect("one of the two").slots;
        return Ok(slots.iter().copied().map(Resolved::Local).collect());
    };
    let rel = &scope.rels[ri];
    // A write through a view exposes the view's columns (views.md §15.2).
    if let Some(layer) = rel.layer {
        return Ok((0..layer.columns.len())
            .map(|col| Resolved::Layer {
                level: 0,
                rel: ri,
                col,
            })
            .collect());
    }
    let shown = rel.table.columns.len() - star_hidden_count(rel, scope.ctes);
    Ok((rel.offset..rel.offset + shown)
        .map(Resolved::Local)
        .collect())
}

/// The fields `(base).*` expands to: the columns themselves for a whole-row reference, else one
/// field selection each. A base that is no composite pushes nothing; the
/// projection reports it.
fn push_field_star(
    scope: &Scope,
    base: &Expr,
    cols: &mut Vec<OutputCol>,
    params: &mut ParamTypes,
) -> Result<()> {
    if let Some((_, columns)) = scope.whole_row_columns(base) {
        cols.extend(columns?.into_iter().map(OutputCol::Column));
        return Ok(());
    }
    let names: Vec<String> = match composite_of_expr(scope, base) {
        Some(def) => def.fields.iter().map(|f| f.name.clone()).collect(),
        None => {
            // Only the type is read, so every column may be a grouping key and what the context
            // collects is dropped.
            let width = scope.width();
            let mut ctx = AggCtx::GroupedWindow {
                group_keys: (0..width).collect(),
                group_key_exprs: (0..width).map(|_| None).collect(),
                agg_specs: Vec::new(),
                grouping_specs: Vec::new(),
                window_specs: Vec::new(),
                window_keys: Vec::new(),
            };
            match resolve(scope, base, None, &mut ctx, params)?.1 {
                ResolvedType::Composite(c) => c.fields.into_iter().map(|(n, _)| n).collect(),
                _ => return Ok(()),
            }
        }
    };
    cols.extend(names.into_iter().map(|field| {
        OutputCol::Field(Expr::FieldAccess {
            base: Box::new(base.clone()),
            field,
        })
    }));
    Ok(())
}

/// Whether a select item is `*`, `t.*` or `(c).*`.
pub(crate) fn is_star(it: &crate::ast::SelectItem) -> bool {
    matches!(
        it.expr,
        Expr::Star(_) | Expr::QualifiedStar { .. } | Expr::FieldStar { .. }
    )
}

/// The written select item behind each output column of a query, for the rules that read an untyped
/// literal, a NULL or a `$N` (spec/design/grammar.md §24, §25) and for error locations.
#[derive(Clone, Copy)]
pub(crate) struct WrittenItems<'a> {
    query: &'a QueryExpr,
    /// [`SelectPlan::written_items`]; `None` when item `i` is output column `i`.
    columns: Option<&'a [Option<usize>]>,
}

impl<'a> WrittenItems<'a> {
    /// The items of `query`, whose plan is `plan`.
    pub(crate) fn planned(query: &'a QueryExpr, plan: &'a QueryPlan) -> WrittenItems<'a> {
        WrittenItems {
            query,
            columns: plan.written_items(),
        }
    }

    /// The items of `query` before it is planned, `columns` being its [`items_by_width`].
    pub(crate) fn unplanned(
        query: &'a QueryExpr,
        columns: Option<&'a [Option<usize>]>,
    ) -> WrittenItems<'a> {
        WrittenItems { query, columns }
    }

    fn item(&self, s: &'a Select, i: usize) -> Option<&'a crate::ast::SelectItem> {
        let SelectItems::Items(items) = &s.items else {
            return None;
        };
        written_item(items, self.columns, i)
    }

    /// The location of output column `i` — of a set-operation operand, an `INSERT … SELECT` source
    /// (spec/design/error-fields.md §10.2): the select-list expression of a plain `SELECT`; unknown
    /// for a star's column or any other operand.
    pub(crate) fn location(&self, i: usize) -> SrcPos {
        match self.query {
            QueryExpr::Select(s) => self
                .item(s, i)
                .map_or(SrcPos::NONE, |it| it.expr.location()),
            QueryExpr::SetOp(_) | QueryExpr::With(_) => SrcPos::NONE,
        }
    }

    /// Whether output column `i` is a bare string literal that PostgreSQL leaves `unknown` for its
    /// context to type ([`Self::unknown_item`]).
    pub(crate) fn is_string_literal(&self, i: usize) -> bool {
        self.string_literal(i).is_some()
    }

    /// The text and location of output column `i` when [`Self::is_string_literal`].
    pub(crate) fn string_literal(&self, i: usize) -> Option<(&'a str, u32)> {
        match &self.unknown_item(i)?.expr {
            Expr::Literal(Literal::Text(s), loc) => Some((s.as_str(), loc.0)),
            _ => None,
        }
    }

    /// The bare parameter (its 1-based number) of output column `i` of an `INSERT ... SELECT` source
    /// that the target column types (spec/design/api.md §5) — the same positions where a string
    /// literal adapts ([`Self::unknown_item`]).
    pub(crate) fn param(&self, i: usize) -> Option<u32> {
        match self.unknown_item(i)?.expr {
            Expr::Param(n, _) => Some(n),
            _ => None,
        }
    }

    /// The select item of output column `i` where PostgreSQL leaves an untyped item (a string literal
    /// or a bare parameter) `unknown` for the target column to type: an item of a plain SELECT's list
    /// (also under a nested WITH) that no ORDER BY or GROUP BY key names by ordinal or alias. A set
    /// operation, a `VALUES` query, `SELECT DISTINCT`, or a sort/grouping key on the item resolves it
    /// to text first (spec/design/grammar.md §24).
    pub(crate) fn unknown_item(&self, i: usize) -> Option<&'a crate::ast::SelectItem> {
        let mut query = self.query;
        while let QueryExpr::With(w) = query {
            query = &w.body;
        }
        let QueryExpr::Select(s) = query else {
            return None;
        };
        if s.distinct {
            return None;
        }
        let item = self.item(s, i)?;
        let ordinal = i as i64 + 1;
        let names_item = |e: &Expr| match e {
            Expr::Literal(Literal::Int(n), _) => *n == ordinal,
            Expr::Column(c, _) => item.alias.as_deref() == Some(c.as_str()),
            _ => false,
        };
        let sorted = s.order_by.iter().any(|k| {
            k.ordinal == Some(ordinal)
                || (k.ordinal.is_none()
                    && k.expr.is_none()
                    && k.qualifier.is_none()
                    && item.alias.as_deref() == Some(k.column.as_str()))
        });
        let mut grouped = false;
        for g in &s.group_by {
            g.for_each_expr(&mut |e| grouped |= names_item(e));
        }
        (!sorted && !grouped).then_some(item)
    }

    /// Whether a bare parameter stands between two stars, where only planning tells its column.
    pub(crate) fn has_param_between_stars(&self) -> bool {
        let Some(items) = select_items(self.query) else {
            return false;
        };
        let first = items.iter().position(is_star);
        let last = items.iter().rposition(is_star);
        match (first, last) {
            (Some(first), Some(last)) => items[first..last]
                .iter()
                .any(|it| matches!(it.expr, Expr::Param(..))),
            _ => false,
        }
    }
}

/// The written item of output column `i` of the list `items`, given its
/// [`SelectPlan::written_items`]; `None` for a star's column.
pub(crate) fn written_item<'a>(
    items: &'a [crate::ast::SelectItem],
    columns: Option<&[Option<usize>]>,
    i: usize,
) -> Option<&'a crate::ast::SelectItem> {
    match columns {
        Some(columns) => items.get((*columns.get(i)?)?),
        None => items.get(i),
    }
}

/// The select list of a plain SELECT (also under a nested WITH), unless it is a lone `*`.
fn select_items(mut query: &QueryExpr) -> Option<&[crate::ast::SelectItem]> {
    while let QueryExpr::With(w) = query {
        query = &w.body;
    }
    match query {
        QueryExpr::Select(s) => match &s.items {
            SelectItems::Items(items) => Some(items),
            SelectItems::All(_) => None,
        },
        _ => None,
    }
}

/// What is known of [`SelectPlan::written_items`] before `query` is planned, when it must have
/// `width` output columns: the items before the first star and after the last one. `None` when the
/// list has no star.
pub(crate) fn items_by_width(query: &QueryExpr, width: usize) -> Option<Vec<Option<usize>>> {
    let items = select_items(query)?;
    let first = items.iter().position(is_star)?;
    let after = items.len() - 1 - items.iter().rposition(is_star)?;
    let mut columns: Vec<Option<usize>> = (0..width).map(|i| (i < first).then_some(i)).collect();
    if first + after <= width {
        for k in 0..after {
            columns[width - after + k] = Some(items.len() - after + k);
        }
    }
    Some(columns)
}
