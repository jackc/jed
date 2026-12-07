// jed's test extension for host layout classes (spec/design/host-types.md §11.1): one host type of
// each class a host may claim besides varbytes — ord16, ord32 and ord64 (the integer classes) and
// hex3, hex8 and hex16 (bytes(n)) — two varbytes types of the other kinds (icase, a custom key;
// opaque, not comparable, §2.3), and label, a varbytes type of the string category with an implicit
// cast to text (§2.4, §5.2, §5.3), with a few functions, casts and an operator, so the corpus can
// exercise every class's bytes, keys and plans and a host type's unification with a built-in one. It
// has no PostgreSQL counterpart. A port of impl/go/hostext/layouts: identical inputs, outputs and
// errors.
//
//   const b = new EnvironmentBuilder();
//   registerLayouts(b);
//   const env = b.build();

import type { EnvironmentBuilder } from "../environment.ts";
import { EngineError } from "../errors.ts";
import type { HostKernel } from "../extension.ts";
import { hostIntValue, hostValue } from "../host_type.ts";
import { byteaValue, intValue, textValue, type Value } from "../value.ts";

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

// intArg reads an integer argument.
function intArg(v: Value): bigint {
  return v.kind === "int" ? v.int : 0n;
}

// hostIntArg reads an integer-class host argument.
function hostIntArg(v: Value): bigint {
  return v.kind === "host" && v.body === undefined ? v.int : 0n;
}

type Fn = { name: string; args: string[]; result: string; kernel: HostKernel };

function functions(): Fn[] {
  const fs: Fn[] = [];
  const add = (name: string, args: string[], result: string, kernel: HostKernel): void => {
    fs.push({ name, args, result, kernel });
  };
  for (const name of ["ord16", "ord32", "ord64"]) {
    add(name, ["i64"], name, (args) => hostIntValue(name, intArg(args[0]!)));
    add("ord_value", [name], "i64", (args) => intValue(hostIntArg(args[0]!)));
  }
  add("ord_add", ["ord64", "i64"], "ord64", (args) => {
    const s = hostIntArg(args[0]!) + intArg(args[1]!);
    if (s < I64_MIN || s > I64_MAX) {
      throw new EngineError("numeric_value_out_of_range", "ord64 out of range");
    }
    return hostIntValue("ord64", s);
  });
  for (const name of ["hex3", "hex8", "hex16"]) {
    add(name, ["bytea"], name, (args) => {
      const v = args[0]!;
      return hostValue(name, v.kind === "bytea" ? v.bytes.slice() : new Uint8Array(0));
    });
    add("hex_bytes", [name], "bytea", (args) => {
      const v = args[0]!;
      return byteaValue(
        v.kind === "host" && v.body !== undefined ? v.body.slice() : new Uint8Array(0),
      );
    });
  }
  add("label_text", ["label"], "text", (args) => {
    const v = args[0]!;
    return textValue(
      textOutput(v.kind === "host" && v.body !== undefined ? v.body : new Uint8Array(0)),
    );
  });
  return fs;
}

// registerLayouts adds the nine types, their functions, the i64/ord64 casts, the implicit label → text
// cast and `ord64 + i64` to b.
// Throws an EngineError when a registration is rejected.
export function registerLayouts(b: EnvironmentBuilder): EnvironmentBuilder {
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
  for (const f of functions()) {
    b.registerFunction({
      name: f.name,
      argTypes: f.args,
      result: f.result,
      kernel: f.kernel,
      volatility: "immutable",
      crossCore: true,
      componentId: `${LAYOUTS_COMPONENT_ID}/${f.name}(${f.args.join(",")})`,
    });
  }
  b.registerCast({ source: "i64", target: "ord64", function: "ord64", context: "assignment" });
  b.registerCast({ source: "ord64", target: "i64", function: "ord_value", context: "explicit" });
  b.registerCast({ source: "label", target: "text", function: "label_text", context: "implicit" });
  b.registerOperator({ symbol: "+", function: "ord_add", left: "ord64", right: "i64" });
  return b;
}
