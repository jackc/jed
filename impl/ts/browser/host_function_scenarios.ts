/// <reference types="vite/client" />
// Application code exercises the package exports and Vite's normal worker bundling pattern.
import { createDatabase, createMemoryDatabase, openDatabase, TransportError } from "jed-ts/browser";
import customWorkerUrl from "./workers/custom_worker.ts?worker&url";
import probeWorkerUrl from "./workers/probe_worker.ts?worker&url";

function customWorker(): Worker {
  return new Worker(new URL("./workers/custom_worker.ts", import.meta.url), { type: "module" });
}

function trackTermination(worker: Worker): () => number {
  const terminate = worker.terminate.bind(worker);
  let calls = 0;
  worker.terminate = () => {
    calls++;
    terminate();
  };
  return () => calls;
}

export async function isolatedFunctionsScenario() {
  const a = await createMemoryDatabase({ workerFactory: customWorker });
  const b = await createMemoryDatabase({ workerFactory: customWorker });
  try {
    const exact = await a.get("SELECT app_add($1::i64) AS n", 9007199254740993n);
    const first = await a.get("SELECT app_next() AS n");
    const second = await a.get("SELECT app_next() AS n");
    const independent = await b.get("SELECT app_next() AS n");
    const strict = await a.get("SELECT app_add(NULL::i64) AS n");
    const session = await a.readSession({ bindings: [{ id: "app/tenant", data: 42n }] });
    const bound = await session.get("SELECT app_tenant() AS id, app_requests() AS n");
    const unbound = await a.get("SELECT app_tenant() AS id, app_requests() AS n");
    await session.close();
    return {
      exact: String(exact?.n),
      bindings: [bound?.id, bound?.n, unbound?.id, unbound?.n].map(String),
      counters: [first?.n, second?.n, independent?.n].map(String),
      strict: strict?.n,
    };
  } finally {
    await a.close();
    await b.close();
  }
}

export async function persistentFunctionsScenario(name: string) {
  const db = await createDatabase(name, { workerFactory: customWorker });
  try {
    await db.execute("CREATE TABLE t (n i64)");
    await db.execute("INSERT INTO t VALUES (app_add(1::i64))");
  } finally {
    await db.close();
  }
  const reopened = await openDatabase(name, { workerFactory: customWorker });
  try {
    const result = await reopened.get("SELECT n, app_add(n) AS added FROM t");
    return { persisted: String(result?.n), registeredAgain: String(result?.added) };
  } finally {
    await reopened.close();
  }
}

export async function failedConfigurationScenario(name: string) {
  const seed = await createDatabase(name);
  try {
    await seed.execute("CREATE TABLE t (n i64)");
    await seed.execute("INSERT INTO t VALUES (7)");
  } finally {
    await seed.close();
  }
  let terminations = () => 0;
  let code = "";
  let message = "";
  try {
    const unexpected = await createDatabase(name, {
      runtime: { maxWorkers: 1 },
      workerFactory() {
        const worker = new Worker(new URL("./workers/failing_worker.ts", import.meta.url), {
          type: "module",
        });
        terminations = trackTermination(worker);
        return worker;
      },
    });
    await unexpected.close();
    throw new Error("failed configuration unexpectedly opened a database");
  } catch (error) {
    if (!(error instanceof TransportError)) throw error;
    code = error.code;
    message = error.message;
  }
  // Failed create must not truncate the existing file or leak its worker quota/OPFS handle.
  const recovered = await openDatabase(name, {
    workerFactory: customWorker,
    runtime: { maxWorkers: 1 },
  });
  try {
    const result = await recovered.get("SELECT app_add(n) AS n FROM t");
    return { code, message, terminations: terminations(), recovered: String(result?.n) };
  } finally {
    await recovered.close();
  }
}

export async function workerOwnershipScenario() {
  const factoryError = new Error("worker construction failed");
  let preservedError = false;
  try {
    await createMemoryDatabase({
      runtime: { maxWorkers: 1 },
      workerFactory() {
        throw factoryError;
      },
    });
  } catch (error) {
    preservedError = error === factoryError;
  }
  const worker = customWorker();
  const terminations = trackTermination(worker);
  // This limit also proves that the throwing factory released its reservation.
  const a = await createMemoryDatabase({ workerFactory: () => worker, runtime: { maxWorkers: 1 } });
  let reused = "";
  try {
    try {
      await createMemoryDatabase({ workerFactory: () => worker, runtime: { maxWorkers: 2 } });
    } catch (error) {
      if (!(error instanceof TransportError)) throw error;
      reused = error.code;
    }
    // Rejection must preserve the first owner's connection and release the failed reservation.
    const b = await createMemoryDatabase({
      workerFactory: customWorker,
      runtime: { maxWorkers: 2 },
    });
    try {
      const alive = await a.get("SELECT app_next() AS n");
      await Promise.all([a.close(), a.close()]);
      let reusedClosed = "";
      try {
        await createMemoryDatabase({ workerFactory: () => worker, runtime: { maxWorkers: 2 } });
      } catch (error) {
        if (!(error instanceof TransportError)) throw error;
        reusedClosed = error.code;
      }
      return {
        preservedError,
        reused,
        reusedClosed,
        alive: String(alive?.n),
        terminations: terminations(),
      };
    } finally {
      await b.close();
    }
  } finally {
    await a.close();
  }
}

type ForeignRealm = { window: Window & typeof globalThis; remove(): void };

// Whether a probe worker constructed from `realm` starts (true) or is aborted (false).
function probeStarts(realm: Window & typeof globalThis): Promise<boolean> {
  const worker = new realm.Worker(new URL(probeWorkerUrl, location.href), { type: "module" });
  return new Promise<boolean>((resolve) => {
    worker.addEventListener("message", () => resolve(true));
    worker.addEventListener("error", () => resolve(false));
  }).finally(() => worker.terminate());
}

// A hidden same-origin iframe, returned once its realm has started a dedicated worker. For a short
// window after a frame's document commits (a few milliseconds, longer under load), Chromium aborts
// every worker started from it: the script is never requested and the worker fires a bare error
// event. Once one worker has started from the frame, later ones do. Under load (the ci gate runs
// suites in parallel) the window failed about one cross-realm test in six. Nothing the page can
// observe marks its end: the frame's load event, a timer turn, a browser round trip from the frame
// (Web Locks) and navigating the frame to a real same-origin document each only narrowed it. So the
// realm is ready when a probe worker has actually started; a probe aborted inside the window is
// followed by another.
async function foreignRealm(): Promise<ForeignRealm> {
  const frame = document.createElement("iframe");
  frame.hidden = true;
  document.body.append(frame);
  const frameWindow = frame.contentWindow as Window & typeof globalThis;
  try {
    for (let probes = 1; !(await probeStarts(frameWindow)); probes++) {
      if (probes === 10) throw new Error("a fresh iframe could not start a dedicated worker");
    }
  } catch (error) {
    frame.remove();
    throw error;
  }
  return { window: frameWindow, remove: () => frame.remove() };
}

export async function crossRealmWorkerScenario() {
  const realm = await foreignRealm();
  const worker = new realm.window.Worker(new URL(customWorkerUrl, location.href), {
    type: "module",
  });
  let db: Awaited<ReturnType<typeof createDatabase>> | undefined;
  try {
    db = await createMemoryDatabase({ workerFactory: () => worker });
    const result = await db.get("SELECT app_add(1::i64) AS n");
    return { foreignRealm: !(worker instanceof Worker), value: String(result?.n) };
  } finally {
    if (db !== undefined) await db.close();
    else worker.terminate();
    realm.remove();
  }
}

// Starts a probe worker from each of `count` fresh foreign realms and reports how many failed to
// start. Each worker is constructed as soon as its realm is ready, as in the cross-realm scenario;
// inserting every frame first would give the early frames time and hide the window. With the bare
// about:blank frames foreignRealm returned before, bursts in sixteen busy pages lost workers on every
// run; this is the regression check for foreignRealm's readiness.
export async function foreignRealmBurstScenario(count: number): Promise<number> {
  const starts: Promise<boolean>[] = [];
  const realms: ForeignRealm[] = [];
  const workers: Worker[] = [];
  try {
    for (let i = 0; i < count; i++) {
      const realm = await foreignRealm();
      realms.push(realm);
      const worker = new realm.window.Worker(new URL(probeWorkerUrl, location.href), {
        type: "module",
      });
      workers.push(worker);
      starts.push(
        new Promise<boolean>((resolve) => {
          worker.addEventListener("message", () => resolve(true));
          worker.addEventListener("error", () => resolve(false));
        }),
      );
    }
    const started = await Promise.all(starts);
    return started.filter((ok) => !ok).length;
  } finally {
    for (const worker of workers) worker.terminate();
    for (const realm of realms) realm.remove();
  }
}
