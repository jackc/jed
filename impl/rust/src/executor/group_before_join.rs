//! Costed grouping before primary-key joins (planner.md §4). The original
//! query has already resolved. A failed proof or replan keeps that plan.

use super::*;
use crate::ast::SelectItem;

const PARTIAL_COUNT: &str = "__jed_partial_count";

impl Engine {
    pub(super) fn group_before_join(
        &self,
        sel: &Select,
        plan: &SelectPlan,
        rels: &[ScopeRel<'_>],
        refs: &[&TableRef],
    ) -> Option<Box<SelectPlan>> {
        if !(2..=3).contains(&rels.len())
            || refs.len() != rels.len()
            || sel.joins.len() + 1 != rels.len()
            || sel.group_by.is_empty()
            || sel.having.is_some()
            || sel.distinct
            || !sel.distinct_on.is_empty()
            || !sel.windows.is_empty()
            || sel.join_group
            || sel.paren_join
            || !sel.tail.is_empty()
            || plan.has_window
            || !only_aggregate(plan, AggPlan::CountStar)
            || !plan.replay_supported()
        {
            return None;
        }

        // Require a unique largest input, including on a one-to-one edge.
        let mut largest = 0;
        let mut fact = None;
        for (i, (r, t)) in rels.iter().zip(refs).enumerate() {
            if !r.base || r.view.is_some() || t.lateral || t.column_aliases.is_some() {
                return None;
            }
            let n = self.store_scoped(r.db.as_deref(), &r.table.name).count()?;
            if n > largest {
                largest = n;
                fact = Some(i);
            } else if n == largest {
                fact = None;
            }
        }
        let fact = fact?;
        if largest < 256 || rels[fact].table.column_index(PARTIAL_COUNT).is_some() {
            return None;
        }
        if plan.filter.get().is_some_and(|e| e.kreg().is_some())
            || plan
                .joins
                .iter()
                .any(|j| j.on.as_ref().is_none_or(|e| e.kreg().is_some()))
        {
            return None;
        }
        let keys = fact_join_keys(sel, rels, fact)?;
        let alternative = grouped_fact_query(sel, refs[fact], rels, fact, keys)?;
        // The derived input fails replay_supported above. The inner SELECT
        // has only one source, so neither can recursively propose this plan.
        let alt = self
            .plan_select(&alternative, None, &[], &mut ParamTypes::default())
            .ok()?;
        let QueryPlan::Select(inner) = alt.rels.get(fact)?.derived.as_deref()? else {
            return None;
        };
        if alt.column_names != plan.column_names
            || alt.column_types != plan.column_types
            || !only_aggregate(inner, AggPlan::CountStar)
            || (alt.is_agg && !only_aggregate(&alt, AggPlan::SumDecimal))
        {
            return None;
        }
        (self.estimate_select_plan_cost(&alt) < self.estimate_select_plan_cost(plan)).then_some(alt)
    }
}

// ORDER BY an output alias can resolve another copy of the same aggregate.
fn only_aggregate(plan: &SelectPlan, kind: AggPlan) -> bool {
    !plan.agg_specs.is_empty()
        && plan
            .agg_specs
            .iter()
            .all(|s| s.plan == kind && s.host.is_none())
}

fn qualified_column(rels: &[ScopeRel<'_>], expr: &Expr) -> Option<(usize, usize)> {
    let Expr::QualifiedColumn {
        qualifier, name, ..
    } = expr
    else {
        return None;
    };
    let rel = rels.iter().position(|r| &r.label == qualifier)?;
    Some((rel, rels[rel].table.column_index(name)?))
}

// Every fact key tuple has at most one matching dimension tuple. The
// original inner joins still discard missing or NULL keys.
fn fact_join_keys(sel: &Select, rels: &[ScopeRel<'_>], fact: usize) -> Option<Vec<Expr>> {
    let table = rels[fact].table;
    if let Some(filter) = &sel.filter {
        let Expr::Binary {
            op: BinaryOp::Eq,
            lhs,
            rhs,
            ..
        } = filter
        else {
            return None;
        };
        let (ri, col) = qualified_column(rels, lhs)?;
        if ri != fact
            || !table.columns[col].ty.is_integer()
            || !matches!(rhs.as_ref(), Expr::Literal(Literal::Int(_), _))
        {
            return None;
        }
    }
    let mut keys = Vec::with_capacity(sel.joins.len());
    let mut seen = [false; 3];
    let mut previous_key = None;
    for join in &sel.joins {
        if join.kind != JoinKind::Inner {
            return None;
        }
        let Expr::Binary {
            op: BinaryOp::Eq,
            lhs,
            rhs,
            ..
        } = join.on.as_ref()?
        else {
            return None;
        };
        let left = qualified_column(rels, lhs)?;
        let right = qualified_column(rels, rhs)?;
        let (key, (_, col), (ri, dim_col)) = if left.0 == fact {
            (lhs, left, right)
        } else if right.0 == fact {
            (rhs, right, left)
        } else {
            return None;
        };
        let dim = rels[ri].table;
        let ty = &table.columns[col].ty;
        if ri == fact
            || seen[ri]
            || dim.primary_key_index() != Some(dim_col)
            || !ty.is_integer()
            || *ty != dim.columns[dim_col].ty
            || previous_key == Some(col)
        {
            return None;
        }
        seen[ri] = true;
        previous_key = Some(col);
        keys.push(key.as_ref().clone());
    }
    Some(keys)
}

fn grouped_fact_query(
    sel: &Select,
    source: &TableRef,
    rels: &[ScopeRel<'_>],
    fact: usize,
    keys: Vec<Expr>,
) -> Option<Select> {
    let label = &rels[fact].label;
    let SelectItems::Items(items) = &sel.items else {
        return None;
    };
    let mut count = None;
    for (i, item) in items.iter().enumerate() {
        if let Some((ri, _)) = qualified_column(rels, &item.expr)
            && ri != fact
        {
            continue;
        }
        if count.is_some()
            || item.alias.is_none()
            || !matches!(&item.expr,
            Expr::FuncCall { name, star: true, filter: None, distinct: false, agg_order: None,
                over: None, over_name: None, within_group: None, .. } if name == "count")
        {
            return None;
        }
        count = Some(i);
    }
    let count = count?;
    for key in &sel.order_by {
        if key.expr.is_some() || key.collation.is_some() || key.qualifier.as_ref() == Some(label) {
            return None;
        }
        if key.ordinal.is_none()
            && key.qualifier.is_none()
            && !items
                .iter()
                .any(|item| item.alias.as_ref() == Some(&key.column))
        {
            return None;
        }
    }
    let mut grouped = [false; 3];
    grouped[fact] = true;
    for group in &sel.group_by {
        let GroupItem::Set(cols) = group else {
            return None;
        };
        if cols.is_empty() {
            return None;
        }
        for c in cols {
            let (ri, col) = qualified_column(rels, c)?;
            if ri == fact {
                return None;
            }
            if rels[ri].table.primary_key_index() == Some(col) {
                grouped[ri] = true;
            }
        }
    }

    let mut inner_items: Vec<_> = keys
        .iter()
        .map(|key| SelectItem {
            expr: key.clone(),
            alias: None,
        })
        .collect();
    inner_items.push(SelectItem {
        expr: items[count].expr.clone(),
        alias: Some(PARTIAL_COUNT.into()),
    });
    let inner = Select {
        items: SelectItems::Items(inner_items),
        from: Some(source.clone()),
        filter: sel.filter.clone(),
        group_by: keys.into_iter().map(|k| GroupItem::Set(vec![k])).collect(),
        joins: Vec::new(),
        distinct: false,
        distinct_on: Vec::new(),
        having: None,
        windows: Vec::new(),
        order_by: Vec::new(),
        limit: None,
        offset: None,
        join_group: false,
        paren_join: false,
        tail: Vec::new(),
    };
    let derived = TableRef {
        name: label.clone(),
        alias: Some(label.clone()),
        db: None,
        pos: TableRefPos::default(),
        subquery: Some(Box::new(QueryExpr::Select(Box::new(inner)))),
        ..source.clone()
    };
    let mut outer = sel.clone();
    outer.filter = None;
    if fact == 0 {
        outer.from = Some(derived);
    } else {
        outer.joins[fact - 1].table = derived;
    }
    let SelectItems::Items(outputs) = &mut outer.items else {
        return None;
    };
    let partial = Expr::QualifiedColumn {
        qualifier: label.clone(),
        name: PARTIAL_COUNT.into(),
        pos: SrcPos::NONE,
    };
    // Grouping by every dimension PK already gives one partial per result.
    if grouped[..rels.len()].iter().all(|&g| g) {
        outer.group_by.clear();
        outputs[count].expr = partial;
    } else {
        outputs[count].expr = sum_partials(partial);
    }
    Some(outer)
}

fn sum_partials(partial: Expr) -> Expr {
    let sum = Expr::FuncCall {
        name: "sum".into(),
        args: vec![partial],
        arg_names: None,
        star: false,
        distinct: false,
        filter: None,
        variadic: false,
        over: None,
        over_name: None,
        within_group: None,
        agg_order: None,
        pos: SrcPos::NONE,
    };
    Expr::Cast {
        inner: Box::new(sum),
        type_name: "bigint".into(),
        type_mod: None,
        pos: SrcPos::NONE,
        cast_pos: SrcPos::NONE,
        type_pos: SrcPos::NONE,
        noop: Default::default(),
    }
}
