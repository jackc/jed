// Public entry point of the TypeScript core (CLAUDE.md §2): a downstream consumer of
// /spec, the canonical source of truth. Runs natively on modern Node via type-stripping
// — no build step. i64 is exact (uniform bigint); the on-disk format is byte-identical
// to the Rust and Go cores (CLAUDE.md §8).

// SUPPORTED_CAPABILITIES lists the capabilities this core implements (spec/conformance:
// the gating axis). The harness runs a corpus file iff every capability in the file's
// `# requires:` header is in this set. Identical to the Rust/Go cores — full parity.
export const SUPPORTED_CAPABILITIES: readonly string[] = [
  // CREATE TABLE with typed columns + single-column PRIMARY KEY.
  "ddl.create_table",
  "ddl.primary_key",
  // Table-level PRIMARY KEY (a, b, ...) — composite keys (constraints.md §3).
  "ddl.composite_primary_key",
  "ddl.composite_key",
  "ddl.check",
  // FOREIGN KEY constraints — referential integrity enforced at every write, 23503; referenced
  // columns must be a parent PK/UNIQUE set (42830); persisted (format_version 11)
  // (constraints.md §6, grammar.md §43).
  "ddl.foreign_key",
  "ddl.foreign_key_child_index",
  "ddl.foreign_key_match_full",
  "ddl.constraint_name_schema",
  "ddl.foreign_key_cross_type",
  // CREATE TABLE IF NOT EXISTS — the idempotent form (persistent and TEMP): a taken relation name
  // is a no-op success rather than 42P07, decided before any column work (grammar.md §13).
  "ddl.create_table_if_not_exists",
  // CREATE INDEX IF NOT EXISTS name — a taken relation name is a no-op success rather than 42P07,
  // decided after the definition validates and before the build (grammar.md §30, indexes.md §1).
  "ddl.create_index_if_not_exists",
  "ddl.reindex",
  // DROP TABLE — remove a table (definition + rows) from the catalog (grammar.md §13).
  "ddl.drop_table",
  // DROP TABLE IF EXISTS — the idempotent form: a missing table is a no-op success rather
  // than 42P01 (a non-table relation is still the 42809 wrong-object-type) (grammar.md §13).
  "ddl.drop_table_if_exists",
  // DROP TABLE a, b [CASCADE | RESTRICT] — multi-table (two-phase / all-or-nothing, repeated name
  // deduplicated) + the FK-dependency mode: RESTRICT (default) refuses an external FK dependent
  // (2BP01), CASCADE drops it; a FK within the drop set never blocks (grammar.md §13).
  "ddl.drop_table_multi",
  // CREATE [TEMP|TEMPORARY] TABLE + DROP — session-local temporary tables that make zero writes to the
  // database file (held in a per-session temp snapshot outside the serialized catalog, no
  // format_version change). Full CRUD + PK/UNIQUE/CHECK/NOT NULL/DEFAULT, dropped at session close,
  // preclude-overlaps (42P07), standalone CREATE INDEX / DROP INDEX (the index in the temp snapshot,
  // gated by the same allow_temp_ddl), serial/IDENTITY columns (the OWNED sequence lives in the temp
  // snapshot — zero file writes — and is auto-dropped with the table), and composite-typed columns
  // (resolved against the persistent type catalog; DROP TYPE of a referenced type is 2BP01), and
  // FOREIGN KEYs among the session's temp tables (an FK crossing to or from a persistent table is
  // 42P16). Collated columns on a temp table are deferred 0A000 (spec/design/temp-tables.md §8). Gate
  // session.allow_temp_ddl; storage budget resource.temp_budget.
  "ddl.temp_table",
  "ddl.temp_on_commit",
  // CREATE TABLE … AS query [WITH [NO] DATA] (spec/design/create-table-as.md), with a data-modifying
  // WITH in its query, its SELECT … INTO spelling, and EXPLAIN of it.
  "ddl.create_table_as",
  "ddl.create_table_as_writable_with",
  "ddl.select_into",
  "ddl.explain_create_table_as",
  // CREATE INDEX / DROP INDEX — non-unique secondary indexes, maintained on every write
  // and used to bound SELECT scans (spec/design/indexes.md, grammar.md §30).
  "ddl.secondary_index",
  "ddl.unique",
  // Expression index keys — CREATE [UNIQUE] INDEX ON t (expr); validated immutable at create,
  // maintained per row, enforced for UNIQUE, matched by the planner (spec/design/indexes.md §1).
  "ddl.index_expr",
  // Partial indexes — CREATE [UNIQUE] INDEX ON t (keys) WHERE predicate; only qualifying rows
  // indexed/constrained, persisted (format_version 27) (spec/design/indexes.md §9).
  "ddl.index_partial",
  // GIN inverted indexes — CREATE INDEX ... USING gin over an integer-element array column;
  // built + maintained on every write, persisted (format_version 13). The query-side planner
  // bound is query.gin_scan. spec/design/gin.md
  "ddl.gin_index",
  "ddl.gin_multi_column",
  // GiST indexes — CREATE INDEX ... USING gist over a range column (range_ops); the on-disk R-tree
  // (pages 5/6, format_version 20). Query-side bound is query.gist_scan. spec/design/gist.md GX1
  "ddl.gist_index",
  "ddl.gist_index_expr",
  "ddl.gist_partial_index",
  "ddl.gist_multicolumn_index",
  // GiST scalar `=` opclass (the in-core btree_gist, spec/design/gist.md GX2): CREATE INDEX …
  // USING gist over a fixed-width keyable scalar column; bounds are [min,max] over the
  // order-preserving key encoding. The query-side planner bound is query.gist_scalar_scan.
  "ddl.gist_scalar_index",
  // EXCLUDE constraints (spec/design/gist.md §7, GX3): EXCLUDE [USING gist] (col WITH op, …),
  // backed by a multi-column GiST index; the conjunction probe traps 23P01 at INSERT/UPDATE, with
  // the NULL rule + end-state semantics. format_version 21.
  "ddl.exclusion_constraint",
  // The partial EXCLUDE … WHERE (predicate) form (gist.md §7.1) and EXCLUDE USING btree — the
  // all-= exclusion on an ordered, non-unique index (§7.2); ON CONFLICT arbitrating exclusion
  // constraints (upsert.md §2). format_version 45.
  "ddl.exclusion_partial",
  "ddl.exclusion_btree",
  "dml.insert_on_conflict_exclusion",
  // Composite (row) types — CREATE TYPE / DROP TYPE, persisted (format_version 9); composite
  // columns/values are a later slice (spec/design/composite.md).
  "types.composite",
  // Enum types — CREATE TYPE … AS ENUM, ALTER TYPE … ADD VALUE, the stable sort key, and the enum
  // support functions (spec/design/enum.md, format_version 57).
  "types.enum",
  "types.bpchar",
  // numeric(p,s) scales -1000..1000 independent of p (decimal.md §2, format_version 61).
  "types.decimal_signed_scale",
  "types.domain",
  // DROP TYPE / DROP DOMAIN dependencies from stored expressions (composite.md §7).
  "ddl.type_expression_dependencies",
  "func.enum_support",
  // The bare row constructor (a, b, …) — the implicit-ROW spelling (composite.md §1).
  "types.composite_bare_row",
  // A ROW(…) expression assigned to a composite column coerces field-by-field (composite.md §12).
  "types.composite_row_assign",
  // The runtime composite casts (composite.md §8): composite → text, runtime text → composite, and
  // the structural ROW(…)::type cast.
  "cast.composite",
  // A non-NULL DEFAULT on a composite column, kept as an expression default (composite.md §12,
  // format_version 44).
  "ddl.composite_default",
  "types.array",
  "types.array_bounds",
  // Array element subscript a[i] — 1-based, OOB/NULL → NULL, non-array base 42804 (array.md §6).
  "expr.array_subscript",
  // Multidimensional array values + custom lower bounds (array.md §12).
  "types.array_multidim",
  // Array slices a[m:n] (array.md §6) — sub-array reads, renumbered to lower bound 1.
  "expr.array_slice",
  // Array-of-composite element types (array.md §12 AC1) — a composite is a first-class array
  // element type (addr[]); the per-element compare routes through the composite total order.
  "types.array_composite",
  // The three array-involving casts (array.md §7): array → text (array_out), runtime text → T[]
  // (array_in per row), and element-wise array → other-element-array (each element through the
  // scalar cast, for the casts.toml-admitted element pairs). array → text is explicit-only.
  "cast.array",
  // A composite type with an array-typed field (array.md §12 — the mirror nesting) — the catalog
  // composite-type entry gains a code-15 array field; the codec/comparison/text-I/O recurse.
  "types.composite_array_field",
  "types.composite_range_field",
  // Anonymous record columns of derived relations (composite.md §1) — a ROW(…) or record[] column
  // of a CTE / derived table / VALUES list / recursive CTE; never stored (42P16 for a view/CTAS).
  "types.record_column",
  // Range types (ranges.md) — the six built-in PG range types as a structural type over a scalar
  // element (R0–R2): the '[1,5)' literal/cast, the value codec (type_code 17, format_version 15),
  // range_out, discrete canonicalization, empty normalization, IS NULL. Comparison + the
  // constructor/operator surface land in R3 / RF1–RF4.
  "types.range",
  // json/jsonb literal-only surface (J0, spec/design/json.md §12): json_in/out + jsonb_in/out +
  // the '…'::json / '…'::jsonb literal cast + jsonb_out canonicalization. No storable column yet
  // (a json/jsonb column is 0A000 until J1).
  "types.jsonb_literal",
  // Storable jsonb column (J1) — canonical tagged-node value body (type_code 19), format_version
  // 19, golden jsonb_table.jed; a bare string literal adapts; spills via the large-value path.
  "types.jsonb",
  // Storable json column (J1b) — verbatim text value body (type_code 18), golden json_table.jed.
  "types.json",
  // jsonb comparison/ordering (J2) — PG total btree order driving =/<>/</<=/>/>=/ORDER BY/
  // DISTINCT/GROUP BY; json non-comparable → 42883 (spec/design/json.md §5).
  "types.jsonb_compare",
  // The JSON cast matrix (J3) — runtime json↔jsonb, json/jsonb→text, text→json/jsonb
  // (spec/design/json.md §6.1).
  "types.json_casts",
  // The jsonpath scalar type (P1a, spec/design/jsonpath.md): a first-class type (reserved type
  // code 20) built from a '…'::jsonpath / jsonpath '…' literal, compiled at resolve and rendered
  // to its canonical normalized form. A jsonpath value is NOT comparable → 42883. A valid-PG $name
  // / datetime method is a deferred 0A000; a malformed path literal is 42601.
  "types.jsonpath",
  // A storable jsonpath (format v75, jsonpath.md §1): a jsonpath column, jsonpath[] column, composite
  // field and domain base hold the path's canonical text, stored as a json value is; golden
  // jsonpath_table.jed.
  "types.jsonpath_storable",
  // The jsonpath query functions (P2) — jsonb_path_exists / jsonb_path_query / jsonb_path_query_first
  // / jsonb_path_query_array (jsonpath.md §5).
  "func.jsonb_path",
  // jsonpath filter expressions `?(predicate)` + the `@?` exists operator (P1b, jsonpath.md §4/§6):
  // a filter step keeps items whose predicate is definitely TRUE (3-valued Kleene connectives,
  // existential comparison); `jsonb @? jsonpath` is jsonb_path_exists. like_regex stays deferred
  // 0A000.
  "expr.jsonpath_filter",
  // jsonpath top-level predicates + jsonb_path_match + the `@@` operator (P1b/P2, jsonpath.md §6):
  // a jsonpath body can be a boolean predicate (`$.a == 1`) producing a single boolean item;
  // `jsonb_path_match` / `jsonb @@ jsonpath` returns it (22038 if not exactly one boolean item).
  "expr.jsonpath_match",
  // jsonpath item methods (.type()/.size()/.double()/…/.keyvalue(), jsonpath.md §3.1).
  "expr.jsonpath_methods",
  // jsonpath arithmetic (`+ - * / %`, unary `+ -`) and parenthesized expressions (jsonpath.md §3.2).
  "expr.jsonpath_arith",
  // jsonpath variables: the jsonb_path_* `vars`/`silent` arguments, the `_tz` functions, and the
  // SQL/JSON `PASSING` clause (jsonpath.md §5, json-sql-functions.md §5.4).
  "expr.jsonpath_vars",
  // jsonpath predicates — `exists`, `like_regex` (+ flags), `starts with`, `is unknown` (jsonpath.md
  // §4.3–§4.4).
  "expr.jsonpath_predicates",
  // The jsonpath any-level accessor `.**` with its level bounds (jsonpath.md §3.3).
  "expr.jsonpath_any",
  // jsonb accessor operators (J4) — `->` `->>` `#>` `#>>` (json-sql-functions.md §1).
  "func.jsonb_access",
  // jsonb containment / key-existence (J5) — `@>` `<@` `?` `?|` `?&` (json-sql-functions.md §1).
  "func.jsonb_contains",
  // jsonb mutation operators (J6) — `||` `-` `#-` (json-sql-functions.md §1).
  "func.jsonb_mutate",
  // json/jsonb introspection + processing functions (B1) — json[b]_typeof / _array_length /
  // _strip_nulls / jsonb_pretty (json-sql-functions.md §2).
  "func.json_processing",
  // json/jsonb single-column SRFs (B2) — jsonb_array_elements[_text] / json[b]_object_keys
  // (json-sql-functions.md §3).
  "func.json_srf",
  // json/jsonb two-column SRFs (B3) — jsonb_each / jsonb_each_text (json-sql-functions.md §3); the
  // C0 multi-column synthetic table.
  "func.json_each",
  // the verbatim-json accessors + SRFs — the json overloads of -> ->> #> #>> and
  // json_array_elements[_text] / json_each[_text] (json.md §4, json-sql-functions.md §1/§3).
  "func.json_verbatim",
  // The FROM-clause column-definition list `AS t(col type, …)` (C0, json-table.md §1) — the typed
  // output columns a record-returning function declares; the shared parseFieldDefList body.
  "func.coldeflist",
  "func.unnest_record",
  // json[b]_to_record / json[b]_to_recordset (R1, json-table.md §2) — the record-returning functions
  // that map a JSON object's members to the C0 col-def-list columns by name + coerce.
  "func.json_record",
  // json[b]_populate_record / json[b]_populate_recordset (R2, json-table.md §2) — like the R1 record
  // functions but the column shape comes from the COMPOSITE TYPE of the (typically NULL) first argument.
  "func.json_populate",
  // to_jsonb(anyelement) — the JSON image of a value (B1 builder subset, json-sql-functions.md §2).
  "func.to_jsonb",
  // to_json + json[b]_build_array / json[b]_build_object (B1, json-sql-functions.md §2) — the
  // json/jsonb construction builders over the same JSON-image conversion (row_json.ts).
  "func.json_builders",
  // row_to_json(record [, pretty]) — a composite as a json object (json-sql-functions.md §2.2).
  "func.row_to_json",
  "query.whole_row",
  // jsonb_set / jsonb_insert (json-sql-functions.md §2) — the jsonb path-mutation builders, resolved
  // by name (not in the catalog): a text[] path of object keys / array indices, STRICT.
  "func.json_set",
  // jsonb_set_lax (json-sql-functions.md §2) — jsonb_set with a null_value_treatment for a SQL NULL
  // value, resolved by name like jsonb_set.
  "func.json_set_lax",
  // json_object / jsonb_object (json-sql-functions.md §2) — object builders from text array(s),
  // resolved by name (not in the catalog): one text[] of alternating keys/values, or two text[].
  "func.json_object",
  // json[b]_agg / json[b]_agg_strict (B4) — the JSON-array aggregate builders (json-sql-functions.md
  // §4). Aggregate a group's values into one JSON array via the to_jsonb element kernel.
  "func.json_agg",
  // json[b]_object_agg[_unique] (B4) — the JSON-object aggregate builders (json-sql-functions.md §4).
  // Aggregate a group's (key, value) pairs into one JSON object; _unique errors 22030 on a dup key.
  "func.json_object_agg",
  // regr_r2(Y, X) — the square of the correlation coefficient (aggregates.md §23).
  "func.regr_r2",
  // regr_intercept(Y, X) — the least-squares intercept (aggregates.md §23).
  "func.regr_intercept",
  // regr_slope(Y, X) — the least-squares slope (aggregates.md §23).
  "func.regr_slope",
  // regr_sxy(Y, X) — the sum of products of the deviations (aggregates.md §23).
  "func.regr_sxy",
  // regr_syy(Y, X) — the sum of squared deviations of Y (aggregates.md §23).
  "func.regr_syy",
  // regr_sxx(Y, X) — the sum of squared deviations of X (aggregates.md §23).
  "func.regr_sxx",
  // regr_avgy(Y, X) — the mean of Y over the non-NULL pairs (aggregates.md §23).
  "func.regr_avgy",
  // regr_avgx(Y, X) — the mean of X over the non-NULL pairs (aggregates.md §23).
  "func.regr_avgx",
  // regr_count(Y, X) — the number of non-NULL pairs (aggregates.md §23).
  "func.regr_count",
  // corr(Y, X) — the correlation coefficient (aggregates.md §23).
  "func.corr",
  // covar_samp(Y, X) — the sample covariance (aggregates.md §23).
  "func.covar_samp",
  // covar_pop(Y, X) — the population covariance; exact over integer/decimal (aggregates.md §23).
  "func.covar_pop",
  // stddev(x) — the alias of stddev_samp (aggregates.md §23).
  "func.stddev",
  // stddev_samp(x) — the sample standard deviation (aggregates.md §23).
  "func.stddev_samp",
  // stddev_pop(x) — the population standard deviation (aggregates.md §23).
  "func.stddev_pop",
  // variance(x) — the alias of var_samp (aggregates.md §23).
  "func.variance",
  // var_samp(x) — the sample variance (aggregates.md §23).
  "func.var_samp",
  // var_pop(x) — the population variance; exact over integer/decimal (aggregates.md §23).
  "func.var_pop",
  // string_agg(value, delimiter) — the non-NULL values joined (aggregates.md §23).
  "func.string_agg",
  // array_agg(x) — the inputs as an array, or stacked arrays (aggregates.md §23).
  "func.array_agg",
  // bit_xor(integer) — the bitwise XOR of the non-NULL inputs (aggregates.md §23).
  "func.bit_xor",
  // bit_or(integer) — the bitwise OR of the non-NULL inputs (aggregates.md §23).
  "func.bit_or",
  // bit_and(integer) — the bitwise AND of the non-NULL inputs (aggregates.md §23).
  "func.bit_and",
  // every(boolean) — the SQL-standard spelling of bool_and (aggregates.md §23).
  "func.every",
  // bool_or(boolean) — TRUE iff some non-NULL input is TRUE (aggregates.md §23).
  "func.bool_or",
  // bool_and(boolean) — TRUE iff every non-NULL input is TRUE (aggregates.md §23).
  "func.bool_and",
  // The IS JSON predicate (S1) — expr IS [NOT] JSON [VALUE|SCALAR|ARRAY|OBJECT] [(WITH|WITHOUT)
  // UNIQUE [KEYS]], the SQL/JSON well-formedness test (json-sql-functions.md §5).
  "expr.is_json",
  // The SQL/JSON constructors (S1) — JSON(text [(WITH|WITHOUT) UNIQUE [KEYS]]), JSON_SCALAR(v),
  // JSON_SERIALIZE(json|jsonb) (json-sql-functions.md §5).
  "func.json_ctor",
  // The SQL/JSON query functions (S2) — JSON_EXISTS / JSON_VALUE / JSON_QUERY, the keyword-led
  // primaries that compile a jsonpath, evaluate it over a context item, and apply per-function
  // semantics (existence / a single scalar / a json value) with RETURNING/wrapper/quotes/ON
  // EMPTY/ON ERROR sub-clauses (json-sql-functions.md §5).
  "expr.json_query_fns",
  "expr.json_behavior_default",
  // JSON_TABLE with the default plan (T1, json-table.md §3): COLUMNS, FOR ORDINALITY, EXISTS, NESTED.
  "func.json_table",
  // Range accessor functions RF1 (range-functions.md §1): the polymorphic anyrange resolution +
  // the seven STRICT readers lower/upper/isempty/lower_inc/upper_inc/lower_inf/upper_inf.
  "func.range_accessors",
  // Range constructor functions RF2 (range-functions.md §2): the six range constructors
  // i32range/i64range/numrange/tsrange/tstzrange/daterange (plus int4range/int8range aliases) in the
  // 2-arg (lo, hi) and 3-arg (lo, hi, bounds) forms; a NULL bound is an infinite bound (non-strict).
  "func.range_constructors",
  // Range boolean operators RF3 (range-functions.md §3): @> <@ && (shared with arrays, + the range
  // @> element / element <@ range overloads) and the range-only << >> &< &> -|-, each
  // anyrange<op>anyrange → boolean; STRICT, definite boolean, same-element-type operands.
  "func.range_operators",
  // Range set operators RF4 (range-functions.md §4): + union, * intersection, - difference (the
  // arithmetic tokens, dispatched by range operand) and range_merge, each anyrange<op>anyrange →
  // anyrange; STRICT; + and - raise 22000 on a non-contiguous result, * and range_merge never error.
  "func.range_set_operators",
  // Array function/operator surface AF1 (array-functions.md): the polymorphic anyarray/anyelement
  // resolution + introspection (array_ndims/length/lower/upper/cardinality/dims) + builders
  // (array_append/prepend/cat).
  "func.array",
  // The anycompatible widening of the array builders, search/edit functions, and `||`
  // (array-functions.md §2.1): ELEM binds to the common type of the arguments.
  "func.array_compatible",
  // Regex scalar functions (regex.md §8): regexp_replace → text and regexp_match → text[], over the
  // same Pike VM as the operators; the first text- and text[]-returning scalar functions.
  "func.regexp_replace",
  "func.regexp_match",
  // Oracle-compat regex scalar functions (regex.md §8b): regexp_like → boolean, regexp_count →
  // integer, regexp_substr → text, regexp_instr → integer, over the same Pike VM.
  "func.regexp_like",
  "func.regexp_count",
  "func.regexp_substr",
  "func.regexp_instr",
  "func.regexp_split_to_array",
  // The regex substring(text, text) / SUBSTRING(x FROM pattern) (regex.md §8e).
  "func.substring_regex",
  "func.substring_similar",
  // The array <-> text conversions (array-functions.md §15).
  "func.array_to_string",
  "func.string_to_array",
  "func.regexp_matches",
  "func.regexp_split_to_table",
  // Array function surface AF3 (array-functions.md §9): the polymorphic SRF unnest(anyarray) — a
  // FROM-clause row source expanding an array into one row per element (functions.md §10).
  "func.unnest",
  // Array function surface AF4 (array-functions.md §10): the containment/overlap operators
  // @>/<@/&& — polymorphic `anyarray <op> anyarray → boolean`, strict element equality.
  "func.array_containment",
  // Array function surface AF5 (array-functions.md §11): the ANY/ALL/SOME quantified array
  // comparisons (x = ANY(arr), x op ALL(arr)) — the array spelling of IN, three-valued.
  "func.array_quantified",
  // Array function surface AF6 (array-functions.md §12): the VARIADIC call syntax + variadic
  // overload resolution — the num_nulls/num_nonnulls built-ins (spread or VARIADIC-array form).
  "func.variadic",
  // Array function surface AF7 (array-functions.md §13): the whole AF1–AF6 surface over a
  // COMPOSITE element type + unnest(composite[]) — the quantifiers use the composite total order.
  "func.array_composite",
  // Sequences — CREATE SEQUENCE / DROP SEQUENCE, a persisted i64 generator (format_version 12),
  // and the value functions nextval/currval (transactional advance — sequences.md §5).
  "ddl.sequence",
  "func.sequence",
  // serial / bigserial / smallserial CREATE TABLE pseudo-types — an owned sequence + DEFAULT
  // nextval(...) + NOT NULL; DROP TABLE auto-drops it; format_version 14 (sequences.md §12).
  "ddl.serial",
  // GENERATED { ALWAYS | BY DEFAULT } AS IDENTITY columns + the INSERT OVERRIDING clause —
  // serial's machinery + ALWAYS/BY DEFAULT gating; format_version 15 (sequences.md §13).
  "ddl.identity",
  // CREATE SEQUENCE … AS { smallint | integer | bigint } — the sequence value type sets the
  // default + validated MIN/MAX bounds; serial/identity follow the column type (sequences.md §14).
  "ddl.sequence_as_type",
  // ALTER SEQUENCE … <options> / RENAME TO — re-edit the definition (PG init_params, isInit=false)
  // or move the catalog key (rewriting an owned sequence's nextval default); no format change
  // (sequences.md §15).
  "ddl.alter_sequence",
  "ddl.alter_table",
  "ddl.alter_identity",
  "ddl.generated_column",
  "ddl.generated_column_virtual",
  // NOT NULL column constraint — storing NULL traps 23502 (spec/design/constraints.md §1).
  "ddl.not_null",
  // DEFAULT <literal> column constraint, evaluated + coerced at CREATE (constraints.md §2).
  "ddl.column_default",
  // DEFAULT <expression> column constraint — a non-constant default (e.g. uuidv7(), 1 + 1)
  // evaluated per row at INSERT (spec/design/constraints.md §2).
  "ddl.column_default_expr",
  // INSERT with an explicit column list + the DEFAULT keyword (grammar.md §12).
  "dml.insert_column_list",
  // INSERT DEFAULT VALUES — one all-columns-omitted row (constraints.md §2).
  "dml.insert_default_values",
  // INSERT ... VALUES with positional type-checking + overflow trap.
  "dml.insert",
  // Multi-row INSERT ... VALUES (..),(..) — two-phase / all-or-nothing (grammar.md §12).
  "dml.insert_multi_row",
  // INSERT ... SELECT — insert the rows a query produces; up-front arity (42601) +
  // type-assignability (42804) gates, then the same two-phase validation (grammar.md §24).
  "dml.insert_select",
  "dml.insert_select_setop",
  // INSERT ... SELECT into an array / range / composite column of exactly the source's type.
  "dml.insert_select_container",
  // General expressions (incl. scalar subqueries) in INSERT ... VALUES slots (grammar.md §16).
  "dml.insert_values_expr",
  "error.overflow_trap",
  // Row mutation: UPDATE (in-place) + DELETE.
  "dml.update",
  // UPDATE SET col = DEFAULT — reset through the column's default/no-default path.
  "dml.update_default",
  // ON CONFLICT DO UPDATE SET col = DEFAULT — the conflict-action form (upsert.md §5).
  "dml.insert_on_conflict_default",
  // ON CONFLICT COLLATE / operator-class inference decorations (upsert.md §2).
  "dml.insert_on_conflict_decorations",
  // ON CONFLICT DO UPDATE re-keying a primary-key column + the overlay second-affect rule (upsert.md §3-§5).
  "dml.insert_on_conflict_rekey",
  // Assigning a range/array (container) column in an UPDATE (ranges.md §4 / array.md §4).
  "dml.update_container",
  "dml.delete",
  // The RETURNING clause on INSERT/UPDATE/DELETE — the statement becomes a query result
  // projecting each affected row (grammar.md §32, cost.md §3).
  "dml.returning",
  // The old./new. row-version qualifiers and WITH (OLD AS o, NEW AS n) aliases in a
  // RETURNING list (PG 18 semantics): old.col = the pre-statement value, new.col = the
  // post-statement value, the absent side the all-NULL row (grammar.md §32).
  "dml.returning_old_new",
  // INSERT ... ON CONFLICT [target] { DO NOTHING | DO UPDATE SET … [WHERE …] } — UPSERT
  // (spec/design/upsert.md, grammar.md §46): arbiter inference / ON CONSTRAINT, the
  // `excluded` pseudo-relation, the 21000 second-affect rule, non-arbiter 23505.
  "dml.insert_on_conflict",
  // MERGE INTO … USING … ON … WHEN … (spec/design/merge.md).
  "dml.merge",
  // UPDATE t [AS] x / DELETE FROM t [AS] x, and the joined UPDATE … FROM / DELETE … USING
  // (spec/design/grammar.md §64).
  "dml.target_alias",
  "dml.update_from",
  "dml.delete_using",
  // TRUNCATE [TABLE] name [, …] (spec/design/grammar.md §65).
  "dml.truncate",
  "query.select_star_items",
  "query.fetch_first",
  "expr.is_boolean",
  "expr.escape_string",
  // The integer bitwise operators (spec/design/functions.md §2.1).
  "expr.bitwise",
  // A DEFAULT on an array or range column (spec/design/constraints.md §2).
  "ddl.container_default",
  "func.trim_syntax",
  "ddl.drop_index_if_exists",
  // INSERT INTO t AS alias — the alias replaces the target's reference name in DO UPDATE and
  // RETURNING (upsert.md §5).
  "dml.insert_alias",
  // SELECT, WHERE (=, ordering), ORDER BY, IS [NOT] NULL, 3VL, casts, cross-type
  // comparison via the promotion tower, and all three integer types.
  "query.select",
  "query.where_eq",
  "query.comparison_order",
  "query.point_lookup",
  "query.composite_pk_pushdown",
  "query.or_in_point_lookup",
  "query.any_array_point_lookup",
  "query.composite_key_set",
  "query.interval_set",
  "query.bounded_limit_streaming",
  "query.index_mutation",
  "dml.costed_access",
  "query.limit_short_circuit",
  "query.order_by_pk_scan",
  "query.order_by_index_scan",
  "query.order_by_index_backward",
  "query.order_by_join_scan",
  "query.order_by_join_inl",
  "query.order_by_topk",
  // Database-qualified table names — `main.`/`temp.` in table position (attached-databases.md §3,
  // Slice 1a).
  "query.qualified_table",
  // Host-attached in-memory databases — Database.attach/detach + full SQL routing by the `db.table`
  // qualifier: CREATE TABLE/INDEX into an attachment, INSERT/UPDATE/DELETE/SELECT/JOIN across
  // attachments, N-root commit (attached-databases.md §5/§6, Slice 1b).
  "attach.in_memory",
  // A host-typed column on an attachment table (layout-classes.md §13.8 item 8).
  "attach.host_types",
  "query.correlated_pushdown",
  "query.join_pushdown",
  // Stage-2 WHERE rewrites (spec/design/planner.md §3): contradiction detection and join pushdown.
  "query.where_pushdown",
  "query.constant_folding",
  "query.where_contradiction",
  "dml.where_contradiction",
  // Stage-2 predicate pushdown into derived bodies / computed relations, and out of a join's ON
  // (spec/design/planner.md §3.2, §3.3).
  "query.derived_pushdown",
  "query.safe_conjunct_gate",
  "query.on_pushdown",
  "query.index_nested_loop",
  "query.hash_join",
  "query.gin_index_nested_loop",
  "query.gist_index_nested_loop",
  "query.host_gist_index_nested_loop",
  // Index range scans + multi-column prefix bounds (spec/design/indexes.md §5.1).
  "query.index_range",
  "query.index_prefix",
  // Index expression bound — the planner structurally matches a WHERE conjunct against an
  // expression index key (lower(email) = $1 seeks) (spec/design/indexes.md §5).
  "query.index_expr",
  // Partial-index bound — the planner uses a partial index only when the WHERE implies the index
  // predicate (spec/design/indexes.md §9).
  "query.index_partial",
  // A variable-width (text/decimal/bytea/interval) range or trailing index key element, skipped
  // by its self-delimiting encoding (spec/design/indexes.md §5.1).
  "query.index_variable_width_tail",
  "query.index_container_tail",
  // The partial-index predicate-implication prover (spec/design/indexes.md §9.1).
  "query.index_partial_implication",
  "query.index_partial_refutation",
  "ddl.drop_index_qualified",
  // A full partial-index scan with no access predicate, and its ORDER BY walk (indexes.md §9.2).
  "query.index_partial_full_scan",
  // Partial indexes on the OR/IN interval-set and index-nested-loop paths (indexes.md §9.3).
  "query.index_partial_access_paths",
  // ON CONFLICT (cols) WHERE index_predicate — partial unique-index arbiter inference
  // (spec/design/upsert.md §2).
  "dml.upsert_partial_arbiter",
  // Expression inference elements, several arbiters at once, and the target through a view
  // (upsert.md §2/§3, views.md §15.7).
  "dml.upsert_arbiter_inference",
  // EXPLAIN — render the selected plan as deterministic
  // depth/node/detail/est_rows/est_cost rows without executing it (spec/design/explain.md).
  "query.explain",
  // EXPLAIN of a DML statement (INSERT/UPDATE/DELETE), plan-only — renders without mutating.
  "dml.explain",
  "dml.explain_params",
  // EXPLAIN ANALYZE — run the inner statement and report its actual accrued cost + row count on
  // an Analyze root (query = read; dml = the mutation runs and commits). spec/design/explain.md §3
  "query.explain_analyze",
  "dml.explain_analyze",
  // GIN-bounded scan — `col @> const` / `col && const` over a GIN-indexed array column narrows
  // the SELECT scan to candidate rows (term gather → intersect/union → residual filter); the
  // result is identical to the full scan (spec/design/gin.md §6).
  "query.gin_scan",
  // GiST-bounded scan — `range_col && const` / `range_col @> const` over a GiST-indexed range column
  // descends the R-tree to candidate rows; the predicate stays the residual filter (same
  // rows as the full scan, lower cost — spec/design/gist.md §5).
  "query.gist_scan",
  "query.gist_nearest",
  // GiST range bounds through a catalog commutator (builtin-registration.md §3.3 item 6).
  "query.gist_commuted",
  // GiST scalar `=` bounded scan (spec/design/gist.md §6): a `scalar_col = const` against a
  // GiST-indexed fixed-width scalar column descends the R-tree to candidate rows; the
  // `=` predicate stays the residual filter. The fallback bound — a PK/B-tree column wins.
  "query.gist_scalar_scan",
  // GIN-bounded `c = ANY(col)` membership — the single-term @> reduction over a GIN-indexed
  // array column (spec/design/gin.md §6); same rows as the full scan, lower cost.
  "query.gin_any_eq",
  // GIN-bounded array equality `col = Q` — the `@> distinct(Q)` superset gather + residual = over
  // a GIN-indexed array column (spec/design/gin.md §6); same rows as the full scan.
  "query.gin_array_eq",
  "query.gin_contained",
  // GIN-bounded UPDATE/DELETE — a mutation whose WHERE has a GIN-accelerable conjunct bounds its
  // target-row scan through the GIN index, same end state as the full scan (spec/design/gin.md §6).
  "query.gin_mutation",
  // GIN over non-integer fixed-width key-encodable element types (uuid/date/timestamp/
  // timestamptz/boolean) — the gate lift + the shared key-value term encoder (gin.md §3/§4).
  "query.gin_element_types",
  // GIN over f32[]/f64[] — the canonicalizing float key as the term + cross-width query-value
  // conversion (gin.md §3/§4/§6).
  "query.gin_float_elements",
  // GIN over interval[] — the 16-byte span key as the term, so span-equal intervals (1 mon /
  // 30 days) share one entry (gin.md §3/§4).
  "query.gin_interval_elements",
  // GIN over text[] — the C text key of each element's first 128 bytes as the term (gin.md §4.2).
  "query.gin_text_elements",
  // GIN over decimal[] / bytea[] — the value-based decimal key and the bytea key, each over its
  // first 128 bytes, as the term (gin.md §4.3).
  "query.gin_decimal_elements",
  "query.gin_bytea_elements",
  "query.gin_jsonb_ops",
  "query.gin_disjunction",
  "query.gin_bitmap_or",
  "query.gin_multi_column_and",
  "query.gin_correlated",
  "query.gin_sibling_expression",
  "query.gin_container_elements",
  "query.gin_bpchar_elements",
  "query.gin_jsonb_jsonpath",
  "query.is_null",
  "query.order_by",
  // Richer ORDER BY — multiple keys, per-key ASC/DESC, per-key NULLS FIRST|LAST (grammar.md §10).
  "query.order_by_keys",
  // ORDER BY by an output-column ordinal (`ORDER BY 1`), incl. the set-op ORDER BY (grammar.md §10).
  "query.order_by_ordinal",
  // ORDER BY by a general expression (`ORDER BY a + 1`, `ORDER BY sum(b)`), materialized (grammar.md §10).
  "query.order_by_expr",
  // ORDER BY by an output-column alias / name (`... AS s ... ORDER BY s`), output-first (grammar.md §10).
  "query.order_by_alias",
  // A correlated ORDER BY key — an inner ORDER BY referencing an enclosing-query column (grammar.md §26).
  "query.order_by_correlated",
  "query.group_by_correlated",
  // A window function inside an ORDER BY key (`ORDER BY row_number() OVER (...)`, window.md §5.1).
  "query.order_by_window",
  // A GROUPING() call inside an ORDER BY key (`ORDER BY GROUPING(a)`, aggregates.md §12).
  "query.order_by_grouping",
  // A general-expression ORDER BY key in a grouped query that ALSO has window functions (window.md §5.2).
  "query.order_by_grouped_window",
  // Select-list output naming: SELECT *, AS aliases, and the ?column? rule (grammar.md §8).
  "query.select_star",
  "query.column_alias",
  "query.bare_column_alias",
  // LIMIT / OFFSET row windowing, applied after ORDER BY, before projection (grammar.md §9).
  "query.limit",
  "query.offset",
  "query.limit_param",
  // SELECT DISTINCT: deduplicate projected output rows, NULL-safe (grammar.md §11).
  "query.distinct",
  // SELECT DISTINCT ON: keep the first row of each key group in ORDER BY order (grammar.md §11.1).
  "query.distinct_on",
  // DISTINCT ON over a scan that already yields its sort order dedups as rows stream, and LIMIT
  // stops the scan (planner.md §4).
  "query.distinct_on_streaming",
  // A WHERE conjunct over a DISTINCT ON body's bare ON-key columns is pushed into the body
  // (planner.md §3.2).
  "query.distinct_on_pushdown",
  // FROM-less SELECT: one virtual zero-column row, no scan cost (grammar.md §34).
  "query.select_no_from",
  // Set-returning functions in FROM: generate_series, a computed row source, including
  // fixed-output column aliases `AS g(c1, …)` (functions.md §10, grammar.md §35).
  "query.scalar_from",
  "query.set_returning",
  // The numeric overload generate_series(numeric, numeric[, numeric]) (functions.md §10).
  "query.generate_series_numeric",
  // generate_series over timestamp / timestamptz with an interval step, and its 4-argument form
  // naming a zone (functions.md §10).
  "func.generate_series_timestamp",
  // Phase 4 — multi-table FROM: INNER/CROSS/OUTER JOIN, table aliases, qualified columns
  // (grammar.md §15).
  "query.join_inner",
  "query.cross_join",
  "query.comma_from",
  "query.join_using",
  "query.join_natural",
  "query.join_parenthesized",
  "query.join_left",
  "query.join_right",
  "query.join_full",
  "query.table_alias",
  "query.qualified_column",
  "query.qualified_star",
  // Scalar aggregates COUNT/SUM/MIN/MAX/AVG over the whole table (spec/design/aggregates.md).
  "query.aggregates",
  // DISTINCT inside an aggregate — COUNT(DISTINCT x), SUM/AVG/MIN/MAX(DISTINCT x): fold only the
  // distinct non-NULL argument values, value-canonically deduped (spec/design/aggregates.md §5).
  "query.aggregate_distinct",
  // FILTER (WHERE cond) on an aggregate — agg(x) FILTER (WHERE cond): fold only the input rows for
  // which cond is TRUE (spec/design/aggregates.md §11). 42809 on a non-aggregate, 0A000 on a window.
  "query.aggregate_filter",
  // In-aggregate ORDER BY — agg(x ORDER BY y DESC): fold the passing input rows in key order
  // (spec/design/aggregates.md §22). 42809 on a non-aggregate, 0A000 on a window, 42P10 under DISTINCT.
  "query.aggregate_order_by",
  // FILTER (WHERE cond) on a WINDOW aggregate — agg(x) FILTER (WHERE cond) OVER (...): fold only the
  // frame rows for which cond is TRUE (spec/design/aggregates.md §20). 0A000 on a non-aggregate window fn.
  "query.window_aggregate_filter",
  // SELECT DISTINCT in an aggregate query — dedup the projected grouped output rows by equality,
  // keeping first occurrence, then LIMIT/OFFSET (spec/design/aggregates.md §10).
  "query.aggregate_select_distinct",
  // GROUP BY: one row per grouping-key combination + the grouping-error rule + ORDER BY over
  // grouping keys (spec/design/aggregates.md §5-6, grammar.md §18).
  "query.group_by",
  // GROUP BY by a select-list ordinal (GROUP BY 1), an output alias (GROUP BY s), or a general
  // expression (GROUP BY a + b) — not just a bare column (spec/design/aggregates.md §15).
  "query.group_by_expr",
  // Functional-dependency grouping: GROUP BY a base table's full primary key lets any column of
  // that table appear ungrouped, since the PK determines it (spec/design/aggregates.md §16).
  "query.group_by_functional_dependency",
  // GROUPING SETS / ROLLUP / CUBE and the GROUPING() function — multiple grouping sets in one
  // GROUP BY (spec/design/aggregates.md §12, grammar.md §18).
  "query.grouping_sets",
  // GROUPING SETS / ROLLUP / CUBE / GROUPING() combined with window functions — the window stage
  // runs over the unioned grouping-set rows (spec/design/aggregates.md §21).
  "query.grouping_sets_window",
  // HAVING: a boolean filter over grouped rows, after aggregation, before ORDER BY
  // (spec/design/aggregates.md §8, grammar.md §19).
  "query.having",
  // Ordered-set aggregates mode() / percentile_cont(f) / percentile_disc(f) WITHIN GROUP
  // (ORDER BY col) (spec/design/aggregates.md §13, grammar.md §17).
  "query.ordered_set_aggregate",
  // A general-expression WITHIN GROUP order key (ORDER BY a + b), not just a bare column.
  "query.within_group_expr",
  // A non-constant ordered-set aggregate fraction — percentile_cont(expr) / percentile_disc(expr)
  // where expr references grouping columns, evaluated per group (spec/design/aggregates.md §17).
  "query.ordered_set_nonconstant_fraction",
  // percentile_cont over an interval WITHIN GROUP input — interpolated in the interval domain
  // (PG interval_lerp), result interval (spec/design/aggregates.md §13).
  "query.ordered_set_interval",
  // An array-valued percentile_*(ARRAY[...]) fraction — one percentile per element, result an
  // array (spec/design/aggregates.md §18).
  "query.ordered_set_array_fraction",
  // A collated WITHIN GROUP key — mode/percentile_disc honor an explicit COLLATE (or a column's
  // frozen collation) in the WITHIN GROUP sort (spec/design/aggregates.md §13).
  "query.ordered_set_collation",
  // Hypothetical-set aggregates rank/dense_rank/percent_rank/cume_dist WITHIN GROUP — the rank the
  // hypothetical direct-arg row would have in the group (spec/design/aggregates.md §19).
  "query.hypothetical_set_aggregate",
  // Window functions — OVER (PARTITION BY / ORDER BY), the window stage, row_number() (S0,
  // spec/design/window.md).
  "query.window",
  "query.window_ranking",
  "query.window_ratio",
  "query.window_ntile",
  "query.window_offset",
  "query.window_aggregate",
  "query.window_frame",
  "query.window_frame_range",
  "query.window_frame_exclude",
  "query.window_named",
  // Window functions combined with GROUP BY / aggregates in one query (window.md §2/§5.1).
  "query.window_grouped",
  // Base-window-extending definitions: OVER (w ORDER BY …) / WINDOW w2 AS (w …) (S9, window.md §5).
  "query.window_base_extend",
  "query.window_collation",
  // General-expression window PARTITION BY / ORDER BY keys (window.md §5.1).
  "query.window_expr_keys",
  // Set operations UNION / INTERSECT / EXCEPT (each [ALL]) — spec/design/grammar.md §25.
  "query.union",
  "query.intersect",
  "query.except",
  // Parenthesized set-operation operands / queries — spec/design/grammar.md §25.
  "query.setop_parenthesized",
  // A `VALUES` list as a query: a statement, a set-operation operand, a subquery / CTE / view
  // body, and an INSERT query-source operand — spec/design/grammar.md §25.
  "query.values_query",
  // Subqueries: scalar / ARRAY / IN / EXISTS, both uncorrelated (folded once) and correlated
  // (re-executed per outer row, any depth) — spec/design/grammar.md §26.
  "query.subquery_scalar",
  "query.subquery_array",
  "query.subquery_in",
  "query.subquery_exists",
  "query.subquery_correlated",
  // Quantified comparison over a subquery — x op ANY/SOME/ALL (SELECT …), the subquery spelling
  // of IN (array-functions.md §11.6).
  "query.subquery_quantified",
  // Row-valued subqueries — ROW(a, b) / (a, b) op | IN | op ANY/ALL (SELECT x, y …) (grammar.md §26).
  "query.subquery_row_valued",
  // Non-recursive common table expressions — WITH name [(cols)] AS [NOT] MATERIALIZED (query)
  // [, ...] <query> (spec/design/cte.md).
  "query.cte",
  // Nested WITH — a WITH clause prefixing any parenthesized query expression (a subquery, derived
  // table, scalar/IN/EXISTS/ANY-ALL subquery, set-op operand, or CTE body), establishing its own
  // CTE scope (spec/design/cte.md §7).
  "query.cte_nested",
  // Recursive common table expressions — WITH RECURSIVE name [(cols)] AS (anchor UNION [ALL]
  // recursive_term) <query>: the iterate-to-fixpoint (working-table) executor; cost-ceiling
  // termination (spec/design/recursive-cte.md).
  "query.cte_recursive",
  // Set-operation / FROM-subquery recursive terms and the RECURSIVE list's dependency order
  // (recursive-cte.md §1, §3, §6).
  "query.cte_recursive_shapes",
  // A recursive CTE's SEARCH / CYCLE clauses (recursive-cte.md §9): the ordering column and the
  // cycle mark + path, computed per produced row.
  "query.cte_search_cycle",
  // Data-modifying (writable) CTEs — a WITH item's body may be an INSERT/UPDATE/DELETE with its
  // own optional RETURNING, feeding its RETURNING rows forward; every sub-statement reads one
  // pre-statement snapshot (a read pin), the parts run in lexical order all-or-nothing
  // (spec/design/writable-cte.md).
  "query.cte_data_modifying",
  // WITH clause on a data-modifying primary — the WITH-prefixed statement may itself be an
  // INSERT/UPDATE/DELETE (spec/design/writable-cte.md).
  "dml.with_clause",
  // Derived tables — FROM ( query_expr ) AS t: a parenthesized subquery as a FROM relation, the
  // parser surface over the CTE inline seam (an anonymous always-inlined single-ref CTE) —
  // spec/design/grammar.md §42.
  "query.derived_table",
  // VALUES-body derived table — FROM (VALUES (e…),(e…)) [AS] v(c…): a parenthesized VALUES list as
  // a FROM relation, a computed relation of literal rows (general constant expressions, per-column
  // type unification across rows) — spec/design/grammar.md §42.
  "query.values",
  "query.values_order_by",
  // LATERAL joins — a FROM item (LATERAL derived table / VALUES, or an implicitly-lateral table
  // function) whose body / args reference the EARLIER FROM relations, a dependent join re-evaluated
  // per left-hand row — spec/design/grammar.md §44.
  "query.lateral",
  // Scalar functions abs / round (per-row, valid anywhere an expression is) —
  // spec/design/functions.md §9.
  "func.abs",
  "func.round",
  "func.unknown_args",
  "func.casing",
  // Named-argument notation + DEFAULT parameter values, via make_interval — functions.md §11.
  "func.named_arguments",
  // Timestamp constructors make_timestamp/make_timestamptz (named, un-defaulted) — functions.md §11.
  "func.make_timestamp",
  // Pure uuid extractors (uuid_extract_version/_timestamp) — functions.md §12.
  "func.uuid_extract",
  // Volatile uuid generators (uuidv4/uuidv7) on the entropy+clock seam — entropy.md.
  "func.uuid_generate",
  // Current-time functions on the clock seam — now()/current_timestamp (STABLE) and
  // clock_timestamp() (VOLATILE) — entropy.md §5, functions.md §12.
  "func.now",
  "func.clock_timestamp",
  "null.three_valued",
  "compare.promotion",
  "cast.explicit",
  // Typed string literals — `type 'string'` and CAST(<string literal> AS type) coerce the
  // literal to the named type at resolve (spec/design/grammar.md §36, types.md §5).
  "cast.string_literal",
  // PostgreSQL 16+ number input forms in text input (0x/0o/0b, `_` separators) and in SQL
  // numeric literals (grammar.md §4/§36).
  "cast.numeric_input_forms",
  "expr.numeric_literal_forms",
  // The postfix `::` cast operator — `expr :: type` desugars to CAST(expr AS type), sharing
  // its whole machinery; binds tighter than unary minus (spec/design/grammar.md §37).
  "cast.operator",
  // boolean ⇄ i32 casts (the boolean cast slice — spec/types/casts.toml, types.md §9): both
  // directions explicit, i32 only (bool↔i16/i64 is a forbidden 42804).
  "cast.bool_int",
  // uuid ⇄ other casts (the uuid cast slice — spec/types/casts.toml, types.md §14): four explicit
  // pairs, text ⇄ uuid (uuid_in / canonical lowercase) and bytea ⇄ uuid (the 16 raw bytes, a jed
  // cast PG lacks — per-core tested). text ⇄ uuid is oracle-checked.
  "cast.uuid",
  // Runtime text → numeric/boolean casts (the runtime-text-cast slice — spec/design/grammar.md
  // §36, types.md §5, casts.toml): CAST(text_expr AS T) / text_expr :: T on a NON-LITERAL text
  // expression for i16/i32/i64, decimal (typmod re-scale), f32/f64, boolean — the same per-type
  // coercion the LITERAL form folds at resolve, but per row in evalCast. Malformed → 22P02,
  // out of range → 22003. PostgreSQL's input forms (NaN numeric traps 22P02 — per-core tested);
  // the accepted-grammar cases agree with PG and are oracle-checked. text → uuid is cast.uuid;
  // text → date is cast.text_date; text → timestamp/timestamptz/interval/bytea is
  // cast.text_string_native.
  "cast.runtime_text",
  // Runtime text → date cast (date.md §6): CAST(text_expr AS date) / s :: date on a NON-LITERAL
  // text expression runs the same parseDate the literal form folds at resolve, per row — 22007
  // malformed / 22008 out of range. STABLE, not immutable (its input grammar admits the
  // clock-relative specials), so an index expression containing it is 42P17 — agreeing with
  // PostgreSQL, whose date_in is stable. The strict-ISO accepted grammar agrees with PG and is
  // oracle-checked; the jed-stricter rejections (DateStyle spellings) are per-core tested.
  "cast.text_date",
  // Runtime text → timestamp / timestamptz / interval / bytea (types.md §5): the literal's own
  // parser per row; an offset-less timestamptz string reads in the session zone (one timezone
  // unit). The datetime casts are STABLE (42P17 in an index expression, as PG's *_in); text →
  // bytea is immutable. interval → interval is the identity.
  "cast.text_string_native",
  // Any built-in scalar → text (casts.toml, types.md §5): each type's own output form,
  // timestamptz in the session zone (STABLE). Explicit only; composite/range → text stay 0A000.
  "cast.scalar_text",
  // Clock-relative date literals (date.md §6): 'today' / 'now' (0), 'tomorrow' (+1),
  // 'yesterday' (−1) — the STATEMENT clock's day in the SESSION zone (one timezone unit) —
  // plus the constant 'epoch' (1970-01-01, folds like any literal). Accepted by LITERAL
  // adaptation (a date context, an INSERT VALUES slot), the DATE '…' typed literal, the
  // cast-of-literal, and the runtime text→date cast; NOT by the assignment coercion of
  // non-literal text data (INSERT…SELECT, $N binds, array/range/composite input — use an
  // explicit ::date). A STABLE node, never folded: a DEFAULT 'today' re-evaluates per INSERT
  // and a cached plan tracks the clock (both documented divergences from PG's parse-time
  // fold), and an index expression containing one is 42P17.
  "types.date_clock_literal",
  // make_date(year, month, day) → date (functions.md §11, the make_timestamp sibling): every
  // parameter named (PG's year/month/day), callable positionally / by named notation / mixed.
  // A negative year is BC; year zero / a bad field / an out-of-range day count traps 22008.
  // Immutable (indexable). Builds on func.named_arguments.
  "func.make_date",
  // The SQL-standard bare keyword CURRENT_DATE → the current_date() catalog function
  // (functions.md §12, date.md §6): the transaction clock's day in the SESSION zone — the 'today'
  // literal as a function. STABLE (one timezone unit beyond operator_eval); un-indexable 42P17.
  // jed also resolves the explicit call form current_date(), which PG rejects as a syntax
  // error — a documented jed-lenient divergence (per-core tested).
  "func.current_date",
  "func.age",
  // date_part(field, source) → f64 (timezones.md §9.2, EXTRACT's float8-returning twin) over
  // date / timestamp / timestamptz / interval: the shared extract kernel, then decimal → f64.
  // The field is a RUNTIME text value validated per row (22023 unrecognized / 0A000
  // unsupported-for-type, at evaluation like date_trunc's unit). The date overload widens to
  // midnight and uses the TIMESTAMP matrix (PG's own definition — 'hour' is 0 where EXTRACT
  // over a date is 0A000); julian is PG's float8 formula. The timestamptz overload decomposes
  // in the session zone (stable; EXTRACT's selective timezone charge); the others are immutable.
  "func.date_part",
  // PostgreSQL's data-type formatting functions (spec/design/formatting.md): to_char over
  // datetimes, intervals, and numbers; to_timestamp / to_date; to_number.
  "func.to_char",
  "func.to_timestamp",
  "func.to_number",
  // The COLLATE expression operator + ORDER BY … COLLATE over a VENDORED collation (collation slice
  // 1c, spec/design/collation.md §14): a vendored collation orders text by its UCA sort key in the
  // ordering comparisons (< <= > >=) and ORDER BY; explicit-conflict 42P21, unknown 42704, non-text
  // COLLATE 42804; the `collate` cost unit.
  "expr.collate",
  // Identifier folding + double-quoted identifiers (spec/design/grammar.md §3): a bare identifier
  // folds to lowercase in the lexer, a quoted identifier is the exact name and never a keyword;
  // every name compares byte-exactly; the sequence functions' text argument parses as one
  // identifier (42602 when malformed).
  "query.quoted_identifiers",
  "query.unicode_escapes",
  // The AT TIME ZONE operator (and the timezone(zone, value) function it desugars to) + host-loaded
  // IANA time-zone data (spec/design/timezones.md §6, grammar.md §49): convert timestamptz↔timestamp
  // through a named zone or fixed offset. A zone is provided by a host-loaded JTZ bundle (the
  // `# load-timezone:` directive loads spec/tz/fixtures/tzdata.jtz); UTC and fixed offsets are built
  // in. Unknown zone 22023, non-text zone 42883; the `timezone` cost unit.
  "expr.at_time_zone",
  // The tz conversion surface (spec/design/timezones.md §9): date_trunc / EXTRACT / the cross-family
  // datetime casts, all consuming the session time_zone slot (the zone a timestamptz is decomposed
  // in). date_part / julian / text-casts / make_timestamptz landed since; rendering stays UTC (§9.5).
  "expr.date_trunc",
  "expr.extract",
  "cast.datetime",
  "session.timezone",
  // An offset-less timestamptz string read in the session zone wherever it is input — literals,
  // assignment, DEFAULT, bound parameters, and array/range/record text (timezones.md §9.3).
  "types.timestamptz_session_input",
  // Every timestamptz → text — a result cell (Session.render), a timestamptz nested in array /
  // composite / range output, and the array → text cast — renders in the session zone (timezones.md
  // §9.5).
  "types.timestamptz_session_render",
  // Per-column COLLATE in CREATE TABLE (collation slice 1d, spec/design/collation.md §1/§5): a
  // column's effective collation is frozen at create (text-only 42804, vendored-or-C name 42704) and
  // is its IMPLICIT collation — ORDER BY / comparisons use it with no explicit COLLATE; two different
  // implicit collations conflict 42P22. Persisted via format_version 18 (goldens, not corpus).
  "ddl.collate_column",
  "types.array_collation",
  "types.i16",
  "types.i32",
  "types.i64",
  // text scalar type (variable-width UTF-8, collation C): storage, literals, and
  // comparison/ordering. text is ALSO a key type — a text PRIMARY KEY / index / UNIQUE uses the
  // variable-width text-terminated-escape key encoding (encoding.md §2.4).
  "types.text",
  // varchar(n) / string(n) length limits (the second parameterized type — spec/design/types.md
  // §15): a text column/field/cast-target carries a max-length typmod (code points). Over-length
  // assignment traps 22001 (trailing-space exception truncates); an explicit ::varchar(n) cast
  // truncates. format_version 22 (text column/field u32 varchar_max_len typmod slot).
  "types.varchar_length",
  "types.array_typmod",
  // timestamp(p) / timestamptz(p) precision typmods (spec/design/timestamp.md §8): stored and
  // cast values round to p fractional digits. format_version 43 (the temporal typmod slot).
  "types.timestamp_precision",
  // Interval field qualifiers + interval(p) / SECOND(p) (spec/design/interval.md §6.1).
  "types.interval_qualifier",
  // Storable boolean column: CREATE/INSERT/SELECT of false/true/NULL, boolean×boolean
  // comparison and ORDER BY. boolean is also keyable — a boolean PRIMARY KEY / index uses the
  // bool-byte key encoding (the second non-integer key after uuid, encoding.md §2.9); casts
  // deferred (spec/design/types.md §9).
  "types.boolean_storable",
  // decimal / numeric scalar type — exact base-10, the first parameterized type
  // (numeric(p,s)), comparison/ordering/casts/storage + arithmetic. A valid PRIMARY KEY /
  // ordered index / UNIQUE key via the scale-independent decimal-order-preserving encoding
  // (encoding.md §2.5).
  "types.decimal",
  "expr.decimal_arithmetic",
  // exact-numeric transcendentals over decimal/numeric — sqrt/ln/exp/log/log10/power, a
  // PG-faithful arbitrary-precision port (numeric.c), byte-identical cross-core (decimal.md §8).
  "expr.numeric_transcendental",
  "func.mixed_numeric_args",
  // implicit argument coercion for scalar functions (arg-coercion.md).
  "func.arg_coercion",
  // bytea scalar type (variable-width raw bytes): storage, hex- and escape-input literals, and
  // unsigned-byte comparison/ordering. bytea is ALSO a key type — a bytea PRIMARY KEY / index /
  // UNIQUE uses the variable-width bytea-terminated-escape key encoding (encoding.md §2.6).
  "types.bytea",
  // uuid scalar type (fixed 16-byte RFC 4122): storage, PG-flexible input literals, and
  // unsigned-byte comparison/ordering. The FIRST non-integer type usable as a PRIMARY KEY.
  "types.uuid",
  // timestamp / timestamptz datetime types (i64 microseconds, instant model, no time zone
  // db): storage, literals (offset→UTC for tz), comparison/ordering, infinity, and a
  // timestamp PRIMARY KEY (key encoding = i64). spec/design/timestamp.md.
  "types.timestamp",
  "types.timestamptz",
  // interval scalar type (a span — months/days/micros): PostgreSQL's interval input, PG
  // render, and comparison/ordering/dedup by the canonical 128-bit span. Non-key column only.
  // spec/design/interval.md.
  "types.interval",
  // f64/f32 (IEEE binary): storage, total order, kernel, casts, canonical-fold
  // SUM/AVG; exempt from cross-core identity for computed/rendered values (R tag). float.md.
  "types.f64",
  "types.f32",
  // float (f32/f64) as a KEY: PK / ordered index / UNIQUE / FK target + float-element array
  // keys, via the float-order-preserving encoding (encoding.md §2.8). float_key.test.
  "types.float_key",
  // date scalar type (a calendar date — i32 days since 1970-01-01): ISO literals, BC era,
  // infinity sentinels, comparison/ordering, a date PRIMARY KEY (key encoding = i32). A
  // strict island — no compare/cast to timestamp this slice. spec/design/date.md.
  "types.date",
  // time-of-day type (spec/design/time.md), LOCALTIME / LOCALTIMESTAMP (functions.md §12), and
  // TIMESTAMP(p) WITH TIME ZONE / TIME(p) WITHOUT TIME ZONE typed literals (grammar.md §36).
  "types.time",
  "func.local_clock",
  "grammar.datetime_typmod_zone_literal",
  // interval ± interval → interval and unary minus (interval.md §5).
  "expr.interval_arithmetic",
  // interval ×÷ number → interval (the exact field-scaling cascade — interval.md §5).
  "expr.interval_scale",
  // timestamp[tz] ± interval and timestamp[tz] − timestamp[tz] → interval (interval.md §5).
  "expr.timestamp_arithmetic",
  // date ± integer → date, date − date → i32, date ± interval → timestamp (date.md §6).
  "expr.date_arithmetic",
  // General expression substrate — integer arithmetic, the boolean type, and the
  // AND/OR/NOT Kleene connectives (the `expression` profile).
  "types.boolean",
  "expr.arithmetic",
  "expr.unary_minus",
  "expr.parens",
  "expr.precedence",
  "expr.comparison_value",
  "expr.not_equal",
  "expr.generic_operator",
  "query.logical_connectives",
  "query.filter_conjunct_order",
  "query.is_distinct_from",
  "error.division_by_zero",
  // Predicate forms (Phase 2, spec/design/grammar.md §20-§23).
  "expr.in_list",
  "expr.between",
  "expr.like",
  "expr.ilike",
  "expr.like_escape",
  "expr.similar_to",
  "expr.text_concat",
  "expr.text_build",
  "expr.regex_match",
  "expr.regex_imatch",
  "expr.case",
  "expr.coalesce",
  "expr.greatest_least",
  "expr.common_type_literal",
  "expr.nullif",
  // Cost-accounting seam — the harness asserts the deterministic, cross-core-identical
  // accrued cost via the `# cost:` directive (CLAUDE.md §13).
  "resource.cost_metering",
  // Per-row key metering — sorts, grouping, dedup, and partitioning charge each row's keys by
  // size (cost.md §3 "sort_key / hash_key").
  "resource.key_metering",
  // Cost ceiling — a caller-set `max_cost` aborts a query (54P01) at a checkpoint if accrued cost
  // reaches it; the `# max_cost:` directive runs a record under a ceiling (cost.md §6).
  "resource.cost_limit",
  "resource.scalar_memory",
  // Live query-memory budget over row buffers + result collectors (54P05, memory.md §2-§5).
  "resource.query_memory",
  // Committed-storage limit over in-memory databases (54P06, memory.md §8).
  "resource.storage_memory",
  // Its file form: a file-backed database's live pages (54P06, memory.md §8.7).
  "resource.storage_file",
  // Nesting-depth limit — a fixed MAX_EXPR_DEPTH checked in the parser aborts deeply-nested input
  // with 54001 before it can overflow the native stack (CLAUDE.md §13; cost.md §7).
  "resource.depth_limit",
  // Bind-parameter index limit — $N is at most $65535 (MAX_PARAM_INDEX), else 42601 at the lexer;
  // IN-list expansion limit — the left operand's tokens times the elements is at most 1 048 576
  // (MAX_IN_LIST_EXPANSION), else 54001 at the parser (CLAUDE.md §13; api.md §5, cost.md §7f).
  "resource.param_index_limit",
  "resource.in_list_expansion",
  // Input-size limit — a per-handle max_sql_length (default 1 MiB, 0 = unlimited) aborts an
  // over-long statement with 54000 at parse entry, before lexing; the `# max_sql_length:`
  // directive runs a record under a small cap (CLAUDE.md §13; cost.md §7, api.md §8).
  "resource.sql_length_limit",
  // Identifier-length limit — a fixed MAX_IDENTIFIER_LENGTH (63 bytes) checked at the lexer's
  // identifier production aborts an over-long name with 42622, on every parse path (cost.md §7).
  "resource.identifier_length_limit",
  // Composite-type nesting-depth limit — a fixed MAX_COMPOSITE_DEPTH (32) bounds the depth of a
  // composite-type chain at the producer: CREATE TYPE rejects an over-deep type with 54001, and a
  // loaded catalog that exceeds it is XX001, keeping every derived recursive walk (codec,
  // comparator, record_out/in, resolveColType) stack-safe (CLAUDE.md §13; cost.md §7b).
  "resource.composite_depth_limit",
  // Regex compiled-program size cap (MAX_REGEX_PROGRAM = 32768) — a well-formed but too-large
  // pattern aborts 54001 at compile, projectively, protecting the unlimited handle where the
  // regex_compile cost ceiling cannot (CLAUDE.md §13; cost.md §7c, regex.md §6).
  "resource.regex_program_limit",
  // JSON nesting-depth limit — a fixed MAX_JSON_DEPTH (256) bounds every json/jsonb document at
  // its producers (the text parser, the constructors → 54001; the jsonb decoder → XX001) and the
  // jsonpath compiler's nesting (54001), keeping every recursive walk stack-safe (CLAUDE.md §13;
  // json.md §6.4).
  "resource.json_depth_limit",
  "resource.view_expansion_limit",
  "resource.view_depth_limit",
  // Pure built-in surface — no function/operator or statement reaches the host (filesystem,
  // network, process, environment) or adds nondeterminism outside the entropy seam; escape-hatch
  // calls are 42883 and escape-hatch statements 42601 (CLAUDE.md §13; functions.md §13).
  "resource.pure_builtins",
  // Temp-table storage ceiling — max_temp_storage_bytes bounds a session's RETAINED temporary-table
  // bytes (the hazard no cost ceiling covers); an over-ceiling temp write aborts 54P03. Measured in the
  // temp domain's committed page bytes, checked per-statement, so the abort is cross-core-identical. The
  // # max_temp_storage_bytes: directive sets the per-record ceiling (spec/design/temp-tables.md §7).
  "resource.temp_budget",
  // Session privileges — the GRANT/REVOKE envelope (per-table SELECT/INSERT/UPDATE/DELETE + function
  // EXECUTE), enforced at name resolution with 42501; the # default_privileges: / # grant: /
  // # revoke: directives configure the session (session.md §5.3).
  "session.privileges",
  // DDL gate — the single allow_ddl session capability governing CREATE/DROP/ALTER; a denied schema
  // change is 42501. The # allow_ddl: directive sets it (session.md §5.3).
  "session.allow_ddl",
  // Temp-DDL gate — the temp-scoped split of allow_ddl: allow_temp_ddl governs CREATE/DROP of a
  // session-local temp table (42501 if denied), so a host can grant bounded scratch tables to an
  // untrusted session while withholding persistent DDL. The # allow_temp_ddl: directive sets it
  // (spec/design/temp-tables.md §5).
  "session.allow_temp_ddl",
  // Session lifetime cost budget — a per-session cumulative cost budget lifetime_max_cost aborting the
  // in-flight statement (and rejecting later ones at admission) with 54P02 once the session's running
  // total reaches it; sibling to resource.cost_limit's per-statement 54P01. The sticky
  // # lifetime_max_cost: directive sets the budget for the rest of the file (session.md §5.4).
  "session.lifetime_cost",
  // Phase 5 — explicit transactions: BEGIN/COMMIT/ROLLBACK, READ ONLY/READ WRITE access modes,
  // failed-block poisoning (spec/design/transactions.md §4, grammar.md §27).
  "txn.explicit",
  "txn.read_only",
  "txn.failed_state",
  "txn.savepoint",
  // Shared-handle concurrency — the Database schedule format (spec/design/concurrency-testing.md
  // §4). Declared because this core implements Database + read/write Sessions + the watermark
  // (shared.ts); a core lacking them skips suites/concurrency files via the capability gate. This
  // core runs the schedule stepped-sequentially only (JS has no shared-memory threads for live
  // objects), which still defines + verifies the canonical, timing-free result (§4.3).
  "txn.shared",
  "txn.read_handle",
  "txn.watermark",
  // Layer 2 — the write-gate `blocks` annotation (spec/design/concurrency-testing.md §5). Declared
  // because this core defers a queued writer-open to the gate-releasing step (the canonical,
  // timing-free result). It has no stepped-threaded mode (JS cannot block one thread — write() while
  // a writer is open throws 25001, shared.ts), so it models the block by queuing rather than truly
  // blocking, which still defines + verifies the canonical result the threaded cores reproduce.
  "txn.gate_blocking",
  // The conformance harness can run a file against a PRE-BUILT database image named by a file-level
  // `# fixture:` directive (instead of a fresh DB), so the corpus can exercise on-disk state SQL
  // cannot construct — e.g. the version-skew read-safety regression (spec/design/collation.md
  // §12/§14, spec/design/conformance.md). Reconstructed in memory via loadEngine.
  "harness.fixture_open",
  // The `# fixture: <path> error <SQLSTATE>` form: opening the pre-built image must fail with that
  // engine error (a forged, CRC-valid but structurally wrong image is XX001, never a crash), and the
  // file runs no records (spec/design/conformance.md).
  "harness.fixture_open_error",
  // Stored SQL this binary cannot parse is kept, unparsed; only statements that need it fail XX003
  // (spec/design/unparsable-definitions.md).
  "storage.unparsable_definitions",
  // The `# upgrade-collations:` directive runs the COLLATION UPGRADE migration
  // (db.upgradeCollations) on the running DB — clears a version-skew so a corpus test can drive
  // skew→migrate→writable end to end (spec/design/collation.md §12).
  "harness.upgrade_collations",
  // Host-registered types, host operators and host GiST opclasses (spec/design/host-types.md).
  "host.types",
  "host.operators",
  "host.infix_predicates",
  "host.gist_opclass",
  "host.gist_predicates",
  "host.gist_canonical_union",
  "host.named_gist_opclass",
  "host.key_bounds",
  "host.constant_folding",
  // Declared traps / preserves_equality on host code (builtin-registration.md §3.3 item 1).
  "host.planner_facts",
  // Declared selectivity, cost and commutator facts on host operators (§3.3 items 5, 6).
  "host.operator_facts",
  // Host prefix operators (builtin-registration.md §3.4 item 2).
  "host.prefix_operators",
  // Host aggregate extras (builtin-registration.md §3.4 item 3).
  "host.aggregate_extras",
  "ddl.create_aggregate_extras",
  // Polymorphic CREATE AGGREGATE and the transition kernel's keeps-inputs fact (§3.4 item 3).
  "ddl.create_aggregate_polymorphic",
  "ddl.create_aggregate_keeps_inputs",
  "host.comparison_casts",
  "host.typmods",
  "host.text_typmods",
  // Host typmod-aware and session-reading inputs (builtin-registration.md §7 step 6c item 6c).
  "host.typmod_input",
  "host.session_input",
  // Host types of the float, decimal, interval and jsonb classes (builtin-registration.md §7 step 6c
  // item 6d).
  "host.class_lanes",
  // Host functions in stored generated columns and domain checks (builtin-registration.md §7 step 7a).
  "host.persisted_deps",
  // Generic host functions in persisted expressions (builtin-registration.md §7 step 7b).
  "host.persisted_generic_deps",
  // Integer- and bool-class host GiST opclasses, recorded with the index (builtin-registration.md §7
  // step 7c).
  "host.int_gist_opclass",
  // EXCLUDE with a host operator; `=` in a host GiST opclass (builtin-registration.md §7 step 7d).
  "host.gist_exclude",
  // A host GIN opclass of a type that is not an array (builtin-registration.md §7 step 7e).
  "host.gin_opclass",
  // Host lane kernels (extensibility.md §4.2.1 "Lane kernels").
  "host.lane_kernels",
  // Host aggregates (extensibility.md §4.2.3).
  "host.aggregates",
  // Host scalars and plain aggregates at disjoint arities (builtin-registration.md D10).
  "host.scalar_aggregate_overloads",
  // Graded host casts and kernel casts (builtin-registration.md §3.5 items 2–3, D9).
  "host.cast_grading",
  // A host function's json, jsonb or jsonpath parameter (host-types.md §2.2).
  "host.json_args",
  // A host registration behaves as jed's own (builtin-registration.md §7 step 0).
  "host.registration_consistency",
  // The host kernel context, non-strict registration and size-scaled cost (builtin-registration.md
  // §3.2 items 1–2, §3.1 item 3).
  "host.kernel_context",
  // Host functions naming engine kernels (builtin-registration.md §3.2 item 5, D3).
  "host.engine_kernels",
  // Host aggregates naming engine aggregate kernels (builtin-registration.md §8 item 12 (a)).
  "host.engine_aggregates",
  // CREATE AGGREGATE … (KERNEL = 'k'): an engine aggregate kernel as a database aggregate
  // (builtin-registration.md §8 item 12 (a)).
  "ddl.create_aggregate_kernel",
  // Host types naming engine type codecs (builtin-registration.md §3.6 item 1).
  "host.type_codecs",
  // Host functions with family, polymorphic and container signatures (builtin-registration.md §3.1
  // items 1–2, extensibility.md §4.2.6).
  "host.generic_signatures",
  // Host functions with named parameters, defaults and VARIADIC, and bare literals adapting into
  // container slots (builtin-registration.md §3.1 items 4–5, extensibility.md §4.2.7).
  "host.call_notation",
  // Component order: precedence by extension-level component (builtin-registration.md D1, §8 item
  // 10).
  "host.component_order",
  // Typed kernels, prepare hooks and VARIADIC "any" (builtin-registration.md §3.2 items 3–4, §3.1
  // item 4, extensibility.md §4.2.8).
  "host.typed_kernels",
  // Host set-returning functions and CREATE FUNCTION … RETURNS SETOF / TABLE
  // (builtin-registration.md §3.4 item 1, extensibility.md §4.2.9).
  "host.set_returning",
  // Host window functions and CREATE FUNCTION … WINDOW (builtin-registration.md §3.4 item 5,
  // extensibility.md §4.2.10).
  "host.window_functions",
  // Host ordered-set and hypothetical-set aggregates and ordered-set CREATE AGGREGATE
  // (builtin-registration.md §3.4 item 4, extensibility.md §4.2.11).
  "host.ordered_set_aggregates",
  "ddl.create_aggregate_ordered_set",
  // CREATE / DROP / ALTER FUNCTION … LANGUAGE internal over named kernels (builtin-registration.md
  // D12, step D12a).
  "ddl.create_function",
  "ddl.create_operator",
  "ddl.create_aggregate",
  "ddl.create_cast",
  // The `# attach: <name>` directive attaches a fresh empty read-write in-memory database to the
  // running handle before the records run, so the corpus can populate + join across attachments
  // (spec/design/attached-databases.md §6). In-memory attachments cannot survive the disk reopen, so
  // an # attach: file is # skip: disk.
  "harness.attach",
  // The `# params:` directive binds host values as $1..$N for the next record through the session's
  // query(sql, params) seam (spec/design/conformance.md §1.2).
  "harness.params",
  // The jed_tables catalog relation (I1, spec/design/introspection.md §5): a read-only computed
  // relation — one row per user table of the qualified database, derived at execution from its
  // pinned catalog snapshot; SELECT-gated like a user table; write/DDL targets are 42809.
  "introspect.tables",
  // Explicit deterministic per-column statistics and their read-only computed catalog relation
  // (P9, spec/design/statistics.md).
  "maintenance.analyze",
  // GIN term statistics: ANALYZE counts array / jsonb GIN terms and the planner prices GIN
  // predicates from them (statistics.md §4.5/§6.1).
  "maintenance.analyze_gin_terms",
  "introspect.statistics",
  // The jed_columns catalog relation (I1): one row per column of every user table — ordinal,
  // canonical type text, not_null, pk_ordinal, column_default, identity_generation,
  // generation_expression
  // (introspection.md §5).
  "introspect.columns",
  // The jed_indexes catalog relation (I2, introspection.md §5.1): one row per secondary index —
  // name, table_name, columns (text[]), is_unique, method (btree/gin/gist).
  "introspect.indexes",
  // Ordered index keys: per-element ASC/DESC + NULLS FIRST|LAST (spec/design/indexes.md §11).
  "ddl.index_key_order",
  // The jed_constraints catalog relation (I2): one row per CHECK / UNIQUE / FK / EXCLUDE
  // constraint — name, table_name, type, columns (text[]), expression, ref_table, ref_columns
  // (text[]) (introspection.md §5.1).
  "introspect.constraints",
  // The jed_sequences / jed_types / jed_type_fields catalog relations (I3, introspection.md §5.3):
  // one row per sequence (pg_sequences columns + the OWNED BY link), per user-defined type, and per
  // composite field.
  "introspect.sequences",
  "introspect.types",
  "introspect.type_fields",
  // Multi-process access through the page service (spec/design/page-service.md,
  // spec/pageservice/README.md §6).
  "file.page_service",
  // Base-table column alias lists `FROM t AS x (p, q)` (grammar.md §15, views V3): a pure
  // resolution-time relabeling of the columns a FROM item exposes.
  "query.table_column_alias",
  // Read-only views (spec/design/views.md, V1): CREATE / DROP VIEW, reading a view as the
  // equivalent derived table, `*` freezing, dependencies, re-validation, and privileges.
  "ddl.view",
  // The jed_views catalog relation (introspection.md §5.4).
  "introspect.views",
  // Materialized views and the jed_matviews catalog relation (spec/design/materialized-views.md).
  "ddl.materialized_view",
  // View text rewrites for ALTER TABLE RENAME TO / RENAME COLUMN / DROP COLUMN (views.md §7,
  // V2 + V4).
  "ddl.view_rename",
  "ddl.view_replace",
  "ddl.view_alter",
  "dml.view_write",
  "dml.view_check_option",
  "dml.view_on_conflict",
  "ddl.view_cascade",
  "ddl.view_recursive",
  "ddl.view_default",
  "ddl.view_options",
  "ddl.view_temp",
  "ddl.view_dependencies",
  "ddl.view_long_definition",
];

// THIS FILE IS THE PUBLIC API of the TS core (CLAUDE.md §2 — the embedding surface): the converged
// Database/Session handles + the value/type/error/privilege/host-seam surface an embedder needs.
// Everything re-exported below is supported; the other src/*.ts modules are internal machinery
// (parser, AST, catalog, executor internals, codecs, storage, AND the low-level `Engine` handle) and
// are NOT part of the supported API even though TS cannot language-enforce that — import only from this
// barrel. Two sanctioned internal-seam exceptions: the in-repo harness/benches/tests import the
// low-level `Engine` from ./tooling.ts, and the browser worker (web/src/lib/jed/worker.ts) deep-imports
// executor.ts/opfs.ts/parser.ts directly to keep Node `fs` out of the bundle.

// --- primary embedding API ---
export { Database, Session } from "./shared.ts";
// Host-attached databases (spec/design/attached-databases.md §4): Database.attach/detach + the memory|
// file source builders. A file source is reserved for Slice 2 (throws 0A000).
export { attachFile, attachMemory } from "./shared.ts";
export type { AttachSource, BackupForm, DeserializeOptions } from "./shared.ts";
// Change notifications (spec/design/change-notifications.md): Database.setCommitHook's event and hook.
export type { CommitEvent, CommitHook } from "./notify.ts";
export type { ExecutionPath, ExecutionStats } from "./api.ts";
export type { PlanNode } from "./executor.ts";
export { PreparedStatement, Rows, Transaction } from "./api.ts";
// The better-sqlite3-style ergonomic layer (spec/design/api.md §11): db.prepare(sql) → a Statement
// with run/get/all/iterate over native JS params + rows-as-objects. Additive — the raw Value[] path
// is unchanged.
export { Statement } from "./ergonomic.ts";
export type { JsParam, JsValue, Row, RunResult } from "./ergonomic.ts";
export { createDatabase, createMemoryDatabase, openDatabase, openRemoteDatabase } from "./file.ts";
export type {
  CreateOptions,
  Locking,
  MemoryOptions,
  OpenOptions,
  ScratchEncryption,
} from "./file.ts";
// Encryption at rest (spec/design/encryption.md): the credential CreateOptions/OpenOptions/attachFile
// take, and the Argon2id parameters a passphrase is stretched with at create.
export { DEFAULT_ARGON2_PARAMS } from "./crypto.ts";
export { DEFAULT_FLUSH_INTERVAL_MS } from "./idle_flush.ts";
export type { Argon2Params, Credential } from "./crypto.ts";
// The integrity check (spec/design/integrity-check.md): Database.integrityCheck's options and report,
// and the registered finding kinds and skip reasons (generated from spec/integrity/findings.toml).
export { IntegrityKind, IntegritySkipReason } from "./integrity_kinds.ts";
export type {
  IntegrityCheckOptions,
  IntegrityFinding,
  IntegrityKindName,
  IntegrityLevel,
  IntegrityReport,
  IntegritySkip,
  IntegritySkipReasonName,
} from "./integrity.ts";
// The Environment (spec/design/environment.md): every outside input except storage — loaded Unicode
// and time-zone data, host functions (extensibility.md §4.2), and the random + clock sources — built
// by an EnvironmentBuilder and handed to createDatabase/createMemoryDatabase/openDatabase via their options.
export { Environment, EnvironmentBuilder } from "./environment.ts";
export type { HostBatchKernel, HostFunctionSpec, HostKernel, Volatility } from "./extension.ts";
// Named kernels a database's CREATE FUNCTION … LANGUAGE internal binds (builtin-registration.md
// D12 item 1): EnvironmentBuilder.registerKernel and its contract slots.
export {
  kernelClass,
  kernelComposite,
  kernelDomain,
  kernelEnum,
  kernelType,
} from "./kernel_registry.ts";
export type { KernelField, KernelSlot, KernelSpec } from "./kernel_registry.ts";
// Engine kernels (extensibility.md §4.2.5): the jed kernels a host function may name
// (HostFunctionSpec.engineKernel) instead of supplying a callback.
export { engineKernels } from "./engine_kernel.ts";
export type { EngineKernelInfo, EngineKernelSlot } from "./engine_kernel.ts";
// Type codecs (builtin-registration.md §3.6 item 1, host-types.md §2): the named codecs a host type
// may take its input and output from (HostCodecTypeSpec.codec).
export { engineCodecs } from "./engine_codec.ts";
// The host kernel call context (extensibility.md §4.2.4): every kernel's first parameter.
export type { HostContext } from "./host_context.ts";
// Typed kernels and prepare hooks (extensibility.md §4.2.8): a call's resolved types as a kernel reads
// them (HostContext.argType / resultType), and HostFunctionSpec.prepare.
export { TypeInfo } from "./host_typeinfo.ts";
export type { TypeKind } from "./host_typeinfo.ts";
export type { HostPrepare } from "./host_prepare.ts";
// Set-returning functions (extensibility.md §4.2.9): HostFunctionSpec.setKernel's row stream and a
// RETURNS TABLE function's columns.
export type { HostColumn, HostRows, HostSetKernel } from "./host_srf.ts";
// Window functions (extensibility.md §4.2.10): HostFunctionSpec.windowKernel and its partition
// accessor.
export type { HostWindow, HostWindowKernel, WindowSeek } from "./host_window.ts";
// Lane kernels (extensibility.md §4.2.1 "Lane kernels"): a host function over typed columns.
export { HostLaneError } from "./host_lane.ts";
export type { FixedLane, HostLaneKernel, Lane, LaneOut, VarLane } from "./host_lane.ts";
// Host aggregates (extensibility.md §4.2.3): PostgreSQL's CREATE AGGREGATE with a strict transition
// function, registered with EnvironmentBuilder.registerAggregate; an ordered-set aggregate's final
// (extensibility.md §4.2.11).
export type {
  HostAggregateFinal,
  HostAggregateLaneStep,
  HostAggregateSpec,
  HostAggregateStep,
  HostOrderedSetFinal,
} from "./host_aggregate.ts";
// Host types (spec/design/host-types.md): a host-registered scalar type, its casts, operators and GiST
// operator class (EnvironmentBuilder.registerType / registerCast / registerOperator /
// registerGistOpclass), and hostValue / hostIntValue / hostBoolValue to bind one by its body or, for
// an integer-class or bool-class type (host-types.md §2.1), its integer or boolean;
// hostFloatValue / hostDecimalValue / hostIntervalValue / hostJsonbValue to bind one of a float,
// decimal, interval or jsonb class by its class's value, and hostFloat / hostDecimal / hostInterval /
// hostJsonb to read one (builtin-registration.md §7 step 6c item 6d).
export {
  DEFAULT_COERCION_COST,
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
} from "./host_type.ts";
export type { Interval } from "./interval.ts";
export type { JsonNode } from "./json.ts";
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
  GinSearchMode,
  HostGinOpclassSpec,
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
  OperatorSelectivity,
  HostTypeInput,
  HostTypeKey,
  HostTypeOutput,
  HostTypeSpec,
  HostIntTypmodApply,
  HostTypmodApply,
  HostTypmodIn,
  HostTextTypmodIn,
  HostTypmodOut,
  HostTypmodSpec,
  HostClassOf,
  HostTypmodInput,
  HostIntTypmodInput,
  HostSessionInput,
  HostIntSessionInput,
  HostSessionTypmodInput,
  HostIntSessionTypmodInput,
} from "./host_type.ts";
export {
  AdvancingClock,
  advancingClock,
  ManualClock,
  manualClock,
  osRandomSource,
  SeededRandom,
  seededRandomSource,
  wallClock,
} from "./seam.ts";
export type { ClockSource, RandomSource } from "./seam.ts";
export type { TimeZoneInfo } from "./timezone.ts";
// `Outcome` is the engine's INTERNAL materialized statement result (the pre-total-`query` shape) — NOT
// part of the public embedding surface. The public seam is `query -> Rows` (a non-query statement is a
// Rows with no output columns, carrying the command tag); `run`/`execute` return `RunResult`. Outcome
// stays exported from executor.ts for the core's own use + the test-facing tooling.ts re-export.
export { SessionKey, type SessionBinding } from "./session_binding.ts";
export type { CollationInfo, SessionOptions, TxStatus } from "./executor.ts";
export type { CommitDurability } from "./snapshot.ts";
export { intValue, nullValue, render } from "./value.ts";
export type { ThreeValued, Value } from "./value.ts";
export { EngineError, sqlStateCode } from "./errors.ts";
export type { SqlState } from "./errors.ts";
export { PrivilegeSet, Privileges, privilegeFromName } from "./privileges.ts";
export type { Privilege } from "./privileges.ts";
export { splitStatements } from "./split.ts";
export type { ScriptSummary, StatementSpan } from "./split.ts";
export {
  DEFAULT_MAX_SQL_LENGTH,
  DEFAULT_MAX_TEMP_STORAGE_BYTES,
  DEFAULT_PAGE_SIZE,
  DEFAULT_TEMP_BUFFERS,
} from "./executor.ts";

// The low-level single-threaded `Engine` handle, its functional one-shot/transaction helpers
// (execute / query / prepare / begin / create / open / commit / close / …), and the golden/byte
// tooling (loadEngine / toImage) are deliberately NOT exported here — they live in ./tooling.ts, the
// in-repo internal seam. Embedders use the Database/Session surface above.
