// The reserved component's tier of function and operator registrations (builtin-registration.md §7
// step 6a): every catalog.toml row — operator, scalar function, aggregate, set-returning and window
// function — and every name resolved by hand, registered by the generated registerCatalogRows
// (operators.ts), which registerBuiltins runs. Resolution reads a statement's registry
// (HostFunctions.reservedTier), never a module table; the tier answers the reserved component's part
// of each question, the host components' and the database's definitions answering theirs after it
// (D1). Every operator row, every scalar function row no resolver hook types, every window row and
// every aggregate row names its engine kernels (kernels.toml builtin, §7 step 6c item 1 (a)–(c)), as
// does each hand-resolved aggregate, attached on first use and bound by name (engine_kernel.ts); the
// hooked rows' arms are still chosen by their resolvers. Either way a registered row binds the node
// or plan it bound before, and it is still registered by an internal call (§5 item 4).
//
// Like a built-in type's entry (§3.6 item 2), the tier is built once per process and the same tier is
// registered into every builder, so building an environment does not grow with the catalog. It is
// immutable once built.
//
// This module imports nothing at runtime but the generated rows (and resolver_hooks.ts, which imports
// nothing but generated rows): module initializers (the operator facts, the trap classes, the cost
// overrides) build the tier, so it must be buildable before any other module of an import cycle has
// run.

import {
  type AggregateDesc,
  type OperatorDesc,
  registerCatalogRows,
  type SetReturningDesc,
  type WindowDesc,
} from "./operators.ts";
import { HOOK_NONE, type ResolverHookId, registerResolverHooks } from "./resolver_hooks.ts";
import type { AggregateKernel, RowKernel, WindowKernel } from "./engine_kernel.ts";
import type { HostFuncEntry } from "./extension.ts";
import type { HostAggEntry } from "./host_aggregate.ts";
import type { HostOperatorEntry } from "./host_type.ts";
import type { OperatorMemo } from "./reserved_operators.ts";
import type { HostCallForm } from "./host_call_form.ts";

// ReservedName is what the reserved tier registers under one name. scalar: a kind = "function" row;
// variadic: one of them VARIADIC; arrayFunc / rangeFunc: one of them has an anyarray / anyelement or
// an anyrange slot (the polymorphic array and range functions); handResolved / handSet: resolved by
// hand, returning a set.
export type ReservedName = {
  scalar: boolean;
  variadic: boolean;
  arrayFunc: boolean;
  rangeFunc: boolean;
  handResolved: boolean;
  handSet: boolean;
};

const NO_ROWS: readonly never[] = [];

// groupRows indexes the rows key admits by their key, each group in row order.
function groupRows<T>(rows: readonly T[], key: (r: T) => string | null): Map<string, T[]> {
  const out = new Map<string, T[]>();
  for (const r of rows) {
    const k = key(r);
    if (k === null) continue;
    const g = out.get(k);
    if (g === undefined) out.set(k, [r]);
    else g.push(r);
  }
  return out;
}

// polySlot reports whether a catalog slot makes its function a polymorphic array function: an array
// pseudo-family (executor.ts isArraySlot) or an element one (isElementSlot).
function polySlot(f: string): boolean {
  return (
    f === "anyarray" || f === "anycompatiblearray" || f === "anyelement" || f === "anycompatible"
  );
}

// ReservedTier holds the reserved component's registrations in registration (catalog) order and the
// indexes resolution reads them through. A registration is held by reference to its generated row.
export class ReservedTier {
  readonly operators: OperatorDesc[] = [];
  readonly aggregates: AggregateDesc[] = [];
  readonly setReturning: SetReturningDesc[] = [];
  readonly windows: WindowDesc[] = [];
  // handResolved lists the names resolved by hand (catalog.toml hand_resolved_functions), in
  // registration order; names holds their flags.
  readonly handResolved: string[] = [];
  // names holds each registered name's per-name facts.
  readonly names = new Map<string, ReservedName>();
  // scalarHooks and setHooks hold the resolver hook each name is registered with, for a call in an
  // expression and in FROM (builtin-registration.md §7 step 6b, registerResolverHooks).
  readonly scalarHooks = new Map<string, ResolverHookId>();
  readonly setHooks = new Map<string, ResolverHookId>();
  // rowKernels holds the engine kernels implementing each row (kernels.toml builtin), attached by
  // engine_kernel.ts rowKernelAt on the first lookup (a row a resolver hook types has none). It is
  // filled once, from the tier's rows alone, so it is the same whenever it is built.
  rowKernels: Map<OperatorDesc, RowKernel[]> | null = null;
  // windowKernels holds the window kernels implementing each window row's call forms (kernels.toml
  // window = true; builtin-registration.md §7 step 6c item 1 (c)), attached with rowKernels.
  windowKernels: Map<WindowDesc, WindowKernel[]> | null = null;
  // aggregateKernels holds the aggregate kernels implementing each aggregate row (kernels.toml
  // aggregate = true; builtin-registration.md §7 step 6c item 1 (c), §8 item 12 (a)), and
  // handAggregates each hand-resolved aggregate's (one with no [[aggregate]] row: the ordered-set and
  // hypothetical-set aggregates, json[b]_object_agg[_unique]) by its name, in kernels.toml order;
  // both attached with rowKernels.
  aggregateKernels: Map<AggregateDesc, AggregateKernel[]> | null = null;
  handAggregates: Map<string, AggregateKernel[]> | null = null;
  // fnEntries are the reserved component's scalar function registrations — every function row an
  // engine kernel implements, registered through registerFunction's validation naming its kernel
  // (reserved_functions.ts, builtin-registration.md §7 step 6c item 3) — in registration order, and
  // fnEntriesNamed indexes them by name; fnForms holds their call forms by name and then argument
  // count. Built once per process, on first use (scalarRegistrations), and shared by every
  // environment, never copied.
  fnEntries: HostFuncEntry[] | null = null;
  fnEntriesNamed: Map<string, number[]> | null = null;
  fnForms: Map<string, HostCallForm[][]> | null = null;
  // fnNotation holds each name with a registration taking a call beyond its parameter count as
  // written — a VARIADIC parameter or defaults (extensibility.md §4.2.7) — whose call forms are
  // built per call shape (reserved_functions.ts callForms) and memoized in fnFormMemo (positional
  // calls) and fnFormMemoKw (the VARIADIC keyword on the last argument), by name and then argument
  // count: a pure function of the key, filled lazily, never iterated.
  fnNotation: Set<string> | null = null;
  readonly fnFormMemo = new Map<string, (readonly HostCallForm[] | undefined)[]>();
  readonly fnFormMemoKw = new Map<string, (readonly HostCallForm[] | undefined)[]>();
  // ops are the reserved component's operators — every catalog operator row with a symbol at each
  // type tuple, registered through registerHostOperator (reserved_operators.ts
  // registerReservedOperators, builtin-registration.md §7 step 6c item 3) — and opFns the functions
  // they name, which no call by name reaches (an operator's function is named by its kernel), with
  // opKernels each function's kernel binding. opsBySymbol indexes ops. Built once per process, on
  // first use (operatorRegistrations).
  ops: HostOperatorEntry[] | null = null;
  // aggEntries are the reserved component's aggregates — every catalog aggregate row at each
  // argument type tuple, registered through newHostAggregate naming its kernel
  // (reserved_aggregates.ts registerReservedAggregates, builtin-registration.md §7 step 6c item 3) —
  // in registration order, and aggByArity indexes them by name and then argument count. Built once
  // per process, on first use (aggregateEntries).
  aggEntries: HostAggEntry[] | null = null;
  aggByArity: Map<string, HostAggEntry[][]> | null = null;
  opFns: HostFuncEntry[] | null = null;
  opKernels: RowKernel[] | null = null;
  opsBySymbol: Map<string, number[]> | null = null;
  // opMemo memoizes the operator matcher's answers over two built-in scalar operand types, by symbol,
  // then left and right operand type (reserved_operators.ts matchBinaryOperator): filled lazily,
  // never iterated.
  readonly opMemo = new Map<string, Map<string, Map<string, OperatorMemo>>>();

  // functions indexes the kind = "function" rows by name, bySymbol every row with a symbol by it,
  // byName every row by name, byKind every row by kind; each list in registration order.
  private functions = new Map<string, OperatorDesc[]>();
  private bySymbol = new Map<string, OperatorDesc[]>();
  private byName = new Map<string, OperatorDesc[]>();
  private byKind = new Map<string, OperatorDesc[]>();
  // aggregatesNamed and windowsNamed index the aggregate and window rows by their call name, the
  // lower-cased surface; setReturningNamed the set-returning rows by name.
  private aggregatesNamed = new Map<string, AggregateDesc[]>();
  private windowsNamed = new Map<string, WindowDesc[]>();
  private setReturningNamed = new Map<string, SetReturningDesc[]>();

  registerOperator(d: OperatorDesc): void {
    this.operators.push(d);
  }

  registerAggregate(d: AggregateDesc): void {
    this.aggregates.push(d);
  }

  registerSetReturning(d: SetReturningDesc): void {
    this.setReturning.push(d);
  }

  registerWindow(d: WindowDesc): void {
    this.windows.push(d);
  }

  // registerHandResolved registers a name resolved by hand; set when it returns a set.
  registerHandResolved(name: string, set: boolean): void {
    this.handResolved.push(name);
    const n = this.name(name);
    n.handResolved = true;
    n.handSet = set;
  }

  private name(name: string): ReservedName {
    let n = this.names.get(name);
    if (n === undefined) {
      n = {
        scalar: false,
        variadic: false,
        arrayFunc: false,
        rangeFunc: false,
        handResolved: false,
        handSet: false,
      };
      this.names.set(name, n);
    }
    return n;
  }

  // index builds the tier's lookups once its rows are registered.
  index(): void {
    this.functions = groupRows(this.operators, (o) => (o.kind === "function" ? o.name : null));
    this.bySymbol = groupRows(this.operators, (o) =>
      o.symbol !== undefined && o.symbol !== "" ? o.symbol : null,
    );
    this.byName = groupRows(this.operators, (o) => o.name);
    this.byKind = groupRows(this.operators, (o) => o.kind);
    for (const o of this.operators) {
      if (o.kind !== "function") continue;
      const n = this.name(o.name);
      n.scalar = true;
      n.variadic ||= o.variadic;
      for (const f of o.argFamilies) {
        n.arrayFunc ||= polySlot(f);
        n.rangeFunc ||= f === "anyrange";
      }
    }
    this.aggregatesNamed = groupRows(this.aggregates, (a) => a.surface.toLowerCase());
    this.windowsNamed = groupRows(this.windows, (w) => w.surface.toLowerCase());
    this.setReturningNamed = groupRows(this.setReturning, (r) => r.name);
  }

  // retireHandResolved clears the hand-resolved flag of a name whose resolver hook has retired: it
  // has function rows and no hook, so its calls resolve through its rows' registrations, as any
  // function row's do, not the hand-routed host-argument retry (builtin-registration.md §7 step 6c
  // item 4).
  retireHandResolved(): void {
    for (const name of this.handResolved) {
      const n = this.names.get(name)!;
      if (n.handResolved && n.scalar && !this.scalarHooks.has(name) && !this.setHooks.has(name)) {
        n.handResolved = false;
      }
    }
  }

  // --- the name questions ------------------------------------------------------------------------

  // scalarHook is the resolver hook registered for name in an expression, or HOOK_NONE.
  scalarHook(name: string): ResolverHookId {
    return this.scalarHooks.get(name) ?? HOOK_NONE;
  }

  // setHook is the resolver hook registered for name in FROM, or HOOK_NONE.
  setHook(name: string): ResolverHookId {
    return this.setHooks.get(name) ?? HOOK_NONE;
  }

  // isScalarFunc reports whether name (exact) is a registered scalar function (a kind = "function"
  // row).
  isScalarFunc(name: string): boolean {
    return this.names.get(name)?.scalar === true;
  }

  // isVariadicFunc reports whether name (exact) is a VARIADIC scalar function (array-functions.md
  // §12): a kind = "function" row with variadic set (num_nulls, concat, format, …).
  isVariadicFunc(name: string): boolean {
    return this.names.get(name)?.variadic === true;
  }

  // isArrayFunc reports whether name (exact) is a polymorphic array function: a kind = "function" row
  // whose slots mention anyarray or anyelement.
  isArrayFunc(name: string): boolean {
    return this.names.get(name)?.arrayFunc === true;
  }

  // isRangeFunc reports whether name (exact) is a polymorphic range function: a kind = "function" row
  // whose slots mention anyrange (range-functions.md §1).
  isRangeFunc(name: string): boolean {
    return this.names.get(name)?.rangeFunc === true;
  }

  // isHandResolved reports a name catalog.toml lists in hand_resolved_functions.
  isHandResolved(name: string): boolean {
    return this.names.get(name)?.handResolved === true;
  }

  // isWindowOnlyName reports whether name is a built-in window-only function (row_number, …), which
  // requires an OVER clause (42809 without one, window.md §7). The catalog aggregates double as window
  // functions but are not window rows, so they are valid without OVER.
  isWindowOnlyName(name: string): boolean {
    return this.windowsNamed.has(name);
  }

  // isSetReturningName reports whether name is a built-in set-returning function: a [[set_returning]]
  // row's name or a hand-resolved one returning a set (catalog.toml hand_resolved_set_returning).
  isSetReturningName(name: string): boolean {
    return this.setReturningNamed.has(name) || this.names.get(name)?.handSet === true;
  }

  // hasAggregateRows reports whether name (a lower-cased surface) is a catalog aggregate's call name.
  // isAggregateName (executor.ts) adds the hand-resolved and ordered-set aggregates.
  hasAggregateRows(name: string): boolean {
    return this.aggregatesNamed.has(name);
  }

  // --- the rows ----------------------------------------------------------------------------------

  // functionRows is the kind = "function" rows of name, in registration order.
  functionRows(name: string): readonly OperatorDesc[] {
    return this.functions.get(name) ?? NO_ROWS;
  }

  // functionRow is the first kind = "function" row of name (of arity arity, unless it is negative).
  functionRow(name: string, arity: number): OperatorDesc | undefined {
    for (const o of this.functionRows(name)) {
      if (arity < 0 || o.arity === arity) return o;
    }
    return undefined;
  }

  // symbolRows is the rows spelled symbol, in registration order.
  symbolRows(symbol: string): readonly OperatorDesc[] {
    return this.bySymbol.get(symbol) ?? NO_ROWS;
  }

  // kindRows is the rows of kind kind, in registration order.
  kindRows(kind: string): readonly OperatorDesc[] {
    return this.byKind.get(kind) ?? NO_ROWS;
  }

  // namedRows is every row of name (all kinds), in registration order.
  namedRows(name: string): readonly OperatorDesc[] {
    return this.byName.get(name) ?? NO_ROWS;
  }

  // aggregateRows is the aggregate rows called name (a lower-cased surface).
  aggregateRows(name: string): readonly AggregateDesc[] {
    return this.aggregatesNamed.get(name) ?? NO_ROWS;
  }

  // windowRows is the window rows called name (a lower-cased surface).
  windowRows(name: string): readonly WindowDesc[] {
    return this.windowsNamed.get(name) ?? NO_ROWS;
  }

  // setReturningRows is the [[set_returning]] rows of name.
  setReturningRows(name: string): readonly SetReturningDesc[] {
    return this.setReturningNamed.get(name) ?? NO_ROWS;
  }
}

// builtinTier is the process-wide reserved tier, built once by the generated registrations.
let builtin: ReservedTier | null = null;
export function builtinTier(): ReservedTier {
  if (builtin === null) {
    const t = new ReservedTier();
    registerCatalogRows(t);
    registerResolverHooks(t.scalarHooks, t.setHooks);
    t.index();
    t.retireHandResolved();
    builtin = t;
  }
  return builtin;
}
