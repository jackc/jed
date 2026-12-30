# Validated copy-on-write commits

The v33 durable commit protocol writes each dirty body page once, publishes its root
with a manifest of the expected page contents, then executes **one durability barrier**.
Recovery validates the manifest before accepting the root. This replaces the former
body-sync/meta-sync ordering protocol without introducing a WAL or redo copies.
The byte contract is [fileformat/format.md](../fileformat/format.md); the motivating
measurements remain in [durable-commit-experiments.md](durable-commit-experiments.md).

## 1. Commit and recovery

A file reader can reuse a page buffer after checking a listed page, keeping any
manifest overflow page separate while reading its entries. A host with windowed
reads may combine adjacent pages in the same bounded window. It consumes checks
and errors in manifest order, retrying individually on a failed combined read.
Every listed page still undergoes the same validation.

An unchanged database domain never enters this protocol, including recovered-generation
stabilization. A no-op writable transaction does no writes or barriers; the next actual write
still performs every required stabilization and commit barrier (transactions.md §2.1).

An ordinary incremental commit performs:

1. Allocate and encode dirty tree, overflow, catalog, and free-list pages while preserving
   the previous snapshot and its recovery dependencies.
2. Write those pages to their final locations. Record each page's manifest identity -- since v53 its
   own header CRC-32, copied (an encrypted page's CRC-32 of its ciphertext); through v52 a
   CRC-64/ECMA-182 of the complete encoded page (format.md *Commit manifest*). Sort the
   `(page, digest)` entries by increasing page number.
3. Write any manifest overflow pages. Small manifests fit entirely in the unused part of
   the existing meta page; large transactions use a page chain, without a fixed manifest
   capacity or a reserved region outside the ordinary allocator.
4. Write the alternate meta slot, including the new catalog root, logical high-water,
   free-list head, inline entries, and an identity digest of the overflow chain.
5. Execute the host's existing durable `sync`. Only after success publish the in-process
   snapshot and acknowledge the commit.

**File growth during a synchronous commit.** A local store that supports extending
positioned writes and a full growth barrier may combine preallocation and publication
([pager §7](pager.md#7-durable-commit-preallocation-the-metadata-free-body-sync)).
Write the body in the usual order, before planning reclamation, then write the
free-list and manifest pages. These pages supply the actual contents of the extension.
Before the meta write, fill only the remaining geometric slack with zeros. Use the
full host barrier at step 5 when growing, covering the length, allocation and contents.
Keep the existing stabilization (§3), directory sync, publication lock, failure
handling and post-barrier shrink. Relaxed commits, page clients and stores without
this capability still reserve space before writing and can pay an extra growth flush.

No prior candidate depends on the extension. A crash can leave a short file,
unwritten gaps or only part of its tail. The existing length and manifest checks
reject an incomplete candidate and the fallback remains usable. A surviving complete
candidate can be chosen even if the unreferenced slack did not reach disk. As with
other writes, an I/O error requires recovery before another commit. Growth changes
no page IDs, manifest entries, charges or logical file bytes.

Opening validates the two meta candidates in descending transaction-id order (slot 0
wins a tie). A candidate is usable only when its entire meta checksum, descriptor shape,
overflow chain identity, and every listed page digest match. Inherited pages need not be
rehashed: they were durable before this writer began. Only the current dirty set is new.
Reading and hashing happens through the pager, one page at a time, rather than loading the
database into a recovery buffer. Recovery does not replay or copy body pages.
After selecting a complete candidate, ordinary catalog/free-list decoding can still reject
invalid logical contents with `XX001`, without retrying an older generation. For example,
a checksummed free list that names a protected manifest dependency is corrupt. Recovery
validation proves write completeness, not full semantic database consistency.

| Surviving state after a crash | Decision |
|---|---|
| Torn meta or incomplete descriptor chain | Try the preceding candidate |
| Complete descriptor, missing/torn/stale dirty page | Try the preceding candidate |
| Complete descriptor and all expected pages | Accept this generation |
| Neither candidate validates | `XX001` |
| Host read fails with an I/O error | Propagate the I/O error |

A readable but unacknowledged complete transaction can be recovered as committed. This
is the ordinary indeterminate outcome of a crash during commit. Corruption of a latest
commit's dependency after acknowledgment is indistinguishable from incomplete persistence:
recovery can select the preceding snapshot in that case too. The checksum guarantee is
accidental corruption/torn-write detection, not authentication or immunity to collisions.

Whole-file `create` and `to_image` write **bootstrap meta** with zero manifest fields;
the same rule applies to atomic file compaction ([api.md](api.md) §2.6), which writes the image at `txid + 1`. They already publish a complete independently durable image; they need no
incremental dependency manifest. Both slots carry the same bootstrap root. The exact-version
format break rejects all pre-v33 readers/writers; there is no mixed-version migration.

## 2. Reuse proof and deterministic allocation

A root alone does not identify every dependency of its manifest. Dirty pages that became
orphans during serialization, free-list pages, and manifest overflow pages must survive
until another generation succeeds, even if no live tree references them.

The committed free list therefore excludes **every page written by that commit**, including
its free-list and manifest pages. The existing reclamation walk already treats all freshly
written tree/catalog/overflow pages as live. Manifest allocation extends that invariant.
The next commit allocates only from that persisted free list or the high-water, subject to
the existing reader watermark and process-presence rules. It cannot overwrite its fallback's
recovery dependencies. It puts old dependencies into its *new* free list — every commit lists its **orphans**, the pages
reachable from its fallback that it no longer reaches, including the fallback's free-list and
manifest pages (format.md *Reclamation*) — but never reuses them itself; they become reusable only
by a subsequent commit, when the meta slot that required them is replaced.
No metadata checkpoint is required to permit normal reuse.

**Trailing truncation** ([fileformat/format.md](../fileformat/format.md) *Trailing truncation*)
follows the same proof. It removes only pages of the safe remaining free list, which are dead at
the fallback and listed in no manifest, so a page the commit draws from the lowered high-water
overwrites nothing either candidate needs. The file is shortened only **after** the final barrier,
and that order is load-bearing: a candidate whose `page_count` exceeds the file's length is not
usable (open skips it), so a shrink that reached the disk before the new generation was durable
could leave neither candidate valid. After the barrier the new generation is durable and references
no page at or above its own `page_count`; the shortened file may retire the fallback candidate
early, exactly as the next commit's meta write would. Under `synchronous = off` both the lowering and
the shrink follow the batch rules of §4.

Manifest pages use safe free pages before extending the file. Always appending them would
grow even a repeatedly updated tiny database. Free-list serialization and manifest size
depend on one another, so all cores use this monotone planning algorithm:

1. Begin with `M = 0` reserved manifest pages.
2. Reserve `M` page ids from the safe remaining free list in ascending order, then from the
   high-water if necessary. Exclude those ids from the prospective persisted free list and
   the safe pool used to serialize that list.
3. Run ordinary free-list serialization. Let `N` be the number of dirty body pages plus
   the resulting free-list pages, `I` the inline manifest capacity (format.md *Commit manifest*:
   `floor((page_size - 64 - 10·cap) / 8)` in a plaintext v53 file), and
   `O = floor((page_size - 32) / 8)`.
4. Set `required = ceil(max(0, N - I) / O)`. If `required > M`, retry the plan with
   `M = required`. Otherwise keep the plan. Do not shrink `M`.

Reservation may reduce the free-list page count. Consequently a final overflow page may
have zero entries; the reserved chain still has exactly `M` pages, maximal prefix filling,
and valid headers/digests. Checked arithmetic must reject page-count/size overflow before
issuing writes. A page client plans its commit with this same algorithm, using the persisted
free list only under the owner's reuse grant ([page-service.md](page-service.md) §6).

The durable algorithm produces the same allocation and bytes with fsync disabled, and
can be exercised over a MemoryBlockStore in tests. Ephemeral in-memory databases and temporary
domains may retain their existing bootstrap-meta path; they have no crash-recovery obligation.
Durability is intentionally absent when the host disables synchronization; logical SQL results,
types, and cost remain unchanged. Physical checksums and recovery reads are not SQL cost units.

## 3. Process crashes, failure, and multiple processes

Validation establishes readable completeness, not durable completeness. After a process
crash, the kernel cache can contain all of a failed commit even though a machine crash would
lose some of it. A writable opener therefore stabilizes an adopted incremental generation
(nonzero manifest entry count) with a durable sync **before the first new write**.
A zero-manifest bootstrap image is already independently durable (§1), so it needs
no additional data-file stabilization barrier. Its directory entry still follows
the separate first-write rule below. Otherwise a later transaction could overwrite
the only actually durable fallback, then a power failure could lose both generations.

This rule also applies to a process that becomes owner, by election or promotion
([locking.md](locking.md) §4), and adopts a generation a previous owner wrote. It must
stabilize that generation before writing again. A read-only adoption does not require a sync; adopting it cannot silently mark it
safe for a future writer. A locally acknowledged generation is already durable and does
not need a stabilization flush on every transaction.

The same reasoning covers the file's **directory entry**. Compaction and `create` replace the
file by renaming a synced temp file over it and then syncing the directory
([api.md](api.md) §2.6). A process that dies between the rename and the directory sync leaves
the new file readable but its entry not durable: the next opener adopts it, and a later power
failure can revert the rename and bring back the older file, losing every commit made since —
syncing the file itself never makes its directory entry durable. So the first durable commit
after each open syncs the database's directory, once, before any write (best effort, like
every directory sync; skipped under `fsync=off`). This applies to every commit path: an
owner's own, a page client's (which the owner writes), and an attachment's. The deterministic simulator found this gap
([simulation-testing.md](simulation-testing.md) §14).

Any write/sync failure poisons the storage handle: no later commit may continue from an
assumed prior root. Close and reopen through recovery. An owner whose storage fails stops
serving and closes before releasing `presence EX` ([locking.md](locking.md) §2). This applies
to the owner, uncoordinated, and attachment commit paths alike.

Writer admission rejects an already failed handle before serialization can read inherited
pages. Serialization and manifest planning run before starting the storage commit:
an encoding/size error discards the working snapshot without poisoning the pager.
Only after preparation succeeds does the writer arm the commit guard and stabilize any adopted
generation, before its first allocation or write. A failed stabilization or any later failure
keeps the guard armed until reopen. Ordinary SQL transaction rollback rules still apply.

Multiple processes do not change the commit recipe: pages 0 and 1 remain the discovery
location, and every commit to the file is written by its owner, so no transaction begin
re-reads meta. A page client's commit is validated by the owner before it is written
([page-service.md](page-service.md) §5.6). The owner's fast path retains zero foreground
coordination syscalls and zero per-transaction meta reads.

## 4. Batched durability (`synchronous = off`)

Under the relaxed `synchronous` mode ([transactions.md](transactions.md) §9) a commit is atomic and
visible as soon as its meta is written, but its durable barrier is deferred: one later barrier, a
**flush**, makes a whole run of commits durable at once. The protocol above needs four extra rules,
because the meta of a commit that is not yet durable must not overwrite the only durable fallback,
and the manifest of the newest meta must vouch for every page written since that fallback.

Each durable file domain (the main file, each writable file attachment) keeps two facts in memory:

- the **floor**: the newest generation known durable, and the meta slot that holds it;
- the **pending set**: the page id and manifest identity of every body page (tree, catalog, overflow,
  GiST, and free-list pages — never meta or manifest pages) written by a commit after the floor.

The rules bind every commit that begins with a non-empty pending set, whatever its own handle's
setting: under the page service a batch may hold a relaxed client's pages while the owner runs
`synchronous = on`, and the owner's next commit then plans inside the batch and ends it with its
barrier ([page-service.md](page-service.md) §6). The rules:

1. **Slot.** A commit writes its meta to the slot that does **not** hold the floor. When nothing is
   pending, the floor is the previous generation, so this alternates exactly as `txid & 1` does under
   `synchronous = on`; while commits are pending, every one of them overwrites the same non-floor
   slot. At open the floor slot is the slot of the selected candidate, or slot `txid & 1` when both
   slots fully validate, including their manifests, and carry the selected `txid` (`create`,
   compaction). A matching header alone never makes an incomplete sibling the floor. An adopted
   generation is stabilized before the first write (§3), so it is the floor by then.
2. **Cumulative manifest.** A commit's manifest lists the pending set plus its own dirty pages, in
   page order. A meta that validates therefore proves every page written since the floor that it
   could depend on, not only its own.
3. **Reuse only what the floor had free.** The first commit of a batch — one that begins with
   nothing pending — plans exactly as under `synchronous = on`, and records the free list it starts
   from: the floor's own free list, which excludes the floor's dependencies (§2). A commit that begins
   with a non-empty pending set may reuse a page — for tree, catalog, overflow chain, GIN posting
   run, GiST, free-list chain, or manifest — only if that page was on the recorded list; the free list
   is scanned in ascending order and every other free page is skipped and stays listed, then the high-water serves the rest. A page freed
   during the batch may still be live in the floor, so it waits for the next batch. Since a page
   reused in the batch becomes pending, and pending pages never return to a free list (rule 4), no
   page is written twice between two flushes: each pending digest stays exact, and no dependency of
   the floor is ever overwritten. A batch's orphans become reusable once a flush moves the floor past
   them, so relaxed churn does not grow the file without bound. Pages a commit does **not** rewrite
   are not pending: an overflow chain kept on rewrite ([large-values.md](large-values.md) §15), a clean
   subtree, or a GIN run left in place is inherited from the generation that wrote it — durable if
   that was the floor or earlier, already pending (and listed) if it was written in this batch. Only
   pages written since the floor need a manifest entry, so a kept chain adds none.
4. **Free-list exclusion.** A commit's persisted free list excludes the whole pending set, since
   every pending page is a dependency of its manifest. A commit inside a batch still lists its
   orphans (format.md *Reclamation*), split by this line: an orphan that is not pending was written at
   or before the floor and is listed by the commit that orphans it (rule 3 keeps the batch from
   reusing it, since the floor's recorded list does not hold it); an orphan that is pending is
   **held** in memory and listed by the first commit planned with nothing pending — after the flush,
   so the floor that flush makes does not list it either. Held pages lost at a close or crash are
   leaks, recovered by the backstop rebuild ([incremental-reclaim.md](incremental-reclaim.md) §3.4–3.5).

A relaxed commit writes its pages and meta as usual and publishes **without** the barrier. A
**flush** executes the host's ordinary durable `sync`; on success the floor becomes the newest
generation (in the slot it was written to) and the pending set empties. The flush points:

- **A credential change** in an encrypted database: its key-block barriers are whole-file syncs,
  so the first of them flushes the pending batch ([encryption.md](encryption.md) §5).
- **The batch cap.** When a commit leaves the pending set with at least
  `I` entries — the inline manifest capacity (§2; format.md *Commit manifest*) — the batch ends
  with it and a flush follows. The cap bounds a pending commit's manifest, the pages recovery
  validates, and the reuse that rule 3 defers, to about one page's worth of entries; at 4 KiB pages
  a one-row commit dirties three or four pages, so one barrier serves about a hundred commits.
- **Close** (and detaching a file attachment) flushes before releasing the file; a failed flush is
  the error `close` reports.
- **A page client's `begin_write`**, when the client's handle runs `synchronous = on`. The owner
  flushes before granting the gate ([page-service.md](page-service.md) §6), so the client plans
  against a durable floor with its own manifest only. A **relaxed** client is not flushed: the owner
  names its pending set and the floor-free pages in `write_begun`, and the client commits into the
  batch under rules 1–4, its pages joining the pending set ([pageservice/README.md](../pageservice/README.md)
  §3.5). The cap counts the client's pages too: a client commit that reaches it is flushed by the
  owner before any maintenance commit, and that flush, like the begin_write one, shrinks nothing. The
  floor and pending set belong to one file domain, so under the service each file attachment's owner
  decides for that attachment's pending set, independently of `main` (a file attachment follows its
  handle's `synchronous` setting, [pageservice/README.md](../pageservice/README.md) §6.6).
- **Compaction** writes a new, already durable image and empties the pending set.
- **Stabilization** of an adopted generation (§3) is a flush.
- **The batch deadline** (the time-based flush, §4.1).
- **A durable wait or an explicit `flush`** (§4.2): a commit, or a host call, that waits for the
  floor to reach a `txid`.

**Trailing truncation** ([fileformat/format.md](../fileformat/format.md) *Trailing truncation*) runs
only at a durable barrier, with nothing pending. Two rules keep it inside the batch protocol:

- Only a commit that begins with nothing pending lowers the high-water. That commit plans exactly as
  under `synchronous = on`, against the floor's own free list, so every page it cuts is free at the
  floor and on no pending set. A commit inside a batch never lowers it; the batch's later commits
  draw from the lowered high-water, which hands out only those floor-free pages, so rule 3 holds.
- The file is shortened only right after a barrier that covers the newest generation: at once for a
  `synchronous = on` commit, otherwise at the batch's flush — the cap, the deadline, close, detach, or an ownership
  release — to one growth step past the newest generation's high-water. Until then the floor's pages
  above the new `page_count` stay in the file, so the floor's meta stays usable (open skips a slot
  whose `page_count` exceeds the file). The owner's flushes for its page clients (before a
  synchronous client's `begin_write`, after a relaxed client commit reaches the cap) shrink nothing;
  the shrink waits for the owner's next barrier over a commit of its own. The newest generation may
  then be a client commit published after the lowering, which may have grown the file again: the
  shrink targets its high-water, never the lowering commit's.

The cap flush may run **in the background** (a goroutine in Go, a thread in Rust): the commit that
reached the cap returns at once, and the domain's next commit, compaction, flush, or close first waits
for that barrier to finish. TypeScript runs it inline, since its engine has no second thread, and so
does the deterministic simulator in every core. Because every later commit plans only after the
flush completes, which commits a flush covers, which slot each meta lands in, and every page id are
functions of the commit sequence alone — the same in every core and with or without the background
thread. Background flushing changes only *when* the barrier runs.

A flush that fails poisons the handle like any failed barrier: the next commit and `close` report it.
The commit that reached the cap is already published, so a failed cap flush does not fail it. A
failed barrier may also have dropped pending pages from the operating system's cache (Linux
"fsyncgate"), so pages the published snapshot needs could now read stale: the cap flush therefore
**revokes** the storage, and every later read fails `58030` too until the database is reopened through
recovery — never `XX001` or wrong rows.

**Guarantee.** After a power loss or an OS crash, recovery selects a generation between the floor —
the newest generation a flush, a close, a stabilization, or an acknowledged `synchronous = on` commit
made durable — and the newest commit attempted. Acknowledged commits after the floor may be lost,
newest first, but a recovered generation is always one complete committed snapshot: the rules above
keep the floor's own dependencies intact and reject any newer meta whose pending pages did not all
land, so atomicity is never lost and recovery never fails with `XX001`. Every relaxed commit has
issued all of its writes to the operating system, meta last, before it returns, so a crash of the
process alone, with the kernel surviving, loses no acknowledged commit. (The simulator's process-crash
model lets each write of the crashing step be issued or not independently, which is more pessimistic;
it checks only the floor.)

### 4.1 The time-based flush

A relaxed batch that nothing else ends becomes durable once it has been pending for the handle's
**`flush_interval_ms`** (default **1000**; `0` turns the time-based flush off). The interval is
measured on the handle's clock source ([environment.md](environment.md) §4), the same seam `now()`
reads, so a manual clock makes it exactly reproducible:

1. **Reading.** Every relaxed commit of a file domain whose handle has a non-zero interval reads the
   clock **once**, after waiting for any in-flight flush and before planning, and so does any other
   commit of the file's owner that begins inside a batch (a `synchronous = on` owner's relaxed page
   clients may have opened one). A `synchronous = on` commit with nothing pending, an in-memory
   domain, and a page client's storage read nothing; the owner's interval and clock time every batch
   in its file.
2. **Deadline.** A commit that begins with nothing pending starts a batch; if it leaves pages
   pending, the batch's **deadline** is its reading plus the interval (saturating). Each file domain
   has its own batch and deadline.
3. **Flush first.** A commit that begins with a pending batch and reads a value at or past the
   deadline flushes the batch **before** it plans, exactly like any other flush point; it then begins
   with nothing pending and starts the next batch with the same reading. A failed flush is the
   commit's error and poisons the handle. The commit is never part of the batch it ended.
   A synchronous commit's own barrier then ends the batch it began in.
4. **Page clients** ([page-service.md](page-service.md) §6). A relaxed page client plans against the
   owner's batch when its `begin_write` is granted, so the owner applies rule 3 there: with a batch
   pending it reads its clock and, at or past the deadline, flushes first (shrinking nothing, like the
   flush before a synchronous client), and `write_begun` names the empty set. A relaxed client commit
   that starts a batch sets the deadline from a reading the owner takes when it applies the commit;
   one that reaches the cap ends it. A client commit is never flushed before it lands: it joins the
   batch it planned against, however late. (One recorded divergence: a Node owner serves from a worker
   thread that can read only the wall clock, so with any other clock source it skips this flush and
   dates a client-started batch when its engine thread next runs; the simulator's in-thread service
   and every wall-clock owner follow the rule exactly.)
5. **Idle flush.** A batch that no commit follows is flushed by an **idle flusher** (a thread in
   Rust, a goroutine in Go, a timer on the TypeScript event loop) that wakes when the deadline should
   have passed, excludes the domain's commits, reads the clock, and flushes if the reading is at or
   past the deadline (otherwise it waits again). On a page-service owner it first takes the writer
   gate, without waiting: a holder may be a relaxed client planning against the batch, so while the
   gate is held the flusher waits again. Its flush shortens the file like the cap flush, and
   its failure revokes the storage like the cap flush's. The flusher stops at `close` and detach.

Rule 3 is what keeps the idle flusher invisible to the bytes. The flusher flushes only once the clock
has passed the deadline, and the clock does not move backward, so the next commit (or relaxed
client's `begin_write`) would have found the deadline passed and flushed before planning anyway. The idle flush does early what that commit
would have done, so which commits a flush covers, which slot each meta lands in, and every page id
are functions of the commit sequence and its clock readings alone, with or without the flusher. The
two cases where this does not hold are out of the contract: a wall clock stepped backward (the
flusher may then flush a batch a later commit would have extended), and an advancing clock
([environment.md](environment.md) §4), whose readings count the flusher's own reads. The
deterministic simulator runs no idle flusher (as it runs the cap flush inline) and moves time only on
its `clock` steps.

The time-based flush bounds how long an acknowledged relaxed commit stays undurable while the handle
is idle: about the interval plus one barrier. While commits keep arriving, it ends a batch at the
first commit past the deadline, so a power loss loses at most about one interval of acknowledged
commits (and never more than one cap's worth). It changes nothing under `synchronous = on`, and
results, plans, and cost do not depend on it. Nor does `max_storage_bytes`: the check a commit that
also writes an in-memory database makes before any database writes ([memory.md](memory.md) §8.3)
plans the file's pending batch as it stands, even when the commit will flush it at the deadline, and
the answer is the same either way, because the file form limits live pages (§8.7), whose count does
not depend on which page ids a commit takes. A flush that a page client's `begin_write`, the cap,
close, or compaction performs ends the batch and its deadline with it.

### 4.2 The durable floor, and waiting for it

The floor has a `txid`: the newest generation of the file domain known durable. Call it the
**local floor**. It only grows, and it never exceeds the domain's committed `txid`. These move it,
and nothing else does:

- a flush, at any flush point above: the floor becomes the newest generation;
- a commit that runs its own barrier (`synchronous = on`, and a `synchronous = on` page client's
  commit on its owner): the floor becomes that commit;
- stabilization: the floor becomes the adopted generation;
- `create`: the floor is the bootstrap generation, which `create` made durable before it returned.

A generation a handle adopted is **not** known durable until a barrier of that handle covers it,
whether or not it awaits stabilization (§3). So a handle reports floor `0` from an open until its
first barrier: the opener cannot tell a clean close from a crashed process whose writes still sit
in the operating system's cache, nor whether a created or compacted file's directory entry is
durable. Compaction, a rekey and a page-service role
change replace the image the handle works on, and the new image is adopted the same way: the
floor stays where it was until that image's first barrier. A read-only handle runs no barrier, so
its floor does not move: its `flush` does nothing, and its `wait_durable` for a `txid` above the
floor is `25006`. An in-memory database has no barrier, so its floor is its committed
`txid`.

`durable_version(database)` reads the local floor ([api.md](api.md) §2.11). In Rust and Go it
waits for a barrier in flight on that database, and so does every commit. Three operations wait
for it, and all three run the same **waiter flush**:

- a commit whose session runs `commit_durability = local` ([session.md](session.md) §3): it commits
  exactly as a relaxed commit does, releases the writer gate, and returns once the floor of each
  file domain it changed has reached the `txid` the commit gave that domain. A commit that changed
  an attachment waits for every attached file database at its committed `txid`, so it may also
  flush a batch another session left in an attachment this commit did not write (a pin: the
  commit does not record which attachment it wrote);
- `wait_durable(database, txid)`;
- `flush(database)`, which waits for the newest generation in the file when it runs, including a
  page client's commit the owner's sessions have not read yet.

A waiter whose `txid` is at or below the floor returns at once. Otherwise it runs a flush, which
is an ordinary flush point: on success the floor becomes the newest generation and every waiter at
or below it returns. A waiter flush always ends with the adopted generation as the floor. With
nothing pending and nothing to stabilize, a handle that has run no barrier since its open runs one
here, after making the file's directory entry durable as the first commit does (§3). The rules for when that flush runs:

1. **Never inside another commit of the domain.** The flush excludes the domain's commits, as the
   idle flusher does (§4.1 rule 5): a commit that began waits for nothing, and the next commit waits
   for the barrier. So a commit lands wholly before a flush or wholly after it.
2. **Never under a planning relaxed page client.** On a page-service owner, a relaxed client that
   holds the writer gate was told the pending set in `write_begun` and plans against it
   ([page-service.md](page-service.md) §6). The flush waits until that client commits or ends its
   write. A writer of the owner's own process plans at its commit, under rule 1, so it does not
   delay the flush, however long its transaction stays open.
3. **After the writers queue drains.** A commit's wait and `wait_durable` first wait until no
   session holds or awaits the domain's writer gate (the in-process gate, and the owner's gate on a
   page-service owner), for at most the **waiter delay**: 2 ms from when the wait began. Then they
   flush. `flush(database)` skips this wait. Rule 2 has no such limit.

Rule 3 is what makes one barrier serve many commits. The domain's next commit waits for an
in-flight barrier (rule 1), so sessions pile up behind each one. Without rule 3 the first waiter
would flush alone and each barrier would cover one commit. With it, under light load a commit
flushes as soon as it returns the gate and costs one barrier, as under `synchronous = on`; under
load one barrier covers every commit that arrived during the last one. The delay bounds the wait
when the gate is never idle or its holder sits in a long transaction.

The waiter delay is a compatibility pin ([spec-tiers.md](spec-tiers.md)): nothing but latency
depends on it. The `insert_commit_group_*` lanes measure its effect
([benchmarks.md](benchmarks.md) §8.1.1).

**Cores.** Rust and Go run the waiter flush on the waiting thread or goroutine; several waiters
share a barrier because all but the first find the floor already past their `txid`. The TypeScript
core has one engine thread, so its sessions never queue on the gate: a `local` commit there flushes
before it releases the gate, and gains nothing over `synchronous = on`. On a TypeScript
page-service owner, `flush` and `wait_durable` cannot wait out a client that holds the gate: `flush`
fails `55P03`, and `wait_durable` reports that the floor was not reached.

**Failure.** A waiter flush that fails revokes the storage, as a failed cap flush does (§4): the
waiter gets `58030`, and so does every later read, commit, wait and probe until the database is
reopened through recovery. A `local` commit that fails this way **is committed and was visible**;
it may or may not have survived. The error says so.

**A page client** cannot see its owner's floor: its own pager records every commit as durable,
because the owner runs the barriers. Until the owner sends a floor notice (a protocol version bump,
[operational-durability.md](operational-durability.md) §5), `durable_version`, `wait_durable` and
`flush` on a page client's main database, and on an attachment it reaches as a page client, fail
`0A000`. A session running `commit_durability = local` cannot write through such a handle when
it is `synchronous = off`: taking the writer gate fails `0A000`, for an autocommit write and for
the `BEGIN` of a read-write block alike, whichever database the transaction would have written,
if main or any writable file attachment is reached as a relaxed page client. Under
`synchronous = on` the client's commit returns after the owner's barrier, so `local` holds by
construction and the commit succeeds.

**Visibility before durability.** Another session can read a `local` commit while its committer
still waits. This is a deliberate PostgreSQL divergence: PostgreSQL makes a transaction visible
only after its WAL flush. It matches PostgreSQL's `synchronous_commit = off` and jed's own
`synchronous = off`. Hiding the commit until its barrier would need the next writer to build on an
unpublished snapshot ([transactions.md](transactions.md) §12). The exposure is a read-only request
that reads an undurable commit and answers a user before a power loss removes it; such a read calls
`wait_durable` on its snapshot's `txid` (`data_version`) before it answers. A request that also
writes and waits is safe without that, because the floor moves in `txid` order.

**Determinism.** Which commits a flush covers decides meta slots and page reuse, so a file's bytes
depend on when waiters ran, as they already depend on the clock readings of the time-based flush
(§4.1). Results, plans and cost do not. Given the same sequence of commits and flushes every core
writes the same bytes. The deterministic simulator runs every waiter flush as an explicit `flush`
step ([simulation-testing.md](simulation-testing.md) §5), with no gate wait and no delay.

## 5. Integration and verification

The manifest hashes encoded logical pages at the existing pager seam, which in a plaintext file
are the stored bytes. The encrypted format variant instead computes manifest identities over the
**on-disk (ciphertext) bytes**, after the page codec, and keeps the meta slot plaintext, so
completeness checks and slot selection stay keyless ([encryption.md](encryption.md) §4); the
plaintext format is unchanged. The protocol makes no assumption that stored bytes are
plaintext-comparable. A block-delta
replication sink must ship manifest pages and meta alongside body pages and preserve the
same committed-batch durability rule. This remains block replication, not WAL replay.

The validation obligations are shared byte fixtures (including torn/stale dependencies),
shared SQL recovery-and-continue corpus entries, real mixed-core process handoffs, and
per-core fault-device tests for arbitrary persistence order and partial page writes.
Tests must cover overflow manifests, free-list reuse, orphan dependencies, repeated crashes
with stabilization, poisoned handles, attachments, and bounded file growth. Existing
query/concurrency/cost corpus entries continue to constrain behavior. Benchmark the real
production commit path with synchronization enabled; proof-of-concept timings alone do not
establish production performance or macOS results.

The implemented production path is measured in the
[durable Go benchmark](../../bench/durability/README.md#production-validated-cow-benchmark).
Six paired Linux/ext4 samples against master `4f1a3b27` reduced median end-to-end
commit latency from 3.677 to 2.292 ms for one-row updates and from 3.880 to 2.349 ms
for 64-row batches. These inline-manifest workloads wrote identical application
byte counts; including allocation flushes, barriers fell from 2.004 to 1.004 per
commit. The checked-in CSV retains every sample. On an Apple M3 Max with APFS, the same
paired benchmark measured 8.998 → 5.228 ms (1.72×) and 9.109 → 5.185 ms (1.76×); there
each commit's one remaining `F_FULLFSYNC` costs ~4 ms
([macOS measurements](durable-commit-experiments.md#macos-measurements-2026-10-13)).

Open-time work is proportional to the selected commit's dirty set, so reopening
after a large transaction reads more pages than the previous spine-only loader.
A retained shared pager caches its last validated metadata identity and dependency
set; an unchanged metadata page does not trigger repeated dirty-page reads.
