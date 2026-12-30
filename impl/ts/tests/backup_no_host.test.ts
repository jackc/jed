// Database.backup on a host with no file system (spec/design/api.md §2.10): the backup itself is a
// Node-host module that file.ts registers, so a runtime that never loads file.ts (the browser worker)
// answers 0A000. This file imports no Node storage module, which is what a browser bundle sees; the
// test runner gives each file its own process. Host-API surface (CLAUDE.md §7).

import assert from "node:assert/strict";
import { test } from "node:test";

import { EngineError } from "../src/errors.ts";
import { buildInMemory } from "../src/shared.ts";

function code(fn: () => void): string {
  try {
    fn();
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    throw e;
  }
  throw new Error("expected an EngineError, but no error was thrown");
}

test("backup is 0A000 where no host backup is registered", () => {
  const db = buildInMemory(4096);
  db.execute("CREATE TABLE t (id i64 PRIMARY KEY)");
  assert.equal(
    code(() => db.backup("backup.jed", "compacted")),
    "0A000",
  );
  assert.equal(
    code(() => db.backup("backup.jed", "page_identical")),
    "0A000",
  );
  // The form is checked first, as on a host that can back up.
  assert.equal(
    code(() => db.backup("backup.jed", "full" as "compacted")),
    "22023",
  );
  db.close();
});
