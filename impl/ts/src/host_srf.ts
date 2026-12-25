// Set-returning host functions (spec/design/builtin-registration.md §3.4 item 1; extensibility.md
// §4.2.9): a host function whose kernel returns a ROW STREAM, which the executor pulls one row at a
// time — never a materialized result (CLAUDE.md §9). Such a function is a FROM-clause row source, as
// jed's built-in set-returning functions are (functions.md §10): implicitly LATERAL, with
// PostgreSQL's output column naming, an optional column-alias list, and, for a function returning
// record, a column-definition list at the call. Its output is SETOF t (one column), TABLE(name t, …)
// or record. A strict function called with a NULL argument returns no rows without a call (the
// empty_on_null discipline). Each row charges generated_row plus the function's declared cost (the
// cost of one row, as PostgreSQL's COST is for a set-returning function), and the call's declared
// row estimate (ROWS, default_srf_rows by default) is the planner's cardinality. Mirrors
// impl/go/host_srf.go.

import { cancellationCheckpoint } from "./cancel.ts";
import type { Meter } from "./cost.ts";
import { COSTS } from "./costs.ts";
import { engineError } from "./errors.ts";
import type { EvalEnv, ResolvedType, RExpr } from "./executor.ts";
import type { Column } from "./catalog.ts";
import { evalExprSteps, evalFilter } from "./eval.ts";
import { COOPERATE, shouldCooperate, type Steps } from "./execution.ts";
import { coerceSigArg, type HostFuncEntry } from "./extension.ts";
import { HostContext } from "./host_context.ts";
import { slotType } from "./host_call_form.ts";
import {
  checkGenericResult,
  type HostResultRule,
  type HostSlot,
  NO_SIG,
  parseHostSlot,
  remapResolved,
} from "./host_signature.ts";
import type { HostTypeEntry } from "./host_type.ts";
import { describeType, ownCallInfo } from "./host_typeinfo.ts";
import type { Scope } from "./scope.ts";
import type { Row } from "./storage.ts";
import type { Value } from "./value.ts";

// HostRows is the row stream a set-returning host function's kernel returns (HostSetKernel). The
// engine calls next for one row at a time, only as far as the query needs: a LIMIT, or a consumer
// that stops reading, stops the calls. next returns the row's values, one per output column in order
// (the engine copies them, so the array may be reused), or null when the stream is done; it throws
// an EngineError to fail the statement. ctx is the call's context, valid during the next call. The
// engine calls close (when given) exactly once when it is done with the stream — exhausted, stopped
// early, or failed — and never calls next after it.
export interface HostRows {
  next(ctx: HostContext): Value[] | null;
  close?(): void;
}

// HostSetKernel starts one call of a set-returning host function: it receives the call's arguments,
// as a HostKernel does, and returns the stream of the call's rows. A null stream is an empty set.
// ctx is the call's context (HostContext): prepared, argType, resultType and the session inputs
// read as for a scalar function, and charge charges the statement's meter. The stream's next
// receives a context of the same call.
export type HostSetKernel = (ctx: HostContext, args: Value[]) => HostRows | null;

// HostColumn is one output column of a TABLE function (HostFunctionSpec.columns): its name and its
// type, spelled as a host function's argument types are.
export interface HostColumn {
  name: string;
  type: string;
}

// HostSetForm is the shape of a set-returning function's output: SETOF t (one column of the call's
// result type), TABLE(name type, …) (the columns of row), or SETOF record (the columns a call's
// column-definition list declares).
export type HostSetForm = "of" | "table" | "record";

// HostSetInfo is a set-returning function's row producer and declared output. kernel is null for a
// registration whose rows a set-returning engine kernel produces (jed's own, engineSet), whose call
// binds the engine's own row source (reserved_set_functions.ts).
export type HostSetInfo = {
  kernel: HostSetKernel | null;
  form: HostSetForm;
  // rows is the declared row estimate (ROWS).
  rows: bigint;
  // row is a TABLE function's columns as an anonymous composite (names and types in order).
  row: ResolvedType | null;
};

// DEFAULT_SRF_ROWS is a set-returning function's row estimate when it declares none (ROWS 1000,
// PostgreSQL's default and the estimator's default_srf_rows).
export const DEFAULT_SRF_ROWS = 1000n;

// setSignatureResult is the result name a host function's signature resolves against: a TABLE or
// record function has no one result type, so its arguments resolve against a placeholder result
// (resolveHostSet then clears it). engineSet marks a set-returning registration over a set engine
// kernel (newHostFunction).
export function setSignatureResult(
  spec: {
    setKernel?: HostSetKernel;
    columns?: HostColumn[];
    result: string;
  },
  engineSet = false,
): string {
  if (spec.setKernel === undefined && !engineSet) return spec.result;
  if (spec.columns === undefined && spec.result !== "record") return spec.result;
  return "boolean";
}

// resolveHostSet resolves a host function's set-returning output (newHostFunction's last step):
// null for a scalar function (where ROWS is 22023); ROWS below 1 is 22023, a TABLE column list 42P13
// when empty or with an empty or repeated name, 42704 for an unknown column type and 0A000 for a
// column of a family or polymorphic type. engineSet marks a set-returning registration whose rows a
// set engine kernel produces (newHostFunction; jed's own only).
export function resolveHostSet(
  types: readonly HostTypeEntry[],
  spec: {
    name: string;
    setKernel?: HostSetKernel;
    columns?: HostColumn[];
    result: string;
    rows?: bigint;
  },
  engineSet = false,
): HostSetInfo | null {
  const fail = (state: Parameters<typeof engineError>[0], msg: string) =>
    engineError(state, `host function ${spec.name}: ${msg}`);
  if (spec.setKernel === undefined && !engineSet) {
    if (spec.rows !== undefined) {
      throw fail(
        "invalid_parameter_value",
        "ROWS is not applicable when function does not return a set",
      );
    }
    return null;
  }
  const rows = spec.rows ?? DEFAULT_SRF_ROWS;
  if (rows < 1n) throw fail("invalid_parameter_value", "ROWS must be positive");
  const info: HostSetInfo = { kernel: spec.setKernel ?? null, form: "of", rows, row: null };
  if (spec.columns !== undefined) {
    const cols = spec.columns;
    if (cols.length === 0) {
      throw fail("invalid_function_definition", "a TABLE function returns at least one column");
    }
    const fields: { name: string; type: ResolvedType }[] = [];
    for (let i = 0; i < cols.length; i++) {
      const c = cols[i]!;
      if (c.name === "") {
        throw fail("invalid_function_definition", `TABLE column ${i + 1} has no name`);
      }
      for (const p of cols.slice(0, i)) {
        if (p.name === c.name) {
          throw fail(
            "invalid_function_definition",
            `parameter name ${JSON.stringify(c.name)} used more than once`,
          );
        }
      }
      let sl: HostSlot;
      try {
        sl = parseHostSlot(types, c.type);
      } catch {
        throw fail("undefined_object", `unknown column type ${c.type}`);
      }
      if (sl.kind !== "exact") {
        throw fail(
          "feature_not_supported",
          `a TABLE column of type ${c.type} is not supported: a column has one concrete type`,
        );
      }
      fields.push({ name: c.name, type: slotType(sl) });
    }
    info.form = "table";
    info.row = { kind: "composite", name: null, fields };
  } else if (spec.result === "record") {
    info.form = "record";
  }
  return info;
}

// noResultRule is the result rule of a set function with no one result type (TABLE or record).
export function noResultRule(): HostResultRule {
  return { kind: "fixed", fixed: { kind: "exact", sig: NO_SIG, ctype: null, family: "" } };
}

// remapSetInfo is a set function's output with its host types re-pointed through remap
// (freezeHosts).
export function remapSetInfo(
  info: HostSetInfo | null,
  remap: Map<HostTypeEntry, HostTypeEntry>,
): HostSetInfo | null {
  if (info === null || info.row === null || remap.size === 0) return info;
  return { ...info, row: remapResolved(info.row, remap) };
}

// noteSetResult describes a set-returning call's row type as its result (HostContext.resultType),
// before its prepare hook runs: a TABLE function's columns, or a record function's
// column-definition list (Scope.srfRow). A SETOF t call's result is t, described already.
export function noteSetResult(scope: Scope, node: RExpr): void {
  if (node.kind !== "hostFunc") return;
  const fn = node.fn;
  if (fn.set === null) return;
  const row = fn.set.form === "record" ? scope.srfRow : fn.set.row;
  if (row === null) return;
  node.info = { ...ownCallInfo(node.info ?? null, fn.staticInfo), result: describeType(row) };
}

// ---- execution: the row stream ------------------------------------------------------------------

type HostFuncNode = Extract<RExpr, { kind: "hostFunc" }>;

// HostSetRun is one call of a set-returning host function: its kernel's row stream, pulled a row at
// a time under the call's context.
export class HostSetRun {
  private readonly fn: HostFuncEntry;
  private readonly cols: readonly ResolvedType[];
  private readonly m: Meter;
  private readonly recordCols: readonly Column[];
  private readonly env: EvalEnv;
  readonly ctx = new HostContext();
  private rows: HostRows | null = null;
  private done = false;

  constructor(
    fn: HostFuncEntry,
    cols: readonly ResolvedType[],
    m: Meter,
    env: EvalEnv,
    recordCols: readonly Column[],
  ) {
    this.env = env;
    this.recordCols = recordCols;
    this.fn = fn;
    this.cols = cols;
    this.m = m;
  }

  // open starts the call (the call node e): the statement's cancellation is checked, the arguments
  // evaluated, and a strict function given a NULL argument yields no rows without a call
  // (empty_on_null); otherwise the size-scaled cost and the prepare's are charged, and the kernel
  // starts the stream.
  *openSteps(e: HostFuncNode, env: EvalEnv): Steps<void> {
    const m = this.m;
    m.guard();
    const args: Value[] = [];
    let anyNull = false;
    for (const a of e.args) {
      const v = yield* evalExprSteps(a, [], env, m);
      anyNull ||= v.kind === "null";
      args.push(v);
    }
    const fn = this.fn;
    if (anyNull && e.strict) {
      this.done = true;
      return;
    }
    fn.chargeSize(m, args);
    const info = e.info ?? null;
    if (info !== null && info.prep !== null) info.prep.settle(m);
    this.ctx.bindFunc(fn, env.exec ?? null, env.rng ?? null, m, e.coll, info, false);
    const kargs = args.map((v, i) => coerceSigArg(e.argTypes[i] ?? NO_SIG, v));
    let rows: HostRows | null = null;
    try {
      rows = fn.set!.kernel!(this.ctx, kargs);
      this.ctx.throwUnreported();
    } catch (err) {
      rows?.close?.();
      throw err;
    }
    if (rows === null || rows === undefined) {
      this.done = true;
      return;
    }
    this.rows = rows;
    try {
      cancellationCheckpoint();
    } catch (err) {
      this.close();
      throw err;
    }
  }

  // next pulls the stream's next row: the statement's cancellation and ceilings are checked before
  // the kernel is asked for it, the row charges generated_row and the function's declared cost
  // (guarded), and its values are checked against the columns (22000 for a wrong count or type,
  // 22003 for an integer outside its column's width). The stream is closed when it ends or fails.
  next(): Row | null {
    if (this.done) return null;
    try {
      this.m.guard();
      const vals = this.rows!.next(this.ctx);
      this.ctx.throwUnreported();
      if (vals === null || vals === undefined) {
        this.close();
        return null;
      }
      this.m.charge(COSTS.generatedRow + this.fn.cost);
      this.m.guard();
      if (vals.length !== this.cols.length) {
        throw engineError(
          "data_exception",
          `host function ${this.fn.name} returned a row of ${vals.length} values; its result has ${this.cols.length} columns`,
        );
      }
      const row: Row = new Array<Value>(vals.length);
      for (let i = 0; i < vals.length; i++) {
        const v = checkGenericResult(this.fn, vals[i]!, this.cols[i]!);
        const col = this.recordCols[i];
        row[i] =
          col === undefined ? v : this.env.exec.assignRecordColumn(col, v, this.env.rng, this.m);
      }
      return row;
    } catch (err) {
      this.close();
      throw err;
    }
  }

  // close closes the kernel's stream, once.
  close(): void {
    this.done = true;
    const rows = this.rows;
    if (rows !== null) {
      this.rows = null;
      rows.close?.();
    }
  }
}

// openHostSet starts set-returning call sp (its call node, args[0]) under meter m.
export function* openHostSetSteps(
  call: RExpr,
  cols: readonly ResolvedType[],
  env: EvalEnv,
  m: Meter,
  recordCols: readonly Column[] = [],
): Steps<HostSetRun> {
  const e = call as HostFuncNode;
  const run = new HostSetRun(e.fn, cols, m, env, recordCols);
  yield* run.openSteps(e, env);
  return run;
}

// hostSetRowsSteps is a set-returning call's every row, for a plan that buffers its relations (a
// join, a sort, an aggregate): each row is admitted to the query's memory as it is pulled
// (memory.md §5.1).
export function* hostSetRowsSteps(
  call: RExpr,
  cols: readonly ResolvedType[],
  env: EvalEnv,
  m: Meter,
  mask: boolean[],
  recordCols: readonly Column[] = [],
): Steps<Row[]> {
  const run = yield* openHostSetSteps(call, cols, env, m, recordCols);
  try {
    const out: Row[] = [];
    for (;;) {
      if (shouldCooperate()) yield COOPERATE;
      const row = run.next();
      if (row === null) return out;
      m.admitRowMasked(row, mask);
      out.push(row);
    }
  } finally {
    run.close();
  }
}

// HostSetStream is the streamed host call's pull iterator (Engine.execHostSetStream): the call's
// rows through the WHERE and past the OFFSET. onClose receives the call's and the WHERE's work,
// which EXPLAIN ANALYZE attributes to the SRF and Filter nodes, when the stream closes.
export class HostSetStream {
  private readonly run: HostSetRun;
  private readonly filter: RExpr | null;
  private readonly env: EvalEnv;
  private readonly m: Meter;
  private readonly offset: bigint;
  private skipped = 0n;
  private genWork: bigint;
  private filterWork = 0n;
  private examined = 0;
  private kept = 0;
  private closed = false;
  private readonly onClose: (
    genWork: bigint,
    filterWork: bigint,
    examined: number,
    kept: number,
  ) => void;

  constructor(
    run: HostSetRun,
    filter: RExpr | null,
    env: EvalEnv,
    m: Meter,
    offset: bigint,
    genWork: bigint,
    onClose: (genWork: bigint, filterWork: bigint, examined: number, kept: number) => void,
  ) {
    this.run = run;
    this.filter = filter;
    this.env = env;
    this.m = m;
    this.offset = offset;
    this.genWork = genWork;
    this.onClose = onClose;
  }

  next(): Row | null {
    for (;;) {
      let before = this.m.accrued;
      let row: Row | null;
      try {
        row = this.run.next();
      } finally {
        this.genWork += this.m.accrued - before;
      }
      if (row === null) return null;
      this.examined++;
      if (this.filter !== null) {
        before = this.m.accrued;
        let keep: boolean;
        try {
          keep = evalFilter(this.filter, row, this.env, this.m);
        } catch (err) {
          this.run.close();
          throw err;
        } finally {
          this.filterWork += this.m.accrued - before;
        }
        if (!keep) continue;
      }
      this.kept++;
      if (this.skipped < this.offset) {
        this.skipped++;
        continue;
      }
      return row;
    }
  }

  close(): void {
    this.run.close();
    if (this.closed) return;
    this.closed = true;
    this.onClose(this.genWork, this.filterWork, this.examined, this.kept);
  }
}
