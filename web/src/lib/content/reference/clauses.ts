import type { Topic } from './model.ts';

const grouping = 'Grouping and windows';
const sources = 'Row sources';
const rows = 'Filtering and ordering';
const schema = 'Table definitions';
const writes = 'Data modification';
const recursion = 'Recursive queries';
const chain = `WITH RECURSIVE blockers(id) AS (
  SELECT id FROM issues WHERE id = 4
  UNION ALL
  SELECT d.blocker_id FROM dependencies d JOIN blockers b ON d.issue_id = b.id
)`;

export const clauses: Record<string, Topic> = {
  from: {
    title: 'FROM',
    group: sources,
    summary: 'Choose the relations that supply rows and columns to a query.',
    syntax: `FROM source [, ...]
source = [ database. ] name [ [ AS ] alias [ ( column [, ...] ) ] ]
       | [ LATERAL ] ( query ) [ [ AS ] alias [ ( column [, ...] ) ] ]
       | [ LATERAL ] function_call [ [ AS ] alias [ ( column [, ...] ) ] ]
       | join`,
    parameters: {
      database: 'Qualify a table with main, temp or a name attached by the host.',
      alias:
        'An alias replaces the original name as a qualifier. Column aliases rename fields from left to right.',
      source:
        'Comma-separated sources form a Cartesian product. An explicit JOIN binds more tightly. Use a parenthesized query as a derived table.'
    },
    result:
      'A combined row for every matching combination. A column shared by several sources generally needs a qualifier.',
    example: `SELECT p.project_name, totals.n
FROM projects p JOIN (
  SELECT project_id, count(*) AS n FROM issues GROUP BY project_id
) AS totals ON totals.project_id = p.id
ORDER BY p.id;`,
    difference: 'Qualified table names address databases. There is no schema search path.',
    see: ['select', 'aliases', 'join', 'lateral', 'values', 'subqueries', 'json-table'],
    guide: 'select'
  },
  aliases: {
    title: 'Aliases',
    aliases: ['AS'],
    group: sources,
    summary: 'Name an output column or give a row source a local name.',
    syntax: `expression [ AS ] label
source [ AS ] alias [ ( column [, ...] ) ]`,
    parameters: {
      label:
        'Use AS and double quotes for a name that could start a clause. ORDER BY can refer to an output label. WHERE sees the input columns.',
      alias:
        'Qualify columns with the alias. It hides the original table name in this query. An INSERT target requires AS before its alias.',
      column:
        'Rename source columns from left to right. A shorter list leaves the remaining names intact. Too many names raise 42P10.'
    },
    result: 'Only the query uses these names. The stored table and its column names stay the same.',
    example: `SELECT i.ticket AS "Issue", i.title AS "from"
FROM issues AS i(ticket)
ORDER BY "Issue" LIMIT 3;`,
    see: ['select', 'from', 'order-by', 'insert', 'returning'],
    guide: 'select'
  },
  join: {
    title: 'JOIN',
    group: sources,
    summary: 'Combine rows from two sources and choose how to handle unmatched rows.',
    syntax: `left_source CROSS JOIN right_source
left_source [ kind ] JOIN right_source { ON condition | USING ( column [, ...] ) }
left_source NATURAL [ kind ] JOIN right_source
kind = INNER | { LEFT | RIGHT | FULL } [ OUTER ]`,
    parameters: {
      INNER: 'Return matching pairs only. This is the default. CROSS produces every possible pair.',
      OUTER:
        'LEFT retains unmatched left rows with NULLs on the right. RIGHT reverses the roles. FULL preserves both sides.',
      USING:
        'Compare same-named columns for equality and expose one merged output column per key. NATURAL selects all common names.',
      ON: 'A condition here filters matches before adding unmatched rows. Moving the status test below into WHERE would drop projects with no open issues.'
    },
    result:
      'One row per pair plus the unmatched rows required by the join kind. Count the nullable side’s key to get zero for missing matches.',
    example: `SELECT p.project_name, count(i.id) AS open_count
FROM projects p LEFT JOIN issues i ON i.project_id = p.id AND i.status = 1
GROUP BY p.id, p.project_name
ORDER BY open_count DESC, p.id;`,
    difference:
      'FULL JOIN USING and NATURAL FULL JOIN with common columns raise 0A000. Use FULL JOIN ON and COALESCE the keys.',
    see: ['from', 'lateral', 'where', 'group-by', 'conditional'],
    guide: 'select'
  },
  lateral: {
    title: 'LATERAL',
    group: sources,
    summary: 'Let a source refer to the rows to its left.',
    syntax: `[ LEFT ] JOIN LATERAL ( query ) AS alias ON condition
CROSS JOIN LATERAL ( query ) AS alias`,
    parameters: {
      query:
        'The inner query can use a preceding source for a filter, sort or computation. Table function arguments already have this visibility.',
      'LEFT JOIN': 'ON true retains an outer row even when its inner query produces nothing.'
    },
    result: 'Here each project gets its most recently updated issue, or NULL when it has none.',
    example: `SELECT p.project_name, latest.title
FROM projects p LEFT JOIN LATERAL (
  SELECT title FROM issues i WHERE i.project_id = p.id
  ORDER BY updated DESC, id DESC LIMIT 1
) AS latest ON true
ORDER BY p.id;`,
    see: ['join', 'from', 'limit', 'subqueries'],
    guide: 'select'
  },
  distinct: {
    title: 'DISTINCT',
    aliases: ['DISTINCT ON'],
    group: rows,
    summary: 'Remove duplicate rows or keep one row per key.',
    syntax: 'SELECT DISTINCT [ ON ( key [, ...] ) ] output [, ...]',
    parameters: {
      DISTINCT: 'Compare every projected column. Two NULLs count as equal for this purpose.',
      ON: 'Compare only these keys. Put them first in ORDER BY, followed by the expressions that choose a winner. Add a unique last key to break ties.'
    },
    result: 'DISTINCT ON keeps the first row per key. A mismatched leading order raises 42P10.',
    example: `SELECT DISTINCT ON (project_id) project_id, id, title
FROM issues ORDER BY project_id, updated DESC, id DESC;`,
    see: ['select', 'order-by', 'group-by'],
    guide: 'select'
  },
  where: {
    title: 'WHERE',
    group: rows,
    summary: 'Keep rows for which a Boolean expression is true.',
    syntax: 'WHERE condition',
    parameters: {
      condition:
        'FALSE and NULL both discard the row. Use IS NULL to test for a missing value. Combine predicates with AND, OR and NOT.',
      scope:
        'WHERE sees input columns before grouping. Use HAVING for group tests and a surrounding query for window results.'
    },
    result: 'Restricts the rows read or changed. Omitting a mutation’s WHERE can affect every row.',
    example:
      'SELECT id, title FROM issues\nWHERE status = 1 AND priority BETWEEN 1 AND 3\nORDER BY id;',
    see: ['select', 'update', 'delete', 'having', 'predicates', 'on-conflict']
  },
  'group-by': {
    title: 'GROUP BY',
    group: grouping,
    summary: 'Collect rows by key for aggregate calculations.',
    syntax: 'GROUP BY { expression | ordinal | alias | grouping_set } [, ...]',
    parameters: {
      expression: 'Each distinct key combination forms one group. NULLs group together.',
      ordinal:
        'Use a one-based select-list position. A name that also matches an input column resolves to the input column.',
      output:
        'Use grouped expressions or aggregates in the select list. Grouping by the full primary key also determines other columns of that table.'
    },
    result:
      'One result per surviving group. Without GROUP BY, an aggregate query treats the entire input as a single group.',
    example:
      'SELECT project_id, status, count(*) AS tickets FROM issues\nGROUP BY project_id, status ORDER BY project_id, status;',
    see: ['grouping-sets', 'having', 'filter', 'aggregates', 'select'],
    guide: 'select'
  },
  'grouping-sets': {
    title: 'GROUPING SETS',
    aliases: ['ROLLUP', 'CUBE'],
    group: grouping,
    summary: 'Compute several levels of a report in one query.',
    syntax: `GROUP BY GROUPING SETS ( grouping_set [, ...] )
GROUP BY { ROLLUP | CUBE } ( grouping_set [, ...] )
grouping_set = expression | ( [ expression [, ...] ] )`,
    parameters: {
      'GROUPING SETS': 'List each combination to compute. The empty set () gives a grand total.',
      ROLLUP:
        'Produce successively shorter prefixes, including the empty set. CUBE produces all subsets.',
      GROUPING:
        'Use GROUPING(key) to tell a subtotal placeholder (1) from a grouped value (0), including a real NULL.'
    },
    result: 'Each grouping set contributes rows. Missing keys display as NULL.',
    example: `SELECT project_id, status, grouping(status) AS subtotal, count(*) AS tickets
FROM issues GROUP BY ROLLUP (project_id, status)
ORDER BY project_id, status;`,
    see: ['group-by', 'aggregates', 'having'],
    guide: 'select'
  },
  having: {
    title: 'HAVING',
    group: grouping,
    summary: 'Filter groups after the aggregates have been computed.',
    syntax: 'HAVING condition',
    parameters: {
      condition:
        'Use aggregates and grouped values in this Boolean test. Repeat a select-list calculation here instead of relying on its output alias.'
    },
    result:
      'Only groups for which the test is true survive. Without GROUP BY a single group can be kept or removed.',
    example:
      'SELECT issue_id, count(*) AS owners FROM assignments\nGROUP BY issue_id HAVING count(*) > 1 ORDER BY issue_id;',
    see: ['group-by', 'where', 'filter'],
    guide: 'select'
  },
  filter: {
    title: 'FILTER',
    group: grouping,
    summary: 'Restrict the input of a single aggregate.',
    syntax: 'aggregate_call FILTER ( WHERE condition ) [ OVER window ]',
    parameters: {
      condition:
        'Only rows yielding true contribute to this aggregate. Other aggregates in the same query still see all their input rows.'
    },
    result:
      'Returns the aggregate over qualifying rows. An empty selection yields zero for count and NULL for sum.',
    example:
      'SELECT project_id, count(*) AS total,\n  count(*) FILTER (WHERE status = 1) AS open_count\nFROM issues GROUP BY project_id ORDER BY project_id;',
    see: ['aggregates', 'having', 'window', 'where'],
    guide: 'select'
  },
  window: {
    title: 'WINDOW',
    aliases: ['OVER', 'PARTITION BY'],
    group: grouping,
    summary: 'Calculate values across related rows while retaining the individual rows.',
    syntax: `function_call OVER { name | ( definition ) }
WINDOW name AS ( definition ) [, ...]
definition = [ base_window ] [ PARTITION BY expression [, ...] ]
             [ ORDER BY sort_key [, ...] ] [ frame ]`,
    parameters: {
      'PARTITION BY':
        'Start a new calculation for each distinct key combination. OVER () uses one partition.',
      'ORDER BY':
        'Define the order inside each partition. Use a separate query ORDER BY for display.',
      WINDOW:
        'Assign reusable names after HAVING. A derived definition can extend an earlier window subject to the existing partition, order and frame.'
    },
    result:
      'One value for each row after grouping. To filter by rank, use the result as a subquery.',
    example: `SELECT project_id, id, row_number() OVER recent AS position
FROM issues WHERE status = 1
WINDOW recent AS (PARTITION BY project_id ORDER BY updated DESC, id)
ORDER BY project_id, position;`,
    see: ['frames', 'filter', 'order-by', 'select'],
    guide: 'select'
  },
  frames: {
    title: 'Window frames',
    aliases: ['ROWS', 'RANGE', 'GROUPS', 'EXCLUDE'],
    group: grouping,
    summary: 'Choose which neighbors contribute to the current window result.',
    syntax: `{ ROWS | RANGE | GROUPS } { bound | BETWEEN bound AND bound }
  [ EXCLUDE { CURRENT ROW | GROUP | TIES | NO OTHERS } ]
bound = CURRENT ROW | { UNBOUNDED | offset } { PRECEDING | FOLLOWING }`,
    parameters: {
      ROWS: 'Count physical rows. Use a unique ordering for predictable offsets.',
      GROUPS: 'Count groups of rows tied on every window ordering key.',
      RANGE:
        'A value offset needs one integer, decimal or floating-point order key. Use a literal offset. Offsets over date and time keys raise 0A000.',
      bound:
        'A single bound starts the frame and ends it at CURRENT ROW. Offsets must be nonnegative. Start cannot be UNBOUNDED FOLLOWING or end UNBOUNDED PRECEDING.',
      EXCLUDE:
        'Remove the current row, its whole peer group, or its other peers (TIES). NO OTHERS keeps all rows in the frame.'
    },
    result:
      'By default an ordered frame runs from the partition start through the current row and its peers. Without an order all rows are peers.',
    example: `SELECT id, priority, sum(priority) OVER (
  ORDER BY id ROWS BETWEEN 1 PRECEDING AND CURRENT ROW
) AS pair_priority FROM issues ORDER BY id LIMIT 6;`,
    see: ['window', 'order-by', 'aggregates'],
    guide: 'select'
  },
  'set-operations': {
    title: 'Set operations',
    aliases: ['UNION', 'INTERSECT', 'EXCEPT'],
    group: rows,
    summary: 'Combine query results by membership and multiplicity.',
    syntax: 'query { UNION | INTERSECT | EXCEPT } [ ALL | DISTINCT ] query',
    parameters: {
      UNION:
        'Combine both inputs. INTERSECT keeps shared rows and binds more tightly. EXCEPT removes matches from the left input. Use parentheses to control evaluation.',
      ALL: 'Keep duplicate counts. UNION adds counts, INTERSECT takes the smaller count, and EXCEPT subtracts down to zero. DISTINCT is the default.'
    },
    result:
      'Inputs need the same width and compatible column types. Output names come from the first query. The final ORDER BY can use output names or positions.',
    example:
      'SELECT id FROM issues WHERE status = 1\nEXCEPT SELECT issue_id FROM assignments\nORDER BY id;',
    see: ['select', 'values', 'order-by', 'distinct'],
    guide: 'select'
  },
  'order-by': {
    title: 'ORDER BY',
    group: rows,
    summary: 'Specify the ordering of a query result.',
    syntax: 'ORDER BY expression [ ASC | DESC ] [ NULLS { FIRST | LAST } ] [, ...]',
    parameters: {
      expression:
        'Use an expression, output alias or one-based select-list position. Earlier keys take precedence. An unqualified output name wins over an input column.',
      ASC: 'Sort smallest first by default, with NULLs last. DESC reverses both defaults. Override NULL placement independently for each key.'
    },
    result:
      'Rows sorted lexicographically by the keys. Include a final unique key when limiting results or paginating.',
    example:
      'SELECT id, title, priority FROM issues\nORDER BY priority DESC, updated DESC, id LIMIT 5;',
    see: ['limit', 'distinct', 'window', 'collate', 'set-operations'],
    guide: 'select'
  },
  limit: {
    title: 'LIMIT',
    aliases: ['OFFSET', 'FETCH FIRST'],
    group: rows,
    summary: 'Skip rows or cap the size of a query result.',
    syntax: `[ LIMIT { count | ALL } | FETCH { FIRST | NEXT } [ count ] { ROW | ROWS } ONLY ]
[ OFFSET count [ ROW | ROWS ] ]`,
    parameters: {
      count:
        'Use a nonnegative integer literal or a bound parameter. Negative limits raise 2201W and negative offsets raise 2201X.',
      OFFSET:
        'Skip this many rows before applying LIMIT. Either clause can appear first, at most once.',
      FETCH: 'The standard spelling of LIMIT. The count defaults to 1. Use one or the other.'
    },
    result:
      'LIMIT 0 gives an empty result. To get repeatable pages, sort on a unique combination of columns.',
    difference: 'Arbitrary count expressions are unavailable. FETCH … WITH TIES raises 0A000.',
    example: 'SELECT id, title FROM issues ORDER BY updated DESC, id DESC\nLIMIT 5 OFFSET 5;',
    see: ['order-by', 'select'],
    guide: 'select'
  },
  search: {
    title: 'SEARCH',
    group: recursion,
    summary: 'Add a sort key to a recursive common table expression.',
    syntax: 'SEARCH { DEPTH | BREADTH } FIRST BY column [, ...] SET sequence_column',
    parameters: {
      column: 'Use columns of the recursive result to distinguish nodes.',
      sequence_column:
        'A new output column representing a path for depth-first order or a level and key for breadth-first order.'
    },
    result:
      'Use ORDER BY on the generated column to display traversal order. SEARCH alone does not order the result.',
    example:
      chain + ' SEARCH DEPTH FIRST BY id SET visit\nSELECT id, visit FROM blockers ORDER BY visit;',
    see: ['with', 'cycle', 'order-by'],
    guide: 'select'
  },
  cycle: {
    title: 'CYCLE',
    group: recursion,
    summary: 'Detect repeated keys along a recursive path.',
    syntax: 'CYCLE column [, ...] SET mark [ TO value DEFAULT other ] USING path',
    parameters: {
      mark: 'A repeated key receives the cycle value (default TRUE). Other rows receive the default marker (FALSE). Use literal constants of a common type for the markers. A leading minus sign is not accepted.',
      path: 'The generated path column records the keys seen on this branch. Put CYCLE after SEARCH when using both.'
    },
    result: 'A cycle-closing row appears with its mark set. Recursion stops on that branch.',
    example:
      chain +
      ' CYCLE id SET repeated USING path\nSELECT id, repeated, path FROM blockers ORDER BY id;',
    see: ['with', 'search'],
    guide: 'select'
  },
  'on-conflict': {
    title: 'ON CONFLICT',
    group: writes,
    summary: 'Skip a conflicting insert or update the existing row.',
    syntax: `ON CONFLICT [ target ] DO NOTHING
ON CONFLICT target DO UPDATE SET column = { expression | DEFAULT } [, ...]
  [ WHERE condition ]
target = ( key [, ...] ) [ WHERE index_predicate ] | ON CONSTRAINT name
key = { column | function_call | ( expression ) } [ COLLATE "collation" ] [ opclass ]`,
    parameters: {
      target:
        'Identify a unique key by inference or name. A predicate can identify a partial index. Omitting the target is allowed only for DO NOTHING.',
      EXCLUDED:
        'In DO UPDATE this qualifier refers to the proposed row. The target name or alias refers to the existing row.',
      condition:
        'Apply this test after finding a conflict. A false or NULL result skips the update.'
    },
    result:
      'Only inserted or updated rows appear in RETURNING. Updating the same target twice raises 21000.',
    example: `INSERT INTO people (id, display_name) VALUES (15, 'Tracker editor')
ON CONFLICT (id) DO UPDATE SET display_name = excluded.display_name
RETURNING id, display_name;`,
    see: ['insert', 'returning', 'merge', 'create-index'],
    guide: 'tables'
  },
  returning: {
    title: 'RETURNING',
    group: writes,
    summary: 'Read values from rows changed by a write.',
    syntax: `RETURNING [ WITH ( { OLD | NEW } AS alias [, ...] ) ]
  item [, ...]
item = * | source.* | expression [ [ AS ] label ]`,
    parameters: {
      OLD: 'The row before the change. For an ordinary insert its fields are NULL.',
      NEW: 'The row after the change. For a deletion its fields are NULL.',
      alias:
        'Rename a transition row when a table uses the same name. Use the alias in the rest of RETURNING. A bare * or a qualified star can appear alongside expressions.'
    },
    result:
      'One projected row per action. A plain INSERT or UPDATE returns new values by default. DELETE returns old values. In MERGE, * includes the source and target.',
    example: `UPDATE issues SET priority = 2 WHERE id = 1
RETURNING WITH (OLD AS before_row, NEW AS after_row)
  id, before_row.priority, after_row.priority;`,
    see: ['insert', 'update', 'delete', 'merge', 'with']
  },
  constraints: {
    title: 'Table constraints',
    aliases: ['PRIMARY KEY', 'UNIQUE', 'CHECK', 'EXCLUDE USING', 'NOT NULL', 'DEFAULT'],
    group: schema,
    summary: 'Enforce row and key invariants during writes.',
    syntax: `column type [ NOT NULL ] [ DEFAULT expression ] [ PRIMARY KEY ]
  [ [ CONSTRAINT name ] UNIQUE ] [ [ CONSTRAINT name ] CHECK ( condition ) ]
PRIMARY KEY ( column [, ...] )
[ CONSTRAINT name ] UNIQUE ( column [, ...] )
[ CONSTRAINT name ] CHECK ( condition )
[ CONSTRAINT name ] EXCLUDE [ USING { btree | gist } ] ( column WITH operator [, ...] )
  [ WHERE ( predicate ) ]`,
    parameters: {
      'PRIMARY KEY':
        'One per table. All members are non-null and the tuple identifies a row. UNIQUE allows multiple NULLs. Duplicate keys raise 23505.',
      CHECK:
        'Rejects FALSE (23514). A NULL condition passes. Use NOT NULL to reject missing values (23502). DEFAULT supplies a value for an omitted column.',
      EXCLUDE:
        'Reject two rows when all the specified comparisons are true (23P01). B-tree, the default, supports equality. Choose GiST to exclude overlapping release intervals.'
    },
    result: 'The whole write fails on a constraint violation.',
    difference:
      'No deferred checking or NULLS NOT DISTINCT. Uniqueness checks on UPDATE use the resulting set of keys.',
    example: `CREATE TABLE release_slots (
  period daterange,
  EXCLUDE USING gist (period WITH &&)
);
INSERT INTO release_slots VALUES ('[2026-01-01,2026-02-01)');
SELECT * FROM release_slots;`,
    see: ['foreign-key', 'generated', 'create-table', 'alter-table', 'create-index'],
    guide: 'tables'
  },
  'foreign-key': {
    title: 'FOREIGN KEY',
    aliases: ['REFERENCES'],
    group: schema,
    summary: 'Require a matching key in a parent table.',
    syntax: `[ CONSTRAINT name ] FOREIGN KEY ( column [, ...] )
  REFERENCES parent [ ( key [, ...] ) ] [ MATCH { SIMPLE | FULL } ]
  [ ON DELETE action ] [ ON UPDATE action ]
action = NO ACTION | RESTRICT | CASCADE | SET NULL | SET DEFAULT`,
    parameters: {
      REFERENCES:
        'Omit the target list to use the parent primary key. For a single column write REFERENCES directly after the type. Column pairs can also use different integer widths, different float widths or an integer referencing a decimal.',
      MATCH:
        'SIMPLE exempts a tuple containing any NULL. FULL exempts only an all-NULL tuple. A partly NULL tuple fails.',
      action:
        'NO ACTION and RESTRICT block conflicting writes. CASCADE propagates changes. SET NULL and SET DEFAULT update referencing fields and remain subject to constraints.'
    },
    result: 'A missing parent or prohibited change raises 23503.',
    difference:
      'MATCH PARTIAL raises 0A000. Foreign keys requiring deferred checks are unsupported.',
    example: `CREATE TABLE watchers (
  issue_id bigint REFERENCES issues(id) ON DELETE CASCADE,
  person_id bigint REFERENCES people(id)
);
INSERT INTO watchers VALUES (1, 15);
DELETE FROM issues WHERE id = 1;
SELECT count(*) AS remaining FROM watchers;`,
    see: ['constraints', 'create-table', 'delete'],
    guide: 'tables'
  },
  generated: {
    title: 'Generated columns',
    aliases: ['GENERATED', 'IDENTITY'],
    group: schema,
    summary: 'Generate column values from a row expression or an owned sequence.',
    syntax: `column type GENERATED ALWAYS AS ( expression ) [ STORED | VIRTUAL ]
column integer_type GENERATED { ALWAYS | BY DEFAULT } AS IDENTITY
  [ ( sequence_option [ ... ] ) ]`,
    parameters: {
      expression:
        'Use an immutable expression over ordinary columns in this row. Assign DEFAULT to request the computed value. A supplied value raises 428C9.',
      VIRTUAL: 'Compute on read by default. STORED computes when a write changes the inputs.',
      IDENTITY:
        'Use an integer type. ALWAYS protects the generated value unless INSERT overrides it. BY DEFAULT accepts supplied values. Use a PRIMARY KEY or UNIQUE for uniqueness.',
      sequence_option:
        'Set the start, increment, bounds, cache or cycling as in CREATE SEQUENCE. SEQUENCE NAME names the owned sequence. The column type fixes its type.',
      serial:
        'The SMALLSERIAL, SERIAL and BIGSERIAL shorthands create an integer column with an owned sequence and a nextval default. They allow explicit values.'
    },
    result:
      'A generated expression reflects its input columns. Identity values come from a separate sequence.',
    example: `CREATE TABLE issue_notes (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  body text NOT NULL,
  size int GENERATED ALWAYS AS (length(body)) STORED
);
INSERT INTO issue_notes (body) VALUES ('Verified') RETURNING *;`,
    see: ['create-table', 'alter-table', 'create-sequence', 'insert'],
    guide: 'tables'
  }
};
