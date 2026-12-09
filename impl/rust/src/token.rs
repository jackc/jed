//! Tokens for the step-1 SQL lexer.

#[derive(Clone, PartialEq, Eq, Debug)]
pub enum Token {
    /// A bare word: keyword or identifier, already FOLDED to lowercase by the lexer
    /// (spec/design/grammar.md §3), so keyword and name comparisons are byte-exact.
    Word(String),
    /// An integer literal's UNSIGNED magnitude (the sign is the `Minus` operator).
    /// The lexer guarantees it is `<= 2^63`; `i64`/`i64` cannot hold `2^63`, so the
    /// parser converts: a bare magnitude `> i64::MAX` traps 22003, and `-(2^63)` folds
    /// to `i64::MIN`. See spec/design/grammar.md §4.
    Int(u64),
    /// A single-quoted string literal's decoded content (the `text` type). The lexer
    /// strips the surrounding quotes and collapses each doubled `''` to one `'`
    /// (standard_conforming_strings; no backslash escapes). See spec/design/types.md §11.
    Str(String),
    /// A double-quoted identifier's decoded content (`"userId"`, `"en-US"`). The lexer strips the
    /// surrounding `"` and collapses each doubled `""` to one `"`; the content is preserved
    /// VERBATIM (case-sensitive, any UTF-8) — unlike a bare `Word`, which the lexer folds. A
    /// quoted identifier is a name wherever an identifier is accepted and is NEVER a keyword
    /// (spec/design/grammar.md §3); collation names accept only this form.
    QuotedIdent(String),
    /// A decimal literal (a numeric literal containing a `.`): the unscaled coefficient as a
    /// decimal-digit string (leading zeros allowed, no sign) and the scale (fractional digit
    /// count). `1.50` → `("150", 2)`, `.5` → `("5", 1)`, `1.` → `("1", 0)`. The sign is the
    /// `Minus` operator; the cap check is at resolve (spec/design/grammar.md §14).
    Decimal(String, u32),
    /// A bind parameter `$N` — its 1-based index. The lexer rejects `$0`, a leading zero
    /// (`$01`), and `$` not followed by a digit (42601). Bound by the host API, not the
    /// corpus (spec/design/api.md, grammar.md §5).
    Param(u32),
    Comma,
    /// The `.` separator of a qualified column reference (`t.col`). Emitted only when a
    /// `.` is NOT part of a numeric literal — i.e. with no digit immediately after it
    /// (spec/design/grammar.md §4/§15).
    Dot,
    LParen,
    RParen,
    /// `[` — the array subscript / `ARRAY[…]` constructor / `T[]` type-suffix bracket
    /// (spec/design/array.md).
    LBracket,
    /// `]` — the closing array bracket.
    RBracket,
    Star,
    Plus,
    Minus,
    Slash,
    Percent,
    Eq,
    /// `<>` (or its `!=` alias) — the not-equal operator. The lexer folds both spellings to
    /// this one token (spec/design/grammar.md §4), so they are indistinguishable past the lexer.
    Ne,
    Lt,
    Gt,
    Le,
    Ge,
    /// The `::` PostgreSQL typecast operator (`expr::type` = `CAST(expr AS type)`). Two colons,
    /// scanned greedily. See spec/design/grammar.md §37.
    DoubleColon,
    /// A single `:` — the array-slice bound separator `a[m:n]` (spec/design/array.md §6). Only
    /// meaningful inside subscript brackets; elsewhere the parser rejects it (42601).
    Colon,
    /// The `=>` named-argument arrow (`name => value`, PostgreSQL named notation). Two chars,
    /// scanned greedily after `=`; the legacy `:=` spelling is not part of jed's surface. See
    /// spec/design/grammar.md §17.
    FatArrow,
    /// The `||` array concatenation operator (`a || b`). Two `|` scanned greedily; a lone `|` is a
    /// 42601 syntax error (jed has no bitwise-or). See spec/design/grammar.md §39, array-functions.md §8.
    Concat,
    /// The `->` jsonb accessor operator (`doc -> 'key'` / `doc -> 0`). `-` then `>`, scanned greedily.
    /// See spec/design/json-sql-functions.md §1.
    Arrow,
    /// The `->>` jsonb accessor-as-text operator (`doc ->> 'key'`). `-` then `>>`, scanned greedily.
    ArrowText,
    /// The `#>` jsonb get-at-path operator (`doc #> '{a,b}'`). `#` then `>`, scanned greedily.
    HashArrow,
    /// The `#>>` jsonb get-at-path-as-text operator (`doc #>> '{a,b}'`). `#` then `>>`, scanned greedily.
    HashArrowText,
    /// The `?` jsonb key-exists operator (`doc ? 'key'`). See spec/design/json-sql-functions.md §1.
    Question,
    /// The `?|` jsonb any-key-exists operator (`doc ?| '{a,b}'`). `?` then `|`, scanned greedily.
    QuestionPipe,
    /// The `?&` jsonb all-keys-exist operator (`doc ?& '{a,b}'`). `?` then `&`, scanned greedily.
    QuestionAmp,
    /// The `#-` jsonb delete-at-path operator (`doc #- '{a,b}'`). `#` then `-`, scanned greedily.
    HashMinus,
    /// The `@>` array containment operator (`a @> b` — does `a` contain `b`). `@` then `>`, scanned
    /// greedily; a lone `@` is a 42601 syntax error. See spec/design/grammar.md §40, array-functions.md §10.
    Contains,
    /// The `@?` jsonpath-exists operator (`jsonb @? jsonpath` = `jsonb_path_exists`). `@` then `?`,
    /// scanned greedily. See spec/design/jsonpath.md §6.
    JsonPathExists,
    /// The `@@` jsonpath-match operator (`jsonb @@ jsonpath` = `jsonb_path_match`). `@` then `@`,
    /// scanned greedily. See spec/design/jsonpath.md §6.
    JsonPathMatch,
    /// The `<@` array contained-by operator (`a <@ b` — is `a` contained by `b`). `<` then `@`. See
    /// spec/design/grammar.md §40, array-functions.md §10.
    ContainedBy,
    /// The `&&` array overlap operator (`a && b` — do `a` and `b` share an element). Two `&` scanned
    /// greedily; a lone `&` is a 42601 syntax error. See spec/design/grammar.md §40, array-functions.md §10.
    Overlaps,
    /// The `<<` range strictly-left operator (`a << b`). Two `<`. See range-functions.md §3 (RF3).
    StrictlyLeft,
    /// The `>>` range strictly-right operator (`a >> b`). Two `>`. See range-functions.md §3 (RF3).
    StrictlyRight,
    /// The `&<` range not-extend-right operator (`a &< b`). `&` then `<`. See range-functions.md §3.
    NotExtendRight,
    /// The `&>` range not-extend-left operator (`a &> b`). `&` then `>`. See range-functions.md §3.
    NotExtendLeft,
    /// The `-|-` range adjacency operator (`a -|- b`). `-` `|` `-`, scanned greedily and checked
    /// BEFORE the `--` line comment. See range-functions.md §3 (RF3).
    Adjacent,
    /// The `~` regular-expression match operator (`s ~ p` — case-sensitive). See
    /// spec/design/grammar.md §22b, regex.md.
    Tilde,
    /// The `~*` case-insensitive regex match operator (`s ~* p`). `~` then `*`, scanned greedily
    /// (so `~*` is one token, never `~` `Star`). See grammar.md §22b.
    TildeStar,
    /// The `!~` negated regex match operator (`s !~ p`). `!` then `~`, scanned greedily and checked
    /// in the `!` arm BEFORE `!=`→`Ne` and the lone-`!` error. See grammar.md §22b.
    BangTilde,
    /// The `!~*` negated case-insensitive regex match operator (`s !~* p`). `!` `~` `*`, scanned
    /// greedily. See grammar.md §22b.
    BangTildeStar,
    /// A generic operator (spec/design/grammar.md §4, PostgreSQL's `Op`): any other run of the
    /// operator characters `~ ! @ # ^ & | ` ? + - * / % < > =`, cut by PostgreSQL's rule
    /// ([`crate::lexer`]). It has no rung of its own: infix at the "any other operator" rung, or
    /// prefix, and resolved against the registry by its spelling.
    Op(String),
    /// End of input.
    Eof,
}
