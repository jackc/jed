// The host kernel call context (spec/design/builtin-registration.md §3.2 item 1, D4;
// extensibility.md §4.2.4): one HostContext is passed as the first parameter of every host kernel —
// a host function's row, batch and lane kernels (and so a host operator's and a registered cast's),
// and a host aggregate's row step, lane step and final. It reaches the inputs jed's own kernels
// read: the statement's deterministic meter and scalar-byte allowance, the cancellation check, and,
// gated by the registration's declared volatility, the session time zone, the call's input
// collation, the transaction clock and the environment's random source. It offers no catalog access.
//
// A context lives in storage the evaluation already reuses — a batch-of-one call frame, a prefetch
// slot, a value run, a host aggregate's entry — and is rebound before each kernel call, so a call
// allocates nothing for it. Mirrors impl/go/host_context.go.

import { cancellationCheckpoint } from "./cancel.ts";
import type { Meter } from "./cost.ts";
import { COSTS } from "./costs.ts";
import { type EngineError, engineError } from "./errors.ts";
import { INDETERMINATE_COLLATION } from "./error_hint.ts";
import type { Engine } from "./executor.ts";
import type { HostFuncEntry, Volatility } from "./extension.ts";
import type { HostAggEntry } from "./host_aggregate.ts";
import type { HostPrepareCall } from "./host_prepare.ts";
import { type HostCallInfo, type TypeInfo, UNKNOWN_TYPE_INFO } from "./host_typeinfo.ts";
import type { HostTypeEntry } from "./host_type.ts";
import type { StmtRng } from "./seam.ts";
import { checkBindingValue, readBinding } from "./session_binding.ts";
import { floorDivBig, offsetAtRef, type ZoneRef } from "./timezone.ts";
import type { Value } from "./value.ts";
import { payloadBytes } from "./memsize.ts";

// HostInputColl is a host call's input collation (PostgreSQL's fncollation, collation.md §1),
// derived at resolve from the call's collatable arguments: a collation name, or indeterminate (two
// implicit collations met), which is 42P22 when the kernel reads it.
export type HostInputColl = { name: string; indeterminate: boolean };

// The session-input levels a registration may read (HostContext.level).
const READS_NONE = 0;
const READS_STABLE = 1;
const READS_VOLATILE = 2;

// readsFor is the session-input level a host function of volatility v may read.
function readsFor(v: Volatility): number {
  if (v === "stable") return READS_STABLE;
  if (v === "volatile") return READS_VOLATILE;
  return READS_NONE;
}

// INPUT_COLLATION is a type's session-reading input's input collation: "C" (host-types.md §5.1).
const INPUT_COLLATION: HostInputColl = { name: "C", indeterminate: false };

// HOST_SPECULATION is what a speculative call's metering method throws: the engine discards the
// prefetch, whatever the kernel does with it. One shared instance, so abandoning allocates nothing.
const HOST_SPECULATION = new Error(
  "jed: a speculative host call used its context; it is replayed row by row",
);

const I64_MAX = 9223372036854775807n;

// HostContext is the call context a host kernel receives as its first parameter. It meters the
// kernel's own work against the statement's deterministic cost meter and scalar-byte allowance,
// checks cancellation, and reads the session inputs the registration's volatility permits. A
// HostContext is valid only during the call: the engine reuses it, so a kernel must not keep it.
//
// Every method that fails throws an error the kernel should let propagate (a lane kernel as a
// HostLaneError's cause at the row), so the statement fails with it. A kernel that catches such an
// error and returns a result is still failed: the engine checks the context after the call.
export class HostContext {
  private meter: Meter | null = null;
  private exec: Engine | null = null;
  private rng: StmtRng | null = null;
  // The called host function, or the host aggregate (one is set): they name the registration in
  // messages and give the session inputs it may read.
  private fn: HostFuncEntry | null = null;
  private agg: HostAggEntry | null = null;
  // input is the host type whose session-reading input is called (builtin-registration.md §7 step 6c
  // item 6c, C2): a STABLE registration reading the session time zone inputZone (UTC with no
  // session), every read of which sets read, which the caller copies to its InputZone's consulted
  // flag (a value, so the InputZone itself is never reachable from the host).
  private input: HostTypeEntry | null = null;
  private inputZone: ZoneRef | null = null;
  private read = false;
  // The call's input collation, recorded on the call node at resolve; null for none.
  private coll: HostInputColl | null = null;
  // The call's types, VARIADIC-keyword flag and prepared state (host_typeinfo.ts), from the call node
  // or the function's registration; null for an aggregate.
  private info: HostCallInfo | null = null;
  // Set while a prepare hook runs at resolve (host_prepare.ts): the call's constant arguments, and
  // the inputs a prepare may not read.
  private prep: HostPrepareCall | null = null;
  // speculative marks a call the batch prefetch makes ahead of replay (extensibility.md §4.2.1): a
  // charge, a reservation, a time-zone read (which charges), a first transaction-clock read or a
  // random draw would happen at a different point than in the one-row evaluation, so it abandons
  // the prefetch instead, and the engine calls the kernel row by row at replay.
  private speculative = false;
  // abandoned: a speculative call used its context (see speculative), or failed through it.
  abandoned = false;
  // The first error a method threw, which fails the call even when the kernel returns a result.
  private failed: unknown = null;
  private hasFailed = false;

  // bindFunc readies the context for one call of host function fn under meter m: info is the call's
  // types and prepared state (the call node's, or fn.staticInfo for a call with none of its own)
  // (engine-internal).
  bindFunc(
    fn: HostFuncEntry,
    exec: Engine | null,
    rng: StmtRng | null,
    m: Meter | null,
    coll: HostInputColl | null,
    info: HostCallInfo | null,
    speculative: boolean,
  ): void {
    this.meter = m;
    this.exec = exec;
    this.rng = rng;
    this.fn = fn;
    this.agg = null;
    this.input = null;
    this.coll = coll;
    this.info = info;
    this.prep = null;
    this.speculative = speculative;
    this.abandoned = false;
    this.failed = null;
    this.hasFailed = false;
  }

  // bindAgg readies the context for one step or final call of host aggregate agg under meter m, in
  // the session and statement its accumulator was bound to (exec and rng, null where none): the
  // call's types and input collation are agg's, a per-call entry's (engine-internal).
  bindAgg(agg: HostAggEntry, m: Meter | null, exec: Engine | null, rng: StmtRng | null): void {
    this.meter = m;
    this.exec = exec;
    this.rng = rng;
    this.fn = null;
    this.agg = agg;
    this.input = null;
    this.coll = agg.coll;
    this.info = agg.info;
    this.prep = null;
    this.speculative = false;
    this.abandoned = false;
    this.failed = null;
    this.hasFailed = false;
  }

  // bindPrepare readies the context for host function fn's prepare hook at resolve (host_prepare.ts):
  // the call's types in info, its constant arguments in call, its charges counted on m
  // (engine-internal).
  bindPrepare(
    fn: HostFuncEntry,
    exec: Engine,
    m: Meter,
    coll: HostInputColl | null,
    info: HostCallInfo,
    call: HostPrepareCall,
  ): void {
    this.bindFunc(fn, exec, null, m, coll, info, false);
    this.prep = call;
  }

  // bindInput readies a fresh context for host type input's session-reading input (host-types.md
  // §5.1): reading zone, charging m (null: unmetered, a literal read at resolve), in session exec
  // (null: none, where the transaction clock is not available); its input collation is "C"
  // (engine-internal).
  bindInput(input: HostTypeEntry, zone: ZoneRef, m: Meter | null, exec: Engine | null): void {
    this.meter = m;
    this.exec = exec;
    this.rng = null;
    this.fn = null;
    this.agg = null;
    this.input = input;
    this.inputZone = zone;
    this.read = false;
    this.coll = INPUT_COLLATION;
    this.info = null;
    this.prep = null;
    this.speculative = false;
    this.abandoned = false;
    this.failed = null;
    this.hasFailed = false;
  }

  // inputRead reports a session read by a type's input since bindInput (engine-internal).
  inputRead(): boolean {
    return this.read;
  }

  // throwUnreported raises the failure a one-row call raises although its kernel returned: a
  // context method failed and the kernel did not let the error propagate. Nothing for a speculative
  // call, whose abandonment its caller handles (engine-internal).
  throwUnreported(): void {
    if (this.hasFailed && !this.speculative) throw this.failed;
  }

  // unreported is throwUnreported's error, or undefined (engine-internal).
  unreported(): { error: unknown } | null {
    return this.hasFailed && !this.speculative ? { error: this.failed } : null;
  }

  // The session inputs the registration may read: none (an immutable function or aggregate), stable
  // (session bindings, time zone, input collation and transaction clock) or volatile (the random source
  // too). An aggregate's context reaches the session only where its accumulator was bound to one.
  private level(): number {
    if (this.fn !== null) return readsFor(this.fn.volatility);
    // A type's session-reading input is STABLE (host-types.md §5.1).
    if (this.input !== null) return READS_STABLE;
    if (this.agg !== null && this.exec !== null) return readsFor(this.agg.volatility);
    return READS_NONE;
  }

  // The meter, session, statement and input collation the context was bound with, which a database
  // aggregate's function calls run under (engine-internal).
  boundMeter(): Meter | null {
    return this.meter;
  }
  boundExec(): Engine | null {
    return this.exec;
  }
  // Reusable function frames and aggregate entries can outlive the invoking session.
  releaseSession(): void {
    this.exec = null;
  }
  boundRng(): StmtRng | null {
    return this.rng;
  }
  boundColl(): HostInputColl | null {
    return this.coll;
  }

  // who names the registration in messages ("host function f").
  private who(): string {
    if (this.fn !== null) return `host function ${this.fn.name}`;
    if (this.agg !== null) return `host aggregate ${this.agg.name}`;
    if (this.input !== null) return `the input of host type ${this.input.name}`;
    return "host kernel";
  }

  // failWith is fail for the engine's own accessors on the call (a window function's HostWindow):
  // err fails the call even when the kernel catches it (engine-internal).
  failWith(err: unknown): never {
    return this.fail(err);
  }

  // fail records err as the call's failure and throws it. A failure in a speculative call abandons
  // it too: replay then calls the kernel row by row, and the error surfaces at its own row.
  private fail(err: unknown): never {
    if (this.speculative) this.abandoned = true;
    if (!this.hasFailed) {
      this.failed = err;
      this.hasFailed = true;
    }
    throw err;
  }

  // abandon marks a speculative call abandoned (see speculative).
  private abandon(): never {
    this.abandoned = true;
    throw HOST_SPECULATION;
  }

  // charge adds units to the statement's deterministic cost meter and then checks the statement's
  // cost ceiling and the session's lifetime budget, as jed's own kernels charge their work: past a
  // ceiling it throws the meter's error (SQLSTATE 54P01 or 54P02). Charge as the work proceeds, so a
  // long call stops part-way. The units must be a deterministic function of the arguments, never of
  // time or memory addresses, so every core charges the same. A negative count throws SQLSTATE
  // 22023.
  charge(units: bigint): void {
    if (units < 0n) {
      this.fail(
        engineError("invalid_parameter_value", `${this.who()}: a charge must be non-negative`),
      );
    }
    if (this.speculative) this.abandon();
    const m = this.meter;
    if (m === null) return;
    m.charge(units);
    try {
      m.guard();
    } catch (e) {
      this.fail(e);
    }
  }

  // reserveScalar reserves bytes against the statement's scalar allocation allowance (the session's
  // max_scalar_bytes), as jed's amplifying kernels reserve the size of a result before building it:
  // past the allowance it throws SQLSTATE 54P04. Reserve before allocating. A negative count throws
  // SQLSTATE 22023.
  reserveScalar(bytes: bigint): void {
    if (bytes < 0n) {
      this.fail(
        engineError("invalid_parameter_value", `${this.who()}: a reservation must be non-negative`),
      );
    }
    if (this.prep !== null) this.fail(this.notInPrepare("reserve scalar bytes"));
    if (this.speculative) this.abandon();
    const m = this.meter;
    if (m === null) return;
    try {
      m.reserveScalar(bytes);
    } catch (e) {
      this.fail(e);
    }
  }

  // checkCancel throws the statement's cancellation error (SQLSTATE 57014) once it has been
  // canceled. Call it in long loops, as jed's own kernels do.
  checkCancel(): void {
    if (this.meter === null) return;
    try {
      cancellationCheckpoint();
    } catch (e) {
      this.fail(e);
    }
  }

  // needs refuses a session input the registration's volatility does not permit (SQLSTATE 38004).
  private needs(level: number, input: string): void {
    if (this.level() >= level) return;
    const decl = level === READS_VOLATILE ? "VOLATILE" : "STABLE or VOLATILE";
    this.fail(
      engineError(
        "reading_sql_data_not_permitted",
        `${this.who()} reads ${input}, which only a ${decl} registration may read`,
      ),
    );
  }

  // Called only by SessionKey.get. Check access before even testing for presence. A first
  // initialization must happen on replay, never ahead of the row that needs the value.
  [readBinding]<T>(id: symbol, initialize?: () => T): T | undefined {
    if (this.prep !== null) this.fail(this.notInPrepare("read session bindings"));
    if (this.input !== null) {
      this.fail(engineError("feature_not_supported", `${this.who()} cannot read session bindings`));
    }
    this.needs(READS_STABLE, "session bindings");
    const values = this.exec?.session.bindings;
    if (!values) {
      this.fail(engineError("feature_not_supported", `${this.who()} cannot read session bindings`));
    }
    const value = values.get(id) as T | undefined;
    if (value !== undefined || !initialize) return value;
    if (this.speculative) this.abandon();
    try {
      const initial = initialize();
      checkBindingValue(initial);
      values.set(id, initial);
      return initial;
    } catch (e) {
      this.fail(e);
    }
  }

  // timeZoneOffset is the session time zone's offset from UTC, in seconds east, at the instant
  // micros (microseconds since 1970-01-01 00:00:00 UTC, a timestamptz's value), as jed reads it to
  // render a timestamptz. It charges one timezone unit, as a built-in's session-zone lookup does.
  // Only a stable or volatile function, or a type's session-reading input, may read it: from any
  // other registration it throws SQLSTATE 38004.
  timeZoneOffset(micros: bigint): number {
    this.needs(READS_STABLE, "the session time zone");
    this.charge(COSTS.timezone);
    const secs = floorDivBig(micros, 1_000_000n);
    if (this.input !== null) {
      // A type's input reads the zone of the session it reads in (UTC with none).
      this.read = true;
      return offsetAtRef(this.inputZone!, secs).utoff;
    }
    return offsetAtRef(this.exec!.session.timeZone, secs).utoff;
  }

  // collation is the name of the call's input collation: the collation its collatable (text)
  // arguments derive, "C" when they derive none, and "" when no argument is collatable; a type's
  // session-reading input reads "C". Arguments of two different implicit collations throw SQLSTATE
  // 42P22, as a comparison of them does. Only a stable or volatile function, or a type's
  // session-reading input, may read it: from any other registration it throws SQLSTATE 38004.
  collation(): string {
    this.needs(READS_STABLE, "the input collation");
    this.read = true;
    const c = this.coll;
    if (c === null) return "";
    if (c.indeterminate) {
      this.fail(
        engineError(
          "indeterminate_collation",
          "could not determine which collation to use for string comparison",
        ).hinted(INDETERMINATE_COLLATION),
      );
    }
    return c.name;
  }

  // transactionTime is the transaction clock, in microseconds since 1970-01-01 00:00:00 UTC: the
  // instant now() returns, read from the environment's clock source once per transaction. Only a
  // stable or volatile function, or a type's session-reading input, may read it: from any other
  // registration it throws SQLSTATE 38004. A session-reading input read where no transaction runs
  // (an aggregate's INITCOND) throws SQLSTATE 0A000.
  transactionTime(): bigint {
    this.needs(READS_STABLE, "the transaction clock");
    if (this.prep !== null) this.fail(this.notInPrepare("read the transaction clock"));
    if (this.input !== null) {
      this.read = true;
      if (this.exec === null) {
        // A read with no session in scope (an aggregate's INITCOND, read once for every session).
        this.fail(
          engineError(
            "feature_not_supported",
            `${this.who()} reads the transaction clock, which is not available here`,
          ),
        );
      }
    }
    const exec = this.exec!;
    const rng = this.rng ?? exec.session.statementRng();
    if (this.speculative && !rng.tx.resolved) this.abandon();
    return rng.transactionClockMicros(exec.session.environment);
  }

  // randomFill fills buf from the environment's random source, the source uuidv4 draws from, so a
  // seeded source makes the call reproducible. Only a volatile function may read it: from any other
  // registration it throws SQLSTATE 38004.
  randomFill(buf: Uint8Array): void {
    this.needs(READS_VOLATILE, "the random source");
    if (this.prep !== null) this.fail(this.notInPrepare("read the random source"));
    if (this.speculative) this.abandon();
    try {
      this.exec!.session.environment.randomSource().fill(buf);
    } catch (e) {
      this.fail(e);
    }
  }

  // notInPrepare is the error of a context method a prepare hook may not use: what it reads or
  // reserves would happen at resolve instead of where the statement's evaluation reaches it.
  private notInPrepare(what: string): EngineError {
    return engineError("feature_not_supported", `${this.who()}: a prepare hook cannot ${what}`);
  }

  // numArgs is the number of arguments the kernel receives: the function's parameter count, or for a
  // VARIADIC "any" function called with a spread, its fixed parameters plus the spread arguments. In a
  // host aggregate's step or final it is the aggregate call's argument count (0 for name(*)).
  numArgs(): number {
    return this.info === null ? 0 : this.info.args.length;
  }

  // argType describes the resolved static type of argument i (0-based) as the kernel receives it: the
  // declared type of a concrete parameter, and for a family, polymorphic or "any" parameter the type
  // the call bound (an enum's labels, a composite's fields, an array's element type, a range's
  // subtype, a host type's name and component) — PostgreSQL's get_fn_expr_argtype. It allocates
  // nothing. In a host aggregate's step or final it describes the aggregate call's argument i (a
  // polymorphic aggregate's as the call bound it). It throws a RangeError when i is out of range.
  argType(i: number): TypeInfo {
    const info = this.info;
    if (info === null) {
      throw new Error("jed: HostContext.argType: the context has no argument types");
    }
    if (!Number.isInteger(i) || i < 0 || i >= info.args.length) {
      throw new RangeError(
        `jed: HostContext.argType: index ${i} out of range [0, ${info.args.length})`,
      );
    }
    return info.args[i]!;
  }

  // resultType describes the call's resolved result type: the declared one, or for a generic function
  // the type its result rule decided for the call (PostgreSQL's get_call_result_type). The kernel's
  // result is checked against it. In a host aggregate's step or final, the aggregate call's result
  // type (a polymorphic aggregate's as the call bound it).
  resultType(): TypeInfo {
    return this.info === null ? UNKNOWN_TYPE_INFO : this.info.result;
  }

  // variadic reports whether the call passed its VARIADIC parameter as one array with the VARIADIC
  // keyword — f(VARIADIC ARRAY[1, 2]) — rather than as a spread of arguments (PostgreSQL's
  // get_fn_expr_variadic). A VARIADIC "any" function reads it to tell f(VARIADIC ARRAY[1, 2]), whose
  // one argument is the array of values, from f(ARRAY[1, 2]), whose one value is an array.
  variadic(): boolean {
    return this.info?.variadic ?? false;
  }

  // prepared returns the state the function's prepare hook returned for this call (see
  // HostFunctionSpec.prepare), or undefined when it has none. The state is the call's, made once per
  // statement execution; the kernel must not modify it, since a batch of rows and every row of the
  // statement share it.
  prepared(): unknown {
    const p = this.info?.prep ?? null;
    return p === null ? undefined : p.state;
  }

  // constArg returns the value of argument i (0-based) when the call passes a constant there — a
  // literal, NULL, or an omitted parameter's default, converted to its parameter's type — and
  // undefined when the argument is computed per row (a column, an expression, a bind parameter). It
  // reads the call's constants in a prepare hook (see HostFunctionSpec.prepare); in a kernel call,
  // which receives the values, it returns undefined.
  constArg(i: number): Value | undefined {
    const p = this.prep;
    if (p === null || p.isConst[i] !== true) return undefined;
    return p.consts[i];
  }
}

// sizeCharge is a size-scaled function's argument charge (extensibility.md §9 design (b)): its
// declared units per byte times the arguments' payload bytes (memory.md §3's payload, the measure
// scalar_byte charges), saturating at the i64 maximum. A NULL argument has no payload.
export function sizeCharge(perByte: bigint, args: readonly Value[]): bigint {
  let bytes = 0;
  for (let i = 0; i < args.length; i++) bytes += payloadBytes(args[i]!);
  return payloadCharge(perByte, bytes);
}

export function payloadCharge(perByte: bigint, bytes: number): bigint {
  if (perByte === 0n || bytes === 0) return 0n;
  const n = perByte * BigInt(bytes);
  return n > I64_MAX ? I64_MAX : n;
}
