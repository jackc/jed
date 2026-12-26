//! The function-definition statements (builtin-registration.md D12, step D12a; grammar.md §62).
//! Mirrors impl/go/funcdef_parse.go.
//!
//! ```text
//! CREATE [OR REPLACE] FUNCTION name ( [ [argmode] [argname] type [ {DEFAULT | =} expr ] [, …] ] )
//!     RETURNS { type | SETOF type | TABLE ( name type [, …] ) } LANGUAGE internal AS 'kernel'
//!     [IMMUTABLE | STABLE | VOLATILE] [STRICT | CALLED ON NULL INPUT | RETURNS NULL ON NULL INPUT]
//!     [[NOT] LEAKPROOF] [COST n] [ROWS n] [WINDOW]
//! DROP FUNCTION [IF EXISTS] name [ ( [ [argmode] [argname] type [, …] ] ) ] [, …] [CASCADE | RESTRICT]
//! ALTER FUNCTION name [ ( … ) ] RENAME TO new_name
//! ```

use super::{Parser, syntax};
use crate::ast::{
    AlterFunction, CreateFunction, DefaultDef, DropFunction, FuncParamDecl, FuncRef, SrcPos,
};
use crate::error::{EngineError, Result, SqlState};
use crate::extension::Volatility;
use crate::token::Token;

/// Whether the bare word `w` followed by the word `next` begins a multi-word type name (double
/// precision, character varying, timestamp with time zone, …): the parameter has no name.
fn multi_word_type_start(w: &str, next: Option<&str>) -> bool {
    let next = next.unwrap_or("");
    match w {
        "double" => next == "precision",
        "character" | "char" | "nchar" | "national" => {
            matches!(next, "varying" | "character" | "char")
        }
        "timestamp" | "time" => matches!(next, "with" | "without"),
        "interval" => matches!(
            next,
            "year" | "month" | "day" | "hour" | "minute" | "second"
        ),
        _ => false,
    }
}

/// Whether `t` is an identifier token (a bare word or a quoted identifier).
fn is_ident(t: &Token) -> bool {
    matches!(t, Token::Word(_) | Token::QuotedIdent(_))
}

impl Parser {
    /// `CREATE [OR REPLACE] FUNCTION` at the cursor.
    pub(super) fn at_create_function(&self) -> bool {
        self.peek_keyword_at(1) == Some("function")
            || (self.peek_keyword_at(1) == Some("or")
                && self.peek_keyword_at(2) == Some("replace")
                && self.peek_keyword_at(3) == Some("function"))
    }

    /// A type in a function signature: a type name with its modifier (dropped) and `[]`s.
    pub(super) fn parse_func_type(&mut self) -> Result<(String, bool)> {
        let mut name = self.expect_type_name()?;
        self.parse_type_mod_for(&mut name)?;
        if name == "character varying" {
            name = "varchar".to_string();
        }
        let array = self.consume_array_brackets()?;
        Ok((name, array))
    }

    /// `[argmode] [argname] type [{DEFAULT | =} expr]`; `with_default` admits the default (CREATE
    /// FUNCTION). OUT and INOUT are 0A000.
    pub(super) fn parse_func_param(&mut self, with_default: bool) -> Result<FuncParamDecl> {
        let mut d = FuncParamDecl {
            name: String::new(),
            type_name: String::new(),
            array: false,
            type_pos: self.here(),
            variadic: false,
            default: None,
        };
        let after_word = is_ident(self.peek_at(1));
        match self.peek_keyword() {
            Some("in") if after_word => self.bump(),
            Some("out" | "inout") if after_word => {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "OUT and INOUT parameters are not supported",
                ));
            }
            Some("variadic") if after_word => {
                self.bump();
                d.variadic = true;
            }
            _ => {}
        }
        // A name precedes the type unless the word is followed by what ends a type.
        let t = self.peek().clone();
        if is_ident(&t) {
            let next = self.peek_at(1).clone();
            let mut named = is_ident(&next)
                && !(matches!(&t, Token::Word(w) if multi_word_type_start(w, self.peek_keyword_at(1))));
            if matches!(&next, Token::Word(w) if w == "default" || w == "array") {
                named = false;
            }
            if named {
                if let Token::Word(w) | Token::QuotedIdent(w) = t {
                    d.name = w;
                }
                self.bump();
            }
        }
        d.type_pos = self.here();
        let (name, array) = self.parse_func_type()?;
        d.type_name = name;
        d.array = array;
        if with_default
            && (self.peek_keyword() == Some("default") || matches!(self.peek(), Token::Eq))
        {
            self.bump();
            let start = self.pos;
            let expr = self.parse_expr()?;
            let text = super::render_tokens(&self.tokens[start..self.pos]);
            d.default = Some(DefaultDef { expr, text });
        }
        Ok(d)
    }

    /// A parenthesized parameter list.
    pub(super) fn parse_func_params(&mut self, with_default: bool) -> Result<Vec<FuncParamDecl>> {
        self.expect(&Token::LParen)?;
        let mut out = Vec::new();
        if matches!(self.peek(), Token::RParen) {
            self.bump();
            return Ok(out);
        }
        loop {
            out.push(self.parse_func_param(with_default)?);
            if !matches!(self.peek(), Token::Comma) {
                break;
            }
            self.bump();
        }
        self.expect(&Token::RParen)?;
        Ok(out)
    }

    /// `CREATE [OR REPLACE] FUNCTION`. Every LANGUAGE but internal is 42601 (functions.md §13's
    /// tripwire), as is a SQL-standard body; options PostgreSQL has that jed does not (SECURITY,
    /// SET, PARALLEL, SUPPORT, TRANSFORM) are 0A000; an option given twice or
    /// contradicting another is 42601.
    pub(super) fn parse_create_function(&mut self) -> Result<CreateFunction> {
        self.bump(); // CREATE
        let mut or_replace = false;
        if self.peek_keyword() == Some("or") {
            self.bump();
            self.bump(); // REPLACE
            or_replace = true;
        }
        self.bump(); // FUNCTION
        let name = self.expect_identifier()?;
        let params = self.parse_func_params(true)?;
        let mut cf = CreateFunction {
            name,
            or_replace,
            params,
            result: String::new(),
            result_array: false,
            result_pos: SrcPos::NONE,
            set: false,
            columns: None,
            window: false,
            kernel: String::new(),
            volatility: None,
            strict: None,
            leakproof: None,
            cost: None,
            rows: None,
        };
        let redundant = || syntax("conflicting or redundant options");
        let unsupported = |what: &str| {
            EngineError::new(
                SqlState::FeatureNotSupported,
                format!("{what} is not supported in CREATE FUNCTION"),
            )
        };
        let mut has_returns = false;
        let mut has_language = false;
        let mut has_kernel = false;
        while let Some(kw) = self.peek_keyword().map(str::to_string) {
            match kw.as_str() {
                "returns" => {
                    if self.peek_keyword_at(1) == Some("null") {
                        // RETURNS NULL ON NULL INPUT
                        self.bump();
                        self.bump();
                        for w in ["on", "null", "input"] {
                            self.expect_keyword(w)?;
                        }
                        if cf.strict.is_some() {
                            return Err(redundant());
                        }
                        cf.strict = Some(true);
                        continue;
                    }
                    if has_returns {
                        return Err(redundant());
                    }
                    self.bump();
                    has_returns = true;
                    match self.peek_keyword() {
                        Some("setof") => {
                            self.bump();
                            cf.set = true;
                        }
                        Some("table") if matches!(self.peek_at(1), Token::LParen) => {
                            // RETURNS TABLE ( name type [, …] ): a set of rows of the named columns.
                            self.bump();
                            let cols = self.parse_func_params(false)?;
                            if cols.iter().any(|c| c.name.is_empty() || c.variadic) {
                                return Err(syntax("a RETURNS TABLE column is a name and a type"));
                            }
                            if cols.is_empty() {
                                return Err(syntax("RETURNS TABLE needs at least one column"));
                            }
                            cf.set = true;
                            cf.columns = Some(cols);
                            continue;
                        }
                        _ => {}
                    }
                    cf.result_pos = self.here();
                    let (rn, array) = self.parse_func_type()?;
                    cf.result = rn;
                    cf.result_array = array;
                }
                "language" => {
                    self.bump();
                    let lang = match self.advance() {
                        Token::Word(w) | Token::QuotedIdent(w) | Token::Str(w) => w,
                        _ => return Err(syntax("expected a language name")),
                    };
                    if has_language {
                        return Err(redundant());
                    }
                    if !lang.eq_ignore_ascii_case("internal") {
                        return Err(syntax(format!(
                            "language \"{lang}\" is not supported: only LANGUAGE internal is"
                        )));
                    }
                    has_language = true;
                }
                "as" => {
                    self.bump();
                    let s = self.expect_string_literal("a kernel name")?;
                    if has_kernel {
                        return Err(redundant());
                    }
                    if matches!(self.peek(), Token::Comma) {
                        return Err(EngineError::new(
                            SqlState::InvalidFunctionDefinition,
                            "only one AS item needed for language \"internal\"",
                        ));
                    }
                    cf.kernel = s;
                    has_kernel = true;
                }
                "immutable" | "stable" | "volatile" => {
                    self.bump();
                    if cf.volatility.is_some() {
                        return Err(redundant());
                    }
                    cf.volatility = Some(match kw.as_str() {
                        "immutable" => Volatility::Immutable,
                        "stable" => Volatility::Stable,
                        _ => Volatility::Volatile,
                    });
                }
                "strict" => {
                    self.bump();
                    if cf.strict.is_some() {
                        return Err(redundant());
                    }
                    cf.strict = Some(true);
                }
                "called" => {
                    self.bump();
                    for w in ["on", "null", "input"] {
                        self.expect_keyword(w)?;
                    }
                    if cf.strict.is_some() {
                        return Err(redundant());
                    }
                    cf.strict = Some(false);
                }
                "leakproof" | "not" => {
                    self.bump();
                    let mut lp = true;
                    if kw == "not" {
                        self.expect_keyword("leakproof")?;
                        lp = false;
                    }
                    if cf.leakproof.is_some() {
                        return Err(redundant());
                    }
                    cf.leakproof = Some(lp);
                }
                "cost" => {
                    self.bump();
                    let c = match self.advance() {
                        Token::Int(n) => n as i64,
                        _ => return Err(syntax("COST takes an integer")),
                    };
                    if cf.cost.is_some() {
                        return Err(redundant());
                    }
                    cf.cost = Some(c);
                }
                "rows" => {
                    // ROWS n: a set-returning function's row estimate, an integer as COST's is.
                    self.bump();
                    let neg = matches!(self.peek(), Token::Minus);
                    if neg {
                        self.bump();
                    }
                    let r = match self.advance() {
                        Token::Int(n) => n as i64,
                        _ => return Err(syntax("ROWS takes an integer")),
                    };
                    if cf.rows.is_some() {
                        return Err(redundant());
                    }
                    cf.rows = Some(if neg { -r } else { r });
                }
                "window" => {
                    // WINDOW: a window function (PostgreSQL's prokind 'w').
                    self.bump();
                    if cf.window {
                        return Err(redundant());
                    }
                    cf.window = true;
                }
                "return" | "begin" => {
                    // A SQL-standard body is LANGUAGE sql's (functions.md §13).
                    return Err(syntax(
                        "a SQL function body is not supported: only LANGUAGE internal is",
                    ));
                }
                "security" | "external" | "set" | "parallel" | "support" | "transform" => {
                    return Err(unsupported(&kw.to_ascii_uppercase()));
                }
                _ => return Err(syntax(format!("syntax error at or near \"{kw}\""))),
            }
        }
        if !matches!(self.peek(), Token::Eof) {
            return Err(syntax("unexpected trailing input"));
        }
        if !has_returns {
            return Err(EngineError::new(
                SqlState::InvalidFunctionDefinition,
                "function result type must be specified",
            ));
        }
        if !has_language {
            return Err(EngineError::new(
                SqlState::InvalidFunctionDefinition,
                "no language specified",
            ));
        }
        if !has_kernel {
            return Err(EngineError::new(
                SqlState::InvalidFunctionDefinition,
                "no function body specified",
            ));
        }
        Ok(cf)
    }

    /// `name [ ( [ [argmode] [argname] type [, …] ] ) ]`.
    fn parse_func_ref(&mut self) -> Result<FuncRef> {
        let name = self.expect_identifier()?;
        let args = if matches!(self.peek(), Token::LParen) {
            Some(self.parse_func_params(false)?)
        } else {
            None
        };
        Ok(FuncRef { name, args })
    }

    /// `DROP FUNCTION`.
    pub(super) fn parse_drop_function(&mut self) -> Result<DropFunction> {
        self.bump(); // DROP
        self.bump(); // FUNCTION
        let mut df = DropFunction {
            if_exists: false,
            funcs: Vec::new(),
            cascade: false,
        };
        if self.peek_keyword() == Some("if") {
            self.bump();
            self.expect_keyword("exists")?;
            df.if_exists = true;
        }
        loop {
            df.funcs.push(self.parse_func_ref()?);
            if !matches!(self.peek(), Token::Comma) {
                break;
            }
            self.bump();
        }
        match self.peek_keyword() {
            Some("restrict") => self.bump(),
            Some("cascade") => {
                self.bump();
                df.cascade = true;
            }
            _ => {}
        }
        Ok(df)
    }

    /// `ALTER FUNCTION … RENAME TO`; SET SCHEMA and every other action are 0A000.
    pub(super) fn parse_alter_function(&mut self) -> Result<AlterFunction> {
        self.bump(); // ALTER
        self.bump(); // FUNCTION
        let func = self.parse_func_ref()?;
        match self.peek_keyword() {
            Some("rename") => {
                self.bump();
                self.expect_keyword("to")?;
                let new_name = self.expect_identifier()?;
                return Ok(AlterFunction { func, new_name });
            }
            Some("set") if self.peek_keyword_at(1) == Some("schema") => {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "ALTER FUNCTION ... SET SCHEMA is not supported: jed has no schemas",
                ));
            }
            _ => {}
        }
        Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "ALTER FUNCTION supports only RENAME TO",
        ))
    }
}
