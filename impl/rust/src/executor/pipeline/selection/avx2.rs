//! Compare four widened integer slots at once. A movemask extracts
//! the sign bits of the four comparison results in scan order.
use super::{CmpOp, Mask, NULL, Test, Truth};
use std::arch::x86_64::*;

#[target_feature(enable = "avx2")]
pub(super) fn evaluate(test: &Test, values: &[i64], active: Mask) -> Truth {
    // Express all ordered tests as x < limit. Even a saturated limit
    // exceeds every admitted (signed 16/32-bit) non-NULL input.
    let (limit, equal, negate) = match test {
        Test::Null(negated) => (NULL, true, *negated),
        Test::Compare(t) => match t.op {
            CmpOp::Eq | CmpOp::Ne => (t.rhs, true, t.op == CmpOp::Ne),
            CmpOp::Lt | CmpOp::Ge => (t.rhs, false, t.op == CmpOp::Ge),
            CmpOp::Le | CmpOp::Gt => (t.rhs.saturating_add(1), false, t.op == CmpOp::Gt),
        },
    };
    let pivot = _mm256_set1_epi64x(limit);
    let null = _mm256_set1_epi64x(NULL);
    let mut out = Truth::default();
    // Each input is padded to a full batch. Mask away stale tail
    // positions along with rows excluded by preceding predicates.
    debug_assert_eq!(values.len(), active.len() * 64);
    for (i, (xs, word)) in values.as_chunks::<64>().0.iter().zip(active).enumerate() {
        if word == 0 {
            continue;
        }
        let mut hits = 0;
        let mut nulls = 0;
        for (j, &[a, b, c, d]) in xs.as_chunks::<4>().0.iter().enumerate() {
            let x = _mm256_setr_epi64x(a, b, c, d);
            let pass = if equal {
                _mm256_cmpeq_epi64(x, pivot)
            } else {
                _mm256_cmpgt_epi64(pivot, x)
            };
            let missing = _mm256_cmpeq_epi64(x, null);
            hits |= (_mm256_movemask_pd(_mm256_castsi256_pd(pass)) as u64) << (4 * j);
            nulls |= (_mm256_movemask_pd(_mm256_castsi256_pd(missing)) as u64) << (4 * j);
        }
        let known = if matches!(test, Test::Null(_)) {
            word
        } else {
            word & !nulls
        };
        if negate {
            hits = !hits;
        }
        out.yes[i] = known & hits;
        out.no[i] = known & !hits;
    }
    out
}
