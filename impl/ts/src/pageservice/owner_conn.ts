// A serving owner's client connections (spec/design/page-service.md §14, spec/pageservice/README.md
// §6.2, §6.4, §6.5): the protocol each connection speaks, shared by the production service worker
// (owner_worker.ts, over OS sockets, with its own file handle) and the deterministic simulator's
// same-thread service (src/sim/net.ts, through the owner's pager). A ServedDb is the database being
// served: its shared state, its storage operations, and its events for the engine thread; a ConnSocket
// is one connection's byte stream. Each frame is written with one write.
//
// The writer gate. A begin_write waits for the gate asynchronously (Atomics.waitAsync), so the worker
// keeps serving the connection's other requests and every other connection meanwhile; write_begun is
// sent when the wait ends, possibly out of request order (README §2). A client commit past its point of
// no return is written, synced (a relaxed client's joins the owner's batch instead, README §3.5), and
// published synchronously, so a commit_status (from any connection)
// never observes it half published. When a client commit is published the service hands the gate to the
// engine thread if a maintenance commit is due, which runs it and releases the gate (README §6.4; the
// service has no engine).
//
// Handoff (README §6.5). The service answers request_ownership and keeps the shared handoff state: an
// accepted request sets it to yielding, sends notice kind 1 to every connection, and tells the engine
// thread, which drains and releases ownership (a release stops serving). While the owner does not serve
// — yielding, closing, or releasing — client begins are parked unanswered; a requester that disconnects
// during the drain cancels the yield (notice kind 2) and the parked begins are answered. The owner's
// limits: a connection idle between transactions for the idle-session timeout is closed without an
// error frame, and a hello beyond the maximum connections is refused with 53300. Node-only.

import process from "node:process";

import {
  type CommitMeta,
  type ManifestEntry,
  manifestInlineCapacity,
  parseCommitMeta,
} from "../commit_manifest.ts";
import { FIRST_BODY_ENCRYPTED } from "../cap.ts";
import { COMPACT_MIN_PAGES, RECLAIM_LEAK_DEN } from "../costs.ts";
import { KEY_BLOCK_LEN, PageCodec } from "../crypto.ts";
import type { RandomSource } from "../seam.ts";
import { EngineError } from "../errors.ts";
import { saturatingDeadline } from "../idle_flush.ts";
import {
  encodeFrame,
  FrameAccumulator,
  PS_ERROR_FLAG_FATAL,
  PS_BEGIN_WRITE_RELAXED,
  PS_COMMIT_FLAG_TABLES_UNKNOWN,
  PS_HELLO_FLAG_READ_ONLY,
  PS_HELLO_OK_FLAG_CONNECTION_READ_ONLY,
  PS_HELLO_OK_FLAG_OWNER_READ_ONLY,
  PS_HELLO_OK_FLAG_OWNER_YIELDS,
  PS_INVALIDATE_ALL,
  PS_INVALIDATE_EXACT,
  PS_MAX_QUEUED_COMMIT_NOTICES,
  PS_MAX_REUSE_PAGES,
  PS_NOTICE_YIELD_BEGUN,
  PS_OWNERSHIP_REFUSED,
  PS_OWNERSHIP_YIELDING,
  PS_PROTOCOL_VERSION,
  PS_WATCH_FLAG_ON,
  type PsBeginWrite,
  type PsCommitBegin,
  type PsCommitEnd,
  type PsCommitNotice,
  type PsCommitPages,
  type PsCommitSummary,
  psUnknownSummary,
  type PsHello,
  type PsIndexedPage,
  type PsMessage,
} from "./codec.ts";
import { Delta, type DeltaBase, DeltaFailure, readFreeListChain } from "./delta.ts";
import {
  ACK_CRASH,
  ACK_HANG_UP,
  GATE_FREE,
  GATE_WORKER,
  OWNER_SERVING,
  OWNER_YIELDING,
  type ServiceState,
} from "./shared_state.ts";

let nextConnectionId = 0n;

// GATE_POLL_MS caps one asynchronous gate wait, so a waiter notices its connection closing.
const GATE_POLL_MS = 500;

// ConnSocket is one client connection's byte stream: write a frame, write a last frame and close, or
// close at once. needsDrain reports a stream whose buffered writes passed its high-water mark, and
// onDrain runs a handler once when they drained: a watcher's commit notices wait for it (README §3.8).
export interface ConnSocket {
  write(frame: Uint8Array): void;
  end(frame: Uint8Array): void;
  destroy(): void;
  needsDrain(): boolean;
  onDrain(handler: () => void): void;
}

// CommitWatchers are a served database's connections watching commits (README §3.8), in
// connection-id order.
export class CommitWatchers {
  private list: Connection[] = [];

  // watch starts (on) or stops conn's watch.
  watch(conn: Connection, on: boolean): void {
    this.list = this.list.filter((c) => c !== conn);
    if (!on) return;
    let at = 0;
    while (at < this.list.length && this.list[at]!.id < conn.id) at++;
    this.list.splice(at, 0, conn);
  }

  // notify queues the notice of reported commit txid with table set summary on every watcher but
  // connection except (the committer; 0 for the owner's own commit), and returns those watchers, in
  // connection-id order, for the caller to flush.
  notify(txid: bigint, summary: PsCommitSummary, except: bigint): Connection[] {
    const queued: Connection[] = [];
    for (const conn of this.list) {
      if (conn.id === except) continue;
      if (conn.queueNotice({ kind: "commit_notice", txid, ...summary })) queued.push(conn);
    }
    return queued;
  }
}

// tableSetFault is check C's table-set rule (README §3.5): names strictly ascending by bytes, none
// empty, and none when the set is unknown. null when the set is well formed.
function tableSetFault(m: PsCommitEnd): string | null {
  if ((m.flags & PS_COMMIT_FLAG_TABLES_UNKNOWN) !== 0 && m.tables.length > 0) {
    return "commit_end lists tables for an unknown table set";
  }
  if (m.tables.some((t) => t === "")) return "commit_end lists an empty table name";
  for (let i = 1; i < m.tables.length; i++) {
    if (compareBytes(m.tables[i - 1]!, m.tables[i]!) >= 0) {
      return "commit_end's table set is not strictly ascending";
    }
  }
  return null;
}

const UTF8 = new TextEncoder();

// compareBytes orders two strings by their UTF-8 bytes.
function compareBytes(left: string, right: string): number {
  const a = UTF8.encode(left);
  const b = UTF8.encode(right);
  const n = Math.min(a.length, b.length);
  for (let i = 0; i < n; i++) if (a[i] !== b[i]) return a[i]! - b[i]!;
  return a.length - b.length;
}

// ServedDb is one database a service serves, as its connections see it.
export interface ServedDb {
  readonly state: ServiceState;
  readonly pageSize: number;
  readonly maxReadPages: number;
  readonly formatVersion: number;
  readonly incarnation: Uint8Array;
  readonly ownerReadOnly: boolean;
  readonly preferYield: boolean;
  readonly idleTimeoutMs: number;
  readonly idleSessionTimeoutMs: number;
  readonly maxConnections: number;
  readonly connections: Set<Connection>;
  // stopped is set once the owner stops serving (closed, or poisoned by a failed client commit).
  readonly stopped: boolean;
  // gateWaits is false when a begin_write meeting a held gate must be refused at once (55P03): a
  // same-thread service cannot wait for the engine thread to release it.
  readonly gateWaits: boolean;
  // readPage reads one page of the file.
  readPage(index: number): Uint8Array;
  // keyEntropy is the stream an encrypted client commit's meta is resealed with (encrypted.md §14):
  // the owner's own key-entropy stream when the service runs on the engine thread, as the Go and Rust
  // owners reseal with their codec's, so a seeded environment keeps the file byte-identical
  // (encrypted.md §8); the OS CSPRNG on a worker thread, which shares no object with the engine.
  keyEntropy(): RandomSource;
  // writeDelta writes validated delta pages of write transaction w (the new page count is
  // pageCount); a failure stops serving and throws a fatal Failure. abandonDelta ends a delta whose
  // meta was never written.
  writeDelta(w: WriteTxn, pages: PsIndexedPage[], pageCount: number): void;
  abandonDelta(w: WriteTxn): void;
  // commitDelta writes a completed delta's meta to the slot not holding the floor and runs the single
  // durable barrier, after which the meta is the floor (ServiceState.floorAt); a relaxed one runs no
  // barrier, and its own pages join the pending set (ServiceState.addPending). false when it failed
  // (the meta may be durable).
  commitDelta(d: Delta, relaxed: boolean): boolean;
  // flushBatch makes the owner's pending relaxed commits durable (spec/design/validated-cow.md §4): the
  // file's durable barrier, after which the newest meta is the floor (ServiceState.batchFlushed).
  // false when the barrier failed. Called holding the writer gate.
  flushBatch(): boolean;
  // batchClock reads the owner's clock for the time-based flush (validated-cow.md §4.1 rule 4), or null
  // when this side cannot (a worker thread over a host clock source only the engine thread reads).
  batchClock(): bigint | null;
  // batchStarted tells the engine thread that a relaxed client commit started a batch, so its idle
  // flusher arms (and sets the deadline, when batchClock could not).
  batchStarted(): void;
  // maintenanceDue reports, holding the state lock after a client commit was published, whether to
  // hand the gate to the engine thread (computed is the service's own estimate); maintain tells the
  // engine thread, which runs the maintenance commit and releases the gate.
  maintenanceDue(computed: boolean): boolean;
  maintain(): void;
  // localOldest is the oldest version a local reader of the engine thread pins (null: none), read
  // holding the state lock.
  localOldest(): bigint | null;
  // yieldAccepted tells the engine thread to drain for an accepted ownership request.
  yieldAccepted(): void;
  stopServing(): void;
  broadcast(kind: number, connectionId: bigint): void;
  cancelYield(requester: bigint): void;
  // watchers are the connections watching commits (README §3.8).
  readonly watchers: CommitWatchers;
  // takeOwnerNotices queues on the watchers the notices of the owner's own commits its engine thread
  // published and this side has not queued yet (a worker thread's; a same-thread service queues them
  // at publication).
  takeOwnerNotices(): void;
  // clientCommitted hands the owner's engine thread a client commit's table set, before the commit is
  // published, so the owner reports it to its hook (change-notifications.md §2.2).
  clientCommitted(txid: bigint, summary: PsCommitSummary): void;
}

// Failure is a protocol-level error answer: fatal ones close the connection.
export class Failure extends Error {
  readonly sqlstate: string;
  readonly fatal: boolean;
  constructor(sqlstate: string, message: string, fatal: boolean) {
    super(message);
    this.sqlstate = sqlstate;
    this.fatal = fatal;
  }
}

// FlushFailure is a failed flush of the owner's pending batch at a begin_write: the error answer,
// after which the owner stops serving.
class FlushFailure extends Failure {
  constructor() {
    super("58030", "the database owner could not make its pending commits durable", false);
  }
}

function violation(message: string): Failure {
  return new Failure("08P01", message, true);
}

function idleRevoked(): Failure {
  return new Failure(
    "25P03",
    "terminating the write transaction due to the idle-in-transaction timeout",
    false,
  );
}

function sameId(a: Uint8Array, b: Uint8Array): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) if (a[i] !== b[i]) return false;
  return true;
}

function metaPageCount(meta: Uint8Array): number {
  return ((meta[24]! << 24) | (meta[25]! << 16) | (meta[26]! << 8) | meta[27]!) >>> 0;
}

// leakDue mirrors incr_reclaim.ts incrDue (incremental-reclaim.md §3.5) over a client commit's meta,
// kept here so the service does not import the engine: the dead pages no list holds — below the
// high-water and not a meta or key-block page, live, free, a free-list chain page, a manifest-overflow
// page of the meta, or held by the owner's relaxed batch — exceed compact_min_pages and
// live / reclaim_leak_den. The owner adopts exactly these facts before its maintenance commit decides.
function leakDue(
  meta: CommitMeta,
  encrypted: boolean,
  free: number,
  chain: number,
  held: number,
): boolean {
  const first = encrypted ? 4 : 2;
  const leaked = meta.pageCount - first - free - meta.livePages - chain - meta.overflowCount - held;
  return leaked > COMPACT_MIN_PAGES && leaked * RECLAIM_LEAK_DEN > meta.livePages;
}

function freeListHead(meta: Uint8Array): number {
  return ((meta[28]! << 24) | (meta[29]! << 16) | (meta[30]! << 8) | meta[31]!) >>> 0;
}

// freeListTag is an encrypted meta's free-list tag (offset 80, spec/fileformat/encrypted.md §6).
function freeListTag(meta: Uint8Array): Uint8Array {
  return meta.slice(80, 96);
}

// codecFor is the page codec of an encrypted database's data key (spec/fileformat/encrypted.md §14):
// the worker checks a client commit's meta under it, reseals the meta for the slot it writes with a
// nonce of its own, and opens free-list pages. The key block is never written here.
function codecFor(dek: Uint8Array | null, rng: RandomSource): PageCodec | null {
  return dek === null ? null : new PageCodec(dek, rng, new Uint8Array(KEY_BLOCK_LEN));
}

// WriteTxn is a client write transaction: the connection holds the gate and a write pin on base.
// relaxed is a begin_write with the relaxed bit: the commit joins the owner's batch (README §3.5).
export type WriteTxn = {
  base: bigint;
  relaxed: boolean;
  check: DeltaBase;
  // delta is the CommitDelta being received (between commit_begin and commit_end); failure is a
  // rejected delta, whose remaining frames are discarded and which commit_end reports.
  delta: Delta | null;
  failure: Error | null;
  // started is set once the delta's first page was written (writeDelta).
  started: boolean;
  // finishing is set at the point of no return: the commit completes whatever the connection does.
  finishing: boolean;
};

// Connection is one client connection: its frame reassembly, its pins (counted per txid, the write pin
// included; each is also one count in the shared pin table), and its write transaction. Its owner
// feeds it received bytes (receive) and reports its socket's close (closed).
export class Connection {
  private readonly db: ServedDb;
  private readonly socket: ConnSocket;
  readonly id: bigint;
  private readonly frames = new FrameAccumulator();
  private readonly pins = new Map<bigint, number>();
  private helloDone = false;
  private readOnly = false;
  private dead = false;
  private write: WriteTxn | null = null;
  // waiting is true while a begin_write waits for the gate.
  private waiting = false;
  // revoked is set when the idle-in-transaction timeout revoked the write transaction on revokedBase;
  // the next write-path request reports 25P03.
  private revoked = false;
  private revokedBase = 0n;
  private idle: ReturnType<typeof setTimeout> | null = null;
  // parked holds begins left unanswered while the owner does not serve (README §6.5); a cancelled
  // yield answers them.
  private parked: (() => void)[] = [];
  // session closes the connection after the idle-session timeout (page-service.md §11.1).
  private session: ReturnType<typeof setTimeout> | null = null;
  // The connection's watch (README §3.8): watchFrom is the published version its watch_commits
  // answered (null: not watching), and notices the commit notices queued and not yet written —
  // written before any later reply, or as the socket drains.
  private watchFrom: bigint | null = null;
  private notices: PsCommitNotice[] = [];
  private drainArmed = false;

  constructor(db: ServedDb, socket: ConnSocket) {
    this.db = db;
    this.socket = socket;
    this.id = ++nextConnectionId;
    this.armSession();
  }

  // closed is the socket's close: the connection's state ends, and a yield to it is cancelled.
  closed(): void {
    this.teardown();
    this.db.connections.delete(this);
    this.db.cancelYield(this.id);
  }

  // notice sends an unsolicited notice (request id 0).
  notice(kind: number, connectionId: bigint): void {
    this.send(0, { kind: "notice", noticeKind: kind, connectionId });
  }

  // answerParked answers the begins parked during a cancelled yield.
  answerParked(): void {
    const parked = this.parked;
    this.parked = [];
    for (const run of parked) {
      if (this.dead) return;
      run();
    }
  }

  // admitting reports whether begins are answered rather than parked.
  private admitting(): boolean {
    return this.db.state.ownerState() === OWNER_SERVING;
  }

  destroy(): void {
    this.socket.destroy();
  }

  // teardown ends the connection's state: its write transaction (unless past the point of no return)
  // and every pin.
  private teardown(): void {
    this.dead = true;
    this.parked = [];
    this.db.watchers.watch(this, false);
    this.watchFrom = null;
    this.notices = [];
    if (this.session !== null) clearTimeout(this.session);
    this.session = null;
    if (this.write !== null && !this.write.finishing) this.abortWrite();
    this.releasePins();
  }

  // receive handles every complete frame: a non-fatal error answers its request and the next frame
  // is handled; a fatal one (or an undecodable frame) closes the connection.
  receive(chunk: Uint8Array): void {
    if (this.dead) return;
    for (;;) {
      let frame: { requestId: number; message: PsMessage } | null;
      try {
        if (chunk.length > 0) {
          this.frames.push(chunk);
          chunk = new Uint8Array(0);
        }
        frame = this.frames.next(this.db.pageSize);
      } catch (error) {
        this.fail(0, error);
        return;
      }
      if (frame === null) return;
      this.touch();
      try {
        const reply = this.handle(frame.requestId, frame.message);
        if (reply !== null) this.send(frame.requestId, reply);
      } catch (error) {
        this.fail(frame.requestId, error);
      }
      if (this.dead) return;
    }
  }

  private handle(requestId: number, m: PsMessage): PsMessage | null {
    if (!this.helloDone) {
      if (m.kind !== "hello") throw violation("the first frame must be hello");
      const reply = this.hello(m);
      if (!this.db.state.finishing()) return reply;
      // A client commit's finish in progress completes before the connection is admitted (README
      // §3.1): its maintenance commit runs on the engine thread. The client sends nothing before
      // hello_ok.
      void this.answerAfterFinish(requestId, reply);
      return null;
    }
    switch (m.kind) {
      case "begin_read":
        if (!this.admitting()) {
          // Parked while the owner drains (README §6.5); a cancelled yield answers it.
          const { incarnation, lastTxid } = m;
          this.parked.push(() => {
            try {
              this.send(requestId, this.beginRead(incarnation, lastTxid));
            } catch (error) {
              this.fail(requestId, error);
            }
          });
          return null;
        }
        return this.beginRead(m.incarnation, m.lastTxid);
      case "read_pages":
        return this.readPages(m.txid, m.indices);
      case "end_read":
        this.endRead(m.txid);
        return null;
      case "begin_write":
        this.beginWrite(requestId, m);
        return null;
      case "commit_begin":
        this.commitBegin(m);
        return null;
      case "commit_pages":
        this.commitPages(m);
        return null;
      case "commit_end":
        return this.commitEnd(requestId, m);
      case "abort":
        this.abort();
        return null;
      case "commit_status":
        return this.commitStatus(m.txid, m.digest);
      case "request_ownership":
        return this.requestOwnership();
      case "watch_commits":
        return this.watchCommits(m.flags);
      default:
        throw violation(`unexpected message ${m.kind}`);
    }
  }

  // hello negotiates the protocol and the format (README §3.1).
  private hello(m: PsHello): PsMessage {
    // Only a stream transport's serving end takes a credential, and it removes it before the hello
    // reaches an owner (README §3.1).
    if (m.credential !== null) {
      throw violation("an owner's endpoint does not take a credential in hello");
    }
    if (m.protocolMin > PS_PROTOCOL_VERSION || m.protocolMax < PS_PROTOCOL_VERSION) {
      throw new Failure(
        "0A000",
        "unsupported page-service protocol; the owner speaks version 2",
        true,
      );
    }
    if (m.formatVersion !== this.db.formatVersion) {
      throw new Failure(
        "0A000",
        `the client does not support this database's format_version; it requires format_version ${this.db.formatVersion}`,
        true,
      );
    }
    this.helloDone = true;
    let flags = 0;
    if ((m.flags & PS_HELLO_FLAG_READ_ONLY) !== 0) {
      this.readOnly = true;
      flags |= PS_HELLO_OK_FLAG_CONNECTION_READ_ONLY;
    }
    if (this.db.ownerReadOnly) flags |= PS_HELLO_OK_FLAG_OWNER_READ_ONLY;
    if (this.db.preferYield) flags |= PS_HELLO_OK_FLAG_OWNER_YIELDS;
    const limit = this.db.maxConnections;
    if (limit > 0 && this.db.connections.size > limit) {
      throw new Failure(
        "53300",
        `the database owner already serves its maximum number of connections (${limit})`,
        true,
      );
    }
    return {
      kind: "hello_ok",
      protocol: PS_PROTOCOL_VERSION,
      formatVersion: this.db.formatVersion,
      pageSize: this.db.pageSize,
      connectionId: this.id,
      flags,
      maxReadPages: this.db.maxReadPages,
    };
  }

  // answerAfterFinish sends hello_ok once no client commit's finish is in progress.
  private async answerAfterFinish(requestId: number, reply: PsMessage): Promise<void> {
    const state = this.db.state;
    while (state.finishing() && !this.dead) {
      await state.waitFinishAsync(GATE_POLL_MS);
    }
    this.send(requestId, reply);
  }

  // watchCommits answers watch_commits (README §3.8): the connection becomes a watcher (or stops) as
  // of the published version the reply names; it is sent a notice of every reported commit after it.
  // The owner's own commits' notices may still wait to be taken from its engine thread, so the
  // watcher skips those at or before the reply's version.
  private watchCommits(flags: number): PsMessage {
    const on = (flags & PS_WATCH_FLAG_ON) !== 0;
    this.db.state.lock();
    let txid: bigint;
    try {
      txid = this.db.state.committedTxidLocked();
    } finally {
      this.db.state.unlock();
    }
    if (on) {
      if (this.watchFrom === null) this.watchFrom = txid;
    } else {
      this.watchFrom = null;
      this.notices = [];
    }
    this.db.watchers.watch(this, on);
    return { kind: "commits_watched", txid };
  }

  // queueNotice queues a commit notice; past the backlog limit the queue folds into one notice for its
  // newest commit with an unknown table set (README §3.8). false when the connection does not take it
  // (not watching, or the commit is at or before its watch).
  queueNotice(notice: PsCommitNotice): boolean {
    if (this.dead || this.watchFrom === null || notice.txid <= this.watchFrom) return false;
    this.notices.push(notice);
    if (this.notices.length > PS_MAX_QUEUED_COMMIT_NOTICES) {
      this.notices = [{ kind: "commit_notice", txid: notice.txid, ...psUnknownSummary() }];
    }
    return true;
  }

  // flushNotices writes the queued notices while the socket takes them; a socket that needs to drain
  // keeps the rest queued until it does, so a watcher that reads slowly never holds up a commit or
  // grows the queue past the fold.
  flushNotices(): void {
    while (this.notices.length > 0 && !this.dead) {
      if (this.socket.needsDrain()) {
        if (!this.drainArmed) {
          this.drainArmed = true;
          this.socket.onDrain(() => {
            this.drainArmed = false;
            this.flushNotices();
          });
        }
        return;
      }
      this.socket.write(encodeFrame(0, this.notices.shift()!, this.db.pageSize));
    }
  }

  // writeNotices writes every queued notice, before a reply: a reply never overtakes a notice queued
  // before it (README §3.8). The owner's own commits' notices are taken first.
  private writeNotices(): void {
    this.db.takeOwnerNotices();
    const queued = this.notices;
    if (queued.length === 0) return;
    this.notices = [];
    for (const notice of queued) this.socket.write(encodeFrame(0, notice, this.db.pageSize));
  }

  // requestOwnership answers request_ownership (README §6.5): an owner whose preference is yield, or
  // whose handle is read-only, yields to the first requester while it serves; the requester asking
  // again is answered 0 again; anyone else, or any request while yielding or closing, is refused.
  private requestOwnership(): PsMessage {
    const state = this.db.state;
    state.lock();
    let accepted = false;
    let status = PS_OWNERSHIP_REFUSED;
    try {
      const current = state.ownerState();
      if (current === OWNER_YIELDING && state.requesterLocked() === this.id) {
        status = PS_OWNERSHIP_YIELDING;
      } else if (current === OWNER_SERVING && (this.db.preferYield || this.db.ownerReadOnly)) {
        state.setOwnerStateLocked(OWNER_YIELDING);
        state.setRequesterLocked(this.id);
        status = PS_OWNERSHIP_YIELDING;
        accepted = true;
      }
    } finally {
      state.unlock();
    }
    if (accepted) {
      // The reply goes first, then the notice to every connection, then the engine thread drains.
      queueMicrotask(() => {
        this.db.broadcast(PS_NOTICE_YIELD_BEGUN, this.id);
        this.db.yieldAccepted();
      });
    }
    return { kind: "ownership_reply", status };
  }

  // pinCommittedLocked pins the committed snapshot for this connection. The caller holds the lock.
  private pinCommittedLocked(): bigint {
    const txid = this.db.state.committedTxidLocked();
    if (!this.db.state.pinLocked(txid)) {
      throw new Failure("54000", "too many pinned snapshots on this owner", true);
    }
    this.pins.set(txid, (this.pins.get(txid) ?? 0) + 1);
    return txid;
  }

  // beginRead pins the committed snapshot for this connection (README §3.2).
  private beginRead(incarnation: Uint8Array, lastTxid: bigint): PsMessage {
    this.db.state.lock();
    try {
      const txid = this.pinCommittedLocked();
      const inv = this.db.state.invalidationLocked(
        sameId(incarnation, this.db.incarnation),
        lastTxid,
        txid,
      );
      return {
        kind: "read_begun",
        incarnation: this.db.incarnation,
        txid,
        invalidate: inv.all ? PS_INVALIDATE_ALL : PS_INVALIDATE_EXACT,
        indices: inv.indices,
        meta: this.db.state.metaLocked(),
      };
    } finally {
      this.db.state.unlock();
    }
  }

  // readPages returns the requested pages (README §3.3).
  private readPages(txid: bigint, indices: number[]): PsMessage {
    if (!this.pins.has(txid)) {
      if (this.revoked && txid === this.revokedBase) {
        // A read under a revoked write transaction's snapshot: report the revocation.
        this.revoked = false;
        throw idleRevoked();
      }
      throw violation("read_pages names a txid this connection has not pinned");
    }
    if (indices.length === 0 || indices.length > this.db.maxReadPages) {
      throw violation("read_pages names too few or too many pages");
    }
    // The page count only grows between compactions, and a pin blocks compaction, so the current
    // count bounds every page of the pinned snapshot.
    // An encrypted database's key block is answered from the owner's held copy, never from pages 2
    // and 3 (spec/fileformat/encrypted.md §5, §14): null for a plaintext database, whose pages 2 and 3
    // are ordinary body pages.
    const wantsKeyBlock = indices.some((index) => index === 2 || index === 3);
    this.db.state.lock();
    const pageCount = this.db.state.pageCountLocked();
    const keyBlock = wantsKeyBlock ? this.db.state.keyBlockPageLocked(this.db.pageSize) : null;
    this.db.state.unlock();
    const pages: Uint8Array[] = [];
    for (const index of indices) {
      if (index < 2 || index >= pageCount) {
        throw violation("read_pages names a page outside the pinned snapshot");
      }
      if (keyBlock !== null && index < FIRST_BODY_ENCRYPTED) {
        pages.push(keyBlock);
        continue;
      }
      pages.push(this.db.readPage(index));
    }
    return { kind: "pages", pages };
  }

  // endRead releases one pin (README §3.4).
  private endRead(txid: bigint): void {
    if (!this.pins.has(txid)) {
      throw violation("end_read names a txid this connection has not pinned");
    }
    this.unpin(txid);
  }

  // unpin drops one of this connection's pins on txid.
  private unpin(txid: bigint): void {
    const n = this.pins.get(txid) ?? 0;
    if (n <= 1) this.pins.delete(txid);
    else this.pins.set(txid, n - 1);
    this.db.state.lock();
    this.db.state.unpinLocked(txid, 1);
    this.db.state.unlock();
  }

  // releasePins drops every pin of a closed connection.
  private releasePins(): void {
    if (this.pins.size === 0) return;
    this.db.state.lock();
    for (const [txid, n] of this.pins) this.db.state.unpinLocked(txid, n);
    this.db.state.unlock();
    this.pins.clear();
  }

  // beginWrite starts a client write transaction (README §3.5). The gate wait runs asynchronously, so
  // the connection keeps serving meanwhile; write_begun (or the wait's error) is sent when it ends.
  private beginWrite(requestId: number, m: PsBeginWrite): void {
    if (this.readOnly) {
      throw new Failure("25006", "cannot write through a read-only page-service connection", false);
    }
    if (this.db.ownerReadOnly) {
      throw new Failure("25006", "the database owner opened the file read-only", false);
    }
    if (this.write !== null || this.waiting) {
      throw violation("begin_write while a write transaction is open");
    }
    if (this.revoked) {
      this.revoked = false;
      throw idleRevoked();
    }
    this.waiting = true;
    if (!this.admitting()) {
      // Parked while the owner drains (README §6.5); a cancelled yield starts the wait.
      this.parked.push(() => void this.waitForGate(requestId, m));
      return;
    }
    void this.waitForGate(requestId, m);
  }

  // waitForGate acquires the gate for a begin_write (at most lock_timeout_ms; 0 = no deadline), then
  // pins the committed snapshot and answers with the cache answer and the reuse grant. A free gate is
  // taken synchronously; only a held one awaits.
  private async waitForGate(requestId: number, m: PsBeginWrite): Promise<void> {
    const state = this.db.state;
    const deadline =
      m.lockTimeoutMs > 0n ? Date.now() + Number(m.lockTimeoutMs) : Number.POSITIVE_INFINITY;
    for (;;) {
      if (this.dead || this.db.stopped) {
        this.waiting = false;
        return;
      }
      if (state.tryGate(GATE_WORKER)) break;
      const seen = state.gate();
      if (seen === GATE_FREE) continue;
      const remaining = this.db.gateWaits ? deadline - Date.now() : 0;
      if (remaining <= 0) {
        this.waiting = false;
        this.answer(
          requestId,
          new Failure("55P03", "could not obtain the database writer lock", false),
        );
        return;
      }
      await state.waitGateAsync(seen, Math.min(remaining, GATE_POLL_MS));
    }
    this.waiting = false;
    if (this.dead || this.db.stopped) {
      state.releaseGate();
      return;
    }
    try {
      this.send(requestId, this.startWrite(m));
    } catch (error) {
      this.fail(requestId, error);
      // A failed flush of the owner's batch poisons the owner, which stops serving (README §3.5).
      if (error instanceof FlushFailure) this.db.stopServing();
    }
  }

  // startWrite runs with the gate held: the write pin, the cache answer, and the reuse grant — every
  // pin on the database, the write pin and the engine thread's readers included, is at or after the
  // free list's generation (page-service.md §6). Later pins are on this snapshot or newer.
  private startWrite(m: PsBeginWrite): PsMessage {
    const state = this.db.state;
    const relaxed = (m.flags & PS_BEGIN_WRITE_RELAXED) !== 0;
    // The owner's batch (README §3.5): a synchronous client plans against a durable floor, so the
    // pending set is flushed first; a relaxed one is told the pending set instead. A set the shared
    // state could not hold is flushed for a relaxed client too (it never outlives the commit that grew
    // it, which is flushed before the gate moves on).
    if (relaxed) this.beginClientBatch();
    let pending: ManifestEntry[] | null = relaxed ? state.pendingEntries() : null;
    if (pending === null && state.batchPending()) {
      if (!this.db.flushBatch()) {
        state.releaseGate();
        throw new FlushFailure();
      }
    }
    pending ??= [];
    let txid: bigint;
    let grant: boolean;
    let meta: Uint8Array;
    let invalidate: number;
    let indices: number[];
    let dek: Uint8Array | null;
    state.lock();
    try {
      try {
        txid = this.pinCommittedLocked();
      } catch (error) {
        state.releaseGate();
        throw error;
      }
      const inv = state.invalidationLocked(
        sameId(m.incarnation, this.db.incarnation),
        m.lastTxid,
        txid,
      );
      invalidate = inv.all ? PS_INVALIDATE_ALL : PS_INVALIDATE_EXACT;
      indices = inv.indices;
      let oldest = txid;
      const pinned = state.oldestPinnedLocked();
      if (pinned !== null && pinned < oldest) oldest = pinned;
      const local = this.db.localOldest();
      if (local !== null && local < oldest) oldest = local;
      grant = oldest >= state.freeGenTxidLocked();
      meta = state.metaLocked();
      dek = state.keyLocked();
    } finally {
      state.unlock();
    }
    let codec: PageCodec | null;
    try {
      codec = codecFor(dek, this.db.keyEntropy());
    } catch (error) {
      state.releaseGate();
      throw error;
    }
    const pageCount = metaPageCount(meta);
    let free: number[] | null = null;
    if (grant) {
      // The committed free list, read under the gate (no commit is writing it).
      try {
        free = readFreeListChain(
          (p) => this.db.readPage(p),
          freeListHead(meta),
          pageCount,
          codec,
          freeListTag(meta),
        );
      } catch {
        free = null;
      }
      if (free === null) grant = false;
    }
    let granted: Set<number> | null = null;
    const reuse: number[] = [];
    if (pending.length > 0) {
      // Inside a batch the grant narrows to the committed free pages that were free at the floor
      // (validated-cow.md §4 rule 3), the lowest PS_MAX_REUSE_PAGES of them. A floor list that cannot
      // be read grants no reuse.
      granted = new Set();
      const floor = grant ? this.floorFree(codec) : null;
      if (floor === null) grant = false;
      else {
        for (const p of free!) if (floor.has(p)) reuse.push(p);
        reuse.sort((a, b) => a - b);
        reuse.length = Math.min(reuse.length, PS_MAX_REUSE_PAGES);
        for (const p of reuse) granted.add(p);
      }
    } else if (grant) {
      granted = new Set(free!);
    }
    this.write = {
      base: txid,
      relaxed,
      check: {
        committedTxid: txid,
        pageSize: this.db.pageSize,
        pageCount,
        granted,
        codec,
        pending: pending.length > 0 ? new Map(pending.map((e) => [e.index, e.checksum])) : null,
      },
      delta: null,
      failure: null,
      started: false,
      finishing: false,
    };
    this.armIdle();
    return {
      kind: "write_begun",
      incarnation: this.db.incarnation,
      txid,
      invalidate,
      indices,
      reuseGrant: grant,
      meta,
      pending: pending.map((e) => ({ index: e.index, digest: e.checksum })),
      reuse,
    };
  }

  // beginClientBatch is a relaxed begin_write's rule 4 (validated-cow.md §4.1): the client is about to
  // plan against the owner's pending batch, so a batch past its deadline on the owner's clock is flushed
  // first, as the owner's own commit would, shrinking nothing (like the flush before a synchronous
  // client); write_begun then names the empty set. Called holding the gate.
  private beginClientBatch(): void {
    const state = this.db.state;
    if (state.flushInterval() <= 0n || !state.batchPending()) return;
    const now = this.db.batchClock();
    const deadline = state.deadline();
    if (now === null || deadline === null || now < deadline) return;
    if (!this.db.flushBatch()) {
      state.releaseGate();
      throw new FlushFailure();
    }
    state.setDeadline(null);
  }

  // floorFree is the floor's free list (validated-cow.md §4), read from the floor's meta slot under the
  // gate: no commit of the batch rewrites the floor's free-list pages (rule 3). Null when it cannot be
  // read.
  private floorFree(codec: PageCodec | null): Set<number> | null {
    const state = this.db.state;
    try {
      const block = this.db.readPage(state.floorSlot());
      const floor = parseCommitMeta(block, this.db.pageSize, 0xffff_ffff);
      if (floor === null || floor.txid !== state.floorTxid()) return null;
      const free = readFreeListChain(
        (p) => this.db.readPage(p),
        floor.freeListHead,
        floor.pageCount,
        codec,
        floor.freeListTag,
      );
      return free === null ? null : new Set(free);
    } catch {
      return null;
    }
  }

  // touch restarts the idle-in-transaction and idle-session timers on every received frame.
  private touch(): void {
    if (this.write !== null && !this.write.finishing) this.armIdle();
    this.armSession();
  }

  // armSession (re)starts the idle-session timer (page-service.md §11.1).
  private armSession(): void {
    const timeout = this.db.idleSessionTimeoutMs;
    if (timeout <= 0 || this.dead) return;
    if (this.session !== null) clearTimeout(this.session);
    this.session = setTimeout(() => this.idleSessionExpired(), timeout);
  }

  // idleSessionExpired closes a connection idle between transactions — no pin, no write transaction,
  // no begin waiting — without an error frame; a busy connection's timer starts again.
  private idleSessionExpired(): void {
    this.session = null;
    if (this.dead) return;
    if (this.pins.size > 0 || this.write !== null || this.waiting || this.parked.length > 0) {
      this.armSession();
      return;
    }
    this.socket.destroy();
  }

  private armIdle(): void {
    if (this.db.idleTimeoutMs <= 0) return;
    if (this.idle !== null) clearTimeout(this.idle);
    this.idle = setTimeout(() => this.revoke(), this.db.idleTimeoutMs);
  }

  private stopIdle(): void {
    if (this.idle !== null) clearTimeout(this.idle);
    this.idle = null;
  }

  // simRevoke revokes the write transaction now, as the idle-in-transaction timeout would: the
  // simulator's revoke step, where owner timers are off (simulation-testing.md §5).
  simRevoke(): void {
    this.stopIdle();
    this.revoke();
  }

  // revoke ends a write transaction that received nothing for the idle-in-transaction timeout
  // (page-service.md §11.1): the gate is released, and the next write-path request reports 25P03.
  private revoke(): void {
    this.idle = null;
    if (this.write === null || this.write.finishing || this.dead) return;
    this.revokedBase = this.write.base;
    this.abortWrite();
    this.revoked = true;
  }

  // abortWrite ends the write transaction without committing: delta pages already written are
  // unreachable orphans; the write pin and the gate are released.
  private abortWrite(): void {
    const w = this.write!;
    this.write = null;
    this.stopIdle();
    if (w.started) this.db.abandonDelta(w);
    this.unpin(w.base);
    this.db.state.releaseGate();
  }

  // abort ends the write transaction at the client's request (README §3.5).
  private abort(): void {
    if (this.write !== null) {
      this.abortWrite();
      return;
    }
    if (this.revoked) {
      this.revoked = false;
      return;
    }
    throw violation("abort without a write transaction");
  }

  // commitBegin runs check A and writes the manifest pages (README §3.5).
  private commitBegin(m: PsCommitBegin): void {
    const w = this.write;
    if (w === null) {
      if (this.revoked) return; // the revoked transaction's delta is discarded; commit_end reports
      throw violation("commit_begin without a write transaction");
    }
    if (w.delta !== null || w.failure !== null) {
      throw violation("commit_begin twice in one write transaction");
    }
    try {
      w.delta = Delta.begin(w.check, m);
    } catch (error) {
      if (!(error instanceof DeltaFailure)) throw error;
      w.failure = error;
      return;
    }
    this.db.writeDelta(w, w.delta.manifest, w.delta.parsed.pageCount);
  }

  // commitPages runs check B on each page and writes it (README §3.5).
  private commitPages(m: PsCommitPages): void {
    const w = this.write;
    if (w === null) {
      if (this.revoked) return;
      throw violation("commit_pages without a write transaction");
    }
    if (w.failure !== null) return;
    if (w.delta === null) throw violation("commit_pages before commit_begin");
    for (const pg of m.pages) {
      try {
        w.delta.checkPage(pg);
      } catch (error) {
        if (!(error instanceof DeltaFailure)) throw error;
        w.failure = error;
        return;
      }
    }
    this.db.writeDelta(w, m.pages, w.delta.parsed.pageCount);
  }

  // commitEnd runs check C; past it (the point of no return) the commit completes whatever the
  // connection does (README §3.5).
  private commitEnd(requestId: number, m: PsCommitEnd): PsMessage | null {
    const w = this.write;
    if (w === null) {
      if (this.revoked) {
        this.revoked = false;
        throw idleRevoked();
      }
      throw violation("commit_end without a write transaction");
    }
    if (w.failure === null && w.delta === null) throw violation("commit_end before commit_begin");
    if (w.failure === null) {
      try {
        w.delta!.complete();
      } catch (error) {
        if (!(error instanceof DeltaFailure)) throw error;
        w.failure = error;
      }
    }
    if (w.failure === null) {
      const fault = tableSetFault(m);
      if (fault !== null) w.failure = new Error(fault);
    }
    if (w.failure !== null) {
      const message = w.failure.message;
      this.abortWrite();
      throw violation(message);
    }
    w.finishing = true;
    this.stopIdle();
    this.finishClientCommit(requestId, w, w.delta!, { flags: m.flags, tables: m.tables });
    return null;
  }

  // finishClientCommit publishes a validated delta (page-service.md §5.6): the meta, the single durable
  // barrier (none for a relaxed client, whose pages join the owner's batch), the structural publication
  // (meta, invalidation and resolution windows; the engine thread adopts the catalog at its next
  // transaction begin), the acknowledgement, a cap flush when a relaxed commit filled the batch, then
  // either a gate handoff for a maintenance commit or the gate's release. A write or sync failure
  // poisons the owner.
  private finishClientCommit(
    requestId: number,
    w: WriteTxn,
    d: Delta,
    summary: PsCommitSummary,
  ): void {
    const state = this.db.state;
    const codec = w.check.codec ?? null;
    if (codec !== null) {
      // A client cannot know the slot its meta lands in, so the meta, already checked against the
      // database key, is resealed for it (spec/fileformat/encrypted.md §14). Both commitDelta forms
      // write the slot not holding the floor.
      const chain = d.manifest.map((pg) => ({ index: pg.index, bytes: pg.page }));
      codec.sealMeta(state.floorSlot() ^ 1, d.meta, chain);
    }
    // Whether a relaxed commit starts the owner's batch (validated-cow.md §4.1 rule 4).
    const beganEmpty = w.relaxed && !state.batchPending();
    if (!this.db.commitDelta(d, w.relaxed)) {
      // The meta may be durable: no error frame, only a closed connection, so the client resolves the
      // outcome with commit_status (README §3.5).
      this.write = null;
      this.unpin(w.base);
      state.releaseGate();
      this.db.stopServing();
      return;
    }
    const capReached =
      w.relaxed && state.pendingCount() >= manifestInlineCapacity(this.db.pageSize, codec !== null);
    // A relaxed client commit that starts a batch sets its deadline from a reading of the owner's clock
    // taken now, and arms the owner's idle flusher; one that reaches the cap ends the batch (rule 4).
    if (beganEmpty && !capReached && state.flushInterval() > 0n) {
      const now = this.db.batchClock();
      state.setDeadline(now === null ? null : saturatingDeadline(now, state.flushInterval()));
      this.db.batchStarted();
    }
    let due: boolean;
    let quiet = false;
    let live = 0;
    let held = 0;
    // The commit's table set (change-notifications.md §2.2): the owner's engine thread is handed it
    // before the commit is published, so it reports it before any of its sessions can adopt the
    // commit; every other watcher is queued its notice, after the owner's own commits' notices (this
    // connection holds the gate, so every owner commit before it was published already).
    this.db.takeOwnerNotices();
    this.db.clientCommitted(d.txid, summary);
    state.lock();
    try {
      state.unpinLocked(w.base, 1);
      state.publishLocked(d.txid, d.meta, d.written);
      state.bumpEpoch();
      // A maintenance commit is due when no pin — every pin is older than the next txid — holds back
      // reclamation (README §6.4) and either the dead pages no list holds passed the leak trigger
      // (incremental-reclaim.md §3.5) or the free list ends at the high-water, which the maintenance
      // commit then truncates (format.md *Trailing truncation*). The committed free list is read below
      // to decide.
      live = state.liveAtCompactionLocked();
      held = state.heldPagesLocked();
      quiet = state.oldestPinnedLocked() === null && state.engineOldestLocked() === null;
      due = quiet && live === 0;
    } finally {
      state.unlock();
    }
    if (quiet && live !== 0) {
      let free: number[] | null;
      const chain: number[] = [];
      try {
        free = readFreeListChain(
          (p) => this.db.readPage(p),
          freeListHead(d.meta),
          d.parsed.pageCount,
          codec,
          freeListTag(d.meta),
          chain,
        );
      } catch {
        free = null;
      }
      // An unreadable chain hands the gate over anyway: the engine's maintenance commit decides
      // again from the free list it adopts.
      due =
        free === null ||
        leakDue(d.parsed, codec !== null, free.length, chain.length, held) ||
        free[free.length - 1] === d.parsed.pageCount - 1;
    }
    const watchers = this.db.watchers.notify(d.txid, summary, this.id);
    const maintenance = this.db.maintenanceDue(due);
    const n = this.pins.get(w.base) ?? 0;
    if (n <= 1) this.pins.delete(w.base);
    else this.pins.set(w.base, n - 1);
    this.write = null;
    const hook = state.takeAckHook();
    if (hook === ACK_CRASH) {
      // The signal ends the process a moment after this call returns, so nothing more is sent: an
      // acknowledgement written here could reach the client first.
      process.kill(process.pid, "SIGKILL");
      return;
    }
    if (hook === ACK_HANG_UP) this.socket.destroy();
    else this.send(requestId, { kind: "committed", txid: d.txid });
    // The other watchers' notices go out right after the acknowledgement, in connection-id order
    // (the simulator's frame order, spec/design/simulation-testing.md §14).
    for (const conn of watchers) conn.flushNotices();
    // A relaxed client commit that brought the pending set to the batch cap is flushed now, before any
    // maintenance commit, and that flush shrinks nothing (README §3.5). A failed flush poisons the
    // owner, which stops serving.
    if (capReached && !this.db.flushBatch()) {
      state.releaseGate();
      this.db.stopServing();
      return;
    }
    if (maintenance) {
      state.handGate();
      this.db.maintain();
    } else {
      state.releaseGate();
    }
  }

  // commitStatus resolves an unacknowledged commit (page-service.md §8.4). A client commit is
  // published within the event-loop turn that passed its point of no return, so none is in flight.
  private commitStatus(txid: bigint, digest: bigint): PsMessage {
    this.db.state.lock();
    try {
      return { kind: "commit_status_reply", status: this.db.state.resolveLocked(txid, digest) };
    } finally {
      this.db.state.unlock();
    }
  }

  private send(requestId: number, m: PsMessage): void {
    if (this.dead) return;
    this.writeNotices();
    this.socket.write(encodeFrame(requestId, m, this.db.pageSize));
  }

  // answer sends an error reply that does not end the connection.
  private answer(requestId: number, error: Failure): void {
    this.send(requestId, {
      kind: "error",
      sqlstate: error.sqlstate,
      message: error.message,
      detail: "",
      flags: error.fatal ? PS_ERROR_FLAG_FATAL : 0,
    });
  }

  // fail answers a request with an error; a fatal one closes the connection.
  private fail(requestId: number, error: unknown): void {
    let sqlstate = "08P01";
    let fatal = true;
    let message = error instanceof Error ? error.message : String(error);
    if (error instanceof Failure) {
      sqlstate = error.sqlstate;
      fatal = error.fatal;
    } else if (error instanceof EngineError) {
      sqlstate = error.code();
    }
    if (error instanceof EngineError) message = message.replace(/^[0-9A-Z]{5}: /, "");
    if (this.dead) return;
    const frame = encodeFrame(
      requestId,
      { kind: "error", sqlstate, message, detail: "", flags: fatal ? PS_ERROR_FLAG_FATAL : 0 },
      this.db.pageSize,
    );
    this.writeNotices();
    if (!fatal) {
      this.socket.write(frame);
      return;
    }
    this.socket.end(frame);
    this.teardown();
  }
}
