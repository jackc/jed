//! GIN posting runs (spec/design/gin.md §4.5, `format_version` 93).
//!
//! A GIN entry tree stores each term's posting list as **runs**: one record key holds the term, the
//! run's last (largest) storage key, then the earlier keys as reverse gaps or front-coded bytes,
//! then the tagged length. The records sort by their last storage key, so the run that holds — or
//! would hold — a storage key `k` is the first record at or after `term ‖ k`, and every term's runs
//! are the prefix range `[term, successor(term))` as single entries were. The run layout is part of
//! the byte contract: a from-scratch build packs each posting list greedily, and maintenance edits
//! one run at a time by the rules below, so the same statements produce the same records in every
//! core.

use crate::cost::Meter;
use crate::error::{EngineError, Result};
use crate::pmap::{IndexCursor, IndexEdit, KeyBound};
use crate::storage::TableStore;

/// The longest run key maintenance builds by adding a storage key to a run (gin.md §4.5). A run of
/// one storage key may be longer — a long term or storage key alone.
pub(crate) const GIN_RUN_MAX_BYTES: usize = 64;
const GAPS: u16 = 0x8000;

// A gap can take just one byte. Reserve room for the stored maximum
// and an extra key for an insertion before the run is split.
const MAX_GAPS: usize = GIN_RUN_MAX_BYTES - 8 - 2;
const WORD_SLOTS: usize = MAX_GAPS + 2;
type Words = [[u8; 8]; WORD_SLOTS];

fn corrupt() -> EngineError {
    EngineError::data_corrupted("a GIN posting run is malformed")
}

fn push_varint(out: &mut Vec<u8>, mut v: u64) {
    loop {
        let byte = (v & 0x7F) as u8;
        v >>= 7;
        if v == 0 {
            out.push(byte);
            return;
        }
        out.push(byte | 0x80);
    }
}

// Both front-code lengths fit in one byte under the multi-key run limit.
fn front_entry<'a>(body: &'a [u8], at: &mut usize) -> Result<(usize, &'a [u8])> {
    let [shared, suffix] = *body[*at..].first_chunk::<2>().ok_or_else(corrupt)?;
    if shared >= 128 || (shared == 0 && suffix == 0) {
        return Err(corrupt());
    }
    let start = *at + 2;
    *at = start + usize::from(suffix);
    let tail = body.get(start..*at).ok_or_else(corrupt)?;
    Ok((usize::from(shared), tail))
}

fn read_gap(body: &[u8], at: &mut usize) -> Result<u64> {
    let mut gap = 0;
    for shift in (0..64).step_by(7) {
        let b = *body.get(*at).ok_or_else(corrupt)?;
        *at += 1;
        // A tenth byte can contribute only bit 63. A zero final
        // byte means either a zero gap or an overlong encoding.
        if b == 0 || (shift == 63 && b != 1) {
            return Err(corrupt());
        }
        gap |= u64::from(b & 0x7f) << shift;
        if b < 128 {
            return Ok(gap);
        }
    }
    Err(corrupt())
}

/// A valid body can never be longer than the run limit. Only
/// singletons (untagged, empty body) can exceed the limit.
struct Run<'a> {
    head: &'a [u8],
    body: &'a [u8],
    gaps: bool,
}

impl<'a> Run<'a> {
    fn parse(run: &'a [u8]) -> Result<Self> {
        let (data, trailer) = run.split_last_chunk::<2>().ok_or_else(corrupt)?;
        let tag = u16::from_be_bytes(*trailer);
        let gaps = tag & GAPS != 0;
        let len = usize::from(tag & !GAPS);
        let end = data.len().checked_sub(len).ok_or_else(corrupt)?;
        if end == 0
            || (len != 0 && run.len() > GIN_RUN_MAX_BYTES)
            || (gaps && (len == 0 || end < 8))
        {
            return Err(corrupt());
        }
        let (head, body) = data.split_at(end);
        Ok(Self { head, body, gaps })
    }

    /// Storage always has at least a category, column tag or term byte.
    fn stored(run: &'a [u8]) -> Result<Self> {
        let parsed = Self::parse(run)?;
        let min_head = if parsed.gaps { 9 } else { 2 };
        if parsed.head.len() < min_head {
            return Err(corrupt());
        }
        Ok(parsed)
    }

    fn last(&self, term_len: usize) -> Result<&'a [u8]> {
        let last = self.head.get(term_len..).ok_or_else(corrupt)?;
        if last.is_empty() || (self.gaps && last.len() != 8) {
            return Err(corrupt());
        }
        Ok(last)
    }

    // Fill from the end so the caller can consume the postings in
    // ascending order directly. Leave the first slot free for insertion.
    fn decode_gaps(&self, words: &mut Words) -> Result<usize> {
        let last = self.head.last_chunk::<8>().ok_or_else(corrupt)?;
        let mut start = words.len() - 1;
        words[start] = *last;
        let mut k = u64::from_be_bytes(*last);
        let mut at = 0;
        while at < self.body.len() {
            k = k
                .checked_sub(read_gap(self.body, &mut at)?)
                .ok_or_else(corrupt)?;
            start -= 1;
            words[start] = k.to_be_bytes();
        }
        Ok(start)
    }
}

/// Copy up only the prefix which determines the run's position.
pub(crate) fn separator(run: &[u8]) -> Result<&[u8]> {
    Ok(Run::stored(run)?.head)
}

/// The byte-successor of a prefix: the smallest byte string greater than every extension of `p`
/// (`None` for an all-`0xFF` prefix — an unbounded high end).
fn prefix_successor(p: &[u8]) -> Option<Vec<u8>> {
    let mut s = p.to_vec();
    while let Some(last) = s.pop() {
        if last != 0xFF {
            s.push(last + 1);
            return Some(s);
        }
    }
    None
}

fn shared_prefix(a: &[u8], b: &[u8]) -> usize {
    if let (Ok(a), Ok(b)) = (a.try_into(), b.try_into()) {
        return (u64::from_be_bytes(a) ^ u64::from_be_bytes(b)).leading_zeros() as usize / 8;
    }
    a.iter().zip(b).take_while(|(x, y)| x == y).count()
}

fn word(key: &[u8]) -> u64 {
    u64::from_be_bytes(key.try_into().expect("eight-byte storage key"))
}

/// The codec depends only on the widths of the actual encoded keys.
/// In particular, a mixed run can become a gap run after a removal.
pub(crate) fn encode_run(term: &[u8], keys: &[impl AsRef<[u8]>]) -> Vec<u8> {
    let (last, rest) = keys
        .split_last()
        .expect("a posting run holds a storage key");
    let last = last.as_ref();
    let mut out = Vec::with_capacity(GIN_RUN_MAX_BYTES.max(term.len() + last.len() + 2));
    out.extend_from_slice(term);
    out.extend_from_slice(last);
    let start = out.len();
    let gaps = !rest.is_empty() && last.len() == 8 && rest.iter().all(|k| k.as_ref().len() == 8);
    if gaps {
        let mut prev = word(last);
        for key in rest.iter().rev() {
            let k = word(key.as_ref());
            push_varint(&mut out, prev - k);
            prev = k;
        }
    } else {
        let mut prev = last;
        for key in rest {
            let key = key.as_ref();
            let shared = shared_prefix(prev, key);
            push_varint(&mut out, shared as u64);
            push_varint(&mut out, (key.len() - shared) as u64);
            out.extend_from_slice(&key[shared..]);
            prev = key;
        }
    }
    let len = u16::try_from(out.len() - start).expect("bounded run body");
    out.extend_from_slice(&(len | if gaps { GAPS } else { 0 }).to_be_bytes());
    out
}

/// The ascending storage keys of a run key whose term is `term_len` bytes long. A malformed run is
/// `XX001`.
pub(crate) fn decode_run(term_len: usize, run: &[u8]) -> Result<Vec<Vec<u8>>> {
    let mut keys = Vec::new();
    visit_run(term_len, run, &mut Vec::new(), &mut |key| {
        keys.push(key.to_vec())
    })?;
    Ok(keys)
}

/// Decode the run in ascending order. A probe can compare
/// the borrowed bytes immediately, retaining only matching postings.
pub(crate) fn visit_run(
    term_len: usize,
    run: &[u8],
    key: &mut Vec<u8>,
    visit: &mut dyn FnMut(&[u8]),
) -> Result<()> {
    let run = Run::parse(run)?;
    let last = run.last(term_len)?;
    if run.gaps {
        let mut words = [[0; 8]; WORD_SLOTS];
        let start = run.decode_gaps(&mut words)?;
        for k in &words[start..] {
            visit(k);
        }
        return Ok(());
    }
    let body = run.body;
    let mut all_words = last.len() == 8 && !body.is_empty();
    key.clear();
    let mut at = 0;
    while at < body.len() {
        let (shared, tail) = front_entry(body, &mut at)?;
        let base = if key.is_empty() { last } else { key.as_slice() };
        let rest = base.get(shared..).ok_or_else(corrupt)?;
        if !tail.is_empty() && rest.first() == tail.first() {
            return Err(corrupt());
        }
        if key.is_empty() {
            key.extend_from_slice(&last[..shared]);
        } else {
            // The prefix is identical, so compare suffixes before overwriting.
            if rest >= tail {
                return Err(corrupt());
            }
            key.truncate(shared);
        }
        key.extend_from_slice(tail);
        all_words &= key.len() == 8;
        visit(key);
    }
    if key.as_slice() >= last || all_words {
        return Err(corrupt());
    }
    visit(last);
    Ok(())
}

/// A run key's posting count, read from its tail without the term's length (integrity-check.md
/// §3.2). For gaps, the maximum occupies the eight bytes immediately before the body.
/// For front coding, count the `shared ‖ suffix length ‖ suffix` triples.
/// What needs the term's length is left to [`decode_run`]. A malformed run is `XX001`.
pub(crate) fn run_postings(run: &[u8]) -> Result<u64> {
    let run = Run::stored(run)?;
    if run.gaps {
        let mut words = [[0; 8]; WORD_SLOTS];
        let start = run.decode_gaps(&mut words)?;
        return Ok((words.len() - start) as u64);
    }
    let body = run.body;
    let mut at = 0;
    let mut count = 1u64;
    while at < body.len() {
        front_entry(body, &mut at)?;
        count += 1;
    }
    Ok(count)
}

/// The runs of `term` over ascending, distinct `keys`, packed greedily: a run takes each next key
/// while its key stays within [`GIN_RUN_MAX_BYTES`] (a from-scratch build, gin.md §4.5).
pub(crate) fn pack_runs(term: &[u8], keys: &[Vec<u8>]) -> Vec<Vec<u8>> {
    let mut runs = Vec::new();
    let mut start = 0;
    while start < keys.len() {
        let mut end = start + 1;
        let mut size = RunSize::new();
        while end < keys.len() && size.fits_append(term.len(), &keys[start..end], &keys[end]) {
            end += 1;
        }
        runs.push(encode_run(term, &keys[start..end]));
        start = end;
    }
    runs
}

/// The runs of a run's key list after an edit (gin.md §4.5): one run when it fits, else the first
/// `ceil(n/2)` keys and the rest, each split again the same way until it fits or holds one key.
fn split_runs(term: &[u8], keys: &[impl AsRef<[u8]>], out: &mut Vec<Vec<u8>>) {
    // An insertion can introduce an arbitrarily long singleton. Never
    // build a transient multi-posting body around such a key.
    if keys.len() == 1 || keys.iter().all(|k| k.as_ref().len() <= GIN_RUN_MAX_BYTES) {
        let run = encode_run(term, keys);
        if run.len() <= GIN_RUN_MAX_BYTES || keys.len() == 1 {
            out.push(run);
            return;
        }
    }
    let mid = keys.len().div_ceil(2);
    split_runs(term, &keys[..mid], out);
    split_runs(term, &keys[mid..], out);
}

/// The posting range of `term`: every run key that starts with it.
fn term_bound(term: &[u8]) -> KeyBound {
    KeyBound {
        lo: Some(term.to_vec()),
        lo_inc: true,
        hi: prefix_successor(term),
        hi_inc: false,
    }
}

/// The first run key of `term` at or after `term ‖ key` — the run holding `key` if any holds it.
pub(crate) fn run_at_or_after(
    store: &TableStore,
    term: &[u8],
    key: &[u8],
) -> Result<Option<Vec<u8>>> {
    store.first_key_at_or_after(&[term, key].concat(), term)
}

/// The last run key of `term` before `term ‖ key`.
fn run_before(store: &TableStore, term: &[u8], key: &[u8]) -> Result<Option<Vec<u8>>> {
    let mut bound = term_bound(term);
    bound.hi = Some([term, key].concat());
    let mut found = None;
    store.scan_range_rev(&bound, &mut |k, _| {
        found = Some(k.to_vec());
        Ok(false)
    })?;
    Ok(found)
}

fn replace_run(store: &mut TableStore, old: Vec<u8>, mut runs: Vec<Vec<u8>>) -> Result<()> {
    if runs.len() == 1 && old.len() <= GIN_RUN_MAX_BYTES && runs[0].len() <= GIN_RUN_MAX_BYTES {
        // A single edit within the caller's checkpoint. The leaf checks
        // its extrema and room for growth before changing the slot.
        let edit = IndexEdit {
            old,
            new: runs.pop(),
            slot: usize::MAX,
        };
        return store.edit_index_keys(&mut [edit], None);
    }
    store.remove(&old)?;
    for run in runs {
        store.insert(run, Vec::new())?;
    }
    Ok(())
}

/// Add the posting `(term, key)` (gin.md §4.5). The run at or after `term ‖ key` takes the key (it
/// holds a larger last key), split in halves when it outgrows [`GIN_RUN_MAX_BYTES`]. A key above every
/// run joins the term's last run when that run stays within the limit, else starts a new run.
/// `false` when the posting is already present.
pub(crate) fn gin_insert(store: &mut TableStore, term: &[u8], key: &[u8]) -> Result<bool> {
    if let Some(run) = run_at_or_after(store, term, key)? {
        return insert_into_run(store, term, key, run);
    }
    if let Some(run) = run_before(store, term, key)? {
        let mut keys = decode_run(term.len(), &run)?;
        if RunSize::from_keys(&keys).fits_append(term.len(), &keys, key) {
            keys.push(key.to_vec());
            replace_run(store, run, vec![encode_run(term, &keys)])?;
            return Ok(true);
        }
    }
    store.insert(encode_run(term, &[key]), Vec::new())
}

fn insert_into_run(store: &mut TableStore, term: &[u8], key: &[u8], run: Vec<u8>) -> Result<bool> {
    let mut runs = Vec::new();
    let mut words = [[0; 8]; WORD_SLOTS];
    if let Ok(word) = <[u8; 8]>::try_from(key)
        && let Some(start) = decode_word_run(term.len(), &run, &mut words)?
    {
        let Err(at) = words[start..].binary_search(&word) else {
            return Ok(false);
        };
        words.copy_within(start..start + at, start - 1);
        words[start + at - 1] = word;
        split_runs(term, &words[start - 1..], &mut runs);
    } else {
        let mut keys = decode_run(term.len(), &run)?;
        let Err(at) = keys.binary_search_by(|k| k.as_slice().cmp(key)) else {
            return Ok(false);
        };
        keys.insert(at, key.to_vec());
        split_runs(term, &keys, &mut runs);
    }
    replace_run(store, run, runs)?;
    Ok(true)
}

/// Remove the posting `(term, key)` (gin.md §4.5): its run loses the key, and an emptied run is
/// removed. `false` when the posting is absent.
pub(crate) fn gin_remove(store: &mut TableStore, term: &[u8], key: &[u8]) -> Result<bool> {
    let Some(run) = run_at_or_after(store, term, key)? else {
        return Ok(false);
    };
    let mut runs = Vec::new();
    if !filter_run(term, &run, &mut Vec::new(), &mut runs, |k| k == key)? {
        return Ok(false);
    }
    replace_run(store, run, runs)?;
    Ok(true)
}

// Each front-coded posting has two varints and a nonempty suffix.
const SLOTS: usize = GIN_RUN_MAX_BYTES / 3 + 1;

/// Decode an eight-byte singleton or a gap run into the tail of
/// `keys`. The general decoder handles front coding and mixed widths.
fn decode_word_run(term_len: usize, run: &[u8], keys: &mut Words) -> Result<Option<usize>> {
    let run = Run::parse(run)?;
    let last = run.last(term_len)?;
    if run.gaps || (last.len() == 8 && run.body.is_empty()) {
        Ok(Some(run.decode_gaps(keys)?))
    } else {
        Ok(None)
    }
}

/// Visit every key in order, including the maximum, before replacing a
/// run. The batch path advances its sorted removal list during this walk.
fn filter_run(
    term: &[u8],
    run: &[u8],
    scratch: &mut Vec<u8>,
    runs: &mut Vec<Vec<u8>>,
    mut remove: impl FnMut(&[u8]) -> bool,
) -> Result<bool> {
    debug_assert!(runs.is_empty());
    if run.len() <= GIN_RUN_MAX_BYTES {
        let mut words = [[0; 8]; WORD_SLOTS];
        if let Some(start) = decode_word_run(term.len(), run, &mut words)? {
            let mut kept = 0;
            for i in start..words.len() {
                let key = words[i];
                if !remove(&key) {
                    words[kept] = key;
                    kept += 1;
                }
            }
            if kept == words.len() - start {
                return Ok(false);
            }
            if kept > 0 {
                split_runs(term, &words[..kept], runs);
            }
            return Ok(true);
        }
        // No reconstructed key can exceed the entire run.
        let mut buf = [0; SLOTS * GIN_RUN_MAX_BYTES];
        let mut free = &mut buf[..];
        let mut keys = [&[][..]; SLOTS];
        let mut n = 0;
        let mut found = false;
        visit_run(term.len(), run, scratch, &mut |k| {
            if remove(k) {
                found = true;
            } else {
                let dst = free.split_off_mut(..k.len()).expect("bounded run");
                dst.copy_from_slice(k);
                keys[n] = dst;
                n += 1;
            }
        })?;
        if !found {
            return Ok(false);
        }
        if n > 0 {
            split_runs(term, &keys[..n], runs);
        }
    } else {
        // A long term or key may have a run of its own.
        let mut keys = decode_run(term.len(), run)?;
        let before = keys.len();
        keys.retain(|key| !remove(key));
        if keys.len() == before {
            return Ok(false);
        }
        if !keys.is_empty() {
            split_runs(term, &keys, runs);
        }
    }
    Ok(true)
}

/// One index's prepared statement entries, in row then posting order
/// (gin.md §5.1). The second field is the storage-key suffix length.
type Entry = (Vec<u8>, usize);

pub(crate) const MIN_BATCH: usize = 64;
const WINDOW: usize = 1024;

fn term_of((entry, len): &Entry) -> &[u8] {
    &entry[..entry.len() - len]
}

fn key_of((entry, len): &Entry) -> &[u8] {
    &entry[entry.len() - len..]
}

/// The row-write charge includes these edits. Keep the original entry
/// order below the threshold, including a short final window.
pub(crate) fn gin_remove_batch(
    store: &mut TableStore,
    entries: &mut [Entry],
    meter: &Meter,
) -> Result<()> {
    let mut scratch = Vec::new();
    let mut runs = Vec::new();
    let mut edits = Vec::with_capacity(entries.len().min(WINDOW));
    for window in entries.chunks_mut(WINDOW) {
        meter.checkpoint()?;
        if window.len() < MIN_BATCH {
            for entry in window {
                gin_remove(store, term_of(entry), key_of(entry))?;
            }
            continue;
        }
        window.sort_unstable_by(|a, b| a.0.cmp(&b.0));
        let mut cursor = IndexCursor::default();
        for mut group in window.chunk_by(|a, b| term_of(a) == term_of(b)) {
            let term = term_of(&group[0]);
            while let Some((probe, _)) = group.first() {
                meter.checkpoint()?;
                let Some((run, slot)) = store.seek_index_key(probe, term, &mut cursor)? else {
                    break;
                };
                // Consume all requests through this run's maximum. A
                // missing posting contributes no change to the run.
                let before = group.len();
                let changed = filter_run(term, &run, &mut scratch, &mut runs, |key| {
                    let mut hit = false;
                    while let Some(entry) = group.first() {
                        let request = key_of(entry);
                        let order = match (request.try_into(), key.try_into()) {
                            (Ok(a), Ok(b)) => u64::from_be_bytes(a).cmp(&u64::from_be_bytes(b)),
                            _ => request.cmp(key),
                        };
                        match order {
                            std::cmp::Ordering::Greater => break,
                            std::cmp::Ordering::Equal => hit = true,
                            std::cmp::Ordering::Less => (),
                        }
                        group = &group[1..];
                    }
                    hit
                })?;
                // A valid last key cannot be a proper prefix of the
                // requested key (where the body could fool the seek).
                if group.len() == before {
                    return Err(corrupt());
                }
                if !changed {
                    continue;
                }
                // Every following probe exceeds this run's old maximum,
                // so we can defer shrinking edits across terms (gin.md §5.2).
                if run.len() <= GIN_RUN_MAX_BYTES
                    && runs.len() <= 1
                    && runs.first().is_none_or(|new| new.len() <= run.len())
                {
                    edits.push(IndexEdit {
                        old: run,
                        new: runs.pop(),
                        slot,
                    });
                } else {
                    cursor = IndexCursor::default();
                    store.edit_index_keys(&mut edits, Some(meter))?;
                    edits.clear();
                    meter.checkpoint()?;
                    replace_run(store, run, std::mem::take(&mut runs))?;
                }
            }
        }
        drop(cursor);
        store.edit_index_keys(&mut edits, Some(meter))?;
        edits.clear();
    }
    Ok(())
}

/// Interior inserts retain their normal split order. Once we reach
/// the tail, the rest of this term can only append.
pub(crate) fn gin_insert_batch(
    store: &mut TableStore,
    entries: &mut [Entry],
    meter: &Meter,
) -> Result<bool> {
    for window in entries.chunks_mut(WINDOW) {
        meter.checkpoint()?;
        if window.len() < MIN_BATCH {
            for entry in window {
                if !gin_insert(store, term_of(entry), key_of(entry))? {
                    return Ok(false);
                }
            }
            continue;
        }
        window.sort_unstable_by(|a, b| a.0.cmp(&b.0));
        for mut group in window.chunk_by(|a, b| term_of(a) == term_of(b)) {
            let term = term_of(&group[0]);
            while let Some(entry) = group.first() {
                meter.checkpoint()?;
                let Some(run) = store.first_key_at_or_after(&entry.0, term)? else {
                    if !append_postings(store, term, group, meter)? {
                        return Ok(false);
                    }
                    break;
                };
                if !insert_into_run(store, term, key_of(entry), run)? {
                    return Ok(false);
                }
                group = &group[1..];
            }
        }
    }
    Ok(true)
}

/// A multi-posting run fits only with single-byte front-code lengths.
fn delta_size(prev: &[u8], key: &[u8]) -> usize {
    2 + key.len() - shared_prefix(prev, key)
}

/// Keep the adjacent front-code lengths even while a run uses gaps.
/// Appending one key of another width switches the entire candidate.
struct RunSize {
    adjacent: usize,
    gaps: Option<usize>,
}

impl RunSize {
    fn new() -> Self {
        Self {
            adjacent: 0,
            gaps: Some(0),
        }
    }

    fn from_keys(keys: &[impl AsRef<[u8]>]) -> Self {
        let mut size = Self::new();
        for pair in keys.windows(2) {
            let (a, b) = (pair[0].as_ref(), pair[1].as_ref());
            size.gaps = size.with_gap(a, b);
            size.adjacent += delta_size(a, b);
        }
        size
    }

    fn with_gap(&self, prev: &[u8], key: &[u8]) -> Option<usize> {
        let gaps = self.gaps?;
        if prev.len() != 8 || key.len() != 8 {
            return None;
        }
        let gap = word(key) - word(prev);
        Some(gaps + (64 - gap.leading_zeros() as usize).div_ceil(7))
    }

    fn fits_append(&mut self, term_len: usize, keys: &[impl AsRef<[u8]>], key: &[u8]) -> bool {
        let first = keys[0].as_ref();
        let last = keys[keys.len() - 1].as_ref();
        if first.len() > GIN_RUN_MAX_BYTES || term_len + key.len() + 2 > GIN_RUN_MAX_BYTES {
            return false;
        }
        let gaps = self.with_gap(last, key);
        // The first front-coded key is relative to the candidate
        // maximum. The adjacent pair ending at that maximum is omitted.
        let body = gaps.unwrap_or_else(|| self.adjacent + delta_size(key, first));
        if term_len + key.len() + 2 + body > GIN_RUN_MAX_BYTES {
            return false;
        }
        self.gaps = gaps;
        self.adjacent += delta_size(last, key);
        true
    }
}

/// Greedily fill the current tail, then emit complete runs directly.
/// Only the old tail and at most a run's worth of borrowed keys are live.
fn append_postings(
    store: &mut TableStore,
    term: &[u8],
    mut entries: &[Entry],
    meter: &Meter,
) -> Result<bool> {
    let mut old = run_before(store, term, key_of(&entries[0]))?;
    let existing = match &old {
        Some(run) => decode_run(term.len(), run)?,
        None => Vec::new(),
    };
    let mut keys: Vec<&[u8]> = existing.iter().map(Vec::as_slice).collect();
    let mut size = RunSize::from_keys(&keys);
    while !entries.is_empty() {
        meter.checkpoint()?;
        let start = keys.len();
        for entry in entries {
            let key = key_of(entry);
            if keys.last() == Some(&key) {
                return Ok(false);
            }
            if !keys.is_empty() && !size.fits_append(term.len(), &keys, key) {
                break;
            }
            keys.push(key);
        }
        if keys.len() > start {
            let run = encode_run(term, &keys);
            if let Some(tail) = old.take() {
                replace_run(store, tail, vec![run])?;
            } else if !store.insert(run, Vec::new())? {
                return Ok(false);
            }
            entries = &entries[keys.len() - start..];
        }
        old = None;
        keys.clear();
        size = RunSize::new();
    }
    Ok(true)
}

pub(crate) fn gin_should_batch_update(moves: &[(Vec<Entry>, Vec<Entry>)]) -> bool {
    let (mut removed, mut added) = (0, 0);
    for (old, new) in moves {
        removed += old.len();
        added += new.len();
        if removed >= MIN_BATCH || added >= MIN_BATCH {
            return true;
        }
    }
    false
}

/// UPDATE stores differences per row. Drain them into a reusable
/// window, taking all the removals before the additions (gin.md §5.1).
pub(crate) fn gin_update_batch(
    store: &mut TableStore,
    moves: &mut [(Vec<Entry>, Vec<Entry>)],
    meter: &Meter,
) -> Result<bool> {
    let mut window = Vec::with_capacity(WINDOW);
    for adding in [false, true] {
        let mut entries = moves
            .iter_mut()
            .flat_map(|(old, new)| std::mem::take(if adding { new } else { old }));
        loop {
            window.extend(entries.by_ref().take(WINDOW));
            if window.is_empty() {
                break;
            }
            if adding {
                if !gin_insert_batch(store, &mut window, meter)? {
                    return Ok(false);
                }
            } else {
                gin_remove_batch(store, &mut window, meter)?;
            }
            window.clear();
        }
    }
    Ok(true)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn incremental_lengths_match_reencoding_across_width_changes() {
        let keys: Vec<_> = (0..130u64)
            .map(|i| {
                let mut bytes = (10 * i).to_be_bytes().to_vec();
                if i % 64 == 57 {
                    bytes.push(0);
                }
                bytes
            })
            .collect();
        for start in 0..keys.len() {
            let mut size = RunSize::new();
            for end in start + 1..keys.len() {
                let run = encode_run(&[], &keys[start..=end]);
                let fits = size.fits_append(0, &keys[start..end], &keys[end]);
                assert_eq!(fits, run.len() <= GIN_RUN_MAX_BYTES);
                if !fits {
                    break;
                }
                assert_eq!(decode_run(0, &run).unwrap(), keys[start..=end]);
            }
        }
    }

    #[test]
    fn word_edits_validate_the_tail_and_fall_back_before_consuming_requests() {
        let term = b"t";
        let keys = [0, 1, 256, u64::MAX - 1, u64::MAX].map(u64::to_be_bytes);
        let run = encode_run(term, &keys);
        let mut words = [[0; 8]; WORD_SLOTS];
        let start = decode_word_run(term.len(), &run, &mut words)
            .unwrap()
            .unwrap();
        assert_eq!(&words[start..], &keys);
        let mut out = Vec::new();
        filter_run(term, &run, &mut Vec::new(), &mut out, |key| {
            key == keys[1] || key == keys[4]
        })
        .unwrap();
        assert_eq!(out, [encode_run(term, &[keys[0], keys[2], keys[3]])]);

        // A shorter key after a word requires a fresh general decode.
        let mixed: &[&[u8]] = &[b"aaaaaaaa", b"bb", b"cccccccc"];
        let mut seen = 0;
        let run = encode_run(term, mixed);
        out.clear();
        filter_run(term, &run, &mut Vec::new(), &mut out, |key| {
            assert_eq!(key, mixed[seen]);
            seen += 1;
            seen == 1
        })
        .unwrap();
        assert_eq!(seen, 3);
        assert_eq!(out, [encode_run(term, &mixed[1..])]);

        // A malformed final gap underflows the smallest key. No edit may escape.
        let mut bad = encode_run(term, &[1, 2, 3].map(u64::to_be_bytes));
        let last_suffix = bad.len() - 3;
        bad[last_suffix] = 3;
        out.clear();
        assert!(filter_run(term, &bad, &mut Vec::new(), &mut out, |k| k == keys[1]).is_err());
        assert!(out.is_empty());
    }
}
