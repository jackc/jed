// Platform-neutral async embedding API. Only the adapters import platform worker APIs.
import { unknownRows } from "../actual_rows.ts";
import type { ExecutionStats } from "../api.ts";
import { noPaths } from "../execution_paths.ts";
import type { Value } from "../value.ts";
import { encodeParams, objectRow, type Param, type Row } from "./values.ts";
import type { RunResult } from "../ergonomic.ts";
import type { CommitHook, CommitEvent } from "../notify.ts";
import { EngineError } from "../errors.ts";
import { PrivilegeSet, type Privilege } from "../privileges.ts";
import { normalizeLimits, type Limits } from "./options.ts";
import type { SessionOptions as CoreSessionOptions } from "../snapshot.ts";
import type { Argon2Params, Credential } from "../crypto.ts";
import type { ScriptSummary } from "../split.ts";
import type { IntegrityCheckOptions, IntegrityReport } from "../integrity.ts";
import type { BackupForm } from "../shared.ts";
import { decodeError, TransportError } from "./errors.ts";
import { WireBudget } from "./wire.ts";
import { decodePackedRows } from "./packed.ts";
import {
  RUNTIME_VERSION,
  type FetchReply,
  type QueryReply,
  type RuntimeLimits,
  type RuntimeOptions,
  type RuntimeReply,
  type RuntimeRequest,
  type RuntimeTransport,
  isControlOperation,
  runtimeLimits,
} from "./protocol.ts";

export type OperationOptions = {
  /** Cancel the statement, including fetches, with SQLSTATE 57014. */
  signal?: AbortSignal;
};
export type TransactionOptions = OperationOptions & {
  /** Pin a snapshot and forbid writes. The default takes the writer. */
  readOnly?: boolean;
};
export type TxStatus = "idle" | "open" | "failed";
export type SessionBinding = { readonly id: string; readonly data: unknown };
export type SessionOptions = Limits<Omit<CoreSessionOptions, "bindings" | "defaultPrivileges">> & {
  /** Table privileges granted on every table. Omit for all, or pass [] for none. */
  defaultPrivileges?: readonly Privilege[];
  /** Plain inputs for the extension decoders registered inside the worker. */
  bindings?: readonly SessionBinding[];
};
export type SessionSettings = Pick<
  SessionOptions,
  | "maxCost"
  | "lifetimeMaxCost"
  | "maxSqlLength"
  | "maxScalarBytes"
  | "maxQueryMemoryBytes"
  | "workMem"
  | "timeZone"
  | "lockTimeoutMs"
  | "commitDurability"
>;
export type AttachOptions = {
  /** Node file to open. Omit for a fresh memory database. */
  path?: string;
  /** Reject writes to this attachment. */
  readOnly?: boolean;
  /** Node file locking mode. */
  locking?: "auto" | "exclusive" | "none";
  /** Milliseconds to wait for the file lock. */
  fileLockTimeoutMs?: number | bigint;
  /** Limit committed storage. Non-positive means unlimited. */
  maxStorageBytes?: number | bigint;
  /** Unlock an encrypted file. */
  credential?: Credential;
};

let workerCount = 0;
export function acquireWorker(options: RuntimeOptions = {}): () => void {
  const limits = runtimeLimits(options);
  if (workerCount >= limits.maxWorkers)
    throw new TransportError("WORKER_LIMIT", "worker limit reached");
  workerCount++;
  let released = false;
  return () => {
    if (!released) {
      released = true;
      workerCount--;
    }
  };
}

type Pending = {
  resolve(value: unknown): void;
  reject(error: unknown): void;
  signal?: AbortSignal;
  cleanup(): void;
  bytes: number;
  control: boolean;
};

// Account before structured clone, including keys, containers, and binary/string payloads.
// Refuse closures, engine instances and cyclic input instead of letting clone silently alter them.
function requestBytes(
  value: unknown,
  budget: WireBudget,
  openingSession: boolean,
  seen = new Set<object>(),
): void {
  budget.reserve(16);
  if (
    value === null ||
    value === undefined ||
    typeof value === "boolean" ||
    typeof value === "number"
  )
    return;
  if (typeof value === "string") {
    budget.reserve(value.length * 2);
    return;
  }
  if (typeof value === "bigint") {
    // bigint.toString() would allocate in proportion to an arbitrary host-provided integer.
    // SQL values, settings, counters and IEEE-bit payloads all fit this finite envelope.
    if (value < -(1n << 63n) || value > (1n << 64n) - 1n) {
      throw new TransportError("PROTOCOL", "worker integer fields must fit 64 bits");
    }
    budget.reserve(8);
    return;
  }
  if (typeof value !== "object")
    throw new TransportError("UNSUPPORTED", "worker options cannot contain functions");
  if (value instanceof Uint8Array) {
    // Session inputs travel as supplied. Structured clone copies the backing buffer
    // of even a one-byte subarray.
    budget.reserve(openingSession ? value.buffer.byteLength : value.byteLength);
    return;
  }
  if (typeof SharedArrayBuffer !== "undefined" && value instanceof SharedArrayBuffer) {
    budget.reserve(value.byteLength);
    return;
  }
  if (seen.has(value)) throw new TransportError("PROTOCOL", "cyclic request value");
  if (seen.size >= 256) throw new TransportError("PROTOCOL", "request nesting exceeds 256");
  seen.add(value);
  if (Array.isArray(value)) {
    for (const item of value) requestBytes(item, budget, openingSession, seen);
  } else {
    if (
      Object.getPrototypeOf(value) !== Object.prototype &&
      Object.getPrototypeOf(value) !== null
    ) {
      throw new TransportError(
        "UNSUPPORTED",
        "worker options must be plain data; register extensions inside the worker",
      );
    }
    for (const key in value) {
      if (!Object.hasOwn(value, key)) continue;
      budget.reserve(key.length * 2);
      requestBytes((value as Record<string, unknown>)[key], budget, openingSession, seen);
    }
  }
  seen.delete(value);
}

export class RuntimeConnection {
  readonly limits: RuntimeLimits;
  private readonly transport: RuntimeTransport;
  private readonly sharedCancellation: boolean;
  private readonly onClosed: () => void;
  private pending = new Map<number, Pending>();
  private nextId = 1;
  private queuedBytes = 0;
  private queuedCount = 0;
  private controlCount = 0;
  private resultBytes = 0;
  private state: "open" | "closing" | "closed" = "open";
  private closing?: Promise<void>;
  private termination?: Promise<void>;
  private failure?: TransportError;
  hook: CommitHook | null = null;

  constructor(
    transport: RuntimeTransport,
    limits: RuntimeOptions = {},
    sharedCancellation = false,
    onClosed: () => void = () => {},
  ) {
    this.transport = transport;
    this.limits = runtimeLimits(limits);
    this.sharedCancellation = sharedCancellation;
    this.onClosed = onClosed;
    transport.onMessage((reply) => this.receive(reply));
    transport.onFailure((error) => this.fail(error));
  }

  async call(
    op: string,
    args: Record<string, unknown> = {},
    session?: number,
    transaction?: number,
    options: OperationOptions = {},
  ): Promise<unknown> {
    if (this.failure) throw this.failure;
    if (this.state !== "open" && !(this.state === "closing" && isControlOperation(op))) {
      throw new TransportError("CLOSED", "database is closed");
    }
    const control = isControlOperation(op);
    // Control calls have a separate finite reserve sized for every admitted handle.
    const controlLimit =
      this.limits.maxSessions + this.limits.maxStatements + this.limits.maxCursors + 4;
    if (
      control
        ? this.controlCount >= controlLimit
        : this.queuedCount >= this.limits.maxQueuedRequests
    ) {
      throw new TransportError("QUEUE_FULL", "worker request queue is full");
    }
    const budget = new WireBudget(control ? 65536 : this.limits.maxQueuedBytes - this.queuedBytes);
    try {
      requestBytes(args, budget, op === "session.open");
    } catch (error) {
      if (error instanceof TransportError && error.code === "RESULT_TOO_LARGE") {
        throw new TransportError(
          "QUEUE_FULL",
          "worker request byte budget exceeded",
          "not-started",
        );
      }
      throw error;
    }
    const bytes = budget.used + 128;
    if (!control && this.queuedBytes + bytes > this.limits.maxQueuedBytes) {
      throw new TransportError("QUEUE_FULL", "worker request byte budget exceeded");
    }
    const id = this.nextId++;
    const signal = options.signal;
    const cancel = signal && this.sharedCancellation ? new SharedArrayBuffer(4) : undefined;
    const flag = cancel ? new Int32Array(cancel) : undefined;
    const request: RuntimeRequest = {
      version: RUNTIME_VERSION,
      id,
      op,
      session,
      transaction,
      args,
      cancel,
      aborted: signal?.aborted,
    };
    if (flag && signal?.aborted) Atomics.store(flag, 0, 1);
    return new Promise((resolve, reject) => {
      const abort = () => {
        if (flag) Atomics.store(flag, 0, 1);
        // Cancellation bypasses ordinary admission and creates no extra pending promise.
        try {
          this.transport.postMessage({
            version: RUNTIME_VERSION,
            id: this.nextId++,
            op: "cancel",
            args: { request: id },
          });
        } catch (error) {
          this.fail(error);
        }
      };
      const cleanup = () => signal?.removeEventListener("abort", abort);
      this.pending.set(id, { resolve, reject, cleanup, bytes, control, signal });
      if (control) this.controlCount++;
      else {
        this.queuedCount++;
        this.queuedBytes += bytes;
      }
      signal?.addEventListener("abort", abort, { once: true });
      try {
        this.transport.postMessage(request);
      } catch (error) {
        this.remove(id);
        reject(
          new TransportError("PROTOCOL", error instanceof Error ? error.message : String(error)),
        );
      }
    });
  }

  reserveResult(): () => void {
    if (this.resultBytes + this.limits.maxBatchBytes > this.limits.maxResultBytes) {
      throw new TransportError(
        "QUEUE_FULL",
        "consume or close another result batch before fetching more rows",
      );
    }
    this.resultBytes += this.limits.maxBatchBytes;
    let released = false;
    return () => {
      if (!released) {
        released = true;
        this.resultBytes -= this.limits.maxBatchBytes;
      }
    };
  }

  private remove(id: number): Pending | undefined {
    const pending = this.pending.get(id);
    if (!pending) return;
    this.pending.delete(id);
    pending.cleanup();
    if (pending.control) this.controlCount--;
    else {
      this.queuedCount--;
      this.queuedBytes -= pending.bytes;
    }
    return pending;
  }

  private receive(reply: RuntimeReply): void {
    try {
      if (
        reply === null ||
        typeof reply !== "object" ||
        reply.version !== RUNTIME_VERSION ||
        !Number.isSafeInteger(reply.id) ||
        typeof reply.ok !== "boolean"
      ) {
        throw new Error("invalid runtime protocol response");
      }
      if (reply.id === 0 && reply.ok) {
        const hook = this.hook;
        if (hook) queueMicrotask(() => hook(reply.result as CommitEvent));
        return;
      }
      if (!this.pending.has(reply.id)) return;
      // Decode before removing admission state: a malformed response must reject its own
      // request together with the others, rather than leaving that promise orphaned.
      const error = reply.ok ? undefined : decodeError(reply.error);
      if (error instanceof TransportError && error.code === "WORKER_FAILED") {
        this.fail(error);
        return;
      }
      const pending = this.remove(reply.id)!;
      if (error instanceof EngineError && error.code === "57014" && pending.signal?.aborted)
        error.cause = pending.signal.reason;
      if (reply.ok) pending.resolve(reply.result);
      else pending.reject(error);
    } catch (error) {
      this.fail(error);
    }
  }

  private fail(error: unknown): void {
    if (this.state === "closed") return;
    // A lost response can follow a committed write. Never replay requests on a replacement worker.
    this.failure = new TransportError(
      "WORKER_FAILED",
      error instanceof Error ? error.message : String(error),
      "unknown",
    );
    for (const id of this.pending.keys()) this.remove(id)?.reject(this.failure);
    this.state = "closed";
    void this.terminate().catch(() => {});
  }

  private terminate(): Promise<void> {
    if (this.termination === undefined) {
      // Keep the worker slot occupied until the platform has finished termination, even
      // when failure already rejected every operation and invalidated the public handle.
      this.termination = Promise.resolve()
        .then(() => this.transport.terminate())
        .finally(() => this.onClosed());
    }
    return this.termination;
  }

  /** Release the handle. Repeated calls are safe. */
  close(): Promise<void> {
    if (this.closing) return this.closing;
    if (this.state === "closed") return this.termination ?? Promise.resolve();
    this.state = "closing";
    this.closing = (async () => {
      try {
        await this.call("close");
      } finally {
        for (const id of this.pending.keys())
          this.remove(id)?.reject(new TransportError("CLOSED", "database closed"));
        if (this.state !== "closed") {
          this.state = "closed";
        }
        await this.terminate();
      }
    })();
    return this.closing;
  }
}

export type Column = { readonly name: string; readonly type: string };
export class Rows<T = Row> implements AsyncIterableIterator<T> {
  /** Result columns in SQL order, including duplicate names. */
  readonly columns: readonly Column[];
  private readonly names: string[];
  private readonly objects: boolean;
  private readonly collectBudget?: WireBudget;
  readonly rowsAffected: number | null;
  cost: bigint;
  private delivered = 0;
  private exhausted = false;
  private plan: ExecutionStats["plan"] = [];
  private readonly planChoices: ExecutionStats["planChoices"];
  private finalPlan?: ExecutionStats["plan"];
  private finalPaths: ExecutionStats["paths"] = noPaths;

  /** Snapshot of delivered rows, cost, and any captured diagnostics. */
  get stats(): ExecutionStats {
    return {
      actualRows: this.delivered,
      actualCost: this.cost,
      complete: this.exhausted,
      planChoices: this.planChoices,
      paths: this.exhausted ? this.finalPaths : noPaths,
      plan: this.exhausted ? (this.finalPlan ?? this.plan) : this.plan,
    };
  }

  private readonly connection: RuntimeConnection;
  private readonly cursor: number;
  private readonly session?: number;
  private readonly transaction?: number;
  private readonly options: OperationOptions;
  private batch: Value[][] = [];
  private index = 0;
  private done = false;
  private closed = false;
  private release?: () => void;
  private tail: Promise<unknown> = Promise.resolve();
  private closing?: Promise<void>;
  private pendingPulls = 0;

  constructor(
    connection: RuntimeConnection,
    result: QueryReply,
    session?: number,
    transaction?: number,
    options: OperationOptions = {},
    objects = false,
    collectBudget?: WireBudget,
  ) {
    this.connection = connection;
    this.cursor = result.cursor;
    this.session = session;
    this.transaction = transaction;
    this.options = options;
    this.names = result.columnNames;
    this.columns = result.columnNames.map((name, i) => ({ name, type: result.columnTypes[i] }));
    this.objects = objects;
    this.collectBudget = collectBudget;
    this.rowsAffected = result.rowsAffected;
    this.cost = result.cost;
    this.planChoices = Object.freeze(result.planChoices ?? []);
    if (result.plan) this.plan = result.plan;
  }

  [Symbol.asyncIterator](): AsyncIterableIterator<T> {
    return this;
  }

  /** Pull a row, fetching the next batch only when needed. */
  next(): Promise<IteratorResult<T>> {
    if (this.pendingPulls >= this.connection.limits.maxQueuedRequests) {
      return Promise.reject(new TransportError("QUEUE_FULL", "too many pending cursor reads"));
    }
    // An already-decoded row needs no queued work. Consume it immediately in invocation order,
    // retaining the promise API without creating a chain of scheduling promises for every row.
    // Calls behind a fetch or close still join the queue, and abort must reach the worker while
    // its cursor is live even when a previous batch has resident rows left.
    if (this.pendingPulls === 0 && this.closing === undefined) {
      if (this.closed || (this.done && this.batch.length === 0)) {
        if (!this.closed) this.exhausted = true;
        this.closed = true;
        return Promise.resolve({ done: true, value: undefined });
      }
      if (this.index < this.batch.length && (!this.options.signal?.aborted || this.done)) {
        try {
          return Promise.resolve(this.takeRow());
        } catch (error) {
          return this.close()
            .catch(() => {})
            .then(() => {
              throw error;
            });
        }
      }
    }
    this.pendingPulls++;
    const next = this.tail
      .then(() => this.pull())
      .finally(() => {
        this.pendingPulls--;
      });
    this.tail = next.catch(() => {});
    return next;
  }

  private clearBatch(): void {
    this.batch = [];
    this.index = 0;
    this.release?.();
    this.release = undefined;
  }

  private takeRow(): IteratorYieldResult<T> {
    const row = this.batch[this.index++]!;
    const value = this.objects
      ? objectRow(
          this.names,
          row,
          this.collectBudget ?? new WireBudget(this.connection.limits.maxResultBytes),
        )
      : row;
    this.delivered++;
    if (this.index === this.batch.length) this.clearBatch();
    return { done: false, value: value as T };
  }

  private async pull(): Promise<IteratorResult<T>> {
    if (this.closed) return { done: true, value: undefined };
    try {
      if (this.options.signal?.aborted && !this.done) this.clearBatch();
      if (this.index === this.batch.length) {
        this.clearBatch();
        if (this.done) {
          this.exhausted = true;
          this.closed = true;
          return { done: true, value: undefined };
        }
        this.release = this.connection.reserveResult();
        const reply = (await this.connection.call(
          "fetch",
          { cursor: this.cursor },
          this.session,
          this.transaction,
          this.options,
        )) as FetchReply;
        if (
          reply === null ||
          typeof reply !== "object" ||
          typeof reply.done !== "boolean" ||
          typeof reply.cost !== "bigint" ||
          reply.rows === null ||
          typeof reply.rows !== "object" ||
          !Number.isSafeInteger(reply.rows.length) ||
          reply.rows.length < 0 ||
          reply.rows.length > this.connection.limits.maxBatchRows ||
          (reply.rows.length === 0 && !reply.done)
        ) {
          throw new TransportError("PROTOCOL", "invalid worker result batch");
        }
        const budget = new WireBudget(this.connection.limits.maxBatchBytes);
        budget.reserve(128);
        const decoded = decodePackedRows(reply.rows, budget);
        this.cost = reply.cost;
        if (reply.plan && reply.done) {
          this.finalPlan = reply.plan;
          this.plan = reply.plan.map((node) => ({ ...node, ...unknownRows, actualCost: 0n }));
        } else if (reply.plan) this.plan = reply.plan;
        else if (reply.done && this.plan.length) {
          const actuals = reply.actuals;
          this.finalPlan =
            actuals?.length === this.plan.length
              ? this.plan.map((node, i) => {
                  const [
                    actualCost,
                    actualRows,
                    inputRows,
                    rowsRemoved,
                    loops,
                    hashBuildRows,
                    hashProbeRows,
                  ] = actuals[i]!;
                  return {
                    ...node,
                    actualCost,
                    actualRows,
                    inputRows,
                    rowsRemoved,
                    loops,
                    hashBuildRows,
                    hashProbeRows,
                  };
                })
              : [];
        }
        if (reply.done && reply.paths)
          this.finalPaths = Object.freeze(reply.paths.map((path) => Object.freeze(path)));
        this.done = reply.done;
        this.batch = decoded.rows;
        if (this.batch.length === 0) {
          this.exhausted = true;
          this.clearBatch();
          this.closed = true;
          return { done: true, value: undefined };
        }
      }
      return this.takeRow();
    } catch (error) {
      this.clearBatch();
      this.closed = true;
      try {
        await this.connection.call(
          "cursor.close",
          { cursor: this.cursor },
          this.session,
          this.transaction,
        );
      } catch {
        /* Preserve the statement/transport failure. */
      }
      throw error;
    }
  }

  /** Release the handle. Repeated calls are safe. */
  close(): Promise<void> {
    if (this.closing) return this.closing;
    this.closing = this.tail.then(async () => {
      if (this.closed) return;
      this.closed = true;
      this.clearBatch();
      if (!this.done)
        await this.connection.call(
          "cursor.close",
          { cursor: this.cursor },
          this.session,
          this.transaction,
        );
    });
    this.tail = this.closing.catch(() => {});
    return this.closing;
  }

  /** Release remaining rows on early iteration exit. */
  async return(): Promise<IteratorResult<T>> {
    await this.close();
    return { done: true, value: undefined };
  }
  /** Release this handle and its resources. */
  async [Symbol.asyncDispose](): Promise<void> {
    await this.close();
  }
}

export type StatementInput = { sql: string; params?: readonly Param[] };

/** Shared SQL surface of databases, sessions and transactions. T asserts the row shape without runtime validation. */
export interface Queryable {
  /** Execute and drain the statement, returning its command tag. */
  run(sql: string, params?: readonly Param[], options?: OperationOptions): Promise<RunResult>;
  /** Read the first row or undefined. */
  get<T = Row>(
    sql: string,
    params?: readonly Param[],
    options?: OperationOptions,
  ): Promise<T | undefined>;
  /** Collect object rows up to runtime.maxCollectBytes. */
  all<T = Row>(sql: string, params?: readonly Param[], options?: OperationOptions): Promise<T[]>;
  /** Stream object rows. The last duplicate column name wins. */
  query<T = Row>(
    sql: string,
    params?: readonly Param[],
    options?: OperationOptions,
  ): Promise<Rows<T>>;
  /** Stream exact tagged values in column order. */
  queryValues(
    sql: string,
    params?: readonly Param[],
    options?: OperationOptions,
  ): Promise<Rows<Value[]>>;
  /** Prepare a reusable statement on this handle. */
  prepare(sql: string): Promise<PreparedStatement>;
  /** Execute in order, stopping on the first failure. Adds no transaction. */
  batch(statements: readonly StatementInput[], options?: OperationOptions): Promise<RunResult[]>;
  /** Execute a SQL script atomically. */
  executeScript(sql: string, options?: OperationOptions): Promise<ScriptSummary>;
}

type Target = { sql: string } | { statement: number };
class Handle {
  protected readonly connection: RuntimeConnection;
  protected readonly sessionId?: number;
  protected readonly transactionId?: number;
  protected readonly signal?: AbortSignal;
  protected closed = false;
  constructor(
    connection: RuntimeConnection,
    session?: number,
    transaction?: number,
    signal?: AbortSignal,
  ) {
    this.connection = connection;
    this.sessionId = session;
    this.transactionId = transaction;
    this.signal = signal;
  }
  private operation(options: OperationOptions): OperationOptions {
    if (!this.signal || options.signal === this.signal) return options;
    return {
      signal: options.signal ? AbortSignal.any([this.signal, options.signal]) : this.signal,
    };
  }
  protected call(
    op: string,
    args: Record<string, unknown> = {},
    options: OperationOptions = {},
  ): Promise<unknown> {
    if (this.closed) return Promise.reject(new TransportError("CLOSED", "handle is closed"));
    return this.connection.call(
      op,
      args,
      this.sessionId,
      this.transactionId,
      isControlOperation(op) && op !== "commit" ? {} : this.operation(options),
    );
  }
  protected async openRows<T>(
    target: Target,
    params: readonly Param[],
    options: OperationOptions,
    objects: boolean,
    collect = false,
  ): Promise<Rows<T>> {
    const limits = this.connection.limits;
    const operation = this.operation(options);
    const result = (await this.call(
      "query",
      { ...target, params: encodeParams(params, new WireBudget(limits.maxQueuedBytes)) },
      operation,
    )) as QueryReply;
    return new Rows<T>(
      this.connection,
      result,
      this.sessionId,
      this.transactionId,
      operation,
      objects,
      collect ? new WireBudget(limits.maxCollectBytes) : undefined,
    );
  }
  protected async command(
    target: Target,
    params: readonly Param[],
    options: OperationOptions,
  ): Promise<RunResult> {
    return (await this.call(
      "execute",
      {
        ...target,
        params: encodeParams(params, new WireBudget(this.connection.limits.maxQueuedBytes)),
      },
      options,
    )) as RunResult;
  }
  protected async commands(
    inputs: readonly (Target & { params?: readonly Param[] })[],
    options: OperationOptions,
  ): Promise<RunResult[]> {
    const budget = new WireBudget(this.connection.limits.maxQueuedBytes);
    budget.reserve(32 + inputs.length * 8);
    const statements = inputs.map((input) => {
      const target = "sql" in input ? { sql: input.sql } : { statement: input.statement };
      budget.reserve(64 + ("sql" in input ? input.sql.length * 2 : 0));
      return { ...target, params: encodeParams(input.params ?? [], budget) };
    });
    return (await this.call("batch", { statements }, options)) as RunResult[];
  }
}

async function first<T>(cursor: Promise<Rows<T>>): Promise<T | undefined> {
  const rows = await cursor;
  try {
    const row = await rows.next();
    return row.done ? undefined : row.value;
  } finally {
    await rows.close();
  }
}

async function collectRows<T>(cursor: Promise<Rows<T>>): Promise<T[]> {
  const result: T[] = [];
  for await (const row of await cursor) result.push(row);
  return result;
}

class QueryHandle extends Handle implements Queryable {
  /** Execute and drain the statement, returning its command tag. */
  run(sql: string, params: readonly Param[] = [], options: OperationOptions = {}) {
    return this.command({ sql }, params, options);
  }
  /** Stream object rows. T is an unchecked assertion. */
  query<T = Row>(sql: string, params: readonly Param[] = [], options: OperationOptions = {}) {
    return this.openRows<T>({ sql }, params, options, true);
  }
  /** Stream exact tagged values in column order. */
  queryValues(sql: string, params: readonly Param[] = [], options: OperationOptions = {}) {
    return this.openRows<Value[]>({ sql }, params, options, false);
  }
  /** Read the first row or undefined. T is an unchecked assertion. */
  get<T = Row>(sql: string, params: readonly Param[] = [], options: OperationOptions = {}) {
    return first(this.query<T>(sql, params, options));
  }
  /** Collect object rows up to runtime.maxCollectBytes. T is an unchecked assertion. */
  all<T = Row>(sql: string, params: readonly Param[] = [], options: OperationOptions = {}) {
    return collectRows(this.openRows<T>({ sql }, params, options, true, true));
  }
  /** Prepare a reusable statement on this handle. */
  async prepare(sql: string): Promise<PreparedStatement> {
    const { statement } = (await this.call("prepare", { sql })) as { statement: number };
    return new PreparedStatement(
      this.connection,
      statement,
      this.sessionId,
      this.transactionId,
      this.signal,
    );
  }
  /** Execute in order, stopping on the first failure. Adds no transaction. */
  batch(statements: readonly StatementInput[], options: OperationOptions = {}) {
    return this.commands(statements, options);
  }
  /** Execute a SQL script atomically. */
  async executeScript(sql: string, options: OperationOptions = {}): Promise<ScriptSummary> {
    return (await this.call("script", { sql }, options)) as ScriptSummary;
  }
}

export class PreparedStatement extends Handle {
  private readonly id: number;
  private closing?: Promise<void>;
  constructor(
    connection: RuntimeConnection,
    id: number,
    session?: number,
    transaction?: number,
    signal?: AbortSignal,
  ) {
    super(connection, session, transaction, signal);
    this.id = id;
  }
  /** Execute and drain the statement, returning its command tag. */
  run(params: readonly Param[] = [], options: OperationOptions = {}) {
    return this.command({ statement: this.id }, params, options);
  }
  /** Stream object rows. T is an unchecked assertion. */
  query<T = Row>(params: readonly Param[] = [], options: OperationOptions = {}) {
    return this.openRows<T>({ statement: this.id }, params, options, true);
  }
  /** Stream exact tagged values in column order. */
  queryValues(params: readonly Param[] = [], options: OperationOptions = {}) {
    return this.openRows<Value[]>({ statement: this.id }, params, options, false);
  }
  /** Read the first row or undefined. T is an unchecked assertion. */
  get<T = Row>(params: readonly Param[] = [], options: OperationOptions = {}) {
    return first(this.query<T>(params, options));
  }
  /** Collect object rows up to runtime.maxCollectBytes. T is an unchecked assertion. */
  all<T = Row>(params: readonly Param[] = [], options: OperationOptions = {}) {
    return collectRows(this.openRows<T>({ statement: this.id }, params, options, true, true));
  }
  /** Run one statement per binding, in order. Adds no transaction. */
  async batch(bindings: readonly (readonly Param[])[], options: OperationOptions = {}) {
    if (bindings.length * 8 > this.connection.limits.maxQueuedBytes)
      throw new TransportError("RESULT_TOO_LARGE", "batch bindings exceed the request limit");
    return this.commands(
      bindings.map((params) => ({ statement: this.id, params })),
      options,
    );
  }
  /** Release the handle. Repeated calls are safe. */
  close(): Promise<void> {
    if (this.closing) return this.closing;
    const closing = this.call("statement.close", { statement: this.id })
      .then(() => {})
      .catch((error) => {
        // A rejected admission did not close the worker handle; permit cleanup to retry.
        this.closed = false;
        this.closing = undefined;
        throw error;
      });
    this.closed = true;
    this.closing = closing;
    return closing;
  }
  /** Release this handle and its resources. */
  async [Symbol.asyncDispose](): Promise<void> {
    await this.close();
  }
}

export class Session extends QueryHandle {
  private closing?: Promise<void>;

  /** Prepare a SELECT with strict diagnostic access and join choices. */
  async prepareWithPlan(sql: string, request: readonly string[]): Promise<PreparedStatement> {
    const { statement } = (await this.call("prepareWithPlan", { sql, request })) as {
      statement: number;
    };
    return new PreparedStatement(this.connection, statement, this.sessionId);
  }

  /** Start a transaction and reserve this session until it ends. */
  async begin({ readOnly = false, signal }: TransactionOptions = {}): Promise<Transaction> {
    const { transaction } = (await this.call("begin", { writable: !readOnly }, { signal })) as {
      transaction: number;
    };
    return new Transaction(this.connection, this.sessionId!, transaction, signal);
  }
  /** Commit the current transaction. */
  async commit(): Promise<void> {
    await this.call("commit");
  }
  /** Discard the current transaction. */
  async rollback(): Promise<void> {
    await this.call("rollback");
  }
  /** Read transaction state and cumulative session cost. */
  async status(): Promise<{ status: TxStatus; inTransaction: boolean; lifetimeCost: bigint }> {
    return (await this.call("status")) as {
      status: TxStatus;
      inTransaction: boolean;
      lifetimeCost: bigint;
    };
  }
  /** Total cost charged to this session. */
  async lifetimeCost(): Promise<bigint> {
    return (await this.status()).lifetimeCost;
  }
  /** Change session settings for subsequent statements. */
  async configure(settings: SessionSettings): Promise<void> {
    await this.call("configure", normalizeLimits(settings));
  }
  /** Commit on success and roll back on error. Use tx for all work in the callback. */
  async transaction<R>(
    fn: (tx: Transaction) => R | Promise<R>,
    options: TransactionOptions = {},
  ): Promise<R> {
    const tx = await this.begin(options);
    try {
      const result = await fn(tx);
      await tx.commit();
      return result;
    } catch (error) {
      try {
        await tx.rollback();
      } catch {
        /* Preserve the callback/commit failure. */
      }
      throw error;
    }
  }
  /** Release the handle. Repeated calls are safe. */
  close(): Promise<void> {
    if (this.closing) return this.closing;
    const closing = this.call("session.close")
      .then(() => {})
      .catch((error) => {
        this.closed = false;
        this.closing = undefined;
        throw error;
      });
    this.closed = true;
    this.closing = closing;
    return closing;
  }
  /** Release this handle and its resources. */
  async [Symbol.asyncDispose](): Promise<void> {
    await this.close();
  }
}

export class Transaction extends QueryHandle {
  /** Commit the current transaction. */
  async commit(): Promise<void> {
    if (this.closed) return;
    // Retain the proxy on failure so a callback can still roll back when admission was
    // rejected. If COMMIT actually ended the block, the worker rejects its stale token.
    await this.call("commit");
    this.closed = true;
  }
  /** Discard the current transaction. */
  async rollback(): Promise<void> {
    if (this.closed) return;
    await this.call("rollback");
    this.closed = true;
  }
  /** Roll back if still open. */
  async close(): Promise<void> {
    await this.rollback();
  }
  /** Release this handle and its resources. */
  async [Symbol.asyncDispose](): Promise<void> {
    await this.rollback();
  }
}

export class Database extends QueryHandle {
  /** Open a session retaining settings, temporary tables and transaction state. */
  async session(options: SessionOptions = {}): Promise<Session> {
    const { session } = (await this.call("session.open", { options: sessionOptions(options) })) as {
      session: number;
    };
    return new Session(this.connection, session);
  }
  /** Pin a read-only snapshot until the session closes. */
  async readSession(options: SessionOptions = {}): Promise<Session> {
    const { session } = (await this.call("session.open", {
      options: sessionOptions(options),
      mode: "read",
    })) as { session: number };
    return new Session(this.connection, session);
  }
  /** Run a transaction on a fresh session. Use tx for all work in the callback. */
  async transaction<R>(
    fn: (tx: Transaction) => R | Promise<R>,
    options: TransactionOptions = {},
  ): Promise<R> {
    const session = await this.session();
    try {
      return await session.transaction(fn, options);
    } finally {
      await session.close();
    }
  }
  /** Attach a fresh memory database or an existing Node file under an exact name. */
  async attach(name: string, options: AttachOptions = {}): Promise<void> {
    await this.call("attach", { name, options: normalizeLimits(options) });
  }
  /** Remove an attachment when no readers pin its snapshot. */
  async detach(name: string): Promise<void> {
    await this.call("detach", { name });
  }
  /** Rebuild indexes affected by collation version changes. Returns the count of upgraded collations. */
  async upgradeCollations(): Promise<number> {
    return (await this.call("upgradeCollations")) as number;
  }
  /** Replace the post-commit listener, or remove it with null. Listener promises are not awaited. */
  async setCommitHook(hook: CommitHook | null): Promise<void> {
    await this.call("setCommitHook", { enabled: hook !== null });
    this.connection.hook = hook;
  }
  /** Set a handle-wide committed-storage limit for main or an attachment; non-positive is unlimited. */
  async setMaxStorageBytes(name: string, bytes: bigint | number): Promise<void> {
    await this.call("setMaxStorageBytes", {
      name,
      bytes: normalizeLimits({ maxStorageBytes: bytes }).maxStorageBytes,
    });
  }
  /** Committed storage in bytes (memory page high-water or file live pages), excluding pending writes. */
  async storageBytes(name: string): Promise<bigint> {
    return (await this.call("storageBytes", { name })) as bigint;
  }
  /**
   * Rewrite database `name` (`"main"`, matched exactly) as the garbage-free image of its committed
   * snapshot, returning its dead pages (spec/design/api.md §2.6). Never waits: `55006` while a
   * session holds a write transaction or a read session, transaction or cursor is open; `25006`
   * read-only. On OPFS the image is written to a `<name>.jedcompact` journal and copied over the
   * database; an open after a crash finishes the copy (spec/design/hosts.md §5.1).
   */
  async compact(name: string): Promise<void> {
    await this.call("compact", { name });
  }
  /**
   * Copy database `"main"` into the new file `destination` while the database stays in use
   * (spec/design/api.md §2.10). `form` is `"page_identical"` (the copy keeps the database's page
   * numbering and transaction ID; the form that can seed a replica) or `"compacted"` (the smallest
   * copy, as `compact` would leave the database). The copy holds what was committed when the backup
   * began; it reads as a read session does and never waits for a writer. `destination` is a path on
   * this machine and must not exist (`58P02`); a failed backup leaves no file there. Attachments are
   * not copied, and an encrypted database's copy is encrypted under the same credential. `22023`
   * for any other `form`, `0A000` for a page-identical backup of an in-memory database and in the
   * browser. Other operations on this database wait until the backup finishes.
   */
  async backup(destination: string, form: BackupForm): Promise<void> {
    await this.call("backup", { destination, form });
  }
  /**
   * The `txid` of the newest commit to database `name` (`"main"` or an attachment, matched exactly)
   * this handle can see now, after bringing it up to date with other processes as a read begin does
   * (spec/design/api.md §2.9). Equal values mean nothing committed to it in between. `42704` for
   * `temp` or an unknown name.
   */
  async dataVersion(name: string): Promise<bigint> {
    return (await this.call("dataVersion", { name })) as bigint;
  }
  /**
   * The `txid` of the newest commit to database `name` (`"main"` or an attachment, matched exactly)
   * known durable in its own file (spec/design/api.md §2.11). Under `synchronous: "off"` it trails
   * the newest commit until a flush, and after an open it is `0n` until this handle's first barrier.
   * An in-memory database reports its committed `txid`. `42704` for `temp` or an unknown name,
   * `0A000` for a database reached as a page client.
   */
  async durableVersion(name: string): Promise<bigint> {
    return (await this.call("durableVersion", { name })) as bigint;
  }
  /**
   * Bring `durableVersion(name)` to `txid`, running the flush that gets it there, and resolve whether
   * it was reached (spec/design/api.md §2.11). It never waits for another process: on a page-service
   * owner whose writer gate a page client holds it resolves `false` (not yet), and the host tries
   * again. A read-only handle runs no barrier, so a `txid` above its floor is `25006`. `22023` for a
   * `txid` above the database's committed `txid`; `58030` when the flush fails, after which the
   * database must be reopened.
   */
  async waitDurable(name: string, txid: bigint): Promise<boolean> {
    return (await this.call("waitDurable", { name, txid })) as boolean;
  }
  /**
   * Make every commit to database `name` durable now (spec/design/api.md §2.11): an explicit flush
   * point for a `synchronous: "off"` handle. A no-op with nothing pending, in memory and on a
   * read-only handle. `55P03` on a page-service owner whose writer gate a page client holds; `58030`
   * when the flush fails, after which the database must be reopened.
   */
  async flush(name: string): Promise<void> {
    await this.call("flush", { name });
  }
  /**
   * Export database `name` (`"main"` or an attachment, matched exactly) as bytes (spec/design/api.md
   * §2.8): the clean from-scratch image of its committed state, which `deserializeDatabase` loads and
   * which is also a valid database file. It pins a snapshot as a read session does and never waits
   * for the writer; uncommitted changes are not included. `42704` for an unknown name, `0A000` for an
   * encrypted database; an image larger than `runtime.maxResultBytes` fails `RESULT_TOO_LARGE`.
   */
  async serialize(name: string): Promise<Uint8Array> {
    return (await this.call("serialize", { name })) as Uint8Array;
  }
  /**
   * Check database `name` (`"main"` or an attachment, matched exactly) and return its findings
   * (spec/design/integrity-check.md): every page its committed generation reaches is read and
   * verified, and under level `full` (the default) every index is checked against its
   * table. With `constraints`, declared constraints (NOT NULL, typmods, CHECK, uniqueness, foreign
   * keys) are also re-checked against the stored rows. A finding is a fact about the database, never an error; the call rejects only with
   * `42704` for an unknown name, `57014` when `signal` aborts it, or an I/O error. It pins a
   * snapshot as a read session does and never waits for the writer. Stops after `maxFindings`
   * (default 100; 0 for no limit) and then sets `truncated`.
   */
  async integrityCheck(
    name: string,
    options: IntegrityCheckOptions = {},
  ): Promise<IntegrityReport> {
    const { signal, level, constraints, maxFindings } = options;
    return (await this.call(
      "integrityCheck",
      { name, level, constraints, maxFindings },
      { signal },
    )) as IntegrityReport;
  }
  /**
   * Rewrap the data key of the encrypted file database `name` for `credential`, rewriting only the
   * key block (spec/design/api.md, Encryption at rest). A passphrase is stretched with `kdf` before
   * the writer is taken. Never waits: `55006` while a session holds a write transaction; `28P03`
   * for a plaintext file; `55000` in memory; `25006` read-only; `22023` for a malformed credential
   * or Argon2id parameters out of range.
   */
  async changeCredential(name: string, credential: Credential, kdf?: Argon2Params): Promise<void> {
    await this.call("changeCredential", { name, credential, kdf });
  }
  /**
   * Rewrite the file database `name` under a new data key: encrypted for `credential` (rotating the
   * key, or encrypting a plaintext file — which needs `scratchEncryption: "on"`), or plaintext when
   * it is null. It replaces the file as compaction does, with compaction's limits (`55006`), on
   * OPFS through the same journal.
   */
  async rekey(name: string, credential: Credential | null, kdf?: Argon2Params): Promise<void> {
    await this.call("rekey", { name, credential, kdf });
  }
  /** Release the handle. Repeated calls are safe. */
  close(): Promise<void> {
    this.closed = true;
    return this.connection.close();
  }
  /** Release this handle and its resources. */
  async [Symbol.asyncDispose](): Promise<void> {
    await this.close();
  }
}

function sessionOptions(options: SessionOptions): Record<string, unknown> {
  const { defaultPrivileges, ...settings } = options;
  const privileges = defaultPrivileges?.reduce((set, p) => set.with(p), PrivilegeSet.empty());
  return {
    ...normalizeLimits(settings),
    defaultPrivileges: privileges ? { bits: privileges.bits } : undefined,
  };
}
