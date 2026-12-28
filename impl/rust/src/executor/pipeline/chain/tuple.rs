//! Index typed columns by ordinal. Hash the current slots in place and
//! compare on a hit, copying borrowed spans only when a tuple is admitted.
use super::*;
use std::hash::{Hash, Hasher};

// A typmod can change the stored width. Only the registered class
// determines logical key size, both here and in the output window.
pub(super) struct ByteColumn {
    pub entry: crate::host_type::HostEntry,
    fixed: bool,
    pub variable_payload: bool,
    pub values: Vec<Option<Box<[u8]>>>,
}

impl ByteColumn {
    pub fn payload(&self, value: Option<&[u8]>) -> i64 {
        if self.variable_payload {
            value.map_or(0, |v| v.len() as i64)
        } else {
            0
        }
    }
}

pub(super) enum Key {
    Integer(usize, Vec<Option<i64>>),
    IntegerText(usize, Box<render::IntegerFormat>, Vec<Option<i64>>),
    WordText(usize, Word, Option<String>, Vec<Option<String>>),
    Word(usize, Word, Vec<Option<i64>>),
    Decimal(fixed::Slot, Vec<Option<i128>>),
    Text(usize, Vec<Option<String>>),
    Bytes(usize, ByteColumn),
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
        bytes: &[ByteInput],
        fixed: &fixed::Program,
        word: impl Fn(usize) -> Option<Word>,
        rendered: Vec<(usize, Render)>,
    ) -> Self {
        let mut rendered = rendered.into_iter().peekable();
        let columns = keys
            .map(|i| {
                if let Some((_, render)) = rendered.next_if(|(c, _)| *c == i) {
                    match render {
                        Render::Integer(format) => Key::IntegerText(i, format, Vec::new()),
                        Render::Word(t) => Key::WordText(i, t, None, Vec::new()),
                    }
                } else if let Some(t) = word(i) {
                    Key::Word(i, t, Vec::new())
                } else if let Some(slot) = text[i] {
                    Key::Text(slot, Vec::new())
                } else if let Some((slot, input)) =
                    bytes.iter().enumerate().find(|(_, b)| b.slot == i)
                {
                    Key::Bytes(
                        slot,
                        ByteColumn {
                            entry: input.ty.entry.clone(),
                            fixed: input.ty.bytes_width().is_some(),
                            variable_payload: input.ty.entry.class()
                                == crate::layout_gen::LayoutClass::Varbytes,
                            values: Vec::new(),
                        },
                    )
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
        bytes: &[Option<&[u8]>],
        pending: &mut i64,
    ) -> Option<(u128, i64)> {
        use Key::{Integer, IntegerText, Text};
        let (a, b, s) = match self.columns.as_slice() {
            [IntegerText(c, format, _)] => {
                let x = integer(*c)?;
                return Some((x as u128, format.measure(x, pending)));
            }
            [IntegerText(c, format, _), Integer(d, _)]
            | [Integer(d, _), IntegerText(c, format, _)] => {
                let x = integer(*c)?;
                let y = integer(*d)?;
                return Some((
                    (x as u64 as u128) << 64 | y as u64 as u128,
                    format.measure(x, pending),
                ));
            }
            [Key::Bytes(c, column)] => {
                let body = bytes[*c]?;
                // Only a fixed-width column can use all 16 bytes.
                // Variable-width keys carry an explicit length.
                let mut buf = [0u8; 16];
                if column.fixed && body.len() == 16 {
                    buf.copy_from_slice(body);
                } else if body.len() < 16 {
                    buf[..body.len()].copy_from_slice(body);
                    buf[15] = body.len() as u8;
                } else {
                    return None;
                }
                return Some((u128::from_le_bytes(buf), column.payload(Some(body))));
            }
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
        bytes: &[Option<&[u8]>],
        fixed: &fixed::Program,
        pending: &mut i64,
        budget: &mut Budget,
        meter: &Meter,
    ) -> std::result::Result<usize, ()> {
        if let [Key::Text(c, values)] = self.columns.as_slice()
            && let Some(s) = text[*c]
        {
            let payload = s.len() as i64;
            budget.decoration_payload += payload;
            *pending += key_meter::hash_work(payload) * COSTS.hash_key;
            let hash = match self
                .positions
                .probe_text(s, |at| values[at].as_deref() == Some(s))
            {
                Ok(at) => return Ok(at),
                Err(hash) => hash,
            };
            let at = self.len;
            if !budget.groups(meter, at as i64 + 1, payload) {
                return Err(());
            }
            self.positions.insert(hash, at);
            self.retain(integer, text, bytes, fixed);
            return Ok(at);
        }
        if let Some((key, payload)) = self.compact_key(&integer, text, bytes, pending) {
            budget.decoration_payload += payload;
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
            self.retain(integer, text, bytes, fixed);
            return Ok(at);
        }
        // The layout and scale of each component are fixed at binding.
        // Option supplies the presence tag, including for empty strings.
        let mut hash = self.positions.hasher();
        let mut payload = 0;
        let mut work = 0;
        for key in &mut self.columns {
            let before = payload;
            match key {
                Key::Word(c, t, _) => integer(*c).map(|v| t.canonical(v)).hash(&mut hash),
                Key::Integer(c, _) => integer(*c).hash(&mut hash),
                Key::IntegerText(c, format, _) => {
                    let x = integer(*c);
                    x.hash(&mut hash);
                    payload += x.map_or(0, |n| format.measure(n, pending));
                }
                Key::WordText(c, t, current, _) => {
                    *current = integer(*c).map(|n| t.value(n).render());
                    current.hash(&mut hash);
                    payload += current.as_ref().map_or(0, String::len) as i64;
                }
                Key::Decimal(slot, _) => {
                    let x = fixed.values[slot.index];
                    x.hash(&mut hash);
                    payload += x.map_or(0, fixed::payload) as i64;
                }
                Key::Text(c, _) => {
                    text[*c].hash(&mut hash);
                    payload += text[*c].map_or(0, str::len) as i64;
                }
                Key::Bytes(c, column) => {
                    bytes[*c].hash(&mut hash);
                    payload += column.payload(bytes[*c]);
                }
            }
            work += crate::executor::key_meter::hash_work(payload - before);
        }
        // Only computed text adds payload to the fixed-width reader.
        // The mixed reader measures its own source and output columns.
        budget.decoration_payload += payload;
        *pending += work * COSTS.hash_key;
        let hash = hash.finish();
        if let Some(at) = self.positions.find(hash, |at| {
            self.columns.iter().all(|key| match key {
                Key::Word(c, t, vs) => {
                    vs[at].map(|v| t.canonical(v)) == integer(*c).map(|v| t.canonical(v))
                }
                Key::Integer(c, values) | Key::IntegerText(c, _, values) => {
                    values[at] == integer(*c)
                }
                Key::WordText(_, _, current, values) => &values[at] == current,
                Key::Decimal(slot, values) => values[at] == fixed.values[slot.index],
                Key::Text(c, values) => values[at].as_deref() == text[*c],
                Key::Bytes(c, column) => column.values[at].as_deref() == bytes[*c],
            })
        }) {
            return Ok(at);
        }
        let at = self.len;
        if !budget.groups(meter, at as i64 + 1, payload) {
            return Err(());
        }
        self.positions.insert(hash, at);
        self.retain(integer, text, bytes, fixed);
        Ok(at)
    }

    fn retain(
        &mut self,
        integer: impl Fn(usize) -> Option<i64>,
        text: &[Option<&str>],
        bytes: &[Option<&[u8]>],
        fixed: &fixed::Program,
    ) {
        for key in &mut self.columns {
            match key {
                Key::Integer(c, values)
                | Key::IntegerText(c, _, values)
                | Key::Word(c, _, values) => values.push(integer(*c)),
                Key::WordText(_, _, current, values) => values.push(current.take()),
                Key::Decimal(slot, values) => values.push(fixed.values[slot.index]),
                Key::Text(c, values) => values.push(text[*c].map(str::to_owned)),
                Key::Bytes(c, column) => column.values.push(bytes[*c].map(Box::from)),
            }
        }
        self.len += 1;
    }
}
