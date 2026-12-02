//! A node's parallel arrays (keys, rows, weights, a lazy leaf's page indexes) as a vector that
//! inserts and removes by shifting whichever side of the position is shorter
//! (spec/design/leaf-write-cost.md §3.3). A dense leaf holds thousands of narrow rows, and shifting
//! the tail on every edit dominated cascade deletes. The Go core does the same (`leaf_edit.go`
//! `shortInsert` / `shortRemove`); this is in-memory only and changes no byte, result or cost.
//!
//! The elements are `buf[start..]`; the slots before `start` are spare room at the front, holding
//! `T::default()` (an empty vector or a zero, so they own nothing). Removing on the front side moves
//! the rows before the position up one slot and advances `start`; inserting there takes a slot of
//! that room, first regrowing with room at both ends when there is none. It derefs to the element
//! slice, so readers index and iterate it as before. No `unsafe`: the moves are slice rotations.

use std::ops::{Deref, DerefMut};

#[derive(Clone, Debug, Default)]
pub(crate) struct LeafVec<T> {
    buf: Vec<T>,
    start: usize,
}

impl<T> LeafVec<T> {
    pub(crate) const fn new() -> Self {
        LeafVec {
            buf: Vec::new(),
            start: 0,
        }
    }

    pub(crate) fn with_capacity(n: usize) -> Self {
        LeafVec {
            buf: Vec::with_capacity(n),
            start: 0,
        }
    }

    pub(crate) fn push(&mut self, x: T) {
        self.buf.push(x);
    }

    pub(crate) fn pop(&mut self) -> Option<T> {
        if self.buf.len() == self.start {
            return None;
        }
        self.buf.pop()
    }

    pub(crate) fn truncate(&mut self, n: usize) {
        self.buf.truncate(self.start + n);
    }

    pub(crate) fn clear(&mut self) {
        self.buf.clear();
        self.start = 0;
    }

    pub(crate) fn extend<I: IntoIterator<Item = T>>(&mut self, items: I) {
        self.buf.extend(items);
    }

    /// Splits off the elements from `at` on, as `Vec::split_off`.
    pub(crate) fn split_off(&mut self, at: usize) -> LeafVec<T> {
        LeafVec::from(self.buf.split_off(self.start + at))
    }

    /// Moves every element of `other` onto the end, as `Vec::append`.
    pub(crate) fn append(&mut self, other: &mut LeafVec<T>) {
        self.buf.extend(other.buf.drain(other.start..));
        other.clear();
    }

    /// Removes the elements in `range` (element positions), as `Vec::drain`.
    pub(crate) fn drain<R: std::ops::RangeBounds<usize>>(
        &mut self,
        range: R,
    ) -> std::vec::Drain<'_, T> {
        use std::ops::Bound;
        let lo = match range.start_bound() {
            Bound::Included(&x) => x,
            Bound::Excluded(&x) => x + 1,
            Bound::Unbounded => 0,
        };
        let hi = match range.end_bound() {
            Bound::Included(&x) => x + 1,
            Bound::Excluded(&x) => x,
            Bound::Unbounded => self.buf.len() - self.start,
        };
        self.buf.drain(self.start + lo..self.start + hi)
    }

    /// The elements as a plain vector.
    pub(crate) fn into_vec(mut self) -> Vec<T> {
        if self.start > 0 {
            self.buf.drain(..self.start);
        }
        self.buf
    }
}

impl<T: Default> LeafVec<T> {
    /// Inserts `x` at position `i`, shifting the shorter side.
    pub(crate) fn insert(&mut self, i: usize, x: T) {
        let n = self.len();
        assert!(i <= n, "insertion index {i} out of bounds for length {n}");
        if i >= n / 2 || n == 0 {
            self.buf.insert(self.start + i, x);
            return;
        }
        if self.start == 0 {
            // No room at the front: regrow with room at both ends.
            let room = (n / 4).max(8);
            let mut buf = Vec::with_capacity(room + n + room);
            buf.resize_with(room, T::default);
            buf.append(&mut self.buf);
            self.buf = buf;
            self.start = room;
        }
        self.start -= 1;
        let s = self.start;
        self.buf[s] = x;
        self.buf[s..=s + i].rotate_left(1);
    }

    /// Removes and returns the element at position `i`, shifting the shorter side.
    pub(crate) fn remove(&mut self, i: usize) -> T {
        let n = self.len();
        assert!(i < n, "removal index {i} out of bounds for length {n}");
        let s = self.start;
        if i >= n / 2 {
            return self.buf.remove(s + i);
        }
        self.buf[s..=s + i].rotate_right(1);
        self.start += 1;
        std::mem::take(&mut self.buf[s])
    }
}

impl<T> Deref for LeafVec<T> {
    type Target = [T];

    fn deref(&self) -> &[T] {
        &self.buf[self.start..]
    }
}

impl<T> DerefMut for LeafVec<T> {
    fn deref_mut(&mut self) -> &mut [T] {
        &mut self.buf[self.start..]
    }
}

impl<T> From<Vec<T>> for LeafVec<T> {
    fn from(buf: Vec<T>) -> Self {
        LeafVec { buf, start: 0 }
    }
}

impl<T> FromIterator<T> for LeafVec<T> {
    fn from_iter<I: IntoIterator<Item = T>>(items: I) -> Self {
        LeafVec::from(items.into_iter().collect::<Vec<T>>())
    }
}

impl<T> IntoIterator for LeafVec<T> {
    type Item = T;
    type IntoIter = std::vec::IntoIter<T>;

    fn into_iter(self) -> Self::IntoIter {
        self.into_vec().into_iter()
    }
}

impl<'a, T> IntoIterator for &'a LeafVec<T> {
    type Item = &'a T;
    type IntoIter = std::slice::Iter<'a, T>;

    fn into_iter(self) -> Self::IntoIter {
        self.iter()
    }
}

impl<'a, T> IntoIterator for &'a mut LeafVec<T> {
    type Item = &'a mut T;
    type IntoIter = std::slice::IterMut<'a, T>;

    fn into_iter(self) -> Self::IntoIter {
        self.iter_mut()
    }
}

impl<T: PartialEq> PartialEq for LeafVec<T> {
    fn eq(&self, other: &Self) -> bool {
        **self == **other
    }
}

#[cfg(test)]
mod tests {
    use super::LeafVec;

    /// splitmix64: a deterministic test generator.
    fn next(x: &mut u64) -> u64 {
        *x = x.wrapping_add(0x9e37_79b9_7f4a_7c15);
        let mut z = *x;
        z = (z ^ (z >> 30)).wrapping_mul(0xbf58_476d_1ce4_e5b9);
        z = (z ^ (z >> 27)).wrapping_mul(0x94d0_49bb_1331_11eb);
        z ^ (z >> 31)
    }

    /// Every insert and remove, at either end and in the middle, leaves the same elements as a plain
    /// `Vec` doing the same edits.
    #[test]
    fn edits_match_a_vec() {
        for seed in 1..=200u64 {
            let mut x = seed;
            let mut want: Vec<Vec<u8>> = Vec::new();
            let mut got: LeafVec<Vec<u8>> = LeafVec::new();
            for step in 0..2000u64 {
                let n = want.len() as u64;
                let pick = next(&mut x) % 4;
                let i = match next(&mut x) % 3 {
                    0 => 0,
                    1 => n,
                    _ => next(&mut x) % (n + 1),
                } as usize;
                if pick == 0 || n == 0 {
                    let v = step.to_be_bytes().to_vec();
                    want.insert(i, v.clone());
                    got.insert(i, v);
                } else {
                    let i = i.min(want.len() - 1);
                    assert_eq!(got.remove(i), want.remove(i), "seed {seed} step {step}");
                }
                assert_eq!(&*got, &want[..], "seed {seed} step {step}");
            }
            assert_eq!(got.into_vec(), want);
        }
    }

    /// A front edit moves at most the rows before it, and room taken at the front is reused.
    #[test]
    fn front_edits_reuse_room() {
        let mut v: LeafVec<u32> = (0..1000).collect();
        v.insert(1, 7); // regrows once with room at the front
        let cap = v.buf.capacity();
        for k in 0..100 {
            v.insert(0, k);
            v.remove(0);
        }
        assert_eq!(v.buf.capacity(), cap);
        assert_eq!(v.len(), 1001);
        assert_eq!(&v[..3], &[0, 7, 1]);
    }
}
