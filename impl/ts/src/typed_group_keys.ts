// Each map level represents one position in the key. Values remain
// numbers, exact coefficients, byte symbols or text, with no concatenation.
import { renderByteaHex } from "./bytea.ts";
import type { HostTypeEntry } from "./host_type.ts";
import { hashWork } from "./key_meter.ts";
import { TAG_INLINE_BARE } from "./leaf_compact.ts";
import { type PNode, type Span, storedIndex, storedLeaf } from "./pmap.ts";
import type { Word } from "./typed_chain.ts";
import type { GroupKey } from "./group_output.ts";
import { decimalPayload, type DecimalSlot } from "./pipeline_decimal.ts";
import type { RenderedText, TextSlot } from "./pipeline_text.ts";

type Scalar = number | bigint | string | null;
type Level = Map<Scalar, Level | number>;
const empty = new Uint8Array(0);

// Borrow the current body before filtering. NULL has its own map key.
// A packed dictionary code is resolved by span on the current leaf.
export class ByteGroupSlot implements Span {
  buf: Uint8Array = empty;
  start = 0;
  end = 0;
  missing = true;
  readonly col: number;
  readonly host: HostTypeEntry;
  private readonly width: number;
  private readonly symbols = new Map<number, Uint8Array>();

  constructor(col: number, host: HostTypeEntry, width: number) {
    this.col = col;
    this.host = host;
    this.width = width;
  }

  read(node: PNode, i: number): boolean {
    const p = storedLeaf(node, i);
    if (p) {
      this.missing = !p.span(storedIndex(node, i), this.col, this);
      if (this.missing) return true;
      if (this.width) return this.end - this.start === this.width;
      if (this.start >= this.end || this.buf[this.start] !== TAG_INLINE_BARE) return false;
      this.start++;
      return true;
    }
    const v = node.vals[i]![this.col]!;
    this.missing = v.kind === "null";
    if (this.missing) return true;
    if (v.kind !== "host" || !v.body) return false;
    this.buf = v.body;
    this.start = 0;
    this.end = v.body.length;
    return true;
  }

  release() {
    this.buf = empty;
  }

  // Use a numeric symbol only for the first body with that hash. A
  // collision takes an exact string key, avoiding unbounded hash chains.
  probe(): Scalar {
    if (this.missing) return null;
    const { buf, start, end } = this;
    let hash = 0x811c9dc5;
    for (let i = start; i < end; i++) hash = Math.imul(hash ^ buf[i]!, 0x01000193);
    const prior = this.symbols.get(hash);
    if (!prior) return hash;
    if (prior.length === end - start) {
      let i = 0;
      while (i < prior.length && buf[start + i] === prior[i]) i++;
      if (i === prior.length) return hash;
    }
    return renderByteaHex(buf.subarray(start, end));
  }

  // Only an admitted group can keep the body. Multiple tuples may share
  // an owned representative but each still owes its full logical payload.
  retain(symbol: Scalar): Uint8Array {
    if (typeof symbol === "number") {
      const prior = this.symbols.get(symbol);
      if (prior) return prior;
    }
    const body = new Uint8Array(this.buf.subarray(this.start, this.end));
    if (typeof symbol === "number") this.symbols.set(symbol, body);
    return body;
  }
}

type Part = {
  source: number;
  word?: Word;
  decimal?: DecimalSlot;
  text?: TextSlot | RenderedText;
  body?: ByteGroupSlot;
  output: GroupKey;
  value: Scalar;
  bytes: number;
};

export class GroupIndex {
  private readonly root: Level = new Map();
  private readonly parts: Part[];
  private readonly integers: (Float64Array | undefined)[];
  private readonly compact?: Map<number, number>;
  private readonly symbols = new Map<string, number>();
  private packed = -1;
  size = 0;
  payload = 0;
  hashUnits = 0;
  retained = 0;

  constructor(
    keys: number[],
    integers: (Float64Array | undefined)[],
    decimals: (DecimalSlot | undefined)[],
    text: (TextSlot | undefined)[],
    words: (Word | undefined)[],
    fields?: { body?: ByteGroupSlot; rendered?: RenderedText }[],
  ) {
    this.integers = integers;
    this.parts = keys.map((source): Part => {
      const body = fields?.[source]?.body;
      if (body) {
        const output: GroupKey = { kind: "bytes", host: body.host, values: [], payload: 0 };
        return { source, body, output, value: null, bytes: 0 };
      }
      const slot = decimals[source];
      const lane = fields?.[source]?.rendered ?? text[source];
      const word = words[source];
      const output: GroupKey = word
        ? word.kind === "bool"
          ? { kind: "bool", values: [], payload: 0 }
          : { kind: word.kind, values: [], payload: 0 }
        : slot
          ? { kind: "fixed", scale: slot.scale, values: [], payload: 0 }
          : lane
            ? { kind: "string", values: [], encoded: [], payload: 0 }
            : { kind: "integer", values: new Float64Array(0), payload: 0 };
      return { source, word, decimal: slot, text: lane, output, value: null, bytes: 0 };
    });
    if (
      keys.length >= 2 &&
      keys.length <= 3 &&
      this.parts.every((p) => p.output.kind === "integer" || p.text) &&
      this.parts.filter((p) => p.text).length <= 1
    )
      this.compact = new Map();
  }

  // Small repeated ASCII slices often describe many composite keys.
  // Keep a bounded set of decoded strings shared by all key positions.
  // A suffix only selects a candidate, never establishes equality.
  private readonly recent: (string | undefined)[] = [];

  private textKey(t: TextSlot): string {
    const n = t.end - t.start;
    if (!n) return "";
    if (n > 32 || n !== t.points) return t.decode();
    const index = (t.buf[t.end - 1]! + (n > 1 ? 11 * t.buf[t.end - 2]! : 0)) & 63;
    const hit = this.recent[index];
    if (hit?.length === n) {
      let i = 0;
      while (i < n && hit.charCodeAt(i) === t.buf[t.start + i]) i++;
      if (i === n) return hit;
    }
    const key = t.decode();
    this.recent[index] = key;
    return key;
  }

  // Up to three 16-bit components fit exactly in a JavaScript number.
  // The layout is fixed by the binding. Short text gets a stable symbol:
  // never evict a code or promote a value that used the general index.
  private pack(row: number, integers: (Float64Array | undefined)[]): number {
    let key = 0;
    for (const part of this.parts) {
      if (part.text) {
        const t = part.text;
        const n = "value" in t ? t.bytes : t.end - t.start;
        if (n > 16) return -1;
        const s = "value" in t ? t.value : t.missing ? null : this.textKey(t);
        if (s === null) return -1;
        let code = this.symbols.get(s);
        if (code === undefined) {
          if (this.symbols.size >= 256) return -1;
          code = this.symbols.size;
          this.symbols.set(s, code);
        }
        part.value = s;
        part.bytes = n;
        this.payload = part.bytes;
        this.hashUnits = hashWork(part.bytes);
        key = key * 65536 + code;
      } else {
        const x = integers[part.source]![row]!;
        if (x < -32768 || x > 32767) return -1;
        part.value = x;
        key = key * 65536 + (x & 65535);
      }
    }
    return key;
  }

  probe(row: number, integers = this.integers): number | undefined {
    if (!this.parts.length) return 0;
    if (this.compact) {
      this.packed = this.pack(row, integers);
      if (this.packed >= 0) return this.compact.get(this.packed);
    }
    this.payload = 0;
    this.hashUnits = 0;
    let level: Level | undefined = this.root;
    for (let i = 0; i < this.parts.length; i++) {
      const part = this.parts[i]!;
      if (part.word) part.value = part.word.value;
      else if (part.decimal) {
        part.value = part.decimal.value;
        part.bytes = decimalPayload(part.value ?? undefined);
      } else if (part.text) {
        const t = part.text;
        if ("value" in t) {
          part.value = t.value;
          part.bytes = t.bytes;
        } else {
          part.value = t.missing ? null : this.textKey(t);
          part.bytes = t.missing ? 0 : t.end - t.start;
        }
      } else if (part.body) {
        const t = part.body;
        part.value = t.probe();
        part.bytes = t.missing || t.host.cls === "bytes" ? 0 : t.end - t.start;
      } else {
        part.value = integers[part.source]![row]!;
      }
      // A missing prefix still owes hash work for the remaining slots.
      this.payload += part.bytes;
      this.hashUnits += hashWork(part.bytes);
      const next: Level | number | undefined = level?.get(part.value);
      if (typeof next === "number") return next;
      level = next;
    }
    return undefined;
  }

  // Allocate missing prefixes only once the complete entry fits.
  insert(capacity: number) {
    const at = this.size++;
    let level = this.root;
    if (this.packed >= 0) this.compact!.set(this.packed, at);
    for (let i = 0; i < this.parts.length; i++) {
      const { value, bytes, output } = this.parts[i]!;
      if (this.packed < 0 && i === this.parts.length - 1) level.set(value, at);
      else if (this.packed < 0) {
        let next = level.get(value) as Level | undefined;
        if (!next) {
          next = new Map();
          level.set(value, next);
        }
        level = next;
      }
      if (output.kind === "integer") {
        if (output.values.length < capacity) {
          const values = new Float64Array(capacity);
          values.set(output.values);
          output.values = values;
        }
        output.values[at] = value as number;
      } else if (output.kind === "fixed") {
        output.values.push((value as bigint | null) ?? undefined);
      } else if (value !== null) {
        if (output.kind === "string") output.values[at] = value as string;
        else if (output.kind === "bytes") output.values[at] = this.parts[i]!.body!.retain(value);
        else if (output.kind === "bool") output.values[at] = !!value;
        else output.values[at] = value as number;
      }
      output.payload += bytes;
    }
    this.retained += this.payload;
    return at;
  }

  columns() {
    return this.parts.map((p) => p.output);
  }
}
