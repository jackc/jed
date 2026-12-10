// Operator, aggregate and cast definitions (builtin-registration.md D12 item 7, step D12b) on the
// surface the corpus cannot express (CLAUDE.md §7): the entries' bytes. Their presence in
// operator_table.jed, their corruption at load and a file opening without a definition's function
// are in fileformat_golden.test.ts. Behavior is the corpus's (ddl/create_operator_jed.test,
// create_aggregate_jed.test, create_cast_jed.test and their siblings). Mirrors
// impl/go/opdef_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  aggEntryBody,
  castEntryBody,
  decodeAggEntry,
  decodeCastEntry,
  decodeOperEntry,
  operEntryBody,
} from "../src/format.ts";
import type { AggDef, CastDef, OperDef } from "../src/opdef.ts";

const bytes = (s: string): Uint8Array => Uint8Array.from([...s].map((c) => c.charCodeAt(0)));

const HASH_OPER: OperDef = {
  name: "###",
  left: "i64",
  right: "i64",
  func: "add8",
  commutator: "###",
  negator: "",
  restrict: "opaque",
};
// PLAIN is a plain aggregate's ordered-set fields (format v81).
const PLAIN = {
  orderedSet: false,
  numDirect: 0,
  hypothetical: false,
  finalExtra: false,
  kernel: "",
};
const S2_AGG: AggDef = {
  name: "s2",
  args: ["i64"],
  sfunc: "add8",
  stype: "i64",
  finalFunc: "neg8",
  initCond: "10",
  msfunc: "",
  minvfunc: "",
  mstype: "",
  mfinalFunc: "",
  minitCond: null,
  combineFunc: "",
  ...PLAIN,
};
const CENTS_CAST: CastDef = {
  source: "cents",
  target: "i64",
  func: "cent_val",
  context: "assignment",
};

test("definition entry bodies", () => {
  const oper = bytes("\x00\x03###\x00\x03i64\x00\x03i64\x00\x04add8\x00\x03###\x00\x00\x00");
  const agg = bytes(
    "\x00\x02s2\x00\x01\x00\x03i64\x00\x04add8\x00\x03i64\x00\x04neg8\x01\x00\x00\x00\x0210",
  );
  const cast = bytes("\x00\x05cents\x00\x03i64\x00\x08cent_val\x01");
  assert.deepEqual(operEntryBody(HASH_OPER), oper);
  assert.deepEqual(aggEntryBody(S2_AGG), agg);
  assert.deepEqual(castEntryBody(CENTS_CAST), cast);
  assert.deepEqual(decodeOperEntry("###(i64,i64)", oper), HASH_OPER);
  assert.deepEqual(decodeAggEntry("s2(i64)", agg), S2_AGG);
  assert.deepEqual(decodeCastEntry("cents,i64", cast), CENTS_CAST);
  // s0(*): no arguments; s3(i64): a moving implementation, a moving initial condition and a
  // combine function (format v78).
  const none = { msfunc: "", minvfunc: "", mstype: "", mfinalFunc: "", minitCond: null };
  const s0: AggDef = {
    name: "s0",
    args: [],
    sfunc: "neg8",
    stype: "i64",
    finalFunc: "",
    initCond: "1",
    ...none,
    combineFunc: "",
    ...PLAIN,
  };
  const s3: AggDef = {
    name: "s3",
    args: ["i64"],
    sfunc: "add8",
    stype: "i64",
    finalFunc: "",
    initCond: null,
    msfunc: "add8",
    minvfunc: "sub8",
    mstype: "i64",
    mfinalFunc: "neg8",
    minitCond: "0",
    combineFunc: "add8",
    ...PLAIN,
  };
  const s0Bytes = bytes("\x00\x02s0\x00\x00\x00\x04neg8\x00\x03i64\x00\x00\x01\x00\x00\x00\x011");
  const s3Bytes = bytes(
    "\x00\x02s3\x00\x01\x00\x03i64\x00\x04add8\x00\x03i64\x00\x00\x0e" +
      "\x00\x04add8\x00\x04sub8\x00\x03i64\x00\x04neg8\x00\x00\x00\x010\x00\x04add8",
  );
  assert.deepEqual(aggEntryBody(s0), s0Bytes);
  assert.deepEqual(aggEntryBody(s3), s3Bytes);
  assert.deepEqual(decodeAggEntry("s0()", s0Bytes), s0);
  assert.deepEqual(decodeAggEntry("s3(i64)", s3Bytes), s3);
  // s4(i64 ORDER BY i64) … HYPOTHETICAL: flags 1|16|32 (initcond, ordered-set, hypothetical) and one
  // direct argument; x(i64 ORDER BY i64) … FINALFUNC_EXTRA: flags 16|64 (format v81).
  const s4: AggDef = {
    name: "s4",
    args: ["i64", "i64"],
    sfunc: "add8",
    stype: "i64",
    finalFunc: "add8",
    initCond: "0",
    ...none,
    combineFunc: "",
    orderedSet: true,
    numDirect: 1,
    hypothetical: true,
    finalExtra: false,
    kernel: "",
  };
  const x: AggDef = {
    name: "x",
    args: ["i64", "i64"],
    sfunc: "add8",
    stype: "i64",
    finalFunc: "fin",
    initCond: null,
    ...none,
    combineFunc: "",
    orderedSet: true,
    numDirect: 1,
    hypothetical: false,
    finalExtra: true,
    kernel: "",
  };
  const s4Bytes = bytes(
    "\x00\x02s4\x00\x02\x00\x03i64\x00\x03i64\x00\x04add8\x00\x03i64\x00\x04add8\x31\x00\x00\x00\x010\x00\x01",
  );
  const xBytes = bytes(
    "\x00\x01x\x00\x02\x00\x03i64\x00\x03i64\x00\x04add8\x00\x03i64\x00\x03fin\x50\x00\x01",
  );
  assert.deepEqual(aggEntryBody(s4), s4Bytes);
  assert.deepEqual(aggEntryBody(x), xBytes);
  assert.deepEqual(decodeAggEntry("s4(i64,i64)", s4Bytes), s4);
  assert.deepEqual(decodeAggEntry("x(i64,i64)", xBytes), x);
  // k(*) (KERNEL = 'star_count'): three empty names, flags 0x80 alone, then the kernel (format v82).
  const k: AggDef = {
    name: "k",
    args: [],
    sfunc: "",
    stype: "",
    finalFunc: "",
    initCond: null,
    ...none,
    combineFunc: "",
    orderedSet: false,
    numDirect: 0,
    hypothetical: false,
    finalExtra: false,
    kernel: "star_count",
  };
  const kBytes = bytes("\x00\x01k\x00\x00\x00\x00\x00\x00\x00\x00\x80\x00\x0astar_count");
  assert.deepEqual(aggEntryBody(k), kBytes);
  assert.deepEqual(decodeAggEntry("k()", kBytes), k);
});
