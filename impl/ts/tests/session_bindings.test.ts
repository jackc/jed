// Host-only API checks for session.md §6.1. The SQL contract is in types/host_context_jed.test.
import assert from "node:assert/strict";
import { test } from "node:test";
import {
  createMemoryDatabase,
  EngineError,
  Environment,
  intValue,
  SessionKey,
  type HostContext,
} from "../src/lib.ts";

function state(code: string) {
  return (e: unknown) => e instanceof EngineError && e.code() === code;
}

test("bindings use key identity and distinguish absent, zero and null values", () => {
  const left = new SessionKey<bigint>();
  const right = new SessionKey<bigint>();
  const nullable = new SessionKey<bigint | null>();
  const builder = Environment.builder();
  for (const [name, key] of [
    ["read_left", left],
    ["read_right", right],
    ["read_null", nullable],
  ] as const) {
    builder.registerFunction({
      name,
      argTypes: [],
      result: "i64",
      volatility: "stable",
      kernel: (ctx) => {
        const value = key.get(ctx);
        return intValue(value === undefined ? -1n : value === null ? -2n : value);
      },
    });
  }
  const db = createMemoryDatabase({ environment: builder.build() });
  const bindings = [left.bind(0n), right.bind(2n), nullable.bind(null)];
  const session = db.session({ bindings });
  bindings.length = 0;
  const sql = "SELECT read_left() AS a, read_right() AS b, read_null() AS c";
  assert.deepEqual(session.get(sql), { a: 0n, b: 2n, c: -2n });
  assert.deepEqual(db.get(sql), { a: -1n, b: -1n, c: -1n });
  session.close();
  const duplicate = { bindings: [left.bind(1n), left.bind(2n)] };
  assert.throws(() => db.session(duplicate), state("22023"));
  assert.throws(() => db.readSession(duplicate), state("22023"));
  assert.throws(() => db.writeSession(duplicate), state("22023"));
  db.execute("CREATE TABLE t (id i64)");
  assert.equal(db.oldestLiveTxid(), db.version);
  db.close();
});

test("lazy values belong to sessions and survive rollback, option reuse and a retained cursor", () => {
  const tenant = new SessionKey<bigint>();
  let initialized = 0;
  const counter = new SessionKey(() => {
    initialized++;
    return { count: 0n };
  });
  const environment = Environment.builder()
    .registerFunction({
      name: "read_counter",
      argTypes: ["i64"],
      result: "i64",
      volatility: "volatile",
      kernel: (ctx) => intValue(tenant.get(ctx)! + ++counter.get(ctx)!.count),
    })
    .build();
  const db = createMemoryDatabase({ environment });
  db.execute("CREATE TABLE t (id i64 PRIMARY KEY)");
  db.execute("INSERT INTO t VALUES (1), (2)");
  const options = { bindings: [tenant.bind(40n)] };
  const a = db.session(options);
  const b = db.session(options);
  const c = db.readSession({ bindings: [tenant.bind(10n), counter.bind({ count: 5n })] });
  const stmt = c.prepareStatement("SELECT read_counter(id) FROM t ORDER BY id");
  assert.deepEqual([...c.queryPrepared(stmt)], [[intValue(16n)], [intValue(17n)]]);
  c.close();
  assert.equal(initialized, 0);
  a.execute("BEGIN");
  assert.deepEqual(a.get("SELECT read_counter(1) AS n"), { n: 41n });
  a.rollback();
  const ar = a.queryPrepared(stmt);
  const br = b.queryPrepared(stmt);
  const ai = ar[Symbol.iterator]();
  const bi = br[Symbol.iterator]();
  assert.deepEqual(ai.next().value, [intValue(42n)]);
  assert.deepEqual(bi.next().value, [intValue(41n)]);
  a.close();
  b.close();
  assert.deepEqual(bi.next().value, [intValue(42n)]);
  assert.deepEqual(ai.next().value, [intValue(43n)]);
  assert.equal(initialized, 2);
  ar.close();
  br.close();
  db.close();
});

test("a forbidden or ignored lookup cannot initialize session state", () => {
  let initialized = 0;
  const lazy = new SessionKey(() => ++initialized);
  const unbound = new SessionKey<number>();
  const ignore = (ctx: HostContext) => {
    try {
      lazy.get(ctx);
    } catch {
      // Context failures must still fail the call.
    }
    return intValue(1n);
  };
  const builder = Environment.builder();
  builder.registerFunction({
    name: "forbidden_read",
    argTypes: [],
    result: "i64",
    volatility: "immutable",
    kernel: ignore,
  });
  builder.registerFunction({
    name: "unbound_read",
    argTypes: [],
    result: "i64",
    volatility: "immutable",
    kernel: (ctx) => intValue(BigInt(unbound.get(ctx) ?? 1)),
  });
  builder.registerFunction({
    name: "prepare_read",
    argTypes: [],
    result: "i64",
    volatility: "stable",
    prepare: ignore,
    kernel: () => intValue(1n),
  });
  builder.registerType({
    name: "input_read",
    componentId: "test/input_read",
    class: "int64",
    sessionInput: (ctx: HostContext) => BigInt(lazy.get(ctx)!),
    output: (value: bigint) => String(value),
  });
  const db = createMemoryDatabase({ environment: builder.build() });
  assert.throws(() => db.execute("SELECT forbidden_read()"), state("38004"));
  assert.throws(() => db.execute("SELECT unbound_read()"), state("38004"));
  assert.throws(() => db.execute("SELECT prepare_read()"), state("0A000"));
  assert.throws(() => db.execute("SELECT 'x'::input_read"), state("0A000"));
  assert.equal(initialized, 0);
  db.close();
});

test("a speculative batch defers first initialization to actual evaluation", () => {
  let batchSize = 0;
  const initializedAt: number[] = [];
  const key = new SessionKey(() => {
    initializedAt.push(batchSize);
    return 1n;
  });
  const environment = Environment.builder()
    .registerFunction({
      name: "with_binding",
      argTypes: ["i64"],
      result: "i64",
      volatility: "stable",
      batchKernel: (ctx, args, out) => {
        batchSize = args[0]!.length;
        const n = key.get(ctx)!;
        for (const _value of args[0]!) out.push(intValue(n));
      },
    })
    .build();
  const db = createMemoryDatabase({ environment });
  db.execute("CREATE TABLE t (id i64 PRIMARY KEY)");
  db.execute("INSERT INTO t SELECT g FROM generate_series(1, 200) AS g");
  const s = db.session();
  const sql = "SELECT with_binding(id) AS v FROM t ORDER BY id";
  assert.equal(s.all(sql).length, 200);
  assert.deepEqual(initializedAt, [1]);
  assert.equal(s.all(sql).length, 200);
  assert.deepEqual(initializedAt, [1]);
  s.close();
  db.close();
});

test("worker transport identifiers are local to each frozen environment", () => {
  const key = new SessionKey<bigint>();
  const builder = Environment.builder();
  const before = builder.build();
  builder.registerSessionBinding("test/id", key, () => 42n);
  assert.throws(() => builder.registerSessionBinding("test/id", key, () => 7n), state("22023"));
  const after = builder.build().toBuilder().build();
  const bindings = [{ id: "test/id", data: 42n }];
  assert.throws(() => before.decodeSessionBindings(bindings), state("22023"));
  assert.deepEqual(after.decodeSessionBindings(bindings), [key.bind(42n)]);
});

test("reusable call frames and aggregate entries release their session references", () => {
  const key = new SessionKey<bigint>();
  const contexts = new Set<HostContext>();
  const read = (ctx: HostContext) => {
    contexts.add(ctx);
    return key.get(ctx)!;
  };
  const environment = Environment.builder()
    .registerFunction({
      name: "session_input",
      argTypes: [],
      result: "i64",
      volatility: "stable",
      kernel: (ctx) => intValue(read(ctx)),
    })
    .registerAggregate({
      name: "session_total",
      args: ["i64"],
      state: "i64",
      result: "i64",
      volatility: "stable",
      initial: intValue(0n),
      step: (ctx, _state, [v]) => intValue(read(ctx) + (v.kind === "int" ? v.int : 0n)),
      final: (ctx, value) => intValue(read(ctx) + (value.kind === "int" ? value.int : 0n)),
    })
    .build();
  const db = createMemoryDatabase({ environment });
  const stmt = db.prepareStatement("SELECT session_total(session_input())");
  for (const n of [1n, 3n]) {
    const s = db.session({ bindings: [key.bind(n)] });
    assert.deepEqual([...s.queryPrepared(stmt)], [[intValue(n * 3n)]]);
    for (const ctx of contexts) assert.equal(ctx.boundExec(), null);
    s.close();
  }
  db.close();
});
