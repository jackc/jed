// Logical cardinalities, shared by the engine and worker (explain.md §3.1).
export type RowCounts = {
  actualRows: bigint;
  inputRows: bigint;
  rowsRemoved: bigint;
  loops: bigint;
  hashBuildRows: bigint;
  hashProbeRows: bigint;
};

export const unknownRows: Readonly<RowCounts> = Object.freeze({
  actualRows: -1n,
  inputRows: -1n,
  rowsRemoved: -1n,
  loops: -1n,
  hashBuildRows: -1n,
  hashProbeRows: -1n,
});

// Most checkpoints already have an output length. Keep it as a primitive
// until publication so ordinary execution need not allocate counter objects.
export type Observation = number | bigint | Partial<RowCounts>;
export type Checkpoint = { cost: bigint; counts?: Observation };

// A full spool can back a logical top-k sort. Count what the sort hands
// to Limit (including the offset), even if it retained more input rows.
export function sortOutputRows(rows: number | bigint, topK: bigint | null): number | bigint {
  return topK !== null && rows > topK ? topK : rows;
}

export function scanRows(
  rows: number | bigint,
  input: number | bigint = rows,
  loops = 1,
): Partial<RowCounts> {
  const actualRows = BigInt(rows);
  const inputRows = BigInt(input);
  return { actualRows, inputRows, rowsRemoved: inputRows - actualRows, loops: BigInt(loops) };
}

// With ordered LIMIT, a hash join can stop probing a materialized input
// early or skip building entirely. Other joins need only their output count.
export function orderedJoinRows(
  node: string,
  rows: number,
  probes: number,
  skippedBuild = false,
): Observation {
  if (node !== "Hash Join") return rows;
  return {
    actualRows: BigInt(rows),
    hashProbeRows: BigInt(probes),
    hashBuildRows: skippedBuild ? 0n : -1n,
  };
}

// Profiles are preorder. The stack holds the direct children when walking
// backward. Only measured cardinalities can supply the adjacent inputs.
export function completeRows(
  rows: (RowCounts & { depth: number; node: string })[],
  delivered: bigint,
  cursorRoot = false,
) {
  if (!rows.length) return;
  // A command can expose a query as its root without running that query
  // (CREATE TABLE AS ... WITH NO DATA). Only a cursor or checkpoint observed it.
  const rootObserved = cursorRoot || rows[0]!.actualRows >= 0n;
  rows[0]!.actualRows = delivered;
  rows[0]!.loops = 1n;
  const stack: typeof rows = [];
  for (let i = rows.length - 1; i >= 0; i--) {
    const row = rows[i]!;
    // Pushed predicates supply a separate input count. Other scan checkpoints
    // (including standalone roots) emit every candidate they visit.
    if (
      (i !== 0 || rootObserved) &&
      row.inputRows < 0n &&
      row.actualRows >= 0n &&
      (row.node.startsWith("Scan ") ||
        row.node.startsWith("CTE Scan ") ||
        row.node.startsWith("Catalog Scan ") ||
        row.node.startsWith("SRF ") ||
        row.node.startsWith("Subquery"))
    ) {
      row.inputRows = row.actualRows;
      row.rowsRemoved = 0n;
    }
    const child = stack.at(-1);
    const right = stack.at(-2);
    const hasChild = child && child.depth === row.depth + 1;
    if (hasChild && row.loops >= 0n) {
      if (
        row.node === "Hash Join" ||
        row.node === "Nested Loop" ||
        row.node === "Union" ||
        row.node === "Intersect" ||
        row.node === "Except"
      ) {
        if (right && right.depth === child.depth) {
          if (child.actualRows >= 0n && right.actualRows >= 0n)
            row.inputRows = child.actualRows + right.actualRows;
          if (row.node === "Hash Join") {
            if (row.hashBuildRows < 0n) row.hashBuildRows = right.actualRows;
            if (row.hashProbeRows < 0n) row.hashProbeRows = child.actualRows;
          }
        }
      } else if (
        row.node === "Filter" ||
        row.node === "Aggregate" ||
        row.node === "Sort" ||
        row.node === "Distinct" ||
        row.node === "Limit" ||
        row.node === "Window"
      ) {
        if (child.actualRows >= 0n) row.inputRows = child.actualRows;
        if (row.node === "Window" && row.actualRows < 0n) row.actualRows = row.inputRows;
        if (row.node === "Filter" && row.inputRows >= 0n && row.actualRows >= 0n)
          row.rowsRemoved = row.inputRows - row.actualRows;
      }
    }
    // The last child of WITH is the consumer. Earlier children are bindings.
    while (stack.length && stack.at(-1)!.depth > row.depth) {
      const input = stack.pop()!;
      if (row.node === "WITH" && row.loops >= 0n) row.inputRows = input.actualRows;
    }
    stack.push(row);
  }
}
