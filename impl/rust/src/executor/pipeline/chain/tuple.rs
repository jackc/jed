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
    compact: HashMap<u128, usize>,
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
            compact: HashMap::new(),
            columns,
            len: 0,
        }
    }

    // A fixed shape per index makes this a lossless key. A pair uses
    // both full integer words. Mixed keys have one length byte, up to
    // eleven UTF-8 bytes and two signed 16-bit slots. NULLs, longer
    // spans and wider components always use the general row index.
    fn compact_key(
        &self,
        integer: &impl Fn(usize) -> Option<i64>,
        text: &[Option<&str>],
    ) -> Option<(u128, i64)> {
        use Key::{Integer, Text};
        let (a, b, s) = match self.columns.as_slice() {
            [Integer(a, _), Integer(b, _)] => {
                return Some((
                    (integer(*a)? as u64 as u128) << 64 | integer(*b)? as u64 as u128,
                    0,
                ));
            }
            [Integer(a, _), Text(t, _)] | [Text(t, _), Integer(a, _)] => {
                (integer(*a)?, 0, text[*t]?)
            }
            [Integer(a, _), Integer(b, _), Text(t, _)]
            | [Integer(a, _), Text(t, _), Integer(b, _)]
            | [Text(t, _), Integer(a, _), Integer(b, _)] => (integer(*a)?, integer(*b)?, text[*t]?),
            _ => return None,
        };
        if s.len() > 11 {
            return None;
        }
        let mut buf = [0u8; 16];
        buf[..2].copy_from_slice(&i16::try_from(a).ok()?.to_le_bytes());
        buf[2..4].copy_from_slice(&i16::try_from(b).ok()?.to_le_bytes());
        buf[4] = s.len() as u8;
        buf[5..5 + s.len()].copy_from_slice(s.as_bytes());
        Some((u128::from_le_bytes(buf), s.len() as i64))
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
        if let Some((key, payload)) = self.compact_key(&integer, text) {
            *pending += key_meter::hash_work(payload) * COSTS.hash_key;
            let at = self.len;
            match self.compact.entry(key) {
                Entry::Occupied(o) => return Ok(*o.get()),
                Entry::Vacant(v) => {
                    if !budget.groups(meter, at as i64 + 1, payload) {
                        return Err(());
                    }
                    v.insert(at);
                }
            }
            self.retain(integer, text, fixed);
            return Ok(at);
        }
        // The layout and scale of each component are fixed at binding.
        // Option supplies the presence tag, including for empty strings.
        let mut hash = self.positions.hasher();
        let mut payload = 0;
        let mut work = 0;
        for key in &self.columns {
            let before = payload;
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
            work += crate::executor::key_meter::hash_work(payload - before);
        }
        *pending += work * COSTS.hash_key;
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
        self.positions.insert(hash, at);
        self.retain(integer, text, fixed);
        Ok(at)
    }

    fn retain(
        &mut self,
        integer: impl Fn(usize) -> Option<i64>,
        text: &[Option<&str>],
        fixed: &fixed::Program,
    ) {
        for key in &mut self.columns {
            match key {
                Key::Integer(c, values) | Key::Word(c, _, values) => values.push(integer(*c)),
                Key::Decimal(slot, values) => values.push(fixed.values[slot.index]),
                Key::Text(c, values) => values.push(text[*c].map(str::to_owned)),
            }
        }
        self.len += 1;
    }
}
