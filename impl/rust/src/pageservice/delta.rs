//! The owner's validation of an incoming CommitDelta (spec/design/page-service.md §5.6;
//! spec/pageservice/README.md §3.5). It is structural and cheap: it catches client bugs, not malice
//! (page-service.md §13). Every check runs before the page it guards is written, so a rejected delta
//! leaves only unreachable orphans — pages beyond the committed high-water or in the granted free
//! list — and never touches a page any pinned snapshot or the fallback meta can reach.

use std::collections::{HashMap, HashSet};

use crate::error::{EngineError, Result, SqlState};
use crate::format;
use crate::pageservice::codec::{CommitBegin, IndexedPage};

/// The owner state a delta is checked against, fixed at `begin_write`.
#[derive(Clone)]
pub(crate) struct DeltaBase {
    pub(crate) committed_txid: u64,
    pub(crate) page_size: u32,
    /// The committed high-water.
    pub(crate) page_count: u32,
    /// The reusable free pages when the reuse grant passed; `None` otherwise.
    pub(crate) granted: Option<HashSet<u32>>,
    /// The owner's pending set named in a relaxed `write_begun` (README.md §3.5): the delta's
    /// cumulative manifest must list each with this digest, and none of them arrives in
    /// `commit_pages`.
    pub(crate) pending: HashMap<u32, u64>,
    /// The file is the encrypted variant: the inline manifest starts at 96, body pages are
    /// ciphertext checked by their manifest identity alone, and the key block (pages 2–3) is never
    /// written by a delta (spec/fileformat/encrypted.md §6, §14).
    pub(crate) encrypted: bool,
}

impl DeltaBase {
    /// Whether a delta may write `index`: a body page beyond the committed high-water or a granted
    /// free page, below the new page count.
    pub(crate) fn legal(&self, index: u32, new_page_count: u32) -> bool {
        let first = if self.encrypted {
            crate::crypto::FIRST_BODY_PAGE
        } else {
            2
        };
        index >= first
            && index < new_page_count
            && (index >= self.page_count
                || self
                    .granted
                    .as_ref()
                    .is_some_and(|granted| granted.contains(&index)))
    }
}

/// One incoming CommitDelta after `commit_begin` passed: the meta and manifest, and which listed
/// pages have arrived.
pub(crate) struct Delta {
    pub(crate) txid: u64,
    pub(crate) meta: Vec<u8>,
    /// Body pages are ciphertext (encrypted.md §6): checked by their manifest identity alone.
    encrypted: bool,
    /// The new meta's page count and free-list head.
    pub(crate) page_count: u32,
    pub(crate) free_list_head: u32,
    /// Every index the manifest lists, with its CRC-32 identity (manifest-crc32.md §2).
    expected: HashMap<u32, u64>,
    received: HashSet<u32>,
    /// The overflow chain, in chain order; it arrives whole in `commit_begin`.
    pub(crate) manifest: Vec<IndexedPage>,
    /// Every index the commit depends on (listed and manifest pages): the pager's validated set
    /// once the commit is published, so the owner's reload need not re-read them.
    pub(crate) protected: HashSet<u32>,
    /// Every index the delta writes, ascending: the invalidation window's entry. A relaxed delta's
    /// carried pending pages are listed but not written, so they are not in it.
    pub(crate) written: Vec<u32>,
}

fn invalid(reason: impl std::fmt::Display) -> EngineError {
    EngineError::new(
        SqlState::ProtocolViolation,
        format!("invalid commit delta: {reason}"),
    )
}

fn u32_at(b: &[u8], at: usize) -> u32 {
    u32::from_be_bytes(b[at..at + 4].try_into().unwrap())
}

fn u64_at(b: &[u8], at: usize) -> u64 {
    u64::from_be_bytes(b[at..at + 8].try_into().unwrap())
}

/// The running state of listing a manifest's entries.
struct Listing {
    last: u32,
    free_head_seen: bool,
    listed: u32,
    /// The owner's pending pages listed so far.
    carried: usize,
}

impl Listing {
    /// List `count` manifest entries, in the delta's entry width, from `entries` into `delta`.
    fn list(
        &mut self,
        base: &DeltaBase,
        delta: &mut Delta,
        entries: &[u8],
        count: usize,
    ) -> Result<()> {
        let width = format::MANIFEST_ENTRY;
        for entry in entries[..count * width].chunks_exact(width) {
            let index = u32_at(entry, 0);
            let digest = u64::from(u32_at(entry, 4));
            if index <= self.last {
                return Err(invalid("manifest indices are not strictly ascending"));
            }
            if let Some(pending) = base.pending.get(&index) {
                // A page an earlier commit of the batch wrote: listed, never sent again.
                if digest != *pending {
                    return Err(invalid(format!(
                        "pending page {index} is listed with another digest"
                    )));
                }
                self.last = index;
                delta.protected.insert(index);
                self.free_head_seen |= index == delta.free_list_head;
                self.listed += 1;
                self.carried += 1;
                continue;
            }
            if !base.legal(index, delta.page_count) {
                return Err(invalid(format!(
                    "page {index} is neither beyond the high-water nor a granted free page"
                )));
            }
            self.last = index;
            delta.expected.insert(index, digest);
            delta.protected.insert(index);
            self.free_head_seen |= index == delta.free_list_head;
            self.listed += 1;
        }
        Ok(())
    }
}

/// Run the checks before any page is written (README.md §3.5 check A): the meta, then the manifest
/// chain and every listed index.
pub(crate) fn begin_delta(base: &DeltaBase, cb: CommitBegin) -> Result<Delta> {
    if cb.txid != base.committed_txid + 1 {
        return Err(invalid(format!(
            "txid {} does not follow the committed txid {}",
            cb.txid, base.committed_txid
        )));
    }
    if cb.meta.len() != base.page_size as usize {
        return Err(invalid("the meta page has the wrong size"));
    }
    let Some(m) = format::meta_fields(&cb.meta) else {
        return Err(invalid("the meta page does not parse"));
    };
    // The variant is the file's, never the delta's to choose (README.md §3.5): a meta of the other
    // one would be written to its slot as it stands, and the next open would find a file whose newest
    // generation names a layout its pages do not have.
    if m.encrypted != base.encrypted {
        return Err(invalid("the meta page names another file variant"));
    }
    if m.txid != cb.txid {
        return Err(invalid("the meta page names another txid"));
    }
    if m.page_count < base.page_count {
        return Err(invalid("the page count shrinks"));
    }
    if m.dirty_count == 0 {
        return Err(invalid("the manifest lists no page"));
    }
    if cb.manifest_pages.len() != m.manifest_pages as usize {
        return Err(invalid(
            "commit_begin carries the wrong number of manifest pages",
        ));
    }
    let ps = base.page_size as usize;
    let cap = format::Cap::of(base.page_size, base.encrypted);
    let (inline_capacity, overflow_capacity) = format::manifest_capacities(ps, cap);
    let width = format::MANIFEST_ENTRY;
    let inline_at = if base.encrypted { 96 } else { 64 };
    let mut delta = Delta {
        txid: cb.txid,
        meta: cb.meta,
        encrypted: base.encrypted,
        page_count: m.page_count,
        free_list_head: m.free_list_head,
        expected: HashMap::with_capacity(m.dirty_count as usize),
        received: HashSet::with_capacity(m.dirty_count as usize),
        manifest: Vec::with_capacity(cb.manifest_pages.len()),
        protected: HashSet::with_capacity(m.dirty_count as usize + cb.manifest_pages.len()),
        written: Vec::new(),
    };
    let mut listing = Listing {
        last: 1,
        free_head_seen: m.free_list_head == 0,
        listed: 0,
        carried: 0,
    };
    let meta = delta.meta.clone();
    listing.list(
        base,
        &mut delta,
        &meta[inline_at..],
        (m.dirty_count as usize).min(inline_capacity),
    )?;
    let mut id = m.manifest_head;
    let mut chain_crc = 0u64;
    for (ordinal, page) in cb.manifest_pages.into_iter().enumerate() {
        if page.index != id || !base.legal(id, m.page_count) || delta.protected.contains(&id) {
            return Err(invalid("the manifest chain names an illegal page"));
        }
        let block = page.page;
        let count = ((m.dirty_count - listing.listed) as usize).min(overflow_capacity);
        let header = (block.len() == ps)
            .then(|| format::page_header(&block).ok())
            .flatten();
        let Some(header) = header else {
            return Err(invalid("a manifest page is malformed"));
        };
        if header.page_type != format::PAGE_MANIFEST_TYPE
            || !format::manifest_page_header_ok(&block, m.txid)
            || header.item_count as usize != count
            || u64_at(&block, 16) != m.txid
            || u32_at(&block, 24) as usize != ordinal
            || block[28..32] != [0; 4]
            || block[32 + width * count..].iter().any(|b| *b != 0)
        {
            return Err(invalid("a manifest page is malformed"));
        }
        chain_crc = format::manifest_chain_extend(chain_crc, &id.to_be_bytes());
        chain_crc = format::manifest_chain_extend(chain_crc, &block);
        delta.protected.insert(id);
        listing.list(base, &mut delta, &block[32..], count)?;
        delta.manifest.push(IndexedPage {
            index: id,
            page: block,
        });
        id = header.next_page;
    }
    if id != 0 || chain_crc != m.manifest_crc {
        return Err(invalid("the manifest chain does not match the meta"));
    }
    // The catalog root need not be listed: a commit that changes no catalog entry does not write
    // it (spec/pageservice/README.md §3.5, format v56).
    if listing.listed != m.dirty_count || !listing.free_head_seen {
        return Err(invalid(
            "the manifest does not cover the dirty pages the meta counts and the free-list head",
        ));
    }
    if listing.carried != base.pending.len() {
        return Err(invalid(
            "the manifest does not list the owner's pending pages",
        ));
    }
    delta.written = delta
        .protected
        .iter()
        .copied()
        .filter(|index| !base.pending.contains_key(index))
        .collect();
    delta.written.sort_unstable();
    Ok(delta)
}

impl Delta {
    /// Check B before one body page is written: it is listed, not yet received, matches its
    /// manifest identity, and (plaintext) carries this commit's stamp (manifest-crc32.md §2.1): every
    /// page a delta sends is written by the delta's own commit, so the stamp is an exact equality, as
    /// for a manifest page. A relaxed delta's carried pages, stamped by earlier commits, are never sent.
    pub(crate) fn check_page(&mut self, page: &IndexedPage) -> Result<()> {
        let index = page.index;
        let Some(&crc) = self.expected.get(&index) else {
            return Err(invalid(format!(
                "page {index} is not listed in the manifest"
            )));
        };
        if self.received.contains(&index) {
            return Err(invalid(format!("page {index} arrived twice")));
        }
        let b = &page.page;
        let plain_ok =
            self.encrypted || ((1..=7).contains(&b[0]) && format::page_crc(b) == u32_at(b, 12));
        if b.len() != self.meta.len()
            || !plain_ok
            || format::manifest_page_digest(b, self.encrypted) != crc
        {
            return Err(invalid(format!(
                "page {index} does not match its manifest identity"
            )));
        }
        if !self.encrypted && u16::from_be_bytes([b[2], b[3]]) != format::stamp_of(self.txid) {
            return Err(invalid(format!(
                "page {index} does not carry its commit's stamp"
            )));
        }
        self.received.insert(index);
        Ok(())
    }

    /// The delta's own listed body pages with their digests: what a relaxed commit adds to the
    /// owner's pending set (validated-cow.md §4).
    pub(crate) fn own(&self) -> Vec<(u32, u64)> {
        self.expected
            .iter()
            .map(|(&index, &digest)| (index, digest))
            .collect()
    }

    /// Check C at `commit_end`: every listed page arrived.
    pub(crate) fn complete(&self) -> Result<()> {
        if self.received.len() != self.expected.len() {
            return Err(invalid("commit_end before every listed page arrived"));
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const PS: u32 = 512;

    /// A valid CommitDelta over a committed state of `committed_pages` pages: dirty pages at
    /// `indices` (the first is the catalog root), its meta, and its manifest chain.
    fn test_delta(committed_pages: u32, indices: &[u32]) -> (CommitBegin, Vec<IndexedPage>) {
        test_delta_stamped(committed_pages, indices, format::stamp_of(6))
    }

    /// [`test_delta`] with every body page carrying `stamp` (the commit's own is `stamp_of(6)`).
    fn test_delta_stamped(
        committed_pages: u32,
        indices: &[u32],
        stamp: u16,
    ) -> (CommitBegin, Vec<IndexedPage>) {
        let ps = PS as usize;
        let mut page_count = committed_pages;
        let mut dirty = Vec::new();
        for (i, &index) in indices.iter().enumerate() {
            let page_type = if i == 0 { 1 } else { 2 }; // catalog, then leaves
            dirty.push((
                index,
                format::test_stamped_page(ps, page_type, &[i as u8, (i >> 8) as u8, 7], stamp),
            ));
            page_count = page_count.max(index + 1);
        }
        let (inline, per) = format::manifest_capacities(ps, format::Cap::plain(PS));
        let overflow = dirty.len().saturating_sub(inline).div_ceil(per);
        let mut ids = Vec::new();
        for _ in 0..overflow {
            ids.push(page_count);
            page_count += 1;
        }
        let meta = format::meta_page(
            format::Cap::plain(PS),
            PS,
            6,
            format::PageRef::plain(indices[0]),
            page_count,
            format::PageRef::NONE,
            indices.len() as u32,
        );
        let (meta, chain) = format::encode_manifest(meta, &dirty, &ids);
        let cb = CommitBegin {
            txid: 6,
            meta,
            manifest_pages: chain
                .into_iter()
                .map(|(index, page)| IndexedPage { index, page })
                .collect(),
        };
        let body = dirty
            .into_iter()
            .map(|(index, page)| IndexedPage { index, page })
            .collect();
        (cb, body)
    }

    /// Run the owner's three checks over a delta, returning the first failure.
    fn apply_delta(base: &DeltaBase, cb: CommitBegin, body: &[IndexedPage]) -> Result<()> {
        let mut delta = begin_delta(base, cb)?;
        for page in body {
            if !base.legal(page.index, delta.page_count) {
                return Err(invalid("accepted an illegal page"));
            }
            delta.check_page(page)?;
        }
        delta.complete()
    }

    #[test]
    fn delta_validation_accepts_a_valid_delta_and_refuses_every_fault() {
        let base = DeltaBase {
            committed_txid: 5,
            page_size: PS,
            page_count: 10,
            granted: Some(HashSet::from([3])),
            pending: HashMap::new(),
            encrypted: false,
        };
        // Three more dirty pages than the 512-byte meta holds inline overflow into one manifest page
        // (37 inline at the wide entry width, more with narrow entries -- manifest-crc32.md §2).
        let inline = format::manifest_capacities(PS as usize, format::Cap::plain(PS)).0;
        let mut indices = vec![12, 3];
        let mut next = 13;
        while indices.len() < inline + 3 {
            indices.push(next);
            next += 1;
        }
        let (cb, body) = test_delta(10, &indices);
        assert_eq!(cb.manifest_pages.len(), 1);
        apply_delta(&base, cb.clone(), &body).expect("a valid delta is accepted");

        type Mutation = fn(&mut DeltaBase, &mut CommitBegin, &mut Vec<IndexedPage>);
        let cases: Vec<(&str, Mutation)> = vec![
            ("txid does not follow", |_, cb, _| cb.txid = 7),
            ("committed txid moved", |b, _, _| b.committed_txid = 4),
            ("no reuse grant", |b, _, _| b.granted = None),
            ("page count shrinks", |b, _, _| b.page_count = 80),
            ("page size differs", |b, _, _| b.page_size = 1024),
            ("manifest page missing", |_, cb, _| {
                cb.manifest_pages.clear()
            }),
            ("body page missing", |_, _, body| {
                body.remove(0);
            }),
            ("body page twice", |_, _, body| {
                let first = body[0].clone();
                body.push(first);
            }),
            ("unlisted page", |_, _, body| body[0].index = 99),
            ("page swapped", |_, _, body| {
                let first = body[0].page.clone();
                body[0].page = body[1].page.clone();
                body[1].page = first;
            }),
        ];
        for (name, mutate) in cases {
            let mut b = base.clone();
            let mut c = cb.clone();
            let mut pages = body.clone();
            mutate(&mut b, &mut c, &mut pages);
            match apply_delta(&b, c, &pages) {
                Err(e) if e.state() == SqlState::ProtocolViolation => {}
                other => panic!("{name}: got {:?}, want 08P01", other.err()),
            }
        }

        // A body page another commit stamped is refused even though the manifest lists its
        // identity: every page a delta sends is its own commit's (manifest-crc32.md §2.1).
        let stamp_of = format::stamp_of;
        for stamp in [stamp_of(5), stamp_of(7), 0] {
            let (scb, sbody) = test_delta_stamped(10, &indices, stamp);
            match apply_delta(&base, scb, &sbody) {
                Err(e)
                    if e.state() == SqlState::ProtocolViolation
                        && e.message().contains("stamp") => {}
                other => panic!("a page stamped {stamp}: got {:?}, want 08P01", other.err()),
            }
        }

        // Every single-byte change to the meta, the manifest, or a body page is caught: each is
        // covered by a CRC the owner checks before writing anything it guards.
        let mut rng: u64 = 0x9E37_79B9_7F4A_7C15;
        let mut next = |n: usize| {
            rng ^= rng << 13;
            rng ^= rng >> 7;
            rng ^= rng << 17;
            (rng % n as u64) as usize
        };
        for trial in 0..3000 {
            let mut c = cb.clone();
            let mut pages = body.clone();
            let target = match next(3) {
                0 => &mut c.meta,
                1 => &mut c.manifest_pages[0].page,
                _ => {
                    let i = next(pages.len());
                    &mut pages[i].page
                }
            };
            let at = next(target.len());
            target[at] ^= (1 + next(255)) as u8;
            assert!(
                apply_delta(&base, c, &pages).is_err(),
                "trial {trial}: a corrupted delta passed validation"
            );
        }
    }

    /// A relaxed client's delta is checked against the owner's named pending set (README.md §3.5):
    /// the cumulative manifest lists each pending page with its digest, those pages never arrive
    /// again, and the invalidation entry names only the pages the delta wrote.
    /// A delta's meta must be of the file's variant (README.md §3.5): a plaintext file takes no meta
    /// that names the encrypted layout and an encrypted file none that names the plaintext one, each
    /// refused with 08P01 before anything is written.
    #[test]
    fn a_delta_names_the_files_variant() {
        const PS: u32 = 1024;
        let meta = |encrypted: bool| {
            format::meta_page(
                format::Cap::of(PS, encrypted),
                PS,
                6,
                format::PageRef::plain(12),
                14,
                format::PageRef::NONE,
                2,
            )
        };
        let base = |encrypted: bool| DeltaBase {
            committed_txid: 5,
            page_size: PS,
            page_count: 10,
            granted: Some(HashSet::new()),
            pending: HashMap::new(),
            encrypted,
        };
        for (name, file_encrypted) in [
            ("an encrypted meta for a plaintext file", false),
            ("a plaintext meta for an encrypted file", true),
        ] {
            let cb = CommitBegin {
                txid: 6,
                meta: meta(!file_encrypted),
                manifest_pages: Vec::new(),
            };
            let err = match begin_delta(&base(file_encrypted), cb) {
                Ok(_) => panic!("{name}: accepted"),
                Err(err) => err,
            };
            assert_eq!(err.code(), "08P01", "{name}");
            assert!(
                err.to_string().contains("another file variant"),
                "{name}: {err}"
            );
        }
    }

    #[test]
    fn relaxed_delta_validation_checks_the_pending_set() {
        let (cb, all) = test_delta(10, &[12, 4, 13]);
        let mut body = Vec::new();
        let mut pending = HashMap::new();
        for page in &all {
            if page.index == 4 {
                pending.insert(4, format::manifest_page_digest(&page.page, false));
            } else {
                body.push(page.clone());
            }
        }
        let base = DeltaBase {
            committed_txid: 5,
            page_size: PS,
            page_count: 10,
            granted: Some(HashSet::new()),
            pending: pending.clone(),
            encrypted: false,
        };
        apply_delta(&base, cb.clone(), &body).expect("a valid relaxed delta is accepted");
        let delta = begin_delta(&base, cb.clone()).unwrap();
        assert_eq!(delta.written, vec![12, 13], "the delta's own pages");

        let digest = pending[&4];
        type Mutation = fn(&mut DeltaBase, &mut Vec<IndexedPage>, &[IndexedPage], u64);
        let cases: Vec<(&str, Mutation)> = vec![
            ("pending digest differs", |b, _, _, digest| {
                b.pending = HashMap::from([(4, digest ^ 1)])
            }),
            ("pending page not listed", |b, _, _, digest| {
                b.pending = HashMap::from([(4, digest), (5, 9)])
            }),
            ("pending page sent again", |_, body, all, _| {
                *body = all.to_vec()
            }),
            ("no pending set", |b, _, _, _| b.pending = HashMap::new()),
        ];
        for (name, mutate) in cases {
            let mut b = base.clone();
            let mut pages = body.clone();
            mutate(&mut b, &mut pages, &all, digest);
            match apply_delta(&b, cb.clone(), &pages) {
                Err(e) if e.state() == SqlState::ProtocolViolation => {}
                other => panic!("{name}: got {:?}, want 08P01", other.err()),
            }
        }
    }
}
