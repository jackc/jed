import type { Topic } from './model.ts';

const tables = 'Tables';
const views = 'Views';
const indexes = 'Indexes';
const view = 'CREATE VIEW open_issues AS SELECT id, title FROM issues WHERE status = 1;';
const snapshot =
  'CREATE MATERIALIZED VIEW backlog AS SELECT project_id, count(*) AS n FROM issues WHERE status = 1 GROUP BY project_id;';
const recent = 'SELECT id, title FROM issues WHERE status = 1';
const onCommit =
  'For temporary tables, PRESERVE ROWS is the default. DELETE ROWS empties the table at commit. DROP removes it at commit, even at the end of an autocommit statement.';

export const relations: Record<string, Topic> = {
  'create-table': {
    title: 'CREATE TABLE',
    group: tables,
    summary: 'Define a table, its column types and the rules that every write must satisfy.',
    syntax: `CREATE [ TEMP | TEMPORARY ] TABLE [ IF NOT EXISTS ] name
  ( { column type [ column_constraint ... ] | table_constraint } [, ...] )
  [ ON COMMIT { PRESERVE ROWS | DELETE ROWS | DROP } ]`,
    parameters: {
      name: 'Use a bare name or qualify it with a database attached by the host. IF NOT EXISTS skips an existing relation without comparing its definition.',
      type: 'Choose a built-in or registered type, including an optional modifier or array suffix. A serial column creates an owned sequence.',
      column_constraint:
        'Add NOT NULL, a DEFAULT expression, a generated or identity clause, a key, a CHECK or a reference.',
      table_constraint:
        'Declare composite keys, foreign keys and exclusion rules here. A CHECK can reference multiple columns.',
      'ON COMMIT': onCommit
    },
    result:
      'Creates an empty table. The host session needs permission for persistent or temporary DDL as applicable.',
    example: `CREATE TABLE issue_votes (
  issue_id bigint REFERENCES issues(id),
  voter_id bigint REFERENCES people(id),
  weight int DEFAULT 1 CHECK (weight > 0),
  PRIMARY KEY (issue_id, voter_id)
);
INSERT INTO issue_votes (issue_id, voter_id) VALUES (8, 15);
SELECT * FROM issue_votes;`,
    difference:
      'A temporary table cannot shadow a visible relation. UNLOGGED is rejected with 0A000.',
    see: [
      'constraints',
      'foreign-key',
      'generated',
      'create-table-as',
      'alter-table',
      'drop-table',
      'create-index',
      'create-sequence'
    ],
    guide: 'tables'
  },
  'create-table-as': {
    title: 'CREATE TABLE AS',
    group: tables,
    summary: 'Make an independent table from a query result.',
    syntax: `CREATE [ TEMP | TEMPORARY ] TABLE [ IF NOT EXISTS ] name
  [ ( column [, ...] ) ] [ ON COMMIT { PRESERVE ROWS | DELETE ROWS | DROP } ]
  AS query [ WITH [ NO ] DATA ]`,
    parameters: {
      column:
        'Rename output columns from left to right. Remaining names and all types come from the query.',
      query:
        'Supply a SELECT, VALUES, WITH query or set operation. Defaults, constraints and indexes are not copied.',
      'WITH NO DATA': 'Derive the columns without executing the query. WITH DATA is the default.',
      'ON COMMIT': onCommit
    },
    result: 'Later changes to the underlying tables leave this copy untouched.',
    example: `CREATE TEMP TABLE triage AS
${recent};
SELECT * FROM triage ORDER BY id;`,
    see: ['create-table', 'select-into', 'select', 'create-materialized-view'],
    guide: 'temp-tables'
  },
  'select-into': {
    title: 'SELECT INTO',
    group: tables,
    summary: 'Send a query result to a new table.',
    syntax: `SELECT [ DISTINCT [ ON ( key [, ...] ) ] ] output [, ...]
  INTO [ TEMP | TEMPORARY ] [ TABLE ] name
  [ FROM source ] [ remaining_select_clauses ]`,
    parameters: {
      output: 'Give computed expressions explicit labels for use as column names.',
      INTO: 'Place this clause before FROM in the first SELECT of the top-level query. For a set operation the table receives the combined result.'
    },
    result: 'Creates and populates a table. Query the new table to read its rows.',
    example: `SELECT id, title INTO TEMP TABLE urgent
FROM issues WHERE priority = 3;
SELECT * FROM urgent ORDER BY id;`,
    difference:
      'UNLOGGED tables are unsupported. Use CREATE TABLE AS for a name list, ON COMMIT or WITH NO DATA.',
    see: ['select', 'create-table-as', 'drop-table'],
    guide: 'tables'
  },
  'alter-table': {
    title: 'ALTER TABLE',
    group: tables,
    summary: 'Change a table, its columns or its constraints.',
    syntax: `ALTER TABLE [ IF EXISTS ] name
  { RENAME TO new_name
  | RENAME [ COLUMN ] column TO new_column
  | RENAME CONSTRAINT constraint_name TO new_name
  | action [, ...] }

action = ADD [ COLUMN ] [ IF NOT EXISTS ] column type [ constraint ... ]
       | ADD table_constraint
       | DROP [ COLUMN ] [ IF EXISTS ] column [ CASCADE | RESTRICT ]
       | DROP CONSTRAINT [ IF EXISTS ] constraint_name [ CASCADE | RESTRICT ]
       | DROP PRIMARY KEY [ CASCADE | RESTRICT ]
       | ALTER [ COLUMN ] column change

change = SET DEFAULT expression | DROP DEFAULT | { SET | DROP } NOT NULL
       | [ SET DATA ] TYPE type [ USING expression ]
       | ADD GENERATED { ALWAYS | BY DEFAULT } AS IDENTITY [ ( options ) ]
       | DROP IDENTITY [ IF EXISTS ] | identity_change [ ... ]
       | SET EXPRESSION AS ( expression ) | DROP EXPRESSION [ IF EXISTS ]
identity_change = SET GENERATED { ALWAYS | BY DEFAULT }
                | SET sequence_option | RESTART [ [ WITH ] value ]`,
    parameters: {
      action:
        'Combine changes with commas. Actions apply left to right and succeed or fail together. Issue each rename separately.',
      USING:
        'Compute the replacement value from the old row. Without USING, the old value must be convertible by assignment.',
      DEFAULT:
        'Changing a default affects future writes. Adding a column with a default supplies values for existing rows.',
      IDENTITY:
        'Adding identity requires an integer column already declared NOT NULL without a default.'
    },
    result: 'Existing rows must satisfy the new definition. Dropping a column discards its data.',
    example: `ALTER TABLE issues ADD COLUMN reviewed boolean DEFAULT false;
UPDATE issues SET reviewed = true WHERE id = 8 RETURNING title, reviewed;`,
    see: ['create-table', 'constraints', 'generated', 'alter-sequence', 'drop-table'],
    guide: 'tables'
  },
  'drop-table': {
    title: 'DROP TABLE',
    group: tables,
    summary: 'Remove tables and all their rows and indexes.',
    syntax: 'DROP TABLE [ IF EXISTS ] name [, ...] [ CASCADE | RESTRICT ]',
    parameters: {
      name: 'All named tables are removed together. IF EXISTS skips missing names. A foreign key between two tables being dropped does not block the command.',
      RESTRICT:
        'The default rejects external dependencies with 2BP01. CASCADE removes dependent views and foreign key constraints. A referencing table survives.'
    },
    result: 'Removes the selected definitions. To keep the schema and clear rows, use DELETE.',
    setup: 'CREATE TEMP TABLE issue_backup AS SELECT * FROM issues;',
    example: 'DROP TABLE issue_backup;',
    see: ['delete', 'create-table', 'create-table-as', 'foreign-key'],
    guide: 'tables'
  },
  'create-index': {
    title: 'CREATE INDEX',
    group: indexes,
    summary: 'Build an access path over a table or materialized view.',
    syntax: `CREATE [ UNIQUE ] INDEX [ [ IF NOT EXISTS ] name ] ON relation
  [ USING { btree | gin | gist } ] ( key [, ...] ) [ WHERE predicate ]
key = { column | function_call | ( expression ) } [ opclass ]
      [ ASC | DESC ] [ NULLS { FIRST | LAST } ]`,
    parameters: {
      name: 'Omit the name to derive one from the table and keys. IF NOT EXISTS requires a name.',
      USING:
        'B-tree is the default for ordered lookup. GIN indexes elements such as array members and JSONB terms. GiST supports range searches and registered operator classes.',
      key: 'Only B-tree keys accept ordering options and UNIQUE. By default ASC puts NULL last and DESC puts NULL first.',
      predicate:
        'A partial index includes only rows where the predicate is true. Use immutable expressions for the keys and predicate.'
    },
    result:
      'Builds the index over existing rows and maintains it on writes. Existing duplicate non-null keys prevent a unique build (23505).',
    example: `CREATE INDEX open_by_priority ON issues
  (priority DESC, id) WHERE status = 1;
EXPLAIN SELECT id FROM issues
WHERE status = 1 ORDER BY priority DESC, id LIMIT 2;`,
    difference: 'CREATE INDEX has no CONCURRENTLY, INCLUDE or NULLS NOT DISTINCT option.',
    see: ['drop-index', 'reindex', 'analyze', 'explain', 'constraints'],
    guide: 'indexes'
  },
  'drop-index': {
    title: 'DROP INDEX',
    group: indexes,
    summary: 'Remove a secondary index while keeping its table.',
    syntax: 'DROP INDEX [ IF EXISTS ] name [, ...] [ CASCADE | RESTRICT ]',
    parameters: {
      name: 'Use the index name. Removing a standalone UNIQUE index also stops its uniqueness checks. For an index owned by a constraint, drop the constraint with ALTER TABLE instead (2BP01).'
    },
    result: 'The table rows remain available. The planner may choose another access path.',
    setup: 'CREATE INDEX issue_titles ON issues (title);',
    example: 'DROP INDEX issue_titles;',
    difference: 'CONCURRENTLY is unavailable for DROP INDEX.',
    see: ['create-index', 'alter-table', 'reindex'],
    guide: 'indexes'
  },
  reindex: {
    title: 'REINDEX',
    group: indexes,
    summary: 'Rebuild secondary indexes from stored definitions and current rows.',
    syntax: `REINDEX [ ( option [, ...] ) ] { INDEX | TABLE } [ CONCURRENTLY ] name
REINDEX [ ( option [, ...] ) ] { DATABASE | SYSTEM } [ CONCURRENTLY ] [ name ]
option = { VERBOSE | CONCURRENTLY } [ boolean ]`,
    parameters: {
      INDEX:
        'Rebuild one named secondary index. TABLE rebuilds all secondary indexes on a table, including constraint indexes.',
      DATABASE:
        'Rebuild user indexes for the database. SYSTEM has no system indexes to rebuild. These forms and CONCURRENTLY require autocommit.',
      CONCURRENTLY:
        'Uses the ordinary single-writer rebuild. SYSTEM CONCURRENTLY is rejected. VERBOSE has no notice output.'
    },
    result:
      'Preserves rows and index names. A rebuild can fail if existing keys violate the rebuilt constraint.',
    example: 'REINDEX INDEX ix_recent;',
    difference:
      'The primary key is part of the table itself. REINDEX TABLE leaves it in place. TABLESPACE is unsupported (0A000).',
    see: ['create-index', 'analyze'],
    guide: 'indexes'
  },
  'create-view': {
    title: 'CREATE VIEW',
    group: views,
    summary: 'Give a query a name and evaluate it whenever the view is read.',
    syntax: `CREATE [ OR REPLACE ] [ TEMP | TEMPORARY ] [ RECURSIVE ]
  VIEW [ IF NOT EXISTS ] name [ ( column [, ...] ) ]
  [ WITH ( option [ = value ] [, ...] ) ] AS query
  [ WITH [ CASCADED | LOCAL ] CHECK OPTION ]`,
    parameters: {
      query:
        'A view stores its query. A star expands at definition time. RECURSIVE requires a column list and allows the query to reference the view.',
      'OR REPLACE':
        'Keep existing output column names and types in order. New columns can go at the end.',
      option:
        'security_invoker checks underlying read permissions for the caller. security_barrier controls the view barrier setting.',
      'CHECK OPTION':
        'Reject writes that would leave the view. LOCAL checks this layer and underlying check options. CASCADED, the default, checks the full chain.'
    },
    result:
      'Simple single-relation views can pass writes through to their base relation. Grouped or joined results are read-only.',
    example: view + '\nSELECT * FROM open_issues ORDER BY id;',
    difference: 'Views cannot live in or read from attached databases.',
    see: ['alter-view', 'drop-view', 'create-materialized-view', 'select', 'with'],
    guide: 'views'
  },
  'alter-view': {
    title: 'ALTER VIEW',
    group: views,
    summary: 'Rename a view or column, change defaults or adjust view options.',
    syntax: `ALTER VIEW [ IF EXISTS ] name
  { RENAME TO new_name | RENAME [ COLUMN ] column TO new_column
  | action [, ...] }
action = ALTER [ COLUMN ] column { SET DEFAULT expression | DROP DEFAULT }
       | SET ( option [ = value ] [, ...] ) | RESET ( option [, ...] )`,
    parameters: {
      column:
        'A view default supplies a value for writes through the view before any base-table default.',
      option:
        'Set or reset security_invoker, security_barrier or check_option. Use a separate command for a rename.'
    },
    result: 'Changes the view definition. Use CREATE OR REPLACE VIEW to edit the query itself.',
    setup: view,
    example:
      'ALTER VIEW open_issues RENAME COLUMN title TO subject;\nSELECT subject FROM open_issues ORDER BY id;',
    see: ['create-view', 'drop-view'],
    guide: 'views'
  },
  'drop-view': {
    title: 'DROP VIEW',
    group: views,
    summary: 'Remove named queries without removing their source tables.',
    syntax: 'DROP VIEW [ IF EXISTS ] name [, ...] [ CASCADE | RESTRICT ]',
    parameters: {
      name: 'List one or more ordinary views. IF EXISTS skips missing names.',
      CASCADE:
        'Also remove dependent views. RESTRICT, the default, fails if dependent objects remain.'
    },
    result: 'Only the definitions disappear. Rows in the base tables remain available.',
    setup: view,
    example: 'DROP VIEW open_issues;\nSELECT count(*) FROM issues;',
    see: ['create-view', 'drop-materialized-view'],
    guide: 'views'
  },
  'create-materialized-view': {
    title: 'CREATE MATERIALIZED VIEW',
    group: views,
    summary: 'Store the result of a query for repeated reads and later refresh.',
    syntax: `CREATE MATERIALIZED VIEW [ IF NOT EXISTS ] name [ ( column [, ...] ) ]
  AS query [ WITH [ NO ] DATA ]`,
    parameters: {
      query: 'Define the rows and types. Use the optional name list to rename output columns.',
      'WITH DATA':
        'Populate immediately by default. WITH NO DATA saves only the definition. Reading an unpopulated view raises 55000 until refresh.'
    },
    result:
      'A read-only relation that can be indexed. Writes to its sources become visible in the view on refresh.',
    example: snapshot + '\nSELECT * FROM backlog ORDER BY project_id;',
    difference: 'A materialized view cannot live in or read from an attached database.',
    see: [
      'refresh-materialized-view',
      'alter-materialized-view',
      'drop-materialized-view',
      'create-index',
      'create-view'
    ],
    guide: 'materialized-views'
  },
  'refresh-materialized-view': {
    title: 'REFRESH MATERIALIZED VIEW',
    group: views,
    summary: 'Replace the stored rows using the defining query.',
    syntax: 'REFRESH MATERIALIZED VIEW [ CONCURRENTLY ] name [ WITH [ NO ] DATA ]',
    parameters: {
      CONCURRENTLY:
        'Requires a populated view and a unique index on plain columns covering all rows. Cannot be combined with WITH NO DATA.',
      'WITH NO DATA':
        'Discard stored rows and leave the view unreadable until the next refresh with data.'
    },
    result: 'Rebuilds the stored rows and their indexes. Reads see the replacement after commit.',
    difference: 'A concurrent refresh still rebuilds the whole result in jed.',
    setup: snapshot,
    example:
      'UPDATE issues SET status = 0 WHERE id = 8;\nREFRESH MATERIALIZED VIEW backlog;\nSELECT * FROM backlog ORDER BY project_id;',
    see: ['create-materialized-view', 'create-index'],
    guide: 'materialized-views'
  },
  'alter-materialized-view': {
    title: 'ALTER MATERIALIZED VIEW',
    group: views,
    summary: 'Rename a materialized view or one of its output columns.',
    syntax: `ALTER MATERIALIZED VIEW [ IF EXISTS ] name
  RENAME { TO new_name | [ COLUMN ] column TO new_column }`,
    parameters: {
      name: 'Identify a stored view. IF EXISTS skips a missing view.',
      column: 'Use the current output name. The new name must be unique within the result.'
    },
    result: 'Keeps the stored rows and the query used by future refreshes.',
    setup: snapshot,
    example:
      'ALTER MATERIALIZED VIEW backlog RENAME COLUMN n TO open_count;\nSELECT * FROM backlog ORDER BY project_id;',
    see: ['create-materialized-view', 'refresh-materialized-view'],
    guide: 'materialized-views'
  },
  'drop-materialized-view': {
    title: 'DROP MATERIALIZED VIEW',
    group: views,
    summary: 'Remove a stored query, its rows and its indexes.',
    syntax: 'DROP MATERIALIZED VIEW [ IF EXISTS ] name [, ...] [ CASCADE | RESTRICT ]',
    parameters: {
      name: 'Use the materialized view name. IF EXISTS skips a missing name.',
      RESTRICT:
        'The default blocks removal when other views depend on the result. Use CASCADE to remove those views too.'
    },
    result: 'Leaves the source tables and their data intact.',
    setup: snapshot,
    example: 'DROP MATERIALIZED VIEW backlog;',
    see: ['create-materialized-view', 'drop-view'],
    guide: 'materialized-views'
  }
};
