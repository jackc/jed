// Strict root SELECT access and join decisions (spec/design/plan-replay.md).
// The caller supplies names and ordinals. All actual bounds, predicates and
// resource checks come from the ordinary planner and executor.
import { engineError } from "./errors.ts";
import {
  physicalRelOrdinal,
  renderScanCandidateIdentity,
  type ScanBound,
  type ScanCandidateIdentity,
  type SelectPlan,
} from "./executor.ts";
import { utf8Length } from "./memsize.ts";

const MAX_SOURCES = 64;
const MAX_BYTES = 16_384;

type Decision = Readonly<{ ordinal: number; method: string; access: string }>;
export type PlanRequest = readonly Decision[];

export function unsupportedPlan(): never {
  throw engineError("feature_not_supported", "plan replay requires a supported base-table SELECT");
}

function invalid(): never {
  throw engineError("invalid_parameter_value", "invalid plan request");
}

function ordinalIndex(s: string, max: number): number {
  const n = Number(s);
  if (!Number.isInteger(n) || n < 1 || n > max || String(n) !== s) invalid();
  return n - 1;
}

export function parsePlanRequest(request: readonly string[]): PlanRequest {
  if (
    !Array.isArray(request) ||
    request.length < 2 ||
    request.length > MAX_SOURCES + 1 ||
    request[0] !== "v1"
  )
    invalid();
  const steps: Decision[] = [];
  const seen = new Set<number>();
  let remaining = MAX_BYTES - 2;
  for (let i = 1; i < request.length; i++) {
    const entry = request[i];
    if (
      typeof entry !== "string" ||
      entry.length > remaining ||
      !entry.isWellFormed() ||
      entry.includes("\0")
    )
      invalid();
    remaining -= utf8Length(entry);
    if (remaining < 0) invalid();
    const first = entry.indexOf(" ");
    const second = entry.indexOf(" ", first + 1);
    if (first < 1 || second < 0) invalid();
    const ordinal = ordinalIndex(entry.slice(0, first), MAX_SOURCES);
    if (seen.has(ordinal)) invalid();
    seen.add(ordinal);
    const method = entry.slice(first + 1, second);
    if (!["*", "scan", "reverse", "nested", "hash", "inl", "inl@where"].includes(method)) {
      if (!method.startsWith("inl@")) invalid();
      ordinalIndex(method.slice(4), MAX_SOURCES - 1);
    }
    const access = entry.slice(second + 1);
    if (
      !["*", "pk", "pk_interval", "full"].includes(access) &&
      !["btree:", "gin:", "gist:", "index_interval:"].some(
        (prefix) => access.startsWith(prefix) && access.length > prefix.length,
      )
    )
      invalid();
    steps.push(Object.freeze({ ordinal, method, access }));
  }
  return Object.freeze(steps);
}

export function replayableRoot(plan: SelectPlan): boolean {
  return (
    plan.rels.length > 0 &&
    plan.rels.length <= MAX_SOURCES &&
    plan.joins.length + 1 === plan.rels.length &&
    plan.rels.every(
      (r) => !r.lateral && r.srf === undefined && r.cte === undefined && r.derived === undefined,
    ) &&
    plan.joins.every((j) => j.kind === "inner" || j.kind === "cross")
  );
}

function replayable(plan: SelectPlan): boolean {
  const first = plan.phys.relBounds[0];
  return (
    replayableRoot(plan) &&
    plan.phys.nearest === null &&
    !(first?.kind === "index" && first.index.endpoint !== undefined)
  );
}

export function probeMethod(onIndex: number): string {
  return onIndex < 0 ? "inl@where" : `inl@${onIndex + 1}`;
}

export function matchesDecision(
  step: Decision,
  ordinal: number,
  method: string,
  identity: ScanCandidateIdentity,
): boolean {
  return (
    step.ordinal === ordinal &&
    (step.method === "*" ||
      step.method === method ||
      (step.method === "inl" && method.startsWith("inl@"))) &&
    (step.access === "*" || step.access === renderScanCandidateIdentity(identity))
  );
}

export function scanIdentityForBound(bound: ScanBound | null): ScanCandidateIdentity {
  if (bound === null) return { kind: "full", indexName: "" };
  switch (bound.kind) {
    case "pk":
      return { kind: "pk", indexName: "" };
    case "index":
      return { kind: "btree", indexName: bound.index.nameKey };
    case "gin":
      return { kind: "gin", indexName: bound.gin.nameKey };
    case "gist":
      return { kind: "gist", indexName: bound.gist.nameKey };
    case "pkSet":
      return { kind: "pk_interval", indexName: "" };
    case "indexSet":
      return { kind: "index_interval", indexName: bound.indexSet.nameKey };
  }
}

function selected(plan: SelectPlan, position: number) {
  const ordinal = physicalRelOrdinal(plan, position);
  const { phys } = plan;
  const probe = phys.relINLBounds[ordinal];
  // An ordered bounded walk can use an interval set. Only an order-only
  // walk needs the secondary identity recovered from the order proof.
  const bound = probe ?? phys.relBounds[ordinal] ?? null;
  const identity =
    bound === null && phys.indexOrder
      ? { kind: "btree" as const, indexName: phys.indexOrder.nameKey }
      : scanIdentityForBound(bound);
  let method: string;
  if (position === 0) {
    method = phys.pkReverse || phys.indexOrder?.reverse ? "reverse" : "scan";
  } else if (probe) {
    method = plan.rels.length === 2 ? "inl" : probeMethod(phys.joinSteps[position - 1]!.probeOn!);
  } else {
    method = (phys.hashJoin ?? phys.joinSteps[position - 1]?.hashJoin) ? "hash" : "nested";
  }
  return { ordinal, method, identity };
}

export function captureChoices(plan: SelectPlan): readonly string[] {
  if (!replayable(plan)) return Object.freeze([]);
  const choices = ["v1"];
  let size = 2;
  for (let i = 0; i < plan.rels.length; i++) {
    const { ordinal, method, identity } = selected(plan, i);
    const step = `${ordinal + 1} ${method} ${renderScanCandidateIdentity(identity)}`;
    size += utf8Length(step);
    if (size > MAX_BYTES) return Object.freeze([]);
    choices.push(step);
  }
  return Object.freeze(choices);
}

// Check only the final bound plan. A provisional probe may have been unable to
// prove a requested access until parameter binding.
export function checkPlanRequest(plan: SelectPlan, request: PlanRequest): void {
  if (!replayable(plan)) unsupportedPlan();
  let failed = plan.phys.unavailableStep;
  if (failed === undefined) {
    for (let i = 0; i < request.length; i++) {
      if (i >= plan.rels.length) {
        failed = i + 1;
        break;
      }
      const { ordinal, method, identity } = selected(plan, i);
      if (!matchesDecision(request[i]!, ordinal, method, identity)) {
        failed = i + 1;
        break;
      }
    }
  }
  if (failed !== undefined)
    throw engineError("invalid_parameter_value", `plan request unavailable at step ${failed}`);
}
