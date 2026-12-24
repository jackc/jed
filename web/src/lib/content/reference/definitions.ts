import type { Topic } from './model.ts';

const sequences = 'Sequences';
const types = 'Types and domains';
const routines = 'Functions, operators, aggregates and casts';

const sequence = 'CREATE SEQUENCE issue_numbers START WITH 21;';
const severity = "CREATE TYPE severity AS ENUM ('low', 'normal', 'critical');";
const priority = 'CREATE DOMAIN priority_code AS bigint CHECK (VALUE BETWEEN 0 AND 3);';
const heading = `CREATE FUNCTION heading(text) RETURNS text
  LANGUAGE internal AS 'text_upper';`;
const addDays = `CREATE FUNCTION add_days(bigint, bigint) RETURNS bigint
  LANGUAGE internal AS 'int64_add';`;
const plus = `CREATE OPERATOR ### (
  FUNCTION = add_days, LEFTARG = bigint, RIGHTARG = bigint
);`;
const gather = `CREATE AGGREGATE list_titles(text, text)
  (KERNEL = 'text_string_agg');`;
const shortPriority = `${priority}
CREATE FUNCTION short_priority(priority_code) RETURNS smallint
  LANGUAGE internal AS 'int64_to_int16';`;
const priorityCast = `CREATE CAST (priority_code AS smallint)
  WITH FUNCTION short_priority(priority_code);`;

const missing = 'Skip a missing object. Other errors still stop the statement.';
const dependencies =
  'RESTRICT (the default) refuses a dependency with 2BP01. CASCADE can drop dependent views. A stored expression such as a CHECK or index key still blocks CASCADE with 0A000.';
const functionIdentity =
  'Use the input types to select an overload. An empty list selects a zero-argument function. Omit the parentheses only for a unique name. Parameter names do not affect the match.';

export const definitions: Record<string, Topic> = {
  'create-sequence': {
    title: 'CREATE SEQUENCE',
    group: sequences,
    summary: 'Create a named counter for generating integers.',
    syntax: `CREATE SEQUENCE [ IF NOT EXISTS ] name
  [ AS { smallint | integer | bigint } ]
  [ INCREMENT [ BY ] step ]
  [ MINVALUE minimum | NO MINVALUE ]
  [ MAXVALUE maximum | NO MAXVALUE ]
  [ START [ WITH ] first ] [ CACHE size ] [ [ NO ] CYCLE ]`,
    parameters: {
      name: 'Sequences share names with tables, views and indexes. IF NOT EXISTS skips an existing relation.',
      AS: 'The integer type sets the allowed range. It defaults to bigint. The result of nextval is always bigint.',
      INCREMENT: 'Use a signed, nonzero integer. The default step is 1.',
      'MINVALUE, MAXVALUE, START':
        'An ascending counter starts at its minimum (default 1) and runs up to the type maximum. A descending one starts at its maximum (default −1) and runs down to the type minimum. START overrides the first value.',
      'CACHE, CYCLE':
        'The cache size must be positive. CYCLE wraps at the bound. By default the counter stops with an error.'
    },
    result:
      'Creates the counter. Call nextval to advance it and currval to read the last value obtained in this session.',
    example: `${sequence}
INSERT INTO issues (id, title, project_id, status, priority)
VALUES (nextval('issue_numbers'), 'Check the dashboard', 2, 1, 1)
RETURNING id, title;`,
    difference:
      'Sequence changes roll back with the transaction. jed records CACHE but always advances one value at a time. OWNED BY is unavailable.',
    see: ['alter-sequence', 'drop-sequence', 'generated', 'insert'],
    guide: 'tables'
  },
  'alter-sequence': {
    title: 'ALTER SEQUENCE',
    group: sequences,
    summary: 'Restart or rename a sequence, or change its options.',
    syntax: `ALTER SEQUENCE [ IF EXISTS ] name
  { RENAME TO new_name | option [ ... ] }

option = INCREMENT [ BY ] step
       | MINVALUE minimum | NO MINVALUE
       | MAXVALUE maximum | NO MAXVALUE
       | START [ WITH ] first | RESTART [ [ WITH ] next ]
       | CACHE size | [ NO ] CYCLE`,
    parameters: {
      'IF EXISTS': missing,
      RESTART:
        'The next call to nextval returns the supplied value. Without a value it returns the configured start.',
      START:
        'Change the start for future restarts. This alone leaves the counter at its current value.',
      option:
        'Use each option at most once. Changes must leave the start and current or restarted value within the new bounds.',
      'RENAME TO':
        'Use this action alone. Update calls that refer to the old name in application SQL.'
    },
    result:
      'Changes the counter in the current transaction. Inspect the settings in jed_sequences.',
    setup: sequence,
    example: `ALTER SEQUENCE issue_numbers INCREMENT BY 5 RESTART WITH 101;
SELECT nextval('issue_numbers') AS next_issue_id;`,
    difference:
      'Changing the value type with AS, moving to a schema and setting ownership are unsupported.',
    see: ['create-sequence', 'drop-sequence'],
    guide: 'introspection'
  },
  'drop-sequence': {
    title: 'DROP SEQUENCE',
    group: sequences,
    summary: 'Remove one or more named counters.',
    syntax: 'DROP SEQUENCE [ IF EXISTS ] name [, ...] [ CASCADE | RESTRICT ]',
    parameters: {
      'IF EXISTS': missing,
      RESTRICT:
        'The default protects sequences referenced by views and column defaults. A missing sequence raises 42P01.',
      CASCADE:
        'Remove dependent views. An identity column owns its sequence and prevents the drop even with CASCADE.'
    },
    result: 'Deletes the counters. Previously assigned IDs in tables keep their values.',
    setup: sequence,
    example: `DROP SEQUENCE issue_numbers;
SELECT count(*) AS remaining FROM jed_sequences WHERE name = 'issue_numbers';`,
    difference:
      'CASCADE cannot remove a column default or the sequence owned by a serial column (0A000).',
    see: ['create-sequence', 'alter-sequence', 'alter-table'],
    guide: 'tables'
  },
  'create-type': {
    title: 'CREATE TYPE',
    group: types,
    summary: 'Define a composite row type or an ordered set of enum labels.',
    syntax: `CREATE TYPE name AS ( field type [ NOT NULL ] [, ...] )
CREATE TYPE name AS ENUM ( [ 'label' [, ...] ] )`,
    parameters: {
      name: 'Choose a name distinct from existing composites, enums and domains.',
      field:
        'Each field needs a distinct name and a known type. Construct a value with ROW and cast it to the new type.',
      label:
        'Enum labels sort in declaration order. Case and spaces matter. Labels are unique and limited to 63 UTF-8 bytes.'
    },
    result:
      'Makes the type available to columns, expressions and function signatures. Inspect it in jed_types.',
    example: `CREATE TYPE issue_ref AS (number bigint NOT NULL, title text);
SELECT ROW(id, title)::issue_ref AS ticket
FROM issues WHERE status = 1 ORDER BY id;`,
    difference:
      'jed allows NOT NULL on composite fields. Duplicate enum labels raise 42710. Creating custom base and range types in SQL is unsupported.',
    see: ['alter-type', 'drop-type', 'create-domain', 'create-table'],
    guide: 'types'
  },
  'alter-type': {
    title: 'ALTER TYPE',
    group: types,
    summary: 'Insert a label into an enum’s sort order.',
    syntax: `ALTER TYPE name ADD VALUE [ IF NOT EXISTS ] 'new_label'
  [ { BEFORE | AFTER } 'existing_label' ]`,
    parameters: {
      name: 'Choose an enum. A composite type raises 42809.',
      'IF NOT EXISTS':
        'Keep an existing label at its current position. Without this option a duplicate raises 42710.',
      'BEFORE, AFTER':
        'Insert next to the named label. An unknown neighbor raises 22023. Omit both to append at the end.'
    },
    result:
      'The new label is immediately usable in the same transaction. enum_range shows the updated order.',
    setup: severity,
    example: `ALTER TYPE severity ADD VALUE 'high' BEFORE 'critical';
SELECT enum_range(NULL::severity) AS levels;`,
    difference:
      'PostgreSQL can require a commit before using a new label. jed only implements ADD VALUE. Renaming labels or altering composite fields raises 0A000.',
    see: ['create-type', 'drop-type'],
    guide: 'types'
  },
  'drop-type': {
    title: 'DROP TYPE',
    group: types,
    summary: 'Remove a named composite, enum or domain.',
    syntax: 'DROP TYPE [ IF EXISTS ] name [ CASCADE | RESTRICT ]',
    parameters: {
      name: 'Specify one user-defined type. Use DROP DOMAIN to require a domain.',
      'IF EXISTS': missing,
      'CASCADE, RESTRICT': dependencies
    },
    result:
      'Removes the type from jed_types. A missing type raises 42704 unless IF EXISTS is present.',
    setup: severity,
    example: `DROP TYPE severity;
SELECT count(*) AS remaining FROM jed_types WHERE name = 'severity';`,
    difference: 'CASCADE cannot remove columns or composite fields that use the type.',
    see: ['create-type', 'alter-type', 'drop-domain'],
    guide: 'types'
  },
  'create-domain': {
    title: 'CREATE DOMAIN',
    group: types,
    summary: 'Give a base type a name, reusable constraints and an optional default.',
    syntax: `CREATE DOMAIN name [ AS ] type
  [ COLLATE "collation" ] [ DEFAULT expression ]
  [ [ CONSTRAINT constraint_name ] { NOT NULL | NULL | CHECK ( condition ) } ] ...`,
    parameters: {
      type: 'The base type determines the value representation and operations. A domain can build on another domain.',
      COLLATE: 'Choose a loaded collation for a collatable type.',
      DEFAULT: 'Use this expression for omitted values unless the column supplies its own default.',
      CHECK:
        'Write VALUE to reference the value being assigned. A false check raises 23514. A null check result passes, so add NOT NULL to forbid null values.'
    },
    result:
      'Checks the constraints on assignment and casts to the domain. Expressions operate on the base type.',
    example: `${priority}
SELECT id, priority::priority_code AS checked
FROM issues WHERE status = 1 ORDER BY id;`,
    see: ['alter-domain', 'drop-domain', 'create-type', 'create-table'],
    guide: 'types'
  },
  'alter-domain': {
    title: 'ALTER DOMAIN',
    group: types,
    summary: 'Change a domain’s rules or name, or check existing values.',
    syntax: `ALTER DOMAIN name
  { SET DEFAULT expression | DROP DEFAULT
  | { SET | DROP } NOT NULL
  | ADD [ CONSTRAINT constraint_name ] NOT NULL
  | ADD [ CONSTRAINT constraint_name ] CHECK ( condition ) [ NOT VALID ]
  | DROP CONSTRAINT [ IF EXISTS ] constraint_name [ CASCADE | RESTRICT ]
  | VALIDATE CONSTRAINT constraint_name
  | RENAME CONSTRAINT constraint_name TO new_name
  | RENAME TO new_name }`,
    parameters: {
      DEFAULT: 'Change the fallback for future assignments. Existing rows are unchanged.',
      'NOT NULL':
        'Setting the constraint checks existing values for nulls. NOT VALID is unavailable for NOT NULL.',
      'ADD, VALIDATE':
        'ADD checks stored values unless NOT VALID is present. New assignments must still pass. VALIDATE later checks the stored values.',
      'DROP CONSTRAINT': 'Remove the named constraint. IF EXISTS skips a missing constraint.',
      RENAME: 'Change the name of a constraint or the domain itself.'
    },
    result:
      'Changes one property. Validation can fail if a table uses the domain inside an array or composite.',
    setup: 'CREATE DOMAIN priority_code AS bigint;',
    example: `ALTER DOMAIN priority_code
  ADD CONSTRAINT in_range CHECK (VALUE BETWEEN 0 AND 3) NOT VALID;
ALTER DOMAIN priority_code VALIDATE CONSTRAINT in_range;
SELECT priority::priority_code FROM issues WHERE id = 14;`,
    difference:
      'A dependent view or stored expression naming the domain as a type can prevent renaming it (0A000).',
    see: ['create-domain', 'drop-domain', 'alter-table'],
    guide: 'types'
  },
  'drop-domain': {
    title: 'DROP DOMAIN',
    group: types,
    summary: 'Remove one or more domain definitions.',
    syntax: 'DROP DOMAIN [ IF EXISTS ] name [, ...] [ CASCADE | RESTRICT ]',
    parameters: {
      name: 'Each name must identify a domain. An enum or composite raises 42809.',
      'IF EXISTS': missing,
      'CASCADE, RESTRICT': dependencies
    },
    result: 'Removes the domains and leaves their base types in place.',
    setup: priority,
    example: `DROP DOMAIN priority_code;
SELECT count(*) AS remaining FROM jed_types WHERE name = 'priority_code';`,
    difference:
      'Remove dependent columns, composite fields and derived domains before dropping the domain. CASCADE does not remove them.',
    see: ['create-domain', 'alter-domain', 'drop-type'],
    guide: 'types'
  },
  'create-function': {
    title: 'CREATE FUNCTION',
    group: routines,
    summary: 'Give an available engine or host implementation a SQL name and signature.',
    syntax: `CREATE [ OR REPLACE ] FUNCTION name ( [ parameter [, ...] ] )
  RETURNS { type | SETOF type | TABLE ( column type [, ...] ) }
  LANGUAGE internal AS 'kernel'
  [ WINDOW ] [ IMMUTABLE | STABLE | VOLATILE ]
  [ STRICT | RETURNS NULL ON NULL INPUT | CALLED ON NULL INPUT ]
  [ [ NOT ] LEAKPROOF ] [ COST cost ] [ ROWS rows ]

parameter = [ VARIADIC ] [ parameter_name ] type [ { DEFAULT | = } expression ]`,
    parameters: {
      'OR REPLACE':
        'Replace a matching definition. Preserve the result type, existing parameter names and defaults for parameters that had them.',
      parameter:
        'Input types distinguish overloads. Give trailing parameters defaults to make them optional. A final VARIADIC parameter receives an array.',
      kernel:
        'Use an engine kernel name or a qualified kernel registered by the host. A missing kernel raises 42883. Host kernels require the allow_host_kernels permission.',
      RETURNS:
        'The result must match the kernel. SETOF and TABLE produce rows in FROM. ROWS supplies an estimate. WINDOW requires a window implementation and calls with OVER.',
      'Function properties':
        'Options can appear in any order. Specified volatility, null handling, leakproof status and cost must agree with the implementation (22023).'
    },
    result:
      'Registers a function in this database. Inspect its signature and binding in jed_functions.',
    example: `${heading}
SELECT id, heading(title) AS heading
FROM issues WHERE project_id = 2 ORDER BY id;`,
    difference:
      'Only LANGUAGE internal is available. SQL bodies, procedural languages and dynamic library loading are unsupported.',
    see: ['alter-function', 'drop-function', 'create-operator', 'create-aggregate', 'create-cast'],
    guide: 'functions'
  },
  'alter-function': {
    title: 'ALTER FUNCTION',
    group: routines,
    summary: 'Rename a function without changing its signature.',
    syntax: `ALTER FUNCTION name [ ( [ [ VARIADIC ] [ parameter_name ] type [, ...] ] ) ]
  RENAME TO new_name`,
    parameters: {
      name: functionIdentity,
      new_name: 'The new name and argument types must be available.'
    },
    result:
      'Calls use the new name. Renaming fails with 0A000 if another definition or stored expression depends on the function.',
    setup: heading,
    example: `ALTER FUNCTION heading(text) RENAME TO ticket_heading;
SELECT ticket_heading(title) FROM issues WHERE id = 8;`,
    difference: 'RENAME TO is the only supported ALTER FUNCTION action.',
    see: ['create-function', 'drop-function'],
    guide: 'functions'
  },
  'drop-function': {
    title: 'DROP FUNCTION',
    group: routines,
    summary: 'Remove selected function definitions from the database.',
    syntax: `DROP FUNCTION [ IF EXISTS ] function_reference [, ...] [ CASCADE | RESTRICT ]

function_reference = name [ ( [ [ VARIADIC ] [ parameter_name ] type [, ...] ] ) ]`,
    parameters: {
      function_reference: functionIdentity,
      'IF EXISTS': missing,
      'CASCADE, RESTRICT':
        dependencies +
        ' CASCADE also removes operators, aggregates and casts bound to the function.'
    },
    result:
      'Removes the selected overloads. Other signatures stay available. A missing function raises 42883.',
    setup: heading,
    example: `DROP FUNCTION heading(text);
SELECT count(*) AS remaining FROM jed_functions WHERE name = 'heading';`,
    see: ['create-function', 'alter-function', 'drop-aggregate'],
    guide: 'functions'
  },
  'create-operator': {
    title: 'CREATE OPERATOR',
    group: routines,
    summary: 'Bind a prefix or binary operator symbol to a function.',
    syntax: `CREATE OPERATOR symbol (
  { FUNCTION | PROCEDURE } = function_name,
  [ LEFTARG = type, ] RIGHTARG = type
  [, COMMUTATOR = symbol ] [, NEGATOR = symbol ]
  [, RESTRICT = { match | matching | opaque } ]
)`,
    parameters: {
      symbol:
        'Choose an operator token. A built-in already handling the operand types prevents a duplicate (42723).',
      'FUNCTION, PROCEDURE': 'Name a function that takes exactly the operand types.',
      'LEFTARG, RIGHTARG': 'Omit LEFTARG for a prefix operator. RIGHTARG is always required.',
      'COMMUTATOR, NEGATOR':
        'Identify an operator with swapped inputs or the opposite truth value. COMMUTATOR requires two operands. NEGATOR requires a Boolean result.',
      RESTRICT: 'For a Boolean result, specify how the planner should estimate selectivity.'
    },
    result:
      'Registers the symbol for those operand types in jed_operators. A partner symbol can be defined later.',
    setup: addDays,
    example: `${plus}
SELECT id, updated ### 7 AS review_day FROM issues WHERE id = 8;`,
    difference: 'RESTRICT names a selectivity class. JOIN, HASHES and MERGES are unavailable.',
    see: ['drop-operator', 'create-function'],
    guide: 'operators'
  },
  'drop-operator': {
    title: 'DROP OPERATOR',
    group: routines,
    summary: 'Remove one or more operator overloads by operand types.',
    syntax: `DROP OPERATOR [ IF EXISTS ] symbol ( { type | NONE }, type ) [, ...]
  [ CASCADE | RESTRICT ]`,
    parameters: {
      symbol: 'Specify both operand slots. Write NONE as the left operand for a prefix operator.',
      'IF EXISTS': missing,
      'CASCADE, RESTRICT': dependencies
    },
    result:
      'Removes the selected overload and clears partner links. Its function remains callable.',
    setup: `${addDays}\n${plus}`,
    example: `DROP OPERATOR ### (bigint, bigint);
SELECT add_days(updated, 7) AS review_day FROM issues WHERE id = 8;`,
    see: ['create-operator', 'drop-function'],
    guide: 'operators'
  },
  'create-aggregate': {
    title: 'CREATE AGGREGATE',
    group: routines,
    summary: 'Define a function that combines rows into one value per group.',
    syntax: `CREATE AGGREGATE name ( arguments ) (
  SFUNC = step, STYPE = state_type
  [, FINALFUNC = finish ] [, FINALFUNC_EXTRA ] [, INITCOND = 'initial' ]
  [, COMBINEFUNC = combine ]
  [, MSFUNC = add, MINVFUNC = remove, MSTYPE = moving_type
     [, MFINALFUNC = moving_finish ] [, MINITCOND = 'moving_initial' ] ]
  [, HYPOTHETICAL ]
)
CREATE AGGREGATE name ( arguments ) ( KERNEL = { 'kernel' | kernel } )

arguments = * | arg [, ...] | [ arg [, ...] ] ORDER BY arg [, ...]
arg = [ argument_name ] type`,
    parameters: {
      arguments:
        'Use * for no arguments. For an ordered-set aggregate put direct arguments before ORDER BY and aggregated values after it. HYPOTHETICAL applies to ordered sets.',
      'SFUNC, STYPE':
        'Each step accepts the current state and input values, returning the new state. INITCOND sets the starting state. A strict step without it uses the first non-null input of the state type.',
      FINALFUNC:
        'Compute a result from the state and any direct arguments. FINALFUNC_EXTRA supplies additional typed null arguments. Without a final function the state is the result.',
      'COMBINEFUNC, MSFUNC':
        'jed validates and records COMBINEFUNC but never calls it. Moving aggregates can add and remove rows from a window. Moving options are unavailable for ordered sets.',
      KERNEL:
        'Bind an available aggregate implementation directly. This form excludes other attributes and ordered-set arguments.'
    },
    result:
      'Creates an aggregate callable in grouped queries. Inspect the definition in jed_aggregates.',
    example: `${gather}
SELECT project_id, list_titles(title, ', ' ORDER BY id) AS titles
FROM issues WHERE status = 1
GROUP BY project_id ORDER BY project_id;`,
    difference: 'KERNEL is a jed extension. OR REPLACE and VARIADIC arguments are unsupported.',
    see: ['drop-aggregate', 'create-function', 'group-by'],
    guide: 'aggregates'
  },
  'drop-aggregate': {
    title: 'DROP AGGREGATE',
    group: routines,
    summary: 'Remove aggregates identified by their input signatures.',
    syntax: `DROP AGGREGATE [ IF EXISTS ] name ( arguments ) [, ...] [ CASCADE | RESTRICT ]

arguments = * | arg [, ...] | [ arg [, ...] ] ORDER BY arg [, ...]
arg = [ argument_name ] type`,
    parameters: {
      arguments:
        'Always include the argument list. Use * for a zero-argument aggregate. An ordered-set signature can list all argument types in order or include ORDER BY.',
      'IF EXISTS': missing,
      'CASCADE, RESTRICT': dependencies
    },
    result:
      'Deletes the selected aggregate definitions. A name identifying a scalar function raises 42809.',
    setup: gather,
    example: `DROP AGGREGATE list_titles(text, text);
SELECT count(*) AS remaining FROM jed_aggregates WHERE name = 'list_titles';`,
    see: ['create-aggregate', 'drop-function'],
    guide: 'aggregates'
  },
  'create-cast': {
    title: 'CREATE CAST',
    group: routines,
    summary: 'Register a conversion from one concrete type to another.',
    syntax: `CREATE CAST ( source AS target )
  WITH FUNCTION name [ ( source ) ]
  [ AS ASSIGNMENT | AS IMPLICIT ]`,
    parameters: {
      'source, target':
        'At least one type must be outside the built-in set. A pair of built-in types raises 42501. A pair with an existing cast raises 42710.',
      'WITH FUNCTION':
        'Choose a scalar function taking the source value and returning the target. Specify the argument type to select an overload.',
      'AS ASSIGNMENT':
        'Allow the conversion in assignments as well as explicit casts using CAST or ::.',
      'AS IMPLICIT':
        'Also allow conversion of arguments in calls to registered functions and operators.'
    },
    result:
      'Creates an entry in jed_casts. The example illustrates a domain caveat. The catalog stores the conversion, but a cast to or from a domain uses its base type’s conversions. Call the function directly to force it.',
    setup: shortPriority,
    example: `${priorityCast}
SELECT source, target, function, context FROM jed_casts
WHERE source = 'priority_code';`,
    difference:
      'WITHOUT FUNCTION and WITH INOUT are unsupported. Built-in comparisons do not consult custom implicit casts.',
    see: ['drop-cast', 'create-function', 'create-domain'],
    guide: 'casts'
  },
  'drop-cast': {
    title: 'DROP CAST',
    group: routines,
    summary: 'Remove a conversion in one direction.',
    syntax: 'DROP CAST [ IF EXISTS ] ( source AS target ) [ CASCADE | RESTRICT ]',
    parameters: {
      'source, target':
        'Give the original source first and destination second. The reverse conversion is independent.',
      'IF EXISTS': missing,
      'CASCADE, RESTRICT': dependencies
    },
    result: 'Removes the cast definition. The supporting function remains callable.',
    setup: `${shortPriority}\n${priorityCast}`,
    example: `DROP CAST (priority_code AS smallint);
SELECT short_priority(priority) FROM issues WHERE id = 14;`,
    difference: 'A stored use can depend directly on the cast in jed and block removal with 2BP01.',
    see: ['create-cast', 'drop-function'],
    guide: 'casts'
  }
};
