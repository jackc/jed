import { parentPort, workerData } from "node:worker_threads";
import { pathToFileURL } from "node:url";
import { createProbeServer } from "./worker-common.mjs";
const root = workerData.root;
const { RuntimeServer } = await import(pathToFileURL(`${root}/impl/ts/src/async/server.ts`));
// A revision from before createMemoryDatabase creates in memory with createDatabase(options).
const core = await import(pathToFileURL(`${root}/impl/ts/src/file.ts`));
const createMemoryDatabase = core.createMemoryDatabase ?? core.createDatabase;
const receive = createProbeServer({
  RuntimeServer,
  open: () => createMemoryDatabase({ pageSize: 8192 }),
  schedule: (callback) => setImmediate(callback),
  send: (reply, transfer) => parentPort.postMessage(reply, transfer),
});
parentPort.on("message", receive);
