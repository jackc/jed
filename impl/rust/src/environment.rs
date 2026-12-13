//! The environment (spec/design/environment.md): one explicit home for every input the engine takes
//! from outside itself except storage — the loaded Unicode data (collations + the casing table), the
//! loaded time-zone data, the host functions, and the random and clock sources.
//!
//! An [`EnvironmentBuilder`] does all the loading, registering, and source choosing; [`build`]
//! (EnvironmentBuilder::build) returns an immutable [`Environment`] with no mutating methods at all,
//! so a database's outside inputs never change while it is open. Each database handle carries exactly
//! one environment, given at `create`/`open` (a fresh empty one when none is given — there is no
//! process-wide default); its attachments, temp domains, and every session minted from it use the same
//! one. A host that wants one set for everything builds one environment and passes it to every
//! `open`/`create`; a library or a test builds its own and stays isolated.
//!
//! The environment fixes WHICH random and clock source a database uses, not the source's state: a
//! source is a shared object (seam.rs) the host may keep a reference to and control (reseed a seeded
//! source, set a manual clock).
//!
//! Cheap to share and derive: an `Environment` is an `Arc`, and its tables are `Arc`s whose entries
//! are themselves `Arc`s, so [`to_builder`](Environment::to_builder) starts a builder that shares
//! everything by reference and copies a table only when that builder changes it.

use std::collections::BTreeMap;
use std::sync::Arc;

use crate::collation::{Collation, PropertyTable};
use crate::error::Result;
use crate::executor::{CollationInfo, CollationVerdict};
use crate::extension::{ExtensionRegistry, HostFunction};
use crate::seam::{ClockSource, RandomSource};
use crate::timezone::{TimeZoneInfo, Zone, ZoneRef};

/// The engine's outside inputs, frozen (spec/design/environment.md §3). Cloning shares it.
#[derive(Clone)]
pub struct Environment(Arc<Contents>);

/// Builds an [`Environment`]. Every load and registration is validated as it is made (a malformed
/// bundle is `XX001`, a conflicting host function `42723`); [`build`](Self::build) cannot fail.
#[derive(Clone)]
pub struct EnvironmentBuilder {
    contents: Contents,
}

/// What an environment holds. Each table is an `Arc` so a derived builder shares it until it changes it.
#[derive(Clone)]
struct Contents {
    /// Loaded collations by exact (case-sensitive) name; first-wins. `C` is never here (built in).
    collations: Arc<BTreeMap<String, Arc<Collation>>>,
    /// The Unicode property/casing table (collation.md §16); first-wins. `None` ⇒ ASCII casing.
    property: Option<Arc<PropertyTable>>,
    /// Loaded named zones and link aliases by exact name; first-wins. `UTC` and fixed offsets are
    /// never here (built in, timezones.md §3.2).
    zones: Arc<BTreeMap<String, Arc<Zone>>>,
    /// `zones` indexed by ASCII-folded name for the case-insensitive lookup (timezones.md §3.2);
    /// when two names fold to one key the byte-smaller canonical name wins.
    zones_folded: Arc<BTreeMap<String, Arc<Zone>>>,
    /// The host scalar functions (extensibility.md §4.2).
    functions: Arc<ExtensionRegistry>,
    random: Arc<dyn RandomSource>,
    clock: Arc<dyn ClockSource>,
    key_entropy: KeyEntropy,
}

/// Where an encrypted database draws its key material and nonces (spec/fileformat/encrypted.md §8):
/// the OS CSPRNG, or — in this crate's tests and the simulator only — an explicitly insecure seeded
/// stream. Separate from the SQL random source, so seeding `uuidv4` never seeds a key. The seeded
/// variant does not exist in an ordinary build.
#[derive(Clone, Copy, Debug)]
enum KeyEntropy {
    Os,
    #[cfg(any(test, feature = "sim"))]
    InsecureSeeded(u64),
}

impl Default for Environment {
    /// The empty environment: the built-in collation `C` and ASCII casing, `UTC` and fixed offsets,
    /// no host functions, OS randomness, and the wall clock (environment.md §7).
    fn default() -> Self {
        Environment::builder().build()
    }
}

impl Default for EnvironmentBuilder {
    /// A builder holding only the built-in data: the collation `C` and ASCII casing, `UTC` and fixed
    /// offsets, jed's own types (registered first, through
    /// [`register_type`](EnvironmentBuilder::register_type)'s path, so a host type cannot reuse a
    /// built-in's name), no host functions, OS randomness, and the wall clock.
    fn default() -> Self {
        EnvironmentBuilder {
            contents: Contents {
                collations: Arc::new(BTreeMap::new()),
                property: None,
                zones: Arc::new(BTreeMap::new()),
                zones_folded: Arc::new(BTreeMap::new()),
                functions: Arc::new(ExtensionRegistry::with_builtins()),
                random: crate::seam::os_random_source(),
                clock: crate::seam::wall_clock(),
                key_entropy: KeyEntropy::Os,
            },
        }
    }
}

impl EnvironmentBuilder {
    /// Load a `JUCD` Unicode-data bundle (spec/design/collation.md §4/§9): merge the root + each
    /// per-locale delta (§5.1), add every collation by name, and keep the **property/casing** section
    /// (§16). **First-wins** — a collation name already present is not replaced, and a property table
    /// is kept only if none is loaded yet, so loading the same bundle twice changes nothing. A
    /// malformed bundle is `XX001` (`data_corrupted`). A privileged host act — the engine reads no
    /// file path and reaches no host data (§11); the host sources the bytes.
    pub fn load_unicode_data(mut self, bytes: &[u8]) -> Result<Self> {
        let bundle = crate::collation::open_bundle(bytes)?;
        let (colls, property) = crate::collation::load_bundle(&bundle)?;
        let set = Arc::make_mut(&mut self.contents.collations);
        for c in colls {
            set.entry(c.name.clone()).or_insert_with(|| Arc::new(c));
        }
        if self.contents.property.is_none() {
            self.contents.property = property.map(Arc::new);
        }
        Ok(self)
    }

    /// Load a `JTZ` time-zone bundle (spec/design/timezones.md §3.3): its named zones and link aliases
    /// become usable by `AT TIME ZONE` and the session time zone. **First-wins**, like the Unicode
    /// data. A malformed bundle is `XX001`. (`UTC` and fixed offsets are built in and need no load.)
    pub fn load_time_zone_data(mut self, bytes: &[u8]) -> Result<Self> {
        let zones = crate::timezone::parse_zone_bundle(bytes)?;
        let set = Arc::make_mut(&mut self.contents.zones);
        for z in zones {
            set.entry(z.name.clone()).or_insert(z);
        }
        let mut folded = BTreeMap::new();
        for (name, z) in set.iter() {
            folded
                .entry(crate::timezone::fold_zone_name(name))
                .or_insert_with(|| z.clone());
        }
        self.contents.zones_folded = Arc::new(folded);
        Ok(self)
    }

    /// Run `register` with every registration it makes on the builder belonging to the component
    /// `id`: an extension-level identity that orders resolution between extensions
    /// (spec/design/builtin-registration.md D1). The components are tiers in the order of their
    /// first registrations, after jed's own: a call is resolved by the cheapest candidate of all of
    /// them, a tie between components goes to the one registered first (within one component it is
    /// `42725`), and a call with unknown-typed arguments is decided by the first component that has
    /// a candidate. So an extension's overloads never change how a call resolves under an earlier
    /// extension's, except by a strictly cheaper match. A cast or GiST operator class is registered
    /// by the component that registered its type (`42501` otherwise). Registrations made outside
    /// every `component` call form the host's default component, placed by its first registration
    /// like any other.
    ///
    /// A component may be entered more than once; it keeps the place of its first registration. A
    /// nested call scopes its own registrations and restores the outer component when it returns.
    /// Returns `register`'s error. Fails with `22023` for an empty `id`, which is reserved for jed's
    /// own registrations, without running `register`. The component is distinct from a function's
    /// or type's component identity, which names one implementation for a persisted dependency
    /// (extensibility.md §7).
    pub fn component(
        mut self,
        id: &str,
        register: impl FnOnce(EnvironmentBuilder) -> Result<EnvironmentBuilder>,
    ) -> Result<Self> {
        if id.is_empty() {
            return Err(crate::error::EngineError::new(
                crate::sqlstate::SqlState::InvalidParameterValue,
                "a component name must not be empty",
            ));
        }
        let outer = std::mem::replace(
            &mut Arc::make_mut(&mut self.contents.functions).hosts.scope,
            id.to_string(),
        );
        let mut b = register(self)?;
        Arc::make_mut(&mut b.contents.functions).hosts.scope = outer;
        Ok(b)
    }

    /// Register a host scalar function (spec/design/extensibility.md §4.2). A name may be overloaded
    /// across argument types, a built-in function's name included. Errors on a **negative cost** or
    /// an empty component identity (`22023`, the empty identity is reserved for jed's own
    /// registrations), an unknown argument or result type name (`42704`), a second function with an
    /// **identical `(name, arg_types)` signature** (`42723`), or a conflicting function kind
    /// (`42723`). On a host-only name a scalar and a plain aggregate may coexist if they accept
    /// disjoint argument counts, including calls using defaults and variadic arguments.
    /// A function naming an engine kernel ([`HostFunction::engine_kernel`]) also fails on an unknown
    /// kernel (`42883`) and on a signature, a declared fact or a declared cost the kernel does not
    /// allow (`22023`). A signature that shadows a built-in is accepted but never reached (built-ins
    /// win).
    pub fn register_function(mut self, f: HostFunction) -> Result<Self> {
        Arc::make_mut(&mut self.contents.functions).register_function(f)?;
        Ok(self)
    }

    /// Register kernel `k`, which SQL binds functions to by its name (`CREATE FUNCTION … LANGUAGE
    /// internal AS 'myapp.f'`, spec/design/builtin-registration.md D12). Only a kernel registered by
    /// name is visible to SQL: a function registered with
    /// [`register_function`](Self::register_function) has no kernel name. Defining a function over
    /// a host kernel also needs the session capability `allow_host_kernels`
    /// ([`SessionOptions`](crate::SessionOptions)).
    ///
    /// Fails with `22023` for a name that is not component-qualified (a non-empty component, a
    /// dot, a non-empty local name: unqualified names are jed's engine kernels) or a negative cost;
    /// `42710` when a kernel of the name is already registered; `42704` for an unknown type, family
    /// or layout class in its contract; and `42P13` for an `"any"` result or a polymorphic result
    /// with no polymorphic argument.
    pub fn register_kernel(mut self, k: crate::kernel_registry::Kernel) -> Result<Self> {
        Arc::make_mut(&mut self.contents.functions).register_kernel(k)?;
        Ok(self)
    }

    /// Register a host aggregate (spec/design/extensibility.md §4.2.3), callable from SQL by its name
    /// wherever a built-in aggregate may be called. A name may be overloaded across argument types.
    /// Fails with `42704` for an unknown argument, state or result type; `22023` for a negative cost,
    /// a lane step over no arguments or a type with no lane form, no final function when the
    /// state type is not the result type, a strict aggregate with no initial state and no first
    /// argument of the state type, an initial state that is NULL or not of the state type, or an empty component
    /// identity (reserved for jed's own registrations); and `42723` when an aggregate with the same
    /// name and argument types is already registered or a function kind conflicts. A plain aggregate
    /// can share a host-only name with a scalar as described in [`register_function`](Self::register_function).
    pub fn register_aggregate(mut self, a: crate::host_aggregate::HostAggregate) -> Result<Self> {
        Arc::make_mut(&mut self.contents.functions).register_aggregate(a)?;
        Ok(self)
    }

    /// Register a host type (spec/design/host-types.md §2), usable from SQL by its name. Fails with
    /// `42602` for a name that is not a lowercase identifier, `42710` for a built-in type name or a
    /// host type already registered, `22023` for an empty component identity or a category outside
    /// printable ASCII (spec/design/host-types.md §2.4), and, for a type naming a type codec
    /// ([`HostType::new_codec`](crate::HostType::new_codec)), `42883` for an unknown codec and
    /// `0A000` for one not offered to a host type. Register a type before the functions, casts and
    /// operators that name it. jed's own types are registered through this path too, first, by the
    /// builder itself (builtin-registration.md §3.6): only they register under the reserved empty
    /// component.
    pub fn register_type(mut self, t: crate::host_type::HostType) -> Result<Self> {
        Arc::make_mut(&mut self.contents.functions)
            .hosts
            .register_type(t)?;
        Ok(self)
    }

    /// Register cast `c` (spec/design/host-types.md §5.2), built with
    /// [`HostCast::new`](crate::HostCast::new) (computed by a registered host function) or
    /// [`HostCast::engine_kernel`](crate::HostCast::engine_kernel) (computed directly by an engine
    /// kernel). A cast is registered by the component that owns its source or its target type
    /// (builtin-registration.md D1): one of them must be a host type the current
    /// [`component`](Self::component) registered, so a cast between two built-in types is refused,
    /// explicit ones included, as is one over a type another component registered. A registered cast
    /// to or from text replaces the type's I/O cast of that pair (§5.1). Fails, checked in this
    /// order, with `42704` for an unknown type, `42501` when neither type is a host type the current
    /// component registered,
    /// `42P17` when the types are the same, `22023` for a coercion cost declared on a cast that is not
    /// implicit or one below 1, `42883` when no such function (or engine kernel) exists, `22023` when
    /// the kernel's contract does not admit the types, `0A000` when the function has a prepare hook,
    /// and `42710` when the pair already has a registered cast.
    pub fn register_cast(mut self, c: crate::host_type::HostCast) -> Result<Self> {
        Arc::make_mut(&mut self.contents.functions).register_cast(c)?;
        Ok(self)
    }

    /// Bind the binary operator `op` (spec/design/extensibility.md §4.2.2), built with
    /// [`HostOperator::new`](crate::HostOperator::new) and declaring its commutator, negator and
    /// selectivity class. Built-in operators always resolve first: a host operator serves only
    /// operand types no built-in operator accepts. Fails with `42601` for a symbol jed does not lex,
    /// `0A000` for a closed symbol or an infix `~` or `~~` with no host-defined operand type,
    /// `42704` for an unknown type, `42883` when no such function is registered or the declared
    /// commutator or negator is not registered, `42723` when the operator is already registered or a
    /// built-in operator already accepts the operand types, and `42P13` when a declared fact
    /// contradicts itself (an operator as its own negator, a negator or selectivity class on an
    /// operator that does not return boolean, a commutator or negator already linked to another
    /// operator) or an infix `~` or `~~` does not return boolean. A failed registration changes nothing.
    pub fn register_operator(mut self, op: crate::host_type::HostOperator) -> Result<Self> {
        Arc::make_mut(&mut self.contents.functions).register_operator(op)?;
        Ok(self)
    }

    /// Give the registered host type `type_name` a GiST operator class — its default one for
    /// `USING gist` (spec/design/host-types.md §7). Each listed operator must already be registered
    /// with [`register_operator`](Self::register_operator), with `type_name` on the left. Fails with
    /// `42704` for an unknown type, `42501` for a type another [`component`](Self::component) (or
    /// jed) registered, `42710` when the type already has an opclass, `42602` for an empty
    /// name, `22023` for a missing `union` or `consistent`, and `42883` for an operator that is not
    /// registered.
    pub fn register_gist_opclass(
        mut self,
        type_name: &str,
        op: crate::host_type::HostGistOpclass,
    ) -> Result<Self> {
        Arc::make_mut(&mut self.contents.functions).register_gist_opclass(type_name, op, false)?;
        Ok(self)
    }

    /// Add an explicitly selectable GiST class for `USING gist (column class_name)`.
    /// The same ownership and operator checks as [`Self::register_gist_opclass`] apply.
    /// The default must already be registered (`42704`) and names must be unique per
    /// type (`42710`), including the default's name.
    pub fn register_named_gist_opclass(
        mut self,
        type_name: &str,
        op: crate::host_type::HostGistOpclass,
    ) -> Result<Self> {
        Arc::make_mut(&mut self.contents.functions).register_gist_opclass(type_name, op, true)?;
        Ok(self)
    }

    /// Give the registered host type `type_name`, which is not an array, a GIN operator class — its
    /// default one for `USING gin` (builtin-registration.md §7 step 7e). The type must be of a bytes,
    /// integer or bool class (else `0A000`); each listed operator must already be registered with
    /// [`register_operator`](Self::register_operator), with `type_name` on the left. Fails with
    /// `42704` for an unknown type, `42501` for a type another [`component`](Self::component) (or
    /// jed) registered, `42710` when the type already has a GIN opclass, `22023` for a missing
    /// `extract_value` or `extract_query` (or a type with a class rule), `42602` for an empty name,
    /// and `42883` for an operator that is not registered.
    pub fn register_gin_opclass(
        mut self,
        type_name: &str,
        op: crate::host_type::HostGinOpclass,
    ) -> Result<Self> {
        Arc::make_mut(&mut self.contents.functions).register_gin_opclass(type_name, op)?;
        Ok(self)
    }

    /// Use `source` for the uuid generators' randomness (spec/design/entropy.md §6). Replaces the
    /// current one; the default is [`os_random_source`](crate::os_random_source).
    pub fn random_source(mut self, source: Arc<dyn RandomSource>) -> Self {
        self.contents.random = source;
        self
    }

    /// Use `source` for the clock functions and `uuidv7` (spec/design/entropy.md §5/§6). Replaces the
    /// current one; the default is [`wall_clock`](crate::wall_clock).
    pub fn clock_source(mut self, source: Arc<dyn ClockSource>) -> Self {
        self.contents.clock = source;
        self
    }

    /// Draw encrypted databases' key material and nonces from an **insecure** splitmix64 stream
    /// seeded with `seed` instead of the OS CSPRNG (spec/fileformat/encrypted.md §8): each database
    /// opened through the environment starts its own stream from `seed`, so every core writes
    /// byte-identical encrypted files.
    ///
    /// Compiled only into this crate's tests and the `sim` feature, and never public: the keys are
    /// predictable, and because the stream restarts at every open, a second open of one file repeats
    /// nonces under one key. No embedding API reaches it; in-repo tools built with the `sim` feature
    /// reach it through `tooling::insecure_seeded_key_entropy`.
    #[cfg(any(test, feature = "sim"))]
    pub(crate) fn insecure_seeded_key_entropy(mut self, seed: u64) -> Self {
        self.contents.key_entropy = KeyEntropy::InsecureSeeded(seed);
        self
    }

    /// Freeze the builder into an [`Environment`].
    pub fn build(self) -> Environment {
        Environment(Arc::new(self.contents))
    }
}

impl Environment {
    /// A builder starting from the empty environment (see [`Default`]).
    pub fn builder() -> EnvironmentBuilder {
        EnvironmentBuilder::default()
    }

    /// A builder pre-filled with this environment's contents, shared by reference. Building it
    /// unchanged yields an environment with the same contents; the builder may add bundles and
    /// functions and replace the sources, never remove. This environment is unaffected.
    pub fn to_builder(&self) -> EnvironmentBuilder {
        EnvironmentBuilder {
            contents: (*self.0).clone(),
        }
    }

    /// Every loaded collation (spec/design/collation.md §4.2), ascending by name, each as `(name,
    /// unicode_version, cldr_version, content_hash, description, is_default)`. `is_default` is always
    /// `false` here (that is a per-database property) and the verdict always `Full` (the loaded set
    /// IS the version reference). `C` is built in and not listed.
    pub fn loaded_collations(&self) -> Vec<CollationInfo> {
        self.0
            .collations
            .values()
            .map(|c| CollationInfo {
                name: c.name.clone(),
                unicode_version: c.unicode_version.clone(),
                cldr_version: c.cldr_version.clone(),
                content_hash: crate::format::crc32_ieee(&crate::collation::serialize_table(c)),
                description: c.description.clone(),
                is_default: false,
                verdict: CollationVerdict::Full,
            })
            .collect()
    }

    /// Every loaded named zone and alias (spec/design/timezones.md §3.3), ascending by name, each as
    /// `(name, tzdata_version)`. `UTC` and fixed offsets are built in and not listed.
    pub fn loaded_time_zones(&self) -> Vec<TimeZoneInfo> {
        self.0
            .zones
            .values()
            .map(|z| TimeZoneInfo {
                name: z.name.clone(),
                tzdata_version: z.tzdata_version.clone(),
            })
            .collect()
    }

    /// Whether `a` and `b` are the same environment (not merely equal contents).
    pub(crate) fn ptr_eq(a: &Environment, b: &Environment) -> bool {
        Arc::ptr_eq(&a.0, &b.0)
    }

    /// Look up a loaded collation by exact (case-sensitive) name. `None` ⇒ no loaded bundle provides
    /// it. `C` is never here (table-free, built in).
    pub(crate) fn collation(&self, name: &str) -> Option<Arc<Collation>> {
        self.0.collations.get(name).cloned()
    }

    /// The property/casing table, if a loaded bundle provided one (collation.md §16). `None` ⇒ the
    /// ASCII-casing baseline. The casing functions read it once per evaluation and pass it to the pure
    /// kernels.
    pub(crate) fn property(&self) -> Option<&PropertyTable> {
        self.0.property.as_deref()
    }

    /// The version-skew verdict (spec/design/collation.md §12, compatibility.md §7): given a collation
    /// `name` and the `(unicode, cldr)` version a FILE pinned its keys under (§5), `Some((loaded_unicode,
    /// loaded_cldr))` when this environment provides `name` at a **different** version — the object
    /// using it is read-only (`XX002` on write) — else `None` (`Full`: the same version, or no loaded
    /// table to disagree). A pure comparison, so every core computes the identical verdict.
    pub(crate) fn version_skew(
        &self,
        name: &str,
        file_unicode: &str,
        file_cldr: &str,
    ) -> Option<(String, String)> {
        let loaded = self.collation(name)?;
        if loaded.unicode_version != file_unicode || loaded.cldr_version != file_cldr {
            Some((loaded.unicode_version.clone(), loaded.cldr_version.clone()))
        } else {
            None
        }
    }

    /// Resolve a zone name to a built-in fixed offset (`UTC` / `±HH[:MM[:SS]]`) or a loaded named
    /// zone (timezones.md §3.2). `None` ⇒ unknown (the caller raises `22023`).
    pub(crate) fn resolve_zone(&self, name: &str) -> Option<ZoneRef> {
        // Case-insensitive like PostgreSQL's pg_tzset (timezones.md §3.2): an exact name wins, else
        // the ASCII-folded name. The resolved zone keeps its canonical name (the one an index
        // dependency records).
        crate::timezone::builtin_zone(name)
            .or_else(|| self.0.zones.get(name).cloned().map(ZoneRef::Zone))
            .or_else(|| {
                self.0
                    .zones_folded
                    .get(&crate::timezone::fold_zone_name(name))
                    .cloned()
                    .map(ZoneRef::Zone)
            })
    }

    /// The loaded zones as persisted index dependencies, ascending by exact UTF-8 name
    /// (index-dependencies.md).
    pub(crate) fn index_zone_deps(&self) -> Vec<crate::catalog::TimeZoneDep> {
        self.0
            .zones
            .values()
            .map(|z| crate::catalog::TimeZoneDep {
                name: z.name.clone(),
                version: z.tzdata_version.clone(),
                checksum: z.checksum,
            })
            .collect()
    }

    /// The host scalar functions.
    pub(crate) fn functions(&self) -> &ExtensionRegistry {
        &self.0.functions
    }

    /// The type catalog alone for probing a built-in operator at registration.
    /// An array cast looks up its element in the snapshot's environment.
    pub(crate) fn with_host_types(hosts: &crate::host_type::HostTypeRegistry) -> Self {
        let mut b = Self::builder();
        Arc::make_mut(&mut b.contents.functions)
            .hosts
            .types
            .clone_from(&hosts.types);
        b.build()
    }

    /// The host scalar functions as their shared registry (a database's view of it with its
    /// function definitions is cached against this, executor/funcdef.rs).
    pub(crate) fn functions_arc(&self) -> &Arc<ExtensionRegistry> {
        &self.0.functions
    }

    /// Fill `buf` from the random source.
    pub(crate) fn fill(&self, buf: &mut [u8]) -> Result<()> {
        self.0.random.fill(buf)
    }

    /// Read the clock source, in micros since the Unix epoch.
    pub(crate) fn now_micros(&self) -> i64 {
        self.0.clock.now_micros()
    }

    /// A fresh key-entropy stream for one encrypted database (encrypted.md §8).
    pub(crate) fn key_stream(&self) -> Arc<dyn RandomSource> {
        match self.0.key_entropy {
            KeyEntropy::Os => crate::seam::os_random_source(),
            #[cfg(any(test, feature = "sim"))]
            KeyEntropy::InsecureSeeded(seed) => crate::seam::seeded_random_source(seed),
        }
    }
}

impl std::fmt::Debug for Environment {
    /// Names what is loaded (the sources and kernels are opaque), so the options structs that carry
    /// an environment can still `derive(Debug)`.
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Environment")
            .field("collations", &self.0.collations.keys().collect::<Vec<_>>())
            .field("casing", &self.0.property.is_some())
            .field("zones", &self.0.zones.len())
            .field("functions", &*self.0.functions)
            .finish()
    }
}

impl std::fmt::Debug for EnvironmentBuilder {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("EnvironmentBuilder").finish_non_exhaustive()
    }
}
