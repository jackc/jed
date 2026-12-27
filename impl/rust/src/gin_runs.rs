//! GIN posting runs (spec/design/gin.md §4.5, `format_version` 47).
//!
//! A GIN entry tree stores each term's posting list as **runs**: one record key holds the term, the
//! run's last (largest) storage key, then the run's earlier storage keys front-coded, then the coded
//! length. The record keys of one term sort by their last storage key, so the run that holds — or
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

fn corrupt() -> EngineError {
    EngineError::data_corrupted("a GIN posting run is malformed")
}

fn push_varint(out: &mut Vec<u8>, mut v: usize) {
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

fn read_varint(bytes: &[u8], at: &mut usize) -> Result<usize> {
    let mut v = 0usize;
    for shift in (0..).step_by(7).take(3) {
        let byte = *bytes.get(*at).ok_or_else(corrupt)?;
        *at += 1;
        v |= usize::from(byte & 0x7F) << shift;
        if byte & 0x80 == 0 {
            return Ok(v);
        }
    }
    Err(corrupt())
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

/// The run key of `term` over the ascending, distinct storage keys `keys` (non-empty):
/// `term ‖ last ‖ body ‖ u16 BE len(body)`, where the body front-codes every key but the last, in
/// ascending order, each as `varint(shared) ‖ varint(suffix length) ‖ suffix` against the previous
/// key (the first against the last).
pub(crate) fn encode_run(term: &[u8], keys: &[impl AsRef<[u8]>]) -> Vec<u8> {
    let (last, rest) = keys
        .split_last()
        .expect("a posting run holds a storage key");
    let last = last.as_ref();
    let mut out = Vec::with_capacity(GIN_RUN_MAX_BYTES.max(term.len() + last.len() + 2));
    out.extend_from_slice(term);
    out.extend_from_slice(last);
    let start = out.len();
    let mut prev = last;
    for key in rest {
        let key = key.as_ref();
        let shared = shared_prefix(prev, key);
        push_varint(&mut out, shared);
        push_varint(&mut out, key.len() - shared);
        out.extend_from_slice(&key[shared..]);
        prev = key;
    }
    out.extend_from_slice(
        &u16::try_from(out.len() - start)
            .expect("a run body fits u16 (runs grow only to GIN_RUN_MAX_BYTES)")
            .to_be_bytes(),
    );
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

/// Decode front-coded keys into one reusable buffer. A probe can compare
/// the borrowed bytes immediately, retaining only matching postings.
pub(crate) fn visit_run(
    term_len: usize,
    run: &[u8],
    key: &mut Vec<u8>,
    visit: &mut dyn FnMut(&[u8]),
) -> Result<()> {
    let n = run.len();
    if n < term_len + 3 {
        return Err(corrupt());
    }
    let body_len = usize::from(u16::from_be_bytes([run[n - 2], run[n - 1]]));
    let body_end = n - 2;
    let last_end = body_end.checked_sub(body_len).ok_or_else(corrupt)?;
    if last_end <= term_len {
        return Err(corrupt());
    }
    let last = &run[term_len..last_end];
    let body = &run[last_end..body_end];
    key.clear();
    let mut at = 0;
    while at < body.len() {
        let shared = read_varint(body, &mut at)?;
        let suffix = read_varint(body, &mut at)?;
        if at + suffix > body.len() || shared + suffix == 0 {
            return Err(corrupt());
        }
        let tail = &body[at..at + suffix];
        if key.is_empty() {
            key.extend_from_slice(last.get(..shared).ok_or_else(corrupt)?);
        } else {
            // The prefix is identical, so compare suffixes before overwriting.
            if key.get(shared..).ok_or_else(corrupt)? >= tail {
                return Err(corrupt());
            }
            key.truncate(shared);
        }
        key.extend_from_slice(tail);
        at += suffix;
        visit(key);
    }
    if key.as_slice() >= last {
        return Err(corrupt());
    }
    visit(last);
    Ok(())
}

/// A run key's posting count, read from its tail without the term's length (integrity-check.md
/// §3.2): the body (its length in the last two bytes, after at least a term byte and a `last` byte)
/// parses exactly as `varint(shared) ‖ varint(suffix length) ‖ suffix` triples, each with
/// `shared + suffix length > 0` and the suffix within the body. The count is one plus the triples.
/// What needs the term's length is left to [`decode_run`]. A malformed run is `XX001`.
pub(crate) fn run_postings(run: &[u8]) -> Result<u64> {
    let n = run.len();
    if n < 4 {
        return Err(corrupt());
    }
    let body_len = usize::from(u16::from_be_bytes([run[n - 2], run[n - 1]]));
    let body_end = n - 2;
    if body_end < body_len + 2 {
        return Err(corrupt());
    }
    let body = &run[body_end - body_len..body_end];
    let mut at = 0;
    let mut count = 1u64;
    while at < body.len() {
        let shared = read_varint(body, &mut at)?;
        let suffix = read_varint(body, &mut at)?;
        if at + suffix > body.len() || shared + suffix == 0 {
            return Err(corrupt());
        }
        at += suffix;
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
        let mut deltas = 0;
        while end < keys.len()
            && fits_append(term.len(), &keys[start..end], &keys[end], &mut deltas)
        {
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
    let run = encode_run(term, keys);
    if run.len() <= GIN_RUN_MAX_BYTES || keys.len() == 1 {
        out.push(run);
        return;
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
        keys.push(key.to_vec());
        let grown = encode_run(term, &keys);
        if grown.len() <= GIN_RUN_MAX_BYTES {
            replace_run(store, run, vec![grown])?;
            return Ok(true);
        }
    }
    store.insert(encode_run(term, &[key]), Vec::new())
}

fn insert_into_run(store: &mut TableStore, term: &[u8], key: &[u8], run: Vec<u8>) -> Result<bool> {
    let mut runs = Vec::new();
    let mut words = [[0; 8]; SLOTS];
    if let Ok(word) = <[u8; 8]>::try_from(key)
        && let Some(n) = decode_word_run(term.len(), &run, &mut words)
    {
        let Err(at) = words[..n].binary_search(&word) else {
            return Ok(false);
        };
        // An eight-byte maximum leaves room for an extra scratch slot.
        words.copy_within(at..n, at + 1);
        words[at] = word;
        split_runs(term, &words[..=n], &mut runs);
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

/// Decode a compact run of eight-byte keys (of any type). Check all
/// framing and ordering before consuming a removal. Mixed widths and
/// unusual encodings go through the full validating decoder.
fn decode_word_run(term_len: usize, run: &[u8], keys: &mut [[u8; 8]; SLOTS]) -> Option<usize> {
    if run.len() > GIN_RUN_MAX_BYTES {
        return None;
    }
    let (data, trailer) = run.split_last_chunk::<2>()?;
    let (last, body) = data.get(term_len..)?.split_first_chunk::<8>()?;
    if usize::from(u16::from_be_bytes(*trailer)) != body.len() {
        return None;
    }
    let maximum = u64::from_be_bytes(*last);
    let mut prev = maximum;
    let mut at = term_len + 8;
    let mut n = 0;
    while at < data.len() {
        let shared = usize::from(data[at]);
        let suffix = usize::from(*data.get(at + 1)?);
        if shared + suffix != 8 || suffix == 0 {
            return None;
        }
        at += 2 + suffix;
        // Read a word ending at the suffix. The full maximum ahead of
        // the body guarantees room for that read even at the first key.
        let word = u64::from_be_bytes(data.get(at - 8..at)?.try_into().ok()?);
        let mask = u64::MAX >> (8 * shared);
        let next = (prev & !mask) | (word & mask);
        if n > 0 && next <= prev {
            return None;
        }
        keys[n] = next.to_be_bytes();
        n += 1;
        prev = next;
    }
    if n > 0 && prev >= maximum {
        return None;
    }
    keys[n] = *last;
    Some(n + 1)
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
        let mut words = [[0; 8]; SLOTS];
        if let Some(n) = decode_word_run(term.len(), run, &mut words) {
            let mut kept = 0;
            for i in 0..n {
                let key = words[i];
                if !remove(&key) {
                    words[kept] = key;
                    kept += 1;
                }
            }
            if kept == n {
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

/// The candidate is stored in full, then the first key relative to
/// it and all adjacent deltas already in the run. Extend the running
/// sum only on success (gin.md §5.1).
fn fits_append(term_len: usize, keys: &[impl AsRef<[u8]>], key: &[u8], deltas: &mut usize) -> bool {
    let first = keys[0].as_ref();
    if first.len() > GIN_RUN_MAX_BYTES
        || term_len + key.len() + 2 + *deltas + delta_size(key, first) > GIN_RUN_MAX_BYTES
    {
        return false;
    }
    *deltas += delta_size(keys[keys.len() - 1].as_ref(), key);
    true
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
    let mut deltas = keys.windows(2).map(|p| delta_size(p[0], p[1])).sum();
    while !entries.is_empty() {
        meter.checkpoint()?;
        let start = keys.len();
        for entry in entries {
            let key = key_of(entry);
            if keys.last() == Some(&key) {
                return Ok(false);
            }
            if !keys.is_empty() && !fits_append(term.len(), &keys, key, &mut deltas) {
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
        deltas = 0;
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
    fn word_edits_validate_the_tail_and_fall_back_before_consuming_requests() {
        let term = b"t";
        let keys = [0, 1, 256, u64::MAX - 1, u64::MAX].map(u64::to_be_bytes);
        let run = encode_run(term, &keys);
        let mut words = [[0; 8]; SLOTS];
        assert_eq!(
            decode_word_run(term.len(), &run, &mut words),
            Some(keys.len())
        );
        assert_eq!(&words[..keys.len()], &keys);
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

        // A duplicate maximum follows a valid match. No edit may escape.
        let mut bad = encode_run(term, &[1, 2, 3].map(u64::to_be_bytes));
        let last_suffix = bad.len() - 3;
        bad[last_suffix] = 3;
        out.clear();
        assert!(filter_run(term, &bad, &mut Vec::new(), &mut out, |k| k == keys[1]).is_err());
        assert!(out.is_empty());
    }
}
