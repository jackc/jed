// OpenOptions.workMem === 0 means "the default budget" (256 MiB), NOT "unlimited" — the zero value must
// stay a safe finite budget so a bare open does not silently disable spill-to-disk. Unbounded /
// never-spill is reachable only at runtime via setWorkMem(0). This pins the options→session boundary
// that once diverged across cores (Go remapped 0→default; Rust/TS passed 0 through as unlimited).
// Host-API config surface + a deliberate cross-core alignment the corpus cannot express → a per-core
// unit test (CLAUDE.md §10). Mirrors impl/go/workmem_options_test.go and
// impl/rust/tests/work_mem_options.rs.

import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { DEFAULT_WORK_MEM } from "../src/spill.ts";
import { close, create, open } from "../src/tooling.ts";
import { createDatabase, createMemoryDatabase, openDatabase } from "../src/file.ts";
import type { Database } from "../src/shared.ts";

function seed(path: string): void {
  close(create(path, {})); // writes the initial durable image, then closes
}

test("OpenOptions.workMem = 0 is the default budget, not unlimited", () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-workmem-"));
  try {
    const path = join(dir, "wm.jed");
    seed(path);

    // unset ⇒ default
    let db = open(path, {});
    assert.equal(db.session.workMem, DEFAULT_WORK_MEM);
    close(db);

    // explicit 0 ⇒ default (NOT unlimited) — the regression guard
    db = open(path, { workMem: 0 });
    assert.equal(db.session.workMem, DEFAULT_WORK_MEM);
    close(db);

    // explicit budget passes through
    db = open(path, { workMem: 1 << 20 });
    assert.equal(db.session.workMem, 1 << 20);
    close(db);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("setWorkMem(0) reaches the unlimited (never-spill) budget at runtime", () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-workmem-"));
  try {
    const path = join(dir, "wm.jed");
    seed(path);
    // options 0 ⇒ default; runtime 0 ⇒ unlimited — the unbounded budget stays reachable via the setter.
    const db = open(path, {});
    assert.equal(db.session.workMem, DEFAULT_WORK_MEM);
    db.setWorkMem(0);
    assert.equal(db.session.workMem, 0);
    close(db);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// OpenOptions.workMem is the handle's default (api.md §2.1, spill.md §3): a session minted from the
// Database with SessionOptions.workMem unset starts from it, an explicit session value wins — for a
// created and a reopened file alike. It once reached only the engine that opened the file, so every
// Database session reported 256 MiB. TS's setWorkMem has no "back to default" input (0 is the
// runtime unlimited form), so there is no restore case here. Mirrors Go's
// TestHandleWorkMemReachesSessions.
test("OpenOptions.workMem is the default of every session minted from the handle", () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-workmem-"));
  const handle = 1 << 20;
  const explicit = 2 << 20;
  try {
    const path = join(dir, "handle_wm.jed");
    const check = (name: string, db: Database): void => {
      const unset = db.session({});
      assert.equal(unset.workMem, handle, `${name}: unset session`);
      unset.close();
      const zero = db.session({ workMem: 0 });
      assert.equal(zero.workMem, handle, `${name}: workMem 0 session`);
      zero.close();
      const set = db.session({ workMem: explicit });
      assert.equal(set.workMem, explicit, `${name}: explicit session`);
      set.close();
      const ro = db.readSession();
      assert.equal(ro.workMem, handle, `${name}: read session`);
      ro.close();
      const roSet = db.readSession({ workMem: explicit });
      assert.equal(roSet.workMem, explicit, `${name}: explicit read session`);
      roSet.close();
      const rw = db.writeSession();
      assert.equal(rw.workMem, handle, `${name}: write session`);
      rw.close();
    };
    const created = createDatabase(path, { workMem: handle, locking: "none", skipFsync: true });
    check("create", created);
    created.close();
    const opened = openDatabase(path, { workMem: handle, locking: "none", skipFsync: true });
    check("open", opened);
    opened.close();
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("an in-memory handle's sessions keep the default work_mem", () => {
  const db = createMemoryDatabase();
  const s = db.session({});
  assert.equal(s.workMem, DEFAULT_WORK_MEM);
  s.close();
  db.close();
});
