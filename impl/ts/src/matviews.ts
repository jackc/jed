// Materialized views (spec/design/materialized-views.md): the pure helpers. A materialized view is a
// view entry flagged `materialized` (its definition and dependencies, views.md) plus a same-named
// table (its rows): reading it reads the table, and a fill empties the table and runs `INSERT INTO
// main.mv <body>`, so its rows, cost, and errors are that INSERT's. The Engine methods — CREATE /
// REFRESH MATERIALIZED VIEW, the fill, the 55000 admission gate, and the hooks in DROP / ALTER /
// FOREIGN KEY / DML — live in executor.ts beside the view methods. Mirrors
// impl/rust/src/executor/matviews.rs and impl/go matviews.go.

import type { IndexDef } from "./catalog.ts";
import { type EngineError, engineError } from "./errors.ts";

// matviewNotSupported is the 0A000 of a materialized-view narrowing.
export function matviewNotSupported(msg: string): EngineError {
  return engineError("feature_not_supported", msg);
}

// notAMatview is `"x" is not a materialized view` (42809), hinted with the statement for the
// relation's kind (materialized-views.md §6); hint is null where PostgreSQL gives none.
export function notAMatview(name: string, hint: string | null): EngineError {
  const err = engineError("wrong_object_type", `"${name}" is not a materialized view`);
  return hint === null ? err : err.hinted(hint);
}

// qualifiesForConcurrentRefresh reports whether an index lets `REFRESH … CONCURRENTLY` run
// (materialized-views.md §3.2): a unique B-tree index with no predicate whose every key element is a
// column (an expression key does not qualify, as in PostgreSQL).
export function qualifiesForConcurrentRefresh(ix: IndexDef): boolean {
  return (
    ix.unique &&
    ix.kind === "btree" &&
    (ix.predicate ?? null) === null &&
    ix.keys.every((k) => k.kind === "column")
  );
}
