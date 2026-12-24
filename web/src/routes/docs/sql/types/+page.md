<script>
	import LiveSql from '$lib/components/LiveSql.svelte';

	const decimalDemo = `SELECT
  0.1 + 0.2     AS sum,
  (1.50 = 1.5)  AS equal_by_value,
  1.50          AS preserves_scale;`;

	const decimalScaleDemo = `SELECT
  12345.678::numeric(5,-2)  AS hundreds,
  (-150)::numeric(3,-2)     AS rounds_away,
  0.000123::numeric(2,5)    AS small_fraction;`;

	const decimalScaleErrorDemo = `SELECT 99950::numeric(3,-2) AS too_big;`;

	const overflowDemo = `SELECT CAST(32767 AS i16) + CAST(1 AS i16) AS overflows;`;

	const boolCastDemo = `SELECT
  CAST(true AS int)    AS true_to_int,
  false::int           AS false_to_int,
  0::boolean           AS zero_to_bool,
  CAST(-5 AS boolean)  AS nonzero_to_bool;`;

	const textNumCastDemo = `SELECT
  ('42'::text)::int                AS text_to_int,
  ('  -7 '::text)::bigint          AS trims_and_signs,
  ('3.14159'::text)::numeric(4,2)  AS text_to_numeric,
  ('yes'::text)::boolean           AS text_to_bool;`;

	const floatInputDemo = `SELECT
  '1.5'::double precision AS double_alias,
  DOUBLE PRECISION '2.5'  AS typed_double,
  ('+NaN'::text)::f64::text AS signed_nan,
  ('1.0000000596046447753906250000000000001'::text)::f32::text
    AS rounded_to_real;`;

	const floatImplicitDemo = `SELECT
  2::i32 = 2.0::f64                 AS int_equals_float,
  7::i32 / 2.0::f64                 AS mixed_division,
  COALESCE(NULL, 1.5::f64, 2::i32)  AS common_type,
  ARRAY[1::i64, 2.5::f64]           AS float_array,
  sin(1::i32)                       AS int_into_float;`;

	const floatRoundDemo = `SELECT
  round(1e308::f64, 1)::text AS large_value,
  round(123::f64, -1000)::text AS coarse_rounding;`;

	const textTemporalCastDemo = `SELECT
  ('2024-01-15 10:30'::text)::timestamp        AS text_to_timestamp,
  ('2024-01-15 10:30-05'::text)::timestamptz   AS with_offset,
  ('1 day 2 hours'::text)::interval            AS text_to_interval,
  ('\\x48656c6c6f'::text)::bytea               AS text_to_bytea;`;

	const intervalInputDemo = `SELECT
  interval '1-2'                    AS sql_year_month,
  interval '1 1:00'                 AS sql_day_time,
  interval 'P1Y2M3DT4H5M6S'         AS iso_designators,
  interval 'P0001-02-03T04:05:06'   AS iso_alternative;`;

	const toTextDemo = `SELECT
  42::text                                      AS int_to_text,
  CAST(1.50 AS text)                            AS keeps_scale,
  true::text                                    AS bool_to_text,
  '\\x00ff'::bytea::text                        AS bytea_to_text,
  (timestamptz '2024-03-15 02:30:00+00')::text  AS in_session_zone,
  (interval '90 minutes')::text                 AS interval_to_text,
  12345::varchar(3)                             AS truncated;`;

	const concatDemo = `SELECT
  'jed' || '-' || 'db'  AS joined,
  'row ' || 42          AS with_number,
  1.50 || ' USD'        AS keeps_scale,
  'x' || NULL           AS null_result;`;

	const formatDemo = `SELECT
  concat('order ', 42, ' ', NULL, true)        AS concat_skips_null,
  concat_ws(', ', 'a', NULL, 'b')             AS with_separator,
  format('%s costs %L', 'tea', 1.50)       AS formatted,
  format('SELECT * FROM %I', 'Order Lines') AS quoted_ident,
  format('[%5s][%-5s]', 'ab', 'ab')        AS padded;`;

	const varcharDemo = `SELECT
  'hello world'::varchar(5)     AS truncated,
  'café'::varchar(4)            AS fits_by_codepoint,
  'ok'::varchar(8)              AS within_limit,
  'jedi'::character varying(3)  AS two_word;`;

	const bpcharDemo = `CREATE TABLE codes (code char(4) PRIMARY KEY, label text);
INSERT INTO codes VALUES ('ab', 'padded'), ('xyz  ', 'spaces cut');
SELECT
  concat('[', code, ']')       AS stored,
  octet_length(code)           AS bytes,
  length(code)                 AS chars,
  code = 'ab'                  AS ignores_padding,
  code || '!'                  AS concat_strips
FROM codes ORDER BY code;`;

	const bpcharErrorDemo = `CREATE TABLE codes (code char(4) PRIMARY KEY);
INSERT INTO codes VALUES ('ab');
INSERT INTO codes VALUES ('ab  ');`;

	const labelType = `CREATE TYPE label AS (code char(2), tags varchar(3)[]);`;
	const recordLengthDemo = `SELECT '(AB,"{red,blue}")'::label;`;

	const precisionDemo = `SELECT
  '2024-01-15 10:30:45.678'::timestamp(1)   AS rounded,
  '2024-01-15 10:30:45.5'::timestamp(0)     AS half_rounds_up,
  '2024-01-15 10:30:45.5+00'::timestamp(0) with time zone AS standard_spelling,
  interval '1 day 02:03:04.5' hour          AS cut_to_hours,
  interval '2:03' minute to second          AS min_sec,
  interval '5' day                          AS unitless_days,
  '1.23456'::interval(2)                    AS interval_precision,
  interval(1) '1.25'                        AS precision_literal;`;

	const uuidCastDemo = `SELECT
  ('550E8400-E29B-41D4-A716-446655440000'::text)::uuid  AS text_to_uuid,
  '550e8400-e29b-41d4-a716-446655440000'::uuid::text    AS uuid_to_text,
  '550e8400-e29b-41d4-a716-446655440000'::uuid::bytea   AS uuid_to_bytea,
  '\\x550e8400e29b41d4a716446655440000'::bytea::uuid    AS bytea_to_uuid;`;

	const byteaInputDemo = `SELECT
  '\\xdead beef'::bytea  AS hex,
  'abc'::bytea          AS plain,
  'a\\\\b\\101'::bytea    AS escaped;`;

	const byteaDemo = `SELECT
  length('\\x0102ff'::bytea)                      AS len,
  '\\x0102'::bytea || '\\xff'                     AS concatenated,
  substring('\\x0102030405'::bytea FROM 2 FOR 3)  AS middle,
  get_byte('\\x0102ff'::bytea, 2)                 AS last_byte;`;

	const byteaEditDemo = `SELECT
  position('\\x03'::bytea IN '\\x010203'::bytea)                  AS pos,
  overlay('\\x0102030405'::bytea PLACING '\\xaabb'::bytea FROM 2)  AS spliced,
  set_byte('\\x010203'::bytea, 0, 255)                           AS patched,
  get_bit('\\x0102'::bytea, 9)                                    AS bit9,
  btrim('\\x0001020100'::bytea, '\\x0001'::bytea)                 AS trimmed;`;

	const byteaHashDemo = `SELECT
  md5('abc')                                  AS md5_text,
  md5('\\x616263'::bytea)                     AS md5_bytea,
  encode(sha256('abc'), 'hex')                AS sha256_hex,
  length(sha512(''))                          AS sha512_bytes;`;

	const arrayCastDemo = `SELECT
  (ARRAY[1, 2, 3])::text                     AS array_to_text,
  ('{10,20,30}'::text)::i32[2]               AS text_to_array,
  (ARRAY[1, 2, 3]::i32 ARRAY)::i64 ARRAY[3]  AS widen_elements,
  (ARRAY[1.7, 2.2, -2.5]::numeric[])::i32[]  AS round_elements;`;

	const arrayTypmodDemo = `CREATE TABLE issue_estimates (id i32 PRIMARY KEY, hours numeric(6,2)[], tags varchar(4)[]);
INSERT INTO issue_estimates VALUES (1, '{1.005,20,NULL}', ARRAY['new', 'test  ']);
SELECT hours, tags, '{abcdef,xy}'::varchar(3)[] AS cut FROM issue_estimates;`;

	const arrayTypmodErrorDemo = `CREATE TABLE issue_estimates (id i32 PRIMARY KEY, tags varchar(4)[]);
INSERT INTO issue_estimates VALUES (1, '{new,blocked}');`;

	const arrayTextDemo = `SELECT
  array_to_string(ARRAY['a', NULL, 'c'], ', ')       AS skip_nulls,
  array_to_string(ARRAY['a', NULL, 'c'], ', ', '-')  AS null_as_dash,
  string_to_array('x,y,,z', ',')                     AS split,
  string_to_array('abc', NULL)                       AS chars;`;

	const jsonUpdateDemo = `CREATE TABLE issue_details (id i32 PRIMARY KEY, body jsonb, raw json);
INSERT INTO issue_details VALUES (1, '{"a":1}', '{ "a" : 1 }');
UPDATE issue_details
SET body = body || '{"active":true}',
    raw = body
WHERE id = 1
RETURNING body, raw;`;

	const jsonSetLaxDemo = `SELECT
  jsonb_set('{"a":1,"b":2}', '{a}', '99')      AS set_a,
  jsonb_set_lax('{"a":1,"b":2}', '{a}', NULL)  AS json_null,
  jsonb_set_lax('{"a":1,"b":2}', '{a}', NULL,
                null_value_treatment => 'delete_key') AS deleted;`;

	const jsonReadDemo = `SELECT
  '{"a" : [1,  2], "a": {"b" :  1.50}}'::json  -> 'a'      AS json_member,
  '{"a" : [1,  2], "a": {"b" :  1.50}}'::jsonb -> 'a'      AS jsonb_member,
  '{"a" : [1,  2], "a": {"b" :  1.50}}'::json #>> '{a,b}'  AS b_text;`;

	const jsonUnicodeDemo = `SELECT
  length(('"a' || chr(65279) || 'b"')::jsonb #>> '{}') AS characters,
  ('"' || chr(65279) || '"')::jsonb = to_jsonb(chr(65279)) AS preserved;`;

	const jsonpathColumnDemo = `CREATE TABLE rules (id i32 PRIMARY KEY, path jsonpath);
INSERT INTO rules VALUES (1, '$.a'), (2, '$.tags[*] ? (@ starts with "x")');
SELECT id, path, jsonb_path_query_array('{"a": 1, "tags": ["xy", "z", "xz"]}', path) AS matches
FROM rules ORDER BY id;`;

	const recordComparison = `CREATE TYPE marker AS (x i32, tag text);
SELECT ROW(2::i64, 'north'::text) = ANY(ARRAY[ROW(2, 'north')::marker]);`;

	const enumDemo = `CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy');
CREATE TABLE team_mood (name text PRIMARY KEY, m mood NOT NULL DEFAULT 'ok');
INSERT INTO team_mood VALUES ('ann', 'happy'), ('bob', 'sad'), ('cy', 'ok');
ALTER TYPE mood ADD VALUE 'meh' BEFORE 'ok';
INSERT INTO team_mood VALUES ('dee', 'meh');
SELECT name, m, m > 'sad' AS above_sad, (name, m) = ('ann', 'happy') AS matches
FROM team_mood ORDER BY m;`;

	const enumRangeDemo = `CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy');
SELECT
  enum_first(NULL::mood)              AS first,
  enum_last(NULL::mood)               AS last,
  enum_range(NULL::mood)              AS every_label,
  enum_range('ok'::mood, NULL)        AS from_ok,
  'happy'::mood::text || '!'          AS as_text;`;

	const domainDemo = `CREATE DOMAIN posint AS i32 CHECK (VALUE > 0);
CREATE DOMAIN email AS text NOT NULL CHECK (VALUE LIKE '%@%');
CREATE TABLE project_credits (id posint PRIMARY KEY, contact email, credits posint DEFAULT 10);
INSERT INTO project_credits (id, contact) VALUES (1, 'ann@example.com'), (2, 'bob@example.com');
UPDATE project_credits SET credits = credits + 5 WHERE id = 2;
SELECT id, contact, credits, credits * 2 AS doubled FROM project_credits ORDER BY id;`;

	const domainErrorDemo = `CREATE DOMAIN posint AS i32 CHECK (VALUE > 0);
CREATE TABLE project_credits (id posint PRIMARY KEY, credits posint);
INSERT INTO project_credits VALUES (1, 0);`;

	const domainOutputDemo = `CREATE DOMAIN quantity AS i32 NOT NULL CHECK (VALUE > 0);
CREATE VIEW incoming AS
  SELECT * FROM jsonb_to_recordset('[{"n":2},{"n":4}]') AS item(n quantity);
CREATE TABLE estimates AS SELECT n, n * 2 AS doubled FROM incoming;
SELECT name, type FROM jed_columns WHERE table_name = 'estimates' ORDER BY ordinal;`;

	const domainAlterDemo = `CREATE DOMAIN posint AS i32;
CREATE TABLE project_credits (id i32 PRIMARY KEY, credits posint);
INSERT INTO project_credits VALUES (1, -5), (2, 7);
ALTER DOMAIN posint ADD CONSTRAINT positive CHECK (VALUE > 0) NOT VALID;
SELECT
  (SELECT count(*) FROM project_credits WHERE credits <= 0) AS stored_before,
  '3'::posint AS checked_cast;`;

	const rowToJsonDemo = `CREATE TYPE addr AS (street text, zip i32);
SELECT
  row_to_json('(Main,90210)'::addr)                     AS named,
  row_to_json(ROW(1, NULL, ARRAY[1, 2], '{"b":2}'::jsonb)) AS anonymous,
  row_to_json(ROW(timestamp '2024-01-15 10:30:00'))     AS stamp;`;

	const wholeRowDemo = `SELECT coalesce(json_agg(row_to_json(t) ORDER BY t.id), '[]'::json) AS projects
FROM (SELECT id, project_name FROM projects WHERE id <= 2) t;`;

	const toJsonDemo = `SELECT
  to_jsonb(ROW('b', 1))                                   AS jsonb_row,
  to_json('{{1,2},{3,4}}'::i32[])                         AS nested,
  json_build_object(date '2024-01-15', interval '1 day') AS date_key,
  to_json('{0.1,1e21,NaN}'::f64[])                        AS floats,
  jsonb_agg(d)                                            AS dates
FROM (VALUES (date '2024-01-15'), (date '2024-02-15')) AS v(d);`;

	const jsonpathMethodDemo = `SELECT
  jsonb_path_query_array('[-1.5, "2.5", 7]', '$[*].type()')          AS item_types,
  jsonb_path_query_array('["12", 3.7, "-4"]', '$.integer()')         AS integers,
  jsonb_path_query_array('{"x": 1, "y": [2, 3]}', '$.keyvalue().key') AS keys;`;

	const jsonpathArithDemo = `SELECT
  jsonb_path_query_first('{"price": 2.50, "qty": 3}', '$.price * $.qty')   AS total,
  jsonb_path_query_array('[1, 2, 3, 4]', '$[*] ? (@ % 2 == 0)')           AS evens,
  jsonb_path_query_first('[10, 20, 30]', '$[last - 1]')                    AS second_last,
  jsonb_path_query_first('{"a": 1, "b": 2}', '($.a + $.b).type()')         AS sum_type;`;

	const jsonpathVarsDemo = `SELECT
  jsonb_path_query_array('[3, 8, 12, 20]', '$[*] ? (@ >= $min && @ < $max)',
                         vars => '{"min": 5, "max": 15}')                     AS in_range,
  jsonb_path_query_array('[1, "x", 2]', '$[*].double()', silent => true)   AS before_error,
  JSON_VALUE('{"price": 2.50}', '$.price * $qty' PASSING 4 AS qty)         AS total,
  JSON_VALUE('{"price": 2.50}', '$.qty' RETURNING i32 DEFAULT 1 ON EMPTY)  AS qty;`;

	const jsonpathPredicateDemo = `SELECT
  jsonb_path_query_array('["apple", "Avocado", "banana", 7]',
                         '$[*] ? (@ like_regex "^a" flag "i")')              AS a_words,
  jsonb_path_query_array('["v1.2", "v2.0", "beta"]', '$[*] ? (@ starts with "v")') AS versions,
  jsonb_path_query_array('[{"id": 1, "tag": "x"}, {"id": 2}]',
                         '$[*] ? (exists (@.tag)).id')                        AS tagged,
  jsonb_path_query_array('{"a": {"price": 3}, "b": [{"price": 5}]}', 'strict $.**.price') AS prices;`;

	const nullDemo = `SELECT
  (NULL = NULL)   AS eq,
  (NULL IS NULL)  AS is_null,
  (1 = NULL)      AS one_eq_null;`;

	const rangeDemo = `SELECT
  int4range(1, 10)                               AS r,
  int4range(1, 10) @> 5                           AS contains_5,
  int4range(1, 10) && int4range(8, 20)            AS overlaps,
  int4range(1, 10) + int4range(8, 20)             AS unioned,
  int4range(1, 10) * int4range(8, 20)             AS intersected,
  range_merge(int4range(1,5), int4range(20,30))   AS merged;`;

	const tzDemo = `SELECT
  timestamptz '2024-01-15 12:00:00+00' AT TIME ZONE 'UTC'      AS at_utc,
  timestamptz '2024-01-15 12:00:00+00' AT TIME ZONE '+05:30'   AS at_plus_530,
  timestamptz '2024-01-15 12:00:00+00' AT TIME ZONE '-08:00'   AS at_minus_8,
  timestamp   '2024-01-15 06:30:00'    AT TIME ZONE '+05:30'   AS back_to_instant;`;

	const convDemo = `SELECT
  date_trunc('hour', timestamp '2024-03-15 13:47:23.5')   AS truncated,
  EXTRACT(dow FROM date '2024-03-15')                     AS weekday,
  EXTRACT(epoch FROM timestamptz '2024-03-15 12:00:00+00') AS epoch,
  EXTRACT(day FROM interval '40 days 5 hours')            AS interval_days,
  (timestamp '2024-03-15 13:47:23')::date                 AS as_date;`;

	const justifyDemo = `SELECT
  justify_hours(interval '50 hours')            AS hours_to_days,
  justify_days(interval '45 days')              AS days_to_months,
  justify_interval(interval '1 mon -1 hour')    AS same_sign;`;

	const intervalScaleDemo = `SELECT
  interval '2 hours' * 3                AS tripled,
  interval '1 year' / 7                 AS seventh_of_a_year,
  interval '1 month 1 day' * 0.75       AS fractional_cascade,
  interval '1 day' * 1.5::f64           AS float_factor;`;

	const ageDemo = `SELECT
  age(timestamp '2001-04-10', timestamp '1957-06-13')  AS years_months_days,
  age(timestamp '2024-03-01', timestamp '2024-01-31')  AS month_end,
  timestamp '2024-03-01' - timestamp '2024-01-31'      AS plain_difference;`;

	const dateArithDemo = `SELECT
  date '2024-01-15' + 30                    AS in_30_days,
  date '2024-03-01' - date '2024-01-15'     AS days_between,
  date '2024-01-31' + interval '1 month'    AS month_clamped,
  date '2024-01-15' - interval '12 hours'   AS midnight_minus;`;

	const timestampDayShiftDemo = `SELECT
  timestamp '294000-01-01' - interval '108000000 days' AS earlier;`;

	const timestampStepOverflowDemo = `SELECT
  timestamp '294000-01-01' + interval '12000 months -365242 days';`;

	const dateClockDemo = `SELECT
  current_date                  AS today,
  date 'tomorrow'               AS tomorrow,
  'yesterday'::date             AS yesterday,
  'epoch'::date                 AS epoch,
  make_date(2024, 2, 29)        AS built,
  'tomorrow'::date - 'today'    AS one_day;`;

	const timeDemo = `SELECT
  time '08:30' + interval '90 minutes'          AS later,
  time '23:00' + interval '2 hours'             AS wraps,
  time '17:45' - time '09:15'                   AS worked,
  date '2024-01-15' + time '12:34:56'           AS stamp,
  (timestamp '2024-01-15 22:05:30.25')::time(1) AS time_of_day,
  EXTRACT(hour FROM time '24:00')               AS end_of_day_hour,
  make_time(9, 5, 30.5)                         AS built;`;

	const timeErrorDemo = `SELECT time with time zone '10:00+02';`;

	const toCharDemo = `SELECT
  to_char(timestamp '2024-03-05 13:04:05', 'FMDay, FMDDth FMMonth YYYY HH12:MI AM') AS long_date,
  to_char(timestamp '2024-03-05 13:04:05', 'IYYY-"W"IW-ID')                          AS iso_week,
  to_char(interval '26 hours 5 minutes', 'HH24:MI')                                 AS hours,
  to_char(1234567.891, 'FM9,999,999.99')                                            AS grouped,
  to_char(-42.5, '999.9PR')                                                         AS bracketed,
  to_char(1987::i32, 'RN')                                                          AS roman;`;

	const formatUnicodeDemo = `SELECT
  length(to_char(timestamp '2024-01-01', chr(65279) || 'YYYY')) AS characters;`;

	const parseDemo = `SELECT
  to_timestamp('05 Mar 2024 13:04', 'DD Mon YYYY HH24:MI')      AS ts,
  to_timestamp('2024-03-05 13:04 +05:30', 'YYYY-MM-DD HH24:MI OF') AS with_offset,
  to_date('2024 065', 'YYYY DDD')                               AS day_of_year,
  to_number('$1,234.56-', 'L9,999.99S')                         AS amount,
  to_timestamp(1700000000::f64)                                 AS from_epoch;`;
</script>

<svelte:head>
	<title>Types — jed</title>
	<meta name="description" content="jed's strict, static type system: exact decimals, defined integer overflow, three-valued NULL logic — live in your browser." />
</svelte:head>

# Types

The type system is the product. Columns are strictly, statically typed — a value is never silently
reinterpreted at runtime. Where the SQL raises a question of semantics, jed follows PostgreSQL
closely.

Every example below is a **live database in your browser**. Edit the SQL and run it.

## Exact decimals

`numeric` / `decimal` is exact base-10, not binary floating point. So `0.1 + 0.2` is exactly `0.3`,
`1.50` equals `1.5` by value, and a value keeps its display scale.

<LiveSql demo="decimalDemo" query={decimalDemo} rows={5} />

Declaring a precision makes a column faster to scan. A `numeric(p,s)` column with `p` of 38 or less
is stored as a fixed-width integer — 2 bytes for `p ≤ 4`, 4 for `p ≤ 9`, 8 for `p ≤ 18`, 16 for
`p ≤ 38` — while a wider or unconstrained `numeric` column uses a variable-length form. The values and
their behavior are the same either way.

As in PostgreSQL 15 and later, the scale of `numeric(p,s)` can be negative or larger than the
precision: it ranges from −1000 to 1000 whatever `p` is. A negative scale rounds to the left of the
decimal point — `numeric(5,-2)` keeps whole hundreds and shows them without a fraction — and a scale
above the precision keeps only small fractions, so `numeric(2,5)` holds values below 0.001. Rounding
is half away from zero, and a value whose rounded form needs more than `p` significant digits raises
`22003`:

<LiveSql demo="decimalScaleDemo" query={decimalScaleDemo} rows={1} />

<LiveSql demo="decimalScaleErrorDemo" query={decimalScaleErrorDemo} rows={1} />

Numeric `width_bucket(value, low, high, count)` also works at the numeric digit limit:
intermediate calculations can exceed that limit when the final bucket index fits `i32`.

An integer argument takes a function's `numeric` overload when it has one: `power(2.0, 3)`,
`log(2, 8.0)`, `round(5)`, `sqrt(2)` and `power(2, 3)` all return `numeric`. This is a deliberate
difference from PostgreSQL, which resolves an integer through `double precision`: `sqrt(2)` is
`1.414213562373095` in jed and `1.4142135623730951` in PostgreSQL. Write `sqrt(x::f64)` for the
float version. A float-only function takes an integer or `numeric` argument through its implicit
cast to `f64`, so `sin(1)` and `sin(int_col)` work, and `power(f64_col, int_col)` returns `f64`.

An integer or `numeric` value meets a float the way it does in PostgreSQL, through an implicit cast
to `double precision`: `int_col = f64_col` compares the two as `f64`, `int_col + f64_col` is an
`f64` (an `f32` beside an integer gives `f64` too, as PostgreSQL's `float84pl` does), and
`COALESCE`, `CASE`, `UNION`, `VALUES` and `ARRAY[…]` choose the float as the common type. An
`INSERT … SELECT` of an integer or `numeric` column into a float column converts it. The cast rounds
to the nearest `f64` (an `i64` beyond 2⁵³ loses its low digits), and a `numeric` too large or too
small for the float is an error (`22003`). The reverse direction, float to integer or `numeric`,
still needs an explicit cast. An integer constant compared with an indexed float column is converted
once, so the index is still used:

<LiveSql demo="floatImplicitDemo" query={floatImplicitDemo} rows={1} />

`double precision` is an alias for `f64` in column declarations, casts, arrays, and typed
string literals such as `DOUBLE PRECISION '1.5'`. Both words are bare SQL keywords.

An `f32` next to an `f64` widens exactly to `f64`, as PostgreSQL widens `real` to
`double precision`, so the comparison or arithmetic runs at `f64`. The widened `f32` keeps its
binary value: `0.1::f32 = 0.1::f64` is false, because the `f32` nearest 0.1 is 0.100000001490116….
A number literal next to a float is an `f64`, as in PostgreSQL, so `f32_col = 0.1` is false too,
while `f32_col = 2.5` (exactly representable at `f32`) matches. A comparison of an `f32` column with
an `f64` value can still use an index on that column.

Storing an `f64` into an `f32` column rounds it to the nearest `f32`, as PostgreSQL's assignment cast
from `double precision` to `real` does, so `UPDATE t SET f32_col = f32_col * 0.5` works (the product
is an `f64`). A value too large for `f32`, or a non-zero value too small for it, is an error
(`22003`) rather than infinity or zero.

`round(float, places)` rounds half away from zero, with negative `places` rounding to the left
of the decimal point. A large finite value stays finite when its rounded result fits, and a
rounding unit larger than any finite float produces zero:

<LiveSql demo="floatRoundDemo" query={floatRoundDemo} rows={1} />

## Integers with defined overflow

Integers are fixed-width (`i16`, `i32`, `i64`) and **trap on overflow** — there is no silent
wraparound. Arithmetic over two integers of different widths runs at the wider one, and an integer
literal is an `i32` (an `i64` if it does not fit, a `numeric` beyond that), as in PostgreSQL:
`SELECT 1` is an `i32`, `ARRAY[1, 2]` an `i32[]`, `small + 1` an `i32`, and `small = 100000` is
simply false. Storing a literal into a narrower column checks it then, so `INSERT` of `100000` into
an `i16` column is error `22003`. Adding two `i16` values stays `i16`, so adding
`1::i16` to the largest `i16` raises error `22003`:

<LiveSql demo="overflowDemo" query={overflowDemo} rows={3} />

## Boolean ⇄ integer casts

Following PostgreSQL, `boolean` casts to and from `int` (`i32`) only, and always with an explicit
`CAST` / `::` — never implicitly. `true` becomes `1` and `false` becomes `0`; an integer becomes
`false` when it is `0` and `true` for any nonzero value (including negatives):

<LiveSql demo="boolCastDemo" query={boolCastDemo} rows={3} />

Only `i32` is involved: a `boolean ⇄ i16` or `boolean ⇄ i64` cast is rejected (`42846`), matching
PostgreSQL's choice of `int4` as the sole boolean-integer cast.

## Parsing text into numbers and booleans

An explicit `CAST` / `::` parses a `text` value into a number or boolean **at runtime** — `i16` /
`i32` / `i64`, `decimal` (with a `numeric(p,s)` re-scale), `f32` / `f64`, and `boolean`. The string
is trimmed, a leading sign is accepted, and a `boolean` follows PostgreSQL's spellings
(`t`/`true`/`yes`/`on`/`1` …). A malformed string raises `22P02` and an out-of-range integer raises
`22003`:

<LiveSql demo="textNumCastDemo" query={textNumCastDemo} rows={1} />

The type must be **named** — a bare string never silently becomes a number, so `int_col = '42'` stays
an error (`42883`: there is no `integer = text` operator). Integer and `numeric` input reads PostgreSQL 16+'s forms — `'0x1F'::int` is
`31`, `'1_000'::int` is `1000` — but `numeric` rejects `NaN` (`22P02`), since it is always finite.

One exception, as in PostgreSQL: a bare string **literal** stored into an `f32` / `f64` column — an
`INSERT … VALUES` cell or an `UPDATE … SET` value — is read with the float's input rules, so
`INSERT INTO t (f) VALUES ('NaN'), ('-Infinity'), (1.5)` works. It is how to write `NaN` and
`±Infinity` without a cast. A text *expression* (a text column, `'Inf' || 'inity'`) is still a type
error (`42804`).

Float input also accepts signed `NaN` (`+NaN` and `-NaN`); each renders as `NaN`. Conversion
from text or an exact number to `f32` rounds directly to binary32. An explicit intermediate
`f64` cast can change the answer near a rounding boundary:

<LiveSql demo="floatInputDemo" query={floatInputDemo} rows={1} />

## Parsing text into dates, times, intervals, and bytea

A runtime `text` value also casts to **`date`**, **`timestamp`**, **`timestamptz`**, **`interval`**,
and **`bytea`**, using the same input rules as that type's literal. A malformed date or time raises
`22007` and an out-of-range field `22008`; a malformed `bytea` (hex or escape format, see
[Binary strings](#binary-strings-bytea)) raises `22P02`:

<LiveSql demo="textTemporalCastDemo" query={textTemporalCastDemo} rows={1} />

A `timestamp` ignores a trailing UTC offset. A `timestamptz` with an offset is that instant; one
**without** an offset is read in the **session time zone**, as in PostgreSQL (the panel runs in
`UTC`). Because the result can depend on the session or the current day (`'today'::date`), an index
expression containing a text cast to `date`, `timestamp`, `timestamptz`, or `interval` is rejected
(`42P17`), exactly as in PostgreSQL; `text → bytea` is fine in an index.

A `timestamptz` *literal* such as `'2024-01-15 10:30'::timestamptz` reads an offset-less string the
same way, in the session time zone (see [Time zones](#time-zones)), so the literal and the `text`
column cast agree.

jed's timestamp input is stricter than PostgreSQL's, the same as for literals: the `'now'`,
`'today'`, and `'epoch'` words are rejected. Interval input reads everything PostgreSQL's does — units
(`'1 day 2 hours'`), the SQL-standard forms (`'1-2'` is `1 year 2 mons`, `'1 1:00'` is
`1 day 01:00:00`), and ISO 8601 (`'P1Y2M3DT4H5M6S'`, `'P2W'`, `'P0001-02-03T04:05:06'`). A
unit-less number takes its unit from its place: seconds at the end (`'1 day 2'`), days before an
hour or a time. As in PostgreSQL, an interval may name each field only once: `'1 day 1 day'` and
`'1 hour 1:00'` raise `22007`, while `'1 week 1 day'` (week and day are different fields) is
`8 days`. jed rejects the ambiguous unit `m` (spell out `min` or `mon`) and `'infinity'`, since it
has no infinite interval.

<LiveSql demo="intervalInputDemo" query={intervalInputDemo} rows={1} />

## Casting to text

Every built-in scalar casts **to** `text` with an explicit `CAST` / `::` (or `::varchar(n)`, which
truncates the result). The text is the type's own output form — exactly what a result cell of that
type shows: numbers in base 10 (a `numeric` keeps its scale), `true` / `false`, `bytea` as `\x` hex,
`uuid` in lowercase, dates, timestamps, and intervals in PostgreSQL's ISO / `postgres` styles, `json`
verbatim and `jsonb` canonical:

<LiveSql demo="toTextDemo" query={toTextDemo} rows={1} />

A `timestamptz` renders **in the session time zone**, with PostgreSQL's offset spelling (`-05`,
`+05:30`); the panel runs in the default `UTC` session. Because the result depends on the session,
an index expression containing `timestamptz::text` is rejected (`42P17`), as in PostgreSQL; every
other cast to text is fine in an index. An `array → text[]` cast renders each element the same way,
and so does `array → text` for a `timestamptz` anywhere inside the array — an element, a composite
field, or a range bound (see [Time zones](#time-zones)).
A `float` renders exactly as PostgreSQL renders it, in every engine: the shortest digits that read
back to the same float, in exponent form when the number is very large or very small (`1e+21`,
`1e-07`). So `f::text` is a stable value, and an index on it works.

Unlike PostgreSQL, the cast is **explicit only**: `INSERT INTO t (name) VALUES (42)` stays a type
error (`42804`) and `name = 42` has no operator (`42883`). A composite value casts to its row text (`(Main,90210)`);
a range value does not cast to `text` yet.

## Concatenating text

`||` joins two strings. As in PostgreSQL, one side may be any other non-array type, which is first
converted with its text cast above — so `'row ' || 42` is `'row 42'` and a `numeric` keeps its scale.
A `NULL` on either side makes the result `NULL`:

<LiveSql demo="concatDemo" query={concatDemo} rows={1} />

At least one side must be text, a quoted literal, or `NULL`: `1 || 2` is an error (`42883`). When
one side is an array, `||` appends to the array instead; beside a `jsonb` or `bytea` value, a quoted
literal is read as that type (`jsonb` merge, `bytea` concatenation), while a `text`-typed value makes
it text concatenation. Like the cast, `|| timestamptz` renders in the session time zone, so it cannot
appear in an index expression.

`concat(…)` and `concat_ws(separator, …)` join any number of values of any type and **skip**
`NULL`s, so they never turn a whole result `NULL` (unless the separator is). `format(template, …)`
is PostgreSQL's `printf`: `%s` inserts a value, `%I` quotes it as an identifier, `%L` as a literal
(`NULL` unquoted), `%%` is a percent sign, `%2$s` picks an argument by position, and a width such as
`%10s` or `%-10s` pads it. All three render a value with its type's output text (a boolean is `t`/`f`)
and pass an array's elements with `VARIADIC`, as in `concat(VARIADIC ARRAY[1, 2])`:

<LiveSql demo="formatDemo" query={formatDemo} rows={1} />

## varchar(n) length limits

`varchar(n)` (also spelled `character varying(n)`, and the jed alias `string(n)`) is `text` with a
**maximum length**, counted in Unicode **code points** — so `'café'` (4 code points) fits `varchar(4)`. An explicit `CAST` / `::` silently
**truncates** to `n`, exactly like PostgreSQL, so `'hello world'::varchar(5)` is `'hello'`:

<LiveSql demo="varcharDemo" query={varcharDemo} rows={1} />

Storing into a `varchar(n)` **column** is stricter: an over-length value raises `22001`
(`string_data_right_truncation`), *unless* the excess characters are all spaces — then it is
truncated to `n` (the SQL-standard trailing-space rule). `UPDATE` re-checks the length the same way.
The limit lives on the value, not the type: a `varchar(4)` and an unbounded `text` are the same type
underneath, with the same collation, comparison, and key encoding.

## char(n) blank-padded strings

`char(n)` (also `character(n)` and `nchar(n)`; a bare `char` is `char(1)`) is PostgreSQL's
**blank-padded** string type, `bpchar`. A stored value is padded with spaces to exactly `n` code
points, and **trailing spaces never matter**: comparison, `DISTINCT`, `GROUP BY`, `ORDER BY`, keys,
and joins all ignore them, so `'ab'` and `'ab  '` are the same key. `length` ignores the padding,
`octet_length` counts it, and `||` (like every `text` function) strips it first:

<LiveSql demo="bpcharDemo" query={bpcharDemo} rows={2} />

Storing a value longer than `n` raises `22001` unless the excess is all spaces; an explicit
`::char(n)` cast pads or cuts instead. A key collision is a padding-blind duplicate:

<LiveSql demo="bpcharErrorDemo" query={bpcharErrorDemo} rows={1} />

`bpchar` with no length keeps whatever it is given, padding included. Casting to `text` or
`varchar` strips the trailing spaces; `LIKE` and the regex operators match the **padded** value, as
in PostgreSQL. `char(n)` works as an array element (`char(3)[]`), a composite field, and a domain
base, and keeps its length through `CREATE TABLE … AS` and views. One difference from PostgreSQL:
jed's `varchar` is `text`, so comparing a `char(n)` with a `varchar` value compares as text (the
`varchar` side's trailing spaces count).

### Reading a composite from text

When jed reads a composite from text, each field and each array element must fit its declared
length, apart from excess spaces. The example uses `CREATE TYPE label AS (code char(2), tags
varchar(3)[])`. The tag `blue` is too long, so the cast raises `22001`.

<LiveSql demo="recordLengthDemo" seed={labelType} query={recordLengthDemo} rows={2} />

To truncate the tag, try `SELECT ROW('AB', ARRAY['red', 'blue'])::label`. Casting a `ROW`
constructor explicitly casts each field and shortens `blue` to `blu`.

### Comparing records

When comparing a row to a named composite or to the elements of an array of records,
match each field's type exactly. An `i64` field paired with an `i32` field raises `42804` even
when the number fits in both. Change `2::i64` to `2::i32` to get `true`. Keep the `::text`
cast so that the bare label has a type when compared to the named composite.

<LiveSql demo="recordComparison" query={recordComparison} rows={2} />

## Timestamp precision and interval fields

Interval addition and subtraction operate on the month, day, and microsecond fields separately.
Subtraction succeeds whenever each resulting field fits, including subtracting
`interval '-2147483648 months'` from itself to produce `00:00:00`.

A `timestamp` or `timestamptz` may declare a **precision**, the number of fractional-second digits
it keeps: `timestamp(3)`, `timestamptz(0)` (0 through 6; a larger precision means 6). A value stored
in such a column or cast to such a type is **rounded**, not truncated, exactly as in PostgreSQL —
including PostgreSQL's quirk that a half second rounds *up* after 2000-01-01 and *down* before it.
The SQL-standard spellings `timestamp with time zone` (= `timestamptz`) and `timestamp without time
zone` (= `timestamp`) work in every type position, with the precision before the zone words:
`timestamp(3) with time zone`, including in a typed literal: `timestamp(3) with time zone '…'`.

An `interval` may declare **fields** — `YEAR`, `MONTH`, `DAY`, `HOUR`, `MINUTE`, `SECOND`, or a range
such as `YEAR TO MONTH`, `DAY TO SECOND`, `MINUTE TO SECOND` — and a precision, `interval(3)` or
`interval DAY TO SECOND(3)`. The fields steer how text is read (a bare `'5'` under `DAY` is five
days; `'2:03'` under `MINUTE TO SECOND` is two minutes three seconds) and cut everything below the
last field (`HOUR` drops minutes and seconds but keeps days and months). They also work on a literal:
`INTERVAL '1' DAY`. A precision goes before a literal's string, as for any type with a modifier:
`INTERVAL(2) '1.2345'`, `TIMESTAMP(1) '…'`, `NUMERIC(5,2) '1.239'`.

<LiveSql demo="precisionDemo" query={precisionDemo} rows={1} />

The modifier is part of the column's type in `jed_columns` (`timestamp(3)`,
`interval day to second(3)`), and `CREATE TABLE … AS` keeps it from a column or a cast.

## UUID ⇄ text and bytea casts

A `uuid` casts to and from `text` and `bytea`, always with an explicit `CAST` / `::`. `text → uuid`
parses PostgreSQL-flexibly (braces, hyphens after any byte pair, a bare 32-hex run, any case), and
`uuid → text` always renders the canonical lowercase `8-4-4-4-12` form. Because a UUID *is* exactly
16 bytes, it also casts to and from `bytea` (those 16 raw bytes); `bytea → uuid` requires exactly 16
bytes and raises `22P02` otherwise:

<LiveSql demo="uuidCastDemo" query={uuidCastDemo} rows={1} />

`text → uuid` matches PostgreSQL. The other three are deliberately stricter or additional: jed makes
`uuid → text` explicit-only (PostgreSQL assignment-casts any type to `text`), and the `bytea` ↔ `uuid`
casts are a jed convenience PostgreSQL does not offer at all.

<span id="binary-strings-bytea"></span>

## Binary strings (bytea)

A `bytea` value is written as a string, read the way PostgreSQL reads it. A string that starts with
`\x` is **hex**: two hex digits per byte, either case, with spaces, tabs, or newlines allowed
between (not inside) the pairs. Any other string is the traditional **escape format**: each
character is its own UTF-8 bytes, `\\` is one backslash, and `\nnn` (three octal digits, `\000` to
`\377`) is one byte. Any other backslash raises `22P02`. Output is always hex, as
in PostgreSQL by default:

<LiveSql demo="byteaInputDemo" query={byteaInputDemo} rows={1} />

`bytea` has PostgreSQL's binary-string functions, all counting and indexing **bytes** (the `text`
versions count characters). `length` and `octet_length` return the byte count and `bit_length` eight
times that; `||` concatenates two `bytea` values; `substr` / `substring` take a 1-based window, also
spelled `SUBSTRING(b FROM start FOR count)`; and `get_byte` reads one 0-based byte as an integer
0–255, raising `2202E` for an index outside the value:

<LiveSql demo="byteaDemo" query={byteaDemo} rows={1} />

`position(sub IN b)` finds a byte string (1-based, `0` when absent), `overlay(b PLACING new FROM
start [FOR count])` splices one in, `set_byte` / `set_bit` return a copy with one byte or bit
changed (bits count from the least-significant bit of each byte, so bit 9 is bit 1 of byte 1), and
`btrim` / `ltrim` / `rtrim(b, bytes)` strip any of a set of bytes from the ends. `position` and
`overlay` work the same way on `text`, counting characters:

<LiveSql demo="byteaEditDemo" query={byteaEditDemo} rows={1} />

The digest functions hash a value. `md5` takes `text` or `bytea` and returns 32 lowercase hex
digits as `text`, hashing a `text` argument as its UTF-8 bytes. `sha224`, `sha256`, `sha384`, and
`sha512` take `bytea` and return the raw digest as `bytea` (28, 32, 48, or 64 bytes); wrap them in
`encode(…, 'hex')` for hex text. A bare string literal in a `bytea`-only argument is read as
`bytea` input, as in PostgreSQL: `sha256('abc')` hashes the three bytes `abc`, and `get_byte('\x0102',
1)` is `2`. Where a `text` version exists the literal stays `text`, so `md5('abc')` hashes the
string:

<LiveSql demo="byteaHashDemo" query={byteaHashDemo} rows={1} />

## Array casts

`i32[]`, `i32[2]`, `i32 ARRAY`, and `i32 ARRAY[2]` all name the same array type.
Declared sizes just document the intended shape. In the example, casting three numbers to
`i32[2]` keeps all three. A multidimensional declaration like `i32[2][3]` also reports as `i32[]`.

Array values have at most six dimensions. Adding a seventh with `ARRAY[…]`,
`ARRAY(query)` or `array_agg` raises `54000`. A text literal with seven levels of
nested braces is malformed array input (`22P02`).

An array casts three ways, all with an explicit `CAST` / `::`. `array → text` renders the `{…}` form
(`array_out`); `text → T[]` parses the `{…}` form per row (`array_in`); and an `array → array` of a
different element type casts **each element** through the scalar cast, preserving the array's shape
(its dimensions, lengths, and lower bounds):

<LiveSql demo="arrayCastDemo" query={arrayCastDemo} rows={1} />

The element cast follows the scalar matrix exactly — so widening (`i32[] → i64[]`), `numeric[] → i32[]`
(rounding half away from zero), and `text[] → i32[]` all work, while an element pair with no scalar
cast is rejected (`42846`). Like every cast to `text`, `array → text` is explicit-only: an array
never silently lands in a `text` column.

Concatenation and the array builders and search functions (`||`, `array_append`, `array_prepend`,
`array_cat`, `array_remove`, `array_replace`, `array_position`, `array_positions`) widen on their
own, as in PostgreSQL: the result's element type is the common type of the arguments. So
`ARRAY[1::i32] || 9000000000::i64` is an `i64[]`, `ARRAY[1, 2] || 2.5` a `numeric[]`, and an integer
array beside an `f64` an `f64[]`. The `ARRAY[…]` constructor's elements unify the same way, as
`COALESCE`'s arguments do: `ARRAY[1, 2.5]` is a `numeric[]` (`{1,2.5}`), and `ARRAY[1::f32, 2::f64]`
and `ARRAY[1.5::f64, 2]` are `f64[]`.

An array type may carry its element's modifier — `numeric(6,2)[]`, `varchar(4)[]`, `timestamp(3)[]`,
`interval day to second(2)[]` — and every element follows it, as in PostgreSQL: numbers are rounded to
the scale, timestamps and intervals rounded and cut. A `varchar(n)` element is cut by an explicit cast
but, stored in a column, must fit (or be over only by trailing spaces). `NULL` elements stay `NULL`, and
the array keeps its shape:

<LiveSql demo="arrayTypmodDemo" query={arrayTypmodDemo} rows={1} />

<LiveSql demo="arrayTypmodErrorDemo" query={arrayTypmodErrorDemo} rows={1} />

The modifier shows in `jed_columns` (`numeric(6,2)[]` reads back as `decimal(6,2)[]`) and is kept by
`CREATE TABLE … AS` from a column, an element or slice of one, an `ARRAY[…]` of typed values, or a
cast. An array of a domain with a modifier (`CREATE DOMAIN price AS numeric(6,2)`; `price[]`) rounds
each element before checking it.

Beside an array, a bare string literal needs no cast, as in PostgreSQL: `xs = '{1,2}'`,
`tags @> '{a}'`, and `xs || '{3}'` read the literal as the other operand's array type, and
`id = ANY('{1,5}')` reads it as an array of `id`'s type. A malformed literal raises `22P02`.

To join an array's elements with a separator, or split a string into a `text[]`, use
`array_to_string(array, sep [, null_string])` and `string_to_array(text, sep [, null_string])`.
`array_to_string` writes each element's plain text (no `{…}` quoting) and skips `NULL` elements
unless you give a `null_string` to print instead; `string_to_array` turns pieces equal to
`null_string` into `NULL`, and a `NULL` separator splits a string into its characters:

<LiveSql query={arrayTextDemo} rows={1} />

## JSON assignment

`json` preserves its input spelling; `jsonb` stores a canonical document. Both can be updated from
literals, columns, or expressions. Assigning `jsonb` to `json` stores the canonical `jsonb` text,
while the reverse direction needs an explicit `::jsonb` because it can discard whitespace, key
order, and duplicate keys. In a multi-column `UPDATE`, every right-hand side reads the old row, so
`raw = body` below captures the pre-update canonical document:

<LiveSql demo="jsonUpdateDemo" query={jsonUpdateDemo} rows={1} />

`jsonb_set(target, path, value)` replaces the value at a `text[]` path, creating a missing final key
by default. Like PostgreSQL's, it returns SQL `NULL` when `value` is `NULL`. `jsonb_set_lax` instead
applies its `null_value_treatment`: `'use_json_null'` (the default) stores a JSON `null`,
`'delete_key'` removes the path, `'return_target'` returns the document unchanged, and
`'raise_exception'` fails with `22004`. A `NULL` element inside the path is an error (`22004`, "path
element at position N is null") for `jsonb_set`, `jsonb_set_lax`, `jsonb_insert`, and `#-` when
the walk reaches it, while `#>` and `#>>` just return `NULL`. `jsonb_set`, `jsonb_set_lax`, and
`jsonb_insert` accept PostgreSQL's named arguments:

<LiveSql demo="jsonSetLaxDemo" query={jsonSetLaxDemo} rows={1} />

Reading a `json` value keeps its spelling too. `->` and `#>` on `json` return the matched value's
exact original text — whitespace, key order, duplicate keys, and number spelling intact — where
`jsonb` returns the canonical value. With duplicate keys, `json` takes the last match in document
order. `->>` and `#>>` de-escape a string and turn a JSON `null` into SQL `NULL`. The set-returning
functions `json_array_elements[_text]` and `json_each[_text]` work the same way, and `json_each`
lists every member in input order, duplicates included:

<LiveSql demo="jsonReadDemo" query={jsonReadDemo} rows={1} />

JSON strings and keys preserve Unicode characters, including the invisible U+FEFF character.
It counts as one character and remains distinct from an empty string:

<LiveSql demo="jsonUnicodeDemo" query={jsonUnicodeDemo} rows={1} />

Text cannot hold the escape `\u0000` or a UTF-16 surrogate escape that is not half of a pair, so, as
in PostgreSQL, a function that decodes JSON strings rejects them: `jsonb` input, a cast to `jsonb`,
the `json` accessors and set-returning functions above, and the SQL/JSON query functions. A decoded
`\u0000` fails with `22P05`, an unpaired surrogate with `22P02`. These functions check the whole
document, not just the part they return. `json` input only checks syntax, so it stores either escape
unchanged, and `json_typeof`, `json_array_length`, `json_array_elements`, and `IS JSON` read such a
value without error. jsonpath string literals reject the same two escapes. A runtime `text`
value casts to `jsonpath` the way the literal does: `('$' || '.a')::jsonpath` compiles the text per
row and yields its canonical form (`$."a"`); a malformed path raises `42601`, and a non-text
source is `42846`.

A table can store paths, as in PostgreSQL: a `jsonpath` column, a `jsonpath[]` column, a composite
field, or a domain over `jsonpath`. The stored value is the canonical text, so `'$.a'` reads back as
`$."a"`, and a path from a literal, a cast, or a bind parameter (text or a jsonpath value) is
checked on the way in (`42601` if malformed). Reading a malformed stored path or one nested
more than 256 levels deep reports data corruption (`XX001`). A stored path works anywhere a path does
(`doc @? t.path`, `jsonb_path_query(doc, t.path)`) and is compiled each time it is evaluated. Like
`json`, a `jsonpath` has no equality or order: it cannot be a key (`0A000`; PostgreSQL reports
`42704`), and `=`, `ORDER BY`, `GROUP BY`, `DISTINCT`, and `UNION` reject it (`42883`).

<LiveSql demo="jsonpathColumnDemo" query={jsonpathColumnDemo} rows={2} />

A `jsonpath` (`jsonb_path_query`, `@?`, `JSON_VALUE`, and the rest) can end a step in an item method:
`.type()`, `.size()`, `.abs()`, `.floor()`, `.ceiling()`, `.double()`, `.bigint()`, `.integer()`,
`.number()`, `.decimal(p, s)`, `.boolean()`, `.string()`, and `.keyvalue()`, as in PostgreSQL. In
the default `lax` mode a method other than `.type()` and `.size()` applies to each element of an
array. A value the method cannot convert fails with `22036` in either mode. `.keyvalue()` turns an
object into `{"key", "value", "id"}` objects. The datetime methods (`.datetime()`, `.date()`, …) are
not supported yet (`0A000`):

<LiveSql demo="jsonpathMethodDemo" query={jsonpathMethodDemo} rows={1} />

A `jsonpath` also does arithmetic: `+`, `-`, `*`, `/`, and `%`, and unary `+` and `-`, with the usual
precedence and parentheses, in a path, a filter, a comparison, or a subscript (`$[last - 1]`). The
math is exact `numeric` arithmetic, as in PostgreSQL. Each operand of a binary operator must be a
single number (in `lax` mode a one-element array counts), or the path fails with `22038`; unary `-`
negates every number of its operand and fails with `2203B` on anything else. Dividing by zero fails
with `22012`, but inside a filter it only makes that comparison unknown:

<LiveSql demo="jsonpathArithDemo" query={jsonpathArithDemo} rows={1} />

A `jsonpath` may name variables, `$name` or `$"any name"`. The `jsonb_path_*` functions bind them
from their third argument, `vars`, a `jsonb` object, and their fourth, `silent`, stops at the first
JSON error instead of raising it: the functions then return what they found before it, and
`jsonb_path_exists` returns `NULL`. Both may be passed by name (`vars => …`, `silent => …`).
`JSON_EXISTS`, `JSON_VALUE`, `JSON_QUERY`, and `JSON_TABLE` bind variables with
`PASSING value AS name`. A variable with no value fails with `42704`, and `vars` must be an object
(`22023`). A float is passed as PostgreSQL passes it, as a number rounded to 15 significant digits
(6 for `f32`). `PASSING value FORMAT JSON AS name` parses a `text` value as JSON, and reads a
`bytea` value as UTF-8 encoded JSON text (`FORMAT JSON ENCODING UTF8` says so explicitly; bytes that
are not UTF-8 fail with `22021`). Passing a date or timestamp value, or a `NaN` or infinite float, is not supported yet
(`0A000`). The `_tz`
forms of the functions (`jsonb_path_exists_tz`, …) behave the same; as in PostgreSQL they are
`STABLE`, so an index expression cannot use them.

`JSON_TABLE` requires scalar types for regular and `EXISTS` columns. Declaring a SQL array
column raises `0A000` even if the row path matches nothing.

`JSON_VALUE`, `JSON_QUERY`, and a `JSON_TABLE`
column also take `ON EMPTY` and `ON ERROR` clauses, as in PostgreSQL: `NULL`, `ERROR`, `EMPTY
ARRAY`/`EMPTY OBJECT`, or `DEFAULT expr`, where the expression is a constant, a function call, or an
operator expression that names no column. It is converted to the `RETURNING` type and evaluated
only when its clause applies:

<LiveSql demo="jsonpathVarsDemo" query={jsonpathVarsDemo} rows={1} />

Besides comparisons, a `jsonpath` filter or top-level predicate may use PostgreSQL's other
predicates: `exists (path)`, `starts with "prefix"` (or a variable), `like_regex "pattern"` with an
optional `flag` string, and `(predicate) is unknown`. `like_regex` uses jed's regular expressions (see
[pattern matching](../pattern-matching/)), with the flags `i` (ignore case), `s` (`.` matches a
newline), `m` (`^` and `$` also match at the start and end of each line), and `q` (the pattern is
literal text). Without `s`, `.` and `[^…]` do not match a newline. The `x` flag is not supported, as
in PostgreSQL. The `.**`
accessor reaches every level below an item: `$.**` is the item and all its descendants,
`$.**{2}` only level 2, and `$.**{1 to last}` everything below the item. As in PostgreSQL, a path
continuing after `.**` skips the items it does not apply to, even in `strict` mode. In `lax` mode it
also unwraps arrays as usual, so `lax $.**.price` finds a price inside an array twice, once through the
array and once through the object:

<LiveSql demo="jsonpathPredicateDemo" query={jsonpathPredicateDemo} rows={1} />

An unquoted member name in a `jsonpath` follows PostgreSQL's lexing. It runs until whitespace, `"`,
or one of the path's operator and punctuation characters (`. [ ] ( ) $ @ ? , * + - / % ! = < > & |
: #` and braces), so it may hold any other character, non-ASCII included (`$.é`, `$.a~b`). It takes
the same backslash escapes as a string: `$.a\u0041` reads the key `aA`. A keyword is a member key
too: `$.type` reads the key `type`, and `$.type()` calls the method.

A `jsonpath` may hold `/* … */` comments between its parts, as in PostgreSQL: `'$.a /* key */ + 1'`
is `$."a" + 1`, and the comment is dropped from the path's text. Comments do not nest. As in
PostgreSQL, put whitespace between a member name and a comment: a name that runs straight into one
is dropped with it, so `$.a/*c*/b` reads the key `b`. A path with no parts at all (`''`, `'/**/'`)
fails with `22P02`.

A JSON document may nest at most **256** arrays/objects deep. Parsing a deeper document, or
building one with `jsonb_build_array`, `jsonb_agg`, `||`, `jsonb_set`, and the like, fails with
`54001`. PostgreSQL's limit depends on its stack size and is much higher (about 10 000 levels by
default). jed's fixed limit is the same in every core.

## Values as JSON

`row_to_json(record [, pretty])` renders a composite value as a `json` object, as in PostgreSQL. A
named composite type keys the members by its field names, and an anonymous `ROW(…)` names them
`f1`, `f2`, …. Each field takes its JSON form: numbers stay exact, a `jsonb` field embeds its
canonical text, arrays and nested composites nest, and dates and timestamps become ISO 8601 strings
(a `timestamptz` in the session time zone). With `pretty` set to `true`, each top-level member goes
on its own line:

<LiveSql demo="rowToJsonDemo" query={rowToJsonDemo} rows={1} />

A bare relation name is its **whole row**, as in PostgreSQL. `row_to_json(t)`, `to_json(t)`, and
`json_agg(t)` over a table, view, derived table, or CTE key each member by its column name. A table
or view keeps its own column names even under an alias list (`FROM issues AS i(k)`). On a row that an
outer join fills with NULLs, the whole row is NULL. Two limits: on the NULL side of an outer join,
the relation needs a `NOT NULL` column (a primary key does), and the whole row cannot be stored in a
table or used in an index expression:

<LiveSql demo="wholeRowDemo" query={wholeRowDemo} rows={1} />

Every other conversion to JSON uses the same rule: `to_json`, `to_jsonb`, `array_to_json(array [,
pretty])`, `JSON_SCALAR(value)` (the same `json` result as `to_json`), `json_build_array`,
`json_build_object`, and the `json_agg` and `json_object_agg` aggregates, each with its `jsonb`
variant. A `jsonb` result keeps an object's keys in canonical order.
An object key is always a string: a date or timestamp key takes the same ISO 8601 form, and an array,
composite, or JSON key is an error (`22023`). A float (`f32`/`f64`) is written exactly as
PostgreSQL writes it: the shortest digits that read back to the same float, in exponent form when
the number is very large or very small (`1e+21`, `1e-05`). In `json` it is a number, in `jsonb` the
exact decimal of that text, and `NaN` and `±Infinity`, which JSON numbers cannot express, become the
strings `"NaN"`, `"Infinity"`, and `"-Infinity"`:

<LiveSql demo="toJsonDemo" query={toJsonDemo} rows={1} />

## Three-valued NULL logic

Comparisons with `NULL` yield `NULL` (unknown), not `false` — three-valued logic, as in PostgreSQL.
Note that `NULL = NULL` is `NULL`, while `NULL IS NULL` is `true`:

<LiveSql demo="nullDemo" query={nullDemo} rows={5} />

## Range types

A range is a structural type over a scalar element — PostgreSQL's six built-in ranges
(`int4range`/`int8range`/`numrange`/`tsrange`/`tstzrange`/`daterange`; jed also spells the integer
ones `i32range`/`i64range`). A range carries inclusive/exclusive (`[1,5)`) and unbounded (`(,5)`)
endpoints and a distinguished `empty`; discrete ranges are stored in the canonical `[)` form.

Construct one with a literal cast (`'[1,5)'::int4range`) or a constructor (`int4range(1, 10)`), test
it with the boolean operators (`@>` contains, `&&` overlaps, `<<`/`>>` strictly left/right, `-|-`
adjacent), and combine ranges with the set operators — `+` (union), `*` (intersection), `-`
(difference), and `range_merge`. A union of non-adjacent ranges raises `22000`; `range_merge` spans
the gap instead:

<LiveSql demo="rangeDemo" query={rangeDemo} rows={3} />

Beside a range, a bare string literal is read as that range type, so `during && '[2,6)'` and
`r = '[1,3)'` need no cast.

## Enum types

`CREATE TYPE name AS ENUM ('label', …)` makes a type whose values are a fixed, ordered set of
labels, as in PostgreSQL. Values compare and sort in declaration order, not alphabetically, so an
enum column orders, groups, and serves as a `PRIMARY KEY`, `UNIQUE` column, index key, or foreign
key. A bare string literal is read as the enum where one is expected (`m > 'sad'`, an `INSERT`
value, a `DEFAULT`); a string that is no label is `22P02`, and labels are matched exactly, case and
spaces included. In a comparison of two row constructors, each literal takes its context from
the opposite field. In `(name, m) = ('ann', 'happy')`, `'happy'` is a `mood` value.

`ALTER TYPE name ADD VALUE 'label'` appends a label, and `BEFORE 'x'` or `AFTER 'x'` places it next
to an existing one. Adding a label never rewrites stored rows or index keys, and it can be used at
once, even in the transaction that added it:

<LiveSql demo="enumDemo" query={enumDemo} rows={4} />

`enum_first`, `enum_last`, and `enum_range` read an enum's labels; they take their argument only
for its type, so `NULL::mood` is the usual call. A cast to `text` gives the label, and an enum can
also be an array element (`mood[]`) or a composite field:

<LiveSql demo="enumRangeDemo" query={enumRangeDemo} rows={1} />

A label is at most 63 bytes. An enum compares only with values of its own type: comparing it with
another enum or a `text` value is `42883`, and casts go only to and from `text`. `DROP TYPE` fails
with `2BP01` while a column, field, or view uses the type, or while a stored expression — a
`DEFAULT`, a `CHECK`, an index expression, a generated column, or a domain's check — names it in a
cast such as `'ok'::mood`. `ALTER TYPE … RENAME VALUE` is not
supported yet.

## Host types

An embedding application can register its own scalar types — with their casts, operators and a
GiST operator class — on the environment it opens the database with. They are used in SQL like
built-in types. See [Host types](../../api/host-types/); each core ships PostgreSQL's `inet` and
`cidr` as an example.

Declarations, casts and typed literals accept the same type modifiers.
Each type defines how many arguments it takes, up to 32. For example, `numeric(8,2)` takes
a precision and scale. A host type can also accept identifiers, as in the
[`octets(pair,1,quad)` example](../../api/host-types/#type-modifiers).

<span id="domains"></span>

## Domains

`CREATE DOMAIN name AS base` makes a named type that is its base type plus constraints, as in
PostgreSQL. A domain may add `NOT NULL`, any number of `CHECK (…)` constraints that name the value
being checked `VALUE`, a `DEFAULT`, and (over `text`) a `COLLATE`. Its base may be any type a column
may have — a scalar with its modifier (`varchar(20)`, `numeric(8,2)`), a composite, an enum, a range,
an array, or another domain, whose constraints then apply too.

A cast to a domain takes its declared or inherited collation. For example, after
`CREATE DOMAIN code AS text COLLATE "C"`, `ORDER BY name::code` sorts by byte order even
when the column uses a different collation. An explicit `COLLATE` on the input still wins.

A domain value is its base type everywhere in an expression: `credits * 2` is an `i32`, and a domain
column sorts, indexes, and keys exactly like its base. The constraints are checked wherever a value
is assigned to the domain — an `INSERT` or `UPDATE` value, a default, a cast such as `'3'::posint`,
a composite field, or an array element (`posint[]`). A column's own `DEFAULT` wins over the
domain's:

<LiveSql demo="domainDemo" query={domainDemo} rows={6} />

A `NULL` assigned to a `NOT NULL` domain is `23502`, and a value whose check is false is `23514`:

<LiveSql demo="domainErrorDemo" query={domainErrorDemo} rows={3} />

You can declare a domain in a function's column list, such as `AS item(n quantity)`. The JSON
record functions check the converted values, including a missing member that becomes SQL NULL.
`jsonb_populate_record` and its `json` and recordset variants keep an existing base field when the
member is absent. In `JSON_TABLE`, a failed domain check takes the column's `ON ERROR` action.
Use `ERROR ON ERROR` to see the original error. A fallback that also violates the domain raises
`42804`.

A view or [table created from a query](../tables/#creating-a-table-from-a-query) keeps the domain
of a bare column or domain cast. In this example, `n` keeps its positive quantity check and
`doubled` is an ordinary integer. Try changing the first quantity to zero.

<LiveSql demo="domainOutputDemo" query={domainOutputDemo} rows={5} />

`ALTER DOMAIN` adds and drops constraints, sets or drops the default and `NOT NULL`, and renames the
domain or a constraint. Adding a constraint first checks every stored value of the domain, unless it
is added `NOT VALID`, which checks only values assigned from then on:

<LiveSql demo="domainAlterDemo" query={domainAlterDemo} rows={7} />

`DROP DOMAIN` fails with `2BP01` while a column, a composite field, another domain, or a view uses
it, or while a stored expression names it in a cast (`CHECK (a::posint > 0)`). A materialized view
stores the base type. `RENAME TO` is refused while a view or a stored expression names the domain as a type, and
`DROP … CASCADE` does not drop the columns or expressions that use a type.

<span id="time-zones"></span>

## Time zones

`timestamptz` stores a UTC instant; a time zone is an I/O-time interpretation, never part of the
stored value or its order (PostgreSQL's model). The `AT TIME ZONE` operator converts both ways —
`timestamptz AT TIME ZONE zone` renders the instant as the local wall clock in `zone`, and
`timestamp AT TIME ZONE zone` interprets a wall clock as being in `zone` and gives back the UTC
instant. `UTC` and fixed offsets like `+05:30` are built in (note the **POSIX sign**: `'+05:30'`
means UTC−5:30, matching PostgreSQL):

<LiveSql demo="tzDemo" query={tzDemo} rows={1} />

Named IANA zones (`America/New_York`, `Europe/Paris`, …) come from a time-zone database the host
**loads** as bytes — the engine ships none by itself, so a query can only ever *use* an
already-loaded zone (an unknown zone raises `22023`). This is the same host-loaded-data model jed
uses for Unicode collation; see the design notes for the `JTZ` bundle and the environment's `loadTimeZoneData`
host call.

Arithmetic follows PostgreSQL too: `timestamptz + interval '1 day'` (or `'1 month'`) adds a
calendar day (month) on the **session zone's wall clock**, so across a DST change the instant moves
by 23 or 25 hours and the wall-clock time is kept, while `+ interval '24 hours'` moves the instant
by exactly 24 hours; a zoneless `timestamp` always adds 24-hour days. `make_timestamptz(…, '+05:30')`
reads its explicit zone with the ISO sign (UTC+5:30), unlike `AT TIME ZONE`'s POSIX reading.

### Rendering in the session time zone

A `timestamptz` is shown in the **session time zone** wherever it becomes text, as in PostgreSQL:
a result column, a `timestamptz` nested inside an array, composite, or range result, and the
`::text` and `array → text` casts. In a session set to `America/New_York`,
`timestamptz '2024-01-15 12:00:00+00'` shows as `2024-01-15 07:00:00-05`; in `Asia/Kolkata` it shows
as `2024-01-15 17:30:00+05:30`. The offset is always written out, so the text names the same instant
whatever zone reads it back. The panels on this page run in the default `UTC` session.

The value itself carries no zone. The host chooses how to render a result: the session's `render`
method (Rust `session.render(&value)`, Go `session.Render(value)`, TypeScript `session.render(value)`)
renders it in the session's current zone, while a `Value`'s own canonical render is always UTC
(`+00`). `EXPLAIN (VERBOSE)` also prints a `timestamptz` constant in UTC, where PostgreSQL uses the
session zone.

### Strings without an offset

Any `timestamptz` input written **without** an offset — a literal (`'2024-01-15 10:30'::timestamptz`,
`timestamptz '…'`, or a string compared against a `timestamptz` column), an `INSERT`/`UPDATE` value, a
column `DEFAULT`, a text value bound to a `timestamptz` parameter, or a `timestamptz` inside array,
range, or composite text — is a wall-clock time **in the session time zone**, as in PostgreSQL. An
explicit offset (`'2024-01-15 10:30-05'`) or `infinity` names the instant directly. A constant
`DEFAULT` is fixed when the table is created, in the creating session's zone.

Two places differ from PostgreSQL. A prepared statement reads the session zone again on every
execution, where PostgreSQL keeps the zone in effect when it was prepared. And an index expression or
partial-index predicate cannot contain an offset-less `timestamptz` literal (`42P17`), because its
meaning would change with the session zone; write the offset, for example
`WHERE created_at > '2024-01-01 00:00+00'`.

### Truncating, extracting, and converting

`date_trunc(unit, value)` rounds a `timestamp` / `timestamptz` / `interval` **down** to a unit
(`hour`, `day`, `week`, `month`, `quarter`, `year`, …); `EXTRACT(field FROM value)` pulls a single
field out as exact `numeric` (`year`, `dow`, `epoch`, `doy`, ISO `week`, …); and the
`timestamp` / `timestamptz` / `date` types **cast across** each other. For a `timestamptz`, both
`date_trunc` and `EXTRACT` (and the casts) decompose the instant **in the session time zone** — the
panel below runs in the default `UTC` session, and `date_trunc(unit, timestamptz, zone)` takes an
explicit zone:

<LiveSql demo="convDemo" query={convDemo} rows={1} />

Finite timestamps use signed 64-bit microseconds since 1970, with the two endpoints reserved
for infinities. This range differs from PostgreSQL's. Parsing and construction accept every
finite microsecond in that range; truncation outside it raises `22008`.

Over an `interval`, `EXTRACT` reads its separate fields, each keeping its sign: `year`/`month`/`quarter`
from the months, `day`/`week` from the days, `hour`/`minute`/`second` from the time, and `epoch` counts
a year as 365.25 days and a month as 30.

`EXTRACT(julian FROM value)` is the Julian Day: over a `date` the day number (`2000-01-01` is
`2451545`), and over a `timestamp` / `timestamptz` the day number plus the exact fraction of the
(session-local) day, at PostgreSQL's numeric scale — `EXTRACT(julian FROM timestamp '2000-01-01
12:00')` is `2451545.50000000000000000000`.

`date_part(field, source)` is the `double precision` twin of `EXTRACT` — same fields, but the field
name is a runtime string, and over a `date` the timestamp fields exist (`date_part('hour', d)` is
`0`), exactly as in PostgreSQL. (A runtime `text` value casts to every datetime type, and every
datetime casts to `text` — a `timestamptz` in the session time zone.)

Over `infinity` or `-infinity`, a field that only grows with time — `year`, `decade`, `century`,
`millennium`, `julian`, `isoyear`, `epoch` — is `Infinity` or `-Infinity`, and every other field
(`month`, `day`, `hour`, `dow`, …) is NULL: `date_part('year', date 'infinity')` is `Infinity` and
`date_part('month', date 'infinity')` is NULL, as in PostgreSQL. `EXTRACT` returns the same NULLs,
but jed's `numeric` has no infinity, so where PostgreSQL returns `Infinity` it raises `22003`.
EXTRACT's field is also checked against the type before the value is seen, so
`EXTRACT(timezone FROM timestamp 'infinity')` is `0A000`, as for any `timestamp`, where PostgreSQL
returns NULL.

Unit names are case-insensitive and accept PostgreSQL's aliases: `date_trunc('hrs', ts)`,
`EXTRACT(mons FROM ts)`, and `date_part('msec', ts)` work, as do `y`/`yr`/`years`, `d`/`days`,
`w`/`weeks`, `qtr`, `us`/`usec`, `c`/`cent`, and the rest. `EXTRACT` and `date_part` also take `jd`/`j`
for `julian` and `mm` for `minute`. `EXTRACT`'s field may be a bare word, a quoted identifier, or a
string: `EXTRACT(hours FROM ts)`, `EXTRACT("HOURS" FROM ts)`, and `EXTRACT('Hours' FROM ts)` are the
same.

An `interval` keeps its months, days, and time as separate fields, so `interval '50 hours'` stays
`50:00:00`. PostgreSQL's `justify_hours` moves whole 24-hour chunks into days, `justify_days` moves
whole 30-day chunks into months, and `justify_interval` does both and gives every field the same
sign:

<LiveSql demo="justifyDemo" query={justifyDemo} rows={1} />

Multiplying or dividing an `interval` by a number is PostgreSQL's `interval * double precision` and
`interval / double precision`: an integer or `numeric` factor is converted to `f64`, each field is
scaled and truncated, and the fractional months and days carry down into days and time, computed in
double precision exactly as PostgreSQL does, so the results match it to the microsecond. Dividing by
zero is `22012`; a `NaN` factor, an infinite multiplier, or a result out of range is `22008`:

<LiveSql demo="intervalScaleDemo" query={intervalScaleDemo} rows={1} />

`age(a, b)` subtracts two `timestamp`s (or two `timestamptz`s) **field by field**, so the answer
keeps calendar years and months where `a - b` counts days; a short day field borrows the length of
the earlier value's month. A `timestamptz` pair is compared in the session time zone, and `age(x)`
measures from midnight today. As in PostgreSQL; the one difference is an `infinity` argument, which
raises `22008` because jed has no infinite interval:

<LiveSql demo="ageDemo" query={ageDemo} rows={1} />

### Date arithmetic

A `date` does calendar arithmetic, matching PostgreSQL. Adding or subtracting an **integer** shifts
the day count and stays a `date`; subtracting one date from another gives the **number of days
between** as an `i32`; and adding or subtracting an **interval** widens the date to midnight and
returns a `timestamp` (month steps clamp the day-of-month, so Jan 31 + 1 month is Feb 29 in a leap
year). The `±infinity` dates absorb any shift, and an out-of-range result raises `22008`:

<LiveSql demo="dateArithDemo" query={dateArithDemo} rows={1} />

Timestamp calendar-day shifts can span the full finite timestamp range. A large day count is
accepted when the resulting timestamp is in range:

<LiveSql demo="timestampDayShiftDemo" query={timestampDayShiftDemo} rows={1} />

Interval arithmetic applies months, then days, then microseconds. Each completed calendar step
must stay within the finite timestamp range, as in PostgreSQL. A later field cannot rescue an
overflowing step; this example raises `22008` before applying the negative day count:

<LiveSql demo="timestampStepOverflowDemo" query={timestampStepOverflowDemo} rows={1} />

A date literal also accepts PostgreSQL's special words: `'epoch'` (1970-01-01) and the
**clock-relative** `'today'` / `'now'` / `'tomorrow'` / `'yesterday'` — the current day in the
session time zone, also reachable as the SQL-standard `current_date` keyword. As in PostgreSQL,
they and `now()` read the clock once per transaction, so every statement of a `BEGIN … COMMIT`
block sees the same instant (`clock_timestamp()` reads it afresh on each call). Unlike PostgreSQL,
jed **never freezes** a clock-relative word into a constant:
`DEFAULT 'today'` re-evaluates on every INSERT (PostgreSQL locks in the table-creation day), a
prepared statement tracks the clock, and an index expression containing one is rejected rather
than silently frozen. `make_date(year, month, day)` builds a date from parts:

<LiveSql demo="dateClockDemo" query={dateClockDemo} rows={1} />

### Times of day

A `time` (also spelled `time without time zone`) is a time of day from `00:00:00` to `24:00:00`,
stored as microseconds since midnight; `24:00:00` is a distinct end-of-day value that sorts last. It
takes a precision like a timestamp, `time(0)` through `time(6)`. Adding or subtracting an interval
wraps around midnight, subtracting two times gives an interval, and adding a `time` to a `date`
gives a `timestamp`. Casting a `timestamp` or `timestamptz` to `time` keeps the time of day (the
`timestamptz` in the session time zone). A `time` compares only with another `time`, and casts to
and from other types must be written out, as everywhere in jed:

<LiveSql demo="timeDemo" query={timeDemo} rows={1} />

`localtime` and `localtimestamp` read the current transaction time in the session time zone as a
`time` and a `timestamp`; `localtime(0)`, `localtimestamp(3)` and `current_timestamp(2)` round it to
a precision. jed does not implement `time with time zone` (`timetz`), which PostgreSQL itself
discourages, so it and `current_time` raise `0A000`:

<LiveSql demo="timeErrorDemo" query={timeErrorDemo} rows={1} />

### Formatting and parsing with templates

PostgreSQL's template functions work as in PostgreSQL. `to_char(value, template)` renders a
`timestamp`, `timestamptz`, `interval`, integer, `decimal`, or float through a template:
`YYYY`, `MM`, `DD`, `HH24`, `MI`, `SS`, `Month`, `Day`, ISO `IYYY`/`IW`/`ID`, `J`, `TZ`/`OF` for
datetimes; `9`, `0`, `.`, `,`, `S`, `MI`, `PR`, `RN`, `V`, and `EEEE` for numbers. `FM` drops the
padding, `TH` adds an ordinal suffix, and double-quoted text is copied through. A `timestamptz` is
shown in the session time zone, with its abbreviation under `TZ`:

<LiveSql demo="toCharDemo" query={toCharDemo} rows={1} />

Literal Unicode text is preserved even at the beginning of the output. For example, an
invisible U+FEFF before a four-digit year makes a five-character result:

<LiveSql demo="formatUnicodeDemo" query={formatUnicodeDemo} rows={1} />

`to_timestamp(text, template)` and `to_date(text, template)` read text back with the same
patterns; a reading without a `TZH`/`TZM`/`OF` offset is a wall clock in the session time zone.
`to_number(text, template)` reads a `decimal`, and `to_timestamp(seconds)` converts Unix-epoch
seconds:

<LiveSql demo="parseDemo" query={parseDemo} rows={1} />

jed has no locale, so it behaves as PostgreSQL does under the `C` locale: the `TM` prefix gives
the English month and day names (without padding), and `D`, `G`, `L` are `.`, `,`, and a space.
A few things differ from PostgreSQL. A `date` is not implicitly cast, so write
`to_char(d::timestamp, …)`. A time zone abbreviation in `to_timestamp`'s input (`'… EST'` under `TZ`) is not
supported yet (`0A000`); give the offset instead.


See the full [type reference](../../reference/types/) for every scalar type and its range.
