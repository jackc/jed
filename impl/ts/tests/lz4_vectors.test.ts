// Cross-check: the TS LZ4-block encoder must reproduce the byte-exact vectors in
// spec/fileformat/lz4_vectors.toml (CLAUDE.md §8; spec/fileformat/lz4.md §4). The encoder is
// pinned — a library would diverge (large-values.md §6) — so these vectors are what guarantee
// the Rust, Go, TS, and Ruby codecs emit identical compressed bytes (which the goldens and the
// deterministic cost both depend on). The decoder is checked by round-tripping each vector.
// Mirrors impl/rust/tests/lz4_vectors.rs and impl/go/lz4_test.go.

import { test } from "node:test";
import assert from "node:assert/strict";
import { lz4Ascii, lz4Compress, lz4Decompress } from "../src/lz4.ts";
import { readTomlTables, specPath } from "./tomlmini.ts";
import { bytesEqual, bytesToHex } from "./util.ts";

function unhex(s: string): Uint8Array {
  assert.equal(s.length % 2, 0, "odd hex length");
  const out = new Uint8Array(s.length / 2);
  for (let i = 0; i < out.length; i++) out[i] = parseInt(s.slice(i * 2, i * 2 + 2), 16);
  return out;
}

test("LZ4 encoder matches the pinned vectors", () => {
  const rows = readTomlTables(specPath("fileformat/lz4_vectors.toml"), "vector");
  assert.ok(rows.length >= 10, "vector corpus unexpectedly small");
  for (const row of rows) {
    const name = row.str("name");
    const input = unhex(row.str("input_hex"));
    const comp = lz4Compress(input);
    assert.equal(bytesToHex(comp), row.str("compressed_hex"), `${name}: compressed bytes`);
    assert.ok(bytesEqual(lz4Decompress(comp, input.length), input), `${name}: round-trip`);
    assert.equal(
      lz4Ascii(comp, input.length),
      input.every((b) => b < 128),
      name,
    );
  }
});

test("ASCII proofs follow extended literals and overlapping match history", () => {
  const block = Uint8Array.from([
    0xff,
    255,
    2,
    ...new Uint8Array(272).fill(65),
    1,
    0,
    255,
    1,
    0,
    35,
    2,
    14,
    39,
    2,
    0x10,
    66,
  ]);
  const length = 272 + 275 + 4 + 18 + 1;
  assert.ok(lz4Decompress(block, length).every((b) => b < 128));
  assert.ok(lz4Ascii(block, length));
  for (const index of [3, 274, block.length - 1]) {
    const bad = block.slice();
    bad[index] = 0x80;
    assert.equal(lz4Ascii(bad, length), false);
  }
  for (let n = 0; n < block.length; n++)
    assert.equal(lz4Ascii(block.subarray(0, n), length), false);
});

// Exercise every short-copy boundary, including unaligned source and
// destination words, overlaps and long runs ending mid-period. These
// legal blocks need not be ones the canonical encoder would produce.
test("LZ4 matches repeat the entire preceding period", () => {
  const prefix = Array.from({ length: 37 }, (_, i) => 13 + 5 * i);
  for (const offset of [1, 2, 3, 4, 5, 7, 8, 9, 14, 31, 37]) {
    for (const size of [4, 5, 6, 7, 8, 9, 18, 19, 31, 32, 33, 274, 1049]) {
      const block = [0xf0 | Math.min(size - 4, 15), prefix.length - 15, ...prefix, offset, 0];
      if (size >= 19) {
        let extra = size - 19;
        while (extra >= 255) {
          block.push(255);
          extra -= 255;
        }
        block.push(extra);
      }
      block.push(0x10, 0xff);
      const expected = [...prefix];
      for (let i = 0; i < size; i++) expected.push(expected[expected.length - offset]!);
      expected.push(0xff);
      const actual = lz4Decompress(Uint8Array.from(block), expected.length);
      assert.deepEqual(actual, Uint8Array.from(expected), `offset ${offset}, size ${size}`);
    }
  }
});

test("short LZ4 matches use only the decoded prefix of a reused buffer", () => {
  const prefix = Array.from({ length: 257 }, (_, i) => i & 255);
  const block = [0xf0, prefix.length - 15, ...prefix, 8, 0];
  const expected = [...prefix, ...prefix.slice(-8, -4)];
  const matches = [
    [4, 257],
    [5, 8],
    [6, 7],
    [7, 9],
    [8, 8],
    [9, 4],
    [4, 8],
  ] as const;
  for (const [size, distance] of matches) {
    block.push(size - 4, distance & 255, distance >> 8);
    for (let i = 0; i < size; i++) expected.push(expected[expected.length - distance]!);
  }
  const storage = new Uint8Array(expected.length + 16).fill(0xfe);
  const actual = lz4Decompress(
    Uint8Array.from([...block, 0]),
    expected.length,
    storage.subarray(1),
  );
  assert.deepEqual(actual, Uint8Array.from(expected));
  assert.equal(storage[0], 0xfe);
  assert.equal(storage[expected.length + 1], 0xfe);
});

test("the longest overlapping LZ4 match belongs to just one decoded block", () => {
  // Three runs of 70, 100 and 80 bytes at distances 1, 2 and 1.
  const block = Uint8Array.of(
    0x1f,
    65,
    1,
    0,
    70 - 19,
    0x1f,
    66,
    2,
    0,
    100 - 19,
    0x0f,
    1,
    0,
    80 - 19,
    0,
  );
  const run = { start: 0, offset: 0, length: 0 };
  const scratch = new Uint8Array(512);
  const raw = lz4Decompress(block, 252, scratch, run);
  assert.deepEqual(raw, lz4Decompress(block, 252));
  assert.deepEqual(run, { start: 72, offset: 2, length: 100 });
  lz4Decompress(Uint8Array.of(0x10, 65), 1, scratch, run);
  assert.equal(run.length, 0);
});

test("malformed LZ4 blocks are data_corrupted", () => {
  // After the first two matches exactly 16 bytes are available, even
  // if the decoder wrote a full eight bytes for the four-byte second one.
  const short = [0x80, 1, 2, 3, 4, 5, 6, 7, 8, 8, 0, 0, 8, 0];
  const cases: [string, number[], number][] = [
    ["offset beyond short prefix", [...short, 4, 17, 0, 0], 24],
    ["missing token after short run", [...short, 4, 8, 0], 24],
    ["short copy cannot supply tail", [...short, 0], 20],
    ["truncated literals", [0x50], 5],
    ["truncated literal extension", [0xf0, 0xff], 270],
    ["truncated offset", [0x10, 0x61, 0x01], 5],
    ["truncated match extension", [0x1f, 0x61, 0x01, 0x00, 0xff], 275],
    ["missing final token", [0x40, 1, 2, 3, 4, 4, 0], 8],
    ["short match too long", [0x44, 1, 2, 3, 4, 4, 0, 0], 11],
    ["overlap too long", [0x2f, 1, 2, 2, 0, 13, 0], 33],
    ["zero offset", [0x14, 0x61, 0x00, 0x00, 0x00], 10],
    ["offset beyond prefix", [0x14, 0x61, 0x05, 0x00, 0x00], 10],
    ["output overflow", [0x1f, 0x61, 0x01, 0x00, 0xff, 0xff, 0x00], 4],
    ["length mismatch", [0x10, 0x61], 2],
  ];
  for (const [name, comp, rawLen] of cases) {
    assert.equal(lz4Ascii(Uint8Array.from(comp), rawLen), false, name);
    assert.throws(
      () => lz4Decompress(Uint8Array.from(comp), rawLen),
      (e: Error) => e.message.includes("XX001") || /corrupt/.test(String(e)),
      name,
    );
  }
});
