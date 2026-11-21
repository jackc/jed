// Explicit continuation effects shared by the synchronous tooling API and worker execution.
// A driver resumes the SAME generator after I/O; no statement, row, or expression is replayed.
import { currentCancellationCheck, withCancellationScope } from "./cancel.ts";
import { engineError } from "./errors.ts";
import { currentPlanningFrames, withPlanningScope, type PlanningFrames } from "./plan_params.ts";

export type ExecutionEffect =
  | { kind: "io"; sync: () => unknown; async?: () => Promise<unknown> }
  | { kind: "cooperate" }
  | { kind: "call"; steps: Steps<unknown>; uncancelable?: boolean };
export type Steps<T> = Generator<ExecutionEffect, T, unknown>;
export interface StepIterator<T> {
  nextSteps(): Steps<IteratorResult<T>>;
  returnSteps?(): Steps<IteratorResult<T>>;
}
export type SequenceSteps<T> = Generator<
  ExecutionEffect | { kind: "item"; value: T },
  void,
  unknown
>;

// A row traversal yields tagged items beside effects. Its iterator keeps the traversal suspended
// between rows, forwarding failures into it so nested resource finally blocks unwind once.
export function sequenceSteps<T>(sequence: SequenceSteps<T>): StepIterator<T> {
  function* resume(closing: boolean): Steps<IteratorResult<T>> {
    let step = closing ? sequence.return() : sequence.next();
    while (!step.done) {
      if (step.value.kind === "item") {
        if (!closing) return { done: false, value: step.value.value };
        step = sequence.next();
        continue;
      }
      let input: unknown;
      try {
        input = yield step.value;
      } catch (error) {
        step = sequence.throw(error);
        continue;
      }
      step = sequence.next(input);
    }
    return { done: true, value: undefined };
  }
  return { nextSteps: () => resume(false), returnSteps: () => resume(true) };
}

export function* syncStepIterator<T>(iterator: StepIterator<T>): Generator<T> {
  try {
    for (;;) {
      const step = runSync(iterator.nextSteps());
      if (step.done) return;
      yield step.value;
    }
  } finally {
    if (iterator.returnSteps !== undefined) runSync(iterator.returnSteps());
  }
}
export const COOPERATE: ExecutionEffect = Object.freeze({ kind: "cooperate" });

type ExecutionContext = {
  cooperative: boolean;
  remaining: number;
  quantum: number;
  planning: PlanningFrames;
  attempts: AttemptFrames;
};

// AttemptFrames is the record of the uncorrelated subqueries ("initplans") each open lane attempt ran,
// innermost attempt last (grammar.md §26, cost.md §6.1); a discarded attempt clears their results.
// Like the planning frames, each asynchronous continuation reinstalls its own stack on every resume,
// so a suspended statement's attempt never records (or clears) another statement's subqueries.
export type AttemptFrames = { result: unknown }[][];
let attemptFrames: AttemptFrames = [];

export function currentAttemptFrames(): AttemptFrames {
  return attemptFrames;
}
let activeContext: ExecutionContext | undefined;
const DEFAULT_QUANTUM = 256;

// The counter is physical scheduling state, never SQL cost. Resident-page walks and outer row
// loops use the same checkpoint as cold I/O without turning scalar kernels into promises.
export function shouldCooperate(units = 1): boolean {
  const context = activeContext;
  if (context === undefined || !context.cooperative) return false;
  context.remaining -= units;
  if (context.remaining > 0) return false;
  context.remaining = context.quantum;
  return true;
}

export function* ioSteps<T>(sync: () => T, async?: () => Promise<T>): Steps<T> {
  return (yield { kind: "io", sync, async }) as T;
}

// Delegate recursive query execution through the driver stack, rather than accumulating a JS
// yield* call stack. Returning and throwing are delivered to the same suspended parent segment.
export function* callSteps<T>(steps: Steps<T>): Steps<T> {
  return (yield { kind: "call", steps }) as T;
}

// Run steps as a continuation that cancellation cannot interrupt: a commit past its last safe
// checkpoint (ts-runtime.md §11.2). Both drivers suppress meter polling for its segments, and the
// async driver neither injects 57014 into it nor checks the flag around its effects.
export function* uncancelableSteps<T>(steps: Steps<T>): Steps<T> {
  return (yield { kind: "call", steps, uncancelable: true }) as T;
}

// Run a device operation inline when it has no asynchronous form, so a synchronous storage stack
// pays no effect or task yield on the write side (ts-runtime.md §11.4).
export function* deviceSteps<T>(sync: () => T, async?: () => Promise<T>): Steps<T> {
  if (async === undefined) return sync();
  return (yield { kind: "io", sync, async }) as T;
}

function scoped<T>(
  context: ExecutionContext,
  check: (() => boolean) | undefined,
  operation: () => T,
): T {
  const previous = activeContext;
  const previousAttempts = attemptFrames;
  activeContext = context;
  attemptFrames = context.attempts;
  try {
    return withPlanningScope(context.planning, () => withCancellationScope(check, operation));
  } finally {
    activeContext = previous;
    attemptFrames = previousAttempts;
  }
}

export function runSync<T>(steps: Steps<T>): T {
  // A synchronous drain never leaves this stack, so its planning and cancellation scopes do not
  // need reinstalling for every segment. Suppress cooperative work in a nested synchronous call,
  // restoring the caller's scheduling context only when the whole drain returns.
  const previous = activeContext;
  activeContext = undefined;
  try {
    return drainSync(steps);
  } finally {
    activeContext = previous;
  }
}

function drainSync<T>(steps: Steps<T>): T {
  const check = currentCancellationCheck();
  if (check === undefined) return advanceSync(steps);
  const cancellation = { delivered: false };
  return withCancellationScope(
    () => {
      const requested = check();
      if (requested) cancellation.delivered = true;
      return requested;
    },
    () => advanceSync(steps, cancellation),
  );
}

function advanceSync<T>(steps: Steps<T>, cancellation?: { delivered: boolean }): T {
  // Most row pulls finish in their first segment. Allocate the recursive-query stack only for an
  // actual call effect; an ordinary resident row needs neither a stack array nor scope closures.
  let stack: Steps<unknown>[] | undefined;
  // shields[i] is whether stack frame i+1 (the frame pushed above stack[i]) is uncancelable;
  // shielded counts the uncancelable frames on the stack, including current.
  let shields: boolean[] | undefined;
  let shielded = 0;
  let current: Steps<unknown> = steps;
  let input: unknown;
  let failure: unknown;
  let failed = false;
  const popFrame = (): Steps<unknown> | undefined => {
    const parent = stack?.pop();
    if (parent !== undefined && shields!.pop()) shielded--;
    return parent;
  };
  for (;;) {
    let step: IteratorResult<ExecutionEffect, unknown>;
    try {
      step =
        failed || cancellation?.delivered || shielded > 0
          ? withCancellationScope(undefined, () =>
              failed ? current.throw(failure) : current.next(input),
            )
          : current.next(input);
    } catch (error) {
      const parent = popFrame();
      if (parent === undefined) throw error;
      current = parent;
      failure = error;
      failed = true;
      continue;
    }
    if (step.done) {
      const parent = popFrame();
      if (parent === undefined) return step.value as T;
      current = parent;
      input = step.value;
      failed = false;
      continue;
    }
    failed = false;
    input = undefined;
    if (step.value.kind === "call") {
      if (stack === undefined) {
        stack = [];
        shields = [];
      }
      stack.push(current);
      const shield = step.value.uncancelable === true;
      shields!.push(shield);
      if (shield) shielded++;
      current = step.value.steps;
      continue;
    }
    if (step.value.kind === "cooperate") continue;
    try {
      // A sticky cancellation must not interrupt resource cleanup a second time.
      input =
        cancellation?.delivered || shielded > 0
          ? withCancellationScope(undefined, step.value.sync)
          : step.value.sync();
    } catch (error) {
      failure = error;
      failed = true;
    }
  }
}

export type AsyncExecutionOptions = {
  // Checked before each continuation segment and after awaited I/O/task yields.
  check?: () => boolean;
  // Atomic polling while a synchronous segment runs (the meter checkpoints, and the columnar lanes
  // at least every 256 records). A message-only cancellation changes only between segments, so it
  // installs no in-segment poll.
  poll?: () => boolean;
  schedule?: (callback: () => void) => void;
  quantum?: number;
};

export async function runAsync<T>(
  steps: Steps<T>,
  options: AsyncExecutionOptions = {},
): Promise<T> {
  const quantum = options.quantum ?? DEFAULT_QUANTUM;
  if (!Number.isSafeInteger(quantum) || quantum <= 0)
    throw new RangeError("execution quantum must be positive");
  const context = {
    cooperative: true,
    remaining: quantum,
    quantum,
    planning: currentPlanningFrames().slice(),
    attempts: [],
  };
  const poll = options.poll ?? currentCancellationCheck();
  const check = options.check ?? poll;
  const schedule =
    options.schedule ??
    ((callback: () => void) => {
      setTimeout(callback, 0);
    });
  const stack: Steps<unknown>[] = [steps];
  // shields[i] is whether stack[i] is an uncancelable frame; shielded counts them.
  const shields: boolean[] = [false];
  let shielded = 0;
  const popFrame = (): void => {
    stack.pop();
    if (shields.pop()) shielded--;
  };
  let needsCheck = true;
  let input: unknown;
  let failure: unknown;
  let failed = false;
  let canceled = false;
  const segmentPoll =
    poll === undefined
      ? undefined
      : () => {
          const requested = poll();
          // A meter may throw inside a segment whose finally then yields an I/O effect. Remember that
          // delivery now, before resuming cleanup, so a sticky flag cannot interrupt that finally twice.
          if (requested) canceled = true;
          return requested;
        };
  for (;;) {
    if (needsCheck && !failed && !canceled && shielded === 0 && check?.()) {
      failure = engineError("query_canceled", "canceling statement due to user request");
      failed = true;
      canceled = true;
    }
    needsCheck = false;
    // Throw cancellation INTO the suspended continuation so every finally runs. Once delivered,
    // do not interrupt its cleanup again, including cleanup that itself needs an I/O effect.
    const current = stack[stack.length - 1]!;
    let step: IteratorResult<ExecutionEffect, unknown>;
    try {
      step = scoped(context, canceled || failed || shielded > 0 ? undefined : segmentPoll, () =>
        failed ? current.throw(failure) : current.next(input),
      );
    } catch (error) {
      popFrame();
      if (stack.length === 0) throw error;
      failure = error;
      failed = true;
      continue;
    }
    if (step.done) {
      popFrame();
      if (stack.length === 0) return step.value as T;
      input = step.value;
      failed = false;
      continue;
    }
    failed = false;
    input = undefined;
    if (step.value.kind === "call") {
      stack.push(step.value.steps);
      const shield = step.value.uncancelable === true;
      shields.push(shield);
      if (shield) shielded++;
      continue;
    }
    needsCheck = true;
    try {
      if (step.value.kind === "cooperate") {
        await new Promise<void>((resolve) => schedule(resolve));
      } else {
        const effect = step.value;
        // Even a synchronous host gets a real suspension point at page I/O on the async path.
        // This admits cancel messages before the next segment and keeps the continuation intact.
        if (effect.async !== undefined) {
          input = await effect.async();
          // Hot promise-returning hosts must still admit cancel messages periodically.
          if (--context.remaining <= 0) {
            context.remaining = quantum;
            await new Promise<void>((resolve) => schedule(resolve));
          }
        } else {
          await new Promise<void>((resolve) => schedule(resolve));
          if (!canceled && shielded === 0 && check?.()) {
            failure = engineError("query_canceled", "canceling statement due to user request");
            failed = true;
            canceled = true;
          } else
            input = scoped(
              context,
              canceled || shielded > 0 ? undefined : segmentPoll,
              effect.sync,
            );
        }
      }
    } catch (error) {
      failure = error;
      failed = true;
    }
  }
}
