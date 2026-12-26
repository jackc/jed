// Native implementation diagnostics (api.md). One record per visited
// kernel, independent of SQL plan capture and of speculative meter rewind.
export type ExecutionPath = {
  readonly path: string;
  readonly calls: bigint;
  readonly rows: bigint;
  readonly materializedRows: bigint;
  readonly decodedBytes: bigint;
};

type Counts = {
  path: string;
  calls: number | bigint;
  rows: number | bigint;
  materializedRows: number | bigint;
  decodedBytes: number | bigint;
};

// Keep window updates in exact number arithmetic. Promote before losing
// precision, and publish bigint counters once per path at EOF.
function total(prior: number | bigint, sample: number): number | bigint {
  if (sample < 0 || !Number.isSafeInteger(sample)) return -1;
  if (typeof prior === "number") {
    if (prior < 0) return -1;
    const n = prior + sample;
    if (Number.isSafeInteger(n)) return n;
  }
  const n = BigInt(prior) + BigInt(sample);
  return n > 0x7fffffffffffffffn ? 0x7fffffffffffffffn : n;
}

export const noPaths: readonly ExecutionPath[] = Object.freeze([]);

export class PathProfile {
  // Only fixed internal labels are recorded. Never accept SQL or runtime values as keys.
  private readonly entries: Counts[] = [];

  record(path: string, rows = -1, materializedRows = -1, decodedBytes = -1): void {
    // The common scan has only one or two distinct labels.
    for (const e of this.entries) {
      if (e.path !== path) continue;
      e.calls = total(e.calls, 1);
      e.rows = total(e.rows, rows);
      e.materializedRows = total(e.materializedRows, materializedRows);
      e.decodedBytes = total(e.decodedBytes, decodedBytes);
      return;
    }
    this.entries.push({
      path,
      calls: 1,
      rows: total(0, rows),
      materializedRows: total(0, materializedRows),
      decodedBytes: total(0, decodedBytes),
    });
  }

  finish(): readonly ExecutionPath[] {
    return Object.freeze(
      this.entries.map((e) =>
        Object.freeze({
          path: e.path,
          calls: BigInt(e.calls),
          rows: BigInt(e.rows),
          materializedRows: BigInt(e.materializedRows),
          decodedBytes: BigInt(e.decodedBytes),
        }),
      ),
    );
  }
}
