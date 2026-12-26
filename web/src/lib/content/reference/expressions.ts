import type { Topic } from './model.ts';

const values = 'Values and types';
const functions = 'Calls and computation';
const tests = 'Conditions';
export const expressions: Record<string, Topic> = {
  precedence: {
    title: 'Operator precedence',
    group: functions,
    summary: 'Read a compound expression from the tightest operators to the loosest.',
    syntax: `( expression )
value::type   value[index]   value.field   value COLLATE "name"
- value
value AT TIME ZONE zone
left ^ right
*   /   %
+   -
||   &   |   #   ~   <<   >>   @>   <@   &&   ->   ->>   other_operators
=   <>   !=   <   >   <=   >=   IS   IN   BETWEEN   LIKE   ~
NOT
AND
OR`,
    parameters: {
      arithmetic:
        'Operators on the same arithmetic line associate left to right. Integer division truncates toward zero. Choose numeric for a fractional quotient.',
      comparison:
        'Parenthesize subexpressions when combining comparisons or mixing operators with casts. Cast a JSON extraction result as (doc ->> key)::int.',
      operators:
        'An operator must be defined for the input types. The precedence of a symbol alone does not supply its implementation.',
      bitwise:
        '&, |, #, ~, << and >> are integer AND, OR, exclusive OR, complement and shifts. A shift count wraps at the width of the left operand, so 1 << 32 is 1.'
    },
    result:
      'The expression produces one typed value per input row. Overflow raises 22003 and division by zero raises 22012.',
    difference:
      'The ^ position is available for registered operators. Use power() for built-in exponentiation.',
    example:
      'SELECT id, priority + 1 * 2 AS a, (priority + 1) * 2 AS b\nFROM issues ORDER BY id LIMIT 4;',
    see: ['casts', 'predicates', 'collate', 'datetime'],
    guide: 'operators'
  },
  predicates: {
    title: 'Comparisons and NULL',
    aliases: ['IS NULL', 'IS TRUE', 'IS DISTINCT FROM', 'IN', 'BETWEEN', 'ANY', 'SOME', 'ALL'],
    group: tests,
    summary: 'Test equality, ordering, membership and missing values.',
    syntax: `value { = | <> | != | < | > | <= | >= } other
value IS [ NOT ] NULL
value IS [ NOT ] DISTINCT FROM other
condition IS [ NOT ] { TRUE | FALSE | UNKNOWN }
value [ NOT ] IN ( { expression [, ...] | query } )
value [ NOT ] BETWEEN low AND high
value comparison { ANY | SOME | ALL } ( { array | query } )
NOT condition | condition { AND | OR } condition`,
    parameters: {
      NULL: 'Ordinary comparisons with NULL yield unknown. IS DISTINCT FROM treats two NULLs as equal and a NULL and a non-null value as different.',
      BETWEEN:
        'Includes both bounds. IN tests for at least one equal value. With no match, a NULL candidate can leave IN and NOT IN unknown.',
      ANY: 'SOME is a synonym. On an empty input ANY is false and ALL is true. A NULL element matters when no decisive comparison exists.',
      Boolean:
        'FALSE AND NULL is false. TRUE OR NULL is true. NOT NULL as a logical operation yields NULL. IS TRUE, IS FALSE and IS UNKNOWN test a condition and never return NULL.'
    },
    result: 'Returns TRUE, FALSE or NULL. A filter keeps only TRUE.',
    example:
      'SELECT id, priority, priority IN (3, NULL) AS critical\nFROM issues WHERE id = ANY (ARRAY[1, 8, 14]) ORDER BY id;',
    see: ['where', 'subqueries', 'conditional', 'patterns']
  },
  patterns: {
    title: 'Pattern matching',
    aliases: ['LIKE', 'ILIKE', 'SIMILAR TO'],
    group: tests,
    summary: 'Match text with wildcards or regular expressions.',
    syntax: `value [ NOT ] { LIKE | ILIKE | SIMILAR TO } pattern [ ESCAPE escape ]
value { ~ | ~* | !~ | !~* } pattern`,
    parameters: {
      LIKE: 'Match the whole string. An underscore matches one character and a percent sign matches any sequence. ILIKE ignores ASCII case by default. Unicode folding requires host-supplied data.',
      ESCAPE: 'Use one character to quote metacharacters or an empty string to disable escaping.',
      'SIMILAR TO':
        'Match the whole string using SQL regular expression syntax. The ~ family searches for a substring. Add * for case-insensitive matching or ! for negation.'
    },
    result: 'A Boolean result, or NULL for a NULL operand.',
    example: "SELECT id, title FROM issues WHERE title ILIKE '%dashboard%' ORDER BY id;",
    see: ['predicates', 'strings', 'where'],
    guide: 'pattern-matching'
  },
  conditional: {
    title: 'Conditional expressions',
    aliases: ['CASE', 'COALESCE', 'NULLIF', 'GREATEST', 'LEAST'],
    group: tests,
    summary: 'Choose a value, replace missing information or compare several expressions.',
    syntax: `CASE [ value ] WHEN test THEN result [ ... ] [ ELSE fallback ] END
COALESCE ( expression [, ...] )
NULLIF ( a, b )
{ GREATEST | LEAST } ( expression [, ...] )`,
    parameters: {
      CASE: 'With a value, compare it to each test for equality. Otherwise supply Boolean tests. Take the first match or ELSE, defaulting to NULL.',
      COALESCE:
        'Return the first non-null argument. NULLIF returns NULL when its arguments are equal and the first argument otherwise.',
      GREATEST:
        'Choose the largest non-null argument. LEAST chooses the smallest. All NULL arguments yield NULL.'
    },
    result:
      'Branches need compatible result types. CASE evaluates the chosen result and COALESCE stops at the first non-null value.',
    example: `SELECT i.id, CASE WHEN i.status = 0 THEN 'closed' ELSE 'active' END AS state,
  coalesce(p.display_name, 'unassigned') AS owner
FROM issues i LEFT JOIN assignments a ON a.issue_id = i.id
LEFT JOIN people p ON p.id = a.person_id ORDER BY i.id, p.id LIMIT 10;`,
    see: ['predicates', 'casts', 'join']
  },
  subqueries: {
    title: 'Subqueries',
    aliases: ['EXISTS'],
    group: values,
    summary: 'Use a query as a scalar, a test or an array constructor.',
    syntax: `( query )
[ NOT ] EXISTS ( query )
value [ NOT ] IN ( query )
ARRAY ( query )`,
    parameters: {
      scalar:
        'Return one column and at most one row. No rows gives NULL. More than one row raises 21000.',
      EXISTS: 'Test whether the query returns any row, even one containing only NULLs.',
      correlation:
        'Refer to the outer row by its source alias. Qualify inner columns to avoid shadowing an outer name.'
    },
    result:
      'EXISTS returns a Boolean. ARRAY collects a single column in query order, giving an empty array for no rows.',
    example: `SELECT i.id, i.title FROM issues i
WHERE NOT EXISTS (SELECT 1 FROM assignments a WHERE a.issue_id = i.id)
ORDER BY i.id;`,
    see: ['select', 'lateral', 'predicates', 'constructors'],
    guide: 'select'
  },
  constructors: {
    title: 'Arrays and rows',
    aliases: ['ARRAY', 'ROW'],
    group: values,
    summary: 'Build collections, read a slice or extract a field from a composite value.',
    syntax: `ARRAY [ [ expression [, ...] ] ]   | ARRAY ( query )
array_value[index] | array_value[lower:upper]
ROW ( [ expression [, ...] ] ) | ( expression, expression [, ...] )
( row_value ).field | ( row_value ).*`,
    parameters: {
      ARRAY:
        'Use square brackets literally. Elements need a common type. Cast an empty array to supply one. Arrays constructed this way start at index 1.',
      slice:
        'Both endpoints are inclusive. An omitted bound extends to that end of the array. An individual index out of range yields NULL.',
      ROW: 'A bare tuple needs at least two expressions. Cast the result to a named composite to use its field names.'
    },
    result: 'An array holds values of one element type. A row can combine different field types.',
    example: `SELECT i.id, ARRAY(SELECT person_id FROM assignments a
  WHERE a.issue_id = i.id ORDER BY person_id) AS owners
FROM issues i WHERE i.id IN (1, 8) ORDER BY i.id;`,
    see: ['subqueries', 'casts', 'create-type'],
    guide: 'types'
  },
  casts: {
    title: 'Type conversions',
    aliases: ['CAST'],
    group: values,
    summary: 'Choose the type of a value explicitly or supply the type of a literal.',
    syntax: `CAST ( expression AS type )
expression::type
type 'literal'`,
    parameters: {
      type: 'Use a built-in name, alias or registered type. Modifiers such as numeric(8,2) are part of the target. An array suffix selects an array type.',
      literal:
        'The type’s input rules interpret the quoted text. For a conversion between existing values a cast must be available.'
    },
    result:
      'A value of the target type. An unavailable conversion raises 42846. Invalid input can fail even when the conversion exists.',
    example:
      'SELECT id, (updated - created)::numeric(8,2) AS age_days\nFROM issues ORDER BY id LIMIT 5;',
    see: ['create-cast', 'create-type', 'constructors', 'datetime'],
    guide: 'types'
  },
  collate: {
    title: 'COLLATE',
    group: values,
    summary: 'Choose the collation used to compare a text expression.',
    syntax: 'expression COLLATE "name"',
    parameters: {
      name: 'Quote the exact, case-sensitive name. The built-in C collation orders UTF-8 by byte value. Other collations require data loaded by the host.'
    },
    result: 'The text value stays the same. An unknown collation raises 42704.',
    example: 'SELECT id, title FROM issues ORDER BY title COLLATE "C", id LIMIT 5;',
    see: ['order-by', 'precedence', 'create-table'],
    guide: 'types'
  },
  datetime: {
    title: 'Dates and times',
    aliases: ['EXTRACT', 'AT TIME ZONE'],
    group: values,
    summary: 'Read date or time fields and convert between local timestamps and instants.',
    syntax: `EXTRACT ( field FROM value )
timestamp_value AT TIME ZONE zone
CURRENT_DATE | CURRENT_TIMESTAMP [ ( precision ) ]
LOCALTIME [ ( precision ) ] | LOCALTIMESTAMP [ ( precision ) ]`,
    parameters: {
      field:
        'Choose a field such as YEAR, MONTH, DAY, HOUR, MINUTE or SECOND appropriate for the input type.',
      zone: 'For a timestamp without time zone, interpret local time in the named zone. For a timestamp with time zone, display local time there. Region names require loaded zone data.',
      clock:
        'Current values use the host clock and session time zone. Inside a transaction the transaction timestamp stays fixed.'
    },
    result:
      'EXTRACT returns a numeric field. Here created is a count of days since the start of 1970.',
    difference:
      'Time with time zone and CURRENT_TIME are unsupported (0A000). Use LOCALTIME for a time of day.',
    example:
      "SELECT id, DATE '1970-01-01' + created::int AS opened\nFROM issues ORDER BY id LIMIT 4;",
    see: ['casts', 'precedence'],
    guide: 'types'
  },
  strings: {
    title: 'String expressions',
    aliases: ['SUBSTRING', 'POSITION', 'OVERLAY', 'TRIM'],
    group: functions,
    summary: 'Find, extract and replace part of a string.',
    syntax: `SUBSTRING ( text FROM start [ FOR length ] )
SUBSTRING ( text FOR length [ FROM start ] )
SUBSTRING ( text SIMILAR pattern ESCAPE escape )
POSITION ( needle IN text )
OVERLAY ( text PLACING replacement FROM start [ FOR length ] )
TRIM ( [ LEADING | TRAILING | BOTH ] [ characters ] FROM text )
TRIM ( text [, characters ] )`,
    parameters: {
      start:
        'Character positions start at one. Use FOR to specify a length. OVERLAY otherwise replaces as many characters as the replacement contains.',
      needle: 'POSITION returns the first match, or zero when absent.',
      characters:
        'TRIM removes any of these characters from the ends of the text, or spaces when omitted. BOTH is the default.',
      pattern: 'Use SIMILAR to extract text using a SQL regular expression.'
    },
    result:
      'SUBSTRING, OVERLAY and TRIM return text for text operands. POSITION returns a character position.',
    example:
      "SELECT id, substring(title FROM 1 FOR 12) AS preview,\n  position('dashboard' IN title) AS hit FROM issues ORDER BY id LIMIT 5;",
    see: ['patterns', 'calls'],
    guide: 'types'
  },
  calls: {
    title: 'Function calls',
    group: functions,
    summary: 'Pass positional arguments, name parameters or supply a variadic array.',
    syntax: `name ( [ [ argument_name => ] expression [, ...] ] )
name ( [ expression, ... ] VARIADIC array )`,
    parameters: {
      argument_name:
        'Put positional arguments before named arguments. Use the declared parameter names when available. Omit arguments only when the signature permits it.',
      VARIADIC:
        'Supply the final variadic inputs together as an array matching the function signature.'
    },
    result:
      'Overload selection uses argument types. Cast an ambiguous input explicitly. Use a table function in FROM for a source of rows.',
    example: 'SELECT id, lower(title) AS search_key FROM issues ORDER BY id LIMIT 5;',
    see: ['create-function', 'aggregates', 'from', 'casts'],
    guide: 'functions'
  },
  aggregates: {
    title: 'Aggregate calls',
    aliases: ['WITHIN GROUP'],
    group: functions,
    summary:
      'Reduce a group to one value, optionally choosing the order and eliminating duplicates.',
    syntax: `name ( * | [ DISTINCT ] expression [, ...] [ ORDER BY sort_key [, ...] ] )
  [ FILTER ( WHERE condition ) ]
name ( * | expression [, ...] ) [ FILTER ( WHERE condition ) ] OVER window
name ( [ direct_argument [, ...] ] ) WITHIN GROUP ( ORDER BY sort_key )
  [ FILTER ( WHERE condition ) ]`,
    parameters: {
      DISTINCT:
        'Remove duplicate argument values. count(*) counts rows and count(value) counts non-null values.',
      'ORDER BY':
        'For order-sensitive aggregates, put the order in the call. An outer ORDER BY sorts the completed groups. For a window call, order the window instead.',
      'WITHIN GROUP':
        'Supply the ordered inputs for functions such as percentile_disc. Direct arguments give the requested fraction or hypothetical row.'
    },
    result:
      'One value per group, or one per row for an aggregate window call. An empty input gives zero for count and NULL for most other aggregates.',
    example: `SELECT project_id, string_agg(title, ', ' ORDER BY id) AS tickets
FROM issues WHERE status = 1 GROUP BY project_id ORDER BY project_id;`,
    difference:
      'Combining OVER with DISTINCT or an ORDER BY inside the aggregate call raises 0A000.',
    see: ['group-by', 'filter', 'window', 'create-aggregate'],
    guide: 'select'
  },
  'json-table': {
    title: 'JSON_TABLE',
    group: 'Row sources',
    summary: 'Turn JSON path matches into a table in FROM.',
    syntax: `JSON_TABLE ( document, path [ AS path_name ] [ passing ]
  COLUMNS ( column [, ...] ) ) [ [ AS ] alias ]
column = name FOR ORDINALITY | name type [ FORMAT JSON ] [ PATH path ] [ wrapper ] [ quotes ]
         [ behavior ON EMPTY ] [ behavior ON ERROR ]
       | name type EXISTS [ PATH path ] [ behavior ON ERROR ]
       | NESTED [ PATH ] path [ AS path_name ] COLUMNS ( column [, ...] )`,
    parameters: {
      path: 'The outer path selects rows. Column paths select values relative to each row. An omitted column path uses the column name.',
      ORDINALITY: 'Number rows from one. EXISTS reports whether the path matches.',
      NESTED:
        'An unmatched nested path preserves the parent with NULL child fields. Sibling nested paths contribute separate rows.'
    },
    result:
      'A relation with the declared column names and types. Use unique names across all nesting levels. See SQL/JSON paths for PASSING, wrappers and error handling.',
    example: `SELECT * FROM JSON_TABLE(
  '[{"id":1,"tag":"triage"},{"id":8,"tag":"bug"}]', '$[*]'
  COLUMNS (id bigint PATH '$.id', tag text PATH '$.tag')
) AS labels_in_json ORDER BY id;`,
    see: ['from', 'json', 'lateral'],
    guide: 'types'
  },
  'json-construction': {
    title: 'Creating and testing JSON',
    aliases: ['JSON', 'JSON_SCALAR', 'JSON_SERIALIZE', 'IS JSON'],
    group: values,
    summary: 'Parse text as JSON, encode SQL values and test a document before reading it.',
    syntax: `JSON ( expression [ { WITH | WITHOUT } UNIQUE [ KEYS ] ] )
JSON_SCALAR ( expression )
JSON_SERIALIZE ( document [ RETURNING text ] )
expression IS [ NOT ] JSON [ VALUE | SCALAR | ARRAY | OBJECT ]
  [ { WITH | WITHOUT } UNIQUE [ KEYS ] ]`,
    parameters: {
      JSON: 'Validate JSON text. WITH UNIQUE KEYS rejects duplicate object keys (22030), including in nested objects.',
      JSON_SCALAR:
        'Encode the SQL value as JSON. Text becomes a quoted JSON string. Arrays and composites produce arrays and objects.',
      'IS JSON':
        'Test for well-formed JSON, optionally restricting its kind. Use this predicate on untrusted text to test validity without a parse error.'
    },
    result:
      'JSON and JSON_SCALAR return json. JSON_SERIALIZE returns text. IS JSON returns a Boolean or NULL for a NULL input.',
    example: `SELECT id, JSON_SERIALIZE(JSON_SCALAR(title)) AS subject,
  JSON_SCALAR(title) IS JSON SCALAR AS is_scalar
FROM issues WHERE id = 1;`,
    see: ['json', 'json-table', 'casts'],
    guide: 'types'
  },
  json: {
    title: 'SQL/JSON paths',
    aliases: ['JSON_EXISTS', 'JSON_VALUE', 'JSON_QUERY'],
    group: values,
    summary: 'Test a path, read a scalar or return a JSON fragment.',
    syntax: `JSON_EXISTS ( document, path [ passing ] [ behavior ON ERROR ] )
JSON_VALUE ( document, path [ passing ] [ RETURNING type ]
  [ behavior ON EMPTY ] [ behavior ON ERROR ] )
JSON_QUERY ( document, path [ passing ] [ RETURNING { json | jsonb } ]
  [ wrapper ] [ quotes ] [ behavior ON EMPTY ] [ behavior ON ERROR ] )
document = expression [ FORMAT JSON ]
passing = PASSING expression [ FORMAT JSON [ ENCODING encoding ] ] AS name [, ...]
wrapper = WITH [ CONDITIONAL | UNCONDITIONAL ] [ ARRAY ] WRAPPER
        | WITHOUT [ ARRAY ] WRAPPER
quotes = KEEP QUOTES [ ON SCALAR STRING ]`,
    parameters: {
      path: 'Start with $ for the document root. Use .key for a field and [*] for array elements. PASSING supplies variables used in a path.',
      behavior:
        'EXISTS can use TRUE, FALSE, UNKNOWN or ERROR on error. VALUE can use NULL, ERROR or DEFAULT expression. QUERY also allows empty arrays and objects.',
      wrapper: 'Choose WITH or WITHOUT ARRAY WRAPPER. KEEP QUOTES preserves string delimiters.'
    },
    result:
      'JSON_EXISTS returns a Boolean. JSON_VALUE converts one scalar to the requested type (text by default). JSON_QUERY returns jsonb by default.',
    example: `SELECT id, JSON_VALUE(jsonb_build_object('subject', title), '$.subject') AS subject
FROM issues WHERE id = 8;`,
    difference:
      'OMIT QUOTES and JSON_QUERY returning a non-JSON type raise 0A000. Use JSON_VALUE to extract a string without its quotes.',
    see: ['json-table', 'json-construction', 'casts', 'calls'],
    guide: 'types'
  }
};
