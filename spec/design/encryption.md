# Encryption at rest — design (built)

> CLAUDE.md §9, storage.md §6, [TODO.md](../../TODO.md). **Status (2026-11-30):** the encrypted
> file variant is built in the Rust, Go and TypeScript cores (Node, and the browser/OPFS host through
> WebCrypto) — its bytes are specified in [../fileformat/encrypted.md](../fileformat/encrypted.md),
> pinned by the `encrypted_*` goldens and
> [encryption_vectors.toml](../fileformat/encryption_vectors.toml), and authored independently by the
> Ruby reference. Credential change, DEK rotation and conversion, scratch encryption, encrypted
> backups, the page service, the corpus's encrypted mode and the simulator's encryption slices are
> built too. Still to build, failing closed until then (encrypted.md §10): replication's key-block
> item, with replication itself. The crypto dependencies were confirmed under CLAUDE.md §14 on
> 2026-10-20. The security review ran in 2026-11; its findings and what was done about each are in
> §9. When a decision here changes, update CLAUDE.md §9 and storage.md §6 in the same edit. Decided
> points are marked **Decided**; everything else is direction.

## 1. Threat model and guarantees

The attacker can read every copy of the file at rest (backups, snapshots, crash remnants, the
replication log) and compare them offline; can write to the file at rest, including replaying
older genuine pages and swapping the file for another; and, while the process runs, can read and
write the scratch directory. The attacker cannot read the running process's memory — on any
machine that runs an engine process, including an SSH page server, which holds the key (§8), so
encryption gives no protection against the host a remote file lives on — and cannot restore a live
VM clone with duplicated RNG state.

Against that attacker jed guarantees **confidentiality of page contents** and **detection of
tampering**: a tampered or replayed page is `XX001` or a credential error, never wrong rows. Out
of scope:

- **Confidentiality of structure.** The plaintext meta slot shows live size, commit count, the pages
  the last commit wrote, and in its remap list which interior nodes' children moved (format.md
  *Remap list*; each entry is a parent page, a slot and the child's page and tag). Manifest-overflow
  pages, also plaintext, hold the rest of a large commit's page list. The key block shows the KDF,
  its parameters and how many times the credential has changed since the data key was made.
- **Sizes.** Which pages a commit writes, and how many pages the file has, depend on the data.
  Large values are compressed before they are sealed (large-values.md), and a leaf stores a column as a
  dictionary, base plus offsets or packed integers when that is smaller (leaf-structural.md), so
  how many rows fit a page depends on how compressible and how repetitive they are. An attacker who
  can choose some values stored beside a secret, and watch the file's size or its manifests across
  commits, learns about the secret at page granularity — the compression side channel of CRIME, at a
  far coarser grain. A host that stores attacker-chosen data beside secrets it must not leak this
  way keeps them in separate tables.
- **Rollback** — of the whole file, of the newest commit by corrupting one page its manifest lists
  (the same fallback a plaintext file makes), or by substituting another valid database under the
  same credential. All three need trusted state the engine does not have. A host that keeps some
  closes them by remembering the newest meta slot's tag after each commit and comparing it at the
  next open. **No host API returns that tag today** (§9); until one does, such a host reads it from
  the file, whose meta layout is public (encrypted.md §6).
- **What stays on the medium.** Encrypting a plaintext file, decrypting an encrypted one and every
  rewrite replace the file by rename; the blocks of the file replaced, and of a temp file removed,
  are freed, not erased (§5). Encrypting a database that has been stored in plaintext does not
  protect what the medium already holds.
- **Secrecy of keys in process memory.** Go and TS cannot zeroize; hosts should disable core dumps
  and encrypt swap, which can hold keys and plaintext pages.

**Edge cases fail closed; they are not survived.** A crash, lost connection or owner change at a
bad moment may cost the host a reopen. It may never cost security. Wherever a resume protocol
would add state or trust, the design prefers the error.

**Decided, not criteria:** no FIPS requirement; browser performance does not decide the suite
(encrypted browser databases are expected to be rare).

## 2. Where it sits

A **page codec in the core, above the block seam** (hosts.md §6): plaintext pages above, sealed
pages below. The host stays an opaque byte device. The replication tee sits below the codec, so
a replica stores ciphertext and needs no key to apply deltas (replication.md §4). The buffer pool
sits above, so cache hits do no crypto and the cost model is untouched (§7).

Standardized AEADs produce identical bytes for identical inputs, so one vetted library per core
keeps the CLAUDE.md §8 cross-core byte contract through a dependency — the opposite of LZ4, which is
hand-rolled because its encoders are not standardized (large-values.md §6).

## 3. Construction

**Decided: AES-256-GCM with a fresh random 192-bit nonce per seal, from which the page key is
derived; nothing about nonces is allocated, counted or persisted.** Every seal, including a
retried or failed commit, a restored backup or a writable copy, draws new randomness, so nonce
uniqueness needs no protocol and survives every history fork by construction. The salt and the
16-byte tag live in the page's reserved tail (§4). The derivation is decided below; the security
review and the §7 fixtures are what turn the whole into a format decision, and could reopen it.

The construction is **XAES-256-GCM** ([C2SP](https://github.com/C2SP/C2SP/blob/main/XAES-256-GCM.md)),
decided 2026-10-20 as the boring choice: a published specification whose purpose is to be the
extended-nonce AES-GCM, with test vectors, a reference implementation and a published analysis
of its derivation (ePrint 2025/878). The salt is its 192-bit nonce: the first 96 bits and the
page subkey go through a two-block CMAC-AES-256 counter-mode KDF (label `X`, 16-bit counter) to
the page key, and the last 96 bits are the GCM nonce. Two nonces that share their first 96 bits
share a derived key under distinct GCM nonces; the specification permits this, and the deferred
lifetime analysis (§9) covers derived-key reuse rather than assuming one message per key. No platform library but RustCrypto
exposes CMAC, so that derivation — the CMAC subkey (one AES block, one GF(2^128) doubling,
branch-free, and computed **once at unlock**, since it depends only on the page subkey) and two
single-block CMACs per page — is written in Go, TS, Ruby and future cores against
the C2SP vectors. That is glue over a library AES, not a primitive, and is recorded as admissible
under CLAUDE.md §14 on that basis. (A jed-specific HKDF-then-fixed-nonce layout was weighed and
set aside: it avoided the glue by inventing a composition a reviewer would have to review rather
than recognize.) A repeated 192-bit nonce under one data key is the hazard; the collision term for
`q` seals is about `q(q−1)/2^193` (§9 gives the lifetime bound). No fixture checks uniqueness of the
nonces a run draws: it rests on the CSPRNG, and on every seal drawing its own nonce, which no test
asserts yet (§9).
XAES is not nonce-misuse-resistant or key-committing, and need not be: one
DEK per file and rotation by compaction mean no reader ever tries two keys against a page, and a
partitioning-oracle attack on the passphrase wrap needs an attacker who can already read the
block and guess offline. KC-XAES (ePrint 2025/758) is declined for the same reason.

**Why AES-GCM.** Platform support: AES-GCM is in every platform's standard library, the raw AES
block in every one but CryptoKit (Swift leans wrap, CLAUDE.md §2), HKDF everywhere.
XChaCha20-Poly1305 is in no platform library and needs HChaCha20 that none exposes; AES-GCM-SIV
is in almost none and costs two passes. GCM-SIV fails more gracefully under duplicated randomness
and is declined for platform support alone, a knowing trade; reconsider it if live VM clones
enter the threat model.

| Platform | AES-256-GCM | Raw AES block (XAES glue) | HKDF-SHA-256 | Argon2id |
|---|---|---|---|---|
| Go | stdlib | stdlib | stdlib (1.24+) | `golang.org/x/crypto/argon2` (pure Go) |
| Rust | RustCrypto `aes-gcm` | RustCrypto `aes` | RustCrypto `hkdf` | RustCrypto `argon2` |
| Node | `node:crypto` (sync) | `node:crypto` ECB | `node:crypto` | `@noble/hashes` (already approved) |
| Browser | WebCrypto (async) | AES-CTR over one zero block with the counter set to the input | WebCrypto | `@noble/hashes` |
| Ruby (goldens, `verify.rb`) | `openssl` gem | `openssl` gem | `openssl` gem | not needed: fixtures inject the KEK |
| Java / .NET | JCA / `AesGcm` | ECB | JDK 25+ `KDF`, .NET `HKDF` | Bouncy Castle / `Konscious` |
| Swift | CryptoKit | CommonCrypto ECB | CryptoKit HKDF | third-party (Swift leans wrap) |

**Measured** (`bench/aead/`, hot memory, 8 KiB pages; the derivation timed was an HKDF layout of the same shape, XAES itself is unmeasured):
fixed-key AES-GCM seal/open is about 0.9 µs
in Go and 2.7 µs in Rust; a per-page HKDF key derivation adds 0.5 µs in Go and 0.1–0.3 µs in Rust on
open, small beside the I/O and decode a real cache miss pays. Native Node is a few microseconds
per page and WebCrypto in a real worker 7–9 µs under a fixed key (per-page `importKey` is
unmeasured). Per-commit and writer-lifetime key granularities were measured and rejected: they
need a cache or a counter protocol for a sub-microsecond saving. Reports are under
`bench/aead/results/`.

**Entropy.** Keys and salts come from the platform CSPRNG, held in the handle's `Environment`
(environment.md) as a field separate from the seeded SQL entropy source. Fixtures and the
simulator install an explicitly insecure **seeded** source instead — the same splitmix64 stream
`seeded_random_source(u64)` already provides (entropy.md §2), so every core draws identical salts
from one seed and no salt repeats within one opening. Each opening restarts the stream, so the
seeded source is repository tooling and no embedding API installs it (encrypted.md §8). Two
independent streams: one per database (pages, meta, key block) and one per handle (scratch), so
per-core scratch framing cannot desynchronize page salts under the fixed source. A commit draws one nonce per page as it seals it, after every
check that can refuse the commit, in the **seal order** of encrypted.md §7 (per table post-order with
a leaf's fresh chains before the leaf, index trees, the catalog tree in the same post-order (v56;
through v55 the catalog chain), then the free-list chain — every chain last page first — then the
meta); images draw in stream order after the DEK, KDF salt
and wrap nonce. In simulation each
process opening's streams are seeded from the trace seed, its process id, and how many openings came
before it, so an owner and its clients, and one process before and after a crash, never share a stream
(the seeded source restarts a database's stream at every open, which would repeat data keys and nonces
that a CSPRNG never repeats; simulation-testing.md §6.2, lane 14). The engine keeps no entropy pool across commits. A `fork`ed handle is already invalid
(locking.md §3). Live VM clones are excluded: a clone resumes with the guest RNG duplicated and
no engine-side mixing survives it; a host that restores live snapshots reseeds before the first
write.

## 4. The encrypted file variant

An encrypted file is a **distinct format variant** with its own golden fixtures (fixed key and
salts) and cost family. A plaintext file's layout is untouched.

**Reserve (Decided).** The meta slot records `reserved_bytes`; usable capacity is
`C = page_size − 16 − reserved_bytes`. A plaintext file reserves 0; an encrypted file reserves
what its suite needs (40 bytes under XAES: 24-byte nonce + 16-byte tag). It is self-description,
never a setting. Record caps, split points and chunk sizes follow `C` as today.

**Body pages (Decided).** Every page but the meta slots, the key block (pages 2–3) and
manifest-overflow pages — B-tree and GiST nodes (the catalog tree's among them, v56), overflow,
free-list — is encrypted whole, header included (a plaintext
`page_type` or `next_page` would leak the tree's shape). Associated data: page index and the
suite/variant identifier. The 16-byte header keeps its shape with the CRC field zero — the tag
supersedes it, and recovery's manifest check becomes digest-only — so `C` is as stated above.
The encrypted variant has a **minimum page size of 1 KiB** and its goldens are generated there:
at 256 bytes the header and reserve take 22% of the page and 20-byte pointers collapse the
interior fan-out, a corner not worth designing for.

**Pointer binding (Decided).** Every pointer carries the full 16-byte tag of the page it names:
meta to catalog root and free-list head (and, through its tag's associated data, the whole manifest
chain — encrypted.md §6); a table's catalog state entry to its roots (v56; through v55 its catalog
entry, and each catalog chain page to the next); interior to children; leaf to overflow heads; chain
pages to successors. This is the
ZFS block-pointer construction. It detects **replay** — an older genuine page copied over the
current one from a backup, a crash remnant or a freed page — which per-page AEAD alone accepts
and which would otherwise serve stale rows or walk unrelated subtrees. Consequences: a commit
seals children before parents and chains tail first (the codec's `encode` returns the tag,
`decode` takes the expected one; read-ahead holds stored bytes until the parent names them);
pointers are 16 bytes wider, so fan-out at 8 KiB roughly halves (about 510 to 254 with 8-byte
keys) and an in-record external pointer grows from 9 or 13 bytes to 25 or 29, which means the
variant can **store a different set of rows** near the record cap — a user-visible divergence of
the same class as choosing a different page size (`RECORD_MAX` already follows `C`), recorded in
the variant's goldens; and from-scratch images allocate every chain tail first so
sealing order is index order and compaction stays an append stream. The data key binds a lineage
of copies (backups, replicas, plain compactions share it), not one file; copies between them are
caught by the binding.

**Replay of a page the newest manifest lists** makes validated-COW recovery fall back one
generation (the whole pending batch under `synchronous = off`) before any binding is checked,
exactly as for an incomplete commit, which it must keep doing. Fixtures expect that fallback for
manifest-listed pages and `XX001` for every other page; the result is always a clean older
generation or an error, never a mix.

**Meta slots and manifest-overflow pages (Decided): plaintext, authenticated whole.** Nothing in
them is secret, and keeping them readable keeps slot selection and the manifest completeness
check keyless, which a replica and recovery need. The slot — including its index —
is the associated data of an empty-plaintext AEAD under the meta subkey; the AEAD input zeroes
the CRC field and reserve, the tag goes in the reserve, and the CRC-32 is computed last over the
stored bytes. A reader checks CRC, then tag. CRC pass and tag fail is `XX001`, not a fallback: a
torn write fails the CRC and a wrong key is rejected at the key block, so the case is unreachable
by accident. Manifest identities are over **stored (ciphertext) bytes**, so a keyless replica can
check a delta is complete.

**Key block (Decided).** Pages 2 and 3 hold two **byte-identical** copies of the key block, so
the catalog root is `≥ 4` and every "body pages start at 2" convention moves to 4. A copy holds a
generation counter, the suite and KDF identifiers and parameters, the KDF salt, the wrapped DEK,
and a CRC-32. It is written at `create`
and by credential changes, never by a data commit.

## 5. Keys

**Hierarchy.** A random 256-bit **DEK** per file; HKDF-SHA-256 derives two subkeys from it at
unlock, for pages and for meta/manifest authentication. A **KEK** wraps the DEK with AES-256-GCM
under a random 96-bit nonce stored in the copy, with the copy's plaintext fields as associated
data, so no parameter can be altered or downgraded without the unwrap failing. The KEK is derived
per file from the credential over the block's KDF salt, and every rewrap draws a fresh salt and
nonce, so an unchanged passphrase still yields a new KEK:
by **Argon2id** (RFC 9106) from a passphrase, or by HKDF from a host-supplied 32-byte key (never
used directly, so one host key over many files gives distinct KEKs). Argon2id is the current
recommendation for passphrases and is memory-hard, which is what defeats the offline GPU guessing
the §1 attacker can mount against a copied file. What it costs, per core: nothing new in TS
(`@noble/hashes` 2.4.0 is already approved and shipped); Go's **first module dependency**
(`golang.org/x/crypto/argon2`, pure Go); and in Rust the `argon2` crate, beside the `aes-gcm`,
`aes` and `hkdf` crates the page codec needs, none of which `Cargo.toml` carries yet. All are
accepted knowingly, subject to the explicit CLAUDE.md §14 confirmation when they land. Noble's
Argon2id is pure JS and runs its lanes serially, so the default below may take seconds in Node
and the browser rather than hundreds of milliseconds; measure it in `bench/aead` before the
defaults are frozen, and use the async variant in the browser worker. The parameters default to RFC 9106's
second recommendation — 64 MiB memory, 3 passes, 4 lanes — with a host override, never
time-calibrated, and the format fixes a maximum memory, pass count and salt length checked
**before** the KDF runs, so a tampered block cannot make `open` exhaust memory or CPU before it
fails. The block's KDF identifier allows a later KDF without a format break; there is no second
built-in KDF today.

**Credential input.** The credential is an argument of `create`/`open`/`attach`, never a
setting, so it cannot reach `current_setting()`, `SHOW`, EXPLAIN or an error message. Rules, each
fail-closed:

| Case | Result |
|---|---|
| Wrong or tampered credential (unwrap fails) | `28P01 invalid_password` |
| Encrypted file, no credential | `28P02 credential_required` |
| Plaintext file, credential offered | `28P03 credential_not_applicable` (otherwise a file swap would silently drop encryption) |
| Neither meta slot CRC-valid, with or without a credential | `XX001 data_corrupted` — the file declares no variant; a damaged encrypted header is corruption, never a plaintext file (`28P03` would misreport the damage as the host's mistake) |
| A connected client whose held DEK no longer authenticates the meta slot (a rotation happened) | `28P04 stale_key` — reopen |
| Credential for an in-memory database | `55000` — nothing is at rest |

**Selecting a copy.** The reader takes the **newest CRC-valid copy by generation**, before any
credential is presented, attempts the unwrap against it alone, and never falls back to the older
copy (that would let a revoked wrapper outlive its revocation). Bit rot in one copy is harmless;
in both, `XX001`. Two CRC-valid copies at the same generation with different bytes are also
`XX001`: the protocol below never writes that, so it is tampering.

**Changing the credential** rewraps the same DEK; no page is rewritten. The process holds the
writer gate and the file (page clients cannot: a client's request is refused, `55000`, and the
host changes the credential from the owner). It derives the new KEK first (Argon2id takes hundreds
of milliseconds nobody should wait for under the gate), then: write **the copy that is not the
selected one** (the older or invalid copy; page 3 when both are equal), barrier, write the other,
barrier, acknowledge. Writing the non-selected copy first is what lets a pair stay unrepaired
safely: the only valid copy is never the first overwritten, so a second crash cannot tear both.
Before its **first** key-block write of any kind a writer issues one
stabilization barrier — of the file and, after a rename, its directory — so the copy it is about
to overwrite is never the sole durable one. If the two copies differ at open, the opener that
unwrapped the newer copy copies it over the older (barrier, copy, barrier); a read-only open, or
a process without the credential, leaves the pair alone, which is safe because selection already
prefers the newer copy. The guarantee is the ordinary commit one: after an **acknowledged**
change the old credential no longer unlocks the file; after an unacknowledged one exactly one of
the two does, never neither.

**Rotating the DEK** is compaction into a new file under a new DEK and key block
(api.md §2.6), inheriting compaction's limits. Encrypting a plaintext file and decrypting an
encrypted one are the same operation; both **rebuild** every tree under the target layout (the
node-preserving compaction cannot carry packed pages across a capacity change) and fail before
the rename, with the source untouched, when a row or an index key cannot be stored under the
target (`C` is smaller and pointers wider, so `RECORD_MAX` and the key cap both fall) or the result
exceeds `max_storage_bytes`. Plain compaction keeps the DEK and key block and re-seals every page
with fresh salts. Rotation starts a new replication timeline, so keyless replicas re-seed.

**Rewrapping is not recovery from a compromised DEK.** Any retained copy of an old key block —
a backup, a snapshot, the replication log — plus its old credential still yields the DEK.
Rotation protects the live data going forward; it cannot revoke access to old copies or promise
erasure of copy-on-write remnants.

**A rewrite does not erase what it replaces.** Rotation and conversion write a new file and rename
it over the old one, whose blocks the filesystem frees and may keep for any length of time.
Encrypting a plaintext file therefore leaves the plaintext on the medium, and so does decrypting an
encrypted one — in the result, and in a temp file a crashed decrypt left, which the next writable
open removes without erasing (encrypted.md §12). A host that needs the old bytes gone erases the
medium, or begins encrypted.

## 6. Scratch files

Spill runs, hash-operator scratch and spilled temp domains belong to the session, not to one
database, so scratch encryption is a **handle setting** fixed at `open`: `scratch_encryption =
auto | on`, where `auto` is on when main is encrypted. Attaching an encrypted database to, or
converting one through, a handle whose scratch encryption is off is refused (`55000`) on hosts
with a scratch target, so an encrypted attachment never spills plaintext through a plaintext
main. The setting never turns off during the handle's life.

Each scratch file gets a random key, drawn from the handle's scratch stream and never persisted;
blocks are sealed by the same construction as pages with that key in the DEK's place. Associated
data is the file's random id and the block ordinal, plus a per-block write counter for mutable
scratch (positional hash scratch and temp-domain pages), so a replayed older version of a
rewritten block fails; sort runs are write-once and carry a final-block flag instead. The
counters are physical state — one `u64` per block, outside the logical memory accounts, bounded
by the limits that already bound the file — because charging them would make admission depend on
per-core block framing. A temp domain keeps the plaintext page layout, so its cost and `54P03`
limit do not move; its scratch file stores each page in a `page_size + reserve` slot. Scratch
files carry no pointer bindings; the counters give freshness for the life of the process. Hosts
with no scratch target (in-memory, OPFS, WASI) have nothing to encrypt. Scratch encryption is
unmetered physical work: results and cost do not change.

## 7. Cost, determinism and conformance

Within a variant encryption is **invisible to the deterministic cost** (CLAUDE.md §13): like the
CRC and the buffer pool it is physical page work, not a metered unit. The variant has its own
`# cost:` family because `C` and pointer width differ.

Production encrypted bytes depend on the CSPRNG, so the variant carries a **determinism-ledger
entry** (`spec/conformance/determinism_exceptions.toml`), the same class as `uuidv4`. Under the
seeded source every core writes byte-identical files; that, the salt-draw order of §3, and
cross-core encrypted round trips are the contract.

The corpus runs encrypted as a harness **mode**: rows and errors as written, cost-bearing output
(`# cost:` lines, EXPLAIN estimates, limit trip points) compared across cores rather than against
the file, and a ledger of entries whose rows or errors legitimately differ — the record-cap cases
of §4 and plan-driven error visitation where fan-out changed the chosen path. The fault fixtures
are growth of the simulator (`sim_gen.rb`, simulation-testing.md §14 S12–S13), which has: crashes
at the key-block boundaries of a credential change, replay at every pointer kind, a restore followed
by divergent writes, conversion and rotation under crashes, encrypted attachments and service
traces, and sealed scratch files behind its spill host. Two things this section once listed are
**not** built: a check that no nonce repeats across the seals of a run (§9), and scratch spill of
every operator under encryption as a case of its own (the spill profile and the encrypted profiles
are separate).

## 8. Multiple processes and replication

**Every process of an encrypted database holds the DEK**: owner, every page client, the SSH page
server. There is no keyless owner (a keyless *read-only* owner is conceivable, since recovery is
keyless and it writes nothing; not pursued). A page client unlocks by reading the key-block pages
through `read_pages` and unwrapping the selected copy with its credential: a credential change in
progress never leaves both copies invalid, so no dedicated message or lock is needed (built so;
encrypted.md §14). The credential is needed only to
unwrap a key block; **the DEK alone opens the file**. So a client **promotes to owner with the DEK
it holds** (page-service.md §8.1), verifying it against the meta slot's tag, and reconnects to an
owner with it too (encrypted.md §14), and ownership
handoff, yield and the read-only owner's deferral to a writer all work as for a plaintext file; a
promoted process without the credential leaves a differing key-block pair unrepaired, which §5
makes safe. Over SSH the client sends its credential in every `hello` on the encrypted stream,
never in `argv` or the environment, and keeps it for the handle's lifetime: the SSH helper uses it
only when it must own the file and discards it when it relays, so the credential reaches the remote
host (§1) even when it is not needed there. What crosses is the **credential itself** — the
passphrase or the host key, not a key derived for this file — so the remote host learns a secret
that opens every file sharing it, wherever that file is. A database reached over SSH should have a
credential of its own. Sending it unconditionally keeps the handshake a single
message with no conditional exchange, and a reconnect that starts a fresh helper whose owner is
gone carries the credential like the first connection. There is no cached-DEK resume: the DEK never
crosses the wire. Sealing follows
page-service.md §5.6's split: a client seals the body pages, manifest and meta of its own commit
and the owner seals its maintenance commits, each from its own entropy stream; before writing a
client's commit the owner, which holds the DEK, checks the meta tag as well as its CRC, the last
point at which a wrongly sealed meta is a client bug (`08P01`) rather than `XX001` at the next open.

The owner answers `read_pages` with **stored bytes** read below its codec, never a re-sealed
page: a re-seal has a fresh tag that no parent binds. Compaction, rotation and conversion allow
idle connected clients, which at their next transaction check that the meta slot still has the
variant and reserve they opened and still authenticates under their held subkey; a failure is
`28P04` (reopen), or `28P02` for a plaintext client whose file was encrypted meanwhile — the
client cannot tell a rotation from tampering and need not, since the reopen with the credential
surfaces tampering as `28P01` or `XX001`. Read-ahead's held ciphertext counts against `cache_bytes`.

**Backups** (page-service.md §9) write the owner's **held** key-block copy to both pages of the
copy, so the copy holds a complete pair at one generation even while a change runs (encrypted.md
§13). Taking a page-identical backup needs the DEK, since the walk follows pointers; only applying
deltas is keyless.

**The owner's held copy is the authority while it runs** (encrypted.md §5). Nothing a process holds
but the credential can authenticate a key-block copy — its CRC is unkeyed, and the DEK-derived tag
that once let a DEK holder check one is gone (*Removed*, below). So an owner never re-reads pages 2–3
for a purpose that outlives it: compaction, a backup, and a client's read of those pages all take the
copy the owner unwrapped or wrote. A copy planted at rest under a running owner is then met only by
the next open (`28P01`), and never copied into a backup or handed to a client. Two limits remain: an
owner that promoted with a held key adopted its copy unchecked, and the owner does not *detect* the
alteration by itself: an integrity check run on the owner reports it (`key_block_mismatch`,
[integrity-check.md](integrity-check.md) §3.1).

**Replication.** A credential change is an item in the stream, ordered after the commit it
follows; the cursor is `(txid, key_generation)`. The replica applies it with the same
two-barrier protocol, non-selected copy first, so a keyless replica that crashed mid-apply and
never repaired cannot lose its only valid copy to a second crash (fixture: two interrupted
applies across a keyless restart). The primary makes the entry durable before acknowledging the change (a
rewrap has no page-reuse pressure); a key block one generation ahead of the log is rebuilt from
pages 2–3 like a single missing commit entry. A replica resumes from a base image by applying
data commits with a greater `txid` and key-block deltas with a greater generation, as two
predicates, so an image whose key block is ahead of or behind its snapshot is harmless. A
promoted replica finishes a torn pair from its log entry.

## 9. Open

- **A host API for the rollback anchor** (§1): return the newest meta slot's tag after a commit and
  check a remembered one at open, so a host with trusted state need not parse the file itself.
- **A nonce-uniqueness check.** No test asserts that every seal draws its own nonce. A simulator
  oracle recording each `(key, nonce)` pair a run seals with, and failing on a repeat, would catch a
  path that seals twice with one draw. Under the seeded source it checks the code, not the CSPRNG.
- **A live owner's detection of a key block altered at rest** (§8, integrity-check.md §8).
- **Tag only in the parent pointer?** Would cut the reserve from 40 to 24 bytes; against it, no
  standalone page verification and a rejoined copy per library call.
- **Key-block export/import** (the LUKS header-backup model), accepted only if the imported
  block's DEK authenticates the meta slot.
- **Format specification** — written for the built variant ([../fileformat/encrypted.md](../fileformat/encrypted.md)):
  the reserve and pointer layouts per page type, the key block's encoding, the four `28Pxx` registry
  entries, the restated variant arithmetic (a 1 KiB minimum page size, so the inline manifest holds
  at least 74 entries; interior fan-out with 20-byte pointers; chain pages hold `C − 16` bytes;
  `live_pages ≤ page_count − 4`), credentials on `create`/`open`/`attach`, the environment's
  key-entropy source, and the goldens; since then the credential change (§5), the scratch framing
  and `scratch_encryption` (§11), rekey (§12), backups (§13) and the page service (§14, which needed
  no `read_key_block`).
- **Integrated performance** of an encrypted database. *First measurement (2026-10-20,
  `mise run bench:encryption`, Rust, 200,000 rows of 100-byte text at 4 KiB pages, three alternating
  rounds, fsync off, Linux on an Intel Core Ultra 9 285K):* 1000-row commits 1.09× plaintext, a full scan through a 1 MiB page cache 1.27×,
  random point lookups that mostly miss that cache 1.97×, the same lookups with the table resident
  1.03×, file size 1.03×. Every cache miss derives the page's key and decrypts it (two AES blocks, the
  GCM key setup, then the page), so the cost sits on misses; a resident working set pays almost
  nothing. Go's and TS's workers (same checksums) show the same shape, 100,000 rows: Go 1.10× /
  1.11× / 1.68× / ~1.0×, TS 1.03× / 1.07× / 1.33× / ~1.0× — TS's plaintext baseline is slower, so
  the crypto is a smaller share. The **browser per-page path** — two AES-CTR calls for the CMAC step, `importKey`, then
  decrypt, four asynchronous WebCrypto calls per cache miss — decides whether the browser path is
  usable, not which suite is chosen; a pure-JS table-based AES is not an escape hatch, since it is
  not constant-time. *First measurement (2026-10-20, the real-Chromium e2e, headless, 20,000 rows at
  4 KiB pages, 576 pages, two runs):* a cold full scan after a reopen cost 0.11–0.14 ms more per page
  than plaintext (231 ms vs 148 ms in one run), a bulk commit 0.57–0.95 ms more per page sealed
  (1.06 s vs 0.51 s, including the seal sessions' repeated serialization passes) — usable for the
  browser's expected small databases. Argon2id's cost in pure JS is unmeasured.
- **SQL crypto functions** are a separate, unscheduled proposal: authenticated seal/open over
  byte values with explicit application keys, never the file's DEK, through the sanctioned
  entropy seam and the cost schedule. Not a prerequisite for encryption at rest.

### The 2026-11 security review

A review of this design and of the Go core's implementation (the other cores where a fix was ported),
by the maintainer with Claude. It found no flaw that breaks confidentiality of page contents or
detection of tampering.

**Reviewed and accepted.**

- *The XAES glue.* The CMAC subkey and the two single-block CMACs match the C2SP specification and
  its vectors in every core.
- *Lifetime bounds.* C2SP states the construction's bound as 2^80 messages under one key at a
  nonce-collision risk of 2^-32, and a message of up to about 64 GiB. A page seal is one message of
  at most 64 KiB and a meta seal one empty message, under separate subkeys (`jed/v1/page`,
  `jed/v1/meta`). A database sealing a million pages a second for a century seals about 2^52. No
  wear-driven rotation is needed. The key-block wrap is one AES-256-GCM message per KEK, since every
  wrap derives its KEK from a fresh 32-byte salt; a scratch file's key seals that file only.
- *The pointer chain.* Every body-page read in the Go core arrives through a pointer that binds the
  page's tag, the v53 remap list's entries included; the meta tag covers the manifest chain and the
  remap list. The simulator's `replay` step does not yet target a remap entry, which stays owed
  (deferred-interior.md §9).
- *The key block.* The two-copy protocol was traced by hand through every crash point of a
  credential change: one valid copy always survives, and selection never falls back.
- *The composition as a mutable page codec* rests on the C2SP argument and on nonce freshness, not
  on a proof of its own. Accepted on that basis.

**Found and fixed** (2026-11, all three cores unless noted):

1. *A key block altered at rest under a running owner* reached backups and page clients, because a
   holder of only the data key cannot check a copy. An owner now uses the copy it holds (§8,
   encrypted.md §5).
2. *The seeded key-entropy source was in each core's public API.* It is now reachable from no
   embedding API (encrypted.md §8).
3. *A rewrite's temp file* was created with default permission bits, through whatever was at its
   name, and never removed after a crash; a crashed decrypt's is the database in plaintext. It is
   now created fresh with the database's bits, and a writable open removes a stale one (api.md §2.6).
4. *A page client's commit could name the other file variant* in Go and Rust. The owner now refuses
   it (`08P01`, spec/pageservice/README.md §3.5).

**Found and recorded, not changed.** The limits now stated in §1 (sizes, the remap list, what stays
on the medium, the rollback anchor's missing API), the SSH credential (§8), and the two fixtures §7
no longer claims. Smaller hardening left open: an empty passphrase is accepted; `create` accepts
any Argon2id parameters the format allows, down to 8 KiB of memory and one pass; a tampered key
block can demand up to 1 GiB of memory and 16 passes before its unwrap fails (the format's limits,
encrypted.md §5); and the meta tag's associated data buffers the whole manifest chain.

**Formal methods.** Considered and not adopted for what is built: the primitives are a library's
and a published construction's, and the file protocol's hazards are crash interleavings that the
simulator already explores. A model checker (TLA+ or similar) would earn its cost on the
replication protocol before it is built — the key-block item, the `(txid, key_generation)` cursor,
keyless replicas and promotion (§8).

### Removed in the 2026-10-20 simplification

Mechanisms that existed only to survive edge cases, now handled by the fail-closed rule:
a DEK-derived tag on the key block (so a process without the credential could repair it — it now
leaves the pair alone); forwarded credential changes from page clients and the per-file KEK on
the wire (owner-only now); a cached-DEK SSH resume; budget-charged scratch counter maps; a DEK id
in the key block and meta slot with an optional pin at `open` (substitution is excluded like
rollback, and a stale client learns its DEK is stale from the meta tag alone).

### The 2026-12 public-key advisories

Evaluated 2026-12-06: **no change to the suite or the format.** In early December 2026 the NSA
advised an immediate transition to post-quantum cryptography, and secondhand reports tied it to an
unpublished, apparently classical, cryptanalysis result against 256-bit elliptic curves (P-256, and
by inference Curve25519). The advisory was read through commentary that quotes it, not directly,
and no paper is public, so the details are unconfirmed.

Those reports concern key establishment and signatures. jed has neither: suite `1` is AES-256
(XAES-256-GCM pages, AES-256-GCM key wrap), HKDF-SHA-256 and Argon2id (§3, §5), and no core, the
CLI, `web/` or `migrate/` uses an elliptic curve, RSA, TLS or a signature. None of the reports
gives evidence against symmetric ciphers or hash functions, and 256-bit keys were already the
quantum-conservative size, so a file captured today is not exposed to a later break of this kind.
The `md5` / `sha*` SQL functions track PostgreSQL and protect nothing.

What the reports do reach is outside the engine:

- **`ssh://` databases** (§8, cli.md). Key exchange and host and user keys are the user's SSH
  configuration; jed adds no options. The credential crosses that stream, so its confidentiality
  is only as good as the SSH key exchange: a recorded session whose key exchange is later broken
  yields the credential. Hosts that care use an OpenSSH with a hybrid post-quantum key exchange,
  and the advice above — a credential of its own for a database reached over SSH — matters more.
- **Anything that adds public-key cryptography later** (replication transport, signed backups or
  releases) starts from the then-current guidance rather than a 256-bit curve alone, and is a new
  dependency decision under CLAUDE.md §14.

Reopen this if a published result implicates AES, SHA-2, HKDF or Argon2id.

## References

- [XAES-256-GCM (C2SP)](https://github.com/C2SP/C2SP/blob/main/XAES-256-GCM.md), its
  [design write-up](https://words.filippo.io/xaes-256-gcm/), and
  [Benhamouda, Halevi, Kampanakis, Krawczyk, ePrint 2025/878](https://eprint.iacr.org/2025/878)
- [RFC 8452, AES-GCM-SIV](https://www.rfc-editor.org/rfc/rfc8452) §9
- [RFC 9106, Argon2](https://www.rfc-editor.org/rfc/rfc9106) (§4 parameter recommendations)
- [Envelope encryption](https://docs.aws.amazon.com/kms/latest/developerguide/kms-cryptography.html)
- [RustCrypto AES backends](https://docs.rs/aes/latest/aes/), [Go AES timing](https://pkg.go.dev/crypto/aes),
  [Noble ciphers](https://github.com/paulmillr/noble-ciphers)
- [virtio-rng entropy-leak reporting](https://lore.kernel.org/lkml/Y9lBeymca9eFaJ33@zx2c4.com/T/):
  the VM-snapshot reseed window
- Measurements: `bench/aead/README.md` and `bench/aead/results/`
