//! Format v54 (spec/fileformat/format.md "Leaf node", spec/design/leaf-write-cost.md §8–§9): a
//! base-plus-offsets region with exceptions. A fixed column eligible for base plus offsets may take
//! region kind 6:
//!
//! ```text
//! null bitmap | base (w) | offset width bw (u8) | E (u8) | E exception rows (u16, ascending)
//! | E exception bodies (w) | N offsets (bw)
//! ```
//!
//! A layout is a width `bw` narrower than kind 1's and a base among the present values; its
//! exceptions are the present values outside `[base, base + 2^(8·bw) − 1]`, at most 16, each stored
//! whole with offset zero. The region takes the layout of least size `(E + 1)·(w + 2) + N·bw`, the
//! narrower width and then the lower base on a tie, when it saves more than kind 1. The exceptions
//! are some of the 16 smallest and 16 largest present values, so a column's size facts are its 17
//! smallest and 17 largest ([`PforAcc`]). A reader reads the region in place: row `i` is its
//! exception's body when `i` is an exception row (a bucket mask rejects most rows before the
//! search), else the base plus offset `i` (format.rs `PaxDirs::for_value`).

use super::leaf_compact::{ForRange, be_uint, for_width, put_be_uint};

/// The region kind byte of a base-plus-offsets region with exceptions.
pub(crate) const REGION_PFOR: u8 = 6;

/// The most values a kind 6 region stores whole.
pub(crate) const PFOR_MAX_K: usize = 16;

/// How many of the smallest and of the largest present values the size facts keep.
const K1: usize = PFOR_MAX_K + 1;

/// The offset widths a layout may take, indexed as [`PforAcc`]'s cache.
const WIDTHS: [usize; 4] = [0, 1, 2, 4];

/// Test switches, per thread: `off` makes no kind 6 layout admissible (kind 1 alone), and
/// `written` counts the kind 6 regions written and the exceptions they store.
#[cfg(test)]
pub(crate) mod pfor_test {
    use std::cell::Cell;

    thread_local! {
        static OFF: Cell<bool> = const { Cell::new(false) };
        static WRITTEN: Cell<(u64, u64)> = const { Cell::new((0, 0)) };
    }

    pub(crate) fn set_off(off: bool) {
        OFF.with(|c| c.set(off));
    }

    pub(crate) fn off() -> bool {
        OFF.with(Cell::get)
    }

    pub(crate) fn written() -> (u64, u64) {
        WRITTEN.with(Cell::get)
    }

    pub(super) fn wrote(exceptions: usize) {
        WRITTEN.with(|c| {
            let (r, e) = c.get();
            c.set((r + 1, e + exceptions as u64));
        });
    }
}

/// How many of the smallest and of the largest present values a column measured again after a
/// removal keeps ([`PforAcc::deep`]).
const DEEP: usize = 64;

/// A column's kind 6 size facts: its 17 smallest and 17 largest present values (as a multiset).
///
/// It may keep more than 17 at each end, up to its depth `d`, so that removing a row can follow
/// exactly ([`remove`](Self::remove)) instead of measuring the column again: `lo()` is the `nlo`
/// smallest present values and `hi()` the `nhi` largest, and the facts are exact while each holds
/// at least `min(np, 17)`. A list holding every present value (`n == np`) is complete. A layout
/// depends only on the 17 smallest and 17 largest ([`view`](Self::view)), so the depth never
/// changes a saving. A fresh measurement keeps depth 17; a column measured again after a removal
/// used up its extremes keeps [`DEEP`], so later removals in the same leaf rarely need another
/// measurement.
#[derive(Clone, Debug)]
pub(crate) struct PforAcc {
    /// `lo` at `[..d]`, `hi` at `[d..2d]`, each ascending.
    buf: Lists,
    d: usize,
    nlo: usize,
    nhi: usize,
    /// Present values.
    np: usize,
    /// Neither list can grow (`np > 2d + 1`, so neither is complete) and a value in
    /// `[skip_lo, skip_hi] = [lo[last], hi[0]]` changes nothing.
    full: bool,
    skip_lo: u64,
    skip_hi: u64,
    /// The least exception count for each offset width 0, 1, 2, 4 and the lowest base giving it, a
    /// function of the view (not of the row count, once `np` > 17), so a saving query is four
    /// products.
    cached: bool,
    ce: [u8; 4],
    cb: [u64; 4],
    cok: [bool; 4],
}

/// A [`PforAcc`]'s lists: inline at depth 17, on the heap at [`DEEP`]. Most facts never go deep
/// (bulk loads, splits, merges), so the inline variant keeps them free of an allocation.
#[allow(clippy::large_enum_variant)]
#[derive(Clone, Debug)]
enum Lists {
    Inline([u64; 2 * K1]),
    Heap(Box<[u64]>),
}

impl Default for PforAcc {
    fn default() -> Self {
        PforAcc {
            buf: Lists::Inline([0; 2 * K1]),
            d: K1,
            nlo: 0,
            nhi: 0,
            np: 0,
            full: false,
            skip_lo: 0,
            skip_hi: 0,
            cached: false,
            ce: [0; 4],
            cb: [0; 4],
            cok: [false; 4],
        }
    }
}

/// A kind 6 layout: offsets of width `bw` from `base`, `e` exceptions.
#[derive(Clone, Copy, Debug)]
pub(crate) struct PforPlan {
    pub(crate) bw: usize,
    pub(crate) base: u64,
    pub(crate) e: usize,
}

impl PforAcc {
    /// Empty facts keeping [`DEEP`] values at each end, for a column measured again because a
    /// removal used up its extremes.
    pub(crate) fn deep() -> Self {
        PforAcc {
            buf: Lists::Heap(vec![0; 2 * DEEP].into_boxed_slice()),
            d: DEEP,
            ..PforAcc::default()
        }
    }

    #[inline]
    fn buf(&self) -> &[u64] {
        match &self.buf {
            Lists::Inline(a) => a,
            Lists::Heap(b) => b,
        }
    }

    #[inline]
    fn buf_mut(&mut self) -> &mut [u64] {
        match &mut self.buf {
            Lists::Inline(a) => a,
            Lists::Heap(b) => b,
        }
    }

    /// The `nlo` smallest present values, ascending.
    fn lo(&self) -> &[u64] {
        &self.buf()[..self.nlo]
    }

    /// The `nhi` largest present values, ascending.
    fn hi(&self) -> &[u64] {
        &self.buf()[self.d..self.d + self.nhi]
    }

    /// The smallest present value (`np` > 0).
    pub(crate) fn min(&self) -> u64 {
        self.buf()[0]
    }

    /// The largest present value (`np` > 0).
    pub(crate) fn max(&self) -> u64 {
        self.buf()[self.d + self.nhi - 1]
    }

    /// The K1 smallest and K1 largest present values (all of them when fewer): all a layout
    /// depends on.
    fn view(&self) -> (&[u64], &[u64]) {
        let (lo, hi) = (self.lo(), self.hi());
        (&lo[..lo.len().min(K1)], &hi[hi.len() - hi.len().min(K1)..])
    }

    /// Present values.
    pub(crate) fn len(&self) -> usize {
        self.np
    }

    /// Take present value `v`. A value between the kept extremes is rejected by two compares.
    #[inline]
    pub(crate) fn add(&mut self, v: u64) {
        self.np += 1;
        if self.full && v >= self.skip_lo && v <= self.skip_hi {
            return; // neither among the smallest nor the largest kept
        }
        self.add_slow(v);
    }

    #[inline(never)]
    fn add_slow(&mut self, v: u64) {
        let before = self.np - 1;
        self.cached = false;
        let (d, nlo, nhi) = (self.d, self.nlo, self.nhi);
        let buf = self.buf_mut();
        // A complete list below its depth takes every value; otherwise a value enters past an end
        // it beats, and the list drops the value at its other end once over its depth.
        let mut new_lo = nlo;
        if (nlo == before && nlo < d) || (nlo > 0 && v < buf[nlo - 1]) {
            let mut i = if nlo < d {
                new_lo = nlo + 1;
                nlo
            } else {
                d - 1 // the largest kept value drops out
            };
            while i > 0 && buf[i - 1] > v {
                buf[i] = buf[i - 1];
                i -= 1;
            }
            buf[i] = v;
        }
        let hi = &mut buf[d..2 * d];
        let mut new_hi = nhi;
        if (nhi == before && nhi < d) || (nhi > 0 && v > hi[0]) {
            if nhi < d {
                new_hi = nhi + 1;
                let mut i = nhi;
                while i > 0 && hi[i - 1] > v {
                    hi[i] = hi[i - 1];
                    i -= 1;
                }
                hi[i] = v;
            } else {
                let mut i = 0; // the smallest kept value drops out
                if v >= hi[nhi - 1] {
                    hi.copy_within(1..nhi, 0);
                    i = nhi - 1;
                }
                while i + 1 < nhi && hi[i + 1] < v {
                    hi[i] = hi[i + 1];
                    i += 1;
                }
                hi[i] = v;
            }
        }
        (self.nlo, self.nhi) = (new_lo, new_hi);
        self.set_full();
    }

    /// Set [`add`](Self::add)'s fast path window.
    fn set_full(&mut self) {
        self.full = self.np > 2 * self.d + 1 && self.nlo > 0 && self.nhi > 0;
        if self.full {
            (self.skip_lo, self.skip_hi) = (self.buf()[self.nlo - 1], self.buf()[self.d]);
        }
    }

    /// Take out present value `v`: `true` when the facts are no longer exact (an end keeps fewer
    /// than `min(np, 17)` values), so the column must be measured again. The facts are changed
    /// either way.
    pub(crate) fn remove(&mut self, v: u64) -> bool {
        self.cached = false;
        self.np -= 1;
        let (d, nlo, nhi) = (self.d, self.nlo, self.nhi);
        let buf = self.buf_mut();
        // One copy of v leaves each list holding it; which copy does not matter.
        if nlo > 0 && v <= buf[nlo - 1] {
            match buf[..nlo].binary_search(&v) {
                Ok(i) => buf.copy_within(i + 1..nlo, i),
                Err(_) => return true,
            }
            self.nlo -= 1;
        }
        let buf = self.buf_mut();
        if nhi > 0 && v >= buf[d] {
            match buf[d..d + nhi].binary_search(&v) {
                Ok(i) => buf.copy_within(d + i + 1..d + nhi, d + i),
                Err(_) => return true,
            }
            self.nhi -= 1;
        }
        self.set_full();
        let need = self.np.min(K1);
        self.nlo < need || self.nhi < need
    }

    /// The smallest kind 6 layout of a `w`-byte column of `n` rows and its size: a width narrower
    /// than kind 1's, the narrower width and then the lower base on a tie. `None` when none is
    /// admissible.
    pub(crate) fn plan(&mut self, n: usize, w: usize) -> Option<(PforPlan, usize)> {
        if self.np == 0 {
            return None;
        }
        #[cfg(test)]
        if pfor_test::off() {
            return None;
        }
        if !self.cached {
            self.measure();
        }
        let span = ForRange {
            lo: self.min(),
            hi: self.max(),
            any: true,
        };
        let k1bw = for_width(w, span);
        let mut best: Option<(PforPlan, usize)> = None;
        for (x, &bw) in WIDTHS.iter().enumerate() {
            if bw >= k1bw {
                break;
            }
            if !self.cok[x] {
                continue;
            }
            let e = self.ce[x] as usize;
            let size = (e + 1) * (w + 2) + n * bw;
            if best.is_none_or(|(_, s)| size < s) {
                let plan = PforPlan {
                    bw,
                    base: self.cb[x],
                    e,
                };
                best = Some((plan, size));
            }
        }
        best
    }

    /// Fill the per-width cache: for each width, the least exception count over bases (at most
    /// [`PFOR_MAX_K`]) and the lowest base giving it. A base is one of the K1 smallest values (more
    /// below it would be too many exceptions); the values above its window are counted from `hi`,
    /// whose boundary moves only up as the base rises.
    fn measure(&mut self) {
        let (lo, hi) = self.view();
        let (mut cok, mut ce, mut cb) = ([false; 4], [0u8; 4], [0u64; 4]);
        for (x, &bw) in WIDTHS.iter().enumerate() {
            let r = if bw == 0 { 0 } else { (1u64 << (8 * bw)) - 1 };
            if hi[hi.len() - 1] - lo[0] <= r {
                break; // this and wider offsets fit the span without exceptions
            }
            if self.np > hi.len() && !lo.is_empty() && hi[0].saturating_sub(lo[lo.len() - 1]) > r {
                continue; // even the greatest base leaves too many above
            }
            let mut best: Option<(usize, u64)> = None;
            let mut idx = 0; // hi[idx..] are the kept values above the window
            for j in 0..lo.len() {
                if best.is_some_and(|(e, _)| j >= e) {
                    break;
                } // at least j exceptions below each later distinct base
                if j > 0 && lo[j] == lo[j - 1] {
                    continue;
                }
                let base = lo[j];
                let top = base.saturating_add(r);
                while idx < hi.len() && hi[idx] <= top {
                    idx += 1;
                }
                if idx == 0 && self.np > hi.len() {
                    continue; // more than PFOR_MAX_K above
                }
                let e = j + hi.len() - idx;
                if e > PFOR_MAX_K {
                    continue;
                }
                if best.is_none_or(|(be, _)| e < be) {
                    best = Some((e, base));
                }
            }
            if let Some((e, base)) = best {
                (cok[x], ce[x], cb[x]) = (true, e as u8, base);
            }
        }
        (self.cok, self.ce, self.cb, self.cached) = (cok, ce, cb, true);
    }

    /// The bytes a kind 6 region saves over the plain one (0 when it does not).
    pub(crate) fn saving(&mut self, n: usize, w: usize) -> usize {
        match self.plan(n, w) {
            Some((_, size)) => (n * w).saturating_sub(size),
            None => 0,
        }
    }
}

/// Append a kind 6 region of `n` fixed-width values of width `w` (`body` the dense slots, zeros
/// for NULL) under plan `p`: kind byte, null bitmap, base, offset width, exception count, the
/// exceptions' rows and bodies, then the offsets (an exception's and a NULL's zero).
pub(crate) fn encode_pfor(
    w: usize,
    n: usize,
    body: &[u8],
    nulls: &[bool],
    p: PforPlan,
    out: &mut Vec<u8>,
) {
    let r = if p.bw == 0 {
        0
    } else {
        (1u64 << (8 * p.bw)) - 1
    };
    let slot = |i: usize| be_uint(&body[i * w..(i + 1) * w]);
    let exc: Vec<usize> = (0..n)
        .filter(|&i| !nulls[i] && (slot(i) < p.base || slot(i) - p.base > r))
        .collect();
    assert_eq!(
        exc.len(),
        p.e,
        "BUG: a kind 6 plan's exception count differs from the encoded one"
    );
    #[cfg(test)]
    pfor_test::wrote(exc.len());
    out.push(REGION_PFOR);
    let bitmap = out.len();
    out.resize(bitmap + n.div_ceil(8), 0);
    for (i, &is_null) in nulls.iter().enumerate() {
        if is_null {
            out[bitmap + i / 8] |= 0x80 >> (i % 8);
        }
    }
    let at = out.len();
    out.resize(at + w + 2, 0);
    put_be_uint(&mut out[at..at + w], p.base);
    out[at + w] = p.bw as u8;
    out[at + w + 1] = p.e as u8;
    for &i in &exc {
        out.extend_from_slice(&(i as u16).to_be_bytes());
    }
    for &i in &exc {
        out.extend_from_slice(&body[i * w..(i + 1) * w]);
    }
    let at = out.len();
    out.resize(at + n * p.bw, 0);
    let mut k = 0;
    for i in 0..n {
        if k < exc.len() && exc[k] == i {
            k += 1;
            continue;
        }
        if !nulls[i] {
            put_be_uint(
                &mut out[at + i * p.bw..at + (i + 1) * p.bw],
                slot(i) - p.base,
            );
        }
    }
}

#[cfg(test)]
mod tests {
    use super::super::leaf_compact::ForFacts;
    use super::*;

    /// splitmix64: a deterministic test generator.
    struct Gen(u64);

    impl Gen {
        fn next(&mut self) -> u64 {
            self.0 = self.0.wrapping_add(0x9e37_79b9_7f4a_7c15);
            let mut z = self.0;
            z = (z ^ (z >> 30)).wrapping_mul(0xbf58_476d_1ce4_e5b9);
            z = (z ^ (z >> 27)).wrapping_mul(0x94d0_49bb_1331_11eb);
            z ^ (z >> 31)
        }

        fn below(&mut self, n: u64) -> u64 {
            self.next() % n
        }
    }

    fn build(vals: &[u64], deep: bool) -> ForFacts {
        let mut f = if deep {
            ForFacts::deep()
        } else {
            ForFacts::default()
        };
        for &v in vals {
            f.add(v);
        }
        f
    }

    /// A removal the facts follow exactly must leave what a fresh measurement of the remaining values
    /// gives: the same layout at every width and row count, and the same span. Values repeat and
    /// counts start small, so complete and overlapping lists are covered, at both depths.
    #[test]
    fn remove_matches_fresh_measurement() {
        let mut exact = 0;
        for seed in 1..=400u64 {
            let mut g = Gen(seed);
            let deep = seed % 2 == 0;
            let spread = [4, 300, 70_000, 1 << 40][g.below(4) as usize];
            let mut gen_value = |g: &mut Gen| {
                if g.below(20) == 0 {
                    g.next() // an outlier
                } else {
                    1000 + g.below(spread)
                }
            };
            let mut vals: Vec<u64> = (0..=g.below(200)).map(|_| gen_value(&mut g)).collect();
            let mut f = build(&vals, deep);
            for _ in 0..300 {
                if vals.is_empty() {
                    break;
                }
                if g.below(3) == 0 {
                    let v = gen_value(&mut g);
                    vals.push(v);
                    f.add(v);
                } else {
                    // Mostly take an end, as sequential deletes do.
                    let mut s = vals.clone();
                    s.sort_unstable();
                    let v = match g.below(3) {
                        0 => s[0],
                        1 => s[s.len() - 1],
                        _ => s[g.below(s.len() as u64) as usize],
                    };
                    let at = vals.iter().position(|&x| x == v).unwrap();
                    vals.remove(at);
                    if f.remove(v) {
                        f = build(&vals, true); // measured again, as refresh does
                        continue;
                    }
                    exact += 1;
                }
                if vals.is_empty() {
                    break;
                }
                let mut want = build(&vals, false);
                assert_eq!(
                    (f.r.lo, f.r.hi),
                    (want.r.lo, want.r.hi),
                    "seed {seed}: span"
                );
                for w in [2, 4, 8] {
                    for n in [vals.len(), vals.len() + 7, 4 * vals.len()] {
                        let got = f.pf.plan(n, w).map(|(p, s)| (p.bw, p.base, p.e, s));
                        let fresh = want.pf.plan(n, w).map(|(p, s)| (p.bw, p.base, p.e, s));
                        assert_eq!(got, fresh, "seed {seed} (w {w}, n {n}, deep {deep}): plan");
                    }
                }
            }
        }
        assert!(
            exact >= 10_000,
            "only {exact} removals were followed exactly"
        );
    }

    /// Removing ascending values from the low end, as a range delete does, needs a new measurement
    /// every time at depth 17 and about once per `DEEP − 17` removals at [`DEEP`].
    #[test]
    fn deep_facts_absorb_end_removals() {
        let count = |deep: bool| {
            let fresh = |from: u64| build(&(from..2000).collect::<Vec<_>>(), deep);
            let (mut f, mut stale) = (fresh(0), 0);
            for v in 0..1000 {
                if f.remove(v) {
                    stale += 1;
                    f = fresh(v + 1);
                }
            }
            stale
        };
        let (shallow, deep) = (count(false), count(true));
        assert_eq!(shallow, 1000);
        assert!(deep <= 1000 / (DEEP - K1) + 1, "{deep} at depth DEEP");
    }
}
