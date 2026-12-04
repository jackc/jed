# spec/pageservice/ — the page-service wire contract

The byte contract of the page service ([../design/page-service.md](../design/page-service.md)): the
framing, the message catalog, the field encodings, the owner record, and the endpoint layout, with
byte fixtures. Like the file format ([../fileformat/](../fileformat/README.md)), every core
**hand-writes** its codec and is tested against the shared fixtures; nothing here is generated.

| File | Contents |
|---|---|
| [messages.toml](messages.toml) | The message catalog as data: every message's code, direction, reply, phase, and field list. |
| [fixtures.toml](fixtures.toml) | Byte fixtures: declarative field values → the exact frame bytes, plus malformed frames every decoder must reject. |
| [verify.rb](verify.rb) | Independent Ruby reference codec. It checks the catalog's shape, encodes every fixture from its fields and compares the bytes, decodes the bytes back, and checks that each malformed frame is rejected. `--generate` rewrites the fixture bytes. Run via `mise run verify`. |

A core speaks this protocol under `locking = auto` (page-service.md §12); [locking.md](../design/locking.md)
owns the coordination bundle and its locks.

## 1. Conventions

All integers are **big-endian** and unsigned, as in the file format. The field types are:

| Type | Encoding |
|---|---|
| `u8`, `u16`, `u32`, `u64` | 1, 2, 4, 8 bytes, big-endian |
| `bool` | one byte, `0` or `1`; any other value is malformed |
| `id16` | 16 raw bytes (an incarnation id) |
| `sqlstate` | 5 bytes, each an ASCII digit or upper-case letter |
| `string` | `u32` byte length, then that many bytes of valid UTF-8 |
| `page` | exactly `page_size` bytes, where `page_size` is the connection's (from `hello_ok`) |
| `u32_list` | `u32` count, then `count` × `u32` |
| `digest_list` | `u32` count, then `count` × (`u32` page index, `u64` page digest: the page's manifest identity, a CRC-32 in the low bits since format v53) |
| `page_list` | `u32` count, then `count` × `page` |
| `indexed_page_list` | `u32` count, then `count` × (`u32` page index, `page`) |
| `string_list` | `u32` count, then `count` × `string` |
| `credential` | `u8` kind, then: `0` none (nothing follows); `1` a passphrase (a `string`); `2` a key (32 raw bytes). Any other kind is malformed |

A decoder rejects a body that ends before its last field or that has bytes after it. A `flags`
field's reserved bits are written as 0 and ignored on receipt, so a later protocol version can give
them a meaning without breaking an older receiver. Counts are
checked against the remaining body before anything is allocated, so a forged count cannot make a
decoder allocate more than the frame holds.

## 2. Framing

Both directions use one frame shape:

```text
frame := length u32 | code u8 | request_id u32 | body
```

- `length` counts the bytes after itself: `5 + len(body)`. It must be at least 5 and at most
  `max_frame_length` = **16 777 216** (16 MiB). A larger or smaller `length` is malformed, and the
  receiver rejects it **before** reading the body.
- `code` names the message (§3). An unknown code is malformed.
- `request_id`: the client numbers its requests 1, 2, 3, … per connection, wrapping from
  `0xFFFFFFFF` to 1. A reply or error carries the `request_id` of the request it answers. `0` is
  reserved for unsolicited notices, which only the owner sends.

Replies arrive in request order, with one exception: a `begin_write` waits for the writer gate, and
the owner keeps answering the connection's later requests meanwhile, so `write_begun` (or the wait's
error) arrives whenever the wait ends. A client matches every reply to its request by `request_id`.
A client may pipeline: it may send further requests before earlier replies arrive. Messages marked
`reply = "none"` in the catalog get no reply on success.

## 3. Messages

[messages.toml](messages.toml) is the catalog. Request codes are `0x01`–`0x3F`, reply codes
`0x40`–`0x7C`, `0x7D`/`0x7E` are the owner's unsolicited `commit_notice` and `notice`, and `0x7F` is
`error`. A message's `phase` is the
page-service.md §16 phase that first uses it. Phases 2, 3, 4, and 6 have landed (phase 6, backup, needs no
message of its own: §6.6). **Messages of phases not
yet landed are provisional: the phase that lands them may revise their bodies.** Version **1** shipped with the page service
(v0.3.0); any change to a landed message needs a new version. **Version 2** gave `commit_end` the
commit's table set and added commit notices (§3.8, change-notifications.md). Every core speaks only
version 2: a version-1 peer's `hello` is refused with `0A000`, which the on-disk format change in the
same release already forces (a process of another format cannot share the file).

### 3.1 `hello` → `hello_ok` (phase 2)

The first frame on a connection, and only the first, is `hello`; any other first frame, or a second
`hello`, is a protocol violation.

- `hello`: `protocol_min u16`, `protocol_max u16` (the versions the client speaks),
  `format_version u16` (the one on-disk format the client reads and writes), `flags u8` (bit 0:
  the client asks for a read-only connection; bits 1–7 are 0), `client_name string` (diagnostic,
  e.g. `jed-go`; never parsed), `credential credential` (the database credential, for the stream
  transport's serving end, §5.3; none otherwise).
- The owner picks the highest version both sides speak. With none, or when `format_version` differs
  from the file's, it replies `error` `0A000` (fatal) with the supported versions in the detail.
- `hello_ok`: `protocol u16`, `format_version u16`, `page_size u32`, `connection_id u64` (unique
  among this owner's connections; never 0), `flags u8` (bit 0: the connection is read-only; bit 1:
  the owner's own handle is read-only; bit 2: the owner's ownership preference is `yield`, §6.5; bits 3–7
  are 0), `max_read_pages u32`, the most indices one
  `read_pages` may name: `min(1024, floor((max_frame_length − 9) / page_size))`.

**The credential.** Only a stream-transport client (§5.3) sends one: the credential its open was
given, on every connection, whether or not the serving end turns out to need it. The serving end
takes it out of the `hello` before the frame reaches any owner, so an owner's endpoint never receives
one: a `hello` with a credential there is answered with a fatal `08P01`. A local-socket client sends
none, since the owner already holds the data key and the client unlocks from the key block it reads.

`page` fields in either direction are decoded with this connection's `page_size`. A client whose
engine does not support the page size (page sizes are a file-format fact every core supports)
closes the connection.

**A client commit's finish comes first.** An owner answers `hello` only once no client commit past its
point of no return is still finishing: published, acknowledged (or its acknowledgement lost), and
followed by the cap flush, catalog adoption, and maintenance commit that §6.4 runs after it while
still holding the gate. A client reconnecting after a lost acknowledgement (§6.5) therefore pins and
adopts the version that commit's finish leaves the owner at — the commit's own, or the next when a
maintenance commit followed (or a later one, if another writer committed since) — never the commit's
own while its maintenance commit is still due. Its pin would
otherwise also hold that maintenance commit back (it runs only when no pin is older than its `txid`),
so whether it ran, and the version the client reports, would depend on timing. The wait is bounded by
one maintenance commit; ordinary `begin_read`s never wait for it.

A connection is read-only exactly when the client asked for it (bit 0 of `hello`'s `flags`; a client
whose own handle is read-only asks). An owner whose own handle is read-only reports it in bit 1 and
answers `begin_write` with `25006`; a writing client then asks it for ownership instead (§6.5).

### 3.2 `begin_read` → `read_begun` (phase 2)

- `begin_read`: `incarnation id16` (the owner incarnation the client's cache came from; all zero when
  it has no cache), `last_txid u64` (the newest `txid` the client adopted from that incarnation; 0
  with no cache).
- The owner pins its current committed snapshot for this connection (pins are counted: the same
  `txid` may be pinned more than once) and replies.
- `read_begun`: `incarnation id16` (the owner's), `txid u64` (the pinned snapshot), `invalidate u8`
  (`0`: the list that follows is exact; `1`: invalidate everything), `indices u32_list` (when
  `invalidate = 0`: every page index written by a commit with `last_txid < txid' ≤ txid`, ascending,
  without duplicates; empty when `invalidate = 1`), `meta page` (the exact meta-slot bytes that
  published `txid`).

The owner replies `invalidate = 1` when the incarnation differs from its own, when `last_txid` is 0,
greater than `txid`, or older than its retained window (§4), or when the exact list would exceed
65 536 entries. The client drops the listed indices (or its whole page cache), and when `txid`
differs from its current snapshot, reloads its catalog/interior skeleton from `meta` and invalidates
its plan caches (page-service.md §5.3–§5.4).

### 3.3 `read_pages` → `pages` (phase 2)

- `read_pages`: `txid u64`, `indices u32_list`.
- `txid` must be pinned by this connection, `1 ≤ count ≤ max_read_pages`, and every index must be at
  least 2 (meta slots come only from `read_begun`) and below the pinned snapshot's `page_count`.
  Otherwise the request is a protocol violation.
- `pages`: `pages page_list`, the current bytes at each requested index, in request order. They are
  the file's stored bytes (ciphertext under encryption — page-service.md §5.1); the client checks each
  page's CRC-32 when it decodes it, as for a local read. The one exception is an encrypted database's
  key block: for index 2 or 3 the owner answers with its held key-block copy, zero-filled to
  `page_size`, not the bytes at that page ([../fileformat/encrypted.md](../fileformat/encrypted.md) §5, §14).

### 3.4 `end_read` (phase 2, no reply)

`end_read`: `txid u64`. Releases one pin. Releasing a `txid` this connection has not pinned is a
protocol violation. Closing the connection (EOF) releases every pin it holds.

### 3.5 Write path (phase 3)

A write transaction holds the owner's writer gate from `write_begun` until its commit is published or
it ends. Its messages:

| Message | Body | Reply |
|---|---|---|
| `begin_write` | `incarnation id16`, `last_txid u64` (as `begin_read`), `lock_timeout_ms u64` (the client session's; 0 = no deadline), `flags u8` (bit 0: **relaxed** — the client's handle runs `synchronous = off`; bits 1–7 are 0) | `write_begun`: `incarnation id16`, `txid u64`, `invalidate u8`, `indices u32_list` (as `read_begun`), `reuse_grant bool`, `meta page`, `pending digest_list`, `reuse u32_list` |
| `commit_begin` | `txid u64` (the new one), `meta page`, `manifest_pages indexed_page_list` (the manifest overflow chain, in chain order) | none |
| `commit_pages` | `pages indexed_page_list` | none |
| `commit_end` | `flags u8` (bit 0: the commit changed the catalog; bit 1: the table set is unknown; bits 2–7 are 0), `tables string_list` (the table set) | `committed`: `txid u64` |
| `abort` | empty | none |
| `commit_status` | `txid u64`, `digest u64` | `commit_status_reply`: `status u8` (0 committed, 1 not committed, 2 unknown) |

**`begin_write`.** A read-only connection, or an owner whose own handle is read-only, answers
`25006` (non-fatal). A `begin_write` while the connection already holds or awaits the gate is a
protocol violation. The owner waits for the gate up to `lock_timeout_ms`, answering `55P03` (non-fatal)
on expiry, while it keeps serving the connection's other requests (§2). With the gate it pins its
committed snapshot for the connection — the **write pin**, counted like a read pin and released when
the write transaction ends — and replies with the same cache answer as `begin_read`, plus the reuse
grant: true when every pin on the database, the write pin included, is at or after the free list's
generation (page-service.md §6). The meta is the pinned snapshot's.

**The owner's batch.** Under `synchronous = off` ([validated-cow.md](../design/validated-cow.md) §4)
the owner's file may have a **pending set**: the body pages written since its durable floor, by the
owner's relaxed commits and by relaxed client commits alike. With the gate held, and before pinning,
the owner first waits for any cap flush in progress. Then:

- A begin_write **without** the relaxed bit gets a durable floor: the owner flushes any pending set, so
  the client plans exactly as under `synchronous = on`. `pending` and `reuse` are empty.
- A **relaxed** begin_write is not flushed. `pending` is the pending set, in ascending page order, each
  page with its manifest digest; it is empty when nothing is pending, and the client's commit then
  starts a batch. It always holds fewer entries than the batch cap, since a commit that reaches the cap
  is flushed before the gate is next granted. With a non-empty `pending` the reuse grant narrows to
  `reuse` (rule 3): the pages of the committed free list that were also on the floor's free list,
  ascending, at most the first **65 536** of them; `reuse` is empty when the grant is false or nothing
  is pending, and with nothing pending a grant covers the whole committed free list.

A failed flush poisons the owner, which stops serving. A relaxed client plans its commit as the owner
would plan one inside the batch: its manifest lists `pending` with its own pages (rule 2), it reuses
only the pages in `reuse` (rule 3), its free list excludes the pending pages (rule 4), and it never
lowers the high-water.

A connection that holds the gate may name the write pin's `txid` in `read_pages`.

**The commit.** The client sends `commit_begin`, every `commit_pages`, and `commit_end` back to back;
no other request may come between them on the connection. A delta's frames must fit `max_frame_length`:
the client splits body pages across `commit_pages` frames, and a delta whose manifest chain does not fit
one `commit_begin` cannot be committed (the client refuses it with `54000`). `txid` and every page
are checked against the owner state fixed at `begin_write`: the committed `txid` and page count, and,
under the reuse grant, the free pages of the committed free list (the **granted** pages). A page index
is **legal** when it is at least 2, below the new meta's page count, and either at least the committed
page count or granted. The **granted** pages are `reuse` when the write transaction began with a
non-empty `pending`; otherwise the committed free list under a grant, and none without.

- **Check A, at `commit_begin`, before anything is written:** `txid` is the committed `txid` + 1; the
  meta is one page that parses as a meta page of the file's format and page size, is of the file's
  variant (its `suite` byte is zero for a plaintext file and the file's suite for an encrypted one,
  encrypted.md §6: the owner writes an accepted meta to its slot, so the other variant's would leave
  the newest generation naming a layout its pages do not have), names `txid`, and has
  a page count no smaller than the committed one and a nonzero dirty count; `manifest_pages` is exactly
  the meta's manifest chain (its head, length, per-page header and ordinal, and chain CRC, as recovery
  checks them, format.md); the listed indices are strictly ascending, and include every `pending` page with its
  `pending` digest, and every other listed index is legal; every manifest page index is legal and
  not listed; and the listed pages include the catalog root and the free-list head. **From format
  v56** the catalog root need not be listed: the catalog is a tree, and a commit that changes no
  catalog entry does not write its root ([../design/catalog-tree.md](../design/catalog-tree.md)
  §3.4). The free-list head must still be. The dirty count stays nonzero: a client whose commit
  would write no tree page puts the catalog's database entry unchanged, which writes one leaf
  (format.md *Catalog*, *Commit* step 2), so a statement that changes nothing a page holds (a
  `setval` to the current value, `ALTER TABLE … ADD COLUMN IF NOT EXISTS` of a present column) still
  commits through a client.
  The manifest pages are then written.
- **Check B, for each `commit_pages` page, before it is written:** its index is listed, not a `pending` page, and not yet
  received, its page type is a body type (1–7; from format v56 2–7, type 1 being retired), its CRC-32 is valid, and its manifest identity
  (format.md *Commit manifest*) matches the manifest; in a plaintext file its header stamp (offset 2,
  format.md *Page header*) is also the low 16 bits of `txid`, since every page a delta sends is one
  its own commit wrote (a relaxed delta's `pending` pages, stamped earlier, never arrive). An
  encrypted page's stamp is sealed, so its manifest identity is the whole check there.
- **Check C, at `commit_end`:** every listed page that is not a `pending` page arrived, and the
  table set is well formed: its names strictly ascending by bytes (so without duplicates), each
  non-empty, and none at all when bit 1 is set.

When a check fails, the owner discards the rest of the delta and answers `commit_end` with a fatal
`08P01`; the write transaction ends with it. Pages already written are unreachable orphans (beyond the
committed high-water or granted free pages), and no meta is written. A `commit_begin`,
`commit_pages`, or `commit_end` from a connection without the gate is a protocol violation (but see
revocation below).

Check C passing is the **point of no return**: the owner writes the meta to the slot that does not hold
the floor (slot `txid & 1` unless a relaxed batch left the floor in the other slot). A write
transaction begun without the relaxed bit then executes the single durable barrier, whatever the
owner's own `synchronous` setting, and its meta is the floor. A relaxed one executes no barrier: its
listed pages join the owner's pending set. The owner publishes the commit (§4, §6.4) and answers
`committed`. When a relaxed client commit leaves the pending set at or above the batch cap, the owner
flushes next, before any maintenance commit, and that flush, like the begin_write flush, shrinks
nothing (format.md *Trailing truncation*). Only then does it release the gate, whatever happens to
the connection. A write or sync failure poisons the owner: it stops serving
(every connection closes) and its own handle refuses commits until reopened. A failure after check C
sends no error frame, since the meta may already be durable: the client sees a lost connection and
resolves the outcome (§6.4).

**The table set** is what the commit hook reports for the commit
([change-notifications.md](../design/change-notifications.md) §2.1): the tables and materialized
views whose rows the commit changed, sorted by bytes, and bit 0 its `schema_changed`. The owner
validates only its shape (check C), never its truth: a client could misreport its own commit's table
set, as it could misreport anything else a host does through its own handle, and the set decides
nothing in the owner but the events it reports. A client sends bit 1 with an empty list when it
does not know the set: the commit came through a path that did not compute one, or the list would
not fit `max_frame_length`. Bit 1 makes the commit's event an unknown-tables one, with
`schema_changed` true.

**`abort`** ends the write transaction: the write pin and the gate are released and any partial delta
is discarded. It is a protocol violation without a write transaction (unless revoked, below).

**Revocation.** A connection holding the gate that sends no frame for the owner's
idle-in-transaction timeout (page-service.md §11.1) is revoked: the delta is discarded and the write
pin and the gate are released. Its next write-path request reports `25P03` (non-fatal): `commit_end`
(any `commit_begin` and `commit_pages` before it are discarded), `begin_write`, or a `read_pages` naming
the revoked write pin's `txid`. An `abort` clears the revocation silently. The report clears it too,
so a client that is told of the revocation by a `read_pages` treats its write transaction as ended:
it sends no `abort` and no commit frame for it, which would name no write transaction (a protocol
violation), and fails the transaction's commit with `25P03` itself. From format v56 a commit reads
the catalog pages it edits, so a client's commit can be the first request to learn of a revocation.

**`commit_status`** resolves a commit whose acknowledgement was lost (page-service.md §8.4). The owner
first waits for any commit past its point of no return to be published, then answers from its
resolution window (§4): 0 when the window holds `txid` with this digest, 1 when it holds `txid` with
another digest or `txid` is above the committed `txid`, 2 otherwise. A commit's `digest` is CRC-64/ECMA-182
(the validated-COW manifest CRC, initial value 0) of the complete meta page the commit published —
in the encrypted variant with its CRC field (offset 32) and its 40-byte reserve zeroed, since the owner
reseals a client's meta for the slot it writes ([../fileformat/encrypted.md](../fileformat/encrypted.md)
§14) and the client holds the bytes it sent.

### 3.6 Ownership (phase 4); reserved codes

| Message | Body | Reply |
|---|---|---|
| `request_ownership` | empty | `ownership_reply`: `status u8` (0 the owner is yielding to this connection, 1 refused) |
| `snapshot_stream` | reserved: backup reads pages with `read_pages` (§6.6); the code is kept for an owner-side page stream, should SSH (phase 5) want one | — |
| `subscribe` | reserved (phase 7) | — |

`request_ownership` asks the owner to yield (page-service.md §8.2; the rules are §6.5). It is
answered at once; a connection that requests again while the owner is yielding to it is answered 0
again, and any other request during a yield or a close is refused. It needs no write transaction
and is allowed on a read-only connection.

### 3.7 `notice` and `error`

- `notice` (owner → client, `request_id` 0, code `0x7E`): `kind u8`, `connection_id u64`. Kinds: `1` yield begun,
  naming the requester's connection; `2` yield cancelled; `3` shutdown begun. Unused
  `connection_id` is 0. A notice answers no request; a client acts on it as §6.5 says and otherwise
  ignores it, and a notice of an unknown kind is ignored. Phase 4.
- `error`: `sqlstate sqlstate`, `message string`, `detail string`, `flags u8` (bit 0: fatal — the
  owner closes the connection after this frame; bits 1–7 are 0). It answers the request whose
  `request_id` it carries. A protocol violation is answered with a fatal `08P01` carrying the
  offending `request_id` (0 when the frame could not be decoded that far); the owner then closes the
  connection, which releases its pins.

### 3.8 Commit notices (phase 8)

A client whose host installed a commit hook asks its owner to tell it of commits as they land, so it
can report them while it is idle ([change-notifications.md](../design/change-notifications.md)
§2.2). One request, its reply, and an unsolicited frame:

| Message | Body | Reply |
|---|---|---|
| `watch_commits` | `flags u8` (bit 0: on; bits 1–7 are 0) | `commits_watched`: `txid u64` |
| `commit_notice` (owner → client, `request_id` 0, code `0x7D`) | `txid u64`, `flags u8` (as `commit_end`'s), `tables string_list` | — |

- **`watch_commits`** with bit 0 set makes the connection a **watcher**; without it, stops. It is
  allowed on any connection, read-only or not, at any time after `hello`, and repeating the current
  setting is allowed. The reply's `txid` is the owner's published version when the setting took
  effect: a watcher is sent a `commit_notice` for every reported commit published after it, and for
  none at or before it. Notices of commits after that `txid` may arrive before the reply itself, and
  after a stop, notices already queued may still arrive before the reply.
- **Reported commits** are the owner's own commits and its clients' client commits — not the
  maintenance commit that may follow one (§6.4), not a compaction, not an unchanged commit (which
  publishes nothing). A notice's `txid` is the commit's; its `flags` and `tables` are the commit's
  table set: a client commit's as its `commit_end` carried it, the owner's own as its hook reports it.
  The committing connection is not sent the notice of its own commit.
- **Order.** Notices are sent in commit order. The owner queues a commit's notice on every other
  watcher **when it publishes the commit**, under the lock that pins (§4), and a connection's queued
  notices are written before any reply written after them; so a watcher always receives the notice
  of a commit before any `read_begun` or `write_begun` whose `txid` is at or past it.
- **Backlog.** A watcher's unwritten notices never delay a commit: the owner queues them per
  connection and writes them apart from the committing path (the deterministic simulator writes them
  on the publishing thread right after the commit's acknowledgement, in connection-id order, so
  every step's frames are the same in every core; simulation-testing.md §14). When more than **256** are queued, they
  are replaced by one notice for the newest of them with bit 1 set and an empty list (the client
  reports one unknown-tables event for them all).
- A connection's watch ends with it. A client that reconnects (§6.5) watches again on the new
  connection; the commits it did not hear of in between are those after its last report and up to
  the new reply's `txid`, which it reports as one unknown-tables event.

## 4. Owner state

- **Incarnation id.** 16 random bytes an owner draws when it becomes owner, redrawn if all zero.
  It never changes during that ownership.
- **Invalidation window.** The owner retains the written-index sets of its most recent **256**
  commits (page-service.md §5.4): every index a commit wrote (dirty body, free-list, and
  manifest-overflow pages), the meta slots excluded: the pages its manifest lists, less the pending
  pages a relaxed commit's cumulative manifest carries from earlier commits of its batch. The window begins at the snapshot the owner
  recovered at open; a compaction resets it to the compacted snapshot, so every older `last_txid`
  receives `invalidate = 1`.
- **Pins.** Each connection's pins, its write pin included, are counted per `txid` and are part of
  the owner's reader watermark (transactions.md §8), exactly like a local reader's.
- **Resolution window.** The `(txid, digest)` pairs of the owner's most recent **256** published
  commits (its own, its clients', maintenance commits, and compactions), seeded at open with the
  committed meta slot and, when the other slot holds the commit just before it, that one too.
- **Watchers.** The connections watching commits (§3.8), each with its queue of unwritten notices.
- **Writer gate.** One gate per owned database, taken by the owner's own write transactions (after
  its in-process writer gate), by its compaction (without waiting), and by client write transactions.

## 5. Bundle entries and the endpoint

The coordination bundle ([locking.md](../design/locking.md) §3.1) gains two entries. Neither holds
database bytes, and neither is a lock.

### 5.1 The owner record: `<path>.lock/owner`

Written by every owner after it acquires `presence EX` and before it binds the endpoint (or, when not
serving, before it finishes opening). Written to `<path>.lock/owner.tmp-<incarnation hex>` and
renamed into place, so a reader never sees a torn record.

```text
owner_record := magic "JEDOWNER" | record_version u16 = 1 | flags u8 | uid u32 | incarnation id16
                | pid u32 | endpoint string | crc u32
```

- `flags` bit 0: the owner serves; bits 1–7 are 0, and a record with any of them set fails to parse.
- `uid`: the owner's numeric user id. A client running as another user does not connect and words its
  eventual `55006` as "owned by another user's process" (page-service.md §13).
- `pid`: diagnostic only; never used for liveness (locking.md §2 invariant 6).
- `endpoint`: the absolute socket path; empty when not serving.
- `crc`: CRC-32/IEEE of every preceding byte. A record that fails to parse is treated as absent.

A stale record from a dead owner can only mislabel an open-timeout error, never change an outcome:
`presence` is the only authority, and a client that finds no live endpoint keeps retrying until
`file_lock_timeout_ms`.

### 5.2 The endpoint

A stream socket (`AF_UNIX`), never in Linux's abstract namespace.

1. **Bundle.** `<path>.lock/uid-<uid>/endpoint`, when that path is at most **100 bytes**. The owner
   creates `uid-<uid>` with mode `0700` if absent and serves from it only if it is a real directory
   (not a symlink) owned by the owner's effective uid with mode exactly `0700`: permission bits
   `0700` and no setuid, setgid, or sticky bit.
2. **Runtime directory** (the path would be longer than 100 bytes, or the bundle directory failed the
   check above): `<dir>/jed-<first 8 bytes of the incarnation, 16 hex>.sock`, where `<dir>` is the
   first that exists and passes the same ownership and `0700` check: `$XDG_RUNTIME_DIR` (Linux),
   `$TMPDIR` (macOS, already per-user), then `/tmp/jed-<uid>`, which the owner creates with `0700`.
   If the result is still longer than 100 bytes, the owner does not serve and records `flags = 0`.

Only a `presence EX` holder may unlink a stale endpoint at its own path before binding. An owner
removes its endpoint when it closes. Directory search permission is the access control: the kernel
checks it on `connect`, so only processes of the owner's user can connect (page-service.md §13).

Windows serving is not yet specified (page-service.md §14): there `auto` is a non-serving owner
(`exclusive`, locking.md §1).

### 5.3 The stream transport (phase 5)

The same protocol, byte for byte, runs over any pair of byte pipes: a remote client reaches the owner
of a database on another machine through a child process's stdin and stdout — `ssh host jed pages
/path` (cli.md §3) — with no listening port. Framing, messages, and every rule above are unchanged;
the transport only replaces how a connection is made.

- **The client** runs the transport command once per connection. It never owns: there is no bundle
  on its side, so its election (§6.1) always finds a serving owner and "dials" it by running the
  command, and its re-election after a lost connection (§6.5) runs it again; `commit_status` (§6.4)
  resolves a lost acknowledgement through the new connection as through a local one. Its ownership
  preference is `never` whatever was asked. An open that cannot complete a `hello` before
  `file_lock_timeout_ms` fails `08006` with the transport's standard error; a fatal `error` answering
  the `hello` (`58P01` for a missing file, `0A000`, `53300`) is the open's error.
- **The client** sends the credential its open was given in every `hello` (§3.1), and keeps it for
  the handle's lifetime so that the `hello` of a reconnect carries it too.
- **The serving end** (`jed pages [--read-only] DBFILE`) reads the first frame, which must be
  `hello` (anything else is answered with a fatal `08P01`), takes the credential out of it, and sets
  its read-only flag when started with `--read-only`. Then:
  1. if the owner record (§5.1) names a serving owner of this user whose endpoint accepts a
     connection, it writes the rewritten `hello` (no credential; the read-only bit set with
     `--read-only`) to that endpoint and relays bytes in both directions until either side ends. The
     credential is discarded;
  2. otherwise it opens the database under `locking = auto` as an `ownership = yield` owner (read-only
     with `--read-only`), with the credential from the `hello` (an encrypted database opened without
     one fails `28P02`, with a wrong one `28P01`; a plaintext database offered one fails `28P03`), and
     serves the stream as one more connection of that owner, alongside its own endpoint. It exits when the stream ends. A `prefer` opener that asks for ownership gets it
     (§6.5), which ends the stream; the client's re-election reaches the new owner through a fresh
     `jed pages` (step 1). If the open makes it a client instead (another process won the election),
     it closes that handle and retries step 1;
  3. a failure to open is answered with a fatal `error` frame for the `hello`.
- Every core has the client (Rust `Database::open_remote`, Go `OpenRemote`, TS
  `openRemoteDatabase`); only Rust has the serving end (`jed pages`). The owners it relays to may be
  any core.

## 6. Roles under `locking = auto` (phases 2–4)

The behavior every core implements for the read path, the write path, and handoff. It is host state, so the real-process corpus
(`spec/conformance/process/`) and the corpus-through-a-client run (§7) check it, not byte fixtures.

### 6.1 Election at open

1. Resolve the path and prepare the bundle exactly as a coordinated open does (locking.md §3.1),
   including the process-local duplicate-open check and the hard-link rejection. Take `arrival SH` and
   validate the marker.
2. Loop until `file_lock_timeout_ms`:
   - Try `presence EX` without waiting. On success the opener is the **owner**: it releases `arrival`
     and opens the file (recovery, and the stabilization a writable handle performs).
   - Otherwise read the owner record. If it parses, names this process's uid, and is serving,
     connect to its endpoint and send `hello`. On `hello_ok` the opener is a **client**: it releases
     `arrival` and closes its bundle handles (a client holds no bundle lock, page-service.md §4.2). A
     refused `hello` (`0A000`) fails the open; a failed connect or a dropped connection is retried.
   - Pause briefly and repeat.
3. On timeout fail `55006` naming the path, adding "owned by another user's process" or "owned by a
   non-serving process" when the last record read said so.

An opener whose ownership preference is `never` (§6.5) skips the `presence EX` try and fails `55006`
when no owner answers. A `hello` refused with `53300` (the owner's connection limit, §6.5) fails the
open at once, like `0A000`.

`create` under `locking = auto` takes `presence EX` with the exclusive acquisition loop and is the
owner, whatever its ownership preference. A client whose owner exits re-elects (§6.5). A file
attachment runs this election on its own file (§6.6).

### 6.2 The owner

- After opening, it draws its incarnation, records the committed meta page (the slot whose `txid` is
  the committed one), writes the owner record, binds the endpoint (§5.2), and accepts connections,
  each served concurrently with the owner's own sessions.
- Each owner commit of the main database publishes, together with its new root and under the same
  lock that orders reader pins against publication, the commit's meta page and its written indices
  (§4). A begin_read therefore always returns a meta page and invalidation list consistent with the
  snapshot it pins.
- A connection's pins count in the owner's reader registry, so they hold back free-page reuse,
  in-commit reclamation, and compaction (`55006` while any client pins) exactly as local readers do.
- Pages are read from the file at their index; the owner may use a separate read handle so a page
  read never waits for its own commit's barrier. Compaction resets the window (§4).
- It answers `request_ownership` as §6.5 says, and reserved requests with a fatal `08P01`.
- On close it drains (§6.5), stops accepting, closes every connection (clients see EOF), and removes
  its endpoint and owner record before releasing `presence`.

### 6.3 The client

- Its pager's byte store serves page indices 0 and 1 from the meta page of the version it adopted, and
  every other page through `read_pages` (or from the commit in progress, §6.4). It trusts that meta (no
  manifest re-validation; page-service.md §5.3); each page's own CRC-32 is still checked on decode. Its
  handle is read-only exactly when its connection is.
- **Read begin.** At each read begin that pins a snapshot for a local reader (a read-only session's
  first read, `BEGIN READ ONLY`, and the like), a client sends `begin_read` with its cache's incarnation and adopted `txid`. It drops the listed
  indices (or, for `invalidate = 1`, its whole page cache) from its buffer pool; when the reply's
  `txid` is newer than its adopted one (or the cache was invalidated wholesale) it adopts the meta,
  reloads its catalog/interior skeleton, and invalidates its plan caches. Read begins and adoptions
  are serialized, so the cache always corresponds to exactly one adopted version.
- **Pin discipline.** Besides its write pin (§6.4), a client holds exactly one owner pin on each
  version a local reader pins, and no other: an idle client pins nothing, so it never holds back compaction. A read begin's
  `read_begun` pin is kept for the local reader it begins: no `end_read` for that version may be sent
  between the reply and the local reader's registration, even if every other local reader of the
  version ends in between. When the reply duplicates a pin already held, the client sends `end_read`
  for the duplicate at once. A writer's begin sends `begin_write` instead and holds the write pin (§6.4). When a
  version's last local reader ends, the client sends `end_read` for it. `read_pages` names the newest
  version the client holds a pin on (the write pin included), chosen and sent while no `end_read`,
  `abort`, or `commit_end` releasing that version can overtake it on the connection: page counts only grow between compactions and a pin blocks compaction, so the
  newest pinned version bounds every page of every older pinned one.
- Requests from the process's sessions share the connection; replies are matched by `request_id`
  (§2), so a writer waiting for the gate never stalls a reader's page fetch. A lost connection fails
  every waiting request, and every later one, with `08006`.
- Closing the client closes the connection; the owner releases its pins at EOF.
- `end_read` and EOF are asynchronous: the owner releases a pin when it reads them, which may be a
  moment after the client's reader ended. So another process's compaction right after that can
  still fail `55006` (compaction never waits); a caller that needs it retries.

### 6.4 The write path (phase 3)

- **Begin.** A client's write transaction (an autocommit write, a writable `BEGIN`, a write session)
  takes the process's in-process writer gate, then sends `begin_write` with the session's
  `lock_timeout_ms`. It applies the cache answer like a read begin (dropping pages, adopting a newer
  version), so the transaction starts from the owner's newest commit, and records the reuse grant.
  Local writers of one process wait on the in-process gate as today.
- **Commit recipe.** The client builds the commit with the ordinary validated-COW recipe
  ([validated-cow.md](../design/validated-cow.md)) over its store, with two differences: it never
  reclaims (no reachability walk, no forced compaction for `max_storage_bytes`; the free list it
  persists is the committed one minus the pages it reused), and it reuses free pages only under the
  reuse grant. Its writes collect in the store, and the store's sync sends them as the delta: the meta
  and the manifest chain in `commit_begin`, every other page in ascending index order.
  After its commit the client's free list is the one the file holds, as its owner reads it. A commit
  whose list comes to a single page writes no free-list chain
  ([incremental-reclaim.md](../design/incremental-reclaim.md) §3.5: a chain page for one entry is
  not worth it) and a writer alone keeps that page in memory; a client does not, because its owner
  will not grant a page the file's list does not hold. The page stays unlisted until the owner's
  next rebuild.
- **Outcome.** `committed`: the client adopts its own commit as its current version (no other commit
  came between its base and it) and publishes it to its sessions. `25P03` or `08P01`, a send that fails
  before `commit_end` was written, or a refusal before sending: not committed; the transaction fails
  with that error and the handle stays usable unless the connection is lost. A connection lost after
  `commit_end` was written: the client reconnects to whichever process owns the database (the owner
  record) until its open timeout and asks `commit_status`. Committed: the commit succeeds; not
  committed: it fails `08006`; unknown, or no owner answered: `08007`. Phase 4 runs this search as the
  re-election of §6.5.
- **Rollback.** A write transaction that ends without a commit reaching the owner sends `abort`.
- **Owner publication of a client commit.** At the point of no return the owner writes and syncs the
  meta, then, under the lock that orders pins against publication, records the new page count and
  free list (read from the committed free-list chain), the commit's meta and written indices (the
  listed pages and the manifest pages) in its invalidation window, and its resolution pair. Its own
  sessions adopt the commit's catalog at their next transaction begin, never in the commit path, so
  nothing a client commits can fail after it is durable (page-service.md §7); a transaction whose begin
  cannot adopt it (a collation this owner lacks, say) fails alone. After acknowledging, still holding
  the gate, the owner adopts the catalog itself and, when the commit left more leaked pages than the
  backstop threshold (format.md *Reclamation*: dead pages no free list holds, which a client commit's
  orphans are, past `compact_min_pages` and `live_pages / leak_den`; or the reclamation state
  unknown), or a free trailing run, and no pin is older than the next `txid`, runs a **maintenance commit** (page-service.md §6): the unchanged snapshot committed at the
  next `txid` with in-commit reclamation — it rewrites the catalog chain and the free list (from
  format v56 the free list only: an unchanged catalog tree writes no page). An owner
  whose service runs off its engine thread (TS) hands the held gate to the engine thread, which adopts
  the catalog and runs the maintenance commit at its next event-loop turn, transaction begin, or gate
  wait, then releases the gate; until then client writers wait for the gate.
- **Compaction** takes the gate without waiting (`55006` while a client holds it) and first adopts any
  client commit. A client cannot compact (`55006`: another process owns the file).
- **Test hook.** Each core exposes a test-only call that makes a serving owner drop the connection
  instead of acknowledging its next client commit, after the commit is durable, so the real-process
  corpus can exercise `commit_status` resolution.

### 6.5 Handoff (phase 4)

How ownership moves between processes (page-service.md §8): promotion when the owner leaves,
yielding to a preferred process, the graceful close, and the owner's limits.

**Options.** Every opener has an ownership preference (page-service.md §8.2): `prefer` (the
default), `yield`, or `never`. An owner reads its limits from its own handle's options (§11.1):

| Option | Default | Meaning |
|---|---|---|
| yield grace | 5000 ms | how long a yielding owner lets running transactions finish |
| shutdown grace | 30000 ms | the same, for a graceful close |
| idle-session timeout | 0 (off) | a connection idle this long between transactions is closed |
| maximum connections | 0 (unlimited) | further `hello`s are refused with `53300` |
| idle-in-transaction timeout | 60000 ms | §6.4 |

A client keeps its limits for the day it becomes owner. A `0` turns a timeout off.

**Roles change between transactions.** A process's role (owner or client) changes by promotion,
reconnection, or yielding. Each change installs fresh storage for the main database: a new connection
and an empty page cache for a client (reusing the cache is a later optimization), the local file for an
owner. Every transaction begun under the previous role (an explicit read or write block, a read-only
session's pinned snapshot) fails `08006` at its next statement and at `COMMIT`, without publishing; a
`ROLLBACK` succeeds. A cursor of the old role that reads only cached pages may finish; any page it would
fetch fails `08006`. Autocommit statements and transaction begins run on the current role. A role
change never waits for the old role's transactions: their commits check the role, under the lock that
orders commits, before they write.

**Re-election.** A client whose connection ends (end of stream, a write or read error, or a fatal
error frame) re-elects: it runs the §6.1 loop again under its open timeout (it keeps its process-local
path claim). It starts at once where the core can work in the background (Go and Rust; TS on its
event loop when the engine thread is idle) and at the latest at the next transaction begin. While it
runs, a transaction begin waits for it. It ends in one of three ways:

- **Promotion.** The client takes `presence EX` (it skips the try when its preference is `never`, or
  while a handoff pauses it, below). Under `arrival SH` it validates the marker, as at open, then opens
  the file as an owner opening it does: recovery, and the stabilization a writable handle performs
  (validated-cow.md §3). It draws a new incarnation, records the committed meta, seeds its windows from
  the recovered meta slots (§4), writes the owner record, and binds and serves (§6.2). Its committed
  state becomes the recovered one.
- **Reconnection.** It connects to the owner the record names and completes `hello`. Its next begin
  sends the new owner an incarnation it does not know, so the whole cache is invalidated (§3.2).
- **Failure.** The open timeout passes with neither. Every request fails `08006`; the next
  transaction begin re-elects again.

A transaction begin (`begin_read` or `begin_write`) that fails `08006` because the connection ended
before the begin was answered had not started a transaction: the client re-elects and sends the begin
again under its new role. So does a begin sent while a draining owner leaves it unanswered (below). A
client whose transactions were all between requests continues transparently.

**Resolving a lost commit.** The §6.4 search for an unacknowledged commit is this re-election. If it
promotes the client, the client answers its own question from its resolution window, as an owner
answers `commit_status`. If it reconnects, the client asks the new owner. If it fails, the commit fails
`08007`. A commit resolved as committed is durable, but the process does not publish its own copy of
it: its new role's committed state (the recovered or reconnected one) already holds it. A reconnected
client's is the version the commit's finish left its owner at, or a later one (§3.1): the commit's
own, or one past it when the owner followed it with a maintenance commit.

**Asking for ownership.** A client sends `request_ownership` in two cases:

1. Its preference is `prefer` and the owner's `hello_ok` reports a `yield` preference (bit 2). It
   sends the request right after `hello`, at open and after each reconnection, and does not wait for
   the outcome.
2. A write transaction begins while the owner is read-only (`hello_ok` bit 1). Unless its preference is `never`, or
   this user cannot open the file read-write (the client opens it read-write and closes it unused,
   before asking), it requests ownership and waits for the handoff under its session's
   `lock_timeout_ms` (`55P03` on expiry; `0` waits without a deadline). When the wait ends with this
   process the owner, the write transaction begins as an owner's; when it ends with another owner, the
   client sends `begin_write` to it. The two exceptions keep today's answer, `25006`.

The owner answers 0 and yields when its preference is `yield` or its own handle is read-only, and it
is neither yielding nor closing. It answers 1 otherwise, so two `prefer` processes never yield to each
other.

**Yield.** An owner that answered 0:

1. Sends `notice` kind 1, naming the requester's connection, to every connection.
2. Drains (below) for its yield grace.
3. Releases ownership (below) and re-elects as a client, paused (below).

If the requester's connection ends before step 3, the owner cancels the yield: it sends `notice` kind 2
to every connection, admits transactions again, and answers the begins it left unanswered.

**Handoff pause.** A client that receives `notice` kind 1 naming another connection, and the yielding
owner itself, skips its `presence EX` tries for **2000 ms** after its connection ends, so that the
requester, which does not pause, takes ownership. During the pause the client still reconnects to any
owner the record names. `notice` kind 2 lifts the pause. If the requester dies after the release, the
pause expires and ordinary re-election picks an owner.

**Draining.** A draining owner stops admitting transactions. Its own sessions' transaction begins wait
until the drain ends and then run under the process's role at that point. A client's `begin_read` or
`begin_write` is left unanswered; the connection keeps serving that client's other requests, so its open
transactions can finish. Running transactions are the owner's own (its reader pins and its writer) and
every connection's pins, write transaction, and commit. The drain ends when none is left or its grace
has passed. A client commit past its point of no return always completes.

**Releasing ownership.** The owner closes every connection (clients see end of stream, so their open
transactions fail `08006`), waits for any client commit past its point of no return, and ends its own
role: every transaction its sessions began fails `08006` at its next statement, an own commit already
writing finishes first, and its storage refuses further access, so the process no longer reads or
writes the file. It removes its endpoint and owner record, closes the file, and releases `presence`.

**Graceful close.** Closing a serving owner sends `notice` kind 3 to every connection, drains for the
shutdown grace, and releases ownership. Only its clients' transactions are waited for: the host closing
the handle ends the owner's own sessions, as before. A client ignores kind 3; it re-elects when the
connection ends.

**Owner limits.** A connection with no pin, no write transaction, and no begin waiting for an answer
that sends no frame for the idle-session timeout is closed without an error frame; its client
re-elects as after any lost connection, so it reconnects (and may be closed again after the next idle
period). When the owner already serves the maximum number of connections, a
further `hello` is answered with a fatal `53300` (PostgreSQL's `too_many_connections`). The opener's
election fails at once; a re-electing client keeps trying until its open timeout.

**Test hook.** Each core exposes a test-only call that reports a handle's role: `owner`, `client`, or
`none` (not under the page service), and the same for one of its file attachments (§6.6). The
real-process corpus uses it.

### 6.6 File attachments

A file attachment (attached-databases.md §4) under `locking = auto` is a database of its own under the
service (page-service.md §5.5). The wire protocol is unchanged: an attachment's connection is an
ordinary connection to the attached file's owner.

- **Election.** Attaching runs the §6.1 election on the attached file, under the attachment's
  `file_lock_timeout_ms` and with its read-only mode: the attaching process becomes the file's owner,
  serving it, or a page client of whichever process owns it, whether that process has the file open as
  its main database or as an attachment. The attachment then has its own role, connection, reader
  registry, resolution window, and handoff (§6.5), independent of main's and of every other attachment's:
  each re-elects, promotes, yields, and drains on its own. When main is under the page service, the
  attachment takes main's ownership preference and owner limits; otherwise the defaults. The
  process-local duplicate-open check covers attachments as it covers opens (`55006`).
- **Reads.** Every read begin that pins a snapshot for a local reader (§6.3) also pins each such
  attachment's newest snapshot through its own role — an owner adopts its clients' commits, a client
  sends `begin_read` — and the reader's end releases those pins, so each attachment's watermark counts
  the reader. A read-only session pins them, like main, at its first read. There is no common commit
  point across databases owned by different processes; a reader's view of each is that database's
  newest commit at its begin.
- **The writer gates.** A writable transaction takes the process's in-process writer gate, then the
  writer gate of main (when main is under the page service) and of every read-write such attachment,
  whether or not the transaction will write it, **in byte order of the resolved real paths** the
  elections used. Each gate is the owner's own gate when this process owns that file, otherwise
  `begin_write` to its owner (§3.5). Every process orders the same paths the same way, so no wait cycle
  forms across owners. Each wait is bounded by the session's `lock_timeout_ms` (`55P03`); a failed
  wait releases the gates already held in reverse order. A read-only attachment is pinned at the write
  begin instead, as a reader would pin it. Attaching and detaching change only this process's handle,
  so they take only the in-process gate and never wait for another process's writer.
- **Commit.** An attachment's commit runs through its role, under the gate its transaction holds: the
  owner's validated-COW commit, or a client's `CommitDelta` with the §6.4 outcome rules, its lost
  acknowledgement resolved by the attachment's own re-election. A transaction still writes at most one
  durable database (attached-databases.md §5).
- **Durability.** An attachment follows its handle's `synchronous` setting (validated-cow.md §4). Its
  floor and pending set are its own file domain's, independently of main: the attachment's owner
  flushes the attachment's pending batch before granting its gate to a client whose handle is not
  relaxed, and that flush shrinks nothing; a relaxed client's `begin_write` to the attachment's owner
  carries the relaxed bit, receives the attachment's pending set, and commits into its batch (§3.5). Trailing truncation of the attached
  file follows the owner rules of page-service.md §6: only its owner's own commits truncate, and a
  client committing to the attachment through its owner never does.
- **Role changes.** A transaction that pinned an attachment, or took its gate, under a role the
  attachment no longer has fails `08006` at its next statement and at `COMMIT`, as §6.5 says for main.
- **Compaction** of an attachment is its owner's (§6.4): a client's fails `55006`.
- **Detach and close** end the attachment's role: an owner drains its clients for its shutdown grace and
  releases ownership, and a client closes its connection (§6.5). Detaching a pinned attachment is still
  `55006`.

### 6.6 Backup (phase 6)

A backup (page-service.md §9) copies the main database's committed snapshot into a new file. It is a
reader: every role runs the same steps, reading pages through its own pager (an owner, or a handle not
under the page service, from its file; a client through the owner).

1. **Pin.** Begin a read as a local reader does (§6.3: a client sends `begin_read` and keeps the pin
   for the backup), and take the meta that published the pinned version `v`: the slot `v & 1` (or the
   other) whose `txid` is `v`. A client's slots are its adopted meta. When neither slot carries `v` —
   two commits overwrote it after the pin — release the pin and pin again.
2. **Write** `<dest>.jedtmp` (the destination must not exist: `58P02`), then sync it unless the handle
   skips fsync, rename it to `<dest>`, and sync the directory. Any failure removes the temp file and
   releases the pin.
   - **Compacted:** the from-scratch image (format.md) of the pinned snapshot at `txid = v + 1`.
   - **Page-identical** (a file database only; an in-memory one is `0A000`): load the catalog and the
     interior skeleton at the pinned meta, as an adoption does, noting every GiST R-tree page the load
     reads. The **backup set** is the catalog chain from the meta's root (from format v56: every node
     of the catalog tree from the meta's root, and every overflow page its leaves reference), every node of every table and
     B-tree/GIN index tree, every overflow page a leaf of a table with spillable columns references,
     and those GiST pages; its size must equal the meta's live count (`XX001`). Add the free-list chain
     from the meta's head (`page_type 7` pages; `XX001` otherwise). Copy each page of the set, in
     ascending index order, to `index × page_size`, checking its CRC-32 (`XX001`); a client reads them
     with `read_pages` batches of up to `max_read_pages` indices, naming its newest pinned version as
     always. Every other index below the meta's page count stays zero; when the last index is not in
     the set, a zero page is written there so the file spans the page count. Both meta slots get the
     **bootstrap meta** of the pinned meta: the same magic, version, page size, `txid`, root, page
     count, free-list head, and live count, every manifest field and every byte from 64 on zero, and a
     fresh CRC (validated-cow.md §1).
3. **Release** the pin.

The page-identical copy opens as the source did at `v`: the same page numbering, catalog, free list,
and live count. Its zero pages are unreachable, and none is on the free list except as the target of
a later reuse, which overwrites it. A compacted backup and a page-identical one taken by different
cores of the same history are byte-identical (the from-scratch image is a format.md contract, and the
copied pages are the owner's file bytes). A backup changes nothing in the source: it writes no page
of the database, takes no writer gate, and its pin is an ordinary reader's.

## 7. The corpus through a client

`mise run conformance:service` runs the SQL corpus with each core as a page client of another core's
owner (Rust→Go, Go→TS, TS→Rust, as client→owner). It is the disk storage mode (conformance.md §3)
with the owner out of process: the harness creates the database under the default `locking = auto`, hands it to
the other core's owner actor, and runs **every record, writes included,** on a page client, reopening a
fresh client handle and session before each record as the disk mode reopens its handle. Rows, errors,
plans, and costs must match the corpus exactly, because page reads are logical cost units. Files
skipped in disk mode are skipped here too.
