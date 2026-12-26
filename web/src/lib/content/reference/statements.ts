import type { Topic } from './model.ts';

const changed =
  'Without RETURNING the statement reports the number of affected rows. RETURNING emits one result row per change.';
const writes = 'Data modification';
const queries = 'Queries';

export const statements: Record<string, Topic> = {
  select: {
    group: queries,
    title: 'SELECT',
    summary: 'Read rows, compute expressions and combine query results.',
    syntax: `[ WITH [ RECURSIVE ] cte [, ...] ]
SELECT [ DISTINCT [ ON ( key [, ...] ) ] ]
       item [, ...]
  [ INTO [ TEMP | TEMPORARY ] [ TABLE ] name ]
  [ FROM source [, ...] ]
  [ WHERE condition ]
  [ GROUP BY grouping [, ...] ]
  [ HAVING condition ]
  [ WINDOW name AS ( definition ) [, ...] ]
  [ { UNION | INTERSECT | EXCEPT } [ ALL | DISTINCT ] query ] ...
  [ ORDER BY sort_key [, ...] ]
  [ LIMIT count ] [ OFFSET count ]

item = * | source.* | expression [ [ AS ] label ]`,
    parameters: {
      expression:
        'Use * for every input column and i.* for the columns of one source. Both can appear alongside expressions. Use AS for a label that might be read as a clause. Without FROM the input is a single row with no columns.',
      source:
        'A table, view, common table expression, table function, subquery or join. Qualify ambiguous columns with their source label.',
      condition:
        'WHERE filters input rows. HAVING filters groups after aggregation. Only TRUE passes either filter.',
      grouping:
        'Each distinct combination of grouping keys gives one row. Window functions see the rows that survive HAVING.',
      sort_key:
        'Use an expression, output name or one-based column position. Include a unique tie breaker before limiting results.'
    },
    result:
      'The selected columns in list order. Duplicates survive unless removed by DISTINCT or a set operation. Only ORDER BY guarantees row order.',
    example: `SELECT i.id, i.title, p.project_name
FROM issues AS i JOIN projects AS p ON p.id = i.project_id
WHERE i.status = 1
ORDER BY i.priority DESC, i.id;`,
    difference:
      'Row locking clauses such as FOR UPDATE and SKIP LOCKED are unavailable. LIMIT and OFFSET take integer literals or parameters.',
    see: [
      'with',
      'distinct',
      'from',
      'aliases',
      'join',
      'where',
      'group-by',
      'having',
      'window',
      'set-operations',
      'order-by',
      'limit',
      'select-into',
      'values'
    ],
    guide: 'select'
  },
  values: {
    group: queries,
    title: 'VALUES',
    summary: 'Construct rows directly from expressions.',
    syntax: `VALUES ( expression [, ...] ) [, ...]
  [ ORDER BY sort_key [, ...] ] [ LIMIT count ] [ OFFSET count ]`,
    parameters: {
      expression:
        'Every row needs the same number of fields. jed finds a common type for each column across the rows. Cast ambiguous values explicitly.',
      'column names':
        'The default names are column1, column2 and so on. As a FROM source, wrap VALUES in parentheses and give it a table alias and optional column aliases.'
    },
    result: 'One row per parenthesized list. Use ORDER BY to guarantee their order.',
    example: `SELECT i.title, s.reason
FROM (VALUES (1, 'needs owner'), (14, 'high priority')) AS s(id, reason)
JOIN issues AS i ON i.id = s.id
ORDER BY i.id;`,
    see: ['select', 'insert', 'from', 'set-operations'],
    guide: 'select'
  },
  with: {
    group: queries,
    title: 'WITH',
    aliases: ['WITH RECURSIVE'],
    summary: 'Name intermediate results for one statement, including recursive queries and writes.',
    syntax: `WITH [ RECURSIVE ] cte [, ...] statement
cte = name [ ( column [, ...] ) ] AS [ [ NOT ] MATERIALIZED ]
      ( statement ) [ search_clause ] [ cycle_clause ]
statement = query | insert | update | delete | merge`,
    parameters: {
      name: 'Later items and the main statement can use this name like a table. A column list renames the output columns.',
      RECURSIVE:
        'Combine a starting query with a recursive step using UNION or UNION ALL. The step reads the previous round. Stop when it produces no rows. UNION discards duplicates across rounds.',
      MATERIALIZED:
        'Request a shared result. NOT MATERIALIZED permits eligible queries to be folded into their uses. For a write, use RETURNING to supply columns to other parts of the statement.'
    },
    result:
      'The main statement determines the result. A data-modifying CTE executes even if nothing reads its output.',
    example: `WITH RECURSIVE chain(id) AS (
  SELECT id FROM issues WHERE id = 4
  UNION
  SELECT d.blocker_id FROM dependencies d JOIN chain c ON d.issue_id = c.id
)
SELECT i.id, i.title FROM issues i JOIN chain c ON c.id = i.id ORDER BY i.id;`,
    see: ['search', 'cycle', 'select', 'insert', 'update', 'delete', 'merge', 'returning'],
    guide: 'select'
  },
  insert: {
    group: writes,
    title: 'INSERT',
    summary: 'Add rows from a list of values, defaults or a query.',
    syntax: `[ WITH [ RECURSIVE ] cte [, ...] ]
INSERT INTO table_name [ AS alias ]
  { DEFAULT VALUES
  | [ ( column [, ...] ) ] [ OVERRIDING { SYSTEM | USER } VALUE ]
    { VALUES ( { expression | DEFAULT } [, ...] ) [, ...] | query } }
  [ ON CONFLICT [ target ] action ]
  [ RETURNING output ]`,
    parameters: {
      column:
        'Map input fields to these columns in order. Omitted columns get their defaults, or NULL if there is none.',
      DEFAULT:
        'Use the declared default for this field. DEFAULT VALUES requests one entirely defaulted row.',
      OVERRIDING:
        'SYSTEM permits explicit values for an ALWAYS identity. USER ignores supplied identity values and generates new ones.',
      query: 'Insert every output row. A constraint error rolls back the whole statement.'
    },
    result: changed,
    example: `INSERT INTO assignments (issue_id, person_id)
VALUES (1, 15), (1, 17)
RETURNING issue_id, person_id;`,
    see: ['values', 'on-conflict', 'returning', 'generated', 'with', 'merge'],
    guide: 'tables'
  },
  update: {
    group: writes,
    title: 'UPDATE',
    summary: 'Assign new values to the rows that match a condition.',
    syntax: `[ WITH [ RECURSIVE ] cte [, ...] ]
UPDATE table_name [ [ AS ] alias ] SET column = { expression | DEFAULT } [, ...]
  [ FROM source [, ...] ] [ WHERE condition ] [ RETURNING output ]`,
    parameters: {
      column:
        'Name each target column once. Expressions can read the original row, including columns assigned in the same SET list.',
      DEFAULT: 'Restore the column default, or NULL if none is defined.',
      alias: 'Replaces the table name as a qualifier throughout the statement.',
      source:
        'Join the target to tables, queries or joins. Put the join condition in WHERE. A target row that matches several source rows is updated once, from the first match in source order.',
      condition: 'Omitting WHERE updates every row.'
    },
    result: changed,
    example: `UPDATE issues SET priority = priority + 1
WHERE id = 1
RETURNING id, old.priority AS previous, new.priority AS current_priority;`,
    difference:
      'PostgreSQL leaves open which of several matching source rows is used. A swap of two UNIQUE values can succeed because jed checks the resulting set.',
    see: ['where', 'returning', 'merge', 'with', 'subqueries', 'constraints'],
    guide: 'select'
  },
  delete: {
    group: writes,
    title: 'DELETE',
    summary: 'Remove rows from a table or updatable view.',
    syntax: `[ WITH [ RECURSIVE ] cte [, ...] ]
DELETE FROM table_name [ [ AS ] alias ]
  [ USING source [, ...] ] [ WHERE condition ] [ RETURNING output ]`,
    parameters: {
      table_name: 'Deleting all rows leaves the table, its constraints and indexes in place.',
      source:
        'Join the target to tables, queries or joins and put the join condition in WHERE. RETURNING can read the source columns.',
      condition:
        'Only rows for which the condition is true are deleted. Omit WHERE to remove every row. Referencing foreign keys may block the deletion or trigger further changes.'
    },
    result: changed,
    example: `DELETE FROM assignments
WHERE issue_id = 8 AND person_id = 18
RETURNING issue_id, person_id;`,
    see: ['where', 'returning', 'truncate', 'merge', 'subqueries', 'foreign-key', 'drop-table']
  },
  truncate: {
    group: writes,
    title: 'TRUNCATE',
    summary: 'Remove every row of one or more tables without reading them.',
    syntax: `TRUNCATE [ TABLE ] [ ONLY ] table_name [ * ] [, ...]
  [ RESTART IDENTITY | CONTINUE IDENTITY ] [ CASCADE | RESTRICT ]`,
    parameters: {
      table_name:
        'Name base or temporary tables. A view, materialized view, index or sequence raises 42809. ONLY and * have no effect because jed has no table inheritance.',
      'RESTART IDENTITY':
        'Reset the sequences owned by serial and identity columns to their start values. CONTINUE IDENTITY is the default.',
      CASCADE:
        'Also empty every table that references a listed one, directly or indirectly. Without it, a reference from an unlisted table raises 0A000, even if that table is empty.'
    },
    result:
      'All listed tables are emptied or none is. A rollback restores the rows. ON DELETE actions do not run and no rows are returned.',
    example: 'TRUNCATE assignments;\nSELECT count(*) FROM assignments;',
    difference: 'The session needs the DELETE privilege. jed has no separate TRUNCATE privilege.',
    see: ['delete', 'drop-table', 'foreign-key', 'generated']
  },
  merge: {
    group: writes,
    title: 'MERGE',
    summary: 'Join a source to a target and choose a write action for each candidate row.',
    syntax: `[ WITH [ RECURSIVE ] cte [, ...] ]
MERGE INTO target [ [ AS ] alias ] USING source ON condition
  when_clause [ ... ]
  [ RETURNING output ]

WHEN MATCHED [ AND test ] THEN change
WHEN NOT MATCHED BY SOURCE [ AND test ] THEN change
WHEN NOT MATCHED [ BY TARGET ] [ AND test ] THEN
  { INSERT [ ( column [, ...] ) ] [ OVERRIDING { SYSTEM | USER } VALUE ]
    { VALUES ( value [, ...] ) | DEFAULT VALUES } | DO NOTHING }

change = UPDATE SET column = value [, ...] | DELETE | DO NOTHING
value = expression | DEFAULT`,
    parameters: {
      source:
        'Supply a FROM item such as a table, join or parenthesized VALUES query. ON decides matches before any action runs.',
      when_clause:
        'The first applicable clause wins. An unconditional clause must be last for its kind. A second attempt to modify the same target row raises 21000.',
      'BY SOURCE':
        'Process a target row with no source. BY TARGET handles a source row with no target and is the default for NOT MATCHED.'
    },
    result:
      'RETURNING can use merge_action() to identify INSERT, UPDATE or DELETE. DO NOTHING produces no row.',
    example: `MERGE INTO issues AS i
USING (VALUES (1, 2), (8, 3)) AS s(id, priority)
ON i.id = s.id
WHEN MATCHED THEN UPDATE SET priority = s.priority
RETURNING merge_action(), i.id, i.priority;`,
    difference:
      'The join condition must be Boolean. MERGE requires SELECT on the target and checks uniqueness after all actions. Two actions can swap unique values.',
    see: ['join', 'values', 'on-conflict', 'insert', 'update', 'delete', 'returning'],
    guide: 'tables'
  },
  analyze: {
    group: 'Planning',
    title: 'ANALYZE',
    summary:
      'Collect statistics that help the planner estimate row counts and choose access paths.',
    syntax: 'ANALYZE table_name [ ( column [, ...] ) ]',
    parameters: {
      table_name:
        'Choose one target. Run again after substantial changes to the data distribution.',
      column:
        'Collect statistics for specific columns, or omit the list to analyze all declared columns.'
    },
    result: 'Updates statistics. Use EXPLAIN to inspect how the planner uses them.',
    example: `ANALYZE issues (status, priority);
EXPLAIN SELECT id FROM issues WHERE status = 1 AND priority = 3;`,
    difference:
      'Database-wide ANALYZE, multiple targets and the PostgreSQL option list are unavailable.',
    see: ['explain', 'create-index'],
    guide: 'statistics'
  },
  explain: {
    group: 'Planning',
    title: 'EXPLAIN',
    summary:
      'Inspect the selected plan, optionally executing it to compare estimates with actual work.',
    syntax: `EXPLAIN [ ANALYZE ] statement
EXPLAIN ( option [, ...] ) statement
option = { ANALYZE | VERBOSE | COSTS | LANE } [ TRUE | FALSE | ON | OFF ]`,
    parameters: {
      statement:
        'Plan a query or write, including a query that creates a table. The usual privileges still apply.',
      ANALYZE:
        'Runs the statement. A write really changes data. Wrap the example in BEGIN and ROLLBACK to discard its effects.',
      COSTS:
        'Include estimates by default. VERBOSE adds detail and LANE shows the execution path. An option without a value means true.'
    },
    result: 'One row per plan node, with depth, node and detail followed by the requested columns.',
    difference:
      'EXPLAIN ANALYZE reports deterministic work units. It does not measure elapsed time.',
    example: 'EXPLAIN (ANALYZE, COSTS, LANE)\nSELECT title FROM issues WHERE id = 14;',
    see: ['analyze', 'select', 'create-index'],
    guide: 'explain'
  }
};
