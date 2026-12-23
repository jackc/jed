// Each map level represents one position in the key. Values remain
// numbers, exact coefficients or text, with no concatenation or tags.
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
  size = 0;
  payload = 0;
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
  }

  probe(row: number): number | undefined {
    if (!this.parts.length) return 0;
    this.payload = 0;
    let level: Level | undefined = this.root;
    for (let i = 0; i < this.parts.length; i++) {
      const part = this.parts[i]!;
      if (part.word) part.value = part.word.value;
      else if (part.decimal) {
        part.value = part.decimal.value;
        part.bytes = decimalPayload(part.value ?? undefined);
      } else if (part.text) {
        const t = part.text;
        part.value = t.missing ? null : t.decode();
        part.bytes = t.missing ? 0 : t.end - t.start;
      } else {
        part.value = this.integers[part.source]![row]!;
      }
      // A missing prefix still owes hash work for the remaining slots.
      this.payload += part.bytes;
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
    for (let i = 0; i < this.parts.length; i++) {
      const { value, bytes, output } = this.parts[i]!;
      if (i === this.parts.length - 1) level.set(value, at);
      else {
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
