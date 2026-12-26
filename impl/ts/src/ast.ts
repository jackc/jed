// Abstract syntax for the step-1 SQL surface. Boring, explicit shapes (CLAUDE.md §10);
// the hand-written parser produces these. Variants are discriminated unions tagged
// with `kind` (the elidable-subset analogue of Go's one-field-set structs / Rust's
// enums). Integer literals carry a `bigint` so i64 is exact.

// Literal is a literal value as written in SQL. A bare integer literal is an *untyped
// constant* that adapts to its context — the target column on INSERT/UPDATE, a sibling
// operand, the compared column in a WHERE predicate — and traps 22003 if it does not
// fit; with no context it defaults to i64 (spec/design/types.md §6). A boolean literal
// is expression-only this slice (it cannot be stored).
import type { Decimal } from "./decimal.ts";
import { engineError } from "./errors.ts";
import type { PlanRequest } from "./plan_replay.ts";
import type { FkKeyedTarget } from "./executor.ts";
import type { OnCommitAction } from "./catalog.ts";
import { intervalQualifier } from "./interval.ts";
import { quoteIdentifier } from "./parser.ts";

export type Literal =
  | { kind: "null" }
  | { kind: "int"; int: bigint }
  | { kind: "bool"; value: boolean }
  // A single-quoted text literal (decoded content). Its type is always text (collation C);
  // it does not adapt to context like an integer literal does (spec/design/types.md §11).
  | { kind: "text"; text: string }
  // A decimal literal (carries the constructed value, sign folded). An untyped decimal
  // constant that adapts to context; caps are checked at resolve (grammar.md §14, decimal.md §6).
  | { kind: "decimal"; dec: Decimal };

// TypeMod keeps the arguments in SQL order. Integers include their sign, and strings are
// identifiers. Each type's reader validates the list (grammar.md §6, host-types.md §2.5).
// intervalFields is an interval qualifier's datetime_units.toml code (0 for none).
// A qualified interval has just the optional SECOND(p) precision in args.
// hostTypmod is a host type's typmod already read (host-types.md §2.5): the modifier a
// resolved type spells back as (typeTarget, a composite field, a domain's base) when typmod_in cannot
// be run backwards. Never set by the parser.
export type TypeMod = {
  args: (bigint | string)[];
  intervalFields: number;
  hostTypmod?: number;
};

// The same integer-only argument check serves built-in and registered readers.
export function integerModifiers(tm: TypeMod): readonly bigint[] {
  if (!tm.args.every((arg) => typeof arg === "bigint")) {
    throw engineError("syntax_error", "expected an integer type modifier");
  }
  return tm.args;
}

// modifierText spells the arguments for a host reader or for persisted SQL.
export function modifierText(tm: TypeMod, quoteNames: boolean): string[] {
  return tm.args.map((arg) =>
    typeof arg === "bigint" ? arg.toString() : quoteNames ? quoteIdentifier(arg) : arg,
  );
}

// renderTypeMod renders a type modifier as SQL text after its type name, in persisted-token
// spacing: `(p)`, `(p, s)`, `(11, 5, -1, 1)`, ` day to second (3)`.
export function renderTypeMod(tm: TypeMod): string {
  const args = tm.args.length === 0 ? "" : `(${modifierText(tm, true).join(", ")})`;
  const q = intervalQualifier(tm.intervalFields);
  if (q === null) return args;
  return args === "" ? ` ${q.name}` : ` ${q.name} ${args}`;
}

// UnaryOp: arithmetic negation `-x`, logical negation `NOT x`, or a prefix generic operator
// (spec/design/grammar.md §4: any operator symbol PostgreSQL lexes as Op, written as a prefix; the
// node's `symbol` holds its spelling). `~` is the integer complement (functions.md §2.1).
export type UnaryOp = "neg" | "not" | "generic";

// JsonPredicateKind: the optional kind word of an `IS JSON` predicate
// (spec/design/json-sql-functions.md §5). "value" (or absent) = any well-formed JSON; "scalar" = a
// JSON scalar (string/number/boolean/null, not an object/array); "array" = a JSON array; "object" =
// a JSON object.
export type JsonPredicateKind = "value" | "scalar" | "array" | "object";

// JsonOnBehavior: a constant `ON EMPTY` / `ON ERROR` behavior for the SQL/JSON query functions
// (spec/design/json-sql-functions.md §5.2). "null" — substitute SQL NULL; "error" — raise the
// underlying SQL/JSON error; "true"/"false"/"unknown" — only valid for JSON_EXISTS's `ON ERROR`;
// "emptyArray"/"emptyObject" — substitute an empty JSON array / object (JSON_QUERY); "default" —
// `DEFAULT expr`, whose expression is carried beside it (§5.3).
export type JsonOnBehavior =
  | "null"
  | "error"
  | "true"
  | "false"
  | "unknown"
  | "emptyArray"
  | "emptyObject"
  | "default";

// JsonBehavior: one parsed `ON EMPTY` / `ON ERROR` clause of JSON_VALUE / JSON_QUERY / a JSON_TABLE
// column — a constant behavior, or `DEFAULT expr` (kind "default", `default` the expression —
// spec/design/json-sql-functions.md §5.3).
export type JsonBehavior = { kind: JsonOnBehavior; default: Expr | null };

// JsonWrapper: JSON_QUERY's array-wrapper mode (spec/design/json-sql-functions.md §5.2). "without"
// (`WITHOUT [ARRAY] WRAPPER`, default) — the sequence must be a singleton; "unconditional"
// (`WITH [UNCONDITIONAL] [ARRAY] WRAPPER`) — always wrap the sequence in an array; "conditional"
// (`WITH CONDITIONAL [ARRAY] WRAPPER`) — wrap only when the sequence is not a single item.
export type JsonWrapper = "without" | "unconditional" | "conditional";

// BinaryOp: arithmetic (integer→promoted), comparison (integer→boolean), or logical
// (boolean→boolean, Kleene).
export type BinaryOp =
  | "add"
  | "sub"
  | "mul"
  | "div"
  | "mod"
  | "eq"
  // ne is <> (alias !=): the 3VL negation of eq, propagating NULL like eq.
  | "ne"
  | "lt"
  | "gt"
  | "le"
  | "ge"
  | "and"
  | "or"
  // concat is the `||` array concatenation operator (spec/design/array-functions.md §8):
  // array∥array (array_cat), array∥element (array_append), element∥array (array_prepend).
  | "concat"
  // contains/containedBy/overlaps are the array containment/overlap operators `@>`/`<@`/`&&`
  // (spec/design/array-functions.md §10): each `anyarray <op> anyarray → boolean`, polymorphic.
  // They are SHARED with the range boolean surface (range-functions.md §3): a range operand routes
  // to the range axis (`@>`/`<@` also gain the range/element overloads).
  | "contains"
  | "containedBy"
  | "overlaps"
  // strictlyLeft/strictlyRight/notExtendRight/notExtendLeft/adjacent are the range positional
  // and adjacency operators `<<`/`>>`/`&<`/`&>`/`-|-` (spec/design/range-functions.md §3): each
  // `range <op> range → boolean`, a definite boolean. `<<`/`>>` over integers shift
  // (functions.md §2.1); any other non-range pair is 42883 (no array overload).
  | "strictlyLeft"
  | "strictlyRight"
  | "notExtendRight"
  | "notExtendLeft"
  | "adjacent"
  // jsonGet/jsonGetText/jsonGetPath/jsonGetPathText are the jsonb accessor operators
  // `->`/`->>`/`#>`/`#>>` (spec/design/json-sql-functions.md §1, J4): `->` get field/element,
  // `->>` get as text, `#>` get at path, `#>>` get at path as text. The result type and the
  // field-vs-index split are decided at resolve from the operand types.
  | "jsonGet"
  | "jsonGetText"
  | "jsonGetPath"
  | "jsonGetPathText"
  // jsonHasKey/jsonHasAnyKey/jsonHasAllKeys are the jsonb key-existence operators `?`/`?|`/`?&`
  // (spec/design/json-sql-functions.md §1, J5): `?` a key exists, `?|` any key of a text[] exists,
  // `?&` all keys exist. `boolean` result.
  | "jsonHasKey"
  | "jsonHasAnyKey"
  | "jsonHasAllKeys"
  // jsonDeletePath is the jsonb delete-at-path operator `#-` (spec/design/json-sql-functions.md §1,
  // J6). (The `||` concat reuses "concat", and `-` delete reuses "sub" — both dispatched by operand
  // type.)
  | "jsonDeletePath"
  // jsonPathExists is the `@?` jsonpath-exists operator (`jsonb @? jsonpath` = `jsonb_path_exists`)
  // — spec/design/jsonpath.md §6. Reuses the path-exists kernel.
  | "jsonPathExists"
  // jsonPathMatch is the `@@` jsonpath-match operator (`jsonb @@ jsonpath` = `jsonb_path_match`)
  // — spec/design/jsonpath.md §6. Reuses the path-match kernel.
  | "jsonPathMatch"
  // The resolver ranks plain infix ~ against host predicates. Its syntax stays a regex node.
  | "tilde"
  // The integer bitwise `&`, `|` and `#` (spec/design/functions.md §2.1), which lex as generic
  // operators. The shifts are strictlyLeft/strictlyRight, `~` a prefix generic operator.
  | "bitAnd"
  | "bitOr"
  | "bitXor"
  // generic is a generic operator (spec/design/grammar.md §4): a symbol the grammar does not rank, at
  // the "any other operator" rung; the node's `symbol` holds its spelling. It resolves against the
  // host operators of that symbol, and is 42883 when none matches.
  | "generic";

// Expr is a general expression, shared by the SELECT list, WHERE, and UPDATE ... SET.
// The parser builds it via a precedence ladder (spec/grammar/grammar.ebnf `expr`). A
// comparison/logical/null-test node is boolean-valued; arithmetic and
// columns/integer-literals are integer-valued.
export type Expr =
  // A bare column reference; `loc` is its source character position (SrcLoc).
  | { kind: "column"; name: string; loc?: SrcLoc }
  // A qualified column reference `rel.col`, where `rel` is a relation label in the FROM clause
  // (its alias, else its table name). Resolved against exactly that one relation, never
  // ambiguous (spec/design/grammar.md §15). Bare "column" stays the unqualified form. `loc` is the
  // qualifier's source character position (SrcLoc).
  | { kind: "qualifiedColumn"; qualifier: string; name: string; loc?: SrcLoc }
  // A literal; `loc` is its source character position (the minus sign of a folded negative number).
  | { kind: "literal"; literal: Literal; loc?: SrcLoc }
  // A typed string literal `type '...'` (spec/design/grammar.md §36) — PostgreSQL's `type 'string'`,
  // equal to CAST('string' AS type) over a string-literal operand. typeName names the target scalar
  // (resolved by scalarFromName; unknown → 42704) and text is the literal's string; the string is
  // coerced to the type at resolve. The keyword names the type, so the literal carries it in any
  // expression position (`INTERVAL '1 day'`, `INTEGER '42'`).
  // `loc` is the string token's source character position; `typeLoc` the type name's — an unknown
  // type's 42704 (spec/design/error-fields.md §10.2).
  | { kind: "typedLiteral"; typeName: string; text: string; loc?: SrcLoc; typeLoc?: SrcLoc }
  // A bind parameter $N (1-based index). Like an adaptable literal it takes its type from
  // context at resolve; the host binds a value at execute (spec/design/api.md §5). `loc` is the $N
  // token's source character position.
  | { kind: "param"; index: number; loc?: SrcLoc }
  // `loc` is the CAST keyword's source character position; absent for the postfix `::` form, whose
  // location is its operand's (spec/design/error-fields.md §10.2). `castLoc` is the cast's own token
  // (the `::` or the CAST keyword), where a cast with no conversion is reported; `typeLoc` the target
  // type name's, where an unknown type's 42704 is reported.
  | {
      kind: "cast";
      inner: Expr;
      typeName: string;
      typeMod: TypeMod | null;
      loc?: SrcLoc;
      castLoc?: SrcLoc;
      typeLoc?: SrcLoc;
    }
  // EXTRACT(field FROM source) — the datetime field special form (timezones.md §9.2, grammar.md §50).
  // The field is syntactic (identifier or string literal, lowercased at parse); resolves to numeric.
  // `loc` is the EXTRACT keyword's source character position.
  | { kind: "extract"; field: string; source: Expr; loc?: SrcLoc }
  // expr COLLATE "name" — the postfix collation operator (spec/design/collation.md §1). Sets an
  // EXPLICIT collation on a text expression for the surrounding comparison / ORDER BY; binds at the
  // postfix/typecast level (tighter than || and the comparisons — PG precedence). `collation` is a
  // quoted identifier (case-sensitive, e.g. "C", "en-US"). A non-text inner is 42804, an unloaded
  // name 42704, two different explicit collations in one comparison 42P21.
  // `loc` is the COLLATE keyword's source character position — where an explicit collation's
  // derivation is located (spec/design/error-fields.md §10.2).
  | { kind: "collate"; inner: Expr; collation: string; loc?: SrcLoc }
  // An operator node's `loc` is the operator token's source character position — the NOT of NOT IN /
  // NOT BETWEEN / NOT LIKE, the IS of IS DISTINCT FROM (spec/design/error-fields.md §10.2).
  // `symbol` is set only for op "generic" (the operator's spelling).
  | { kind: "unary"; op: UnaryOp; operand: Expr; loc?: SrcLoc; symbol?: string }
  | { kind: "binary"; op: BinaryOp; lhs: Expr; rhs: Expr; loc?: SrcLoc; symbol?: string }
  | { kind: "isNull"; operand: Expr; negated: boolean }
  // `operand IS [NOT] TRUE | FALSE | UNKNOWN` — a boolean test (spec/design/grammar.md §66): never
  // NULL, over a boolean operand (another type is 42804).
  | { kind: "isBool"; operand: Expr; test: BoolTest; negated: boolean }
  // `operand IS [NOT] JSON [VALUE|SCALAR|ARRAY|OBJECT] [(WITH|WITHOUT) UNIQUE [KEYS]]` — the SQL/JSON
  // well-formedness predicate (spec/design/json-sql-functions.md §5): is `operand` (a character
  // string / json / jsonb) well-formed JSON of the optional `kind`, with optionally unique object
  // keys. A non-string/json operand → 42804; a NULL operand → NULL; never raises. `kind` defaults to
  // "value" (any well-formed JSON); `uniqueKeys` carries `WITH UNIQUE KEYS` (recursive dup-key check).
  | {
      kind: "isJson";
      operand: Expr;
      negated: boolean;
      jsonKind: JsonPredicateKind;
      uniqueKeys: boolean;
    }
  // `JSON(expr [(WITH|WITHOUT) UNIQUE [KEYS]])` — the SQL/JSON `JSON()` constructor
  // (spec/design/json-sql-functions.md §5): parse a character string to a `json` value (verbatim).
  // Malformed → 22P02; `WITH UNIQUE KEYS` on a duplicate object key → 22030. STRICT.
  | { kind: "jsonCtor"; operand: Expr; uniqueKeys: boolean; loc?: SrcLoc }
  // `JSON_EXISTS(ctx, path [behavior ON ERROR])` — the SQL/JSON existence predicate
  // (json-sql-functions.md §5, S2). The path is evaluated over the context item; a non-empty
  // sequence → true. The default `ON ERROR` behavior is `FALSE`. `passing` binds the path's `$name`
  // variables (as do JSON_VALUE's and JSON_QUERY's).
  | {
      kind: "jsonExists";
      ctx: Expr;
      path: Expr;
      passing: JsonPassing[];
      onError: JsonOnBehavior | null;
      // The keyword's source character position.
      loc?: SrcLoc;
    }
  // `JSON_VALUE(ctx, path [RETURNING type] [ON EMPTY] [ON ERROR])` — extract a single SCALAR item,
  // coerced to the RETURNING type (default `text`). Empty → ON EMPTY (default NULL); a non-scalar /
  // >1 item / coercion failure → ON ERROR (default NULL). (json-sql-functions.md §5.)
  | {
      kind: "jsonValue";
      ctx: Expr;
      path: Expr;
      passing: JsonPassing[];
      returning: string | null;
      onEmpty: JsonBehavior | null;
      onError: JsonBehavior | null;
      // The keyword's source character position.
      loc?: SrcLoc;
    }
  // `JSON_QUERY(ctx, path [RETURNING type] [wrapper] [quotes] [ON EMPTY] [ON ERROR])` — extract a
  // JSON value (default `jsonb`). `wrapper` controls array-wrapping; `keepQuotes` controls scalar-
  // string de-quoting (`KEEP QUOTES` true default / `OMIT QUOTES` false). (json-sql-functions.md §5.)
  | {
      kind: "jsonQuery";
      ctx: Expr;
      path: Expr;
      passing: JsonPassing[];
      returning: string | null;
      wrapper: JsonWrapper;
      keepQuotes: boolean;
      onEmpty: JsonBehavior | null;
      onError: JsonBehavior | null;
      // The keyword's source character position.
      loc?: SrcLoc;
    }
  // `lhs IS [NOT] DISTINCT FROM rhs` — NULL-safe equality. `negated` carries the NOT
  // keyword: true is `IS NOT DISTINCT FROM` (NULL-safe `=`), false is `IS DISTINCT FROM`
  // (its negation). Always boolean-valued, never unknown (spec/design/functions.md §3).
  | { kind: "isDistinct"; lhs: Expr; rhs: Expr; negated: boolean; loc?: SrcLoc }
  // `lhs IN (list)` / `lhs NOT IN (list)` — membership over a non-empty value list
  // (spec/design/grammar.md §20). Desugared at resolve into the OR-chain PostgreSQL defines it
  // as (`x IN (a,b)` is `x = a OR x = b`; NOT IN is its negation), inheriting the three-valued
  // NULL semantics and per-element operand typing from `=`/OR/NOT. The parser guarantees `list`
  // is non-empty (`IN ()` is 42601).
  | { kind: "in"; lhs: Expr; list: Expr[]; negated: boolean; loc?: SrcLoc }
  // `lhs BETWEEN lo AND hi` / `lhs NOT BETWEEN lo AND hi` — a range test
  // (spec/design/grammar.md §21). Desugared at resolve into `lhs >= lo AND lhs <= hi` (NOT
  // BETWEEN negates), inheriting the three-valued NULL semantics from the comparisons and the
  // Kleene AND. The bounds parse at the additive level so the structural `AND` is not the
  // logical connective.
  | { kind: "between"; lhs: Expr; lo: Expr; hi: Expr; negated: boolean; loc?: SrcLoc }
  // `lhs LIKE rhs` / `lhs NOT LIKE rhs` — text pattern match (spec/design/grammar.md §22). `%`
  // matches any run of characters, `_` one code point, with the default `\` escape. Both
  // operands must be text; NULL propagates. A genuine operator (not desugared) with a
  // hand-written matcher. `negated` carries the NOT keyword; `insensitive` carries ILIKE
  // (case-insensitive matching, both sides simple-lowercased under the casing regime — collation.md §16).
  | { kind: "like"; lhs: Expr; rhs: Expr; negated: boolean; insensitive: boolean; loc?: SrcLoc }
  // `lhs ~ rhs` / `~*` / `!~` / `!~*` — regular-expression match (grammar.md §22b, regex.md). jed's
  // own RE2-able flavor (not PostgreSQL-compatible), matched by a hand-written linear-time Pike VM.
  // UNANCHORED (matches a substring). Both operands must be text; NULL propagates. `negated` carries
  // `!~`/`!~*`; `insensitive` carries `~*`/`!~*` (both sides simple-lowercased like ILIKE).
  // `similar` marks SIMILAR TO (grammar.md §22c): rhs is the desugared similar_to_escape(p [, e])
  // call, and the pattern compiles in the dot-all mode (regex.md §8f).
  | {
      kind: "regex";
      lhs: Expr;
      rhs: Expr;
      negated: boolean;
      insensitive: boolean;
      similar: boolean;
      loc?: SrcLoc;
    }
  // A CASE expression (spec/design/grammar.md §23). Searched form: `operand` is null and each
  // `whens` condition must be boolean. Simple form: `operand` is non-null and each branch matches
  // when `operand = cond`. `whens` has ≥1 entry; `els` is the ELSE result, or null for an implicit
  // `ELSE NULL`. Lazily evaluated: the first TRUE branch wins; result-arm types unify.
  | {
      kind: "case";
      operand: Expr | null;
      // Each WHEN's `loc` is its WHEN keyword's source character position — a simple CASE's
      // comparison is reported there (spec/design/error-fields.md §10.2).
      whens: { cond: Expr; result: Expr; loc?: SrcLoc }[];
      els: Expr | null;
      // The CASE keyword's source character position.
      loc?: SrcLoc;
    }
  // COALESCE(a, b, …) — the first non-NULL argument, lazily evaluated left to right like CASE
  // (spec/design/grammar.md §51). `args` has ≥1 entries (an empty list is 42601 at parse);
  // argument types unify exactly like CASE result arms.
  | { kind: "coalesce"; args: Expr[]; loc?: SrcLoc }
  // GREATEST(a, b, …) / LEAST(a, b, …) — the variadic max/min (spec/design/grammar.md §52). NULL
  // arguments are ignored; the result is NULL only when every argument is NULL. Unlike COALESCE it
  // is EAGER — every argument is evaluated. `greatest` selects max (true) vs min (false). `args`
  // has ≥1 entries (empty is 42601 at parse); argument types unify exactly like CASE result arms.
  | { kind: "greatestLeast"; args: Expr[]; greatest: boolean; loc?: SrcLoc }
  // NULLIF(a, b) — NULL when a = b, else a (spec/design/grammar.md §58). `args` is exactly [a, b]
  // (any other count is 42601 at parse). EAGER — both arguments are evaluated.
  | { kind: "nullIf"; args: Expr[]; loc?: SrcLoc }
  // A function call — the shared aggregate/scalar call syntax (grammar.md §17). `name` is the
  // (folded or quoted) name, resolved byte-exactly: an aggregate (COUNT/SUM/MIN/MAX/AVG), a
  // scalar function (abs/round, kind = "function", spec/design/functions.md §9), or 42883. `star`
  // is the COUNT(*) row-count form (then `args` is empty); otherwise `args` is the comma-separated
  // argument list — aggregates and abs take one, round one or two. `distinct` carries a leading
  // DISTINCT inside the parens (COUNT(DISTINCT x), aggregates.md §5). An aggregate in WHERE/ON or
  // nested in another aggregate is 42803 (spec/design/aggregates.md); a scalar function is legal
  // anywhere an expression is. `argNames`
  // carries PostgreSQL named notation (name => value, grammar.md §17): empty ⇒ every argument
  // positional (the common case); otherwise it is parallel to `args`, with a string for a named
  // slot and null for a positional one. The parser rejects a positional arg after a named one.
  // `variadic` is true when the final argument was prefixed with the VARIADIC keyword
  // (num_nulls(VARIADIC arr), array-functions.md §12): the array is passed directly to a variadic
  // parameter rather than spreading individual arguments. false for every ordinary call.
  | {
      kind: "funcCall";
      name: string;
      args: Expr[];
      argNames: (string | null)[];
      star: boolean;
      // true when the argument was prefixed with DISTINCT (COUNT(DISTINCT x) — aggregates.md §5):
      // the aggregate folds only the distinct non-NULL argument values. Only an aggregate accepts
      // it — DISTINCT on a scalar function is 42809, on a window function 0A000, and
      // f(DISTINCT *) / f(DISTINCT) is a 42601 syntax error.
      distinct: boolean;
      // The FILTER (WHERE cond) condition when present (SUM(x) FILTER (WHERE y > 0) —
      // aggregates.md §11): the aggregate folds only the input rows for which cond is TRUE.
      // null/undefined for a plain call. Only an aggregate accepts it — FILTER on a scalar function
      // is 42809, on a window function 0A000; an aggregate inside cond is 42803, a non-boolean 42804.
      filter?: Expr | null;
      variadic: boolean;
      // Set when the call carries a trailing `OVER (...)` window clause (a WINDOW-function call —
      // spec/design/window.md). null/undefined for an ordinary scalar/aggregate/SRF call. A
      // window-only function (row_number/…) with no `over` is 42809; an aggregate with `over` set
      // is a window aggregate (S3).
      over?: WindowDef | null;
      // Set (to the window name) when the call is `f(...) OVER name` referencing a named window (the
      // WINDOW clause — spec/design/window.md §5). A desugaring pass replaces it with the named
      // definition (into `over`) before resolution; exactly one of `over`/`overName` is set on a
      // window call. null/undefined for an inline `OVER (...)` or a non-window call.
      overName?: string | null;
      // Set to the WITHIN GROUP (ORDER BY …) order keys when the call is an ordered-set aggregate
      // (mode/percentile_cont/percentile_disc — spec/design/aggregates.md §13); null/undefined for
      // an ordinary call. The parenthesized args are the per-group direct argument (the percentile
      // fraction; empty for mode); these keys are the aggregated argument, the value sorted over.
      // Column-only, like the query ORDER BY (the parser keeps the whole list so the resolver can
      // reject a second key, 42883).
      withinGroup?: OrderKey[] | null;
      // Set to the in-aggregate ORDER BY keys when the argument list ends in one (json_agg(x ORDER BY
      // y DESC) — spec/design/aggregates.md §22, grammar.md §17): the order the aggregate's input
      // rows are folded in. General-expression keys with the ordinary ASC/DESC / NULLS FIRST|LAST /
      // COLLATE suffix; a bare integer is a constant, not an ordinal (PostgreSQL). Absent for every
      // other call (the key is only written when present, so an ordinary call's shape is unchanged).
      aggOrder?: OrderKey[] | null;
      // The function name's source character position — a special form's keyword (SUBSTRING, the
      // AT of AT TIME ZONE, …) (spec/design/error-fields.md §10.2).
      loc?: SrcLoc;
    }
  // A scalar subquery `( query_expr )` in expression position (spec/design/grammar.md §26). resolve
  // plans it once against the scope chain; an uncorrelated one is then folded to a constant, a
  // correlated one is re-executed per outer row. A `$N` inside is a 0A000. `loc` is the opening
  // `(`'s source character position.
  | { kind: "scalarSubquery"; query: QueryExpr; loc?: SrcLoc }
  | { kind: "arraySubquery"; query: QueryExpr; loc?: SrcLoc }
  // `EXISTS ( query_expr )` (a leading NOT is the ordinary unary connective). grammar.md §26. `loc` is
  // the EXISTS keyword's source character position.
  | { kind: "exists"; query: QueryExpr; loc?: SrcLoc }
  // `lhs [NOT] IN ( query_expr )` (spec/design/grammar.md §26) — membership of lhs in the
  // subquery's single output column (three-valued, like a literal IN).
  | { kind: "inSubquery"; lhs: Expr; query: QueryExpr; negated: boolean; loc?: SrcLoc }
  // `lhs op ANY/SOME/ALL ( array )` — a quantified array comparison (spec/design/array-functions.md
  // §11), the array spelling of IN. `op` is a comparison (eq/lt/gt/le/ge); `all` is true for ALL,
  // false for ANY/SOME (SOME folds to ANY at parse). The three-valued fold over the array's
  // flattened elements reuses the IN-list membership semantics, generalized to all five comparison
  // operators and both quantifiers.
  | { kind: "quantified"; op: BinaryOp; all: boolean; lhs: Expr; array: Expr; loc?: SrcLoc }
  // `lhs op ANY/SOME/ALL ( query_expr )` — the SUBQUERY form of the quantified comparison
  // (spec/design/array-functions.md §11.6), the subquery spelling of IN. Parallel to inSubquery: the
  // body's single column (42601 if >1) folds through the SAME three-valued fold as `quantified`.
  // Uncorrelated folds to a constant-array quantified node; correlated re-executes per outer row.
  | {
      kind: "quantifiedSubquery";
      op: BinaryOp;
      all: boolean;
      lhs: Expr;
      query: QueryExpr;
      loc?: SrcLoc;
    }
  // A `ROW(e1, e2, …)` composite constructor (spec/design/composite.md §1). Builds a row value from
  // the field expressions; `ROW(x)` is a one-field row, `ROW()` the zero-field row. The bare
  // `(a, b)` form is the same row. `loc` is the ROW keyword's source character position (the `(` of
  // the bare form — spec/design/error-fields.md §10.2).
  | { kind: "row"; fields: Expr[]; loc?: SrcLoc }
  // An `ARRAY[e1, e2, …]` array constructor (spec/design/array.md §1). Builds a 1-D array value from
  // the element expressions, unified to a common element type at resolve; `ARRAY[]` is the empty
  // array (its element type comes from an enclosing cast/column context). `loc` is the ARRAY
  // keyword's source character position.
  | { kind: "array"; elements: Expr[]; loc?: SrcLoc }
  // Field selection `(expr).field` (spec/design/composite.md §S4) — the value of one named field of
  // a composite `base`. The parser produces this for a `.name` postfix on a parenthesized / ROW(…) /
  // cast / qualified-column base; a bare `a.b` stays qualifiedColumn and only falls back to field
  // access at resolve when `a` is no relation but a composite column (the ambiguity rule — table.column
  // first, then column.field). Field lookup is byte-exact on the folded name; an unknown field is 42703, a
  // non-composite base 42809. `index` is the field's ordinal, set only for the expansion of a
  // `(expr).*` over a record that repeats the name, where the name alone picks another field.
  | { kind: "fieldAccess"; base: Expr; field: string; index?: number }
  // Whole-row expansion `(expr).*` (spec/design/composite.md §S4) — expands a composite `base` into
  // one output column per field, in declaration order. Valid only in a SELECT/RETURNING projection
  // list (where `*` expands); in any scalar expression position it is 0A000.
  | { kind: "fieldStar"; base: Expr; pos?: number }
  // Whole-relation expansion `t.*` (spec/design/grammar.md §15) — expands the FROM relation labeled
  // `qualifier` into one output column per column, in catalog order — or, with a null qualifier, a
  // bare `*` written beside other select items (§8), which expands every FROM relation's columns
  // (a `*` that is the whole list is SelectItems "all"). Valid
  // only in a SELECT/RETURNING projection list; in a scalar position it is 42601. An unknown qualifier
  // is 42P01. Distinct from the composite `(expr).*` (fieldStar): `t.*` names a relation.
  // `pos` is the star's (or its qualifier's) token position (views.md §5) — set by the parser for a
  // written star, used only when freezing a view body's `*`; ignored by structural AST equality
  // (astDeepEqual). `loc` is that token's source character position (spec/design/error-fields.md
  // §10.2).
  | { kind: "qualifiedStar"; qualifier: string | null; pos?: number; loc?: SrcLoc }
  // Array subscript `base[..][..]` (spec/design/array.md §6) — one or more bracketed specs applied
  // to an array `base`. Each spec is an index `[i]` or a slice `[m:n]` (with optionally-omitted
  // bounds). All-index access reads a single 1-based element (the element type); if any spec is a
  // slice the access returns a sub-array (the array type), and a scalar index i then means 1:i. An
  // out-of-bounds / NULL subscript yields NULL (PG); a non-array base is 42804 at resolve. The parser
  // collects consecutive `[…]` postfixes into one node (so `a[1][2]` is one access, two specs).
  | { kind: "subscript"; base: Expr; subscripts: SubscriptSpec[] };

// SubscriptSpec is one subscript spec inside a "subscript" expr (spec/design/array.md §6): an index
// `[i]` (isSlice false, index set) or a slice `[m:n]` (isSlice true; lower/upper may be null for an
// omitted bound `[:n]`/`[m:]`/`[:]`).
export type SubscriptSpec =
  | { isSlice: false; index: Expr }
  | { isSlice: true; lower: Expr | null; upper: Expr | null };

// BoolTest is what an `IS [NOT] …` boolean test asks for (spec/design/grammar.md §66).
export type BoolTest = "true" | "false" | "unknown";

// SelectItem is one select-list expression with its optional output-name alias
// (expr AS name). The alias is an output label only — it never enters resolution
// (spec/design/grammar.md §8). When alias is null the output name is derived by the
// resolver: a bare column's canonical name, or the fixed "?column?" otherwise.
export type SelectItem = { expr: Expr; alias: string | null };

// SelectItems is either all columns (a lone `*`) or a list of projected expressions, any of which may
// be a star too. `pos` is the written
// `*` token's position (views.md §5); absent for a star the parser synthesized (an unparenthesized
// join group's `SELECT *`), which is never frozen. `loc` is the `*`'s source character position,
// where an expanded column's collation derivation is located (spec/design/error-fields.md §10.2).
// Both are ignored by structural AST equality.
export type SelectItems =
  | { kind: "all"; pos?: number; loc?: SrcLoc }
  | { kind: "list"; items: SelectItem[] };

// OrderKey is one ORDER BY sort key, in one of three modes resolved at parse time
// (spec/design/grammar.md §10): an output-column ordinal (ordinal != null), a general expression
// (expr != null), or a column reference (qualifier/column, the fast path that keeps PK-scan elision).
// Plus a sort direction and a resolved NULL placement. nullsFirst is resolved at parse time — an
// explicit NULLS FIRST|LAST, else the direction default (descending: ASC -> last, DESC -> first, the
// PostgreSQL model where NULL is the largest value) — and is applied independently of the descending
// value flip.
export type OrderKey = {
  // An output-column ordinal (`ORDER BY 1`): non-null is the 1-based position of a select-list item
  // (resolved by position, the value validated as 42P10 if out of range — grammar.md §10), and then
  // expr/qualifier/column are unused. An optional leading `-` is folded in, so a negative position
  // reaches 42P10, not a syntax error. Ordinals are parsed only in the query / set-operation ORDER BY,
  // never in WITHIN GROUP.
  ordinal: number | null;
  // A general-expression key (`ORDER BY a + 1`): non-null is the key expression, evaluated per row and
  // sorted by the computed value (grammar.md §10); ordinal/qualifier/column are then unused. The parser
  // sets this only when the key is neither a bare ordinal nor a bare (optionally COLLATE-wrapped)
  // column reference, so a column key still takes the fast path below.
  expr: Expr | null;
  // An optional relation qualifier (`ORDER BY t.a`); null is a bare column. Used only by a
  // column-reference key (ordinal and expr both null).
  qualifier: string | null;
  column: string;
  // The column-reference or ordinal key's source character position (SrcLoc).
  loc?: SrcLoc;
  // An optional explicit `COLLATE "name"` on this sort key (spec/design/collation.md §1); null means
  // the column's collation (the database default, C, until slice 1d). A non-C name orders this key by
  // that collation's UCA sort key; an unknown name is 42704, a non-text column with a COLLATE is 42804.
  collation: string | null;
  descending: boolean;
  nullsFirst: boolean;
};

// WindowOrderKey is one window ORDER BY sort key (spec/design/window.md §3/§5.1). Unlike the query
// OrderKey (column references only), a window sort key is a general expression (`ORDER BY a + b`,
// `ORDER BY sum(x)` in a grouped query) — the deferred general-expression-key follow-on. A bare
// column resolves to its row slot directly (unchanged); a compound expression is materialized into a
// synthetic window-key column before the window stage. collation / descending / nullsFirst carry the
// same meaning as OrderKey (the latter resolved at parse).
export type WindowOrderKey = {
  expr: Expr;
  // An explicit `COLLATE "name"` on this key; null means the key expression's (text) collation. A
  // COLLATE on a non-text key is 42804; an unknown name is 42704.
  collation: string | null;
  descending: boolean;
  nullsFirst: boolean;
};

// WindowDef is the body of an `OVER (...)` clause (spec/design/window.md §3). Carries an optional
// base-window name, `PARTITION BY`, `ORDER BY`, and a frame clause. Both `partition` and `order` are
// general expressions (`PARTITION BY a + b`, `ORDER BY a % 2`, `ORDER BY sum(x)` in a grouped query —
// spec/design/window.md §5.1); a bare column resolves to its row slot directly, a compound expression
// is materialized into a synthetic window-key column before the window stage.
export type WindowDef = {
  // An optional leading base-window name (`OVER (w ORDER BY …)`, `WINDOW w2 AS (w …)` — §5): the
  // definition extends the named base, inheriting its `PARTITION BY` (and its `ORDER BY` if any) and
  // supplying its own frame. A resolve-time pass (resolveWindowClause / desugarNamedWindows) merges
  // the base in and clears `base` to null, so every definition is inline (`base == null`) at the
  // window stage.
  base?: string | null;
  partition: Expr[];
  order: WindowOrderKey[];
  // An explicit frame clause (`ROWS BETWEEN … AND …`), else null for the default frame
  // (spec/design/window.md §6). S4 supports `ROWS` mode; explicit `RANGE`/`GROUPS` and `EXCLUDE`
  // are parsed but rejected `0A000` at resolve.
  frame?: WindowFrame | null;
};

// A window frame clause (spec/design/window.md §6).
export type WindowFrame = {
  mode: FrameMode;
  start: FrameBound;
  end: FrameBound;
  exclude: FrameExclusion;
};

export type FrameMode = "rows" | "range" | "groups";

// Frame exclusion (EXCLUDE … — spec/design/window.md §6): which rows to drop from the computed
// [lo, hi) frame, per current row. "noOthers" (the default / no EXCLUDE) drops nothing.
export type FrameExclusion = "noOthers" | "currentRow" | "group" | "ties";

// A frame boundary. Preceding/Following carry the offset expression (a non-negative integer
// in ROWS/GROUPS; a value offset in RANGE).
export type FrameBound =
  | { kind: "unboundedPreceding" }
  | { kind: "preceding"; offset: Expr }
  | { kind: "currentRow" }
  | { kind: "following"; offset: Expr }
  | { kind: "unboundedFollowing" };

// ColumnDef is a column definition in a CREATE TABLE. typeName is kept as written and
// resolved during analysis (the catalog owns the type lattice). notNull is an explicit
// NOT NULL constraint; a PRIMARY KEY column is implicitly NOT NULL regardless, so the
// executor ORs the two (spec/design/constraints.md).
export type ColumnDef = {
  name: string;
  typeName: string;
  // The type name's source character position — an unknown type's 42704 (spec/design/error-fields.md
  // §10.2).
  typeLoc?: SrcLoc;
  typeMod: TypeMod | null;
  primaryKey: boolean;
  notNull: boolean;
  // An optional DEFAULT <expr> — the value for this column when a row omits it (or uses the
  // DEFAULT keyword). A constant literal is pre-evaluated at CREATE TABLE; any other expression
  // is evaluated per row at INSERT (spec/design/constraints.md §2). null = no default.
  default: DefaultDef | null;
  // An optional `GENERATED { ALWAYS | BY DEFAULT } AS IDENTITY [( opts )]` constraint
  // (spec/design/sequences.md §13). Desugars like `serial` (an owned sequence + a `nextval` default
  // + NOT NULL) plus the persisted ALWAYS/BY DEFAULT distinction. null = a non-identity column.
  identity: IdentitySpec | null;
  // An optional `GENERATED ALWAYS AS ( expr ) [STORED | VIRTUAL]` clause
  // (spec/design/generated-columns.md §1): a stored or virtual generated column. The expression's
  // admission runs at execution. Absent/null = not generated.
  generated?: GeneratedDef | null;
  // An optional `COLLATE "name"` column modifier (spec/design/collation.md §1) — a quoted,
  // case-sensitive collation name. Text-only (else 42804); the name must be loaded or "C" (else
  // 42704). null = no clause ⇒ inherit the per-database default. Frozen into the column at CREATE
  // TABLE.
  collation: string | null;
};

// GeneratedDef is a column's `GENERATED ALWAYS AS ( expr ) …` clause
// (spec/design/generated-columns.md §1): the parsed expression, its re-rendered token text (the
// persisted form, as a CHECK persists), and its kind — STORED, or VIRTUAL (written, or neither
// keyword: PostgreSQL 18's default).
export type GeneratedDef = {
  expr: Expr;
  text: string;
  kind: "stored" | "virtual";
};

// Assignment is one `SET <column> = <value>` clause; value is a general expression
// evaluated against the pre-update row (so `SET a = b, b = a` swaps).
// isDefault marks the `SET column = DEFAULT` form (standalone UPDATE and ON CONFLICT DO UPDATE).
// `value` is a parser placeholder in that case and is never resolved.
// `loc` is the target name's source character position (SrcLoc).
// `field` is b of a dotted target (`SET a.b = …`), which is field b of column a: a relation name in
// a's place is therefore an unknown column (42703), as in PostgreSQL. On a column that exists it is
// 42804, or 0A000 when the column is composite.
export type Assignment = {
  column: string;
  loc?: SrcLoc;
  field?: string | undefined;
  isDefault: boolean;
  value: Expr;
};

// CreateTable is a CREATE TABLE statement. tablePks is the table-level
// `PRIMARY KEY (a, b, ...)` constraints, each a list of member column names in key order
// (spec/design/grammar.md §28). The parser collects every one it sees; CREATE TABLE's
// execution resolves them (42703/42701) and rejects more than one primary key across both
// forms (42P16) — spec/design/constraints.md §3.
export type CreateTable = {
  kind: "createTable";
  name: string;
  // The optional database qualifier `db.table` written before the table name
  // (spec/design/attached-databases.md §3, Slice 1b): `main` (the persistent image), `temp` (the
  // session-local domain), or a host-attached database name — else 42P01. undefined for a bare name
  // (the implicit scope: temp if `temp`, else main). Creating INTO an attachment routes the table into
  // that attachment's working snapshot at execution (attached-databases.md §6).
  db?: string;
  // temp is whether `TEMP` / `TEMPORARY` preceded `TABLE` — a session-local temporary table
  // (spec/design/temp-tables.md). A temp table makes ZERO writes to the database file (it lives
  // outside the serialized snapshot) and is dropped at session close. Its DDL is gated by allowTempDdl
  // rather than allowDdl (temp-tables.md §5).
  temp: boolean;
  // ifNotExists is whether `IF NOT EXISTS` followed `TABLE` (grammar.md §13): a name already taken in
  // the target database's relation namespace makes the statement a no-op success instead of 42P07.
  // The skip happens before any column or constraint work (PostgreSQL's order), so nothing in the
  // definition is validated or created — not even a serial column's owned sequence.
  ifNotExists: boolean;
  columns: ColumnDef[];
  tablePks: string[][];
  // Every `[CONSTRAINT name] CHECK ( expr )` of the statement — column-level and
  // table-level forms are semantically identical, so both collect here, in TEXTUAL
  // DEFINITION ORDER (it drives validation and naming — spec/design/constraints.md §4).
  // CREATE TABLE's execution validates each (0A000/42803/42P02/42703/42804) and names the
  // unnamed ones (42710 on a collision).
  checks: CheckDef[];
  // Every `[CONSTRAINT name] UNIQUE [(cols)]` of the statement — the column-level form
  // collects as a one-member list — in TEXTUAL DEFINITION ORDER (it drives member
  // resolution, the dedup/PK fold, and naming — spec/design/constraints.md §5). Each
  // survivor becomes a unique secondary index (spec/design/indexes.md §8).
  uniques: UniqueDef[];
  // Every `FOREIGN KEY (cols) REFERENCES …` of the statement — the column-level
  // `REFERENCES` form collects as a one-member list — in TEXTUAL DEFINITION ORDER (it drives
  // resolution and naming — spec/design/constraints.md §6). CREATE TABLE's execution resolves
  // each (42703/42701/42P01/42830/42804), stores its actions, and names the
  // unnamed ones (42710).
  fks: ForeignKeyDef[];
  // Every table-level `[CONSTRAINT name] EXCLUDE [USING gist] (col WITH op [, …])` of the
  // statement, in TEXTUAL DEFINITION ORDER (spec/design/gist.md §7). Execution resolves each
  // element (42703/42701/42704/0A000), builds the backing multi-column GiST index, and names the
  // unnamed ones (42P07/42710).
  excludes: ExcludeDef[];
  // The trailing `ON COMMIT { PRESERVE ROWS | DELETE ROWS | DROP }` clause
  // (spec/design/temp-tables.md §5.1), undefined when absent. Any clause — PRESERVE ROWS included — on
  // a table that is not temporary is 42P16 at execution (PostgreSQL's ONCOMMIT_NOOP distinction).
  onCommit?: OnCommitAction;
  // `CREATE TABLE … AS query` (spec/design/create-table-as.md): the table's columns come from the
  // query's output and its rows from running it. null for the column-definition form; when set,
  // columns and every constraint list are empty.
  asQuery: CreateTableAs | null;
};

// CreateTableAs is the `[( col [, …] )] AS query [WITH [NO] DATA]` part of a `CREATE TABLE … AS`
// (spec/design/create-table-as.md §1).
export type CreateTableAs = {
  // The optional column-name list. It renames the query's output columns left to right; a shorter
  // list leaves the rest with their query names, a longer one is 42601.
  columnNames: string[] | null;
  // The query (`subquery_expr`): a SELECT, VALUES, set operation, or nested WITH.
  query: QueryExpr;
  // false for `WITH NO DATA`: the table is created empty and the query is never run.
  withData: boolean;
};

// ExcludeDef is one parsed EXCLUDE constraint (spec/design/gist.md §7, grammar.md): the optional
// explicit CONSTRAINT name (null = unnamed; it names the backing index), the optional USING method
// (null = btree, PostgreSQL's default — §7.2; gist; anything else is 42704 at execution), the
// (column, operator) element list in declaration order, and the optional `WHERE (predicate)` of the
// partial form (§7.1). Each operand is a bare column name; the operator is the WITH operator's
// source text. Execution resolves the columns + operators (42703/42701/42704/42809/0A000), creates
// the backing index (a multi-column GiST index, or an ordered B-tree for btree), and names the
// unnamed ones.
export type ExcludeDef = {
  name: string | null;
  using: string | null;
  // Each element's opclass is its written operator-class name ("" for none), PostgreSQL's
  // exclude_element index_elem opt_qualified_name — accepted only when it names the default opclass
  // the column already gets, as in CREATE INDEX (host-types.md §7.3).
  elements: { column: string; opclass: string; op: string }[];
  // The partial form's predicate: its canonical text + parsed AST, stored like a partial index's
  // predicate (indexes.md §9). undefined for a non-partial constraint.
  predicate?: { text: string; expr: Expr };
};

// RefAction is a referential action for `ON DELETE` / `ON UPDATE` (spec/design/constraints.md
// §6.6). "noAction" and "restrict" are identical in jed (there are no deferrable constraints);
// write actions generate ordinary DML through the action closure.
export type RefAction = "noAction" | "restrict" | "cascade" | "setNull" | "setDefault";

// ForeignKeyDef is one parsed `FOREIGN KEY` / `REFERENCES` constraint (spec/design/grammar.md
// §43): the optional explicit CONSTRAINT name (null = unnamed), the local (referencing) column
// names in list order, the referenced (parent) table name, the optional referenced column names
// (null = the parent's primary key), the match type (matchFull: `MATCH FULL` vs the default
// `MATCH SIMPLE`), and the `ON DELETE` / `ON UPDATE` actions. Execution
// resolves it (42703/42701/42P01/42830/42804) and names the unnamed ones (42710) —
// spec/design/constraints.md §6.
export type ForeignKeyDef = {
  name: string | null;
  columns: string[];
  refDb: string | null; // the optional database qualifier on the parent (attached-databases.md §4)
  refTable: string;
  refColumns: string[] | null;
  matchFull: boolean;
  onDelete: RefAction;
  onUpdate: RefAction;
};

// CheckDef is one parsed CHECK constraint (spec/design/grammar.md §29): the optional
// explicit CONSTRAINT name (null = unnamed), the expression, and the expression's
// persisted text — the source token sequence between the parentheses re-rendered per the
// closed table in spec/fileformat/format.md "Check-expression text".
export type CheckDef = { name: string | null; expr: Expr; text: string };

// DefaultDef is a parsed DEFAULT <expr> column constraint (spec/design/constraints.md §2): the
// default expression and its persisted text (the source token sequence re-rendered per the
// closed table in spec/fileformat/format.md "Check-expression text", as a CHECK is). Execution
// classifies it: a bare literal Expr is a constant (pre-evaluated at CREATE TABLE), any other
// expression is stored as text and evaluated per row at INSERT.
export type DefaultDef = { expr: Expr; text: string };

// UniqueDef is one parsed UNIQUE constraint (spec/design/grammar.md §31): the optional
// explicit CONSTRAINT name (null = unnamed; it names the backing index) and the member
// column names in list order. Execution resolves the members (42703/42701/0A000) and
// names the index (42P07/42710) — spec/design/constraints.md §5.
export type UniqueDef = { name: string | null; columns: string[] };

// DropTable is a DROP TABLE [IF EXISTS] <name> [, …] [CASCADE | RESTRICT] statement. Removes
// one or more tables — their definitions and all their rows — from the catalog. A comma list is
// dropped two-phase / all-or-nothing (validate every name, then remove); a repeated name is
// deduplicated (PG-faithful). A missing table without IF EXISTS is an error (42P01); with
// IF EXISTS it is a no-op success (PostgreSQL turns the missing-table error into a notice).
// IF EXISTS suppresses only the missing-table error — a name that resolves to a non-table
// relation (an index) is still the 42809 wrong-object-type error. The trailing keyword picks the
// FK-dependency mode: RESTRICT (default) refuses to drop a table another table's FK references
// (2BP01); CASCADE drops those dependent FK constraints with it. A FK between two tables both in
// the same statement never blocks. See spec/design/grammar.md §13.
export type DropTable = {
  kind: "dropTable";
  names: string[];
  ifExists: boolean;
  cascade: boolean;
};

// IndexKeyElem is one key element of a CREATE INDEX key list (spec/design/indexes.md §1,
// grammar.md §30). Either a bare column name, or an expression over the table's columns
// (`lower(email)`, `(a + b)`) carrying its canonical text (the *Check-expression text* form,
// for persistence and structural planner matching — indexes.md §6) alongside the parsed AST.
// `opclass` is the key's written operator-class name (undefined for none) — accepted only when it
// names the default opclass the key already gets (host-types.md §7.3), never persisted.
export type IndexKeyElem =
  | { kind: "column"; name: string; opclass?: string }
  | { kind: "expr"; text: string; expr: Expr; opclass?: string };

// CreateIndex is a CREATE [UNIQUE] INDEX [name] ON <table> ( key [, key]* ) statement —
// a secondary index (spec/design/indexes.md, grammar.md §30). name === null is the
// unnamed form; the executor derives PostgreSQL's auto-name. A key element is a bare column,
// a bare function call, or a parenthesized expression (`index_elem`); a column may repeat
// (PG allows it). Execution validates in PG's order: table 42P01, per element 42703/0A000
// (a column key) or the expression-validity codes (42803/42P20/0A000/42P02/42P17/0A000,
// indexes.md §2), name collision 42P07. A unique index additionally verifies the existing
// rows at build (23505) and enforces uniqueness thereafter (spec/design/indexes.md §8).
export type CreateIndex = {
  kind: "createIndex";
  name: string | null;
  // `IF NOT EXISTS` (always with a name — the grammar requires one): a name already taken in the
  // relation namespace turns the 42P07 into a no-op success. Checked where the bare form checks the
  // collision — after every definition check, before the build (indexes.md §1).
  ifNotExists: boolean;
  table: string;
  // The optional database qualifier on the target table `CREATE INDEX … ON db.table (…)`
  // (spec/design/attached-databases.md §3, Slice 1b): the index is built ON a table in that database
  // (`main` / `temp` / a host attachment), and its store is registered into the owning snapshot.
  // undefined for a bare (implicit-scope) table name.
  db?: string;
  keys: IndexKeyElem[];
  unique: boolean;
  // The `USING <method>` access method as written, or undefined for the default ordered B-tree.
  // Resolved at execution: undefined/"btree" → B-tree, "gin" → GIN, else 42704 (gin.md §3).
  using: string | undefined;
  // The optional `WHERE predicate` making the index PARTIAL (spec/design/indexes.md §9): only rows
  // whose predicate is TRUE are indexed. undefined for an ordinary (full) index. It carries the
  // predicate's canonical text + parsed AST the executor re-resolves against the table's columns.
  predicate?: { text: string; expr: Expr };
  // Each key element's WRITTEN `ASC`/`DESC` + `NULLS FIRST|LAST` options (spec/design/indexes.md
  // §10), parallel to keys. GIN/GiST reject any written option (0A000), so the parser keeps what was
  // written, not just the effective order.
  keyOrders: IndexKeyOrderSpec[];
};

// IndexKeyOrderSpec is the ordering options written after one CREATE INDEX key element (indexes.md
// §10): desc is false for `ASC`, true for `DESC`, undefined when omitted; nullsFirst likewise for
// `NULLS FIRST` / `NULLS LAST`. The effective order defaults by direction (PostgreSQL: DESC ⇒ NULLS
// FIRST) — indexKeyOrderEffective.
export type IndexKeyOrderSpec = { desc?: boolean; nullsFirst?: boolean };

// DropIndex is a DROP INDEX [IF EXISTS] [db.]<name>[, …] [CASCADE | RESTRICT] statement — remove
// secondary indexes, all or nothing (spec/design/grammar.md §30, spec/design/indexes.md §2). A
// name's db is the database (`main`, `temp`, or a host attachment — attached-databases.md §3);
// unqualified, the name resolves in the session's temporary domain, then `main`. Missing → 42704
// (skipped under ifExists); a table's name → 42809; an unknown database → 42P01. CASCADE and
// RESTRICT mean the same, so neither is kept.
export type DropIndex = {
  kind: "dropIndex";
  ifExists: boolean;
  names: { db?: string; name: string }[];
};

// ReindexKind is the object kind a `REINDEX` names (spec/design/indexes.md §10). `SCHEMA` is refused
// 0A000 by the parser (jed has no schemas), so it has no member.
export type ReindexKind = "index" | "table" | "database" | "system";

// Reindex is `REINDEX [(option, …)] {INDEX | TABLE} [CONCURRENTLY] [db.]name` or
// `REINDEX [(option, …)] {DATABASE | SYSTEM} [CONCURRENTLY] [name]` — rebuild secondary indexes in
// place from their stored definitions (spec/design/indexes.md §10). db is the optional qualifier of
// an INDEX/TABLE target; name is undefined only for a DATABASE/SYSTEM without a name. concurrently
// merges the positional keyword and the option; verbose is accepted and has no observable effect
// (jed has no notice channel).
export type Reindex = {
  kind: "reindex";
  reindexKind: ReindexKind;
  db?: string;
  name?: string;
  concurrently: boolean;
  verbose: boolean;
};

// CreateType is a `CREATE TYPE <name> AS ( field type [NOT NULL] [, …] )` statement — a
// user-defined composite (row) type (spec/design/composite.md, grammar.md). Execution resolves
// each field's type (a built-in scalar or a previously-defined composite — 42704 if unknown),
// rejects a duplicate type name (42710), and registers it in the catalog. Named composites only
// this slice; anonymous `record` is not supported.
export type CreateType = {
  kind: "createType";
  name: string;
  fields: TypeFieldDef[];
  // `CREATE TYPE name AS ENUM ('label', …)` (spec/design/enum.md §1): the labels in declaration
  // order (possibly none), or null for a composite.
  enumLabels: string[] | null;
};

// AlterType is `ALTER TYPE name ADD VALUE [IF NOT EXISTS] 'label' [BEFORE | AFTER 'neighbor']`
// (spec/design/enum.md §1.1). Every other ALTER TYPE form is 0A000 at parse. `position` is
// { before: true, label } for BEFORE, { before: false, label } for AFTER, null to append.
export type AlterType = {
  kind: "alterType";
  name: string;
  label: string;
  ifNotExists: boolean;
  position: { before: boolean; label: string } | null;
};

// TypeFieldDef is one field of a CREATE TYPE definition: its name, its type as written (a built-in
// scalar alias or a composite type name), an optional numeric(p,s) modifier, and an explicit
// NOT NULL. Resolved at execution (mirrors ColumnDef).
export type TypeFieldDef = {
  name: string;
  typeName: string;
  typeMod: TypeMod | null;
  notNull: boolean;
};

// CreateDomain is `CREATE DOMAIN name [AS] base [COLLATE] [DEFAULT expr] [[CONSTRAINT n] NOT NULL |
// NULL | CHECK (expr)]…` (spec/design/domain.md §1). The parser rejects the purely syntactic
// conflicts; everything else is validated at execution. notNull is the NOT NULL's CONSTRAINT name
// (null when unnamed), or undefined when NOT NULL was not given.
export type CreateDomain = {
  kind: "createDomain";
  name: string;
  typeName: string;
  typeLoc?: SrcLoc;
  typeMod: TypeMod | null;
  collation: string | null;
  default: DefaultDef | null;
  notNull: string | null | undefined;
  checks: CheckDef[];
};

// AlterDomainAction is one ALTER DOMAIN action (spec/design/domain.md §5).
export type AlterDomainAction =
  | { kind: "setDefault"; def: DefaultDef }
  | { kind: "dropDefault" }
  | { kind: "setNotNull" }
  | { kind: "dropNotNull" }
  | { kind: "addNotNull"; name: string | null; notValid: boolean }
  | { kind: "addCheck"; check: CheckDef; notValid: boolean }
  | { kind: "dropConstraint"; name: string; ifExists: boolean }
  | { kind: "validateConstraint"; name: string }
  | { kind: "renameConstraint"; from: string; to: string }
  | { kind: "renameTo"; name: string };

// AlterDomain is `ALTER DOMAIN name action` (spec/design/domain.md §5).
export type AlterDomain = { kind: "alterDomain"; name: string; action: AlterDomainAction };

// DropDomain is `DROP DOMAIN [IF EXISTS] name [, …] [CASCADE | RESTRICT]` (domain.md §6).
export type DropDomain = {
  kind: "dropDomain";
  names: string[];
  ifExists: boolean;
  cascade: boolean;
};

// FuncParamDecl is one declared parameter of CREATE FUNCTION, or one argument type of a function
// reference (builtin-registration.md D12, grammar.md §62).
export type FuncParamDecl = {
  name: string;
  typeName: string;
  array: boolean;
  typeLoc?: SrcLoc;
  variadic: boolean;
  default: DefaultDef | null;
};

// CreateFunction is `CREATE [OR REPLACE] FUNCTION name(params) RETURNS type LANGUAGE internal AS
// 'kernel' [options]` (builtin-registration.md D12 item 2). The restated facts are null when omitted
// (the kernel's).
export type CreateFunction = {
  kind: "createFunction";
  name: string;
  orReplace: boolean;
  params: FuncParamDecl[];
  result: string;
  resultArray: boolean;
  resultLoc?: SrcLoc;
  // set is RETURNS SETOF type or RETURNS TABLE (…), whose columns columns holds (null otherwise;
  // each a name and a type).
  set: boolean;
  columns: FuncParamDecl[] | null;
  // window is the WINDOW option: a window function, bound to a window kernel (host_window.ts).
  window: boolean;
  kernel: string;
  volatility: "immutable" | "stable" | "volatile" | null;
  strict: boolean | null;
  leakproof: boolean | null;
  cost: bigint | null;
  // rows is ROWS n: a set-returning function's row estimate, an integer as COST's is.
  rows: bigint | null;
};

// FuncRef names a function: a name alone (hasArgs false), or a name and its argument types.
export type FuncRef = { name: string; hasArgs: boolean; args: FuncParamDecl[] };

// DropFunction is `DROP FUNCTION [IF EXISTS] ref [, …] [CASCADE | RESTRICT]`.
export type DropFunction = {
  kind: "dropFunction";
  ifExists: boolean;
  funcs: FuncRef[];
  cascade: boolean;
};

// AlterFunction is `ALTER FUNCTION ref RENAME TO new_name`.
export type AlterFunction = { kind: "alterFunction"; func: FuncRef; newName: string };

// CreateOperator is `CREATE OPERATOR symbol ( {FUNCTION | PROCEDURE} = f [, LEFTARG = type] ,
// RIGHTARG = type [, COMMUTATOR = symbol] [, NEGATOR = symbol] [, RESTRICT = class] )`
// (builtin-registration.md D12 item 7, grammar.md §63). left and right are null when not given.
export type CreateOperator = {
  kind: "createOperator";
  name: string;
  func: string;
  hasFunction: boolean;
  left: FuncParamDecl | null;
  right: FuncParamDecl | null;
  commutator: string;
  negator: string;
  restrict: string;
  hasRestrict: boolean;
};

// OperRef names an operator by its symbol and operand types (left null for NONE).
export type OperRef = { name: string; left: FuncParamDecl | null; right: FuncParamDecl };

// DropOperator is `DROP OPERATOR [IF EXISTS] symbol ( {type | NONE} , type ) [, …] [CASCADE |
// RESTRICT]`.
export type DropOperator = {
  kind: "dropOperator";
  ifExists: boolean;
  ops: OperRef[];
  cascade: boolean;
};

// CreateAggregate is `CREATE AGGREGATE name ( [argname] type [, …] ) ( SFUNC = f, STYPE = type [,
// FINALFUNC = f] [, INITCOND = 'text'] )`. sType is null when not given; initCond null for none.
export type CreateAggregate = {
  kind: "createAggregate";
  name: string;
  args: FuncParamDecl[];
  // star is name(*): no arguments, called as count(*) is.
  star: boolean;
  sfunc: string;
  sType: FuncParamDecl | null;
  finalFunc: string;
  initCond: string | null;
  // The moving-aggregate implementation (MSFUNC, MINVFUNC, MSTYPE, MFINALFUNC, MINITCOND) and
  // COMBINEFUNC.
  msfunc: string;
  minvfunc: string;
  mstype: FuncParamDecl | null;
  mfinalFunc: string;
  minitCond: string | null;
  combineFunc: string;
  // orderedSet is an ordered-set aggregate's argument list, name(direct ORDER BY aggregated): args'
  // first numDirect entries are its direct arguments. hypothetical is HYPOTHETICAL, finalExtra
  // FINALFUNC_EXTRA (the final function also takes the aggregated arguments, as NULLs).
  orderedSet: boolean;
  numDirect: number;
  hypothetical: boolean;
  finalExtra: boolean;
  // kernel is KERNEL = 'k' (a jed extension): the engine aggregate kernel computing the whole
  // aggregate, null for none (builtin-registration.md §8 item 12 (a)).
  kernel: string | null;
};

// DropAggregate is `DROP AGGREGATE [IF EXISTS] name ( type [, …] ) [, …] [CASCADE | RESTRICT]`.
export type DropAggregate = {
  kind: "dropAggregate";
  ifExists: boolean;
  aggs: FuncRef[];
  cascade: boolean;
};

// CreateCast is `CREATE CAST ( source AS target ) WITH FUNCTION f [ ( type ) ] [AS ASSIGNMENT | AS
// IMPLICIT]`. funcArgs are the function's argument types when written (hasArgs).
export type CreateCast = {
  kind: "createCast";
  source: FuncParamDecl;
  target: FuncParamDecl;
  func: string;
  funcArgs: FuncParamDecl[];
  hasArgs: boolean;
  context: "explicit" | "assignment" | "implicit";
};

// DropCast is `DROP CAST [IF EXISTS] ( source AS target ) [CASCADE | RESTRICT]`.
export type DropCast = {
  kind: "dropCast";
  ifExists: boolean;
  source: FuncParamDecl;
  target: FuncParamDecl;
  cascade: boolean;
};

// DropType is a `DROP TYPE [IF EXISTS] <name> [RESTRICT]` statement — remove a composite type
// (spec/design/composite.md §7). RESTRICT (the default and only behavior this slice) fails with
// 2BP01 if a table column or another composite type still references it; CASCADE is 0A000. A
// missing type without IF EXISTS is 42704.
// `cascade`: also drop the views that depend on the type (views.md §6.1).
export type DropType = { kind: "dropType"; name: string; ifExists: boolean; cascade: boolean };

// SeqOptions is the parsed, order-free sequence-option set shared by CREATE SEQUENCE and an
// IDENTITY column's optional `( seq_options )` (spec/design/sequences.md §13). Each is captured as
// a parsed override, with `null` meaning "use the default" (resolved at execution against the
// INCREMENT sign); execution validates the set (22023). `minValue`/`maxValue` use a nested-override
// form: `{ value: v }` = MINVALUE v; `{ value: null }` = NO MINVALUE (the type default); the outer
// `null` = unset.
export type SeqOptions = {
  // dataType is the `AS <type>` value type as written (the raw type name, e.g. "smallint" /
  // "int4"), resolved to a SeqDataType at execution (spec/design/sequences.md §14); null = the
  // bigint default. A non-integer type is 22023. Inside an IDENTITY column's options a set dataType
  // is 42601 (the column type fixes it).
  dataType: string | null;
  increment: bigint | null;
  minValue: { value: bigint | null } | null;
  maxValue: { value: bigint | null } | null;
  start: bigint | null;
  cache: bigint | null;
  cycle: boolean | null;
  // sequenceName is `SEQUENCE NAME name` — valid only inside an identity column's `( … )` options,
  // where it names the owned sequence instead of the auto-chosen `<table>_<column>_seq`
  // (spec/design/sequences.md §13.1). Anywhere else (CREATE / ALTER SEQUENCE) it is 42601, as in
  // PostgreSQL.
  sequenceName: string | null;
};

// emptySeqOptions builds a fresh SeqOptions with every override unset (the all-default sequence).
export function emptySeqOptions(): SeqOptions {
  return {
    dataType: null,
    increment: null,
    minValue: null,
    maxValue: null,
    start: null,
    cache: null,
    cycle: null,
    sequenceName: null,
  };
}

// seqOptionsHasAny reports whether any sequence option was written (any field non-null) — used by
// ALTER SEQUENCE to require ≥ 1 action when there is no RESTART (spec/design/sequences.md §15).
export function seqOptionsHasAny(o: SeqOptions): boolean {
  return (
    o.dataType !== null ||
    o.increment !== null ||
    o.minValue !== null ||
    o.maxValue !== null ||
    o.start !== null ||
    o.cache !== null ||
    o.cycle !== null ||
    o.sequenceName !== null
  );
}

// CreateSequence is a `CREATE SEQUENCE [IF NOT EXISTS] <name> [options]` statement — a named,
// persisted i64 generator (spec/design/sequences.md). Execution validates the option set (22023),
// rejects a relation-namespace collision (42P07 unless `ifNotExists`), and registers the sequence.
export type CreateSequence = {
  kind: "createSequence";
  name: string;
  ifNotExists: boolean;
  options: SeqOptions;
};

// IdentitySpec is a column's `GENERATED { ALWAYS | BY DEFAULT } AS IDENTITY [( seq_options )]`
// constraint (spec/design/sequences.md §13). `always` distinguishes ALWAYS (true) from BY DEFAULT
// (false); `options` tunes the auto-created owned sequence (defaults to the standard ascending i64).
export type IdentitySpec = { always: boolean; options: SeqOptions };

// DropSequence is a `DROP SEQUENCE [IF EXISTS] <name> [, …] [RESTRICT]` statement — remove one or
// more sequences (spec/design/sequences.md §1). A missing sequence without IF EXISTS is 42P01;
// CASCADE is 0A000 (RESTRICT is the default and only mode this slice).
export type DropSequence = {
  kind: "dropSequence";
  names: string[];
  ifExists: boolean;
  // CASCADE: also drop the views that depend on a dropped sequence (views.md §6.1).
  cascade: boolean;
};

// SeqRestart is a parsed RESTART pseudo-option on ALTER SEQUENCE (spec/design/sequences.md §15):
// `{ toStart: true }` is a bare RESTART (reset to the stored START); otherwise `value` is RESTART
// WITH n. `null` (no SeqRestart) means RESTART was not written. Mirrors Rust's Option<Option<i64>>.
export type SeqRestart = { toStart: true } | { toStart: false; value: bigint };

// AlterSequence is an `ALTER SEQUENCE [IF EXISTS] <name> <action>` statement (spec/design/sequences.md
// §4/§15). A missing sequence without ifExists is 42P01. The two action forms: `setOptions` re-edits
// the definition (the order-free CREATE options minus AS, plus an interleavable RESTART; the parser
// requires ≥ 1 — a bare ALTER SEQUENCE s is 42601), `rename` moves the catalog key.
export type AlterSequence = {
  kind: "alterSequence";
  name: string;
  ifExists: boolean;
  action:
    | { kind: "setOptions"; options: SeqOptions; restart: SeqRestart | null }
    | { kind: "rename"; newName: string };
};

// ALTER TABLE slices 1-5 (spec/design/alter.md): one standalone rename or a comma-separated mixed
// action list. The parser guarantees rename/actions are never mixed.
export type AlterTable = {
  kind: "alterTable";
  name: string;
  db?: string;
  ifExists: boolean;
  action:
    | { kind: "renameTable"; newName: string }
    | { kind: "renameColumn"; oldName: string; newName: string }
    | { kind: "renameConstraint"; oldName: string; newName: string }
    | { kind: "actions"; actions: AlterTableEdit[] };
};

export type AlterTableEdit =
  | {
      kind: "addColumn";
      column: ColumnDef;
      checks: CheckDef[];
      uniques: UniqueDef[];
      foreignKeys: ForeignKeyDef[];
      ifNotExists: boolean;
    }
  | { kind: "alterColumn"; edit: AlterColumnAction }
  | { kind: "dropColumn"; name: string; ifExists: boolean; cascade: boolean }
  | { kind: "addPrimaryKey"; columns: string[] }
  | { kind: "dropPrimaryKey"; cascade: boolean }
  | { kind: "addConstraint"; constraint: AlterConstraintDef }
  | { kind: "dropConstraint"; name: string; ifExists: boolean; cascade: boolean };

export type AlterConstraintDef =
  | { kind: "check"; def: CheckDef }
  | { kind: "unique"; def: UniqueDef }
  | { kind: "foreignKey"; def: ForeignKeyDef }
  | { kind: "exclude"; def: ExcludeDef };

export type AlterColumnAction = {
  column: string;
  action:
    | { kind: "setDefault"; default: DefaultDef }
    | { kind: "dropDefault" }
    | { kind: "setNotNull" }
    | { kind: "dropNotNull" }
    | { kind: "setType"; typeName: string; typeMod: TypeMod | null; using: Expr | null }
    // `ADD GENERATED { ALWAYS | BY DEFAULT } AS IDENTITY [( seq_options )]` (alter.md §2.8): make
    // an existing NOT NULL, default-less integer column an identity column with a new owned sequence.
    | { kind: "addIdentity"; identity: IdentitySpec }
    // One or more of `SET GENERATED { ALWAYS | BY DEFAULT }`, `SET <sequence_option>`, and
    // `RESTART [[WITH] n]` on an identity column (alter.md §2.8). `generated` is true for ALWAYS,
    // false for BY DEFAULT, null when unset; `options`/`restart` edit the owned sequence exactly as
    // `ALTER SEQUENCE` does, with the column type as the sequence type.
    | {
        kind: "setIdentity";
        generated: boolean | null;
        options: SeqOptions;
        restart: SeqRestart | null;
      }
    // `DROP IDENTITY [IF EXISTS]` (alter.md §2.8): drop the owned sequence and the synthesized
    // default; the column stays NOT NULL.
    | { kind: "dropIdentity"; ifExists: boolean }
    // `DROP EXPRESSION [IF EXISTS]` (spec/design/generated-columns.md §6.2): turn a stored
    // generated column into an ordinary column that keeps its values (55000 on a non-generated
    // column unless IF EXISTS).
    | { kind: "dropExpression"; ifExists: boolean }
    // `SET EXPRESSION AS ( expr )` (spec/design/generated-columns.md §6.3): the new generation
    // expression and its re-rendered token text (the persisted form).
    | { kind: "setExpression"; expr: Expr; text: string };
};

// Insert is an INSERT ... [(col, ..)] whose rows come from DEFAULT VALUES, a VALUES list (each
// value a literal or the DEFAULT keyword), or a query — a SELECT, set operation, or WITH-prefixed
// query (INSERT ... SELECT — grammar.md §24).
// An INSERT is two-phase / all-or-nothing — every row is validated before any is stored
// (spec/design/grammar.md §12).
// `columns` is the optional explicit column list (`INSERT INTO t (a, c) VALUES ...` /
// `... SELECT ...`); null is the positional form (every column, in declaration order). Names
// resolve at execution time (unknown → 42703, duplicate → 42701); an unlisted column takes its
// default else NULL.
// `source` is the VALUES list (rows, non-empty) or the query whose result rows are inserted.
export type Insert = {
  kind: "insert";
  table: string;
  // The target name's source character position — the database qualifier's for `db.t`
  // (spec/design/error-fields.md §10.2).
  tableLoc?: SrcLoc;
  // The optional database qualifier on the target (`INSERT INTO reports.t …`), like TableRef.db
  // (spec/design/attached-databases.md §3). undefined = implicit scope.
  db?: string;
  // The optional `AS alias` on the target (`INSERT INTO t AS a …` — spec/design/upsert.md §5,
  // grammar.md §32). When set it REPLACES the table's name as the target's reference name in the
  // ON CONFLICT DO UPDATE scope and in RETURNING; the bare table name is then no longer a visible
  // qualifier (42P01). undefined = the target is referred to by its own name.
  alias?: string;
  columns: string[] | null;
  // Each `columns` name's source character position (SrcLoc), index-aligned; undefined when there is
  // no list or no positions were recorded.
  columnLocs?: SrcLoc[];
  // The optional `OVERRIDING { SYSTEM | USER } VALUE` clause (spec/design/sequences.md §13),
  // governing IDENTITY columns. null is the default (no override).
  overriding: Overriding | null;
  // DEFAULT VALUES is represented as one empty values row plus columns=[].
  source: { kind: "values"; rows: InsertValue[][] } | { kind: "query"; query: QueryExpr };
  // The optional ON CONFLICT clause (UPSERT — spec/design/upsert.md), between the source and
  // RETURNING. Null = no clause (a conflict traps 23505 as usual).
  onConflict: OnConflict | null;
  // The optional terminal RETURNING clause (spec/design/grammar.md §32): project each stored
  // row, turning the statement into a query result. Null = no clause.
  returning: ReturningClause | null;
};

// OnConflict is the `ON CONFLICT [target] action` clause (spec/design/upsert.md §1). `target` is
// null only with DO NOTHING (any uniqueness conflict is then skipped); DO UPDATE with a null
// target is 42601. When `doUpdate` is true, `assignments` (SET …) and `filter` (optional WHERE …)
// apply; for DO NOTHING `assignments` is empty and `filter` null.
export type OnConflict = {
  target: ConflictTarget | null;
  // The optional `WHERE index_predicate` after a `( col, … )` target (upsert.md §2): it lets a
  // PARTIAL unique index whose predicate it implies be inferred as the arbiter.
  indexPredicate: Expr | null;
  doUpdate: boolean;
  assignments: Assignment[];
  filter: Expr | null;
};

// ConflictTarget is the arbiter constraint named by an ON CONFLICT target (spec/design/upsert.md
// §2): a `( col [, ...] )` inference list matched as a SET against a unique index / the primary key
// (no match → 42P10), each element optionally decorated, or `ON CONSTRAINT name` (a unique-index
// name or the synthesized <table>_pkey; miss → 42704).
export type ConflictTarget =
  | { kind: "columns"; columns: ConflictColumn[] }
  | { kind: "constraint"; name: string };

// ConflictColumn is one element of an `ON CONFLICT ( … )` inference list (spec/design/upsert.md
// §2): a column or an expression (spelled like a CREATE INDEX key) and PostgreSQL's optional
// decorations — `collation` (COLLATE "name") and `opclass` (a bare B-tree operator-class name),
// each the collation / class the element's key must use, null when absent. `ordering` / `nulls`
// record a written ASC/DESC / NULLS FIRST|LAST, parsed only so resolution can reject them (42P10)
// in element order.
export type ConflictColumn = {
  // The column, for a column element (empty for an expression element).
  name: string;
  // The expression, for an expression element (`lower(email)`, `(a + b)`); a parenthesized bare
  // column (`(a)`) is a column element.
  expr: Expr | null;
  collation: string | null;
  opclass: string | null;
  ordering: boolean;
  nulls: boolean;
};

// Overriding is the INSERT `OVERRIDING { SYSTEM | USER } VALUE` clause (spec/design/sequences.md
// §13): "system" lets an explicit value land in a GENERATED ALWAYS identity column; "user" discards
// a supplied value for any identity column and uses its sequence instead.
export type Overriding = "system" | "user";

// InsertValue is one value slot in an INSERT VALUES row: a literal, or the DEFAULT keyword —
// which substitutes the target column's declared default (or NULL if it has none). The DEFAULT
// keyword is not reserved (spec/design/grammar.md §3). See spec/design/constraints.md §2.
export type InsertValue =
  // A literal and its source character position (spec/design/error-fields.md §10.2).
  | { kind: "lit"; lit: Literal; loc?: SrcLoc }
  // A bind parameter $N (1-based), bound at execute — spec/design/api.md §5.
  | { kind: "param"; index: number }
  // A ROW(…) constructor in a VALUES slot (spec/design/composite.md §1) — a composite value for a
  // composite target column. Fields are themselves InsertValues (a literal, a $N, or a nested
  // ROW(…)); DEFAULT is not a valid field (only a top-level slot takes a default).
  | { kind: "row"; fields: InsertValue[] }
  // An ARRAY[…] constructor in a VALUES slot (spec/design/array.md §1) — an array value for an array
  // target column. Elements are themselves InsertValues (a literal or a $N).
  | { kind: "array"; elements: InsertValue[] }
  | { kind: "default" }
  // Any other top-level slot: a general expression (`1 + 1`, `now()`, `CASE …`, a scalar subquery
  // — spec/design/grammar.md §16). Resolved against a column-less scope with the target column's
  // type as the literal hint, then evaluated once per row. Only a top-level slot is a general
  // expression; ROW(…)/ARRAY[…] fields keep the literal forms above, and a constructor holding any
  // other field parses whole as an expression instead.
  | { kind: "expr"; expr: Expr };

// TableRef is a table reference in a FROM clause: a table name with an optional alias
// (`orders o` or `orders AS o`). The alias, or the table name when there is none, is the
// relation's LABEL — it qualifies columns (o.col) and must be distinct within one query (a
// self-join needs aliases; a duplicate label is 42712). See spec/design/grammar.md §15.
//
// When `args` is non-null the reference is instead a set-returning FUNCTION call used as a row
// source (generate_series(1, 5)): `name` is the function name and `args` its argument
// expressions (the label is then the alias, or the function name when there is none —
// grammar.md §35). `null` = an ordinary base table.
// A `subquery` instead marks a DERIVED TABLE — a parenthesized subquery used as a relation,
// `FROM (SELECT …) [AS] t` (grammar.md §42), mechanically an anonymous always-inlined
// single-reference CTE (the planner reuses the CTE synthetic-relation seam). The alias is OPTIONAL
// (PG 18): present, it is the label and `columnAliases` the optional column-rename list; absent,
// `name` is "" / `alias` is null and the relation has no qualifier. On a fixed-shape table function,
// `columnAliases` renames synthetic output columns left-to-right (grammar.md §35).
// A `values` body instead marks a VALUES-body derived table — FROM (VALUES (e11,…),(e21,…)) AS
// v(c1,…) (grammar.md §42): a parenthesized VALUES list used as a relation, a computed relation of
// literal rows. It is the FROM-position alternative body to `subquery` (the two are mutually
// exclusive — at most one is set on a derived table). Each value is a general constant expression
// (no FROM sibling in scope unless this TableRef is marked `lateral`; an enclosing query's column
// correlates); the rows share arity
// and the columns' types unify across rows like a set operation. The outer array is the rows, each
// inner array one row's values.
// `lateral` is set when the FROM item is preceded by the LATERAL keyword (spec/design/grammar.md
// §44): the derived-table body / SRF arguments may then reference columns of the FROM relations that
// appear BEFORE this one (a dependent / correlated join). It is meaningful only for a derived table
// or table function; a table function is implicitly lateral, so the planner correlates an SRF's args
// to the earlier siblings whether or not this flag is set.
// `columnDefs` is a FROM-clause **column-definition list** `AS t(col type, …)` (C0, json-table.md
// §1): the typed columns a record-returning function (`json[b]_to_record(set)`) declares. Mutually
// exclusive with `columnAliases` (a rename-only list). Absent for an ordinary table / fixed-shape SRF.
// `jsonTable` is a `JSON_TABLE(...)` table source (json-table.md §3, T1) — projects a JSON
// document into a relation via the COLUMNS clause. When present, the other source fields
// (`name`/`args`/…) are unused. Implicitly lateral (its `ctx` may reference earlier FROM siblings).
export type TableRef = {
  name: string;
  // The optional database qualifier (`reports.sales` → db="reports", name="sales"), jed's first
  // multi-part name in table position (spec/design/attached-databases.md §3). undefined = a bare,
  // implicit-scope name. Only the reserved implicit qualifiers `main` (the file database) and `temp`
  // (the session-local domain) resolve this slice; any other is 42P01 (Slice 1b adds host-attached
  // databases). Never set on the function / derived-table alternatives.
  db?: string;
  alias: string | null;
  args: Expr[] | null;
  // The parameter names of a table function's arguments in PostgreSQL named notation (`name =>
  // value`, grammar.md §17), one per argument (null for a positional one); undefined when every
  // argument is positional.
  argNames?: (string | null)[];
  // A table function called `name(*)` (args is then empty): PostgreSQL's call of name() with no
  // arguments, which is never a valid table function (42883 or 42809, aggregates.md §5).
  star?: boolean;
  subquery?: QueryExpr;
  values?: Expr[][];
  columnAliases?: string[];
  columnDefs?: TypeFieldDef[];
  jsonTable?: JsonTable;
  lateral?: boolean;
  // The token positions of a base-table reference (views.md §7): where a stored view body's rename
  // rewrites edit this FROM item. Meaningful only when parsing a view definition; ignored by
  // structural AST equality (astDeepEqual skips every `pos` key).
  pos?: TableRefPos;
  // The table name's source character position (SrcLoc) — the database qualifier's for `db.t` — for
  // a 42P01 on this reference.
  loc?: SrcLoc;
};

// SrcLoc is a 1-based CHARACTER (code point) position in the statement text the host passed
// (spec/design/error-fields.md §10), recorded on the AST nodes that name things so a resolution error
// can carry Position. Recorded only by a parse of host-written text (a parse of stored text leaves
// every `loc` unset — §10.1) and only when known (> 0). Invisible to structural AST equality:
// astDeepEqual skips every `loc` key, like the view-rewrite token positions (`pos`), so `a + b`
// written twice still matches.
export type SrcLoc = number;

// TableRefPos is the token positions a base-table FROM item occupies in its statement's token
// stream (views.md §5/§7): the table-name token, the alias identifier token (when aliased), and the
// `(` / `)` of its column alias list (when present). Indices into lex(text), Eof excluded. `depth` is
// the parser's nesting depth at the item, which a view reference adds its body's depth to (views.md
// §4.1).
export type TableRefPos = {
  name: number;
  alias: number | null;
  list: [number, number] | null;
  depth: number;
};

// JsonTable is a `JSON_TABLE(ctx, path [AS name] COLUMNS (col, …))` table source (json-table.md §3,
// T1). The root `path` is evaluated over `ctx` to a sequence of row items; the COLUMNS tree projects
// each item (and, via NESTED PATH, child items) into relational columns under the default plan
// (parent→child LEFT OUTER, sibling NESTED paths UNIONed).
export type JsonTable = {
  ctx: Expr;
  path: Expr;
  passing: JsonPassing[];
  columns: JtColumn[];
};

// JsonPassing is one `PASSING value [FORMAT JSON [ENCODING name]] AS name` argument of a SQL/JSON
// query function or `JSON_TABLE` (json-sql-functions.md §5.4): binds the path variable `$name` to
// the value. `formatJson` records that `FORMAT JSON` was written (a character-string value is parsed
// as JSON text); `encoding` is the canonical name (UTF8, UTF16, or UTF32) of an ENCODING clause — the
// encoding a bytea value is in — or null when absent.
export type JsonPassing = {
  expr: Expr;
  formatJson: boolean;
  encoding: string | null;
  name: string;
};

// JtColumn is one `JSON_TABLE` COLUMNS entry (json-table.md §3.3), a discriminated union over the
// four column kinds.
export type JtColumn =
  // `name FOR ORDINALITY` — a per-level 1-based row counter (`integer`).
  | { kind: "ordinality"; name: string }
  // `name type [PATH p] [wrapper] [quotes] [ON EMPTY] [ON ERROR]` — a regular column: evaluate `p`
  // (default `$.name`) over the current row item and coerce to `type` like JSON_VALUE (scalar) or
  // JSON_QUERY (json/jsonb).
  | {
      kind: "regular";
      name: string;
      typeName: string;
      array: boolean;
      path: string | null;
      wrapper: JsonWrapper;
      keepQuotes: boolean;
      onEmpty: JsonBehavior | null;
      onError: JsonBehavior | null;
    }
  // `name type EXISTS [PATH p] [behavior ON ERROR]` — JSON_EXISTS of `p`, coerced to `type`.
  | {
      kind: "exists";
      name: string;
      typeName: string;
      array: boolean;
      path: string | null;
      onError: JsonOnBehavior | null;
    }
  // `NESTED [PATH] p [AS n] COLUMNS (…)` — recursively expand a child path over the row item.
  | { kind: "nested"; path: string; columns: JtColumn[] };

// JoinKind is the kind of a join. "inner"/"cross" execute this slice; the "left"/"right"/"full"
// outer kinds parse and are carried in the AST but executing one is a documented 0A000
// narrowing (the OUTER family is a fast-follow — spec/design/grammar.md §15).
export type JoinKind = "inner" | "cross" | "left" | "right" | "full";

// JoinClause is one JOIN step in the left-deep FROM chain: the join kind, the right-hand
// table reference, and the optional ON predicate (null for CROSS JOIN; set for INNER/outer,
// which require an ON). `comma` is true for the implicit CROSS JOIN synthesized from a comma
// in the FROM list (`FROM a, b`): the comma binds LOOSER than JOIN, so each comma-separated
// FROM item is its own ON-resolution segment (a later join's ON may not reference an earlier
// comma item — matching PostgreSQL). See spec/design/grammar.md §15.
// `using` is the `USING (col, …)` column list (spec/design/grammar.md §15), mutually exclusive with
// `on` (a join has exactly one of ON/USING, or neither for CROSS/comma/NATURAL). Each named column
// must exist in BOTH sides; the join matches on their equality and the output MERGES them into a
// single column (FULL JOIN ... USING is a deferred 0A000). Defined only for an explicit USING join.
// `natural` is true for a NATURAL join: the USING list is DERIVED at resolution as the column names
// common to both sides (left order), then the merge proceeds exactly like USING (no common column →
// CROSS). Mutually exclusive with on/using.
export type JoinClause = {
  kind: JoinKind;
  table: TableRef;
  on: Expr | null;
  using?: string[];
  natural?: boolean;
  comma?: boolean;
};

// GroupItem is one GROUP BY grouping term (spec/design/aggregates.md §12). Most queries use only
// "set" with one column each (plain `GROUP BY a, b` → two "set" items); the ROLLUP/CUBE/GROUPING SETS
// forms produce several grouping sets the resolver expands and cross-products. Each Expr is a
// bare/qualified column (the parser enforces it). A "set" with no cols is the empty set `()`.
export type GroupItem =
  | { kind: "set"; cols: Expr[] }
  | { kind: "rollup"; groups: Expr[][] }
  | { kind: "cube"; groups: Expr[][] }
  | { kind: "groupingSets"; elems: GroupItem[] };

// wholeRowLabel is the relation label of `(rel)` — the base of a `(rel).name` or `(rel).*` — when it is
// a whole-row reference to rel, a bare name that is none of the columns in scope (names); otherwise
// null. Such a selection is exactly `rel.name` / `rel.*` (spec/design/grammar.md §15).
export function wholeRowLabel(base: Expr, names: readonly string[]): string | null {
  return base.kind === "column" && !names.includes(base.name) ? base.name : null;
}

// wholeRowFieldRef is the qualified column reference a field selection from a whole-row reference is,
// or null for any other expression.
export function wholeRowFieldRef(
  e: Expr,
  names: readonly string[],
): Extract<Expr, { kind: "qualifiedColumn" }> | null {
  if (e.kind !== "fieldAccess") return null;
  const qualifier = wholeRowLabel(e.base, names);
  return qualifier === null ? null : { kind: "qualifiedColumn", qualifier, name: e.field };
}

// forEachGroupExpr visits every column Expr in a grouping term — used by the analysis walks that
// scan a SELECT's expressions (privilege collection, sublink / sequence-mutator detection).
export function forEachGroupExpr(item: GroupItem, f: (e: Expr) => void): void {
  switch (item.kind) {
    case "set":
      for (const e of item.cols) f(e);
      break;
    case "rollup":
    case "cube":
      for (const g of item.groups) for (const e of g) f(e);
      break;
    case "groupingSets":
      for (const el of item.elems) forEachGroupExpr(el, f);
      break;
  }
}

// Select is a SELECT. The FROM clause is a left-deep chain: `from` followed by zero or more
// `joins` (empty = single-table). limit caps the result at `limit` rows; offset skips the
// first `offset` rows. Both are non-negative counts, applied after ORDER BY, before projection
// (grammar.md §9); null means the clause is absent.
export type Select = {
  kind: "select";
  // Only attached to the root by prepareStatementWithPlan, never by SQL.
  planRequest?: PlanRequest;
  // SELECT DISTINCT — deduplicate the projected output rows (NULL-safe), applied after
  // ORDER BY and before LIMIT/OFFSET (spec/design/grammar.md §11).
  distinct: boolean;
  // SELECT DISTINCT ON (k, …) — the ON keys, each classified like an ORDER BY key (ordinal, column,
  // or expression; ascending, default NULL placement). Non-empty only with `distinct` set. The
  // planner matches them against the ORDER BY and dedups the sorted rows by them
  // (spec/design/grammar.md §11.1).
  distinctOn: OrderKey[];
  items: SelectItems;
  // The first table reference of the FROM clause, or null for a FROM-less SELECT — the
  // select list evaluates over one virtual zero-column row (spec/design/grammar.md §34).
  from: TableRef | null;
  // The left-deep JOINs after `from` (empty = a single-table SELECT; always empty when
  // `from` is null — joins exist only inside a FROM clause). grammar.md §15.
  joins: JoinClause[];
  filter: Expr | null;
  // GROUP BY grouping terms — a GroupItem per comma-separated term: a plain column set, or the
  // ROLLUP/CUBE/GROUPING SETS forms that expand to multiple grouping sets (spec/design/aggregates.md
  // §12). Empty means no GROUP BY. Every grouping column is a "column"/"qualifiedColumn".
  groupBy: GroupItem[];
  // The HAVING predicate (a boolean filter over the grouped rows), or null. May reference
  // aggregates and grouping keys; evaluated after aggregation, before ORDER BY. HAVING makes a
  // query an aggregate query even with no GROUP BY (spec/design/grammar.md §19).
  having: Expr | null;
  // ORDER BY sort keys, applied left to right; empty means no ORDER BY (grammar.md §10).
  orderBy: OrderKey[];
  limit: RowCount | null;
  offset: RowCount | null;
  // Named windows from a `WINDOW name AS (definition)` clause (spec/design/window.md §5,
  // grammar.ebnf `window_clause`), referenced by `OVER name`. Empty when absent. Resolved by a
  // desugaring pass that rewrites each `OVER name` to its definition before resolution.
  windows: [string, WindowDef][];
  // joinGroup marks the synthesized body of an UNALIASED parenthesized-join FROM item
  // `(a JOIN b ON …)` (spec/design/grammar.md §15): a `SELECT *` over the group's join chain whose
  // inner relation labels stay visible to the enclosing query. Planning appends the join's hidden
  // USING/NATURAL copies after the star columns and records the inner labels' column positions
  // (SelectPlan.group). Never set by a written SELECT; an aliased group is an ordinary derived table.
  joinGroup?: boolean;
  // parenJoin marks the synthesized body of ANY parenthesized-join FROM item, aliased or not
  // (spec/design/grammar.md §15). PostgreSQL plans such a join in its enclosing FROM's namespace, so a
  // LATERAL item (or table function) inside it sees the relations to the join's LEFT; the planner
  // gives the body that view through a lateral fence (Scope.lateralView). Never set by a written
  // SELECT.
  parenJoin?: boolean;
  // tail holds hidden trailing output items, resolved after the select list (`*` included) and
  // appended to its outputs. Set only on a recursive CTE's recursive term with a SEARCH / CYCLE
  // clause, to carry the self-reference's added columns forward (spec/design/recursive-cte.md §9).
  // Never set by a written SELECT.
  tail?: Expr[];
};

// Update is `UPDATE <table> [[AS] alias] SET ... [WHERE ...]`; one with a FROM list is a Merge
// (spec/design/grammar.md §64). Assigning a PRIMARY KEY column re-keys
// the row — the storage key is recomputed and the row moves (see the executor). The WHERE
// expression must resolve to boolean.
export type Update = {
  kind: "update";
  table: string;
  // The target name's source character position — the database qualifier's for `db.t`
  // (spec/design/error-fields.md §10.2).
  tableLoc?: SrcLoc;
  // The optional database qualifier on the target (`UPDATE reports.t SET …`), like TableRef.db
  // (spec/design/attached-databases.md §3). undefined = implicit scope.
  db?: string;
  // The optional target alias (spec/design/grammar.md §64); it replaces the table's name as the
  // qualifier in every clause.
  alias?: string;
  assignments: Assignment[];
  filter: Expr | null;
  // The optional terminal RETURNING clause (spec/design/grammar.md §32): project each matched
  // row's NEW (post-assignment) values. Null = no clause.
  returning: ReturningClause | null;
  // Set only on a generated referential action (constraints.md §6.6), never by the parser: the
  // target rows are gathered by key instead of selected by filter (which is then null), and an ON
  // UPDATE CASCADE takes each row's new FK values from its map.
  fkTarget?: FkKeyedTarget;
};

// Delete is `DELETE FROM <table> [[AS] alias] [WHERE ...]`; one with a USING list is a Merge
// (spec/design/grammar.md §64). No WHERE deletes every row; the WHERE
// expression must resolve to boolean.
// `returning` is the optional terminal RETURNING clause (spec/design/grammar.md §32):
// project each deleted row's OLD values. Null = no clause.
export type Delete = {
  kind: "delete";
  table: string;
  // The target name's source character position — the database qualifier's for `db.t`
  // (spec/design/error-fields.md §10.2).
  tableLoc?: SrcLoc;
  // The optional database qualifier on the target (`DELETE FROM reports.t …`), like TableRef.db
  // (spec/design/attached-databases.md §3). undefined = implicit scope.
  db?: string;
  // The optional target alias, like Update.alias.
  alias?: string;
  filter: Expr | null;
  returning: ReturningClause | null;
  // Set only on a generated referential action (constraints.md §6.6), never by the parser: the
  // target rows are gathered by key instead of selected by filter (which is then null).
  fkTarget?: FkKeyedTarget;
};

// Merge is `MERGE INTO target [[AS] alias] USING source ON condition when_clause+ [RETURNING …]`
// (spec/design/merge.md). The source is carried as the query `SELECT * FROM source_ref` it is
// evaluated as (§3), so CTE references, privileges, and planning see an ordinary query.
//
// It is also a joined `UPDATE … FROM` / `DELETE … USING` (spec/design/grammar.md §64): the MERGE of
// the from list ON its WHERE (TRUE without one) with one unconditional WHEN MATCHED clause. `origin`
// tells them apart.
export type Merge = {
  kind: "merge";
  origin: MergeOrigin;
  table: string;
  // The target name's source character position (spec/design/error-fields.md §10.2).
  tableLoc?: SrcLoc;
  // The optional database qualifier on the target, like Update.db.
  db?: string;
  // The optional target alias (AS optional — merge.md §1); it replaces the table's name as the
  // target's qualifier.
  alias?: string;
  // `SELECT * FROM source_ref` (merge.md §3).
  source: QueryExpr;
  // The source relation's label: its alias, else its table / view / CTE / function name. null for
  // an unaliased derived table, whose columns are reachable only bare (merge.md §2).
  sourceLabel: string | null;
  // The join condition.
  on: Expr;
  // The WHEN clauses in written order (at least one).
  clauses: MergeClause[];
  // The optional terminal RETURNING clause (merge.md §7).
  returning: ReturningClause | null;
};

// MergeOrigin is the statement a Merge was written as. For "update" and "delete" a target row matched
// by several source rows is changed once, by the first matched pair; RETURNING `*` lists the target's
// columns first; every label of the source list differs from the target's; and EXPLAIN's root is
// `Update <table>` / `Delete <table>` (spec/design/grammar.md §64).
export type MergeOrigin = "merge" | "update" | "delete";

// Truncate is `TRUNCATE [TABLE] [ONLY] name [*] [, …] [RESTART | CONTINUE IDENTITY] [CASCADE |
// RESTRICT]` (spec/design/grammar.md §65). ONLY and `*` mean nothing and are not kept.
export type Truncate = {
  kind: "truncate";
  targets: TruncateTarget[];
  restartIdentity: boolean;
  cascade: boolean;
};

// TruncateTarget is one listed table: its optional database qualifier (undefined = implicit scope)
// and its name's source character position (spec/design/error-fields.md §10.2).
export type TruncateTarget = { db?: string; table: string; tableLoc?: SrcLoc };

// MergeMatch is which joined rows a WHEN clause applies to (merge.md §4): "matched" — a target row
// the join condition pairs with a source row; "notMatchedByTarget" — a source row no target row
// matched; "notMatchedBySource" — a target row no source row matched.
export type MergeMatch = "matched" | "notMatchedByTarget" | "notMatchedBySource";

// MergeClause is one `WHEN [NOT] MATCHED [BY …] [AND condition] THEN action` clause.
export type MergeClause = {
  match: MergeMatch;
  condition: Expr | null;
  action: MergeAction;
};

// MergeAction is a WHEN clause's action (merge.md §4). An INSERT's `DEFAULT VALUES` is `values`
// empty and `columns` [] (as for INSERT); a `values` slot null is `DEFAULT`.
export type MergeAction =
  | { kind: "update"; assignments: Assignment[] }
  | { kind: "delete" }
  | {
      kind: "insert";
      columns: string[] | null;
      columnLocs: SrcLoc[];
      overriding: Overriding | null;
      values: (Expr | null)[];
    }
  | { kind: "doNothing" };

// A DML RETURNING clause. oldAlias / newAlias are the optional PostgreSQL-18
// `WITH (OLD AS o, NEW AS n)` row-version aliases; aliasing a version hides its standard qualifier
// (spec/design/grammar.md §32).
export type ReturningClause = {
  oldAlias: string | null;
  newAlias: string | null;
  items: SelectItems;
};

// Begin/Commit/Rollback are the explicit transaction-control statements (grammar.md §27,
// transactions.md §4.2). Begin's `writable` is the *requested* access mode: true READ WRITE,
// false READ ONLY (a write inside → 25006), null unspecified — which defaults to READ WRITE on
// a normal handle and READ ONLY on a read-only handle (api.md §2.1). A nested BEGIN is 25001; a
// COMMIT/ROLLBACK with no open block is a no-op success.
export type Begin = { kind: "begin"; writable: boolean | null };
export type Commit = { kind: "commit" };
export type Rollback = { kind: "rollback" };
// Savepoint is SAVEPOINT name / RELEASE [SAVEPOINT] name / ROLLBACK [TRANSACTION|WORK] TO [SAVEPOINT]
// name (transactions.md §11, grammar.md §27). `name` is the identifier (folded unless quoted). Outside
// a block every form is 25P01. "define" marks the block's state; "release" forgets the newest
// savepoint of the name and every later one, keeping their changes; "rollbackTo" restores the state
// it marked, destroys every later savepoint but keeps it, and clears a failed block.
export type SavepointOp = "define" | "release" | "rollbackTo";
export type Savepoint = { kind: "savepoint"; op: SavepointOp; name: string };

// Explain is `EXPLAIN [ANALYZE] <statement>` — render the planner's chosen plan for the inner
// statement instead of running it (spec/design/explain.md). `analyze` false ⇒ plain EXPLAIN: the plan
// is rendered WITHOUT executing the inner statement; true ⇒ EXPLAIN ANALYZE: the inner runs and its
// actual accrued cost + row count are reported. `inner` is the wrapped statement, restricted by the
// parser to a query (SELECT / set operation / WITH, including writable WITH) or DML —
// never DDL, transaction control, or a nested EXPLAIN (42601).
export type Explain = {
  kind: "explain";
  analyze: boolean;
  verbose: boolean;
  costs: boolean;
  lane: boolean;
  inner: Statement;
};

// SetOpKind is the set operator (spec/design/grammar.md §25).
export type SetOpKind = "union" | "intersect" | "except";

// QueryExpr is the operand of a set operation (spec/design/grammar.md §25): a single SELECT core, a
// nested set operation (so a chain like `a UNION b INTERSECT c` forms a tree), or a nested WITH
// clause (spec/design/cte.md §7).
export type QueryExpr = Select | SetOp | WithExpr;

// WithExpr is a nested `WITH … query_expr` (spec/design/cte.md §7): the CTE list `ctes` (forward-only
// visibility; self-referencing when `recursive`) prefixing the inner query expression `body`, in a
// subquery / derived-table / CTE-body position — as opposed to the top-level WithQuery (which may
// prefix a data-modifying primary). The CTEs are visible only within `body` (and to each other),
// layered over the enclosing statement's visible CTE bindings (cte.md §7). A
// data-modifying CTE here is rejected at planning (0A000 — PostgreSQL restricts a DML-WITH to the
// statement top level).
export type WithExpr = {
  kind: "withExpr";
  ctes: Cte[];
  recursive: boolean;
  body: QueryExpr;
};

// SetOp combines two query expressions (spec/design/grammar.md §25). `all` is the ALL (multiset)
// flag — false is the deduplicating default. The optional trailing ORDER BY / LIMIT / OFFSET apply
// to the WHOLE combined result and live on the outermost node only (an operand carries none — a
// deferred narrowing); orderBy keys resolve against the output column names (the left operand's).
// Precedence is handled by the parser: INTERSECT binds tighter than UNION/EXCEPT (left-associative).
export type SetOp = {
  kind: "setOp";
  op: SetOpKind;
  all: boolean;
  lhs: QueryExpr;
  rhs: QueryExpr;
  orderBy: OrderKey[];
  limit: RowCount | null;
  offset: RowCount | null;
};

// CteBody is the body of a CTE, or the WITH-prefixed primary statement (spec/design/writable-cte.md):
// an ordinary query expression (a SELECT or set operation), or a DATA-MODIFYING statement (a writable
// CTE — INSERT/UPDATE/DELETE/MERGE). The variants are already disjoint by their `kind` tags
// (Select/SetOp vs insert/update/delete/merge), so the union needs no extra wrapper.
// `cteBodyAsQuery` returns the query expression for a plain body (used by the recursive-CTE analysis
// and the pure-query WITH path);
// `cteBodyIsDataModifying` reports whether a body is an INSERT/UPDATE/DELETE/MERGE.
export type CteBody = QueryExpr | Insert | Update | Delete | Merge;

// cteBodyAsQuery returns the query expression if `body` is a plain query, else null (a
// data-modifying body). Only a query body can be a recursive UNION shape (writable-cte.md §3).
export function cteBodyAsQuery(body: CteBody): QueryExpr | null {
  return body.kind === "select" || body.kind === "setOp" || body.kind === "withExpr" ? body : null;
}

// cteBodyIsDataModifying reports whether `body` is a data-modifying statement
// (INSERT/UPDATE/DELETE/MERGE).
export function cteBodyIsDataModifying(body: CteBody): boolean {
  return (
    body.kind === "insert" ||
    body.kind === "update" ||
    body.kind === "delete" ||
    body.kind === "merge"
  );
}

// Cte is one common table expression in a WITH list (spec/design/cte.md). A named, statement-local
// relation backed by a query or (spec/design/writable-cte.md) a data-modifying statement. `columns`
// is the optional column-rename list (renames the body's output columns left to right; a count
// mismatch with MORE aliases is 42P10). `materialized` is the explicit evaluation hint: true =
// MATERIALIZED, false = NOT MATERIALIZED, null = PostgreSQL's default (inline a single-reference CTE,
// materialize a multi-reference one — cost.md §3; a data-modifying CTE is always materialized, the
// hint inert). The body is a cte_body. `search` / `cycle` are a recursive CTE's optional SEARCH /
// CYCLE clauses (spec/design/recursive-cte.md §9).
export type Cte = {
  name: string;
  columns: string[] | null;
  materialized: boolean | null;
  body: CteBody;
  search: SearchClause | null;
  cycle: CycleClause | null;
};

// SearchClause is a recursive CTE's `SEARCH { DEPTH | BREADTH } FIRST BY col, … SET seq_col`
// (spec/design/recursive-cte.md §9): adds the ordering column setColumn — a record[] path for
// depth-first, a record of (depth, cols) for breadth-first. loc is the SEARCH keyword.
export type SearchClause = {
  breadthFirst: boolean;
  columns: string[];
  setColumn: string;
  loc?: SrcLoc;
};

// CycleClause is a recursive CTE's `CYCLE col, … SET mark_col [TO value DEFAULT default] USING
// path_col` (spec/design/recursive-cte.md §9): adds the cycle mark column and the record[] path
// column, and stops expanding a row whose mark is the value. markValue / markDefault are the written
// constants (null for the TRUE / FALSE defaults). loc is the CYCLE keyword.
export type CycleClause = {
  columns: string[];
  markColumn: string;
  markValue: Expr | null;
  markDefault: Expr | null;
  pathColumn: string;
  loc?: SrcLoc;
};

// WithQuery is a top-level statement prefixed by a WITH clause (spec/design/cte.md). `ctes` is the
// non-empty list of common table expressions (each visible to later CTEs and to `body`); `body` is
// the main statement — a query, or (spec/design/writable-cte.md) a data-modifying INSERT/UPDATE/DELETE
// primary. Built only when a WITH is present — a plain query stays `Select`/`SetOp`, so those paths
// are untouched (the SetOp precedent). `recursive` is the WITH RECURSIVE flag
// (spec/design/recursive-cte.md): a flag on the whole list that ENABLES a CTE to reference itself
// (lifting the forward-only 42P01); a CTE that does not reference itself is still an ordinary
// non-recursive CTE.
export type WithQuery = {
  kind: "with";
  ctes: Cte[];
  body: CteBody;
  recursive: boolean;
};

// Analyze is `ANALYZE table [(column, ...)]` (spec/design/statistics.md). An empty columns array
// means all columns. ANALYZE is a transactional write even though it only derives catalog
// statistics from existing rows.
export type Analyze = {
  kind: "analyze";
  name: string;
  db?: string;
  columns: string[];
};

// CreateView is `CREATE [OR REPLACE] VIEW [IF NOT EXISTS] [db.]name [(col, …)] AS subquery_expr`
// (spec/design/views.md §1/§1.2, grammar.md §54). `body` is the canonical token text of the body
// (format.md *Check-expression text*) — the definition before `*` freezing; the executor parses it
// again on its own, so every token position the planner trace records is relative to the stored text.
export type CreateView = {
  kind: "createView";
  name: string;
  db?: string;
  orReplace: boolean;
  ifNotExists: boolean;
  columns: string[] | null;
  body: string;
  // The source character positions (SrcLoc) of the body's tokens in the statement text, index-aligned
  // with lex(body) (its eof gets the position just past the body), so validating the body reports
  // positions into the text the host wrote (spec/design/error-fields.md §10.1). Empty when the
  // statement was itself stored text.
  bodyLocs: SrcLoc[];
  // A trailing `WITH [CASCADED | LOCAL] CHECK OPTION` (views.md §15.6); bare `WITH CHECK OPTION` is
  // "cascaded".
  checkOption: CheckOption | null;
  // `CREATE TEMP | TEMPORARY VIEW` (views.md §10, temp-tables.md §14).
  temporary: boolean;
  // The `WITH ( name [= value], … )` view options after the column list (views.md §16), unvalidated.
  options: ViewOption[];
  // `CREATE MATERIALIZED VIEW` (spec/design/materialized-views.md §2).
  materialized: boolean;
  // A materialized view's trailing `WITH [NO] DATA` (true for `WITH DATA` or none).
  withData: boolean;
};

// RefreshMatView is `REFRESH MATERIALIZED VIEW [CONCURRENTLY] [db.]name [WITH [NO] DATA]`
// (spec/design/materialized-views.md §3.2).
export type RefreshMatView = {
  kind: "refreshMatView";
  name: string;
  db?: string;
  concurrently: boolean;
  withData: boolean;
};

// ViewOption is one `name [= value]` entry of a view option list (views.md §16). The name is folded
// as an identifier; the value keeps its spelling, null when absent. The executor validates both.
export type ViewOption = { name: string; value: string | null };

// ViewEdit is one non-rename ALTER VIEW action (views.md §16).
export type ViewEdit =
  | { kind: "setDefault"; column: string; default: DefaultDef }
  | { kind: "dropDefault"; column: string }
  | { kind: "setOptions"; options: ViewOption[] }
  | { kind: "resetOptions"; names: string[] };

// CheckOption is a view's check option (spec/design/views.md §15.6).
export type CheckOption = "local" | "cascaded";

// AlterView is `ALTER VIEW [IF EXISTS] [db.]name RENAME …` (spec/design/views.md §7.1). `ALTER TABLE v
// RENAME …` on a view executes the same rename.
export type AlterView = {
  kind: "alterView";
  name: string;
  db?: string;
  ifExists: boolean;
  action:
    | { kind: "renameTo"; newName: string }
    | { kind: "renameColumn"; oldName: string; newName: string }
    | { kind: "edits"; edits: ViewEdit[] };
  // `ALTER MATERIALIZED VIEW` (spec/design/materialized-views.md §9).
  materialized: boolean;
};

// DropView is `DROP VIEW [IF EXISTS] name [, …] [CASCADE | RESTRICT]` (spec/design/views.md §1).
// Each name may carry a database qualifier. `cascade` only changes the error a dependent view raises
// (0A000 instead of 2BP01, §6).
export type DropView = {
  kind: "dropView";
  names: { db: string | undefined; name: string }[];
  ifExists: boolean;
  cascade: boolean;
  // `DROP MATERIALIZED VIEW` (spec/design/materialized-views.md §9).
  materialized: boolean;
};

// Statement is a parsed top-level statement. A lone SELECT stays `Select`; `SetOp` appears only
// when at least one set operator is present, and `With` only when a WITH prefix is present, so the
// plain-query path and host API are untouched.
export type Statement =
  | Analyze
  | CreateTable
  | DropTable
  | CreateIndex
  | DropIndex
  | Reindex
  | CreateType
  | AlterType
  | DropType
  | CreateDomain
  | AlterDomain
  | DropDomain
  | CreateFunction
  | DropFunction
  | AlterFunction
  | CreateOperator
  | DropOperator
  | CreateAggregate
  | DropAggregate
  | CreateCast
  | DropCast
  | CreateSequence
  | AlterSequence
  | AlterTable
  | DropSequence
  | CreateView
  | DropView
  | AlterView
  | RefreshMatView
  | Insert
  | Select
  | SetOp
  | WithQuery
  | Update
  | Delete
  | Merge
  | Truncate
  | Begin
  | Commit
  | Rollback
  | Savepoint
  | Explain;

// A LIMIT / OFFSET count (spec/design/grammar.md §9): a non-negative integer literal (param === 0),
// or the bind parameter $param (1-based), typed i64 and read at plan time from the bound value —
// NULL is no limit / offset 0, a negative value is 2201W / 2201X.
export interface RowCount {
  value: bigint;
  param: number;
}
