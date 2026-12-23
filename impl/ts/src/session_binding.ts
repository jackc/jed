// A key lives with its extension. Each executing session owns a separate map of values.
// The symbols and map never travel through the worker protocol (session.md §6.1).
import { engineError } from "./errors.ts";
import type { HostContext } from "./host_context.ts";

const key = Symbol("session key");
export const readBinding = Symbol("read session binding");

/** A local binding produced by SessionKey.bind, for an in-worker session. */
export type SessionBinding = { readonly [key]: symbol; readonly value: unknown };

export class SessionKey<T> {
  readonly #id = Symbol();
  readonly #initialize?: () => T;

  /** With an initializer, the first read produces a value private to the executing session. */
  constructor(initialize?: () => T) {
    if (initialize !== undefined && typeof initialize !== "function") {
      throw engineError("invalid_parameter_value", "invalid session binding initializer");
    }
    this.#initialize = initialize;
  }

  /** Supply a value at session creation. This takes precedence over the initializer. */
  readonly bind = (value: T): SessionBinding => ({ [key]: this.#id, value });

  /** Read inside a stable or volatile kernel. Undefined means no binding or initializer. */
  get(ctx: HostContext): T | undefined {
    return ctx[readBinding](this.#id, this.#initialize);
  }
}

export function checkBindingValue(value: unknown): void {
  if (value === undefined || value instanceof Promise) {
    throw engineError("invalid_parameter_value", "session bindings require a synchronous value");
  }
}

export function newSessionBindings(bindings?: readonly SessionBinding[]): Map<symbol, unknown> {
  const values = new Map<symbol, unknown>();
  if (bindings === undefined) return values;
  if (!Array.isArray(bindings)) {
    throw engineError("invalid_parameter_value", "expected an array of session bindings");
  }
  for (const binding of bindings) {
    const id = binding?.[key];
    if (typeof id !== "symbol")
      throw engineError("invalid_parameter_value", "invalid session binding");
    if (values.has(id)) throw engineError("invalid_parameter_value", "duplicate session binding");
    checkBindingValue(binding.value);
    values.set(id, binding.value);
  }
  return values;
}
