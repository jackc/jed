// Worker transport v3. This is a host contract, separate from SQL cost and file bytes.
import type { ExecutionStats } from "../api.ts";
import type { WireError } from "./errors.ts";
import type { PackedRows } from "./packed.ts";

export const RUNTIME_VERSION = 3;

export type RuntimeLimits = {
  /** Outstanding requests per worker. */
  maxQueuedRequests: number;
  /** Total outstanding request bytes. */
  maxQueuedBytes: number;
  /** Maximum rows in a fetch. */
  maxBatchRows: number;
  /** Maximum bytes in a result batch. */
  maxBatchBytes: number;
  /** Total outstanding batch bytes, also the size limit for one exported image. */
  maxResultBytes: number;
  /** Limit for each all() collection, independent of streaming batch credits. */
  maxCollectBytes: number;
  /** Open explicit sessions per database. */
  maxSessions: number;
  /** Open prepared statements per database. */
  maxStatements: number;
  /** Open cursors per database. */
  maxCursors: number;
  /** Concurrent database workers per application isolate. */
  maxWorkers: number;
};

export type RuntimeOptions = { [K in keyof RuntimeLimits]?: number | bigint };

export const DEFAULT_RUNTIME_LIMITS: Readonly<RuntimeLimits> = Object.freeze({
  maxQueuedRequests: 128,
  maxQueuedBytes: 8 * 1024 * 1024,
  maxBatchRows: 512,
  maxBatchBytes: 256 * 1024,
  maxResultBytes: 2 * 1024 * 1024,
  maxCollectBytes: 64 * 1024 * 1024,
  maxSessions: 64,
  maxStatements: 256,
  maxCursors: 64,
  maxWorkers: 32,
});

export function runtimeLimits(options: RuntimeOptions = {}): RuntimeLimits {
  const limits = { ...DEFAULT_RUNTIME_LIMITS };
  for (const key of Object.keys(limits) as (keyof RuntimeLimits)[]) {
    const raw = options[key];
    if (raw === undefined) continue;
    const value = typeof raw === "bigint" ? Number(raw) : raw;
    limits[key] = value;
    if (!Number.isSafeInteger(value) || value <= 0) {
      throw new RangeError(`${key} must be a positive safe integer`);
    }
  }
  if (limits.maxResultBytes < limits.maxBatchBytes) {
    throw new RangeError("maxResultBytes must admit at least one maxBatchBytes batch");
  }
  return limits;
}

export type RuntimeRequest = {
  version: typeof RUNTIME_VERSION;
  id: number;
  op: string;
  session?: number;
  transaction?: number;
  args: Record<string, unknown>;
  cancel?: SharedArrayBuffer;
  aborted?: boolean;
};

export type RuntimeReply =
  | { version: typeof RUNTIME_VERSION; id: number; ok: true; result: unknown }
  | { version: typeof RUNTIME_VERSION; id: number; ok: false; error: WireError };

export type QueryReply = {
  planChoices?: ExecutionStats["planChoices"];
  plan?: ExecutionStats["plan"];
  cursor: number;
  columnNames: string[];
  columnTypes: string[];
  rowsAffected: number | null;
  cost: bigint;
};

export type FetchReply = {
  paths?: ExecutionStats["paths"];
  // Compact terminal observations for a plan sent with an earlier batch.
  actuals?: [bigint, bigint, bigint, bigint, bigint, bigint, bigint][];
  plan?: ExecutionStats["plan"];
  rows: PackedRows;
  done: boolean;
  cost: bigint;
};

export interface RuntimeTransport {
  postMessage(request: RuntimeRequest): void;
  onMessage(handler: (reply: RuntimeReply) => void): void;
  onFailure(handler: (error: unknown) => void): void;
  terminate(): void | Promise<void>;
}

// Control admission is independent of the ordinary queue so a full queue cannot keep an
// owner from releasing its transaction or a caller from releasing a cursor.
export function isControlOperation(op: string): boolean {
  return (
    op === "cancel" ||
    op === "close" ||
    op === "cursor.close" ||
    op === "session.close" ||
    op === "statement.close" ||
    op === "rollback" ||
    op === "commit"
  );
}
