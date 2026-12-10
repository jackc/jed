// Window functions a host registers (spec/design/builtin-registration.md §3.4 item 5;
// extensibility.md §4.2.10): PostgreSQL's WINDOW functions, whose kernel is called once per row of
// each window partition, in the partition's order, and reads the partition through a window
// accessor (PostgreSQL's WindowObject): the partition's row count and the current position, an
// argument's value at a row picked relative to the current row, the partition's head or tail, or the
// current row's frame, the peer groups, and state kept for the partition. The window stage already
// holds every partition's rows (window.md §5.2), so the accessor holds nothing more than jed's own
// lag and first_value do: each argument value read is evaluated once per row and kept for the rest
// of the partition, charged to query memory as their operand caches are.
//
// A window function is called only with OVER. Its strictness has no effect: the kernel reads NULL
// arguments as values, as PostgreSQL calls a window function whatever its proisstrict. Each row
// charges window_result plus the declared cost, guarded; each argument value the kernel reads
// charges one window_frame_step. Mirrors impl/go/host_window.go.

import type { FrameExclusion } from "./ast.ts";
import { cancellationCheckpoint } from "./cancel.ts";
import type { Meter, StateCharge } from "./cost.ts";
import { COSTS } from "./costs.ts";
import { engineError } from "./errors.ts";
import { evalExpr, hostCallResult } from "./eval.ts";
import type { EvalEnv, ResolvedFrame, RExpr, WindowSpec } from "./executor.ts";
import { coerceSigArg, type HostFuncEntry } from "./extension.ts";
import { HostContext } from "./host_context.ts";
import type { HostSig } from "./host_type.ts";
import { valueBytes } from "./memsize.ts";
import type { Row } from "./storage.ts";
import type { Value } from "./value.ts";
import { FrameCtx } from "./window.ts";

// WindowSeek is where a HostWindow read counts its offset from: PostgreSQL's WINDOW_SEEK_CURRENT
// ("current": offset -1 is the row before the current one), WINDOW_SEEK_HEAD ("head": offset 0 is
// the first row, of the partition or of the frame) and WINDOW_SEEK_TAIL ("tail": offset 0 is the
// last row, -1 the row before it).
export type WindowSeek = "current" | "head" | "tail";

// HostWindowKernel computes a window function's value for the current row of a partition. The
// engine calls it once per row, partition by partition, each partition's rows in the window's order
// (its ORDER BY, then the primary key). w reads the partition: the arguments' values at other rows,
// the peer groups and, for a function declared frame-sensitive, the current row's frame. ctx is the
// call's context (HostContext): charge, the session inputs the volatility permits, numArgs, argType
// and resultType read as for a scalar function. The result is checked against the function's result
// type as a scalar function's is. Neither ctx nor w may be kept after the call.
export type HostWindowKernel = (ctx: HostContext, w: HostWindow) => Value;

// HostWindowInfo is a window function's kernel and declared frame sensitivity.
export type HostWindowInfo = { kernel: HostWindowKernel; frameSensitive: boolean };

// resolveHostWindow resolves a host function's window kernel (newHostFunction's last step): null
// for another function, where frame sensitivity is 22023; a prepare hook or a size-scaled cost on a
// window function is 0A000.
export function resolveHostWindow(spec: {
  name: string;
  windowKernel?: HostWindowKernel;
  frameSensitive?: boolean;
  prepare?: unknown;
  sizeCost?: bigint;
}): HostWindowInfo | null {
  if (spec.windowKernel === undefined) {
    if (spec.frameSensitive !== undefined) {
      throw engineError(
        "invalid_parameter_value",
        `host function ${spec.name}: only a window function is frame-sensitive`,
      );
    }
    return null;
  }
  if (spec.prepare !== undefined) {
    throw engineError(
      "feature_not_supported",
      `host function ${spec.name}: a window function cannot have a prepare hook`,
    );
  }
  if ((spec.sizeCost ?? 0n) !== 0n) {
    throw engineError(
      "feature_not_supported",
      `host function ${spec.name}: a window function cannot have a size-scaled cost`,
    );
  }
  return { kernel: spec.windowKernel, frameSensitive: spec.frameSensitive ?? false };
}

// checkWindowKernel is registerKernel's window rules: frame sensitivity on another kernel is 22023;
// a prepare hook or a size-scaled cost on a window kernel 0A000.
export function checkWindowKernel(k: {
  name: string;
  windowKernel?: HostWindowKernel;
  frameSensitive?: boolean;
  prepare?: unknown;
  sizeCost?: bigint;
}): void {
  if (k.windowKernel === undefined) {
    if (k.frameSensitive !== undefined) {
      throw engineError(
        "invalid_parameter_value",
        `kernel ${k.name}: only a window kernel is frame-sensitive`,
      );
    }
    return;
  }
  if (k.prepare !== undefined) {
    throw engineError(
      "feature_not_supported",
      `kernel ${k.name}: a window kernel cannot have a prepare hook`,
    );
  }
  if ((k.sizeCost ?? 0n) !== 0n) {
    throw engineError(
      "feature_not_supported",
      `kernel ${k.name}: a window kernel cannot have a size-scaled cost`,
    );
  }
}

// windowRequiresOver is a window function called without OVER (PostgreSQL's 42809).
export function windowRequiresOver(name: string): Error {
  return engineError("wrong_object_type", `window function ${name} requires an OVER clause`);
}

type HostFuncNode = Extract<RExpr, { kind: "hostFunc" }>;

// HostWindow is a window function's view of its partition, PostgreSQL's WindowObject: valid only
// during one kernel call. Positions are 0-based within the partition, in its order. A method that
// fails throws an error the kernel should let propagate; the call fails with it even if the kernel
// catches it.
export class HostWindow {
  private ctx: HostContext;
  private readonly fn: HostFuncEntry;
  private readonly rows: Row[];
  private readonly ordered: number[];
  private readonly args: readonly RExpr[];
  private readonly sigs: readonly HostSig[];
  private readonly env: EvalEnv;
  private readonly m: Meter;
  private readonly peers: FrameCtx;
  private readonly frame: ResolvedFrame | null;
  private readonly exclude: FrameExclusion;
  // vals[a][p] is argument a's value at position p, evaluated the first time a read reaches it
  // (have[a][p]); cache holds their query-memory charge, released when the partition is done.
  private readonly vals: (Value[] | null)[];
  private readonly have: (boolean[] | null)[];
  private readonly cache: StateCharge;
  private pos = 0;
  // lo and hi are the current row's frame [lo, hi), computed at its first frame read (framed).
  private lo = 0;
  private hi = 0;
  private framed = false;
  private state: unknown = undefined;

  constructor(
    ctx: HostContext,
    fn: HostFuncEntry,
    rows: Row[],
    ordered: number[],
    args: readonly RExpr[],
    sigs: readonly HostSig[],
    env: EvalEnv,
    m: Meter,
    peers: FrameCtx,
    frame: ResolvedFrame | null,
  ) {
    this.ctx = ctx;
    this.fn = fn;
    this.rows = rows;
    this.ordered = ordered;
    this.args = args;
    this.sigs = sigs;
    this.env = env;
    this.m = m;
    this.peers = peers;
    this.frame = frame;
    this.exclude = frame?.exclude ?? "noOthers";
    this.vals = new Array<Value[] | null>(args.length).fill(null);
    this.have = new Array<boolean[] | null>(args.length).fill(null);
    this.cache = m.stateCharge();
  }

  // at moves the accessor to position pos (engine-internal).
  at(pos: number): void {
    this.pos = pos;
    this.framed = false;
  }

  // release returns the argument cache's query-memory charge (engine-internal).
  release(): void {
    this.cache.releaseAll();
  }

  // partitionRowCount is the number of rows in the current partition (PostgreSQL's
  // WinGetPartitionRowCount).
  partitionRowCount(): number {
    return this.ordered.length;
  }

  // currentPosition is the current row's position in its partition, 0 for the first row
  // (PostgreSQL's WinGetCurrentPosition).
  currentPosition(): number {
    return this.pos;
  }

  // argCurrent returns argument arg's value (0-based) at the current row (PostgreSQL's
  // WinGetFuncArgCurrent). It charges one window_frame_step.
  argCurrent(arg: number): Value {
    return this.read(arg, this.pos);
  }

  // argInPartition returns argument arg's value (0-based) at the row offset rows from seek — the
  // current row, the partition's first row (offset ≥ 0) or its last row (offset ≤ 0) — or null for
  // a row outside the partition (PostgreSQL's WinGetFuncArgInPartition and its isout). A row read
  // charges one window_frame_step. An argument out of range, an unknown seek or an offset that is
  // not an integer fails with SQLSTATE 22023.
  argInPartition(arg: number, offset: number, seek: WindowSeek): Value | null {
    const np = this.ordered.length;
    let base: number;
    switch (seek) {
      case "current":
        base = this.pos;
        break;
      case "head":
        base = 0;
        break;
      case "tail":
        base = np - 1;
        break;
      default:
        return this.misuse(`unknown window seek ${String(seek)}`);
    }
    this.checkArg(arg);
    this.checkOffset(offset);
    if (!(offset >= -np && offset <= np)) return null;
    const p = base + offset;
    if (p < 0 || p >= np) return null;
    return this.read(arg, p);
  }

  // argInFrame returns argument arg's value (0-based) at the row offset rows from the start ("head",
  // offset ≥ 0) or the end ("tail", offset ≤ 0) of the current row's frame, counting only the rows
  // its EXCLUDE clause keeps, or null for a row outside the frame (PostgreSQL's
  // WinGetFuncArgInFrame). A row read charges one window_frame_step. Only a frame-sensitive function
  // reads its frame (SQLSTATE 0A000 otherwise); "current", which PostgreSQL does not support here
  // either, an unknown seek, an offset that is not an integer or an argument out of range is 22023.
  argInFrame(arg: number, offset: number, seek: WindowSeek): Value | null {
    this.needFrame();
    if (seek !== "head" && seek !== "tail") {
      return this.misuse(
        `window seek ${String(seek)} is not supported for a frame read: use the frame's head or tail`,
      );
    }
    this.checkArg(arg);
    this.checkOffset(offset);
    const p = this.frameRow(offset, seek);
    if (p < 0) return null;
    return this.read(arg, p);
  }

  // frameBounds returns the current row's frame as partition positions [start, end), before its
  // EXCLUDE clause drops any row (argInFrame skips those); an empty frame has end === start. With
  // no frame clause the frame is the default: through the current row's last peer with an ORDER BY,
  // the whole partition without. Only a frame-sensitive function reads its frame (SQLSTATE 0A000
  // otherwise).
  frameBounds(): [number, number] {
    this.needFrame();
    return [this.lo, this.hi];
  }

  // peerGroup returns the current row's peer group as partition positions [start, end): the rows
  // equal to it on the window's ORDER BY, the whole partition when it has none (window.md §3).
  peerGroup(): [number, number] {
    return [this.peers.peerStart[this.pos]!, this.peers.peerEnd[this.pos]!];
  }

  // rowsArePeers reports whether the rows at partition positions a and b are peers — equal on the
  // window's ORDER BY (PostgreSQL's WinRowsArePeers). A position outside the partition fails with
  // SQLSTATE 22023.
  rowsArePeers(a: number, b: number): boolean {
    const np = this.ordered.length;
    if (!(a >= 0 && a < np && b >= 0 && b < np) || !Number.isInteger(a) || !Number.isInteger(b)) {
      return this.misuse(`position ${a} or ${b} is outside the partition of ${np} rows`);
    }
    return this.peers.groupOf[a] === this.peers.groupOf[b];
  }

  // partitionState returns the value setPartitionState last stored during the current partition,
  // undefined at its first row (PostgreSQL's WinGetPartitionLocalMemory).
  partitionState(): unknown {
    return this.state;
  }

  // setPartitionState stores v for the kernel's later calls in the current partition; the next
  // partition starts with none.
  setPartitionState(v: unknown): void {
    this.state = v;
  }

  // misuse is a 22023 failure of a window accessor call.
  private misuse(msg: string): never {
    return this.ctx.failWith(
      engineError("invalid_parameter_value", `host function ${this.fn.name}: ${msg}`),
    );
  }

  // checkArg refuses an argument index out of range (22023).
  private checkArg(arg: number): void {
    if (!Number.isInteger(arg) || arg < 0 || arg >= this.args.length) {
      this.misuse(`argument ${arg} is out of range: the call has ${this.args.length}`);
    }
  }

  // checkOffset refuses an offset that is not an integer (22023); ±Infinity is one past any end.
  private checkOffset(offset: number): void {
    if (!Number.isInteger(offset) && offset !== Infinity && offset !== -Infinity) {
      this.misuse(`offset ${offset} is not an integer`);
    }
  }

  // needFrame refuses a frame read by a function not declared frame-sensitive (0A000), and computes
  // the current row's frame bounds at its first frame read.
  private needFrame(): void {
    if (!this.fn.window!.frameSensitive) {
      this.ctx.failWith(
        engineError(
          "feature_not_supported",
          `host function ${this.fn.name} reads its frame, which only a frame-sensitive window function may read`,
        ),
      );
    }
    if (!this.framed) {
      let b: [number, number];
      try {
        b = this.peers.bounds(this.pos, this.frame);
      } catch (err) {
        return this.ctx.failWith(err);
      }
      // An empty frame is [lo, lo), whatever bound passed the other.
      this.lo = b[0];
      this.hi = Math.max(b[1], b[0]);
      this.framed = true;
    }
  }

  // frameRow is the partition position of the frame row offset rows from seek, counting only the
  // rows the EXCLUDE clause keeps (PostgreSQL's WinGetFuncArgInFrame), or -1 outside the frame: the
  // excluded rows are at most two ranges of the current row's peer group, so the position is
  // computed, not walked.
  private frameRow(offset: number, seek: "head" | "tail"): number {
    const lo = this.lo;
    const hi = this.hi;
    const ex: [number, number][] = [];
    const add = (a: number, b: number): void => {
      a = Math.max(a, lo);
      b = Math.min(b, hi);
      if (a < b) ex.push([a, b]);
    };
    const pos = this.pos;
    const ps = this.peers.peerStart[pos]!;
    const pe = this.peers.peerEnd[pos]!;
    switch (this.exclude) {
      case "currentRow":
        add(pos, pos + 1);
        break;
      case "group":
        add(ps, pe);
        break;
      case "ties":
        add(ps, pos);
        add(pos + 1, pe);
        break;
    }
    let kept = hi - lo;
    for (const [a, b] of ex) kept -= b - a;
    let k = offset;
    if (seek === "tail") {
      if (offset > 0 || offset < -kept) return -1;
      k = kept - 1 + offset;
    }
    if (k < 0 || k >= kept) return -1;
    let p = lo + k;
    for (const [a, b] of ex) {
      if (p >= a) p += b - a;
    }
    return p;
  }

  // read is argument arg's value at partition position p: evaluated against that row the first time
  // and kept for the partition, its query memory charged as an operand cache's (memory.md §6.8), and
  // converted to the parameter's declared type as a scalar call's argument is. Each read charges one
  // window_frame_step, guarded.
  private read(arg: number, p: number): Value {
    this.checkArg(arg);
    this.m.charge(COSTS.windowFrameStep);
    try {
      this.m.guard();
    } catch (err) {
      return this.ctx.failWith(err);
    }
    let vals = this.vals[arg] ?? null;
    let have = this.have[arg] ?? null;
    if (vals === null || have === null) {
      vals = new Array<Value>(this.ordered.length);
      have = new Array<boolean>(this.ordered.length).fill(false);
      this.vals[arg] = vals;
      this.have[arg] = have;
    }
    if (!have[p]) {
      let v: Value;
      try {
        v = evalExpr(this.args[arg]!, this.rows[this.ordered[p]!]!, this.env, this.m);
        if (arg < this.sigs.length) v = coerceSigArg(this.sigs[arg]!, v);
        if (this.cache.active()) this.cache.reserve(this.m, valueBytes(v));
      } catch (err) {
        return this.ctx.failWith(err);
      }
      vals[p] = v;
      have[p] = true;
    }
    return vals[p]!;
  }
}

// runHostWindow computes host window function spec's value for every row of one sorted partition
// (ordered: row indices in the window's order) into results. Each row charges window_result plus
// the declared cost, guarded, before its kernel call; the kernel's reads charge their own.
export function runHostWindow(
  spec: WindowSpec,
  rows: Row[],
  ordered: number[],
  collKeys: (Uint8Array | null)[][] | null,
  results: Value[],
  env: EvalEnv,
  m: Meter,
): void {
  const call = spec.host! as HostFuncNode;
  const fn = call.fn;
  const ctx = new HostContext();
  const w = new HostWindow(
    ctx,
    fn,
    rows,
    ordered,
    spec.args,
    call.argTypes,
    env,
    m,
    new FrameCtx(ordered, rows, spec.order, collKeys),
    spec.frame ?? null,
  );
  try {
    const kernel = fn.window!.kernel;
    const charge = COSTS.windowResult + call.cost;
    for (let pos = 0; pos < ordered.length; pos++) {
      m.guard();
      m.charge(charge);
      m.guard();
      w.at(pos);
      ctx.bindFunc(fn, env.exec ?? null, env.rng ?? null, m, call.coll, call.info ?? null, false);
      let out = kernel(ctx, w);
      ctx.throwUnreported();
      cancellationCheckpoint();
      out = hostCallResult(call, fn, out);
      results[ordered[pos]!] = out;
    }
  } finally {
    w.release();
  }
}
