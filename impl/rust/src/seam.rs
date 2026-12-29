// The entropy + clock sources (spec/design/entropy.md, spec/design/environment.md §4) — the two
// outside inputs that feed the volatile UUID generators (uuidv4/uuidv7) and the clock functions:
//
//   - a RANDOM SOURCE — fills N bytes; the default is the OS CSPRNG, drawn PER VALUE (so production
//     UUIDs are unpredictable, not derived from a single seeded PRNG).
//   - a CLOCK SOURCE  — returns micros since the Unix epoch; the default is the wall clock.
//
// A host installs its sources in an `Environment` (crate::environment); the environment fixes WHICH
// source a database uses, never the source's internal state. The provided controllable sources below
// (a reseedable splitmix64 stream, a manual clock, an advancing clock) are what a host installs for
// reproducibility and what the conformance harness drives for its `# seed:` / `# clock:` /
// `# clock_advance:` directives, which is what makes the generators byte-identical across cores. The
// engine itself contains NO production PRNG — splitmix64 lives here only as the provided
// DETERMINISTIC source a caller may opt into; it is never the default.
//
// Sources are SHARED objects: one environment may serve many databases and sessions at once, on
// many threads. So every source is `Send + Sync` and keeps its state behind a `Mutex` or an atomic.

use crate::environment::Environment;
use crate::error::{EngineError, Result, SqlState};
use std::cell::Cell;
use std::rc::Rc;
use std::sync::atomic::{AtomicI64, Ordering};
use std::sync::{Arc, Mutex};

/// A host random source: fills `buf` with `buf.len()` random bytes. Shared across every database and
/// session using its environment, so it takes `&self` and must be `Send + Sync`.
pub trait RandomSource: Send + Sync {
    /// Fill the entire buffer with random bytes.
    fn fill(&self, buf: &mut [u8]) -> Result<()>;
}

/// A host clock source: returns micros since the Unix epoch. Shared like [`RandomSource`].
pub trait ClockSource: Send + Sync {
    /// Return microseconds since the Unix epoch.
    fn now_micros(&self) -> i64;
}

/// The OS CSPRNG (the default random source): one draw of OS entropy per fill (the approved
/// `getrandom` dependency — CLAUDE.md §14; Rust `std` has no OS RNG).
struct OsRandom;

impl RandomSource for OsRandom {
    fn fill(&self, buf: &mut [u8]) -> Result<()> {
        getrandom::fill(buf)
            .map_err(|_| EngineError::new(SqlState::IoError, "OS entropy source unavailable"))
    }
}

/// The default random source: the OS CSPRNG, drawn per value (production — unpredictable output).
pub fn os_random_source() -> Arc<dyn RandomSource> {
    Arc::new(OsRandom)
}

/// The wall clock (the default clock source).
struct WallClock;

impl ClockSource for WallClock {
    fn now_micros(&self) -> i64 {
        use std::time::{SystemTime, UNIX_EPOCH};
        match SystemTime::now().duration_since(UNIX_EPOCH) {
            Ok(d) => d.as_micros() as i64,
            Err(e) => -(e.duration().as_micros() as i64),
        }
    }
}

/// The default clock source: the wall clock.
pub fn wall_clock() -> Arc<dyn ClockSource> {
    Arc::new(WallClock)
}

// splitmix64 constants (entropy.md §2; identical to the bench PRNG, re-authored as engine data).
const GAMMA: u64 = 0x9E37_79B9_7F4A_7C15;
const MIX1: u64 = 0xBF58_476D_1CE4_E5B9;
const MIX2: u64 = 0x94D0_49BB_1331_11EB;

/// The provided **deterministic** random source: a splitmix64 stream seeded with a `u64`, serialized
/// big-endian in 8-byte chunks (a final partial chunk takes the high bytes of one more draw — never
/// hit by the 16-/8-byte uuid fills). This is what a host installs for reproducibility and what the
/// conformance harness drives for the `# seed:` directive; it is byte-pinned in
/// spec/encoding/prng.toml and asserted cross-core (entropy.md §2). Not the production default.
pub struct SeededRandom {
    state: Mutex<u64>,
}

impl SeededRandom {
    /// A stream seeded with `seed`.
    pub fn new(seed: u64) -> Self {
        SeededRandom {
            state: Mutex::new(seed),
        }
    }

    /// Restart the stream exactly as a fresh source seeded with `seed` would begin.
    pub fn reseed(&self, seed: u64) {
        *self.state.lock().expect("seeded random lock not poisoned") = seed;
    }
}

impl RandomSource for SeededRandom {
    fn fill(&self, buf: &mut [u8]) -> Result<()> {
        let mut state = self.state.lock().expect("seeded random lock not poisoned");
        let mut i = 0;
        while i < buf.len() {
            *state = state.wrapping_add(GAMMA);
            let mut x = *state;
            x = (x ^ (x >> 30)).wrapping_mul(MIX1);
            x = (x ^ (x >> 27)).wrapping_mul(MIX2);
            let bytes = (x ^ (x >> 31)).to_be_bytes();
            let n = (buf.len() - i).min(8);
            buf[i..i + n].copy_from_slice(&bytes[..n]);
            i += n;
        }
        Ok(())
    }
}

/// A shared [`SeededRandom`] seeded with `seed`, ready to install in an environment while the caller
/// keeps the `Arc` to reseed it.
pub fn seeded_random_source(seed: u64) -> Arc<SeededRandom> {
    Arc::new(SeededRandom::new(seed))
}

/// The provided **manual** clock source: returns the instant it was last set to, until the host sets
/// or advances it. The `# clock:` directive sets one (entropy.md §6); a host wanting a frozen instant
/// installs one too.
#[derive(Debug)]
pub struct ManualClock {
    micros: AtomicI64,
}

impl ManualClock {
    /// A clock reading `micros`.
    pub fn new(micros: i64) -> Self {
        ManualClock {
            micros: AtomicI64::new(micros),
        }
    }

    /// Set the reading to `micros`.
    pub fn set(&self, micros: i64) {
        self.micros.store(micros, Ordering::SeqCst);
    }

    /// Move the reading forward by `step` micros (wrapping, like the advancing clock).
    pub fn advance(&self, step: i64) {
        self.micros.fetch_add(step, Ordering::SeqCst); // atomic add wraps on overflow
    }
}

impl ClockSource for ManualClock {
    fn now_micros(&self) -> i64 {
        self.micros.load(Ordering::SeqCst)
    }
}

/// A shared [`ManualClock`] reading `micros`, ready to install while the caller keeps the `Arc`.
pub fn manual_clock(micros: i64) -> Arc<ManualClock> {
    Arc::new(ManualClock::new(micros))
}

/// The provided **advancing** clock source: returns `start`, then `start+step`, `start+2·step`, …
/// — one increment per read. The `# clock_advance:` directive drives one (entropy.md §6) to make
/// `clock_timestamp()`'s per-call reads deterministic and distinguishable from the statement-stable
/// `now()` cross-core; the draw order follows expression-evaluation order.
#[derive(Debug)]
pub struct AdvancingClock {
    /// `(next reading, step)`.
    state: Mutex<(i64, i64)>,
}

impl AdvancingClock {
    /// A clock whose next read returns `start`, each later read `step` more.
    pub fn new(start: i64, step: i64) -> Self {
        AdvancingClock {
            state: Mutex::new((start, step)),
        }
    }

    /// Restart the sequence: the next read returns `start`, each later read `step` more.
    pub fn reset(&self, start: i64, step: i64) {
        *self
            .state
            .lock()
            .expect("advancing clock lock not poisoned") = (start, step);
    }
}

impl ClockSource for AdvancingClock {
    fn now_micros(&self) -> i64 {
        let mut state = self
            .state
            .lock()
            .expect("advancing clock lock not poisoned");
        let v = state.0;
        state.0 = v.wrapping_add(state.1);
        v
    }
}

/// A shared [`AdvancingClock`], ready to install while the caller keeps the `Arc` to reset it.
pub fn advancing_clock(start: i64, step: i64) -> Arc<AdvancingClock> {
    Arc::new(AdvancingClock::new(start, step))
}

/// A transaction's clock cell (entropy.md §1 "Stability scope"): the transaction clock, resolved by
/// the transaction's first clock read and then reused by every now()-family reader of every statement
/// in it. A new cell per transaction — an explicit block (`Engine::begin_tx`) or an autocommit
/// statement's own implicit transaction (`SessionState::reset_statement_memory`); savepoints keep it.
/// Shared (`Rc`) by the transaction's statements' `StmtRng`s; interior mutability like the rest of
/// the seam state.
#[derive(Default)]
pub struct TxClock {
    micros: Cell<Option<i64>>,
}

impl TxClock {
    pub fn new() -> Rc<Self> {
        Rc::new(Self::default())
    }
}

/// The per-statement mutable entropy/clock state: the uuidv7 monotonic counter, the once-resolved
/// statement clock (read by uuidv7 only), and a reference to its transaction's clock cell, which the
/// now() family reads (entropy.md §1, §5 — each resolved once and reused, so a statement's time
/// cannot vary row-to-row nor a transaction's statement-to-statement). A statement has exactly one,
/// minted at statement start beside its meter (`SessionState::reset_statement_memory`) and reached
/// through `SessionState::statement_rng` by every block, subquery, set-operation arm and write/DDL
/// path of the statement. The PRNG state itself lives in the environment's [`RandomSource`], not
/// here. Its fields are `Cell`s so it is used through the `&`-shared `EvalEnv` (interior mutability —
/// the draw order is fixed by eval order regardless).
pub struct StmtRng {
    counter: Cell<u32>,
    clock: Cell<Option<i64>>,
    tx: Rc<TxClock>,
}

impl Default for StmtRng {
    fn default() -> Self {
        Self::new()
    }
}

impl StmtRng {
    /// A StmtRng over a fresh transaction clock cell of its own (a context with no transaction: a
    /// unit test, a standalone evaluation).
    pub fn new() -> Self {
        Self::with_tx(TxClock::new())
    }

    /// A StmtRng over the transaction clock cell `tx`.
    pub fn with_tx(tx: Rc<TxClock>) -> Self {
        StmtRng {
            counter: Cell::new(0),
            clock: Cell::new(None),
            tx,
        }
    }

    /// Whether the transaction clock is already resolved, so reading it reads no source.
    pub(crate) fn tx_resolved(&self) -> bool {
        self.tx.micros.get().is_some()
    }

    /// The transaction clock cell this statement reads.
    pub fn tx_clock(&self) -> Rc<TxClock> {
        self.tx.clone()
    }

    /// Read the environment's clock once and apply the shared-read rule (entropy.md §1): a read made
    /// while the transaction clock is unresolved resolves it, and a read made for a cached clock
    /// reader (`stmt` true: the now() family or uuidv7) also resolves the statement clock.
    fn source_read(&self, env: &Environment, stmt: bool) -> i64 {
        let v = env.now_micros();
        if self.tx.micros.get().is_none() {
            self.tx.micros.set(Some(v));
        }
        if stmt && self.clock.get().is_none() {
            self.clock.set(Some(v));
        }
        v
    }

    /// The transaction clock in micros since the Unix epoch — what now(), CURRENT_DATE,
    /// LOCALTIMESTAMP / LOCALTIME, the clock-relative date literals and age(x) read (entropy.md §1).
    /// Reads the source only while the transaction clock is unresolved.
    pub fn transaction_clock_micros(&self, env: &Environment) -> i64 {
        match self.tx.micros.get() {
            Some(v) => v,
            None => self.source_read(env, true),
        }
    }

    /// The statement clock in micros since the Unix epoch, resolved once (entropy.md §1, §5): the
    /// environment's clock source. Read by uuidv7 only, so its timestamp keeps moving between the
    /// statements of a transaction.
    pub fn statement_clock_micros(&self, env: &Environment) -> i64 {
        match self.clock.get() {
            Some(v) => v,
            None => self.source_read(env, true),
        }
    }

    /// A fresh read of the environment's clock in micros since the Unix epoch — used by
    /// clock_timestamp() (entropy.md §1), which reads on EVERY call (VOLATILE) and never uses a cache.
    /// The read resolves the transaction clock when that is still unresolved, never the statement
    /// clock.
    pub fn clock_now_micros(&self, env: &Environment) -> i64 {
        self.source_read(env, false)
    }

    /// uuidv4 — 16 bytes from the environment's random source, version/variant overwritten (entropy.md §3).
    pub fn uuid_v4(&self, env: &Environment) -> Result<[u8; 16]> {
        let mut b = [0u8; 16];
        env.fill(&mut b)?;
        Ok(crate::uuid::build_v4(b))
    }

    /// uuidv7 — the 48-bit ms of `shifted_micros` (the statement clock, possibly interval-shifted by
    /// the caller), a per-statement monotonic counter in rand_a, and 62 random bits (8 bytes from
    /// the environment's random source) in rand_b (entropy.md §3). An out-of-48-bit ms traps `22008`.
    pub fn uuid_v7(&self, env: &Environment, shifted_micros: i64) -> Result<[u8; 16]> {
        let unix_ms = shifted_micros.div_euclid(1000);
        if !(0..(1i64 << 48)).contains(&unix_ms) {
            return Err(EngineError::new(
                SqlState::DatetimeFieldOverflow,
                "uuidv7 timestamp out of range",
            ));
        }
        let counter = (self.counter.get() & 0x0FFF) as u16;
        self.counter.set(self.counter.get().wrapping_add(1));
        let mut rand_b = [0u8; 8];
        env.fill(&mut rand_b)?;
        Ok(crate::uuid::build_v7(unix_ms as u64, counter, rand_b))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::uuid::{extract_timestamp_micros, extract_version};
    use crate::value::parse_uuid;

    /// An environment with the provided deterministic random source (seed) + a manual clock — the
    /// test path.
    fn seeded(seed: u64, clock: i64) -> Environment {
        Environment::builder()
            .random_source(seeded_random_source(seed))
            .clock_source(manual_clock(clock))
            .build()
    }

    #[test]
    fn splitmix64_matches_pinned_vectors() {
        // The provided seeded source must fill bytes from the spec'd byte-exact stream
        // (spec/design/entropy.md §2). seed 1 → 910a2dec89025cc1, beeb8da1658eec67, f893a2eefb32555e.
        let src = SeededRandom::new(1);
        let mut buf = [0u8; 24];
        src.fill(&mut buf).unwrap();
        assert_eq!(&buf[0..8], &0x910a_2dec_8902_5cc1u64.to_be_bytes());
        assert_eq!(&buf[8..16], &0xbeeb_8da1_658e_ec67u64.to_be_bytes());
        assert_eq!(&buf[16..24], &0xf893_a2ee_fb32_555eu64.to_be_bytes());
    }

    #[test]
    fn reseed_restarts_the_stream() {
        // Reseeding restarts the stream exactly as a fresh source with that seed.
        let src = SeededRandom::new(7);
        let mut first = [0u8; 16];
        src.fill(&mut first).unwrap();
        let mut skipped = [0u8; 8];
        src.fill(&mut skipped).unwrap();
        src.reseed(7);
        let mut again = [0u8; 16];
        src.fill(&mut again).unwrap();
        assert_eq!(first, again);
        src.reseed(1);
        let mut one = [0u8; 8];
        src.fill(&mut one).unwrap();
        assert_eq!(one, 0x910a_2dec_8902_5cc1u64.to_be_bytes());
    }

    #[test]
    fn uuid_v4_is_deterministic_and_well_formed() {
        let env = seeded(1, 0);
        let r = StmtRng::new();
        let b = r.uuid_v4(&env).unwrap();
        // Two splitmix64 draws (910a2dec89025cc1, beeb8da1658eec67), version 4 + RFC variant.
        assert_eq!(
            b,
            parse_uuid("910a2dec-8902-4cc1-beeb-8da1658eec67").unwrap()
        );
        assert_eq!(extract_version(&b), Some(4));
        assert_eq!(b[8] & 0xC0, 0x80); // RFC variant
    }

    #[test]
    fn uuid_v7_embeds_clock_and_is_monotonic() {
        let clock = 1_721_056_591_872_000_i64; // micros; ms = 1721056591872
        let env = seeded(42, clock);
        let r = StmtRng::new();
        let a = r.uuid_v7(&env, clock).unwrap();
        let b = r.uuid_v7(&env, clock).unwrap();
        // Version 7, RFC variant, and the embedded ms round-trips through the extractor.
        assert_eq!(extract_version(&a), Some(7));
        assert_eq!(extract_timestamp_micros(&a), Some(1_721_056_591_872_000));
        // Same statement clock → monotonic by the per-statement counter (a < b), uuidv7's reason
        // to exist. Distinct values.
        assert!(
            a < b,
            "uuidv7 must be monotonic within a statement-millisecond"
        );
        assert_ne!(a, b);
    }

    #[test]
    fn default_environment_uses_os_entropy_and_wall_clock() {
        // The PRODUCTION path: the default environment's OS entropy (getrandom) per draw + the wall
        // clock. Assert only STRUCTURAL invariants (always true), so the test outcome is
        // deterministic while still exercising getrandom + SystemTime at runtime.
        let env = Environment::default();
        let r = StmtRng::new();
        let v4 = r.uuid_v4(&env).unwrap();
        assert_eq!(extract_version(&v4), Some(4));
        assert_eq!(v4[8] & 0xC0, 0x80); // RFC variant
        let clk = r.statement_clock_micros(&env);
        let v7 = r.uuid_v7(&env, clk).unwrap();
        assert_eq!(extract_version(&v7), Some(7));
        // The embedded instant is a plausible wall-clock time (after 2020-01-01).
        assert!(extract_timestamp_micros(&v7).unwrap() > 1_577_836_800_000_000);
    }

    #[test]
    fn manual_clock_sets_and_advances() {
        let clk = ManualClock::new(5);
        assert_eq!(clk.now_micros(), 5);
        assert_eq!(clk.now_micros(), 5); // a read never moves it
        clk.advance(10);
        assert_eq!(clk.now_micros(), 15);
        clk.set(-3);
        assert_eq!(clk.now_micros(), -3);
    }

    #[test]
    fn advancing_clock_steps_per_read_and_now_caches() {
        // The advancing clock yields start, start+step, … one increment per read (entropy.md §6).
        let clk = AdvancingClock::new(1_000, 1);
        assert_eq!(clk.now_micros(), 1_000);
        assert_eq!(clk.now_micros(), 1_001);
        assert_eq!(clk.now_micros(), 1_002);
        clk.reset(50, 5);
        assert_eq!(clk.now_micros(), 50);
        assert_eq!(clk.now_micros(), 55);

        // The statement clock (statement_clock_micros, uuidv7's) and the transaction clock
        // (transaction_clock_micros, now()'s) read ONCE and cache: the first read, 1000, resolves
        // both, and they stay 1000 even as clock_timestamp() (clock_now_micros) keeps advancing the
        // SAME source — the stable-vs-volatile distinction, made deterministic.
        let env = Environment::builder()
            .clock_source(advancing_clock(1_000, 1))
            .build();
        let r = StmtRng::new();
        assert_eq!(r.statement_clock_micros(&env), 1_000); // first read → 1000, cached
        assert_eq!(r.clock_now_micros(&env), 1_001); // per-call read advances the source
        assert_eq!(r.clock_now_micros(&env), 1_002);
        assert_eq!(r.statement_clock_micros(&env), 1_000); // still the cached statement clock
        assert_eq!(r.transaction_clock_micros(&env), 1_000); // the shared first read

        // A clock_timestamp() read made first resolves the transaction clock but not the statement
        // clock (entropy.md §1): the next statement over the same transaction cell reads afresh for
        // uuidv7.
        let r = StmtRng::new();
        assert_eq!(r.clock_now_micros(&env), 1_003);
        assert_eq!(r.transaction_clock_micros(&env), 1_003); // clock_timestamp()'s read
        assert_eq!(r.statement_clock_micros(&env), 1_004); // a fresh read
        let next = StmtRng::with_tx(r.tx_clock());
        assert_eq!(next.transaction_clock_micros(&env), 1_003); // the shared cell's
        assert_eq!(next.statement_clock_micros(&env), 1_005); // a fresh read
    }

    #[test]
    fn uuid_v7_rejects_out_of_range_ms() {
        let env = seeded(1, 0);
        let r = StmtRng::new();
        // A pre-epoch (negative) instant has no RFC 9562 v7 representation → 22008.
        assert!(r.uuid_v7(&env, -1).is_err());
        // Beyond 2^48 ms also traps.
        assert!(r.uuid_v7(&env, (1i64 << 48) * 1000).is_err());
    }

    /// A cursor's statement keeps its one StmtRng across fetches (entropy.md §5 "One `StmtRng` per
    /// statement"): a statement run on the same session between two fetches mints its own StmtRng
    /// and never moves the cursor's statement clock, and a deferred cursor resolves its clock once
    /// for all its arms. The corpus runs one record at a time, so interleaving a cursor with a later
    /// statement is host-API surface only this test reaches. An advancing clock makes every fresh
    /// read distinct. Mirrors impl/go/seam_test.go `TestCursorKeepsItsStatementClock`.
    #[test]
    fn cursor_keeps_its_statement_clock() {
        use crate::value::Value;
        const START: i64 = 1_721_056_591_872_000;
        const STEP: i64 = 1_000_000;
        let clock = advancing_clock(START, STEP);
        let env = Environment::builder().clock_source(clock.clone()).build();
        let db = crate::Database::create_memory(crate::MemoryOptions {
            environment: env,
            ..Default::default()
        })
        .unwrap();
        let mut s = db.session(crate::SessionOptions::default()).unwrap();
        for sql in [
            "CREATE TABLE t (id i32 PRIMARY KEY)",
            "INSERT INTO t VALUES (1), (2), (3)",
        ] {
            s.query_outcome(sql, &[]).unwrap();
        }
        let micros = |v: &Value| match v {
            Value::Timestamptz(m) => *m,
            other => panic!("expected timestamptz, got {other:?}"),
        };
        let now_once = |s: &mut crate::Session| -> i64 {
            let row = s
                .query("SELECT now()", &[])
                .unwrap()
                .next()
                .unwrap()
                .unwrap();
            micros(&row[0])
        };

        // A streaming scan cursor: the first fetch resolves the statement clock (START); a statement
        // run before the next fetch reads its own (START + STEP); the remaining fetches keep START.
        clock.reset(START, STEP);
        let mut rows = s.query("SELECT now() FROM t", &[]).unwrap();
        let first = rows.next().expect("a first row").unwrap();
        assert_eq!(micros(&first[0]), START, "first fetch now()");
        assert_eq!(
            now_once(&mut s),
            START + STEP,
            "interleaved statement now()"
        );
        let mut n = 1;
        for row in &mut rows {
            n += 1;
            assert_eq!(
                micros(&row.unwrap()[0]),
                START,
                "fetch {n} now(): want the cursor's statement clock"
            );
        }
        assert_eq!(n, 3);

        // A deferred set-operation cursor runs at its first fetch, after a later statement read the
        // clock: both arms share the cursor's own statement clock (START + STEP), not the later
        // statement's (START), and not one read per arm.
        clock.reset(START, STEP);
        let rows = s.query("SELECT now() UNION ALL SELECT now()", &[]).unwrap();
        assert_eq!(now_once(&mut s), START, "interleaved statement now()");
        let mut n = 0;
        for row in rows {
            n += 1;
            assert_eq!(micros(&row.unwrap()[0]), START + STEP, "arm {n} now()");
        }
        assert_eq!(n, 2);
    }

    /// The transaction clock (entropy.md §1): the host API's blocks — `Session::begin` and the
    /// closure form `Session::view` — share one clock across their statements, resolved by the
    /// block's first clock read, while uuidv7's statement clock takes a fresh read per statement. A
    /// cursor opened in a block keeps the block's transaction clock after COMMIT and after a later
    /// block resolves a different one. The corpus cannot express the host-API blocks or a cursor
    /// interleaved with later statements. An advancing clock makes every fresh read distinct.
    /// Mirrors impl/go/seam_test.go `TestTransactionClockSpansHostBlocksAndCursors`.
    #[test]
    fn transaction_clock_spans_host_blocks_and_cursors() {
        use crate::value::Value;
        const START: i64 = 1_721_056_591_872_000;
        const STEP: i64 = 1_000_000;
        let clock = advancing_clock(START, STEP);
        let env = Environment::builder().clock_source(clock.clone()).build();
        let db = crate::Database::create_memory(crate::MemoryOptions {
            environment: env,
            ..Default::default()
        })
        .unwrap();
        let mut s = db.session(crate::SessionOptions::default()).unwrap();
        for sql in [
            "CREATE TABLE t (id i32 PRIMARY KEY)",
            "INSERT INTO t VALUES (1), (2), (3)",
        ] {
            s.query_outcome(sql, &[]).unwrap();
        }
        let micros = |v: &Value| match v {
            Value::Timestamptz(m) => *m,
            other => panic!("expected timestamptz, got {other:?}"),
        };
        let one = |rows: Result<crate::Rows>| -> Vec<Value> {
            rows.unwrap().next().expect("a row").unwrap().into_values()
        };

        // Session::begin: the first statement resolves the block's clock (START); later statements
        // reuse it while uuidv7 and clock_timestamp() each take a fresh read.
        clock.reset(START, STEP);
        s.execute("BEGIN READ WRITE", &[]).map(|_| ()).unwrap();
        assert_eq!(
            micros(&one(s.query("SELECT now()", &[]))[0]),
            START,
            "block now()"
        );
        let row = one(s.query(
            "SELECT now(), uuid_extract_timestamp(uuidv7()), clock_timestamp(), \
             CURRENT_DATE = 'today'::date",
            &[],
        ));
        assert_eq!(micros(&row[0]), START, "second statement now()");
        assert_eq!(
            micros(&row[1]),
            START + STEP,
            "second statement uuidv7 instant: the statement clock"
        );
        assert_eq!(
            micros(&row[2]),
            START + 2 * STEP,
            "second statement clock_timestamp()"
        );
        assert_eq!(row[3], Value::Bool(true));
        // A cursor opened in the block: its first fetch reads the block's clock.
        let mut cur = s.query("SELECT now() FROM t", &[]).unwrap();
        let first = cur.next().expect("a first cursor row").unwrap();
        assert_eq!(micros(&first[0]), START, "cursor first fetch now()");
        s.commit().unwrap();

        // Session::view (read only): a new block resolves a new clock (the next read), shared by its
        // statements; the cursor still yields the committed block's clock.
        let block_clock = s
            .view(|tx| {
                let c = micros(&one(tx.query("SELECT clock_timestamp()", &[]))[0]);
                assert_eq!(
                    micros(&one(tx.query("SELECT now()", &[]))[0]),
                    c,
                    "view block now(): its first read"
                );
                Ok(c)
            })
            .unwrap();
        assert_eq!(block_clock, START + 3 * STEP, "view block clock");
        let mut n = 1;
        for row in &mut cur {
            n += 1;
            assert_eq!(
                micros(&row.unwrap()[0]),
                START,
                "cursor fetch {n} now(): want the committed block's clock"
            );
        }
        assert_eq!(n, 3);

        // Outside a block each statement is its own transaction: a fresh read.
        assert_eq!(
            micros(&one(s.query("SELECT now()", &[]))[0]),
            START + 4 * STEP,
            "autocommit now()"
        );
    }
}

impl std::fmt::Debug for SeededRandom {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("SeededRandom").finish_non_exhaustive()
    }
}
