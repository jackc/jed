// The TypeScript core's conformance harness (CLAUDE.md §7). Mirrors
// cmd/conformance/main.go: walk spec/conformance/suites, and for each .test file whose
// `# requires:` capabilities are all in this core's SUPPORTED_CAPABILITIES, run the
// sqllogictest-style records against a fresh Engine and compare output. Files needing
// a capability the core does not declare are SKIPPED (not failed). Needs no TOML.

import {
  appendFileSync,
  existsSync,
  mkdtempSync,
  readdirSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import process from "node:process";
import { Decimal } from "../decimal.ts";
import { runAsync, type Steps } from "../execution.ts";
import type { PageTransform } from "../pager.ts";
import { OwnerActor } from "./conformance_service.ts";
import type { EnvironmentBuilder } from "../environment.ts";
import { registerInet } from "../hostext/inet.ts";
import { registerLayouts } from "../hostext/layouts.ts";
import { registerTiers } from "../hostext/tiers.ts";
import { DEFAULT_WORK_MEM } from "../spill.ts";
import { resolveZone } from "../timezone.ts";
import {
  arrayValue,
  boolValue,
  compositeValue,
  decimalValue,
  intValue,
  nullValue,
  textValue,
  type Value,
} from "../value.ts";
import { type Credential, preferAsyncCryptoForTesting } from "../crypto.ts";
import { installWebCrypto } from "../crypto_web.ts";
import {
  AdvancingClock,
  attachMemory,
  type ClockSource,
  createDatabase,
  createMemoryDatabase,
  Database,
  drainOutcomeSteps,
  openWithTransformSteps,
  DEFAULT_MAX_SQL_LENGTH,
  DEFAULT_TEMP_BUFFERS,
  EngineError,
  Environment,
  ManualClock,
  osRandomSource,
  type Outcome,
  type Privilege,
  PrivilegeSet,
  privilegeFromName,
  queryMemoryPeak,
  queryMemoryUnderflows,
  queryOutcome,
  type RandomSource,
  SeededRandom,
  openDatabase,
  type Session,
  setSpillDirForTest,
  SUPPORTED_CAPABILITIES,
  tempSpills,
  catTreeVerify,
  verifyLivePages,
  wallClock,
} from "../tooling.ts";

// SwitchableRandom is the harness's own random source (spec/design/environment.md §4): OS entropy
// by default, and — for a record carrying `# seed:` — a SeededRandom reseeded before the record, so
// the uuid generators are byte-identical across cores. Installed once in the environment of every
// database the harness runs records against; the per-record directive only switches its state.
class SwitchableRandom implements RandomSource {
  private readonly seeded = new SeededRandom(0n);
  private active = false;

  // useSeed reseeds the deterministic stream and switches to it.
  useSeed(seed: bigint): void {
    this.seeded.reseed(seed);
    this.active = true;
  }

  // useOs switches back to OS entropy.
  useOs(): void {
    this.active = false;
  }

  fill(buf: Uint8Array): void {
    if (this.active) this.seeded.fill(buf);
    else osRandomSource().fill(buf);
  }
}

// SwitchableClock is the harness's own clock source: the wall clock by default, a ManualClock set
// for a `# clock:` record, or an AdvancingClock reset for a `# clock_advance:` record.
class SwitchableClock implements ClockSource {
  private readonly manual = new ManualClock(0n);
  private readonly advancing = new AdvancingClock(0n, 0n);
  private mode: "wall" | "manual" | "advancing" = "wall";

  useManual(micros: bigint): void {
    this.manual.set(micros);
    this.mode = "manual";
  }

  useAdvancing(start: bigint, step: bigint): void {
    this.advancing.reset(start, step);
    this.mode = "advancing";
  }

  useWall(): void {
    this.mode = "wall";
  }

  nowMicros(): bigint {
    if (this.mode === "manual") return this.manual.nowMicros();
    if (this.mode === "advancing") return this.advancing.nowMicros();
    return wallClock().nowMicros();
  }
}

const harnessRandom = new SwitchableRandom();
const harnessClock = new SwitchableClock();

function unicodeBundlePath(): string {
  return join(repoRoot(), "spec", "collation", "fixtures", "unicode.jucd");
}

function tzBundlePath(): string {
  return join(repoRoot(), "spec", "tz", "fixtures", "tzdata.jtz");
}

// fileEnvironment builds the environment a corpus file runs against: the harness's switchable
// sources, plus jed's pinned production Unicode bundle when the file loads a collation or opens a
// fixture, and the pinned JTZ bundle when it loads time-zone data. The harness acts as the HOST
// (environment.md §3): the data goes into the environment passed at create/open, and the
// `# load-collation:` / `# load-timezone:` directives then assert the named entry resolves. A
// `# load-extension: <name>` directive registers that example host extension (host-types.md §11) on
// the environment the same way.
function fileEnvironment(text: string): Environment {
  const b = Environment.builder().randomSource(harnessRandom).clockSource(harnessClock);
  let unicode = false;
  let tz = false;
  const extensions: string[] = [];
  for (const raw of text.split("\n")) {
    const t = raw.trim();
    if (!t.startsWith("#")) continue;
    if (parseLoadCollationDirective(t) !== null) unicode = true;
    if (parseFixtureDirective(t) !== null && existsSync(unicodeBundlePath())) unicode = true;
    if (parseLoadTimezoneDirective(t) !== null) tz = true;
    const ext = parseLoadExtensionDirective(t);
    if (ext !== null) extensions.push(ext);
  }
  if (unicode) b.loadUnicodeData(readFileSync(unicodeBundlePath()));
  if (tz) b.loadTimeZoneData(readFileSync(tzBundlePath()));
  for (const name of extensions) {
    const register = HOST_EXTENSIONS.get(name);
    if (register === undefined) throw new Error(`load-extension: unknown extension "${name}"`);
    register(b);
  }
  return b.build();
}

// The example host extensions a corpus file can load (host-types.md §11).
const HOST_EXTENSIONS = new Map<string, (b: EnvironmentBuilder) => unknown>([
  ["inet", registerInet],
  ["layouts", registerLayouts],
  ["tiers", registerTiers],
]);

// parseLoadExtensionDirective parses a `# load-extension: <name>` line. Returns the name, or null if
// not this directive.
function parseLoadExtensionDirective(line: string): string | null {
  const rest = line.replace(/^#/, "").trim();
  if (!rest.startsWith("load-extension:")) return null;
  return rest.slice("load-extension:".length).trim();
}

function repoRoot(): string {
  let dir = import.meta.dirname; // .../impl/ts/src/bin
  for (;;) {
    if (existsSync(join(dir, "spec", "conformance", "suites"))) return dir;
    const parent = dirname(dir);
    if (parent === dir) throw new Error("could not locate spec/conformance/suites");
    dir = parent;
  }
}

// The corpus root: spec/conformance/suites, or JED_CONFORMANCE_SUITES when set (a tooling override,
// so a generator such as the NoREC sweep walks its files from a scratch directory instead of writing
// them into the shared corpus tree).
function suitesDir(): string {
  return process.env.JED_CONFORMANCE_SUITES || join(repoRoot(), "spec", "conformance", "suites");
}

// parseLoadCollationDirective parses a `# load-collation: <name> = <fixture>[, <fixture>…]` line —
// the corpus's deterministic, host-free way to make a collation available before the records that use
// it (spec/design/collation.md §10). In the reference-only model the named collation is normally
// VENDORED (so the fixtures are an unused-but-documented fallback for a not-yet-vendored name,
// loadCollation). Returns [name, paths] or null if not this directive.
function parseLoadCollationDirective(line: string): [string, string[]] | null {
  const rest = line.slice(1).trim();
  if (!rest.startsWith("load-collation:")) return null;
  const body = rest.slice("load-collation:".length);
  const eq = body.indexOf("=");
  if (eq < 0) return null;
  const name = body.slice(0, eq).trim();
  const paths = body
    .slice(eq + 1)
    .split(",")
    .map((f) => f.trim())
    .filter((f) => f !== "");
  if (paths.length === 0) return null;
  return [name, paths];
}

// loadCollation asserts a collation named `name` is available to the records that follow
// (spec/design/collation.md §2/§9/§10). The harness acts as the HOST: fileEnvironment already loaded
// jed's own pinned production JUCD bundle (spec/collation/fixtures/unicode.jucd) into the file's
// environment, exactly as a production host would. A name no loaded bundle provides throws, naming it
// (the directive's fixture paths are now a documentary provenance note, not loaded).
function loadCollation(env: Environment, name: string): void {
  if (env.collation(name) !== undefined) return;
  throw new Error(`load-collation: collation "${name}" is not provided by the loaded bundle`);
}

// parseLoadTimezoneDirective parses a `# load-timezone: [<zone>]` line — the corpus's host-free way
// to make the IANA time-zone data available before the records that use AT TIME ZONE (timezones.md
// §11). Returns the (possibly empty) zone name, or null if not this directive.
function parseLoadTimezoneDirective(line: string): string | null {
  const rest = line.replace(/^#/, "").trim();
  if (!rest.startsWith("load-timezone:")) return null;
  return rest.slice("load-timezone:".length).trim();
}

// loadTimezone asserts the IANA time zones are available to the records that follow (timezones.md
// §3.3/§11). The harness acts as the HOST: fileEnvironment already loaded jed's pinned production JTZ
// bundle (spec/tz/fixtures/tzdata.jtz) into the file's environment; if a zone name was given, this
// asserts it resolves. A named zone no loaded bundle provides throws.
function loadTimezone(env: Environment, name: string): void {
  if (name === "" || resolveZone(name, env) !== undefined) return;
  throw new Error(`load-timezone: zone "${name}" is not provided by the loaded bundle`);
}

// parseTimezoneDirective parses a `# timezone: <zone>` line (spec/design/session.md §6.2, timezones.md
// §9.4): the SESSION time zone for the next record (the zone a timestamptz decomposes in). Per-record
// (reset to UTC after, like `# set:`). Distinct from `# load-timezone:` (which loads the bundle).
function parseTimezoneDirective(line: string): string | null {
  const rest = line.replace(/^#/, "").trim();
  if (!rest.startsWith("timezone:")) return null;
  return rest.slice("timezone:".length).trim();
}

// parseFixtureDirective parses a file-level `# fixture: <spec-relative-path>` line — the corpus's way
// to run a file against a PRE-BUILT database image instead of a fresh database, so a test can exercise
// on-disk state SQL cannot construct (a version-skewed collation pin + a wrong-for-loaded index — the
// skew read-safety regression, spec/design/collation.md §12/§14). The path is relative to spec/.
// Gated by the harness.fixture_open capability. The form `# fixture: <path> error <SQLSTATE>`
// (harness.fixture_open_error) instead requires the open to FAIL with that engine error, and the file
// then runs no records. Returns the path and the expected open error (null for a plain fixture), or
// null if not this directive.
function parseFixtureDirective(line: string): { path: string; wantCode: string | null } | null {
  const rest = line.replace(/^#/, "").trim();
  if (!rest.startsWith("fixture:")) return null;
  const fields = rest
    .slice("fixture:".length)
    .trim()
    .split(/\s+/)
    .filter((f) => f !== "");
  if (fields.length === 1) return { path: fields[0]!, wantCode: null };
  if (fields.length === 3 && fields[1] === "error")
    return { path: fields[0]!, wantCode: fields[2]! };
  return null;
}

// parseUpgradeCollationsDirective reports whether the line is a `# upgrade-collations:` directive — a
// file-level ACTION that runs the COLLATION UPGRADE migration (db.upgradeCollations) on the running
// database, clearing a version-skew so the records after it run against the migrated (read-write)
// state (spec/design/collation.md §12; capability harness.upgrade_collations).
function parseUpgradeCollationsDirective(line: string): boolean {
  return line.replace(/^#/, "").trim().startsWith("upgrade-collations:");
}

// parseAttachDirective parses a file-level `# attach: <name>` line (spec/design/attached-databases.md
// §6) — the corpus's way to attach a fresh, empty READ-WRITE in-memory database named <name> to the
// running handle before the records run, so SQL can `CREATE TABLE <name>.t`, populate it, and join
// across attachments. Returns the name, or null if not this directive. Gated by the harness.attach
// capability. In-memory attachments cannot survive the disk-mode reopen, so an # attach: file is
// # skip: disk.
function parseAttachDirective(line: string): string | null {
  const rest = line.replace(/^#/, "").trim();
  if (!rest.startsWith("attach:")) return null;
  const body = rest.slice("attach:".length).trim();
  return body === "" ? null : body;
}

// parseMaxStorageBytesDirective parses a file-level `# max_storage_bytes: N [database]` line
// (spec/design/memory.md §8.1): an ACTION that sets the committed-storage limit of `main` (or the named
// attachment) on the running handle from this point of the file on. The disk pass re-applies main's
// limit after each per-record reopen; an in-memory database and a file-backed one measure different
// things (§8.2 vs §8.7), so a file that pins trip points runs in one mode only. Returns [bytes,
// database], or null if not this directive.
function parseMaxStorageBytesDirective(line: string): [bigint, string] | null {
  const rest = line.replace(/^#/, "").trim();
  if (!rest.startsWith("max_storage_bytes:")) return null;
  const parts = rest.slice("max_storage_bytes:".length).trim().split(/\s+/);
  if (parts[0] === undefined || !/^-?\d+$/.test(parts[0])) return null;
  return [BigInt(parts[0]), parts[1] ?? "main"];
}

// openFixture opens the pre-built database image named by a `# fixture:` directive (path relative to
// spec/). The harness acts as the host: the file's environment carries jed's pinned production bundle
// (fileEnvironment) so any referenced collation resolves on open (a skewed pin still resolves — to a
// DIFFERENT version, which is the point), then it reconstructs the database in memory via loadEngine.
// The handle is read-WRITE so a write against a skewed table exercises the real XX002 guard
// (collation.md §12), not a read-only-handle error.
function openFixture(env: Environment, rel: string): Database {
  return Database.fromImage(readFileSync(join(repoRoot(), "spec", rel)), env);
}

function parseRequires(text: string): string[] {
  for (const raw of text.split("\n")) {
    const t = raw.trim();
    if (!t.startsWith("#")) continue;
    const rest = t.slice(1).trim();
    if (rest.startsWith("requires:")) {
      return rest
        .slice("requires:".length)
        .split(",")
        .map((c) => c.trim())
        .filter((c) => c.length > 0);
    }
  }
  return [];
}

type Cursor = { i: number };

function takeSQL(lines: string[], c: Cursor): string {
  const out: string[] = [];
  while (c.i < lines.length && lines[c.i]!.trim() !== "") {
    out.push(lines[c.i]!);
    c.i++;
  }
  return out.join("\n");
}

function takeSQLUntilSeparator(lines: string[], c: Cursor): string {
  const out: string[] = [];
  while (c.i < lines.length) {
    if (lines[c.i]!.trim() === "----") {
      c.i++;
      break;
    }
    out.push(lines[c.i]!);
    c.i++;
  }
  return out.join("\n");
}

function codeOf(err: unknown): string {
  return err instanceof EngineError ? err.code() : "?";
}

function msgOf(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

function applySort(flat: string[], cols: number, sortmode: string): string[] {
  if (sortmode === "valuesort") {
    return [...flat].sort();
  }
  if (sortmode === "rowsort") {
    const c = cols < 1 ? 1 : cols;
    const rows: string[][] = [];
    for (let i = 0; i + c <= flat.length; i += c) {
      rows.push(flat.slice(i, i + c));
    }
    rows.sort((a, b) => {
      const ka = a.join("\x00");
      const kb = b.join("\x00");
      return ka < kb ? -1 : ka > kb ? 1 : 0;
    });
    return rows.flat();
  }
  return flat;
}

// Drained is a record's materialized outcome plus each result cell rendered through the session that
// ran it (Session.render), so a timestamptz shows in that session's `# timezone:` zone
// (spec/design/timezones.md §9.5).
type Drained = { outcome: Outcome; cells: string[][] };

// EXPLAIN ANALYZE charges the inner execution separately from the displayed plan.
function checkSessionCost(sql: string, before: bigint, after: bigint, cost: bigint): void {
  const total = before + cost;
  const max = 9223372036854775807n;
  if (!isExplain(sql) && after !== (total > max ? max : total)) {
    throw new Error(`session cost ${before} -> ${after}, cursor cost ${cost}\n  SQL: ${sql}`);
  }
}

// drainQuery runs sql on sess and renders every result cell while the record's session zone is still
// in effect; a render failure (22008, only at jed's out-of-PG-range extremes) throws, failing the
// record like an output-time error fails a PG query. Mirrors the Rust harness's drain_query.
function drainQuery(sess: Session, sql: string, params: Value[] = []): Drained {
  const before = sess.lifetimeCost();
  const outcome = queryOutcome(sess, sql, params);
  checkSessionCost(sql, before, sess.lifetimeCost(), outcome.cost);
  const cells =
    outcome.kind === "query" ? outcome.rows.map((row) => row.map((v) => sess.render(v))) : [];
  return { outcome, cells };
}

// drainQueryAsync is drainQuery in the async-codec mode: the statement and its drain run as one
// continuation under runAsync, so every page read must await the asynchronous-only codec.
async function drainQueryAsync(sess: Session, sql: string, params: Value[] = []): Promise<Drained> {
  const before = sess.lifetimeCost();
  const outcome = await drive(
    (function* (): Steps<Outcome> {
      return yield* drainOutcomeSteps(yield* sess.querySteps(sql, params));
    })(),
  );
  checkSessionCost(sql, before, sess.lifetimeCost(), outcome.cost);
  const cells =
    outcome.kind === "query" ? outcome.rows.map((row) => row.map((v) => sess.render(v))) : [];
  return { outcome, cells };
}

function renderDrained(drained: Drained, cols: number, sortmode: string): string[] {
  return applySort(drained.cells.flat(), cols, sortmode);
}

function arrEq(a: string[], b: string[]): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (a[i] !== b[i]) return false;
  }
  return true;
}

// parseFloatCell parses an expected/actual float render cell to a JS number for the R-tag compare.
// Recognizes the PG/jed spellings the R column may carry: NaN, ±Infinity (and -0). Returns NaN for
// an unparseable cell (then both-NaN below would wrongly match — but a real float column never
// renders junk, so this is fine; the tolerant compare is only reached for an R-tagged column).
function parseFloatCell(s: string): number {
  if (s === "Infinity" || s === "+Infinity") return Infinity;
  if (s === "-Infinity") return -Infinity;
  return Number(s);
}

// floatCellsEqual is the R (real) render-tag's tolerant comparison (spec/design/float.md §9,
// conformance.md §1): parse both cells to f64 and consider them equal iff both NaN, OR bit-equal /
// Object.is (covers ±Inf and -0===+0 via the a===b arm), OR — for two finite values — within a
// small relative tolerance. A transcendental's last-ULP divergence and an expected value written in
// another layout never fail. This is the ONE tag compared by value, not by string.
function floatCellsEqual(expected: string, actual: string): boolean {
  const a = parseFloatCell(expected);
  const b = parseFloatCell(actual);
  const an = Number.isNaN(a);
  const bn = Number.isNaN(b);
  if (an || bn) return an && bn; // both NaN → equal; exactly one NaN → not
  if (a === b || Object.is(a, b)) return true; // ±Inf exact; -0 === +0 treated equal here
  if (Number.isFinite(a) && Number.isFinite(b)) {
    return Math.abs(a - b) <= 1e-9 * Math.max(Math.abs(a), Math.abs(b), 1);
  }
  return false;
}

// cellsEqual compares one result cell against its expected value, selecting the comparator by the
// column's coltype tag: an `R` (real/float) column compares by PARSED VALUE within a tolerance
// (floatCellsEqual); every other tag compares by exact string (the bit-exact, in-contract surface).
function cellsEqual(coltype: string, expected: string, actual: string): boolean {
  return coltype === "R" ? floatCellsEqual(expected, actual) : expected === actual;
}

// rowsEqual compares the actual vs expected flat cell arrays column-aware: a flat index's column is
// (index mod cols), whose coltype tag picks the comparator. Used after applySort has aligned both
// arrays (the R tag's tolerance only ever loosens equality, so sorting by string then comparing
// tolerantly is sound for the float renders the corpus produces).
function rowsEqual(coltypes: string, cols: number, actual: string[], expected: string[]): boolean {
  if (actual.length !== expected.length) return false;
  for (let i = 0; i < actual.length; i++) {
    const col = cols > 0 ? i % cols : 0;
    const tag = col < coltypes.length ? coltypes[col]! : "";
    if (!cellsEqual(tag, expected[i]!, actual[i]!)) return false;
  }
  return true;
}

// parseCostDirective parses a `# cost: N` directive line (CLAUDE.md §13). Returns the
// asserted cost, or null if the comment is not a cost directive.
function parseCostDirective(line: string): bigint | null {
  const m = line.match(/^#\s*cost:\s*(\S+)/);
  if (!m) return null;
  try {
    const n = BigInt(m[1]!);
    return n >= 0n ? n : null;
  } catch {
    return null;
  }
}

// parseMaxCostDirective parses a `# max_cost: N` directive line. Returns the caller-set cost
// ceiling to run the next record under, or null if not a max_cost directive. Mirrors `# cost:`,
// but instead of asserting the accrued cost it bounds it: the record is expected to abort with
// 54P01 once accrued cost reaches N (CLAUDE.md §13; spec/design/cost.md §6).
// parseQueryMemoryDirective parses `# max_query_memory_bytes: N` (memory.md §2) — any integer; a
// non-positive value is unlimited.
function parseQueryMemoryDirective(line: string): bigint | null {
  const m = line.match(/^#\s*max_query_memory_bytes:\s*(-?\d+)\s*$/);
  return m ? BigInt(m[1]!) : null;
}

// parseQueryMemoryEnv reads the whole-corpus accounting budget JED_CONFORMANCE_QUERY_MEMORY (integer
// bytes); absent ⇒ 0 (unlimited).
function parseQueryMemoryEnv(): bigint {
  const v = process.env.JED_CONFORMANCE_QUERY_MEMORY;
  if (v === undefined) return 0n;
  if (!/^-?\d+$/.test(v.trim())) {
    throw new Error("JED_CONFORMANCE_QUERY_MEMORY must be integer bytes");
  }
  return BigInt(v.trim());
}

function parseMaxCostDirective(line: string): bigint | null {
  const m = line.match(/^#\s*max_cost:\s*(\S+)/);
  if (!m) return null;
  try {
    const n = BigInt(m[1]!);
    return n >= 0n ? n : null;
  } catch {
    return null;
  }
}

// parseLifetimeMaxCostDirective parses a `# lifetime_max_cost: N` directive line. Returns the
// per-SESSION cumulative cost budget, or null if not one. Unlike `# max_cost:` (per-record, reset
// after each record), this is STICKY: it sets the session budget for the rest of the file (the
// cumulative cost builds across records on the one Engine the file runs against), so an ordered
// statement sequence can drive the session to its budget and assert the 54P02 abort — what the
// per-record `# cost:` directive cannot express (spec/design/session.md §5.4).
function parseLifetimeMaxCostDirective(line: string): bigint | null {
  const m = line.match(/^#\s*lifetime_max_cost:\s*(\S+)/);
  if (!m) return null;
  try {
    const n = BigInt(m[1]!);
    return n >= 0n ? n : null;
  } catch {
    return null;
  }
}

// parseMaxSqlLengthDirective parses a `# max_sql_length: N` directive line. Returns the per-handle
// input-size limit (bytes) to run the next record under, or null if not one. Mirrors `# max_cost:`:
// it lets a record set a small cap and assert that an over-long statement aborts with 54000
// (CLAUDE.md §13; cost.md §7, api.md §8). 0 is unlimited; absent ⇒ the engine default (1 MiB).
function parseMaxSqlLengthDirective(line: string): number | null {
  const m = line.match(/^#\s*max_sql_length:\s*(\S+)/);
  if (!m) return null;
  const n = Number(m[1]!);
  return Number.isInteger(n) && n >= 0 ? n : null;
}

// parsePrivSet parses a comma/whitespace-separated privilege list (SELECT, INSERT; EXECUTE; the
// keyword ALL = the four table privileges; NONE = the empty set) into a PrivilegeSet. Used by the
// # default_privileges: / # grant: / # revoke: directives (spec/design/session.md §5.3). Returns null
// on an unknown privilege name.
function parsePrivSet(list: string): PrivilegeSet | null {
  const body = list.trim();
  if (body.toUpperCase() === "NONE") return PrivilegeSet.empty();
  if (body.toUpperCase() === "ALL") return PrivilegeSet.allTable();
  let set = PrivilegeSet.empty();
  for (const tok of body.split(",")) {
    const name = tok.trim();
    if (name === "") continue;
    const p: Privilege | undefined = privilegeFromName(name);
    if (p === undefined) return null;
    set = set.with(p);
  }
  return set;
}

// parseDefaultPrivilegesDirective parses a `# default_privileges: SELECT, INSERT` directive line
// (spec/design/session.md §5.3): the table-privilege set granted to every table for the next record.
function parseDefaultPrivilegesDirective(line: string): PrivilegeSet | null {
  const m = line.match(/^#\s*default_privileges:\s*(.+)$/);
  if (!m) return null;
  return parsePrivSet(m[1]!);
}

// A parsed `# grant:` / `# revoke:` directive: a privilege set and the exact object it targets.
type PrivDelta = { privs: PrivilegeSet; object: string };

// parsePrivDelta parses a `PRIVS ON object` body: the privilege set and the single-word object name
// after the ON keyword (spec/design/session.md §5.3).
function parsePrivDelta(body: string): PrivDelta | null {
  const m = body.match(/^\s*(.+?)\s+[Oo][Nn]\s+(\S+)\s*$/);
  if (!m) return null;
  const privs = parsePrivSet(m[1]!);
  if (privs === null) return null;
  return { privs, object: m[2]! };
}

// parseGrantDirective parses a `# grant: PRIVS ON object` directive line (spec/design/session.md §5.3).
function parseGrantDirective(line: string): PrivDelta | null {
  const m = line.match(/^#\s*grant:\s*(.+)$/);
  if (!m) return null;
  return parsePrivDelta(m[1]!);
}

// parseRevokeDirective parses a `# revoke: PRIVS ON object` directive line (spec/design/session.md §5.3).
function parseRevokeDirective(line: string): PrivDelta | null {
  const m = line.match(/^#\s*revoke:\s*(.+)$/);
  if (!m) return null;
  return parsePrivDelta(m[1]!);
}

// parseAllowDdlDirective parses a `# allow_ddl: on|off` directive line (spec/design/session.md §5.3):
// whether DDL is permitted on the session for the next record.
function parseAllowDdlDirective(line: string): boolean | null {
  const m = line.match(/^#\s*allow_ddl:\s*(\S+)/);
  if (!m) return null;
  const v = m[1]!.toLowerCase();
  if (v === "on" || v === "true" || v === "yes") return true;
  if (v === "off" || v === "false" || v === "no") return false;
  return null;
}

// parseAllowTempDdlDirective parses a `# allow_temp_ddl: on|off` directive line (spec/design/
// temp-tables.md §5): whether session-local temporary-table DDL is permitted for the next record.
function parseAllowTempDdlDirective(line: string): boolean | null {
  const m = line.match(/^#\s*allow_temp_ddl:\s*(\S+)/);
  if (!m) return null;
  const v = m[1]!.toLowerCase();
  if (v === "on" || v === "true" || v === "yes") return true;
  if (v === "off" || v === "false" || v === "no") return false;
  return null;
}

// parseAllowHostKernelsDirective parses a `# allow_host_kernels: on|off` directive line (session.md
// §5.3, builtin-registration.md D12 item 5): the host-kernel gate for the next record only.
function parseAllowHostKernelsDirective(line: string): boolean | null {
  const m = line.match(/^#\s*allow_host_kernels:\s*(\S+)/);
  if (!m) return null;
  const v = m[1]!.toLowerCase();
  if (v === "on" || v === "true" || v === "yes") return true;
  if (v === "off" || v === "false" || v === "no") return false;
  return null;
}

// parseWorkMemDirective parses a `# work_mem: N` directive line (spec/design/spill.md §3): the
// work-memory budget in bytes (0 ⇒ unlimited, never spill) the next record runs under. It overrides
// JED_CONFORMANCE_WORK_MEM, so a record whose result depends on when operators spill (a query-memory
// threshold in the bounded-spill lane) pins it. Per-record, like `# max_cost:`.
function parseWorkMemDirective(line: string): number | null {
  const m = line.match(/^#\s*work_mem:\s*(\S+)/);
  if (!m) return null;
  const n = Number(m[1]);
  return Number.isSafeInteger(n) && n >= 0 ? n : null;
}

// parseMaxTempStorageDirective parses a `# max_temp_storage_bytes: N` directive line
// (spec/design/temp-tables.md §7): the per-session temp-table storage ceiling (bytes) to run the next
// record under (0 ⇒ unlimited). Mirrors `# max_cost:` — per-record, reset after — so a record can set a
// small ceiling and assert that an over-ceiling temp write traps 54P03.
function parseMaxTempStorageDirective(line: string): number | null {
  const m = line.match(/^#\s*max_temp_storage_bytes:\s*(\S+)/);
  if (!m) return null;
  const n = Number(m[1]);
  return Number.isInteger(n) ? n : null;
}

// parseSetDirective parses a `# set: name=value, name2=value2` directive line (spec/design/session.md
// §6.1): the session variables to set for the next record (reset after, like # seed: / # grant:).
// Each pair splits on the first `=`; names are dotted custom variables.
function parseSetDirective(line: string): Array<[string, string]> | null {
  const m = line.match(/^#\s*set:\s*(.*)$/);
  if (!m) return null;
  const pairs: Array<[string, string]> = [];
  for (const part of m[1]!.split(",")) {
    const trimmed = part.trim();
    if (trimmed === "") continue;
    const eq = trimmed.indexOf("=");
    if (eq < 0) return null;
    pairs.push([trimmed.slice(0, eq).trim(), trimmed.slice(eq + 1).trim()]);
  }
  return pairs;
}

// parseSeedDirective parses a `# seed: N` directive line (spec/design/entropy.md §6): the fixed
// PRNG seed (u64) to run the next record under, making the uuid generators cross-core identical.
function parseSeedDirective(line: string): bigint | null {
  const m = line.match(/^#\s*seed:\s*(\S+)/);
  if (!m) return null;
  try {
    return BigInt.asUintN(64, BigInt(m[1]!));
  } catch {
    return null;
  }
}

// parseClockDirective parses a `# clock: N` directive line (entropy.md §6): the fixed statement
// clock (i64 micros since the Unix epoch) to run the next record under, fixing uuidv7's instant.
function parseClockDirective(line: string): bigint | null {
  const m = line.match(/^#\s*clock:\s*(-?\S+)/);
  if (!m) return null;
  try {
    return BigInt(m[1]!);
  } catch {
    return null;
  }
}

// parseClockAdvanceDirective parses a `# clock_advance: start,step` directive line (entropy.md §6):
// an advancing clock (start, start+step, … one increment per read) so clock_timestamp()'s per-call
// reads are deterministic and distinguishable from the statement-stable now(). Returns [start, step].
function parseClockAdvanceDirective(line: string): [bigint, bigint] | null {
  const m = line.match(/^#\s*clock_advance:\s*(-?\d+)\s*,\s*(-?\d+)/);
  if (!m) return null;
  try {
    return [BigInt(m[1]!), BigInt(m[2]!)];
  } catch {
    return null;
  }
}

// The encrypted mode's transcript (spec/design/encryption.md §7): its cost-bearing outputs — every
// `# cost:` record's cost and every EXPLAIN's rows — which follow the variant's page capacity, so
// they are compared across cores (JED_CONFORMANCE_TRANSCRIPT) instead of against the corpus.
const transcript: string[] = [];
let currentFile = "";

// modeCredential is the encrypted mode's credential (JED_CONFORMANCE_ENCRYPTED=1,
// spec/design/encryption.md §7): the disk mode with every database file encrypted under a fixed host
// key. undefined when the mode is off.
function modeCredential(): Credential | undefined {
  return encryptedMode() ? { key: new Uint8Array(32).fill(0x4a) } : undefined;
}

function encryptedMode(): boolean {
  return process.env.JED_CONFORMANCE_ENCRYPTED === "1";
}

// transcribe records one cost-bearing output in the encrypted mode's transcript.
function transcribe(kind: string, sql: string, actual: string): void {
  const flat = (s: string) =>
    s.replaceAll("\\", "\\\\").replaceAll("\n", "\\n").replaceAll("\t", "\\t");
  transcript.push(`${currentFile}\t${kind}\t${flat(sql)}\t${flat(actual)}`);
}

// isExplain reports whether sql is an EXPLAIN, whose estimates are cost-bearing output.
function isExplain(sql: string): boolean {
  return /^explain/i.test(sql.trimStart());
}

// assertCost checks the accrued execution cost matches a pending `# cost:` directive.
function assertCost(expected: bigint | null, actual: bigint, sql: string): void {
  if (encryptedMode()) {
    if (expected !== null) transcribe("cost", sql, actual.toString());
    return;
  }
  if (expected !== null && expected !== actual) {
    throw new Error(`cost mismatch: expected ${expected}, got ${actual}\n  SQL: ${sql}`);
  }
}

// parseNamesDirective parses a `# names: a, b, ?column?` directive line. Returns the
// asserted output column names, or null if not a names directive (conformance.md §1).
function parseNamesDirective(line: string): string[] | null {
  const m = line.match(/^#\s*names:\s*(.+)$/);
  if (!m) return null;
  return m[1]!
    .split(",")
    .map((s) => s.trim())
    .filter((s) => s !== "");
}

// assertNames checks the query's output column names match a pending `# names:` directive.
function assertNames(expected: string[] | null, actual: string[], sql: string): void {
  if (expected !== null && !arrEq(expected, actual)) {
    throw new Error(
      `column-name mismatch\n  SQL: ${sql}\n  expected: ${JSON.stringify(expected)}\n  actual:   ${JSON.stringify(actual)}`,
    );
  }
}

// parseTypesDirective parses a `# types: i16, text, decimal` directive line. Returns the
// asserted output column types — each the canonical name of a result column's resolved type (the
// integer WIDTH, the unconstrained `decimal`, `unknown` for an untyped NULL), beyond the
// `I`/`T`/`D` rendering tag (conformance.md §1/§7); null if not a types directive.
function parseTypesDirective(line: string): string[] | null {
  const m = line.match(/^#\s*types:\s*(.+)$/);
  if (!m) return null;
  return m[1]!
    .split(",")
    .map((s) => s.trim())
    .filter((s) => s !== "");
}

// parseParamsDirective parses a `# params: 1, 'a', NULL` directive line (conformance.md §1.2): the
// host values the next record binds as $1..$N; null if not a params directive. A malformed value list
// throws.
function parseParamsDirective(line: string): Value[] | null {
  const m = line.match(/^#\s*params:(.*)$/);
  if (!m) return null;
  const values: Value[] = [];
  let rest = m[1]!.trim();
  while (rest !== "") {
    const [value, after] = takeParamValue(rest);
    values.push(value);
    rest = after.trim();
    if (rest === "") break;
    if (!rest.startsWith(","))
      throw new Error(`# params: expected \`,\` before ${JSON.stringify(rest)}`);
    rest = rest.slice(1).trim();
  }
  return values;
}

// takeParamValue reads one `# params:` value from the front of s: a single-quoted text (a doubled ''
// is one quote), NULL, true/false, an integer, a decimal with its written scale, or an ARRAY[…] /
// ROW(…) of values.
function takeParamValue(s: string): [Value, string] {
  const list = s.match(/^(ARRAY\s*\[|ROW\s*\()/);
  if (list !== null) {
    const isArray = list[0].startsWith("ARRAY");
    const close = isArray ? "]" : ")";
    let rest = s.slice(list[0].length).trim();
    const items: Value[] = [];
    while (!rest.startsWith(close)) {
      if (rest === "") throw new Error(`# params: unterminated list value ${JSON.stringify(s)}`);
      const [item, after] = takeParamValue(rest);
      items.push(item);
      rest = after.trim();
      if (rest.startsWith(close)) break;
      if (!rest.startsWith(",")) {
        throw new Error(`# params: expected \`,\` or \`${close}\` before ${JSON.stringify(rest)}`);
      }
      rest = rest.slice(1).trim();
    }
    if (isArray) return [arrayValue(items), rest.slice(1)];
    if (items.length === 0) throw new Error("# params: ROW() needs at least one field");
    return [compositeValue(items), rest.slice(1)];
  }
  if (s.startsWith("'")) {
    let text = "";
    for (let i = 1; i < s.length; i++) {
      if (s[i] !== "'") {
        text += s[i];
        continue;
      }
      if (s[i + 1] === "'") {
        text += "'";
        i++;
        continue;
      }
      return [textValue(text), s.slice(i + 1)];
    }
    throw new Error(`# params: unterminated text value ${JSON.stringify(s)}`);
  }
  // A scalar token runs to the next separator or the close of an enclosing ARRAY[…] / ROW(…).
  const end = s.search(/[,\])]/);
  const token = (end < 0 ? s : s.slice(0, end)).trim();
  const rest = end < 0 ? "" : s.slice(end);
  if (token === "NULL") return [nullValue(), rest];
  if (token === "true" || token === "false") return [boolValue(token === "true"), rest];
  if (/^-?[0-9]+$/.test(token)) {
    const n = BigInt(token);
    if (n < -(2n ** 63n) || n > 2n ** 63n - 1n) {
      throw new Error(`# params: integer ${token} is outside i64`);
    }
    return [intValue(n), rest];
  }
  const dec = token.match(/^(-?)([0-9]+)\.([0-9]+)$/);
  if (dec) {
    return [
      decimalValue(Decimal.fromDigitsScale(dec[1] === "-", dec[2]! + dec[3]!, dec[3]!.length)),
      rest,
    ];
  }
  throw new Error(`# params: unrecognized value ${JSON.stringify(token)}`);
}

// assertTypes checks the query's output column types match a pending `# types:` directive.
function assertTypes(expected: string[] | null, actual: string[], sql: string): void {
  if (expected !== null && !arrEq(expected, actual)) {
    throw new Error(
      `column-type mismatch\n  SQL: ${sql}\n  expected: ${JSON.stringify(expected)}\n  actual:   ${JSON.stringify(actual)}`,
    );
  }
}

// runFile runs all records in one .test file against a fresh database.
// The file being walked, for JED_CONFORMANCE_QUERY_MEMORY_PEAKS (the per-record query-memory peak
// mode, mise run conformance:query_memory).
let peakRel = "";

// recordPeak appends the peak query-memory balance of record `ordinal` of the current file when the
// peak mode is on. Every core writes the same file<TAB>ordinal<TAB>peak lines, so a diff of the three
// outputs checks every record's minimal passing budget across cores (memory.md §8). Each line also
// carries the main database's committed storage after the record (memory.md §8.4): the cross-core check
// that in-memory page allocation and compaction agree record by record.
function recordPeak(ordinal: number, db: Database): void {
  const path = process.env.JED_CONFORMANCE_QUERY_MEMORY_PEAKS;
  if (path === undefined || path === "") return;
  const storage = db.storageBytes("main");
  appendFileSync(path, `${peakRel}\t${ordinal}\t${queryMemoryPeak.value}\t${storage}\n`);
}

// forcedTempBuffers is the forced temp-spill mode's resident budget (JED_CONFORMANCE_TEMP_BUFFERS,
// bytes): memory-mode databases get a spill sink and every session this temp_buffers, so each temp
// domain past it spills to a scratch file (spec/design/temp-tables.md §6). null when unset.
function forcedTempBuffers(): number | null {
  const v = process.env.JED_CONFORMANCE_TEMP_BUFFERS;
  if (v === undefined) return null;
  const n = Number(v);
  if (!Number.isSafeInteger(n) || n < 0) {
    throw new Error("JED_CONFORMANCE_TEMP_BUFFERS must be nonnegative bytes");
  }
  return n;
}

// createsTempTable reports whether a corpus file creates a session-local temp table (the forced
// temp-spill mode's file set).
function createsTempTable(text: string): boolean {
  const upper = text.toUpperCase();
  return upper.includes("CREATE TEMP ") || upper.includes("CREATE TEMPORARY ");
}

// serviceOwner is the owner actor in service mode (spec/pageservice/README.md §7); null in the memory
// and disk modes. clientRecords counts the records a page client ran.
let serviceOwner: OwnerActor | null = null;
let clientRecords = 0;

// asyncCodec is the async-codec mode (main): disk reopens install AsyncIdentityCodec and records run
// through runAsync.
let asyncCodec = false;

// AsyncIdentityCodec is a page codec with ONLY asynchronous forms (ts-runtime.md §11.5): it changes no
// byte, but a synchronous encode or decode fails with the pager's explicit "this page codec is
// asynchronous" error, so every page read and write must go through an awaited continuation. It
// returns fresh buffers, as a real codec would.
class AsyncIdentityCodec implements PageTransform {
  // Pages crossing the seam over the whole walk, reported at the end so the mode cannot pass vacuously.
  static encoded = 0;
  static decoded = 0;
  async encodeAsync(_index: number, page: Uint8Array): Promise<Uint8Array> {
    AsyncIdentityCodec.encoded++;
    return page.slice();
  }
  async decodeAsync(_index: number, stored: Uint8Array): Promise<Uint8Array> {
    AsyncIdentityCodec.decoded++;
    return stored.slice();
  }
}

// drive runs a continuation with the async driver, yielding through setImmediate rather than the
// default clamped timer so cooperative turns stay cheap.
function drive<T>(steps: Steps<T>): Promise<T> {
  return runAsync(steps, { schedule: (resume) => setImmediate(resume) });
}

// openAsyncCodec reopens the temp image through the async loader with the async-only codec installed.
// No lock bundle: page-service paths stay synchronous (ts-runtime.md §11.1). The image itself was
// created by the synchronous create before the codec existed, also out of scope there.
async function openAsyncCodec(path: string, env: Environment): Promise<Database> {
  const engine = await drive(
    openWithTransformSteps(
      path,
      { skipFsync: true, environment: env, credential: modeCredential() },
      new AsyncIdentityCodec(),
    ),
  );
  return Database.fromEngine(engine);
}

// closeAsyncCodec closes a handle in the async-codec mode, flushing through the awaitable close. The
// other modes close synchronously and await nothing per record.
function closeAsyncCodec(handle: Database): Promise<void> {
  return drive(handle.closeSteps());
}

// serviceLocking is the file locking mode the harness opens with: the default, the page service.
function serviceLocking(): "auto" {
  return "auto";
}

async function runFile(text: string, disk: boolean): Promise<void> {
  // In DISK mode the file is backed by a temp .jed image reopened before every record (below), so each
  // committed read faults from disk; in MEMORY mode it is a fresh in-memory Database
  // (spec/design/conformance.md §3). The try/finally removes the temp image on every exit path.
  const tmpDir = disk ? mkdtempSync(join(tmpdir(), "jed-conformance-")) : null;
  const tmpPath = tmpDir === null ? null : join(tmpDir, "conf.jed");
  // dbHandle is the reopenable file-backed Database — held so a per-record reopen can close it and
  // re-open the image; null in memory mode. onTemp tracks whether db/dbHandle still point at the temp
  // file (a `# fixture:` swap flips it off — but fixtures are `# skip: disk`).
  // fsync=off (api.md §2.1): the disk pass reopens a throwaway temp image before every record to exercise
  // the on-disk faulted read path — durability across an OS crash is irrelevant, so skip the per-commit
  // fdatasync (the ~20x cost) while keeping the identical on-disk bytes + read path.
  // A failed create (e.g. ENOSPC once the bundle exists) runs before the try/finally below, so remove
  // the temp directory here, or every failing file leaks one `<dir>/conf.jed.lock/`.
  // The file's environment: the harness's switchable sources + any bundles its directives need.
  const env = fileEnvironment(text);
  let dbHandle: Database | null = null;
  if (tmpDir !== null && tmpPath !== null) {
    try {
      dbHandle = createDatabase(tmpPath, {
        skipFsync: true,
        environment: env,
        locking: serviceLocking(),
        credential: modeCredential(),
      });
    } catch (e) {
      rmSync(tmpDir, { recursive: true, force: true });
      throw e;
    }
  }
  let onTemp = disk;
  // The Database the current session was minted from, held so a `# attach:` directive (memory-mode only
  // — # skip: disk) can attach a fresh in-memory database into it. In disk mode it is the reopenable file
  // handle; in memory mode a fresh in-memory Database (never reopened).
  let attachDb: Database;
  if (dbHandle !== null) {
    attachDb = dbHandle;
  } else {
    attachDb = createMemoryDatabase({ environment: env });
    // Forced temp spill (JED_CONFORMANCE_TEMP_BUFFERS, temp-tables.md §6): an in-memory database has no
    // spill target, so give it one — temp domains then spill to scratch files.
    if (forcedTempBuffers() !== null) setSpillDirForTest(attachDb, tmpdir());
  }
  let db = attachDb.session();
  // Main's `# max_storage_bytes:` limit, re-applied to each disk-mode reopen (a handle setting).
  let mainStorageLimit = 0n;
  // In service mode, actorOwns is whether the owner actor currently owns the file (the harness then
  // reopens as its page client).
  let actorOwns = false;
  try {
    const lines = text.split("\n");
    const c: Cursor = { i: 0 };
    // A `# cost: N` / `# names: ...` / `# types: ...` / `# max_cost: N` directive sets these; the
    // next record consumes them.
    let pendingCost: bigint | null = null;
    let pendingNames: string[] | null = null;
    let pendingTypes: string[] | null = null;
    let pendingParams: Value[] = [];
    let pendingMaxCost: bigint | null = null;
    let pendingMaxSqlLength: number | null = null;
    let pendingSeed: bigint | null = null;
    let pendingClock: bigint | null = null;
    let pendingClockAdvance: [bigint, bigint] | null = null;
    // The session privilege envelope for the next record (spec/design/session.md §5.3); reset after
    // each record so a directive never leaks forward. grant/revoke accumulate across lines.
    let pendingDefaultPrivileges: PrivilegeSet | null = null;
    const pendingGrants: PrivDelta[] = [];
    const pendingRevokes: PrivDelta[] = [];
    let pendingAllowDdl: boolean | null = null;
    let pendingAllowTempDdl: boolean | null = null;
    let pendingAllowHostKernels: boolean | null = null;
    let pendingScalarBytes: bigint | null = null;
    let pendingQueryMemory: bigint | null = null;
    let recordOrdinal = 0;
    // The whole-corpus accounting mode: a budget applied to every record without its own directive,
    // so every query shape exercises the accounting (memory.md §5).
    const queryMemoryDefault = parseQueryMemoryEnv();
    let pendingMaxTempStorage: number | null = null;
    let pendingWorkMem: number | null = null;
    const pendingVars: Array<[string, string]> = [];
    let pendingTimezone: string | null = null;
    while (c.i < lines.length) {
      const line = lines[c.i]!.trim();
      if (line === "") {
        c.i++;
        continue;
      }
      if (line.startsWith("#")) {
        // `# load-collation:` is an ACTION (assert available now), not a pending assertion: the named
        // collation must be vendored in this build before the records run
        // (spec/design/collation.md §2/§9/§10).
        const lc = parseLoadCollationDirective(line);
        if (lc !== null) {
          loadCollation(env, lc[0]);
          c.i++;
          continue;
        }
        // `# load-timezone: [<zone>]` is an ACTION: the file's environment carries jed's pinned JTZ
        // bundle (fileEnvironment); optionally assert a zone resolves before the records that use AT
        // TIME ZONE (timezones.md §11).
        // `# load-extension: <name>` is declared per file: fileEnvironment registered the extension
        // before the database opened, so at its own position it is a no-op.
        if (parseLoadExtensionDirective(line) !== null) {
          c.i++;
          continue;
        }
        const ltz = parseLoadTimezoneDirective(line);
        if (ltz !== null) {
          loadTimezone(env, ltz);
          c.i++;
          continue;
        }
        // `# fixture:` (file-level) opens a PRE-BUILT image in place of the fresh `new Engine()`
        // above — appears in the header before any record (spec/design/conformance.md).
        const fx = parseFixtureDirective(line);
        if (fx !== null && fx.wantCode !== null) {
          let opened: Database;
          try {
            opened = openFixture(env, fx.path);
          } catch (e) {
            if (e instanceof EngineError && e.code() === fx.wantCode) return; // failed as required
            throw new Error(
              `fixture ${fx.path}: expected open error ${fx.wantCode}, got ${String(e)}`,
            );
          }
          opened.close();
          throw new Error(`fixture ${fx.path} opened, expected error ${fx.wantCode}`);
        }
        if (fx !== null) {
          attachDb = openFixture(env, fx.path);
          db = attachDb.session();
          onTemp = false; // the handle is now the fixture image, not the reopenable temp file
          c.i++;
          continue;
        }
        // `# attach: <name>` (file-level ACTION) attaches a fresh empty read-write in-memory database to
        // the running handle (attached-databases.md §6): the records then CREATE / populate / join it by
        // the `<name>.table` qualifier. Every session over the handle sees it (refreshCommitted re-pins
        // the attached roots per statement). In-memory attachments cannot survive the disk reopen, so
        // # attach: files are # skip: disk.
        const at = parseAttachDirective(line);
        if (at !== null) {
          attachDb.attach(at, attachMemory(), false);
          c.i++;
          continue;
        }
        // `# max_storage_bytes: N [database]` (file-level ACTION) sets the committed-storage limit of
        // `main` or the named attachment on the running handle, sticky from here on (memory.md §8.1).
        const msb = parseMaxStorageBytesDirective(line);
        if (msb !== null) {
          attachDb.setMaxStorageBytes(msb[1], msb[0]);
          if (msb[1] === "main") mainStorageLimit = msb[0];
          c.i++;
          continue;
        }
        // `# upgrade-collations:` (file-level) runs the COLLATION UPGRADE migration on the running DB —
        // the privileged host op (db.upgradeCollations) that clears a version-skew (collation.md §12);
        // the records after it assert the table is read-write again.
        if (parseUpgradeCollationsDirective(line)) {
          db.upgradeCollations();
          c.i++;
          continue;
        }
        // `# cost:` / `# max_cost:` / `# names:` / `# types:` bind to the next record; every other
        // comment is ignored.
        const n = parseCostDirective(line);
        const lmc = parseLifetimeMaxCostDirective(line);
        const mc = parseMaxCostDirective(line);
        const msl = parseMaxSqlLengthDirective(line);
        const dp = parseDefaultPrivilegesDirective(line);
        const gr = parseGrantDirective(line);
        const rv = parseRevokeDirective(line);
        const ad = parseAllowDdlDirective(line);
        const atd = parseAllowTempDdlDirective(line);
        const ahk = parseAllowHostKernelsDirective(line);
        const sb = /^#\s*max_scalar_bytes:/.test(line)
          ? parseMaxCostDirective(line.replace("max_scalar_bytes:", "max_cost:"))
          : null;
        const qm = parseQueryMemoryDirective(line);
        const tb = parseMaxTempStorageDirective(line);
        const wm = parseWorkMemDirective(line);
        const sv = parseSetDirective(line);
        const tz = parseTimezoneDirective(line);
        const sd = parseSeedDirective(line);
        const ck = parseClockDirective(line);
        const ca = parseClockAdvanceDirective(line);
        if (n !== null) {
          pendingCost = n;
        } else if (lmc !== null) {
          // Sticky (spec/design/session.md §5.4): apply immediately and persistently — the session
          // cumulative builds across records, so a later record can assert the 54P02 abort. Not a
          // pending per-record directive (it must NOT reset between records).
          db.setLifetimeMaxCost(lmc);
        } else if (mc !== null) {
          pendingMaxCost = mc;
        } else if (msl !== null) {
          pendingMaxSqlLength = msl;
        } else if (dp !== null) {
          pendingDefaultPrivileges = dp;
        } else if (gr !== null) {
          pendingGrants.push(gr);
        } else if (rv !== null) {
          pendingRevokes.push(rv);
        } else if (ad !== null) {
          pendingAllowDdl = ad;
        } else if (atd !== null) {
          pendingAllowTempDdl = atd;
        } else if (ahk !== null) {
          pendingAllowHostKernels = ahk;
        } else if (sb !== null) {
          pendingScalarBytes = sb;
        } else if (qm !== null) {
          pendingQueryMemory = qm;
        } else if (tb !== null) {
          pendingMaxTempStorage = tb;
        } else if (wm !== null) {
          pendingWorkMem = wm;
        } else if (sv !== null) {
          pendingVars.push(...sv);
        } else if (tz !== null) {
          pendingTimezone = tz;
        } else if (sd !== null) {
          pendingSeed = sd;
        } else if (ck !== null) {
          pendingClock = ck;
        } else if (ca !== null) {
          pendingClockAdvance = ca;
        } else {
          const names = parseNamesDirective(line);
          if (names !== null) {
            pendingNames = names;
          } else {
            const types = parseTypesDirective(line);
            if (types !== null) {
              pendingTypes = types;
            } else {
              const params = parseParamsDirective(line);
              if (params !== null) pendingParams = params;
            }
          }
        }
        c.i++;
        continue;
      }
      // DISK mode: reopen the temp image before this record so its reads fault leaves from disk (the
      // committed state carries on the file; the fresh session re-receives the per-record directives
      // applied just below). Writes reopen too — an UPDATE/DELETE over a faulted leaf exercises the
      // resolve-and-rewrite path. No-op in memory mode or after a fixture swap (which is `# skip: disk`).
      // In service mode every record, writes included, runs on a page client of the owner actor
      // (spec/pageservice/README.md §7).
      if (disk && onTemp) {
        db.close();
        if (asyncCodec) await closeAsyncCodec(dbHandle!);
        else dbHandle!.close();
        if (serviceOwner !== null) {
          if (!actorOwns) serviceOwner.open(tmpPath!);
          actorOwns = true;
          clientRecords++;
        }
        // fsync=off (throwaway image); the same environment, as a host reopening with its own.
        dbHandle = asyncCodec
          ? await openAsyncCodec(tmpPath!, env)
          : openDatabase(tmpPath!, {
              skipFsync: true,
              environment: env,
              locking: serviceLocking(),
              credential: modeCredential(),
            });
        serviceOwner?.checkRole(dbHandle);
        dbHandle.setMaxStorageBytes("main", mainStorageLimit);
        attachDb = dbHandle;
        db = dbHandle.session();
      }
      // This record consumes any pending assertions (so they never leak forward).
      // `# work_mem:` pins this record's budget; otherwise the forced-spill override
      // (JED_CONFORMANCE_WORK_MEM), otherwise the default — set every record so none leaks forward.
      let workMem = DEFAULT_WORK_MEM;
      if (pendingWorkMem !== null) {
        workMem = pendingWorkMem;
        pendingWorkMem = null;
      } else if (process.env.JED_CONFORMANCE_WORK_MEM !== undefined) {
        workMem = Number(process.env.JED_CONFORMANCE_WORK_MEM);
        if (!Number.isSafeInteger(workMem) || workMem < 0) {
          throw new Error("JED_CONFORMANCE_WORK_MEM must be nonnegative bytes");
        }
      }
      db.setWorkMem(workMem);
      // The temp-table resident budget: the forced-spill override (JED_CONFORMANCE_TEMP_BUFFERS),
      // otherwise the default. Residency only — results, cost, and 54P03 never depend on it.
      db.setTempBuffers(forcedTempBuffers() ?? DEFAULT_TEMP_BUFFERS);
      const expectedCost = pendingCost;
      const expectedNames = pendingNames;
      const expectedTypes = pendingTypes;
      pendingCost = null;
      pendingNames = null;
      pendingTypes = null;
      const params = pendingParams;
      pendingParams = [];
      // Apply the per-record cost ceiling (0 = unlimited); set each record so it auto-resets.
      db.setMaxCost(pendingMaxCost ?? 0n);
      pendingMaxCost = null;
      // Apply the per-record input-size cap; absent ⇒ the engine default (1 MiB), so a
      // `# max_sql_length:` directive never leaks past its record (cost.md §7, api.md §8).
      db.setMaxSqlLength(pendingMaxSqlLength ?? DEFAULT_MAX_SQL_LENGTH);
      pendingMaxSqlLength = null;
      // Apply the per-record entropy seed + statement clock for the uuid generators (entropy.md §6)
      // by switching the environment's harness sources (environment.md §4); absent ⇒ back to OS
      // entropy / the wall clock, so a directive never leaks forward.
      if (pendingSeed !== null) harnessRandom.useSeed(pendingSeed);
      else harnessRandom.useOs();
      pendingSeed = null;
      // `# clock_advance:` (an advancing clock) takes precedence over `# clock:` (a manual one set
      // to the instant); a record uses at most one. Absent ⇒ the wall clock.
      if (pendingClockAdvance !== null) {
        harnessClock.useAdvancing(pendingClockAdvance[0], pendingClockAdvance[1]);
      } else if (pendingClock !== null) {
        harnessClock.useManual(pendingClock);
      } else {
        harnessClock.useWall();
      }
      pendingClock = null;
      pendingClockAdvance = null;
      // Apply the per-record session privilege envelope (spec/design/session.md §5.3): reset to fully
      // permissive (every table privilege, DDL allowed), then layer the pending directives, so a
      // # default_privileges: / # grant: / # revoke: / # allow_ddl: decorates only its record and never
      // leaks forward.
      db.resetPrivileges();
      if (pendingDefaultPrivileges !== null) db.setDefaultPrivileges(pendingDefaultPrivileges);
      for (const g of pendingGrants) db.grant(g.privs, g.object);
      for (const r of pendingRevokes) db.revoke(r.privs, r.object);
      if (pendingAllowDdl !== null) db.setAllowDdl(pendingAllowDdl);
      // `# allow_temp_ddl:` overrides the temp-DDL gate (temp-tables.md §5); resetPrivileges above set
      // it back to permissive, so it decorates only its record.
      if (pendingAllowTempDdl !== null) db.setAllowTempDdl(pendingAllowTempDdl);
      // `# allow_host_kernels:` overrides the host-kernel gate (session.md §5.3,
      // builtin-registration.md D12 item 5) for its record only.
      if (pendingAllowHostKernels !== null) db.setAllowHostKernels(pendingAllowHostKernels);
      pendingDefaultPrivileges = null;
      pendingGrants.length = 0;
      pendingRevokes.length = 0;
      pendingAllowDdl = null;
      pendingAllowTempDdl = null;
      pendingAllowHostKernels = null;
      db.setMaxScalarBytes(pendingScalarBytes ?? 0n);
      pendingScalarBytes = null;
      // `# max_query_memory_bytes:` (memory.md §2) decorates only its record; absent ⇒ unlimited, or
      // the whole-corpus accounting budget of JED_CONFORMANCE_QUERY_MEMORY.
      db.setMaxQueryMemoryBytes(pendingQueryMemory ?? queryMemoryDefault);
      pendingQueryMemory = null;
      const underflowsBefore = queryMemoryUnderflows.count;
      queryMemoryPeak.value = 0;
      recordOrdinal++;
      // Apply the per-record temp-storage ceiling (temp-tables.md §7); absent ⇒ unlimited (0), so a
      // `# max_temp_storage_bytes:` directive never leaks past its record. Mirrors `# max_cost:`.
      db.setMaxTempStorageBytes(pendingMaxTempStorage ?? 0);
      pendingMaxTempStorage = null;
      // Apply the per-record session variables (spec/design/session.md §6.1): clear, then set each
      // pending # set: pair, so a directive decorates only its record and never leaks forward.
      db.resetVars();
      for (const [name, value] of pendingVars) db.setVar(name, value);
      pendingVars.length = 0;
      // Apply the per-record session time zone (spec/design/session.md §6.2, timezones.md §9.4): reset
      // to UTC, then set the pending # timezone:, so a directive decorates only its record and never
      // leaks forward. A named zone must already be loaded (# load-timezone:).
      db.setTimeZone(pendingTimezone ?? "UTC");
      pendingTimezone = null;
      const fields = line.split(/\s+/);
      if (fields[0] === "statement") {
        // `# names:` / `# types:` assert result columns, which a statement lacks.
        if (expectedNames !== null) {
          throw new Error("# names: directive precedes a non-query statement");
        }
        if (expectedTypes !== null) {
          throw new Error("# types: directive precedes a non-query statement");
        }
        const expect = fields[1] ?? "";
        c.i++;
        const sql = takeSQL(lines, c);
        let err: unknown = null;
        let outcome: Outcome | null = null;
        try {
          outcome = (
            asyncCodec ? await drainQueryAsync(db, sql, params) : drainQuery(db, sql, params)
          ).outcome;
        } catch (e) {
          err = e;
        }
        if (expect === "ok") {
          if (err !== null) {
            throw new Error(`statement expected ok, got error ${msgOf(err)}\n  SQL: ${sql}`);
          }
          assertCost(expectedCost, outcome!.cost, sql);
        } else if (expect === "error") {
          const want = fields[2] ?? "";
          if (err === null) {
            throw new Error(`statement expected error ${want}, but it succeeded\n  SQL: ${sql}`);
          }
          const got = codeOf(err);
          if (got !== want) {
            throw new Error(`statement expected error ${want}, got ${got}\n  SQL: ${sql}`);
          }
        } else {
          throw new Error(`unknown statement kind "${expect}"`);
        }
      } else if (fields[0] === "query") {
        const coltypes = fields[1] ?? "";
        const sortmode = fields[2] ?? "nosort";
        c.i++;
        const sql = takeSQLUntilSeparator(lines, c);
        const expected: string[] = [];
        while (c.i < lines.length && lines[c.i]!.trim() !== "") {
          expected.push(lines[c.i]!.trim());
          c.i++;
        }
        let drained: Drained;
        try {
          drained = asyncCodec
            ? await drainQueryAsync(db, sql, params)
            : drainQuery(db, sql, params);
        } catch (e) {
          throw new Error(`query failed with ${msgOf(e)}\n  SQL: ${sql}`);
        }
        const outcome = drained.outcome;
        const cols = coltypes.length === 0 ? 1 : coltypes.length;
        const actual = renderDrained(drained, cols, sortmode);
        const exp = applySort(expected, cols, sortmode);
        // Compare column-aware: an `R` (float) column compares by parsed value within a tolerance
        // (the R-tag exemption — float.md §9); every other tag is exact string. arrEq is the
        // exact-only fast path for the no-R-column case.
        const ok = coltypes.includes("R")
          ? rowsEqual(coltypes, cols, actual, exp)
          : arrEq(actual, exp);
        if (encryptedMode() && isExplain(sql)) {
          transcribe("rows", sql, actual.join(" "));
        } else if (!ok) {
          throw new Error(
            `query result mismatch\n  SQL: ${sql}\n  expected: ${JSON.stringify(exp)}\n  actual:   ${JSON.stringify(actual)}`,
          );
        }
        assertCost(expectedCost, outcome.cost, sql);
        assertNames(expectedNames, outcome.kind === "query" ? outcome.columnNames : [], sql);
        assertTypes(expectedTypes, outcome.kind === "query" ? outcome.columnTypes : [], sql);
      } else {
        throw new Error(`unknown record kind "${fields[0]}"`);
      }
      recordPeak(recordOrdinal, attachDb);
      if (queryMemoryUnderflows.count !== underflowsBefore) {
        throw new Error(
          `query-memory accounting released more than it reserved (memory.md §5)\n  record: ${line}`,
        );
      }
    }
  } finally {
    // Closing the session drops its temp domain — a spilled one's scratch file included (temp-tables.md
    // §6; JS has no destructor to release it).
    db.close();
    if (dbHandle !== null) {
      if (asyncCodec) await closeAsyncCodec(dbHandle);
      else dbHandle.close();
    }
    if (actorOwns) serviceOwner!.close();
    if (tmpDir !== null) rmSync(tmpDir, { recursive: true, force: true });
  }
}

// --- the concurrency schedule runner (spec/design/concurrency-testing.md §4) -----------------
// A `.test` file carrying a `# format: concurrency` header is an explicit total order over named
// read/write SESSIONS opened on one Database. Because jed read results depend only on the logical
// order of commits and pin-points — never on timing (§2) — executing the listed order on the single
// JS thread yields the canonical, deterministic result every core must produce. This core has no
// stepped-threaded mode (JS has no shared-memory threads for live objects, §4.3); it always runs the
// stepped-sequential mode, which is what defines the canonical output the threaded cores reproduce.
//
// The result grammar (statement / query, sortmodes, the R float tag) is reused verbatim from the
// sequential runner (runFile) — only the session control + state assertions are new.

// parseAttaches collects a concurrency file's handle-setup directives, in order — each `# attach:
// <name>` (a database to attach) and `# max_storage_bytes: N [database]` (a committed-storage limit,
// memory.md §8.1) — applied to the shared handle before the schedule runs. Reuses the sequential
// runner's parsers, so both runners honor the directives identically (attached-databases.md §6).
function parseAttaches(text: string): string[] {
  const header: string[] = [];
  for (const raw of text.split("\n")) {
    const t = raw.trim();
    if (!t.startsWith("#")) continue;
    if (parseAttachDirective(t) !== null || parseMaxStorageBytesDirective(t) !== null) {
      header.push(t);
    }
  }
  return header;
}

// scheduleDatabase builds the shared handle a schedule runs against, attaching a fresh empty
// read-write in-memory database for each name (spec/design/attached-databases.md §6, the file-level
// `# attach:` directive — the same host-API action the sequential runner applies, gated by
// harness.attach). The attachments are Database-scoped, so every session the schedule opens sees them
// (a reader pins the WHOLE roots — main + attached — in one lock-free Load, §5); this is what lets a
// schedule assert cross-database snapshot isolation and the watermark over an attachment. Attaching is
// host-API, never SQL, so it happens here before any session opens, not as a schedule step.
function scheduleDatabase(header: string[]): Database {
  const db = createMemoryDatabase();
  for (const line of header) {
    const name = parseAttachDirective(line);
    if (name !== null) {
      db.attach(name, attachMemory(), false); // throws on error
      continue;
    }
    const msb = parseMaxStorageBytesDirective(line);
    if (msb !== null) db.setMaxStorageBytes(msb[1], msb[0]); // throws on error
  }
  return db;
}

// isConcurrencyFormat reports whether text opts into the schedule format via a `# format:
// concurrency` header line. Any other (or absent) format is the sequential runner.
function isConcurrencyFormat(text: string): boolean {
  for (const raw of text.split("\n")) {
    const t = raw.trim();
    if (!t.startsWith("#")) continue;
    const rest = t.slice(1).trim();
    if (rest.startsWith("format:")) return rest.slice("format:".length).trim() === "concurrency";
  }
  return false;
}

// CSession is one open handle in a schedule: a unified Session tagged with its read/write mode (so
// the end step dispatches commit vs. close — §2.4 folded ReadHandle/WriteHandle into one type).
type CSession = { h: Session; mode: "read" | "autocommit" | "write" };

// sessionExecute runs sql against the session's handle through the total `query` seam, materializing
// the cursor into an outcome with every cell rendered in that session's zone (drainQuery) (so the schedule runner streams reads exactly like the sequential runner,
// exercising the read-lane gates + block-poisoning — concurrency-testing.md §4). A read session's
// writes are rejected with 25006 by the session itself (without poisoning it).
function sessionExecute(s: CSession, sql: string): Drained {
  return drainQuery(s.h, sql);
}

// concurrencyDirectives are the line-leading keywords that bound a record body. Unlike the
// sequential format, a schedule does not separate records with blank lines, so an `on` record's SQL
// (and a query's expected rows) runs until the next directive, a blank line, or a comment.
const concurrencyDirectives = new Set(["open", "on", "commit", "rollback", "close", "expect"]);

// isBoundary reports whether line ends the current record body: blank, a comment, or the start of
// the next schedule directive.
function isBoundary(line: string): boolean {
  const t = line.trim();
  if (t === "" || t.startsWith("#")) return true;
  const first = t.split(/\s+/)[0]!;
  return concurrencyDirectives.has(first);
}

// takeConcurrencySQL reads a statement's SQL body: lines from c.i up to the next record boundary.
function takeConcurrencySQL(lines: string[], c: Cursor): string {
  const sql: string[] = [];
  while (c.i < lines.length && !isBoundary(lines[c.i]!)) {
    sql.push(lines[c.i]!);
    c.i++;
  }
  return sql.join("\n");
}

// takeConcurrencyQuery reads a query body: SQL up to the `----` separator, then expected rows up to
// the next record boundary.
function takeConcurrencyQuery(lines: string[], c: Cursor): { sql: string; expected: string[] } {
  const body: string[] = [];
  while (c.i < lines.length) {
    if (lines[c.i]!.trim() === "----") {
      c.i++;
      break;
    }
    body.push(lines[c.i]!);
    c.i++;
  }
  const expected: string[] = [];
  while (c.i < lines.length && !isBoundary(lines[c.i]!)) {
    expected.push(lines[c.i]!.trim());
    c.i++;
  }
  return { sql: body.join("\n"), expected };
}

// runConcurrencyRecord runs one `on <sid> <record>` body (a sqllogictest statement/query) against
// session s, advancing c past the record's SQL and any expected rows.
function runConcurrencyRecord(
  s: CSession,
  sid: string,
  rec: string[],
  lines: string[],
  c: Cursor,
): void {
  if (rec[0] === "statement") {
    const expect = rec[1] ?? "";
    const sql = takeConcurrencySQL(lines, c);
    let err: unknown = null;
    try {
      sessionExecute(s, sql);
    } catch (e) {
      err = e;
    }
    if (expect === "ok") {
      if (err !== null) {
        throw new Error(`[${sid}] statement expected ok, got error ${msgOf(err)}\n  SQL: ${sql}`);
      }
    } else if (expect === "error") {
      const want = rec[2] ?? "";
      if (err === null) {
        throw new Error(
          `[${sid}] statement expected error ${want}, but it succeeded\n  SQL: ${sql}`,
        );
      }
      const got = codeOf(err);
      if (got !== want) {
        throw new Error(`[${sid}] statement expected error ${want}, got ${got}\n  SQL: ${sql}`);
      }
    } else {
      throw new Error(`[${sid}] unknown statement kind "${expect}"`);
    }
  } else if (rec[0] === "query") {
    const coltypes = rec[1] ?? "";
    const sortmode = rec[2] ?? "nosort";
    const { sql, expected } = takeConcurrencyQuery(lines, c);
    let drained: Drained;
    try {
      drained = sessionExecute(s, sql);
    } catch (e) {
      throw new Error(`[${sid}] query failed with ${msgOf(e)}\n  SQL: ${sql}`);
    }
    const cols = coltypes.length === 0 ? 1 : coltypes.length;
    const actual = renderDrained(drained, cols, sortmode);
    const exp = applySort(expected, cols, sortmode);
    const ok = coltypes.includes("R") ? rowsEqual(coltypes, cols, actual, exp) : arrEq(actual, exp);
    if (!ok) {
      throw new Error(
        `[${sid}] query result mismatch\n  SQL: ${sql}\n  expected: ${JSON.stringify(exp)}\n  actual:   ${JSON.stringify(actual)}`,
      );
    }
  } else {
    throw new Error(`[${sid}] unknown record kind "${rec[0]}"`);
  }
}

// endSession ends a session: commit/rollback a write session, close a read session.
function endSession(kind: string, s: CSession): void {
  if (kind === "close") {
    if (s.mode === "write") throw new Error("close of a write session (use commit/rollback)");
    s.h.close();
  } else if (kind === "commit") {
    if (s.mode !== "write") throw new Error("commit requires a write session (use close)");
    s.h.commit();
  } else if (kind === "rollback") {
    if (s.mode !== "write") throw new Error("rollback requires a write session (use close)");
    s.h.rollback();
  }
}

// runConcurrencyFile runs one `# format: concurrency` file against a fresh Database.
//
// The Layer 2 `blocks` annotation (concurrency-testing.md §5) is modeled here without ever truly
// blocking — which this single-threaded core could not do anyway (write() while a writer is open
// throws 25001, since one JS thread cannot block, shared.ts). A queued writer-open is NOT run when
// it is seen, but recorded — and run at the gate-releasing step, the instant the holder commits/rolls
// back: the equivalent serial order, identical to what a threaded run consistent with the schedule
// must produce. `gateHolder` is the live writer's sid (the single-writer gate); `blocked` is the
// at-most-one writer queued on it.
function runConcurrencyFile(text: string): void {
  // Attaching is host-API, never SQL, so any `# attach:` databases are wired in when the shared
  // handle is built — before any session opens, not as a schedule step (attached-databases.md §6).
  const db = scheduleDatabase(parseAttaches(text));
  const sessions = new Map<string, CSession>();
  let gateHolder = ""; // the live writer holding the single-writer gate, "" if free
  let blocked = ""; // a writer queued on the gate (Layer 2 `blocks`), "" if none
  const lines = text.split("\n");
  const c: Cursor = { i: 0 };
  while (c.i < lines.length) {
    const line = lines[c.i]!.trim();
    if (line === "" || line.startsWith("#")) {
      c.i++;
      continue;
    }
    const fields = line.split(/\s+/);
    switch (fields[0]) {
      case "open": {
        if (fields.length < 3)
          throw new Error(`open needs \`<sid> read|write|autocommit [blocks]\`: ${line}`);
        const sid = fields[1]!;
        const mode = fields[2]!;
        // An optional 4th token is the Layer 2 `blocks` annotation (writer-open on a held gate).
        let blocksAnn = false;
        if (fields.length > 3) {
          if (fields[3] !== "blocks") {
            throw new Error(`unknown open annotation "${fields[3]}" (want \`blocks\`): ${line}`);
          }
          blocksAnn = true;
        }
        if (sessions.has(sid) || sid === blocked) throw new Error(`session "${sid}" already open`);
        if (mode === "read" || mode === "autocommit") {
          if (blocksAnn)
            throw new Error(`open ${sid}: \`blocks\` is only valid for a write session`);
          sessions.set(sid, { h: mode === "read" ? db.readSession() : db.session(), mode });
        } else if (mode === "write") {
          if (blocksAnn) {
            // Layer 2: assert the gate is held, then QUEUE the open — calling write() now would throw
            // 25001 (a writer is active). It opens at the releasing step below.
            if (gateHolder === "") {
              throw new Error(
                `open ${sid} write blocks: the writer gate is free (nothing to block on)`,
              );
            }
            if (blocked !== "") {
              throw new Error(
                `open ${sid} write blocks: writer "${blocked}" is already blocked (one at a time)`,
              );
            }
            blocked = sid;
          } else {
            if (gateHolder !== "") {
              throw new Error(
                `open ${sid} write: the gate is held by "${gateHolder}" — use \`blocks\``,
              );
            }
            sessions.set(sid, { h: db.writeSession(), mode: "write" });
            gateHolder = sid;
          }
        } else {
          throw new Error(`unknown session mode "${mode}" (want read|write|autocommit)`);
        }
        c.i++;
        break;
      }
      case "commit":
      case "rollback":
      case "close": {
        if (fields.length < 2) throw new Error(`${fields[0]} needs a session id: ${line}`);
        const sid = fields[1]!;
        if (sid === blocked) {
          throw new Error(`${fields[0]} of "${sid}" while it is blocked on the writer gate`);
        }
        const s = sessions.get(sid);
        if (!s) throw new Error(`${fields[0]} of unknown session "${sid}"`);
        endSession(fields[0]!, s);
        sessions.delete(sid);
        // If the ended session held the gate, release it — and let the queued writer (if any) acquire
        // it now: it opens (write() no longer throws 25001) capturing the version just published, the
        // equivalent serial order (§5).
        if (sid === gateHolder) {
          gateHolder = "";
          if (blocked !== "") {
            sessions.set(blocked, { h: db.writeSession(), mode: "write" });
            gateHolder = blocked;
            blocked = "";
          }
        }
        c.i++;
        break;
      }
      case "expect": {
        if (fields.length < 3) throw new Error(`expect needs \`version|oldest_live <n>\`: ${line}`);
        const want = BigInt(fields[2]!);
        let got: bigint;
        if (fields[1] === "version") got = db.version;
        else if (fields[1] === "oldest_live") got = db.oldestLiveTxid();
        else throw new Error(`unknown expect kind "${fields[1]}" (want version|oldest_live)`);
        if (got !== want) throw new Error(`expect ${fields[1]} ${want}, got ${got}`);
        c.i++;
        break;
      }
      case "on": {
        if (fields.length < 3) throw new Error(`on needs \`<sid> <record>\`: ${line}`);
        const sid = fields[1]!;
        if (sid === blocked) throw new Error(`on "${sid}" while it is blocked on the writer gate`);
        const s = sessions.get(sid);
        if (!s) throw new Error(`on unknown session "${sid}"`);
        if (s.mode === "autocommit" && gateHolder !== "") {
          throw new Error(`autocommit while "${gateHolder}" holds the writer gate`);
        }
        c.i++;
        runConcurrencyRecord(s, sid, fields.slice(2), lines, c);
        break;
      }
      default:
        throw new Error(`unknown concurrency directive "${fields[0]}"`);
    }
  }
  if (sessions.size !== 0 || blocked !== "") {
    // Deterministic message; Map iteration order is insertion order but we sort to never leak it.
    const open = [...sessions.keys()];
    if (blocked !== "") open.push(blocked);
    throw new Error(`file ended with sessions still open: ${open.sort().join(", ")}`);
  }
}

// parseSkip reports whether a file carries a `# skip: <mode>[ — free-text reason]` directive
// (spec/design/conformance.md §3). `# skip: disk` opts out of the on-disk reopen pass because its
// session state (temp tables, a spanning transaction, a sticky lifetime_max_cost budget) or its
// pre-built `# fixture:` image cannot survive a per-record reopen; `# skip: memory` opts out of the
// in-memory pass because its contract holds only on a file-backed database. The first whitespace
// token after `skip:` is the mode; any trailing text is a documentary reason.
function parseSkip(text: string, mode: string): boolean {
  for (const line of text.split("\n")) {
    const t = line.trim();
    if (!t.startsWith("#")) continue;
    const rest = t.slice(1).trimStart();
    if (rest.startsWith("skip:")) {
      const first = rest.slice(5).trim().split(/\s+/)[0];
      if (first === mode) return true;
    }
  }
  return false;
}

async function main(): Promise<number> {
  // The corpus runs in one of two storage MODES (spec/design/conformance.md §3): the default "memory"
  // mode drives a fresh in-memory Database, and the "disk" mode (arg `disk`) drives a FILE-BACKED
  // database REOPENED before every record, so each committed read faults its leaves from disk through
  // the demand-paged buffer pool. The two modes catch DIVERGENCES between resident and on-disk-faulted
  // reads (the window-operand touched-set bug the in-memory pass could not see). Every record's SQL-in →
  // rows/error/cost-out must be IDENTICAL in both modes.
  // The SERVICE mode (spec/pageservice/README.md §7) is the disk mode with every record run as a
  // page client of another core's owner (JED_SERVICE_OWNER = rust | go | node).
  const service = process.argv.slice(2).includes("service");
  // The ASYNC-CODEC mode (ts-runtime.md §11.5) is the disk mode with every reopen through the async
  // loader under a page codec that has only asynchronous forms, and every record driven by runAsync:
  // a synchronous page read left on a query, DDL, or commit path fails with that codec's error. It
  // skips exactly the files the disk mode skips.
  asyncCodec = process.argv.slice(2).includes("async-codec");
  // With the encrypted mode (JED_CONFORMANCE_ENCRYPTED=1), the async-codec mode's reopens unlock and
  // seal through the WebCrypto backend (crypto_web.ts), the browser's: every page open and seal is an
  // awaited stage (encryption.md §9).
  if (asyncCodec && encryptedMode()) {
    installWebCrypto();
    preferAsyncCryptoForTesting(true);
  }
  const disk = service || asyncCodec || process.argv.slice(2).includes("disk");
  let mode = asyncCodec ? "disk, async codec" : disk ? "disk" : "memory";
  if (service) {
    serviceOwner = new OwnerActor(process.env.JED_SERVICE_OWNER ?? "", repoRoot());
    mode = `service, owner ${process.env.JED_SERVICE_OWNER}`;
  }
  // The disk pass recounts every commit's live pages by reachability (memory.md §8.7), so the whole
  // corpus checks the incremental count the file-backed storage limit relies on.
  verifyLivePages.enabled = disk;
  // JED_CATALOG_TREE_VERIFY=1 re-checks every catalog tree sync (as the Go and Rust cores do).
  catTreeVerify.enabled = (process.env.JED_CATALOG_TREE_VERIFY ?? "") !== "";

  const suites = suitesDir();
  const files = readdirSync(suites, { recursive: true })
    .filter(
      (f): f is string =>
        typeof f === "string" &&
        f.endsWith(".test") &&
        f.includes(process.env.JED_CONFORMANCE_FILTER ?? ""),
    )
    .sort();
  if (files.length === 0) throw new Error("JED_CONFORMANCE_FILTER matched no tests");
  // The forced temp-spill mode walks only the files that create temp tables: giving a memory-mode
  // database a spill sink also lets blocking operators spill where the corpus pins that an in-memory
  // database cannot (the 54P05 query-memory records).
  const forcedTemp = forcedTempBuffers() !== null;
  const walked = forcedTemp
    ? files.filter((f) => createsTempTable(readFileSync(join(suites, f), "utf8")))
    : files;

  const supported = new Set(SUPPORTED_CAPABILITIES);

  let passed = 0;
  let failed = 0;
  let skipped = 0;
  for (const rel of walked) {
    const text = readFileSync(join(suites, rel), "utf8");
    const missing = parseRequires(text).filter((c) => !supported.has(c));
    if (missing.length > 0) {
      console.log(`SKIP ${rel}  (missing: ${missing.join(", ")})`);
      skipped++;
      continue;
    }
    peakRel = rel;
    currentFile = rel;
    const isConc = isConcurrencyFormat(text);
    // The encrypted mode's ledger: a file whose rows or errors legitimately differ in the encrypted
    // variant (a limit's trip point, a record near the cap) says so with a reason.
    if (encryptedMode() && parseSkip(text, "encrypted")) {
      console.log(`SKIP ${rel}  (encrypted-mode)`);
      skipped++;
      continue;
    }
    // Disk mode cannot run a file whose semantics can't survive a per-record REOPEN: the concurrency
    // driver (multi-session schedule on one Database), or a file carrying reopen-fragile session state —
    // session-local temp tables, a spanning transaction, a sticky lifetime budget, or a pre-built
    // fixture image (spec/design/conformance.md §3). These are `# skip: disk` and covered by the memory
    // pass only; none exercises the on-disk faulted read path anyway.
    if (disk && (isConc || parseSkip(text, "disk"))) {
      console.log(`SKIP ${rel}  (disk-mode)`);
      skipped++;
      continue;
    }
    // A file whose contract only holds on a file-backed database (`# skip: memory` — e.g. the
    // bounded-spill lane, which an in-memory database never takes) runs in the disk pass only.
    if (!disk && parseSkip(text, "memory")) {
      console.log(`SKIP ${rel}  (memory-mode)`);
      skipped++;
      continue;
    }
    try {
      // A `# format: concurrency` file is an explicit multi-session schedule run against a Database
      // (spec/design/concurrency-testing.md §4); everything else is the sequential single-handle
      // runner. Both share the result grammar; only the driver differs.
      if (isConc) runConcurrencyFile(text);
      else await runFile(text, disk);
      console.log(`PASS ${rel}`);
      passed++;
    } catch (e) {
      console.log(`FAIL ${rel}: ${msgOf(e)}`);
      failed++;
    }
  }

  if (encryptedMode()) {
    mode += ", encrypted";
    const path = process.env.JED_CONFORMANCE_TRANSCRIPT;
    if (path !== undefined) writeFileSync(path, transcript.join("\n") + "\n");
  }
  console.log(`\n[${mode}] ${passed} passed, ${failed} failed, ${skipped} skipped`);
  if (asyncCodec) {
    const { encoded, decoded } = AsyncIdentityCodec;
    console.log(`[${mode}] ${decoded} page(s) decoded, ${encoded} encoded through the async codec`);
    if (passed > 0 && (decoded === 0 || encoded === 0)) {
      console.error("async-codec mode moved no pages through the codec");
      return 1;
    }
  }
  if (serviceOwner !== null) {
    console.log(`[${mode}] ${clientRecords} records run on a page client`);
    serviceOwner.stop();
  }
  if (forcedTemp) {
    console.log(`[${mode}] forced temp spill: ${tempSpills.count} temp domain(s) spilled`);
    if (tempSpills.count === 0 && !disk && passed > 0) {
      console.error("JED_CONFORMANCE_TEMP_BUFFERS set but no temp domain spilled");
      return 1;
    }
  }
  return failed !== 0 ? 1 : 0;
}

process.exit(await main());
