//! Estimate how far a PK-ordered LIMIT must scan through indexed existence filters.
//! Rank only the keys present in complete statistics and process gaps in bulk.
use super::*;
use std::collections::BTreeMap;

pub(in crate::executor) struct OrderedExistence {
    pub(in crate::executor) input_rows: i64,
    pub(in crate::executor) filter: PlanEstimate,
}

enum OrderedKeys {
    Listed(Vec<i64>),
    Dense(i64),
}

impl OrderedKeys {
    fn from_statistics(fact: &ColumnStatistics) -> Option<Self> {
        if fact.complete_mcv() {
            let mut keys = Vec::with_capacity(fact.mcv.len());
            for entry in &fact.mcv {
                let Value::Int(key) = entry.value.value else {
                    return None;
                };
                keys.push(key);
            }
            // Each primary key occurs once, so MCV tie order is key order.
            return Some(Self::Listed(keys));
        }
        let Value::Int(lo) = fact.histogram.first()?.value else {
            return None;
        };
        let Value::Int(hi) = fact.histogram.last()?.value else {
            return None;
        };
        (hi.checked_sub(lo)?.checked_add(1)? == fact.analyzed_rows).then_some(Self::Dense(lo))
    }

    fn rank(&self, key: i64, rows: i64, reverse: bool) -> Option<i64> {
        let offset = match self {
            Self::Listed(keys) => keys.binary_search(&key).ok()? as i64,
            Self::Dense(lo) => key.checked_sub(*lo)?,
        };
        (0..rows)
            .contains(&offset)
            .then(|| if reverse { rows - offset } else { offset + 1 })
    }
}

struct RankedProbe<'a> {
    join: &'a ExistenceJoin,
    height: i64,
    hits: i64,
    misses: i64,
}

// A rank's bits identify the predicates with a matching key. Gaps have
// zero bits, and can be priced as a single run even for anti-only filters.
fn estimate_ranked_prefix(
    rows: i64,
    target: i64,
    ranks: BTreeMap<i64, u64>,
    mut probes: Vec<RankedProbe>,
) -> OrderedExistence {
    let mut required = 0u64;
    for (i, probe) in probes.iter().enumerate() {
        if !probe.join.anti {
            required |= 1 << i;
        }
    }
    let mut input_rows = 0;
    let mut logical = 0;
    let mut run = |len: i64, matches: u64| {
        let passes = matches == required;
        let remaining = (target - logical).max(0);
        if passes {
            logical += len;
        }
        if remaining == 0 || len == 0 {
            return;
        }
        let visits = if passes { len.min(remaining) } else { len };
        input_rows += visits;
        for (i, probe) in probes.iter_mut().enumerate() {
            let hit = matches & (1 << i) != 0;
            if hit {
                probe.hits += visits;
            } else {
                probe.misses += visits;
            }
            if hit == probe.join.anti {
                break;
            }
        }
    };
    let mut previous = 0;
    for (rank, matches) in ranks {
        run(rank - previous - 1, 0);
        run(1, matches);
        previous = rank;
    }
    run(rows - previous, 0);

    let mut filter = PlanEstimate::empty(target.min(logical));
    filter.logical_rows = logical;
    // Every input pays the AND chain. EXISTS and NOT only run when reached.
    filter.add_unit(
        UNIT_OPERATOR_EVAL,
        sat_mul(input_rows, probes.len() as i64 - 1),
    );
    for probe in probes {
        filter = filter.add(&probe.join.estimate(probe.hits));
        filter.add_unit(UNIT_PAGE_READ, sat_mul(probe.height, probe.misses));
        let reached = sat_add(probe.hits, probe.misses);
        filter.add_unit(
            UNIT_OPERATOR_EVAL,
            sat_mul(reached, 1 + i64::from(probe.join.anti)),
        );
    }
    OrderedExistence { input_rows, filter }
}

impl Engine {
    fn full_key_statistics(&self, rel: &ScopeRel, key: usize) -> Option<&ColumnStatistics> {
        let fact = self.column_statistics_scoped(rel.db.as_deref(), &rel.table.name, key)?;
        let store = self.store_scoped(rel.db.as_deref(), &rel.table.name);
        (!fact.stale
            && i64::from(fact.sample_rows) == fact.analyzed_rows
            && store.count()? == fact.analyzed_rows)
            .then_some(fact)
    }

    // estimator.md §8.3. Only selected indexed joins have enough evidence
    // to price the short-circuiting probes of the ordered outer stream.
    pub(in crate::executor) fn estimate_ordered_existence(
        &self,
        sp: &SelectPlan,
        scan: &PlanEstimate,
    ) -> Option<OrderedExistence> {
        let limit = sp.limit?;
        let count = sp.phys.existence_filters.len();
        if !(1..=MAX_TERMS).contains(&count)
            || !sp.phys.pk_ordered
            || !matches!(sp.phys.rel_bounds.as_slice(), [None])
            || sp.distinct
            || sp.distinct_on > 0
            || !streaming_scan_eligible(sp)
        {
            return None;
        }
        let mut terms = Vec::new();
        estimator_flatten_boolean(sp.filter.get()?, true, &mut terms);
        if terms.len() != count {
            return None;
        }
        let outer = self.estimate_plan_rel_scope(&sp.rels[0])?;
        let [pk] = outer.table.pk.as_slice() else {
            return None;
        };
        if !outer.table.columns[*pk].ty.is_integer() {
            return None;
        }
        let fact = self.full_key_statistics(&outer, *pk)?;
        let rows = fact.analyzed_rows;
        if scan.rows != rows || scan.logical_rows != rows {
            return None;
        }
        let keys = OrderedKeys::from_statistics(fact)?;
        let mut ranks = BTreeMap::new();
        let mut probes = Vec::with_capacity(count);
        for (i, term) in terms.into_iter().enumerate() {
            let term = match term {
                RExpr::Not(child, _) => child.as_ref(),
                _ => term,
            };
            let RExpr::Subquery { plan, .. } = term else {
                return None;
            };
            let QueryPlan::Select(inner) = plan.as_ref() else {
                return None;
            };
            let join = inner.phys.existence.as_ref()?;
            let Method::Index { only } = join.method else {
                return None;
            };
            let [key] = join.keys.as_slice() else {
                return None;
            };
            if key.outer != *pk || (!only && join.anti) {
                return None;
            }
            let scope = self.estimate_plan_rel_scope(&inner.rels[0])?;
            let driver = self.full_key_statistics(&scope, key.inner)?;
            if !driver.complete_mcv() {
                return None;
            }
            if !only && let Some(min) = driver.mcv.iter().map(|entry| entry.frequency).min() {
                let population = self.first_match_population(
                    inner,
                    &scope,
                    join.residual.as_ref(),
                    i64::from(min),
                )?;
                if estimate_rows(&population.selectivity, population.hits) <= 1 {
                    return None;
                }
            }
            for entry in &driver.mcv {
                let Value::Int(value) = entry.value.value else {
                    return None;
                };
                if let Some(rank) = keys.rank(value, rows, sp.phys.pk_reverse) {
                    *ranks.entry(rank).or_insert(0) |= 1u64 << i;
                }
            }
            let ScanBound::Index(index) = inner.phys.rel_bounds[0].as_ref()? else {
                return None;
            };
            let snapshot = self.relation_snap(scope.db.as_deref(), &scope.table.name);
            probes.push(RankedProbe {
                join,
                height: snapshot.index_store(&index.name_key).height() as i64,
                hits: 0,
                misses: 0,
            });
        }
        let target = if limit == 0 {
            0
        } else {
            sat_add(limit, sp.offset.unwrap_or(0))
        };
        Some(estimate_ranked_prefix(rows, target, ranks, probes))
    }
}
