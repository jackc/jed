// Node entry point: application code never imports the engine or Node storage host.
import { Worker } from "node:worker_threads";
import type {
  CreateOptions as CoreCreateOptions,
  MemoryOptions as CoreMemoryOptions,
  OpenOptions as CoreOpenOptions,
} from "../file.ts";
import { acquireWorker, Database, RuntimeConnection } from "./client.ts";
import type { RuntimeOptions, RuntimeTransport } from "./protocol.ts";
import { TransportError } from "./errors.ts";

export * from "./public.ts";
import { normalizeLimits, type Limits } from "./options.ts";
type WorkerOptions = {
  /** Default writer wait in milliseconds, 5000 when omitted. Zero disables the timeout. */
  lockTimeoutMs?: number | bigint;
  /** Select the TypeScript execution worker. */
  backend?: "typescript";
  /** Worker admission, result and handle limits. */
  runtime?: RuntimeOptions;
  /** Unicode bundle to load in the worker. */
  unicodeData?: Uint8Array;
  /** Time zone bundle to load in the worker. */
  timeZoneData?: Uint8Array;
  /** Trusted host module URL exporting configure(EnvironmentBuilder); runs only in the worker. */
  extensionModule?: string;
};
export type CreateOptions = Limits<Omit<CoreCreateOptions, "environment">> & WorkerOptions;
export type MemoryOptions = Limits<Omit<CoreMemoryOptions, "environment">> & WorkerOptions;
export type OpenOptions = Limits<Omit<CoreOpenOptions, "environment">> & WorkerOptions;
export type DeserializeOptions = { maxStorageBytes?: number | bigint } & WorkerOptions;

function nodeTransport(worker: Worker): RuntimeTransport {
  return {
    postMessage: (request) => worker.postMessage(request),
    onMessage: (receive) => {
      worker.on("message", receive);
    },
    onFailure: (fail) => {
      worker.on("error", fail);
      worker.on("messageerror", fail);
      worker.on("exit", (code) => fail(new Error(`database execution worker exited (${code})`)));
    },
    terminate: async () => {
      await worker.terminate();
    },
  };
}

async function connect(
  mode: "create" | "memory" | "open" | "remote" | "deserialize",
  options:
    | MemoryOptions
    | (CreateOptions & { path: string })
    | (DeserializeOptions & { image: Uint8Array })
    | (OpenOptions & { path: string })
    | (OpenOptions & { command: string[]; name: string }),
): Promise<Database> {
  if (options.backend !== undefined && options.backend !== "typescript") {
    throw new TransportError("UNSUPPORTED", "this package provides the typescript backend");
  }
  const release = acquireWorker(options.runtime);
  let worker: Worker;
  try {
    worker = new Worker(new URL("./node-worker.ts", import.meta.url), {
      // Let Node inherit only worker-compatible flags normally. An eval/STDIN parent's
      // --input-type cannot apply to this file; the worker needs no custom loader.
      execArgv: process.execArgv.some((arg) => arg.startsWith("--input-type")) ? [] : undefined,
    });
  } catch (error) {
    release();
    throw error;
  }
  const connection = new RuntimeConnection(nodeTransport(worker), options.runtime, true, release);
  try {
    const { runtime: _runtime, ...settings } = options;
    await connection.call("open", {
      mode,
      options: normalizeLimits(settings),
      limits: connection.limits,
    });
    return new Database(connection);
  } catch (error) {
    try {
      await connection.close();
    } catch {
      /* Preserve the open error. */
    }
    throw error;
  }
}

/**
 * Create a new database file at `path` (spec/design/api.md §2.1): `58P02` if it exists, `22023` for
 * an empty path or `readOnly`. The open settings configure the handle exactly as `openDatabase`'s do.
 */
export function createDatabase(path: string, options: CreateOptions = {}): Promise<Database> {
  return connect("create", { ...options, path });
}
/** Create a new in-memory database (spec/design/api.md §2.1); it never touches the filesystem. */
export function createMemoryDatabase(options: MemoryOptions = {}): Promise<Database> {
  return connect("memory", options);
}
/** Open an existing database file in a dedicated Node worker. */
export function openDatabase(path: string, options: OpenOptions = {}): Promise<Database> {
  return connect("open", { ...options, path });
}

/**
 * Build an in-memory database from the bytes of a database image (spec/design/api.md §2.8): a jed
 * database file's bytes, or what `serialize` returned. The bytes are copied to the execution worker
 * and count against `runtime.maxQueuedBytes`. Later commits change only the in-memory copy. A
 * malformed image is `XX001`; an encrypted one is `55000`.
 */
export function deserializeDatabase(
  image: Uint8Array,
  options: DeserializeOptions = {},
): Promise<Database> {
  return connect("deserialize", { ...options, image });
}

/**
 * Open a database another machine (or process) serves over a stream (spec/pageservice/README.md
 * §5.3): a page client whose connection is the stdin and stdout of `command`, run once per
 * connection — `["ssh", "--", "db1", "jed pages '/srv/app.jed'"]` reaches `/srv/app.jed` on `db1`.
 * `name` identifies the database in this process (one handle per name, like a path). The handle runs
 * its own engine over pages fetched through the command, commits through it, reconnects by running
 * the command again, and never owns the database. `credential` unlocks an encrypted database and is
 * sent to the serving end, which needs it only when it must open the file itself. An open that
 * reaches nothing fails `08006` with the command's standard error. Unix only.
 */
export function openRemoteDatabase(
  command: string[],
  name: string,
  options: OpenOptions = {},
): Promise<Database> {
  return connect("remote", { ...options, command: [...command], name });
}
