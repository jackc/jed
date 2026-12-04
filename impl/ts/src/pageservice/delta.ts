// The owner's validation of an incoming CommitDelta (spec/design/page-service.md §5.6;
// spec/pageservice/README.md §3.5). It is structural and cheap: it catches client bugs, not malice
// (page-service.md §13). Every check runs before the page it guards is written, so a rejected delta
// leaves only unreachable orphans — pages beyond the committed high-water or in the granted free list —
// and never touches a page any pinned snapshot or the fallback meta can reach.
//
// Browser-safe: no node: imports (the owner's service worker and the unit tests use it).

import {
  chainStep,
  ENTRY_SIZE,
  manifestPageHeaderOk,
  pageDigest,
  manifestInlineCapacity,
  manifestOverflowCapacity,
  pageChecksum,
  parseCommitMeta,
  stampOf,
  type CommitMeta,
  type ManifestEntry,
} from "../commit_manifest.ts";
import type { PageCodec } from "../crypto.ts";
import type { PsCommitBegin, PsIndexedPage } from "./codec.ts";

const PAGE_FREELIST = 7;
const PAGE_MANIFEST = 8;

// DeltaFailure is a delta the owner refuses: commit_end answers it with a fatal 08P01.
export class DeltaFailure extends Error {}

function failure(reason: string): DeltaFailure {
  return new DeltaFailure(`invalid commit delta: ${reason}`);
}

// DeltaBase is the owner state a delta is checked against, fixed at begin_write.
export type DeltaBase = {
  committedTxid: bigint;
  pageSize: number;
  // pageCount is the committed high-water.
  pageCount: number;
  // granted is the reusable free pages when the reuse grant passed; null otherwise.
  granted: Set<number> | null;
  // pending is the owner's pending set named in a relaxed write_begun (README §3.5), page index to
  // CRC-64: the delta's cumulative manifest must list each with this digest, and none of them arrives
  // in commit_pages.
  pending?: Map<number, bigint> | null;
  // codec is an encrypted database's page codec (spec/fileformat/encrypted.md §14), null in plaintext:
  // the meta must authenticate under it, the inline manifest starts at 96, body pages are ciphertext
  // checked by their manifest identity alone, and the key block (pages 2–3) is never written.
  codec?: PageCodec | null;
};

// legal reports whether a delta may write index: a body page beyond the committed high-water or a
// granted free page, below the new page count.
export function legal(base: DeltaBase, index: number, newPageCount: number): boolean {
  return (
    index >= ((base.codec ?? null) === null ? 2 : 4) &&
    index < newPageCount &&
    (index >= base.pageCount || base.granted?.has(index) === true)
  );
}

function u32(b: Uint8Array, at: number): number {
  return ((b[at]! << 24) | (b[at + 1]! << 16) | (b[at + 2]! << 8) | b[at + 3]!) >>> 0;
}

function u64(b: Uint8Array, at: number): bigint {
  return (BigInt(u32(b, at)) << 32n) | BigInt(u32(b, at + 4));
}

function zero(b: Uint8Array, start: number, end = b.length): boolean {
  for (let i = start; i < end; i++) if (b[i] !== 0) return false;
  return true;
}

// Delta is one incoming CommitDelta after commit_begin passed: the decoded meta and manifest, and which
// listed pages have arrived.
export class Delta {
  readonly txid: bigint;
  readonly meta: Uint8Array;
  readonly parsed: CommitMeta;
  // encrypted: body pages are ciphertext, checked by their manifest identity alone.
  private readonly encrypted: boolean;
  // manifest is the overflow chain, in chain order; it arrives whole in commit_begin.
  readonly manifest: PsIndexedPage[] = [];
  // written is every index the delta writes (listed and manifest pages), ascending: the invalidation
  // window's entry. A relaxed delta's carried pending pages are listed but not written, so they are
  // not in it.
  readonly written: number[] = [];
  // protectedPages is every index the manifest protects (listed and manifest pages, carried pending
  // pages included): the validation the owner's reload may reuse.
  readonly protectedPages = new Set<number>();
  // expected maps every listed index the delta sends to the CRC-64 of its bytes.
  private readonly expected = new Map<number, bigint>();
  private readonly received = new Set<number>();

  private constructor(txid: bigint, meta: Uint8Array, parsed: CommitMeta, encrypted: boolean) {
    this.txid = txid;
    this.meta = meta;
    this.parsed = parsed;
    this.encrypted = encrypted;
  }

  // begin runs the checks before any page is written (README §3.5 check A): the meta, then the
  // manifest chain and every listed index.
  static begin(base: DeltaBase, cb: PsCommitBegin): Delta {
    if (cb.txid !== base.committedTxid + 1n) {
      throw failure(`txid ${cb.txid} does not follow the committed txid ${base.committedTxid}`);
    }
    if (cb.meta.length !== base.pageSize) throw failure("the meta page has the wrong size");
    const m = parseCommitMeta(cb.meta, base.pageSize, 0xffff_ffff);
    if (m === null) throw failure("the meta page does not parse");
    // The variant is the file's, never the delta's to choose (README §3.5): a meta of the other one
    // would be written to its slot as it stands, and the next open would find a file whose newest
    // generation names a layout its pages do not have.
    const codec = base.codec ?? null;
    if ((m.suite !== 0) !== (codec !== null)) {
      throw failure("the meta page names another file variant");
    }
    if (m.txid !== cb.txid) throw failure("the meta page names another txid");
    if (m.pageCount < base.pageCount) throw failure("the page count shrinks");
    if (m.dirtyCount === 0) throw failure("the manifest lists no page");
    const ps = base.pageSize;
    const d = new Delta(cb.txid, cb.meta.slice(), m, codec !== null);
    if (cb.manifestPages.length !== m.overflowCount) {
      throw failure("commit_begin carries the wrong number of manifest pages");
    }
    const protectedPages = d.protectedPages;
    let last = 1;
    let freeHeadSeen = m.freeListHead === 0;
    let listed = 0;
    let carried = 0;
    const pending = base.pending ?? null;
    // v53 entries: the page id and a CRC-32 (manifest-crc32.md §2).
    const width = ENTRY_SIZE;
    const entryDigest = (entries: Uint8Array, e: number): bigint => BigInt(u32(entries, e + 4));
    const list = (entries: Uint8Array, at: number, count: number): void => {
      for (let i = 0; i < count; i++) {
        const e = at + i * width;
        const index = u32(entries, e);
        if (index <= last) throw failure("manifest indices are not strictly ascending");
        const digest = pending?.get(index);
        if (digest !== undefined) {
          // A page an earlier commit of the batch wrote: listed, never sent again.
          if (entryDigest(entries, e) !== digest) {
            throw failure(`pending page ${index} is listed with another digest`);
          }
          last = index;
          protectedPages.add(index);
          freeHeadSeen ||= index === m.freeListHead;
          listed++;
          carried++;
          continue;
        }
        if (!legal(base, index, m.pageCount)) {
          throw failure(`page ${index} is neither beyond the high-water nor a granted free page`);
        }
        last = index;
        d.expected.set(index, entryDigest(entries, e));
        protectedPages.add(index);
        freeHeadSeen ||= index === m.freeListHead;
        listed++;
      }
    };
    list(
      cb.meta,
      codec === null ? 64 : 96,
      Math.min(m.dirtyCount, manifestInlineCapacity(ps, codec !== null)),
    );
    let id = m.overflowHead;
    let chain = 0n;
    for (let ordinal = 0; ordinal < cb.manifestPages.length; ordinal++) {
      const pg = cb.manifestPages[ordinal]!;
      if (pg.index !== id || !legal(base, id, m.pageCount) || protectedPages.has(id)) {
        throw failure("the manifest chain names an illegal page");
      }
      const block = pg.page;
      const count = Math.min(m.dirtyCount - listed, manifestOverflowCapacity(ps));
      if (
        block.length !== ps ||
        pageChecksum(block) !== u32(block, 12) ||
        block[0] !== PAGE_MANIFEST ||
        !manifestPageHeaderOk(block, m.txid) ||
        u32(block, 4) !== count ||
        u64(block, 16) !== m.txid ||
        u32(block, 24) !== ordinal ||
        !zero(block, 28, 32) ||
        !zero(block, 32 + width * count)
      ) {
        throw failure("a manifest page is malformed");
      }
      const index = new Uint8Array(4);
      new DataView(index.buffer).setUint32(0, id, false);
      chain = chainStep(chainStep(chain, index), block);
      protectedPages.add(id);
      list(block, 32, count);
      d.manifest.push({ index: id, page: block.slice() });
      id = u32(block, 8);
    }
    if (id !== 0 || chain !== m.chainChecksum) {
      throw failure("the manifest chain does not match the meta");
    }
    // The catalog root need not be listed: a commit that changes no catalog entry does not write it
    // (spec/pageservice/README.md §3.5, format v56).
    if (listed !== m.dirtyCount || !freeHeadSeen) {
      throw failure(
        "the manifest does not cover the dirty pages the meta counts and the free-list head",
      );
    }
    if (carried !== (pending?.size ?? 0)) {
      throw failure("the manifest does not list the owner's pending pages");
    }
    // An encrypted meta must authenticate under the database key, under either slot index (a client
    // cannot know the slot), or the delta is a client bug (encrypted.md §14).
    if (codec !== null) {
      const chain = d.manifest.map((pg) => ({ index: pg.index, bytes: pg.page }));
      if (!metaAuthenticates(codec, d.meta, chain)) {
        throw failure("the meta does not authenticate under the database key");
      }
    }
    d.written.push(
      ...[...protectedPages].filter((index) => !pending?.has(index)).sort((a, b) => a - b),
    );
    return d;
  }

  // checkPage runs check B before one body page is written: it is listed, not yet received, matches
  // its manifest identity, and (plaintext) carries this commit's stamp (manifest-crc32.md §2.1): every
  // page a delta sends is written by the delta's own commit, so the stamp is an exact equality, as for
  // a manifest page. A relaxed delta's carried pages, stamped by earlier commits, are never sent.
  checkPage(pg: PsIndexedPage): void {
    const crc = this.expected.get(pg.index);
    if (crc === undefined) throw failure(`page ${pg.index} is not listed in the manifest`);
    if (this.received.has(pg.index)) throw failure(`page ${pg.index} arrived twice`);
    const b = pg.page;
    const plainOk = this.encrypted || (b[0]! >= 1 && b[0]! <= 7 && pageChecksum(b) === u32(b, 12));
    if (b.length !== this.meta.length || !plainOk || pageDigest(b, this.encrypted) !== crc) {
      throw failure(`page ${pg.index} does not match its manifest identity`);
    }
    if (!this.encrypted && ((b[2]! << 8) | b[3]!) !== stampOf(this.txid)) {
      throw failure(`page ${pg.index} does not carry its commit's stamp`);
    }
    this.received.add(pg.index);
  }

  // own is the delta's own listed body pages with their digests, ascending: what a relaxed commit adds
  // to the owner's pending set (validated-cow.md §4).
  own(): ManifestEntry[] {
    return [...this.expected]
      .map(([index, checksum]) => ({ index, checksum }))
      .sort((a, b) => a.index - b.index);
  }

  // complete runs check C at commit_end: every listed page arrived.
  complete(): void {
    if (this.received.size !== this.expected.size) {
      throw failure("commit_end before every listed page arrived");
    }
  }
}

// metaAuthenticates reports whether codec authenticates meta under either slot index
// (spec/fileformat/encrypted.md §14); chain is its manifest-overflow chain.
export function metaAuthenticates(
  codec: PageCodec,
  meta: Uint8Array,
  chain: { index: number; bytes: Uint8Array }[],
): boolean {
  for (const slot of [0, 1]) {
    try {
      codec.verifyMeta(slot, meta, chain);
      return true;
    } catch {
      // Try the other slot index.
    }
  }
  return false;
}

// readFreeListChain reads the committed free list (the page_type 7 chain at head) through read, for the
// reuse grant's granted pages. A malformed chain yields null: the owner then grants no reuse. In an
// encrypted database (codec set) each page is opened against the tag its predecessor binds, starting
// with headTag, the meta's (spec/fileformat/encrypted.md §2). chainOut, when given, receives the chain's
// own page ids.
export function readFreeListChain(
  read: (index: number) => Uint8Array,
  head: number,
  pageCount: number,
  codec: PageCodec | null = null,
  headTag: Uint8Array = new Uint8Array(16),
  chainOut: number[] | null = null,
): number[] | null {
  const free: number[] = [];
  const chain = new Set<number>();
  const first = codec === null ? 2 : 4;
  const tagLen = codec === null ? 0 : 16;
  let tag = headTag;
  for (let p = head; p !== 0; ) {
    if (p < first || p >= pageCount || chain.has(p)) return null;
    chain.add(p);
    chainOut?.push(p);
    let b: Uint8Array;
    try {
      b = codec === null ? read(p) : codec.openBody(p, read(p), tag);
    } catch {
      return null;
    }
    if (b[0] !== PAGE_FREELIST || pageChecksum(b) !== u32(b, 12)) return null;
    const count = u32(b, 4);
    const at = 16 + tagLen;
    if (count > Math.floor((b.length - at) / 4)) return null;
    for (let i = 0; i < count; i++) free.push(u32(b, at + i * 4));
    p = u32(b, 8);
    tag = b.slice(16, 16 + tagLen);
  }
  return free;
}
