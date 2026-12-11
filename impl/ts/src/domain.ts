// Domains (spec/design/domain.md): erasing a domain-typed declaration to its base type, the check
// plan type (§3), and the pure catalog walks the DDL and the assignment sites share. The Engine
// methods that build and apply plans are in executor.ts (Engine.domainPlan / applyDomainPlan).

import type { TypeMod } from "./ast.ts";
import type { DomainType, DomainUse, Table } from "./catalog.ts";
import type { RExpr } from "./executor.ts";
import type { Snapshot } from "./snapshot.ts";
import { type EngineError, engineError } from "./errors.ts";
import { builtinTypeNamed } from "./host_type.ts";
import { rangeByName } from "./range.ts";
import {
  type DecimalTypmod,
  type TemporalTypmod,
  type Type,
  typeCanonicalName,
  hostTypmodOf,
  typeIsCollatable,
} from "./types.ts";

// DomainPlan is a compiled domain CHECK PLAN (spec/design/domain.md §3): what assigning a value to one
// domain use checks. "domain" is a Direct use of a domain chain: the base structure's plan first,
// then NOT NULL (any level), then the checks innermost level first, each level in name order; `name`
// is the outermost domain, the one the errors name. "elements" checks each element of a non-NULL
// array; "fields" the listed fields of a non-NULL composite, in field order.
export type DomainPlan =
  | {
      kind: "domain";
      name: string;
      notNull: boolean;
      checks: { name: string; node: RExpr }[];
      base: DomainPlan | null;
    }
  | { kind: "elements"; plan: DomainPlan }
  | { kind: "fields"; fields: { index: number; plan: DomainPlan }[] };

// ErasedDecl is a declared type name with its domain erased (domain.md §2): the base type's name and
// modifier as the ordinary type resolution reads them, the domain use, and the domain's collation.
export type ErasedDecl = {
  typeName: string;
  typeMod: TypeMod | null;
  domain: DomainUse;
  collation: string | null;
};

// typeTarget is the type name + modifier naming a resolved type with its typmods — the spelling the
// type resolution of a column, field, or cast reads back to the same type.
export function typeTarget(
  ty: Type,
  decimal: DecimalTypmod | null,
  varcharLen: number | null,
  temporal: TemporalTypmod | null,
): { typeName: string; typeMod: TypeMod | null } {
  let typeMod: TypeMod | null = null;
  if (decimal !== null && decimal.precision > 0) {
    typeMod = {
      precision: BigInt(decimal.precision),
      scale: BigInt(decimal.scale),
      intervalFields: 0,
    };
  } else if (varcharLen !== null) {
    typeMod = { precision: BigInt(varcharLen), scale: null, intervalFields: 0 };
  } else if (temporal !== null) {
    typeMod = {
      precision: temporal.precision === null ? null : BigInt(temporal.precision),
      scale: null,
      intervalFields: temporal.fields,
    };
  } else if (hostTypmodOf(ty) !== null) {
    // A host typmod is spelled back as read: typmod_in cannot be run backwards (host-types.md §2.5).
    typeMod = { precision: null, scale: null, intervalFields: 0, hostTypmod: hostTypmodOf(ty)! };
  }
  return { typeName: typeCanonicalName(ty), typeMod };
}

// isBuiltinTypeName reports whether a type name is a built-in (scalar or range) — a name that
// resolves before any user-defined type does (domain.md §1).
function isBuiltinTypeName(name: string): boolean {
  return builtinTypeNamed(name) !== undefined || rangeByName(name) !== undefined;
}

// eraseDecl erases a declared type name naming a domain, or an array of one (domain.md §2). null
// when the name is no domain. A modifier on a domain is 42601; `d[]` of a domain whose base is an
// array is 0A000, and of one whose base carries a modifier takes it as the array's element typmod
// (array.md §13).
export function eraseDecl(
  snap: Snapshot,
  typeName: string,
  typeMod: TypeMod | null,
): ErasedDecl | null {
  const element = typeName.endsWith("[]");
  const base = element ? typeName.slice(0, -2) : typeName;
  if (isBuiltinTypeName(base)) return null;
  const d = snap.domain(base);
  if (d === undefined) return null;
  if (element) {
    if (typeMod !== null) {
      throw engineError("syntax_error", `type modifier is not allowed for type "${d.name}"`);
    }
    if (d.type.kind === "array") {
      throw engineError(
        "feature_not_supported",
        `an array of domain ${d.name} is not supported (its base is an array)`,
      );
    }
    const et = typeTarget(d.type, d.decimal, d.varcharLen, d.temporal);
    return {
      typeName: et.typeName + "[]",
      typeMod: et.typeMod,
      domain: { name: d.name, element: true },
      collation: d.collation,
    };
  }
  if (typeMod !== null) {
    throw engineError("syntax_error", `type modifier is not allowed for type "${d.name}"`);
  }
  const t = typeTarget(d.type, d.decimal, d.varcharLen, d.temporal);
  return {
    typeName: t.typeName,
    typeMod: t.typeMod,
    domain: { name: d.name, element: false },
    collation: d.collation,
  };
}

// isDomainCastTarget reports whether a cast target names a domain or an array of one (domain.md §4).
export function isDomainCastTarget(snap: Snapshot, typeName: string): boolean {
  const base = typeName.endsWith("[]") ? typeName.slice(0, -2) : typeName;
  return builtinTypeNamed(base) === undefined && snap.domain(base) !== undefined;
}

// domainReaches reports whether the domain `name` is `target` or has `target` in its chain of domain
// bases.
export function domainReaches(snap: Snapshot, name: string, target: string): boolean {
  let cur = name;
  for (let i = 0; i <= snap.domains.size; i++) {
    if (cur === target) return true;
    const b = snap.domain(cur)?.baseDomain ?? null;
    if (b === null || b.element) return false;
    cur = b.name;
  }
  return false;
}

const MAX_DEPTH = 32;

// declContainsDomain reports whether the declaration (ty, du) holds the domain `target` anywhere
// INSIDE a container — an array element use, a composite field (at any depth), or a domain whose base
// does (domain.md §5): the uses an ALTER DOMAIN scan cannot reach.
export function declContainsDomain(
  snap: Snapshot,
  ty: Type,
  du: DomainUse | null | undefined,
  target: string,
  depth: number,
): boolean {
  if (depth > MAX_DEPTH) return false;
  if (du != null) {
    if (du.element) {
      return (
        domainReaches(snap, du.name, target) || domainContains(snap, du.name, target, depth + 1)
      );
    }
    return domainContains(snap, du.name, target, depth + 1);
  }
  if (ty.kind === "composite") {
    const ct = snap.types.get(ty.name);
    if (ct === undefined) return false;
    return ct.fields.some(
      (f) =>
        (f.domain != null && domainReaches(snap, f.domain.name, target)) ||
        declContainsDomain(snap, f.type, f.domain, target, depth + 1),
    );
  }
  if (ty.kind === "array") return declContainsDomain(snap, ty.elem, null, target, depth + 1);
  return false;
}

function domainContains(snap: Snapshot, name: string, target: string, depth: number): boolean {
  const d = snap.domain(name);
  if (d === undefined) return false;
  const b = d.baseDomain;
  if (b !== null && !b.element) return domainContains(snap, b.name, target, depth + 1);
  return declContainsDomain(snap, d.type, b, target, depth + 1);
}

// typeHasComposite reports whether a type has a composite anywhere in it (directly or as an array
// element) — the only non-domain declarations that can hold a domain.
export function typeHasComposite(ty: Type): boolean {
  if (ty.kind === "composite") return true;
  if (ty.kind === "array") return typeHasComposite(ty.elem);
  return false;
}

// domainValueTable is the one-column relation a domain check resolves against: the checked value,
// named `value`, of the domain's erased base type (domain.md §1). The label is not a writable name, so
// `d.value` finds no relation (42P01).
export function domainValueTable(d: DomainType, defaultCollation: string | null): Table {
  let collation: string | null;
  if (d.collation === "C") collation = null;
  else if (d.collation !== null) collation = d.collation;
  else collation = typeIsCollatable(d.type) ? defaultCollation : null;
  return {
    name: "\u0000domain",
    columns: [
      {
        name: "value",
        type: d.type,
        decimal: d.decimal,
        varcharLen: d.varcharLen,
        temporal: d.temporal,
        primaryKey: false,
        notNull: false,
        default: null,
        defaultExpr: null,
        identity: null,
        collation,
      },
    ],
    pk: [],
    checks: [],
    indexes: [],
    fks: [],
    exclusions: [],
  };
}

// domainNotNullError is 23502 for a NULL assigned to a NOT NULL domain.
export function domainNotNullError(domain: string): EngineError {
  return engineError(
    "not_null_violation",
    `domain ${domain} does not allow null values`,
  ).withDataType(domain);
}

// domainCheckError is 23514 for a value failing a domain check.
export function domainCheckError(domain: string, constraint: string): EngineError {
  return engineError(
    "check_violation",
    `value for domain ${domain} violates check constraint "${constraint}"`,
  )
    .withDataType(domain)
    .withConstraint(constraint);
}
