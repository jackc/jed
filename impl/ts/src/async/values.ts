// Application conversions live outside the synchronous core and the worker's exact wire format.
import { checkArrayRank } from "../array_shape.ts";
import { hostOutput } from "../host_type.ts";
import { Decimal } from "../decimal.ts";
import { engineError } from "../errors.ts";
import { toValue, valueToJs } from "../ergonomic.ts";
import { parsePreservingJson, type JsonNode } from "../json.ts";
import {
  arrayValueWithShape,
  float64Value,
  textValue,
  timestamptzValue,
  type Value,
} from "../value.ts";
import { TransportError } from "./errors.ts";
import { encodeValues, measureValues, WireBudget } from "./wire.ts";

export type JsonValue =
  | null
  | boolean
  | number
  | string
  | Decimal
  | readonly JsonValue[]
  | { readonly [key: string]: JsonValue };
export type JsValue = JsonValue | bigint | Uint8Array | JsValue[];
export type Row = Record<string, JsValue>;
export type Param =
  | null
  | undefined
  | boolean
  | number
  | bigint
  | string
  | Uint8Array
  | Decimal
  | Date
  | JsonParam
  | Value
  | readonly Param[];

class JsonParam {
  readonly #value: JsonValue;
  constructor(value: JsonValue) {
    this.#value = value;
  }
  encode(budget: WireBudget): string {
    return jsonText(this.#value, budget);
  }
}

/** Bind a JSON document, including a JSON null or array, to a json or jsonb parameter. */
export function json(value: JsonValue): JsonParam {
  return new JsonParam(value);
}

// Keep numeric tokens exact even for Decimal, whose normal toJSON returns a string.
// Charge before joining fragments, including repeated references in an input graph.
function jsonText(value: JsonValue, budget: WireBudget): string {
  const out: string[] = [];
  const parents = new Set<object>();
  function push(s: string) {
    budget.reserve(2 * s.length);
    out.push(s);
  }
  function write(v: JsonValue) {
    if (v instanceof Decimal) {
      push(v.toString());
    } else if (
      v === null ||
      typeof v === "string" ||
      typeof v === "boolean" ||
      Number.isFinite(v)
    ) {
      if (typeof v === "string" && v.length > budget.remaining / 2)
        throw new TransportError("RESULT_TOO_LARGE", "JSON string exceeds the request limit");
      push(JSON.stringify(v));
    } else if (
      typeof v === "object" &&
      (Array.isArray(v) ||
        Object.getPrototypeOf(v) === Object.prototype ||
        Object.getPrototypeOf(v) === null)
    ) {
      if (parents.has(v) || parents.size >= 256)
        throw new TypeError("cyclic or too deeply nested JSON parameter");
      parents.add(v);
      if (Array.isArray(v)) {
        push("[");
        for (let i = 0; i < v.length; i++) {
          if (i) push(",");
          write(v[i]);
        }
        push("]");
      } else {
        push("{");
        let first = true;
        for (const key in v) {
          if (!Object.hasOwn(v, key)) continue;
          if (!first) push(",");
          first = false;
          write(key);
          push(":");
          write((v as Record<string, JsonValue>)[key]);
        }
        push("}");
      }
      parents.delete(v);
    } else throw new TypeError("expected a finite JSON value");
  }
  write(value);
  return out.join("");
}

function bindScalar(param: Exclude<Param, readonly Param[]>, budget: WireBudget): Value {
  if (typeof param === "number" && !Number.isSafeInteger(param)) return float64Value(param);
  if (param instanceof Date) {
    const ms = param.getTime();
    if (!Number.isFinite(ms)) throw new RangeError("invalid Date parameter");
    return timestamptzValue(BigInt(ms) * 1000n);
  }
  if (param instanceof JsonParam) return textValue(param.encode(budget));
  return toValue(param);
}

function scalar(param: Exclude<Param, readonly Param[]>, budget: WireBudget): Value {
  const value = bindScalar(param, budget);
  try {
    measureValues([value], budget);
  } catch (error) {
    // A caller's object may have a kind field without being a valid tagged Value.
    if (
      error instanceof TransportError &&
      error.code === "PROTOCOL" &&
      typeof param === "object" &&
      param !== null &&
      "kind" in param
    ) {
      throw engineError(
        "datatype_mismatch",
        "invalid tagged value. Use json(value) for a JSON document",
      );
    }
    throw error;
  }
  return value;
}

function arrayParam(input: readonly Param[], budget: WireBudget): Value {
  const dims: number[] = [];
  const elements: Value[] = [];
  const parents = new Set<readonly Param[]>();
  const mismatch = () =>
    engineError("array_subscript_error", "multidimensional arrays must have matching dimensions");
  function visit(items: readonly Param[], depth: number) {
    if (parents.has(items)) throw new TransportError("PROTOCOL", "cyclic bind parameter");
    checkArrayRank(depth + 1);
    if (dims[depth] !== undefined && dims[depth] !== items.length) throw mismatch();
    budget.reserve(128 + items.length * 8);
    parents.add(items);
    dims[depth] = items.length;
    const nested = Array.isArray(items[0]);
    for (const item of items) {
      if (Array.isArray(item) !== nested) throw mismatch();
      if (Array.isArray(item)) {
        if (elements.length && dims.length === depth + 1) throw mismatch();
        visit(item, depth + 1);
      } else {
        if (dims.length !== depth + 1) throw mismatch();
        elements.push(scalar(item as Exclude<Param, readonly Param[]>, budget));
      }
    }
    parents.delete(items);
  }
  visit(input, 0);
  return arrayValueWithShape(
    elements.length ? dims : [],
    elements.length ? dims.map(() => 1) : [],
    elements,
  );
}

export function encodeParams(params: readonly Param[], budget: WireBudget) {
  if (!Array.isArray(params)) throw new TypeError("expected an array of SQL parameters");
  const preflight = new WireBudget(budget.remaining);
  preflight.reserve(32 + params.length * 8);
  const values: Value[] = [];
  for (const p of params) {
    if (Array.isArray(p)) values.push(arrayParam(p, preflight));
    else values.push(scalar(p, preflight));
  }
  return encodeValues(values, budget);
}

function jsonResult(node: JsonNode, budget: WireBudget): JsonValue {
  budget.reserve(16);
  switch (node.kind) {
    case "null":
      return null;
    case "bool":
      return node.value;
    case "string":
      budget.reserve(node.value.length * 2);
      return node.value;
    case "number": {
      const d = node.dec;
      budget.reserve(32 + d.limbs.length * 8);
      // Avoid expanding a short token like 1e-16000 into thousands of leading zeros
      // when no finite nonzero binary64 can round-trip its decimal value.
      if (d.isZero()) return 0;
      const exponent = d.precision() - 1 - d.scale;
      if (exponent < -324 || exponent > 308) return d;
      const number = Number(d.render());
      return Number.isFinite(number) && d.cmpValue(Decimal.parse(String(number))) === 0
        ? number
        : d;
    }
    case "array":
      return node.elements.map((v) => jsonResult(v, budget));
    case "object": {
      const out: Record<string, JsonValue> = {};
      for (const { key, value } of node.members) {
        budget.reserve(32 + key.length * 2);
        Object.defineProperty(out, key, {
          value: jsonResult(value, budget),
          configurable: true,
          writable: true,
          enumerable: true,
        });
      }
      return out;
    }
  }
}

function native(value: Value, budget: WireBudget): JsValue {
  switch (value.kind) {
    case "decimal":
      budget.reserve(40 + value.dec.limbs.length * 8);
      return value.dec;
    case "json":
      return jsonResult(
        parsePreservingJson(value.text, (bytes) => budget.reserve(bytes)),
        budget,
      );
    case "jsonb":
      return jsonResult(value.node, budget);
    case "array": {
      let i = 0;
      const dimension = (depth: number): JsValue[] => {
        const length = value.dims[depth] ?? 0;
        budget.reserve(32 + 8 * length);
        const result: JsValue[] = [];
        for (let j = 0; j < length; j++)
          result.push(
            depth + 1 < value.dims.length
              ? dimension(depth + 1)
              : native(value.elements[i++], budget),
          );
        return result;
      };
      return dimension(0);
    }
    case "null":
    case "bool":
    case "int":
    case "f32":
    case "f64":
      budget.reserve(8);
      break;
    case "text":
    case "bpchar":
      budget.reserve(value.text.length * 2);
      break;
    case "bytea":
      budget.reserve(value.bytes.byteLength);
      break;
    default:
      budget.reserve(2 * renderedChars(value, Math.floor(budget.remaining / 2)));
  }
  return valueToJs(value);
}

export function objectRow(names: string[], values: Value[], budget: WireBudget): Row {
  budget.reserve(32 + names.length * 16);
  const row: Row = {};
  for (let i = 0; i < names.length; i++) {
    const key = names[i];
    budget.reserve(key.length * 2);
    const value = native(values[i], budget);
    if (key === "__proto__")
      Object.defineProperty(row, key, {
        value,
        configurable: true,
        writable: true,
        enumerable: true,
      });
    else row[key] = value;
  }
  return row;
}

function renderedChars(value: Value, limit: number): number {
  const checked = (chars: number): number => {
    if (!Number.isSafeInteger(chars) || chars > limit) {
      throw new TransportError("RESULT_TOO_LARGE", "rendered result exceeds its byte limit");
    }
    return chars;
  };
  switch (value.kind) {
    case "null":
      return checked(4);
    case "int":
      return checked(20);
    case "bool":
      return checked(5);
    case "f32":
    case "f64":
      return checked(32);
    case "text":
    case "bpchar":
    case "json":
    case "jsonpath":
      return checked(value.text.length);
    case "enum":
      return checked(value.e.label.length);
    case "host":
      return checked(hostOutput(value).length);
    case "bytea":
      return checked(2 + value.bytes.length * 2);
    case "uuid":
      return checked(36);
    case "date":
    case "time":
      return checked(64);
    case "timestamp":
    case "timestamptz":
    case "interval":
      return checked(128);
    case "decimal":
      return checked(Math.max(value.dec.limbs.length * 4, value.dec.scale + 1) + 2);
    case "jsonb":
      return jsonRenderedChars(value.node, limit);
    case "composite":
    case "array": {
      const children = value.kind === "composite" ? value.fields : value.elements;
      let chars = checked(value.kind === "array" ? 2 + value.dims.length * 64 : 2);
      for (const child of children) {
        // Delimiters, optional quotes, and doubled quote/backslash escapes at every nesting
        // level. Multiplication is checked before materializing the recursively escaped text.
        chars = checked(chars + 3 + (value.kind === "array" ? value.dims.length * 2 : 0));
        chars = checked(chars + 2 * renderedChars(child, Math.floor((limit - chars) / 2)));
      }
      return chars;
    }
    case "range": {
      let chars = checked(5);
      for (const bound of [value.lower, value.upper]) {
        if (bound !== null) {
          chars = checked(chars + 2);
          chars = checked(chars + 2 * renderedChars(bound, Math.floor((limit - chars) / 2)));
        }
      }
      return chars;
    }
    case "unfetched":
      throw new TransportError("PROTOCOL", "unresolved result value");
  }
}

function jsonRenderedChars(value: JsonNode, limit: number): number {
  const checked = (chars: number): number => {
    if (!Number.isSafeInteger(chars) || chars > limit) {
      throw new TransportError("RESULT_TOO_LARGE", "rendered JSON result exceeds its byte limit");
    }
    return chars;
  };
  switch (value.kind) {
    case "null":
      return checked(4);
    case "bool":
      return checked(5);
    case "number":
      return renderedChars({ kind: "decimal", dec: value.dec }, limit);
    case "string":
      return checked(2 + 6 * value.value.length);
    case "array": {
      let chars = checked(2);
      for (const child of value.elements) {
        chars = checked(chars + 2);
        chars = checked(chars + jsonRenderedChars(child, limit - chars));
      }
      return chars;
    }
    case "object": {
      let chars = checked(2);
      for (const member of value.members) {
        chars = checked(chars + 6 + 6 * member.key.length);
        chars = checked(chars + jsonRenderedChars(member.value, limit - chars));
      }
      return chars;
    }
  }
}
