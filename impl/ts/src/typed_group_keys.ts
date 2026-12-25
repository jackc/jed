// Each map level represents one position in the key. Values remain
// numbers, exact coefficients or text, with no concatenation or tags.
import { hashWork } from "./key_meter.ts";
import type { Word } from "./typed_chain.ts";
import type { GroupKey } from "./group_output.ts";
import { decimalPayload, type DecimalSlot } from "./pipeline_decimal.ts";
import type { TextSlot } from "./pipeline_text.ts";

type Scalar = number | bigint | string | null;
type Level = Map<Scalar, Level | number>;
type Part = {
  source: number;
  word?: Word;
  decimal?: DecimalSlot;
  text?: TextSlot;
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
  ) {
    this.integers = integers;
    this.parts = keys.map((source): Part => {
      const slot = decimals[source];
      const lane = text[source];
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
  private pack(row: number): number {
    let key = 0;
    for (const part of this.parts) {
      if (part.text) {
        const t = part.text;
        if (t.missing || t.end - t.start > 16) return -1;
        const s = this.textKey(t);
        let code = this.symbols.get(s);
        if (code === undefined) {
          if (this.symbols.size >= 256) return -1;
          code = this.symbols.size;
          this.symbols.set(s, code);
        }
        part.value = s;
        part.bytes = t.end - t.start;
        this.payload = part.bytes;
        this.hashUnits = hashWork(part.bytes);
        key = key * 65536 + code;
      } else {
        const x = this.integers[part.source]![row]!;
        if (x < -32768 || x > 32767) return -1;
        part.value = x;
        key = key * 65536 + (x & 65535);
      }
    }
    return key;
  }

  probe(row: number): number | undefined {
    if (!this.parts.length) return 0;
    if (this.compact) {
      this.packed = this.pack(row);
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
        part.value = t.missing ? null : this.textKey(t);
        part.bytes = t.missing ? 0 : t.end - t.start;
      } else {
        part.value = this.integers[part.source]![row]!;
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
