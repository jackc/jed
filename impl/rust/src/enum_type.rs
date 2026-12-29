//! Enum types (spec/design/enum.md): the label table of a `CREATE TYPE … AS ENUM` type and the
//! immutable per-label **sort key** that orders it.
//!
//! An enum value in memory is a shared [`EnumLabel`] — the label and its sort key — taken from the
//! type's [`EnumType`] label table, so decoding a stored value allocates nothing. Equality, hashing
//! and ordering use the sort key alone; rendering uses the label (enum.md §3).

use std::collections::HashMap;
use std::sync::Arc;

use crate::error::{EngineError, Result};
use crate::sqlstate::SqlState;

/// The longest label, in UTF-8 bytes (PostgreSQL's `NAMEDATALEN − 1`, enum.md §1).
pub(crate) const MAX_LABEL_BYTES: usize = 63;
/// The longest sort key, in bytes (enum.md §3).
pub(crate) const MAX_SORT_KEY: usize = 255;

/// One label of an enum type: its text and its immutable sort key.
#[derive(Debug, PartialEq, Eq)]
pub struct EnumLabel {
    /// Label text.
    pub label: String,
    /// Binary ordering key for this label.
    pub sort_key: Vec<u8>,
}

/// An enum type's definition: its name and its labels in ascending sort-key order (= the
/// declaration order). Immutable: `ALTER TYPE … ADD VALUE` builds a new one ([`EnumType::with_label`]).
#[derive(Debug)]
pub struct EnumType {
    pub name: String,
    labels: Vec<Arc<EnumLabel>>,
    /// Label text → index into `labels` (a lookup only; never iterated).
    by_label: HashMap<String, usize>,
}

impl PartialEq for EnumType {
    fn eq(&self, other: &Self) -> bool {
        std::ptr::eq(self, other) || (self.name == other.name && self.labels == other.labels)
    }
}
impl Eq for EnumType {}

impl EnumType {
    /// Build a type from labels already in ascending sort-key order. The caller has validated them
    /// (a fresh `CREATE TYPE`, an `ADD VALUE`, or a decoded catalog entry).
    pub(crate) fn from_sorted(name: String, labels: Vec<EnumLabel>) -> EnumType {
        EnumType::from_entries(name, labels.into_iter().map(Arc::new).collect())
    }

    fn from_entries(name: String, labels: Vec<Arc<EnumLabel>>) -> EnumType {
        let by_label = labels
            .iter()
            .enumerate()
            .map(|(i, l)| (l.label.clone(), i))
            .collect();
        EnumType {
            name,
            labels,
            by_label,
        }
    }

    /// `CREATE TYPE name AS ENUM (labels…)`: `k₀ = [0x80]`, `kᵢ₊₁ = after(kᵢ)` (enum.md §3). The
    /// caller has checked each label's length and uniqueness.
    pub(crate) fn create(name: String, labels: &[String]) -> EnumType {
        let mut out = Vec::with_capacity(labels.len());
        let mut prev: Option<Vec<u8>> = None;
        for l in labels {
            let key = key_between(prev.as_deref(), None);
            prev = Some(key.clone());
            out.push(EnumLabel {
                label: l.clone(),
                sort_key: key,
            });
        }
        EnumType::from_sorted(name, out)
    }

    /// The labels in declaration (sort-key) order.
    pub fn labels(&self) -> &[Arc<EnumLabel>] {
        &self.labels
    }

    /// The entry for a label text, if the type has it.
    pub fn by_label(&self, label: &str) -> Option<&Arc<EnumLabel>> {
        self.by_label.get(label).map(|&i| &self.labels[i])
    }

    /// The position of a label text in declaration order, if the type has it.
    pub(crate) fn position(&self, label: &str) -> Option<usize> {
        self.by_label.get(label).copied()
    }

    /// The entry whose sort key is `key`, if any (a binary search: the labels are key-ordered).
    pub fn by_key(&self, key: &[u8]) -> Option<&Arc<EnumLabel>> {
        self.labels
            .binary_search_by(|l| l.sort_key.as_slice().cmp(key))
            .ok()
            .map(|i| &self.labels[i])
    }

    /// `enum_in`: the entry for an exact label, else `22P02`.
    pub(crate) fn parse(&self, text: &str) -> Result<Arc<EnumLabel>> {
        self.by_label(text).cloned().ok_or_else(|| {
            EngineError::new(
                SqlState::InvalidTextRepresentation,
                format!("invalid input value for enum {}: \"{text}\"", self.name),
            )
        })
    }

    /// A copy of this type with label `new` inserted at index `at` (0 = first), its sort key
    /// `key_between(predecessor, successor)` — `54000` when that key would exceed 255 bytes.
    pub(crate) fn with_label(&self, new: &str, at: usize) -> Result<EnumType> {
        let lo = at
            .checked_sub(1)
            .map(|i| self.labels[i].sort_key.as_slice());
        let hi = self.labels.get(at).map(|l| l.sort_key.as_slice());
        let key = key_between(lo, hi);
        if key.len() > MAX_SORT_KEY {
            return Err(EngineError::new(
                SqlState::ProgramLimitExceeded,
                format!("enum \"{}\" has no room for a new label here", self.name),
            ));
        }
        // The existing entries keep their identities: the new table shares them.
        let mut labels = self.labels.clone();
        labels.insert(
            at,
            Arc::new(EnumLabel {
                label: new.to_string(),
                sort_key: key,
            }),
        );
        Ok(EnumType::from_entries(self.name.clone(), labels))
    }
}

/// Whether `key` is a well-formed sort key (enum.md §3): 1 to 255 bytes, every byte `01 … FF`, the
/// last byte not `01`.
pub(crate) fn valid_sort_key(key: &[u8]) -> bool {
    !key.is_empty()
        && key.len() <= MAX_SORT_KEY
        && key.iter().all(|&b| b != 0)
        && key.last() != Some(&0x01)
}

/// The sort key of a label placed after `lo` and before `hi`, either absent (enum.md §3 — a
/// compatibility pin: every core assigns these exact bytes). The result may exceed 255 bytes; the
/// caller bounds it.
pub(crate) fn key_between(lo: Option<&[u8]>, hi: Option<&[u8]>) -> Vec<u8> {
    match (lo, hi) {
        (None, None) => vec![0x80],
        (Some(lo), None) => after(lo),
        (None, Some(hi)) => before(hi),
        (Some(lo), Some(hi)) => midpoint(lo, hi),
    }
}

fn after(k: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(k.len() + 1);
    let mut i = 0;
    loop {
        if k[i] < 0xFF {
            out.push(k[i] + 1);
            return out;
        }
        out.push(0xFF);
        if i + 1 < k.len() {
            i += 1;
        } else {
            out.push(0x80);
            return out;
        }
    }
}

fn before(k: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(k.len() + 1);
    let mut i = 0;
    loop {
        match k[i] {
            b if b >= 0x03 => {
                out.push(b - 1);
                return out;
            }
            0x02 => {
                out.extend_from_slice(&[0x01, 0x80]);
                return out;
            }
            _ => {
                // 0x01: never a key's last byte, so k[i + 1..] is a valid key.
                out.push(0x01);
                i += 1;
            }
        }
    }
}

fn midpoint(lo: &[u8], hi: &[u8]) -> Vec<u8> {
    let pad = |i: usize| if i < lo.len() { lo[i] } else { 0x01 };
    let mut n = 0;
    while pad(n) == hi[n] {
        n += 1;
    }
    let (a, b) = (pad(n), hi[n]);
    let mut out = hi[..n].to_vec();
    if b - a >= 2 {
        out.push(((a as u16 + b as u16) / 2) as u8);
    } else if hi.len() > n + 1 {
        out.push(hi[n]);
    } else {
        out.push(a);
        if n + 1 < lo.len() {
            out.extend_from_slice(&after(&lo[n + 1..]));
        } else {
            out.push(0x80);
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn create_keys_append() {
        let labels: Vec<String> = (0..130).map(|i| format!("l{i}")).collect();
        let t = EnumType::create("e".into(), &labels);
        assert_eq!(t.labels()[0].sort_key, vec![0x80]);
        assert_eq!(t.labels()[127].sort_key, vec![0xFF]);
        assert_eq!(t.labels()[128].sort_key, vec![0xFF, 0x80]);
        assert_eq!(t.labels()[129].sort_key, vec![0xFF, 0x81]);
    }

    #[test]
    fn repeated_insertion_exhausts_at_255_bytes() {
        let mut t = EnumType::create("e".into(), &["a".to_string(), "b".to_string()]);
        let mut n = 0;
        loop {
            match t.with_label(&format!("x{n}"), 1) {
                Ok(next) => {
                    t = next;
                    n += 1;
                }
                Err(e) => {
                    assert_eq!(e.code(), "54000");
                    break;
                }
            }
        }
        assert!(n > 1000, "{n} insertions");
        for w in t.labels().windows(2) {
            assert!(w[0].sort_key < w[1].sort_key);
            assert!(valid_sort_key(&w[1].sort_key));
        }
    }
}
