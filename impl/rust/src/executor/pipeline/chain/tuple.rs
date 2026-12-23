//! Index typed columns by ordinal. Hash the current slots in place and
//! compare on a hit, copying a text span only when its tuple is admitted.
use super::*;
use std::hash::{Hash, Hasher};

pub(super) enum Key {
    Integer(usize, Vec<Option<i64>>),
    Word(usize, Word, Vec<Option<i64>>),
    Decimal(fixed::Slot, Vec<Option<i128>>),
    Text(usize, Vec<Option<String>>),
}

pub(super) struct TupleIndex {
    positions: RowIndex,
    pub columns: Vec<Key>,
    pub len: usize,
}

impl TupleIndex {
    pub fn bind(
        keys: impl Iterator<Item = usize>,
        text: &[Option<usize>],
        fixed: &fixed::Program,
        word: impl Fn(usize) -> Option<Word>,
    ) -> Self {
        let columns = keys
            .map(|i| {
                if let Some(t) = word(i) {
                    Key::Word(i, t, Vec::new())
                } else if let Some(slot) = text[i] {
                    Key::Text(slot, Vec::new())
                } else if let Some(&Some(slot)) = fixed.columns.get(i) {
                    Key::Decimal(slot, Vec::new())
                } else {
                    Key::Integer(i, Vec::new())
                }
            })
            .collect();
        Self {
            positions: RowIndex::default(),
            columns,
            len: 0,
        }
    }

    pub fn probe(
        &mut self,
        integer: impl Fn(usize) -> Option<i64>,
        text: &[Option<&str>],
        fixed: &fixed::Program,
        pending: &mut i64,
        budget: &mut Budget,
        meter: &Meter,
    ) -> std::result::Result<usize, ()> {
        // The layout and scale of each component are fixed at binding.
        // Option supplies the presence tag, including for empty strings.
        let mut hash = self.positions.hasher();
        let mut payload = 0;
        for key in &self.columns {
            match key {
                Key::Word(c, t, _) => integer(*c).map(|v| t.canonical(v)).hash(&mut hash),
                Key::Integer(c, _) => integer(*c).hash(&mut hash),
                Key::Decimal(slot, _) => {
                    let x = fixed.values[slot.index];
                    x.hash(&mut hash);
                    payload += x.map_or(0, fixed::payload) as i64;
                }
                Key::Text(c, _) => {
                    text[*c].hash(&mut hash);
                    payload += text[*c].map_or(0, str::len) as i64;
                }
            }
        }
        *pending += payload * COSTS.hash_key;
        let hash = hash.finish();
        if let Some(at) = self.positions.find(hash, |at| {
            self.columns.iter().all(|key| match key {
                Key::Word(c, t, vs) => {
                    vs[at].map(|v| t.canonical(v)) == integer(*c).map(|v| t.canonical(v))
                }
                Key::Integer(c, values) => values[at] == integer(*c),
                Key::Decimal(slot, values) => values[at] == fixed.values[slot.index],
                Key::Text(c, values) => values[at].as_deref() == text[*c],
            })
        }) {
            return Ok(at);
        }
        let at = self.len;
        if !budget.groups(meter, at as i64 + 1, payload) {
            return Err(());
        }
        for key in &mut self.columns {
            match key {
                Key::Integer(c, values) | Key::Word(c, _, values) => values.push(integer(*c)),
                Key::Decimal(slot, values) => values.push(fixed.values[slot.index]),
                Key::Text(c, values) => values.push(text[*c].map(str::to_owned)),
            }
        }
        self.positions.insert(hash, at);
        self.len += 1;
        Ok(at)
    }
}
