//! The pinned LZ4-block codec (spec/fileformat/lz4.md) — hand-rolled, deterministic, and
//! byte-identical across every core (a library is inadmissible: encoders diverge — CLAUDE.md §14;
//! spec/design/large-values.md §6). The encoder's free parameters are FIXED by lz4.md §2 (greedy
//! match search, step 1, a 4096-entry single-candidate hash table, no backward extension); the
//! output is pinned by `spec/fileformat/lz4_vectors.toml` and the `compressed_table.jed` golden.
//! The decoder (lz4.md §3) is total and safe: every read is bounds-checked, the output never grows
//! past the expected length, and malformed input is a structured `data_corrupted` (CLAUDE.md §13).

use crate::error::{EngineError, Result, SqlState};

const MIN_MATCH: usize = 4;
const MAX_OFFSET: usize = 65_535;
/// No match may start after `len - MFLIMIT` (the block format's end constraint).
const MFLIMIT: usize = 12;
/// No match may extend past `len - LAST_LITERALS`.
const LAST_LITERALS: usize = 5;
const HASH_LOG: u32 = 12;
const HASH_MUL: u32 = 2_654_435_761;

fn le32(src: &[u8], p: usize) -> u32 {
    u32::from_le_bytes(src[p..p + 4].try_into().unwrap())
}

fn hash(v: u32) -> usize {
    (v.wrapping_mul(HASH_MUL) >> (32 - HASH_LOG)) as usize
}

/// Length-extension bytes for a token nibble that hit 15: `255`* then the remainder (lz4.md §1).
fn emit_length(out: &mut Vec<u8>, mut n: usize) {
    while n >= 255 {
        out.push(255);
        n -= 255;
    }
    out.push(n as u8);
}

fn emit_sequence(out: &mut Vec<u8>, literals: &[u8], offset: usize, mlen: usize) {
    let lit = literals.len();
    let ml = mlen - MIN_MATCH;
    out.push(((lit.min(15) as u8) << 4) | ml.min(15) as u8);
    if lit >= 15 {
        emit_length(out, lit - 15);
    }
    out.extend_from_slice(literals);
    // The u16 offset is LITTLE-endian — the one deliberate exception to the big-endian house
    // rule, so the blob stays readable by any conformant LZ4 decoder (lz4.md §1).
    out.extend_from_slice(&(offset as u16).to_le_bytes());
    if ml >= 15 {
        emit_length(out, ml - 15);
    }
}

fn emit_last_literals(out: &mut Vec<u8>, literals: &[u8]) {
    let lit = literals.len();
    out.push((lit.min(15) as u8) << 4);
    if lit >= 15 {
        emit_length(out, lit - 15);
    }
    out.extend_from_slice(literals);
}

/// The pinned encoder (lz4.md §2): one input → one output, in every core.
pub fn compress(src: &[u8]) -> Vec<u8> {
    let mut out = Vec::new();
    let mut table = vec![-1i64; 1 << HASH_LOG];
    let mut anchor = 0usize;
    let mut p = 0usize;
    // `limit` = the last legal match start (may be "negative": empty range when src is short).
    let limit = src.len() as i64 - MFLIMIT as i64;
    while (p as i64) <= limit {
        let h = hash(le32(src, p));
        let cand = table[h];
        table[h] = p as i64; // store AFTER reading the candidate
        if cand >= 0 && p - cand as usize <= MAX_OFFSET && le32(src, cand as usize) == le32(src, p)
        {
            let cand = cand as usize;
            let maxend = src.len() - LAST_LITERALS;
            let mut mlen = MIN_MATCH;
            while p + mlen < maxend && src[cand + mlen] == src[p + mlen] {
                mlen += 1;
            }
            emit_sequence(&mut out, &src[anchor..p], p - cand, mlen);
            p += mlen; // positions inside the match are NOT hashed
            anchor = p;
        } else {
            p += 1; // step is always 1 (no acceleration)
        }
    }
    emit_last_literals(&mut out, &src[anchor..]);
    out
}

fn corrupt(msg: &str) -> EngineError {
    EngineError::new(SqlState::DataCorrupted, msg)
}

/// The decoder (lz4.md §3): decode `comp` to exactly `raw_len` bytes or fail `data_corrupted`.
pub fn decompress(comp: &[u8], raw_len: usize) -> Result<Vec<u8>> {
    decode_block(comp, raw_len, |_| {})
}

/// An overlapping match repeats the preceding `period` bytes. Only the
/// decoder constructs these, after checking the prefix and output bounds.
struct Repetition {
    start: usize,
    period: usize,
    len: usize,
}

impl Repetition {
    fn character_count(&self, decoded: &[u8]) -> Option<usize> {
        // Both the match and its source must begin at scalar boundaries.
        // Include the source period once in addition to every whole copy.
        let prefix = std::str::from_utf8(&decoded[..self.start]).ok()?;
        let (before, period) = prefix.split_at_checked(self.start - self.period)?;
        let copies = self.len / self.period;
        // A partial period can end in the middle of a scalar. Validate
        // it together with the remaining output, including the final literals.
        let tail = std::str::from_utf8(&decoded[self.start + copies * self.period..]).ok()?;
        Some(before.chars().count() + period.chars().count() * (1 + copies) + tail.chars().count())
    }
}

/// Count Unicode scalars in a non-ASCII block (lz4.md §3). Retain one
/// long run to bound the bookkeeping regardless of the number of tokens.
pub(crate) fn decoded_char_count(comp: &[u8], raw_len: usize) -> Result<usize> {
    let mut longest: Option<Repetition> = None;
    let bytes = decode_block(comp, raw_len, |run| {
        if run.len >= 64 && longest.as_ref().is_none_or(|best| run.len > best.len) {
            longest = Some(run);
        }
    })?;
    if let Some(count) = longest.and_then(|run| run.character_count(&bytes)) {
        return Ok(count);
    }
    // An LZ4 match can start inside a multibyte character in valid text.
    let text = std::str::from_utf8(&bytes).map_err(|_| corrupt("non-UTF-8 text value"))?;
    Ok(text.chars().count())
}

// The ordinary decoder's empty observer compiles away. Short fixed-width
// copies in short_run cannot overlap, so only the general path reports runs.
fn decode_block(
    comp: &[u8],
    raw_len: usize,
    mut on_repeat: impl FnMut(Repetition),
) -> Result<Vec<u8>> {
    // A match extension adds at most 255 bytes. Reject an impossible
    // length before using it to size even a bounded window.
    let bound = comp.len().saturating_mul(255).saturating_add(16);
    if raw_len > bound || raw_len > isize::MAX as usize {
        return Err(corrupt("decompressed length mismatch"));
    }
    let mut out = Vec::new();
    let mut i = 0usize;
    let n = comp.len();
    loop {
        if i >= n {
            return Err(corrupt("truncated compressed block"));
        }
        if n - i >= 4 && raw_len - out.len() >= 8 && comp[i] <= 4 {
            i = short_run(comp, i, &mut out, raw_len);
        }
        let token = comp[i];
        let mut lit = (token >> 4) as usize;
        let code = (token & 0x0f) as usize;
        i += 1;
        if lit == 15 {
            loop {
                if i >= n {
                    return Err(corrupt("truncated compressed block"));
                }
                let b = comp[i];
                i += 1;
                lit = lit.saturating_add(b as usize);
                if b != 255 {
                    break;
                }
            }
        }
        if lit > n - i {
            return Err(corrupt("truncated compressed block"));
        }
        if lit > raw_len - out.len() {
            return Err(corrupt("decompressed length overflow"));
        }
        let literals = &comp[i..i + lit];
        i += lit;
        if i == n {
            out.extend_from_slice(literals);
            break;
        }
        if i + 2 > n {
            return Err(corrupt("truncated compressed block"));
        }
        let offset = u16::from_le_bytes([comp[i], comp[i + 1]]) as usize;
        i += 2;
        if offset == 0 || offset > out.len() + lit {
            return Err(corrupt("invalid match offset"));
        }
        let mut ml = code;
        if ml == 15 {
            loop {
                if i >= n {
                    return Err(corrupt("truncated compressed block"));
                }
                let b = comp[i];
                i += 1;
                ml = ml.saturating_add(b as usize);
                if b != 255 {
                    break;
                }
            }
        }
        ml = ml.saturating_add(MIN_MATCH);
        if ml > raw_len - out.len() - lit {
            return Err(corrupt("decompressed length overflow"));
        }
        // Once a long run is validated, leave bounded space for the
        // tail too. Exact match capacity can force the last literals to
        // reallocate the entire value.
        if lit + ml > out.capacity() - out.len() {
            let tail = raw_len - out.len() - lit - ml;
            out.reserve(lit + ml + tail.min(crate::format::DECODE_PREALLOC_CAP));
        }
        out.extend_from_slice(literals);
        if ml > offset {
            on_repeat(Repetition {
                start: out.len(),
                period: offset,
                len: ml,
            });
        }
        if offset == 1 {
            out.resize(out.len() + ml, out[out.len() - 1]);
            continue;
        }
        // An overlapping match (offset < length) replicates the run byte by byte ascending (lz4.md
        // §3), which is the bytes from `from` repeated with period `offset`. Copying everything
        // already written from `from` keeps that distance a whole number of periods, so each block
        // copy continues the run exactly; a non-overlapping match is one copy.
        let from = out.len() - offset;
        let mut remaining = ml;
        while remaining > 0 {
            let chunk = remaining.min(out.len() - from);
            out.extend_from_within(from..from + chunk);
            remaining -= chunk;
        }
    }
    if out.len() != raw_len {
        return Err(corrupt("decompressed length mismatch"));
    }
    Ok(out)
}

/// Copy a run of short sequences into a bounded initialized window.
/// Only out[..pos] is history. Leave the next token (including any
/// overlap, extension or final sequence) for the ordinary decoder.
#[inline]
fn short_run(comp: &[u8], mut i: usize, out: &mut Vec<u8>, raw_len: usize) -> usize {
    let mut pos = out.len();
    // Avoid initializing a window for every token in a run of close
    // matches. The caller has checked that the full offset is present.
    let first = u16::from_le_bytes([comp[i + 1], comp[i + 2]]) as usize;
    if first < 8 || first > pos {
        return i;
    }
    out.resize(raw_len.min(pos + 512), 0);
    loop {
        // The three-byte sequence has no literals. Require a following
        // token and validate each distance against its own prefix.
        while i + 4 <= comp.len() && pos + 8 <= out.len() {
            let code = comp[i];
            let d = u16::from_le_bytes([comp[i + 1], comp[i + 2]]) as usize;
            if (code > 4) | (d < 8) | (d > pos) {
                break;
            }
            let from = pos - d;
            out.copy_within(from..from + 8, pos);
            pos += MIN_MATCH + code as usize;
            i += 3;
        }
        // Up to 14 literals and an 18-byte match. The fixed-width
        // copies may touch extra space but never advance past the match.
        if comp.len() - i < 18 || out.len() - pos < 32 {
            break;
        }
        let lit = (comp[i] >> 4) as usize;
        let code = (comp[i] & 15) as usize;
        if lit == 15 || code == 15 {
            break;
        }
        let d = u16::from_le_bytes([comp[i + 1 + lit], comp[i + 2 + lit]]) as usize;
        let start = pos + lit;
        if d < 18 || d > start {
            break;
        }
        out[pos..pos + 16].copy_from_slice(&comp[i + 1..i + 17]);
        let from = start - d;
        out.copy_within(from..from + 18, start);
        pos = start + MIN_MATCH + code;
        i += lit + 3;
    }
    out.truncate(pos);
    i
}

/// Whether `comp` is a valid block that decodes ([`decompress`]) to exactly `expected` — checked
/// against `expected` in place, without building the output. A literal run must equal the bytes it
/// covers, and a match of length `ml` at offset `d` must leave `expected[p..p + ml]` equal to
/// `expected[p - d..p - d + ml]`: the decoder's overlapping copy repeats the run with period `d`,
/// which is exactly that slice equality. By induction over the sequences, a block passing every
/// check decodes to `expected`, and any other block fails one (or a bound) — the exact test the
/// compression memo verifies a hit with ([`crate::compress_memo`]).
pub fn decodes_to(comp: &[u8], expected: &[u8]) -> bool {
    check_block(comp, expected.len(), Some(expected))
}

/// Every byte copied by a match comes from earlier literals. Prove ASCII
/// by checking those literals and the complete block structure (lz4.md §3).
/// On failure the caller uses normal decompression and UTF-8 validation.
pub(crate) fn decodes_ascii(comp: &[u8], raw_len: usize) -> bool {
    check_block(comp, raw_len, None)
}

/// Specialize the inner match loop for the two callers. The ASCII
/// check never compares a match against a supplied output buffer.
#[inline(always)]
fn check_block(comp: &[u8], raw_len: usize, expected: Option<&[u8]>) -> bool {
    let n = comp.len();
    if raw_len > isize::MAX as usize {
        return false;
    }
    let mut i = 0usize;
    let mut pos = 0usize;
    // A length nibble of 15 continues in `255`* + a final byte (lz4.md §1); `None` when truncated.
    let extend = |i: &mut usize, mut len: usize| -> Option<usize> {
        loop {
            let b = *comp.get(*i)?;
            *i += 1;
            len = len.checked_add(b as usize)?;
            if b != 255 {
                return Some(len);
            }
        }
    };
    loop {
        // A run of short matches with no intervening literals requires
        // only advancing the prefix. Each distance must refer to that
        // token's own history. Leave the final token for the tail check.
        while expected.is_none() && n - i >= 4 && comp[i] < 15 {
            let d = u16::from_le_bytes([comp[i + 1], comp[i + 2]]) as usize;
            let ml = MIN_MATCH + comp[i] as usize;
            if (d == 0) | (d > pos) | (ml > raw_len - pos) {
                return false;
            }
            pos += ml;
            i += 3;
        }
        let Some(&token) = comp.get(i) else {
            return false;
        };
        i += 1;
        let mut lit = (token >> 4) as usize;
        if lit == 15 {
            match extend(&mut i, lit) {
                Some(l) => lit = l,
                None => return false,
            }
        }
        if lit > n - i || lit > raw_len - pos {
            return false;
        }
        let literals = &comp[i..i + lit];
        if match expected {
            Some(bytes) => literals != &bytes[pos..pos + lit],
            None => !literals.is_ascii(),
        } {
            return false;
        }
        i += lit;
        pos += lit;
        if i == n {
            return pos == raw_len; // a literals-only tail ends the block
        }
        if i + 2 > n {
            return false;
        }
        let offset = u16::from_le_bytes([comp[i], comp[i + 1]]) as usize;
        i += 2;
        if offset == 0 || offset > pos {
            return false;
        }
        let mut ml = (token & 0x0F) as usize;
        if ml == 15 {
            match extend(&mut i, ml) {
                Some(l) => ml = l,
                None => return false,
            }
        }
        ml = ml.saturating_add(MIN_MATCH);
        if ml > raw_len - pos
            || expected
                .is_some_and(|bytes| bytes[pos..pos + ml] != bytes[pos - offset..pos - offset + ml])
        {
            return false;
        }
        pos += ml;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn decodes_to_matches_decompress() {
        let cases: Vec<Vec<u8>> = vec![
            Vec::new(),
            b"a".to_vec(),
            vec![b'a'; 32],
            b"abc".repeat(400),
            vec![b'y'; 70_000],
            b"the quick brown fox jumps over the lazy dog ".repeat(60),
            (0..5000u32)
                .flat_map(|i| i.wrapping_mul(2_654_435_761).to_le_bytes())
                .collect(),
        ];
        for src in &cases {
            let comp = compress(src);
            assert!(decodes_to(&comp, src));
            // Any other expected output is refused: one byte changed, one byte more or less.
            if !src.is_empty() {
                let mut flipped = src.clone();
                let mid = flipped.len() / 2;
                flipped[mid] ^= 1;
                assert!(!decodes_to(&comp, &flipped));
                assert!(!decodes_to(&comp, &src[..src.len() - 1]));
            }
            let mut longer = src.clone();
            longer.push(b'z');
            assert!(!decodes_to(&comp, &longer));
            // Truncated or corrupt blocks are refused, never a panic.
            for cut in 0..comp.len() {
                assert!(
                    !decodes_to(&comp[..cut], src) || decompress(&comp[..cut], src.len()).is_ok()
                );
            }
        }
    }

    #[test]
    fn empty_input_is_the_lone_zero_token() {
        assert_eq!(compress(&[]), vec![0x00]);
        assert_eq!(decompress(&[0x00], 0).unwrap(), Vec::<u8>::new());
    }

    #[test]
    fn round_trips() {
        let cases: Vec<Vec<u8>> = vec![
            b"a".to_vec(),
            b"abcdefghijkl".to_vec(),
            vec![b'a'; 13],
            vec![b'a'; 32],
            b"abc".repeat(40),
            vec![b'y'; 1000],
            b"the quick brown fox jumps over the lazy dog ".repeat(6),
        ];
        for src in cases {
            let comp = compress(&src);
            assert_eq!(decompress(&comp, src.len()).unwrap(), src);
        }
    }

    #[test]
    fn short_copy_boundaries() {
        // Construct legal sequences even for alignments that our
        // encoder would turn into a longer match.
        let seed = b"abcdefghijklmnopqrstuv";
        for literal in 0..=15 {
            for offset in [1, 7, 17, 18, 19, 24] {
                for length in [4, 17, 18, 19] {
                    let mut comp = Vec::new();
                    emit_sequence(&mut comp, seed, 22, 4);
                    emit_sequence(&mut comp, &seed[..literal], offset, length);
                    emit_last_literals(&mut comp, &[0xfa; 32]);
                    let mut expected = seed.to_vec();
                    expected.extend_from_slice(&seed[..4]);
                    expected.extend_from_slice(&seed[..literal]);
                    for _ in 0..length {
                        expected.push(expected[expected.len() - offset]);
                    }
                    expected.extend_from_slice(&[0xfa; 32]);
                    assert_eq!(decompress(&comp, expected.len()).unwrap(), expected);
                    assert!(decompress(&comp, expected.len() - 1).is_err());
                }
            }
        }
    }

    #[test]
    fn consecutive_matches_use_only_decoded_history() {
        let seed = b"abcdefgh";
        let mut block = Vec::new();
        emit_sequence(&mut block, seed, 8, 4);
        emit_sequence(&mut block, b"", 8, 4);
        // Sixteen bytes are history, even after a speculative eight-byte write.
        let mut bad = block.clone();
        emit_sequence(&mut bad, b"", 17, 8);
        emit_last_literals(&mut bad, b"");
        assert!(decompress(&bad, 24).is_err());
        assert!(!decodes_ascii(&bad, 24));

        let mut expected = seed.repeat(2);
        while expected.len() <= crate::format::DECODE_PREALLOC_CAP {
            for (d, m) in [(8, 5), (13, 6), (9, 7), (7, 8), (16, 4)] {
                emit_sequence(&mut block, b"", d, m);
                for _ in 0..m {
                    expected.push(expected[expected.len() - d]);
                }
            }
        }
        emit_sequence(&mut block, b"", 8, 8);
        expected.extend_from_within(expected.len() - 8..);
        assert!(decompress(&block, expected.len()).is_err());
        assert!(!decodes_ascii(&block, expected.len()));
        emit_last_literals(&mut block, b"");
        assert_eq!(decompress(&block, expected.len()).unwrap(), expected);
        assert!(decodes_ascii(&block, expected.len()));
    }

    #[test]
    fn ascii_proof_matches_decoding() {
        let mut block = Vec::new();
        // Extended literals, a long overlapping match and a run of short
        // matches. Mutating any byte must preserve agreement with decoding.
        emit_sequence(&mut block, &[b'x'; 283], 1, 561);
        emit_sequence(&mut block, b"", 2, 18);
        emit_sequence(&mut block, b"", 862, 5);
        emit_last_literals(&mut block, b"end");
        let len = 283 + 561 + 18 + 5 + 3;
        let check = |bytes: &[u8], n| {
            assert_eq!(
                decodes_ascii(bytes, n),
                decompress(bytes, n).is_ok_and(|body| body.is_ascii())
            );
        };
        assert!(decodes_ascii(&block, len));
        for n in [0, len - 1, len + 1, usize::MAX] {
            check(&block, n);
        }
        for i in 0..block.len() {
            check(&block[..i], len);
            let saved = block[i];
            for byte in [0, 1, 0x80, 0xff] {
                block[i] = byte;
                check(&block, len);
            }
            block[i] = saved;
        }
        check(&[0], 0);
        check(&[], 0);
        check(&[0x10, 0x7f], 1);
        check(&[0xf0, 0xff], 300);
        check(&[0x1f, b'x', 1, 0, 0xff], 280);
    }

    #[test]
    fn repeated_character_count_checks_boundaries_and_tail() {
        let pattern = "aé東京😀e\u{301}";
        let start = format!("π/{pattern}");
        let expected = format!("{}{}尾", start, pattern.repeat(101));
        for split in 0..pattern.len() {
            // The last incomplete period can straddle a sequence boundary
            // at any byte, including a UTF-8 continuation byte.
            let mut block = Vec::new();
            emit_sequence(
                &mut block,
                start.as_bytes(),
                pattern.len(),
                pattern.len() * 100 + split,
            );
            let tail = [&pattern.as_bytes()[split..], "尾".as_bytes()].concat();
            emit_last_literals(&mut block, &tail);
            assert_eq!(
                decompress(&block, expected.len()).unwrap(),
                expected.as_bytes()
            );
            assert_eq!(
                decoded_char_count(&block, expected.len()).unwrap(),
                expected.chars().count()
            );

            assert!(decoded_char_count(&block, expected.len() - 1).is_err());
            block.pop();
            assert!(decoded_char_count(&block, expected.len()).is_err());
            block.push(0xff);
            assert!(decoded_char_count(&block, expected.len()).is_err());
        }
    }

    #[test]
    fn repeated_character_count_falls_back_for_a_split_prefix() {
        let scalar = "😀".as_bytes();
        for split in 1..scalar.len() {
            let mut block = Vec::new();
            let lit = [scalar, &scalar[..split]].concat();
            emit_sequence(&mut block, &lit, scalar.len(), scalar.len() * 100);
            emit_last_literals(&mut block, &scalar[split..]);
            let raw = scalar.len() * 102;
            assert_eq!(decoded_char_count(&block, raw).unwrap(), 102);
            // A bad prefix cannot be hidden by valid copies and a good tail.
            block[1] = 0xff;
            assert!(decoded_char_count(&block, raw).is_err());
        }
    }

    #[test]
    fn malformed_blocks_are_data_corrupted() {
        // Truncated: a token promising literals that aren't there.
        assert!(decompress(&[0x50], 5).is_err());
        // Zero offset.
        assert!(decompress(&[0x14, b'a', 0x00, 0x00, 0x00], 10).is_err());
        // Offset beyond the decoded prefix.
        assert!(decompress(&[0x14, b'a', 0x05, 0x00, 0x00], 10).is_err());
        // Output would exceed the expected raw length.
        assert!(decompress(&[0x1F, b'a', 0x01, 0x00, 0xFF, 0xFF, 0x00], 4).is_err());
        // Length mismatch: decodes clean but short.
        assert!(decompress(&[0x10, b'a'], 2).is_err());
    }
}
