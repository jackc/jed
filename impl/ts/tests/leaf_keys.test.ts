// SQL cannot distinguish a direct key patch from a fallback, or check
// every byte of a leaf's stored suffixes and directory.
import assert from "node:assert/strict";
import { test } from "node:test";
import { encodeLeafPax, parseLeafView, patchLeafKeys, Sealer } from "../src/format.ts";

function checkPatches(width: number, original: Uint8Array[]) {
  const encode = (keys: Uint8Array[]) => {
    const payload = encodeLeafPax(
      [],
      width,
      keys,
      keys.map(() => []),
      Sealer.plain(4096),
      () => assert.fail("unexpected overflow"),
      [],
    );
    return parseLeafView(payload, keys.length, []);
  };
  const page = encode(original);
  const before = page.payload.slice();
  return (edits: (number | Uint8Array)[], valid = true) => {
    const keys: Uint8Array[] = [];
    const slots = edits.map((item, i) => {
      if (typeof item === "number") return item;
      keys[i] = item;
      return -1;
    });
    const head = patchLeafKeys(page.payload, page.dirs, slots, keys);
    if (valid) {
      const full = encode(edits.map((item) => (typeof item === "number" ? original[item]! : item)));
      assert.deepEqual(head, full.payload.subarray(0, full.dirs.colDir));
    } else {
      assert.equal(head, null);
    }
    assert.deepEqual(page.payload, before);
  };
}

test("fixed key patches copy runs and change the prefix across carries", () => {
  const key = (i: number, tenant = 17) =>
    Uint8Array.of(128, 0, 0, tenant, 128, 0, 0, 0, 0, 0, i >>> 8, i);
  const check = checkPatches(
    12,
    Array.from({ length: 512 }, (_, i) => key(i * 2)),
  );
  check(Array.from({ length: 512 }, (_, i) => i).filter((i) => i % 31 !== 0));
  check([0, 1, 2, key(5), 3, 130, 131, 511]);
  check([key(1), 1, 2, 3, 117, key(255)]); // absorb one more byte
  check([key(0, 16), 0, 511, key(0, 18)]); // restore old prefix bytes
  check([0, key(2, 18), 3], false); // private key violates new prefix
  check([0, 300, key(0, 18), 511], false);
  check([0, key(8).subarray(1), 511], false);
  check([key(2, 18), 1, key(10, 18)], false); // originals violate private endpoints
  check([0, 130, 127], false); // newly absorbed byte differs
  check([250]);
});

test("variable key patches recompute end offsets, including empty suffixes", () => {
  const key = (...xs: number[]) => Uint8Array.of(1, 2, ...xs);
  const check = checkPatches(0, [key(), key(3), key(3, 4), key(3, 4, 5), key(3, 6), key(5)]);
  check([0, 1, 2, 4, 5]); // first key has no stored suffix
  check([0, 1, key(3, 1), 2, 3, 5]);
  check([1, 2, 3, 4]);
  check([0, 5]); // two keys with two prefix bytes would tie
  check([0]);
  check([0, 1, 2, Uint8Array.of(1, 3)]);
  check([Uint8Array.of(0), 0, 1, key(9)]);
  check([1, 0, 4], false);
  check([1, Uint8Array.of(2), 4], false);
});
