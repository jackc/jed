# Decisions and compatibility pins — design

> How to read and write the rest of the spec. Every core must be byte-identical in results, errors,
> cost, estimates, plan choice, EXPLAIN text and memory abort points (CLAUDE.md §8), and there is
> no reference implementation (CLAUDE.md §2). So the spec has to state far more than a language
> reference would. Some of what it states is a decision about what jed is. Much of the rest is
> stated only so that independent cores agree. The two need different change rules, and this doc
> names them.

## 1. Three tiers

Every normative statement in the spec belongs to exactly one tier.

**Decision.** What jed means to the people who use it:
- the rows and types a statement produces and the errors it raises (with their SQLSTATEs);
- transaction, session and storage semantics;
- the guardrails themselves: that cost is metered deterministically, that `max_cost` aborts with
  `54P01` before a statement overruns it, that the memory accounts bound what they say they bound,
  and that every core agrees on all of it;
- the compatibility promise for files;
- every deliberate PostgreSQL divergence.

Changing a decision changes jed's behavior. It needs a reason stated in the owning doc and an entry
in the override ledger where PostgreSQL is involved, and it is never made in passing.

**Compatibility pin.** A choice the spec fixes only so that the cores agree, where some other
choice would serve users as well or better. Examples:
- the order in which work is charged to the meter;
- which plan node an `EXPLAIN ANALYZE` charge is reported under;
- a tie order, an estimator default, a fan-out constant;
- an entry in the logical size schedule;
- the page-allocation order that decides where `54P06` falls.

A pin binds as tightly as a decision does today: every core in the differential set implements it
exactly, and the corpus asserts it. What differs is how freely it may change. When a faster,
simpler or more accurate approach exists, change the pin. The spec text, the Rust, Go and
TypeScript cores and the corpus values it moves all change together in one change (CLAUDE.md §2).
That a pin's current value is what the cores already do is no argument for keeping it.

A pin marked **artifact** records behavior that fell out of how the first implementation was
structured rather than from a choice. An example is an uncorrelated subquery that re-runs per row
because it sits inside a derived table. The spec states artifacts plainly so that cores can agree
on them. They are the first candidates for change when someone works that area.

**Unspecified.** How a core arrives at its observables: data structures, value representation,
algorithms, evaluation strategy, its internal plan form, how it tracks state. The spec leaves these
alone wherever every choice yields the same observables (§2). It may describe a mechanism only as
an informative example, introduced as such ("one way is …"). When a mechanism is the easiest way to
explain a pin, state the pin as the observable result and the mechanism as an example, so that a
core built differently can still comply. The Haskell experiment's entries 26, 31, 39, 43, 45 and 49
(`impl/haskell-native/FINDINGS.md`) are cases where a quite different mechanism produced identical
observables. The spec should allow every one of them.

## 2. Observables

A pin fixes an observable and stops there. The observables are:
- statement results, column types, errors and their SQLSTATEs;
- the actual cost (`# cost:`), cost-limit decisions and reported debits. Checkpoint granularity and charge order are replaceable pins ([cost.md §6](cost.md));
- estimates, the selected plan and every byte of `EXPLAIN` output, with or without `ANALYZE`;
- query-memory (`54P05`) and storage (`54P06`) abort points, and the balances reported to the host;
- the bytes of a file and its key encodings;
- everything the host API reports.

Message text is not an observable ([conformance.md](conformance.md)). Neither is anything a core
does that changes none of the above: the order in which it computes two independent values, how
it stores a row, whether it shares a node in memory.

## 3. Default tiers by subject

Most of the spec does not need paragraph-by-paragraph labels, because the subject sets the tier:

| subject | default tier |
|---|---|
| SQL results, types, errors, NULL logic, casts, collation order, transaction and session semantics | decision |
| the existence and guarantees of the cost meter, the ceiling and `54P01` ([cost.md](cost.md) §1, §6), the nesting and size limits (§7–§7g), and the memory accounts ([memory.md](memory.md) §2, §8.1) | decision |
| cost accrual rules: which unit fires where, how often, in what order ([cost.md](cost.md) §3), and the unit weights | pin |
| estimator inputs, defaults, arithmetic and tie orders ([estimator.md](estimator.md), [statistics.md](statistics.md)) | pin |
| planner rewrites, candidate enumeration and plan choice ([planner.md](planner.md)) | pin |
| EXPLAIN node names, detail attributes, spelling and ANALYZE attribution ([explain.md](explain.md)) | pin |
| the logical size schedule, reserve and release points ([memory.md](memory.md) §3–§7), and the commit planner's page counts (§8.2–§8.4) | pin |
| on-disk bytes, key encodings and compiled collation weights | pin, persisted (§4) |

Two kinds of label override the subject default:
- A paragraph that begins **Decision.** is a decision wherever it appears. An example is a cost rule
  that exists to keep a guardrail sound, such as the rule that no unbounded work goes uncharged.
- A paragraph that begins **Pin.** or **Pin (artifact).** is a compatibility pin in a decision-tier
  subject. An example is which of two failing foreign keys is reported.

A paragraph that begins **Informative.** describes a mechanism the spec does not require.

## 4. Persisted pins

Some pins reach the file: the page layout, key encodings, the shape of a stored index, the weights a
tailored collation compiles to. Their values are as arbitrary as any other pin's, but a written
file outlives the binary that wrote it. A change to one therefore follows the format-change rule
(CLAUDE.md §9): bump the format version, update [format.md](../fileformat/format.md) and the
goldens, and change every core in the same change. For compiled collation weights the version is
the collation's own ([collation.md](collation.md) §12). Persisted pins may change, but at a higher
cost.

## 5. What hosts may rely on

Decisions are stable across versions. Pins are deterministic for a given jed version, across cores,
platforms and runs, but are **not promised stable across versions**. That covers a statement's
actual cost, its estimates, its chosen plan, its EXPLAIN text, and its `54P05` and `54P06` points.
A host that sets `max_cost` or a memory limit sets it against the version it runs. A pin change
moves these numbers; it never moves a result or an error class.

## 6. Writing spec text

- **State the observable.** Before writing a mechanism into a doc, ask whether a core with a
  different mechanism but identical observables would comply. If it would not, restate the rule in
  terms of what is observed.
- **Label the exceptions.** Use the §3 labels when a paragraph's tier differs from its subject's
  default. Mark artifacts as artifacts, and say what the less accidental behavior would be when it
  is known.
- **Don't promote pins.** Do not argue against an improvement because "the spec says so" when what
  the spec says is a pin. Re-pin it instead.
- **Triage findings.** A gap found by an independent core is settled in one of three ways: leave it
  unspecified (the observables do not depend on it), state a pin, or record a decision. Do not
  default to transcribing what the Go core happens to do.
