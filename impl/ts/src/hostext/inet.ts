// jed's worked example of a host type extension: PostgreSQL's inet and cidr network address types,
// with their functions, operators, casts and a GiST operator class, built only on the public
// host-type surface (spec/design/host-types.md §11). A port of impl/go/hostext/inet: identical
// bodies, outputs, errors and GiST bounds.
//
// Register it on an environment before opening a database that uses it:
//
//   const b = new EnvironmentBuilder();
//   registerInet(b);
//   const env = b.build();

import type { EnvironmentBuilder } from "../environment.ts";
import { EngineError } from "../errors.ts";
import type { HostKernel } from "../extension.ts";
import { hostValue } from "../host_type.ts";
import { boolValue, intValue, textValue, type Value } from "../value.ts";
import {
  Addr,
  addressOK,
  bitncmp,
  bitncommon,
  cidrNtop,
  cidrPtonV4,
  cidrPtonV6,
  Cstr,
  decode,
  FAMILY_V4,
  FAMILY_V6,
  maskBytes,
  netNtop,
  netPtonV4,
} from "./inet_addr.ts";

// INET_COMPONENT_ID is the component identity recorded for both types and every function.
export const INET_COMPONENT_ID = "jed.example/inet";

// NETWORK_OPS are the five containment/overlap operators, the functions behind them, and each one's
// commutator (PostgreSQL's pg_operator: << and >> commute, as do <<= and >>=; && commutes with
// itself).
const NETWORK_OPS: readonly { symbol: string; fn: string; commutator: string }[] = [
  { symbol: "<<", fn: "network_sub", commutator: ">>" },
  { symbol: "<<=", fn: "network_subeq", commutator: ">>=" },
  { symbol: ">>", fn: "network_sup", commutator: "<<" },
  { symbol: ">>=", fn: "network_supeq", commutator: "<<=" },
  { symbol: "&&", fn: "network_overlap", commutator: "&&" },
];

// registerInet adds the inet and cidr types, their functions, casts, operators and the inet_ops GiST
// operator class to b, under the one component INET_COMPONENT_ID (EnvironmentBuilder.component).
// Throws an EngineError when a registration is rejected.
export function registerInet(b: EnvironmentBuilder): EnvironmentBuilder {
  return b.component(INET_COMPONENT_ID, register);
}

function register(b: EnvironmentBuilder): void {
  // Both types are of PostgreSQL's network category I, and inet is its preferred type
  // (host-types.md §2.4, §11).
  b.registerType({
    name: "inet",
    componentId: INET_COMPONENT_ID,
    input: (text) => input(text, false),
    output: (body) => output(body, false),
    category: "I",
    preferred: true,
  });
  b.registerType({
    name: "cidr",
    componentId: INET_COMPONENT_ID,
    input: (text) => input(text, true),
    output: (body) => output(body, true),
    category: "I",
  });
  for (const f of functions()) {
    b.registerFunction({
      name: f.name,
      argTypes: f.args,
      result: f.result,
      kernel: f.kernel,
      volatility: "immutable",
      componentId: `${INET_COMPONENT_ID}/${f.name}(${f.args.join(",")})`,
    });
  }
  for (const c of [
    { source: "cidr", target: "inet", function: "inet", context: "implicit" },
    { source: "inet", target: "cidr", function: "cidr", context: "assignment" },
    { source: "inet", target: "text", function: "text", context: "explicit" },
    { source: "cidr", target: "text", function: "text", context: "explicit" },
  ] as const) {
    b.registerCast(c);
  }
  const pairs: [string, string][] = [
    ["inet", "inet"],
    ["cidr", "inet"],
    ["inet", "cidr"],
    ["cidr", "cidr"],
  ];
  // Each operator declares PostgreSQL's commutator for it. A commutator must be registered before the
  // operator naming it (registration then links the pair both ways), so the later of each pair
  // declares it: NETWORK_OPS lists << and <<= before >> and >>=, and && over (inet, cidr) follows &&
  // over (cidr, inet), whose pair comes first; && over one type commutes with itself.
  const registered = new Set<string>();
  for (const [left, right] of pairs) {
    for (const o of NETWORK_OPS) {
      const declare =
        registered.has(`${o.commutator} ${right} ${left}`) ||
        (o.commutator === o.symbol && left === right);
      b.registerOperator({
        symbol: o.symbol,
        function: o.fn,
        left,
        right,
        ...(declare ? { commutator: o.commutator } : {}),
      });
      registered.add(`${o.symbol} ${left} ${right}`);
    }
  }
  for (const o of [
    { symbol: "+", function: "inetpl", left: "inet", right: "i64" },
    { symbol: "+", function: "int8pl_inet", left: "i64", right: "inet", commutator: "+" },
    { symbol: "-", function: "inetmi_int8", left: "inet", right: "i64" },
    { symbol: "-", function: "inetmi", left: "inet", right: "inet" },
  ]) {
    b.registerOperator(o);
  }
  for (const t of ["inet", "cidr"]) {
    const operators: { symbol: string; right: string }[] = [];
    for (const right of ["inet", "cidr"]) {
      for (const o of NETWORK_OPS) operators.push({ symbol: o.symbol, right });
    }
    b.registerGistOpclass(t, {
      name: "inet_ops",
      operators,
      leafKey,
      union,
      canonicalUnion: true,
      consistent,
    });
  }
}

// ---- input / output ---------------------------------------------------------------------------

const encoder = new TextEncoder();

// input is network_in.
function input(text: string, isCidr: boolean): Uint8Array {
  const typ = isCidr ? "cidr" : "inet";
  const src = new Cstr(encoder.encode(text));
  const a = new Addr();
  let bits: number;
  if (text.includes(":")) {
    a.family = FAMILY_V6;
    bits = cidrPtonV6(src, a.ip);
  } else {
    a.family = FAMILY_V4;
    bits = isCidr ? cidrPtonV4(src, a.ip.subarray(0, 4)) : netPtonV4(src, a.ip.subarray(0, 4));
  }
  if (bits < 0 || bits > a.maxbits()) {
    throw new EngineError(
      "invalid_text_representation",
      `invalid input syntax for type ${typ}: "${text}"`,
    );
  }
  if (isCidr && !addressOK(a.bytes(), bits)) {
    const err = new EngineError("invalid_text_representation", `invalid cidr value: "${text}"`);
    err.detail = "Value has bits set to right of mask.";
    throw err;
  }
  a.bits = bits;
  return a.body();
}

// output is network_out.
function output(body: Uint8Array, isCidr: boolean): string {
  const a = decode(body);
  if (a === null) return "";
  let s = netNtop(a.family, a.bytes(), a.bits);
  if (isCidr && !s.includes("/")) s += `/${a.bits}`;
  return s;
}

// ---- GiST opclass -----------------------------------------------------------------------------

// A bound is `family ‖ bits ‖ prefix`: the leading bits shared by every network under it, its bytes
// masked past bits. Family 0 (with bits 0) covers both families (host-types.md §11).

// leafKey is a row's bound: its own network.
function leafKey(body: Uint8Array): Uint8Array {
  const a = decode(body);
  if (a === null) return new Uint8Array([0, 0]);
  return boundOf(a.family, a.bits, a.bytes());
}

function boundOf(family: number, bits: number, ip: Uint8Array): Uint8Array {
  const n = Math.trunc((bits + 7) / 8);
  const out = new Uint8Array(2 + n);
  out[0] = family;
  out[1] = bits;
  out.set(maskBytes(ip.subarray(0, n), bits), 2);
  return out;
}

// union keeps the prefix two bounds share.
function union(x: Uint8Array, y: Uint8Array): Uint8Array {
  if (x.length < 2 || y.length < 2 || x[0] === 0 || y[0] === 0 || x[0] !== y[0]) {
    return new Uint8Array([0, 0]);
  }
  let n = Math.min(x[1]!, y[1]!);
  n = bitncommon(padded(x.subarray(2), n), padded(y.subarray(2), n), n);
  return boundOf(x[0]!, n, padded(x.subarray(2), n));
}

// padded returns p extended with zero bytes to hold bits bits.
function padded(p: Uint8Array, bits: number): Uint8Array {
  const need = Math.trunc((bits + 7) / 8);
  if (p.length >= need) return p;
  const out = new Uint8Array(need);
  out.set(p);
  return out;
}

// consistent reports whether a row under bound could satisfy `row SYMBOL query` for any of the five
// operators: same family, and bound and query agree on their first min(bound bits, query bits) bits.
function consistent(bound: Uint8Array, _symbol: string, query: Value): boolean {
  if (bound.length < 2 || bound[0] === 0) return true;
  if (query.kind !== "host" || query.body === undefined) return true;
  const q = decode(query.body);
  if (q === null) return true;
  if (bound[0] !== q.family) return false;
  const n = Math.min(bound[1]!, q.bits);
  return bitncmp(padded(bound.subarray(2), n), q.bytes(), n) === 0;
}

// ---- functions ----------------------------------------------------------------------------------

// The SQL functions, ported from PostgreSQL's network.c. Every function is strict (jed never passes
// a NULL to a host kernel), immutable and cross-core.

type Fn = { name: string; args: string[]; result: string; kernel: HostKernel };

// arg decodes a host argument (always a well-formed inet or cidr body).
function arg(v: Value): Addr {
  return (v.kind === "host" && v.body !== undefined ? decode(v.body) : null) ?? new Addr();
}

// intArg reads an integer argument.
function intArg(v: Value): bigint {
  return v.kind === "int" ? v.int : 0n;
}

function hostOf(typ: string, a: Addr): Value {
  return hostValue(typ, a.body());
}

// boolOp wraps a family-checked binary predicate: different families are never related.
function boolOp(f: (a: Addr, b: Addr) => boolean): HostKernel {
  return (_ctx, args) => {
    const a = arg(args[0]!);
    const b = arg(args[1]!);
    if (a.family !== b.family) return boolValue(false);
    return boolValue(f(a, b));
  };
}

// setMasklen is cidr_set_masklen_internal: the address masked to bits.
function setMasklen(a: Addr, bits: number): Addr {
  const d = new Addr();
  d.family = a.family;
  d.bits = bits;
  d.ip.set(maskBytes(a.bytes(), bits));
  return d;
}

function outOfRange(): EngineError {
  return new EngineError("numeric_value_out_of_range", "result is out of range");
}

// inetpl is internal_inetpl: the address plus addend, keeping the mask length. addend is an i64.
function inetpl(a: Addr, addend: bigint): Value {
  const d = a.copy();
  let carry = 0;
  for (let k = a.size() - 1; k >= 0; k--) {
    carry = a.ip[k]! + Number(addend & 0xffn) + carry;
    d.ip[k] = carry & 0xff;
    carry >>= 8;
    // addend &^= 0xff; addend /= 0x100 — an arithmetic shift of the two's complement i64.
    addend >>= 8n;
  }
  if (!((addend === 0n && carry === 0) || (addend === -1n && carry === 1))) throw outOfRange();
  return hostOf("inet", d);
}

// inetmi is network.c's inetmi: the difference of two addresses as an i64.
function inetmi(a: Addr, b: Addr): Value {
  if (a.family !== b.family) {
    throw new EngineError(
      "invalid_parameter_value",
      "cannot subtract inet values of different sizes",
    );
  }
  let res = 0n;
  let carry = 1;
  let byteN = 0;
  for (let k = a.size() - 1; k >= 0; k--) {
    carry = a.ip[k]! + (~b.ip[k]! & 0xff) + carry;
    const lobyte = carry & 0xff;
    if (byteN < 8) {
      res = BigInt.asIntN(64, res | (BigInt(lobyte) << BigInt(byteN * 8)));
    } else if ((res < 0n && lobyte !== 0xff) || (res >= 0n && lobyte !== 0)) {
      throw outOfRange();
    }
    carry >>= 8;
    byteN++;
  }
  if (carry === 0 && byteN < 8) res = BigInt.asIntN(64, res | (-1n << BigInt(byteN * 8)));
  return intValue(res);
}

function functions(): Fn[] {
  const fs: Fn[] = [];
  const add = (name: string, args: string[], result: string, kernel: HostKernel): void => {
    fs.push({ name, args, result, kernel });
  };
  for (const t of ["inet", "cidr"]) {
    const cidr = t === "cidr";
    add("abbrev", [t], "text", (_ctx, args) => {
      const a = arg(args[0]!);
      return textValue(
        cidr ? cidrNtop(a.family, a.bytes(), a.bits) : netNtop(a.family, a.bytes(), a.bits),
      );
    });
    // text: network_show — the whole address, always with /bits.
    add("text", [t], "text", (_ctx, args) => {
      const a = arg(args[0]!);
      return textValue(`${netNtop(a.family, a.bytes(), a.maxbits())}/${a.bits}`);
    });
    add("set_masklen", [t, "i32"], t, (_ctx, args) => {
      const a = arg(args[0]!);
      let bits = Number(intArg(args[1]!));
      if (bits === -1) bits = a.maxbits();
      if (bits < 0 || bits > a.maxbits()) {
        throw new EngineError("invalid_parameter_value", `invalid mask length: ${bits}`);
      }
      if (cidr) return hostOf("cidr", setMasklen(a, bits));
      a.bits = bits;
      return hostOf("inet", a);
    });
  }
  add("broadcast", ["inet"], "inet", (_ctx, args) => {
    const a = arg(args[0]!);
    let bits = a.bits;
    for (let k = 0; k < a.size(); k++) {
      let mask: number;
      if (bits >= 8) {
        mask = 0;
        bits -= 8;
      } else if (bits === 0) {
        mask = 0xff;
      } else {
        mask = 0xff >> bits;
        bits = 0;
      }
      a.ip[k]! |= mask;
    }
    return hostOf("inet", a);
  });
  add("family", ["inet"], "i32", (_ctx, args) =>
    intValue(arg(args[0]!).family === FAMILY_V4 ? 4n : 6n),
  );
  // host: the whole address, never a mask.
  add("host", ["inet"], "text", (_ctx, args) => {
    const a = arg(args[0]!);
    return textValue(netNtop(a.family, a.bytes(), a.maxbits()));
  });
  add("hostmask", ["inet"], "inet", (_ctx, args) => {
    const a = arg(args[0]!);
    const d = new Addr();
    d.family = a.family;
    let bits = a.maxbits() - a.bits;
    for (let k = a.size() - 1; bits > 0; k--) {
      if (bits >= 8) {
        d.ip[k] = 0xff;
        bits -= 8;
      } else {
        d.ip[k] = 0xff >> (8 - bits);
        bits = 0;
      }
    }
    d.bits = a.maxbits();
    return hostOf("inet", d);
  });
  add("netmask", ["inet"], "inet", (_ctx, args) => {
    const a = arg(args[0]!);
    const d = new Addr();
    d.family = a.family;
    let bits = a.bits;
    for (let k = 0; bits > 0; k++) {
      if (bits >= 8) {
        d.ip[k] = 0xff;
        bits -= 8;
      } else {
        d.ip[k] = (0xff << (8 - bits)) & 0xff;
        bits = 0;
      }
    }
    d.bits = a.maxbits();
    return hostOf("inet", d);
  });
  add("masklen", ["inet"], "i32", (_ctx, args) => intValue(BigInt(arg(args[0]!).bits)));
  add("network", ["inet"], "cidr", (_ctx, args) => {
    const a = arg(args[0]!);
    return hostOf("cidr", setMasklen(a, a.bits));
  });
  add("inet_merge", ["inet", "inet"], "cidr", (_ctx, args) => {
    const a = arg(args[0]!);
    const b = arg(args[1]!);
    if (a.family !== b.family) {
      throw new EngineError(
        "invalid_parameter_value",
        "cannot merge addresses from different families",
      );
    }
    const n = Math.min(a.bits, b.bits);
    return hostOf("cidr", setMasklen(a, bitncommon(a.bytes(), b.bytes(), n)));
  });
  add("inet_same_family", ["inet", "inet"], "bool", (_ctx, args) =>
    boolValue(arg(args[0]!).family === arg(args[1]!).family),
  );
  // The cast functions: cidr(inet) is inet_to_cidr; inet(cidr) relabels (PostgreSQL's binary
  // coercion), since a cidr's body is already a valid inet body.
  add("cidr", ["inet"], "cidr", (_ctx, args) => {
    const a = arg(args[0]!);
    return hostOf("cidr", setMasklen(a, a.bits));
  });
  add("inet", ["cidr"], "inet", (_ctx, args) => {
    const v = args[0]!;
    return hostValue("inet", (v.kind === "host" ? v.body : undefined) ?? new Uint8Array(0));
  });
  // The operator functions, over every inet/cidr operand pair so a cidr column is indexable without
  // a cast.
  for (const l of ["inet", "cidr"]) {
    for (const r of ["inet", "cidr"]) {
      add(
        "network_sub",
        [l, r],
        "bool",
        boolOp((a, b) => a.bits > b.bits && bitncmp(a.bytes(), b.bytes(), b.bits) === 0),
      );
      add(
        "network_subeq",
        [l, r],
        "bool",
        boolOp((a, b) => a.bits >= b.bits && bitncmp(a.bytes(), b.bytes(), b.bits) === 0),
      );
      add(
        "network_sup",
        [l, r],
        "bool",
        boolOp((a, b) => a.bits < b.bits && bitncmp(a.bytes(), b.bytes(), a.bits) === 0),
      );
      add(
        "network_supeq",
        [l, r],
        "bool",
        boolOp((a, b) => a.bits <= b.bits && bitncmp(a.bytes(), b.bytes(), a.bits) === 0),
      );
      add(
        "network_overlap",
        [l, r],
        "bool",
        boolOp((a, b) => bitncmp(a.bytes(), b.bytes(), Math.min(a.bits, b.bits)) === 0),
      );
    }
  }
  add("inetpl", ["inet", "i64"], "inet", (_ctx, args) => inetpl(arg(args[0]!), intArg(args[1]!)));
  add("int8pl_inet", ["i64", "inet"], "inet", (_ctx, args) =>
    inetpl(arg(args[1]!), intArg(args[0]!)),
  );
  // PostgreSQL negates in two's complement: -minimum is minimum.
  add("inetmi_int8", ["inet", "i64"], "inet", (_ctx, args) =>
    inetpl(arg(args[0]!), BigInt.asIntN(64, -intArg(args[1]!))),
  );
  add("inetmi", ["inet", "inet"], "i64", (_ctx, args) => inetmi(arg(args[0]!), arg(args[1]!)));
  return fs;
}
