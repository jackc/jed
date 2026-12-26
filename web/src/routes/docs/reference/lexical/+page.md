<script>
  import LiveSql from '$lib/components/LiveSql.svelte';

  const query = `SELECT i.id AS "Issue #",
       i.title AS "Summary",
       DATE '1970-01-01' + i.created::integer AS "Opened"
FROM Issues AS i
WHERE i.id = 0x0E  -- issue 14
  AND i.status = 1;`;
</script>

<svelte:head>
  <title>SQL lexical structure — jed</title>
  <meta name="description" content="SQL names, keyword rules, quoted strings, Unicode escapes, numeric and typed literals, parameters, comments and statement boundaries in jed." />
</svelte:head>

# Lexical structure

Single quotes delimit a value such as `'Open'`. Double quotes preserve a name such as
`"Opened"`. In the [issue tracker](../../sample-database/), creation dates count days
from 1970-01-01. This query displays the date and labels the result columns.

<LiveSql demo="lexicalIssue" {query} rows={6} />

<span id="identifiers"></span>

## Identifiers

A bare name starts with an ASCII letter or underscore. Later characters may also be digits.
jed folds bare names to lowercase. In the example, `Issues`, `ISSUES`, `issues` and
`"issues"` all name the same table. Try changing `Issues` to `"Issues"` to see the effect
of preserving the capital letter.

Double-quoted names can contain spaces, punctuation and non-ASCII characters. Double a quote
to include it. The name `"A""B"` contains three characters. An empty name raises `42601`.
The limit is **63 UTF-8 bytes** after decoding escapes. Longer names raise `42622`.
The lowercase prefix `jed_` is reserved for [catalog relations](../../sql/introspection/).

In `i.title`, the dot separates the table alias and column. Quote each part separately if
needed. A qualifier on a table, such as `main.issues`, names a database. A host can attach
other databases. Names supplied directly to the host API are exact, so pass the name itself
without SQL quotes.

<span id="keywords"></span>

## Keywords

jed reads [keywords](../keywords/) according to their position. No keyword is reserved
everywhere. In an expression, `NULL` has its SQL meaning, while `"null"` refers to a
column. A word such as `FROM` may start a clause where you intended an output label.
Use `AS "from"` to make the label explicit.

<span id="strings"></span>

## Strings and Unicode escapes

Double an apostrophe inside a plain string. Backslashes are ordinary characters.
For example, `'won''t fix'` contains one apostrophe and `'\n'` contains two characters.
Use Unicode characters directly or put `U&` immediately before a quoted string or name.

| SQL | Meaning |
|---|---|
| `U&'caf\00E9'` | The string `café` using four hexadecimal digits |
| `U&'\+01F695'` | The character 🚕 using six hexadecimal digits after `+` |
| `U&"r\00E9sum\00E9"` | The identifier `résumé` |
| `U&'caf!00E9' UESCAPE '!'` | The same string `café` using a different escape character |

Double the escape character to include it literally. A custom escape character must occupy
one byte and cannot be whitespace, a hex digit, a quote or `+`. Valid UTF-16 surrogate pairs
combine into one character. An unpaired surrogate, zero code point or code point above
U+10FFFF raises `42601`.

An escape string `E'…'` reads backslash escapes: `E'it\'s\ta\ttab'` holds two tab characters. It
accepts `\b`, `\f`, `\n`, `\r`, `\t`, octal `\101`, hexadecimal `\x41` and Unicode `\u0041` or
`\U0001F695`. PostgreSQL's dollar-quoted strings are unavailable.

<span id="literals"></span>

## Numeric and typed literals

| Example | Interpretation |
|---|---|
| `14`, `0xE`, `0o16`, `0b1110` | The integer fourteen in decimal, hexadecimal, octal and binary |
| `1_000`, `0x_FF` | Single underscores may separate digits or follow a radix prefix |
| `1.50`, `.5`, `5.`, `1.5e-3` | Decimal values, including scientific notation |
| `TRUE`, `FALSE`, `NULL` | Boolean literals and the null literal |
| `DATE '2026-01-01'`, `numeric(6,2) '1.5'` | Parse a string using the named type and any type modifiers |

An integer literal starts as `i32` when it fits, then `i64`, then `decimal`. The minus
sign is a separate operator. A decimal point or exponent selects a decimal literal.
For example, `1.50` retains two fractional digits and compares equal to `1.5`.
Context can determine the type of a literal. To request a specific type, use a typed
string literal or an explicit cast such as `'14'::bigint` or `CAST(14 AS bigint)`.
See [types](../../sql/types/) for ranges, precision and conversions.

<span id="parameters"></span>

## Parameters

Bind values in the [host API](../../api/queries/) using `$1` through `$65535`.
Number from one, omit leading zeros and repeat an index to reuse a value.

```sql
SELECT title FROM issues WHERE project_id = $1 AND priority >= $2 ORDER BY id
```

Here both parameters take their types from columns. If jed cannot infer a type, specify
one with a cast such as `$1::text`. A parameter supplies a value. It cannot stand in for
a table name, column name or keyword. The live editors have no parameter bindings, so
substitute literal values to try the query there.

<span id="comments"></span>

## Whitespace, comments and operators

Spaces, tabs and line breaks separate tokens. Comments count as whitespace. A line comment
starts with `--` and ends at the line break. Block comments use `/* … */` and may nest.
Inside quoted strings and names these markers are ordinary content.

Write `1 - -2` to subtract a negative number. In `1--2`, the two hyphens start a comment.
Operators can contain several adjacent punctuation characters, so use spaces to separate
operators when the grouping would otherwise be ambiguous.

<span id="statements"></span>

## Statement boundaries

Send **one statement without a trailing semicolon** to a single-statement host method
such as `query` or `execute`. In the website editors, separate statements with semicolons.
The final semicolon is optional. A semicolon in a quoted name, string or comment stays
inside that token.

Editors execute statements in order on one session. Use `BEGIN` and `COMMIT` for an
explicit transaction. The host [script API](../../api/scripts/) wraps a script in one
transaction by default, discards result rows and rejects transaction-control statements.
