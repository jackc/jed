//! Costed grouping before primary-key joins (planner.md §4). The original
//! query has already resolved. A failed proof or replan keeps that plan.

use super::*;
use crate::ast::SelectItem;

const PARTIAL_COUNT: &str = "__jed_partial_count";
const PARTIAL_SUM: &str = "__jed_partial_sum";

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
            || !plan.replay_supported()
        {
            return None;
        }
        let kind = plan.agg_specs.first()?.plan;
        if !matches!(kind, AggPlan::CountStar | AggPlan::SumDecimal) || !only_aggregate(plan, kind)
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
        if largest < 256 {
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
        let alternative = grouped_fact_query(sel, refs[fact], rels, fact, keys, kind)?;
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
            || !only_aggregate(inner, kind)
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
        && plan.agg_specs.iter().all(|s| {
            s.plan == kind
                && s.host.is_none()
                && match &s.operand {
                    Some(RExpr::Case { arms, .. }) => matches!(
                        arms.as_slice(),
                        [(
                            RExpr::Compare {
                                op: CmpOp::Eq,
                                kreg: None,
                                ..
                            },
                            _
                        )]
                    ),
                    _ => true,
                }
        })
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
            || is_virtual(&table.columns[col])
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
            || is_virtual(&table.columns[col])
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
    mut keys: Vec<Expr>,
    kind: AggPlan,
) -> Option<Select> {
    let label = &rels[fact].label;
    let mut outer = sel.clone();
    let SelectItems::Items(items) = &mut outer.items else {
        return None;
    };
    let mut sums = PartialSums::default();
    let mut count = None;
    for (i, item) in items.iter_mut().enumerate() {
        if let Some((ri, _)) = qualified_column(rels, &item.expr)
            && ri != fact
        {
            continue;
        }
        item.alias.as_ref()?;
        if kind == AggPlan::SumDecimal {
            sums.rewrite(&mut item.expr, &rels[fact])?;
            continue;
        }
        if count.is_some()
            || !matches!(&item.expr,
            Expr::FuncCall { name, star: true, filter: None, distinct: false, agg_order: None,
                over: None, over_name: None, within_group: None, .. } if name == "count")
        {
            return None;
        }
        count = Some(i);
    }
    let (measure, name) = if let Some(i) = count {
        (items[i].expr.clone(), PARTIAL_COUNT)
    } else {
        if let Some(category) = sums.category
            && !keys
                .iter()
                .any(|e| matches!(e, Expr::QualifiedColumn { name, .. } if name == &category))
        {
            keys.push(fact_column(label, category));
        }
        (sum_call(fact_column(label, sums.amount?)), PARTIAL_SUM)
    };
    if keys.len() > 2 || rels[fact].table.column_index(name).is_some() {
        return None;
    }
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
        expr: measure,
        alias: Some(name.into()),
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
    outer.filter = None;
    if fact == 0 {
        outer.from = Some(derived);
    } else {
        outer.joins[fact - 1].table = derived;
    }
    let Some(count) = count else {
        return Some(outer);
    };
    let partial = fact_column(label, PARTIAL_COUNT.into());
    // Grouping by every dimension PK already gives one partial per result.
    if grouped[..rels.len()].iter().all(|&g| g) {
        outer.group_by.clear();
        items[count].expr = partial;
    } else {
        items[count].expr = sum_partials(partial);
    }
    Some(outer)
}

fn fact_column(label: &str, name: String) -> Expr {
    Expr::QualifiedColumn {
        qualifier: label.into(),
        name,
        pos: SrcPos::NONE,
    }
}

fn sum_call(partial: Expr) -> Expr {
    Expr::FuncCall {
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
    }
}

fn sum_partials(partial: Expr) -> Expr {
    Expr::Cast {
        inner: Box::new(sum_call(partial)),
        type_name: "bigint".into(),
        type_mod: None,
        pos: SrcPos::NONE,
        cast_pos: SrcPos::NONE,
        type_pos: SrcPos::NONE,
        noop: Default::default(),
    }
}

// A single exact partial can serve every comparison on the same category.
// Keep the original CASE and final cast, changing just the amount it reads.
#[derive(Default)]
struct PartialSums {
    amount: Option<String>,
    category: Option<String>,
}

impl PartialSums {
    fn rewrite(&mut self, output: &mut Expr, fact: &ScopeRel<'_>) -> Option<()> {
        let call = if let Expr::Cast {
            inner,
            type_name,
            type_mod: None,
            ..
        } = output
        {
            let ty = ScalarType::from_name(type_name)?;
            if !ty.is_integer() || ty.class_body_width() != 8 {
                return None;
            }
            inner.as_mut()
        } else {
            output
        };
        let Expr::FuncCall {
            name,
            args,
            star: false,
            distinct: false,
            filter: None,
            variadic: false,
            agg_order: None,
            within_group: None,
            over: None,
            over_name: None,
            ..
        } = call
        else {
            return None;
        };
        let [arg] = args.as_mut_slice() else {
            return None;
        };
        if name != "sum" {
            return None;
        }
        let column = |expr: &Expr, slot: &mut Option<String>, wide: bool| {
            let name = match expr {
                Expr::Column(name, _) => name,
                Expr::QualifiedColumn {
                    qualifier, name, ..
                } if qualifier == &fact.label => name,
                _ => return None,
            };
            let column = &fact.table.columns[fact.table.column_index(name)?];
            let Type::Scalar(ty) = column.ty else {
                return None;
            };
            if is_virtual(column)
                || !ty.is_integer()
                || wide && ty.class_body_width() != 8
                || slot.as_ref().is_some_and(|previous| previous != name)
            {
                return None;
            }
            *slot = Some(name.clone());
            Some(())
        };
        let amount = if let Expr::Case {
            operand: None,
            whens,
            els,
            ..
        } = arg
        {
            if !matches!(
                els.as_deref(),
                None | Some(Expr::Literal(Literal::Null | Literal::Int(0), _))
            ) {
                return None;
            }
            let [
                (
                    Expr::Binary {
                        op: BinaryOp::Eq,
                        lhs,
                        rhs,
                        ..
                    },
                    amount,
                ),
            ] = whens.as_mut_slice()
            else {
                return None;
            };
            if !matches!(rhs.as_ref(), Expr::Literal(Literal::Int(_), _)) {
                return None;
            }
            column(lhs, &mut self.category, false)?;
            amount
        } else {
            arg
        };
        column(amount, &mut self.amount, true)?;
        *amount = fact_column(&fact.label, PARTIAL_SUM.into());
        Some(())
    }
}
