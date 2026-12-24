# spec/grammar/ — the SQL grammar

One **EBNF** grammar, language-neutral: [grammar.ebnf](grammar.ebnf). Parsers are
**hand-written per language** from it (the parser is explicitly *not* codegen'd —
CLAUDE.md §5); the grammar is the shared contract they must all accept. It is
**descriptive of the implemented surface**, not aspirational, and grows one production
at a time as features land. The *why* — notation, deliberate narrowings, the growth
rule — lives in [../design/grammar.md](../design/grammar.md).

## Website reference

The website's [SQL reference](../../web/sql-reference.md) checks its statement and keyword
indexes against this grammar at build time. [reference.toml](reference.toml) maps productions
with several public forms or a different command spelling. It also records keyword contexts
that the reference synopses do not express and distinguishes rejected options and words used
only for disambiguation. The mapping is documentation metadata. It does not control parsing.

## Keyword data

[pg_keywords.toml](pg_keywords.toml) is not part of the grammar: it is PostgreSQL 18's list of
non-unreserved keywords, kept as data so `quote_ident` and `format`'s `%I` quote exactly the words
PostgreSQL quotes ([../design/string-functions.md](../design/string-functions.md) §3). jed itself
reserves no keywords ([../design/grammar.md](../design/grammar.md) §3).
