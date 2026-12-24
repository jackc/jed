<script>
	import LiveSql from '$lib/components/LiveSql.svelte';

	const seed = `CREATE TABLE contributor_email (
  id    i64 PRIMARY KEY REFERENCES people,
  email text NOT NULL
);
INSERT INTO contributor_email VALUES
  (1, 'alice@example.com'),
  (2, 'bob@work.example.org'),
  (3, 'carol+news@example.com'),
  (4, 'dave@nope.test');`;

	const like = `SELECT id, email FROM contributor_email
WHERE email LIKE '%@example.com'
ORDER BY id;`;

	const likeEscape = `SELECT '50% off' LIKE '%!%%' ESCAPE '!' AS has_percent,
       '50 off'  LIKE '%!%%' ESCAPE '!' AS plain;`;

	const regexOp = `SELECT id, email FROM contributor_email
WHERE email ~ '@example\\.(com|org)$'
ORDER BY id;`;

	const insensitive = `SELECT 'Hello, WORLD' ~* 'world' AS shouty;`;

	const negated = `SELECT id, email FROM contributor_email
WHERE email !~ '\\+'
ORDER BY id;`;

	const replace = `SELECT regexp_replace('2024-01-31', '-', '/', 'g') AS slashed;`;

	const replaceCapture = `SELECT regexp_replace('Doe, Jane', '(\\w+), (\\w+)', '\\2 \\1') AS name;`;

	const match = `SELECT regexp_match('carol+news@example.com', '^([^@]+)@(.+)$') AS parts;`;

	const substringRegex = `SELECT substring('order-1234' FROM '[0-9]+')       AS digits,
       substring('key=value' FROM '=(.*)')          AS after_eq,
       substring('nothing here' FROM '[0-9]+')      AS no_match,
       length(substring(repeat('a', 150000) FROM 'a+')) AS long_capture_length;`;

	const matches = `SELECT m[1] AS key, m[2] AS value
FROM regexp_matches('host=db1 port=5432 user=app', '(\\w+)=(\\w+)', 'g') AS m;`;

	const splitTable = `SELECT word
FROM regexp_split_to_table('the quick  brown fox', '\\s+') AS word;`;

	const splitArray = `SELECT id, regexp_split_to_array(email, '[@.]') AS parts
FROM contributor_email
ORDER BY id;`;

	const redos = `SELECT 'aaaaaaaaaaaaaaaaaaaa!' ~ '(a+)+\$' AS matched;`;

	const similar = `SELECT id, email FROM contributor_email
WHERE email SIMILAR TO '[a-z]+@(example|work.example).(com|org)'
ORDER BY id;`;

	const similarEscape = `SELECT '50%' SIMILAR TO '50#%' ESCAPE '#' AS literal_percent,
       similar_to_escape('a%b_c')              AS as_regex;`;

	const substringSimilar = `SELECT substring('ab123cd' SIMILAR '%#"[0-9]+#"%' ESCAPE '#') AS digits,
       substring('key=value' FROM '%=#"%#"' FOR '#')         AS after_eq;`;
</script>

# Pattern matching

jed offers four ways to match text against a pattern: SQL `LIKE` / `ILIKE`, the SQL-standard
`SIMILAR TO`, the regular-expression operators `~` `~*` `!~` `!~*`, and the `regexp_*` functions
(`regexp_replace`, `regexp_match`, `regexp_matches`, the split functions, and the regex and
`SIMILAR` forms of `substring`).

## `LIKE` / `ILIKE`

`LIKE` is the SQL wildcard match: `%` matches any run of characters, `_` matches exactly one.
`ILIKE` is the case-insensitive form. The match is by Unicode code point. By default,
`ILIKE` and `~*` ignore case in ASCII letters. The host can load Unicode data to extend
case matching to other characters.

The examples add one email address for each of the first four people in the tracker.

<LiveSql {seed} query={like} rows={4} />

To match a literal `%` or `_`, escape it. The default escape character is backslash (`\%`,
`\_`, `\\`). `ESCAPE` picks a different one, which is handy when the pattern itself contains
backslashes; `ESCAPE ''` turns escaping off. The escape must be a single character (`22025`
otherwise).

<LiveSql query={likeEscape} rows={1} />

## `SIMILAR TO`

`s SIMILAR TO pattern` is TRUE when the pattern matches the **whole** string. `%` and `_` are
`LIKE`'s wildcards, and `|`, `*`, `+`, `?`, `{n,m}`, `( )`, and `[...]` work as in a regular
expression. `.`, `^`, and `$` are ordinary characters. `NOT SIMILAR TO` is the negation.

<LiveSql {seed} query={similar} rows={2} />

As in PostgreSQL, the pattern is translated into a regular expression, which
`similar_to_escape(pattern [, escape])` shows. The default escape character is backslash, `ESCAPE`
picks another (it must be a single character, `22025` otherwise), and `ESCAPE ''` turns escaping
off. `%` and `_` also match a newline.

<LiveSql query={similarEscape} rows={1} />

## Regular expressions

The `~` operator is TRUE when the pattern matches **somewhere** in the subject (it is
unanchored — anchor with `^` / `$` for a whole-string match). `~*` is case-insensitive, and
`!~` / `!~*` are their negations.

jed's regex flavor is its **own**, deliberately **not** PostgreSQL-compatible: it is a clean
[RE2](https://github.com/google/re2)-style subset run by a linear-time engine, so it is immune
to catastrophic-backtracking ("ReDoS") attacks — a pattern that would hang a backtracking engine
runs in linear time here. Backreferences and lookaround are intentionally absent.

<LiveSql {seed} query={regexOp} rows={3} />

The pattern surface: literals, `.` (any code point except newline), character classes
`[...]` / `[^...]`, the shorthands `\d` `\w` `\s` (and `\D` `\W` `\S`), anchors `^` `$` and
the string-boundary escapes `\A` (start) / `\z` (absolute end), alternation `|`, groups
`(...)` / `(?:...)`, and the quantifiers `* + ? {n} {n,} {n,m}` (each with a lazy `?`-suffixed
form). Matching is greedy and leftmost-first.

Case-insensitive matching:

<LiveSql query={insensitive} rows={1} />

Negation — contributors whose address has no `+` tag:

<LiveSql {seed} query={negated} rows={3} />

### Linear-time by construction

The classic catastrophic-backtracking pattern `(a+)+$` is harmless here — it matches (or fails)
in time proportional to the input, never exponentially:

<LiveSql query={redos} rows={1} />

## `regexp_replace`

`regexp_replace(source, pattern, replacement [, flags])` replaces the first match (or all matches
with the `g` flag). The replacement is a template: `\1`…`\9` splice in capture groups, `\&` the
whole match, and `\\` a literal backslash.

<LiveSql query={replace} rows={1} />

Reordering with capture groups:

<LiveSql query={replaceCapture} rows={1} />

## `regexp_match`

`regexp_match(source, pattern [, flags])` returns a `text[]` of the first match's capture groups
(or the whole match when the pattern has no group), or `NULL` when there is no match.

<LiveSql query={match} rows={1} />

## `substring(… FROM pattern)`

`SUBSTRING(source FROM pattern)`, or the function form `substring(source, pattern)`, returns the
text of the first match: the first capture group when the pattern has one, otherwise the whole
match, and `NULL` when nothing matches. A quoted second argument is a pattern, as in PostgreSQL, so
`substring('hello' FROM '2')` searches for `2`; pass an integer (`FROM 2`) for the position form.
Large captures work the same way: the example returns all 150,000 characters and reports their
length. Configured query resource limits still apply.

<LiveSql query={substringRegex} rows={1} />

## `substring(… SIMILAR pattern ESCAPE e)`

The SQL-standard form `SUBSTRING(source SIMILAR pattern ESCAPE e)`, also written
`SUBSTRING(source FROM pattern FOR e)`, takes a `SIMILAR TO` pattern that must match the whole
string, with two `e"` markers around the part to return. The part before the first marker matches
as little as possible and the marked part as much as possible, as in PostgreSQL. It returns `NULL`
when the pattern does not match.

<LiveSql query={substringSimilar} rows={1} />

## `regexp_matches`

`regexp_matches(source, pattern [, flags])` is the set-returning form: one `text[]` row per match,
each shaped like `regexp_match`'s result. Without the `g` flag it returns at most one row (zero
rows when there is no match); with `g` it returns every match. It is a table function, so call it
in `FROM` (`FROM issues i CROSS JOIN regexp_matches(i.title, …)` runs it once per issue).

<LiveSql demo="regexpMatches" query={matches} rows={2} />

## `regexp_split_to_table` / `regexp_split_to_array`

These split the source at every match of the pattern. `regexp_split_to_table` returns one row per
piece, and `regexp_split_to_array` returns the pieces as a `text[]`. As in PostgreSQL, an empty match
at the start or end of the string, or right after the previous match, does not split, so the empty
pattern `''` splits a string into its characters.

<LiveSql demo="regexpSplitTable" query={splitTable} rows={2} />

<LiveSql demo="regexpSplitArray" {seed} query={splitArray} rows={3} />

The `i` flag makes any of these case-insensitive. `g` makes `regexp_replace` replace every match
and `regexp_matches` return every match. The other functions reject it with `22023`, as PostgreSQL
does. A malformed pattern raises `2201B` (`invalid_regular_expression`).
