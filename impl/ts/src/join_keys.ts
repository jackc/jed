// Hash the same component frames at any join depth. Only the current
// frame needs storage; bucket candidates refer to admitted input slots.
import { COSTS, MEMORY_ENTRY, MEMORY_VALUE } from "./costs.ts";
import { encodeIntInto, encodeTerminatedInto, terminatedWidth } from "./encoding.ts";
import { COOPERATE, shouldCooperate } from "./execution.ts";
import { hashJoinFnv1a, type HashJoinPlan } from "./executor.ts";
import { NULL_INTEGER } from "./integer_pipeline.ts";
import { hashJoinWork } from "./key_meter.ts";
import { compareBytes } from "./pmap.ts";
import { type Budget, type Input, width } from "./resident.ts";
import { isInteger, isText, isVarbytesCarrier, typeScalar, widthBytes } from "./types.ts";

export function* buildPositionHash(
  hash: HashJoinPlan,
  probe: Input,
  probeOffset: number,
  build: Input,
  buildOffset: number,
  running: number,
  stats: Budget,
  buildSpool = 0,
) {
  const m = stats.meter;
  // Row-output reductions can already own the encoded key.
  const framed = build.framedKey !== undefined;
  let length = 0;
  const parts = framed
    ? []
    : hash.keys.flatMap((k) => {
        const type = typeScalar(k.type);
        const body = isText(type) || isVarbytesCarrier(type);
        if (!body && !isInteger(type)) return [];
        const len = body ? 0 : widthBytes(type);
        const p = k.left - probeOffset,
          b = k.right - buildOffset;
        if (!probe.cols[p] || !build.cols[b]) return [];
        const blocks = hashJoinWork(len);
        const offset = length;
        length += 4 + len;
        return [
          {
            type,
            len,
            offset,
            values: probe.cols[p],
            candidates: build.cols[b],
            probeBodies: probe.bodies[p],
            buildBodies: build.bodies[b],
            buildCost: COSTS.hashBuild * blocks,
            probeCost: COSTS.hashProbe * blocks,
          },
        ];
      });
  if (!framed && parts.length !== hash.keys.length) return null;
  // A bucket collision charges the shorter frame. Fixed tuples can
  // precompute both that charge and all component headers.
  const lengths: number[] | undefined = parts.some((p) => !p.len) ? [] : undefined;
  let frame = new Uint8Array(length);
  if (!lengths) for (const p of parts) frame[p.offset + 3] = p.len;
  let size = length;
  let payload = 0;
  const fixedVerify = COSTS.hashProbe * hashJoinWork(length);
  function key(i: number, building: boolean) {
    const unit = building ? COSTS.hashBuild : COSTS.hashProbe;
    if (framed) {
      m.guard();
      const k = (building ? build : probe).keys[i]!;
      size = k.frame.length;
      payload = k.payload;
      m.charge(unit * hashJoinWork(size - 4));
      return size ? hashJoinFnv1a(k.frame) : null;
    }
    let present = true;
    size = payload = 0;
    for (const p of parts) {
      m.guard();
      const at = size + 4;
      if (p.len) {
        const x = (building ? p.candidates : p.values)[i]!;
        if (x === NULL_INTEGER) {
          present = false;
          m.charge(unit);
          continue;
        }
        m.charge(building ? p.buildCost : p.probeCost);
        if (!present) continue;
        if (lengths) {
          frame[size] = frame[size + 1] = frame[size + 2] = 0;
          frame[size + 3] = p.len;
        }
        encodeIntInto(frame, at, p.type, BigInt(x));
        size = at + p.len;
      } else {
        const raw = (building ? p.buildBodies : p.probeBodies)?.[i]?.bytes;
        if (!raw) {
          present = false;
          m.charge(unit);
          continue;
        }
        const len = terminatedWidth(raw);
        m.charge(unit * hashJoinWork(len));
        if (!present) continue;
        // Leave room for all remaining fixed parts and length words.
        if (size + len + length - p.offset > frame.length) {
          const next = new Uint8Array(Math.max(frame.length * 2, size + len + length - p.offset));
          next.set(frame);
          frame = next;
        }
        frame[size] = len >>> 24;
        frame[size + 1] = len >>> 16;
        frame[size + 2] = len >>> 8;
        frame[size + 3] = len;
        encodeTerminatedInto(frame, at, raw);
        size = at + len;
        payload += raw.length;
      }
    }
    if (!present) return null;
    if (building && lengths) lengths[i] = size;
    return hashJoinFnv1a(frame.length === size ? frame : frame.subarray(0, size));
  }
  const entry = stats.work
    ? MEMORY_ENTRY + 2 * MEMORY_VALUE + width(build.cols.length)
    : MEMORY_ENTRY + hash.keys.length * MEMORY_VALUE;
  const buckets = new Map<bigint, number[]>();
  let bytes = 0;
  for (let j = 0; j < build.n; j++) {
    if (shouldCooperate()) yield COOPERATE;
    const k = key(j, true);
    if (k === null) continue;
    bytes += entry + (stats.work ? size + build.extra(j) : payload);
    if (!stats.phase(running, buildSpool, bytes)) return null;
    const bucket = buckets.get(k);
    if (bucket) bucket.push(j);
    else buckets.set(k, [j]);
  }
  return {
    bytes,
    clear: () => buckets.clear(),
    verify(j: number) {
      if (!framed && !lengths) return fixedVerify;
      const other = framed ? build.keys[j]!.frame.length : lengths![j]!;
      return COSTS.hashProbe * hashJoinWork(Math.min(size, other));
    },
    probe(i: number) {
      const k = key(i, false);
      return k === null ? undefined : buckets.get(k);
    },
    equal(i: number, j: number) {
      if (framed) return compareBytes(probe.keys[i]!.frame, build.keys[j]!.frame) === 0;
      for (const p of parts) {
        if (p.len) {
          if (p.values[i] !== p.candidates[j]) return false;
        } else if (compareBytes(p.probeBodies![i]!.bytes, p.buildBodies![j]!.bytes) !== 0)
          return false;
      }
      return true;
    },
  };
}
