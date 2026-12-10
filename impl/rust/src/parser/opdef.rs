//! The operator, aggregate and cast definition statements (builtin-registration.md D12 item 7, step
//! D12b; grammar.md §63). Mirrors impl/go/opdef_parse.go.
//!
//! ```text
//! CREATE OPERATOR symbol ( {FUNCTION | PROCEDURE} = f [, LEFTARG = type] , RIGHTARG = type
//!     [, COMMUTATOR = symbol] [, NEGATOR = symbol] [, RESTRICT = match | matching | opaque] )
//! DROP OPERATOR [IF EXISTS] symbol ( {type | NONE} , type ) [, …] [CASCADE | RESTRICT]
//! CREATE AGGREGATE name ( [argname] type [, …] | [direct, …] ORDER BY aggregated, … ) ( SFUNC = f,
//!     STYPE = type [, FINALFUNC = f] [, FINALFUNC_EXTRA] [, INITCOND = 'text'] [, HYPOTHETICAL] )
//! DROP AGGREGATE [IF EXISTS] name ( [argname] type [, …] | [direct, …] ORDER BY aggregated, … ) [, …]
//!     [CASCADE | RESTRICT]
//! CREATE CAST ( source AS target ) WITH FUNCTION f [ ( type ) ] [AS ASSIGNMENT | AS IMPLICIT]
//! DROP CAST [IF EXISTS] ( source AS target ) [CASCADE | RESTRICT]
//! ```
//!
//! PostgreSQL's attributes jed does not have are 0A000 (JOIN, HASHES and MERGES; COMBINEFUNC, MSFUNC,
//! SORTOP, PARALLEL and the other aggregate options; WITHOUT FUNCTION and WITH INOUT), and an
//! attribute PostgreSQL does not know either is 42601 (PostgreSQL warns and ignores it). A repeated
//! attribute takes its last value, as in PostgreSQL. ALTER OPERATOR and ALTER AGGREGATE are 0A000.

use super::{Parser, render_token, syntax};
use crate::ast::{
    CreateAggregate, CreateCast, CreateOperator, DropAggregate, DropCast, DropOperator,
    FuncParamDecl, FuncRef, OperRef,
};
use crate::error::{EngineError, Result, SqlState};
use crate::host_type::CastContext;
use crate::token::Token;

/// The placed operator spellings (the tokens the grammar gives a kind of their own), `=>` and `!=`
/// left out: `=>` is no operator, and `!=` is `<>`.
const PLACED_OPERATORS: &[&str] = &[
    "+", "-", "*", "/", "%", "=", "<", ">", "<=", ">=", "<>", "||", "@>", "@?", "@@", "<@", "&&",
    "<<", ">>", "&<", "&>", "-|-", "->", "->>", "#>", "#>>", "?", "?|", "?&", "#-", "~", "~*",
    "!~", "!~*",
];

/// The symbol an operator token spells (`None` for any other token).
fn operator_spelling(t: &Token) -> Option<String> {
    if let Token::Op(s) = t {
        return Some(s.clone());
    }
    PLACED_OPERATORS
        .iter()
        .find(|s| crate::lexer::operator_token(s) == *t)
        .map(|s| s.to_string())
}

/// Whether `t` is an identifier token (a bare word or a quoted identifier).
fn is_ident(t: &Token) -> bool {
    matches!(t, Token::Word(_) | Token::QuotedIdent(_))
}

/// The 42601 of an unexpected token.
fn near(t: &Token) -> EngineError {
    syntax(format!("syntax error at or near \"{}\"", render_token(t)))
}

/// 42601 for an attribute written without its value.
fn expect_attr_value(name: &str, has: bool) -> Result<()> {
    if !has {
        return Err(syntax(format!("{name} requires a parameter")));
    }
    Ok(())
}

impl Parser {
    /// Consume an operator token and return its symbol (42601 otherwise).
    fn expect_operator_symbol(&mut self) -> Result<String> {
        let t = self.peek().clone();
        let Some(sym) = operator_spelling(&t) else {
            return Err(near(&t));
        };
        self.bump();
        Ok(sym)
    }

    /// A type in a definition's attribute or argument list: a type name with an optional modifier
    /// (dropped, as in a signature) and array brackets.
    fn parse_def_type_name(&mut self) -> Result<FuncParamDecl> {
        let type_pos = self.here();
        let (type_name, array) = self.parse_func_type()?;
        Ok(FuncParamDecl {
            name: String::new(),
            type_name,
            array,
            type_pos,
            variadic: false,
            default: None,
        })
    }

    /// One `name [= value]` of a definition's attribute list: the lowercased name and whether a
    /// value follows (the cursor is then on the value).
    fn def_attribute_name(&mut self) -> Result<(String, bool)> {
        let t = self.peek().clone();
        let name = match &t {
            Token::Word(w) | Token::QuotedIdent(w) => w.to_ascii_lowercase(),
            _ => return Err(near(&t)),
        };
        self.bump();
        if matches!(self.peek(), Token::Eq) {
            self.bump();
            return Ok((name, true));
        }
        Ok((name, false))
    }

    /// `CREATE [OR REPLACE] AGGREGATE` at the cursor.
    pub(super) fn at_create_aggregate(&self) -> bool {
        self.peek_keyword_at(1) == Some("aggregate")
            || (self.peek_keyword_at(1) == Some("or")
                && self.peek_keyword_at(2) == Some("replace")
                && self.peek_keyword_at(3) == Some("aggregate"))
    }

    /// `CREATE OPERATOR`.
    pub(super) fn parse_create_operator(&mut self) -> Result<CreateOperator> {
        self.bump(); // CREATE
        self.bump(); // OPERATOR
        if let Some(k @ ("class" | "family")) = self.peek_keyword() {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!(
                    "CREATE OPERATOR {} is not supported",
                    k.to_ascii_uppercase()
                ),
            ));
        }
        let name = self.expect_operator_symbol()?;
        let mut co = CreateOperator {
            name,
            function: String::new(),
            has_function: false,
            left: None,
            right: None,
            commutator: String::new(),
            negator: String::new(),
            restrict: String::new(),
            has_restrict: false,
        };
        self.expect(&Token::LParen)?;
        loop {
            let (name, has) = self.def_attribute_name()?;
            match name.as_str() {
                "function" | "procedure" => {
                    expect_attr_value(&name, has)?;
                    co.function = self.expect_identifier()?;
                    co.has_function = true;
                }
                "leftarg" | "rightarg" => {
                    expect_attr_value(&name, has)?;
                    let d = self.parse_def_type_name()?;
                    if name == "leftarg" {
                        co.left = Some(d);
                    } else {
                        co.right = Some(d);
                    }
                }
                "commutator" | "negator" => {
                    expect_attr_value(&name, has)?;
                    let s = self.expect_operator_symbol()?;
                    if name == "commutator" {
                        co.commutator = s;
                    } else {
                        co.negator = s;
                    }
                }
                "restrict" => {
                    expect_attr_value(&name, has)?;
                    co.restrict = self.expect_identifier()?;
                    co.has_restrict = true;
                }
                "join" | "hashes" | "merges" => {
                    // D12 item 2: they describe an equality operator's join strategies, and
                    // comparisons are closed (D8).
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!(
                            "CREATE OPERATOR ... {} is not supported",
                            name.to_ascii_uppercase()
                        ),
                    ));
                }
                _ => {
                    return Err(syntax(format!(
                        "operator attribute \"{name}\" not recognized"
                    )));
                }
            }
            if !matches!(self.peek(), Token::Comma) {
                break;
            }
            self.bump();
        }
        self.expect(&Token::RParen)?;
        Ok(co)
    }

    /// An optional IF EXISTS.
    fn parse_if_exists(&mut self) -> Result<bool> {
        if self.peek_keyword() != Some("if") {
            return Ok(false);
        }
        self.bump();
        self.expect_keyword("exists")?;
        Ok(true)
    }

    /// An optional CASCADE or RESTRICT, reporting CASCADE.
    fn parse_drop_behavior(&mut self) -> bool {
        match self.peek_keyword() {
            Some("restrict") => {
                self.bump();
                false
            }
            Some("cascade") => {
                self.bump();
                true
            }
            _ => false,
        }
    }

    /// `DROP OPERATOR`.
    pub(super) fn parse_drop_operator(&mut self) -> Result<DropOperator> {
        self.bump(); // DROP
        self.bump(); // OPERATOR
        if let Some(k @ ("class" | "family")) = self.peek_keyword() {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!("DROP OPERATOR {} is not supported", k.to_ascii_uppercase()),
            ));
        }
        let mut d = DropOperator {
            if_exists: self.parse_if_exists()?,
            ops: Vec::new(),
            cascade: false,
        };
        loop {
            let name = self.expect_operator_symbol()?;
            self.expect(&Token::LParen)?;
            let left =
                if self.peek_keyword() == Some("none") && matches!(self.peek_at(1), Token::Comma) {
                    self.bump();
                    None
                } else {
                    Some(self.parse_def_type_name()?)
                };
            if !matches!(self.peek(), Token::Comma) {
                return Err(syntax("missing argument")
                    .hinted("Use NONE to denote the missing argument of a unary operator."));
            }
            self.bump();
            let right = self.parse_def_type_name()?;
            self.expect(&Token::RParen)?;
            d.ops.push(OperRef { name, left, right });
            if !matches!(self.peek(), Token::Comma) {
                break;
            }
            self.bump();
        }
        d.cascade = self.parse_drop_behavior();
        Ok(d)
    }

    /// An aggregate's argument list after its `(`, up to the `)` (not consumed): `[args] [ORDER BY
    /// args]`, PostgreSQL's aggr_args. It returns the arguments and, for an ordered-set list, how
    /// many precede ORDER BY (`None` for a plain list). VARIADIC is 0A000.
    fn parse_aggregate_args(&mut self) -> Result<(Vec<FuncParamDecl>, Option<usize>)> {
        // ORDER BY at the list's own depth (a type's own parentheses do not count) splits it. Parse
        // the direct part over the tokens before it, ended by a `)`, so a type is never read as a
        // name followed by ORDER.
        let mut order_at = None;
        let mut depth = 0i32;
        let mut i = self.pos;
        while i + 1 < self.tokens.len() && depth >= 0 {
            match &self.tokens[i] {
                Token::LParen => depth += 1,
                Token::RParen => depth -= 1,
                Token::Word(w)
                    if depth == 0
                        && w == "order"
                        && matches!(&self.tokens[i + 1], Token::Word(b) if b == "by") =>
                {
                    order_at = Some(i);
                    break;
                }
                _ => {}
            }
            i += 1;
        }
        let Some(order_at) = order_at else {
            return Ok((self.parse_aggregate_arg_list()?, None));
        };
        let mut direct_tokens = self.tokens[..order_at].to_vec();
        direct_tokens.push(Token::RParen);
        direct_tokens.push(Token::Eof);
        let saved = std::mem::replace(&mut self.tokens, direct_tokens);
        let direct = self.parse_aggregate_arg_list();
        let at = self.pos;
        self.tokens = saved;
        let direct = direct?;
        if at != order_at {
            return Err(near(&self.tokens[at].clone()));
        }
        self.pos = order_at + 2; // ORDER BY
        let aggregated = self.parse_aggregate_arg_list()?;
        if aggregated.is_empty() {
            return Err(near(&self.peek().clone()));
        }
        let nd = direct.len();
        let mut args = direct;
        args.extend(aggregated);
        Ok((args, Some(nd)))
    }

    /// A comma-separated list of aggregate parameters, empty at a `)` (not consumed). VARIADIC is
    /// 0A000.
    fn parse_aggregate_arg_list(&mut self) -> Result<Vec<FuncParamDecl>> {
        let mut out = Vec::new();
        if matches!(self.peek(), Token::RParen) {
            return Ok(out);
        }
        loop {
            let d = self.parse_func_param(false)?;
            if d.variadic {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "a VARIADIC aggregate is not supported",
                ));
            }
            out.push(d);
            if !matches!(self.peek(), Token::Comma) {
                return Ok(out);
            }
            self.bump();
        }
    }

    /// A Boolean attribute's optional value (PostgreSQL's defGetBoolean): none is true; else
    /// true/false/on/off or 1/0.
    fn parse_def_bool(&mut self, name: &str, has: bool) -> Result<bool> {
        if !has {
            return Ok(true);
        }
        let t = self.peek().clone();
        self.bump();
        match &t {
            Token::Int(n) if *n <= 1 => return Ok(*n == 1),
            Token::Word(w) | Token::QuotedIdent(w) | Token::Str(w) => {
                match w.to_ascii_lowercase().as_str() {
                    "true" | "on" => return Ok(true),
                    "false" | "off" => return Ok(false),
                    _ => {}
                }
            }
            _ => {}
        }
        Err(syntax(format!("{name} requires a Boolean value")))
    }

    /// `CREATE AGGREGATE`. OR REPLACE, the old syntax (BASETYPE) and VARIADIC are 0A000; `(*)`
    /// declares an aggregate over no arguments, and `(direct ORDER BY aggregated)` an ordered-set
    /// aggregate.
    pub(super) fn parse_create_aggregate(&mut self) -> Result<CreateAggregate> {
        let unsupported = |msg: String| EngineError::new(SqlState::FeatureNotSupported, msg);
        self.bump(); // CREATE
        if self.peek_keyword() == Some("or") {
            return Err(unsupported(
                "CREATE OR REPLACE AGGREGATE is not supported".to_string(),
            ));
        }
        self.bump(); // AGGREGATE
        let name = self.expect_identifier()?;
        let mut ca = CreateAggregate {
            name,
            args: Vec::new(),
            star: false,
            sfunc: String::new(),
            stype: None,
            finalfunc: String::new(),
            initcond: None,
            msfunc: String::new(),
            minvfunc: String::new(),
            mstype: None,
            mfinalfunc: String::new(),
            minitcond: None,
            combinefunc: String::new(),
            ordered_set: false,
            num_direct: 0,
            hypothetical: false,
            final_extra: false,
            kernel: None,
        };
        self.expect(&Token::LParen)?;
        // The old syntax lists attributes where the arguments go: CREATE AGGREGATE name (BASETYPE =
        // …).
        if is_ident(self.peek()) && matches!(self.peek_at(1), Token::Eq) {
            return Err(unsupported(
                "the old CREATE AGGREGATE syntax (BASETYPE) is not supported".to_string(),
            ));
        }
        if matches!(self.peek(), Token::Star) {
            self.bump();
            ca.star = true;
        } else {
            let (args, nd) = self.parse_aggregate_args()?;
            ca.args = args;
            ca.ordered_set = nd.is_some();
            ca.num_direct = nd.unwrap_or(0);
        }
        self.expect(&Token::RParen)?;
        self.expect(&Token::LParen)?;
        loop {
            let (name, has) = self.def_attribute_name()?;
            match name.as_str() {
                "sfunc" | "sfunc1" => {
                    expect_attr_value(&name, has)?;
                    ca.sfunc = self.expect_identifier()?;
                }
                "stype" | "stype1" => {
                    expect_attr_value(&name, has)?;
                    ca.stype = Some(self.parse_def_type_name()?);
                }
                "finalfunc" => {
                    expect_attr_value(&name, has)?;
                    ca.finalfunc = self.expect_identifier()?;
                }
                "initcond" | "initcond1" | "minitcond" => {
                    expect_attr_value(&name, has)?;
                    let text = self.parse_def_text_value()?;
                    if name == "minitcond" {
                        ca.minitcond = Some(text);
                    } else {
                        ca.initcond = Some(text);
                    }
                }
                "msfunc" | "minvfunc" | "mfinalfunc" | "combinefunc" => {
                    expect_attr_value(&name, has)?;
                    let f = self.expect_identifier()?;
                    match name.as_str() {
                        "msfunc" => ca.msfunc = f,
                        "minvfunc" => ca.minvfunc = f,
                        "mfinalfunc" => ca.mfinalfunc = f,
                        _ => ca.combinefunc = f,
                    }
                }
                "mstype" => {
                    expect_attr_value(&name, has)?;
                    ca.mstype = Some(self.parse_def_type_name()?);
                }
                "kernel" => {
                    expect_attr_value(&name, has)?;
                    ca.kernel = Some(self.parse_def_text_value()?);
                }
                "hypothetical" | "finalfunc_extra" => {
                    let v = self.parse_def_bool(&name, has)?;
                    if name == "hypothetical" {
                        ca.hypothetical = v;
                    } else {
                        ca.final_extra = v;
                    }
                }
                "serialfunc" | "deserialfunc" | "msspace" | "mfinalfunc_extra"
                | "mfinalfunc_modify" | "sortop" | "parallel" | "finalfunc_modify" | "sspace"
                | "basetype" => {
                    return Err(unsupported(format!(
                        "CREATE AGGREGATE ... {} is not supported",
                        name.to_ascii_uppercase()
                    )));
                }
                _ => {
                    return Err(syntax(format!(
                        "aggregate attribute \"{name}\" not recognized"
                    )));
                }
            }
            if !matches!(self.peek(), Token::Comma) {
                break;
            }
            self.bump();
        }
        self.expect(&Token::RParen)?;
        Ok(ca)
    }

    /// An attribute's literal value as text (PostgreSQL's def_arg): a string, a signed number, or
    /// a word.
    fn parse_def_text_value(&mut self) -> Result<String> {
        let mut sign = "";
        if matches!(self.peek(), Token::Minus) {
            self.bump();
            sign = "-";
        }
        let t = self.peek().clone();
        match &t {
            Token::Str(s) if sign.is_empty() => {
                self.bump();
                Ok(s.clone())
            }
            Token::Int(_) | Token::Decimal(..) => {
                self.bump();
                Ok(format!("{sign}{}", render_token(&t)))
            }
            Token::Word(w) | Token::QuotedIdent(w) if sign.is_empty() => {
                self.bump();
                Ok(w.clone())
            }
            _ => Err(near(&t)),
        }
    }

    /// `DROP AGGREGATE`: each aggregate names its argument types (42601 without).
    pub(super) fn parse_drop_aggregate(&mut self) -> Result<DropAggregate> {
        self.bump(); // DROP
        self.bump(); // AGGREGATE
        let mut d = DropAggregate {
            if_exists: self.parse_if_exists()?,
            aggs: Vec::new(),
            cascade: false,
        };
        loop {
            let name = self.expect_identifier()?;
            if !matches!(self.peek(), Token::LParen) {
                return Err(near(&self.peek().clone()));
            }
            if matches!(self.peek_at(1), Token::Star) {
                // name(*): the aggregate of no arguments.
                self.bump();
                self.bump();
                self.expect(&Token::RParen)?;
                d.aggs.push(FuncRef {
                    name,
                    args: Some(Vec::new()),
                });
                if !matches!(self.peek(), Token::Comma) {
                    break;
                }
                self.bump();
                continue;
            }
            // name(args), name(direct ORDER BY aggregated) or name(ORDER BY args): the identity is
            // every argument, in order (PostgreSQL).
            self.bump(); // (
            let (args, _) = self.parse_aggregate_args()?;
            self.expect(&Token::RParen)?;
            d.aggs.push(FuncRef {
                name,
                args: Some(args),
            });
            if !matches!(self.peek(), Token::Comma) {
                break;
            }
            self.bump();
        }
        d.cascade = self.parse_drop_behavior();
        Ok(d)
    }

    /// `( source AS target )`.
    fn parse_cast_pair(&mut self) -> Result<(FuncParamDecl, FuncParamDecl)> {
        self.expect(&Token::LParen)?;
        let src = self.parse_def_type_name()?;
        self.expect_keyword("as")?;
        let dst = self.parse_def_type_name()?;
        self.expect(&Token::RParen)?;
        Ok((src, dst))
    }

    /// `CREATE CAST`.
    pub(super) fn parse_create_cast(&mut self) -> Result<CreateCast> {
        self.bump(); // CREATE
        self.bump(); // CAST
        let (source, target) = self.parse_cast_pair()?;
        match self.peek_keyword() {
            Some("without") => {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "CREATE CAST ... WITHOUT FUNCTION is not supported",
                ));
            }
            Some("with") => {
                self.bump();
                if self.peek_keyword() == Some("inout") {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        "CREATE CAST ... WITH INOUT is not supported",
                    ));
                }
                self.expect_keyword("function")?;
            }
            _ => return Err(near(&self.peek().clone())),
        }
        let function = self.expect_identifier()?;
        let func_args = if matches!(self.peek(), Token::LParen) {
            Some(self.parse_func_params(false)?)
        } else {
            None
        };
        let mut context = CastContext::Explicit;
        if self.peek_keyword() == Some("as") {
            self.bump();
            context = match self.peek_keyword() {
                Some("assignment") => CastContext::Assignment,
                Some("implicit") => CastContext::Implicit,
                _ => return Err(near(&self.peek().clone())),
            };
            self.bump();
        }
        Ok(CreateCast {
            source,
            target,
            function,
            func_args,
            context,
        })
    }

    /// `DROP CAST`.
    pub(super) fn parse_drop_cast(&mut self) -> Result<DropCast> {
        self.bump(); // DROP
        self.bump(); // CAST
        let if_exists = self.parse_if_exists()?;
        let (source, target) = self.parse_cast_pair()?;
        let cascade = self.parse_drop_behavior();
        Ok(DropCast {
            if_exists,
            source,
            target,
            cascade,
        })
    }
}
