// Browser adapter for the shared async runtime. SQL executes in a dedicated worker;
// the application thread only admits requests and consumes bounded typed batches.
import { acquireWorker, Database, RuntimeConnection } from "../async/client.ts";
import { TransportError } from "../async/errors.ts";
import { runtimeLimits, type RuntimeOptions, type RuntimeTransport } from "../async/protocol.ts";

export * from "../async/public.ts";
import { normalizeLimits } from "../async/options.ts";
import type { Argon2Params, Credential } from "../crypto.ts";

/** The worker host settings every browser constructor takes. */
export type BrowserHostOptions = {
  /** Default writer wait in milliseconds, 5000 when omitted. Zero disables the timeout. */
  lockTimeoutMs?: number | bigint;
  /** Select the TypeScript execution worker. */
  backend?: "typescript";
  /** Unicode bundle to load in the worker. */
  unicodeData?: Uint8Array;
  /** Time zone bundle to load in the worker. */
  timeZoneData?: Uint8Array;
  /** Worker admission, result and handle limits. */
  runtime?: RuntimeOptions;
  /** Creates a fresh dedicated worker running startDatabaseWorker. Jed owns its lifetime. */
  workerFactory?: () => Worker;
};

/** The handle settings of an OPFS open (and of a create, which takes every one but readOnly). */
export type BrowserOpenOptions = BrowserHostOptions & {
  /** Open for reading only. */
  readOnly?: boolean;
  /** Page cache budget in bytes. */
  cacheBytes?: number | bigint;
  /** The default work-memory budget of every session on the handle; 0 or unset ⇒ 256 MiB. */
  workMem?: number | bigint;
  /** Commit durability mode. Defaults to on. */
  synchronous?: "on" | "off";
  /**
   * How long a synchronous "off" batch may stay pending, in milliseconds, before it is flushed
   * (spec/design/validated-cow.md §4.1). 0 turns the time-based flush off; default 1000.
   */
  flushIntervalMs?: number | bigint;
  /** Committed storage ceiling in bytes. Non-positive means unlimited. */
  maxStorageBytes?: number | bigint;
  /**
   * Creates or opens the file encrypted (a passphrase or a 32-byte key; spec/fileformat/encrypted.md).
   * Pages are sealed and opened through WebCrypto in the worker. Needs a pageSize of at least 1024.
   */
  credential?: Credential;
};

/**
 * A new OPFS file's settings (spec/design/api.md §2.1): the open settings plus the create-time file
 * settings. readOnly is 22023 on a create.
 */
export type BrowserCreateOptions = BrowserOpenOptions & {
  /** Page size in bytes for a new database. */
  pageSize?: number;
  /** Argon2id parameters a passphrase credential is stretched with at create. */
  kdf?: Argon2Params;
};

/** A new in-memory database's settings (spec/design/api.md §2.1). */
export type BrowserMemoryOptions = BrowserHostOptions & {
  /** Page size in bytes for a new database. */
  pageSize?: number;
  /** Committed storage ceiling in bytes. Non-positive means unlimited. */
  maxStorageBytes?: number | bigint;
};

export type BrowserDeserializeOptions = BrowserHostOptions & { maxStorageBytes?: number | bigint };

// A worker cannot serve two connections or be restarted after a database closes.
// Weak ownership tracking does not retain workers after application references disappear.
const ownedWorkers = new WeakSet<Worker>();

function browserTransport(worker: Worker): RuntimeTransport {
  return {
    postMessage(request) {
      worker.postMessage(request);
    },
    onMessage(receive) {
      worker.addEventListener("message", (event) => receive(event.data));
    },
    onFailure(fail) {
      worker.addEventListener("error", (event) => {
        event.preventDefault();
        fail(new Error(event.message || "database worker failed"));
      });
      worker.addEventListener("messageerror", () =>
        fail(new Error("database worker reply could not be decoded")),
      );
    },
    terminate() {
      worker.terminate();
    },
  };
}

async function connect(
  mode: "create" | "memory" | "open" | "deserialize",
  options:
    | BrowserMemoryOptions
    | (BrowserCreateOptions & { path: string })
    | (BrowserOpenOptions & { path: string })
    | (BrowserDeserializeOptions & { image: Uint8Array }),
): Promise<Database> {
  if (options.backend !== undefined && options.backend !== "typescript") {
    throw new TransportError("UNSUPPORTED", "this package provides the typescript backend");
  }
  const limits = runtimeLimits(options.runtime);
  const release = acquireWorker(limits);
  let worker: Worker;
  try {
    worker = options.workerFactory
      ? options.workerFactory()
      : new Worker(new URL("./worker.ts", import.meta.url), { type: "module" });
    // A valid Worker can come from another same-origin realm. Check the required
    // transport methods without relying on the calling realm's constructor identity.
    if (
      worker === null ||
      typeof worker !== "object" ||
      typeof worker.postMessage !== "function" ||
      typeof worker.addEventListener !== "function" ||
      typeof worker.terminate !== "function"
    ) {
      throw new TransportError("PROTOCOL", "workerFactory must return a dedicated Worker");
    }
    if (ownedWorkers.has(worker)) {
      throw new TransportError("PROTOCOL", "workerFactory must create a fresh Worker");
    }
    ownedWorkers.add(worker);
  } catch (error) {
    release();
    throw error;
  }
  let connection: RuntimeConnection;
  try {
    connection = new RuntimeConnection(
      browserTransport(worker),
      limits,
      globalThis.crossOriginIsolated && typeof SharedArrayBuffer !== "undefined",
      release,
    );
  } catch (error) {
    try {
      worker.terminate();
    } finally {
      release();
    }
    throw error;
  }
  try {
    const { runtime: _runtime, workerFactory: _workerFactory, ...settings } = options;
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
 * Create a new worker-owned database stored in OPFS under `path` (spec/design/api.md §2.1): `58P02`
 * if it exists, `22023` for an empty path or `readOnly`.
 */
export function createDatabase(
  path: string,
  options: BrowserCreateOptions = {},
): Promise<Database> {
  return connect("create", { ...options, path });
}

/** Create a new worker-owned in-memory database (spec/design/api.md §2.1). */
export function createMemoryDatabase(options: BrowserMemoryOptions = {}): Promise<Database> {
  return connect("memory", options);
}

/** Open an existing OPFS file. A handle owns its exclusive access until close resolves. */
export function openDatabase(path: string, options: BrowserOpenOptions = {}): Promise<Database> {
  return connect("open", { ...options, path });
}

/**
 * Build an in-memory database from the bytes of a database image (spec/design/api.md §2.8): a jed
 * database file's bytes, or what `serialize` returned. The bytes are copied to the worker and count
 * against `runtime.maxQueuedBytes`. Later commits change only the in-memory copy. A malformed image
 * is `XX001`; an encrypted one is `55000`.
 */
export function deserializeDatabase(
  image: Uint8Array,
  options: BrowserDeserializeOptions = {},
): Promise<Database> {
  return connect("deserialize", { ...options, image });
}
