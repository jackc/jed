// jed's test extension for host layout classes (spec/design/host-types.md §11.1): one host type of
// each class a host may claim besides varbytes — ord16, ord32 and ord64 (the integer classes) and
// hex3, hex8 and hex16 (bytes(n)) — two varbytes types of the other kinds (icase, a custom key;
// opaque, not comparable, §2.3), label, a varbytes type of the string category with an implicit cast
// to text (§2.4, §5.2, §5.3), and types with modifiers (§2.5) — bounded and widths (varbytes, a
// length) and step64 (int64, a step), flag (the bool class), and tag and scaled, whose class
// follows their typmod (layout-classes.md §13.7 7i) — with a few functions, casts and an operator,
// so the corpus can exercise every class's bytes, keys and plans, a host type's unification with a
// built-in one, and typmods — three functions over the json types, so a preloaded type is a host
// function's parameter (host-types.md §2.2) — six functions with lane kernels (extensibility.md
// §4.2.1 "Lane kernels"), one or more per lane form — six aggregates (extensibility.md §4.2.3)
// covering the folding rules — and lower(icase), mod(ord64, ord64) and twice(text): overloads of
// names dedicated resolvers own and a collatable host result (builtin-registration.md §3.8, §3.3
// item 8) — declared planner facts on ord_value and flag_value (builtin-registration.md §3.3
// item 1) — nine functions over the kernel context, non-strict registration and size-scaled
// cost (builtin-registration.md §3.2 items 1–2, §3.1 item 3; extensibility.md §4.2.4) — fourteen
// functions naming engine kernels instead of callbacks, four of them bound to operators
// (builtin-registration.md §3.2 item 5, D3; extensibility.md §4.2.5) — seven aggregates naming
// engine aggregate kernels (builtin-registration.md §8 item 12 (a)) — thirteen functions with
// family, polymorphic and container signatures (extensibility.md §4.2.6) — nine with call
// notation: named parameters, defaults and VARIADIC (§3.1 item 4, extensibility.md §4.2.7) — and
// five typed functions: typed kernels, a prepare hook and VARIADIC "any" (§3.2 items 3–4,
// extensibility.md §4.2.8). It has no PostgreSQL counterpart. A port of impl/go/hostext/layouts: identical inputs, outputs and
// errors.
//
//   const b = new EnvironmentBuilder();
//   registerLayouts(b);
//   const env = b.build();

import type { EnvironmentBuilder } from "../environment.ts";
import { EngineError } from "../errors.ts";
import type { HostBatchKernel, HostFunctionSpec, HostKernel, Volatility } from "../extension.ts";
import type { HostContext } from "../host_context.ts";
import { SessionKey } from "../session_binding.ts";
import type { HostColumn, HostRows, HostSetKernel } from "../host_srf.ts";
import type { HostWindow, HostWindowKernel } from "../host_window.ts";
import {
  type KernelSpec,
  kernelComposite,
  kernelDomain,
  kernelEnum,
  kernelType,
} from "../kernel_registry.ts";
import type { TypeInfo } from "../host_typeinfo.ts";
import type { HostAggregateSpec } from "../host_aggregate.ts";
import { type FixedLane, type HostLaneKernel, HostLaneError, type VarLane } from "../host_lane.ts";
import { hostBoolValue, hostIntValue, hostValue } from "../host_type.ts";
import {
  arrayValue,
  arrayValueWithShape,
  boolValue,
  byteaValue,
  float32Value,
  float64Value,
  intValue,
  nullValue,
  render,
  textValue,
  type Value,
} from "../value.ts";

// LAYOUTS_COMPONENT_ID is the component identity recorded for every type and function.
export const LAYOUTS_COMPONENT_ID = "jed.example/layouts";

const I64_MIN = -9223372036854775808n;
const I64_MAX = 9223372036854775807n;

// inputError makes the engine raise its 22P02 for the text.
function inputError(): Error {
  return new Error("invalid input");
}

// ordInput reads `#` then an optional `-` and one or more ASCII digits as an i64. The class's range
// is the engine's check.
function ordInput(text: string): bigint {
  if (!text.startsWith("#")) throw inputError();
  const rest = text.slice(1);
  const digits = rest.startsWith("-") ? rest.slice(1) : rest;
  if (digits === "") throw inputError();
  for (let i = 0; i < digits.length; i++) {
    const c = digits.charCodeAt(i);
    if (c < 0x30 || c > 0x39) throw inputError();
  }
  const n = BigInt(rest);
  if (n < I64_MIN || n > I64_MAX) throw inputError();
  return n;
}

function ordOutput(v: bigint): string {
  return `#${v}`;
}

// flagInput reads exactly `yes` or `no`.
function flagInput(text: string): boolean {
  if (text === "yes") return true;
  if (text === "no") return false;
  throw inputError();
}

function flagOutput(v: boolean): string {
  return v ? "yes" : "no";
}

// hexInput reads exactly 2n hex digits, either case.
function hexInput(n: number): (text: string) => Uint8Array {
  return (text) => {
    if (text.length !== 2 * n) throw inputError();
    const out = new Uint8Array(n);
    for (let i = 0; i < n; i++) {
      const hi = hexDigit(text.charCodeAt(2 * i));
      const lo = hexDigit(text.charCodeAt(2 * i + 1));
      if (hi < 0 || lo < 0) throw inputError();
      out[i] = (hi << 4) | lo;
    }
    return out;
  };
}

function hexDigit(c: number): number {
  if (c >= 0x30 && c <= 0x39) return c - 0x30;
  if (c >= 0x61 && c <= 0x66) return c - 0x61 + 10;
  if (c >= 0x41 && c <= 0x46) return c - 0x41 + 10;
  return -1;
}

function hexOutput(body: Uint8Array): string {
  let s = "";
  for (const b of body) s += b.toString(16).padStart(2, "0");
  return s;
}

const UTF8_ENCODER = new TextEncoder();
const UTF8_DECODER = new TextDecoder();

// textInput keeps any text as written: the body is its UTF-8.
function textInput(text: string): Uint8Array {
  return UTF8_ENCODER.encode(text);
}

function textOutput(body: Uint8Array): string {
  return UTF8_DECODER.decode(body);
}

// icaseKey is the body with ASCII A–Z lowered.
function icaseKey(body: Uint8Array): Uint8Array {
  const k = new Uint8Array(body.length);
  for (let i = 0; i < body.length; i++) {
    const c = body[i]!;
    k[i] = c >= 0x41 && c <= 0x5a ? c + 0x20 : c;
  }
  return k;
}

// oneModifier reads a typmod of exactly one modifier in lo … hi, else 22023 with msg.
function oneModifier(mods: bigint[], lo: bigint, hi: bigint, msg: string): number {
  if (mods.length !== 1 || mods[0]! < lo || mods[0]! > hi) {
    throw new EngineError("invalid_parameter_value", msg);
  }
  return Number(mods[0]!);
}

function boundedTypmodIn(mods: bigint[]): number {
  return oneModifier(mods, 1n, 1000n, "length for type bounded must be between 1 and 1000");
}

// Pack a list of signed adjustments into one character limit.
function widthsTypmodIn(mods: bigint[]): number {
  const n = mods.reduce((sum, arg) => sum + arg, 0n);
  if (n < 1n || n > 1000n || mods.some((arg) => arg < -1000n || arg > 1000n)) {
    throw new EngineError("invalid_parameter_value", "invalid type modifier for type widths");
  }
  return Number(n);
}

function rawbytesApply(body: Uint8Array, n: number, explicit: boolean): Uint8Array {
  if (body.length <= n) return body;
  if (!explicit) {
    throw new EngineError("string_data_right_truncation", `value too long for type rawbytes(${n})`);
  }
  return body.slice(0, n);
}

function shapeTypmodIn(mods: string[]): number {
  if (mods.length !== 1 && mods.length !== 2 && mods.length !== 4) {
    throw new EngineError("syntax_error", "invalid number of type modifiers for type shape");
  }
  if (
    (mods.length === 2 &&
      mods[0] === "point" &&
      (mods[1] === "-12" || mods[1] === "-9223372036854775808")) ||
    (mods.length === 1 && mods[0] === "123") ||
    (mods.length === 2 && mods[0] === "1" && mods[1] === "Case") ||
    (mods.length === 4 &&
      mods[0] === "point" &&
      mods[1] === "-12" &&
      mods[2] === "Case" &&
      mods[3] === "axis")
  ) {
    return 2;
  }
  throw new EngineError("invalid_parameter_value", "invalid type modifier for type shape");
}

function step64TypmodIn(mods: bigint[]): number {
  return oneModifier(mods, 1n, 1000000n, "step for type step64 must be between 1 and 1000000");
}

// ticksInput reads an optional `-` and one or more ASCII digits as a count of seconds; past i64 it is
// 22003.
function ticksInput(text: string): bigint {
  const digits = text.startsWith("-") ? text.slice(1) : text;
  if (digits === "") throw inputError();
  for (let i = 0; i < digits.length; i++) {
    const c = digits.charCodeAt(i);
    if (c < 0x30 || c > 0x39) throw inputError();
  }
  const n = BigInt(text);
  if (n < I64_MIN || n > I64_MAX) {
    throw new EngineError("numeric_value_out_of_range", "value out of range for type ticks");
  }
  return n;
}

function ticksOutput(v: bigint): string {
  return `${v}s`;
}

function ticksTypmodIn(mods: bigint[]): number {
  return oneModifier(mods, 1n, 86400n, "unit for type ticks must be between 1 and 86400");
}

// ticksApply cuts v toward zero to a multiple of u, which cannot overflow.
function ticksApply(v: bigint, u: number): bigint {
  return v - (v % BigInt(u));
}

// ticksTypmodInput reads a count of units of u seconds.
function ticksTypmodInput(text: string, u: number): bigint {
  const n = ticksInput(text) * BigInt(u);
  if (n < I64_MIN || n > I64_MAX) {
    throw new EngineError("numeric_value_out_of_range", "value out of range for type ticks");
  }
  return n;
}

// celsiusInput reads an optional `-`, one or more ASCII digits, an optional `.` and digits, and an
// optional `C`: a temperature in degrees Celsius. Any other text is 22P02.
function celsiusInput(text: string): number {
  const num = text.endsWith("C") ? text.slice(0, -1) : text;
  let ok = num !== "" && num !== "-";
  let dot = false;
  for (let i = 0; i < num.length; i++) {
    const c = num[i]!;
    if (c >= "0" && c <= "9") continue;
    if (c === "-" && i === 0) continue;
    if (c === "." && !dot && i > 0) {
      dot = true;
      continue;
    }
    ok = false;
  }
  if (!ok || num.endsWith(".")) {
    throw new EngineError(
      "invalid_text_representation",
      `invalid input syntax for type celsius: ${JSON.stringify(text)}`,
    );
  }
  const f = Number(num);
  if (!Number.isFinite(f)) {
    throw new EngineError("numeric_value_out_of_range", "value out of range for type celsius");
  }
  return f;
}

// celsiusOutput renders the shortest decimal that reads back as v, in positional notation, then C.
function celsiusOutput(v: number): string {
  return positionalShortest(v) + "C";
}

// positionalShortest is the shortest decimal that reads back as v, in positional notation (never an
// exponent), as Go's strconv.FormatFloat(v, 'f', -1, 64) renders it.
function positionalShortest(v: number): string {
  if (Number.isNaN(v)) return "NaN";
  if (!Number.isFinite(v)) return v > 0 ? "+Inf" : "-Inf";
  if (Object.is(v, -0)) return "-0";
  const s = Math.abs(v).toString();
  const sign = v < 0 ? "-" : "";
  const e = s.indexOf("e");
  if (e < 0) return sign + s;
  const mant = s.slice(0, e).replace(".", "");
  const exp = Number(s.slice(e + 1));
  // The mantissa d.ddd × 10^exp: its digits with the point moved exp places right.
  const point = 1 + exp;
  if (point <= 0) return sign + "0." + "0".repeat(-point) + mant;
  if (point >= mant.length) return sign + mant + "0".repeat(point - mant.length);
  return sign + mant.slice(0, point) + "." + mant.slice(point);
}

// zstampInput reads `N`, `N local`, `N coll` or `now` (zstamp's comment in register).
function zstampInput(ctx: HostContext, text: string): bigint {
  if (text === "now") {
    const us = ctx.transactionTime();
    return floorDiv(us, 1_000_000n);
  }
  const sp = text.indexOf(" ");
  const num = sp < 0 ? text : text.slice(0, sp);
  const suffix = sp < 0 ? "" : text.slice(sp + 1);
  let n: bigint;
  try {
    n = ticksInput(num);
  } catch {
    throw inputError();
  }
  switch (suffix) {
    case "":
      return n;
    case "coll":
      ctx.collation();
      return n;
    case "local": {
      // The instant whose wall clock in the session zone is n: n less the zone's offset there, read
      // again at the shifted instant across an offset change.
      if (n > I64_MAX / 1_000_000n - 86400n || n < I64_MIN / 1_000_000n + 86400n) {
        throw new EngineError("numeric_value_out_of_range", "value out of range for type zstamp");
      }
      const off = BigInt(ctx.timeZoneOffset(n * 1_000_000n));
      const inst = n - off;
      const off2 = BigInt(ctx.timeZoneOffset(inst * 1_000_000n));
      return n - off2;
    }
  }
  throw inputError();
}

function zstampOutput(v: bigint): string {
  return `@${v}`;
}

// floorDiv is a / b rounded toward negative infinity, b > 0.
function floorDiv(a: bigint, b: bigint): bigint {
  const q = a / b;
  return a % b !== 0n && a < 0n ? q - 1n : q;
}

// parenTypmodOut renders a one-modifier typmod, `(n)`.
function parenTypmodOut(typmod: number): string {
  return `(${typmod})`;
}

// boundedApply cuts a value longer than n characters to n when explicit, else raises 22001. The body
// is UTF-8: a character starts at every byte that is not a continuation byte.
function boundedApply(body: Uint8Array, n: number, explicit: boolean): Uint8Array {
  let chars = 0;
  let cut = body.length;
  for (let i = 0; i < body.length; i++) {
    if ((body[i]! & 0xc0) === 0x80) continue;
    if (chars === n) {
      cut = i;
      break;
    }
    chars++;
  }
  if (cut === body.length) return body;
  if (!explicit) {
    throw new EngineError("string_data_right_truncation", `value too long for type bounded(${n})`);
  }
  return body.slice(0, cut);
}

// tagInput keeps printable ASCII text (0x20–0x7E) as written, so a byte is a character.
function tagInput(text: string): Uint8Array {
  for (let i = 0; i < text.length; i++) {
    const c = text.charCodeAt(i);
    if (c < 0x20 || c > 0x7e) throw inputError();
  }
  return UTF8_ENCODER.encode(text);
}

function tagTypmodIn(mods: bigint[]): number {
  return oneModifier(mods, 1n, 255n, "length for type tag must be between 1 and 255");
}

// tagApply makes a value exactly n bytes, as char(n) does: a shorter one is padded with spaces; a
// longer one is cut to n when explicit or when every byte past n is a space, else it raises 22001.
function tagApply(body: Uint8Array, n: number, explicit: boolean): Uint8Array {
  if (body.length <= n) {
    const out = new Uint8Array(n).fill(0x20);
    out.set(body);
    return out;
  }
  if (!explicit) {
    for (let i = n; i < body.length; i++) {
      if (body[i] !== 0x20) {
        throw new EngineError("string_data_right_truncation", `value too long for type tag(${n})`);
      }
    }
  }
  return body.slice(0, n);
}

// tagClass is tag's class rule: bytes(n).
function tagClass(n: number): string {
  return `bytes(${n})`;
}

function scaledTypmodIn(mods: bigint[]): number {
  return oneModifier(mods, 1n, 18n, "precision for type scaled must be between 1 and 18");
}

// scaledApply raises 22003 for a value of more than p decimal digits (|v| ≥ 10^p) in every context,
// and leaves any other value as it is.
function scaledApply(v: bigint, p: number, _explicit: boolean): bigint {
  const lim = 10n ** BigInt(p);
  if (v <= -lim || v >= lim) {
    throw new EngineError("numeric_value_out_of_range", `value out of range for type scaled(${p})`);
  }
  return v;
}

// scaledClass is scaled's class rule: int16 for p ≤ 4, int32 for p ≤ 9, int64 otherwise.
function scaledClass(p: number): string {
  if (p <= 4) return "int16";
  if (p <= 9) return "int32";
  return "int64";
}

// step64Apply rounds v toward zero to a multiple of n (the remainder takes v's sign), which cannot
// overflow.
function step64Apply(v: bigint, n: number, _explicit: boolean): bigint {
  return v - (v % BigInt(n));
}

// intArg reads an integer argument.
function intArg(v: Value): bigint {
  return v.kind === "int" ? v.int : 0n;
}

// textArg reads a text argument.
function textArg(v: Value): string {
  return v.kind === "text" ? v.text : "";
}

// hostIntArg reads an integer-class host argument.
function hostIntArg(v: Value): bigint {
  return v.kind === "host" && v.int !== undefined ? v.int : 0n;
}

// boolArg reads a boolean argument.
function boolArg(v: Value): boolean {
  return v.kind === "bool" && v.value;
}

// hostBoolArg reads a bool-class host argument.
function hostBoolArg(v: Value): boolean {
  return v.kind === "host" && v.bool === true;
}

type Fn = { name: string; args: string[]; result: string; kernel: HostKernel };

// plannerFacts is a function's declared traps / preservesEquality (builtin-registration.md §3.3
// item 1). ord_value reads the integer an ord value carries: it cannot fail, and equal ords give
// equal integers; it backs the explicit ord64 → i64 cast, which takes the same facts. flag_value
// reads a flag's boolean: it cannot fail. It preserves equality too, but declares only
// traps = false — an under-claim, still true — so the corpus shows a function that moves into a
// plain body and not into a grouped or DISTINCT one (planner.md §3.2). step_value, as total as
// ord_value, declares neither: a call of it never moves.
function plannerFacts(name: string): { traps?: boolean; preservesEquality?: boolean } {
  switch (name) {
    case "ord_value":
      return { traps: false, preservesEquality: true };
    case "flag_value":
      return { traps: false };
    default:
      return {};
  }
}

function functions(): Fn[] {
  const fs: Fn[] = [];
  const add = (name: string, args: string[], result: string, kernel: HostKernel): void => {
    fs.push({ name, args, result, kernel });
  };
  for (const name of ["ord16", "ord32", "ord64"]) {
    add(name, ["i64"], name, (_ctx, args) => hostIntValue(name, intArg(args[0]!)));
    add("ord_value", [name], "i64", (_ctx, args) => intValue(hostIntArg(args[0]!)));
  }
  add("ord_add", ["ord64", "i64"], "ord64", (_ctx, args) => {
    const s = hostIntArg(args[0]!) + intArg(args[1]!);
    if (s < I64_MIN || s > I64_MAX) {
      throw new EngineError("numeric_value_out_of_range", "ord64 out of range");
    }
    return hostIntValue("ord64", s);
  });
  // ord_distance(ord64, ord64) → i64: |a − b|, the kernel of the generic operator `<->`; 22003 when
  // the difference or its magnitude leaves i64.
  add("ord_distance", ["ord64", "ord64"], "i64", (_ctx, args) => {
    const d = hostIntArg(args[0]!) - hostIntArg(args[1]!);
    const m = d < 0n ? -d : d;
    if (m > I64_MAX) {
      throw new EngineError("numeric_value_out_of_range", "ord_distance out of range");
    }
    return intValue(m);
  });
  // ord_near(a, b): whether two ords are at most 1 apart. Bound to the operator `##`, which declares
  // itself its commutator and PostgreSQL's match selectivity (builtin-registration.md §3.3 items 5,
  // 6).
  add("ord_near", ["ord64", "ord64"], "bool", (_ctx, args) => {
    const d = hostIntArg(args[0]!) - hostIntArg(args[1]!);
    return boolValue(d >= -1n && d <= 1n);
  });
  // ord_heavy(a): ord_value with a declared cost of 25 per call, which the estimator and the conjunct
  // order count (builtin-registration.md §3.3 item 5).
  add("ord_heavy", ["ord64"], "i64", (_ctx, args) => intValue(hostIntArg(args[0]!)));
  for (const name of ["hex3", "hex8", "hex16"]) {
    add(name, ["bytea"], name, (_ctx, args) => {
      const v = args[0]!;
      return hostValue(name, v.kind === "bytea" ? v.bytes.slice() : new Uint8Array(0));
    });
    add("hex_bytes", [name], "bytea", (_ctx, args) => {
      const v = args[0]!;
      return byteaValue(
        v.kind === "host" && v.body !== undefined ? v.body.slice() : new Uint8Array(0),
      );
    });
  }
  add("label_text", ["label"], "text", (_ctx, args) => {
    const v = args[0]!;
    return textValue(
      textOutput(v.kind === "host" && v.body !== undefined ? v.body : new Uint8Array(0)),
    );
  });
  add("step64", ["i64"], "step64", (_ctx, args) => hostIntValue("step64", intArg(args[0]!)));
  add("step_value", ["step64"], "i64", (_ctx, args) => intValue(hostIntArg(args[0]!)));
  add("flag", ["bool"], "flag", (_ctx, args) => hostBoolValue("flag", boolArg(args[0]!)));
  add("flag_value", ["flag"], "bool", (_ctx, args) => boolValue(hostBoolArg(args[0]!)));
  // flag_from_int and ord_from_bool build their result in another class's form, so the engine's
  // 22000 applies (host-types.md §2.1).
  add("flag_from_int", ["i64"], "flag", (_ctx, args) => hostIntValue("flag", intArg(args[0]!)));
  add("ord_from_bool", ["bool"], "ord64", (_ctx, args) =>
    hostBoolValue("ord64", boolArg(args[0]!)),
  );
  // widest and rung grade the wide16 → wide32 → wide64 chain's coercion costs (host-types.md §6.2,
  // builtin-registration.md D9): each names the overload it ran.
  for (const w of ["wide32", "wide64"]) {
    add("widest", [w], "text", () => textValue(w));
  }
  for (const sig of [
    ["wide32", "wide64"],
    ["wide64", "wide32"],
  ]) {
    const label = sig.join(",");
    add("rung", sig, "text", () => textValue(label));
  }
  // json_size, jsonb_count and path_size take the json types (host-types.md §2.2, §11.1): any
  // preloaded type may be a host function's parameter.
  add("json_size", ["json"], "i64", (_ctx, args) => {
    const v = args[0]!;
    if (v.kind !== "json") throw new Error("json_size: not a json value");
    // A json value's text, as stored, in UTF-8 bytes.
    return intValue(BigInt(UTF8_ENCODER.encode(v.text).length));
  });
  add("jsonb_count", ["jsonb"], "i64", (_ctx, args) => {
    const v = args[0]!;
    if (v.kind !== "jsonb") throw new Error("jsonb_count: not a jsonb value");
    switch (v.node.kind) {
      case "object":
        return intValue(BigInt(v.node.members.length));
      case "array":
        return intValue(BigInt(v.node.elements.length));
      default:
        return intValue(0n);
    }
  });
  add("path_size", ["jsonpath"], "i64", (_ctx, args) => {
    const v = args[0]!;
    if (v.kind !== "jsonpath") throw new Error("path_size: not a jsonpath value");
    // A jsonpath value's canonical text, in UTF-8 bytes.
    return intValue(BigInt(UTF8_ENCODER.encode(v.text).length));
  });
  // lower(icase) → icase and mod(ord64, ord64) → ord64 overload names a dedicated resolver owns
  // (lower/upper's, and mod's among hand_resolved_functions): each is called once the resolver
  // declines the call (extensibility.md §4.2 "A name a dedicated resolver owns").
  add("lower", ["icase"], "icase", (_ctx, args) =>
    hostValue("icase", icaseKey(hostBody(args[0]!))),
  );
  add("mod", ["ord64", "ord64"], "ord64", (_ctx, args) => {
    const a = hostIntArg(args[0]!);
    const b = hostIntArg(args[1]!);
    if (b === 0n) throw new EngineError("division_by_zero", "division by zero");
    if (b === -1n) return hostIntValue("ord64", 0n);
    return hostIntValue("ord64", a % b);
  });
  // twice(text) → text: the text written twice, a host function with a collatable result, so the
  // call carries its argument's collation (collation.md §1 "Function results").
  add("twice", ["text"], "text", (_ctx, args) => {
    const v = args[0]!;
    const t = v.kind === "text" ? v.text : "";
    return textValue(t + t);
  });
  return fs;
}

type LaneFn = { name: string; args: string[]; result: string; kernel: HostLaneKernel };

// laneFail is a lane kernel's failure at row i with SQLSTATE condition `code`.
function laneFail(
  i: number,
  code: "numeric_value_out_of_range" | "division_by_zero",
  msg: string,
): HostLaneError {
  return new HostLaneError(i, new EngineError(code, msg));
}

// laneFunctions are the functions registered with lane kernels only (host-types.md §11.1), one or more
// per lane form, so the corpus drives every form through the prefetch sites.
function laneFunctions(): LaneFn[] {
  return [
    // lane_scale(i64, i32) → i64: the product; overflow fails at its row.
    {
      name: "lane_scale",
      args: ["i64", "i32"],
      result: "i64",
      kernel: (_ctx, args, out) => {
        const a = args[0] as BigInt64Array;
        const b = args[1] as Int32Array;
        const o = out as BigInt64Array;
        for (let i = 0; i < a.length; i++) {
          const p = a[i]! * BigInt(b[i]!);
          if (p < I64_MIN || p > I64_MAX)
            throw laneFail(i, "numeric_value_out_of_range", "lane_scale out of range");
          o[i] = p;
        }
      },
    },
    // lane_ord(ord16) → i16: the value negated; -32768 has no negation in an i16.
    {
      name: "lane_ord",
      args: ["ord16"],
      result: "i16",
      kernel: (_ctx, args, out) => {
        const a = args[0] as Int16Array;
        const o = out as Int16Array;
        for (let i = 0; i < a.length; i++) {
          if (a[i] === -32768)
            throw laneFail(i, "numeric_value_out_of_range", "lane_ord out of range");
          o[i] = -a[i]!;
        }
      },
    },
    // lane_flip(hex8) → hex8: the eight bytes in reverse order.
    {
      name: "lane_flip",
      args: ["hex8"],
      result: "hex8",
      kernel: (_ctx, args, out) => {
        const { bytes: inp, stride: s } = args[0] as FixedLane;
        const o = (out as FixedLane).bytes;
        for (let i = 0; i < inp.length; i += s) {
          for (let k = 0; k < s; k++) o[i + k] = inp[i + s - 1 - k]!;
        }
      },
    },
    // lane_tag(label, bool) → label: ASCII letters raised when the flag is true, lowered when false.
    {
      name: "lane_tag",
      args: ["label", "bool"],
      result: "label",
      kernel: (_ctx, args, out) => {
        const { blob, ends } = args[0] as VarLane;
        const flags = args[1] as Uint8Array;
        const o = out as Uint8Array[];
        let start = 0;
        for (let i = 0; i < ends.length; i++) {
          const end = ends[i]!;
          const upper = flags[i] !== 0;
          const t = new Uint8Array(end - start);
          for (let k = 0; k < t.length; k++) {
            let c = blob[start + k]!;
            if (upper && c >= 0x61 && c <= 0x7a) c -= 0x20;
            else if (!upper && c >= 0x41 && c <= 0x5a) c += 0x20;
            t[k] = c;
          }
          o[i] = t;
          start = end;
        }
      },
    },
    // lane_flag_not(flag) → flag: the flag negated, over a bool lane.
    {
      name: "lane_flag_not",
      args: ["flag"],
      result: "flag",
      kernel: (_ctx, args, out) => {
        const a = args[0] as Uint8Array;
        const o = out as Uint8Array;
        for (let i = 0; i < a.length; i++) o[i] = a[i] === 0 ? 1 : 0;
      },
    },
    // lane_ratio(f32, f64) → f64: the first divided by the second, in f64; a zero divisor fails.
    {
      name: "lane_ratio",
      args: ["f32", "f64"],
      result: "f64",
      kernel: (_ctx, args, out) => {
        const a = args[0] as Float32Array;
        const b = args[1] as Float64Array;
        const o = out as Float64Array;
        for (let i = 0; i < a.length; i++) {
          if (b[i] === 0) throw laneFail(i, "division_by_zero", "division by zero");
          o[i] = a[i]! / b[i]!;
        }
      },
    },
  ];
}

// ordSum is the sum of two ord64 values, 22003 on overflow.
function ordSum(a: bigint, b: bigint): bigint {
  const s = a + b;
  if (s < I64_MIN || s > I64_MAX) {
    throw new EngineError("numeric_value_out_of_range", "ord64 out of range");
  }
  return s;
}

// hostBody is a bytes-class host value's body, copied (a step must not change the engine's value).
function hostBody(v: Value): Uint8Array {
  return v.kind === "host" && v.body !== undefined ? v.body.slice() : new Uint8Array(0);
}

// aggregates are the extension's six aggregates (host-types.md §11.1), each with the default cost and
// a component identity in the functions' style.
function aggregates(): HostAggregateSpec[] {
  const ordStep = (_ctx: HostContext, state: Value, args: Value[]): Value =>
    hostIntValue("ord64", ordSum(hostIntArg(state), hostIntArg(args[0]!)));
  const specs: HostAggregateSpec[] = [
    // ord_sum(ord64) → ord64: no initial state, so the first value is the state.
    { name: "ord_sum", args: ["ord64"], state: "ord64", result: "ord64", step: ordStep },
    // sum(ord32) → ord64: overloads the built-in sum; the state starts at #0.
    {
      name: "sum",
      args: ["ord32"],
      state: "ord64",
      result: "ord64",
      step: ordStep,
      initial: hostIntValue("ord64", 0n),
    },
    // lane_sumsq(i64) → i64: the sum of squares over an int64 lane.
    {
      name: "lane_sumsq",
      args: ["i64"],
      state: "i64",
      result: "i64",
      laneStep: (_ctx, state, args) => {
        let acc = intArg(state);
        const a = args[0] as BigInt64Array;
        for (let i = 0; i < a.length; i++) {
          const v = a[i]!;
          const sq = v * v;
          if (sq > I64_MAX)
            throw laneFail(i, "numeric_value_out_of_range", "lane_sumsq out of range");
          const s = acc + sq;
          if (s > I64_MAX)
            throw laneFail(i, "numeric_value_out_of_range", "lane_sumsq out of range");
          acc = s;
        }
        return intValue(acc);
      },
      initial: intValue(0n),
    },
    // hex_xor(hex8) → hex8: the bytewise XOR over a bytes(8) lane; the first value is the state.
    {
      name: "hex_xor",
      args: ["hex8"],
      state: "hex8",
      result: "hex8",
      laneStep: (_ctx, state, args) => {
        const acc = hostBody(state);
        const { bytes: inp, stride: n } = args[0] as FixedLane;
        for (let i = 0; i < inp.length; i += n) {
          for (let k = 0; k < n; k++) acc[k] = acc[k]! ^ inp[i + k]!;
        }
        return hostValue("hex8", acc);
      },
    },
    // label_join(label) → text: the labels joined with ',' in fold order, bracketed by the final.
    {
      name: "label_join",
      args: ["label"],
      state: "label",
      result: "text",
      step: (_ctx, state, args) => {
        const acc = hostBody(state);
        const add = hostBody(args[0]!);
        const sep = acc.length > 0 ? 1 : 0;
        const out = new Uint8Array(acc.length + sep + add.length);
        out.set(acc, 0);
        if (sep === 1) out[acc.length] = 0x2c; // ','
        out.set(add, acc.length + sep);
        return hostValue("label", out);
      },
      initial: hostValue("label", new Uint8Array(0)),
      final: (_ctx, state) => textValue(`[${textOutput(hostBody(state))}]`),
      orderDependent: true,
    },
    // sum_until_neg(i64) → i64: the sum, until a negative value makes the state NULL for good.
    {
      name: "sum_until_neg",
      args: ["i64"],
      state: "i64",
      result: "i64",
      step: (_ctx, state, args) => {
        const v = intArg(args[0]!);
        if (v < 0n) return nullValue();
        const s = intArg(state) + v;
        if (s > I64_MAX) {
          throw new EngineError("numeric_value_out_of_range", "sum_until_neg out of range");
        }
        return intValue(s);
      },
      initial: intValue(0n),
    },
  ];
  return specs.map((a) => ({ ...a, componentId: componentOf(a.name, a.args) }));
}

// ContextFn is one of the functions registered last, each with its own volatility, strictness and
// size-scaled cost (contextFunctions), and one kernel form: row, batch or lane.
type ContextFn = {
  name: string;
  args: string[];
  result: string;
  volatility: Volatility;
  strict: boolean;
  sizeCost: bigint;
  kernel?: HostKernel;
  batchKernel?: HostBatchKernel;
  laneKernel?: HostLaneKernel;
};

// zoneOffsets is zone_offset's kernel: the session zone's offset at each timestamptz argument.
const zoneOffsets: HostBatchKernel = (ctx, args, out) => {
  for (const v of args[0]!) {
    const micros = v.kind === "timestamptz" ? v.micros : 0n;
    out.push(intValue(BigInt(ctx.timeZoneOffset(micros))));
  }
};

// contextFunctions exercise the kernel context, a non-strict registration and a size-scaled cost
// (host-types.md §11.1), registered in this order after the aggregates. ord_or_zero is a lane kernel
// and ctx_burn, zone_offset, zone_offset_immutable and sized_len are batch kernels, so the prefetch
// sites (extensibility.md §4.2.1) see a NULL lane row, a speculative charge, a speculative zone read,
// a speculative gating failure and a prefetched size charge.
function contextFunctions(): ContextFn[] {
  const counter = new SessionKey(() => ({ count: 0n }));
  return [
    // ord_or_zero(ord64) → ord64: its argument, or #0 for NULL — CALLED ON NULL INPUT, a lane kernel
    // reading the lane's NULL mask.
    {
      name: "ord_or_zero",
      args: ["ord64"],
      result: "ord64",
      volatility: "immutable",
      strict: false,
      sizeCost: 0n,
      laneKernel: (_ctx, args, out, nulls) => {
        const a = args[0] as BigInt64Array;
        const mask = nulls[0];
        const o = out as BigInt64Array;
        for (let i = 0; i < a.length; i++) o[i] = mask != null && mask[i] !== 0 ? 0n : a[i]!;
      },
    },
    // ctx_burn(i64) → i64: charges one unit per step for n steps, each charge guarded, and returns n.
    {
      name: "ctx_burn",
      args: ["i64"],
      result: "i64",
      volatility: "immutable",
      strict: true,
      sizeCost: 0n,
      batchKernel: (ctx, args, out) => {
        for (const v of args[0]!) {
          const n = intArg(v);
          for (let k = 0n; k < n; k++) ctx.charge(1n);
          out.push(intValue(n));
        }
      },
    },
    // ctx_reserve(i64) → i64: reserves n scalar bytes and returns n.
    {
      name: "ctx_reserve",
      args: ["i64"],
      result: "i64",
      volatility: "immutable",
      strict: true,
      sizeCost: 0n,
      kernel: (ctx, args) => {
        const n = intArg(args[0]!);
        ctx.reserveScalar(n);
        return intValue(n);
      },
    },
    // zone_offset(timestamptz) → i64: the session time zone's UTC offset, in seconds, at the instant —
    // STABLE, so it may read the zone.
    {
      name: "zone_offset",
      args: ["timestamptz"],
      result: "i64",
      volatility: "stable",
      strict: true,
      sizeCost: 0n,
      batchKernel: zoneOffsets,
    },
    // random_i64() → i64: eight bytes of the random source, big-endian — VOLATILE.
    {
      name: "random_i64",
      args: [],
      result: "i64",
      volatility: "volatile",
      strict: true,
      sizeCost: 0n,
      kernel: (ctx) => {
        const b = new Uint8Array(8);
        ctx.randomFill(b);
        return intValue(new DataView(b.buffer).getBigInt64(0, false));
      },
    },
    // zone_offset_immutable(timestamptz) → i64: zone_offset misdeclared IMMUTABLE, so its read of the
    // zone fails with 38004.
    {
      name: "zone_offset_immutable",
      args: ["timestamptz"],
      result: "i64",
      volatility: "immutable",
      strict: true,
      sizeCost: 0n,
      batchKernel: zoneOffsets,
    },
    // sized_len(text) → i64: the text's length in bytes, declaring a size-scaled cost of one unit per
    // argument byte.
    {
      name: "sized_len",
      args: ["text"],
      result: "i64",
      volatility: "immutable",
      strict: true,
      sizeCost: 1n,
      batchKernel: (_ctx, args, out) => {
        for (const v of args[0]!) {
          out.push(intValue(BigInt(v.kind === "text" ? UTF8_ENCODER.encode(v.text).length : 0)));
        }
      },
    },
    {
      name: "ctx_session_count",
      args: [],
      result: "i64",
      volatility: "volatile",
      strict: true,
      sizeCost: 0n,
      kernel: (ctx) => intValue(++counter.get(ctx)!.count),
    },
    {
      name: "ctx_session_immutable",
      args: [],
      result: "i64",
      volatility: "immutable",
      strict: true,
      sizeCost: 0n,
      kernel: (ctx) => intValue(counter.get(ctx)!.count),
    },
  ];
}

// KernelFn is one of the functions registered after the context functions, each naming an engine
// kernel (engineKernelFunctions); restated declares every one of the kernel's facts (IMMUTABLE,
// traps, strict, no equality preservation), which a registration may restate but not change.
type KernelFn = {
  name: string;
  args: string[];
  result: string;
  kernel: string;
  restated?: boolean;
};

// engineKernelAggregates are the aggregates naming engine aggregate kernels (builtin-registration.md
// §8 item 12 (a); host-types.md §11.1), registered in this order after the engine-kernel functions:
// the built-in sum, var_pop, count(*), count, min, array_agg and string_agg's kernels over ord64 and
// the polymorphic pseudo-types.
function engineKernelAggregates(): KernelFn[] {
  return [
    { name: "ksum", args: ["ord64"], result: "decimal", kernel: "int64_sum" },
    { name: "kspread", args: ["ord64"], result: "decimal", kernel: "integer_var_pop" },
    { name: "kcount", args: [], result: "i64", kernel: "star_count" },
    { name: "kcount", args: ["any"], result: "i64", kernel: "any_count" },
    { name: "kmin", args: ["anyelement"], result: "anyelement", kernel: "any_min" },
    { name: "kgather", args: ["anyelement"], result: "anyarray", kernel: "any_array_agg" },
    { name: "kglue", args: ["text", "text"], result: "text", kernel: "text_string_agg" },
  ];
}

// engineKernelFunctions name engine kernels (extensibility.md §4.2.5), registered in this order after
// the context functions: the integer kernels over ord64, ord16 and i64, three text kernels over text,
// ord_plus_restated, int64_add restating the kernel's facts, magnitude, float_abs over a float
// family slot with a promoted result, and a binary scalar overload of the ord_sum aggregate.
// ord_plus, ord_minus, ord_quot and ord16_plus also
// back the operators `ord64 + ord64`, `ord64 - ord64`, `ord64 / ord64` and `ord16 + ord16`
// (registerLayouts).
function engineKernelFunctions(): KernelFn[] {
  const o64 = ["ord64", "ord64"];
  return [
    { name: "ord_plus", args: o64, result: "ord64", kernel: "int64_add" },
    { name: "ord_minus", args: o64, result: "ord64", kernel: "int64_sub" },
    { name: "ord_quot", args: o64, result: "ord64", kernel: "int64_div" },
    { name: "ord_negate", args: ["ord64"], result: "ord64", kernel: "int64_neg" },
    { name: "ord_magnitude", args: ["ord64"], result: "ord64", kernel: "int64_abs" },
    { name: "ord16_plus", args: ["ord16", "ord16"], result: "ord16", kernel: "int16_add" },
    { name: "i64_plus", args: ["i64", "i64"], result: "i64", kernel: "int64_add" },
    { name: "ord_from_sum", args: ["i64", "i64"], result: "ord64", kernel: "int64_add" },
    { name: "shout", args: ["text"], result: "text", kernel: "text_upper" },
    { name: "glue", args: ["text", "text"], result: "text", kernel: "text_concat" },
    { name: "clip", args: ["text"], result: "text", kernel: "text_btrim" },
    { name: "ord_plus_restated", args: o64, result: "ord64", kernel: "int64_add", restated: true },
    // A family slot and a promoted result over a row kernel offered once its rows registered
    // through the public path (builtin-registration.md §7 step 6c item 3).
    { name: "magnitude", args: ["family:float"], result: "promoted", kernel: "float_abs" },
    { name: "ord_sum", args: o64, result: "ord64", kernel: "int64_add" },
  ];
}

// WHITE_SPACE is a run of the characters Go's strings.Fields splits on (unicode.IsSpace): ASCII space,
// tab, newline, carriage return, vertical tab, form feed, and the Unicode spaces.
const WHITE_SPACE = /[\t\n\v\f\r \u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]+/;

// signatureFunctions are the generic host functions (builtin-registration.md §3.1 items 1–2,
// extensibility.md §4.2.6), registered last in this order: a family slot beside an exact overload
// (fam_double), a promoted family result (fam_max), the polymorphic same, first_elem, pick,
// append_to, range_lo, enum_text and enum_first, and the container fixed slots arr_total, span_len and
// words.
function signatureFunctions(): Fn[] {
  const fs: Fn[] = [];
  const add = (name: string, args: string[], result: string, kernel: HostKernel): void => {
    fs.push({ name, args, result, kernel });
  };
  // Any integer width, the result of the argument's own width: 2n, out of the width's range 22003.
  add("fam_double", ["family:integer"], "same_as_input", (_ctx, args) => {
    const n = intArg(args[0]!);
    if (n > I64_MAX / 2n || n < I64_MIN / 2n) {
      throw new EngineError("numeric_value_out_of_range", "bigint out of range");
    }
    return intValue(2n * n);
  });
  // The exact i32 overload, which an i32 argument selects over the family slot.
  add("fam_double", ["i32"], "text", (_ctx, args) => textValue(`exact ${intArg(args[0]!)}`));
  // The larger of two integers of any widths, as their promoted type.
  add("fam_max", ["family:integer", "family:integer"], "promoted", (_ctx, args) => {
    const a = intArg(args[0]!);
    const b = intArg(args[1]!);
    return intValue(a > b ? a : b);
  });
  // The argument itself, of its own type.
  add("same", ["anyelement"], "anyelement", (_ctx, args) => args[0]!);
  // An array's first element (NULL for an empty array).
  add("first_elem", ["anyarray"], "anyelement", (_ctx, args) => {
    const a = args[0]!;
    return a.kind === "array" && a.elements.length > 0 ? a.elements[0]! : nullValue();
  });
  // The first argument, converted to the two arguments' common type.
  add("pick", ["anycompatible", "anycompatible"], "anycompatible", (_ctx, args) => args[0]!);
  // An array with one more element, all of their common type.
  add("append_to", ["anycompatiblearray", "anycompatible"], "anycompatiblearray", (_ctx, args) => {
    const a = args[0]!;
    const elems = a.kind === "array" ? a.elements : [];
    return arrayValue([...elems, args[1]!]);
  });
  // A range's lower bound, of its subtype (NULL when unbounded below or empty).
  add("range_lo", ["anyrange"], "anyelement", (_ctx, args) => {
    const r = args[0]!;
    return r.kind === "range" && !r.empty && r.lower !== null ? r.lower : nullValue();
  });
  // An enum value's label.
  add("enum_text", ["anyenum"], "text", (_ctx, args) => {
    const v = args[0]!;
    return textValue(v.kind === "enum" ? v.e.label : "");
  });
  // The first of two values of one enum type.
  add("enum_first", ["anyenum", "anyenum"], "anyenum", (_ctx, args) => args[0]!);
  // The sum of an i64 array's non-NULL elements (an i16[] or i32[] argument widens to it).
  add("arr_total", ["i64[]"], "i64", (_ctx, args) => {
    const a = args[0]!;
    let total = 0n;
    if (a.kind === "array") {
      for (const e of a.elements)
        if (e.kind !== "null") total = BigInt.asIntN(64, total + intArg(e));
    }
    return intValue(total);
  });
  // An int8range's width (NULL when unbounded or empty).
  add("span_len", ["int8range"], "i64", (_ctx, args) => {
    const r = args[0]!;
    if (r.kind !== "range" || r.empty || r.lower === null || r.upper === null) return nullValue();
    return intValue(intArg(r.upper) - intArg(r.lower));
  });
  // A text's space-separated words, a fixed text[] result.
  add("words", ["text"], "text[]", (_ctx, args) => {
    const v = args[0]!;
    const s = v.kind === "text" ? v.text : "";
    return arrayValue(
      s
        .split(WHITE_SPACE)
        .filter((w) => w !== "")
        .map(textValue),
    );
  });
  return fs;
}

// notationFunctions are the host functions with named parameters, defaults and a VARIADIC parameter
// (builtin-registration.md §3.1 item 4, extensibility.md §4.2.7), registered last in this order:
// greet(name text, greeting text DEFAULT 'hello', punct text DEFAULT '!') → text,
// span_days(weeks i32 DEFAULT 0, days i32 DEFAULT 0) → i64 (make_interval's shape), dflt(i64) and
// dflt(i64, i64 DEFAULT 10) → text (ambiguous through a default), total(VARIADIC i64[]) → i64,
// joined(sep text, VARIADIC items anyarray) → text, first_of(VARIADIC anycompatiblearray) →
// anycompatible, and one_or_many(i64) beside one_or_many(VARIADIC i64[]) → text. All immutable, with
// their component identities.
function notationFunctions(): HostFunctionSpec[] {
  const text = (v: Value): string => (v.kind === "text" ? v.text : "");
  const elements = (v: Value): Value[] => (v.kind === "array" ? v.elements : []);
  const fn = (
    name: string,
    args: string[],
    result: string,
    kernel: HostKernel,
  ): HostFunctionSpec => ({
    name,
    argTypes: args,
    result,
    kernel,
    volatility: "immutable",
    componentId: componentOf(name, args),
  });
  return [
    // greeting || ', ' || name || punct.
    {
      ...fn("greet", ["text", "text", "text"], "text", (_ctx, a) =>
        textValue(`${text(a[1]!)}, ${text(a[0]!)}${text(a[2]!)}`),
      ),
      paramNames: ["name", "greeting", "punct"],
      defaults: [textValue("hello"), textValue("!")],
    },
    // 7 × weeks + days.
    {
      ...fn("span_days", ["i32", "i32"], "i64", (_ctx, a) =>
        intValue(BigInt.asIntN(64, 7n * intArg(a[0]!) + intArg(a[1]!))),
      ),
      paramNames: ["weeks", "days"],
      defaults: [intValue(0n), intValue(0n)],
    },
    fn("dflt", ["i64"], "text", () => textValue("one")),
    {
      ...fn("dflt", ["i64", "i64"], "text", (_ctx, a) => textValue(`two ${intArg(a[1]!)}`)),
      defaults: [intValue(10n)],
    },
    // The sum of the non-NULL elements.
    {
      ...fn("total", ["i64[]"], "i64", (_ctx, a) => {
        let sum = 0n;
        for (const e of elements(a[0]!)) {
          if (e.kind !== "null") sum = BigInt.asIntN(64, sum + intArg(e));
        }
        return intValue(sum);
      }),
      variadic: true,
    },
    // The non-NULL elements' text, joined by sep.
    {
      ...fn("joined", ["text", "anyarray"], "text", (_ctx, a) =>
        textValue(
          elements(a[1]!)
            .filter((e) => e.kind !== "null")
            .map(render)
            .join(text(a[0]!)),
        ),
      ),
      paramNames: ["sep", "items"],
      variadic: true,
    },
    // The first element, of the arguments' common type.
    {
      ...fn("first_of", ["anycompatiblearray"], "anycompatible", (_ctx, a) => {
        const es = elements(a[0]!);
        return es.length > 0 ? es[0]! : nullValue();
      }),
      variadic: true,
    },
    fn("one_or_many", ["i64"], "text", () => textValue("one")),
    {
      ...fn("one_or_many", ["i64[]"], "text", (_ctx, a) =>
        textValue(`many ${elements(a[0]!).length}`),
      ),
      variadic: true,
    },
  ];
}

// typedFunctions are the host functions whose kernels read their call's types or a prepared state
// (builtin-registration.md §3.2 items 3–4, §3.1 item 4; extensibility.md §4.2.8), registered last in
// this order, all immutable with their component identities:
//
//   - describe(anyelement) → text, non-strict: the argument's type as describeType renders it;
//   - zero_of(anyelement) → anyelement, non-strict: the zero of the call's result type (0, 0.0,
//     false, the empty string), NULL for any other type;
//   - any_type("any") → text, non-strict: the argument's type name;
//   - join_any(sep text, VARIADIC "any") → text, non-strict: each variadic argument rendered as its
//     value's text, "::" and its type's name, joined by sep — through the VARIADIC keyword, each
//     element of the array with the element type — and NULL when sep (or the VARIADIC array) is NULL;
//   - matches(text, text) → boolean, strict: whether the subject contains one of the pattern's
//     '|'-separated alternatives. Compiling a pattern charges 10 units and fails on an empty
//     alternative (2201B); a prepare hook compiles a constant pattern once, and the kernel compiles a
//     non-constant one per call.
function typedFunctions(): HostFunctionSpec[] {
  const fn = (
    name: string,
    args: string[],
    result: string,
    kernel: HostKernel,
  ): HostFunctionSpec => ({
    name,
    argTypes: args,
    result,
    kernel,
    volatility: "immutable",
    componentId: componentOf(name, args),
  });
  const text = (v: Value): string => (v.kind === "text" ? v.text : "");
  const show = (v: Value, t: TypeInfo): string => `${render(v)}::${t.name()}`;
  return [
    {
      ...fn("describe", ["anyelement"], "text", (ctx) => textValue(describeType(ctx.argType(0)))),
      strict: false,
    },
    {
      ...fn("zero_of", ["anyelement"], "anyelement", (ctx) => zeroOf(ctx.resultType())),
      strict: false,
    },
    {
      ...fn("any_type", ["any"], "text", (ctx) => textValue(ctx.argType(0).name())),
      strict: false,
    },
    {
      ...fn("join_any", ["text", "any"], "text", (ctx, a) => {
        if (a[0]!.kind === "null") return nullValue();
        const parts: string[] = [];
        if (ctx.variadic()) {
          // The VARIADIC keyword passed one array: its elements are the values.
          const arr = a[1]!;
          if (arr.kind === "null") return nullValue();
          const elem = ctx.argType(1).elem();
          if (arr.kind === "array") for (const e of arr.elements) parts.push(show(e, elem));
        } else {
          for (let i = 1; i < a.length; i++) parts.push(show(a[i]!, ctx.argType(i)));
        }
        return textValue(parts.join(text(a[0]!)));
      }),
      paramNames: ["sep", ""],
      variadic: true,
      strict: false,
    },
    {
      ...fn("matches", ["text", "text"], "boolean", (ctx, a) => {
        let alts = ctx.prepared() as string[] | undefined;
        if (alts === undefined) alts = compilePattern(ctx, text(a[1]!));
        const subject = text(a[0]!);
        for (const alt of alts) {
          if (subject.includes(alt)) return boolValue(true);
        }
        return boolValue(false);
      }),
      prepare: (ctx) => {
        const pattern = ctx.constArg(1);
        if (pattern === undefined || pattern.kind === "null") return undefined;
        return compilePattern(ctx, text(pattern));
      },
    },
  ];
}

// compilePattern is matches' pattern compilation: its '|'-separated alternatives, charging 10 units;
// an empty alternative is 2201B.
function compilePattern(ctx: HostContext, pattern: string): string[] {
  ctx.charge(10n);
  const alts = pattern.split("|");
  for (const alt of alts) {
    if (alt === "") {
      throw new EngineError("invalid_regular_expression", "invalid pattern: empty alternative");
    }
  }
  return alts;
}

// describeType renders a type as describe reports it: a scalar's name (a host type's followed by "@"
// and its component identity), an array's or range's name and its element type in angle brackets,
// an enum's name and labels in braces, and a composite's name and fields in parentheses.
function describeType(t: TypeInfo): string {
  switch (t.kind()) {
    case "array":
    case "range":
      return `${t.name()}<${describeType(t.elem())}>`;
    case "composite": {
      const parts: string[] = [];
      for (let i = 0; i < t.numFields(); i++) {
        parts.push(`${t.fieldName(i)} ${describeType(t.fieldType(i))}`);
      }
      return `${t.name()}(${parts.join(", ")})`;
    }
    case "enum": {
      const labels: string[] = [];
      for (let i = 0; i < t.numLabels(); i++) labels.push(t.label(i));
      return `${t.name()}{${labels.join(",")}}`;
    }
  }
  const c = t.componentId();
  return c !== "" ? `${t.name()}@${c}` : t.name();
}

// zeroOf is zero_of's value: the zero of an integer, float, boolean or text type, NULL for any other.
function zeroOf(t: TypeInfo): Value {
  switch (t.name()) {
    case "i16":
    case "i32":
    case "i64":
      return intValue(0n);
    case "f32":
      return float32Value(0);
    case "f64":
      return float64Value(0);
    case "boolean":
      return boolValue(false);
    case "text":
      return textValue("");
  }
  return nullValue();
}

// componentOf is a function's component identity: the extension's, its name and its argument types.
function componentOf(name: string, args: string[]): string {
  return `${LAYOUTS_COMPONENT_ID}/${name}(${args.join(",")})`;
}

// registerLayouts adds the twenty-five types (four naming engine type codecs), their functions,
// json_size, jsonb_count, path_size,
// lower(icase), mod(ord64, ord64), twice(text), widest and rung, the i64/ord64, i64/step64 and
// boolean/flag casts, the implicit label → text cast, the wide chain's and twin16's kernel casts,
// `ord64 + i64`,
// `ord64 <-> ord64`, `ord64 ^ ord64`,
// `ord64 ## ord64` (ord_near), ord_heavy (declared cost 25), the six lane-kernel functions, the six
// aggregates, the nine context functions, the thirteen engine-kernel functions, the seven
// engine-kernel aggregates, the four operators, the thirteen generic-signature functions (signatureFunctions), the nine call-notation
// functions (notationFunctions), the five typed functions (typedFunctions) and the eight named
// kernels (kernels) to b, then the prefix operators, aggregate extras, set functions and set
// kernels, and last the eleven window functions (windowFunctions) and three window kernels
// (windowKernels), the ordered-set aggregates and, last, band64 with its GiST opclass band_ops
// (registerBand), all under the one component LAYOUTS_COMPONENT_ID (EnvironmentBuilder.component),
// so the overloads among them are ranked together, ambiguous on a tie (builtin-registration.md D1).
// Throws an EngineError when a registration is rejected.
export function registerLayouts(b: EnvironmentBuilder): EnvironmentBuilder {
  return b.component(LAYOUTS_COMPONENT_ID, register);
}

function register(b: EnvironmentBuilder): void {
  for (const [name, cls] of [
    ["ord16", "int16"],
    ["ord32", "int32"],
    ["ord64", "int64"],
  ] as const) {
    b.registerType({
      name,
      componentId: LAYOUTS_COMPONENT_ID,
      class: cls,
      input: ordInput,
      output: ordOutput,
    });
  }
  for (const [name, n] of [
    ["hex3", 3],
    ["hex8", 8],
    ["hex16", 16],
  ] as const) {
    b.registerType({
      name,
      componentId: LAYOUTS_COMPONENT_ID,
      class: `bytes(${n})`,
      input: hexInput(n),
      output: hexOutput,
    });
  }
  // icase and opaque are varbytes types of the two kinds of host-types.md §2.3: icase compares by a
  // custom key (its text with ASCII letters lowered), opaque is not comparable.
  b.registerType({
    name: "icase",
    componentId: LAYOUTS_COMPONENT_ID,
    input: textInput,
    output: textOutput,
    key: icaseKey,
  });
  b.registerType({
    name: "opaque",
    componentId: LAYOUTS_COMPONENT_ID,
    input: textInput,
    output: textOutput,
    comparable: false,
  });
  // label is a varbytes type of PostgreSQL's string category S, not preferred, with an implicit cast
  // to text: it unifies with text and fills a built-in text slot as varchar does.
  b.registerType({
    name: "label",
    componentId: LAYOUTS_COMPONENT_ID,
    input: textInput,
    output: textOutput,
    category: "S",
  });
  // bounded is varchar(n) as a host type (host-types.md §2.5): any text, whose typmod n (1 … 1000)
  // bounds its length in characters — an explicit cast truncates, a store raises 22001.
  b.registerType({
    name: "bounded",
    componentId: LAYOUTS_COMPONENT_ID,
    input: textInput,
    output: textOutput,
    typmod: { in: boundedTypmodIn, out: parenTypmodOut, apply: boundedApply },
  });
  b.registerType({
    name: "widths",
    componentId: LAYOUTS_COMPONENT_ID,
    input: textInput,
    output: textOutput,
    typmod: { in: widthsTypmodIn, out: parenTypmodOut, apply: boundedApply },
  });
  // step64 is an int64 whose typmod n (1 … 1000000) rounds a value toward zero to a multiple of n in
  // every context.
  b.registerType({
    name: "step64",
    componentId: LAYOUTS_COMPONENT_ID,
    class: "int64",
    input: ordInput,
    output: ordOutput,
    typmod: { in: step64TypmodIn, out: parenTypmodOut, apply: step64Apply },
  });
  // flag is a host type of the bool class (layout-classes.md §13.7 7d): `yes` or `no`, stored, keyed
  // and indexed as a boolean is, but not boolean.
  b.registerType({
    name: "flag",
    componentId: LAYOUTS_COMPONENT_ID,
    class: "bool",
    input: flagInput,
    output: flagOutput,
  });
  // tag and scaled are types whose class follows their typmod (layout-classes.md §13.7 7i): tag is
  // char(n) as a varbytes type whose use tag(n) stores in bytes(n), scaled an int64 whose use
  // scaled(p) stores in the narrowest integer class that holds p decimal digits.
  b.registerType({
    name: "tag",
    componentId: LAYOUTS_COMPONENT_ID,
    input: tagInput,
    output: textOutput,
    typmod: { in: tagTypmodIn, out: parenTypmodOut, apply: tagApply, classOf: tagClass },
  });
  b.registerType({
    name: "scaled",
    componentId: LAYOUTS_COMPONENT_ID,
    class: "int64",
    input: ordInput,
    output: ordOutput,
    typmod: { in: scaledTypmodIn, out: parenTypmodOut, apply: scaledApply, classOf: scaledClass },
  });
  // wide16, wide32 and wide64 are a widening chain of the integer classes, joined by implicit kernel
  // casts with graded coercion costs (below).
  for (const [name, cls] of [
    ["wide16", "int16"],
    ["wide32", "int32"],
    ["wide64", "int64"],
  ] as const) {
    b.registerType({
      name,
      componentId: LAYOUTS_COMPONENT_ID,
      class: cls,
      input: ordInput,
      output: ordOutput,
    });
  }
  // isodate and rawbytes name engine type codecs (builtin-registration.md §3.6 item 1): isodate is
  // an int32 type whose input and output are date's (date_io), rawbytes a varbytes type whose input
  // and output are bytea's (bytea_io). Neither is date or bytea: each has its own name, no function
  // and no cast but the I/O casts to text.
  b.registerType({ name: "isodate", componentId: LAYOUTS_COMPONENT_ID, codec: "date_io" });
  b.registerType({
    name: "rawbytes",
    componentId: LAYOUTS_COMPONENT_ID,
    codec: "bytea_io",
    typmod: {
      in: (mods) =>
        oneModifier(mods, 1n, 1000n, "length for type rawbytes must be between 1 and 1000"),
      out: parenTypmodOut,
      apply: rawbytesApply,
    },
  });
  b.registerType({
    name: "shape",
    componentId: LAYOUTS_COMPONENT_ID,
    codec: "bytea_io",
    typmod: { textIn: shapeTypmodIn, out: () => "(point,-12)", apply: rawbytesApply },
  });
  // twin16 casts implicitly to two built-in integer types, i32 and i64, at one cost (below).
  b.registerType({
    name: "twin16",
    componentId: LAYOUTS_COMPONENT_ID,
    class: "int16",
    input: ordInput,
    output: ordOutput,
  });
  // isots and isotstz name the codecs with a typmod and a session input (builtin-registration.md §7
  // step 6c item 6c): isots is an int64 type whose input, output and precision typmod are
  // timestamp's (timestamp_io), isotstz one whose are timestamptz's (timestamptz_io): its input reads
  // an offset-less text in the session zone, and it renders in the session zone.
  b.registerType({ name: "isots", componentId: LAYOUTS_COMPONENT_ID, codec: "timestamp_io" });
  b.registerType({ name: "isotstz", componentId: LAYOUTS_COMPONENT_ID, codec: "timestamptz_io" });
  // ticks is an int64 count of seconds whose typmod u (1 … 86400) is a unit (host-types.md §2.5):
  // typmod_apply cuts a value toward zero to a multiple of u, and its typmod input reads a count of
  // units, so '5'::ticks(60) is 300s where the input and typmod_apply would make it 0s — as
  // PostgreSQL's interval reads '5' under HOUR.
  b.registerType({
    name: "ticks",
    componentId: LAYOUTS_COMPONENT_ID,
    class: "int64",
    input: ticksInput,
    output: ticksOutput,
    typmod: { in: ticksTypmodIn, out: parenTypmodOut, apply: ticksApply, input: ticksTypmodInput },
  });
  // zstamp is an int64 count of seconds since 1970-01-01 00:00:00 UTC whose input reads the session
  // (host-types.md §5.1): `N` is that instant, `N local` a wall clock of N seconds in the session
  // time zone, `now` the transaction clock (to the second) and `N coll` N after reading the input
  // collation. Its output, `@N`, is pure.
  b.registerType({
    name: "zstamp",
    componentId: LAYOUTS_COMPONENT_ID,
    class: "int64",
    sessionInput: zstampInput,
    output: zstampOutput,
  });
  // Host types of the float, decimal, interval and jsonb classes (builtin-registration.md §7 step 6c
  // item 6d): celsius is a float64 type with its own input and output (a decimal number with an
  // optional C suffix, rendered with one), kelvin a float32 type naming float32_io, money2 a decimal
  // type naming decimal_io (and so its (p,s) typmod), lapse an interval type naming interval_io (and
  // so its precision typmod), doc a jsonb type naming jsonb_io, and tod an int64 type naming time_io,
  // whose stored range (0 … 24:00:00) a decoded value must meet (XX001). None is the built-in type of
  // its class: each has its own name, no function and no cast but the I/O casts to text.
  b.registerType({
    name: "celsius",
    componentId: LAYOUTS_COMPONENT_ID,
    class: "float64",
    input: celsiusInput,
    output: celsiusOutput,
  });
  b.registerType({ name: "kelvin", componentId: LAYOUTS_COMPONENT_ID, codec: "float32_io" });
  b.registerType({ name: "money2", componentId: LAYOUTS_COMPONENT_ID, codec: "decimal_io" });
  b.registerType({ name: "lapse", componentId: LAYOUTS_COMPONENT_ID, codec: "interval_io" });
  b.registerType({ name: "doc", componentId: LAYOUTS_COMPONENT_ID, codec: "jsonb_io" });
  b.registerType({ name: "tod", componentId: LAYOUTS_COMPONENT_ID, codec: "time_io" });
  for (const f of functions()) {
    b.registerFunction({
      name: f.name,
      argTypes: f.args,
      result: f.result,
      kernel: f.kernel,
      volatility: "immutable",
      componentId: componentOf(f.name, f.args),
      ...plannerFacts(f.name),
      ...(f.name === "ord_heavy" ? { cost: 25n } : {}),
    });
  }
  b.registerCast({ source: "i64", target: "ord64", function: "ord64", context: "assignment" });
  b.registerCast({ source: "ord64", target: "i64", function: "ord_value", context: "explicit" });
  b.registerCast({ source: "label", target: "text", function: "label_text", context: "implicit" });
  b.registerOperator({ symbol: "+", function: "ord_add", left: "ord64", right: "i64" });
  // The distance commutes with itself.
  b.registerOperator({
    symbol: "<->",
    function: "ord_distance",
    left: "ord64",
    right: "ord64",
    commutator: "<->",
  });
  // `^` is ranked on its own rung (tighter than `* / %`) but has no built-in meaning; binding it
  // lets the corpus witness that rung.
  b.registerOperator({ symbol: "^", function: "ord_distance", left: "ord64", right: "ord64" });
  // `##` (at most 1 apart) commutes with itself and estimates as PostgreSQL's match class.
  b.registerOperator({
    symbol: "##",
    function: "ord_near",
    left: "ord64",
    right: "ord64",
    commutator: "##",
    selectivity: "match",
  });
  b.registerCast({ source: "i64", target: "step64", function: "step64", context: "assignment" });
  b.registerCast({ source: "step64", target: "i64", function: "step_value", context: "explicit" });
  b.registerCast({ source: "bool", target: "flag", function: "flag", context: "assignment" });
  b.registerCast({ source: "flag", target: "bool", function: "flag_value", context: "explicit" });
  // The wide chain: implicit casts computed directly by the integer conversion kernels, graded by
  // their coercion costs as jed's integer widenings are (1 a step, 2 two steps), and a narrowing
  // assignment cast back (builtin-registration.md §3.5 items 2–3).
  for (const c of [
    { source: "wide16", target: "wide32", kernel: "int16_to_int32", cost: 1 },
    { source: "wide32", target: "wide64", kernel: "int32_to_int64", cost: 1 },
    { source: "wide16", target: "wide64", kernel: "int16_to_int64", cost: 2 },
  ]) {
    b.registerCast({
      source: c.source,
      target: c.target,
      engineKernel: c.kernel,
      context: "implicit",
      cost: c.cost,
    });
  }
  b.registerCast({
    source: "wide64",
    target: "wide16",
    engineKernel: "int64_to_int16",
    context: "assignment",
  });
  // twin16 reaches i32 and i64 at the default cost each: a call with one overload per integer type
  // (abs) ties, as PostgreSQL's abs(int4) and abs(int8) would (host-types.md §11.1).
  for (const [target, kernel] of [
    ["i32", "int16_to_int32"],
    ["i64", "int16_to_int64"],
  ]) {
    b.registerCast({ source: "twin16", target, engineKernel: kernel, context: "implicit" });
  }
  for (const f of laneFunctions()) {
    b.registerFunction({
      name: f.name,
      argTypes: f.args,
      result: f.result,
      laneKernel: f.kernel,
      volatility: "immutable",
      componentId: componentOf(f.name, f.args),
    });
  }
  for (const a of aggregates()) b.registerAggregate(a);
  for (const f of contextFunctions()) {
    b.registerFunction({
      name: f.name,
      argTypes: f.args,
      result: f.result,
      ...(f.kernel !== undefined ? { kernel: f.kernel } : {}),
      ...(f.batchKernel !== undefined ? { batchKernel: f.batchKernel } : {}),
      ...(f.laneKernel !== undefined ? { laneKernel: f.laneKernel } : {}),
      volatility: f.volatility,
      strict: f.strict,
      sizeCost: f.sizeCost,
      componentId: componentOf(f.name, f.args),
    });
  }
  for (const f of engineKernelFunctions()) {
    b.registerFunction({
      name: f.name,
      argTypes: f.args,
      result: f.result,
      engineKernel: f.kernel,
      componentId: componentOf(f.name, f.args),
      ...(f.restated === true
        ? {
            volatility: "immutable" as const,
            traps: true,
            strict: true,
            preservesEquality: false,
          }
        : {}),
    });
  }
  for (const a of engineKernelAggregates()) {
    b.registerAggregate({
      name: a.name,
      args: a.args,
      result: a.result,
      engineKernel: a.kernel,
      componentId: componentOf(a.name, a.args),
    });
  }
  b.registerOperator({
    symbol: "+",
    function: "ord_plus",
    left: "ord64",
    right: "ord64",
    commutator: "+",
  });
  b.registerOperator({ symbol: "-", function: "ord_minus", left: "ord64", right: "ord64" });
  b.registerOperator({ symbol: "/", function: "ord_quot", left: "ord64", right: "ord64" });
  b.registerOperator({
    symbol: "+",
    function: "ord16_plus",
    left: "ord16",
    right: "ord16",
    commutator: "+",
  });
  for (const f of signatureFunctions()) {
    b.registerFunction({
      name: f.name,
      argTypes: f.args,
      result: f.result,
      kernel: f.kernel,
      volatility: "immutable",
      componentId: componentOf(f.name, f.args),
    });
  }
  for (const f of notationFunctions()) b.registerFunction(f);
  for (const f of typedFunctions()) b.registerFunction(f);
  for (const k of kernels()) b.registerKernel(k);
  registerPrefix(b);
  registerAggregateExtras(b);
  for (const f of setFunctions()) b.registerFunction(f);
  for (const k of setKernels()) b.registerKernel(k);
  for (const f of windowFunctions()) b.registerFunction(f);
  for (const k of windowKernels()) b.registerKernel(k);
  registerOrderedSet(b);
  registerBand(b);
  registerWordset(b);
}

// bandOf is floor(v / 10): monotonic, so a [min, max] bound holds every band between its ends'.
function bandOf(v: bigint): bigint {
  const q = v / 10n;
  return v % 10n < 0n ? q - 1n : q;
}

// bandKey decodes an int64 key image (big-endian, sign bit flipped) back to its value.
function bandKey(k: Uint8Array): bigint {
  let u = 0n;
  for (let i = 0; i < 8; i++) u = (u << 8n) | BigInt(k[i]!);
  return BigInt.asIntN(64, u ^ (1n << 63n));
}

// lessBytes reports whether a sorts before b, byte by byte.
function lessBytes(a: Uint8Array, b: Uint8Array): boolean {
  const n = Math.min(a.length, b.length);
  for (let i = 0; i < n; i++) if (a[i] !== b[i]) return a[i]! < b[i]!;
  return a.length < b.length;
}

function bandRadius(v: Value): number {
  if (v.kind !== "f64") throw new Error("band_near requires a widened f64 radius");
  return v.value;
}

// registerBand registers band64, an int64-class type ("#n", as ord64) with a GiST operator class of
// its own (builtin-registration.md §7 step 7c), before wordset: `v ~= q` (band_has) holds when v
// lies in band q, floor(v / 10) = q; band64(i64) and the assignment cast i64 → band64 build one;
// and band_ops bounds a subtree by the [min, max] of its values, whose routines read the class's key
// bytes (big-endian, sign bit flipped). band_ops also lists the type's `=` (§7 step 7d).
function registerBand(b: EnvironmentBuilder): void {
  b.registerType({
    name: "band64",
    componentId: LAYOUTS_COMPONENT_ID,
    class: "int64",
    input: ordInput,
    output: ordOutput,
  });
  b.registerFunction({
    name: "band_has",
    argTypes: ["band64", "i64"],
    result: "bool",
    kernel: (_ctx, args) => boolValue(bandOf(hostIntArg(args[0]!)) === intArg(args[1]!)),
    volatility: "immutable",
    componentId: componentOf("band_has", ["band64", "i64"]),
  });
  b.registerFunction({
    name: "band64",
    argTypes: ["i64"],
    result: "band64",
    kernel: (_ctx, args) => hostIntValue("band64", intArg(args[0]!)),
    volatility: "immutable",
    componentId: componentOf("band64", ["i64"]),
  });
  b.registerCast({ source: "i64", target: "band64", function: "band64", context: "assignment" });
  for (const symbol of ["~=", "~", "~~"]) {
    b.registerOperator({ symbol, function: "band_has", left: "band64", right: "i64" });
  }
  const hasBand = (q: Value, lo: bigint, hi: bigint): boolean =>
    q.kind === "array" && q.elements.some((v) => v.kind === "int" && lo <= v.int && v.int <= hi);
  b.registerFunction({
    name: "band_has",
    argTypes: ["band64", "i64[]"],
    result: "bool",
    kernel: (_ctx, args) => {
      const band = bandOf(hostIntArg(args[0]!));
      return boolValue(hasBand(args[1]!, band, band));
    },
    volatility: "immutable",
    componentId: componentOf("band_has", ["band64", "i64[]"]),
  });
  b.registerOperator({ symbol: "~=", function: "band_has", left: "band64", right: "i64[]" });
  // A NULL-accepting strategy and a volatile commuted call exercise probe eligibility.
  b.registerFunction({
    name: "band_or_null",
    argTypes: ["band64", "i64"],
    result: "bool",
    kernel: (_ctx, args) =>
      boolValue(
        args[0]!.kind === "null" ||
          args[1]!.kind === "null" ||
          bandOf(hostIntArg(args[0]!)) === intArg(args[1]!),
      ),
    strict: false,
    volatility: "immutable",
    componentId: componentOf("band_or_null", ["band64", "i64"]),
  });
  b.registerOperator({ symbol: "~#", function: "band_or_null", left: "band64", right: "i64" });
  b.registerFunction({
    name: "band_volatile",
    argTypes: ["i64", "band64"],
    result: "bool",
    kernel: (_ctx, args) => boolValue(bandOf(hostIntArg(args[1]!)) === intArg(args[0]!)),
    volatility: "volatile",
    componentId: componentOf("band_volatile", ["i64", "band64"]),
  });
  b.registerOperator({
    symbol: "~%",
    function: "band_volatile",
    left: "i64",
    right: "band64",
    commutator: "~=",
  });
  const nearArgs = ["band64", "band64", "f64"];
  b.registerFunction({
    name: "band_near",
    argTypes: nearArgs,
    result: "bool",
    kernel: (_ctx, args) =>
      boolValue(
        Math.abs(Number(hostIntArg(args[0]!)) - Number(hostIntArg(args[1]!))) <=
          bandRadius(args[2]!),
      ),
    volatility: "immutable",
    traps: false,
    componentId: componentOf("band_near", nearArgs),
  });
  const ltArgs = ["band64", "band64"];
  b.registerFunction({
    name: "band_lt",
    argTypes: ltArgs,
    result: "bool",
    engineKernel: "integer_lt",
    componentId: componentOf("band_lt", ltArgs),
  });
  for (const [name, symbol] of [
    ["band_distance", "<^>"],
    ["band_nullable_distance", "<#>"],
  ] as const) {
    b.registerFunction({
      name,
      argTypes: ltArgs,
      result: "f64",
      kernel: (_ctx, args) => {
        const a = hostIntArg(args[0]!);
        const b = hostIntArg(args[1]!);
        if (symbol === "<#>" && (a === 0n || b === 0n)) return nullValue();
        return float64Value(Math.abs(Number(a) - Number(b)));
      },
      volatility: "immutable",
      traps: false,
      componentId: componentOf(name, ltArgs),
    });
    b.registerOperator({
      symbol,
      function: name,
      left: "band64",
      right: "band64",
      commutator: symbol,
    });
  }
  const distanceBound = (probe: Value) => {
    const q = Number(hostIntArg(probe));
    return (bound: Uint8Array) =>
      Math.max(
        0,
        Number(bandKey(bound.subarray(0, 8))) - q,
        q - Number(bandKey(bound.subarray(8))),
      );
  };
  b.registerGistOpclass("band64", {
    name: "band_ops",
    ordering: [
      { symbol: "<^>", right: "band64", prepare: distanceBound },
      { symbol: "<#>", right: "band64", prepare: distanceBound },
    ],
    canonicalUnion: true,
    predicateBounds: [
      {
        name: "band_lt",
        args: ltArgs,
        indexedArgs: [0],
        prepare: (_index, args) => {
          const q = hostIntArg(args[0]!);
          return (bound) => bandKey(bound.subarray(0, 8)) < q;
        },
      },
      {
        name: "band_near",
        args: nearArgs,
        indexedArgs: [0, 1],
        prepare: (_index, args) => {
          const q = Number(hostIntArg(args[0]!));
          // Deliberately admit an extra unit on either side. The exact call rechecks it.
          const limit = bandRadius(args[1]!) + 1;
          return (bound) =>
            Number(bandKey(bound.subarray(0, 8))) - q <= limit &&
            q - Number(bandKey(bound.subarray(8))) <= limit;
        },
      },
    ],
    // `=` is the type's own equality (builtin-registration.md §7 step 7d), so `b = q` and
    // EXCLUDE … (b WITH =) take the opclass.
    operators: [
      { symbol: "~=", right: "i64" },
      { symbol: "~=", right: "i64[]" },
      { symbol: "~", right: "i64" },
      { symbol: "~~", right: "i64" },
      { symbol: "~#", right: "i64" },
      { symbol: "=", right: "band64" },
    ],
    // A leaf's bound is [v, v]: its key twice.
    leafKey: (key) => {
      const out = new Uint8Array(key.length * 2);
      out.set(key, 0);
      out.set(key, key.length);
      return out;
    },
    union: (a, c) => {
      let lo = a.subarray(0, 8);
      let hi = a.subarray(8);
      if (lessBytes(c.subarray(0, 8), lo)) lo = c.subarray(0, 8);
      if (lessBytes(hi, c.subarray(8))) hi = c.subarray(8);
      const out = new Uint8Array(16);
      out.set(lo, 0);
      out.set(hi, 8);
      return out;
    },
    consistent: (bound, symbol, q) => {
      if (symbol === "=") {
        const v = hostIntArg(q);
        return bandKey(bound.subarray(0, 8)) <= v && v <= bandKey(bound.subarray(8));
      }
      const lo = bandOf(bandKey(bound.subarray(0, 8)));
      const hi = bandOf(bandKey(bound.subarray(8)));
      if (q.kind === "array") return hasBand(q, lo, hi);
      const band = intArg(q);
      return lo <= band && band <= hi;
    },
  });
  // A deliberately different encoding for the same column. Only leaves narrow the search.
  b.registerNamedGistOpclass("band64", {
    name: "band_eq_ops",
    ordering: [{ symbol: "<^>", right: "band64", prepare: () => null }],
    operators: [{ symbol: "=", right: "band64" }],
    leafKey: (key) => Uint8Array.of(1, ...key),
    union: () => Uint8Array.of(0),
    consistent: (bound, _symbol, q) =>
      bound[0] === 0 || bandKey(bound.subarray(1)) === hostIntArg(q),
  });
}

// wordsOf is a wordset body's words: its comma-separated parts, empty parts dropped.
function wordsOf(body: Uint8Array): Uint8Array[] {
  const out: Uint8Array[] = [];
  let start = 0;
  for (let i = 0; i <= body.length; i++) {
    if (i === body.length || body[i] === 0x2c) {
      if (i > start) out.push(body.slice(start, i));
      start = i + 1;
    }
  }
  return out;
}

// hasWord reports whether words holds w, byte for byte.
function hasWord(words: Uint8Array[], w: Uint8Array): boolean {
  return words.some((x) => x.length === w.length && x.every((c, i) => c === w[i]));
}

// registerWordset registers wordset, a varbytes type whose value is a set of words, written
// comma-separated ('red,blue'), with a GIN operator class of its own (builtin-registration.md §7 step
// 7e), last: `a @> b` (wordset_contains) holds when every word of b is in a, `a && b`
// (wordset_overlaps) when they share a word, and wordset_ops indexes each word as a term. The body is
// the text as written (no canonical order), so two spellings of one set are distinct values.
function registerWordset(b: EnvironmentBuilder): void {
  b.registerType({
    name: "wordset",
    componentId: LAYOUTS_COMPONENT_ID,
    input: textInput,
    output: textOutput,
  });
  b.registerFunction({
    name: "wordset_contains",
    argTypes: ["wordset", "wordset"],
    result: "bool",
    kernel: (_ctx, args) => {
      const a = wordsOf(hostBody(args[0]!));
      return boolValue(wordsOf(hostBody(args[1]!)).every((w) => hasWord(a, w)));
    },
    volatility: "immutable",
    componentId: componentOf("wordset_contains", ["wordset", "wordset"]),
  });
  b.registerOperator({
    symbol: "@>",
    function: "wordset_contains",
    left: "wordset",
    right: "wordset",
  });
  // The latter two operators share the overlap strategy on non-NULL inputs
  // but need ordinary evaluation for NULLs or volatile calls.
  for (const [symbol, name, strict, volatility] of [
    ["&&", "wordset_overlaps", true, "immutable"],
    ["&#", "wordset_or_null", false, "immutable"],
    ["&%", "wordset_volatile", true, "volatile"],
  ] as const) {
    b.registerFunction({
      name,
      argTypes: ["wordset", "wordset"],
      result: "bool",
      kernel: (_ctx, args) => {
        if (args[0]!.kind === "null" || args[1]!.kind === "null") return boolValue(true);
        const a = wordsOf(hostBody(args[0]!));
        return boolValue(wordsOf(hostBody(args[1]!)).some((w) => hasWord(a, w)));
      },
      strict,
      volatility,
      componentId: componentOf(name, ["wordset", "wordset"]),
    });
    b.registerOperator({
      symbol,
      function: name,
      left: "wordset",
      right: "wordset",
      commutator: symbol,
    });
  }
  const terms = (q: Value): Uint8Array[] => {
    const out: Uint8Array[] = [];
    if (q.kind === "array") {
      for (const v of q.elements) {
        if (v.kind === "text" && v.text !== "") out.push(textInput(v.text));
      }
    }
    return out;
  };
  for (const [symbol, name, reverse] of [
    ["?|", "wordset_any", false],
    ["|?", "wordset_any_rev", true],
  ] as const) {
    const left = reverse ? "text[]" : "wordset";
    const right = reverse ? "wordset" : "text[]";
    b.registerFunction({
      name,
      argTypes: [left, right],
      result: "bool",
      kernel: (_ctx, args) => {
        const words = wordsOf(hostBody(args[reverse ? 1 : 0]!));
        return boolValue(terms(args[reverse ? 0 : 1]!).some((w) => hasWord(words, w)));
      },
      volatility: "immutable",
      componentId: componentOf(name, [left, right]),
    });
    b.registerOperator({
      symbol,
      function: name,
      left,
      right,
      commutator: reverse ? "?|" : undefined,
    });
  }
  b.registerFunction({
    name: "wordset_words",
    argTypes: ["wordset"],
    result: "text[]",
    kernel: (_ctx, args) =>
      arrayValue(wordsOf(hostBody(args[0]!)).map((w) => textValue(textOutput(w)))),
    volatility: "immutable",
    componentId: componentOf("wordset_words", ["wordset"]),
  });
  b.registerOperator({ symbol: "%%", function: "wordset_words", right: "wordset", prefix: true });
  b.registerFunction({
    name: "wordset_matrix",
    argTypes: ["wordset"],
    result: "text[]",
    kernel: (_ctx, args) => {
      const words = wordsOf(hostBody(args[0]!)).map((w) => textValue(textOutput(w)));
      if (words.length === 0) return arrayValueWithShape([], [], []);
      const elements = words.flatMap((word, i) => [word, words[i + 1] ?? nullValue()]);
      return arrayValueWithShape([words.length, 2], [0, -1], elements);
    },
    volatility: "immutable",
    componentId: componentOf("wordset_matrix", ["wordset"]),
  });
  b.registerGinOpclass("wordset", {
    name: "wordset_ops",
    operators: [
      { symbol: "@>", right: "wordset" },
      { symbol: "&&", right: "wordset" },
      { symbol: "&#", right: "wordset" },
      { symbol: "&%", right: "wordset" },
      { symbol: "?|", right: "text[]" },
    ],
    extractValue: wordsOf,
    extractQuery: (symbol, q) => ({
      terms: symbol === "?|" ? terms(q) : wordsOf(hostBody(q)),
      mode: symbol === "@>" ? "all" : "any",
    }),
  });
}

// registerOrderedSet registers the ordered-set aggregates (builtin-registration.md §3.4 item 4;
// extensibility.md §4.2.11), after windowKernels(), in this order, all immutable with their component
// identities:
//
//   - sorted_first(ORDER BY anyelement) → anyelement, strict, no initial state: the first non-NULL
//     value in the WITHIN GROUP order (its step keeps the state);
//   - pct_disc(f64 ORDER BY i64) → i64, state i64[] (initial {}), strict, keepsInputs: the step
//     appends each value; the final is percentile_disc over the collected values — NULL for none,
//     22003 "percentile value p is not between 0 and 1" outside [0, 1], else the value at
//     max(ceil(p·N), 1) − 1;
//   - ordered_join(text ORDER BY text) → text, state text[] (initial {}), strict, keepsInputs: the
//     values joined by the direct argument, NULL for none;
//   - key_pairs(ORDER BY i64, text) → text, state text (initial the empty string), non-strict:
//     "x:s" per row, joined by ",", a NULL written NULL;
//   - hypo_rank(i64 ORDER BY i64) → i64, hypothetical, state i64[] (initial {}), strict, keepsInputs:
//     1 + the number of collected values less than the direct argument (rank's hypothetical row
//     under an ascending order);
//
// then the kernel sum_mark3(i64, i64, i64) → i64, immutable, non-strict: $1 + $2 + coalesce($3,
// 1000) (NULL when $1 or $2 is NULL; 22003 past i64), a FINALFUNC_EXTRA final for CREATE AGGREGATE.
function registerOrderedSet(b: EnvironmentBuilder): void {
  const elements = (v: Value): Value[] => (v.kind === "array" ? v.elements : []);
  const appendTo = (_ctx: HostContext, state: Value, args: Value[]): Value =>
    arrayValue([...elements(state), args[0]!]);
  const empty = arrayValue([]);
  const specs: HostAggregateSpec[] = [
    {
      name: "sorted_first",
      orderedSet: true,
      args: ["anyelement"],
      state: "anyelement",
      result: "anyelement",
      step: (_ctx, state) => state,
    },
    {
      name: "pct_disc",
      orderedSet: true,
      directArgs: ["f64"],
      args: ["i64"],
      state: "i64[]",
      result: "i64",
      step: appendTo,
      initial: empty,
      keepsInputs: true,
      orderedSetFinal: (_ctx, state, direct) => {
        const d = direct[0]!;
        const p = d.kind === "f64" ? d.value : 0;
        if (p < 0 || p > 1 || Number.isNaN(p)) {
          throw new EngineError(
            "numeric_value_out_of_range",
            `percentile value ${p} is not between 0 and 1`,
          );
        }
        const vals = elements(state);
        if (vals.length === 0) return nullValue();
        const i = Math.max(Math.ceil(p * vals.length), 1) - 1;
        return intValue(intArg(vals[i]!));
      },
    },
    {
      name: "ordered_join",
      orderedSet: true,
      directArgs: ["text"],
      args: ["text"],
      state: "text[]",
      result: "text",
      step: appendTo,
      initial: empty,
      keepsInputs: true,
      orderedSetFinal: (_ctx, state, direct) => {
        const vals = elements(state);
        if (vals.length === 0) return nullValue();
        const sep = textArg(direct[0]!);
        return textValue(vals.map(textArg).join(sep));
      },
    },
    {
      name: "key_pairs",
      orderedSet: true,
      args: ["i64", "text"],
      state: "text",
      result: "text",
      step: (_ctx, state, args) => {
        let s = textArg(state);
        const x = args[0]!.kind === "null" ? "NULL" : String(intArg(args[0]!));
        const t = args[1]!.kind === "null" ? "NULL" : textArg(args[1]!);
        if (s !== "") s += ",";
        return textValue(s + x + ":" + t);
      },
      initial: textValue(""),
      strict: false,
    },
    {
      name: "hypo_rank",
      orderedSet: true,
      directArgs: ["i64"],
      args: ["i64"],
      state: "i64[]",
      result: "i64",
      step: appendTo,
      initial: empty,
      keepsInputs: true,
      hypothetical: true,
      orderedSetFinal: (_ctx, state, direct) => {
        const h = intArg(direct[0]!);
        let rank = 1n;
        for (const v of elements(state)) if (intArg(v) < h) rank++;
        return intValue(rank);
      },
    },
  ];
  for (const a of specs) {
    b.registerAggregate({
      ...a,
      volatility: "immutable",
      componentId: componentOf(a.name, [...(a.directArgs ?? []), ...a.args]),
    });
  }
  const t = kernelType;
  b.registerKernel({
    name: LAYOUTS_KERNEL_PREFIX + "sum_mark3",
    args: [t("i64"), t("i64"), t("i64")],
    result: t("i64"),
    kernel: (_ctx, args) => {
      if (args[0]!.kind === "null" || args[1]!.kind === "null") return nullValue();
      const c = args[2]!.kind === "null" ? 1000n : intArg(args[2]!);
      const s = intArg(args[0]!) + intArg(args[1]!) + c;
      const s1 = intArg(args[0]!) + intArg(args[1]!);
      if (s1 < I64_MIN || s1 > I64_MAX || s < I64_MIN || s > I64_MAX) {
        throw new EngineError("numeric_value_out_of_range", "bigint out of range");
      }
      return intValue(s);
    },
    volatility: "immutable",
    strict: false,
  });
}

// registerPrefix registers the prefix operators (builtin-registration.md §3.4 item 2), after the
// kernels, in this order: the functions ord_neg(ord64) → ord64 (22003 for the least ord),
// hex_not(hex8) → hex8 (each byte complemented), flag_is(flag) → boolean and flag_isnt(flag) →
// boolean, all immutable with their component identities; then the operators `- ord64` (ord_neg),
// `~ hex8` (hex_not, PostgreSQL's `~inet` shape), `~ flag` (flag_isnt) and `!! flag` (flag_is,
// negator `~`, the match selectivity class).
function registerPrefix(b: EnvironmentBuilder): void {
  const fns: Fn[] = [
    {
      name: "ord_neg",
      args: ["ord64"],
      result: "ord64",
      kernel: (_ctx, args) => {
        const n = hostIntArg(args[0]!);
        if (n === I64_MIN)
          throw new EngineError("numeric_value_out_of_range", "ord64 out of range");
        return hostIntValue("ord64", -n);
      },
    },
    {
      name: "hex_not",
      args: ["hex8"],
      result: "hex8",
      kernel: (_ctx, args) => {
        const out = hostBody(args[0]!);
        for (let i = 0; i < out.length; i++) out[i] = ~out[i]! & 0xff;
        return hostValue("hex8", out);
      },
    },
    {
      name: "flag_is",
      args: ["flag"],
      result: "boolean",
      kernel: (_ctx, args) => boolValue(hostBoolArg(args[0]!)),
    },
    {
      name: "flag_isnt",
      args: ["flag"],
      result: "boolean",
      kernel: (_ctx, args) => boolValue(!hostBoolArg(args[0]!)),
    },
  ];
  for (const f of fns) {
    b.registerFunction({
      name: f.name,
      argTypes: f.args,
      result: f.result,
      kernel: f.kernel,
      volatility: "immutable",
      componentId: componentOf(f.name, f.args),
    });
  }
  b.registerOperator({ symbol: "-", function: "ord_neg", right: "ord64", prefix: true });
  b.registerOperator({ symbol: "~", function: "hex_not", right: "hex8", prefix: true });
  b.registerOperator({ symbol: "~", function: "flag_isnt", right: "flag", prefix: true });
  b.registerOperator({
    symbol: "!!",
    function: "flag_is",
    right: "flag",
    prefix: true,
    negator: "~",
    selectivity: "match",
  });
}

// registerAggregateExtras registers the aggregate extras (builtin-registration.md §3.4 item 3),
// after the prefix operators, in this order:
//
//   - the kernel nn_sum(i64, i64) → i64, immutable, non-strict: the sum with NULL as 0 (22003 past
//     i64), a non-strict transition for CREATE AGGREGATE;
//   - win_sum(i64) → i64, strict, no initial state: the sum; its moving implementation sums from the
//     moving state i64 (no initial state) and removes a row by subtracting it, except that its
//     inverse returns NULL for the value 3, forcing a refold;
//   - count_rows(*) → i64, initial 0: the row count, with a moving implementation (i64, initial 0)
//     whose inverse subtracts 1;
//   - collect(anycompatible) → anycompatiblearray, non-strict, keepsInputs, order-dependent: the
//     arguments in fold order, NULLs included, NULL over no rows (PostgreSQL's array_append as a
//     transition);
//   - nn_count(i64) → i64, non-strict, initial 0: the row count, NULL arguments included;
//   - coll_of(text) → text, stable: the state keeps the first argument; the final returns the call's
//     input collation (HostContext.collation);
//   - coll_of_imm(text) → text, immutable: the same, whose final's read is 38004;
//   - null_moving(i64) → i64: the sum, whose moving step (state i64, no initial state, inverse the
//     difference) returns NULL for a negative value (22004);
//   - last, the kernel array_append(anycompatiblearray, anycompatible) → anycompatiblearray,
//     immutable, non-strict, keeps inputs: PostgreSQL's array_append (a NULL array appends to an
//     empty one), the transition of a polymorphic CREATE AGGREGATE that charges its inputs to query
//     memory as array_agg does (builtin-registration.md §3.4 item 3); then the kernel
//     array_first(anycompatiblearray) → anycompatible, immutable and strict: the first element
//     (NULL for an empty array), a polymorphic aggregate's final function.
function registerAggregateExtras(b: EnvironmentBuilder): void {
  const t = kernelType;
  const bigintSum = (a: bigint, c: bigint): bigint => {
    const s = a + c;
    if (s < I64_MIN || s > I64_MAX) {
      throw new EngineError("numeric_value_out_of_range", "bigint out of range");
    }
    return s;
  };
  b.registerKernel({
    name: LAYOUTS_KERNEL_PREFIX + "nn_sum",
    args: [t("i64"), t("i64")],
    result: t("i64"),
    kernel: (_ctx, args) => intValue(bigintSum(intArg(args[0]!), intArg(args[1]!))),
    volatility: "immutable",
    strict: false,
  });
  const add = (_ctx: HostContext, state: Value, args: Value[]): Value =>
    intValue(bigintSum(intArg(state), intArg(args[0]!)));
  const sub = (_ctx: HostContext, state: Value, args: Value[]): Value => {
    if (intArg(args[0]!) === 3n) return nullValue(); // cannot remove 3: refold
    return intValue(intArg(state) - intArg(args[0]!));
  };
  const plusOne = (_ctx: HostContext, state: Value): Value => intValue(intArg(state) + 1n);
  const minusOne = (_ctx: HostContext, state: Value): Value => intValue(intArg(state) - 1n);
  const keepFirst = (_ctx: HostContext, state: Value): Value => state;
  const collName = (ctx: HostContext): Value => textValue(ctx.collation());
  const appendTo = (arr: Value, v: Value): Value =>
    arrayValue([...(arr.kind === "array" ? arr.elements : []), v]);
  const specs: HostAggregateSpec[] = [
    {
      name: "win_sum",
      args: ["i64"],
      state: "i64",
      result: "i64",
      step: add,
      movingState: "i64",
      movingStep: add,
      movingInverse: sub,
    },
    {
      name: "count_rows",
      args: [],
      state: "i64",
      result: "i64",
      step: plusOne,
      initial: intValue(0n),
      movingState: "i64",
      movingStep: plusOne,
      movingInverse: minusOne,
      movingInitial: intValue(0n),
    },
    {
      name: "collect",
      args: ["anycompatible"],
      state: "anycompatiblearray",
      result: "anycompatiblearray",
      step: (_ctx, state, args) => appendTo(state, args[0]!),
      strict: false,
      keepsInputs: true,
      orderDependent: true,
    },
    {
      name: "nn_count",
      args: ["i64"],
      state: "i64",
      result: "i64",
      step: plusOne,
      initial: intValue(0n),
      strict: false,
    },
    {
      name: "coll_of",
      args: ["text"],
      state: "text",
      result: "text",
      step: keepFirst,
      final: collName,
      volatility: "stable",
    },
    {
      name: "coll_of_imm",
      args: ["text"],
      state: "text",
      result: "text",
      step: keepFirst,
      final: collName,
    },
    {
      name: "null_moving",
      args: ["i64"],
      state: "i64",
      result: "i64",
      step: add,
      movingState: "i64",
      movingStep: (ctx, state, args) =>
        intArg(args[0]!) < 0n ? nullValue() : add(ctx, state, args),
      movingInverse: (_ctx, state, args) => intValue(intArg(state) - intArg(args[0]!)),
    },
  ];
  for (const a of specs) b.registerAggregate({ ...a, componentId: componentOf(a.name, a.args) });
  b.registerKernel({
    name: LAYOUTS_KERNEL_PREFIX + "array_append",
    args: [t("anycompatiblearray"), t("anycompatible")],
    result: t("anycompatiblearray"),
    kernel: (_ctx, args) => appendTo(args[0]!, args[1]!),
    volatility: "immutable",
    strict: false,
    keepsInputs: true,
  });
  b.registerKernel({
    name: LAYOUTS_KERNEL_PREFIX + "array_first",
    args: [t("anycompatiblearray")],
    result: t("anycompatible"),
    kernel: (_ctx, args) => {
      const a = args[0]!;
      return a.kind === "array" && a.elements.length > 0 ? a.elements[0]! : nullValue();
    },
    volatility: "immutable",
  });
}

// LAYOUTS_KERNEL_PREFIX qualifies the extension's kernel names: "jed.example/layouts.describe".
export const LAYOUTS_KERNEL_PREFIX = LAYOUTS_COMPONENT_ID + ".";

// kernels are the named kernels SQL binds with CREATE FUNCTION … LANGUAGE internal AS
// 'jed.example/layouts.<name>' (builtin-registration.md D12 item 1), registered last in this order:
//
//   - describe(anyelement) → text, immutable, non-strict, traps = false: the bound argument type as
//     describeType renders it, so one kernel serves every signature a definition gives it;
//   - int_sum(family:integer, family:integer) → i64, immutable: the sum (22003 past i64);
//   - label_of(enum ('sad', 'ok', 'happy')) → text, immutable, traps = false: "label:" and the label;
//   - later(enum ('sad', 'ok', 'happy'), the same) → the same enum, immutable, traps = false: the
//     later of its two labels, PostgreSQL's enum_larger;
//   - pair_text(composite (x i32, y text)) → text, immutable, traps = false: the row's text;
//   - twice(domain over i32) → i64, immutable, traps = false: twice the value;
//   - echo(text) → text, stable, traps = false, cost 3: its argument;
//   - prefix_all(text, text[]) → text, immutable, traps = false: the first argument and the array's
//     text, the shape of a VARIADIC text parameter;
//   - versioned(i64) → i64, immutable, traps = false, version 2: its argument.
function kernels(): KernelSpec[] {
  const t = kernelType;
  const name = (n: string): string => LAYOUTS_KERNEL_PREFIX + n;
  const I64_MAX = (1n << 63n) - 1n;
  const I64_MIN = -(1n << 63n);
  return [
    {
      name: name("describe"),
      args: [t("anyelement")],
      result: t("text"),
      kernel: (ctx) => textValue(describeType(ctx.argType(0))),
      volatility: "immutable",
      strict: false,
      traps: false,
    },
    {
      name: name("int_sum"),
      args: [t("family:integer"), t("family:integer")],
      result: t("i64"),
      kernel: (_ctx, args) => {
        const sum = intArg(args[0]!) + intArg(args[1]!);
        if (sum > I64_MAX || sum < I64_MIN) {
          throw new EngineError("numeric_value_out_of_range", "bigint out of range");
        }
        return intValue(sum);
      },
      volatility: "immutable",
    },
    {
      name: name("label_of"),
      args: [kernelEnum("sad", "ok", "happy")],
      result: t("text"),
      kernel: (_ctx, args) => textValue("label:" + render(args[0]!)),
      volatility: "immutable",
      traps: false,
    },
    {
      name: name("later"),
      args: [kernelEnum("sad", "ok", "happy"), kernelEnum("sad", "ok", "happy")],
      result: kernelEnum("sad", "ok", "happy"),
      kernel: (_ctx, args) => {
        const rank: Record<string, number> = { sad: 0, ok: 1, happy: 2 };
        return rank[render(args[1]!)]! > rank[render(args[0]!)]! ? args[1]! : args[0]!;
      },
      volatility: "immutable",
      traps: false,
    },
    {
      name: name("pair_text"),
      args: [kernelComposite({ name: "x", type: "i32" }, { name: "y", type: "text" })],
      result: t("text"),
      kernel: (_ctx, args) => textValue(render(args[0]!)),
      volatility: "immutable",
      traps: false,
    },
    {
      name: name("twice"),
      args: [kernelDomain("i32")],
      result: t("i64"),
      kernel: (_ctx, args) => intValue(2n * intArg(args[0]!)),
      volatility: "immutable",
      traps: false,
    },
    {
      name: name("echo"),
      args: [t("text")],
      result: t("text"),
      kernel: (_ctx, args) => args[0]!,
      volatility: "stable",
      traps: false,
      cost: 3n,
    },
    {
      name: name("prefix_all"),
      args: [t("text"), t("text[]")],
      result: t("text"),
      kernel: (_ctx, args) => textValue(render(args[0]!) + render(args[1]!)),
      volatility: "immutable",
      traps: false,
    },
    {
      name: name("versioned"),
      args: [t("i64")],
      result: t("i64"),
      kernel: (_ctx, args) => args[0]!,
      volatility: "immutable",
      traps: false,
      version: 2,
    },
  ];
}

// counted streams the rows row(1) … row(n), one per next.
function counted(n: bigint, row: (i: bigint) => Value[]): HostRows {
  let i = 0n;
  return {
    next: () => {
      if (i >= n) return null;
      i++;
      return row(i);
    },
  };
}

// recordRow is row i of rows_of for the call's declared columns (ctx.resultType()): column j is
// 10·i + j for an integer column, "r<i>c<j>" for text, whether i is even for boolean, NULL otherwise.
function recordRow(ctx: HostContext, i: bigint): Value[] {
  const rt = ctx.resultType();
  const out: Value[] = [];
  for (let j = 0; j < rt.numFields(); j++) {
    switch (rt.fieldType(j).name()) {
      case "i16":
      case "i32":
      case "i64":
        out.push(intValue(10n * i + BigInt(j)));
        break;
      case "text":
        out.push(textValue(`r${i}c${j}`));
        break;
      case "boolean":
        out.push(boolValue(i % 2n === 0n));
        break;
      default:
        out.push(nullValue());
    }
  }
  return out;
}

// setFunctions are the set-returning host functions (builtin-registration.md §3.4 item 1;
// extensibility.md §4.2.9), registered after kernels() in this order, all immutable with their
// component identities:
//
//   - series(i64, i64) → SETOF i64, cost 2: start … stop, ascending (none when start > stop), the
//     default row estimate (1000);
//   - pairs(i64) → TABLE(n i64, label text), ROWS 5: (i, '#i') for i in 1 … n;
//   - squares(i32) → TABLE(sq i64): i·i for i in 1 … n;
//   - rows_of(i64) → SETOF record: n rows of recordRow, so a call declares its columns;
//   - nullable_series(i64) → SETOF text, non-strict: 'v1' … 'vn', or one row 'null' for a NULL
//     argument;
//   - repeat_elem(anyelement, i64) → SETOF anyelement, non-strict: its first argument n times (no
//     rows for a NULL count);
//   - split_on(text, text) → SETOF text: the first argument's pieces between occurrences of the
//     separator. A prepare hook takes a constant separator once, charging 5 units; an empty separator
//     is 22023 (from the hook for a constant one, else at the call);
//   - bad_rows(i64) → SETOF i32: argument 1 gives a row of two values (22000), 2 the value 2^40
//     (22003), 3 a text value (22000), 4 the row 1 and then fails with 22012, anything else no rows.
function setFunctions(): HostFunctionSpec[] {
  const fn = (
    name: string,
    args: string[],
    result: string,
    setKernel: HostSetKernel,
  ): HostFunctionSpec => ({
    name,
    argTypes: args,
    result,
    setKernel,
    volatility: "immutable",
    componentId: componentOf(name, args),
  });
  const table = (
    name: string,
    args: string[],
    columns: HostColumn[],
    setKernel: HostSetKernel,
  ): HostFunctionSpec => ({
    name,
    argTypes: args,
    result: "record",
    columns,
    setKernel,
    volatility: "immutable",
    componentId: componentOf(name, args),
  });
  const text = (v: Value): string => (v.kind === "text" ? v.text : "");
  const splitSep = (sep: string): string => {
    if (sep === "") {
      throw new EngineError("invalid_parameter_value", "split_on: the separator is empty");
    }
    return sep;
  };
  return [
    {
      ...fn("series", ["i64", "i64"], "i64", (_ctx, a) => {
        const start = intArg(a[0]!);
        const stop = intArg(a[1]!);
        return counted(stop - start + 1n, (i) => [intValue(start + i - 1n)]);
      }),
      cost: 2n,
    },
    {
      ...table(
        "pairs",
        ["i64"],
        [
          { name: "n", type: "i64" },
          { name: "label", type: "text" },
        ],
        (_ctx, a) => counted(intArg(a[0]!), (i) => [intValue(i), textValue(`#${i}`)]),
      ),
      rows: 5n,
    },
    table("squares", ["i32"], [{ name: "sq", type: "i64" }], (_ctx, a) =>
      counted(intArg(a[0]!), (i) => [intValue(i * i)]),
    ),
    fn("rows_of", ["i64"], "record", (ctx, a) => counted(intArg(a[0]!), (i) => recordRow(ctx, i))),
    {
      ...fn("nullable_series", ["i64"], "text", (_ctx, a) => {
        if (a[0]!.kind === "null") return counted(1n, () => [textValue("null")]);
        return counted(intArg(a[0]!), (i) => [textValue(`v${i}`)]);
      }),
      strict: false,
    },
    {
      ...fn("repeat_elem", ["anyelement", "i64"], "anyelement", (_ctx, a) => {
        if (a[1]!.kind === "null") return null;
        return counted(intArg(a[1]!), () => [a[0]!]);
      }),
      strict: false,
    },
    {
      ...fn("split_on", ["text", "text"], "text", (ctx, a) => {
        let sep = ctx.prepared() as string | undefined;
        if (typeof sep !== "string") sep = splitSep(text(a[1]!));
        const parts = text(a[0]!).split(sep);
        return counted(BigInt(parts.length), (i) => [textValue(parts[Number(i) - 1]!)]);
      }),
      prepare: (ctx) => {
        const sep = ctx.constArg(1);
        if (sep === undefined || sep.kind === "null") return undefined;
        ctx.charge(5n);
        return splitSep(text(sep));
      },
    },
    fn("bad_rows", ["i64"], "i32", (_ctx, a) => {
      switch (intArg(a[0]!)) {
        case 1n:
          return counted(1n, () => [intValue(1n), intValue(2n)]);
        case 2n:
          return counted(1n, () => [intValue(1n << 40n)]);
        case 3n:
          return counted(1n, () => [textValue("x")]);
        case 4n: {
          let i = 0;
          return {
            next: () => {
              i++;
              if (i === 1) return [intValue(1n)];
              throw new EngineError("division_by_zero", "bad_rows: division by zero");
            },
          };
        }
      }
      return null;
    }),
  ];
}

// setKernels are the named set-returning kernels (builtin-registration.md §3.4 item 1, D12),
// registered after setFunctions() in this order, all immutable:
//
//   - series(i64, i64) → SETOF i64, cost 2, ROWS 10: series's rows;
//   - pairs(i64) → TABLE(n i64, label text): pairs's rows;
//   - rows_of(i64) → SETOF record: rows_of's rows.
function setKernels(): KernelSpec[] {
  const t = kernelType;
  const name = (n: string): string => LAYOUTS_KERNEL_PREFIX + n;
  return [
    {
      name: name("series"),
      args: [t("i64"), t("i64")],
      result: t("i64"),
      setKernel: (_ctx, a) => {
        const start = intArg(a[0]!);
        const stop = intArg(a[1]!);
        return counted(stop - start + 1n, (i) => [intValue(start + i - 1n)]);
      },
      volatility: "immutable",
      cost: 2n,
      rows: 10n,
    },
    {
      name: name("pairs"),
      args: [t("i64")],
      result: kernelComposite({ name: "n", type: "i64" }, { name: "label", type: "text" }),
      setKernel: (_ctx, a) => counted(intArg(a[0]!), (i) => [intValue(i), textValue(`#${i}`)]),
      volatility: "immutable",
    },
    {
      name: name("rows_of"),
      args: [t("i64")],
      result: t("record"),
      setKernel: (ctx, a) => counted(intArg(a[0]!), (i) => recordRow(ctx, i)),
      volatility: "immutable",
    },
  ];
}

// windowFunctions are the host window functions (builtin-registration.md §3.4 item 5;
// extensibility.md §4.2.10), registered after setKernels() in this order, all immutable with their
// component identities, not frame-sensitive unless stated:
//
//   - win_row_number() → i64: the current position + 1 (row_number);
//   - win_rank() → i64, cost 3: the current row's peer group's first position + 1 (rank);
//   - win_dense_rank() → i64: the number of peer groups through the current row's, kept as partition
//     state (dense_rank);
//   - win_lag(value anyelement, offset i64 DEFAULT 1) → anyelement: value at the current position −
//     offset, NULL outside the partition or for a NULL offset (lag);
//   - win_pos() → text: '<position>/<partition row count>';
//   - win_tail(anyelement) → anyelement: the value at the partition's last row;
//   - frame_sum(i64) → i64, frame-sensitive, cost 2: the sum of the frame's non-NULL values read
//     from its head, NULL for none (22003 past i64);
//   - frame_last(anyelement) → anyelement, frame-sensitive: the value at the frame's tail (last_value);
//   - frame_bounds() → text, frame-sensitive: '<start>..<end>', the frame's bounds before EXCLUDE;
//   - frame_peek() → i64: reads its frame bounds without declaring frame sensitivity (0A000);
//   - bad_window(i64) → i32, frame-sensitive: by its argument at the current row — 1 the value 2^40
//     (22003), 2 a text value (22000), 3 a read of argument 5 (22023), 4 a frame read seeking the
//     current row (22023), 5 rowsArePeers(−1, 0) (22023), 6 its own 22012 at the partition's second
//     row (the first gives 1), 7 a read of argument 5 whose error it ignores, returning 1 (22023
//     still), anything else the argument.
function windowFunctions(): HostFunctionSpec[] {
  const fn = (
    name: string,
    args: string[],
    result: string,
    windowKernel: HostWindowKernel,
  ): HostFunctionSpec => ({
    name,
    argTypes: args,
    result,
    windowKernel,
    volatility: "immutable",
    componentId: componentOf(name, args),
  });
  type DenseState = { group: number; rank: bigint };
  return [
    fn("win_row_number", [], "i64", (_ctx, w) => intValue(BigInt(w.currentPosition() + 1))),
    {
      ...fn("win_rank", [], "i64", (_ctx, w) => intValue(BigInt(w.peerGroup()[0] + 1))),
      cost: 3n,
    },
    fn("win_dense_rank", [], "i64", (_ctx, w) => {
      const start = w.peerGroup()[0];
      let st = w.partitionState() as DenseState | undefined;
      if (st === undefined) {
        st = { group: -1, rank: 0n };
        w.setPartitionState(st);
      }
      if (st.group !== start) {
        st.group = start;
        st.rank++;
      }
      return intValue(st.rank);
    }),
    {
      ...fn("win_lag", ["anyelement", "i64"], "anyelement", lagKernel),
      paramNames: ["value", "offset"],
      defaults: [intValue(1n)],
    },
    fn("win_pos", [], "text", (_ctx, w) =>
      textValue(`${w.currentPosition()}/${w.partitionRowCount()}`),
    ),
    fn(
      "win_tail",
      ["anyelement"],
      "anyelement",
      (_ctx, w) => w.argInPartition(0, 0, "tail") ?? nullValue(),
    ),
    { ...fn("frame_sum", ["i64"], "i64", frameSum), frameSensitive: true, cost: 2n },
    {
      ...fn(
        "frame_last",
        ["anyelement"],
        "anyelement",
        (_ctx, w) => w.argInFrame(0, 0, "tail") ?? nullValue(),
      ),
      frameSensitive: true,
    },
    {
      ...fn("frame_bounds", [], "text", (_ctx, w) => {
        const [start, end] = w.frameBounds();
        return textValue(`${start}..${end}`);
      }),
      frameSensitive: true,
    },
    fn("frame_peek", [], "i64", (_ctx, w) => intValue(BigInt(w.frameBounds()[0]))),
    {
      ...fn("bad_window", ["i64"], "i32", (_ctx, w) => {
        const a = w.argCurrent(0);
        switch (intArg(a)) {
          case 1n:
            return intValue(1n << 40n);
          case 2n:
            return textValue("x");
          case 3n:
            w.argCurrent(5);
            return nullValue();
          case 4n:
            w.argInFrame(0, 0, "current");
            return nullValue();
          case 5n:
            w.rowsArePeers(-1, 0);
            return nullValue();
          case 6n:
            if (w.currentPosition() === 1) {
              throw new EngineError("division_by_zero", "bad_window: division by zero");
            }
            return intValue(1n);
          case 7n:
            try {
              w.argCurrent(5);
            } catch {
              // ignored: the call fails with the accessor's error all the same
            }
            return intValue(1n);
        }
        return a;
      }),
      frameSensitive: true,
    },
  ];
}

// lagKernel is win_lag's and the lag kernel's value: the first argument at the current position
// minus the second, NULL outside the partition or for a NULL offset.
function lagKernel(_ctx: HostContext, w: HostWindow): Value {
  const off = w.argCurrent(1);
  if (off.kind === "null") return nullValue();
  return w.argInPartition(0, -Number(intArg(off)), "current") ?? nullValue();
}

// frameSum sums the frame's non-NULL i64 values, read from the frame's head; NULL when it has none.
function frameSum(_ctx: HostContext, w: HostWindow): Value {
  const I64_MAX = (1n << 63n) - 1n;
  const I64_MIN = -(1n << 63n);
  let sum = 0n;
  let seen = false;
  for (let i = 0; ; i++) {
    const v = w.argInFrame(0, i, "head");
    if (v === null) break;
    if (v.kind === "null") continue;
    sum += intArg(v);
    if (sum > I64_MAX || sum < I64_MIN) {
      throw new EngineError("numeric_value_out_of_range", "frame_sum: bigint out of range");
    }
    seen = true;
  }
  return seen ? intValue(sum) : nullValue();
}

// windowKernels are the named window kernels (builtin-registration.md §3.4 item 5, D12), registered
// after windowFunctions() in this order, all immutable:
//
//   - row_number() → i64: win_row_number's value;
//   - frame_sum(i64) → i64, frame-sensitive, cost 2: frame_sum's value;
//   - lag(anyelement, i64) → anyelement: win_lag's value.
function windowKernels(): KernelSpec[] {
  const t = kernelType;
  const name = (n: string): string => LAYOUTS_KERNEL_PREFIX + n;
  return [
    {
      name: name("row_number"),
      args: [],
      result: t("i64"),
      windowKernel: (_ctx, w) => intValue(BigInt(w.currentPosition() + 1)),
      volatility: "immutable",
    },
    {
      name: name("frame_sum"),
      args: [t("i64")],
      result: t("i64"),
      windowKernel: frameSum,
      volatility: "immutable",
      frameSensitive: true,
      cost: 2n,
    },
    {
      name: name("lag"),
      args: [t("anyelement"), t("i64")],
      result: t("anyelement"),
      windowKernel: lagKernel,
      volatility: "immutable",
    },
  ];
}
