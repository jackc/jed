# Java experiment scope and host matrix

The current opt-in target is `d2ba131fb81233097f52e990f197be703a02fb75`, format v91.
See [the charter](java-native-experiment.md) and [verification evidence](../../impl/java-native/VERIFICATION.md)
for the identities and scope of the reported runs.

## Stable Java 25 refresh at format v91

| Area | Verified scope |
| --- | --- |
| SQL, errors, costs and plans | 1,061 files attempted per mode, all applicable files passed. Memory 1,058, plain 923, encrypted 922 |
| Storage | 111 exact images, 83 catalog and tree checks, 315 encrypted body pages, 28 plaintext recovery fixtures |
| Integrity | All 76 reports from 37 shared images plus memory and cancellation checks |
| Processes | All 35 scenarios across the 16 Java, Go, Rust and Node pairings |
| Concurrency | 12,000 Java snapshot checks and 4,000 Go checks |
| Faults | 33 saved traces with a focused rerun, four review traces and the generated profiles recorded in VERIFICATION.md |

## Historical acceptance at format v75

The matrix below records the stable run of all 14 gates at
`6788ec9b6d4e5ed97de2874c7a6ebe90b36acf2f`, format v75. The JDK 28 rows and
the performance row are from `3e5962f9a` unless stated.

| Area | Required scope | Recorded acceptance |
| --- | --- | --- |
| SQL, types, built-ins, errors, costs, plans | Entire frozen implemented surface | All nine complete SQL inventories pass on one frozen source |
| SQL inventory | All 922 files, with canonical mode exclusions | Stable at `6788ec9b6`: 920 memory, 812 plain and 811 encrypted applicable files pass; JDK 28 and value-class variants: memory inventory, see VERIFICATION.md |
| Persisted storage | Exact v75 pages (type directory, catalog tree, kind 6/7 regions, enum/domain/matview/host-type entries), validated COW, reclamation, encryption | Stable: all 100 shared golden images, interchange, process and recovery gates pass; JDK 28/value-class storage gates last ran at `6b2ffb613` |
| Shared processes | Protocol-v2 ownership, clients, reader pins, transport, commit notices | Stable: all 34 scenarios across 16 Java/Go/Rust/TypeScript pairings pass (544 cases) |
| Concurrency | Shared ordered schedules and unordered threaded invariants | Seven schedules pass sequential/threaded; per variant, 12,000 Java snapshot checks plus 4,000 Go checks pass |
| Faults and recovery | All 26 saved traces plus generated profiles | Stable: 26 saved + 66 generated pass (83 exact peer comparisons, 9 intrinsic checks); four additional review traces pass |
| Java host APIs | Owned rows, prepared statements, cancellation, host functions, resource limits | Complete host suites pass on all three variants |
| Ordinary JDK 28 and value-class variant | Same semantic engine and applicable corpus | Both pass all 14 acceptance gates, matching the stable variant |
| Performance | Matched Go/Rust workloads, startup, warmup, steady state, memory, concurrent reads and durable writes | Completed 24 workloads × five actors × three repeats and 72 separate Java memory probes; exact results/costs match. Shared-host load and bounded warmup limit timings; converged steady state is not established |
| Default repository tasks | Java absent from normal setup/tests/CI | Complete rerun passes all 18 aggregate CI steps, including 20 browser tests. Java remains opt-in |
| PostgreSQL oracle | Applicable SQL regressions under declared profile | Profile checked; individual probes and their limitations recorded in verification |

| Host boundary | Implementation / constraint |
| --- | --- |
| Runtime | Pinned Temurin 25.0.5+8; no stable preview requirement |
| Platform | Linux x86-64; other platforms unverified and native file coordination fails closed |
| Memory storage | Packed page/tree seam, same logical SQL and resource contracts |
| Local files | JDK file I/O; narrow Linux FFM for `flock`, directory durability and atomic no-replace publication |
| Multiple processes | Stable lock bundle and owner page service; no PID files or stale-lock stealing |
| Remote transport | Host-supplied duplex `PageTransport` and `PageRelay`; core opens no network listener |
| Scheduling | Blocking public API; ordinary or virtual threads; no required executor or async wrapper |
| Crypto | JDK digests, AES and HKDF; approved BC 1.86 only for Argon2id and its necessary helpers |
| Packaging | Local JAR experiment; no publication, JDBC, ORM or reactive adapter |
| Preview | Explicit value objects on pinned JDK 28 EA; no preview semantic fork |

Guardrails are deterministic logical budgets, not hard JVM heap limits. Native
host operations and cryptographic provider internals do not make the handwritten
Java engine a wrapper around another core. Production delivery, other platforms,
GraalVM Native Image and promotion remain outside this authorization.
