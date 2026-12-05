// Host bootstrap for the Browser/OPFS storage host (spec/design/api.md §2, hosts.md §5): open/create a
// single-file database backed by OPFS. The sibling of file.ts (the Node `fs` host) — same shape, OPFS
// backing. Two layers:
//   • a SYNCHRONOUS core (createOpfsWithHandle / openOpfsWithHandle / closeOpfs) that drives the engine
//     against an ALREADY-ACQUIRED sync access handle, identical in shape to file.ts; and
//   • thin ASYNC wrappers (createOpfs / openOpfs) that do the async OPFS acquisition (getDirectory →
//     getFileHandle → createSyncAccessHandle), then hand the handle to the sync core.
// The split keeps the engine synchronous (the seam stays sync — hosts.md §5) and makes the byte path
// testable in Node with a fake handle (the parity test), while the async wrappers reach `navigator` only
// INSIDE their bodies (via globalThis), so importing this module under Node is safe. This module imports
// no `node:*` directly; once executor.ts's transitive `node:*` deps are cleared (the worker slice), it
// is browser-clean.
//
// Resolved open questions (hosts.md §5):
//   • create writes the from-scratch image IN PLACE — no temp-file + rename (OPFS has no POSIX rename);
//     the meta-slot swap + per-page CRC carry all-or-nothing for every later commit, and a torn create
//     is detected as XX001 on open, never silent bad data.
//   • a single long-lived, exclusive sync access handle is held for the database's life (the exclusive
//     lock is the single-writer guarantee, CLAUDE.md §3) and released by closeOpfs.
//   • compaction and rekey replace the database through a sibling journal file (opfsrewrite.ts,
//     hosts.md §5.1): the image is written there, committed by a durable trailer, and copied over the
//     database in place; an open that finds a complete journal finishes the copy first.
//   • db.path is left null: OPFS is file-backed via db.paging, but spill-to-disk (executor newSorterFor)
//     uses node:fs and has no OPFS backing yet, so it is disabled (sorts stay resident, like an
//     in-memory database — spill.md §2); spilling via OPFS is a later enhancement.

import { Engine, DEFAULT_PAGE_SIZE } from "./executor.ts";
import { Environment } from "./environment.ts";
import { engineError } from "./errors.ts";
import { runAsync, runSync, type Steps } from "./execution.ts";
import {
  adoptImageCatalogSteps,
  checkPageSize,
  loadEnginePagedSteps,
  toImageSteps,
  unlockPagerSteps,
} from "./format.ts";
import { capFirstBody, capOf } from "./cap.ts";
import { freshImageIncr } from "./incr_reclaim.ts";
import {
  type Argon2Params,
  createCodecSteps,
  type Credential,
  DEFAULT_ARGON2_PARAMS,
  ENCRYPTED_MIN_PAGE_SIZE,
} from "./crypto.ts";
import { cacheBudget, DEFAULT_CACHE_BYTES, SharedPaging } from "./paging.ts";
import { Pager, type PageTransform } from "./pager.ts";
import { DEFAULT_FLUSH_INTERVAL_MS, type Durability } from "./idle_flush.ts";
import { persistImpl, repairKeyBlockSteps, setDurability, stopIdleFlush } from "./persist.ts";
import { OpfsBlockStore, type SyncAccessHandle } from "./opfsblockstore.ts";
import { ioSteps } from "./execution.ts";
import {
  discardJournalSteps,
  JOURNAL_SUFFIX,
  type OpfsJournal,
  opfsRewriter,
  recoverJournalSteps,
} from "./opfsrewrite.ts";

// DatabaseOptions / OpenOptions mirror file.ts (spec/design/api.md §2/§2.1): create-time pageSize is
// fixed into the file's meta; open-time cacheBytes / readOnly / workMem are handle settings (workMem is
// the default of every session minted from the handle; 0 or unset ⇒ DEFAULT_WORK_MEM).
// environment is the handle's Environment (spec/design/environment.md); absent ⇒ a fresh empty one.
// synchronous is the durability mode (file.ts Synchronous, spec/design/transactions.md §9): "off"
// batches the barrier (spec/design/validated-cow.md §4). Default "on"; a handle setting. flushIntervalMs
// is how long an "off" batch may stay pending before it is flushed (validated-cow.md §4.1; default
// DEFAULT_FLUSH_INTERVAL_MS, 0 off), measured on the environment's clock source.
// credential creates or opens the file encrypted (spec/fileformat/encrypted.md; file.ts CreateOptions):
// through the WebCrypto backend in a browser, every seal and open an awaited stage of the continuation
// (encryption.md §9). kdf stretches a passphrase at create. OPFS has no scratch target, so there is
// nothing more to seal. A create takes the open settings too (api.md §2.1): cacheBytes and workMem
// configure the created handle as an open's do, and readOnly is 22023.
export type DatabaseOptions = {
  pageSize?: number;
  cacheBytes?: number;
  workMem?: number;
  readOnly?: boolean;
  environment?: Environment;
  synchronous?: "on" | "off";
  flushIntervalMs?: number;
  credential?: Credential;
  kdf?: Argon2Params;
};
export type OpenOptions = {
  cacheBytes?: number;
  readOnly?: boolean;
  workMem?: number;
  environment?: Environment;
  synchronous?: "on" | "off";
  flushIntervalMs?: number;
  credential?: Credential;
};

// opfsDurability is the durability an OPFS create or open's options set (validated-cow.md §4, §4.1).
function opfsDurability(opts: {
  synchronous?: "on" | "off";
  flushIntervalMs?: number;
}): Durability {
  return {
    relaxed: opts.synchronous === "off",
    flushIntervalMs: opts.flushIntervalMs ?? DEFAULT_FLUSH_INTERVAL_MS,
    idleFlush: true,
  };
}

// createOpfsWithHandle creates a new file-backed database over an already-acquired, EMPTY OPFS sync
// access handle (the async createOpfs acquires it; the parity test passes a fake one). Writes the
// from-scratch image in place + flush, then adopts the handle as the open pager so later commits write
// through the seam incrementally (api.md §3, hosts.md §5). toImage validates the page size (0A000 if out
// of range / not a power of two) BEFORE any write, so an invalid page size leaves the handle untouched.
// journal reaches the database's journal file, through which compaction and rekey replace it
// (opfsrewrite.ts); without one they are 0A000. create discards a journal a removed database of the
// same name left behind.
export function createOpfsWithHandle(
  handle: SyncAccessHandle,
  opts: DatabaseOptions = {},
  journal: OpfsJournal | null = null,
): Engine {
  return runSync(createOpfsWithHandleSteps(handle, opts, journal));
}

// createOpfsWithHandleSteps is the create as one continuation: an encrypted database's key block and
// every page of its image are sealed through awaited stages under an asynchronous codec.
export function* createOpfsWithHandleSteps(
  handle: SyncAccessHandle,
  opts: DatabaseOptions = {},
  journal: OpfsJournal | null = null,
): Steps<Engine> {
  const environment = opts.environment ?? new Environment();
  const db = new Engine(environment);
  db.pageSize = opts.pageSize ?? DEFAULT_PAGE_SIZE;
  if (opts.credential !== undefined && db.pageSize < ENCRYPTED_MIN_PAGE_SIZE) {
    throw engineError(
      "feature_not_supported",
      "an encrypted database needs a page size of at least 1024",
    );
  }
  db.committed.txid = 1n; // the initial empty image is committed as txid 1
  db.persistHook = persistImpl; // publish each later commit incrementally (transactions.md §4.1/§9)
  // A new encrypted file's key block and codec (spec/fileformat/encrypted.md §5, §8): the data key,
  // KDF salt and wrap nonce are the first draws of the database's key-entropy stream.
  const codec =
    opts.credential === undefined
      ? null
      : yield* createCodecSteps(
          opts.credential,
          opts.kdf ?? DEFAULT_ARGON2_PARAMS,
          environment.keyStream(),
        );
  // Lay down the whole from-scratch image in place (write-in-place create — hosts.md §5). toImage seeds
  // both meta slots and validates the page size; every later commit is incremental (persistImpl).
  const bytes = yield* toImageSteps(db.committed, db.pageSize, db.committed.txid, codec);
  if (journal !== null) yield* discardJournalSteps(journal);
  const store = new OpfsBlockStore(handle);
  store.writeAt(0, bytes);
  store.sync();
  db.pageCount = Math.floor(bytes.length / db.pageSize);
  // The image is of an empty database: every body page is live (the catalog tree's one leaf;
  // spec/design/memory.md §8.7).
  const first = capFirstBody(capOf(db.pageSize, codec !== null));
  db.live = { live: db.pageCount - first, gist: 0 };
  db.incr = freshImageIncr();
  // Adopt the just-written handle as the open pager + buffer pool, so later commits write through the
  // seam without re-acquiring (spec/design/pager.md). Pager.fromStore reads the page size from the meta
  // header just written.
  db.paging = new SharedPaging(
    Pager.fromStore(store),
    cacheBudget(opts.cacheBytes || DEFAULT_CACHE_BYTES),
    codec,
  );
  // Tables built in this session bind this pager at creation (Snapshot.storePaging), so their
  // committed leaves demote at each commit — same residency shape as after a reopen (file.ts create).
  // Both slots carry the bootstrap txid, so the floor slot is txid & 1 (format.md, *Slot alternation*).
  db.paging.setFloorSlot(Number(db.committed.txid & 1n), db.committed.txid);
  setDurability(db, opfsDurability(opts));
  db.committed.storePaging = db.paging;
  // The image's catalog tree is the database's from here on (format.ts adoptImageCatalogSteps).
  yield* adoptImageCatalogSteps(db.committed, db.paging, bytes.subarray(0, db.pageSize));
  db.rewriter = journal === null ? null : opfsRewriter(handle, journal);
  // As at open: 0 (or unset) ⇒ the default budget, not unlimited (api.md §2.1).
  if (opts.workMem) db.session.workMem = opts.workMem;
  return db;
}

// openOpfsWithHandle opens an existing database over an already-acquired sync access handle. Mirrors
// file.ts open: Pager.fromStore reads the page size from the meta header, the demand-paged loader builds
// the interior skeleton resident and faults leaves through the bounded pool, bounded by cacheBytes
// (pager.md §1, P6.4b). A malformed file is XX001, a read failure 58030 (api.md §2.1). db.path stays
// null (spill disabled for OPFS, see header). With journal, a replace an earlier handle left
// committed is finished before anything is read, and compaction and rekey replace the database
// through it (opfsrewrite.ts); without one they are 0A000.
export function openOpfsWithHandle(
  handle: SyncAccessHandle,
  opts: OpenOptions = {},
  journal: OpfsJournal | null = null,
): Engine {
  return runSync(openOpfsWithHandleSteps(handle, opts, null, journal));
}

// openOpfsWithHandleSteps is the open as one continuation (ts-runtime.md §11.1): the worker drives it
// with runAsync, so a page codec with asynchronous operations (transform, the seam of §11.5 — none is
// installed in production) is awaited through recovery. Over the synchronous handle with no codec
// every read runs inline.
export function* openOpfsWithHandleSteps(
  handle: SyncAccessHandle,
  opts: OpenOptions = {},
  transform: PageTransform | null = null,
  journal: OpfsJournal | null = null,
): Steps<Engine> {
  const cacheBytes = opts.cacheBytes || DEFAULT_CACHE_BYTES;
  // Even a read-only open finishes a committed replace: the database's bytes may be a partial copy.
  if (journal !== null) yield* recoverJournalSteps(handle, journal);
  const readOnly = opts.readOnly ?? false;
  const pager = yield* Pager.fromStoreSteps(new OpfsBlockStore(handle));
  pager.setPageTransform(transform);
  const environment = opts.environment ?? new Environment();
  // An encrypted file unlocks with the credential (encrypted.md §5): through the WebCrypto backend in
  // a browser, so the unlock and every later seal and open are awaited.
  const codec = yield* unlockPagerSteps(pager, opts.credential, environment);
  const db = yield* loadEnginePagedSteps(
    new SharedPaging(pager, cacheBudget(cacheBytes), codec),
    environment,
  );
  // A writable open finishes a credential change a crash interrupted (encrypted.md §5).
  if (!readOnly) yield* repairKeyBlockSteps(db);
  db.persistHook = persistImpl; // autocommit each later write (transactions.md §4.1)
  db.rewriter = journal === null ? null : opfsRewriter(handle, journal);
  db.readOnly = readOnly;
  setDurability(db, opfsDurability(opts));
  // 0 (or unset) ⇒ the default budget, not unlimited (matching Go/Rust); unbounded is setWorkMem(0).
  if (opts.workMem) db.session.workMem = opts.workMem;
  return db;
}

// closeOpfs releases the handle (spec/design/api.md §2.3): roll back any open explicit transaction (its
// in-progress work is discarded), then release the OPFS sync access handle (close()). Under autocommit
// every prior statement is already durable, so close does NOT drop committed work. Idempotent.
export function closeOpfs(db: Engine): void {
  db.rollbackTx();
  stopIdleFlush(db);
  if (db.paging !== null) {
    const paging = db.paging;
    db.paging = null;
    // A relaxed handle's pending commits become durable before the handle is released
    // (validated-cow.md §4); a failed flush is what close reports.
    try {
      paging.flushPending();
    } finally {
      paging.close(); // releases the exclusive sync access handle
    }
  }
}

// ---------------------------------------------------------------------------------------------------
// Async acquisition edge (browser / worker only). These reach navigator.storage and are async because
// OPFS handle acquisition is async — a documented per-platform divergence from the synchronous file
// create/open (api.md §6, hosts.md §5). They are NOT callable under Node (opfsStorage throws).
// ---------------------------------------------------------------------------------------------------

// The minimal structural subset of the OPFS acquisition API these wrappers use (a slice of the DOM
// FileSystemDirectoryHandle / FileSystemFileHandle), declared locally so the core stays on @types/node
// without pulling the whole DOM lib. The I/O surface (SyncAccessHandle) lives in opfsblockstore.ts.
interface OpfsFileHandle {
  createSyncAccessHandle(): Promise<SyncAccessHandle>;
}
interface OpfsDirHandle {
  getFileHandle(name: string, opts?: { create?: boolean }): Promise<OpfsFileHandle>;
  removeEntry(name: string, opts?: { recursive?: boolean }): Promise<void>;
}
interface OpfsStorageManager {
  getDirectory(): Promise<OpfsDirHandle>;
}

// opfsStorage returns navigator.storage, reached via globalThis so it compiles under @types/node (which
// already declares a global `navigator`, so a `declare const navigator` here would collide). Throws a
// clear feature_not_supported in any environment without OPFS (e.g. Node) — createOpfs/openOpfs are
// browser/worker only.
function opfsStorage(): OpfsStorageManager {
  // Cast through unknown: under the DOM lib globalThis.navigator is the full Navigator (whose
  // storage.getDirectory returns the real FileSystemDirectoryHandle), which does not overlap our minimal
  // structural OpfsStorageManager — so go through unknown. Works the same under Node/WebWorker libs.
  const nav = (globalThis as unknown as { navigator?: { storage?: OpfsStorageManager } }).navigator;
  if (nav?.storage === undefined) {
    throw engineError(
      "feature_not_supported",
      "OPFS is not available in this environment (browser/worker only)",
    );
  }
  return nav.storage;
}

// createOpfs creates a new OPFS-backed database file named `name` under the origin's private file system
// root. 58P02 duplicate_file if it already exists — create never clobbers (api.md §2.1). Browser/worker
// only. On a mid-create failure (e.g. an invalid page size from createOpfsWithHandle) the half-created
// file is rolled back: the handle is released and the entry removed (write-in-place create — hosts.md §5).
export async function createOpfs(name: string, opts: DatabaseOptions = {}): Promise<Engine> {
  // The create's option checks run before anything is created (api.md §2.1).
  if (name === "") {
    throw engineError("invalid_parameter_value", "database path must not be empty");
  }
  if (opts.readOnly === true) {
    throw engineError("invalid_parameter_value", "a database cannot be created read-only");
  }
  const pageSize = opts.pageSize || DEFAULT_PAGE_SIZE;
  checkPageSize(pageSize, false);
  opts = { ...opts, pageSize };
  const dir = await opfsStorage().getDirectory();
  // create must not clobber: getFileHandle WITHOUT { create } throwing means the file is absent.
  let exists = true;
  try {
    await dir.getFileHandle(name);
  } catch {
    exists = false;
  }
  if (exists) {
    throw engineError("duplicate_file", "database file already exists: " + name);
  }
  const fileHandle = await dir.getFileHandle(name, { create: true });
  const handle = await fileHandle.createSyncAccessHandle();
  try {
    return await runAsync(createOpfsWithHandleSteps(handle, opts, opfsJournal(dir, name)));
  } catch (e) {
    try {
      handle.close();
    } catch {
      // best-effort release
    }
    try {
      await dir.removeEntry(name);
    } catch {
      // best-effort cleanup of the half-created file
    }
    throw e;
  }
}

// openOpfs opens an existing OPFS-backed database file named `name`. 58P01 undefined_file if absent —
// open never creates (api.md §2.1). Browser/worker only. A single exclusive sync access handle is held
// for the database's life (hosts.md §5).
export async function openOpfs(name: string, opts: OpenOptions = {}): Promise<Engine> {
  const dir = await opfsStorage().getDirectory();
  let fileHandle: OpfsFileHandle;
  try {
    fileHandle = await dir.getFileHandle(name);
  } catch {
    throw engineError("undefined_file", "database file does not exist: " + name);
  }
  const handle = await fileHandle.createSyncAccessHandle();
  try {
    return await runAsync(openOpfsWithHandleSteps(handle, opts, null, opfsJournal(dir, name)));
  } catch (e) {
    try {
      handle.close(); // a malformed file / read failure must not leak the handle
    } catch {
      // best-effort release
    }
    throw e;
  }
}

// opfsJournal reaches the journal file beside database name in dir (opfsrewrite.ts): acquiring and
// removing it are asynchronous, so a compaction or rekey on OPFS runs only through the async driver.
function opfsJournal(dir: OpfsDirHandle, name: string): OpfsJournal {
  const journalName = name + JOURNAL_SUFFIX;
  const asyncOnly = (): never => {
    throw engineError(
      "feature_not_supported",
      "an OPFS database replaces its storage only through the asynchronous API",
    );
  };
  return {
    acquire: (create) =>
      ioSteps(asyncOnly, async () => {
        let fileHandle: OpfsFileHandle;
        try {
          fileHandle = await dir.getFileHandle(journalName, create ? { create: true } : undefined);
        } catch (e) {
          if (!create) return null;
          throw engineError(
            "io_error",
            `cannot create the OPFS journal ${journalName}: ${String(e)}`,
          );
        }
        return await fileHandle.createSyncAccessHandle();
      }),
    discard: (handle) =>
      ioSteps(asyncOnly, async () => {
        handle.close();
        await dir.removeEntry(journalName);
      }),
  };
}
