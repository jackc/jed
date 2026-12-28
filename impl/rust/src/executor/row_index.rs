//! A membership index over rows its caller already owns (eager DISTINCT and GROUP BY, set
//! operations, recursive UNION, window partitions). It stores only each row's position, so a dedup
//! set or group table holds one copy of a row instead of two, and a probe reads the candidate values
//! in place. Never iterated: output order comes from the caller's insertion-ordered rows (no
//! hashmap-order leak — CLAUDE.md §8/§10).
use std::collections::HashMap;
use std::hash::{BuildHasher, Hash, Hasher, RandomState};

use crate::value::Value;

enum Bucket {
    One(usize),
    Many(Vec<usize>),
}

#[derive(Default)]
pub(crate) struct RowIndex {
    hasher: RandomState,
    buckets: HashMap<u64, Bucket>,
}

impl RowIndex {
    /// Typed columns can feed the same index without constructing a Value row.
    pub(crate) fn hasher(&self) -> std::hash::DefaultHasher {
        self.hasher.build_hasher()
    }

    /// The hash of a key's values, under `Value`'s own `Hash` (consistent with its `Eq`).
    pub(crate) fn hash<'a>(&self, key: impl ExactSizeIterator<Item = &'a Value>) -> u64 {
        let mut h = self.hasher();
        key.len().hash(&mut h);
        for v in key {
            v.hash(&mut h);
        }
        h.finish()
    }

    /// A long text probe first checks a cheap, keyed sample. Only the
    /// first representative can occupy a vacant sample. On a mismatch
    /// all further representatives with that sample use the full hash.
    /// Both probes compare exact bytes against caller-owned keys.
    /// A miss returns the hash to insert once the group is admitted.
    pub(crate) fn probe_text(
        &self,
        s: &str,
        equal: impl FnMut(usize) -> bool,
    ) -> Result<usize, u64> {
        self.probe_text_suffix(&[], s, equal)
    }

    /// Include every preceding value in both probes, e.g. the group and
    /// aggregate ordinals of an aggregate DISTINCT set.
    pub(crate) fn probe_text_suffix(
        &self,
        prefix: &[&Value],
        s: &str,
        mut equal: impl FnMut(usize) -> bool,
    ) -> Result<usize, u64> {
        let mut full = self.hasher();
        if !prefix.is_empty() {
            prefix.hash(&mut full);
        }
        let bytes = s.as_bytes();
        if bytes.len() >= 256 {
            let mut h = full.clone();
            h.write_usize(bytes.len());
            h.write(&bytes[..32]);
            h.write(&bytes[bytes.len() - 32..]);
            let sample = h.finish();
            if !self.buckets.contains_key(&sample) {
                return Err(sample);
            }
            if let Some(at) = self.find(sample, &mut equal) {
                return Ok(at);
            }
        }
        s.hash(&mut full);
        let hash = full.finish();
        self.find(hash, equal).ok_or(hash)
    }

    /// DISTINCT indexes the first complete representative. A single
    /// text key can use the same bounded probe as GROUP BY. Other rows
    /// keep Value's canonical hash, including NULLs and tuple boundaries.
    pub(crate) fn probe_distinct(
        &self,
        key: &[Value],
        equal: impl FnMut(usize) -> bool,
    ) -> Result<usize, u64> {
        if let [Value::Text(s)] = key {
            return self.probe_text(s, equal);
        }
        let hash = self.hash(key.iter());
        self.find(hash, equal).ok_or(hash)
    }

    /// The position of the indexed row with hash `hash` for which `equal` holds.
    pub(crate) fn find(&self, hash: u64, mut equal: impl FnMut(usize) -> bool) -> Option<usize> {
        match self.buckets.get(&hash)? {
            Bucket::One(at) => equal(*at).then_some(*at),
            Bucket::Many(ats) => ats.iter().copied().find(|&at| equal(at)),
        }
    }

    /// Index the row at position `at` under `hash`; the caller has checked it is absent.
    pub(crate) fn insert(&mut self, hash: u64, at: usize) {
        match self.buckets.get_mut(&hash) {
            None => {
                self.buckets.insert(hash, Bucket::One(at));
            }
            Some(Bucket::One(first)) => {
                let first = *first;
                self.buckets.insert(hash, Bucket::Many(vec![first, at]));
            }
            Some(Bucket::Many(ats)) => ats.push(at),
        }
    }
}

/// A set of single values (a DISTINCT aggregate's per-group set) under `Value`'s own equality: each
/// distinct value is stored once, and a probe compares the candidate in place, so a repeated value
/// is never copied.
#[derive(Default)]
pub(crate) struct ValueSet {
    index: RowIndex,
    values: Vec<Value>,
}

impl ValueSet {
    /// Whether `v` is new; a new value is copied into the set.
    pub(crate) fn insert(&mut self, v: &Value) -> bool {
        let Err(hash) = self
            .index
            .probe_distinct(std::slice::from_ref(v), |at| self.values[at] == *v)
        else {
            return false;
        };
        self.index.insert(hash, self.values.len());
        self.values.push(v.clone());
        true
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn long_text_sample_collisions_use_full_hashes() {
        let mut index = RowIndex::default();
        let mut keys = Vec::new();
        for i in 0..512 {
            let s = format!("{}{:04}{}", "界".repeat(90), i, "界".repeat(90));
            let hash = index.probe_text(&s, |at| keys[at] == s).unwrap_err();
            if i != 0 {
                assert_eq!(hash, index.hasher.hash_one(&s));
            }
            index.insert(hash, i);
            keys.push(s);
        }
        for (i, s) in keys.iter().enumerate() {
            assert_eq!(index.probe_text(s, |at| &keys[at] == s), Ok(i));
        }
    }

    // Distinct rows sharing one hash stay distinct, and each probe finds its own row.
    #[test]
    fn colliding_hashes_keep_rows_apart() {
        let rows = [
            vec![Value::Int(1)],
            vec![Value::Int(2)],
            vec![Value::Int(3)],
        ];
        let mut index = RowIndex::default();
        for at in 0..rows.len() {
            assert_eq!(index.find(7, |i| rows[i] == rows[at]), None);
            index.insert(7, at);
        }
        for (at, row) in rows.iter().enumerate() {
            assert_eq!(index.find(7, |i| rows[i] == *row), Some(at));
        }
        assert_eq!(index.find(7, |i| rows[i] == vec![Value::Int(4)]), None);
        assert_eq!(index.find(8, |_| true), None);
    }

    // A value set admits each distinct value once.
    #[test]
    fn value_set_admits_each_value_once() {
        let mut set = ValueSet::default();
        assert!(set.insert(&Value::Text("x".into())));
        assert!(set.insert(&Value::Int(1)));
        assert!(!set.insert(&Value::Text("x".into())));
        assert!(!set.insert(&Value::Int(1)));
        assert!(set.insert(&Value::Null));
        assert_eq!(set.values.len(), 3);
    }

    // The hash follows `Value`'s equality: equal keys hash alike.
    #[test]
    fn equal_keys_hash_alike() {
        let index = RowIndex::default();
        let a = [Value::Text("x".into()), Value::Null];
        let b = [Value::Text("x".into()), Value::Null];
        assert_eq!(index.hash(a.iter()), index.hash(b.iter()));
    }
}
