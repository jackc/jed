// A page client's commit refused after its plan leaves the handle usable (deferred-interior.md §9.11),
// whether the revocation reaches the client at the commit's first frame or at a page read the commit
// makes after the pager began it (here the live-page verification walk's, under `verify_live: 1`).
// The simulator's transcripts agree across cores either way, so this checks the outcome itself: the
// refused commit reports 25P03 and the client's next commit lands. Mirrors the Go
// TestRevocationACommitReadReportsLeavesTheHandleUsable and the Rust
// a_revocation_a_commit_read_reports_leaves_the_handle_usable.

import "../src/crc32_node.ts";

import assert from "node:assert/strict";
import { test } from "node:test";

import { parseTrace, SimRunner } from "../src/sim/runner.ts";

const trace = (verify: boolean): string =>
  [
    "# format: simulation",
    "# profile: service",
    "# seed: 1",
    "# page_size: 256",
    "# processes: service",
    "# clock: 1700000000000000",
    ...(verify ? ["# verify_live: 1"] : []),
    "open w1 write p0",
    "on w1 CREATE TABLE t (id i64 PRIMARY KEY, c text)",
    "on w1 INSERT INTO t (id, c) SELECT g, md5(CAST(g AS text)) FROM generate_series(1, 300) g",
    "commit w1",
    "spawn p1",
    "open w2 write p1",
    "on w2 UPDATE t SET c = c || 'x' WHERE id = 150",
    "revoke commit",
    "commit w2",
    "open w3 write p1",
    "on w3 UPDATE t SET c = c || 'y' WHERE id = 10",
    "commit w3",
    "check",
    "",
  ].join("\n");

for (const verify of [false, true]) {
  test(`sim: a client commit revoked after its plan (verify_live ${verify ? 1 : 0})`, () => {
    const runner = new SimRunner(parseTrace(trace(verify)));
    runner.run();
    assert.equal(runner.violation, "");
    const lines = runner.transcript.join("").trim().split("\n");
    const commits = lines.filter((l) => l.includes('"op":"commit"') && !l.includes('"sid":"w1"'));
    assert.equal(commits.length, 2, lines.join("\n"));
    assert.match(commits[0]!, /"sid":"w2","error":"25P03"/);
    assert.match(commits[1]!, /"sid":"w3","version":3,"role":"client"/);
  });
}
