// The shape of an SQL array, independent of its element type (array.md §4).
import { engineError } from "./errors.ts";
import type { ArrayShape } from "./value.ts";

export const ARRAY_MAXDIM = 6;
export const ARRAY_MAX_SIZE = 134217727;

export function sameArrayShape(a: ArrayShape, b: ArrayShape): boolean {
  return (
    a.dims.length === b.dims.length &&
    a.dims.every((d, i) => d === b.dims[i] && a.lbounds[i] === b.lbounds[i])
  );
}

export function checkArrayRank(rank: number): void {
  if (rank > ARRAY_MAXDIM) {
    throw engineError(
      "program_limit_exceeded",
      `number of array dimensions (${rank}) exceeds the maximum allowed (${ARRAY_MAXDIM})`,
    );
  }
}

export function arraySizeError() {
  return engineError(
    "program_limit_exceeded",
    `array size exceeds the maximum allowed (${ARRAY_MAX_SIZE})`,
  );
}

export function checkArraySize(count: number): void {
  if (count > ARRAY_MAX_SIZE) throw arraySizeError();
}

// A newly specified shape must allow the subscript one past the end. An
// existing shape may end at INT32_MAX after array_prepend (array-functions.md §3.2).
export function checkBounds(dims: number[], lbounds: number[], origin: "new" | "existing"): void {
  for (let i = 0; i < dims.length; i++) {
    const lb = lbounds[i]!;
    if (!Number.isInteger(lb)) {
      throw engineError("array_subscript_error", "array lower bound must be an integer");
    }
    if (lb < -2147483648 || lb > 2147483647) {
      throw engineError("program_limit_exceeded", "array bound is out of integer range");
    }
    if (lb + dims[i]! - (origin === "existing" ? 1 : 0) > 2147483647) {
      throw engineError("program_limit_exceeded", `array lower bound is too large: ${lb}`);
    }
  }
}

export function checkArrayShape(
  dims: number[],
  lbounds: number[],
  count: number,
  origin: "new" | "existing",
): void {
  checkArrayRank(dims.length);
  if (dims.length !== lbounds.length) {
    throw engineError("array_subscript_error", "array dimensions and lower bounds do not match");
  }
  // Divide the actual element count to avoid multiplying untrusted lengths.
  const mismatch = "array dimensions and element count do not match";
  let remaining = count;
  for (const dim of dims) {
    if (!Number.isInteger(dim) || dim <= 0 || remaining % dim !== 0) {
      throw engineError("array_subscript_error", mismatch);
    }
    remaining /= dim;
  }
  if (remaining !== (dims.length === 0 ? 0 : 1)) {
    throw engineError("array_subscript_error", mismatch);
  }
  checkArraySize(count);
  checkBounds(dims, lbounds, origin);
}
