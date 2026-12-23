// The Environment (spec/design/environment.md) — the one explicit home for every input the engine
// takes from outside itself, except storage: the loaded Unicode data (collations + the casing
// table), the loaded time-zone data, the host functions, and the random and clock sources.
//
// An EnvironmentBuilder performs every load, registration, and source choice; build() returns an
// Environment with NO mutating methods, so a database's outside inputs never change while it is open
// (§3). An environment belongs to whoever builds it — never to the process: a host that wants one set
// for everything passes one environment to every createDatabase/openDatabase, and a library or test
// builds its own and stays isolated. Each database handle holds exactly one environment; its
// sessions, attached databases, and temp domains all use it (§3). An absent environment is a FRESH
// empty one (§7): the built-in `C` collation and ASCII casing, `UTC` and fixed offsets, no host
// functions, OS randomness, and the wall clock.
//
// Contents are immutable, so environments share them: build() and toBuilder() copy only the name
// maps, never a collation table, zone, or function entry. A derived builder may only ADD (bundles,
// functions — first-wins, as in any builder) and REPLACE sources; nothing can be removed (§10).

import { remapSetInfo } from "./host_srf.ts";
import {
  type Collation,
  loadBundle,
  openBundle,
  type PropertyTable,
  serializeTable,
} from "./collation.ts";
import type { CollationInfo } from "./executor.ts";
import {
  type HostFuncEntry,
  type HostFunctionSpec,
  HostFunctions,
  newHostFunction,
  newKernelCastFunction,
} from "./extension.ts";
import { osKeyEntropy } from "./crypto.ts";
import { type HostAggEntry, type HostAggregateSpec, newHostAggregate } from "./host_aggregate.ts";
import {
  copyRegistration,
  type HostCastSpec,
  type HostCodecTypeSpec,
  type HostGinOpclassSpec,
  type HostGistOpclassSpec,
  type HostOperatorSpec,
  type HostRegistration,
  type HostTypeEntry,
  type HostTypeSpec,
  registerBuiltins,
  registerHostCast,
  registerHostGinOpclass,
  registerHostGistOpclass,
  registerHostOperator,
  registerHostType,
  remapSig,
} from "./host_type.ts";
import { remapRule, remapSlot, signatureSlots } from "./host_signature.ts";
import { remapNotation } from "./host_call_form.ts";
import {
  type KernelEntry,
  type KernelSpec,
  newKernelEntry,
  remapKernel,
} from "./kernel_registry.ts";
import { isOperatorSymbol, operatorToken } from "./lexer.ts";
import { prefixSymbol } from "./parser.ts";
import { OVERLOADABLE_OPERATORS } from "./operators.ts";
import { builtinTier, type ReservedTier } from "./reserved_tier.ts";
import { crc32Ieee } from "./format.ts";
import { DEFAULT_COMPONENT } from "./component_order.ts";
import { engineError } from "./errors.ts";
import { type SessionBinding, SessionKey } from "./session_binding.ts";
import {
  type ClockSource,
  osRandomSource,
  type RandomSource,
  seededRandomSource,
  wallClock,
} from "./seam.ts";
import { foldZoneName, type TimeZoneInfo, timeZoneBundleZones, type Zone } from "./timezone.ts";

// The contents an Environment is built from. Internal: build() hands the builder's copies over.
type BindingDecoder = (data: unknown) => SessionBinding;
type Contents = {
  bindingDecoders: Map<string, BindingDecoder>;
  collations: Map<string, Collation>;
  property: PropertyTable | undefined;
  zones: Map<string, Zone>;
  functions: readonly HostFuncEntry[];
  // The host aggregates (extensibility.md §4.2.3), in registration order.
  aggregates: readonly HostAggEntry[];
  // The kernels registered by name (builtin-registration.md D12), in registration order.
  kernels: readonly KernelEntry[];
  // componentOrder is the host components in the order of their first registrations
  // (builtin-registration.md D1, component_order.ts).
  componentOrder: string[];
  // The host types, casts and operators (host-types.md). The builder owns its entries; build() and
  // toBuilder() copy them (freezeHosts), so an environment never sees a later registration.
  hosts: HostRegistration;
  random: RandomSource;
  clock: ClockSource;
  keyEntropy: KeyEntropy;
};

// freezeHosts copies a builder's host registrations: the host type entries are copied and every
// signature type in the functions, aggregates, casts, operators and opclasses re-pointed to the copies.
function freezeHosts(
  functions: readonly HostFuncEntry[],
  aggregates: readonly HostAggEntry[],
  hosts: HostRegistration,
  kernels: readonly KernelEntry[],
): {
  functions: HostFuncEntry[];
  aggregates: HostAggEntry[];
  hosts: HostRegistration;
  kernels: KernelEntry[];
} {
  const remap = new Map<HostTypeEntry, HostTypeEntry>();
  const copied = copyRegistration(hosts, remap);
  return {
    functions: functions.map((f) => {
      if (remap.size === 0) return f;
      const argTypes = f.argTypes.map((t) => remapSig(t, remap));
      const slots = f.slots === null ? null : f.slots.map((sl) => remapSlot(sl, remap));
      const e = f.withSigs(
        argTypes,
        remapSig(f.result, remap),
        slots,
        f.rule === null ? null : remapRule(f.rule, remap),
        remapNotation(f.notation, signatureSlots({ slots, argTypes }), remap),
      );
      e.set = remapSetInfo(f.set, remap);
      return e;
    }),
    aggregates: aggregates.map((a) => a.remapped(remap)),
    hosts: copied,
    kernels: kernels.map((k) => remapKernel(k, remap)),
  };
}

// KeyEntropy is where an encrypted database draws its key material and nonces
// (spec/fileformat/encrypted.md §8): the OS CSPRNG, or — for tests and the goldens only — an
// explicitly insecure seeded stream. Separate from the SQL random source, so seeding uuidv4 never
// seeds a key.
type KeyEntropy = { kind: "os" } | { kind: "insecureSeeded"; seed: bigint };

// setKeyEntropy writes a builder's key-entropy source. EnvironmentBuilder assigns it from a static
// block, so only this module can reach the builder's private contents and the builder itself has no
// method for it (see insecureSeededKeyEntropy).
let setKeyEntropy: (builder: EnvironmentBuilder, source: KeyEntropy) => void;

// insecureSeededKeyEntropy makes builder's environments draw encrypted databases' key material and
// nonces from an INSECURE splitmix64 stream seeded with seed instead of the OS CSPRNG
// (spec/fileformat/encrypted.md §8): each database opened through the environment starts its own
// stream from seed, so every core writes byte-identical encrypted files.
//
// Deliberately a function of this module and not a builder method, and exported by no package entry
// point (src/lib.ts does not re-export it): the keys are predictable, and because the stream restarts
// at every open, a second open of one file repeats nonces under one key. Only this repository's
// tests, goldens and simulator import it, by path.
export function insecureSeededKeyEntropy(
  builder: EnvironmentBuilder,
  seed: bigint,
): EnvironmentBuilder {
  setKeyEntropy(builder, { kind: "insecureSeeded", seed });
  return builder;
}

// seededContents is a new builder's contents: emptyContents with jed's own types registered first,
// through the host-type registration path (registerBuiltins, builtin-registration.md §3.6).
function seededContents(): Contents {
  const c = emptyContents();
  registerBuiltins(c.hosts);
  return c;
}

// defaultBuiltinList is the built-in types a builder registers, in registration order: the
// process-wide entries (builtin-registration.md §3.6 item 2) an Environment made without a builder
// carries for toBuilder. Computed once.
let defaultBuiltinList: readonly HostTypeEntry[] | null = null;
function defaultBuiltins(): readonly HostTypeEntry[] {
  if (defaultBuiltinList === null) defaultBuiltinList = seededContents().hosts.types;
  return defaultBuiltinList;
}

function emptyContents(): Contents {
  return {
    bindingDecoders: new Map(),
    collations: new Map(),
    property: undefined,
    zones: new Map(),
    functions: [],
    aggregates: [],
    kernels: [],
    componentOrder: [],
    hosts: { types: [], casts: [], operators: [] },
    random: osRandomSource(),
    clock: wallClock(),
    keyEntropy: { kind: "os" },
  };
}

// Registration tests the reserved operators on typed NULLs. Array casts must
// see their element types, without exposing any host cast or operator.
export function operatorProbeEnvironment(types: readonly HostTypeEntry[]): Environment {
  const c = emptyContents();
  c.hosts.types = types.filter((t) => !t.preloaded());
  return new Environment(c);
}

function compareNames(a: string, b: string): number {
  return a < b ? -1 : a > b ? 1 : 0;
}

// Environment is an immutable set of outside inputs (spec/design/environment.md §3). `new
// Environment()` (or Environment.empty()) is the default; Environment.builder() starts a new one and
// env.toBuilder() derives one from env.
export class Environment {
  private readonly bindingDecoders: ReadonlyMap<string, BindingDecoder>;
  private readonly collationSet: ReadonlyMap<string, Collation>;
  private readonly propertyTable: PropertyTable | undefined;
  private readonly zoneSet: ReadonlyMap<string, Zone>;
  private readonly zoneSetFolded: ReadonlyMap<string, Zone>;
  // null when no host function is registered — the built-in-only fast path.
  private readonly hostFunctionSet: HostFunctions | null;
  // emptyHosts is the empty registry definitionBase makes for an environment with none.
  private emptyHosts: HostFunctions | null = null;
  private readonly random: RandomSource;
  private readonly clock: ClockSource;
  private readonly keyEntropy: KeyEntropy;
  // builtins are jed's own types as the builder registered them (registerBuiltins): process-wide
  // entries, never copied, kept apart from the host types so the built-in-only fast path stays.
  private readonly builtins: readonly HostTypeEntry[];
  // reserved is the reserved component's function and operator tier the builder registered
  // (registerBuiltins): the process-wide tier, shared by reference.
  private readonly reserved: ReservedTier;

  // The `contents` parameter is internal (EnvironmentBuilder.build); a host calls `new Environment()`
  // for the empty default.
  constructor(contents?: Contents) {
    const c = contents ?? emptyContents();
    this.bindingDecoders = c.bindingDecoders;
    this.builtins = c.hosts.builtins ?? defaultBuiltins();
    this.reserved = c.hosts.reserved ?? builtinTier();
    this.collationSet = c.collations;
    this.propertyTable = c.property;
    this.zoneSet = c.zones;
    const folded = new Map<string, Zone>();
    for (const name of [...c.zones.keys()].sort(compareNames)) {
      const key = foldZoneName(name);
      if (!folded.has(key)) folded.set(key, c.zones.get(name)!);
    }
    this.zoneSetFolded = folded;
    this.hostFunctionSet =
      c.functions.length > 0 ||
      c.hosts.types.length > 0 ||
      c.aggregates.length > 0 ||
      c.kernels.length > 0
        ? new HostFunctions(
            c.functions,
            c.hosts.types,
            c.hosts.casts,
            c.hosts.operators,
            c.aggregates,
            c.kernels,
            this.reserved,
            c.componentOrder,
          )
        : null;
    this.random = c.random;
    this.clock = c.clock;
    this.keyEntropy = c.keyEntropy;
  }

  // empty returns a fresh default environment (§7).
  static empty(): Environment {
    return new Environment();
  }

  // builder starts an empty EnvironmentBuilder.
  static builder(): EnvironmentBuilder {
    return new EnvironmentBuilder();
  }

  // toBuilder returns a builder pre-filled with this environment's contents (shared by reference, not
  // copied). Building it unchanged yields an equivalent environment; this one is never affected.
  toBuilder(): EnvironmentBuilder {
    const hs = this.hostFunctionSet;
    const thawed = freezeHosts(
      hs?.entries() ?? [],
      hs?.aggregates ?? [],
      {
        types: [...this.builtins, ...(hs?.types ?? [])],
        casts: [...(hs?.casts ?? [])],
        operators: [...(hs?.operators ?? [])],
        reserved: this.reserved,
      },
      hs?.kernels ?? [],
    );
    return new EnvironmentBuilder({
      bindingDecoders: new Map(this.bindingDecoders),
      collations: new Map(this.collationSet),
      property: this.propertyTable,
      zones: new Map(this.zoneSet),
      functions: thawed.functions,
      aggregates: thawed.aggregates,
      kernels: thawed.kernels,
      componentOrder: [...(hs?.componentOrder ?? [])],
      hosts: {
        types: [...(thawed.hosts.builtins ?? []), ...thawed.hosts.types],
        casts: thawed.hosts.casts,
        operators: thawed.hosts.operators,
        reserved: thawed.hosts.reserved,
      },
      random: this.random,
      clock: this.clock,
      keyEntropy: this.keyEntropy,
    });
  }

  // loadedCollations lists every collation a loaded bundle provides, ascending by name (no
  // hash-iteration leak, CLAUDE.md §8). isDefault is always false (a per-database property) and the
  // verdict always "full" (the loaded set IS the version reference). C is built in and not listed.
  loadedCollations(): CollationInfo[] {
    return this.collationTables().map((c) => ({
      name: c.name,
      unicodeVersion: c.unicodeVersion,
      cldrVersion: c.cldrVersion,
      contentHash: crc32Ieee(serializeTable(c)),
      description: c.description,
      isDefault: false,
      verdict: "full" as const,
    }));
  }

  // loadedTimeZones lists every named zone (and alias) a loaded bundle provides, ascending by name.
  // UTC and fixed offsets are built in and not listed.
  loadedTimeZones(): TimeZoneInfo[] {
    return this.zones().map((z) => ({ name: z.name, tzdataVersion: z.tzdataVersion }));
  }

  // randomSource is the installed random source (§4).
  randomSource(): RandomSource {
    return this.random;
  }

  // clockSource is the installed clock source (§4).
  clockSource(): ClockSource {
    return this.clock;
  }

  // keyStream is a fresh key-entropy stream for one encrypted database (encrypted.md §8): the OS
  // CSPRNG, or a new splitmix64 stream from the insecure seed, so each database opened through the
  // environment draws its own.
  keyStream(): RandomSource {
    const k = this.keyEntropy;
    return k.kind === "os" ? osKeyEntropy() : seededRandomSource(k.seed);
  }

  // --- engine-internal lookups (not part of the embedding surface) ---

  // collation looks up a loaded collation by its exact (case-sensitive) name; undefined ⇒ no loaded
  // bundle provides it. "C" is never here (built in).
  collation(name: string): Collation | undefined {
    return this.collationSet.get(name);
  }

  // collationTables returns every loaded collation table, ascending by name.
  collationTables(): Collation[] {
    return [...this.collationSet.values()].sort((a, b) => compareNames(a.name, b.name));
  }

  // property returns the loaded Unicode property/casing table (collation.md §16), or undefined when
  // none is loaded — the ASCII-casing baseline.
  property(): PropertyTable | undefined {
    return this.propertyTable;
  }

  // zone looks up a loaded named zone (or alias) by exact name; undefined ⇒ not loaded.
  zone(name: string): Zone | undefined {
    // Case-insensitive like PostgreSQL's pg_tzset (timezones.md §3.2): an exact name wins, else the
    // ASCII-folded name; when two loaded names fold to one key the byte-smaller canonical name wins.
    return this.zoneSet.get(name) ?? this.zoneSetFolded.get(foldZoneName(name));
  }

  // zones returns every loaded zone (aliases included), ascending by name.
  zones(): Zone[] {
    return [...this.zoneSet.values()].sort((a, b) => compareNames(a.name, b.name));
  }

  // Translate plain worker inputs to local keys exactly once, before opening a session.
  decodeSessionBindings(input: unknown): SessionBinding[] {
    if (!Array.isArray(input)) {
      throw engineError("invalid_parameter_value", "expected an array of session bindings");
    }
    const seen = new Set<string>();
    const result: SessionBinding[] = [];
    for (const item of input) {
      if (typeof item?.id !== "string" || !Object.hasOwn(item, "data")) {
        throw engineError("invalid_parameter_value", "invalid session binding");
      }
      const decode = this.bindingDecoders.get(item.id);
      if (!decode) throw engineError("invalid_parameter_value", "unknown session binding");
      if (seen.has(item.id))
        throw engineError("invalid_parameter_value", "duplicate session binding");
      seen.add(item.id);
      try {
        result.push(decode(item.data));
      } catch {
        throw engineError("invalid_parameter_value", "invalid session binding data");
      }
    }
    return result;
  }

  // hostFunctions is the frozen host-function set, or null when none is registered.
  hostFunctions(): HostFunctions | null {
    return this.hostFunctionSet;
  }

  // definitionBase is the registry a database's function definitions extend (funcRegistry): the
  // host-function set, or, when none is registered, an empty one made once.
  definitionBase(): HostFunctions {
    if (this.hostFunctionSet !== null) return this.hostFunctionSet;
    this.emptyHosts ??= new HostFunctions([], [], [], [], [], [], this.reserved);
    return this.emptyHosts;
  }
}

// EnvironmentBuilder accumulates an Environment's contents (spec/design/environment.md §3). Every
// method validates as it is called — a malformed bundle is XX001, a conflicting function registration
// 42723 — and returns the builder for chaining. build() snapshots the contents, so later builder calls
// never affect an environment already built.
export class EnvironmentBuilder {
  private readonly contents: Contents;
  // scope is the component the builder's registrations belong to: the innermost component call's
  // name, or DEFAULT_COMPONENT outside every one (component_order.ts).
  private scope = DEFAULT_COMPONENT;

  // The `contents` parameter is internal (Environment.toBuilder); a host calls
  // `new EnvironmentBuilder()` or Environment.builder(). A new builder holds jed's own types,
  // registered first through registerType's path (registerBuiltins), so a host type cannot reuse a
  // built-in's name.
  constructor(contents?: Contents) {
    this.contents = contents ?? seededContents();
  }

  // reservedTier is the builder's reserved tier (registerBuiltins), the process-wide one.
  private reservedTier(): ReservedTier {
    return this.contents.hosts.reserved ?? builtinTier();
  }

  // component runs register with every registration it makes on the builder belonging to the
  // component id: an extension-level identity that orders resolution between extensions
  // (builtin-registration.md D1). The components are tiers in the order of their first
  // registrations, after jed's own: a call is resolved by the cheapest candidate of all of them, a
  // tie between components goes to the one registered first (within one component it is SQLSTATE
  // 42725), and a call with unknown-typed arguments is decided by the first component that has a
  // candidate. So an extension's overloads never change how a call resolves under an earlier
  // extension's, except by a strictly cheaper match. A cast or GiST operator class is registered by
  // the component that registered its type (42501 otherwise). Registrations made outside every
  // component call form the host's default component, placed by its first registration like any
  // other.
  //
  // A component may be entered more than once; it keeps the place of its first registration. A
  // nested call scopes its own registrations and restores the outer component when it returns.
  // register's exception propagates, the outer component restored. 22023 for an empty id, which is
  // reserved for jed's own registrations (register is then not called).
  component(id: string, register: (b: EnvironmentBuilder) => unknown): this {
    if (typeof id !== "string" || id === "") {
      throw engineError("invalid_parameter_value", "a component name must not be empty");
    }
    const outer = this.scope;
    this.scope = id;
    try {
      register(this);
    } finally {
      this.scope = outer;
    }
    return this;
  }

  // noteComponent places the current component at its first registration and returns its key.
  // jed's own registrations (registerBuiltins) never pass through here: the reserved component
  // precedes every other and is never placed.
  private noteComponent(): string {
    const key = this.scope;
    const order = this.contents.componentOrder;
    if (!order.includes(key)) order.push(key);
    return key;
  }

  static {
    setKeyEntropy = (builder, source) => {
      builder.contents.keyEntropy = source;
    };
  }

  // loadUnicodeData loads a JUCD Unicode-data bundle (spec/design/collation.md §4/§9): parse the
  // bundle, merge the root + each per-locale delta (§5.1), add every collation by name, and keep the
  // property/casing section (§16). FIRST-WINS — a collation name already present is NOT replaced, and
  // a property table is only kept if none is loaded yet, so re-loading the same bundle is a no-op.
  // Browser-safe (Uint8Array, no node:fs); the engine reads no path (§11).
  loadUnicodeData(data: Uint8Array): this {
    const { collations, property } = loadBundle(openBundle(data));
    for (const c of collations) {
      if (!this.contents.collations.has(c.name)) this.contents.collations.set(c.name, c);
    }
    if (property !== undefined && this.contents.property === undefined) {
      this.contents.property = property;
    }
    return this;
  }

  // loadTimeZoneData loads a JTZ time-zone bundle (spec/design/timezones.md §3.3): each zone and each
  // link alias becomes usable by AT TIME ZONE and the session time zone. FIRST-WINS — a name already
  // present is not replaced. UTC and fixed offsets are built in and need no load.
  loadTimeZoneData(data: Uint8Array): this {
    for (const z of timeZoneBundleZones(data)) {
      if (!this.contents.zones.has(z.name)) this.contents.zones.set(z.name, z);
    }
    return this;
  }

  /** Associate a worker transport identifier with a local key. Throw from decode to reject input. */
  registerSessionBinding<T>(
    id: string,
    key: SessionKey<T>,
    decode: (data: unknown) => NoInfer<T>,
  ): this {
    if (
      typeof id !== "string" ||
      !id ||
      !(key instanceof SessionKey) ||
      typeof decode !== "function"
    ) {
      throw engineError("invalid_parameter_value", "invalid session binding registration");
    }
    if (this.contents.bindingDecoders.has(id)) {
      throw engineError("invalid_parameter_value", "duplicate session binding");
    }
    this.contents.bindingDecoders.set(id, (data) => key.bind(decode(data)));
    return this;
  }

  // registerFunction registers a host scalar function (spec/design/extensibility.md §4.2/§7): exact
  // signatures, strict, a single-row, batch or lane kernel, or a named engine kernel (§4.2.5). A name
  // may be overloaded across argument types, a built-in function's name included. 22023 on a negative
  // cost, an empty component identity (reserved for jed's own registrations), not exactly one kernel,
  // or an engine kernel whose contract or facts the spec does not meet; 42883 on an unknown engine
  // kernel; 42704 on an unknown type, 42723 on a duplicate (name, argTypes) signature or a name
  // conflicting with another kind. A host scalar and plain aggregate may share a non-built-in
  // name at disjoint argument counts, including defaulted and variadic calls.
  registerFunction(spec: HostFunctionSpec): this {
    const entry = newHostFunction(
      this.contents.functions,
      this.contents.hosts.types,
      spec,
      this.contents.aggregates,
      this.reservedTier(),
    );
    entry.component = this.noteComponent();
    this.contents.functions = [...this.contents.functions, entry];
    return this;
  }

  // registerAggregate registers a host aggregate (spec/design/extensibility.md §4.2.3), callable from
  // SQL by its name wherever a built-in aggregate may be called; a name may be overloaded across
  // argument types. 42704 for an unknown argument, state or result type name; 22023 for a negative
  // cost, no argument types, not exactly one of step / laneStep, a lane step over a type with no lane
  // form, no final when the state type is not the result type, no initial state when the first
  // argument type is not the state type, an initial state that is NULL or not of the state type, or an
  // empty component identity; 42723 when an aggregate with the same name and argument types is already
  // registered or the name conflicts with another kind (see registerFunction).
  // An aggregate naming an engine aggregate
  // kernel (spec.engineKernel) is checked against the kernel's contract and facts instead
  // (HostAggregateSpec.engineKernel lists its errors).
  registerAggregate(spec: HostAggregateSpec): this {
    const entry = newHostAggregate(
      this.contents.aggregates,
      this.contents.functions,
      this.contents.hosts.types,
      spec,
      this.reservedTier(),
    );
    entry.component = this.noteComponent();
    this.contents.aggregates = [...this.contents.aggregates, entry];
    return this;
  }

  // registerKernel registers kernel k, which SQL binds functions to by its name (CREATE FUNCTION …
  // LANGUAGE internal AS 'myapp.f', builtin-registration.md D12). Only a kernel registered by name is
  // visible to SQL: a function registered with registerFunction has no kernel name. Defining a
  // function over a host kernel also needs the session option allowHostKernels. 22023 for a name that
  // is not component-qualified (a non-empty component, a dot, a non-empty local name: unqualified
  // names are jed's engine kernels), a negative cost, a version that is not an unsigned 32-bit
  // integer, or not exactly one of kernel, batchKernel or laneKernel; 42710 when a kernel of the name
  // is already registered; 42704 for an unknown type, family or layout class in its contract; 42P13
  // for an "any" result, or a polymorphic result with no polymorphic argument.
  registerKernel(k: KernelSpec): this {
    const entry = newKernelEntry(this.contents.kernels, this.contents.hosts.types, k);
    this.contents.kernels = [...this.contents.kernels, entry];
    this.noteComponent();
    return this;
  }

  // registerType registers a host type (spec/design/host-types.md §2), usable from SQL by its name.
  // Register it before the functions, casts and operators that name it. 42602 for a name that is not
  // a lowercase identifier, 42710 for a built-in type name or a host type already registered, 22023
  // for an empty component identity or a missing input or output.
  // A HostCodecTypeSpec takes its input and output from a named engine type codec (engineCodecs):
  // 42883 for an unknown codec, 0A000 for one not offered to a host type.
  registerType(spec: HostTypeSpec): this;
  registerType(spec: HostCodecTypeSpec): this;
  registerType(spec: HostTypeSpec | HostCodecTypeSpec): this {
    const types = this.contents.hosts.types;
    registerHostType(this.contents.hosts, spec);
    types[types.length - 1]!.component = this.noteComponent();
    return this;
  }

  // registerCast registers a cast (host-types.md §5.2), computed by a registered host function
  // (HostCastSpec.function) or directly by an engine kernel (HostCastSpec.engineKernel), with an
  // implicit cast's coercion cost (HostCastSpec.cost, default DEFAULT_COERCION_COST). A cast is
  // registered by the component that owns its source or its target type (builtin-registration.md
  // D1 item 5): one of them must be a host type the current component (component) registered, so a
  // cast between two built-in types is refused, explicit ones included, as is one over a type
  // another component registered. A registered cast to or from text replaces the type's I/O cast of
  // that pair (§5.1). Checked in this order: 42704 for an unknown type, 42501 when neither type is a
  // host type the current component registered, 42P17 when the types are the same, 22023 for an
  // unknown context, a coercion cost declared on a cast that is not implicit or one that is not a
  // positive integer, or not exactly one of function and engineKernel, 42883 when no such function
  // (or engine kernel) exists, 22023 when the kernel's contract does not admit the types, 0A000 when
  // the function has a prepare hook, and 42710 when the pair already has a registered cast.
  registerCast(spec: HostCastSpec): this {
    const entry = registerHostCast(
      this.contents.hosts,
      this.scope,
      this.contents.functions,
      spec,
      newKernelCastFunction,
    );
    if (entry !== null) {
      entry.component = this.scope;
      this.contents.functions = [...this.contents.functions, entry];
    }
    this.noteComponent();
    return this;
  }

  // registerOperator binds a binary operator symbol, for operands of the given types, to a registered
  // host function taking exactly (left, right) (extensibility.md §4.2.2), with its declared
  // commutator, negator and selectivity class (HostOperatorSpec). Built-in operators always resolve
  // first. 42601 for a symbol that does not lex as one operator, 0A000 for one that cannot be
  // overloaded (infix ~ and ~~ require a host type and a boolean predicate), 42704 for an unknown
  // type, 42883 when the function, declared commutator or negator is not registered, 42723 when the
  // operator is already registered or a built-in operator already accepts the operand types, 22023
  // for an unknown selectivity class, and 42P13 when a declared fact contradicts itself (an operator
  // as its own negator, a negator or selectivity class on an operator that does not return boolean,
  // a commutator or negator already linked to another operator).
  registerOperator(spec: HostOperatorSpec): this {
    registerHostOperator(
      this.contents.hosts,
      this.contents.functions,
      OVERLOADABLE_OPERATORS,
      {
        lexes: isOperatorSymbol,
        generic: (s) => operatorToken(s).kind === "op",
        prefix: prefixSymbol,
      },
      spec,
    );
    const ops = this.contents.hosts.operators;
    ops[ops.length - 1]!.component = this.noteComponent();
    return this;
  }

  // registerGistOpclass gives a registered host type its default GiST operator class
  // (host-types.md §7), in the component that registered the type (component). Each listed operator
  // must already be registered with the type on the left. 42704 for an unknown type, 42501 for a
  // type another component (or jed) registered, 42710 when the type already has one, 42602 for an empty name, 22023
  // for a missing required routine or invalid ordering, 42883 for an operator that is not registered.
  // Only predicate and ordering strategies can omit consistent.
  registerGistOpclass(typeName: string, spec: HostGistOpclassSpec): this {
    registerHostGistOpclass(
      this.contents.hosts,
      this.contents.functions,
      this.scope,
      typeName,
      spec,
    );
    this.noteComponent();
    return this;
  }

  // Add a GiST class selected by name in CREATE INDEX or EXCLUDE. The owner must register
  // the default first (42704). Class names are unique per type (42710).
  registerNamedGistOpclass(typeName: string, spec: HostGistOpclassSpec): this {
    registerHostGistOpclass(
      this.contents.hosts,
      this.contents.functions,
      this.scope,
      typeName,
      spec,
      true,
    );
    this.noteComponent();
    return this;
  }

  // registerGinOpclass gives a registered host type that is not an array a GIN operator class of its
  // own (builtin-registration.md §7 step 7e; host-types.md §7.4), in the component that registered
  // the type. The type must be of a bytes, integer or bool class (0A000), as for a GiST opclass; each
  // listed operator must already be registered with the type on the left (42883). 42704 for an
  // unknown type, 42501 for a type another component (or jed) registered, 42710 when the type already
  // has one, 42602 for an empty name, 22023 for a missing extractValue or extractQuery.
  registerGinOpclass(typeName: string, spec: HostGinOpclassSpec): this {
    registerHostGinOpclass(this.contents.hosts, this.scope, typeName, spec);
    this.noteComponent();
    return this;
  }

  // randomSource installs the random source (default: osRandomSource()).
  randomSource(source: RandomSource): this {
    this.contents.random = source;
    return this;
  }

  // clockSource installs the clock source (default: wallClock()).
  clockSource(source: ClockSource): this {
    this.contents.clock = source;
    return this;
  }

  // build returns an immutable Environment holding a snapshot of the builder's contents.
  build(): Environment {
    const c = this.contents;
    const frozen = freezeHosts(c.functions, c.aggregates, c.hosts, c.kernels);
    return new Environment({
      bindingDecoders: new Map(c.bindingDecoders),
      collations: new Map(c.collations),
      property: c.property,
      zones: new Map(c.zones),
      functions: frozen.functions,
      aggregates: frozen.aggregates,
      kernels: frozen.kernels,
      componentOrder: [...c.componentOrder],
      hosts: frozen.hosts,
      random: c.random,
      clock: c.clock,
      keyEntropy: c.keyEntropy,
    });
  }
}
