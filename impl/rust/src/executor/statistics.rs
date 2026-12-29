//! P9 deterministic column statistics collection and snapshot state.

use super::*;
use crate::estimator_constants::{
    SELECTIVITY_INEQUALITY, SELECTIVITY_PAIRED_RANGE, STATISTICS_HISTOGRAM_BOUNDS,
    STATISTICS_INTERPOLATION_SCALE, STATISTICS_KMV_HASHES, STATISTICS_MAX_VALUE_BYTES,
    STATISTICS_MCV_ENTRIES, STATISTICS_NDV_SCALE_DENOMINATOR, STATISTICS_NDV_SCALE_NUMERATOR,
    STATISTICS_SAMPLE_ROWS, STATISTICS_TERM_BUCKET_WIDTH, STATISTICS_TERM_ENTRIES,
};
use std::cmp::Ordering;
use std::collections::BinaryHeap;
use std::rc::Rc;
use std::sync::Arc;

#[derive(Clone, Debug)]
pub(crate) struct StatisticsValue {
    pub(crate) value: Value,
    pub(crate) key: Vec<u8>,
}

#[derive(Clone, Debug)]
pub(crate) struct StatisticsMcv {
    pub(crate) value: StatisticsValue,
    pub(crate) frequency: u32,
}

#[derive(Clone, Debug)]
pub(crate) struct ColumnStatistics {
    pub(crate) analyzed_rows: i64,
    pub(crate) stale: bool,
    pub(crate) null_count: i64,
    pub(crate) width_sum: i64,
    pub(crate) distinct_count: Option<i64>,
    pub(crate) sample_rows: u32,
    pub(crate) sample_nonnull_rows: u32,
    pub(crate) mcv: Vec<StatisticsMcv>,
    pub(crate) histogram: Vec<StatisticsValue>,
    /// GIN term facts, present exactly for a term-eligible column (statistics.md §4.5).
    pub(crate) terms: Option<TermStatistics>,
}

impl ColumnStatistics {
    pub(super) fn complete_mcv(&self) -> bool {
        !self.stale
            && i64::from(self.sample_rows) == self.analyzed_rows
            && self.mcv.iter().map(|v| u64::from(v.frequency)).sum::<u64>()
                == u64::from(self.sample_nonnull_rows)
    }
}

/// A term-eligible column's GIN term facts (statistics.md §4.5): the saturated count of term
/// occurrences, the row-count estimate for an unlisted term (0 = the list is complete), and the
/// most common terms with their row counts, in descending count then ascending byte order.
#[derive(Clone, Debug, Default)]
pub(crate) struct TermStatistics {
    pub(crate) occurrences: i64,
    pub(crate) untracked_rows: i64,
    pub(crate) entries: Vec<(Vec<u8>, i64)>,
}

/// Does this resolved column type have a GIN operator class (statistics.md §4.5)? `jsonb` (its
/// entry's `jsonb_ops`, gin.md §2.1), or an array whose element type a GIN index admits.
pub(crate) fn term_eligible(ct: &ColType) -> bool {
    match ct {
        ColType::Host(h) => h.entry.is_jsonb(),
        ColType::Array(elem) => gin_element_admitted(elem),
        _ => false,
    }
}

/// PostgreSQL's lossy counting over GIN term occurrences (statistics.md §4.5), bucket width
/// `STATISTICS_TERM_BUCKET_WIDTH`. Removal is a per-entry predicate, so the map's iteration order
/// never reaches the result.
#[derive(Default)]
struct TermCounter {
    occurrences: i64,
    entries: HashMap<Vec<u8>, (i64, i64)>,
    pruned: bool,
    oversized: bool,
}

impl TermCounter {
    fn add(&mut self, term: &[u8]) {
        self.occurrences = self.occurrences.saturating_add(1);
        let bucket =
            (self.occurrences + STATISTICS_TERM_BUCKET_WIDTH - 1) / STATISTICS_TERM_BUCKET_WIDTH;
        if term.len() > STATISTICS_MAX_VALUE_BYTES {
            self.oversized = true;
        } else if let Some(entry) = self.entries.get_mut(term) {
            entry.0 += 1;
        } else {
            self.entries.insert(term.to_vec(), (1, bucket - 1));
        }
        if self.occurrences % STATISTICS_TERM_BUCKET_WIDTH == 0 {
            let before = self.entries.len();
            self.entries
                .retain(|_, (count, delta)| *count + *delta > bucket);
            self.pruned |= self.entries.len() != before;
        }
    }

    fn finish(self) -> TermStatistics {
        let mut ranked: Vec<(Vec<u8>, i64)> = self
            .entries
            .into_iter()
            .map(|(term, (count, _))| (term, count))
            .collect();
        ranked.sort_by(|a, b| b.1.cmp(&a.1).then_with(|| a.0.cmp(&b.0)));
        let mut untracked = 0i64;
        if let Some((_, count)) = ranked.get(STATISTICS_TERM_ENTRIES) {
            untracked = untracked.max(*count);
        }
        if self.pruned {
            untracked = untracked.max(
                self.occurrences / STATISTICS_TERM_BUCKET_WIDTH
                    + i64::from(self.occurrences % STATISTICS_TERM_BUCKET_WIDTH != 0),
            );
        }
        if self.oversized {
            untracked = untracked.max(1);
        }
        ranked.truncate(STATISTICS_TERM_ENTRIES);
        TermStatistics {
            occurrences: self.occurrences,
            untracked_rows: untracked,
            entries: ranked,
        }
    }
}

#[derive(Debug)]
struct SampleRow {
    priority: u64,
    ordinal: u64,
    nonnull: bool,
    oversized: bool,
    retained: Option<StatisticsValue>,
}

impl PartialEq for SampleRow {
    fn eq(&self, other: &Self) -> bool {
        (self.priority, self.ordinal) == (other.priority, other.ordinal)
    }
}
impl Eq for SampleRow {}
impl PartialOrd for SampleRow {
    fn partial_cmp(&self, other: &Self) -> Option<Ordering> {
        Some(self.cmp(other))
    }
}
impl Ord for SampleRow {
    fn cmp(&self, other: &Self) -> Ordering {
        (self.priority, self.ordinal).cmp(&(other.priority, other.ordinal))
    }
}

/// `stats_hash` (statistics.md §4.0): FNV-1a-64 finished by splitmix64's finalizer, so the row-sample
/// priority and the KMV state see a uniform hash even over short, structured keys.
fn stats_hash(bytes: &[u8]) -> u64 {
    let mut hash = 0xcbf29ce484222325u64;
    for &byte in bytes {
        hash ^= u64::from(byte);
        hash = hash.wrapping_mul(0x100000001b3);
    }
    hash ^= hash >> 30;
    hash = hash.wrapping_mul(0xbf58_476d_1ce4_e5b9);
    hash ^= hash >> 27;
    hash = hash.wrapping_mul(0x94d0_49bb_1331_11eb);
    hash ^ (hash >> 31)
}

/// Whether a column type has a distribution (statistics.md §4): not a container, not a scalar
/// without an equality (`json`, `jsonpath`: layout-classes.md §13.3 item 4), and not the `jsonb`
/// class, which has an equality and no distribution form yet — kept by name of the class (§13.7 7j
/// item 3).
pub(crate) fn distribution_eligible(ty: &Type) -> bool {
    match ty {
        Type::Scalar(s) if !s.has_equality() => false,
        Type::Host(h) if h.layout.class() == crate::layout_gen::LayoutClass::Jsonb => false,
        // A built-in with no scalar member whose inline values have no equality (json,
        // builtin-registration.md §3.6 item 5) has no key, as its scalar had none.
        Type::Host(h)
            if h.entry
                .as_ref()
                .is_some_and(|e| e.inline_scalarless().is_some() && !e.comparable()) =>
        {
            false
        }
        // An enum keys its facts by sort key (statistics.md §4.1, enum.md §6).
        Type::Scalar(_) | Type::Range(_) | Type::Enum(_) | Type::Host(_) => true,
        Type::Composite(_) | Type::Array(_) | Type::Record(_) => false,
    }
}

fn retain_lowest_sample(heap: &mut BinaryHeap<SampleRow>, row: SampleRow) {
    if heap.len() < STATISTICS_SAMPLE_ROWS {
        heap.push(row);
    } else if heap.peek().is_some_and(|largest| row < *largest) {
        heap.pop();
        heap.push(row);
    }
}

// Return true only after observing a distinct hash beyond the exact-count capacity.
fn retain_kmv(heap: &mut BinaryHeap<u64>, seen: &mut HashSet<u64>, hash: u64) -> bool {
    if seen.contains(&hash) {
        return false;
    }
    if heap.len() < STATISTICS_KMV_HASHES {
        heap.push(hash);
        seen.insert(hash);
        return false;
    }
    if heap.peek().is_some_and(|largest| hash < *largest) {
        let removed = heap.pop().expect("nonempty KMV heap");
        seen.remove(&removed);
        heap.push(hash);
        seen.insert(hash);
    }
    true
}

fn kmv_count(heap: &BinaryHeap<u64>, nonnull_rows: i64, overflow: bool) -> i64 {
    if !overflow {
        return heap.len() as i64;
    }
    let r = u128::from(*heap.peek().expect("full KMV heap"));
    let numerator = (STATISTICS_KMV_HASHES as u128 - 1) << 64;
    let denominator = r + 1;
    let estimate = numerator.div_ceil(denominator);
    estimate
        .max(STATISTICS_KMV_HASHES as u128 + 1)
        .min(nonnull_rows.max(0) as u128) as i64
}

fn finish_distribution(
    mut sample: Vec<SampleRow>,
    analyzed_rows: i64,
    distinct_count: i64,
) -> (u32, Vec<StatisticsMcv>, Vec<StatisticsValue>) {
    let sample_nonnull = sample.iter().filter(|row| row.nonnull).count() as u32;
    if sample_nonnull == 0 {
        return (0, Vec::new(), Vec::new());
    }
    let has_oversized = sample.iter().any(|row| row.nonnull && row.oversized);
    let mut retained: Vec<StatisticsValue> =
        sample.drain(..).filter_map(|row| row.retained).collect();
    retained.sort_by(|a, b| a.key.cmp(&b.key));

    #[derive(Clone)]
    struct Group {
        value: StatisticsValue,
        frequency: u32,
    }
    let mut groups: Vec<Group> = Vec::new();
    for value in retained {
        if let Some(last) = groups.last_mut()
            && last.value.key == value.key
        {
            last.frequency += 1;
        } else {
            groups.push(Group {
                value,
                frequency: 1,
            });
        }
    }

    let complete = analyzed_rows <= STATISTICS_SAMPLE_ROWS as i64;
    let all_groups = complete && !has_oversized && groups.len() <= STATISTICS_MCV_ENTRIES;
    let mut selected: Vec<Group> = groups
        .iter()
        .filter(|group| {
            all_groups
                || (group.frequency >= 2
                    && i64::from(group.frequency).saturating_mul(distinct_count)
                        > i64::from(sample_nonnull))
        })
        .cloned()
        .collect();
    selected.sort_by(|a, b| {
        b.frequency
            .cmp(&a.frequency)
            .then_with(|| a.value.key.cmp(&b.value.key))
    });
    selected.truncate(STATISTICS_MCV_ENTRIES);
    let selected_keys: HashSet<Vec<u8>> = selected.iter().map(|g| g.value.key.clone()).collect();
    let mcv = selected
        .into_iter()
        .map(|group| StatisticsMcv {
            value: group.value,
            frequency: group.frequency,
        })
        .collect();

    if has_oversized {
        return (sample_nonnull, mcv, Vec::new());
    }
    let remaining: Vec<StatisticsValue> = groups
        .into_iter()
        .filter(|group| !selected_keys.contains(&group.value.key))
        .flat_map(|group| std::iter::repeat_n(group.value, group.frequency as usize))
        .collect();
    if remaining.len() < 2 {
        return (sample_nonnull, mcv, Vec::new());
    }
    let bounds = STATISTICS_HISTOGRAM_BOUNDS.min(remaining.len());
    let histogram = (0..bounds)
        .map(|i| {
            let rank = i * (remaining.len() - 1) / (bounds - 1);
            remaining[rank].clone()
        })
        .collect();
    (sample_nonnull, mcv, histogram)
}

/// One analyzed column scaled to the table's exact current row count. Keep
/// the scaled frequencies in persisted order, sharing the immutable keys.
pub(crate) struct CurrentColumnStatistics {
    pub(crate) rows: i64,
    pub(crate) null_rows: i64,
    pub(crate) nonnull_rows: i64,
    pub(crate) ndv: Option<i64>,
    pub(crate) average_width: Option<i64>,
    mcv: Vec<i64>,
    residual: i64,
    fact: Arc<ColumnStatistics>,
    // Whether the column type interpolates within a bucket (statistics.md §6.2).
    interpolates: bool,
    complete_mcv: bool,
}

impl CurrentColumnStatistics {
    fn entries(&self) -> impl Iterator<Item = (&[u8], i64)> {
        self.fact
            .mcv
            .iter()
            .map(|e| e.value.key.as_slice())
            .zip(self.mcv.iter().copied())
    }

    /// MCV frequencies are already scaled and capped at the current non-NULL population.
    pub(super) fn mcv_population(&self) -> (i64, i64) {
        (self.mcv.len() as i64, self.nonnull_rows - self.residual)
    }

    /// Project only retained text samples (estimator.md §7.3). A repeated
    /// histogram bound alone says nothing about how many keys collapse.
    pub(super) fn substring_ndv(&self, window: &SubstringWindow) -> Option<i64> {
        let ndv = self.ndv?;
        if !self.complete_mcv && self.fact.histogram.is_empty() {
            return None;
        }
        let mut seen = HashMap::new();
        let mut collapsed = false;
        for sample in self
            .fact
            .mcv
            .iter()
            .map(|entry| &entry.value)
            .chain(&self.fact.histogram)
        {
            let Value::Text(source) = &sample.value else {
                return None;
            };
            let value = window.select(source);
            if let Some(previous) = seen.insert(value, source)
                && previous != source
            {
                collapsed = true;
            }
        }
        (!seen.is_empty() && (self.complete_mcv || collapsed)).then_some(ndv.min(seen.len() as i64))
    }
}

/// A plan-time comparison operand converted to the column's type: its statistics key and the
/// typed value §6.2's within-bucket interpolation measures. `beyond` is `Greater` for an integer
/// above the column type's range, `Less` for one below it, and `Equal` otherwise (§6).
pub(crate) struct StatisticsProbe {
    key: Vec<u8>,
    value: Value,
    beyond: Ordering,
}

/// Whether a column type has the numeric distance statistics.md §6.2 interpolates over.
fn statistics_interpolates(ty: &Type) -> bool {
    // A numeric layout class: the integer classes and decimal (layout-classes.md §3), a host
    // type's included (host-types.md §8).
    match ty {
        Type::Scalar(s) => s.class_numeric(),
        // A host type of a numeric class (an integer class, decimal) interpolates as the built-in
        // of its class (host-types.md §8).
        Type::Host(h) => crate::layout::class_info(h.layout.class()).numeric,
        _ => false,
    }
}

/// `floor(S × (v - lo) / (hi - lo))` for `lo < v < hi` (statistics.md §6.2), or `None` when the
/// values are not one interpolating family.
fn statistics_bucket_offset(lo: &Value, v: &Value, hi: &Value) -> Option<i64> {
    fn position(value: &Value) -> Option<i64> {
        match value {
            Value::Int(v) | Value::Timestamp(v) | Value::Timestamptz(v) | Value::Time(v) => {
                Some(*v)
            }
            Value::Date(v) => Some(i64::from(*v)),
            Value::Host(h) => h.as_int(),
            _ => None,
        }
    }
    let scale = STATISTICS_INTERPOLATION_SCALE;
    // A decimal-class host value measures as a decimal (host-types.md §8).
    let carrier = |x: &Value| match x {
        Value::Host(h) => h.as_decimal().cloned(),
        Value::Decimal(d) => Some(d.clone()),
        _ => None,
    };
    if let (Value::Host(_), Value::Host(_), Value::Host(_)) = (lo, v, hi)
        && let (Some(lo), Some(v), Some(hi)) = (carrier(lo), carrier(v), carrier(hi))
    {
        return statistics_bucket_offset(
            &Value::Decimal(lo),
            &Value::Decimal(v),
            &Value::Decimal(hi),
        );
    }
    if let (Value::Decimal(lo), Value::Decimal(v), Value::Decimal(hi)) = (lo, v, hi) {
        let offset = v.add_uncapped(&lo.neg());
        let width = hi.add_uncapped(&lo.neg());
        if width.is_zero() || width.is_negative() || offset.is_negative() {
            return None;
        }
        // The exact floor: subtract the remainder, then the division has an integer quotient.
        let scaled = Decimal::from_i64(scale).mul_exact(&offset);
        let remainder = scaled.rem(&width).ok()?;
        let quotient = scaled.add_uncapped(&remainder.neg()).div(&width).ok()?;
        return quotient.to_i64_round().map(|q| q.clamp(0, scale));
    }
    let (lo, v, hi) = (position(lo)?, position(v)?, position(hi)?);
    let offset = i128::from(v) - i128::from(lo);
    let width = i128::from(hi) - i128::from(lo);
    if width <= 0 || offset < 0 {
        return None;
    }
    Some((i128::from(scale) * offset / width).clamp(0, i128::from(scale)) as i64)
}

/// The probe's histogram position in units of `1 / ((bound_count - 1) × S)` (statistics.md §6.2):
/// the step ordinal for a type without a numeric distance, interpolated within the bucket otherwise.
fn statistics_histogram_cdf(
    current: &CurrentColumnStatistics,
    probe: &StatisticsProbe,
    inclusive: bool,
) -> i64 {
    let scale = STATISTICS_INTERPOLATION_SCALE;
    let key = probe.key.as_slice();
    let histogram = &current.fact.histogram;
    let below = histogram.partition_point(|bound| bound.key.as_slice() < key);
    let through = histogram.partition_point(|bound| bound.key.as_slice() <= key);
    if !current.interpolates {
        return (if inclusive { through } else { below }) as i64 * scale;
    }
    let bounds = histogram.len();
    if below < through {
        return (if inclusive { through - 1 } else { below }) as i64 * scale;
    }
    if below == 0 {
        return 0;
    }
    if below == bounds {
        return (bounds as i64 - 1) * scale;
    }
    let offset = statistics_bucket_offset(
        &histogram[below - 1].value,
        &probe.value,
        &histogram[below].value,
    )
    .unwrap_or(scale);
    (below as i64 - 1) * scale + offset
}

/// The histogram's share of `residual` across `span` histogram-position units (statistics.md §6).
fn statistics_histogram_rows(current: &CurrentColumnStatistics, residual: i64, span: i64) -> i64 {
    statistics_scale(
        residual,
        span.max(0),
        (current.fact.histogram.len() as i64 - 1) * STATISTICS_INTERPOLATION_SCALE,
    )
    .min(residual)
}

fn statistics_fraction(rows: i64, population: i64) -> crate::estimator::Selectivity {
    use crate::estimator::Selectivity;
    if rows <= 0 || population <= 0 {
        Selectivity::Zero
    } else if rows >= population {
        Selectivity::All
    } else {
        Selectivity::fraction(crate::estimator_constants::EstimatorFraction {
            numerator: rows,
            denominator: population,
        })
    }
}

pub(crate) fn statistics_scale(n: i64, numerator: i64, denominator: i64) -> i64 {
    if n <= 0 || numerator <= 0 || denominator <= 0 {
        0
    } else if n == denominator {
        numerator
    } else {
        crate::estimator::scale_ceil(
            n,
            crate::estimator_constants::EstimatorFraction {
                numerator,
                denominator,
            },
        )
    }
}

/// The scalar facts used for join estimates. Repeated paths in join search
/// need no MCV vector or histogram.
pub(super) struct ColumnPopulation<'a> {
    pub(super) rows: i64,
    pub(super) nonnull_rows: i64,
    pub(super) ndv: Option<i64>,
    pub(super) average_width: Option<i64>,
    fact: &'a ColumnStatistics,
}

impl ColumnPopulation<'_> {
    /// Project a positive-divisor quotient over ANALYZE's bounded observations
    /// (estimator.md §7.4). Histogram endpoints exclude the MCVs.
    pub(super) fn quotient_ndv(&self, divisor: i64) -> Option<i64> {
        let ndv = self.ndv?;
        if divisor == 1 || ndv == 0 {
            return Some(ndv);
        }
        let complete = self.fact.complete_mcv();
        if !complete && self.fact.histogram.is_empty() {
            return Some(ndv);
        }
        let mut seen = HashSet::new();
        let (mut lo, mut hi) = (i64::MAX, i64::MIN);
        for sample in self
            .fact
            .mcv
            .iter()
            .map(|m| &m.value)
            .chain(&self.fact.histogram)
        {
            let Value::Int(value) = sample.value else {
                return None;
            };
            let key = value / divisor;
            if complete {
                seen.insert(key);
            } else {
                lo = lo.min(key);
                hi = hi.max(key);
            }
        }
        if complete {
            Some(ndv.min(seen.len() as i64))
        } else {
            Some(i128::from(ndv).min(i128::from(hi) - i128::from(lo) + 1) as i64)
        }
    }
}

fn column_facts<'a>(
    rel: &ScopeRel<'_>,
    column: usize,
    catalog: &'a Engine,
) -> Option<(&'a Arc<ColumnStatistics>, i64)> {
    let fact = catalog.column_statistics_scoped(rel.db.as_deref(), &rel.table.name, column)?;
    let rows = catalog
        .store_scoped(rel.db.as_deref(), &rel.table.name)
        .count()
        .unwrap_or(0);
    if fact.analyzed_rows == 0 && rows != 0 {
        return None;
    }
    Some((fact, rows))
}

pub(super) fn current_column_population<'a>(
    rel: &ScopeRel<'_>,
    column: usize,
    catalog: &'a Engine,
) -> Option<ColumnPopulation<'a>> {
    let (fact, rows) = column_facts(rel, column, catalog)?;
    Some(scale_population(fact, rows))
}

fn scale_population(fact: &ColumnStatistics, rows: i64) -> ColumnPopulation<'_> {
    let null_rows = if fact.analyzed_rows == 0 {
        0
    } else {
        statistics_scale(rows, fact.null_count, fact.analyzed_rows).min(rows)
    };
    let nonnull_rows = rows.saturating_sub(null_rows);
    let analyzed_nonnull = fact.analyzed_rows.saturating_sub(fact.null_count);
    let ndv = fact.distinct_count.map(|distinct| {
        if analyzed_nonnull == 0 {
            0
        } else if i128::from(distinct) * i128::from(STATISTICS_NDV_SCALE_DENOMINATOR)
            > i128::from(analyzed_nonnull) * i128::from(STATISTICS_NDV_SCALE_NUMERATOR)
        {
            statistics_scale(nonnull_rows, distinct, analyzed_nonnull).min(nonnull_rows)
        } else {
            distinct.min(nonnull_rows)
        }
    });
    let average_width = (analyzed_nonnull > 0).then(|| {
        fact.width_sum / analyzed_nonnull + i64::from(fact.width_sum % analyzed_nonnull != 0)
    });
    ColumnPopulation {
        rows,
        nonnull_rows,
        ndv,
        average_width,
        fact,
    }
}

/// A handful of scaled distributions per planning frame. A strong reference
/// keeps the identity unique: an updated snapshot uses copy-on-write. Exact
/// row count and interpolation mode are the only other inputs to scaling.
#[derive(Default)]
pub(super) struct StatisticsScratch(Vec<Rc<CurrentColumnStatistics>>);

pub(crate) fn current_column_statistics(
    rel: &ScopeRel<'_>,
    column: usize,
    catalog: &Engine,
) -> Option<Rc<CurrentColumnStatistics>> {
    let (fact, rows) = column_facts(rel, column, catalog)?;
    let interpolates = statistics_interpolates(&rel.table.columns[column].ty);
    Some(plan_params::with_statistics(|scratch| {
        if let Some(entry) = scratch.as_ref().and_then(|s| {
            s.0.iter().find(|st| {
                Arc::ptr_eq(&st.fact, fact) && st.rows == rows && st.interpolates == interpolates
            })
        }) {
            return Rc::clone(entry);
        }
        let entry = Rc::new(scale_statistics(fact, rows, interpolates));
        if let Some(s) = scratch
            && s.0.len() < 8
        {
            s.0.push(Rc::clone(&entry));
        }
        entry
    }))
}

fn scale_statistics(
    fact: &Arc<ColumnStatistics>,
    rows: i64,
    interpolates: bool,
) -> CurrentColumnStatistics {
    let ColumnPopulation {
        rows,
        nonnull_rows,
        ndv,
        average_width,
        ..
    } = scale_population(fact, rows);
    let null_rows = rows - nonnull_rows;
    let mut remaining = nonnull_rows;
    let mut mcv = Vec::with_capacity(fact.mcv.len());
    for entry in &fact.mcv {
        let scaled = statistics_scale(
            rows,
            i64::from(entry.frequency),
            i64::from(fact.sample_rows),
        )
        .min(remaining);
        remaining -= scaled;
        mcv.push(scaled);
    }
    CurrentColumnStatistics {
        rows,
        null_rows,
        nonnull_rows,
        ndv,
        average_width,
        mcv,
        residual: remaining,
        fact: Arc::clone(fact),
        interpolates,
        complete_mcv: fact.complete_mcv(),
    }
}

/// A GIN-served predicate's estimate from term statistics (statistics.md §6.1): the rows it admits,
/// the posting-list entries a GIN gather reads, and the estimated total entries in the index.
pub(crate) struct GinTermEstimate {
    pub(crate) rows: i64,
    pub(crate) entries: i64,
    pub(crate) total_entries: i64,
}

/// Price a GIN predicate over the local `column` with a literal `operand` from the column's term
/// facts (statistics.md §6.1). `None` — the structural default applies — when the column has no
/// term facts, the operand is not a plan-time literal, or the query falls back to a full scan.
pub(crate) fn statistics_gin_estimate(
    rel: &ScopeRel<'_>,
    column: usize,
    opclass: &GinOpclass,
    strategy: GinStrategy,
    operand: &RExpr,
    catalog: &Engine,
) -> Option<GinTermEstimate> {
    let fact = catalog.column_statistics_scoped(rel.db.as_deref(), &rel.table.name, column)?;
    let term_facts = fact.terms.as_ref()?;
    let value = gin_frequency_operand(operand, &rel.table.columns[column].ty, strategy, term_facts)
        .or_else(|| statistics_gin_operand_value(operand))?;
    let current = current_column_statistics(rel, column, catalog)?;
    let n = current.rows;
    let total_entries = statistics_scale(n, term_facts.occurrences, fact.analyzed_rows);
    let col = &catalog
        .store_scoped(rel.db.as_deref(), &rel.table.name)
        .col_types()[column];
    let tree = match gin_query_terms(opclass, col, strategy, &value).ok()? {
        GinQuery::Empty => {
            return Some(GinTermEstimate {
                rows: 0,
                entries: 0,
                total_entries,
            });
        }
        // The empty item has no term statistics (an empty array has no term): no estimate
        // (statistics.md §6.1).
        GinQuery::FullScan | GinQuery::WithEmpty(_) => return None,
        GinQuery::Terms(terms) => {
            crate::gin_jsonpath::GinTree::from_terms(strategy.is_any(), terms)
        }
        GinQuery::Tree(tree) => tree,
    };
    let term_rows = |term: &[u8]| -> i64 {
        if current.nonnull_rows == 0 {
            return 0;
        }
        if let Some((_, count)) = term_facts.entries.iter().find(|(t, _)| t == term) {
            return statistics_scale(n, *count, fact.analyzed_rows).min(current.nonnull_rows);
        }
        if term_facts.untracked_rows == 0 && !fact.stale {
            return 0;
        }
        let half = term_facts.untracked_rows / 2 + term_facts.untracked_rows % 2;
        statistics_scale(n, half, fact.analyzed_rows)
            .min(current.nonnull_rows)
            .max(1)
    };
    let (rows, entries) = gin_tree_estimate(&tree, &term_rows, n, current.nonnull_rows);
    Some(GinTermEstimate {
        rows,
        entries,
        total_entries,
    })
}

/// A GIN query tree's `(rows, gin_entry)` estimate (statistics.md §6.1), following the gather's
/// evaluation (gin.md §2.2/§6): a term reads its rows. An `Or` sums its leaves and children (rows
/// capped at the non-NULL rows). An `And` folds its leaves rarest-first under independence — the
/// first read whole, each later term probed at the survivors — then each child in order, whose
/// entries add whole and whose rows scale the survivors.
fn gin_tree_estimate(
    tree: &crate::gin_jsonpath::GinTree,
    term_rows: &impl Fn(&[u8]) -> i64,
    n: i64,
    nonnull: i64,
) -> (i64, i64) {
    use crate::gin_jsonpath::GinTree;
    match tree {
        GinTree::Term(term) => {
            let rows = term_rows(term);
            (rows, rows)
        }
        GinTree::Or(leaves, rest) => {
            let mut sum = 0i64;
            let mut entries = 0i64;
            for term in leaves {
                let rows = term_rows(term);
                sum = crate::estimator::sat_add(sum, rows);
                entries = crate::estimator::sat_add(entries, rows);
            }
            for child in rest {
                let (rows, e) = gin_tree_estimate(child, term_rows, n, nonnull);
                sum = crate::estimator::sat_add(sum, rows);
                entries = crate::estimator::sat_add(entries, e);
            }
            (sum.min(nonnull), entries)
        }
        GinTree::And(leaves, rest) => {
            let mut priced: Vec<(i64, &Vec<u8>)> =
                leaves.iter().map(|term| (term_rows(term), term)).collect();
            priced.sort();
            let mut rest = rest.iter();
            let (mut rows, mut entries) = match priced.split_first() {
                Some((&(first, _), tail)) => {
                    let mut rows = first;
                    let mut entries = first;
                    for &(term_rows, _) in tail {
                        entries = crate::estimator::sat_add(entries, rows);
                        rows = statistics_scale(rows, term_rows, n);
                    }
                    (rows, entries)
                }
                None => match rest.next() {
                    Some(first) => gin_tree_estimate(first, term_rows, n, nonnull),
                    None => (0, 0),
                },
            };
            for child in rest {
                let (child_rows, e) = gin_tree_estimate(child, term_rows, n, nonnull);
                entries = crate::estimator::sat_add(entries, e);
                rows = statistics_scale(rows, child_rows, n);
            }
            (rows, entries)
        }
    }
}

/// A term-eligible column's estimated total GIN term occurrences at its current row count
/// (statistics.md §6.1), or `None` without term facts.
pub(crate) fn statistics_gin_total_entries(
    rel: &ScopeRel<'_>,
    column: usize,
    catalog: &Engine,
) -> Option<i64> {
    let fact = catalog.column_statistics_scoped(rel.db.as_deref(), &rel.table.name, column)?;
    let term_facts = fact.terms.as_ref()?;
    let current = current_column_statistics(rel, column, catalog)?;
    Some(statistics_scale(
        current.rows,
        term_facts.occurrences,
        fact.analyzed_rows,
    ))
}

// A plain built-in cast of a parameter. Callers must check the bound value.
pub(super) fn plain_parameter_cast(expr: &RExpr) -> Option<(usize, ScalarType)> {
    if let RExpr::Cast {
        inner,
        target,
        typmod: None,
        varchar_len: None,
        temporal: None,
        kreg: None,
        to_entry: None,
        ..
    } = expr
    {
        let RExpr::Param(i) = inner.as_ref() else {
            return None;
        };
        return Some((*i, *target));
    }
    None
}

/// Read a term without executing a cast. The probe records the parameter read
/// before the custom plan tests whether its value already fits the target.
fn statistics_gin_constant(expr: &RExpr) -> Option<Value> {
    if let Some((i, target)) = plain_parameter_cast(expr) {
        let value = plan_params::param_bound_value(i)?;
        return access_path::gin_value_fits(&ColType::Scalar(target), &value).then_some(value);
    }
    let value = estimator_value(expr)?;
    match value.as_ref() {
        RExpr::ConstArray(array) => Some(Value::Array((**array).clone())),
        constant => rexpr_const_to_value(constant).ok(),
    }
}

// A single term determines both rows and posting work. Multiple terms
// would also make identity matter for deduplication.
fn gin_frequency_operand(
    operand: &RExpr,
    col: &Type,
    strategy: GinStrategy,
    facts: &TermStatistics,
) -> Option<Value> {
    if !matches!(strategy, GinStrategy::Contains | GinStrategy::Overlaps) {
        return None;
    }
    let Type::Array(element) = col else {
        return None;
    };
    let Type::Scalar(ty) = element.as_ref() else {
        return None;
    };
    let RExpr::Array {
        elems,
        nested: false,
        ..
    } = operand
    else {
        return None;
    };
    let [elem] = elems.as_slice() else {
        return None;
    };
    let i = match elem {
        RExpr::Param(i) => *i,
        _ => {
            let (i, target) = plain_parameter_cast(elem)?;
            if target != *ty {
                return None;
            }
            i
        }
    };
    let v = plan_params::frequency_param(
        i,
        *ty,
        facts.entries.iter().map(|(k, r)| (k.as_slice(), *r)),
    )?;
    Some(Value::Array(ArrayVal::one_dim(vec![v])))
}

/// A scalar, folded array or one-dimensional ARRAY[...] whose elements are all
/// known (statistics.md §6.1).
fn statistics_gin_operand_value(operand: &RExpr) -> Option<Value> {
    match operand {
        RExpr::Array {
            elems,
            nested: false,
            ..
        } => elems
            .iter()
            .map(statistics_gin_constant)
            .collect::<Option<Vec<_>>>()
            .map(|values| Value::Array(ArrayVal::one_dim(values))),
        other => statistics_gin_constant(other),
    }
}

/// The logical selectivity of a GIN-served leaf from term statistics (statistics.md §6.1). Array
/// `=` keeps its structural equality estimate as a logical leaf.
fn statistics_gin_leaf_selectivity(
    expr: &RExpr,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
) -> Option<crate::estimator::Selectivity> {
    if !matches!(
        expr,
        RExpr::ArrayFunc { .. }
            | RExpr::Quantified { .. }
            | RExpr::JsonContains { .. }
            | RExpr::JsonHasKey { .. }
            | RExpr::JsonPathFn { .. }
    ) {
        return None;
    }
    for (column, declared) in rel.table.columns.iter().enumerate() {
        // A column without term facts (not term-eligible when analyzed) prices nothing below.
        if GinOpclass::for_type(&declared.ty).is_none() {
            continue;
        }
        let opclass = GinOpclass::for_type(&declared.ty)?;
        let Some((strategy, operand)) = gin_match(expr, rel.offset + column, &opclass) else {
            continue;
        };
        if strategy == GinStrategy::Equal {
            return None;
        }
        let current = current_column_population(rel, column, catalog)?;
        current.fact.terms.as_ref()?;
        // Empty containment qualifies every non-NULL array, including
        // arrays absent from the postings. This is only a logical estimate.
        let rows = if opclass == GinOpclass::Array
            && strategy == GinStrategy::Contains
            && estimator_empty_array(operand)
        {
            current.nonnull_rows
        } else {
            statistics_gin_estimate(rel, column, &opclass, strategy, operand, catalog)?.rows
        };
        return Some(statistics_fraction(rows, current.rows));
    }
    None
}

fn statistics_column(expr: &RExpr, rel: &ScopeRel<'_>) -> Option<usize> {
    let RExpr::Column(global) = expr else {
        return None;
    };
    statistics_local_column(*global, rel.offset, rel.table.columns.len())
}

fn statistics_local_column(global: usize, offset: usize, column_count: usize) -> Option<usize> {
    let local = global.checked_sub(offset)?;
    (local < column_count).then_some(local)
}

fn statistics_comparison<'a>(
    expr: &'a RExpr,
    rel: &ScopeRel<'_>,
) -> Option<(usize, CmpOp, &'a RExpr)> {
    let RExpr::Compare { op, lhs, rhs, .. } = expr else {
        return None;
    };
    if let Some(column) = statistics_column(lhs, rel)
        && (rexpr_const_to_value(rhs).is_ok() || matches!(rhs.as_ref(), RExpr::Param(_)))
    {
        return Some((column, *op, rhs));
    }
    statistics_column(rhs, rel)
        .filter(|_| rexpr_const_to_value(lhs).is_ok() || matches!(lhs.as_ref(), RExpr::Param(_)))
        .map(|column| (column, flip_cmp(*op), lhs.as_ref()))
}

fn statistics_literal_key(
    literal: &RExpr,
    rel: &ScopeRel<'_>,
    column: usize,
    catalog: &Engine,
) -> Option<StatisticsProbe> {
    let literal = estimator_value(literal)?;
    statistics_value_key(&rexpr_const_to_value(&literal).ok()?, rel, column, catalog)
}

fn statistics_value_key(
    value: &Value,
    rel: &ScopeRel<'_>,
    column: usize,
    catalog: &Engine,
) -> Option<StatisticsProbe> {
    let value = statistics_key_value(value.clone(), &rel.table.columns[column].ty)?;
    if let (Type::Scalar(ty), Value::Int(n)) = (&rel.table.columns[column].ty, &value)
        && ty.is_integer()
        && !ty.in_range(*n)
    {
        // The key encoder keeps only the type's low bytes. These keys sort before and after every
        // stored one instead.
        let (key, beyond) = if *n < 0 {
            (Vec::new(), Ordering::Less)
        } else {
            (vec![0xff; ty.width_bytes() + 1], Ordering::Greater)
        };
        return Some(StatisticsProbe { key, value, beyond });
    }
    let snap = catalog.relation_snap(rel.db.as_deref(), &rel.table.name);
    let collation = rel.table.columns[column]
        .collation
        .as_deref()
        .and_then(|name| snap.resolve_collation(name));
    let key = encode_typed_key(&rel.table.columns[column].ty, &value, collation.as_deref()).ok()?;
    Some(StatisticsProbe {
        key,
        value,
        beyond: Ordering::Equal,
    })
}

/// Adapt a comparison literal to the column's stored-key family. Resolved numeric comparisons
/// admit the one cross-family promotion `integer -> decimal`, while their RExpr constants retain
/// the syntactic `Value::Int`; feeding that directly to a decimal key encoder is invalid. Every
/// other mismatched family falls back to the deterministic row-count selectivity.
fn statistics_key_value(value: Value, ty: &Type) -> Option<Value> {
    match (ty, value) {
        (_, Value::Null) => None,
        (Type::Scalar(ScalarType::Decimal), Value::Int(value)) => {
            Some(Value::Decimal(Decimal::from_i64(value)))
        }
        // A float of the other width (a per-pair float comparison): exactly converted, or none.
        (
            Type::Scalar(scalar @ (ScalarType::Float32 | ScalarType::Float64)),
            value @ (Value::Float32(_) | Value::Float64(_)),
        ) => point_value(*scalar, &value).map(Cow::into_owned),
        (Type::Scalar(scalar), value)
            if matches!(
                (scalar, &value),
                (ScalarType::Bool, Value::Bool(_))
                    | (
                        ScalarType::Int16 | ScalarType::Int32 | ScalarType::Int64,
                        Value::Int(_)
                    )
                    | (ScalarType::Text, Value::Text(_))
                    | (ScalarType::Bpchar, Value::Bpchar(_))
                    | (ScalarType::Decimal, Value::Decimal(_))
                    | (ScalarType::Float32, Value::Float32(_))
                    | (ScalarType::Float64, Value::Float64(_))
            ) =>
        {
            Some(value)
        }
        (Type::Range(_), value @ Value::Range(_)) => Some(value),
        // An enum literal probe is the literal's enum value (statistics.md §4.1).
        (Type::Enum(_), value @ Value::Enum(_)) => Some(value),
        // A host column's probe is the host value (the preloaded uuid's and bytea's inline forms
        // among them, host-types.md §2.2).
        (Type::Host(_), value @ (Value::Host(_) | Value::Uuid(_) | Value::Bytea(_))) => Some(value),
        // An inline built-in's value of its own kind (json's, jsonb's).
        (Type::Host(h), value)
            if h.entry
                .as_ref()
                .and_then(|e| e.inline_scalarless())
                .is_some_and(|k| k.holds(&value)) =>
        {
            Some(value)
        }
        _ => None,
    }
}

fn statistics_equality_rows(current: &CurrentColumnStatistics, probe: &StatisticsProbe) -> i64 {
    if probe.beyond != Ordering::Equal {
        return 0;
    }
    let key = probe.key.as_slice();
    if let Some((_, rows)) = current.entries().find(|(candidate, _)| *candidate == key) {
        return rows;
    }
    if current.complete_mcv {
        return 0;
    }
    let remaining_ndv = current
        .ndv
        .unwrap_or(0)
        .saturating_sub(current.mcv.len() as i64)
        .max(1);
    statistics_scale(current.residual, 1, remaining_ndv)
}

fn statistics_key_satisfies(order: std::cmp::Ordering, op: CmpOp) -> bool {
    use std::cmp::Ordering::{Equal, Greater, Less};
    match op {
        CmpOp::Eq => order == Equal,
        CmpOp::Ne => order != Equal,
        CmpOp::Lt => order == Less,
        CmpOp::Le => order != Greater,
        CmpOp::Gt => order == Greater,
        CmpOp::Ge => order != Less,
    }
}

fn statistics_less_rows(
    current: &CurrentColumnStatistics,
    probe: &StatisticsProbe,
    inclusive: bool,
) -> i64 {
    match probe.beyond {
        Ordering::Less => return 0,
        Ordering::Greater => return current.nonnull_rows,
        Ordering::Equal => {}
    }
    let op = if inclusive { CmpOp::Le } else { CmpOp::Lt };
    let key = probe.key.as_slice();
    let mcv_rows = current.entries().fold(0i64, |sum, (candidate, rows)| {
        if statistics_key_satisfies(candidate.cmp(key), op) {
            sum.saturating_add(rows)
        } else {
            sum
        }
    });
    let residual = current.residual;
    let histogram_rows = if current.fact.histogram.len() >= 2 {
        statistics_histogram_rows(
            current,
            residual,
            statistics_histogram_cdf(current, probe, inclusive),
        )
    } else {
        statistics_scale(
            residual,
            SELECTIVITY_INEQUALITY.numerator,
            SELECTIVITY_INEQUALITY.denominator,
        )
    };
    mcv_rows
        .saturating_add(histogram_rows)
        .min(current.nonnull_rows)
}

fn statistics_comparison_rows(
    current: &CurrentColumnStatistics,
    op: CmpOp,
    probe: &StatisticsProbe,
) -> i64 {
    match op {
        CmpOp::Eq => statistics_equality_rows(current, probe),
        CmpOp::Ne => current
            .nonnull_rows
            .saturating_sub(statistics_equality_rows(current, probe)),
        CmpOp::Lt => statistics_less_rows(current, probe, false),
        CmpOp::Le => statistics_less_rows(current, probe, true),
        CmpOp::Gt => current
            .nonnull_rows
            .saturating_sub(statistics_less_rows(current, probe, true)),
        CmpOp::Ge => current
            .nonnull_rows
            .saturating_sub(statistics_less_rows(current, probe, false)),
    }
}

/// The rows between two bounds on one column (statistics.md §6). A bound beyond the column type's
/// range admits every non-NULL row or none, so the other one decides.
fn statistics_paired_rows(
    current: &CurrentColumnStatistics,
    lower: &StatisticsProbe,
    lower_op: CmpOp,
    upper: &StatisticsProbe,
    upper_op: CmpOp,
) -> i64 {
    if lower.beyond != Ordering::Equal || upper.beyond != Ordering::Equal {
        return statistics_comparison_rows(current, lower_op, lower)
            .min(statistics_comparison_rows(current, upper_op, upper));
    }
    let mcv_rows = current.entries().fold(0i64, |sum, (key, rows)| {
        if statistics_key_satisfies(key.cmp(lower.key.as_slice()), lower_op)
            && statistics_key_satisfies(key.cmp(upper.key.as_slice()), upper_op)
        {
            sum.saturating_add(rows)
        } else {
            sum
        }
    });
    let residual = current.residual;
    let histogram_rows = if current.fact.histogram.len() >= 2 {
        let span = statistics_histogram_cdf(current, upper, upper_op == CmpOp::Le)
            - statistics_histogram_cdf(current, lower, lower_op == CmpOp::Gt);
        statistics_histogram_rows(current, residual, span)
    } else {
        statistics_scale(
            residual,
            SELECTIVITY_PAIRED_RANGE.numerator,
            SELECTIVITY_PAIRED_RANGE.denominator,
        )
    };
    mcv_rows
        .saturating_add(histogram_rows)
        .min(current.nonnull_rows)
}

/// The value a constant bound source probes a column of type `col` with: a timestamp-family
/// constant is the column's own kind (timestamp's or timestamptz's, both seeking by the int64 class's
/// carrier).
fn statistics_bound_value(src: &BoundSrc, col: &Type) -> Option<Value> {
    Some(match src {
        BoundSrc::Int(value) => Value::Int(*value),
        BoundSrc::Bool(value) => Value::Bool(*value),
        BoundSrc::Timestamp(value) if col.is_timestamptz() => Value::Timestamptz(*value),
        BoundSrc::Timestamp(value) => Value::Timestamp(*value),
        BoundSrc::Date(value) => Value::Date(*value),
        BoundSrc::Time(value) => Value::Time(*value),
        BoundSrc::Text(value) => Value::Text(value.clone()),
        BoundSrc::Host(value) => value.clone(),
        BoundSrc::Decimal(value) => Value::Decimal(value.clone()),
        BoundSrc::Float32(value) => Value::Float32(*value),
        BoundSrc::Float64(value) => Value::Float64(*value),
        BoundSrc::Interval(value) => Value::Interval(*value),
        BoundSrc::Null => Value::Null,
        BoundSrc::Param(_)
        | BoundSrc::ParamOffset(..)
        | BoundSrc::Outer { .. }
        | BoundSrc::Sibling(_) => return None,
    })
}

pub(crate) fn statistics_bound_source_selectivity(
    rel: &ScopeRel<'_>,
    column: usize,
    op: CmpOp,
    source: &BoundSrc,
    catalog: &Engine,
) -> Option<crate::estimator::Selectivity> {
    let current = current_column_statistics(rel, column, catalog)?;
    if estimator_bound_is_null(source) {
        return Some(crate::estimator::Selectivity::Zero);
    }
    let key_type = rel.table.columns[column].ty.scalar();
    if let BoundSrc::Param(i) = source
        && let Some(rows) = statistics_param_rows(&current, op, *i, rel, column, catalog)
    {
        return Some(statistics_fraction(rows, current.rows));
    }
    let Some(source) = estimator_bound_value(source, key_type) else {
        // An unbound parameter or a runtime outer/sibling column: the generic estimate.
        if op != CmpOp::Eq {
            return None;
        }
        return Some(statistics_fraction(
            statistics_scale(current.nonnull_rows, 1, current.ndv?.max(1)),
            current.rows,
        ));
    };
    let value = statistics_bound_value(&source, &rel.table.columns[column].ty)?;
    let key = statistics_value_key(&value, rel, column, catalog)?;
    Some(statistics_fraction(
        statistics_comparison_rows(&current, op, &key),
        current.rows,
    ))
}

/// The statistics probe of a scan-bound source readable at plan time.
fn statistics_bound_probe(
    src: &BoundSrc,
    rel: &ScopeRel<'_>,
    column: usize,
    catalog: &Engine,
) -> Option<StatisticsProbe> {
    let ty = &rel.table.columns[column].ty;
    let value = statistics_bound_value(&*estimator_bound_value(src, ty.scalar())?, ty)?;
    statistics_value_key(&value, rel, column, catalog)
}

/// Reduce one side of a key's bound terms to the term the estimate reads (statistics.md §6): a known
/// NULL, else the tightest term with a probe, else the first without one. An integer beyond the column
/// type's range that admits every row counts only when nothing else is there. A side's only term is
/// returned unread, so its parameter stays value-blind (estimator.md §6.1).
fn statistics_tightest_bound<'t>(
    rel: &ScopeRel<'_>,
    column: usize,
    terms: &'t [BoundTerm],
    lower: bool,
    catalog: &Engine,
) -> Option<&'t BoundTerm> {
    use std::cmp::Ordering;
    let (strict, inclusive) = if lower {
        (CmpOp::Gt, CmpOp::Ge)
    } else {
        (CmpOp::Lt, CmpOp::Le)
    };
    let side: Vec<&BoundTerm> = terms
        .iter()
        .filter(|term| term.op == strict || term.op == inclusive)
        .collect();
    if side.len() <= 1 {
        return side.first().copied();
    }
    let admits_all = if lower {
        Ordering::Less
    } else {
        Ordering::Greater
    };
    let mut tightest: Option<(&BoundTerm, Vec<u8>)> = None;
    let mut unread: Option<&BoundTerm> = None;
    for &term in &side {
        if estimator_bound_is_null(&term.src) {
            return Some(term);
        }
        let Some(probe) = statistics_bound_probe(&term.src, rel, column, catalog) else {
            unread = unread.or(Some(term));
            continue;
        };
        if probe.beyond == admits_all {
            continue;
        }
        let tighter = tightest.as_ref().is_none_or(|(held, key)| {
            let order = if lower {
                probe.key.cmp(key)
            } else {
                key.cmp(&probe.key)
            };
            order == Ordering::Greater
                || (order == Ordering::Equal && term.op == strict && held.op != strict)
        });
        if tighter {
            tightest = Some((term, probe.key));
        }
    }
    tightest.map(|(term, _)| term).or(unread).or(Some(side[0]))
}

pub(crate) fn statistics_bound_terms_selectivity(
    rel: &ScopeRel<'_>,
    column: usize,
    terms: &[BoundTerm],
    catalog: &Engine,
) -> Option<crate::estimator::Selectivity> {
    if terms.is_empty() {
        return Some(crate::estimator::Selectivity::All);
    }
    if let Some(equality) = terms.iter().find(|term| term.op == CmpOp::Eq) {
        return statistics_bound_source_selectivity(rel, column, CmpOp::Eq, &equality.src, catalog);
    }
    let lower = statistics_tightest_bound(rel, column, terms, true, catalog);
    let upper = statistics_tightest_bound(rel, column, terms, false, catalog);
    if let (Some(lower), Some(upper)) = (lower, upper) {
        let current = current_column_statistics(rel, column, catalog)?;
        let lower_probe = statistics_bound_probe(&lower.src, rel, column, catalog)?;
        let upper_probe = statistics_bound_probe(&upper.src, rel, column, catalog)?;
        let rows = statistics_paired_rows(&current, &lower_probe, lower.op, &upper_probe, upper.op);
        return Some(statistics_fraction(rows, current.rows));
    }
    let term = lower.or(upper)?;
    statistics_bound_source_selectivity(rel, column, term.op, &term.src, catalog)
}

/// The wide-table fallback shared by payload and size-filter estimates (estimator.md §11).
pub(super) fn wide_table_density(rel: &ScopeRel<'_>, catalog: &Engine) -> Option<(i64, i64)> {
    use crate::estimator_constants::{DEFAULT_DISTINCT_VALUES, WIDE_COLUMN_BYTES};
    if rel.db.is_some() {
        return None;
    }
    let store = catalog.store_scoped(None, &rel.table.name);
    let rows = store.count()?;
    if rows < DEFAULT_DISTINCT_VALUES {
        return None;
    }
    let density =
        crate::estimator::sat_mul(store.node_count() as i64, i64::from(catalog.page_size))
            / rows
            / rel.table.columns.len() as i64;
    (density >= WIDE_COLUMN_BYTES).then_some((rows, density))
}

/// The bare argument of a built-in storage length call, and whether it counts bits.
pub(super) fn size_column(expr: &RExpr) -> Option<(&RExpr, bool)> {
    let RExpr::ScalarFunc {
        func: func @ (ScalarFunc::OctetLength | ScalarFunc::BitLength),
        args,
        kreg: None,
        ..
    } = expr
    else {
        return None;
    };
    let [arg @ RExpr::Column(_)] = args.as_slice() else {
        return None;
    };
    Some((arg, matches!(func, ScalarFunc::BitLength)))
}

pub(super) struct LengthPartition {
    pub(super) width: i64,
    selectivity: crate::estimator::Selectivity,
}

/// Use the same model for the passing population and its average width (estimator.md §11.2).
pub(super) fn length_partition(
    expr: &RExpr,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
    width_column: Option<usize>,
) -> Option<LengthPartition> {
    let (expr, negated) = match expr {
        RExpr::Not(child, None) => (child.as_ref(), true),
        _ => (expr, false),
    };
    let RExpr::Compare {
        op,
        lhs,
        rhs,
        kreg: None,
        collation: None,
    } = expr
    else {
        return None;
    };
    if matches!(op, CmpOp::Eq | CmpOp::Ne) {
        return None;
    }
    let ((arg, bits), threshold, op) = if let Some(size) = size_column(lhs) {
        (size, rhs.as_ref(), *op)
    } else {
        (size_column(rhs)?, lhs.as_ref(), flip_cmp(*op))
    };
    let column = statistics_column(arg, rel)?;
    if !rel.table.columns[column].ty.is_text()
        || rel.view.is_some()
        || rel.cte.is_some()
        || width_column.is_some_and(|key| key != rel.offset + column)
        || !matches!(threshold, RExpr::ConstInt(..) | RExpr::Param(_))
    {
        return None;
    }
    let population = current_column_population(rel, column, catalog);
    let mean = if let Some(st) = &population {
        let width = st.average_width?;
        if st.nonnull_rows <= 0 || width <= 0 {
            return None;
        }
        width
    } else {
        catalog.table_scoped(rel.db.as_deref(), &rel.table.name)?;
        let (_, density) = wide_table_density(rel, catalog)?;
        // An uninformed median split must not trigger value-specific plans.
        if width_column.is_none() {
            return Some(LengthPartition {
                width: density,
                selectivity: statistics_fraction(1, 2),
            });
        }
        density
    };
    let RExpr::ConstInt(k, _) = *estimator_value(threshold)? else {
        return None;
    };
    if k <= 0 {
        return None;
    }
    let mut cut = k - i64::from(matches!(op, CmpOp::Lt | CmpOp::Ge));
    if bits {
        cut /= 8;
    }
    let mean = if population.is_some() {
        mean
    } else {
        mean.max(cut.min(i64::from(catalog.page_size)))
    };
    let high = mean.saturating_mul(2);
    let (sizes, width) = if matches!(op, CmpOp::Lt | CmpOp::Le) != negated {
        let last = cut.min(high);
        (last.saturating_add(1), last / 2)
    } else if cut < high {
        (high - cut, cut + 1 + (high - cut - 1) / 2)
    } else {
        (0, mean)
    };
    let selectivity = if let Some(st) = population {
        let passing = super::estimate_plan::ceil_estimate_mul_div(
            st.nonnull_rows,
            sizes,
            high.saturating_add(1),
        );
        statistics_fraction(passing.max(1), st.rows)
    } else {
        statistics_fraction(1, 2)
    };
    Some(LengthPartition { width, selectivity })
}

/// Return a P9 leaf estimate when the expression is owned by this bare base-relation column.
pub(crate) fn statistics_leaf_selectivity(
    expr: &RExpr,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
) -> Option<crate::estimator::Selectivity> {
    if let RExpr::Like {
        lhs,
        rhs,
        negated: false,
        insensitive: false,
        ..
    } = expr
        && let Some(value) = estimator_value(rhs)
        && let RExpr::ConstText(pattern) = &*value
        && let Some(prefix) = pattern.strip_suffix('%')
        && !prefix.contains(['%', '_', '\\'])
        && let Some(column) = statistics_column(lhs, rel)
        && let Some(st) = current_column_statistics(rel, column, catalog)
        && st.mcv.is_empty()
        && let (Some(first), Some(last)) = (st.fact.histogram.first(), st.fact.histogram.last())
        && let (Value::Text(lo), Value::Text(hi)) = (&first.value, &last.value)
        && lo.starts_with(prefix)
        && hi.starts_with(prefix)
    {
        return Some(statistics_fraction(st.nonnull_rows, st.rows));
    }
    if let Some(selectivity) = statistics_gin_leaf_selectivity(expr, rel, catalog) {
        return Some(selectivity);
    }
    if let RExpr::IsNull {
        operand, negated, ..
    } = expr
    {
        let column = statistics_column(operand, rel)?;
        let current = current_column_statistics(rel, column, catalog)?;
        let rows = if *negated {
            current.nonnull_rows
        } else {
            current.null_rows
        };
        return Some(statistics_fraction(rows, current.rows));
    }
    if let RExpr::Column(_) = expr {
        let column = statistics_column(expr, rel)?;
        if !matches!(rel.table.columns[column].ty, Type::Scalar(ScalarType::Bool)) {
            return None;
        }
        let current = current_column_statistics(rel, column, catalog)?;
        let probe = statistics_value_key(&Value::Bool(true), rel, column, catalog)?;
        return Some(statistics_fraction(
            statistics_equality_rows(&current, &probe),
            current.rows,
        ));
    }
    // An uncorrelated `IN` subquery that already ran (a key-bound source, grammar.md §26) reads as
    // the folded list it stands for.
    let init_list = match expr {
        RExpr::InitPlan {
            slot,
            lhs: Some(lhs),
        } => init_in_list(slot).map(|list| (&**lhs, list, slot.negated)),
        _ => None,
    };
    let in_list = match expr {
        RExpr::InValues {
            lhs, list, negated, ..
        } => Some((
            &**lhs,
            std::borrow::Cow::Borrowed(list.as_slice()),
            *negated,
        )),
        _ => init_list.map(|(l, list, n)| (l, std::borrow::Cow::Owned(list), n)),
    };
    if let Some((lhs, list, negated)) = in_list {
        let column = statistics_column(lhs, rel)?;
        let current = current_column_statistics(rel, column, catalog)?;
        let mut seen = HashSet::new();
        let mut rows = 0i64;
        let mut has_null = false;
        for value in list.iter() {
            if matches!(value, Value::Null) {
                has_null = true;
                continue;
            }
            if let Some(probe) = statistics_value_key(value, rel, column, catalog)
                && seen.insert(probe.key.clone())
            {
                rows = rows
                    .saturating_add(statistics_equality_rows(&current, &probe))
                    .min(current.nonnull_rows);
            }
        }
        if negated {
            rows = if has_null {
                0
            } else {
                current.nonnull_rows.saturating_sub(rows)
            };
        }
        return Some(statistics_fraction(rows, current.rows));
    }
    if let RExpr::Quantified {
        lhs,
        array,
        elem_exact,
        elem_promoted,
        ..
    } = expr
        && (*elem_exact || *elem_promoted)
    {
        if estimator_any_array(expr) {
            let (current, rows, _) =
                statistics_array_equality_rows(lhs, array, *elem_promoted, rel, catalog)?;
            return Some(statistics_fraction(rows, current.rows));
        }
        // `column <> ALL(array)`: the non-NULL rows outside the `= ANY` rows, or none when the
        // array is NULL or holds a known NULL element.
        if estimator_not_all_array(expr) {
            let (current, rows, has_null) =
                statistics_array_equality_rows(lhs, array, *elem_promoted, rel, catalog)?;
            let rows = if has_null || estimator_null_array(array) {
                0
            } else {
                current.nonnull_rows.saturating_sub(rows)
            };
            return Some(statistics_fraction(rows, current.rows));
        }
    }
    if let Some(partition) = length_partition(expr, rel, catalog, None) {
        return Some(partition.selectivity);
    }
    let (column, op, literal) = statistics_comparison(expr, rel)?;
    let current = current_column_statistics(rel, column, catalog)?;
    if estimator_is_null(literal) {
        return Some(crate::estimator::Selectivity::Zero);
    }
    let rows = statistics_literal_rows(&current, op, literal, rel, column, catalog)?;
    Some(statistics_fraction(rows, current.rows))
}

/// The `column = ANY(array)` row count from column statistics (statistics.md §6), with the column's
/// statistics and whether the array holds a known NULL element: the IN-list rule over the array's
/// estimator elements — each distinct non-NULL element by statistics key adds its equality rows, a
/// NULL element adds none, and an element of unknown value adds the NDV average. A promoted element
/// type converts each known element to the column's type first, so an element no value can equal
/// adds none.
fn statistics_array_equality_rows(
    lhs: &RExpr,
    array: &RExpr,
    promoted: bool,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
) -> Option<(Rc<CurrentColumnStatistics>, i64, bool)> {
    use crate::estimator::sat_add;
    let column = statistics_column(lhs, rel)?;
    let current = current_column_statistics(rel, column, catalog)?;
    let mut seen = HashSet::new();
    let mut rows = 0i64;
    let mut has_null = false;
    let key_type = rel.table.columns[column].ty.builtin_scalar();
    for elem in estimator_array_elements(array) {
        if estimator_is_null(&elem) {
            has_null = true;
            continue;
        }
        let elem = match key_type {
            Some(key_type) if promoted => estimator_point_element(key_type, elem),
            _ => elem,
        };
        if promoted && estimator_is_null(&elem) {
            continue; // a value no column value can equal
        }
        if let Some(probe) = statistics_literal_key(&elem, rel, column, catalog) {
            if !seen.contains(&probe.key) {
                rows = sat_add(rows, statistics_equality_rows(&current, &probe));
                seen.insert(probe.key);
            }
        } else {
            let ndv = current.ndv?;
            rows = sat_add(rows, statistics_scale(current.nonnull_rows, 1, ndv.max(1)));
        }
        rows = rows.min(current.nonnull_rows);
    }
    Some((current, rows, has_null))
}

/// The rows a column comparison with a non-NULL plan-time literal admits (statistics.md §6). A
/// parameter whose value is unavailable takes the generic equality estimate, never an MCV or
/// histogram bucket (estimator.md §6.1).
fn statistics_literal_rows(
    current: &CurrentColumnStatistics,
    op: CmpOp,
    literal: &RExpr,
    rel: &ScopeRel<'_>,
    column: usize,
    catalog: &Engine,
) -> Option<i64> {
    let param = matches!(literal, RExpr::Param(_));
    if let RExpr::Param(i) = literal
        && let Some(rows) = statistics_param_rows(current, op, *i, rel, column, catalog)
    {
        return Some(rows);
    }
    if let Some(key) = statistics_literal_key(literal, rel, column, catalog) {
        return Some(statistics_comparison_rows(current, op, &key));
    }
    if !param || !matches!(op, CmpOp::Eq | CmpOp::Ne) {
        return None;
    }
    let equality = statistics_scale(current.nonnull_rows, 1, current.ndv?.max(1));
    Some(if op == CmpOp::Eq {
        equality
    } else {
        current.nonnull_rows.saturating_sub(equality)
    })
}

// Logical selectivity and access pricing must both use the same proof.
fn statistics_param_rows(
    current: &CurrentColumnStatistics,
    op: CmpOp,
    i: usize,
    rel: &ScopeRel<'_>,
    column: usize,
    catalog: &Engine,
) -> Option<i64> {
    if let Some(rows) = statistics_value_blind_rows(current, op, rel, column) {
        return Some(rows);
    }
    let col = &rel.table.columns[column];
    if !matches!(op, CmpOp::Eq | CmpOp::Ne) || col.collation.is_some() {
        return None;
    }
    let Type::Scalar(ty) = col.ty else {
        return None;
    };
    let v = plan_params::frequency_param(i, ty, current.entries())?;
    let key = statistics_value_key(&v, rel, column, catalog)?;
    Some(statistics_comparison_rows(current, op, &key))
}

/// An equality (or `<>`) estimate that no non-NULL value can change (estimator.md §6.1): the facts
/// hold no MCV and do not prove absence, so every value in the column type's range falls in the
/// residual population and takes the NDV average — exactly the literal estimate, read without the
/// value. A parameter of a wider integer type is assumed to fit. This keeps a key lookup
/// on an analyzed table parameter-insensitive. A collated text column is excluded because its sort
/// key can fail for a value, which the literal path turns into the structural fallback.
fn statistics_value_blind_rows(
    current: &CurrentColumnStatistics,
    op: CmpOp,
    rel: &ScopeRel<'_>,
    column: usize,
) -> Option<i64> {
    if !matches!(op, CmpOp::Eq | CmpOp::Ne)
        || !current.mcv.is_empty()
        || current.complete_mcv
        || rel.table.columns[column].collation.is_some()
    {
        return None;
    }
    let equality = statistics_scale(current.nonnull_rows, 1, current.ndv?.max(1));
    Some(if op == CmpOp::Eq {
        equality
    } else {
        current.nonnull_rows.saturating_sub(equality)
    })
}

fn statistics_collect_equality_disjunction<'a>(
    expr: &'a RExpr,
    rel: &ScopeRel<'_>,
    column: &mut Option<usize>,
    literals: &mut Vec<&'a RExpr>,
) -> bool {
    if let RExpr::Or(lhs, rhs, _) = expr {
        return statistics_collect_equality_disjunction(lhs, rel, column, literals)
            && statistics_collect_equality_disjunction(rhs, rel, column, literals);
    }
    if let RExpr::InList(operands) = expr {
        return operands
            .iter()
            .all(|o| statistics_collect_equality_disjunction(o, rel, column, literals));
    }
    let Some((candidate, CmpOp::Eq, literal)) = statistics_comparison(expr, rel) else {
        return false;
    };
    if column.is_some_and(|existing| existing != candidate) {
        return false;
    }
    *column = Some(candidate);
    literals.push(literal);
    true
}

/// Equality disjunctions on one column are disjoint after canonical-value de-duplication. This is
/// the resolved shape of `IN`, and avoids treating its alternatives as independent OR events.
pub(crate) fn statistics_equality_disjunction_selectivity(
    expr: &RExpr,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
    negated: bool,
) -> Option<crate::estimator::Selectivity> {
    statistics_equality_disjunction_selectivity_over(&[expr], rel, catalog, negated)
}

/// [`statistics_equality_disjunction_selectivity`] of the OR of `exprs`, in order — an `InList`
/// prefix is its operands (estimate_plan.rs).
pub(crate) fn statistics_equality_disjunction_selectivity_over(
    exprs: &[&RExpr],
    rel: &ScopeRel<'_>,
    catalog: &Engine,
    negated: bool,
) -> Option<crate::estimator::Selectivity> {
    let mut column = None;
    let mut literals = Vec::new();
    if !exprs
        .iter()
        .all(|e| statistics_collect_equality_disjunction(e, rel, &mut column, &mut literals))
    {
        return None;
    }
    let column = column?;
    let current = current_column_statistics(rel, column, catalog)?;
    let mut seen = HashSet::new();
    let mut matched = 0i64;
    let mut has_null = false;
    for literal in literals {
        if estimator_is_null(literal) {
            has_null = true;
        } else if let Some(probe) = statistics_literal_key(literal, rel, column, catalog) {
            if seen.insert(probe.key.clone()) {
                matched = matched
                    .saturating_add(statistics_equality_rows(&current, &probe))
                    .min(current.nonnull_rows);
            }
        } else if matches!(literal, RExpr::Param(_)) {
            matched = matched
                .saturating_add(statistics_scale(
                    current.nonnull_rows,
                    1,
                    current.ndv?.max(1),
                ))
                .min(current.nonnull_rows);
        }
    }
    let rows = if negated {
        if has_null {
            0
        } else {
            current.nonnull_rows.saturating_sub(matched)
        }
    } else {
        matched
    };
    Some(statistics_fraction(rows, current.rows))
}

fn statistics_negated_paired_range_selectivity(
    lhs: &RExpr,
    rhs: &RExpr,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
) -> Option<crate::estimator::Selectivity> {
    let (a_column, a_op, a_literal) = statistics_comparison(lhs, rel)?;
    let (b_column, b_op, b_literal) = statistics_comparison(rhs, rel)?;
    if a_column != b_column {
        return None;
    }
    let ((lower_op, lower_literal), (upper_op, upper_literal)) =
        if matches!(a_op, CmpOp::Gt | CmpOp::Ge) {
            ((a_op, a_literal), (b_op, b_literal))
        } else {
            ((b_op, b_literal), (a_op, a_literal))
        };
    if !matches!(lower_op, CmpOp::Gt | CmpOp::Ge) || !matches!(upper_op, CmpOp::Lt | CmpOp::Le) {
        return None;
    }
    let lower_null = estimator_is_null(lower_literal);
    let upper_null = estimator_is_null(upper_literal);
    if lower_null || upper_null {
        let current = current_column_statistics(rel, a_column, catalog)?;
        return match (lower_null, upper_null) {
            (true, true) => Some(crate::estimator::Selectivity::Zero),
            (true, false) => {
                let key = statistics_literal_key(upper_literal, rel, a_column, catalog)?;
                let op = if upper_op == CmpOp::Le {
                    CmpOp::Gt
                } else {
                    CmpOp::Ge
                };
                Some(statistics_fraction(
                    statistics_comparison_rows(&current, op, &key),
                    current.rows,
                ))
            }
            (false, true) => {
                let key = statistics_literal_key(lower_literal, rel, a_column, catalog)?;
                let op = if lower_op == CmpOp::Ge {
                    CmpOp::Lt
                } else {
                    CmpOp::Le
                };
                Some(statistics_fraction(
                    statistics_comparison_rows(&current, op, &key),
                    current.rows,
                ))
            }
            (false, false) => unreachable!(),
        };
    }
    let current = current_column_statistics(rel, a_column, catalog)?;
    let positive = statistics_paired_range_selectivity(lhs, rhs, rel, catalog)?;
    let positive_rows = crate::estimator::estimate_rows(&positive, current.rows);
    Some(statistics_fraction(
        current.nonnull_rows.saturating_sub(positive_rows),
        current.rows,
    ))
}

/// SQL `NOT` preserves UNKNOWN, so supported column predicates complement within the scaled
/// non-NULL population rather than the whole table. The OR form is literal `IN` after resolution.
pub(crate) fn statistics_negated_leaf_selectivity(
    expr: &RExpr,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
) -> Option<crate::estimator::Selectivity> {
    if let Some(estimate) = statistics_equality_disjunction_selectivity(expr, rel, catalog, true) {
        return Some(estimate);
    }
    if let RExpr::And(lhs, rhs, _) = expr
        && let Some(estimate) = statistics_negated_paired_range_selectivity(lhs, rhs, rel, catalog)
    {
        return Some(estimate);
    }
    if let Some((column, op, literal)) = statistics_comparison(expr, rel) {
        let current = current_column_statistics(rel, column, catalog)?;
        if estimator_is_null(literal) {
            return Some(crate::estimator::Selectivity::Zero);
        }
        let rows = statistics_literal_rows(&current, op, literal, rel, column, catalog)?;
        return Some(statistics_fraction(
            current.nonnull_rows.saturating_sub(rows),
            current.rows,
        ));
    }
    if let RExpr::Column(_) = expr {
        let column = statistics_column(expr, rel)?;
        if !matches!(rel.table.columns[column].ty, Type::Scalar(ScalarType::Bool)) {
            return None;
        }
        let current = current_column_statistics(rel, column, catalog)?;
        let probe = statistics_value_key(&Value::Bool(true), rel, column, catalog)?;
        return Some(statistics_fraction(
            current
                .nonnull_rows
                .saturating_sub(statistics_equality_rows(&current, &probe)),
            current.rows,
        ));
    }
    None
}

/// Estimate a two-sided range once from one histogram rather than multiplying two leaves.
pub(crate) fn statistics_paired_range_selectivity(
    lhs: &RExpr,
    rhs: &RExpr,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
) -> Option<crate::estimator::Selectivity> {
    // The caller already paired opposing bounds on the same expression.
    // Computed lengths lack a histogram, so combine their leaf estimates.
    if let Some(a) = length_partition(lhs, rel, catalog, None) {
        let b = length_partition(rhs, rel, catalog, None)?;
        return Some(a.selectivity.and(b.selectivity));
    }
    let (a_column, a_op, a_literal) = statistics_comparison(lhs, rel)?;
    let (b_column, b_op, b_literal) = statistics_comparison(rhs, rel)?;
    if a_column != b_column {
        return None;
    }
    let ((lower_op, lower_literal), (upper_op, upper_literal)) =
        if matches!(a_op, CmpOp::Gt | CmpOp::Ge) {
            ((a_op, a_literal), (b_op, b_literal))
        } else {
            ((b_op, b_literal), (a_op, a_literal))
        };
    if !matches!(lower_op, CmpOp::Gt | CmpOp::Ge) || !matches!(upper_op, CmpOp::Lt | CmpOp::Le) {
        return None;
    }
    let lower = statistics_literal_key(lower_literal, rel, a_column, catalog)?;
    let upper = statistics_literal_key(upper_literal, rel, a_column, catalog)?;
    let current = current_column_statistics(rel, a_column, catalog)?;
    let rows = statistics_paired_rows(&current, &lower, lower_op, &upper, upper_op);
    Some(statistics_fraction(rows, current.rows))
}

impl Engine {
    pub(crate) fn execute_analyze(&mut self, analyze: Analyze) -> Result<Outcome> {
        self.check_attachment_writable(analyze.db.as_deref())?;
        check_catalog_rel_write(&analyze.name)?;
        // ANALYZE of a view is a no-op success (views.md §2; PostgreSQL also warns).
        if self
            .table_scoped(analyze.db.as_deref(), &analyze.name)
            .is_none()
            && matches!(analyze.db.as_deref(), None | Some("main"))
            && self.is_view(&analyze.name)
        {
            return Ok(Outcome::Statement {
                cost: 0,
                rows_affected: None,
            });
        }
        let table = self
            .table_scoped(analyze.db.as_deref(), &analyze.name)
            .cloned()
            .ok_or_else(|| {
                EngineError::new(
                    SqlState::UndefinedTable,
                    format!("table does not exist: {}", analyze.name),
                )
            })?;

        let mut columns = Vec::new();
        let mut seen = HashSet::new();
        if analyze.columns.is_empty() {
            columns.extend(0..table.columns.len());
        } else {
            for name in &analyze.columns {
                if !seen.insert(name.to_string()) {
                    return Err(EngineError::new(
                        SqlState::DuplicateColumn,
                        format!("column {name} appears more than once"),
                    ));
                }
                let column = table
                    .columns
                    .iter()
                    .position(|column| column.name == *name)
                    .ok_or_else(|| {
                        EngineError::new(
                            SqlState::UndefinedColumn,
                            format!("column does not exist: {name}"),
                        )
                    })?;
                columns.push(column);
            }
        }
        // A virtual generated column has no stored values to collect (generated-columns.md §8).
        columns.retain(|&c| !is_virtual(&table.columns[c]));

        let store = self
            .store_scoped(analyze.db.as_deref(), &analyze.name)
            .clone();
        let colls =
            self.column_collations_scoped(analyze.db.as_deref(), &table.name, &table.columns);
        let mut meter = self.session.new_meter();
        let mut facts = Vec::with_capacity(columns.len());
        for &column in &columns {
            meter.charge(COSTS.page_read * store.node_count() as i64);
            let eligible = distribution_eligible(&table.columns[column].ty);
            let term_opclass = term_eligible(store.column_type(column))
                .then(|| GinOpclass::for_type(&table.columns[column].ty))
                .flatten();
            let mut term_counter = TermCounter::default();
            let mut scan = store.store_scan(KeyBound::unbounded(), false);
            let mut sample = BinaryHeap::new();
            let mut kmv = BinaryHeap::new();
            let mut kmv_seen = HashSet::new();
            let mut kmv_overflow = false;
            let mut analyzed_rows = 0i64;
            let mut null_count = 0i64;
            let mut width_sum = 0i64;
            let mask: Vec<bool> = (0..table.columns.len()).map(|i| i == column).collect();
            while let Some((storage_key, mut row)) = scan.next()? {
                meter.checkpoint()?;
                let units = store.statistics_scan_units(&storage_key, &row, column);
                meter.charge(
                    crate::cost::block_cost(units.pages, units.decompress) + COSTS.storage_row_read,
                );
                scan.resolve_columns(&mut row, &mask)?;
                let value = &row[column];
                let priority = stats_hash(&storage_key);
                let ordinal = analyzed_rows as u64;
                analyzed_rows = analyzed_rows.saturating_add(1);
                if matches!(value, Value::Null) {
                    null_count = null_count.saturating_add(1);
                    meter.charge(COSTS.statistics_value);
                    retain_lowest_sample(
                        &mut sample,
                        SampleRow {
                            priority,
                            ordinal,
                            nonnull: false,
                            oversized: false,
                            retained: None,
                        },
                    );
                    continue;
                }

                // The value-codec length, not a fixed-width column's slot width (statistics.md §4).
                let encoded =
                    crate::format::encode_value(&store.column_type(column).value_type(), value);
                let body_len = encoded.len().saturating_sub(1);
                let key = if eligible {
                    Some(encode_typed_key(
                        &table.columns[column].ty,
                        value,
                        colls[column].as_deref(),
                    )?)
                } else {
                    None
                };
                let width = key.as_ref().map_or(body_len, Vec::len);
                width_sum = width_sum.saturating_add(i64::try_from(width).unwrap_or(i64::MAX));
                meter.charge(
                    COSTS.statistics_value * i64::try_from(width.max(1)).unwrap_or(i64::MAX),
                );
                if let Some(key) = &key {
                    kmv_overflow |= retain_kmv(&mut kmv, &mut kmv_seen, stats_hash(key));
                }
                if let Some(opclass) = &term_opclass {
                    for term in gin_value_terms(opclass, store.column_type(column), value)? {
                        meter.charge(
                            COSTS.statistics_value
                                * i64::try_from(term.len().max(1)).unwrap_or(i64::MAX),
                        );
                        term_counter.add(&term);
                    }
                }
                let oversized = body_len > STATISTICS_MAX_VALUE_BYTES
                    || key
                        .as_ref()
                        .is_some_and(|key| key.len() > STATISTICS_MAX_VALUE_BYTES);
                retain_lowest_sample(
                    &mut sample,
                    SampleRow {
                        priority,
                        ordinal,
                        nonnull: true,
                        oversized,
                        retained: if !oversized {
                            key.map(|key| StatisticsValue {
                                value: value.clone(),
                                key,
                            })
                        } else {
                            None
                        },
                    },
                );
            }
            meter.checkpoint()?;
            let nonnull_rows = analyzed_rows.saturating_sub(null_count);
            let distinct_count = eligible.then(|| kmv_count(&kmv, nonnull_rows, kmv_overflow));
            let sample_rows = sample.len() as u32;
            let (sample_nonnull_rows, mcv, histogram) = if let Some(ndv) = distinct_count {
                finish_distribution(sample.into_vec(), analyzed_rows, ndv)
            } else {
                (
                    sample.iter().filter(|row| row.nonnull).count() as u32,
                    Vec::new(),
                    Vec::new(),
                )
            };
            facts.push((
                column,
                ColumnStatistics {
                    analyzed_rows,
                    stale: false,
                    null_count,
                    width_sum,
                    distinct_count,
                    sample_rows,
                    sample_nonnull_rows,
                    mcv,
                    histogram,
                    terms: term_opclass.map(|_| term_counter.finish()),
                },
            ));
        }

        let database = match analyze.db.as_deref() {
            None if self.is_temp_table(&analyze.name) => "temp".to_string(),
            None => "main".to_string(),
            Some(scope) => scope.to_string(),
        };
        let target = match database.as_str() {
            "temp" => self.temp_working_mut(),
            "main" => self.working_mut(),
            attachment => self.attach_write_snap(attachment),
        };
        for (column, statistics) in facts {
            target.put_column_statistics(&table.name, column, statistics);
        }
        if database != "temp" {
            target.bump_estimator_revision(&table.name);
        }
        Ok(Outcome::Statement {
            cost: meter.accrued,
            rows_affected: Some(0),
        })
    }
}

#[cfg(test)]
mod tests {
    use super::statistics_local_column;

    #[test]
    fn statistics_column_rejects_columns_from_earlier_join_relations() {
        assert_eq!(statistics_local_column(1, 2, 3), None);
        assert_eq!(statistics_local_column(2, 2, 3), Some(0));
        assert_eq!(statistics_local_column(4, 2, 3), Some(2));
        assert_eq!(statistics_local_column(5, 2, 3), None);
    }
}
