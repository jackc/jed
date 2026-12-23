/// <reference lib="webworker" />
// Public bootstrap for application-bundled database workers. Importing this module
// has no worker-global effects, so registration/value helpers can also be used by Node.
import { RuntimeServer } from "../async/server.ts";
import { Environment, type EnvironmentBuilder } from "../environment.ts";
import { engineError } from "../errors.ts";
import { DEFAULT_PAGE_SIZE } from "../executor.ts";
import { installWebCrypto } from "../crypto_web.ts";
import { createOpfs, openOpfs } from "../opfs.ts";
import { checkPageSize } from "../format.ts";
import { buildInMemory, Database } from "../shared.ts";
import type { BrowserCreateOptions } from "./async.ts";

export { SessionKey } from "../session_binding.ts";
export type { EnvironmentBuilder } from "../environment.ts";
export type { HostFunctionSpec, HostKernel, HostBatchKernel, Volatility } from "../extension.ts";
export { engineKernels } from "../engine_kernel.ts";
export { engineCodecs } from "../engine_codec.ts";
export {
  kernelClass,
  kernelComposite,
  kernelDomain,
  kernelEnum,
  kernelType,
} from "../kernel_registry.ts";
export type { KernelField, KernelSlot, KernelSpec } from "../kernel_registry.ts";
export type { EngineKernelInfo, EngineKernelSlot } from "../engine_kernel.ts";
export type { HostContext } from "../host_context.ts";
export { TypeInfo } from "../host_typeinfo.ts";
export type { TypeKind } from "../host_typeinfo.ts";
export type { HostPrepare } from "../host_prepare.ts";
export type { HostColumn, HostRows, HostSetKernel } from "../host_srf.ts";
export type { HostWindow, HostWindowKernel, WindowSeek } from "../host_window.ts";
export { HostLaneError } from "../host_lane.ts";
export type { FixedLane, HostLaneKernel, Lane, LaneOut, VarLane } from "../host_lane.ts";
export type {
  HostAggregateFinal,
  HostAggregateLaneStep,
  HostAggregateSpec,
  HostAggregateStep,
  HostOrderedSetFinal,
} from "../host_aggregate.ts";
export {
  hostBoolValue,
  hostDecimal,
  hostDecimalValue,
  hostFloat,
  hostFloatValue,
  hostIntValue,
  hostInterval,
  hostIntervalValue,
  hostJsonb,
  hostJsonbValue,
  hostValue,
} from "../host_type.ts";
export type { Interval } from "../interval.ts";
export type { JsonNode } from "../json.ts";
export type {
  CastContext,
  HostBoolInput,
  HostBoolOutput,
  HostBoolTypeSpec,
  HostCastSpec,
  HostDecimalInput,
  HostDecimalOutput,
  HostDecimalTypeSpec,
  HostDecimalTypmodApply,
  HostFloatInput,
  HostFloatOutput,
  HostFloatTypeSpec,
  HostFloatTypmodApply,
  HostIntervalInput,
  HostIntervalOutput,
  HostIntervalTypeSpec,
  HostIntervalTypmodApply,
  HostJsonbInput,
  HostJsonbOutput,
  HostJsonbTypeSpec,
  HostJsonbTypmodApply,
  HostGistOpclassSpec,
  HostGistOperatorSpec,
  HostGistOrder,
  HostGistPredicate,
  HostBytesTypeSpec,
  HostCodecTypeSpec,
  HostIntInput,
  HostIntOutput,
  HostIntTypeSpec,
  HostOperatorSpec,
  HostTypeInput,
  HostTypeKey,
  HostTypeOutput,
  HostTypeSpec,
  HostTypmodInput,
  HostIntTypmodInput,
  HostSessionInput,
  HostIntSessionInput,
  HostSessionTypmodInput,
  HostIntSessionTypmodInput,
} from "../host_type.ts";
export { EngineError } from "../errors.ts";
export { Decimal } from "../decimal.ts";
export * from "../value.ts";

export type BrowserWorkerOptions = {
  /** Runs once during open, before building the environment or acquiring storage. */
  configure?: (builder: EnvironmentBuilder) => void | Promise<void>;
};

let started = false;

/** Call synchronously at module startup in a fresh dedicated worker; configure may await. */
export function startDatabaseWorker(options: BrowserWorkerOptions = {}): void {
  if (
    typeof DedicatedWorkerGlobalScope === "undefined" ||
    !(globalThis instanceof DedicatedWorkerGlobalScope)
  ) {
    throw new Error("startDatabaseWorker must run in a dedicated worker");
  }
  if (started) throw new Error("database worker already started");
  const configure = options.configure;
  if (configure !== undefined && typeof configure !== "function") {
    throw new TypeError("configure must be a function");
  }
  started = true;
  // Encrypted databases seal and open their pages through WebCrypto (encryption.md §9).
  installWebCrypto();

  // One channel belongs to the worker's lifetime. Message tasks yield to control
  // requests without the nested-timer clamp that setTimeout adds to every batch.
  const turns = new MessageChannel();
  let pendingTurn: (() => void) | undefined;
  turns.port1.onmessage = () => {
    const callback = pendingTurn;
    pendingTurn = undefined;
    callback?.();
  };

  const runtime = new RuntimeServer({
    schedule(callback) {
      // RuntimeServer keeps at most one dispatch task queued.
      pendingTurn = callback;
      turns.port2.postMessage(null);
    },
    async open(args) {
      const settings = args.options as Omit<
        BrowserCreateOptions & { path?: string; image?: Uint8Array },
        "workerFactory" | "runtime"
      >;
      if (settings.backend !== undefined && settings.backend !== "typescript") {
        throw engineError(
          "feature_not_supported",
          "the browser runtime supports the typescript backend",
        );
      }
      const builder = Environment.builder();
      if (settings.unicodeData !== undefined) builder.loadUnicodeData(settings.unicodeData);
      if (settings.timeZoneData !== undefined) builder.loadTimeZoneData(settings.timeZoneData);
      if (configure) await configure(builder);
      const environment = builder.build();
      if (args.mode === "deserialize") {
        if (!(settings.image instanceof Uint8Array)) {
          throw engineError(
            "invalid_parameter_value",
            "deserializing a database requires image bytes",
          );
        }
        return Database.deserialize(settings.image, {
          environment,
          maxStorageBytes: settings.maxStorageBytes,
        });
      }
      if (args.mode === "memory") {
        const pageSize = settings.pageSize || DEFAULT_PAGE_SIZE;
        checkPageSize(pageSize, false);
        return buildInMemory(pageSize, environment, settings.maxStorageBytes);
      }
      if (typeof settings.path !== "string") {
        throw engineError("undefined_file", "opening OPFS requires a path");
      }
      const engine =
        args.mode === "create"
          ? await createOpfs(settings.path, { ...settings, environment })
          : await openOpfs(settings.path, { ...settings, environment });
      if (settings.maxStorageBytes !== undefined)
        engine.storageBudget.limit = settings.maxStorageBytes;
      return Database.fromEngine(engine);
    },
    send(reply, transfer) {
      postMessage(reply, { transfer });
    },
  });

  // Register immediately. Async configuration runs inside open so early requests
  // use the normal readiness/error handshake and never race listener installation.
  addEventListener("message", (event) => runtime.receive(event.data));
}
