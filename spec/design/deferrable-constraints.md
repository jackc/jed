# Deferrable constraints — design

> **Status: design only, not implemented. Waiting on the maintainer decisions in §9.** Nothing here
> is built: `DEFERRABLE`, `INITIALLY DEFERRED` and `SET CONSTRAINTS` are still syntax errors. This
> doc is the plan for `DEFERRABLE` `UNIQUE`, `PRIMARY KEY`, `FOREIGN KEY` and `EXCLUDE` constraints
> and `SET CONSTRAINTS`, fitted to jed's single-writer model ([transactions.md](transactions.md)).
> Constraint behavior today is in [constraints.md](constraints.md) and [gist.md §7](gist.md).

## 1. Surface (PostgreSQL's)

```sql
-- a constraint attribute, after the constraint (column or table form)
UNIQUE (a) [NOT DEFERRABLE | DEFERRABLE] [INITIALLY IMMEDIATE | INITIALLY DEFERRED]
PRIMARY KEY (a) …same…
FOREIGN KEY (a) REFERENCES p … same, after the actions …
EXCLUDE USING gist (…) [WHERE (…)] …same…

SET CONSTRAINTS { ALL | name [, ...] } { DEFERRED | IMMEDIATE }
```

- The default is `NOT DEFERRABLE` (and so `INITIALLY IMMEDIATE`). `INITIALLY DEFERRED` implies
  `DEFERRABLE`; `NOT DEFERRABLE INITIALLY DEFERRED` is `42601` (*constraint declared INITIALLY
  DEFERRED must be DEFERRABLE*); a repeated or contradictory clause is `42601` (*multiple
  DEFERRABLE/NOT DEFERRABLE clauses not allowed*, and the `INITIALLY` twin); the attributes after a
  column `CHECK` or `NOT NULL` are `42601` (*misplaced DEFERRABLE clause*). (All probed against
  PostgreSQL 18.)
- `ALTER TABLE … ADD CONSTRAINT` takes the same attributes. `ALTER TABLE … ALTER CONSTRAINT name
  [NOT] DEFERRABLE [INITIALLY …]` is a separate follow-on (PostgreSQL allows it on FKs only).
- `SET CONSTRAINTS` acts on the current transaction only. Outside an explicit block it is a no-op
  success (PostgreSQL adds a `25P01` warning, *SET CONSTRAINTS can only be used in transaction
  blocks*; jed has no warning channel). A name that
  matches no constraint is `42704`; a named constraint that is not deferrable is `42809` (*constraint
  "x" is not deferrable*). `ALL` affects every deferrable constraint; a non-deferrable one is never
  deferred. Names are unqualified constraint names, matched across every table in scope (main, temp,
  attached), as PostgreSQL matches across the search path.
- `SET CONSTRAINTS … IMMEDIATE` checks every pending deferred check of the affected constraints at
  once (§4) and raises the first violation like a statement error.

## 2. What jed already does (the immediate mode)

jed validates UNIQUE, PK, FK and EXCLUDE at the **end of each statement**, against the statement's
end state, inside its two-phase pass ([constraints.md §6.5/§7](constraints.md), the "end-state"
divergence). That is PostgreSQL's **`DEFERRABLE INITIALLY IMMEDIATE`** behavior, not its
`NOT DEFERRABLE` per-row behavior. So:

- `NOT DEFERRABLE` and `DEFERRABLE INITIALLY IMMEDIATE` behave identically in jed (the existing
  documented divergence covers both). Only the **deferred** mode is new behavior.
- `NO ACTION` and `RESTRICT` stay identical while the FK is immediate. Once an FK is deferred, its
  `NO ACTION` parent-side check moves to commit while `RESTRICT` stays at the statement end
  (PostgreSQL's rule) — the first place jed would distinguish them.

## 3. The model: a per-transaction pending-check set

A deferred constraint's check does not run at the statement end; instead the statement records
**what to check** in the transaction's **pending-check set**, and the checks run at `COMMIT` (or at
`SET CONSTRAINTS … IMMEDIATE`). Single-writer makes this simple: the only rows that can violate a
deferred constraint are the ones this transaction wrote, and no other writer can change the
committed state underneath it.

**What is recorded** (one entry per affected key, deduplicated):

| Constraint | Recorded by | Entry | Checked as |
|---|---|---|---|
| `UNIQUE` (deferred) | INSERT, UPDATE of a key column | the index name + the new key tuple | at most one live row has that tuple (NULL tuples never recorded) |
| `EXCLUDE` (deferred) | INSERT, UPDATE of an element column | the constraint name + the row's storage key | the row, if still live, conflicts with no other row (the §7 probe) |
| FK child side (deferred) | INSERT, UPDATE of an FK column | the FK name + the new FK tuple | some parent row has the tuple (MATCH rules unchanged) |
| FK parent side, `NO ACTION` (deferred) | DELETE, UPDATE of a referenced column | the FK name + the old referenced tuple | no child row still references the tuple, unless a parent row with it exists again |

Referential **actions** (`CASCADE`, `SET NULL`, `SET DEFAULT`) still run at the statement end;
PostgreSQL never defers them. A `RESTRICT` FK is never deferred.

**The check reads the final state.** Each entry is re-evaluated against the transaction's working
state at check time, so an entry whose row was later deleted, or whose violation was later repaired,
passes — exactly PostgreSQL's "the constraint holds at commit" rule, and the natural end-state rule
jed already applies per statement.

**Storage stays valid while a check is pending.**

- A secondary `UNIQUE` index entry already carries the storage-key suffix
  ([indexes.md §3](indexes.md)), so two rows with the same key tuple are storable; the deferred mode
  only skips the statement-end probe.
- A GiST leaf store holds overlapping entries by construction; `EXCLUDE` likewise only skips the
  probe.
- A **PRIMARY KEY is the table's storage key** — two rows with the same primary key cannot exist,
  even for one statement. A deferred primary key therefore cannot be stored. See §9 question 1.

**Order and errors at commit.** Checks run in a pinned order: constraint kind (PK, UNIQUE, EXCLUDE,
FK child, FK parent), then constraint name byte order, then entry key byte order. The first failure
raises its usual SQLSTATE and message (`23505`, `23P01`, `23503`, with the usual `Detail`), the
transaction is rolled back (PostgreSQL: *COMMIT* fails and the transaction is aborted), and the
session leaves the block. In autocommit, the statement's implicit commit runs the checks, so a
deferred constraint in autocommit behaves as an immediate one, as in PostgreSQL.

**Savepoints.** The pending-check set and the per-transaction `SET CONSTRAINTS` overrides are
transaction state, so a savepoint frame captures them and `ROLLBACK TO` restores them
([transactions.md §11](transactions.md)). Both are persistent structures (an ordered map), so the
frame copy stays O(1).

**`ON CONFLICT`.** A deferrable UNIQUE or EXCLUDE constraint (even when currently immediate) cannot
be an arbiter: `55000` (*ON CONFLICT does not support deferrable unique constraints/exclusion
constraints as arbiters*), as in PostgreSQL. A deferrable constraint that is not an arbiter is still
enforced (immediately or at commit).

## 4. `SET CONSTRAINTS` and mode resolution

A constraint's mode for a statement is: the transaction's `SET CONSTRAINTS` override for it if any
(the latest `SET CONSTRAINTS` naming it or `ALL` wins), else its declared `INITIALLY` mode. `SET
CONSTRAINTS x IMMEDIATE` also runs, at once, every pending entry of `x` (the §3 order), then removes
those entries; a failure is an ordinary statement error (the block enters the failed state,
[transactions.md §6](transactions.md)). `SET CONSTRAINTS x DEFERRED` affects only later statements.

## 5. Cost and memory

- Recording an entry is metered like the immediate check's bookkeeping it replaces; each entry is
  charged to the query-memory account while pending (it is retained transaction state, like the
  pending-write bytes, [memory.md §7](memory.md)).
- The commit-time checks run the same probes the immediate checks run and charge the same units
  (`index_probe`, `gist_descent`, `page_read`, …, [cost.md](cost.md)). Which meter they charge is
  §9 question 3.

## 6. Persistence (a format version bump)

Each constraint gains two bits — `deferrable`, `initially_deferred` (only with `deferrable`):

- `UNIQUE` / `PRIMARY KEY`: the per-index flags byte (a free bit pair, only with `unique` and
  `is_constraint`; the primary key's flags live in the table entry).
- `FOREIGN KEY`: the FK entry's flags.
- `EXCLUDE`: the exclusion entry.

A reader rejects a bit outside its legal shape as `XX001`. Goldens, `verify.rb`, the integrity check
and a corrupt-entry reader test per core land with it, as for every format change.

## 7. Introspection

`jed_constraints` gains `deferrable` and `initially_deferred` columns (PostgreSQL's
`pg_constraint.condeferrable` / `condeferred`). Host introspection mirrors them.

## 8. Testing

Corpus: the surface and its errors; deferred UNIQUE swap (`UPDATE t SET k = k + 1` already passes
immediately — the deferred test is two statements that pass through a duplicate); deferred FK
insert-child-before-parent; deferred `NO ACTION` delete-then-reinsert-parent; `RESTRICT` stays
immediate; `SET CONSTRAINTS ALL IMMEDIATE` firing a pending violation; commit-time failure rolls the
whole transaction back; savepoint rollback discards pending entries; `ON CONFLICT` arbiter `55000`.
Most of it is oracle-checkable except `COMMIT`-time failures, which the single-transaction oracle
replay cannot express (they go in hand-checked files, as `ddl/exclusion_temp_txn.test` does). The
schedule corpus gains a case showing a deferred check never sees another session's writes (there
are none: single writer).

## 9. Decisions needed before implementation

1. **Deferrable PRIMARY KEY.** The primary key is the table's storage key, so a transient duplicate
   cannot be stored. Options: (a) `DEFERRABLE` on a primary key is `0A000`, a documented divergence;
   (b) store a deferred-PK table under a synthetic rowid key with the PK as a unique secondary index
   — a storage-layout change for those tables only. Recommendation: (a).
2. **The pending set's granularity.** Per-key entries (§3, exact, bounded by the transaction's writes)
   versus a per-constraint "touched" flag with a whole-table re-validation at commit (much simpler,
   O(table) per touched constraint). Recommendation: per-key.
3. **Which meter pays for commit-time checks.** The `COMMIT` statement's own meter (a cost-ceiling
   trip at `COMMIT` rolls the transaction back) versus charging each entry's check to the statement
   that recorded it, estimated at record time. Recommendation: `COMMIT`'s meter, with
   `SET CONSTRAINTS … IMMEDIATE` paying for its own checks.
4. **Is the work worth it now?** jed's immediate mode already validates at the statement end, which
   covers the most common reason to defer UNIQUE (swaps inside one `UPDATE`). The remaining uses are
   multi-statement: circular foreign keys, child-before-parent loads, and multi-statement key swaps.
5. **The report order at commit** (§3) is a pin, not a decision; it needs only agreement.
