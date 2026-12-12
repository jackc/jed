// The per-file type directory (format v74; spec/fileformat/format.md *Type directory entry* and *Type
// reference*; spec/design/layout-classes.md §13.8), mirroring the Go core's type_directory.go. Catalog
// group 10 holds one entry per scalar type the catalog's references name, preloaded or registered,
// keyed by the type's name; a reference is code 26 ‖ u16 index ‖ i32 typmod, the index the entry's
// rank in name order. The directory is a function of the catalog: the encoder collects it from the
// references (a first pass of the entry encoders whose bytes are dropped), and the loader resolves it
// against the registry once per open.

import { encodeTerminated } from "./encoding.ts";
import { type EngineError, engineError } from "./errors.ts";
import type { HostFunctions } from "./extension.ts";
import {
  HOST_CLASS_CODE_OK,
  HOST_CLASS_OF_CODE,
  HOST_FLAG_DEC_PACK,
  HOST_FLAG_GIST,
  hostGistClass,
  HOST_KIND_CLASS,
  HOST_KIND_MASK,
  type HostLayout,
  type HostSig,
  type HostTypeEntry,
  builtinTypeName,
  hostKindOK,
  hostLayoutName,
  isHostTypeName,
  NO_TYPMOD_PARTS,
  placeholderEntry,
  preloadedOfScalar,
  type PreloadedTypmod,
  scalarlessBuiltins,
  type TypmodParts,
} from "./host_type.ts";
import { ALL_SCALAR_TYPES, hostT, type Type } from "./types.ts";
import { rangeElemNamed, rangeElemType } from "./range.ts";

// TYPE_REF_SCALAR is the type reference code of a scalar type: u16 directory index ‖ i32 typmod
// (format.md *Type reference*).
export const TYPE_REF_SCALAR = 26;

// CAT_GROUP_TYPE_DIR is the catalog group of the type directory entries (format.md *Catalog*).
export const CAT_GROUP_TYPE_DIR = 10;

// PRELOADED_TYPE_VERSION is the version every preloaded type records (layout-classes.md §13.8 item 3).
export const PRELOADED_TYPE_VERSION = 1;

// TYPE_DIR_FLAG_PAIRS is a directory entry's flags bit 5: class-rule pairs follow (§13.8 item 6).
const TYPE_DIR_FLAG_PAIRS = 0x20;

// TypeDirIdent is the identity a directory entry records: everything but its pairs.
type TypeDirIdent = {
  name: string;
  componentId: string;
  version: number;
  classCode: number;
  // bytes(n)'s n; 0 for every other class.
  width: number;
  // Bits 0–4 the kind (host-types.md §2.3), bit 6 the type's own GiST opclass, bit 7 decimal_io's
  // typmod packing (HOST_FLAG_DEC_PACK, format v89).
  flags: number;
};

// TypeDirPair is one class-rule pair: a typmod the file's references use whose class is not the
// entry's (layout-classes.md §13.8 item 6).
type TypeDirPair = { typmod: number; classCode: number; width: number };

// TypeDirEntry is one directory entry as the catalog stores it: its name (the key's) and its body.
export type TypeDirEntry = { key: Uint8Array; body: Uint8Array };

function isBytesClass(code: number): boolean {
  return HOST_CLASS_OF_CODE.get(code) === "bytes";
}

// dirWidth is a class's recorded width: n for bytes(n), 0 for any other class.
function dirWidth(code: number, width: number): number {
  return isBytesClass(code) ? width : 0;
}

function sameIdent(a: TypeDirIdent, b: TypeDirIdent): boolean {
  return (
    a.name === b.name &&
    a.componentId === b.componentId &&
    a.version === b.version &&
    a.classCode === b.classCode &&
    a.width === b.width &&
    a.flags === b.flags
  );
}

// preloadedDirIdent is a preloaded type's directory identity: the reserved empty component id,
// version 1, its class and its scalars.toml rules as flags (§13.8 item 3).
export function preloadedDirIdent(e: HostTypeEntry): TypeDirIdent {
  return {
    name: e.name,
    componentId: "",
    version: PRELOADED_TYPE_VERSION,
    classCode: e.classCode,
    width: dirWidth(e.classCode, e.width),
    flags: e.dirFlags,
  };
}

// entryDirIdent is an entry's directory identity (a registered type, a placeholder, or a persisted
// signature's detached entry): its name, component, version, registered class, kind and GiST flag.
function entryDirIdent(e: HostTypeEntry): TypeDirIdent {
  if (e.preloaded()) return preloadedDirIdent(e);
  return {
    name: e.name,
    componentId: e.componentId,
    version: e.version,
    classCode: e.classCode,
    width: dirWidth(e.classCode, e.width),
    flags: e.kind | (e.ownGist() ? HOST_FLAG_GIST : 0) | (e.decPack ? HOST_FLAG_DEC_PACK : 0),
  };
}

// A concrete signature slot has no typmod. Compare the directory identity
// of its declared type, including a detached entry read by readSig.
export function sameStoredType(a: HostSig, b: HostSig): boolean {
  if (typeof a === "string" || typeof b === "string") return a === b;
  return sameIdent(entryDirIdent(a), entryDirIdent(b));
}

const UTF8 = new TextEncoder();
const UTF8_STRICT = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });

// dirKey is a directory entry's catalog key: group 10 ‖ name_key(name) (format.md *Catalog*).
function dirKey(name: string): Uint8Array {
  const nk = encodeTerminated(UTF8.encode(name));
  const out = new Uint8Array(1 + nk.length);
  out[0] = CAT_GROUP_TYPE_DIR;
  out.set(nk, 1);
  return out;
}

// compareNames orders names by their UTF-8 bytes (the group's key order: name_key preserves it).
function compareNames(a: string, b: string): number {
  const x = UTF8.encode(a);
  const y = UTF8.encode(b);
  const n = Math.min(x.length, y.length);
  for (let i = 0; i < n; i++) if (x[i] !== y[i]) return x[i]! - y[i]!;
  return x.length - y.length;
}

// RefSink is where a type reference is written (format.ts's ByteWriter).
export interface RefSink {
  u8(v: number): void;
  u16(v: number): void;
  u32(v: number): void;
}

// TypeDirUse is one type a collecting writer met: its identity and its class-rule pairs.
type TypeDirUse = { ident: TypeDirIdent; pairs: Map<number, TypeDirPair> };

// TypeDirWriter writes the catalog's type references. A collecting writer (collector) records each
// reference's type and the typmods it uses, and writes index 0; the writer it builds (build) writes
// each reference's directory index.
export class TypeDirWriter {
  private readonly collecting: boolean;
  private readonly uses = new Map<string, TypeDirUse>();
  private readonly index: Map<string, number>;
  private err: EngineError | null = null;

  private constructor(collecting: boolean, index: Map<string, number>) {
    this.collecting = collecting;
    this.index = index;
  }

  // collector is a writer that collects the directory its references name.
  static collector(): TypeDirWriter {
    return new TypeDirWriter(true, new Map());
  }

  // of is the writer of a directory whose entries are given (a loaded one, in key order): each name's
  // index is its rank.
  static of(names: readonly string[]): TypeDirWriter {
    return new TypeDirWriter(false, new Map(names.map((n, i) => [n, i])));
  }

  // refRest appends the rest of one scalar type reference after its code 26: u16 index ‖ i32 typmod.
  // useCode and useWidth are the class this use stores in (a class rule's at a typmod,
  // layout-classes.md §13.7 7i).
  private refRest(
    w: RefSink,
    id: TypeDirIdent,
    tm: number,
    useCode: number,
    useWidth: number,
  ): void {
    if (!this.collecting) {
      const i = this.index.get(id.name);
      if (i === undefined)
        throw new Error("BUG: a type reference the directory did not collect: " + id.name);
      w.u16(i);
      w.u32(tm >>> 0);
      return;
    }
    let u = this.uses.get(id.name);
    if (u === undefined) {
      u = { ident: id, pairs: new Map() };
      this.uses.set(id.name, u);
    } else if (!sameIdent(u.ident, id) && this.err === null) {
      // One file records one identity per name (layout-classes.md §13.8 item 2): a statement that
      // adds a use of a registered type while the file holds an unavailable one of that name fails.
      this.err = engineError(
        "collation_version_mismatch",
        `type ${JSON.stringify(id.name)} is not available: the database records another component, version or layout for it`,
      );
    }
    const uw = dirWidth(useCode, useWidth);
    if (tm >= 0 && (useCode !== id.classCode || uw !== id.width)) {
      const p: TypeDirPair = { typmod: tm, classCode: useCode, width: uw };
      const prev = u.pairs.get(tm);
      if (
        prev !== undefined &&
        (prev.classCode !== p.classCode || prev.width !== p.width) &&
        this.err === null
      ) {
        this.err = engineError(
          "collation_version_mismatch",
          `type ${JSON.stringify(id.name)} is not available: the database records two classes for one type modifier`,
        );
      }
      u.pairs.set(tm, p);
    }
    w.u16(0);
    w.u32(tm >>> 0);
  }

  // typeRefRest appends the rest of the reference (after its code 26) of a scalar type t — an inline
  // preloaded type, a body-held preloaded type, or a host type — declared with typmod tm (a preloaded
  // type's parts; a host type's is its own).
  typeRefRest(w: RefSink, t: Type, tm: TypmodParts): void {
    if (t.kind === "scalar") {
      const e = preloadedOfScalar(t.scalar);
      if (e === null) throw new Error("BUG: a scalar with no preloaded type: " + t.scalar);
      this.refRest(w, preloadedDirIdent(e), e.typmodOf(tm), e.classCode, e.width);
      return;
    }
    if (t.kind !== "host") throw new Error("BUG: a type reference to a non-scalar type");
    if (t.entry?.preloaded()) {
      // A built-in with no scalar member: its declared typmod (time(p)) as its scalar's was.
      const e = t.entry;
      this.refRest(w, preloadedDirIdent(e), e.typmodOf(tm), e.classCode, e.width);
      return;
    }
    const l = t.layout;
    const id: TypeDirIdent =
      t.entry !== null
        ? entryDirIdent(t.entry)
        : {
            name: t.name,
            componentId: t.componentId,
            version: t.version,
            classCode: l.classCode,
            width: dirWidth(l.classCode, l.width),
            flags:
              l.kind |
              (l.gist ? HOST_FLAG_GIST : 0) |
              (l.decPack === true ? HOST_FLAG_DEC_PACK : 0),
          };
    this.refRest(w, id, t.typmod ?? -1, l.classCode, l.width);
  }

  // typeRef appends a scalar type's whole reference: code 26 ‖ u16 index ‖ i32 typmod.
  typeRef(w: RefSink, t: Type, tm: TypmodParts): void {
    w.u8(TYPE_REF_SCALAR);
    this.typeRefRest(w, t, tm);
  }

  // sigRef appends a persisted function signature's type: a reference with no typmod.
  sigRef(w: RefSink, t: HostSig): void {
    w.u8(TYPE_REF_SCALAR);
    if (typeof t !== "string") {
      this.refRest(w, entryDirIdent(t), -1, t.classCode, t.width);
      return;
    }
    const e = preloadedOfScalar(t);
    if (e === null) throw new Error("BUG: a signature scalar with no preloaded type: " + t);
    this.refRest(w, preloadedDirIdent(e), -1, e.classCode, e.width);
  }

  // build is the writer of the directory the collector met, and the directory's entries in key
  // order. A recorded identity conflict is XX002; a directory past 65535 types is 0A000.
  build(): { dir: TypeDirWriter; entries: TypeDirEntry[] } {
    if (this.err !== null) throw this.err;
    const names = [...this.uses.keys()].sort(compareNames);
    if (names.length > 0xffff)
      throw engineError(
        "feature_not_supported",
        "a database may reference at most 65535 scalar types",
      );
    const entries = names.map((n) => {
      const u = this.uses.get(n)!;
      const pairs = [...u.pairs.values()].sort((a, b) => a.typmod - b.typmod);
      return { key: dirKey(n), body: typeDirEntryBody(u.ident, pairs) };
    });
    return { dir: TypeDirWriter.of(names), entries };
  }
}

// typeDirEntryBody is a directory entry's body (format.md *Type directory entry*): u16 component_len ‖
// component_id ‖ u32 version ‖ u8 class ‖ u8 n (bytes only) ‖ u8 flags ‖ (bit 5) u16 pair_count ‖ per
// pair i32 typmod ‖ u8 class ‖ u8 n (bytes only).
function typeDirEntryBody(id: TypeDirIdent, pairs: readonly TypeDirPair[]): Uint8Array {
  const comp = UTF8.encode(id.componentId);
  const out: number[] = [(comp.length >>> 8) & 0xff, comp.length & 0xff, ...comp];
  const u32 = (v: number): void => {
    out.push((v >>> 24) & 0xff, (v >>> 16) & 0xff, (v >>> 8) & 0xff, v & 0xff);
  };
  const cls = (code: number, width: number): void => {
    out.push(code);
    if (isBytesClass(code)) out.push(width);
  };
  u32(id.version);
  cls(id.classCode, id.width);
  out.push(id.flags | (pairs.length > 0 ? TYPE_DIR_FLAG_PAIRS : 0));
  if (pairs.length > 0) {
    out.push((pairs.length >>> 8) & 0xff, pairs.length & 0xff);
    for (const p of pairs) {
      u32(p.typmod >>> 0);
      cls(p.classCode, p.width);
    }
  }
  return Uint8Array.from(out);
}

// typeDirEntriesEqual reports two entry lists with the same keys and bodies.
export function typeDirEntriesEqual(
  a: readonly TypeDirEntry[],
  b: readonly TypeDirEntry[],
): boolean {
  if (a.length !== b.length) return false;
  const eq = (x: Uint8Array, y: Uint8Array): boolean =>
    x.length === y.length && x.every((v, i) => v === y[i]);
  for (let i = 0; i < a.length; i++) {
    if (!eq(a[i]!.key, b[i]!.key) || !eq(a[i]!.body, b[i]!.body)) return false;
  }
  return true;
}

// ---- loading --------------------------------------------------------------------------------------

type Cursor = { pos: number };

function corrupt(msg: string): EngineError {
  return engineError("data_corrupted", msg);
}

function rdU8(buf: Uint8Array, cur: Cursor): number {
  if (cur.pos + 1 > buf.length) throw corrupt("unexpected end of page data");
  return buf[cur.pos++]!;
}

function rdU16(buf: Uint8Array, cur: Cursor): number {
  if (cur.pos + 2 > buf.length) throw corrupt("unexpected end of page data");
  const v = (buf[cur.pos]! << 8) | buf[cur.pos + 1]!;
  cur.pos += 2;
  return v;
}

function rdU32(buf: Uint8Array, cur: Cursor): number {
  if (cur.pos + 4 > buf.length) throw corrupt("unexpected end of page data");
  const p = cur.pos;
  const v = ((buf[p]! << 24) | (buf[p + 1]! << 16) | (buf[p + 2]! << 8) | buf[p + 3]!) >>> 0;
  cur.pos += 4;
  return v;
}

function rdString(buf: Uint8Array, cur: Cursor): string {
  const n = rdU16(buf, cur);
  if (cur.pos + n > buf.length) throw corrupt("unexpected end of page data");
  const b = buf.subarray(cur.pos, cur.pos + n);
  cur.pos += n;
  try {
    return UTF8_STRICT.decode(b);
  } catch {
    throw corrupt("non-UTF-8 name");
  }
}

// TypeDirSlot is one loaded directory entry, resolved against the handle's registry.
type TypeDirSlot = TypeDirIdent & {
  pairs: TypeDirPair[];
  // The resolved type: the preloaded entry, the registered entry, or an unavailable placeholder.
  entry: HostTypeEntry;
  preloaded: boolean;
  // The registered entry the identity and pairs matched, still subject to the checks the references
  // decide (finish); null otherwise.
  registered: HostTypeEntry | null;
  // The typmods the file's references use with the type, and its host references, bound to entry once
  // the directory is final.
  typmods: Set<number>;
  refs: (Type & { kind: "host" })[];
  // Set by the first reference read through the slot; an entry no reference uses is XX001.
  used: boolean;
};

// decimalPacking is numeric(p,s)'s typmod packing (the preloaded decimal's), which a decimal_io host
// type's typmod uses.
function decimalPacking(): PreloadedTypmod {
  return preloadedOfScalar("decimal")!.typmodPacking!;
}

// PRELOADED_BY_NAME is every preloaded type by its name (its scalars.toml id).
let preloadedByName: Map<string, HostTypeEntry> | null = null;
function preloadedNamed(name: string): HostTypeEntry | null {
  if (preloadedByName === null) {
    preloadedByName = new Map();
    for (const s of ALL_SCALAR_TYPES) {
      const e = preloadedOfScalar(s);
      if (e !== null) preloadedByName.set(e.name, e);
    }
    // The built-ins with no scalar member (uuid, bytea: builtin-registration.md §3.6 item 5).
    for (const e of scalarlessBuiltins()) preloadedByName.set(e.name, e);
  }
  return preloadedByName.get(name) ?? null;
}

// readDirClass reads u8 class ‖ u8 n (bytes only); a class code no class has, or bytes(0), is XX001.
function readDirClass(buf: Uint8Array, cur: Cursor): { code: number; width: number } {
  const code = rdU8(buf, cur);
  if (!HOST_CLASS_OF_CODE.has(code))
    throw corrupt("a type directory entry names an unknown layout class");
  let width = 0;
  if (isBytesClass(code)) {
    width = rdU8(buf, cur);
    if (width === 0) throw corrupt("a type directory entry names bytes(0)");
  }
  return { code, width };
}

function isIntegerCode(code: number): boolean {
  const c = HOST_CLASS_OF_CODE.get(code);
  return c === "int16" || c === "int32" || c === "int64";
}

// sameLane reports whether two classes hold one value form: both integer classes, or both bytes
// classes (bytes(n), varbytes) — the classes a class rule may name (layout-classes.md §13.7 7i item 2).
function sameLane(a: number, b: number): boolean {
  if (isIntegerCode(a)) return isIntegerCode(b);
  const ca = HOST_CLASS_OF_CODE.get(a);
  const cb = HOST_CLASS_OF_CODE.get(b);
  return (ca === "bytes" || ca === "varbytes") && (cb === "bytes" || cb === "varbytes");
}

// layoutOf is the HostLayout of a recorded class and flags.
function layoutOf(classCode: number, width: number, flags: number): HostLayout {
  return {
    classCode,
    width,
    gist: (flags & HOST_FLAG_GIST) !== 0,
    kind: flags & HOST_KIND_MASK,
    decPack: (flags & HOST_FLAG_DEC_PACK) !== 0,
  };
}

// decodeTypeDirEntry decodes one directory entry's body, validating it as format.md *Type directory
// entry* says.
export function decodeTypeDirEntry(
  name: string,
  body: Uint8Array,
): TypeDirIdent & { pairs: TypeDirPair[] } {
  const bad = (msg: string): EngineError => corrupt("type directory entry " + name + ": " + msg);
  const cur: Cursor = { pos: 0 };
  const componentId = rdString(body, cur);
  const version = rdU32(body, cur);
  const { code, width } = readDirClass(body, cur);
  const flags = rdU8(body, cur);
  if (!isHostTypeName(name)) throw bad("not a type name");
  if (componentId !== "" && (builtinTypeName(name) || !HOST_CLASS_CODE_OK.has(code)))
    throw bad("a host type with a built-in name or a class a host may not claim");
  const kind = flags & HOST_KIND_MASK;
  const cls = HOST_CLASS_OF_CODE.get(code);
  if (
    !hostKindOK(kind, code) ||
    ((flags & HOST_FLAG_GIST) !== 0 && !hostGistClass(cls)) ||
    // Bit 7 (v89): a decimal-class host type naming decimal_io (builtin-registration.md §7 step 7f).
    ((flags & HOST_FLAG_DEC_PACK) !== 0 && (componentId === "" || cls !== "decimal"))
  )
    throw bad("invalid flags");
  const pairs: TypeDirPair[] = [];
  if ((flags & TYPE_DIR_FLAG_PAIRS) !== 0) {
    if (kind !== HOST_KIND_CLASS || (flags & HOST_FLAG_GIST) !== 0)
      throw bad("class-rule pairs on a type that takes no class rule");
    const n = rdU16(body, cur);
    if (n === 0) throw bad("an empty class-rule pair list");
    for (let i = 0; i < n; i++) {
      const tm = rdU32(body, cur) | 0;
      const p = readDirClass(body, cur);
      if (tm < 0 || (i > 0 && tm <= pairs[i - 1]!.typmod))
        throw bad("class-rule pairs out of order");
      if (
        (p.code === code && p.width === width) ||
        !sameLane(code, p.code) ||
        !HOST_CLASS_CODE_OK.has(p.code)
      )
        throw bad("a class-rule pair outside the type's value form");
      pairs.push({ typmod: tm, classCode: p.code, width: p.width });
    }
  }
  if (cur.pos !== body.length) throw bad("trailing bytes");
  return {
    name,
    componentId,
    version,
    classCode: code,
    width,
    flags: flags & ~TYPE_DIR_FLAG_PAIRS,
    pairs,
  };
}

// TypeDirLoad is a file's directory as the loader resolves it (format.md *Type directory entry*,
// "Resolution"; layout-classes.md §13.8 item 7).
export class TypeDirLoad {
  private readonly slots: TypeDirSlot[] = [];
  private readonly reg: HostFunctions | null;

  private constructor(reg: HostFunctions | null) {
    this.reg = reg;
  }

  // load decodes the directory entries (in key order, each with the name its key carries) and
  // resolves each against reg once. The checks its references decide wait for finish.
  static load(
    entries: readonly { name: string; body: Uint8Array }[],
    reg: HostFunctions | null,
  ): TypeDirLoad {
    const ld = new TypeDirLoad(reg);
    for (const e of entries) ld.slots.push(ld.resolve(decodeTypeDirEntry(e.name, e.body)));
    return ld;
  }

  // resolve binds a decoded entry to the preloaded type of its name, a registered type, or a
  // placeholder.
  private resolve(d: TypeDirIdent & { pairs: TypeDirPair[] }): TypeDirSlot {
    const s: TypeDirSlot = {
      ...d,
      entry: null as unknown as HostTypeEntry,
      preloaded: false,
      registered: null,
      typmods: new Set(),
      refs: [],
      used: false,
    };
    const dl = layoutOf(s.classCode, s.width, s.flags);
    if (s.componentId === "") {
      const e = preloadedNamed(s.name);
      if (e !== null && sameIdent(s, preloadedDirIdent(e)) && s.pairs.length === 0) {
        s.entry = e;
        s.preloaded = true;
        return s;
      }
      let reason = "it is not a type of this version of jed";
      if (e !== null && s.version !== PRELOADED_TYPE_VERSION) {
        reason = `the database was written with version ${s.version}, but version ${PRELOADED_TYPE_VERSION} is preloaded`;
      } else if (e !== null) {
        reason = `the database was written with layout ${hostLayoutName(dl)}, but layout ${hostLayoutName(layoutOf(e.classCode, e.width, e.dirFlags & HOST_KIND_MASK))} is preloaded`;
      }
      if (!HOST_CLASS_CODE_OK.has(s.classCode)) {
        // A placeholder holds a value form a host may claim (format.md *Load*); from format 83 a
        // host may claim every class, so no entry reaches here.
        throw engineError(
          "collation_version_mismatch",
          `type ${JSON.stringify(s.name)} is not available: ${reason}`,
        );
      }
      s.entry = this.placeholder(s, reason);
      return s;
    }
    const e = this.reg?.hostType(s.name) ?? null;
    if (e === null) {
      s.entry = this.placeholder(s, "it is not registered");
    } else if (e.componentId !== s.componentId || e.version !== s.version) {
      s.entry = this.placeholder(
        s,
        `the database was written with component ${JSON.stringify(s.componentId)} version ${s.version}, but component ${JSON.stringify(e.componentId)} version ${e.version} is registered`,
      );
    } else if (!sameIdent(entryDirIdent(e), s)) {
      s.entry = this.placeholder(
        s,
        `the database was written with layout ${hostLayoutName(dl)}, but layout ${hostLayoutName(e.layout())} is registered`,
      );
    } else {
      for (const p of s.pairs) {
        const r = useMismatch(e, p.typmod, p.classCode, p.width);
        if (r !== "") {
          s.entry = this.placeholder(s, r);
          return s;
        }
      }
      s.entry = e;
      s.registered = e;
    }
    return s;
  }

  // placeholder is the unavailable entry of a slot's identity, shared through the registry's cache.
  private placeholder(s: TypeDirSlot, reason: string): HostTypeEntry {
    const mk = (): HostTypeEntry =>
      placeholderEntry(
        s.name,
        s.componentId,
        s.version,
        reason,
        layoutOf(s.classCode, s.width, s.flags),
      );
    if (this.reg === null) return mk();
    const key = `${s.name}\0${s.componentId}\0${s.version}\0${s.classCode}\0${s.width}\0${s.flags}\0${reason}`;
    return this.reg.sharedPlaceholder(key, mk);
  }

  // readSlot reads a reference's u16 index ‖ i32 typmod (its code already read).
  private readSlot(buf: Uint8Array, cur: Cursor): { s: TypeDirSlot; tm: number } {
    const i = rdU16(buf, cur);
    const tm = rdU32(buf, cur) | 0;
    if (i >= this.slots.length) throw corrupt("a type reference past the type directory");
    if (tm < -1) throw corrupt("a negative type modifier");
    const s = this.slots[i]!;
    s.used = true;
    return { s, tm };
  }

  // readType reads a scalar reference (its code 26 already read) as the type and typmod a column,
  // field, array element or domain base declares.
  readType(buf: Uint8Array, cur: Cursor, allowTypmod = true): { type: Type; tm: TypmodParts } {
    const { s, tm } = this.readSlot(buf, cur);
    if (!allowTypmod && tm !== -1) throw corrupt("unexpected GiST expression type modifier");
    if (s.preloaded) {
      const e = s.entry;
      let parts = NO_TYPMOD_PARTS;
      if (tm !== -1) {
        const u = e.typmodPacking?.unpack(tm) ?? null;
        if (u === null) throw corrupt("invalid type modifier for type " + e.name);
        parts = u;
      }
      return { type: hostT(e), tm: parts };
    }
    // A use of a decimal_io type records numeric(p,s)'s packing, which decides its slot (v89).
    if (tm >= 0 && (s.flags & HOST_FLAG_DEC_PACK) !== 0 && decimalPacking().unpack(tm) === null)
      throw corrupt("invalid type modifier for type " + s.name);
    let code = s.classCode;
    let width = s.width;
    if (tm >= 0) {
      s.typmods.add(tm);
      for (const p of s.pairs) {
        if (p.typmod === tm) {
          code = p.classCode;
          width = p.width;
        }
      }
    }
    const ref: Type & { kind: "host" } = {
      kind: "host",
      name: s.name,
      componentId: s.componentId,
      version: s.version,
      layout: layoutOf(code, width, s.flags),
      entry: null,
      ...(tm >= 0 ? { typmod: tm } : {}),
    };
    s.refs.push(ref);
    return { type: ref, tm: NO_TYPMOD_PARTS };
  }

  // readRangeElement reads a range's element reference (its code 26 already read): a preloaded,
  // inline type with no typmod (the caller checks it is a range subtype).
  readRangeElement(buf: Uint8Array, cur: Cursor): Type {
    const { s, tm } = this.readSlot(buf, cur);
    if (!s.preloaded) {
      // A range over an unavailable type cannot be represented (format.md *Load*).
      if (s.componentId === "" && s.entry.unavailable !== "") throw s.entry.unavailableErr();
      throw corrupt("a range element that is not a range subtype");
    }
    // The element is the range's element type, named by its entry (a scalar or a scalarless
    // built-in, builtin-registration.md §7 step 6c item 5).
    const elem = rangeElemNamed(s.entry.name);
    if (tm !== -1 || (elem === undefined && !s.entry.scalarMember()))
      throw corrupt("a range element with a type modifier or of no range subtype");
    if (elem === undefined) throw corrupt("type code is not a valid range element subtype");
    return rangeElemType(elem);
  }

  // readSig reads a persisted function signature's type reference (code 26 included): no typmod. A
  // host type decodes to a detached entry. A dependency selects an overload by name
  // and verifies the stored type identity separately.
  readSig(buf: Uint8Array, cur: Cursor): HostSig {
    if (rdU8(buf, cur) !== TYPE_REF_SCALAR) throw corrupt("invalid host-dep type reference");
    const { s, tm } = this.readSlot(buf, cur);
    if (tm !== -1) throw corrupt("a type modifier in a function signature");
    // A scalarless built-in (uuid, bytea, json) is its entry (builtin-registration.md §3.6 item 5).
    if (s.preloaded) return s.entry.scalar ?? s.entry;
    return placeholderEntry(
      s.name,
      s.componentId,
      s.version,
      "a persisted signature",
      layoutOf(s.classCode, s.width, s.flags),
    );
  }

  // finish completes resolution once every reference is read: a registered type whose references use
  // a typmod it takes none of, or a typmod its rule maps to another class than the entry's, is
  // unavailable; an entry or a pair no reference uses is XX001. Then every host reference is bound to
  // its slot's entry.
  finish(): void {
    for (const s of this.slots) {
      if (!s.used) throw corrupt("type directory entry " + s.name + ": no reference uses it");
      for (const p of s.pairs) {
        if (!s.typmods.has(p.typmod))
          throw corrupt("type directory entry " + s.name + ": a class-rule pair no reference uses");
      }
      const e = s.registered;
      if (e !== null) {
        for (const t of [...s.typmods].sort((a, b) => a - b)) {
          let code = s.classCode;
          let width = s.width;
          for (const p of s.pairs) {
            if (p.typmod === t) {
              code = p.classCode;
              width = p.width;
            }
          }
          const r = useMismatch(e, t, code, width);
          if (r !== "") {
            s.entry = this.placeholder(s, r);
            break;
          }
        }
      }
      for (const ref of s.refs) ref.entry = s.entry;
    }
  }
}

// useMismatch is the reason a use of registered type e with typmod tm recorded in class code (width)
// makes the type unavailable, or "" when the registration gives that class (host-types.md §9).
function useMismatch(e: HostTypeEntry, tm: number, code: number, width: number): string {
  if (!e.hasTypmod())
    return "the database was written with a type modifier, but the registered type takes none";
  const u = e.useClass(tm);
  if (u !== null && u.classCode === code && dirWidth(u.classCode, u.width) === width) return "";
  const uc = u ?? { classCode: e.classCode, width: e.width };
  const g = e.ownGist();
  return `the database was written with layout ${hostLayoutName({ classCode: code, width, gist: g, kind: e.kind })}, but layout ${hostLayoutName({ classCode: uc.classCode, width: uc.width, gist: g, kind: e.kind })} is registered`;
}
