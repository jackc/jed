// Lane kernels (spec/design/extensibility.md §4.2.1 "Lane kernels", layout-classes.md §13.6): a host
// function's third kernel shape, which reads each argument as a typed column of its layout class and
// writes its results into a typed output column, so it can be written as a loop over typed arrays with
// no Value per row. Everything else is the batch kernel's contract (prefetch, replay, cost, errors):
// HostFuncEntry runs a lane kernel where it runs a batch kernel. This module holds the public lane
// types, the lane forms fixed at registration, and the reusable lane storage the engine fills and
// reads back. Mirrors the lane half of impl/go/extension.go.

import { decodeIntAt } from "./encoding.ts";
import { engineError, type EngineError } from "./errors.ts";
import { type HostContext, payloadCharge } from "./host_context.ts";
import {
  type HostSig,
  type HostTypeEntry,
  hostBoolValueOf,
  hostClassValueOf,
  intEntryValue,
  hostValueOf,
  sigIsHost,
  sigName,
} from "./host_type.ts";
import { classBodyWidth, classInteger, scalarLayout } from "./layout.ts";
import { TAG_INLINE_BARE } from "./leaf_compact.ts";
import type { PackedLeaf, Span } from "./pmap.ts";
import type { FoldSelection } from "./span_filter.ts";
import type { ProjectedColumns } from "./integer_window.ts";
import { isTextLike } from "./types.ts";
import { decodeUtf8Text, utf8CodePoints } from "./utf8_text.ts";
import type { LayoutClass } from "./layout_gen.ts";
import {
  boolValue,
  bpcharValue,
  float32Value,
  float64Value,
  intValue,
  jsonPathValue,
  jsonValue,
  textValue,
  type Value,
} from "./value.ts";

// FixedLane is a bytes(n) lane: every row's n bytes back to back in `bytes`, with stride = n, so row
// i is bytes.subarray(i * stride, (i + 1) * stride) — a uuid's 16 bytes, a bytes host type's body.
export type FixedLane = { bytes: Uint8Array; stride: number };

// VarLane is a varbytes lane: every row's content back to back in `blob`, and `ends`, where row i is
// blob.subarray(ends[i - 1], ends[i]) with ends[-1] read as 0 — text and bpchar as UTF-8, a bytea's
// bytes, json and jsonpath as text, a varbytes host type's body.
export type VarLane = { blob: Uint8Array; ends: Uint32Array };

// Lane is one argument of a HostLaneKernel: the argument's values for every row of the call, as a
// typed column. Its form follows the layout class of the argument's declared type, built-in or host
// alike:
//
//   - bool (boolean, a bool host type): a Uint8Array of 0 / 1.
//   - int16, int32, int64: an Int16Array, Int32Array or BigInt64Array, holding each value as its class
//     carries it — an integer, a date's days since 1970-01-01, a timestamp's or timestamptz's
//     microseconds since 1970-01-01 00:00:00, a time's microseconds since midnight, an integer host
//     type's value.
//   - float32 (real), float64 (double precision): a Float32Array or Float64Array.
//   - bytes(n): a FixedLane.
//   - varbytes: a VarLane.
//
// The interval, decimal and jsonb classes have no lane form. A lane is valid only during the call:
// the engine reuses its storage, so the kernel must neither keep nor modify it. A non-strict
// function's NULL rows are marked in the NULL masks handed beside the lanes (HostLaneKernel).
export type Lane =
  | Uint8Array
  | Int16Array
  | Int32Array
  | BigInt64Array
  | Float32Array
  | Float64Array
  | FixedLane
  | VarLane;

// LaneOut is the output of a HostLaneKernel: room for one result per row, in the layout class of the
// declared result type. A fixed-width class is a typed array of length n (the Lane forms above: a
// Uint8Array of 0 / 1 for bool), zeroed, that the kernel fills by index; bytes(n) is a FixedLane whose
// `bytes` holds n * stride zeroed bytes. varbytes is an array of length n, every element empty, whose
// element i the kernel sets to row i's content; the engine copies it after the call, so it may share
// storage with an argument lane. A LaneOut is valid only during the call.
export type LaneOut =
  | Uint8Array
  | Int16Array
  | Int32Array
  | BigInt64Array
  | Float32Array
  | Float64Array
  | FixedLane
  | Uint8Array[];

// HostLaneKernel computes a host function's results for a batch of rows in one call, as a batch kernel
// does, over typed columns instead of Values. `ctx` is the call's context, one for the whole batch
// (HostContext). `args` holds one Lane per declared argument, each with the same row count n ≥ 1. A
// strict function's lanes hold no NULL: a row with a NULL argument gets a NULL result without being
// sent. A function with no arguments is always given exactly one row.
//
// `nulls` holds one NULL mask per argument: null when no row of that lane is NULL, which is always so
// for a strict function. For a function declared `strict: false` with a NULL argument in the batch,
// the mask is a Uint8Array of one element per row, 1 for a NULL row, and the row's lane value is its
// class's zero: 0, false, 0.0, n zero bytes for bytes(n), and an empty string for varbytes. A lane
// kernel cannot return NULL.
//
// The kernel writes row i's result into element i of `out` and returns. To fail at row i it throws
// `new HostLaneError(i, cause)`: the results of the rows before i stand and the statement fails with
// `cause` at the same row a one-row-at-a-time call would. Any other throw, or a HostLaneError whose
// row is outside [0, n), fails at the first row of the batch (the latter with SQLSTATE 22000). Result
// i must depend only on row i's arguments. `ctx`, `args`, `out` and `nulls` are valid only during the
// call: the engine reuses their storage, so the kernel must not keep them.
export type HostLaneKernel = (
  ctx: HostContext,
  args: Lane[],
  out: LaneOut,
  nulls: readonly (Uint8Array | null)[],
) => void;

// HostLaneError is how a HostLaneKernel fails at a row: the rows before `row` stand, and the statement
// fails at row `row` with `cause` (an EngineError is raised as is), exactly as if a one-row call had
// failed there.
export class HostLaneError extends Error {
  // The index of the failing row, in [0, n).
  readonly row: number;

  constructor(row: number, cause: unknown) {
    super(
      cause === undefined
        ? `host lane kernel failed at row ${row}`
        : `row ${row}: ${cause instanceof Error ? cause.message : String(cause)}`,
      { cause },
    );
    this.name = "HostLaneError";
    this.row = row;
  }
}

// LaneForm is the lane form of one declared type of a lane kernel: its layout class and, for bytes(n),
// the stride n.
export type LaneForm = { cls: LayoutClass; stride: number };

// laneFormOf is the lane form of a declared type; null for a class with none (interval, decimal,
// jsonb).
export function laneFormOf(t: HostSig): LaneForm | null {
  let cls: LayoutClass;
  let stride: number;
  if (sigIsHost(t)) {
    cls = t.cls;
    stride = t.width;
  } else {
    const row = scalarLayout(t);
    if (row === undefined) return null;
    cls = row.class;
    stride = row.param;
  }
  switch (cls) {
    case "interval":
    case "decimal":
    case "jsonb":
      return null;
    case "bytes":
      return { cls, stride };
    default:
      return { cls, stride: 0 };
  }
}

// resolveLaneForms fixes a lane kernel's argument and result forms at registration: a type with no
// lane form is 22023.
export function resolveLaneForms(
  name: string,
  argTypes: readonly HostSig[],
  result: HostSig,
): { args: LaneForm[]; result: LaneForm } {
  const refuse = (t: HostSig): EngineError =>
    engineError(
      "invalid_parameter_value",
      `host function ${name}: a lane kernel cannot take type ${sigName(t)}`,
    );
  const args: LaneForm[] = [];
  for (const t of argTypes) {
    const form = laneFormOf(t);
    if (form === null) throw refuse(t);
    args.push(form);
  }
  const res = laneFormOf(result);
  if (res === null) throw refuse(result);
  return { args, result: res };
}

// Zero-length typed arrays every LaneBuffer starts from (never written: a lane has n ≥ 1 rows).
const EMPTY_U8 = new Uint8Array(0);
const EMPTY_I16 = new Int16Array(0);
const EMPTY_I32 = new Int32Array(0);
const EMPTY_I64 = new BigInt64Array(0);
const EMPTY_F32 = new Float32Array(0);
const EMPTY_F64 = new Float64Array(0);
const EMPTY_U32 = new Uint32Array(0);

// sized is `a` as a view of exactly n elements, reusing its storage when it is large enough (a has
// exactly n elements most calls — the same chunk size, or the one row of a lone call — and is then
// handed over as is), else a new array of n elements made by `make`. The caller keeps the larger of
// the two as its storage.
function sized<T extends { length: number; subarray(start: number, end: number): T }>(
  a: T,
  n: number,
  make: (n: number) => T,
): T {
  if (a.length === n) return a;
  if (a.length > n) return a.subarray(0, n);
  return make(n);
}

// LaneBuffer is one lane's reusable storage: a lane kernel's argument or output slot always has the
// same form, so only the fields of that form's class are ever grown.
class LaneBuffer {
  u8: Uint8Array = EMPTY_U8;
  i16: Int16Array = EMPTY_I16;
  i32: Int32Array = EMPTY_I32;
  i64: BigInt64Array = EMPTY_I64;
  f32: Float32Array = EMPTY_F32;
  f64: Float64Array = EMPTY_F64;
  ends: Uint32Array = EMPTY_U32;
  // The lane objects handed to the kernel, reused.
  readonly fixed: FixedLane = { bytes: EMPTY_U8, stride: 0 };
  readonly var: VarLane = { blob: EMPTY_U8, ends: EMPTY_U32 };
  readonly vars: Uint8Array[] = [];
  // A non-strict function's NULL mask storage for this lane (HostLaneKernel's nulls).
  mask: Uint8Array = EMPTY_U8;

  maskOf(n: number): Uint8Array {
    const v = sized(this.mask, n, (k) => new Uint8Array(k));
    if (v.length > this.mask.length) this.mask = v;
    return v.fill(0);
  }

  // u8Of is a Uint8Array view of n bytes over the buffer, grown (doubling) when it is too small.
  u8Of(n: number): Uint8Array {
    if (this.u8.length < n) this.u8 = new Uint8Array(Math.max(n, this.u8.length * 2));
    return this.u8.length === n ? this.u8 : this.u8.subarray(0, n);
  }

  // u8Exact is the u8 buffer as a view of exactly n elements (sized).
  u8Exact(n: number): Uint8Array {
    const v = sized(this.u8, n, (k) => new Uint8Array(k));
    if (v.length > this.u8.length) this.u8 = v;
    return v;
  }

  i16Of(n: number): Int16Array {
    const v = sized(this.i16, n, (k) => new Int16Array(k));
    if (v.length > this.i16.length) this.i16 = v;
    return v;
  }

  i32Of(n: number): Int32Array {
    const v = sized(this.i32, n, (k) => new Int32Array(k));
    if (v.length > this.i32.length) this.i32 = v;
    return v;
  }

  i64Of(n: number): BigInt64Array {
    const v = sized(this.i64, n, (k) => new BigInt64Array(k));
    if (v.length > this.i64.length) this.i64 = v;
    return v;
  }

  f32Of(n: number): Float32Array {
    const v = sized(this.f32, n, (k) => new Float32Array(k));
    if (v.length > this.f32.length) this.f32 = v;
    return v;
  }

  f64Of(n: number): Float64Array {
    const v = sized(this.f64, n, (k) => new Float64Array(k));
    if (v.length > this.f64.length) this.f64 = v;
    return v;
  }

  endsOf(n: number): Uint32Array {
    const v = sized(this.ends, n, (k) => new Uint32Array(k));
    if (v.length > this.ends.length) this.ends = v;
    return v;
  }

  // An earlier call might have replaced a lane or one of its fields.
  // Always take the destination from the engine's own backing buffers.
  copyOf(src: Lane): Lane {
    if ("bytes" in src) {
      this.fixed.stride = src.stride;
      this.fixed.bytes = this.u8Of(src.bytes.length);
      this.fixed.bytes.set(src.bytes);
      return this.fixed;
    }
    if ("blob" in src) {
      this.var.blob = this.u8Of(src.blob.length);
      this.var.blob.set(src.blob);
      this.var.ends = this.endsOf(src.ends.length);
      this.var.ends.set(src.ends);
      return this.var;
    }
    if (src instanceof BigInt64Array) {
      const dst = this.i64Of(src.length);
      dst.set(src);
      return dst;
    }
    const n = src.length;
    const dst =
      src instanceof Int32Array
        ? this.i32Of(n)
        : src instanceof Float64Array
          ? this.f64Of(n)
          : src instanceof Float32Array
            ? this.f32Of(n)
            : src instanceof Int16Array
              ? this.i16Of(n)
              : this.u8Of(n);
    dst.set(src);
    return dst;
  }

  // reserve grows the byte buffer to at least n bytes, keeping its first `keep` bytes.
  reserve(n: number, keep: number): void {
    if (this.u8.length >= n) return;
    const grown = new Uint8Array(Math.max(n, this.u8.length * 2, 64));
    grown.set(this.u8.subarray(0, keep));
    this.u8 = grown;
  }
}

// The integer a value of an integer class carries: an integer, a date's day count, a timestamp's,
// timestamptz's or time's microseconds, an integer host value.
function laneInt(v: Value): bigint {
  switch (v.kind) {
    case "int":
      return v.int;
    case "date":
      return v.days;
    case "timestamp":
    case "timestamptz":
    case "time":
      return v.micros;
    case "host":
      return v.int ?? 0n;
    default:
      return 0n;
  }
}

// The boolean a bool-class value carries: a boolean's, a bool-class host value's.
function laneBool(v: Value): boolean {
  switch (v.kind) {
    case "bool":
      return v.value;
    case "host":
      return v.bool === true;
    default:
      return false;
  }
}

// The number a float-class value carries; 0 for a NULL.
function laneFloat(v: Value): number {
  if (v.kind === "f32" || v.kind === "f64") return v.value;
  // A float-class host value's lane is its carried float (a float32 class's binary32 value,
  // builtin-registration.md §7 step 6c item 6d).
  if (v.kind === "host" && v.carried !== undefined) {
    const c = v.carried;
    if (c.kind === "f32" || c.kind === "f64") return c.value;
  }
  return 0;
}

// The bytes a bytes(n) or varbytes value carries that are not a string: a bytea's, a uuid's, a host
// value's body. null for a string value (text, bpchar, json, jsonpath).
function laneBytes(v: Value): Uint8Array | null {
  switch (v.kind) {
    case "uuid":
      return v.bytes;
    case "host":
      return v.body ?? EMPTY_U8;
    default:
      return null;
  }
}

// The string a string value of the varbytes class carries.
function laneString(v: Value): string {
  switch (v.kind) {
    case "text":
    case "bpchar":
    case "json":
    case "jsonpath":
      return v.text;
    default:
      return "";
  }
}

// writeUtf8 writes s as UTF-8 into buf from pos (which has room for 3 bytes per UTF-16 unit), a lone
// surrogate as U+FFFD as TextEncoder does, and returns the end.
function writeUtf8(s: string, buf: Uint8Array, pos: number): number {
  for (let i = 0; i < s.length; i++) {
    let c = s.charCodeAt(i);
    if (c < 0x80) {
      buf[pos++] = c;
      continue;
    }
    if (c < 0x800) {
      buf[pos++] = 0xc0 | (c >> 6);
      buf[pos++] = 0x80 | (c & 0x3f);
      continue;
    }
    if (c >= 0xd800 && c <= 0xdfff) {
      const d = i + 1 < s.length ? s.charCodeAt(i + 1) : 0;
      if (c <= 0xdbff && d >= 0xdc00 && d <= 0xdfff) {
        const cp = 0x10000 + ((c - 0xd800) << 10) + (d - 0xdc00);
        buf[pos++] = 0xf0 | (cp >> 18);
        buf[pos++] = 0x80 | ((cp >> 12) & 0x3f);
        buf[pos++] = 0x80 | ((cp >> 6) & 0x3f);
        buf[pos++] = 0x80 | (cp & 0x3f);
        i++;
        continue;
      }
      c = 0xfffd;
    }
    buf[pos++] = 0xe0 | (c >> 12);
    buf[pos++] = 0x80 | ((c >> 6) & 0x3f);
    buf[pos++] = 0x80 | (c & 0x3f);
  }
  return pos;
}

function inputAt(col: Value[] | Value, i: number): Value {
  return Array.isArray(col) ? col[i]! : col;
}

// fillLane sets buffer b's lane of form `form` to column col (or one repeated value,
// each as its class carries it) and returns it. A NULL (a non-strict function's argument) takes its
// class's zero.
function fillLane(b: LaneBuffer, form: LaneForm, col: Value[] | Value, n: number): Lane {
  switch (form.cls) {
    case "bool": {
      const l = b.u8Exact(n);
      for (let i = 0; i < n; i++) l[i] = laneBool(inputAt(col, i)) ? 1 : 0;
      return l;
    }
    case "int16": {
      const l = b.i16Of(n);
      for (let i = 0; i < n; i++) l[i] = Number(laneInt(inputAt(col, i)));
      return l;
    }
    case "int32": {
      const l = b.i32Of(n);
      for (let i = 0; i < n; i++) l[i] = Number(laneInt(inputAt(col, i)));
      return l;
    }
    case "int64": {
      const l = b.i64Of(n);
      for (let i = 0; i < n; i++) l[i] = laneInt(inputAt(col, i));
      return l;
    }
    case "float32": {
      const l = b.f32Of(n);
      for (let i = 0; i < n; i++) l[i] = laneFloat(inputAt(col, i));
      return l;
    }
    case "float64": {
      const l = b.f64Of(n);
      for (let i = 0; i < n; i++) l[i] = laneFloat(inputAt(col, i));
      return l;
    }
    case "bytes": {
      const s = form.stride;
      const bytes = b.u8Of(n * s);
      for (let i = 0; i < n; i++) {
        const v = inputAt(col, i);
        if (v.kind === "null") bytes.fill(0, i * s, (i + 1) * s);
        else bytes.set((laneBytes(v) ?? EMPTY_U8).subarray(0, s), i * s);
      }
      b.fixed.bytes = bytes;
      b.fixed.stride = s;
      return b.fixed;
    }
    default: {
      // varbytes
      const ends = b.endsOf(n);
      let pos = 0;
      for (let i = 0; i < n; i++) {
        const v = inputAt(col, i);
        const body = laneBytes(v);
        if (body !== null) {
          b.reserve(pos + body.length, pos);
          b.u8.set(body, pos);
          pos += body.length;
        } else {
          const s = laneString(v);
          b.reserve(pos + 3 * s.length, pos);
          pos = writeUtf8(s, b.u8, pos);
        }
        ends[i] = pos;
      }
      b.var.blob = b.u8.subarray(0, pos);
      b.var.ends = ends;
      return b.var;
    }
  }
}

// prepareOut makes buffer b the output lane of n rows of form: the class's typed array of n zeroed
// elements (n strides for bytes(n)), or n empty byte strings for varbytes.
function prepareOut(b: LaneBuffer, form: LaneForm, n: number): LaneOut {
  switch (form.cls) {
    case "bool":
      return b.u8Exact(n).fill(0);
    case "int16":
      return b.i16Of(n).fill(0);
    case "int32":
      return b.i32Of(n).fill(0);
    case "int64":
      return b.i64Of(n).fill(0n);
    case "float32":
      return b.f32Of(n).fill(0);
    case "float64":
      return b.f64Of(n).fill(0);
    case "bytes":
      b.fixed.bytes = b.u8Of(n * form.stride).fill(0);
      b.fixed.stride = form.stride;
      return b.fixed;
    default: {
      const vars = b.vars;
      vars.length = n;
      vars.fill(EMPTY_U8);
      return vars;
    }
  }
}

// One strict source shared by several distinct tuples. Keep values at
// their original offsets: two kernels may compact different survivors
// to exactly the same length. Neither scratch array is exposed to a host.
type SharedClass = "float32" | "float64" | "int16" | "int32" | "int64";

export class PackedInput {
  readonly key: string;
  readonly column: number;
  readonly cls: SharedClass;
  readonly rows: Uint16Array;
  readonly values: Float64Array;
  readonly wide?: bigint[];
  count = 0;
  private pass = -1;
  private size = 0;

  static supports(c: LayoutClass): c is SharedClass {
    return c === "float32" || c === "float64" || c === "int16" || c === "int32" || c === "int64";
  }

  constructor(key: string, column: number, cls: SharedClass, capacity: number) {
    this.key = key;
    this.column = column;
    this.cls = cls;
    this.rows = new Uint16Array(capacity);
    this.values = cls === "int64" ? EMPTY_F64 : new Float64Array(capacity);
    if (cls === "int64") this.wide = new Array<bigint>(capacity);
  }

  // Each prefetch pass fixes the leaf, selection and start. Budgets
  // can still shorten a single site's range.
  ready(pass: number, size: number) {
    return pass === this.pass && this.size === size;
  }

  load(pass: number, p: PackedLeaf, start: number, size: number, selected?: FoldSelection) {
    // A shorter or longer attempt can overwrite the previous prefix
    // before it declines. Publish only a completely decoded range.
    this.pass = -1;
    this.count = 0;
    const t = p.colTypes[this.column];
    if (
      t?.kind !== "scalar" ||
      t.fixedDec ||
      t.host?.storedValid ||
      size > this.rows.length ||
      scalarLayout(t.scalar)?.class !== this.cls
    )
      return false;
    const base = selected ? start - selected.first : 0;
    let n = 0;
    if (this.cls === "float32" || this.cls === "float64") {
      const read = p.bindFloatSlot(this.column, this.cls === "float32" ? "f32" : "f64");
      if (!read) return false;
      for (let i = 0; i < size; i++) {
        if (selected && !selected.keep[base + i]) continue;
        const x = read(start + i);
        if (x === null) continue;
        this.values[i] = x;
        this.rows[n++] = i;
      }
    } else {
      const read = p.bindNumSlot(this.column);
      if (!read) return false;
      const wide = this.wide;
      for (let i = 0; i < size; i++) {
        if (selected && !selected.keep[base + i]) continue;
        const x = read(start + i);
        if (x === Infinity) continue;
        // Convert a safe i64 to bigint once. Leave a wider slot to
        // packedColumn's exact byte reader at each call's survivors.
        if (Number.isNaN(x)) return false;
        if (wide) wide[i] = BigInt(x);
        else this.values[i] = x;
        this.rows[n++] = i;
      }
    }
    this.count = n;
    this.pass = pass;
    this.size = size;
    return true;
  }
}

// Read the column's actual storage class into the declared lane. Always
// write our own buffer, even when the page already holds contiguous bytes.
// A deferred body or an unsupported codec declines the whole window before
// the call. The Value reader handles that window, including read errors.
function packedColumn(
  b: LaneBuffer,
  form: LaneForm,
  p: PackedLeaf,
  c: number,
  start: number,
  member: number[],
  n: number,
  sp: Span,
  positions?: Uint16Array,
  common?: PackedInput,
): Lane | null {
  const t = p.colTypes[c];
  if (t?.kind !== "scalar" || t.fixedDec || t.host?.storedValid) return null;
  const cls = scalarLayout(t.scalar)?.class;
  switch (form.cls) {
    case "int16":
    case "int32":
    case "int64": {
      if (!classInteger(t.scalar)) return null;
      const lane =
        form.cls === "int64" ? b.i64Of(n) : form.cls === "int32" ? b.i32Of(n) : b.i16Of(n);
      if (classBodyWidth(t.scalar) > lane.BYTES_PER_ELEMENT) return null;
      if (positions && common?.column === c && common.cls === form.cls) {
        const values = common.wide ?? common.values;
        for (let i = 0; i < n; i++) lane[i] = values[positions[i]!]!;
        return lane;
      }
      const read = p.bindNumSlot(c);
      if (positions && read && form.cls !== "int64") {
        // A present narrow slot is always exact in a number.
        for (let i = 0; i < n; i++) lane[i] = read(start + positions[i]!);
        return lane;
      }
      for (let k = 0; k < member.length; k++) {
        const i = member[k]!;
        if (i < 0) continue;
        const v = read ? read(start + k) : p.numSlot(start + k, c);
        if (Number.isNaN(v)) {
          // The safe-number reader declines a wide int64. Read all bits
          // from its reconstructed slot, including on an elided key.
          if (cls !== "int64" || !p.span(start + k, c, sp) || sp.end - sp.start !== 8) return null;
          lane[i] = decodeIntAt(t.scalar, sp.buf, sp.start);
        } else {
          const x = v === Infinity ? 0 : v;
          lane[i] = form.cls === "int64" ? BigInt(x) : x;
        }
      }
      return lane;
    }
    case "float32":
    case "float64": {
      if (cls !== "float32" && cls !== form.cls) return null;
      const lane = form.cls === "float32" ? b.f32Of(n) : b.f64Of(n);
      if (positions && common?.column === c && common.cls === form.cls) {
        const values = common.values;
        for (let i = 0; i < n; i++) lane[i] = values[positions[i]!]!;
        return lane;
      }
      const read = p.bindFloatSlot(c, cls === "float32" ? "f32" : "f64", !!positions);
      if (!read) return null;
      if (positions) {
        for (let i = 0; i < n; i++) lane[i] = read(start + positions[i]!)!;
        return lane;
      }
      for (let k = 0; k < member.length; k++) {
        const i = member[k]!;
        if (i >= 0) lane[i] = read(start + k) ?? 0;
      }
      return lane;
    }
    case "bool":
    case "bytes": {
      if (cls !== form.cls || (cls === "bytes" && t.hostWidth !== form.stride)) return null;
      const stride = cls === "bytes" ? form.stride : 1;
      const lane = b.u8Of(n * stride);
      for (let k = 0; k < member.length; k++) {
        const i = member[k]!;
        if (i < 0) continue;
        if (!p.span(start + k, c, sp)) lane.fill(0, i * stride, (i + 1) * stride);
        else if (sp.end - sp.start !== stride) return null;
        else if (cls === "bool") {
          const bit = sp.buf[sp.start]!;
          if (bit > 1) return null;
          lane[i] = bit;
        } else lane.set(sp.buf.subarray(sp.start, sp.end), i * stride);
      }
      if (cls === "bool") return lane;
      b.fixed.bytes = lane;
      b.fixed.stride = stride;
      return b.fixed;
    }
    case "varbytes": {
      if (cls !== "varbytes" || t.host?.stringInput) return null;
      const text = isTextLike(t.scalar);
      const ends = b.endsOf(n);
      let pos = 0;
      for (let k = 0; k < member.length; k++) {
        const i = member[k]!;
        if (i < 0) continue;
        if (p.span(start + k, c, sp)) {
          const { buf, start: lo, end } = sp;
          if (lo >= end || buf[lo] !== TAG_INLINE_BARE) return null;
          if (text && utf8CodePoints(buf, lo + 1, end) < 0) return null;
          b.reserve(pos + end - lo - 1, pos);
          b.u8.set(buf.subarray(lo + 1, end), pos);
          pos += end - lo - 1;
        }
        ends[i] = pos;
      }
      b.var.blob = b.u8.subarray(0, pos);
      b.var.ends = ends;
      return b.var;
    }
    default:
      return null;
  }
}

// HostLaneScratch is a lane kernel's reusable argument and output lanes, kept beside the Value frames
// a batch reuses (the prefetch slot, the value run, the batch-of-one call frame), so a call allocates
// only what a larger batch or a varbytes result needs (§4.2.1 "The call path's floor"). Its buffers
// are made on first use, so the scratch of a function with another kernel shape stays empty.
export class HostLaneScratch {
  // A numeric fold can borrow this slot's typed output until the next
  // window. A partial failure publishes only the successfully filled prefix.
  numeric?: { values?: Exclude<LaneOut, FixedLane | Uint8Array[]>; answered: number };
  private readonly argBufs: LaneBuffer[] = [];
  private missing?: Uint8Array;
  private positions?: Uint16Array;
  readonly args: Lane[] = [];
  private outBuf: LaneBuffer | null = null;
  // Each argument lane's NULL mask, as the last lanes() call filled them: null for a lane with no
  // NULL row (HostLaneKernel's nulls).
  readonly nulls: (Uint8Array | null)[] = [];

  // Called only before the source is handed to a kernel. The recipient
  // has its own writable lanes and masks, including variable byte bodies.
  copyPacked(source: HostLaneScratch): void {
    const n = source.args.length;
    this.args.length = this.nulls.length = n;
    for (let j = 0; j < n; j++) {
      this.argBufs[j] ??= new LaneBuffer();
      const b = this.argBufs[j];
      this.args[j] = b.copyOf(source.args[j]!);
      const mask = source.nulls[j];
      if (mask) {
        const dst = b.maskOf(mask.length);
        dst.set(mask);
        this.nulls[j] = dst;
      } else this.nulls[j] = null;
    }
  }

  // lanes fills the argument lanes from args (column-major, n ≥ 1 rows, already coerced), and nulls
  // with their NULL masks.
  lanes(forms: readonly LaneForm[], args: Value[][]): Lane[] {
    const lanes = this.args;
    lanes.length = args.length;
    const nulls = this.nulls;
    nulls.length = args.length;
    for (let j = 0; j < args.length; j++) {
      let b = this.argBufs[j];
      if (b === undefined) {
        b = new LaneBuffer();
        this.argBufs[j] = b;
      }
      const col = args[j]!;
      lanes[j] = fillLane(b, forms[j]!, col, col.length);
      nulls[j] = nullMask(b, col);
    }
    return lanes;
  }

  // One map compacts all strict arguments in scan order. A non-strict
  // kernel keeps every position with separate masks and zero payloads.
  packed(
    forms: readonly LaneForm[],
    sources: (number | Value)[],
    p: PackedLeaf,
    start: number,
    member: number[],
    strict: boolean,
    selected?: FoldSelection,
    common?: PackedInput,
    pass = 0,
  ): number | null {
    if (forms.length !== sources.length) return null;
    // Combine strict arguments once. A missing input at any position
    // suppresses that call. The original row offset selects the bit
    // even when the window begins in the middle of a bitmap byte.
    let missing: Uint8Array | undefined;
    const offset = start & 7;
    if (strict) {
      if (
        common &&
        !common.ready(pass, member.length) &&
        !common.load(pass, p, start, member.length, selected)
      )
        common = undefined;
      const bytes = Math.ceil((offset + member.length) / 8);
      if (!this.missing || this.missing.length < bytes) this.missing = new Uint8Array(bytes);
      missing = this.missing.fill(0, 0, bytes);
      for (const src of sources) {
        if (typeof src === "number") {
          if (src === common?.column) continue;
          if (p.mergeFixedNulls(src, start, start + member.length, missing)) continue;
        } else if (src.kind !== "null") continue;
        missing = undefined;
        break;
      }
    }
    let n = 0;
    let positions: Uint16Array | undefined;
    if (common && missing) {
      this.positions ??= new Uint16Array(common.rows.length);
      positions = this.positions;
      member.fill(-1);
      for (let j = 0; j < common.count; j++) {
        const k = common.rows[j]!;
        const bit = offset + k;
        if (missing[bit >> 3]! & (0x80 >> (bit & 7))) continue;
        positions[n] = k;
        member[k] = n++;
      }
    } else
      for (let k = 0; k < member.length; k++) {
        member[k] = -1;
        if (selected && !selected.keep[start + k - selected.first]) continue;
        let skip = false;
        if (missing) {
          const bit = offset + k;
          skip = (missing[bit >> 3]! & (0x80 >> (bit & 7))) !== 0;
        } else if (strict) {
          for (const src of sources) {
            if (typeof src === "number" ? p.isNull(start + k, src) : src.kind === "null") {
              skip = true;
              break;
            }
          }
        }
        if (!skip) member[k] = n++;
      }
    if (!n) return 0;
    const sp = { buf: p.payload, start: 0, end: 0 };
    this.args.length = this.nulls.length = sources.length;
    for (let j = 0; j < sources.length; j++) {
      const src = sources[j]!;
      this.argBufs[j] ??= new LaneBuffer();
      const b = this.argBufs[j];
      const form = forms[j]!;
      let mask: Uint8Array | null = null;
      if (typeof src === "number") {
        const lane = packedColumn(b, form, p, src, start, member, n, sp, positions, common);
        if (!lane) return null;
        this.args[j] = lane;
        if (!strict) {
          for (let k = 0; k < member.length; k++) {
            const i = member[k]!;
            if (i < 0 || !p.isNull(start + k, src)) continue;
            mask ??= b.maskOf(n);
            mask[i] = 1;
          }
        }
      } else {
        this.args[j] = fillLane(b, form, src, n);
        if (src.kind === "null") mask = b.maskOf(n).fill(1);
      }
      this.nulls[j] = mask;
    }
    return n;
  }

  // Never loan a producer's buffer to a host kernel. Gather selected
  // arguments into its private typed lanes and retain the inverse map.
  projected(
    forms: readonly LaneForm[],
    sources: (number | Value)[],
    input: ProjectedColumns,
    member: number[],
    strict: boolean,
    selected?: FoldSelection,
  ): number {
    let n = 0;
    position: for (let k = 0; k < member.length; k++) {
      member[k] = -1;
      if (selected && !selected.keep[k]) continue;
      if (strict) {
        for (const src of sources) {
          if (typeof src === "number" ? input.read(src, k) === null : src.kind === "null")
            continue position;
        }
      }
      member[k] = n++;
    }
    if (!n) return 0;
    this.args.length = this.nulls.length = sources.length;
    for (const [j, src] of sources.entries()) {
      this.argBufs[j] ??= new LaneBuffer();
      const b = this.argBufs[j];
      const form = forms[j]!;
      let mask: Uint8Array | null = null;
      if (typeof src === "number") {
        const wide = form.cls === "int64";
        const lane = wide
          ? b.i64Of(n)
          : form.cls === "int32"
            ? b.i32Of(n)
            : form.cls === "float32"
              ? b.f32Of(n)
              : form.cls === "float64"
                ? b.f64Of(n)
                : b.i16Of(n);
        for (let k = 0; k < member.length; k++) {
          const i = member[k]!;
          if (i < 0) continue;
          const x = input.read(src, k);
          if (x === null) {
            mask ??= b.maskOf(n);
            mask[i] = 1;
          }
          lane[i] = wide ? BigInt(x ?? 0) : Number(x);
        }
        this.args[j] = lane;
      } else {
        this.args[j] = fillLane(b, form, src, n);
        if (src.kind === "null") mask = b.maskOf(n).fill(1);
      }
      this.nulls[j] = mask;
    }
    return n;
  }

  // Only varbytes lanes carry payload (memory.md §3). Measure before
  // entering host code. A NULL or empty body has equal adjacent offsets.
  sizeCharges(forms: readonly LaneForm[], perByte: bigint, n: number, sizes: bigint[]): void {
    for (let i = 0; i < n; i++) {
      let bytes = 0;
      for (let j = 0; j < forms.length; j++) {
        if (forms[j]!.cls !== "varbytes") continue;
        const { ends } = this.args[j] as VarLane;
        bytes += ends[i]! - (i === 0 ? 0 : ends[i - 1]!);
      }
      sizes.push(payloadCharge(perByte, bytes));
    }
  }

  // out is the output lane of n rows of form.
  out(form: LaneForm, n: number): LaneOut {
    if (this.outBuf === null) this.outBuf = new LaneBuffer();
    return prepareOut(this.outBuf, form, n);
  }
}

// nullMask is column col's NULL mask in buffer b's mask storage — 1 at each NULL row — or null when no
// row is NULL.
function nullMask(b: LaneBuffer, col: Value[]): Uint8Array | null {
  let mask: Uint8Array | null = null;
  const n = col.length;
  for (let i = 0; i < n; i++) {
    if (col[i]!.kind !== "null") continue;
    if (mask === null) {
      mask = b.maskOf(n);
    }
    mask[i] = 1;
  }
  return mask;
}

// laneOutHolds reports whether a varbytes output still holds `rows` rows — false only when a kernel
// shortened the array it was handed. A typed array cannot be shortened.
export function laneOutHolds(form: LaneForm, out: LaneOut, rows: number): boolean {
  return form.cls !== "varbytes" || (out as Uint8Array[]).length >= rows;
}

// laneResultValue is output row i as a Value of the declared result type `result`: the lane's typing
// fixes the class, so the value is built straight in the result type's form — a host value bound to
// the declared entry, which the replay's checkHostResult then accepts as a batch kernel's bound value.
// A bytes(n) or varbytes body is copied, since the output storage is reused. A text-family result
// (text, bpchar, json, jsonpath) is UTF-8 checked as convert_from checks its input (extensibility.md
// §4.2.1 "The output"): an invalid sequence or a NUL byte throws 22021, which the caller raises at
// row i. null when a varbytes element is not a Uint8Array (the caller's 22000).
export function laneResultValue(
  form: LaneForm,
  result: HostSig,
  out: LaneOut,
  i: number,
): Value | null {
  const host: HostTypeEntry | null = sigIsHost(result) ? result : null;
  let n: bigint;
  switch (form.cls) {
    case "bool": {
      const b = (out as Uint8Array)[i] !== 0;
      return host !== null ? hostBoolValueOf(host, b) : boolValue(b);
    }
    case "int16":
      n = BigInt((out as Int16Array)[i]!);
      break;
    case "int32":
      n = BigInt((out as Int32Array)[i]!);
      break;
    case "int64":
      n = (out as BigInt64Array)[i]!;
      break;
    case "float32": {
      const f = (out as Float32Array)[i]!;
      // A float-class host result carries its type (builtin-registration.md §7 step 6c item 6d).
      return host !== null ? hostClassValueOf(host, { kind: "f32", value: f }) : float32Value(f);
    }
    case "float64": {
      const f = (out as Float64Array)[i]!;
      return host !== null ? hostClassValueOf(host, { kind: "f64", value: f }) : float64Value(f);
    }
    case "bytes": {
      const s = form.stride;
      const body = (out as FixedLane).bytes.slice(i * s, (i + 1) * s);
      // A bytes(n) result is a host type's, uuid's (no scalar member, builtin-registration.md §3.6
      // item 5) among them.
      return hostValueOf(host!, body);
    }
    default: {
      const v = (out as Uint8Array[])[i];
      if (!(v instanceof Uint8Array)) return null;
      if (host !== null && !host.inline) return hostValueOf(host, v.slice());
      // A string-valued built-in's body is its inline value of its codec's kind (json has no scalar
      // member, builtin-registration.md §3.6 item 5).
      switch (host !== null ? host.valueKind : result) {
        case "bpchar":
          return bpcharValue(decodeUtf8Text(v));
        case "json":
          return jsonValue(decodeUtf8Text(v));
        case "jsonpath":
          return jsonPathValue(decodeUtf8Text(v));
        default:
          return textValue(decodeUtf8Text(v));
      }
    }
  }
  // An integer class.
  // A host type's, or an integer-class built-in's with no scalar member (date's, time's inline value).
  if (host !== null) return intEntryValue(host, n);
  return intValue(n);
}
